//go:build v25

package driver

// V25 adversarial harness export, on a tree with V25's linkEntry: the
// CompleteMultipartUpload retry's link of a version, without its condition,
// as linkRecorded sends it at that tree. Copied beside the driver's specs by
// hack/olhsched/run.sh, which its README documents.

import (
	"context"
	"errors"

	"github.com/jhoblitt/rgw-go/internal/meta"
	"github.com/jhoblitt/rgw-go/internal/op"
)

// V25RetryLinkForTest links key's version as the retry links an unlinked
// recorded version: its data entry read and waited on (linkEntry), the link
// comparing it, a refused link read again within the wait.
func (s *Store) V25RetryLinkForTest(ctx context.Context, rec *op.BucketRecord, key meta.ObjKey) error {
	idx := s.newOLHIndex(rec, key)
	var w removalWait
	for {
		entry, err := s.linkEntry(ctx, idx, key, &w)
		if err != nil {
			return err
		}
		err = s.setOLH(ctx, rec, key, olhLink{KeepVersion: true, SkipUpdate: true, Entry: entry})
		if !errors.Is(err, errRelinkMoved) || w.backoffs >= olhCondBackoffs {
			return err
		}
		w.backoffs++
	}
}

// V25Tree reports whether the tree has V25's linkEntry.
const V25Tree = true
