//go:build integration

package op_test

import (
	"context"
	"slices"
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

// stateRead is one StatObject that a deleteWatch passed on, or one
// StatForRemoval, and its answer.
type stateRead struct {
	forRemoval bool
	rec        *op.BucketRecord
	key        meta.ObjKey
	st         *op.ObjectState
	err        error
}

// olhUpdate is one UpdateOLH that a deleteWatch passed on, and its answer.
type olhUpdate struct {
	rec *op.BucketRecord
	key meta.ObjKey
	err error
}

// deleteWatch passes a delete's calls on to the store and keeps what they
// said. beforeRead and beforeRemoval, when set, run ahead of the call they are
// given the number of, from 0, so that another request lands there, and
// beforeUpdate ahead of each UpdateOLH.
type deleteWatch struct {
	op.ObjectStore
	beforeRead, beforeRemoval func(ctx context.Context, n int)
	beforeUpdate              func(ctx context.Context, key meta.ObjKey)

	mu         sync.Mutex
	begun      []op.DeleteParams
	underWay   int
	mostAtOnce int
	reads      []stateRead
	removals   []removal
	updates    []olhUpdate
	log        []string
}

func (w *deleteWatch) read(ctx context.Context, rec *op.BucketRecord, key meta.ObjKey, forRemoval bool,
	stat func(context.Context, *op.BucketRecord, meta.ObjKey) (*op.ObjectState, error),
) (*op.ObjectState, error) {
	if w.beforeRead != nil {
		w.beforeRead(ctx, len(w.states()))
	}
	st, err := stat(ctx, rec, key)
	w.mu.Lock()
	defer w.mu.Unlock()
	w.reads = append(w.reads, stateRead{forRemoval, rec, key, st, err})
	return st, err
}

func (w *deleteWatch) StatObject(ctx context.Context, rec *op.BucketRecord, key meta.ObjKey) (*op.ObjectState, error) {
	return w.read(ctx, rec, key, false, w.ObjectStore.StatObject)
}

func (w *deleteWatch) StatForRemoval(ctx context.Context, rec *op.BucketRecord, key meta.ObjKey) (*op.ObjectState, error) {
	return w.read(ctx, rec, key, true, w.ObjectStore.StatForRemoval)
}

func (w *deleteWatch) DeleteObject(ctx context.Context, rec *op.BucketRecord, key meta.ObjKey, p op.DeleteParams) (*op.DeleteObjectResult, error) {
	w.mu.Lock()
	n := len(w.begun)
	w.begun = append(w.begun, p)
	w.underWay++
	w.mostAtOnce = max(w.mostAtOnce, w.underWay)
	w.mu.Unlock()
	if w.beforeRemoval != nil {
		w.beforeRemoval(ctx, n)
	}
	res, err := w.ObjectStore.DeleteObject(ctx, rec, key, p)
	w.mu.Lock()
	defer w.mu.Unlock()
	w.underWay--
	w.removals = append(w.removals, removal{rec, key, p, res, err})
	w.log = append(w.log, "delete "+key.Name+"@"+key.Instance)
	return res, err
}

func (w *deleteWatch) UpdateOLH(ctx context.Context, rec *op.BucketRecord, key meta.ObjKey) error {
	w.mu.Lock()
	w.log = append(w.log, "update "+key.Name+"@"+key.Instance)
	w.mu.Unlock()
	if w.beforeUpdate != nil {
		w.beforeUpdate(ctx, key)
	}
	err := w.ObjectStore.UpdateOLH(ctx, rec, key)
	w.mu.Lock()
	defer w.mu.Unlock()
	w.updates = append(w.updates, olhUpdate{rec, key, err})
	return err
}

// asked are the reads so far.
func (w *deleteWatch) asked() []stateRead {
	w.mu.Lock()
	defer w.mu.Unlock()
	return slices.Clone(w.reads)
}

// states are what the reads so far returned.
func (w *deleteWatch) states() []*op.ObjectState {
	var sts []*op.ObjectState
	for _, r := range w.asked() {
		sts = append(sts, r.st)
	}
	return sts
}

// started are the params of the removals so far, those under way with them.
func (w *deleteWatch) started() []op.DeleteParams {
	w.mu.Lock()
	defer w.mu.Unlock()
	return slices.Clone(w.begun)
}

// overlap is how many removals were under way at once, at the most.
func (w *deleteWatch) overlap() int {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.mostAtOnce
}

// updated are the UpdateOLHs so far.
func (w *deleteWatch) updated() []olhUpdate {
	w.mu.Lock()
	defer w.mu.Unlock()
	return slices.Clone(w.updates)
}

// events are the removals, each as it returned, and the UpdateOLHs, each as it
// was asked for, by the key's name and instance.
func (w *deleteWatch) events() []string {
	w.mu.Lock()
	defer w.mu.Unlock()
	return slices.Clone(w.log)
}

// onCall runs fn ahead of call n alone.
func onCall(n int, fn func(ctx context.Context)) func(context.Context, int) {
	return func(ctx context.Context, i int) {
		if i == n {
			fn(ctx)
		}
	}
}

// removed are the removals so far.
func (w *deleteWatch) removed() []removal {
	w.mu.Lock()
	defer w.mu.Unlock()
	return slices.Clone(w.removals)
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
