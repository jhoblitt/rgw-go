package op_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jhoblitt/rgw-go/internal/acl"
	"github.com/jhoblitt/rgw-go/internal/meta"
	"github.com/jhoblitt/rgw-go/internal/op"
	"github.com/jhoblitt/rgw-go/internal/op/opfakes"
	"github.com/jhoblitt/rgw-go/internal/policy"
	"github.com/jhoblitt/rgw-go/internal/testutil/storeless"
)

// multiDelete records what a DeleteObjects hands its handler.
type multiDelete struct {
	mu       sync.Mutex
	events   []string
	statuses []error
	results  []op.DeleteResult
	parsed   int
}

func (m *multiDelete) record(event string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.events = append(m.events, event)
}

// storeEvents are the events but those of the response, which is written beside
// the keys.
func (m *multiDelete) storeEvents() []string {
	m.mu.Lock()
	defer m.mu.Unlock()
	return slices.DeleteFunc(slices.Clone(m.events), func(e string) bool {
		return e == "begin" || e == "result" || strings.HasPrefix(e, "parse ")
	})
}

// reported is how many results the response holds.
func (m *multiDelete) reported() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return len(m.results)
}

// op returns a DeleteObjects whose Parse returns entries and err.
func (m *multiDelete) op(entries []op.DeleteObjectsEntry, err error) *op.DeleteObjects {
	return &op.DeleteObjects{
		Parse: func(body []byte) ([]op.DeleteObjectsEntry, error) {
			m.mu.Lock()
			m.parsed++
			m.mu.Unlock()
			m.record("parse " + string(body))
			return entries, err
		},
		Status: func(err error) {
			m.mu.Lock()
			m.statuses = append(m.statuses, err)
			m.mu.Unlock()
			m.record("status")
		},
		Begin: func() error {
			m.record("begin")
			return nil
		},
		Result: func(res op.DeleteResult) {
			m.mu.Lock()
			m.results = append(m.results, res)
			m.mu.Unlock()
			m.record("result")
		},
	}
}

func entriesOf(names ...string) []op.DeleteObjectsEntry {
	es := make([]op.DeleteObjectsEntry, len(names))
	for i, n := range names {
		es[i] = op.DeleteObjectsEntry{Key: meta.ObjKey{Name: n}}
	}
	return es
}

// multiReq is alice's POST ?delete on plain carrying body with a
// Content-Length header.
func (f *writeFixture) multiReq(body string) *op.Request {
	r := f.req(http.MethodPost, "plain", "")
	r.Body = strings.NewReader(body)
	r.ContentLength = int64(len(body))
	r.Header.Set("Content-Length", strconv.Itoa(len(body)))
	return r
}

// errByKey is each result's error keyed by its key's name.
func errByKey(results []op.DeleteResult) map[string]error {
	m := map[string]error{}
	for _, res := range results {
		m[res.Key.Name] = res.Err
	}
	return m
}

