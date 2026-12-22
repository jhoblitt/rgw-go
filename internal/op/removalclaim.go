package op

import (
	"bytes"
	"time"

	"github.com/jhoblitt/rgw-go/internal/meta"
)

// RemovingAttr is the bucket instance xattr rgw-go's RADOS driver writes,
// under the version it read, when it starts removing a bucket, with a
// value new to each removal: a rename that read the instance before fails
// its guarded write of the record, and one that reads it after refuses the
// bucket, so a removal and a rename of one bucket never both change it.
// radosgw neither writes nor reads it.
//
// The value is the removal's tag, a space, and the time the claim was taken or
// last renewed (NewRemovalClaim), which lets a claim whose removal died end
// (RemovalClaimDead). An rgw-go from before the time wrote the tag alone.
const RemovingAttr = meta.AttrPrefix + "rgw-go-removing"

const (
	// RemovalClaimRenew is how old a purge lets its claim grow before it
	// renews it, between two pages.
	RemovalClaimRenew = time.Minute
	// RemovalClaimLife is the age from which a claim no longer holds the
	// bucket: ten renewals missed.
	RemovalClaimLife = 10 * RemovalClaimRenew
)

// NewRemovalClaim is the RemovingAttr value of the removal tag at now.
func NewRemovalClaim(tag string, now time.Time) []byte {
	return []byte(tag + " " + now.UTC().Format(time.RFC3339))
}

// cutRemovalClaim splits a claim into its removal's tag and its time, which ok
// is false without.
func cutRemovalClaim(claim []byte) (tag []byte, at time.Time, ok bool) {
	tag, raw, _ := bytes.Cut(claim, []byte(" "))
	at, err := time.Parse(time.RFC3339, string(raw))
	return tag, at, err == nil
}

// SameRemovalClaim reports whether a and b are claims of one removal, whenever
// each was renewed, or both are none.
func SameRemovalClaim(a, b []byte) bool {
	ta, _, _ := cutRemovalClaim(a)
	tb, _, _ := cutRemovalClaim(b)
	return bytes.Equal(ta, tb)
}

// RenewedRemovalClaim is claim at now, and whether it was old enough to renew.
func RenewedRemovalClaim(claim []byte, now time.Time) ([]byte, bool) {
	tag, at, ok := cutRemovalClaim(claim)
	if ok && now.Sub(at).Abs() < RemovalClaimRenew {
		return claim, false
	}
	return NewRemovalClaim(string(tag), now), true
}

// RemovalClaimDead reports whether a link, a chown, a rename or a metadata put
// may take the bucket from the removal that claimed it: the claim has not been
// renewed for RemovalClaimLife. A time that far ahead of now is as dead, being
// a wrong clock's, which would otherwise hold the bucket until now reached it.
//
// The clock decides only how long a bucket waits, never what a purge deletes.
// The taker clears the claim in a guarded write of the instance, so a purge
// that was alive all along, but slow or on another clock, finds its claim gone
// when it next reads the bucket, before its next page (BucketHold), and when it
// removes the instance, and stops there: it deletes the page in hand, as after
// radosgw's link, which asks no claim.
//
// A claim without a time is never dead. The rgw-go that wrote it removes the
// instance whether or not the claim is still there, so one still running would
// remove the bucket from under whoever took it. A removal takes such a claim
// over, as any other's (docs/differences.md, "An admin purge claims its bucket
// first, and decides on the record RADOS holds").
func RemovalClaimDead(claim []byte, now time.Time) bool {
	_, at, ok := cutRemovalClaim(claim)
	return ok && now.Sub(at).Abs() >= RemovalClaimLife
}
