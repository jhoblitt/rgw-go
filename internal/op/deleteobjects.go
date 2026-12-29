package op

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"net/http"
	"runtime/debug"
	"slices"
	"sync"
	"time"
	"unicode/utf8"

	"golang.org/x/sync/errgroup"

	"github.com/jhoblitt/rgw-go/internal/acl"
	"github.com/jhoblitt/rgw-go/internal/denc"
	"github.com/jhoblitt/rgw-go/internal/meta"
	"github.com/jhoblitt/rgw-go/internal/policy"
)

// The defaults RGWDeleteMultiObj uses: rgw_max_put_param_size's, for a
// configuration that cannot be read, and DELETE_MULTI_OBJ_MAX_NUM, for a
// negative rgw_delete_multi_obj_max_num
// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/rgw_op.cc#L7040-L7044 at v19.2.6,
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_op.cc#L7954-L7958 at v20.2.4).
const (
	defaultMaxPutParamSize = 1 << 20
	deleteMultiObjMaxNum   = 1000
)

// DeleteResult is one key's outcome of a DeleteObjects: what
// send_partial_response renders
// (https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_rest_s3.cc#L4303-L4359 at v19.2.7,
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_rest_s3.cc#L4821-L4871 at v20.2.4).
type DeleteResult struct {
	// Key is the requested key; its Instance renders as VersionId.
	Key meta.ObjKey
	// Err is nil for success.
	Err error
	// DeleteMarker and MarkerVersionID are del_op->result as
	// send_partial_response takes it: whether the version the delete wrote
	// or removed is a delete marker, and that version's id. Both stay unset
	// for a failure, an unversioned delete, the removal of a version that is
	// no marker and a missing key.
	DeleteMarker    bool
	MarkerVersionID string
}

// DeleteObjectsEntry is one <Object> of the request (RGWMultiDelObject).
type DeleteObjectsEntry struct {
	// Key is the entry's Key, with its VersionId as Instance.
	Key meta.ObjKey
	// IfMatch, IfMatchSize and IfMatchLastModified are the entry's ETag,
	// Size and LastModifiedTime, which v20.2.4 reads and rgw-go applies on
	// both releases; nil, nil and zero when absent. An ETag element present
	// and empty is a condition, which fails
	// (https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_multi_del.cc#L38-L40 at v20.2.4).
	IfMatch             *string
	IfMatchSize         *uint64
	IfMatchLastModified time.Time
}

// DeleteObjects is RGWDeleteMultiObj
// (https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_op.cc#L6764-L7119 at v19.2.7,
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_op.cc#L7697-L8020 at v20.2.4).
// Init reads the body; Execute parses it through Parse and makes the
// whole-request checks, then calls Begin once and hands each key's outcome
// to Result as the key completes, as radosgw streams its response. A check
// that fails before the first key goes to Status instead.
type DeleteObjects struct {
	// Parse is the protocol's parser for the body (RGWMultiDelXMLParser,
	// rgw_multi_del.cc), called where execute parses; its error is sent
	// through Status.
	Parse func(body []byte) ([]DeleteObjectsEntry, error)
	// Status is send_status: called instead of Begin when Execute fails
	// before the first key, to send that error's status line and nothing
	// else.
	Status func(err error)
	// Begin is begin_response: called once, after the whole-request checks,
	// to send the status, the headers and the DeleteResult open tag, while the
	// first keys are deleted. An error from it is Execute's once every key is
	// done, and no Result is called. It stops no key, as in radosgw, whose
	// flush drops the error
	// (https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_rest.cc#L316-L324 at v19.2.7 and v20.2.4);
	// the end of the request's context does. A panic of Begin or Result is
	// Execute's once every key is done.
	Begin func() error
	// Result is send_partial_response: called once per key, in completion
	// order, after Begin and never concurrently. A client slow to take what
	// Begin and Result write holds up no key.
	Result func(DeleteResult)
	// BypassHeader is x-amz-bypass-governance-retention as
	// BypassGovernanceHeader reads it, bypass_governance_mode.
	BypassHeader bool

	body []byte
	// stored is the bucket's record that its keys read again.
	stored storedBucket
	// updateGrace, when not zero, replaces skippedUpdateGrace.
	updateGrace time.Duration
}

