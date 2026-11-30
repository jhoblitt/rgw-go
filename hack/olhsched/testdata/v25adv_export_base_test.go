//go:build !v25

package driver

// V25 adversarial harness export, on a tree before V25: the retry's link
// compares nothing, as linkRecorded sends it there. Copied beside the
// driver's specs by hack/olhsched/run.sh, which its README documents.

import (
	"context"

	"github.com/jhoblitt/rgw-go/internal/meta"
	"github.com/jhoblitt/rgw-go/internal/op"
)

// V25RetryLinkForTest links key's version as the retry links an unlinked
// recorded version before V25: no read of its entry, no compare.
func (s *Store) V25RetryLinkForTest(ctx context.Context, rec *op.BucketRecord, key meta.ObjKey) error {
	return s.setOLH(ctx, rec, key, olhLink{KeepVersion: true, SkipUpdate: true})
}

// V25Tree reports whether the tree has V25's linkEntry.
const V25Tree = false
