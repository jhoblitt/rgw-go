package op_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jhoblitt/rgw-go/internal/acl"
	"github.com/jhoblitt/rgw-go/internal/denc"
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
	BeforeEach(func(ctx SpecContext) {
		f = newWriteFixture(ctx, denc.Squid)
		if !storeless.Current() {
			f.put(ctx, "a", []byte("a"))
		}
		m = &multiDelete{}
	})

	It("is radosgw's multi_object_delete, a delete", storeless.Spec, func() {
		o := &op.DeleteObjects{}
		Expect(o.Name()).To(Equal("multi_object_delete"))
		Expect(o.Action()).To(Equal(policy.S3DeleteObject))
		Expect(o.OpMask()).To(Equal(op.OpTypeDelete))
	})
	It("parses the body read whole, begins once, then hands each key's outcome to Result", func(ctx SpecContext) {
		o := m.op(entriesOf("small", "missing", "", "a"), nil)
		Expect(op.Run(ctx, o, f.multiReq("x"))).To(Succeed())
		Expect(m.events[0]).To(Equal("parse x"))
		Expect(m.events[1]).To(Equal("begin"))
		Expect(m.events[2:]).To(HaveEach("result"))
		Expect(m.statuses).To(BeEmpty())
		Expect(errByKey(m.results)).To(Equal(map[string]error{"small": nil, "missing": nil, "": op.ErrInvalidArgument, "a": nil}))
		for _, res := range m.results {
			Expect(res.DeleteMarker).To(BeFalse(), res.Key.Name)
			Expect(res.MarkerVersionID).To(BeEmpty(), res.Key.Name)
		}
		Expect(f.stat(ctx, "small").Exists).To(BeFalse())
		Expect(f.stat(ctx, "a").Exists).To(BeFalse())
		Expect(f.store.Usage()).To(BeEmpty(), "the handler logs usage, not the op")
	})
	It("never calls Result concurrently while deleting up to rgw_multi_obj_del_max_aio keys at once", func(ctx SpecContext) {
		f.conf["rgw_multi_obj_del_max_aio"] = "4"
		names := make([]string, 8)
		for i := range names {
			names[i] = fmt.Sprintf("k%d", i)
			f.put(ctx, names[i], []byte("v"))
		}
		var inResult, maxInResult atomic.Int32
		o := m.op(entriesOf(names...), nil)
		o.Result = func(res op.DeleteResult) {
			n := inResult.Add(1)
			for {
				cur := maxInResult.Load()
				if n <= cur || maxInResult.CompareAndSwap(cur, n) {
					break
				}
			}
			time.Sleep(5 * time.Millisecond) // holds the call open so an overlap would be seen
			inResult.Add(-1)
			m.mu.Lock()
			m.results = append(m.results, res)
			m.mu.Unlock()
		}
		Expect(op.Run(ctx, o, f.multiReq("x"))).To(Succeed())
		Expect(maxInResult.Load()).To(Equal(int32(1)))
		Expect(m.results).To(HaveLen(8))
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
	DescribeTable("takes a non-positive rgw_multi_obj_del_max_aio as 1, as std::max<uint32_t>(1, ...) does",
		func(ctx SpecContext, value string) {
			f.conf["rgw_multi_obj_del_max_aio"] = value
			Expect(op.Run(ctx, m.op(entriesOf("small", "a"), nil), f.multiReq("x"))).To(Succeed())
			Expect(m.results).To(HaveLen(2))
		},
		Entry("zero", "0"),
		Entry("one past uint32, which narrows to zero", "4294967296"),
	)
	Describe("a check that fails before the first key goes to Status alone", func() {
		It("refuses more keys than rgw_delete_multi_obj_max_num with Squid's bare MalformedXML", func(ctx SpecContext) {
			names := make([]string, 1001)
			for i := range names {
				names[i] = fmt.Sprintf("k%d", i)
			}
			o := m.op(entriesOf(names...), nil)
			err := op.Run(ctx, o, f.multiReq("x"))
			Expect(err).To(MatchError(op.ErrMalformedXML))
			Expect(messageOf(err)).To(BeEmpty())
			Expect(m.statuses).To(ConsistOf(MatchError(op.ErrMalformedXML)))
			Expect(m.events).NotTo(ContainElement("begin"))
		})
		It("refuses them on Tentacle with radosgw's message", func(ctx SpecContext) {
			f = newWriteFixture(ctx, denc.Tentacle)
			f.conf["rgw_delete_multi_obj_max_num"] = "2"
			err := op.Run(ctx, m.op(entriesOf("a", "b", "c"), nil), f.multiReq("x"))
			Expect(err).To(MatchError(op.ErrMalformedXML))
			Expect(messageOf(err)).To(Equal("Object count limit 2 exceeded"))
			Expect(m.events).NotTo(ContainElement("begin"))
		})
		DescribeTable("takes the limit as radosgw's int holds it",
			func(ctx SpecContext, value string, keys int, want error) {
				f.conf["rgw_delete_multi_obj_max_num"] = value
				names := make([]string, keys)
				for i := range names {
					names[i] = fmt.Sprintf("k%d", i)
				}
				err := op.Run(ctx, m.op(entriesOf(names...), nil), f.multiReq("x"))
				if want == nil {
					Expect(err).NotTo(HaveOccurred())
					return
				}
				Expect(err).To(MatchError(want))
			},
			Entry("a negative limit is 1000", "-1", 1000, nil),
			Entry("a negative limit refuses 1001", "-5", 1001, op.ErrMalformedXML),
			Entry("a limit narrowed to zero by the int refuses one key", "4294967296", 1, op.ErrMalformedXML),
		)
		It("sends a Parse error through Status", func(ctx SpecContext) {
			perr := op.ErrMalformedXML.WithMessage("Failed to parse xml input")
			err := op.Run(ctx, m.op(nil, perr), f.multiReq("x"))
			Expect(err).To(MatchError(op.ErrMalformedXML))
			Expect(m.statuses).To(ConsistOf(MatchError(perr)))
			Expect(m.events).NotTo(ContainElement("begin"))
		})
		It("refuses an empty body as InvalidArgument without parsing it", func(ctx SpecContext) {
			err := op.Run(ctx, m.op(entriesOf("a"), nil), f.multiReq(""))
			Expect(err).To(MatchError(op.ErrInvalidArgument))
			Expect(m.parsed).To(BeZero())
			Expect(m.statuses).To(ConsistOf(MatchError(op.ErrInvalidArgument)))
		})
		It("refuses an empty list on Tentacle with radosgw's message", func(ctx SpecContext) {
			f = newWriteFixture(ctx, denc.Tentacle)
			err := op.Run(ctx, m.op(nil, nil), f.multiReq("x"))
			Expect(err).To(MatchError(op.ErrMalformedXML))
			Expect(messageOf(err)).To(Equal("Missing required element Object"))
			Expect(m.statuses).To(HaveLen(1))
			Expect(m.events).NotTo(ContainElement("begin"))
		})
	})
	It("begins and sends no result for an empty list on Squid", func(ctx SpecContext) {
		Expect(op.Run(ctx, m.op(nil, nil), f.multiReq("x"))).To(Succeed())
		Expect(m.events).To(Equal([]string{"parse x", "begin"}))
	})
	It("ends at a Begin that fails", func(ctx SpecContext) {
		stub := &opfakes.FakeObjectStore{}
		f.env.Objects = stub
		o := m.op(entriesOf("small"), nil)
		o.Begin = func() error { return io.ErrClosedPipe }
		Expect(op.Run(ctx, o, f.multiReq("x"))).To(MatchError(io.ErrClosedPipe))
		Expect(stub.DeleteObjectCallCount()).To(BeZero())
		Expect(m.results).To(BeEmpty())
	})
	Describe("Init reads the body as read_all_input does, chunked input included", func() {
		It("refuses a request with no Content-Length that is not chunked as MissingContentLength", func(ctx SpecContext) {
			r := f.req(http.MethodPost, "plain", "")
			r.Body, r.ContentLength = failingReader{}, 0
			Expect(op.Run(ctx, m.op(nil, nil), r)).To(MatchError(op.ErrMissingContentLength))
			Expect(m.events).To(BeEmpty())
		})
		It("reads a chunked body to its end, as read_all_input ignores the allow_chunked its caller passes", func(ctx SpecContext) {
			r := f.req(http.MethodPost, "plain", "")
			r.Body, r.ContentLength = strings.NewReader("abc"), -1
			Expect(op.Run(ctx, m.op(nil, nil), r)).To(Succeed())
			Expect(m.events[0]).To(Equal("parse abc"))
		})
		It("refuses a chunked body past read_all_chunked_input's bound as InvalidRange", func(ctx SpecContext) {
			f.conf["rgw_max_put_param_size"] = "4"
			r := f.req(http.MethodPost, "plain", "")
			r.Body, r.ContentLength = strings.NewReader(strings.Repeat("x", 4096)), -1
			Expect(op.Run(ctx, m.op(nil, nil), r)).To(MatchError(op.ErrInvalidRange))
			Expect(m.events).To(BeEmpty())
		})
		It("refuses a Content-Length over rgw_max_put_param_size as InvalidRange unread", func(ctx SpecContext) {
			f.conf["rgw_max_put_param_size"] = "4"
			r := f.multiReq("12345")
			r.Body = failingReader{}
			Expect(op.Run(ctx, m.op(nil, nil), r)).To(MatchError(op.ErrInvalidRange))
			Expect(m.events).To(BeEmpty())
		})
		It("reads a body at rgw_max_put_param_size", func(ctx SpecContext) {
			f.conf["rgw_max_put_param_size"] = "4"
			Expect(op.Run(ctx, m.op(nil, nil), f.multiReq("1234"))).To(Succeed())
			Expect(m.events[0]).To(Equal("parse 1234"))
		})
		It("refuses a missing bucket before the body is touched", func(ctx SpecContext) {
			r := f.multiReq("x")
			r.Bucket, r.Body = "nope", failingReader{}
			Expect(op.Run(ctx, m.op(nil, nil), r)).To(MatchError(op.ErrNoSuchBucket))
			Expect(m.events).To(BeEmpty())
		})
		It("returns the body's verification verdict from its final Read, before parsing", func(ctx SpecContext) {
			r := f.multiReq("xyz")
			r.Body = io.MultiReader(strings.NewReader("xyz"), errReader{op.ErrContentSHA256Mismatch})
			Expect(op.Run(ctx, m.op(entriesOf("small"), nil), r)).To(MatchError(op.ErrContentSHA256Mismatch))
			Expect(m.events).To(BeEmpty())
			Expect(f.stat(ctx, "small").Exists).To(BeTrue())
		})
		It("reads an empty body to its final Read, whose verdict it returns", func(ctx SpecContext) {
			r := f.multiReq("")
			r.Body = errReader{op.ErrContentSHA256Mismatch}
			Expect(op.Run(ctx, m.op(nil, nil), r)).To(MatchError(op.ErrContentSHA256Mismatch))
			Expect(m.events).To(BeEmpty())
		})
		It("answers a body that ends short of its length as RequestTimeout", func(ctx SpecContext) {
			r := f.multiReq("xyz")
			r.Body = io.MultiReader(strings.NewReader("x"), errReader{io.ErrUnexpectedEOF})
			Expect(op.Run(ctx, m.op(nil, nil), r)).To(MatchError(op.ErrRequestTimeout))
		})
	})
	Describe("the request-level check", func() {
		It("refuses a suspended bucket once, marked before the op mask", func(ctx SpecContext) {
			authz := &opfakes.FakeAuthorizer{}
			authz.VerifyBucketReturns(op.BeforeVerify(op.ErrUserSuspended))
			f.env.Authz = authz
			r := f.multiReq("x")
			r.Identity.OpMask = op.OpTypeRead
			err := op.Run(ctx, m.op(entriesOf("small"), nil), r)
			Expect(err).To(MatchError(op.ErrUserSuspended))
			Expect(op.IsBeforeVerify(err)).To(BeTrue())
			Expect(authz.VerifyBucketInCallCount()).To(BeZero())
			Expect(m.events).To(BeEmpty())
		})
		It("passes a refusal that is not marked to the per-key checks", func(ctx SpecContext) {
			authz := &opfakes.FakeAuthorizer{}
			authz.VerifyBucketReturns(op.ErrAccessDenied)
			f.env.Authz = authz
			Expect(op.Run(ctx, m.op(entriesOf("small"), nil), f.multiReq("x"))).To(Succeed())
			Expect(authz.VerifyBucketInCallCount()).To(Equal(1))
			Expect(f.stat(ctx, "small").Exists).To(BeFalse())
		})
	})
	It("refuses a key the authorizer refuses with AccessDenied in its result and deletes the others", func(ctx SpecContext) {
		authz := &opfakes.FakeAuthorizer{}
		authz.VerifyBucketInStub = func(_ context.Context, _ *op.Request, _ policy.Action, _ acl.Permission, _ *op.BucketRecord, key meta.ObjKey) error {
			if key.Name == "small" {
				return op.ErrUserSuspended
			}
			return nil
		}
		f.env.Authz = authz
		Expect(op.Run(ctx, m.op(entriesOf("small", "a"), nil), f.multiReq("x"))).To(Succeed())
		Expect(errByKey(m.results)).To(Equal(map[string]error{"small": op.ErrAccessDenied, "a": nil}))
		Expect(f.stat(ctx, "small").Exists).To(BeTrue())
		Expect(f.stat(ctx, "a").Exists).To(BeFalse())
	})
	DescribeTable("authorizes each key in the request's bucket with the action its version selects",
		func(ctx SpecContext, instance string, want policy.Action) {
			authz := &opfakes.FakeAuthorizer{}
			f.env.Authz = authz
			Expect(op.Run(ctx, m.op([]op.DeleteObjectsEntry{{Key: meta.ObjKey{Name: "small", Instance: instance}}}, nil), f.multiReq("x"))).To(Succeed())
			_, _, a, perm, bucket, key := authz.VerifyBucketInArgsForCall(0)
			Expect(a).To(Equal(want))
			Expect(perm).To(Equal(acl.PermFor(want)))
			Expect(bucket.Info.Bucket.Name).To(Equal("plain"))
			Expect(key).To(Equal(meta.ObjKey{Name: "small", Instance: instance}))
		},
		Entry("no version", "", policy.S3DeleteObject),
		Entry("the null version, which radosgw authorizes as any version", "null", policy.S3DeleteObjectVersion),
	)
	DescribeTable("checks each entry's ETag, Size and LastModifiedTime on both releases",
		func(ctx SpecContext, release denc.Release, e op.DeleteObjectsEntry, want error) {
			f = newWriteFixture(ctx, release)
			e.Key = meta.ObjKey{Name: "small"}
			Expect(op.Run(ctx, m.op([]op.DeleteObjectsEntry{e}, nil), f.multiReq("x"))).To(Succeed())
			Expect(m.results).To(HaveLen(1))
			if want != nil {
				Expect(m.results[0].Err).To(MatchError(want))
				Expect(f.stat(ctx, "small").Exists).To(BeTrue())
				return
			}
			Expect(m.results[0].Err).NotTo(HaveOccurred())
			Expect(f.stat(ctx, "small").Exists).To(BeFalse())
		},
		Entry("another ETag on Squid", denc.Squid, op.DeleteObjectsEntry{IfMatch: new(md5Hex([]byte("other")))}, op.ErrPreconditionFailed),
		Entry("another ETag on Tentacle", denc.Tentacle, op.DeleteObjectsEntry{IfMatch: new(md5Hex([]byte("other")))}, op.ErrPreconditionFailed),
		Entry("the ETag", denc.Tentacle, op.DeleteObjectsEntry{IfMatch: new(md5Hex(payload(1024)))}, nil),
		Entry("an empty ETag, which no ETag is a prefix of", denc.Tentacle, op.DeleteObjectsEntry{IfMatch: new("")}, op.ErrPreconditionFailed),
		Entry("another size", denc.Squid, op.DeleteObjectsEntry{IfMatchSize: new(uint64(1))}, op.ErrPreconditionFailed),
		Entry("another last-modified time", denc.Squid,
			op.DeleteObjectsEntry{IfMatchLastModified: smallMtime().Add(time.Second)}, op.ErrPreconditionFailed),
	)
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
	Describe("on a bucket with MFA delete", func() {
		var stub *opfakes.FakeObjectStore
		// fixture is the request's world at release, with plain versioned
		// under MFA delete and a store that deletes every key.
		fixture := func(ctx context.Context, release denc.Release) {
			f = newWriteFixture(ctx, release)
			f.setBucketFlags(ctx, meta.BucketVersioned|meta.BucketMFAEnabled)
			stub = &opfakes.FakeObjectStore{}
			stub.DeleteObjectReturns(&op.DeleteObjectResult{}, nil)
			f.env.Objects = stub
		}
		BeforeEach(func(ctx SpecContext) { fixture(ctx, denc.Squid) })
		// run deletes es as id, whose x-amz-mfa verified a device of id's
		// user when verified.
		run := func(ctx context.Context, id op.Identity, verified bool, es ...op.DeleteObjectsEntry) error {
			r := f.multiReq("x")
			r.Identity, r.MFAVerified = id, verified
			return op.Run(ctx, m.op(es, nil), r)
		}
		// version is a request one of whose keys names a version.
		version := func() []op.DeleteObjectsEntry {
			return []op.DeleteObjectsEntry{{Key: meta.ObjKey{Name: "a"}}, {Key: meta.ObjKey{Name: "small", Instance: "null"}}}
		}
		expectRefused := func(err error) {
			GinkgoHelper()
			Expect(err).To(MatchError(op.ErrMFARequired))
			Expect(op.AsError(err).Errno).To(Equal(op.ErrMFARequired.Errno), "ERR_MFA_REQUIRED, which shares AccessDenied and 403 with EACCES")
			Expect(m.statuses).To(ConsistOf(MatchError(op.ErrMFARequired)))
			Expect(m.events).NotTo(ContainElement("begin"))
			Expect(stub.DeleteObjectCallCount()).To(BeZero(), "no key is deleted")
		}

		DescribeTable("refuses a request naming a version without the owner's verified x-amz-mfa before the first key, on both releases",
			func(ctx SpecContext, release denc.Release) {
				fixture(ctx, release)
				expectRefused(run(ctx, f.alice, false, version()...))
			},
			Entry("Squid", denc.Squid),
			Entry("Tentacle, whose radosgw inverts the check", denc.Tentacle),
		)
		DescribeTable("deletes every key of a request naming a version under the owner's verified x-amz-mfa, on both releases",
			func(ctx SpecContext, release denc.Release) {
				fixture(ctx, release)
				Expect(run(ctx, f.alice, true, version()...)).To(Succeed())
				Expect(errByKey(m.results)).To(Equal(map[string]error{"a": nil, "small": nil}))
				Expect(stub.DeleteObjectCallCount()).To(Equal(2))
			},
			Entry("Squid", denc.Squid),
			Entry("Tentacle", denc.Tentacle),
		)
		It("deletes keys without versions unverified", func(ctx SpecContext) {
			fixture(ctx, denc.Tentacle)
			es := []op.DeleteObjectsEntry{{Key: meta.ObjKey{Name: "small"}}, {Key: meta.ObjKey{Name: "a", Instance: ""}}}
			Expect(run(ctx, f.alice, false, es...)).To(Succeed())
			Expect(errByKey(m.results)).To(Equal(map[string]error{"small": nil, "a": nil}))
		})
		It("counts no requester's code but the owner's, even one each key's permission lets delete", func(ctx SpecContext) {
			f.env.Authz = &opfakes.FakeAuthorizer{}
			expectRefused(run(ctx, f.bob, true, version()...))
		})
		It("refuses an admin too, the check being the request's own and no permission op.Run overrides", func(ctx SpecContext) {
			admin := f.bob
			admin.Admin = true
			expectRefused(run(ctx, admin, false, version()...))
		})
		// S3's DeleteObjects reference: "If you provide an invalid token,
		// whether there are versioned keys in the request or not, the entire
		// Multi-Object Delete request will fail."
		Describe("an x-amz-mfa present", func() {
			noVersion := func() []op.DeleteObjectsEntry { return entriesOf("small", "a") }
			// sent deletes es as id with the header present, its code
			// verifying a device of id's user when verified.
			sent := func(ctx context.Context, id op.Identity, verified bool, es ...op.DeleteObjectsEntry) error {
				r := f.multiReq("x")
				r.Identity, r.MFAPresent, r.MFAVerified = id, true, verified
				return op.Run(ctx, m.op(es, nil), r)
			}
			DescribeTable("refuses the whole request when it does not verify the owner's device, though no key names a version",
				func(ctx SpecContext, release denc.Release) {
					fixture(ctx, release)
					expectRefused(sent(ctx, f.alice, false, noVersion()...))
				},
				Entry("Squid", denc.Squid),
				Entry("Tentacle", denc.Tentacle),
			)
			It("refuses another requester's own verified code, though no key names a version", func(ctx SpecContext) {
				f.env.Authz = &opfakes.FakeAuthorizer{}
				expectRefused(sent(ctx, f.bob, true, noVersion()...))
			})
			It("deletes every key under the owner's verified code", func(ctx SpecContext) {
				Expect(sent(ctx, f.alice, true, append(noVersion(), version()...)...)).To(Succeed())
				Expect(stub.DeleteObjectCallCount()).To(Equal(4))
			})
			It("changes nothing on a bucket without MFA delete", func(ctx SpecContext) {
				f = newWriteFixture(ctx, denc.Squid)
				f.setBucketFlags(ctx, meta.BucketVersioned)
				f.env.Objects = stub
				Expect(sent(ctx, f.alice, false, append(noVersion(), version()...)...)).To(Succeed())
				Expect(stub.DeleteObjectCallCount()).To(Equal(4))
			})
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
		BeforeEach(func(ctx SpecContext) {
			if !storeless.Current() {
				f.setBucketFlags(ctx, meta.BucketVersioned)
			}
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
				f.setBucketFlags(ctx, flags)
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
			DescribeTable("gets the name's update once its last delete has returned and its result is reported",
				func(ctx SpecContext, err, reported error) {
					lastFails(err)
					Expect(op.Run(ctx, m.op(keys("k@v3", "k@v1", "k@v2"), nil), f.multiReq("x"))).To(Succeed())
					Expect(m.events[2:]).To(Equal([]string{
						"delete k@v3", "result", "delete k@v1", "result", "delete k@v2", "result", "update k@",
					}), "the update names the key's name alone")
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
				Expect(m.events[2:]).To(Equal([]string{"delete k@v1", "result", "delete k@v3", "result", "result", "update k@"}),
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
			f = newWriteFixture(ctx, denc.Squid)
			f.env.Objects = stub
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
			f.setBucketFlags(ctx, meta.BucketObjLockEnabled)
			stub.StatForRemovalReturns(&op.ObjectState{Exists: true}, nil)
			Expect(op.Run(ctx, m.op(keys("a", "b@v1"), nil), f.multiReq("x"))).To(Succeed())
			Expect(m.statuses).To(BeEmpty())
			Expect(errByKey(m.results)).To(Equal(map[string]error{"a": nil, "b": nil}))
			Expect(stub.DeleteObjectCallCount()).To(Equal(2))
			Expect(stub.StatForRemovalCallCount()).To(Equal(1), "the version b names; a's delete marker removes nothing")
			Expect(stub.StatObjectCallCount()).To(BeZero())
		})
	})
	It("deletes a key naming a version on a bucket whose versioning was never enabled", func(ctx SpecContext) {
		stub := &opfakes.FakeObjectStore{}
		stub.DeleteObjectReturns(&op.DeleteObjectResult{}, nil)
		f.env.Objects = stub
		Expect(op.Run(ctx, m.op([]op.DeleteObjectsEntry{{Key: meta.ObjKey{Name: "small", Instance: "v1"}}}, nil), f.multiReq("x"))).To(Succeed())
		Expect(errByKey(m.results)).To(Equal(map[string]error{"small": nil}))
		_, _, key, _ := stub.DeleteObjectArgsForCall(0)
		Expect(key).To(Equal(meta.ObjKey{Name: "small", Instance: "v1"}))
	})
})