var _ Op = (*DeleteObjects)(nil)

// Name is RGWDeleteMultiObj::name.
func (o *DeleteObjects) Name() string { return "multi_object_delete" }

// Action is the action of the request's keys without a version; each key
// is authorized on its own.
func (o *DeleteObjects) Action() policy.Action { return policy.S3DeleteObject }

// OpMask is RGW_OP_TYPE_DELETE.
func (o *DeleteObjects) OpMask() uint32 { return OpTypeDelete }

// Init is init_permissions, then get_params during init_processing
// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/rgw_op.cc#L6758-L6766 at v19.2.6,
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_op.cc#L7697-L7705 at v20.2.4;
// https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/rgw_rest.cc#L1660-L1674 at v19.2.6):
// the bucket, NoSuchBucket before the body is touched, then the whole
// body as ReadParamBody reads it under rgw_max_put_param_size.
// get_params asks read_all_input for no chunked input, which it
// ignores, so a chunked body is read too.
func (o *DeleteObjects) Init(ctx context.Context, r *Request) error {
	err := loadBucket(ctx, r)
	if err != nil {
		return err
	}
	o.body, err = ReadParamBody(r, confSize(r, "rgw_max_put_param_size", defaultMaxPutParamSize))
	return err
}

// VerifyPermission makes the refusals radosgw makes on the request's bucket
// in init_permissions, before verify_permission: a suspended bucket, a bucket
// policy that does not parse, an ACL that does not decode. Those come marked
// from the authorizer's bucket check, which this one call makes. Any other
// refusal is none here: RGWDeleteMultiObj::verify_permission authorizes
// nothing
// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/rgw_op.cc#L6768-L6780 at v19.2.6,
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_op.cc#L7707-L7719 at v20.2.4),
// and each key is authorized as it is deleted. The governance bypass, which
// radosgw evaluates here once on the bucket's ARN, is evaluated for each key
// on its own ARN (deleteOne).
func (o *DeleteObjects) VerifyPermission(ctx context.Context, r *Request) error {
	if err := VerifyBucketPermission(ctx, r, policy.S3DeleteObject, acl.PermFor(policy.S3DeleteObject)); IsBeforeVerify(err) {
		return err
	}
	return nil
}

// Execute is RGWDeleteMultiObj::execute
// (https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_op.cc#L7019-L7119 at v19.2.7,
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_op.cc#L7921-L8014 at v20.2.4):
// the whole-request checks, each answered with send_status alone (goto
// error at v19.2.7; v20.2.4 returns and its send_response calls
// send_status,
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_op.cc#L8016-L8020),
// then the keys, begin_response beside the first of them, at most max(1,
// rgw_multi_obj_del_max_aio) of them in flight, as handle_objects deletes
// them
// (https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_op.cc#L7008-L7017 at v19.2.7,
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_op.cc#L7910-L7919 at v20.2.4).
// On a bucket whose versioning was ever enabled, bucket->versioned(), the
// keys go by name, as handle_versioned_objects groups them
// (https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_op.cc#L6924-L6979 at v19.2.7,
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_op.cc#L7857-L7892 at v20.2.4):
// every delete of a name but its last skips the key's OLH update, and the
// last of each name starts once every other delete has returned, so that
// its update replays the deletes of its name before it, one update a name
// where each delete would make its own. A last delete that makes no update,
// of a name an earlier delete of which passed its key's checks, is followed
// by the name's own (updateSkipped). Any other bucket's keys go in the
// request's order.
//
// One name's deletes run one after another, where radosgw's run side by side
// (docs/differences.md, "DeleteObjects deletes the versions of one key one at
// a time"). A delete that names a version is held to that version's write tag,
// so it skips no update, and deletes that update one OLH at once replay each
// other's log entries: each would cost some seven times its requests at 16 in
// flight.
func (o *DeleteObjects) Execute(ctx context.Context, r *Request) error {
	objects, err := o.checkRequest(r)
	if err != nil {
		r.policies().end()
		o.Status(err)
		return err
	}
	// Begin and Result write the response, and with it the request's byte
	// count, while keys are being deleted, so the keys read this copy of the
	// request, taken before the first of them starts, and never the request
	// itself.
	kr := *r
	kr.TagWarnings = NewWarnLimit(maxKeyErrorLogs)
	var (
		mu     sync.Mutex
		failed keyFailures
	)
	answer := o.startAnswer(ctx, len(objects))
	report := func(res DeleteResult) {
		if res.Err != nil {
			mu.Lock()
			failed.log(ctx, &kr, res)
			mu.Unlock()
		}
		answer.results <- res
	}
	reportUpdate := func(key meta.ObjKey, err error) {
		mu.Lock()
		defer mu.Unlock()
		failed.logUpdate(ctx, &kr, key, err)
	}
	defer func() {
		failed.summarize(ctx, &kr)
		if n := kr.TagWarnings.Refused(); n > 0 {
			slog.WarnContext(ctx, "multi-object delete refused more keys whose tags cannot be read",
				slog.String("bucket", kr.BucketRec.Info.Bucket.Name), slog.Int("unreported", n))
		}
	}()
	func() {
		defer answer.join()
		defer kr.policies().end()
		o.deleteKeys(ctx, &kr, objects, report, reportUpdate)
	}()
	answer.panicked.rethrow()
	return answer.err
}

