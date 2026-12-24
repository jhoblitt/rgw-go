package driver_test

import (
	"bytes"
	"context"
	"fmt"
	"maps"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jhoblitt/rgw-go/internal/acl"
	rgwcls "github.com/jhoblitt/rgw-go/internal/cls/rgw"
	"github.com/jhoblitt/rgw-go/internal/denc"
	"github.com/jhoblitt/rgw-go/internal/driver"
	"github.com/jhoblitt/rgw-go/internal/meta"
	"github.com/jhoblitt/rgw-go/internal/op"
	"github.com/jhoblitt/rgw-go/internal/radosclient"
	"github.com/jhoblitt/rgw-go/internal/tags"
	"github.com/jhoblitt/rgw-go/internal/testutil/fakerados"
)

// headWritesOf numbers the head writes sent while it is armed, from 1, and
// runs fn just before each: the first of an unconditional write is its
// exclusive create, the second its first guarded write. A head write fn
// itself sends is not counted.
type headWritesOf struct {
	n    atomic.Int32
	busy atomic.Bool
	fn   func(attempt int)
}

func (h *headWritesOf) around(w *radosclient.WriteOp, send sendFunc) (uint64, error) {
	if storesHead(w) && h.busy.CompareAndSwap(false, true) {
		h.fn(int(h.n.Add(1)))
		h.busy.Store(false)
	}
	return send()
}

// The bodies of the old object, of a write over it and of a copy's source,
// each with three tails at overwriteStripe.
var (
	oldBody = strings.Repeat("old....", 2000)
	newBody = strings.Repeat("new....", 2000)
	srcBody = strings.Repeat("source.", 2000)
)

// overwriteStripe is the chunk and the stripe of the specs' stores, in bytes.
const overwriteStripe = "4096"