var _ = Describe("DeleteObjects", func() {
	var (
		f *writeFixture
		m *multiDelete
	)
	BeforeEach(func() { f, m = newFakeFixture(), &multiDelete{} })

	It("is radosgw's multi_object_delete, a delete", storeless.Spec, func() {
		o := &op.DeleteObjects{}
		Expect(o.Name()).To(Equal("multi_object_delete"))
		Expect(o.Action()).To(Equal(policy.S3DeleteObject))
		Expect(o.OpMask()).To(Equal(op.OpTypeDelete))
	})
	It("keeps at most rgw_multi_obj_del_max_aio deletes in flight", func(ctx SpecContext) {
		f.conf["rgw_multi_obj_del_max_aio"] = "3"
		stub := &opfakes.FakeObjectStore{}
		var inFlight, maxInFlight atomic.Int32
		stub.DeleteObjectStub = func(context.Context, *op.BucketRecord, meta.ObjKey, op.DeleteParams) (*op.DeleteObjectResult, error) {
			n := inFlight.Add(1)
			for {
				cur := maxInFlight.Load()
				if n <= cur || maxInFlight.CompareAndSwap(cur, n) {
					break
				}
			}
			time.Sleep(5 * time.Millisecond) // holds the delete open so the overlap is seen
			inFlight.Add(-1)
			return &op.DeleteObjectResult{}, nil
		}
		f.env.Objects = stub
		Expect(op.Run(ctx, m.op(entriesOf("k0", "k1", "k2", "k3", "k4", "k5", "k6", "k7"), nil), f.multiReq("x"))).To(Succeed())
		Expect(stub.DeleteObjectCallCount()).To(Equal(8))
		Expect(maxInFlight.Load()).To(BeNumerically("<=", 3))
		Expect(maxInFlight.Load()).To(BeNumerically(">", 1), "the deletes overlap")
	})
	It("reports a lost race and any other failure as that key's error", func(ctx SpecContext) {
		stub := &opfakes.FakeObjectStore{}
		stub.DeleteObjectStub = func(_ context.Context, _ *op.BucketRecord, key meta.ObjKey, _ op.DeleteParams) (*op.DeleteObjectResult, error) {
			switch key.Name {
			case "race":
				return nil, op.ErrConcurrentModification
			case "gone":
				return nil, fmt.Errorf("object gone: %w", op.ErrNoSuchKey)
			}
			return nil, errors.New("boom")
		}
		f.env.Objects = stub
		Expect(op.Run(ctx, m.op(entriesOf("race", "gone", "boom"), nil), f.multiReq("x"))).To(Succeed())
		got := errByKey(m.results)
		Expect(got["race"]).To(MatchError(op.ErrConcurrentModification))
		Expect(got["gone"]).NotTo(HaveOccurred())
		Expect(got["boom"]).To(MatchError("boom"))
	})
	// The response names a failed key's code alone, so the log is where its
	// cause goes: at the level WriteError logs a request's failure at, for at
	// most a bounded number of keys a request, with what the client sent
	// bounded too.
	Describe("the log of the keys it reports failed", func() {
		const (
			keyMsg     = "multi-object delete failed for a key"
			summaryMsg = "multi-object delete failed for some keys"
		)
		// records is the JSON records logs holds whose message is msg.
		records := func(logs fmt.Stringer, msg string) []map[string]any {
			GinkgoHelper()
			var out []map[string]any
			for line := range strings.Lines(logs.String()) {
				var rec map[string]any
				Expect(json.Unmarshal([]byte(line), &rec)).To(Succeed(), "%q", line)
				if rec["msg"] == msg {
					out = append(out, rec)
				}
			}
			return out
		}
		// failWith makes the store fail each key the way errFor says, nil
		// for a delete that succeeds.
		failWith := func(errFor func(key meta.ObjKey) error) {
			stub := &opfakes.FakeObjectStore{}
			stub.DeleteObjectStub = func(_ context.Context, _ *op.BucketRecord, key meta.ObjKey, _ op.DeleteParams) (*op.DeleteObjectResult, error) {
				if err := errFor(key); err != nil {
					return nil, err
				}
				return &op.DeleteObjectResult{}, nil
			}
			f.env.Objects = stub
		}

		It("names the bucket, the key, its version, the code and the cause of each, and counts them by code", func(ctx SpecContext) {
			logs := captureDebugLogs()
			failWith(func(key meta.ObjKey) error {
				switch key.Name {
				case "boom":
					return errors.New("the OSD went away")
				case "stale":
					return fmt.Errorf("the ETag differs: %w", op.ErrPreconditionFailed)
				case "gone":
					return fmt.Errorf("object gone: %w", op.ErrNoSuchKey)
				}
				return nil
			})
			es := entriesOf("boom", "stale", "gone", "fine", "")
			es[0].Key.Instance = "v1"
			Expect(op.Run(ctx, m.op(es, nil), f.multiReq("x"))).To(Succeed())
			Expect(records(logs, keyMsg)).To(ConsistOf(
				SatisfyAll(
					HaveKeyWithValue("level", "ERROR"),
					HaveKeyWithValue("bucket", "plain"),
					HaveKeyWithValue("key", "boom"),
					HaveKeyWithValue("key_len", BeEquivalentTo(4)),
					HaveKeyWithValue("instance", "v1"),
					HaveKeyWithValue("code", "InternalError"),
					HaveKeyWithValue("error", "the OSD went away"),
					HaveKeyWithValue("error_len", BeEquivalentTo(len("the OSD went away"))),
				),
				SatisfyAll(
					HaveKeyWithValue("level", "DEBUG"),
					HaveKeyWithValue("key", "stale"),
					HaveKeyWithValue("instance", ""),
					HaveKeyWithValue("code", "PreconditionFailed"),
					HaveKeyWithValue("error", ContainSubstring("the ETag differs")),
				),
				SatisfyAll(
					HaveKeyWithValue("level", "DEBUG"),
					HaveKeyWithValue("key", ""),
					HaveKeyWithValue("code", "InvalidArgument"),
				),
			), "a key answered Deleted logs nothing")
			Expect(records(logs, summaryMsg)).To(ConsistOf(SatisfyAll(
				HaveKeyWithValue("level", "ERROR"),
				HaveKeyWithValue("bucket", "plain"),
				HaveKeyWithValue("failed_by_code", Equal(map[string]any{
					"InternalError": float64(1), "PreconditionFailed": float64(1), "InvalidArgument": float64(1),
				})),
			)))
		})

		It("logs at most the first few InternalErrors and UnknownErrors of a request at error level and the rest at debug", func(ctx SpecContext) {
			logs := captureDebugLogs()
			failWith(func(key meta.ObjKey) error {
				if strings.HasPrefix(key.Name, "unknown") {
					return fmt.Errorf("a name too long: %w", op.ErrUnknown)
				}
				return errors.New("the OSD went away")
			})
			var names []string
			for i := range op.MaxKeyErrorLogsForTest {
				names = append(names, fmt.Sprintf("boom-%d", i), fmt.Sprintf("unknown-%d", i))
			}
			Expect(op.Run(ctx, m.op(entriesOf(names...), nil), f.multiReq("x"))).To(Succeed())
			levels := map[string]int{}
			for _, rec := range records(logs, keyMsg) {
				levels[fmt.Sprint(rec["level"])]++
			}
			Expect(levels).To(Equal(map[string]int{"ERROR": op.MaxKeyErrorLogsForTest, "DEBUG": op.MaxKeyErrorLogsForTest}),
				"every failed key logged once, the first of them at error level")
			Expect(records(logs, summaryMsg)).To(ConsistOf(SatisfyAll(
				HaveKeyWithValue("level", "ERROR"),
				HaveKeyWithValue("failed_by_code", HaveLen(2)),
				HaveKeyWithValue("failed_by_code", HaveKeyWithValue("InternalError", BeEquivalentTo(op.MaxKeyErrorLogsForTest))),
				HaveKeyWithValue("failed_by_code", HaveKeyWithValue("UnknownError", BeEquivalentTo(op.MaxKeyErrorLogsForTest))),
			)))
		})

		It("logs the summary at debug when no key failed with an InternalError or UnknownError", func(ctx SpecContext) {
			logs := captureDebugLogs()
			failWith(func(meta.ObjKey) error { return op.ErrPreconditionFailed })
			Expect(op.Run(ctx, m.op(entriesOf("a", "b"), nil), f.multiReq("x"))).To(Succeed())
			Expect(records(logs, summaryMsg)).To(ConsistOf(SatisfyAll(
				HaveKeyWithValue("level", "DEBUG"),
				HaveKeyWithValue("failed_by_code", HaveKeyWithValue("PreconditionFailed", BeEquivalentTo(2))),
			)))
		})

		It("cuts the key, its version and the cause at a rune's start within the bound, beside their lengths", func(ctx SpecContext) {
			logs := captureDebugLogs()
			long := "a" + strings.Repeat("é", op.MaxLoggedLenForTest)
			failWith(func(key meta.ObjKey) error { return fmt.Errorf("writing %s: the OSD went away", key.Name) })
			es := entriesOf(long)
			es[0].Key.Instance = long
			Expect(op.Run(ctx, m.op(es, nil), f.multiReq("x"))).To(Succeed())
			cause := "writing " + long + ": the OSD went away"
			// Nine bytes of ASCII, "writing a", then two-byte runes, each
			// starting at an odd offset: the even bound falls inside one in
			// both strings, and the cut leaves that rune out.
			Expect(op.MaxLoggedLenForTest % 2).To(BeZero())
			Expect(records(logs, keyMsg)).To(ConsistOf(SatisfyAll(
				HaveKeyWithValue("key", long[:op.MaxLoggedLenForTest-1]),
				HaveKeyWithValue("key_len", BeEquivalentTo(len(long))),
				HaveKeyWithValue("instance", long[:op.MaxLoggedLenForTest-1]),
				HaveKeyWithValue("instance_len", BeEquivalentTo(len(long))),
				HaveKeyWithValue("error", cause[:op.MaxLoggedLenForTest-1]),
				HaveKeyWithValue("error_len", BeEquivalentTo(len(cause))),
			)))
		})
	})
	Describe("on a versioned bucket", func() {
		var stub *opfakes.FakeObjectStore
		// call is one delete the store saw.
		type call struct {
			key  meta.ObjKey
			skip bool
		}
		var (
			mu    sync.Mutex
			calls []call
		)
		BeforeEach(func() {
			f.rec.Info.Flags = meta.BucketVersioned
			calls = nil
			stub = &opfakes.FakeObjectStore{}
			stub.DeleteObjectStub = func(_ context.Context, _ *op.BucketRecord, key meta.ObjKey, p op.DeleteParams) (*op.DeleteObjectResult, error) {
				mu.Lock()
				defer mu.Unlock()
				calls = append(calls, call{key, p.SkipOLHUpdate})
				return &op.DeleteObjectResult{}, nil
			}
			f.env.Objects = stub
		})
		keys := func(es ...string) []op.DeleteObjectsEntry {
			out := make([]op.DeleteObjectsEntry, len(es))
			for i, e := range es {
				name, instance, _ := strings.Cut(e, "@")
				out[i] = op.DeleteObjectsEntry{Key: meta.ObjKey{Name: name, Instance: instance}}
			}
			return out
		}

		DescribeTable("groups the keys by name, skipping the OLH update of each but the last of its name, and deletes the lasts after the rest",
			func(ctx SpecContext, flags uint32) {
				f.rec.Info.Flags = flags
				f.conf["rgw_multi_obj_del_max_aio"] = "1"
				Expect(op.Run(ctx, m.op(keys("b", "a", "a@v1", "b@v2", "c", "a"), nil), f.multiReq("x"))).To(Succeed())
				Expect(calls).To(Equal([]call{
					{meta.ObjKey{Name: "a"}, true},
					{meta.ObjKey{Name: "a", Instance: "v1"}, true},
					{meta.ObjKey{Name: "b"}, true},
					{meta.ObjKey{Name: "a"}, false},
					{meta.ObjKey{Name: "b", Instance: "v2"}, false},
					{meta.ObjKey{Name: "c"}, false},
				}), "std::map's name order, the request's order within a name")
				Expect(m.results).To(HaveLen(6))
			},
			Entry("versioning enabled", uint32(meta.BucketVersioned)),
			Entry("versioning suspended, which bucket->versioned() counts", uint32(meta.BucketVersioned|meta.BucketVersionsSuspended)),
		)
		It("starts no name's last delete until every other delete has returned, deleting in parallel within each group", func(ctx SpecContext) {
			f.conf["rgw_multi_obj_del_max_aio"] = "4"
			var inFlight, maxInFlight, skipsDone, skipsTotal atomic.Int32
			var early atomic.Bool
			stub.DeleteObjectStub = func(_ context.Context, _ *op.BucketRecord, _ meta.ObjKey, p op.DeleteParams) (*op.DeleteObjectResult, error) {
				n := inFlight.Add(1)
				defer inFlight.Add(-1)
				for {
					cur := maxInFlight.Load()
					if n <= cur || maxInFlight.CompareAndSwap(cur, n) {
						break
					}
				}
				if !p.SkipOLHUpdate && skipsDone.Load() != skipsTotal.Load() {
					early.Store(true)
				}
				time.Sleep(5 * time.Millisecond) // holds the delete open so an overlap would be seen
				if p.SkipOLHUpdate {
					skipsDone.Add(1)
				}
				return &op.DeleteObjectResult{}, nil
			}
			es := keys("k", "k", "k", "k", "k", "j", "j", "j", "j", "i")
			skipsTotal.Store(int32(len(es) - 3))
			Expect(op.Run(ctx, m.op(es, nil), f.multiReq("x"))).To(Succeed())
			Expect(stub.DeleteObjectCallCount()).To(Equal(len(es)))
			Expect(early.Load()).To(BeFalse(), "a last delete started before the skipped ones had all returned")
			Expect(maxInFlight.Load()).To(BeNumerically(">", 1), "the deletes overlap")
			Expect(maxInFlight.Load()).To(BeNumerically("<=", 4))
		})
		// Ceph main runs a name's update after its last delete, whatever that
		// delete answered, once the key's response is sent
		// (https://github.com/ceph/ceph/blob/v22.0.0/src/rgw/rgw_multi_del.cc#L153-L167);
		// both floors run none
		// (https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_op.cc#L6924-L6979 at v19.2.7,
		// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_op.cc#L7857-L7891 at v20.2.4).
		Describe("a name whose last delete makes no update", func() {
			BeforeEach(func() {
				f.conf["rgw_multi_obj_del_max_aio"] = "1"
				stub.UpdateOLHStub = func(_ context.Context, _ *op.BucketRecord, key meta.ObjKey) error {
					m.record("update " + key.Name + "@" + key.Instance)
					return nil
				}
			})
			// lastFails makes the store's delete of each name's last key, the
			// one that does not skip its update, answer err, recording each
			// delete as it returns.
			lastFails := func(err error) {
				stub.DeleteObjectStub = func(_ context.Context, _ *op.BucketRecord, key meta.ObjKey, p op.DeleteParams) (*op.DeleteObjectResult, error) {
					m.record("delete " + key.Name + "@" + key.Instance)
					if !p.SkipOLHUpdate {
						return nil, err
					}
					return &op.DeleteObjectResult{}, nil
				}
			}
			DescribeTable("gets the name's update once its last delete has returned, whose result does not wait for it",
				func(ctx SpecContext, err, reported error) {
					lastFails(err)
					update := stub.UpdateOLHStub
					stub.UpdateOLHStub = func(ctx context.Context, rec *op.BucketRecord, key meta.ObjKey) error {
						defer GinkgoRecover()
						Eventually(m.reported).WithTimeout(time.Minute).Should(Equal(3))
						return update(ctx, rec, key)
					}
					Expect(op.Run(ctx, m.op(keys("k@v3", "k@v1", "k@v2"), nil), f.multiReq("x"))).To(Succeed())
					Expect(m.storeEvents()).To(Equal([]string{"delete k@v3", "delete k@v1", "delete k@v2", "update k@"}),
						"the update names the key's name alone")
					Expect(m.results[2]).To(Equal(op.DeleteResult{Key: meta.ObjKey{Name: "k", Instance: "v2"}, Err: reported}))
				},
				Entry("a version gone, answered Deleted", fmt.Errorf("version gone: %w", op.ErrNoSuchKey), nil),
				Entry("a failed condition", op.ErrPreconditionFailed, op.ErrPreconditionFailed),
			)
			It("gets the name's update after a store failure, whose key keeps its error though the update fails too", func(ctx SpecContext) {
				boom := errors.New("the OSD went away")
				lastFails(boom)
				stub.UpdateOLHReturns(errors.New("the OSD is still away"))
				Expect(op.Run(ctx, m.op(keys("k@v3", "k@v2"), nil), f.multiReq("x"))).To(Succeed())
				Expect(stub.UpdateOLHCallCount()).To(Equal(1))
				Expect(m.results).To(Equal([]op.DeleteResult{
					{Key: meta.ObjKey{Name: "k", Instance: "v3"}},
					{Key: meta.ObjKey{Name: "k", Instance: "v2"}, Err: boom},
				}))
			})
			// handle_individual_object answers a refused key before delete_obj
			// (https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_op.cc#L6837-L6847 at v19.2.7,
			// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_op.cc#L7765-L7775 at v20.2.4).
			It("gets the name's update when the permission refuses its last delete", func(ctx SpecContext) {
				lastFails(nil)
				authz := &opfakes.FakeAuthorizer{}
				authz.VerifyBucketInStub = func(_ context.Context, _ *op.Request, _ policy.Action, _ acl.Permission, _ *op.BucketRecord, key meta.ObjKey) error {
					if key.Instance == "v2" {
						return op.ErrAccessDenied
					}
					return nil
				}
				f.env.Authz = authz
				Expect(op.Run(ctx, m.op(keys("k@v1", "k@v3", "k@v2"), nil), f.multiReq("x"))).To(Succeed())
				Expect(m.storeEvents()).To(Equal([]string{"delete k@v1", "delete k@v3", "update k@"}),
					"the skipped deletes alone reach the store, and the update follows the refusal")
				Expect(m.results).To(ContainElement(op.DeleteResult{Key: meta.ObjKey{Name: "k", Instance: "v2"}, Err: op.ErrAccessDenied}))
			})
			It("gets one update for each such name, and none for a name whose last delete succeeds", func(ctx SpecContext) {
				stub.DeleteObjectStub = func(_ context.Context, _ *op.BucketRecord, key meta.ObjKey, p op.DeleteParams) (*op.DeleteObjectResult, error) {
					if !p.SkipOLHUpdate && key.Name != "fine" {
						return nil, op.ErrPreconditionFailed
					}
					return &op.DeleteObjectResult{}, nil
				}
				Expect(op.Run(ctx, m.op(keys("k@v1", "j@v1", "fine@v1", "k@v2", "j", "fine@v2"), nil), f.multiReq("x"))).To(Succeed())
				var updated []meta.ObjKey
				for i := range stub.UpdateOLHCallCount() {
					_, rec, key := stub.UpdateOLHArgsForCall(i)
					Expect(rec.Info.Bucket.Name).To(Equal("plain"))
					updated = append(updated, key)
				}
				Expect(updated).To(ConsistOf(meta.ObjKey{Name: "k"}, meta.ObjKey{Name: "j"}))
			})
			DescribeTable("gets no update for a name no earlier delete of which reached the store",
				func(ctx SpecContext, es []op.DeleteObjectsEntry, deletes int) {
					lastFails(op.ErrPreconditionFailed)
					authz := &opfakes.FakeAuthorizer{}
					authz.VerifyBucketInStub = func(_ context.Context, _ *op.Request, _ policy.Action, _ acl.Permission, _ *op.BucketRecord, key meta.ObjKey) error {
						if key.Instance == "denied" {
							return op.ErrAccessDenied
						}
						return nil
					}
					f.env.Authz = authz
					Expect(op.Run(ctx, m.op(es, nil), f.multiReq("x"))).To(Succeed())
					Expect(stub.DeleteObjectCallCount()).To(Equal(deletes))
					Expect(stub.UpdateOLHCallCount()).To(BeZero())
				},
				Entry("a name of one key", keys("k@v1"), 1),
				Entry("earlier deletes all refused by the permission", keys("k@denied", "k@denied", "k@v1"), 1),
				Entry("earlier deletes of the empty name, each InvalidArgument", keys("", "", "@v1"), 0),
			)
			It("runs the update to its end after the request's context ends", func(ctx SpecContext) {
				rctx, cancel := context.WithCancel(ctx)
				defer cancel()
				stub.DeleteObjectStub = func(ctx context.Context, _ *op.BucketRecord, _ meta.ObjKey, p op.DeleteParams) (*op.DeleteObjectResult, error) {
					if !p.SkipOLHUpdate {
						cancel()
						return nil, ctx.Err()
					}
					return &op.DeleteObjectResult{}, nil
				}
				var updateErr error
				var deadline bool
				stub.UpdateOLHStub = func(ctx context.Context, _ *op.BucketRecord, _ meta.ObjKey) error {
					updateErr = ctx.Err()
					_, deadline = ctx.Deadline()
					return nil
				}
				Expect(op.Run(rctx, m.op(keys("k@v3", "k@v2"), nil), f.multiReq("x"))).To(Succeed())
				Expect(stub.UpdateOLHCallCount()).To(Equal(1))
				Expect(updateErr).NotTo(HaveOccurred(), "the update's context outlives the request's")
				Expect(deadline).To(BeFalse(), "the bound counts from the request's end, not from the update's start")
			})
			It("ends the update once the request's context has been over for the grace", func(ctx SpecContext) {
				rctx, cancel := context.WithCancel(ctx)
				defer cancel()
				stub.DeleteObjectStub = func(ctx context.Context, _ *op.BucketRecord, _ meta.ObjKey, p op.DeleteParams) (*op.DeleteObjectResult, error) {
					if !p.SkipOLHUpdate {
						cancel()
						return nil, ctx.Err()
					}
					return &op.DeleteObjectResult{}, nil
				}
				outlived := errors.New("the update outlived the grace")
				var updateErr error
				stub.UpdateOLHStub = func(ctx context.Context, _ *op.BucketRecord, _ meta.ObjKey) error {
					select {
					case <-ctx.Done():
						updateErr = ctx.Err()
					case <-time.After(10 * time.Second):
						updateErr = outlived
					}
					return updateErr
				}
				o := m.op(keys("k@v3", "k@v2"), nil)
				op.SetUpdateGraceForTest(o, 20*time.Millisecond)
				Expect(op.Run(rctx, o, f.multiReq("x"))).To(Succeed())
				Expect(updateErr).To(MatchError(context.Canceled), "a stuck update, the client gone, ends with the grace")
			})
			It("bounds the update by 30 seconds once the request's context is over", storeless.Spec, func() {
				Expect(op.SkippedUpdateGraceForTest).To(Equal(30 * time.Second))
			})
			// Ceph main logs a failed update_olh at level 0
			// (https://github.com/ceph/ceph/blob/v22.0.0/src/rgw/driver/rados/rgw_sal_rados.cc#L3218-L3221).
			It("logs a failed update at error level within the request's error-line cap, and counts it in the summary", func(ctx SpecContext) {
				logs := captureDebugLogs()
				lastFails(fmt.Errorf("version gone: %w", op.ErrNoSuchKey))
				stub.UpdateOLHReturns(errors.New("the OSD is away"))
				names := op.MaxKeyErrorLogsForTest + 1
				var es []op.DeleteObjectsEntry
				for i := range names {
					es = append(es, keys(fmt.Sprintf("n%02d@v1", i), fmt.Sprintf("n%02d@v2", i))...)
				}
				Expect(op.Run(ctx, m.op(es, nil), f.multiReq("x"))).To(Succeed())
				Expect(stub.UpdateOLHCallCount()).To(Equal(names))
				levels := map[string]int{}
				var summary map[string]any
				for line := range strings.Lines(logs.String()) {
					var rec map[string]any
					Expect(json.Unmarshal([]byte(line), &rec)).To(Succeed(), "%q", line)
					switch rec["msg"] {
					case "multi-object delete failed to update a key's olh after its last delete":
						levels[fmt.Sprint(rec["level"])]++
						Expect(rec).To(HaveKeyWithValue("bucket", "plain"))
						Expect(rec).To(HaveKeyWithValue("key", MatchRegexp(`^n\d\d$`)))
						Expect(rec).To(HaveKeyWithValue("error", "the OSD is away"))
					case "multi-object delete failed for some keys":
						summary = rec
					}
				}
				Expect(levels).To(Equal(map[string]int{"ERROR": op.MaxKeyErrorLogsForTest, "DEBUG": 1}))
				Expect(summary).To(HaveKeyWithValue("level", "ERROR"), "every key answered Deleted, and the updates failed")
				Expect(summary).To(HaveKeyWithValue("failed_olh_updates", BeEquivalentTo(names)))
			})
		})
		It("gets no update when each name's last delete succeeds, its own update replaying the skipped deletes", func(ctx SpecContext) {
			stub.DeleteObjectStub = func(_ context.Context, _ *op.BucketRecord, key meta.ObjKey, _ op.DeleteParams) (*op.DeleteObjectResult, error) {
				if key.Instance == "" {
					return &op.DeleteObjectResult{VersionID: "m1", DeleteMarker: true}, nil
				}
				return &op.DeleteObjectResult{VersionID: key.Instance}, nil
			}
			Expect(op.Run(ctx, m.op(keys("k@v1", "k@v2", "j@v1", "j"), nil), f.multiReq("x"))).To(Succeed())
			Expect(stub.DeleteObjectCallCount()).To(Equal(4))
			Expect(stub.UpdateOLHCallCount()).To(BeZero())
		})
		It("skips no update on a bucket whose versioning was never enabled, deleting in the request's order", func(ctx SpecContext) {
			f.rec.Info.Flags = 0
			f.conf["rgw_multi_obj_del_max_aio"] = "1"
			Expect(op.Run(ctx, m.op(keys("b", "a", "b"), nil), f.multiReq("x"))).To(Succeed())
			Expect(calls).To(Equal([]call{{meta.ObjKey{Name: "b"}, false}, {meta.ObjKey{Name: "a"}, false}, {meta.ObjKey{Name: "b"}, false}}))
		})
		It("hands the store the requester as a delete marker's owner and no expected state", func(ctx SpecContext) {
			Expect(op.Run(ctx, m.op(keys("a"), nil), f.multiReq("x"))).To(Succeed())
			_, _, _, p := stub.DeleteObjectArgsForCall(0)
			Expect(p.MarkerOwner).To(Equal(f.alice.Owner))
			Expect(p.MarkerOwnerDisplayName).To(Equal("Alice"))
			Expect(p.Expect).To(BeNil())
		})
		It("reports the delete marker each delete made or removed, with its version, as send_partial_response takes del_op->result", func(ctx SpecContext) {
			stub.DeleteObjectStub = func(_ context.Context, _ *op.BucketRecord, key meta.ObjKey, _ op.DeleteParams) (*op.DeleteObjectResult, error) {
				switch key.Name {
				case "marker":
					return &op.DeleteObjectResult{VersionID: "m1", DeleteMarker: true}, nil
				case "null-marker":
					return &op.DeleteObjectResult{VersionID: "null", DeleteMarker: true}, nil
				case "version":
					return &op.DeleteObjectResult{VersionID: "v1"}, nil
				}
				return nil, fmt.Errorf("version gone: %w", op.ErrNoSuchKey)
			}
			Expect(op.Run(ctx, m.op(keys("marker", "marker@m1", "null-marker@null", "version@v1", "gone@v9"), nil), f.multiReq("x"))).To(Succeed())
			Expect(m.results).To(ConsistOf(
				op.DeleteResult{Key: meta.ObjKey{Name: "marker"}, DeleteMarker: true, MarkerVersionID: "m1"},
				op.DeleteResult{Key: meta.ObjKey{Name: "marker", Instance: "m1"}, DeleteMarker: true, MarkerVersionID: "m1"},
				op.DeleteResult{Key: meta.ObjKey{Name: "null-marker", Instance: "null"}, DeleteMarker: true, MarkerVersionID: "null"},
				op.DeleteResult{Key: meta.ObjKey{Name: "version", Instance: "v1"}},
				op.DeleteResult{Key: meta.ObjKey{Name: "gone", Instance: "v9"}},
			))
		})
		It("serves a bucket with object lock, deleting each key once its lock is checked", func(ctx SpecContext) {
			f.rec.Info.Flags |= meta.BucketObjLockEnabled
			stub.StatForRemovalReturns(&op.ObjectState{Exists: true}, nil)
			Expect(op.Run(ctx, m.op(keys("a", "b@v1"), nil), f.multiReq("x"))).To(Succeed())
			Expect(m.statuses).To(BeEmpty())
			Expect(errByKey(m.results)).To(Equal(map[string]error{"a": nil, "b": nil}))
			Expect(stub.DeleteObjectCallCount()).To(Equal(2))
			Expect(stub.StatForRemovalCallCount()).To(Equal(1), "the version b names; a's delete marker removes nothing")
			Expect(stub.StatObjectCallCount()).To(BeZero())
		})
	})
})