// deleteKeys deletes the keys as Execute has it, and hands each one's outcome
// to report and the failure of a name's own update to reportUpdate.
func (o *DeleteObjects) deleteKeys(ctx context.Context, r *Request, objects []DeleteObjectsEntry,
	report func(DeleteResult), reportUpdate func(meta.ObjKey, error),
) {
	if !r.BucketRec.Info.Versioned() {
		o.deleteAll(ctx, r, objects, func(e DeleteObjectsEntry) {
			res, _ := o.deleteOne(ctx, r, e, false)
			report(res)
		})
		return
	}
	rest, last := groupByName(objects)
	// skipped holds the names a skipped delete of which passed its key's
	// checks; the last deletes read it unlocked, as none starts before every
	// skipped delete has returned.
	var (
		skipMu  sync.Mutex
		skipped = map[string]bool{}
	)
	skip := func(e DeleteObjectsEntry) {
		res, out := o.deleteOne(ctx, r, e, true)
		if out != deleteRefused {
			skipMu.Lock()
			skipped[e.Key.Name] = true
			skipMu.Unlock()
		}
		report(res)
	}
	forEach(ctx, o.maxAIO(r), rest, func(group []DeleteObjectsEntry) {
		for _, e := range group {
			skip(e)
		}
	})
	uctx, stop := o.updateContext(ctx)
	defer stop()
	o.deleteAll(ctx, r, last, func(e DeleteObjectsEntry) {
		res, out := o.deleteOne(ctx, r, e, false)
		report(res)
		if !skipped[e.Key.Name] || out == deleteDone {
			return
		}
		if err := o.updateSkipped(uctx, r, e.Key); err != nil {
			reportUpdate(e.Key, err)
		}
	})
}

// deleteAnswer is the response of a DeleteObjects as its own goroutine writes
// it, with room for every key's result, so that a client slow to read it holds
// up no key, and no parsed policy with it.
type deleteAnswer struct {
	results chan DeleteResult
	done    chan struct{}
	// err is Begin's, and panicked Begin's or Result's, which done is closed
	// after.
	err      error
	panicked carriedPanic
}

// startAnswer calls Begin, and then Result with each of up to n results.
func (o *DeleteObjects) startAnswer(ctx context.Context, n int) *deleteAnswer {
	a := &deleteAnswer{results: make(chan DeleteResult, n), done: make(chan struct{})}
	go func() {
		defer close(a.done)
		defer a.panicked.catch(ctx)
		if a.err = o.Begin(); a.err != nil {
			return
		}
		for res := range a.results {
			o.Result(res)
		}
	}()
	return a
}

// join returns once the response holds every result there is, or has failed,
// and nothing writes to it any more. No result may follow it.
func (a *deleteAnswer) join() {
	close(a.results)
	<-a.done
}