// An overwrite compares the write tag of the head it read. An attribute
// write, a reader's fence and the key's first OLH modification move that tag
// and leave the object's data, so a refused compare alone does not say that
// another write won.
var _ = Describe("an overwrite whose compare is refused", func() {
	var (
		c     *fakerados.Cluster
		ac    *aroundCluster
		s     *driver.Store
		rec   *op.BucketRecord
		clock atomic.Int64
		shard string
		attrs map[string][]byte

		key, src meta.ObjKey
	)
	now := func() time.Time { return time.Unix(0, clock.Add(int64(time.Millisecond))).UTC() }

	put := func(ctx context.Context, k meta.ObjKey, tag, body string, p op.PutParams) error {
		p.Attrs, p.Size, p.Tag = attrs, int64(len(body)), tag
		_, err := s.PutObject(ctx, rec, k, strings.NewReader(body), p)
		return err
	}
	mustPut := func(ctx context.Context, k meta.ObjKey, tag, body string) {
		GinkgoHelper()
		Expect(put(ctx, k, tag, body, op.PutParams{})).To(Succeed(), "the put of %s under %s", k.Name, tag)
		settle(s)
	}
	stat := func(ctx context.Context) *op.ObjectState {
		GinkgoHelper()
		st, err := s.StatObject(ctx, rec, key)
		Expect(err).NotTo(HaveOccurred(), "stat of k")
		return st
	}

	// The three states of the key an overwrite can meet: a bucket never
	// versioned, a suspended one whose key has no OLH, and a suspended one
	// whose null version lives on the key's OLH head.
	type bucketKind struct {
		name string
		seed func(ctx context.Context)
	}
	kinds := func() []bucketKind {
		return []bucketKind{
			{"an unversioned bucket", func(ctx context.Context) { mustPut(ctx, key, "tag-old", oldBody) }},
			{"a suspended bucket's plain key", func(ctx context.Context) {
				rec.Info.Flags |= meta.BucketVersioned | meta.BucketVersionsSuspended
				mustPut(ctx, key, "tag-old", oldBody)
			}},
			{"a suspended bucket's OLH head", func(ctx context.Context) {
				rec.Info.Flags |= meta.BucketVersioned
				mustPut(ctx, meta.ObjKey{Name: "k", Instance: "v1"}, "tag-v1", "one")
				rec.Info.Flags |= meta.BucketVersionsSuspended
				mustPut(ctx, key, "tag-old", oldBody)
			}},
		}
	}
	// writer is an overwrite of k: prepare sends all it needs first and
	// returns the write, and body is what the write stores.
	type writer struct {
		name    string
		body    string
		prepare func(ctx context.Context) func(ctx context.Context) error
	}
	copyOf := func(body string) func(ctx context.Context) func(ctx context.Context) error {
		return func(ctx context.Context) func(ctx context.Context) error {
			GinkgoHelper()
			mustPut(ctx, src, "tag-src", body)
			from, err := s.PrefetchObject(ctx, rec, src)
			Expect(err).NotTo(HaveOccurred())
			return func(ctx context.Context) error {
				_, cerr := s.CopyObject(ctx, from, rec, key, op.CopyParams{Attrs: attrs, ReplaceAttrs: true, Tag: "tx-copy"})
				return cerr
			}
		}
	}
	writers := func() []writer {
		return []writer{
			{"PutObject", newBody, func(context.Context) func(context.Context) error {
				return func(ctx context.Context) error { return put(ctx, key, "tag-w", newBody, op.PutParams{}) }
			}},
			{"PutObject with If-Match *", newBody, func(context.Context) func(context.Context) error {
				return func(ctx context.Context) error { return put(ctx, key, "tag-w", newBody, op.PutParams{IfMatch: "*"}) }
			}},
			{"CopyObject that streams", "source", copyOf("source")},
			{"CopyObject that shares tails", srcBody, copyOf(srcBody)},
			{"CompleteMultipartUpload", "a part's data", func(ctx context.Context) func(context.Context) error {
				GinkgoHelper()
				up, err := s.CreateUpload(ctx, rec, key, op.UploadParams{
					Owner: initiator, OwnerName: "Alice", Placement: meta.PlacementRule{Name: "default-placement"}, Attrs: attrsWithACL(initiator),
				})
				Expect(err).NotTo(HaveOccurred())
				part, err := s.PutPart(ctx, up, 1, strings.NewReader("a part's data"),
					op.PutParams{Attrs: map[string][]byte{meta.AttrACL: attrs[meta.AttrACL]}, Size: 13})
				Expect(err).NotTo(HaveOccurred())
				settle(s)
				return func(ctx context.Context) error {
					_, cerr := s.Complete(ctx, up, []op.CompletePart{{Number: 1, ETag: `"` + part.ETag + `"`}})
					return cerr
				}
			}},
		}
	}
	// toucher changes k's write tag and leaves its data.
	type toucher struct {
		name string
		do   func(ctx context.Context) error
	}
	setAttr := func(name, value string) func(ctx context.Context) error {
		return func(ctx context.Context) error {
			st, err := s.StatObject(ctx, rec, key)
			if err != nil {
				return err
			}
			return s.SetObjectAttrs(ctx, st, map[string][]byte{name: []byte(value)}, nil)
		}
	}
	touchers := func() []toucher {
		return []toucher{
			{"PutObjectTagging", setAttr(tags.Attr, "old-tags")},
			{"PutObjectAcl", func(ctx context.Context) error {
				return setAttr(meta.AttrACL, string(encode(acl.DefaultPolicy(alice, "Mallory"))))(ctx)
			}},
			{"DeleteObjectTagging", func(ctx context.Context) error {
				st, err := s.StatObject(ctx, rec, key)
				if err != nil {
					return err
				}
				return s.SetObjectAttrs(ctx, st, nil, []string{tags.Attr})
			}},
			{"tags another gateway writes", func(context.Context) error {
				x := c.Object(testDataPool, "", putBucketID+"_k").Xattrs
				x[meta.AttrIDTag], x[tags.Attr] = []byte("another-gateway\x00"), []byte("old-tags")
				return nil
			}},
			{"a reader's fence", func(ctx context.Context) error {
				_, err := s.FenceHeadForTest(ctx, rec, key)
				return err
			}},
			{"the key's first OLH modification", func(ctx context.Context) error {
				st, err := s.ReadOLHHeadForTest(ctx, rec, key)
				if err != nil {
					return err
				}
				_, _, err = s.OLHInitModificationForTest(ctx, st, nil)
				return err
			}},
			{"a copy onto itself that shares its tails", func(ctx context.Context) error {
				st, err := s.PrefetchObject(ctx, rec, key)
				if err != nil {
					return err
				}
				_, err = s.CopyObject(ctx, st, rec, key, op.CopyParams{Attrs: attrs, ReplaceAttrs: true, Tag: "tx-self"})
				return err
			}},
			{"a lifecycle transition", func(ctx context.Context) error {
				st, err := s.StatObject(ctx, rec, key)
				if err != nil {
					return err
				}
				own, err := driver.TransitionAttrsForTest(st)
				if err != nil {
					return err
				}
				_, err = s.CopyDataForTest(ctx, st, rec, key, "COLD", own, true)
				return err
			}},
			// v20.2.4's restore from the cloud: the ETag header as the remote
			// sent it, the old mtime.
			{"a cloud restore", func(context.Context) error {
				x := c.Object(testDataPool, "", putBucketID+"_k").Xattrs
				x[meta.AttrIDTag], x[meta.AttrTailTag] = []byte("restore\x00"), []byte("restore\x00")
				x[meta.AttrETag] = []byte(`"` + string(x[meta.AttrETag]) + `"`)
				return nil
			}},
			{"a DeleteObject", func(ctx context.Context) error {
				k := key
				if rec.Info.Versioned() {
					k.Instance = meta.NullInstance
				}
				_, err := s.DeleteObject(ctx, rec, k, op.DeleteParams{})
				return err
			}},
		}
	}

	setUp := func() {
		key, src = meta.ObjKey{Name: "k"}, meta.ObjKey{Name: "src"}
		clock.Store(time.Date(2026, 12, 22, 12, 0, 0, 0, time.UTC).UnixNano())
		c = newPutCluster()
		c.SetClock(now)
		ac = &aroundCluster{Cluster: c}
		rec = testBucket(putBucketID, 11)
		rec.Info.Quota = meta.Quota{MaxSize: -1, MaxObjects: -1, Enabled: true}
		seedShards(c, rec)
		seedRecordInstance(c, rec)
		shard = indexShardOID(rec, "k")
		attrs = map[string][]byte{meta.AttrACL: encode(acl.DefaultPolicy(alice, "Alice"))}
	}
	BeforeEach(func() {
		setUp()
		DeferCleanup(func() {
			ac.set(nil)
			settle(s)
		})
	})
	open := func(ctx context.Context, r denc.Release) {
		GinkgoHelper()
		var err error
		s, err = driver.Open(ctx, ac, conf(map[string]string{"rgw_max_chunk_size": overwriteStripe, "rgw_obj_stripe_size": overwriteStripe}), driver.Options{Release: &r})
		Expect(err).NotTo(HaveOccurred())
		driver.SetClock(s, now)
		s.SetReshardWaitForTest(0)
		s.SetRandForTest(uniqueRand())
		driver.SetCondSleepForTest(s, func(context.Context, time.Duration) error { return nil })
	}
	// atHeadWrites runs fn just before every head write from here on.
	atHeadWrites := func(fn func(attempt int)) *headWritesOf {
		h := &headWritesOf{fn: fn}
		ac.set(h.around)
		return h
	}
	// stored is what a GET of k returns.
	stored := func(ctx context.Context) string {
		GinkgoHelper()
		st := stat(ctx)
		var b bytes.Buffer
		Expect(s.ReadStoredForTest(ctx, st, 0, st.Size, &b)).To(Succeed(), "reading k")
		return b.String()
	}
	// abbreviated keeps a failure over a body of megabytes readable.
	abbreviated := func(s string) string {
		if len(s) > 32 {
			return fmt.Sprintf("%s...(%d bytes)", s[:32], len(s))
		}
		return s
	}
	// entry is the index entry the class reads for k's data: the plain one,
	// or the null version's behind a version marker.
	entry := func() rgwcls.DirEntry {
		GinkgoHelper()
		e, ok := c.Entry(rookIndexPool, "", shard, "k")
		if ok && e.Flags&rgwcls.FlagVerMarker != 0 {
			e, ok = c.InstanceEntry(rookIndexPool, "", shard, rgwcls.ObjKey{Name: "k"})
		}
		Expect(ok).To(BeTrue(), "k's index entry")
		return e
	}
	// tailsIntact checks that no tail the head st names is gone or queued for
	// the GC.
	tailsIntact := func(st *op.ObjectState) {
		GinkgoHelper()
		queued := chainOIDs(allGCEntries(c))
		for _, oid := range manifestOIDs(st) {
			Expect(c.Object(testDataPool, "", oid)).NotTo(BeNil(), "stripe %s of k", oid)
			Expect(queued).NotTo(ContainElement(oid), "a stripe k's head names, queued for the GC")
		}
		Expect(queued).To(HaveLen(len(slices.Compact(slices.Sorted(slices.Values(queued))))), "each stripe is queued once")
	}
	// intact checks k's head against its index entry and its tails: the entry
	// is the head's write's and nothing is pending on it, and no tail the
	// head names is gone or queued for the GC.
	intact := func(ctx context.Context) {
		GinkgoHelper()
		st, e := stat(ctx), entry()
		Expect(e.PendingMap).To(BeEmpty(), "ops pending on k's entry")
		Expect([]any{e.Exists, e.Meta.ETag, e.Meta.AccountedSize, e.Tag}).
			To(Equal([]any{true, st.ETag, st.Size, strings.TrimSuffix(st.WriteTag, "\x00")}), "k's entry describes its head")
		tailsIntact(st)
	}
	// orphans is the data objects no head and no GC entry names, which leak.
	orphans := func(ctx context.Context) []string {
		GinkgoHelper()
		named := chainOIDs(allGCEntries(c))
		for _, k := range []meta.ObjKey{key, src} {
			if st, err := s.ReadOLHHeadForTest(ctx, rec, k); err == nil && st.Exists {
				named = append(append(named, manifestOIDs(st)...), putBucketID+"_"+k.Name)
			}
		}
		var out []string
		for _, oid := range poolObjects(ctx, c, testDataPool, "") {
			if !slices.Contains(named, oid) && !strings.Contains(oid, "v1") {
				out = append(out, oid)
			}
		}
		return out
	}
	// first is the first head write of w that compares the head it read.
	first := func(w writer) int {
		if strings.Contains(w.name, "If-Match") {
			return 1
		}
		return 2
	}
	releases := func() []denc.Release { return []denc.Release{denc.Squid, denc.Tentacle} }
	eachOf := func(ws []writer, what string, body func(ctx SpecContext, kind bucketKind, w writer)) {
		for _, r := range releases() {
			for _, kind := range kinds() {
				for _, w := range ws {
					It(fmt.Sprintf("%s: %s in %s on %s", what, w.name, kind.name, r), func(ctx SpecContext) {
						open(ctx, r)
						kind.seed(ctx)
						body(ctx, kind, w)
					})
				}
			}
		}
	}

	each := func(what string, body func(ctx SpecContext, kind bucketKind, w writer)) {
		eachOf(writers(), what, body)
	}
	unconditional := func() []writer {
		return slices.DeleteFunc(writers(), func(w writer) bool { return first(w) == 1 })
	}

	for _, t := range touchers() {
		each("lands over "+t.name, func(ctx SpecContext, kind bucketKind, w writer) {
			write := w.prepare(ctx)
			var terr error
			ran := false
			atHeadWrites(func(attempt int) {
				if attempt == first(w) {
					ran, terr = true, t.do(ctx)
				}
			})
			err := write(ctx)
			ac.set(nil)
			settle(s)
			Expect(ran).To(BeTrue(), "%s ran", t.name)
			Expect(terr).NotTo(HaveOccurred(), "%s", t.name)
			if strings.Contains(w.name, "If-Match") && t.name == "a DeleteObject" && kind.name != kinds()[2].name {
				// On the OLH head the key's version v1 is current again, and
				// satisfies the condition.
				Expect(err).To(Or(MatchError(op.ErrNoSuchKey), MatchError(op.ErrPreconditionFailed)), "the condition no longer holds")
				return
			}
			Expect(err).NotTo(HaveOccurred(), "the write")
			Expect(abbreviated(stored(ctx))).To(Equal(abbreviated(w.body)), "a write answered 200 has its data")
			st := stat(ctx)
			Expect(st.Attrs).NotTo(HaveKey(tags.Attr), "the old object's tags")
			Expect(st.Attrs[meta.AttrACL]).To(Or(Equal(attrs[meta.AttrACL]), Equal(attrsWithACL(initiator)[meta.AttrACL])), "the write's own ACL")
			intact(ctx)
			if w.name != "CompleteMultipartUpload" {
				Expect(orphans(ctx)).To(BeEmpty(), "data nothing names")
			}
		})
	}

	// The fence as the readers of the unlisted-version record send it, a
	// lifecycle pass or a bucket delete judging the head and a purge not: a
	// removal stopped after its prepare had a null write give way to it.
	for _, r := range releases() {
		for _, w := range writers() {
			for _, purge := range []bool{false, true} {
				It(fmt.Sprintf("lands over the fence of a reader that lists the null version again: %s, purge %t, on %s", w.name, purge, r), func(ctx SpecContext) {
					open(ctx, r)
					kinds()[2].seed(ctx)
					write := w.prepare(ctx)
					Expect(s.NewIndexOpForTest(rec, key, "stopped").Prepare(ctx, rgwcls.OpDel)).To(Succeed())
					Expect(put(ctx, key, "tag-held", oldBody, op.PutParams{})).To(MatchError(op.ErrSlowDown), "the null write that gives way")
					clock.Add(int64(130*time.Second) + int64(driver.UnlistedSettle))
					settle(s)
					var before, after string
					atHeadWrites(func(attempt int) {
						if attempt != first(w) {
							return
						}
						before = stat(ctx).WriteTag
						relist := s.RelistUnlistedForTest
						if purge {
							relist = s.RelistUnlisted
						}
						_, err := relist(ctx, rec)
						Expect(err).NotTo(HaveOccurred())
						after = stat(ctx).WriteTag
					})
					Expect(write(ctx)).To(Succeed())
					ac.set(nil)
					settle(s)
					Expect(after).NotTo(Equal(before), "the reader fenced the head")
					Expect(abbreviated(stored(ctx))).To(Equal(abbreviated(w.body)), "a write answered 200 has its data")
					intact(ctx)
				})
			}
		}
	}

	// A delete of the null version that stopped after its unlink left the
	// removal of its data logged, and whoever replays the log, a reader, a
	// lifecycle pass or another write, empties the OLH head, which stays for
	// the other versions or goes with the last one.
	for _, r := range releases() {
		for _, w := range unconditional() {
			for _, alone := range []bool{false, true} {
				for what, at := range map[string]struct{ fence, replay int }{
					"a replay":                       {0, 2},
					"a fence and a replay":           {2, 2},
					"a fence, and then by a replay,": {2, 3},
				} {
					It(fmt.Sprintf("lands on the head %s of a logged removal emptied: %s, the key's one version %t, on %s", what, w.name, alone, r), func(ctx SpecContext) {
						open(ctx, r)
						kinds()[2].seed(ctx)
						if alone {
							_, err := s.DeleteObject(ctx, rec, meta.ObjKey{Name: "k", Instance: "v1"}, op.DeleteParams{})
							Expect(err).NotTo(HaveOccurred())
							settle(s)
						}
						write := w.prepare(ctx)
						h := atHeadWrites(func(attempt int) {
							if attempt == 1 {
								Expect(s.UnlinkObjInstanceForTest(ctx, rec, key, driver.OLHUnlink{NullVersion: true, SkipUpdate: true})).To(Succeed())
							}
							if attempt == at.fence {
								_, err := s.FenceHeadForTest(ctx, rec, key)
								Expect(err).NotTo(HaveOccurred())
							}
							if attempt == at.replay {
								st, err := s.ReadOLHHeadForTest(ctx, rec, key)
								Expect(err).NotTo(HaveOccurred())
								Expect(s.UpdateOLHForTest(ctx, rec, st)).To(Succeed())
								st, err = s.ReadOLHHeadForTest(ctx, rec, key)
								Expect(err).NotTo(HaveOccurred())
								Expect(st.Attrs).NotTo(HaveKey(meta.AttrETag), "the old data is gone")
								Expect(st.Exists).To(Equal(!alone), "the OLH head")
							}
						})
						Expect(write(ctx)).To(Succeed())
						ac.set(nil)
						settle(s)
						Expect(int(h.n.Load())).To(Equal(at.replay+1), "head writes sent")
						Expect(abbreviated(stored(ctx))).To(Equal(abbreviated(w.body)), "a write answered 200 has its data")
						intact(ctx)
					})
				}
			}
		}
	}

	each("leaves another write's data", func(ctx SpecContext, _ bucketKind, w writer) {
		write := w.prepare(ctx)
		atHeadWrites(func(attempt int) {
			if attempt == first(w) {
				mustPut(ctx, key, "tag-other", "another write's")
			}
		})
		Expect(write(ctx)).To(Succeed(), "radosgw's answer to a lost race")
		ac.set(nil)
		settle(s)
		Expect(stored(ctx)).To(Equal("another write's"))
		intact(ctx)
		if w.name != "CompleteMultipartUpload" {
			Expect(orphans(ctx)).To(BeEmpty(), "the lost write's data is freed")
		}
	})

	each("answers SlowDown once a fence has met every attempt", func(ctx SpecContext, _ bucketKind, w writer) {
		write := w.prepare(ctx)
		h := atHeadWrites(func(int) {
			_, err := s.FenceHeadForTest(ctx, rec, key)
			Expect(err).NotTo(HaveOccurred())
		})
		Expect(write(ctx)).To(MatchError(op.ErrSlowDown))
		ac.set(nil)
		settle(s)
		Expect(int(h.n.Load())).To(Equal(driver.OLHAttempts+first(w)-1), "head writes sent")
		Expect(abbreviated(stored(ctx))).To(Equal(abbreviated(oldBody)), "the old object stands")
		Expect(entry().PendingMap).To(BeEmpty(), "ops pending on k's entry")
		if w.name != "CompleteMultipartUpload" {
			Expect(orphans(ctx)).To(BeEmpty(), "the refused write's data is freed")
			return
		}
		Expect(write(ctx)).To(Succeed(), "the upload is kept, and its completion sent again lands")
		settle(s)
		Expect(stored(ctx)).To(Equal(w.body))
	})

	each("sends nothing more after an attempt that timed out and may land yet", func(ctx SpecContext, _ bucketKind, w writer) {
		write := w.prepare(ctx)
		h := &headWritesOf{fn: func(attempt int) {
			if attempt == first(w) {
				Expect(touchers()[0].do(ctx)).To(Succeed())
			}
		}}
		ac.set(func(o *radosclient.WriteOp, send sendFunc) (uint64, error) {
			before := h.n.Load()
			return h.around(o, func() (uint64, error) {
				if h.n.Load() == int32(first(w)+1) && before != h.n.Load() {
					return 0, &radosclient.Error{Errno: int32(syscall.ETIMEDOUT), Op: "write"}
				}
				return send()
			})
		})
		Expect(write(ctx)).To(MatchError(op.ErrRequestTimedOut))
		ac.set(nil)
		settle(s)
		Expect(int(h.n.Load())).To(Equal(first(w)+1), "head writes sent")
		Expect(abbreviated(stored(ctx))).To(Equal(abbreviated(oldBody)))
		Expect(chainOIDs(allGCEntries(c))).To(BeEmpty(), "the tails the write names once it lands")
	})

	each("sends nothing more once an attempt's outcome is unknown", func(ctx SpecContext, _ bucketKind, w writer) {
		write := w.prepare(ctx)
		h := &headWritesOf{fn: func(attempt int) {
			if attempt == first(w) {
				Expect(touchers()[0].do(ctx)).To(Succeed())
			}
		}}
		ac.set(func(o *radosclient.WriteOp, send sendFunc) (uint64, error) {
			before := h.n.Load()
			ver, err := h.around(o, send)
			if h.n.Load() == int32(first(w)+1) && before != h.n.Load() {
				Expect(err).NotTo(HaveOccurred(), "the second guarded write lands")
				return 0, &radosclient.Error{Errno: int32(syscall.ETIMEDOUT), Op: "write"}
			}
			return ver, err
		})
		Expect(write(ctx)).To(MatchError(op.ErrRequestTimedOut))
		ac.set(nil)
		settle(s)
		Expect(int(h.n.Load())).To(Equal(first(w)+1), "head writes sent")
		Expect(abbreviated(stored(ctx))).To(Equal(abbreviated(w.body)), "the write that timed out had landed")
		Expect(chainOIDs(allGCEntries(c))).To(BeEmpty(), "nothing the head names, and nothing twice, is queued")
		Expect(entry().PendingMap).To(HaveLen(1), "the one prepared op is left for a listing to judge")
	})

	// An OSD that lost the reply of a write it ran can run it again, and the
	// second run is refused by what the first one wrote.
	twice := func(ctx context.Context, w writer, attempt int, write func(context.Context) error) {
		GinkgoHelper()
		h := &headWritesOf{fn: func(int) {}}
		ran := false
		ac.set(func(o *radosclient.WriteOp, send sendFunc) (uint64, error) {
			before := h.n.Load()
			ver, err := h.around(o, send)
			if int(h.n.Load()) == attempt && int(before) == attempt-1 {
				Expect(err).NotTo(HaveOccurred(), "the write's first run")
				ran = true
				return send()
			}
			return ver, err
		})
		err := write(ctx)
		ac.set(nil)
		settle(s)
		Expect(ran).To(BeTrue(), "a head write ran twice")
		Expect(err).To(MatchError(op.ErrRequestTimedOut))
		Expect(int(h.n.Load())).To(Equal(attempt), "head writes sent")
		Expect(abbreviated(stored(ctx))).To(Equal(abbreviated(w.body)))
		Expect(chainOIDs(allGCEntries(c))).NotTo(ContainElement(BeElementOf(append(manifestOIDs(stat(ctx)), "none"))), "a tail the head names")
	}
	each("keeps its tails when it finds the head it wrote itself", func(ctx SpecContext, _ bucketKind, w writer) {
		twice(ctx, w, first(w), w.prepare(ctx))
	})
	for _, r := range releases() {
		for _, w := range unconditional() {
			It(fmt.Sprintf("keeps its tails when it finds the head it created itself: %s on %s", w.name, r), func(ctx SpecContext) {
				open(ctx, r)
				twice(ctx, w, 1, w.prepare(ctx))
			})
		}
	}

	// failReads fails every read of a head from here on with errno.
	failReads := func(errno syscall.Errno) {
		ac.setReadCtx(func(_ context.Context, o *radosclient.ReadOp) error {
			if gatedRead(o) {
				return &radosclient.Error{Errno: int32(errno), Op: "read"}
			}
			return nil
		})
	}
	// What refused a head write is only known from the head. Unread, it may be
	// the write's own first run, whose head names the write's tails.
	for _, errno := range []syscall.Errno{syscall.EIO, syscall.ETIMEDOUT} {
		each(fmt.Sprintf("keeps its data and answers that its outcome is unknown when reading the head again fails with %v", errno), func(ctx SpecContext, _ bucketKind, w writer) {
			write := w.prepare(ctx)
			h := atHeadWrites(func(attempt int) {
				if attempt == first(w) {
					Expect(touchers()[0].do(ctx)).To(Succeed())
					failReads(errno)
				}
			})
			err := write(ctx)
			ac.setReadCtx(nil)
			ac.set(nil)
			settle(s)
			Expect(err).To(MatchError(op.ErrRequestTimedOut))
			Expect(err).To(MatchError(ContainSubstring("may have landed")))
			Expect(int(h.n.Load())).To(Equal(first(w)), "head writes sent")
			Expect(abbreviated(stored(ctx))).To(Equal(abbreviated(oldBody)), "the old object stands")
			Expect(chainOIDs(allGCEntries(c))).To(BeEmpty(), "tails queued")
			if w.body == newBody {
				Expect(orphans(ctx)).To(HaveLen(3), "the write's tails, which its head would name")
			}
			Expect(entry().PendingMap).To(HaveLen(1), "the one prepared op is left for a listing to judge")
			if w.name == "CompleteMultipartUpload" {
				Expect(write(ctx)).To(MatchError(op.ErrNoSuchUpload), "the record of the first completion, whose head is not there")
				Expect(abbreviated(stored(ctx))).To(Equal(abbreviated(oldBody)))
			}
		})
		each(fmt.Sprintf("keeps the tails of the head it wrote itself when reading it fails with %v", errno), func(ctx SpecContext, _ bucketKind, w writer) {
			write := w.prepare(ctx)
			h := &headWritesOf{fn: func(int) {}}
			ac.set(func(o *radosclient.WriteOp, send sendFunc) (uint64, error) {
				before := h.n.Load()
				ver, err := h.around(o, send)
				if int(before) == first(w)-1 && int(h.n.Load()) == first(w) {
					Expect(err).NotTo(HaveOccurred(), "the write's first run")
					failReads(errno)
					return send()
				}
				return ver, err
			})
			Expect(write(ctx)).To(MatchError(op.ErrRequestTimedOut))
			ac.setReadCtx(nil)
			ac.set(nil)
			settle(s)
			Expect(abbreviated(stored(ctx))).To(Equal(abbreviated(w.body)))
			for _, oid := range manifestOIDs(stat(ctx)) {
				Expect(c.Object(testDataPool, "", oid)).NotTo(BeNil(), "stripe %s of the head", oid)
				Expect(chainOIDs(allGCEntries(c))).NotTo(ContainElement(oid), "a stripe the head names")
			}
		})
	}

	// nullBehindMarker leaves the null version on the key's OLH head and a
	// delete marker current.
	nullBehindMarker := func(ctx context.Context) {
		GinkgoHelper()
		kinds()[2].seed(ctx)
		enabled := *rec
		enabled.Info.Flags &^= meta.BucketVersionsSuspended
		_, err := s.DeleteObject(ctx, &enabled, key, op.DeleteParams{})
		Expect(err).NotTo(HaveOccurred())
		settle(s)
	}

	// A write in place takes the version's lock with its data. The record of a
	// request that began before the lock could be written has no object lock.
	future := func() time.Time { return time.Date(2030, 1, 1, 0, 0, 0, 0, time.UTC) }
	locks := func() map[string]map[string][]byte {
		return map[string]map[string][]byte{
			"a legal hold":           {meta.AttrObjectLegalHold: encode(meta.ObjectLegalHold{Status: "ON"})},
			"a COMPLIANCE retention": {meta.AttrObjectRetention: encode(meta.ObjectRetention{Mode: "COMPLIANCE", RetainUntil: future()})},
			"a GOVERNANCE retention": {meta.AttrObjectRetention: encode(meta.ObjectRetention{Mode: "GOVERNANCE", RetainUntil: future()})},
		}
	}
	lockable := func() []writer {
		return append(writers(),
			writer{"PutObject with If-Match ETag", newBody, func(context.Context) func(context.Context) error {
				return func(ctx context.Context) error {
					return put(ctx, key, "tag-w", newBody, op.PutParams{IfMatch: md5hex(oldBody)})
				}
			}},
			writer{"PutObject with If-None-Match ETag", newBody, func(context.Context) func(context.Context) error {
				return func(ctx context.Context) error {
					return put(ctx, key, "tag-w", newBody, op.PutParams{IfNoneMatch: md5hex("other")})
				}
			}})
	}
	for lock := range locks() {
		for _, current := range []bool{false, true} {
			eachOf(lockable(), fmt.Sprintf("leaves a version %s was put on since it read the head, its record with object lock %t", lock, current), func(ctx SpecContext, _ bucketKind, w writer) {
				if current {
					rec.Info.Flags |= meta.BucketObjLockEnabled
				}
				write := w.prepare(ctx)
				at := first(w)
				if strings.Contains(w.name, "If-None-Match") {
					at = 1
				}
				h := atHeadWrites(func(attempt int) {
					if attempt == at {
						st, err := s.StatObject(ctx, rec, key)
						Expect(err).NotTo(HaveOccurred())
						Expect(s.SetObjectAttrs(ctx, st, locks()[lock], nil)).To(Succeed())
					}
				})
				err := write(ctx)
				ac.set(nil)
				settle(s)
				if current {
					Expect(err).To(MatchError(op.ErrAccessDenied))
					Expect(op.AsError(err).Message).To(Equal("forbidden by object lock"))
				} else {
					Expect(err).To(MatchError(op.ErrSlowDown), "the next attempt has a record with the lock")
				}
				Expect(int(h.n.Load())).To(Equal(at), "head writes sent")
				Expect(abbreviated(stored(ctx))).To(Equal(abbreviated(oldBody)), "the locked data")
				for name, v := range locks()[lock] {
					Expect(stat(ctx).Attrs).To(HaveKeyWithValue(name, v))
				}
				intact(ctx)
				if w.name != "CompleteMultipartUpload" {
					Expect(orphans(ctx)).To(BeEmpty(), "the refused write's data is freed")
					return
				}
				Expect(s.SetObjectAttrs(ctx, stat(ctx), nil, slices.Collect(maps.Keys(locks()[lock])))).To(Succeed(), "the lock is lifted")
				Expect(write(ctx)).To(Succeed(), "the upload is kept")
				settle(s)
				Expect(stored(ctx)).To(Equal(w.body))
			})
		}
	}
	for _, r := range releases() {
		It(fmt.Sprintf("leaves a null version held since it read the head when an OLH guard refuses the write, on %s", r), func(ctx SpecContext) {
			open(ctx, r)
			nullBehindMarker(ctx)
			hold := locks()["a legal hold"]
			atHeadWrites(func(attempt int) {
				if attempt != 1 {
					return
				}
				st, rerr := s.ReadOLHHeadForTest(ctx, rec, key)
				Expect(rerr).NotTo(HaveOccurred())
				_, _, rerr = s.OLHInitModificationForTest(ctx, st, nil)
				Expect(rerr).NotTo(HaveOccurred())
				st, rerr = s.ReadOLHHeadForTest(ctx, rec, key)
				Expect(rerr).NotTo(HaveOccurred())
				Expect(s.SetObjectAttrs(ctx, st, hold, nil)).To(Succeed())
			})
			Expect(put(ctx, key, "tag-w", newBody, op.PutParams{IfNoneMatch: "*"})).To(MatchError(op.ErrSlowDown))
			ac.set(nil)
			settle(s)
			st, err := s.ReadOLHHeadForTest(ctx, rec, key)
			Expect(err).NotTo(HaveOccurred())
			Expect(st.ETag).To(Equal(md5hex(oldBody)))
			Expect(st.Attrs).To(HaveKeyWithValue(meta.AttrObjectLegalHold, hold[meta.AttrObjectLegalHold]))
		})
		for _, ran := range []bool{false, true} {
			for _, unread := range []bool{false, true} {
				if !ran && !unread {
					continue
				}
				It(fmt.Sprintf("keeps its data when an OLH guard refuses the write, which ran before %t, and the head is unread %t, on %s", ran, unread, r), func(ctx SpecContext) {
					open(ctx, r)
					nullBehindMarker(ctx)
					h := &headWritesOf{fn: func(int) {}}
					ac.set(func(o *radosclient.WriteOp, send sendFunc) (uint64, error) {
						before := h.n.Load()
						if before == 0 && !ran && storesHead(o) {
							st, err := s.ReadOLHHeadForTest(ctx, rec, key)
							Expect(err).NotTo(HaveOccurred())
							h.busy.Store(true)
							_, _, err = s.OLHInitModificationForTest(ctx, st, nil)
							h.busy.Store(false)
							Expect(err).NotTo(HaveOccurred())
						}
						ver, err := h.around(o, send)
						if before == h.n.Load() || before != 0 {
							return ver, err
						}
						if ran {
							Expect(err).NotTo(HaveOccurred(), "the write's first run")
							ver, err = send()
						}
						Expect(err).To(HaveOccurred(), "the run its writer hears of")
						if unread {
							failReads(syscall.EIO)
						}
						return ver, err
					})
					err := put(ctx, key, "tag-w", newBody, op.PutParams{IfNoneMatch: "*"})
					ac.setReadCtx(nil)
					ac.set(nil)
					settle(s)
					Expect(err).To(MatchError(op.ErrRequestTimedOut))
					Expect(int(h.n.Load())).To(Equal(1), "head writes sent")
					Expect(chainOIDs(allGCEntries(c))).NotTo(ContainElement(ContainSubstring("shadow")), "tails queued")
					if ran {
						st, rerr := s.ReadOLHHeadForTest(ctx, rec, key)
						Expect(rerr).NotTo(HaveOccurred())
						Expect(st.WriteTag).To(Equal("tag-w\x00"))
						Expect(manifestOIDs(st)).NotTo(BeEmpty())
						for _, oid := range manifestOIDs(st) {
							Expect(c.Object(testDataPool, "", oid)).NotTo(BeNil(), "stripe %s of the head", oid)
						}
					} else {
						Expect(orphans(ctx)).To(HaveLen(3), "the write's tails, which its head would name")
					}
				})
			}
		}
	}

	// Every bucket with object lock is versioned, so only a request with an
	// old record writes over a locked version it read, as radosgw does.
	each("judges a lock its first read of the head showed as before", func(ctx SpecContext, _ bucketKind, w writer) {
		Expect(setAttr(meta.AttrObjectLegalHold, string(locks()["a legal hold"][meta.AttrObjectLegalHold]))(ctx)).To(Succeed())
		Expect(w.prepare(ctx)(ctx)).To(Succeed())
		settle(s)
		Expect(abbreviated(stored(ctx))).To(Equal(abbreviated(w.body)))
	})
	for _, r := range releases() {
		for errno, answer := range map[syscall.Errno]error{syscall.EIO: op.ErrUnknown, syscall.ETIMEDOUT: op.ErrRequestTimedOut} {
			It(fmt.Sprintf("frees its data when the read of the head before any head write fails with %v, on %s", errno, r), func(ctx SpecContext) {
				open(ctx, r)
				kinds()[0].seed(ctx)
				h := &headWritesOf{fn: func(int) {}}
				ac.set(func(o *radosclient.WriteOp, send sendFunc) (uint64, error) {
					failReads(errno) // from the write's first tail on
					return h.around(o, send)
				})
				Expect(put(ctx, key, "tag-w", newBody, op.PutParams{IfMatch: "*"})).To(MatchError(answer))
				ac.setReadCtx(nil)
				ac.set(nil)
				settle(s)
				Expect(h.n.Load()).To(BeZero(), "head writes sent")
				Expect(orphans(ctx)).To(BeEmpty(), "data nothing names")
				intact(ctx)
			})
		}
	}

	each("lands over a retention that has run out", func(ctx SpecContext, _ bucketKind, w writer) {
		rec.Info.Flags |= meta.BucketObjLockEnabled
		write := w.prepare(ctx)
		past := encode(meta.ObjectRetention{Mode: "COMPLIANCE", RetainUntil: time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)})
		atHeadWrites(func(attempt int) {
			if attempt == first(w) {
				Expect(setAttr(meta.AttrObjectRetention, string(past))(ctx)).To(Succeed())
			}
		})
		Expect(write(ctx)).To(Succeed())
		ac.set(nil)
		settle(s)
		Expect(abbreviated(stored(ctx))).To(Equal(abbreviated(w.body)))
		Expect(stat(ctx).Attrs).NotTo(HaveKey(meta.AttrObjectRetention), "the old object's retention")
		intact(ctx)
	})

	// Writers of one content take each other for the winner. On main each
	// sends two head writes, the create and the guarded one.
	for _, r := range releases() {
		It(fmt.Sprintf("costs 50 writers of the same bytes two head writes each, on %s", r), func(ctx SpecContext) {
			open(ctx, r)
			mustPut(ctx, key, "tag-old", "health")
			var heads atomic.Int64
			ac.set(func(o *radosclient.WriteOp, send sendFunc) (uint64, error) {
				if storesHead(o) {
					heads.Add(1)
					time.Sleep(time.Millisecond)
				}
				return send()
			})
			var wg sync.WaitGroup
			errs, writeTags := make([]error, 50), make([]string, 50)
			for i := range errs {
				writeTags[i] = fmt.Sprintf("tag-%d", i)
				wg.Go(func() { errs[i] = put(ctx, key, writeTags[i], "health", op.PutParams{}) })
			}
			wg.Wait()
			ac.set(nil)
			settle(s)
			Expect(errs).To(HaveEach(Succeed()))
			Expect(heads.Load()).To(BeEquivalentTo(2 * len(errs)))
			Expect(stored(ctx)).To(Equal("health"))

			// Which writer's completion the entry keeps is not decided: behind a
			// loser's cancel the class applies one at any epoch (tracker #80894; the
			// next spec forces it). The gateway sends an older one as a cancel
			// (entryOrder), but the emulator lands completions in any order, where
			// librados keeps that of their submission, and three can change places.
			// So the entry may hold another writer's tag and mtime than the head's,
			// and all the rest is the same whichever it is.
			st, e := stat(ctx), entry()
			Expect(e.PendingMap).To(BeEmpty(), "ops pending on k's entry")
			Expect([]any{e.Exists, e.Meta.ETag, e.Meta.AccountedSize}).To(Equal([]any{true, st.ETag, st.Size}), "k's entry describes its head")
			Expect(writeTags).To(ContainElement(e.Tag), "the entry is one of the writers'")
			Expect(writeTags).To(ContainElement(strings.TrimSuffix(st.WriteTag, "\x00")), "the head is one of the writers'")
			Expect(c.Header(rookIndexPool, "", shard).Stats).To(HaveKeyWithValue(rgwcls.CategoryMain,
				rgwcls.CategoryStats{NumEntries: 1, TotalSize: 6, TotalSizeRounded: 4096, ActualSize: 6}), "one object counted")
			tailsIntact(st)
		})
	}
	// One gateway answers a write and is slow to complete it. Through another
	// a second write follows, and a third loses to that one, whose cancel takes
	// the entry's version back. The class then applies the first's completion
	// over the second's (tracker #80894), and only another change of the key
	// puts the entry right.
	for _, r := range releases() {
		It(fmt.Sprintf("is listed as the write before it when that one's completion lands behind the cancel of a loser on a third gateway, on %s", r), func(ctx SpecContext) {
			open(ctx, r)
			mustPut(ctx, key, "tag-old", "old")
			slow, sent, held := s, make(chan struct{}), make(chan struct{})
			release := sync.OnceFunc(func() { close(held) })
			DeferCleanup(release)
			ac.set(func(o *radosclient.WriteOp, send sendFunc) (uint64, error) {
				if cp, ok := completionOf(o); ok && cp.Tag == "tag-first" {
					close(sent)
					<-held
				}
				return send()
			})
			Expect(put(ctx, key, "tag-first", "the first", op.PutParams{})).To(Succeed())
			Eventually(sent).Should(BeClosed(), "the first write's completion, held")

			ac = &aroundCluster{Cluster: c}
			open(ctx, r)
			second := s
			ac = &aroundCluster{Cluster: c}
			open(ctx, r)
			third := s
			atHeadWrites(func(attempt int) {
				if attempt == 2 {
					s = second
					Expect(put(ctx, key, "tag-second", "the second one", op.PutParams{})).To(Succeed())
					settle(second)
					s = third
					Eventually(func() string { return entry().Tag }).Should(Equal("tag-second"), "the second write is completed before the loser cancels")
				}
			})
			Expect(put(ctx, key, "tag-loser", "a loser", op.PutParams{})).To(Succeed(), "radosgw answers a write that lost 200")
			ac.set(nil)
			settle(s)
			Expect(stored(ctx)).To(Equal("the second one"))
			Expect(entry().Ver).To(Equal(rgwcls.EntryVer{Pool: -1, Epoch: 0}), "the cancel's version")

			release()
			settle(slow)
			listed := func() []any {
				GinkgoHelper()
				res, err := s.ListObjects(ctx, rec, op.ListObjectsParams{MaxKeys: 10})
				Expect(err).NotTo(HaveOccurred())
				settle(s)
				Expect(res.Entries).To(HaveLen(1))
				return []any{res.Entries[0].ETag, res.Entries[0].Size}
			}
			st := stat(ctx)
			Expect(stored(ctx)).To(Equal("the second one"), "a read follows the head")
			for range 2 {
				Expect(listed()).To(Equal([]any{md5hex("the first"), uint64(len("the first"))}), "a listing repairs only an entry with an op pending")
			}
			Expect(entry().Meta.Mtime).To(BeTemporally("<", st.Mtime))
			Expect(entry().PendingMap).To(BeEmpty())

			Expect(setAttr(tags.Attr, "new-tags")(ctx)).To(Succeed())
			settle(s)
			Expect(listed()).To(Equal([]any{st.ETag, st.Size}), "the next change of the key completes with the head as it is")
			intact(ctx)
		})
	}
	// The gateway of the second write knows it when the loser is one of its own,
	// and its cancel then leaves the entry one epoch below the second's.
	for _, r := range releases() {
		It(fmt.Sprintf("is listed as itself when the completion of the write before it, on another gateway, lands behind its own loser's cancel, on %s", r), func(ctx SpecContext) {
			open(ctx, r)
			mustPut(ctx, key, "tag-old", "old")
			slow, sent, held := s, make(chan struct{}), make(chan struct{})
			release := sync.OnceFunc(func() { close(held) })
			DeferCleanup(release)
			ac.set(func(o *radosclient.WriteOp, send sendFunc) (uint64, error) {
				if cp, ok := completionOf(o); ok && cp.Tag == "tag-first" {
					close(sent)
					<-held
				}
				return send()
			})
			Expect(put(ctx, key, "tag-first", "the first", op.PutParams{})).To(Succeed())
			Eventually(sent).Should(BeClosed(), "the first write's completion, held")

			ac = &aroundCluster{Cluster: c}
			open(ctx, r)
			var completed rgwcls.EntryVer
			atHeadWrites(func(attempt int) {
				if attempt == 2 {
					Expect(put(ctx, key, "tag-second", "the second one", op.PutParams{})).To(Succeed())
					Eventually(func() string { return entry().Tag }).Should(Equal("tag-second"), "the second write is completed before the loser cancels")
					completed = entry().Ver
				}
			})
			Expect(put(ctx, key, "tag-loser", "a loser", op.PutParams{})).To(Succeed(), "radosgw answers a write that lost 200")
			ac.set(nil)
			settle(s)
			Expect(stored(ctx)).To(Equal("the second one"))
			completed.Epoch--
			Expect(entry().Ver).To(Equal(completed), "the cancel's version")

			release()
			settle(slow)
			settle(s)
			st := stat(ctx)
			Expect(entry().Meta.ETag).To(Equal(st.ETag))
			Expect(entry().Tag).To(Equal("tag-second"))
			Expect(entry().PendingMap).To(BeEmpty())
			intact(ctx)
		})
	}
	// The same through one gateway, which knows an entry's newest completion.
	for _, r := range releases() {
		It(fmt.Sprintf("is listed as itself when the write before it, through the same gateway, is slow to complete, on %s", r), func(ctx SpecContext) {
			open(ctx, r)
			mustPut(ctx, key, "tag-old", "old")
			sent, held := make(chan struct{}), make(chan struct{})
			release := sync.OnceFunc(func() { close(held) })
			DeferCleanup(release)
			h := &headWritesOf{fn: func(attempt int) {
				if attempt == 2 {
					Expect(put(ctx, key, "tag-second", "the second one", op.PutParams{})).To(Succeed())
				}
			}}
			var racing atomic.Bool
			ac.set(func(o *radosclient.WriteOp, send sendFunc) (uint64, error) {
				cp, ok := completionOf(o)
				switch {
				case !ok && racing.Load():
					return h.around(o, send)
				case !ok:
					return send()
				case cp.Tag == "tag-first":
					close(sent)
					<-held
				}
				return send()
			})
			Expect(put(ctx, key, "tag-first", "the first", op.PutParams{})).To(Succeed())
			Eventually(sent).Should(BeClosed(), "the first write's completion, held")
			racing.Store(true)
			Expect(put(ctx, key, "tag-loser", "a loser", op.PutParams{})).To(Succeed(), "radosgw answers a write that lost 200")
			release()
			settle(s)
			Expect(stored(ctx)).To(Equal("the second one"))
			Expect(entry().Tag).To(Equal("tag-second"))
			intact(ctx)
		})
	}
	// The bytes there are the write's own too, but no other write put them.
	for _, r := range releases() {
		for _, t := range append(touchers()[:len(touchers())-1], toucher{"v19.2.7's cloud transition", func(context.Context) error {
			o := c.Object(testDataPool, "", putBucketID+"_k")
			m := meta.DecodeManifest(denc.NewDecoder(o.Xattrs[meta.AttrManifest]))
			m.TierType = meta.TierTypeCloudS3
			o.Xattrs[meta.AttrManifest] = encode(m)
			o.Xattrs[meta.AttrIDTag], o.Xattrs[meta.AttrTailTag] = []byte("cloud\x00"), []byte("cloud\x00")
			o.Mtime = now()
			return nil
		}}) {
			It(fmt.Sprintf("lands with the old object's own bytes over %s, on %s", t.name, r), func(ctx SpecContext) {
				open(ctx, r)
				kinds()[0].seed(ctx)
				atHeadWrites(func(attempt int) {
					if attempt == 2 {
						Expect(t.do(ctx)).To(Succeed())
					}
				})
				Expect(put(ctx, key, "tag-w", oldBody, op.PutParams{})).To(Succeed())
				ac.set(nil)
				settle(s)
				Expect(stat(ctx).WriteTag).To(Equal("tag-w\x00"), "the write's own head, with its own attrs")
			})
		}
	}

	// afterHeadWrite runs fn once the attempt'th head write has answered.
	afterHeadWrite := func(at int, fn func()) *headWritesOf {
		h := &headWritesOf{fn: func(int) {}}
		ac.set(func(o *radosclient.WriteOp, send sendFunc) (uint64, error) {
			before := h.n.Load()
			ver, err := h.around(o, send)
			if int(before) == at-1 && int(h.n.Load()) == at {
				h.busy.Store(true)
				fn()
				h.busy.Store(false)
			}
			return ver, err
		})
		return h
	}
	for _, r := range releases() {
		for _, kind := range kinds() {
			It(fmt.Sprintf("lands with If-None-Match and another ETag over an attribute write, in %s on %s", kind.name, r), func(ctx SpecContext) {
				open(ctx, r)
				kind.seed(ctx)
				atHeadWrites(func(attempt int) {
					if attempt == 1 {
						Expect(touchers()[0].do(ctx)).To(Succeed())
					}
				})
				Expect(put(ctx, key, "tag-w", newBody, op.PutParams{IfNoneMatch: md5hex("other")})).To(Succeed())
				ac.set(nil)
				settle(s)
				Expect(abbreviated(stored(ctx))).To(Equal(abbreviated(newBody)))
				intact(ctx)
			})
		}
		for _, kind := range kinds()[:2] {
			for _, match := range []string{"*", md5hex(oldBody)} {
				It(fmt.Sprintf("judges If-Match %s again when a delete follows what refused the write, in %s on %s", match, kind.name, r), func(ctx SpecContext) {
					open(ctx, r)
					kind.seed(ctx)
					send := false
					ac.set(func(o *radosclient.WriteOp, sendOp sendFunc) (uint64, error) {
						if send || !storesHead(o) {
							return sendOp()
						}
						send = true
						Expect(touchers()[0].do(ctx)).To(Succeed())
						ver, err := sendOp()
						Expect(err).To(MatchError(radosclient.ErrCanceled))
						Expect(touchers()[len(touchers())-1].do(ctx)).To(Succeed())
						return ver, err
					})
					Expect(put(ctx, key, "tag-w", newBody, op.PutParams{IfMatch: match})).To(MatchError(op.ErrNoSuchKey))
					ac.set(nil)
					settle(s)
					Expect(c.Object(testDataPool, "", putBucketID+"_k")).To(BeNil(), "the deleted object stays deleted")
					Expect(orphans(ctx)).To(BeEmpty(), "the refused write's data is freed")
				})
			}
		}
		It(fmt.Sprintf("keeps its tails when it finds the head it created itself where a delete left none, on %s", r), func(ctx SpecContext) {
			open(ctx, r)
			kinds()[0].seed(ctx)
			h := &headWritesOf{fn: func(int) {}}
			ac.set(func(o *radosclient.WriteOp, send sendFunc) (uint64, error) {
				before := h.n.Load()
				ver, err := h.around(o, send)
				if before == h.n.Load() {
					return ver, err
				}
				switch h.n.Load() {
				case 1:
					Expect(err).To(MatchError(radosclient.ErrExists))
					h.busy.Store(true)
					Expect(touchers()[len(touchers())-1].do(ctx)).To(Succeed())
					h.busy.Store(false)
				case 2:
					Expect(err).NotTo(HaveOccurred(), "the guarded pass creates the head")
					return send()
				}
				return ver, err
			})
			Expect(put(ctx, key, "tag-w", newBody, op.PutParams{})).To(MatchError(op.ErrRequestTimedOut))
			ac.set(nil)
			settle(s)
			Expect(abbreviated(stored(ctx))).To(Equal(abbreviated(newBody)))
			Expect(chainOIDs(allGCEntries(c))).NotTo(ContainElement(BeElementOf(manifestOIDs(stat(ctx)))), "a tail the head names")
		})
		It(fmt.Sprintf("lands on the OLH head without data another gateway's version made where a delete left none, on %s", r), func(ctx SpecContext) {
			open(ctx, r)
			kinds()[1].seed(ctx)
			enabled := *rec
			enabled.Info.Flags &^= meta.BucketVersionsSuspended
			h := afterHeadWrite(1, func() { Expect(touchers()[len(touchers())-1].do(ctx)).To(Succeed()) })
			h.fn = func(attempt int) {
				if attempt == 2 {
					_, err := s.PutObject(ctx, &enabled, meta.ObjKey{Name: "k", Instance: "v9"}, strings.NewReader("nine"), op.PutParams{Attrs: attrs, Size: 4, Tag: "tag-v9"})
					Expect(err).NotTo(HaveOccurred())
				}
			}
			Expect(put(ctx, key, "tag-w", newBody, op.PutParams{})).To(Succeed())
			ac.set(nil)
			settle(s)
			Expect(int(h.n.Load())).To(Equal(3), "head writes sent")
			Expect(abbreviated(stored(ctx))).To(Equal(abbreviated(newBody)))
			intact(ctx)
		})
		It(fmt.Sprintf("waits once for other writers' modifications, however often its head write is refused, on %s", r), func(ctx SpecContext) {
			open(ctx, r)
			kinds()[2].seed(ctx)
			waits := 0
			driver.SetCondSleepForTest(s, func(context.Context, time.Duration) error { waits++; return nil })
			atHeadWrites(func(attempt int) {
				if attempt > 5 {
					return
				}
				st, err := s.ReadOLHHeadForTest(ctx, rec, key)
				Expect(err).NotTo(HaveOccurred())
				_, _, err = s.OLHInitModificationForTest(ctx, st, nil)
				Expect(err).NotTo(HaveOccurred())
				_, err = s.FenceHeadForTest(ctx, rec, key)
				Expect(err).NotTo(HaveOccurred())
			})
			Expect(put(ctx, key, "tag-w", newBody, op.PutParams{IfMatch: "*"})).To(Succeed())
			ac.set(nil)
			settle(s)
			Expect(waits).To(Equal(driver.OLHCondBackoffs), "backoffs in all")
			Expect(abbreviated(stored(ctx))).To(Equal(abbreviated(newBody)))
		})
	}

	for _, t := range []toucher{touchers()[0], touchers()[len(touchers())-1]} {
		eachOf(unconditional(), "counts the object as it would had it begun after "+t.name, func(ctx SpecContext, kind bucketKind, w writer) {
			counted := func(at int) op.Stats {
				write := w.prepare(ctx)
				if at == 0 {
					Expect(t.do(ctx)).To(Succeed())
				}
				atHeadWrites(func(attempt int) {
					if attempt == at {
						Expect(t.do(ctx)).To(Succeed())
					}
				})
				Expect(write(ctx)).To(Succeed())
				ac.set(nil)
				settle(s)
				return driver.CachedBucketStatsForTest(s, rec)
			}
			got := counted(first(w))
			setUp()
			open(ctx, s.Release())
			kind.seed(ctx)
			Expect(got).To(Equal(counted(0)))
		})
	}

	// ops is the writes and reads of k's head and of its index shard, in that
	// order. The numbers are those of the head write before it judged a
	// refusal: one nothing refuses sends what it always sent.
	type ops struct{ headWrites, headReads, indexWrites, indexReads int }
	unrefused := func() map[string]map[string]ops {
		return map[string]map[string]ops{
			kinds()[0].name: {
				"PutObject":                    {2, 1, 2, 0},
				"PutObject with If-Match *":    {1, 1, 2, 0},
				"CopyObject that streams":      {2, 1, 2, 0},
				"CopyObject that shares tails": {2, 1, 2, 0},
				"CompleteMultipartUpload":      {2, 2, 4, 0},
			},
			kinds()[1].name: {
				"PutObject":                    {2, 1, 2, 1},
				"PutObject with If-Match *":    {1, 1, 2, 0},
				"CopyObject that streams":      {2, 1, 2, 1},
				"CopyObject that shares tails": {2, 1, 2, 1},
				"CompleteMultipartUpload":      {2, 2, 4, 1},
			},
			kinds()[2].name: {
				"PutObject":                    {3, 2, 4, 5},
				"PutObject with If-Match *":    {2, 2, 4, 3},
				"CopyObject that streams":      {3, 2, 4, 5},
				"CopyObject that shares tails": {3, 2, 4, 5},
				"CompleteMultipartUpload":      {3, 3, 6, 5},
			},
		}
	}
	each("costs a write nothing refuses no op", func(ctx SpecContext, kind bucketKind, w writer) {
		write := w.prepare(ctx)
		c.ResetCounters()
		Expect(write(ctx)).To(Succeed())
		settle(s)
		head := putBucketID + "_k"
		got := ops{
			c.Writes(testDataPool, "", head), c.Reads(testDataPool, "", head),
			c.Writes(rookIndexPool, "", shard), c.Reads(rookIndexPool, "", shard),
		}
		Expect(got).To(Equal(unrefused()[kind.name][w.name]))
	})

	for _, r := range releases() {
		for _, kind := range kinds() {
			It(fmt.Sprintf("keeps an attribute write refused by a data write refused, in %s on %s", kind.name, r), func(ctx SpecContext) {
				open(ctx, r)
				kind.seed(ctx)
				st := stat(ctx)
				mustPut(ctx, key, "tag-new", newBody)
				Expect(s.SetObjectAttrs(ctx, st, map[string][]byte{tags.Attr: []byte("old-tags")}, nil)).To(MatchError(op.ErrConcurrentModification))
				settle(s)
				Expect(stat(ctx).Attrs).NotTo(HaveKey(tags.Attr))
				intact(ctx)
			})
			It(fmt.Sprintf("answers If-None-Match * on a key another write creates 412, in %s on %s", kind.name, r), func(ctx SpecContext) {
				open(ctx, r)
				kind.seed(ctx)
				Expect(touchers()[len(touchers())-1].do(ctx)).To(Succeed(), "the key is empty")
				if kind.name == kinds()[2].name {
					_, err := s.DeleteObject(ctx, rec, meta.ObjKey{Name: "k", Instance: "v1"}, op.DeleteParams{})
					Expect(err).NotTo(HaveOccurred())
				}
				settle(s)
				atHeadWrites(func(attempt int) {
					if attempt == 1 {
						mustPut(ctx, key, "tag-other", "another write's")
						Expect(touchers()[0].do(ctx)).To(Succeed(), "an attribute write moves the tag too")
					}
				})
				Expect(put(ctx, key, "tag-w", newBody, op.PutParams{IfNoneMatch: "*"})).To(MatchError(op.ErrPreconditionFailed))
				ac.set(nil)
				settle(s)
				Expect(stored(ctx)).To(Equal("another write's"))
				intact(ctx)
			})
			for _, t := range touchers() {
				It(fmt.Sprintf("judges If-Match with an ETag again on the head %s leaves, in %s on %s", t.name, kind.name, r), func(ctx SpecContext) {
					open(ctx, r)
					kind.seed(ctx)
					atHeadWrites(func(attempt int) {
						if attempt == 1 {
							Expect(t.do(ctx)).To(Succeed())
						}
					})
					err := put(ctx, key, "tag-w", newBody, op.PutParams{IfMatch: md5hex(oldBody)})
					ac.set(nil)
					settle(s)
					if t.name == "a DeleteObject" || t.name == "a cloud restore" {
						Expect(err).To(Or(MatchError(op.ErrNoSuchKey), MatchError(op.ErrPreconditionFailed)))
						return
					}
					Expect(err).NotTo(HaveOccurred())
					Expect(abbreviated(stored(ctx))).To(Equal(abbreviated(newBody)))
					intact(ctx)
				})
			}
			It(fmt.Sprintf("answers If-Match with an ETag 409 when another write's data is there, in %s on %s", kind.name, r), func(ctx SpecContext) {
				open(ctx, r)
				kind.seed(ctx)
				atHeadWrites(func(attempt int) {
					if attempt == 1 {
						mustPut(ctx, key, "tag-other", "another write's")
					}
				})
				Expect(put(ctx, key, "tag-w", newBody, op.PutParams{IfMatch: md5hex(oldBody)})).To(MatchError(op.ErrConcurrentModification))
				ac.set(nil)
				settle(s)
				Expect(stored(ctx)).To(Equal("another write's"))
				intact(ctx)
				Expect(orphans(ctx)).To(BeEmpty(), "the refused write's data is freed")
			})
		}
	}

	// Two completions of one upload write heads that name the same parts. One
	// that takes the other's for the old object, whose bytes and so ETag were
	// the same, queues the parts for the GC under its own head.
	for _, r := range releases() {
		It(fmt.Sprintf("leaves the head another completion of its upload wrote, on %s", r), func(ctx SpecContext) {
			open(ctx, r)
			kinds()[0].seed(ctx)
			w := writers()[len(writers())-1]
			Expect(w.prepare(ctx)(ctx)).To(Succeed(), "the old object, of the same bytes")
			settle(s)
			again := w.prepare(ctx)
			h := &headWritesOf{fn: func(int) {}}
			ac.set(func(o *radosclient.WriteOp, send sendFunc) (uint64, error) {
				if before := h.n.Load(); before == 1 {
					x := c.Object(testDataPool, "", putBucketID+"_k").Xattrs
					for _, st := range o.Steps() {
						if set, ok := st.(*radosclient.SetXattrStep); ok && set.Name == meta.AttrManifest {
							x[meta.AttrManifest] = set.Value
							x[meta.AttrIDTag], x[meta.AttrTailTag] = []byte("other\x00"), []byte("other\x00")
						}
					}
				}
				return h.around(o, send)
			})
			Expect(again(ctx)).To(Succeed())
			ac.set(nil)
			settle(s)
			st := stat(ctx)
			Expect(st.WriteTag).To(Equal("other\x00"), "the other completion's head")
			Expect(manifestOIDs(st)).NotTo(BeEmpty())
			Expect(chainOIDs(allGCEntries(c))).NotTo(ContainElement(BeElementOf(manifestOIDs(st))), "a part the head names")
		})
	}

	// A Tentacle radosgw's bucket log has no tail tag.
	for _, missing := range [][]string{{meta.AttrTailTag}, {meta.AttrETag}} {
		for _, r := range releases() {
			It(fmt.Sprintf("tells a head without %s by the rest, on %s", strings.Join(missing, " and "), r), func(ctx SpecContext) {
				open(ctx, r)
				kinds()[0].seed(ctx)
				for _, name := range missing {
					delete(c.Object(testDataPool, "", putBucketID+"_k").Xattrs, name)
				}
				atHeadWrites(func(attempt int) {
					if attempt == 2 {
						Expect(touchers()[0].do(ctx)).To(Succeed())
					}
				})
				Expect(put(ctx, key, "tag-w", newBody, op.PutParams{})).To(Succeed())
				ac.set(nil)
				settle(s)
				Expect(abbreviated(stored(ctx))).To(Equal(abbreviated(newBody)))
				intact(ctx)

				for _, name := range missing {
					delete(c.Object(testDataPool, "", putBucketID+"_k").Xattrs, name)
				}
				atHeadWrites(func(attempt int) {
					if attempt == 2 {
						mustPut(ctx, key, "tag-other", "another write's")
					}
				})
				Expect(put(ctx, key, "tag-x", oldBody, op.PutParams{})).To(Succeed())
				ac.set(nil)
				settle(s)
				Expect(stored(ctx)).To(Equal("another write's"), "another write is still told")
			})
		}
	}

	for _, r := range releases() {
		for _, kind := range kinds()[:2] {
			It(fmt.Sprintf("leaves the data another write stores on the key a delete emptied, in %s on %s", kind.name, r), func(ctx SpecContext) {
				open(ctx, r)
				kind.seed(ctx)
				h := atHeadWrites(func(attempt int) {
					switch attempt {
					case 2:
						Expect(touchers()[len(touchers())-1].do(ctx)).To(Succeed())
					case 3:
						mustPut(ctx, key, "tag-other", "another write's")
					}
				})
				Expect(put(ctx, key, "tag-w", newBody, op.PutParams{})).To(Succeed())
				ac.set(nil)
				settle(s)
				Expect(int(h.n.Load())).To(Equal(3), "head writes sent")
				Expect(stored(ctx)).To(Equal("another write's"))
				intact(ctx)
				Expect(orphans(ctx)).To(BeEmpty(), "data nothing names")
			})
			It(fmt.Sprintf("is listed over the same bytes written again after a delete, in %s on %s", kind.name, r), func(ctx SpecContext) {
				open(ctx, r)
				kind.seed(ctx)
				atHeadWrites(func(attempt int) {
					if attempt == 2 {
						Expect(touchers()[len(touchers())-1].do(ctx)).To(Succeed())
						mustPut(ctx, key, "tag-again", oldBody)
					}
				})
				Expect(put(ctx, key, "tag-w", newBody, op.PutParams{})).To(Succeed())
				ac.set(nil)
				settle(s)
				Expect(abbreviated(stored(ctx))).To(Equal(abbreviated(newBody)))
				intact(ctx)
			})
		}
	}

	It("tells another short object of the same size on a head without an ETag", func(ctx SpecContext) {
		open(ctx, denc.Squid)
		mustPut(ctx, key, "tag-old", "short one")
		delete(c.Object(testDataPool, "", putBucketID+"_k").Xattrs, meta.AttrETag)
		atHeadWrites(func(attempt int) {
			if attempt == 2 {
				mustPut(ctx, key, "tag-other", "short two")
				delete(c.Object(testDataPool, "", putBucketID+"_k").Xattrs, meta.AttrETag)
			}
		})
		Expect(put(ctx, key, "tag-w", newBody, op.PutParams{})).To(Succeed())
		ac.set(nil)
		settle(s)
		Expect(stored(ctx)).To(Equal("short two"))
	})

	It("lands after another write of the same bytes, as if it had read that write's head", func(ctx SpecContext) {
		open(ctx, denc.Squid)
		kinds()[0].seed(ctx)
		atHeadWrites(func(attempt int) {
			if attempt == 2 {
				mustPut(ctx, key, "tag-again", oldBody)
			}
		})
		Expect(put(ctx, key, "tag-w", newBody, op.PutParams{})).To(Succeed())
		ac.set(nil)
		settle(s)
		Expect(abbreviated(stored(ctx))).To(Equal(abbreviated(newBody)))
		intact(ctx)
		Expect(orphans(ctx)).To(BeEmpty(), "the other write's tails are queued for the GC")
	})

	It("logs its retried entry as a plain write once the OLH it first met is gone", func(ctx SpecContext) {
		open(ctx, denc.Squid)
		kinds()[1].seed(ctx)
		Expect(touchers()[5].do(ctx)).To(Succeed(), "the plain object becomes an OLH head")
		atHeadWrites(func(attempt int) {
			if attempt == 2 {
				c.Remove(testDataPool, "", putBucketID+"_k")
			}
		})
		Expect(put(ctx, key, "tag-w", newBody, op.PutParams{})).To(Succeed())
		ac.set(nil)
		settle(s)
		var flags []uint16
		for _, w := range c.WritesTo(rookIndexPool, "", shard) {
			for _, st := range w.Steps() {
				if x, ok := st.(*radosclient.ExecStep); ok && x.Method == "bucket_complete_op" {
					if cp := rgwcls.DecodeCompleteOp(denc.NewDecoder(x.In)); cp.Tag == "tag-w" && cp.Op == rgwcls.OpAdd {
						flags = append(flags, cp.BILogFlags)
					}
				}
			}
		}
		Expect(flags).To(Equal([]uint16{0}))
	})
})

