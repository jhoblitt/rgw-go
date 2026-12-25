//go:build integration

package op_test

import (
	"context"
	"sync"

	"github.com/jhoblitt/rgw-go/internal/meta"
	"github.com/jhoblitt/rgw-go/internal/op"
)

// removal is one DeleteObject that a deleteWatch passed on, and its answer.
type removal struct {
	rec *op.BucketRecord
	key meta.ObjKey
	p   op.DeleteParams
	res *op.DeleteObjectResult
	err error
}

// deleteWatch passes a delete's calls on to the store and keeps what they
// said. beforeRead and beforeRemoval, when set, run ahead of the call they are
// given the number of, from 0, so that another request lands there.
type deleteWatch struct {
	op.ObjectStore
	beforeRead, beforeRemoval func(ctx context.Context, n int)

	mu       sync.Mutex
	begun    int
	reads    []*op.ObjectState
	removals []removal
}

func (w *deleteWatch) read(ctx context.Context, rec *op.BucketRecord, key meta.ObjKey,
	stat func(context.Context, *op.BucketRecord, meta.ObjKey) (*op.ObjectState, error),
) (*op.ObjectState, error) {
	if w.beforeRead != nil {
		w.beforeRead(ctx, len(w.states()))
	}
	st, err := stat(ctx, rec, key)
	w.mu.Lock()
	defer w.mu.Unlock()
	w.reads = append(w.reads, st)
	return st, err
}

func (w *deleteWatch) StatObject(ctx context.Context, rec *op.BucketRecord, key meta.ObjKey) (*op.ObjectState, error) {
	return w.read(ctx, rec, key, w.ObjectStore.StatObject)
}

func (w *deleteWatch) StatForRemoval(ctx context.Context, rec *op.BucketRecord, key meta.ObjKey) (*op.ObjectState, error) {
	return w.read(ctx, rec, key, w.ObjectStore.StatForRemoval)
}

func (w *deleteWatch) DeleteObject(ctx context.Context, rec *op.BucketRecord, key meta.ObjKey, p op.DeleteParams) (*op.DeleteObjectResult, error) {
	w.mu.Lock()
	n := w.begun
	w.begun++
	w.mu.Unlock()
	if w.beforeRemoval != nil {
		w.beforeRemoval(ctx, n)
	}
	res, err := w.ObjectStore.DeleteObject(ctx, rec, key, p)
	w.mu.Lock()
	defer w.mu.Unlock()
	w.removals = append(w.removals, removal{rec, key, p, res, err})
	return res, err
}

// states are what the reads so far returned.
func (w *deleteWatch) states() []*op.ObjectState {
	w.mu.Lock()
	defer w.mu.Unlock()
	return append([]*op.ObjectState(nil), w.reads...)
}

// removed are the removals so far.
func (w *deleteWatch) removed() []removal {
	w.mu.Lock()
	defer w.mu.Unlock()
	return append([]removal(nil), w.removals...)
}

// completeWatch passes a completion on to the store and keeps what it was
// given.
type completeWatch struct {
	op.MultipartStore
	up    *op.Upload
	parts []op.CompletePart
}

func (w *completeWatch) Complete(ctx context.Context, up *op.Upload, parts []op.CompletePart) (*op.PutResult, error) {
	given := *up
	w.up, w.parts = &given, parts
	return w.MultipartStore.Complete(ctx, up, parts)
}

// quotaCheck is one CheckQuota.
type quotaCheck struct {
	bucket      string
	owner       meta.Owner
	bytes, objs int64
}

// quotaWatch passes each quota check on to the store and keeps it.
type quotaWatch struct {
	op.StatsStore
	checks []quotaCheck
}

func (w *quotaWatch) CheckQuota(ctx context.Context, rec *op.BucketRecord, owner meta.Owner, addBytes, addObjs int64) error {
	w.checks = append(w.checks, quotaCheck{rec.Info.Bucket.Name, owner, addBytes, addObjs})
	return w.StatsStore.CheckQuota(ctx, rec, owner, addBytes, addObjs)
}

// bucketReads passes each GetBucket on to the store and keeps the names asked
// for and the records answered.
type bucketReads struct {
	op.BucketStore
	names []string
	recs  []*op.BucketRecord
}

func (w *bucketReads) GetBucket(ctx context.Context, tenant, name string) (*op.BucketRecord, error) {
	rec, err := w.BucketStore.GetBucket(ctx, tenant, name)
	w.names, w.recs = append(w.names, tenant+"/"+name), append(w.recs, rec)
	return rec, err
}
