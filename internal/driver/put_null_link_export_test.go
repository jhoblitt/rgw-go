package driver

import (
	"context"

	"github.com/jhoblitt/rgw-go/internal/meta"
	"github.com/jhoblitt/rgw-go/internal/op"
)

// Exports for the specs of the first link of a write of the null version
// (put_null_link_test.go).

// RecordedCompletionHeldForTest is recordedCompletionHeld of key's head as it
// reads it, the test a reader of a record makes before it fences a head, for
// the external specs.
func (s *Store) RecordedCompletionHeldForTest(ctx context.Context, rec *op.BucketRecord, key meta.ObjKey) (bool, error) {
	st, err := s.readOLHHead(ctx, rec, key)
	if err != nil {
		return false, err
	}
	return s.recordedCompletionHeld(ctx, rec, key, st)
}

// SetRecordedUploadsPageForTest sets the page recordedCompletionHeld's
// listing of a key's uploads takes, so that a spec can reach the pages past
// the first with a handful of uploads rather than a thousand, and returns the
// page it replaced. The specs that set it are serial, as every spec of the
// driver suite is.
func SetRecordedUploadsPageForTest(n int) (restore int) {
	restore, recordedUploadsPage = recordedUploadsPage, n
	return restore
}