// manifestOIDs is the oids of the stripes st's manifest names, its head left
// out.
func manifestOIDs(st *op.ObjectState) []string {
	GinkgoHelper()
	if st.Manifest == nil {
		return nil
	}
	var out []string
	it, err := st.Manifest.Seek(0)
	Expect(err).NotTo(HaveOccurred())
	for !it.Done() {
		if obj, _, inHead := it.Location(); !inHead {
			out = append(out, meta.Stripe{Obj: obj}.OID())
		}
		Expect(it.Next()).To(Succeed())
	}
	return out
}

// storesHead reports whether o stores a head: only a head write sets a manifest.
func storesHead(o *radosclient.WriteOp) bool {
	return slices.ContainsFunc(o.Steps(), func(st radosclient.Step) bool {
		x, ok := st.(*radosclient.SetXattrStep)
		return ok && x.Name == meta.AttrManifest
	})
}

// completionOf is the index completion o carries, if it carries one.
func completionOf(o *radosclient.WriteOp) (rgwcls.CompleteOp, bool) {
	for _, st := range o.Steps() {
		if x, ok := st.(*radosclient.ExecStep); ok && x.Method == "bucket_complete_op" {
			return rgwcls.DecodeCompleteOp(denc.NewDecoder(x.In)), true
		}
	}
	return rgwcls.CompleteOp{}, false
}

// gatedRead reports whether o reads a head.
func gatedRead(o *radosclient.ReadOp) bool {
	return slices.ContainsFunc(o.Steps(), func(st radosclient.Step) bool {
		_, ok := st.(*radosclient.GetXattrsStep)
		return ok
	})
}
