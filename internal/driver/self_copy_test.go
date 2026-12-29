//go:build integration

package driver_test

import (
	"bytes"
	"context"
	"fmt"
	"maps"
	"slices"
	"strings"
	"sync/atomic"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jhoblitt/rgw-go/internal/acl"
	rgwcls "github.com/jhoblitt/rgw-go/internal/cls/rgw"
	"github.com/jhoblitt/rgw-go/internal/denc"
	"github.com/jhoblitt/rgw-go/internal/driver"
	"github.com/jhoblitt/rgw-go/internal/meta"
	"github.com/jhoblitt/rgw-go/internal/objectlock"
	"github.com/jhoblitt/rgw-go/internal/op"
	"github.com/jhoblitt/rgw-go/internal/tags"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephstate"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephtap"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephtest"
)

// A copy of a key onto itself is how a client changes an object's metadata.
// Whether it shares the object's tails or streams its data into a new object
// follows from the object's size and class, and either way the copy may land
// only on the head it read.
var _ = Describe("a copy of a key onto itself", cephtest.CheckCluster, func() {
	var (
		c     *site
		s     *driver.Store
		rec   *op.BucketRecord
		clock atomic.Int64
		attrs map[string][]byte
		key   meta.ObjKey
		// from is key as the copy's source names it.
		from meta.ObjKey
	)
	const headOID = putBucketID + "_k"
	now := func() time.Time { return time.Unix(0, clock.Add(int64(time.Millisecond))).UTC() }

	open := func(ctx context.Context, r denc.Release, chunk string) {
		GinkgoHelper()
		if s != nil {
			settle(s)
		}
		var err error
		s, err = openOn(ctx, c, map[string]string{"rgw_max_chunk_size": chunk, "rgw_obj_stripe_size": chunk}, driver.Options{Release: &r})
		Expect(err).NotTo(HaveOccurred())
		driver.SetClock(s, now)
		s.SetReshardWaitForTest(0)
		driver.SetCondSleepForTest(s, func(context.Context, time.Duration) error { return nil })
	}
	BeforeEach(func(ctx SpecContext) {
		s, key = nil, meta.ObjKey{Name: "k"}
		from = key
		clock.Store(time.Date(2026, 12, 22, 12, 0, 0, 0, time.UTC).UnixNano())
		c = newPutSite(ctx)
		rec = testBucket(putBucketID, 11)
		rec.Info.Quota = meta.Quota{MaxSize: -1, MaxObjects: -1, Enabled: true}
		seedShards(c, rec)
		seedRecordInstance(c, rec)
		attrs = map[string][]byte{meta.AttrACL: encode(acl.DefaultPolicy(alice, "Alice"))}
	})
	AfterEach(func() {
		if s != nil {
			settle(s)
		}
	})

	mustPut := func(ctx context.Context, k meta.ObjKey, tag, body, class string) {
		GinkgoHelper()
		_, err := s.PutObject(ctx, rec, k, strings.NewReader(body), op.PutParams{Attrs: attrs, Size: int64(len(body)), Tag: tag, StorageClass: class})
		Expect(err).NotTo(HaveOccurred(), "the put of %s under %s", k.Name, tag)
		settle(s)
	}
	prefetch := func(ctx context.Context) *op.ObjectState {
		GinkgoHelper()
		st, err := s.PrefetchObject(ctx, rec, from)
		Expect(err).NotTo(HaveOccurred())
		Expect(st.Exists).To(BeTrue(), "k exists")
		return st
	}
	copyFrom := func(ctx context.Context, src *op.ObjectState) error {
		_, err := s.CopyObject(ctx, src, rec, key, op.CopyParams{
			Attrs:        map[string][]byte{meta.AttrACL: attrs[meta.AttrACL], meta.AttrMetaPrefix + "new": []byte("1\x00")},
			ReplaceAttrs: true, Tag: "tx-self",
		})
		return err
	}
	stat := func(ctx context.Context) *op.ObjectState {
		GinkgoHelper()
		st, err := s.StatObject(ctx, rec, key)
		Expect(err).NotTo(HaveOccurred(), "stat of k")
		return st
	}
	stored := func(ctx context.Context) string {
		GinkgoHelper()
		st := stat(ctx)
		if !st.Exists {
			return "none"
		}
		var b bytes.Buffer
		Expect(s.ReadStoredForTest(ctx, st, 0, st.Size, &b)).To(Succeed(), "reading k")
		if b.Len() > 32 {
			return fmt.Sprintf("%s...(%d bytes)", b.String()[:32], b.Len())
		}
		return b.String()
	}
	abbreviated := func(s string) string {
		if len(s) > 32 {
			return fmt.Sprintf("%s...(%d bytes)", s[:32], len(s))
		}
		return s
	}
	entry := func() (rgwcls.DirEntry, bool) {
		shard := indexShardOID(rec, "k")
		e, ok := c.Entry(rookIndexPool, "", shard, "k")
		if ok && e.Flags&rgwcls.FlagVerMarker != 0 {
			e, ok = c.InstanceEntry(rookIndexPool, "", shard, rgwcls.ObjKey{Name: "k"})
		}
		return e, ok
	}
	// dataObjects is the tails of both data pools, the heads left out.
	dataObjects := func(ctx context.Context) []string {
		GinkgoHelper()
		return slices.DeleteFunc(slices.Concat(poolObjects(ctx, c, testDataPool, ""), poolObjects(ctx, c, coldPool, "")),
			func(oid string) bool { return !strings.Contains(oid, "_shadow_") })
	}
	// intact checks that every tail k's head names is there and not queued for
	// the GC, that every other tail is queued, and that k's index entry
	// describes the head with nothing pending.
	intact := func(ctx context.Context) {
		GinkgoHelper()
		head, err := s.ReadOLHHeadForTest(ctx, rec, key)
		Expect(err).NotTo(HaveOccurred())
		named, queued := manifestOIDs(head), chainOIDs(allGCEntries(c))
		tails := dataObjects(ctx)
		for _, oid := range named {
			Expect(tails).To(ContainElement(oid), "a tail k's head names")
			Expect(queued).NotTo(ContainElement(oid), "a tail k's head names, queued for the GC")
		}
		for _, oid := range tails {
			if !slices.Contains(named, oid) {
				Expect(queued).To(ContainElement(oid), "a tail nothing names")
			}
		}
		e, ok := entry()
		if head.Manifest == nil && len(head.Attrs[meta.AttrETag]) == 0 {
			Expect(ok).To(BeFalse(), "an entry %v of data that is gone", e)
			return
		}
		Expect(e.PendingMap).To(BeEmpty(), "ops pending on k's entry")
		Expect([]any{e.Exists, e.Meta.ETag}).To(Equal([]any{true, head.ETag}), "k's entry describes its head")
	}

	type bucketKind struct {
		name string
		olh  bool
		seed func(ctx context.Context)
	}
	kinds := func() []bucketKind {
		return []bucketKind{
			{"an unversioned bucket", false, func(context.Context) {}},
			{"a suspended bucket's plain key", false, func(context.Context) {
				rec.Info.Flags |= meta.BucketVersioned | meta.BucketVersionsSuspended
			}},
			{"a suspended bucket's OLH head", true, func(ctx context.Context) {
				rec.Info.Flags |= meta.BucketVersioned
				mustPut(ctx, meta.ObjKey{Name: "k", Instance: "v1"}, "tag-v1", "one", "")
				rec.Info.Flags |= meta.BucketVersionsSuspended
			}},
		}
	}
	// source is what the copy finds on k, and tails how many tails the copy
	// stores anew.
	type source struct {
		name, body string
		tails      int
		seed       func(ctx context.Context, r denc.Release)
	}
	put := func(body, class string) func(context.Context, denc.Release) {
		return func(ctx context.Context, _ denc.Release) { mustPut(ctx, key, "tag-old", body, class) }
	}
	without := func(names ...string) func(context.Context, denc.Release) {
		return func(ctx context.Context, r denc.Release) {
			put("old", "")(ctx, r)
			c.Edit(testDataPool, "", headOID, func(o *cephstate.Object) {
				for _, name := range names {
					delete(o.Xattrs, name)
				}
			})
		}
	}
	sharing := func() []source { return []source{{"an object with tails", oldBody, 0, put(oldBody, "")}} }
	streamed := func() []source {
		return []source{
			{"a short object", "old", 0, put("old", "")},
			{"an object in another storage class", oldBody, 3, put(oldBody, "COLD")},
		}
	}
	const (
		bigHead    = "an object whose head holds more than a chunk"
		noManifest = "an object without a manifest"
	)
	sources := func() []source {
		return append(append(sharing(), streamed()...), []source{
			{bigHead, oldBody, 3, func(ctx context.Context, r denc.Release) {
				open(ctx, r, "8192")
				s.SetRandForTest(fixedRand(secondPrefix))
				put(oldBody, "")(ctx, r)
				open(ctx, r, overwriteStripe)
				s.SetRandForTest(uniqueRand())
			}},
			{noManifest, "old", 0, without(meta.AttrManifest)},
		}...)
	}
	releases := func() []denc.Release { return []denc.Release{denc.Squid, denc.Tentacle} }
	each := func(srcs []source, what string, body func(ctx SpecContext, kind bucketKind, src source)) {
		for _, r := range releases() {
			for _, kind := range kinds() {
				for _, src := range srcs {
					It(fmt.Sprintf("%s: %s in %s on %s", what, src.name, kind.name, r), cephtest.On(r), func(ctx SpecContext) {
						open(ctx, r, overwriteStripe)
						s.SetRandForTest(uniqueRand())
						kind.seed(ctx)
						src.seed(ctx, r)
						body(ctx, kind, src)
					})
				}
			}
		}
	}
	// eachNamed is each, for a source named without a version and for one that
	// names the null version, which is the same head.
	eachNamed := func(srcs []source, what string, body func(ctx SpecContext, kind bucketKind, src source)) {
		each(srcs, what, body)
		each(srcs, "from versionId=null, "+what, func(ctx SpecContext, kind bucketKind, src source) {
			from.Instance = meta.NullInstance
			if kind.olh && src.name == noManifest {
				st, err := s.PrefetchObject(ctx, rec, from)
				Expect(err).NotTo(HaveOccurred())
				Expect(st.Exists).To(BeFalse(), "an OLH head without a manifest holds no null version")
				return
			}
			body(ctx, kind, src)
		})
	}
	// headWrites takes the writes that store a head.
	headWrites := func(o cephtap.Op) bool { return o.Kind == cephtap.KindWrite && storesHead(o.Write) }
	// atHeadWrite runs fn just before the copy's first head write.
	atHeadWrite := func(fn func()) {
		GinkgoHelper()
		c.On(headWrites).Before(func(context.Context, cephtap.Op) { fn() }).Send()
	}
	deleteK := func(ctx context.Context) {
		GinkgoHelper()
		k := key
		if rec.Info.Versioned() {
			k.Instance = meta.NullInstance
		}
		_, err := s.DeleteObject(ctx, rec, k, op.DeleteParams{})
		Expect(err).NotTo(HaveOccurred())
		settle(s)
	}

	// during is when another request begins and ends while the copy runs: as
	// soon as the copy has read its source, or just before its head write.
	for _, during := range []string{"after the source is read", "before the head write"} {
		named := each
		if during == "before the head write" {
			named = eachNamed
		}
		race := func(ctx context.Context, from *op.ObjectState, other func()) error {
			if during == "before the head write" {
				atHeadWrite(other)
			} else {
				other()
			}
			err := copyFrom(ctx, from)
			settle(s)
			return err
		}
		named(sources(), "leaves the PutObject that ends "+during, func(ctx SpecContext, _ bucketKind, _ source) {
			Expect(race(ctx, prefetch(ctx), func() { mustPut(ctx, key, "tag-new", newBody, "") })).
				To(And(MatchError(op.ErrConcurrentModification), MatchError(op.ErrCopySourceChanged)))
			Expect(stored(ctx)).To(Equal(abbreviated(newBody)), "the write answered 200 has its data")
			Expect(stat(ctx).WriteTag).To(Equal("tag-new\x00"))
			intact(ctx)
		})
		named(sources(), "leaves the key deleted by the DeleteObject that ends "+during, func(ctx SpecContext, kind bucketKind, _ source) {
			err := race(ctx, prefetch(ctx), func() { deleteK(ctx) })
			if kind.olh {
				// The head stays, the key's OLH, without the null version's data.
				Expect(err).To(MatchError(op.ErrConcurrentModification))
				Expect(stored(ctx)).To(Equal("one"), "v1 is current again")
			} else {
				Expect(err).To(MatchError(op.ErrNoSuchKey))
				Expect(c.Object(testDataPool, "", headOID)).To(BeNil(), "the deleted object")
			}
			intact(ctx)
		})
		named(sources(), "is refused by the attribute write that ends "+during, func(ctx SpecContext, _ bucketKind, src source) {
			Expect(race(ctx, prefetch(ctx), func() {
				Expect(s.SetObjectAttrs(ctx, stat(ctx), map[string][]byte{tags.Attr: []byte("new-tags")}, nil)).To(Succeed())
			})).To(MatchError(op.ErrConcurrentModification))
			Expect(stored(ctx)).To(Equal(abbreviated(src.body)))
			Expect(stat(ctx).Attrs).To(HaveKeyWithValue(tags.Attr, []byte("new-tags")))
			Expect(stat(ctx).Attrs).NotTo(HaveKey(meta.AttrMetaPrefix + "new"))
			intact(ctx)
		})
		named(sources(), "is refused by the reader's fence that ends "+during, func(ctx SpecContext, _ bucketKind, src source) {
			Expect(race(ctx, prefetch(ctx), func() {
				_, err := s.FenceHeadForTest(ctx, rec, key)
				Expect(err).NotTo(HaveOccurred())
			})).To(MatchError(op.ErrConcurrentModification))
			Expect(stored(ctx)).To(Equal(abbreviated(src.body)))
			Expect(stat(ctx).Attrs).NotTo(HaveKey(meta.AttrMetaPrefix + "new"))
			intact(ctx)
		})
	}

	// Under memory pressure the read of the source brings none of the head's
	// data, and the copy reads it, from the head it was told of alone.
	eachNamed(append(sharing(), streamed()...), "leaves the PutObject that ends before it reads the head's data", func(ctx SpecContext, _ bucketKind, _ source) {
		from := prefetch(ctx)
		from.ReleaseHead()
		mustPut(ctx, key, "tag-new", newBody, "")
		Expect(copyFrom(ctx, from)).To(MatchError(op.ErrCopySourceChanged))
		settle(s)
		Expect(stored(ctx)).To(Equal(abbreviated(newBody)))
		intact(ctx)
	})

	// A head radosgw wrote before it had write tags and manifests has neither.
	each([]source{{"an object with no manifest and no write tag", "old", 0, without(meta.AttrManifest, meta.AttrIDTag, meta.AttrTailTag)}},
		"lands on the head it read alone", func(ctx SpecContext, kind bucketKind, _ source) {
			from := prefetch(ctx)
			Expect(s.SetObjectAttrs(ctx, stat(ctx), map[string][]byte{tags.Attr: []byte("new-tags")}, nil)).To(Succeed())
			Expect(copyFrom(ctx, from)).To(MatchError(op.ErrConcurrentModification), "the attribute write")
			settle(s)
			Expect(stat(ctx).Attrs).To(HaveKeyWithValue(tags.Attr, []byte("new-tags")))
			mustPut(ctx, key, "tag-new", newBody, "")
			Expect(copyFrom(ctx, from)).To(MatchError(op.ErrConcurrentModification), "the PutObject")
			settle(s)
			Expect(stored(ctx)).To(Equal(abbreviated(newBody)))
			deleteK(ctx)
			if kind.olh {
				Expect(copyFrom(ctx, from)).To(MatchError(op.ErrConcurrentModification), "the OLH head the delete emptied")
				Expect(stored(ctx)).To(Equal("one"))
			} else {
				Expect(copyFrom(ctx, from)).To(MatchError(op.ErrNoSuchKey))
			}
			settle(s)
			intact(ctx)

			without(meta.AttrManifest, meta.AttrIDTag, meta.AttrTailTag)(ctx, s.Release())
			Expect(copyFrom(ctx, prefetch(ctx))).To(Succeed(), "undisturbed")
			settle(s)
			Expect(stored(ctx)).To(Equal("old"))
			Expect(stat(ctx).Attrs).To(HaveKey(meta.AttrMetaPrefix + "new"))
		})

	// A head without a write tag that has a manifest is one another program
	// restored or an old radosgw wrote. Every attribute write gives it a tag.
	untagged := func() []source {
		var out []source
		for _, src := range append(sharing(), streamed()[0]) {
			out = append(out, source{src.name + " without a write tag", src.body, src.tails, func(ctx context.Context, r denc.Release) {
				src.seed(ctx, r)
				c.Edit(testDataPool, "", headOID, func(o *cephstate.Object) {
					Expect(o.Xattrs).To(HaveKey(meta.AttrManifest))
					delete(o.Xattrs, meta.AttrIDTag)
					delete(o.Xattrs, meta.AttrTailTag)
				})
			}})
		}
		return out
	}
	for what, change := range map[string]map[string][]byte{
		"legal hold": {meta.AttrObjectLegalHold: encode(meta.ObjectLegalHold{Status: "ON"})},
		"tagging":    {tags.Attr: []byte("new-tags")},
		"fence":      nil,
	} {
		each(untagged(), "keeps the "+what+" set while it ran", func(ctx SpecContext, _ bucketKind, src source) {
			from := prefetch(ctx)
			if change == nil {
				_, err := s.FenceHeadForTest(ctx, rec, key)
				Expect(err).NotTo(HaveOccurred())
			} else {
				Expect(s.SetObjectAttrs(ctx, stat(ctx), change, nil)).To(Succeed())
			}
			settle(s)
			Expect(copyFrom(ctx, from)).To(MatchError(op.ErrConcurrentModification))
			settle(s)
			for name, value := range change {
				Expect(stat(ctx).Attrs).To(HaveKeyWithValue(name, value))
			}
			Expect(stat(ctx).Attrs).NotTo(HaveKey(meta.AttrMetaPrefix + "new"))
			Expect(stored(ctx)).To(Equal(abbreviated(src.body)))
			intact(ctx)
		})
	}
	each(untagged(), "leaves the key deleted while it ran", func(ctx SpecContext, kind bucketKind, _ source) {
		from := prefetch(ctx)
		deleteK(ctx)
		if kind.olh {
			Expect(copyFrom(ctx, from)).To(MatchError(op.ErrConcurrentModification), "the OLH head the delete emptied")
			Expect(stored(ctx)).To(Equal("one"), "v1 is current again")
		} else {
			Expect(copyFrom(ctx, from)).To(MatchError(op.ErrNoSuchKey))
		}
		settle(s)
		intact(ctx)
	})
	each(untagged(), "leaves the data that replaced it without a write tag either", func(ctx SpecContext, _ bucketKind, _ source) {
		from := prefetch(ctx)
		mustPut(ctx, key, "tag-new", newBody, "")
		settle(s)
		c.Edit(testDataPool, "", headOID, func(o *cephstate.Object) {
			delete(o.Xattrs, meta.AttrIDTag)
			delete(o.Xattrs, meta.AttrTailTag)
		})
		Expect(copyFrom(ctx, from)).To(MatchError(op.ErrConcurrentModification), "the copy")
		settle(s)
		Expect(stored(ctx)).To(Equal(abbreviated(newBody)))
		attrs := maps.Clone(from.Attrs)
		delete(attrs, meta.AttrIDTag)
		delete(attrs, meta.AttrTailTag)
		_, err := s.CopyDataForTest(ctx, from, rec, key, "", attrs, true)
		Expect(err).To(MatchError(op.ErrConcurrentModification), "a lifecycle transition")
		settle(s)
		Expect(stored(ctx)).To(Equal(abbreviated(newBody)))
	})
	each(untagged(), "lands undisturbed", func(ctx SpecContext, _ bucketKind, src source) {
		Expect(copyFrom(ctx, prefetch(ctx))).To(Succeed())
		settle(s)
		Expect(stat(ctx).Attrs).To(HaveKey(meta.AttrMetaPrefix + "new"))
		Expect(stored(ctx)).To(Equal(abbreviated(src.body)))
		intact(ctx)
	})

	for _, r := range releases() {
		It(fmt.Sprintf("is refused, and links nothing, when a removal took the null version before its index completion, on %s", r), cephtest.On(r), func(ctx SpecContext) {
			open(ctx, r, overwriteStripe)
			kinds()[2].seed(ctx)
			mustPut(ctx, key, "tag-old", "old", "")
			from := prefetch(ctx)
			other, err := openOn(ctx, c, nil, driver.Options{Release: &r})
			Expect(err).NotTo(HaveOccurred())
			gate := c.On(cephtap.Calls("bucket_complete_op")).Hold()
			DeferCleanup(gate.Open)
			links := c.Record(cephtap.Calls("bucket_link_olh"))
			answered := make(chan error, 1)
			go func() { answered <- copyFrom(ctx, from) }()
			held := gate.Next(ctx)
			Expect(other.DeleteObject(ctx, rec, meta.ObjKey{Name: "k", Instance: meta.NullInstance}, op.DeleteParams{Again: permitted})).Error().NotTo(HaveOccurred())
			settle(other)
			held.Send()
			gate.Open()
			Eventually(ctx, answered).Should(Receive(&err))
			Expect(err).To(MatchError(op.ErrNoSuchKey))
			settle(s)
			Expect(links.Ops()).To(BeEmpty())
			intact(ctx)
		})
	}

	// ops is the writes and reads of k's head and of its index shard.
	type ops struct{ headWrites, headReads, indexWrites, indexReads int }
	eachNamed(sources(), "costs one guarded head write", func(ctx SpecContext, kind bucketKind, src source) {
		from := prefetch(ctx)
		c.ResetCounters()
		Expect(copyFrom(ctx, from)).To(Succeed())
		settle(s)
		shard := indexShardOID(rec, "k")
		got := ops{c.Writes(testDataPool, "", headOID), c.Reads(testDataPool, "", headOID), c.Writes(rookIndexPool, "", shard), c.Reads(rookIndexPool, "", shard)}
		want := ops{1, 0, 2, 1} // the completion reads the entry (settle)
		if kind.olh {
			want = ops{2, 1, 4, 4}
		}
		if src.name == bigHead {
			want.headReads++ // the rest of the head, past the prefetched chunk
		}
		Expect(got).To(Equal(want))
		Expect(stored(ctx)).To(Equal(abbreviated(src.body)))
		Expect(stat(ctx).Attrs).To(HaveKeyWithValue(meta.AttrMetaPrefix+"new", []byte("1\x00")))
		intact(ctx)
	})

	// An unknown outcome keeps the tails, which the head may name.
	each(streamed(), "keeps its tails when its head write times out", func(ctx SpecContext, _ bucketKind, src source) {
		for _, landed := range []bool{false, true} {
			from, before := prefetch(ctx), len(dataObjects(ctx))
			sent := c.Record(headWrites)
			if landed {
				c.On(headWrites).After(func(_ context.Context, o cephtap.Op) { Expect(o.Err).NotTo(HaveOccurred()) }).LoseReply()
			} else {
				c.On(headWrites).Refuse(cephtap.ETIMEDOUT)
			}
			Expect(copyFrom(ctx, from)).To(MatchError(op.ErrRequestTimedOut))
			settle(s)
			Expect(sent.Ops()).To(HaveLen(1), "head writes sent")
			Expect(dataObjects(ctx)).To(HaveLen(before+src.tails), "the tails the copy stored, its head landed %t", landed)
			Expect(chainOIDs(allGCEntries(c))).To(BeEmpty(), "tails queued")
			Expect(stored(ctx)).To(Equal(abbreviated(src.body)))
			_, has := stat(ctx).Attrs[meta.AttrMetaPrefix+"new"]
			Expect(has).To(Equal(landed), "the copy's head")
			e, _ := entry()
			Expect(e.PendingMap).NotTo(BeEmpty(), "the prepared op is left for a listing to judge")
		}
	})

	// failReads fails the reads of a head until endFailures, which returns how
	// many it failed.
	var failing *cephtap.Arm
	failReads := func() {
		GinkgoHelper()
		failing = c.On(cephtap.Reads, func(o cephtap.Op) bool { return gatedRead(o.Read) }).Every().MayTakeNone().Refuse(cephtap.EIO)
	}
	endFailures := func() int {
		GinkgoHelper()
		Expect(failing).NotTo(BeNil(), "the reads were to fail")
		failing.Disarm()
		n := failing.Hits()
		failing = nil
		return n
	}
	setTags := func(ctx context.Context) {
		GinkgoHelper()
		Expect(s.SetObjectAttrs(ctx, stat(ctx), map[string][]byte{tags.Attr: []byte("new-tags")}, nil)).To(Succeed())
	}
	// An OSD that lost the reply of a write it ran can run it again, and the
	// second run is refused by the head the first one wrote.
	//
	// twice runs write with its head write run twice, between called after the
	// first run, and checks that the write answers as one that timed out.
	twice := func(between func(), write func() error) {
		GinkgoHelper()
		sent := c.Record(headWrites)
		c.On(headWrites).After(func(_ context.Context, o cephtap.Op) {
			Expect(o.Err).NotTo(HaveOccurred(), "the write's first run")
			between()
		}).SendTwice()
		err := write()
		if failing != nil {
			Expect(endFailures()).NotTo(BeZero(), "the head was read")
		}
		settle(s)
		Expect(err).To(MatchError(op.ErrRequestTimedOut))
		Expect(sent.Ops()).To(HaveLen(1), "head writes sent")
	}
	for what, between := range map[string]func(ctx context.Context){
		"":                                      func(context.Context) {},
		", which it cannot read":                func(context.Context) { failReads() },
		", which a tagging has rewritten since": setTags,
	} {
		tagged := strings.Contains(what, "tagging")
		each(streamed(), "keeps the tails of the head it wrote itself"+what, func(ctx SpecContext, _ bucketKind, src source) {
			from := prefetch(ctx)
			twice(func() { between(ctx) }, func() error { return copyFrom(ctx, from) })
			Expect(stored(ctx)).To(Equal(abbreviated(src.body)), "every tail the head names")
			Expect(stat(ctx).Attrs).To(HaveKey(meta.AttrMetaPrefix + "new"))
			if tagged {
				Expect(stat(ctx).Attrs).To(HaveKeyWithValue(tags.Attr, []byte("new-tags")))
			}
			Expect(manifestOIDs(stat(ctx))).To(HaveLen(src.tails))
			e, _ := entry()
			Expect(e.PendingMap).To(HaveLen(1), "the prepared op is left for a listing to judge")
		})

		// A transition streams the object into another class.
		transitioned := func(ctx context.Context, src source, k meta.ObjKey) {
			GinkgoHelper()
			move := func() error {
				st, err := s.StatObject(ctx, rec, k)
				Expect(err).NotTo(HaveOccurred())
				own, err := driver.TransitionAttrsForTest(st)
				Expect(err).NotTo(HaveOccurred())
				_, err = s.CopyDataForTest(ctx, st, rec, k, "COLD", own, true)
				return err
			}
			landed := func() *op.ObjectState {
				GinkgoHelper()
				st, err := s.StatObject(ctx, rec, k)
				Expect(err).NotTo(HaveOccurred())
				Expect(st.StorageClass).To(Equal("COLD"))
				var b bytes.Buffer
				Expect(s.ReadStoredForTest(ctx, st, 0, st.Size, &b)).To(Succeed(), "every tail the head names")
				Expect(abbreviated(b.String())).To(Equal(abbreviated(src.body)))
				return st
			}
			twice(func() { between(ctx) }, move)
			st := landed()
			Expect(manifestOIDs(st)).NotTo(BeEmpty(), "a head in the default class keeps its data in tails")
			if tagged {
				Expect(st.Attrs).To(HaveKeyWithValue(tags.Attr, []byte("new-tags")))
			}
			Expect(move()).To(Succeed(), "the next pass's")
			settle(s)
			Expect(manifestOIDs(landed())).To(HaveLen(len(manifestOIDs(st))))
		}
		moved := []source{
			{"a short object", "old", 0, put("old", "")},
			{"an object with tails", oldBody, 3, put(oldBody, "")},
		}
		each(moved, "has a transition keep the tails of the head it wrote itself"+what, func(ctx SpecContext, _ bucketKind, src source) {
			transitioned(ctx, src, key)
		})
		for _, r := range releases() {
			It(fmt.Sprintf("has a transition of a named version keep the tails of the head it wrote itself%s, on %s", what, r), cephtest.On(r), func(ctx SpecContext) {
				open(ctx, r, overwriteStripe)
				s.SetRandForTest(uniqueRand())
				rec.Info.Flags |= meta.BucketVersioned
				v1 := meta.ObjKey{Name: "k", Instance: "v1"}
				mustPut(ctx, v1, "tag-v1", oldBody, "")
				transitioned(ctx, source{body: oldBody}, v1)
			})
		}
	}
	each(streamed(), "keeps its tails when it cannot read what refused it", func(ctx SpecContext, _ bucketKind, src source) {
		from, before := prefetch(ctx), len(dataObjects(ctx))
		atHeadWrite(func() {
			_, err := s.FenceHeadForTest(ctx, rec, key)
			Expect(err).NotTo(HaveOccurred())
			failReads()
		})
		Expect(copyFrom(ctx, from)).To(MatchError(op.ErrRequestTimedOut))
		Expect(endFailures()).NotTo(BeZero(), "the head was read")
		settle(s)
		Expect(dataObjects(ctx)).To(HaveLen(before + src.tails))
		Expect(stored(ctx)).To(Equal(abbreviated(src.body)))
	})

	each(sharing(), "answers 409 without reading what refused it, having no tail to free", func(ctx SpecContext, _ bucketKind, src source) {
		from := prefetch(ctx)
		atHeadWrite(func() {
			_, err := s.FenceHeadForTest(ctx, rec, key)
			Expect(err).NotTo(HaveOccurred())
			failReads()
		})
		Expect(copyFrom(ctx, from)).To(MatchError(op.ErrConcurrentModification))
		Expect(endFailures()).To(BeZero(), "no read of what refused it")
		settle(s)
		Expect(stored(ctx)).To(Equal(abbreviated(src.body)))
		intact(ctx)
	})

	each(sources(), "takes the bucket's default retention, which a transition does not", func(ctx SpecContext, _ bucketKind, _ source) {
		rule := meta.DefaultRetention{Mode: "GOVERNANCE", Days: 3}
		rec.Info.Flags |= meta.BucketObjLockEnabled
		rec.Info.SetObjectLock(meta.ObjectLock{Enabled: true, Rule: &meta.ObjectLockRule{DefaultRetention: rule}})
		st := stat(ctx)
		own, err := driver.TransitionAttrsForTest(st)
		Expect(err).NotTo(HaveOccurred())
		Expect(s.CopyDataForTest(ctx, st, rec, key, "COLD", own, true)).Error().NotTo(HaveOccurred(), "the transition")
		settle(s)
		Expect(stat(ctx).Attrs).NotTo(HaveKey(meta.AttrObjectRetention), "after a transition")
		Expect(copyFrom(ctx, prefetch(ctx))).To(Succeed())
		settle(s)
		st = stat(ctx)
		Expect(st.Attrs).To(HaveKeyWithValue(meta.AttrObjectRetention,
			encode(meta.ObjectRetention{Mode: "GOVERNANCE", RetainUntil: objectlock.LockUntil(rule, st.Mtime)})), "after a copy")
	})

	// Copies that name k on both sides and are not onto the version they read.
	for _, r := range releases() {
		for _, body := range []string{"one", oldBody} {
			It(fmt.Sprintf("is none from a named current version to the null version, of %d bytes on %s", len(body), r), cephtest.On(r), func(ctx SpecContext) {
				open(ctx, r, overwriteStripe)
				s.SetRandForTest(uniqueRand())
				rec.Info.Flags |= meta.BucketVersioned
				mustPut(ctx, meta.ObjKey{Name: "k", Instance: "v1"}, "tag-v1", body, "")
				rec.Info.Flags |= meta.BucketVersionsSuspended
				from := prefetch(ctx)
				Expect(from.Key.Instance).To(Equal("v1"))
				mustPut(ctx, key, "tag-new", newBody, "")
				Expect(copyFrom(ctx, from)).To(Succeed(), "an overwrite like any other")
				settle(s)
				Expect(stored(ctx)).To(Equal(abbreviated(body)))
			})
			It(fmt.Sprintf("is none from the same key of another bucket, of %d bytes on %s", len(body), r), cephtest.On(r), func(ctx SpecContext) {
				open(ctx, r, overwriteStripe)
				s.SetRandForTest(uniqueRand())
				mustPut(ctx, key, "tag-old", body, "")
				from := prefetch(ctx)
				other := *from.Bucket
				other.Info.Bucket.ID += "x"
				from.Bucket = &other
				mustPut(ctx, key, "tag-new", newBody, "")
				Expect(copyFrom(ctx, from)).To(Succeed(), "an overwrite like any other")
			})
		}
	}
})
