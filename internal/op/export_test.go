package op

import (
	"context"
	"io"
	"maps"
	"slices"
	"time"

	"github.com/jhoblitt/rgw-go/internal/acl"
	"github.com/jhoblitt/rgw-go/internal/tags"
)

// NumAuthRoutesForTest is the number of AuthRoute values, so that a spec can
// require an entry for each.
const NumAuthRoutesForTest = numAuthRoutes

// MaxKeyErrorLogsForTest and MaxLoggedLenForTest are DeleteObjects' bounds
// on its per-key error lines and on what each line carries.
const (
	MaxKeyErrorLogsForTest = maxKeyErrorLogs
	MaxLoggedLenForTest    = maxLoggedLen
)

// HeldPoliciesForTest is of how many bucket records and identities together r
// holds the parsed policies.
func HeldPoliciesForTest(r *Request) int {
	return r.parsed.buckets.count() + r.parsed.identities.count()
}

func (ps *parses[K, T]) count() int {
	ps.mu.Lock()
	defer ps.mu.Unlock()
	return len(ps.held)
}

// OpsHoldingParsesForTest are the names of the ops that may hold a parsed
// policy in Execute.
func OpsHoldingParsesForTest() []string { return slices.Sorted(maps.Keys(parsesInExecute)) }

// DeleteMarkerVersionForTest is deleteMarkerVersion, so that a spec can give
// it more than one action.
var DeleteMarkerVersionForTest = deleteMarkerVersion

// NamesReadForTest is namesRead.
var NamesReadForTest = namesRead

// StoreErrForTest is storeErr, the mask over a user store's errors.
var StoreErrForTest = storeErr

// SkippedUpdateGraceForTest is skippedUpdateGrace, the bound on DeleteObjects'
// OLH updates once its client has gone.
const SkippedUpdateGraceForTest = skippedUpdateGrace

// SetUpdateGraceForTest makes o's OLH updates end d after the request's
// context, in place of skippedUpdateGrace.
func SetUpdateGraceForTest(o *DeleteObjects, d time.Duration) { o.updateGrace = d }

// PurgeObjectsForTest is PurgeObjects in pages of page entries, in place of
// purgePage.
func PurgeObjectsForTest(ctx context.Context, env *Env, hold BucketHold, page int) error {
	return (&purge{env: env, page: page}).objects(ctx, hold)
}

// ParseErrForTest is the error Init kept of parsing the document, nil when
// the document was not parsed or parsed.
func (o *PutObjectRetention) ParseErrForTest() error { return o.parseErr }

// ParseErrForTest is the error Init kept of parsing the document, nil when
// the document was not parsed or parsed.
func (o *PutObjectLegalHold) ParseErrForTest() error { return o.parseErr }

// ChooseACLForTest is the ACL Execute gives the object.
func (o *PostObject) ChooseACLForTest(ctx context.Context, r *Request) (acl.Policy, error) {
	err := o.chooseACL(ctx, r)
	return o.acl, err
}

// AttrsForTest, TagsForTest and BoundsForTest are what Init took from the form
// for the write: the attributes, the tag set, and the policy's bounds on the
// file's length.
func (o *PostObject) AttrsForTest() map[string][]byte { return o.attrs }

// TagsForTest is documented with AttrsForTest.
func (o *PostObject) TagsForTest() *tags.Set { return o.tags }

// BoundsForTest is documented with AttrsForTest.
func (o *PostObject) BoundsForTest() (minLen, maxLen int64) { return o.minLen, o.maxLen }

// FileForTest is the form's file as Execute hands it to the store.
func (o *PostObject) FileForTest() io.Reader { return o.file() }

// GuardRemovalForTest is guardRemoval.
var GuardRemovalForTest = guardRemoval

// SetBucketMetadataPage lowers the page of the listing of every bucket.
func SetBucketMetadataPage(n int) { bucketMetadataPage = n }
