package op_test

import (
	"context"
	"errors"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jhoblitt/rgw-go/internal/meta"
	"github.com/jhoblitt/rgw-go/internal/op"
	"github.com/jhoblitt/rgw-go/internal/op/opfakes"
	"github.com/jhoblitt/rgw-go/internal/testutil/storeless"
)

// listTimeout bounds a listing spec, so a listing that never ends fails
// it rather than the suite.
const listTimeout = 10 * time.Second

var _ = Describe("admin metadata ops", func() {
	var (
		ctx context.Context
		env *op.Env
	)
	BeforeEach(func() {
		ctx = context.Background()
		env = &op.Env{Metrics: op.NopMetrics{}}
	})
	runWith := func(c context.Context, o op.Op, caps meta.Caps) error {
		u := meta.NewUserInfo()
		u.UserID = meta.UserID{ID: "admin"}
		u.Caps = caps
		return op.Run(c, o, &op.Request{Env: env, Identity: op.Identity{
			User: &u, Owner: meta.UserOwner(u.UserID), OpMask: op.OpTypeAll, Caps: caps,
		}})
	}
	runAs := func(o op.Op, caps meta.Caps) error { return runWith(ctx, o, caps) }
	run := func(o op.Op) error { return runAs(o, meta.Caps{"metadata": meta.CapAll}) }
	// runIn is run under c, a listing spec's context.
	runIn := func(c context.Context, o op.Op) error { return runWith(c, o, meta.Caps{"metadata": meta.CapAll}) }
	put := func(section, key string, sync op.SyncType, body []byte) (*op.PutMetadata, error) {
		o := &op.PutMetadata{Section: section, Key: key, Sync: sync, Body: body}
		return o, run(o)
	}

	Describe("ParseSyncType", func() {
		DescribeTable("maps update-type as string_to_sync_type does", storeless.Spec,
			func(s string, want op.SyncType, ok bool) {
				got, parsed := op.ParseSyncType(s)
				Expect(parsed).To(Equal(ok), "update-type %q", s)
				if ok {
					Expect(got).To(Equal(want), "update-type %q", s)
				}
			},
			Entry("update-by-version", "update-by-version", op.SyncByVersion, true),
			Entry("update-by-timestamp", "update-by-timestamp", op.SyncByTimestamp, true),
			Entry("always", "always", op.SyncAlways, true),
			Entry("compared exactly", "Always", op.SyncAlways, false),
			Entry("empty", "", op.SyncAlways, false),
		)
	})

	Describe("ListMetadata", func() {
		It("asks for what max-entries leaves, a last time for none, and reports the truncation", storeless.Spec, func(sctx SpecContext) {
			fake := new(opfakes.FakeMetadataStore)
			fake.ListReturnsOnCall(0, []string{"a", "b"}, "b", true, nil)
			fake.ListReturnsOnCall(1, []string{"c"}, "c", true, nil)
			fake.ListReturnsOnCall(2, nil, "c", true, nil)
			env.Metadata = fake
			o := &op.ListMetadata{Section: "user", Extended: true, MaxEntries: 3}
			Expect(runIn(sctx, o)).To(Succeed())
			Expect(o.Keys).To(Equal([]string{"a", "b", "c"}))
			Expect(o.Truncated).To(BeTrue())
			Expect(o.Count).To(Equal(uint64(3)))
			Expect(o.NextMarker).To(Equal("c"))
			Expect(fake.ListCallCount()).To(Equal(3))
			for i, want := range []int{3, 1, 0} {
				_, _, _, maxEntries := fake.ListArgsForCall(i)
				Expect(maxEntries).To(Equal(want), "call %d", i)
			}
		}, SpecTimeout(listTimeout))
	})

	Describe("PutMetadata", func() {
		DescribeTable("refuses a body RGWMetadataManager::put cannot read with InvalidArgument", storeless.Spec,
			func(body string) {
				o, err := put("user", "leseb", op.SyncAlways, []byte(body))
				Expect(err).To(MatchError(op.ErrInvalidArgument))
				Expect(o.OnDisk).To(Equal(meta.ObjVersion{}))
			},
			Entry("not JSON", `{"data":`),
			Entry("no data", `{"key":"user:leseb","ver":{"tag":"t","ver":2}}`),
			Entry("an array", `[{"data":{}}]`),
			Entry("a ver that is no number", `{"ver":{"tag":"t","ver":"two"},"data":{}}`),
			Entry("a ver with text after its number", `{"ver":{"tag":"t","ver":"2x"},"data":{}}`),
			Entry("a ver tag that is an object", `{"ver":{"tag":{},"ver":2},"data":{}}`),
			Entry("a ver that is no object", `{"ver":2,"data":{}}`),
			Entry("an mtime that is no time", `{"mtime":"yesterday","data":{}}`),
			Entry("an mtime of bare seconds", `{"mtime":"5","data":{}}`),
		)
		It("refuses a put on the top level with UnknownError once the body reads", storeless.Spec, func() {
			_, err := put("", "", op.SyncAlways, []byte(`{"data":{}}`))
			Expect(op.AsError(err).Code).To(Equal("UnknownError"))
			_, err = put("", "", op.SyncAlways, []byte(`{}`))
			Expect(err).To(MatchError(op.ErrInvalidArgument))
		})
	})

	DescribeTable("checks radosgw's caps",
		func(o func() op.Op, caps meta.Caps, allowed bool) {
			err := runAs(o(), caps)
			if allowed {
				Expect(errors.Is(err, op.ErrAccessDenied)).To(BeFalse(), "err %v", err)
				return
			}
			Expect(err).To(MatchError(op.ErrAccessDenied))
		},
		Entry("get without caps", storeless.Spec, func() op.Op { return &op.GetMetadata{Section: "user", Key: "admin"} }, meta.Caps{}, false),
		Entry("get with metadata=write", storeless.Spec, func() op.Op { return &op.GetMetadata{Section: "user", Key: "admin"} }, meta.Caps{"metadata": meta.CapWrite}, false),
		Entry("get with users=*", storeless.Spec, func() op.Op { return &op.GetMetadata{Section: "user", Key: "admin"} }, meta.Caps{"users": meta.CapAll}, false),
		Entry("list without caps", storeless.Spec, func() op.Op { return &op.ListMetadata{Section: "user"} }, meta.Caps{}, false),
		Entry("list with users=*", storeless.Spec, func() op.Op { return &op.ListMetadata{Section: "user"} }, meta.Caps{"users": meta.CapAll}, false),
		Entry("put with metadata=write", storeless.Spec, func() op.Op { return &op.PutMetadata{Section: "user", Key: "x", Body: []byte(`{}`)} }, meta.Caps{"metadata": meta.CapWrite}, true),
		Entry("put with metadata=read", storeless.Spec, func() op.Op { return &op.PutMetadata{Section: "user", Key: "x", Body: []byte(`{}`)} }, meta.Caps{"metadata": meta.CapRead}, false),
		Entry("put without caps", storeless.Spec, func() op.Op { return &op.PutMetadata{Section: "user", Key: "x", Body: []byte(`{}`)} }, meta.Caps{}, false),
		Entry("put with users=*", storeless.Spec, func() op.Op { return &op.PutMetadata{Section: "user", Key: "x", Body: []byte(`{}`)} }, meta.Caps{"users": meta.CapAll}, false),
		Entry("remove with metadata=read", storeless.Spec, func() op.Op { return &op.RemoveMetadata{Section: "user", Key: "x"} }, meta.Caps{"metadata": meta.CapRead}, false),
		Entry("remove with buckets=*", storeless.Spec, func() op.Op { return &op.RemoveMetadata{Section: "user", Key: "x"} }, meta.Caps{"buckets": meta.CapAll}, false),
	)

	It("names each op as radosgw does", storeless.Spec, func() {
		Expect((&op.GetMetadata{}).Name()).To(Equal("get_metadata"))
		Expect((&op.ListMetadata{}).Name()).To(Equal("list_metadata"))
		Expect((&op.PutMetadata{}).Name()).To(Equal("set_metadata"))
		Expect((&op.RemoveMetadata{}).Name()).To(Equal("remove_metadata"))
	})
})