// carriedPanic is the first panic of a goroutine that a request started, for
// the request's own goroutine to panic with: the handler recovers there, and a
// panic left to any other goroutine ends the process.
type carriedPanic struct {
	mu    sync.Mutex
	found bool
	value any
}

// catch is to be deferred by the goroutine. It logs the stack, which the panic
// loses on its way, but for http.ErrAbortHandler, which reports no fault.
func (p *carriedPanic) catch(ctx context.Context) {
	v := recover()
	if v == nil {
		return
	}
	if err, ok := v.(error); !ok || !errors.Is(err, http.ErrAbortHandler) {
		slog.ErrorContext(ctx, "a goroutine of a multi-object delete panicked",
			slog.Any("panic", v), slog.String("stack", string(debug.Stack())))
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if !p.found {
		p.found, p.value = true, v
	}
}

// rethrow panics as the goroutine did, once it has ended.
func (p *carriedPanic) rethrow() {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.found {
		panic(p.value)
	}
}

// deleteAll runs del on each of entries, at most maxAIO at once, as forEach
// does. r is the request as Execute copied it before the keys, which every key
// reads and none writes.
func (o *DeleteObjects) deleteAll(ctx context.Context, r *Request, entries []DeleteObjectsEntry, del func(DeleteObjectsEntry)) {
	forEach(ctx, o.maxAIO(r), entries, del)
}

// forEach runs fn on each of items, at most limit at once, and returns once
// every one has returned, or panics then if one did.
func forEach[T any](ctx context.Context, limit int, items []T, fn func(T)) {
	var (
		g        errgroup.Group
		panicked carriedPanic
	)
	g.SetLimit(limit)
	for _, item := range items {
		g.Go(func() error {
			defer panicked.catch(ctx)
			fn(item)
			return nil
		})
	}
	_ = g.Wait() //nolint:errcheck // no item returns one
	panicked.rethrow()
}

// updateSkipped runs the OLH update of key's name in r's bucket under ctx,
// the request's update context (updateContext), after the name's last delete
// made none, an earlier delete of the name having passed its key's checks and
// skipped its own update, as Ceph main's dispatch runs Object::update_olh
// after a name's last delete whatever that delete answered
// (https://github.com/ceph/ceph/blob/v22.0.0/src/rgw/rgw_multi_del.cc#L153-L167),
// where both floors leave those updates pending, a version the request
// reported deleted readable by its id (docs/differences.md, "DeleteObjects
// leaves a key's skipped updates to its last delete"). Its failure changes
// no key's answer, as main's dispatch ignores it; the caller logs it, and the
// pending modifications stay for the name's next update.
func (o *DeleteObjects) updateSkipped(ctx context.Context, r *Request, key meta.ObjKey) error {
	key.Instance = ""
	return r.Env.Objects.UpdateOLH(ctx, r.BucketRec, key)
}

// skippedUpdateGrace bounds the OLH updates a DeleteObjects still runs once
// its client has gone. 30 seconds is the bound the driver gives its other
// detached cleanups, a shard unlock or an index suggestion: a name's update
// takes a head read, at most one index read and a replay of a few ops, so on
// a cluster that answers it needs milliseconds, and past the bound a stuck
// placement group no longer holds the request's slot.
const skippedUpdateGrace = 30 * time.Second

// updateContext is the context a request's OLH updates run under: one that
// ctx's end does not cancel, since the updates finish the request's own
// deletes, but that is canceled o.updateGrace, skippedUpdateGrace unless a
// spec set it, after the later of ctx's end and this call: a ctx that has
// ended already starts the grace here. stop releases it once the updates have
// run.
func (o *DeleteObjects) updateContext(ctx context.Context) (uctx context.Context, stop func()) {
	grace := o.updateGrace
	if grace == 0 {
		grace = skippedUpdateGrace
	}
	uctx, cancel := context.WithCancel(context.WithoutCancel(ctx))
	after := context.AfterFunc(ctx, func() { time.AfterFunc(grace, cancel) })
	return uctx, func() {
		after()
		cancel()
	}
}

// groupByName is handle_versioned_objects' grouping: entries by their key's
// name, the names in the byte order of the std::map that holds them and each
// name's entries in the request's order; rest holds, for each name with more
// than one, every entry but its last, and last the last of each name.
func groupByName(entries []DeleteObjectsEntry) (rest [][]DeleteObjectsEntry, last []DeleteObjectsEntry) {
	byName := map[string][]DeleteObjectsEntry{}
	for _, e := range entries {
		byName[e.Key.Name] = append(byName[e.Key.Name], e)
	}
	for _, name := range slices.Sorted(maps.Keys(byName)) {
		group := byName[name]
		if len(group) > 1 {
			rest = append(rest, group[:len(group)-1])
		}
		last = append(last, group[len(group)-1])
	}
	return rest, last
}

// Complete does nothing: the handler logs usage once the response is written.
func (o *DeleteObjects) Complete(context.Context, *Request) {}

// checkRequest is execute's work before begin_response, in its order
// (https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_op.cc#L7031-L7081 at v19.2.7,
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_op.cc#L7923-L7983 at v20.2.4):
// the body, its parse, Tentacle's refusal of an empty list, the key
// count, and MFA delete.
//
// On a bucket with MFA delete a request any of whose keys names a version
// is ERR_MFA_REQUIRED, 403 AccessDenied, unless its x-amz-mfa verified a
// device of the bucket's owner (OwnerMFAVerified), the check radosgw made
// at v19.2.6 and makes on main. v19.2.7 and v20.2.4 invert it: they refuse a
// request with a key naming no version and pass one whose every key names a
// version (docs/differences.md, "DeleteObjects asks for MFA for the keys that
// name a version"). A request whose x-amz-mfa is present and does not verify
// the owner's device is refused whatever its keys name, as S3's
// DeleteObjects reference says: "If you provide an invalid token, whether
// there are versioned keys in the request or not, the entire Multi-Object
// Delete request will fail"
// (https://docs.aws.amazon.com/AmazonS3/latest/API/API_DeleteObjects.html).
// The check is execute's, so op.Run's admin override never passes it.
func (o *DeleteObjects) checkRequest(r *Request) ([]DeleteObjectsEntry, error) {
	if len(o.body) == 0 {
		// data.c_str() is NULL for an empty bufferlist.
		return nil, fmt.Errorf("%w: an empty body", ErrInvalidArgument)
	}
	objects, err := o.Parse(o.body)
	if err != nil {
		return nil, err
	}
	tentacle := r.Env.Zone.Release() >= denc.Tentacle
	if tentacle && len(objects) == 0 {
		return nil, ErrMalformedXML.WithMessage("Missing required element Object")
	}
	if maxNum := maxDeleteObjects(r); len(objects) > maxNum {
		if tentacle {
			return nil, ErrMalformedXML.WithMessage(fmt.Sprintf("Object count limit %d exceeded", maxNum))
		}
		return nil, fmt.Errorf("%w: %d keys over rgw_delete_multi_obj_max_num %d", ErrMalformedXML, len(objects), maxNum)
	}
	if r.BucketRec.Info.MFAEnabled() && !OwnerMFAVerified(r) {
		if r.MFAPresent {
			return nil, fmt.Errorf("%w: an x-amz-mfa that does not verify the bucket owner's device fails the request", ErrMFARequired)
		}
		for _, e := range objects {
			if e.Key.Instance != "" {
				return nil, fmt.Errorf("%w: deleting version %q of %s needs the bucket owner's verified x-amz-mfa", ErrMFARequired, e.Key.Instance, e.Key.Name)
			}
		}
	}
	return objects, nil
}

// maxDeleteObjects is rgw_delete_multi_obj_max_num as execute holds it, in
// an int: cut to 32 bits, and DELETE_MULTI_OBJ_MAX_NUM when negative.
func maxDeleteObjects(r *Request) int {
	v := int64(deleteMultiObjMaxNum)
	if r.Env.Conf != nil {
		if c, err := r.Env.Conf.Int64("rgw_delete_multi_obj_max_num"); err == nil {
			v = int64(int32(c)) //nolint:gosec // int max_num = conf value
		}
	}
	if v < 0 {
		v = deleteMultiObjMaxNum
	}
	return int(v)
}

// maxAIO is std::max<uint32_t>(1, rgw_multi_obj_del_max_aio): the option cut
// to 32 bits, at least 1. A configuration that cannot be read takes the
// option's default, 16.
func (o *DeleteObjects) maxAIO(r *Request) int {
	v := uint64(16)
	if r.Env.Conf != nil {
		if c, err := r.Env.Conf.Uint64("rgw_multi_obj_del_max_aio"); err == nil {
			v = c
		}
	}
	return int(max(uint32(v), 1)) //nolint:gosec // std::max<uint32_t> narrows the option
}

// deleteOne is handle_individual_object
// (https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_op.cc#L6824-L6921 at v19.2.7,
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_op.cc#L7743-L7855 at v20.2.4):
// the key, its permission, s3:DeleteObjectVersion for a key naming any
// version, the null one included
// (https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_op.cc#L6837-L6847,
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_op.cc#L7765-L7775),
// checked in the request's bucket with the request's public-access block and,
// where a policy names one, the tags of each version the key's delete takes
// away (deleteCheck), as a DeleteObject of the key is, a key whose tags cannot
// be read being refused (docs/differences.md, "DeleteObjects judges each key
// with the key's tags"), and the delete with the entry's conditions and the
// requester as a delete marker's owner, del_op->params.obj_owner being
// s->owner, where a missing key is success. radosgw reads the key's state
// ahead of the delete, failing the key on a read that fails otherwise than
// with ENOENT; the store's delete makes the reads it needs, whose failure
// fails the key alike, and the op reads the key only for its object-lock check
// and to hold the removal to the version whose tags were judged
// (deleteUnderLock), whose refusal is the key's error, rendered as an
// AccessDenied key is. It reports as well how far the delete went.
func (o *DeleteObjects) deleteOne(ctx context.Context, r *Request, e DeleteObjectsEntry, skipOLHUpdate bool) (DeleteResult, deleteOutcome) {
	res := DeleteResult{Key: e.Key}
	if e.Key.Name == "" {
		res.Err = ErrInvalidArgument
		return res, deleteRefused
	}
	a := policy.S3DeleteObject
	if e.Key.Instance != "" {
		a = policy.S3DeleteObjectVersion
	}
	check := deleteCheck{key: e.Key, permit: func(ctx context.Context, r *Request) error {
		if err := VerifyBucketPermissionIn(ctx, r, a, acl.PermFor(a), r.BucketRec, e.Key); err != nil {
			// -EACCES whatever the authorizer's reason, which it has logged.
			return ErrAccessDenied
		}
		return nil
	}}
	if res.Err = check.verify(ctx, r); res.Err != nil {
		return res, deleteRefused
	}
	p := DeleteParams{
		IfMatch: storeCondition(e.IfMatch), IfMatchSize: e.IfMatchSize, IfMatchLastModified: e.IfMatchLastModified,
		SkipOLHUpdate: skipOLHUpdate,
	}
	p.MarkerOwner, p.MarkerOwnerDisplayName = requesterOwner(r)
	d, err := deleteUnderLock(ctx, r, e.Key, p, o.BypassHeader, &check, &o.stored)
	switch {
	case errors.Is(err, ErrNoSuchKey):
		return res, deleteUndone
	case err != nil:
		res.Err = err
		return res, deleteUndone
	case d != nil && d.DeleteMarker:
		res.DeleteMarker, res.MarkerVersionID = true, d.VersionID
	}
	return res, deleteDone
}

// deleteOutcome is how far a key's delete went.
type deleteOutcome int

const (
	// deleteRefused: the key's own checks, its name and its permission,
	// refused it, and nothing reached the store.
	deleteRefused deleteOutcome = iota
	// deleteUndone: the delete passed those checks and made no change, or
	// none known: it failed, or found its version gone. A versioned delete
	// that fails may still have left its modification pending.
	deleteUndone
	// deleteDone: the store's delete succeeded, and made its own OLH update
	// unless it skipped it.
	deleteDone
)

// maxKeyErrorLogs bounds the per-key lines one DeleteObjects logs at error
// level, and the authorizer's warnings of keys whose tags it cannot read
// (Request.TagWarnings), and maxLoggedLen the bytes of a key, a version or a
// cause any of its lines carries: the keys come from the request's body,
// which may run to rgw_max_put_param_size bytes, 1 MiB by default, and so
// hold a thousand keys or a single key of nearly that size, and a key over
// the OSD's object-name limit reaches the store and fails as UnknownError.
const (
	maxKeyErrorLogs = 10
	maxLoggedLen    = 256
)

// keyFailures logs the keys a DeleteObjects reports failed, whose response
// names each by its code alone, and counts them by code, and logs and counts
// the OLH updates it ran after a name's last delete that failed. Its caller
// serializes it.
type keyFailures struct {
	errorLines int
	byCode     map[string]int
	updates    int
}

// log logs res, a failed key's outcome in r's bucket: the first
// maxKeyErrorLogs InternalErrors and UnknownErrors at error level, as
// WriteError logs a request's failure, and every other at debug, its key,
// version and cause cut to maxLoggedLen bytes beside their lengths.
func (f *keyFailures) log(ctx context.Context, r *Request, res DeleteResult) {
	e := AsError(res.Err)
	if f.byCode == nil {
		f.byCode = map[string]int{}
	}
	f.byCode[e.Code]++
	level := slog.LevelDebug
	if (errors.Is(e, ErrInternalError) || errors.Is(e, ErrUnknown)) && f.errorLines < maxKeyErrorLogs {
		level = slog.LevelError
		f.errorLines++
	}
	cause := res.Err.Error()
	slog.Log(ctx, level, "multi-object delete failed for a key",
		slog.String("bucket", r.BucketRec.Info.Bucket.Name),
		slog.String("key", clipForLog(res.Key.Name)), slog.Int("key_len", len(res.Key.Name)),
		slog.String("instance", clipForLog(res.Key.Instance)), slog.Int("instance_len", len(res.Key.Instance)),
		slog.String("code", e.Code),
		slog.String("error", clipForLog(cause)), slog.Int("error_len", len(cause)))
}

// logUpdate logs err, the failure of the OLH update run for key's name in
// r's bucket after its last delete: at error level, as Ceph main logs
// "failed to apply pending olh log" at level 0
// (https://github.com/ceph/ceph/blob/v22.0.0/src/rgw/driver/rados/rgw_sal_rados.cc#L3218-L3221),
// within the request's first maxKeyErrorLogs error lines, and past them at
// debug, the key and the cause cut as log's are. The versions the request
// reported deleted under that name may stay readable by their ids until the
// name's next update.
func (f *keyFailures) logUpdate(ctx context.Context, r *Request, key meta.ObjKey, err error) {
	f.updates++
	level := slog.LevelDebug
	if f.errorLines < maxKeyErrorLogs {
		level = slog.LevelError
		f.errorLines++
	}
	cause := err.Error()
	slog.Log(ctx, level, "multi-object delete failed to update a key's olh after its last delete",
		slog.String("bucket", r.BucketRec.Info.Bucket.Name),
		slog.String("key", clipForLog(key.Name)), slog.Int("key_len", len(key.Name)),
		slog.String("error", clipForLog(cause)), slog.Int("error_len", len(cause)))
}

// summarize logs, once every key has completed, how many keys of r failed
// by code and how many OLH updates failed, when any did: at error level when
// an InternalError or UnknownError is among the keys or an update failed, and
// otherwise at debug.
func (f *keyFailures) summarize(ctx context.Context, r *Request) {
	if len(f.byCode) == 0 && f.updates == 0 {
		return
	}
	level := slog.LevelDebug
	if f.byCode[ErrInternalError.Code] > 0 || f.byCode[ErrUnknown.Code] > 0 || f.updates > 0 {
		level = slog.LevelError
	}
	slog.Log(ctx, level, "multi-object delete failed for some keys",
		slog.String("bucket", r.BucketRec.Info.Bucket.Name), slog.Any("failed_by_code", f.byCode),
		slog.Int("failed_olh_updates", f.updates))
}

// clipForLog is s cut to at most maxLoggedLen bytes, at the start of a rune.
func clipForLog(s string) string {
	if len(s) <= maxLoggedLen {
		return s
	}
	n := maxLoggedLen
	for n > 0 && !utf8.RuneStart(s[n]) {
		n--
	}
	return s[:n]
}
