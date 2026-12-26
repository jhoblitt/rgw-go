package driver

import (
	"bytes"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/onsi/gomega/gbytes"

	"github.com/jhoblitt/rgw-go/internal/cls/version"
	"github.com/jhoblitt/rgw-go/internal/denc"
	"github.com/jhoblitt/rgw-go/internal/meta"
	"github.com/jhoblitt/rgw-go/internal/op"
	"github.com/jhoblitt/rgw-go/internal/radosclient"
)

var (
	replyBucket = &op.BucketRecord{Info: meta.BucketInfo{Bucket: meta.BucketID{Name: "b"}}}
	replyHead   = versionHolder{rec: replyBucket, key: meta.ObjKey{Name: "k", Instance: "i"}}
	// newerReply is of a format newer than any release writes.
	newerReply = []byte{2, 2, 0, 0, 0, 0}
)

var _ = Describe("the version class's reply to a read", func() {
	var (
		f    *versionReplies
		logs *gbytes.Buffer
	)
	BeforeEach(func() {
		f, logs = &versionReplies{}, gbytes.NewBuffer()
		DeferCleanup(captureLog(logs))
	})
	reply := func(b []byte) *version.ReadResult {
		GinkgoHelper()
		r := radosclient.NewReadOp()
		res := version.Read(r, denc.Squid)
		step, ok := r.Steps()[0].(*radosclient.ExecStep)
		Expect(ok).To(BeTrue())
		step.Result.Set(b, 0)
		return res
	}
	lines := func() []map[string]any {
		recs := logRecords(bytes.NewBuffer(logs.Contents()))
		for _, r := range recs {
			delete(r, "time")
		}
		return recs
	}

	It("is the version it holds, and none for an object without one", func(ctx SpecContext) {
		want := version.ObjVersion{Ver: 7, Tag: "t"}
		e := denc.NewEncoder()
		s := e.BeginStruct(1, 1)
		want.Encode(e, denc.Squid)
		e.EndStruct(s)
		Expect(f.decode(ctx, reply(e.Bytes()), replyHead)).To(Equal(want))
		e = denc.NewEncoder()
		s = e.BeginStruct(1, 1)
		version.ObjVersion{}.Encode(e, denc.Squid)
		e.EndStruct(s)
		Expect(f.decode(ctx, reply(e.Bytes()), replyHead)).To(BeZero())
		Expect(lines()).To(BeEmpty())
	})

	DescribeTable("fails the read when it does not decode, and names what was read",
		func(ctx SpecContext, b []byte, of versionHolder, what, cause string, fields map[string]any) {
			v, err := f.decode(ctx, reply(b), of)
			Expect(v).To(BeZero())
			Expect(err).To(MatchError(op.ErrInternalError))
			Expect(err).To(MatchError(ContainSubstring("the version reply of " + what + " does not decode")))
			Expect(op.AsError(err).Status).To(Equal(500))
			for _, gone := range []error{op.ErrNoSuchKey, op.ErrNoSuchUpload, radosclient.ErrNotFound} {
				Expect(err).NotTo(MatchError(gone))
			}
			Expect(beyondRemoval(err)).To(BeFalse(), "a purge stops at it")
			line := lines()
			Expect(line).To(HaveLen(1))
			Expect(line[0]).To(HaveKeyWithValue("error", ContainSubstring(cause)))
			delete(line[0], "error")
			fields["level"], fields["msg"] = "ERROR", "a version reply does not decode"
			Expect(line[0]).To(Equal(fields))
		},
		Entry("a head's, of a newer format", newerReply, replyHead, `b/k version "i"`, "newer than decoder",
			map[string]any{"bucket": "b", "key": "k", "instance": "i"}),
		Entry("a head's, cut short", []byte{1, 1, 4, 0, 0, 0}, replyHead, `b/k version "i"`, "decoding read reply",
			map[string]any{"bucket": "b", "key": "k", "instance": "i"}),
		Entry("a head's, empty", []byte{}, replyHead, `b/k version "i"`, "decoding read reply",
			map[string]any{"bucket": "b", "key": "k", "instance": "i"}),
		Entry("a meta object's", newerReply, versionHolder{rec: replyBucket, key: meta.ObjKey{Name: "k"}, upload: "2~u"},
			"the meta object of upload 2~u of b/k", "newer than decoder", map[string]any{"bucket": "b", "key": "k", "upload": "2~u"}),
		Entry("a gc shard's", newerReply, versionHolder{shard: "gc.3"}, "the gc shard gc.3", "newer than decoder",
			map[string]any{"shard": "gc.3"}),
	)

	It("gets a line at most once an interval", func() {
		DeferCleanup(f.close)
		now := time.Now()
		for i, want := range []struct {
			after time.Duration
			line  bool
		}{{0, true}, {0, false}, {versionLineEvery - 1, false}, {versionLineEvery, true}, {versionLineEvery, false}, {3 * versionLineEvery, true}} {
			Expect(f.line(now.Add(want.after))).To(Equal(want.line), "%d", i)
		}
	})

	// fail has the replies of n heads not decode.
	fail := func(ctx SpecContext, n int) {
		GinkgoHelper()
		for range n {
			Expect(f.decode(ctx, reply(newerReply), replyHead)).Error().To(MatchError(op.ErrInternalError))
		}
	}
	count := func(n float64) map[string]any {
		return map[string]any{"level": "ERROR", "msg": "more version replies do not decode", "replies": n}
	}

	It("is counted at the interval's end when it got no line, with no other failure to wait for", func(ctx SpecContext) {
		// told is the replies the log tells of, by a line or in a count.
		told := func() (n float64) {
			for _, r := range lines() {
				if c, ok := r["replies"].(float64); ok {
					n += c
				} else {
					n++
				}
			}
			return n
		}
		fail(ctx, 15)
		Eventually(told).WithTimeout(time.Minute).WithPolling(10 * time.Millisecond).Should(BeEquivalentTo(15))
		Expect(lines()).NotTo(HaveLen(15), "the interval's one line, and the count")
		fail(ctx, 3)
		Eventually(told).WithTimeout(time.Minute).WithPolling(10*time.Millisecond).Should(BeEquivalentTo(18), "and again after a count")
	})

	It("is counted once, at the latest when the store closes", func(ctx SpecContext) {
		s := NewStoreForTest(nil, ZoneForTest{}, ReadConfigForTest{Chunk: 8, MaxReq: 8, Window: 32})
		f = &s.versions
		f.next = time.Now().Add(time.Hour)
		fail(ctx, 15)
		Expect(lines()).To(BeEmpty())
		Expect(s.Close()).To(Succeed())
		Expect(lines()).To(ConsistOf(count(15)))
		f.count()
		Expect(lines()).To(HaveLen(1))
	})

	It("always gets a line when a gc shard's, whatever the interval", func(ctx SpecContext) {
		f.next = time.Now().Add(time.Hour)
		for _, shard := range []string{"gc.0", "gc.1", "gc.2"} {
			Expect(f.decode(ctx, reply(newerReply), versionHolder{shard: shard})).Error().To(MatchError(op.ErrInternalError))
		}
		f.close()
		Expect(lines()).To(HaveExactElements(HaveKeyWithValue("shard", "gc.0"), HaveKeyWithValue("shard", "gc.1"), HaveKeyWithValue("shard", "gc.2")))
	})
})
