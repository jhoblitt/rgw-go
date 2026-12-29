package op

import (
	"fmt"

	"github.com/jhoblitt/rgw-go/internal/meta"
)

// DestConditions are the If-Match and If-None-Match of a CopyObject, on the
// version current at its destination, where the x-amz-copy-source-if-*
// headers are on its source. An If-Match matches as PutObject's does
// (CheckIfMatch), but a copy that lost to another request answers as Amazon
// S3's does and is never a success (docs/differences.md, "A copy honors
// If-Match and If-None-Match on its destination").
type DestConditions struct {
	// IfMatch is the header's value as storeCondition gives it, "" when absent.
	IfMatch string
	// IfNoneMatch is "*", or "" when absent: a copy takes no other
	// (checkDestIfNoneMatch).
	IfNoneMatch string
	// Held is what was current when Check passed (Holding).
	Held string
}

// checkDestIfNoneMatch refuses an If-None-Match on a copy's destination that is
// not *, as Amazon S3 does. Judged as PutObject's here is, a list of ETags
// would match none, and the copy would write over what it names.
func checkDestIfNoneMatch(v *string) error {
	if v == nil || *v == "*" {
		return nil
	}
	return fmt.Errorf("%w: a copy's If-None-Match on its destination takes * alone", ErrNotImplemented)
}

// Holding is c with cur, which Check passed, as what it held on.
func (c DestConditions) Holding(cur *ObjectState) DestConditions {
	c.Held = heldOn(cur)
	return c
}

// heldOn tells a key's data apart for Recheck: its quoted ETag, or nothing for
// no object.
func heldOn(cur *ObjectState) string {
	if !cur.Exists {
		return ""
	}
	return `"` + string(cur.Attrs[meta.AttrETag]) + `"`
}

// Set reports whether the copy has a condition on its destination.
func (c DestConditions) Set() bool { return c.IfMatch != "" || c.IfNoneMatch != "" }

// Check judges c on cur, the destination's current version, which does not
// exist for no object and for a delete marker.
func (c DestConditions) Check(cur *ObjectState) error {
	if err := CheckIfMatch(c.IfMatch, cur); err != nil {
		return err
	}
	if c.IfNoneMatch != "" && cur.Exists {
		return ErrPreconditionFailed
	}
	return nil
}

// Recheck judges c again before the copy's head write. Other data than it held
// on is another request's, and fails a condition it meets too, as
// If-Match: * would be; a change that left the data is none.
func (c DestConditions) Recheck(cur *ObjectState) error {
	if heldOn(cur) == c.Held && c.Check(cur) == nil {
		return nil
	}
	return c.Lost(cur)
}

// Lost is the answer to a copy another request came before, cur being what is
// current since.
func (c DestConditions) Lost(cur *ObjectState) error {
	switch {
	case c.IfMatch != "" && !cur.Exists:
		return fmt.Errorf("%w: the copy's destination was removed since its If-Match held", ErrNoSuchKey)
	case c.IfNoneMatch != "" && cur.Exists:
		return fmt.Errorf("%w: the copy's destination was written since its If-None-Match held", ErrPreconditionFailed)
	}
	return ErrConditionalRequestConflict
}
