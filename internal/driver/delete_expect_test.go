//go:build integration

package driver_test

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	. "github.com/onsi/ginkgo/v2"
	"github.com/onsi/ginkgo/v2/types"
	. "github.com/onsi/gomega"

	"github.com/jhoblitt/rgw-go/internal/acl"
	rgwcls "github.com/jhoblitt/rgw-go/internal/cls/rgw"
	"github.com/jhoblitt/rgw-go/internal/denc"
	"github.com/jhoblitt/rgw-go/internal/driver"
	"github.com/jhoblitt/rgw-go/internal/meta"
	"github.com/jhoblitt/rgw-go/internal/objectlock"
	"github.com/jhoblitt/rgw-go/internal/op"
	"github.com/jhoblitt/rgw-go/internal/radosclient"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephlink"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephstate"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephtap"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephtest"
	"github.com/jhoblitt/rgw-go/internal/testutil/rgwpause"
)

var _ = Describe("DeleteObject with an expected state", cephtest.CheckCluster, func() {
	var (
		c      *site
		s      *driver.Store
		rec    *op.BucketRecord
		clock  atomic.Int64
		shard  string
		olhOID string
		attrs  map[string][]byte
		ends   []func()
	)
	// atEnd has fn run once the spec's body is over, the last given first. What
	// lets a parked request go is given here and not to DeferCleanup: the site
	// waits, in cleanups of its own, for every request the spec disturbed.
	atEnd := func(fn func()) { ends = append(ends, fn) }
	AfterEach(func() {
		for _, fn := range slices.Backward(ends) {
			fn()
		}
	})
	now := func() time.Time { return time.Unix(0, clock.Load()).UTC() }
	version := func(instance string) meta.ObjKey { return meta.ObjKey{Name: "k", Instance: instance} }
	// openWith opens the store at r, the cluster's release, with the options kv
	// over conf's.
	openWith := func(ctx context.Context, r denc.Release, kv map[string]string) {
		GinkgoHelper()
		opened, err := openOn(ctx, c, kv, driver.Options{Release: &r})
		Expect(err).NotTo(HaveOccurred())
		s = opened
		atEnd(func() {
			settle(opened)
			settleSuggestions(opened)
		})
		driver.SetClock(s, now)
		s.SetReshardWaitForTest(0)
		driver.SetCondSleepForTest(s, func(context.Context, time.Duration) error { return nil })
	}
	open := func(ctx context.Context, r denc.Release) {
		GinkgoHelper()
		openWith(ctx, r, nil)
	}
	// The spec's clock starts at the hosts' time, as the OSD stamps a pending
	// removal by its own, against which a reader tells the removal's age.
	BeforeEach(func(ctx SpecContext) {
		ends = nil
		clock.Store(time.Now().UnixNano())
		c = newPutSite(ctx)
		open(ctx, cephlink.Release())
		rec = testBucket(putBucketID, 1) // a listing reads every shard, and k is in one
		rec.Info.Flags |= meta.BucketVersioned
		seedShards(c, rec)
		seedRecordInstance(c, rec)
		shard = indexShardOID(rec, "k")
		olhOID = olhHeadOID(version(""))
		attrs = map[string][]byte{meta.AttrACL: encode(acl.DefaultPolicy(alice, "Alice"))}
	})

	suspend := func() {
		rec.Info.Flags |= meta.BucketVersionsSuspended
		seedRecordInstance(c, rec) // a delete that begins again reads it
	}
	// write is a versioned write of version instance up to its link, its head
	// carrying versionWriteTag's tag.
	write := func(ctx context.Context, instance string) meta.ObjKey {
		GinkgoHelper()
		v := version(instance)
		x := s.NewIndexOpForTest(rec, v, "go-tag-"+instance)
		x.SetBILogFlagsForTest(rgwcls.BILogFlagVersionedOp)
		Expect(x.Prepare(ctx, rgwcls.OpAdd)).To(Succeed())
		ver := writeInstanceHead(ctx, c, v)
		Expect(x.CompleteSync(ctx, rgwcls.EntryVer{Pool: c.PoolID(testDataPool), Epoch: ver}, versionMeta(v))).To(Succeed())
		return v
	}
	put := func(ctx context.Context, instance string) {
		GinkgoHelper()
		Expect(s.SetOLHForTest(ctx, rec, write(ctx, instance), driver.OLHLink{})).To(Succeed())
	}
	// nullPut is a suspended bucket's PutObject of the null version under
	// write tag tag.
	nullPut := func(ctx context.Context, tag, body string) {
		GinkgoHelper()
		_, err := s.PutObject(ctx, rec, version(""), strings.NewReader(body), op.PutParams{Attrs: attrs, Size: int64(len(body)), Tag: tag})
		Expect(err).NotTo(HaveOccurred(), "the null PutObject under tag %q", tag)
	}
	// head is version instance's head as a caller reads it for Expect, the
	// OLH head for the null version.
	head := func(ctx context.Context, instance string) *op.ObjectState {
		GinkgoHelper()
		st, err := s.ReadOLHHeadForTest(ctx, rec, version(instance))
		Expect(err).NotTo(HaveOccurred())
		return st
	}
	// attrWrite is an attr-only write of version instance, as PutObjectAcl
	// sends it, which gives its head a fresh write tag.
	attrWrite := func(ctx context.Context, instance string) {
		GinkgoHelper()
		policy := encode(acl.DefaultPolicy(meta.UserOwner(meta.UserID{ID: "carol"}), "Carol"))
		Expect(s.SetObjectAttrs(ctx, head(ctx, instance), map[string][]byte{meta.AttrACL: policy}, nil)).To(Succeed())
		settle(s)
	}
	del := func(ctx context.Context, instance string, p op.DeleteParams) (*op.DeleteObjectResult, error) {
		return s.DeleteObject(ctx, rec, version(instance), p)
	}
	calls := func(method string) func(*radosclient.WriteOp) bool {
		return func(w *radosclient.WriteOp) bool { return callsMethod(w.Steps(), method) }
	}
	// inits takes an OLH init's op: a null write's head write sets the
	// pending attrs again too, with its data.
	inits := func(w *radosclient.WriteOp) bool { return initsOLHSteps(w.Steps()) && !writesData(w) }
	// just is fn as cephtap runs it around an operation.
	just := func(fn func()) cephtap.Hook { return func(context.Context, cephtap.Op) { fn() } }
	// writes picks the write ops match takes that no earlier pick does.
	writes := func(match func(*radosclient.WriteOp) bool) cephtap.Pick {
		GinkgoHelper()
		return c.On(cephtap.Writes, func(o cephtap.Op) bool { return match(o.Write) })
	}
	// at arms fn to run once the n-th later write op match takes has landed,
	// counted among those no at, before or late armed earlier takes. The spec
	// fails when it never comes.
	at := func(match func(*radosclient.WriteOp) bool, n int, fn func()) {
		GinkgoHelper()
		writes(match).Skip(n - 1).After(just(fn)).Send()
	}
	// before is at with fn run just before that op.
	before := func(match func(*radosclient.WriteOp) bool, n int, fn func()) {
		GinkgoHelper()
		writes(match).Skip(n - 1).Before(just(fn)).Send()
	}
	// beforeRead arms fn to run once, just before the first later read is
	// takes. The spec fails when it never comes.
	beforeRead := func(is func(*radosclient.ReadOp) bool, fn func()) {
		GinkgoHelper()
		var ran atomic.Bool
		c.Before(func(_ context.Context, o cephtap.Op) {
			if !ran.Load() && is(o.Read) && ran.CompareAndSwap(false, true) {
				fn()
			}
		}, cephtap.Reads)
		at := types.NewCodeLocation(0)
		atEnd(func() { Expect(ran.Load()).To(BeTrue(), "the read armed at %s never came", at) })
	}
	// late keeps back the first later write op match takes: its sender is told
	// that it timed out, which for an index completion rgw-go logs and leaves,
	// as radosgw does, and it reaches the shard at land, which answers the
	// write's own result. rgw-go awaits its own replay's removal completion,
	// but radosgw's goes to the shard while its head op goes to the head
	// object, and nothing orders the two. land first waits for the write to
	// arrive, which a completion rgw-go sends unawaited does from the
	// completion manager's goroutine, some time after the call that sent it
	// has returned.
	late := func(ctx context.Context, match func(*radosclient.WriteOp) bool) (land func() error) {
		GinkgoHelper()
		kept := writes(match).SendLate()
		return func() error {
			_, err := kept.Send(ctx)
			return err
		}
	}
	// holdWrite is attrWrite with a legal hold ON.
	holdWrite := func(ctx context.Context, instance string) {
		GinkgoHelper()
		hold := objectlock.EncodeLegalHold(meta.ObjectLegalHold{Status: "ON"})
		Expect(s.SetObjectAttrs(ctx, head(ctx, instance), map[string][]byte{meta.AttrObjectLegalHold: hold}, nil)).To(Succeed())
		settle(s)
	}
	// relinks takes a relist's link, the one link that compares the OLH entry
	// it read.
	relinks := func(w *radosclient.WriteOp) bool {
		return callsMethod(w.Steps(), "bucket_link_olh") && slices.ContainsFunc(w.Steps(), func(st radosclient.Step) bool {
			return comparesEntry(st)
		})
	}
	// resetPrepare takes the prepare ADD of version instance, the one a
	// relist's reset of its instance record sends.
	resetPrepare := func(instance string) func(*radosclient.WriteOp) bool {
		return func(w *radosclient.WriteOp) bool {
			for _, st := range w.Steps() {
				if x, ok := st.(*radosclient.ExecStep); ok && x.Method == "bucket_prepare_op" {
					p := rgwcls.DecodePrepareOp(denc.NewDecoder(x.In))
					return p.Op == rgwcls.OpAdd && p.Key.Instance == instance
				}
			}
			return false
		}
	}
	// claimWrite takes a reader's compared rewrite of a record, its claim
	// first: a write that compares and sets an omap key of an object it does
	// not create, as a replay's record does.
	claimWrite := func(w *radosclient.WriteOp) bool {
		var cmp, set, create bool
		for _, st := range w.Steps() {
			switch st.(type) {
			case *radosclient.OmapCmpStep:
				cmp = true
			case *radosclient.OmapSetStep:
				set = true
			case *radosclient.CreateStep:
				create = true
			}
		}
		return cmp && set && !create
	}
	// recordWrite takes a replay's record of version instance: the write that
	// creates the unlisted-version object when it is missing and sets the
	// version's key in it.
	recordWrite := func(instance string) func(*radosclient.WriteOp) bool {
		k := driver.UnlistedKeyForTest(version(instance))
		return func(w *radosclient.WriteOp) bool {
			var create, set bool
			for _, st := range w.Steps() {
				switch x := st.(type) {
				case *radosclient.CreateStep:
					create = true
				case *radosclient.OmapSetStep:
					_, set = x.Values[k]
				}
			}
			return create && set
		}
	}
	// theirPut is a PUT of k, not sent yet, by a radosgw on the spec's site,
	// which reads the bucket's record as rec is now: a spec that suspends the
	// bucket does so first. radosgw stamps what it writes with the hosts' time,
	// so the spec's clock goes on from there.
	theirPut := func(ctx context.Context) *radosgwPut {
		GinkgoHelper()
		gw, client := startRadosgw(ctx, c, rec)
		clock.Store(time.Now().UnixNano())
		return &radosgwPut{gw: gw, client: client, c: c, shard: shard, olhOID: olhOID, done: make(chan struct{})}
	}
	// getsOLHEntry reports whether st reads a key's OLH entry.
	getsOLHEntry := func(st radosclient.Step) bool {
		x, ok := st.(*radosclient.ExecStep)
		return ok && x.Method == "bi_get" && rgwcls.DecodeBIGetOp(denc.NewDecoder(x.In)).Type == rgwcls.BIIndexOLH
	}
	// afterListing arms fn to run once, just before the first later read of
	// the key's OLH entry that directly follows a read of the listing: the
	// first of the two a named version's relist sends before its epoch-0 link
	// (heldNewer, then relinkOLHEntry), in a round that did not wait. A round
	// that waits goes from the listing to the next round's reads.
	afterListing := func(fn func()) {
		GinkgoHelper()
		var lastListed atomic.Bool
		beforeRead(func(r *radosclient.ReadOp) bool {
			steps := r.Steps()
			return lastListed.Swap(callsMethod(steps, "bucket_list")) && slices.ContainsFunc(steps, getsOLHEntry)
		}, fn)
	}
	// attrWriteLate is attrWrite by another gateway, whose index completion
	// lands only at release: until then the version's instance record keeps the
	// flags the unlink left on it.
	attrWriteLate := func(ctx context.Context, instance string) (release func()) {
		GinkgoHelper()
		mine := s
		open(ctx, cephlink.Release())
		another := s
		s = mine
		gate := c.On(func(o cephtap.Op) bool {
			if o.Kind != cephtap.KindWrite {
				return false
			}
			cp, ok := completionOf(o.Write)
			return ok && cp.Op == rgwcls.OpAdd && strings.Contains(cp.Meta.Owner, "carol")
		}).Hold()
		atEnd(gate.Open)
		policy := encode(acl.DefaultPolicy(meta.UserOwner(meta.UserID{ID: "carol"}), "Carol"))
		st, answered := head(ctx, instance), make(chan error, 1)
		go func() { answered <- another.SetObjectAttrs(ctx, st, map[string][]byte{meta.AttrACL: policy}, nil) }() // the null version's awaits it
		gate.Next(ctx)
		return func() {
			GinkgoHelper()
			gate.Open()
			Eventually(answered).WithTimeout(10 * time.Second).Should(Receive(Succeed()))
			settle(another)
		}
	}

	olhHead := func() *cephstate.Object { return c.Object(testDataPool, "", olhOID) }
	versionHead := func(instance string) *cephstate.Object {
		return c.Object(testDataPool, "", instanceHeadOID(version(instance)))
	}
	pending := func() []string {
		var out []string
		if o := olhHead(); o != nil {
			for name := range o.Xattrs {
				if strings.HasPrefix(name, meta.AttrOLHPendingPrefix) {
					out = append(out, name)
				}
			}
		}
		return out
	}
	olhInfo := func() meta.OLHInfo {
		GinkgoHelper()
		o := olhHead()
		Expect(o).NotTo(BeNil(), "the OLH head")
		d := denc.NewDecoder(o.Xattrs[meta.AttrOLHInfo])
		info := meta.DecodeOLHInfo(d)
		Expect(d.Err()).NotTo(HaveOccurred())
		return info
	}
	list := func() []rgwcls.DirEntry { return c.ListEntries(rookIndexPool, "", shard, "k") }
	listed := func() []string {
		var out []string
		for _, en := range list() {
			out = append(out, en.Key.Instance)
		}
		return out
	}
	listEntry := func(instance string) rgwcls.DirEntry {
		GinkgoHelper()
		for _, en := range list() {
			if en.Key.Instance == instance && en.Flags&rgwcls.FlagDeleteMarker == 0 {
				return en
			}
		}
		Fail("version " + instance + " is not listed")
		return rgwcls.DirEntry{}
	}
	currents := func() []string {
		var out []string
		for _, en := range list() {
			if en.Flags&rgwcls.FlagCurrent != 0 {
				out = append(out, en.Key.Instance)
			}
		}
		return out
	}
	instanceEntry := func(instance string) (rgwcls.DirEntry, bool) {
		return c.InstanceEntry(rookIndexPool, "", shard, rgwcls.ObjKey{Name: "k", Instance: instance})
	}
	// recordObject is the bucket's unlisted-version object, and records its
	// omap keys, in order.
	recordObject := func() *cephstate.Object {
		return c.Object(rookIndexPool, "", driver.UnlistedOIDForTest(&rec.Info))
	}
	records := func() []string {
		var out []string
		if o := recordObject(); o != nil {
			for k := range o.Omap {
				out = append(out, k)
			}
		}
		slices.Sort(out)
		return out
	}
	recordOf := func(instance string) string { return driver.UnlistedKeyForTest(version(instance)) }
	// nullMarker reports whether k holds the null delete marker's instance or
	// list entry.
	nullMarker := func() bool {
		_, ok := c.Entry(rookIndexPool, "", shard, rgwcls.InstanceIndexKey(rgwcls.ObjKey{Name: "k"}, true))
		return ok || slices.ContainsFunc(list(), func(en rgwcls.DirEntry) bool {
			return en.Key.Instance == "" && en.Flags&rgwcls.FlagDeleteMarker != 0
		})
	}
	olhLog := func() map[uint64][]rgwcls.OLHLogEntry {
		GinkgoHelper()
		e, ok := c.OLHEntry(rookIndexPool, "", shard, "k")
		Expect(ok).To(BeTrue(), "the OLH entry of k")
		return e.PendingLog
	}
	links := func() int {
		n := 0
		for _, w := range c.WritesTo(rookIndexPool, "", shard) {
			if callsMethod(w.Steps(), "bucket_link_olh") {
				n++
			}
		}
		return n
	}
	// listing is k's entries in a listing with versions or without.
	listing := func(ctx context.Context, versions bool) []string {
		GinkgoHelper()
		res, err := s.ListObjects(ctx, rec, op.ListObjectsParams{MaxKeys: 100, ListVersions: versions})
		Expect(err).NotTo(HaveOccurred())
		settleSuggestions(s)
		return versionIDs(res.Entries)
	}
	concurrent := func(err error) {
		GinkgoHelper()
		Expect(err).To(MatchError(op.ErrConcurrentModification))
	}
	// settledOn checks the key's one current version, instance, on the head
	// and in the listing, with no pending attr and the log trimmed.
	settledOn := func(ctx context.Context, instance string) {
		GinkgoHelper()
		settle(s)
		Expect(currents()).To(Equal([]string{instance}), "exactly one entry of k flagged current")
		Expect(list()[0].Key.Instance).To(Equal(instance), "the current version lists first")
		info := olhInfo()
		Expect([]any{info.Target.Key.Instance, info.Removed}).To(Equal([]any{instance, false}), "olh.info")
		Expect(pending()).To(BeEmpty(), "no pending attr")
		Expect(olhLog()).To(BeEmpty(), "the log is trimmed")
		Expect(listing(ctx, false)).To(Equal([]string{"k@" + orNull(instance)}), "a listing without versions shows k once")
	}

	Describe("removing a named version", func() {
		It("removes it while its head carries the expected write tag", func(ctx SpecContext) {
			put(ctx, "v1")
			put(ctx, "v2")
			Expect(del(ctx, "v1", op.DeleteParams{Expect: head(ctx, "v1")})).To(Equal(&op.DeleteObjectResult{VersionID: "v1"}))
			settle(s)
			Expect(versionHead("v1")).To(BeNil())
			Expect(listed()).To(Equal([]string{"v2"}))
			settledOn(ctx, "v2")
		})

		DescribeTable("refuses one whose head carries another write tag before its unlink, writing nothing",
			func(ctx SpecContext, r denc.Release, expect func() *op.ObjectState) {
				open(ctx, r)
				put(ctx, "v1")
				put(ctx, "v2")
				c.ResetCounters()
				_, err := del(ctx, "v1", op.DeleteParams{Expect: expect()})
				concurrent(err)
				Expect(c.Writes(testDataPool, "", olhOID)).To(BeZero(), "nothing written to the OLH head")
				Expect(c.Writes(rookIndexPool, "", shard)).To(BeZero(), "nothing written to the index")
				Expect(listed()).To(Equal([]string{"v2", "v1"}))
			},
			Entry("another tag, on squid", cephtest.On(denc.Squid), denc.Squid, func() *op.ObjectState {
				return &op.ObjectState{Exists: true, Attrs: map[string][]byte{meta.AttrIDTag: []byte("idtag-other")}}
			}),
			Entry("another tag, on tentacle", cephtest.On(denc.Tentacle), denc.Tentacle, func() *op.ObjectState {
				return &op.ObjectState{Exists: true, Attrs: map[string][]byte{meta.AttrIDTag: []byte("idtag-other")}}
			}),
			Entry("no tag, which reads as empty", cephtest.On(denc.Squid), denc.Squid, func() *op.ObjectState { return &op.ObjectState{Exists: true} }),
		)

		// The delete's own replay compares the write tag too, but a radosgw's
		// compares nothing: were the unlink sent, a request that follows the key
		// would remove what was written since, and the delete would succeed.
		DescribeTable("sends no unlink of a version written since it was judged, which a radosgw's replay would remove",
			func(ctx SpecContext, write func(ctx context.Context)) {
				put(ctx, "v1")
				put(ctx, "v2")
				_, client := startRadosgw(ctx, c, rec)
				clock.Store(time.Now().UnixNano())
				expect := head(ctx, "v1")
				write(ctx)
				unlinks := writes(calls("bucket_unlink_instance")).MayTakeNone().After(just(func() {
					_, err := client.GetObject(ctx, &s3.GetObjectInput{Bucket: aws.String(rec.Info.Bucket.Name), Key: aws.String("k")})
					GinkgoWriter.Println("radosgw's GET of k after the unlink:", err)
				})).Send()
				_, err := del(ctx, "v1", op.DeleteParams{Expect: expect, LockDecided: true})
				settle(s)
				Expect(versionHead("v1")).NotTo(BeNil(), "v1, written since it was judged")
				concurrent(err)
				Expect(unlinks.Hits()).To(BeZero(), "unlinks sent")
				Expect(listed()).To(Equal([]string{"v2", "v1"}))
			},
			Entry("an ACL", func(ctx context.Context) { attrWrite(ctx, "v1") }),
			Entry("a legal hold", func(ctx context.Context) { holdWrite(ctx, "v1") }),
		)

		DescribeTable("identifies a delete marker by its entry's versioned_epoch and mtime, which its state read by its version carries",
			func(ctx SpecContext, null bool, change func(ctx context.Context, e *op.ObjectState), current string) {
				put(ctx, "v1")
				if null {
					suspend()
				}
				m, err := del(ctx, "", op.DeleteParams{})
				Expect(err).NotTo(HaveOccurred())
				expect, err := s.StatObject(ctx, rec, version(m.VersionID))
				Expect(err).NotTo(HaveOccurred())
				Expect(expect.DeleteMarker).To(BeTrue())
				change(ctx, expect)
				settle(s)
				was := listed()
				c.ResetCounters()
				res, err := del(ctx, m.VersionID, op.DeleteParams{Expect: expect})
				settle(s)
				if current == "" {
					concurrent(err)
					Expect(c.Writes(testDataPool, "", olhOID)).To(BeZero(), "nothing written to the OLH head")
					Expect(c.Writes(rookIndexPool, "", shard)).To(BeZero(), "nothing written to the index")
					Expect(listed()).To(Equal(was))
					return
				}
				Expect(err).NotTo(HaveOccurred())
				Expect(res).To(Equal(&op.DeleteObjectResult{VersionID: m.VersionID, DeleteMarker: true}))
				Expect(slices.ContainsFunc(list(), func(en rgwcls.DirEntry) bool { return en.Flags&rgwcls.FlagDeleteMarker != 0 })).To(BeFalse(),
					"no delete marker listed")
				Expect(nullMarker()).To(BeFalse())
				settledOn(ctx, current)
			},
			Entry("a named marker, unchanged, is removed", false, func(context.Context, *op.ObjectState) {}, "v1"),
			Entry("a named marker named with another marker's state answers 409", false, func(ctx context.Context, e *op.ObjectState) {
				clock.Add(int64(time.Second))
				m2, err := del(ctx, "", op.DeleteParams{})
				Expect(err).NotTo(HaveOccurred())
				other, err := s.StatObject(ctx, rec, version(m2.VersionID))
				Expect(err).NotTo(HaveOccurred())
				*e = *other
			}, ""),
			Entry("a marker named with a state of data answers 409", false, func(_ context.Context, e *op.ObjectState) {
				*e = op.ObjectState{Exists: true}
			}, ""),
			Entry("the null marker, unchanged, is removed", true, func(context.Context, *op.ObjectState) {}, "v1"),
			Entry("the null marker a null PutObject replaced since answers 409", true, func(ctx context.Context, _ *op.ObjectState) {
				nullPut(ctx, "tag-new", "new")
			}, ""),
			Entry("the null marker a second delete replaced since answers 409", true, func(ctx context.Context, _ *op.ObjectState) {
				clock.Add(int64(time.Second))
				Expect(del(ctx, "", op.DeleteParams{})).To(Equal(&op.DeleteObjectResult{VersionID: "null", DeleteMarker: true}))
			}, ""),
			Entry("the null marker a second delete replaced in the same instant answers 409, on its versioned_epoch", true, func(ctx context.Context, _ *op.ObjectState) {
				Expect(del(ctx, "", op.DeleteParams{})).To(Equal(&op.DeleteObjectResult{VersionID: "null", DeleteMarker: true}))
			}, ""),
		)

		// The key's last version gone, its OLH is cleared, and the next one's
		// epochs start again at 2.
		It("tells the null marker from one at the same versioned_epoch of an OLH made again since, on its mtime", func(ctx SpecContext) {
			suspend()
			Expect(del(ctx, "", op.DeleteParams{})).To(Equal(&op.DeleteObjectResult{VersionID: "null", DeleteMarker: true}))
			expect, err := s.StatObject(ctx, rec, version(meta.NullInstance))
			Expect(err).NotTo(HaveOccurred())
			Expect(del(ctx, "null", op.DeleteParams{})).To(Equal(&op.DeleteObjectResult{VersionID: "null", DeleteMarker: true}))
			settle(s)
			Expect(olhHead()).To(BeNil(), "the OLH cleared")
			clock.Add(int64(time.Second))
			Expect(del(ctx, "", op.DeleteParams{})).To(Equal(&op.DeleteObjectResult{VersionID: "null", DeleteMarker: true}))
			again, err := s.StatObject(ctx, rec, version(meta.NullInstance))
			Expect(err).NotTo(HaveOccurred())
			Expect(again.VersionedEpoch).To(Equal(expect.VersionedEpoch), "the same versioned_epoch")
			settle(s)
			c.ResetCounters()
			_, err = del(ctx, "null", op.DeleteParams{Expect: expect})
			concurrent(err)
			Expect(c.Writes(testDataPool, "", olhOID)).To(BeZero(), "nothing written to the OLH head")
			Expect(c.Writes(rookIndexPool, "", shard)).To(BeZero(), "nothing written to the index")
			Expect(nullMarker()).To(BeTrue(), "the second marker stays")
		})

		It("refuses a version of data named with a delete marker's state, though its head has no write tag", func(ctx SpecContext) {
			put(ctx, "v1")
			v := version("v2")
			x := s.NewIndexOpForTest(rec, v, "go-tag-v2")
			x.SetBILogFlagsForTest(rgwcls.BILogFlagVersionedOp)
			Expect(x.Prepare(ctx, rgwcls.OpAdd)).To(Succeed())
			data, err := c.Pool(ctx, testDataPool, "")
			Expect(err).NotTo(HaveOccurred())
			w := radosclient.NewWriteOp()
			w.WriteFull([]byte("data-v2"))
			ver, err := data.Write(ctx, instanceHeadOID(v), w, radosclient.OpFlagNone)
			Expect(err).NotTo(HaveOccurred())
			Expect(x.CompleteSync(ctx, rgwcls.EntryVer{Pool: c.PoolID(testDataPool), Epoch: ver}, versionMeta(v))).To(Succeed())
			Expect(s.SetOLHForTest(ctx, rec, v, driver.OLHLink{})).To(Succeed())
			settle(s)
			c.ResetCounters()
			_, err = del(ctx, "v2", op.DeleteParams{Expect: &op.ObjectState{DeleteMarker: true}})
			concurrent(err)
			Expect(c.Writes(rookIndexPool, "", shard)).To(BeZero(), "nothing written to the index")
			Expect(listed()).To(Equal([]string{"v2", "v1"}))
		})

		It("guards on the empty expectation the removal of a version whose head has no write tag, refusing it once an attr write gave it one", func(ctx SpecContext) {
			put(ctx, "v1")
			v := version("v2")
			x := s.NewIndexOpForTest(rec, v, "go-tag-v2")
			x.SetBILogFlagsForTest(rgwcls.BILogFlagVersionedOp)
			Expect(x.Prepare(ctx, rgwcls.OpAdd)).To(Succeed())
			data, err := c.Pool(ctx, testDataPool, "")
			Expect(err).NotTo(HaveOccurred())
			w := radosclient.NewWriteOp()
			w.WriteFull([]byte("data-v2"))
			w.SetXattr(meta.AttrETag, []byte("etag-v2"))
			ver, err := data.Write(ctx, instanceHeadOID(v), w, radosclient.OpFlagNone)
			Expect(err).NotTo(HaveOccurred())
			Expect(x.CompleteSync(ctx, rgwcls.EntryVer{Pool: c.PoolID(testDataPool), Epoch: ver}, versionMeta(v))).To(Succeed())
			Expect(s.SetOLHForTest(ctx, rec, v, driver.OLHLink{})).To(Succeed())
			expect := head(ctx, "v2")
			Expect(expect.Attrs).NotTo(HaveKey(meta.AttrIDTag), "a head without a write tag")
			at(calls("bucket_unlink_instance"), 1, func() { attrWrite(ctx, "v2") })
			_, err = del(ctx, "v2", op.DeleteParams{Expect: expect})
			concurrent(err)
			settle(s)
			Expect(versionHead("v2")).NotTo(BeNil())
			settledOn(ctx, "v2")
		})

		DescribeTable("a refused removal leaves the version listed",
			func(ctx SpecContext, r denc.Release, current bool) {
				open(ctx, r)
				put(ctx, "v1")
				put(ctx, "v2")
				target, other := "v1", "v2"
				if current {
					target, other = "v2", "v1"
				}
				was := listEntry(target)
				info := olhHead().Xattrs[meta.AttrOLHInfo]
				expect := head(ctx, target)
				at(calls("bucket_unlink_instance"), 1, func() { attrWrite(ctx, target) })
				c.ResetCounters()
				_, err := del(ctx, target, op.DeleteParams{Expect: expect})
				concurrent(err)
				Expect(err).To(MatchError(driver.ErrRemovalRefused), "the own replay's refusal")
				settle(s)
				h := versionHead(target)
				Expect(h).NotTo(BeNil(), "the version's head")
				Expect(h.Xattrs[meta.AttrIDTag]).NotTo(Equal(expect.Attrs[meta.AttrIDTag]), "with the attr write's tag")
				_, ok := instanceEntry(target)
				Expect(ok).To(BeTrue(), "its instance entry")
				Expect(listing(ctx, true)).To(ContainElement("k@"+target), "ListObjectVersions lists it")
				if !current {
					Expect(listEntry(target).VersionedEpoch).To(Equal(was.VersionedEpoch), "back at its own epoch")
					Expect(listEntry(target).Flags).To(Equal(rgwcls.FlagVer), "non-current")
					Expect(olhHead().Xattrs[meta.AttrOLHInfo]).To(Equal(info), "olh.info unchanged")
					settledOn(ctx, other)
					return
				}
				Expect(listEntry(target).VersionedEpoch).To(BeNumerically(">", was.VersionedEpoch), "current again at a fresh epoch")
				Expect(listEntry(other).Flags).To(Equal(rgwcls.FlagVer), "the version the unlink promoted, demoted")
				settledOn(ctx, target)
			},
			Entry("a noncurrent version, on squid", cephtest.On(denc.Squid), denc.Squid, false),
			Entry("a noncurrent version, on tentacle", cephtest.On(denc.Tentacle), denc.Tentacle, false),
			Entry("the current version, on squid", cephtest.On(denc.Squid), denc.Squid, true),
			Entry("the current version, on tentacle", cephtest.On(denc.Tentacle), denc.Tentacle, true),
		)

		It("re-links nothing after a refusal returned with an error, leaving the removal in the log", func(ctx SpecContext) {
			put(ctx, "v1")
			put(ctx, "v2")
			expect := head(ctx, "v1")
			at(calls("bucket_unlink_instance"), 1, func() {
				attrWrite(ctx, "v1")
				writes(calls("bucket_trim_olh_log")).Every().Refuse(cephtap.EIO)
			})
			c.ResetCounters()
			_, err := del(ctx, "v1", op.DeleteParams{Expect: expect})
			Expect(err).To(MatchError(driver.ErrRemovalRefused))
			Expect(err).NotTo(MatchError(op.ErrConcurrentModification))
			_, unfinished := driver.UnfinishedOLHTail(err)
			Expect(unfinished).To(BeTrue(), "the trim is left")
			Expect(links()).To(BeZero(), "nothing re-linked")
			Expect(listed()).To(Equal([]string{"v2"}))
			Expect(olhLog()).NotTo(BeEmpty(), "the removal stays in the log")
			Expect(versionHead("v1")).NotTo(BeNil())
		})

		DescribeTable("another replay removes the refused version before the re-link, which re-links nothing",
			func(ctx SpecContext, landed bool) {
				put(ctx, "v1")
				put(ctx, "v2")
				expect := head(ctx, "v1")
				at(calls("bucket_unlink_instance"), 1, func() { attrWrite(ctx, "v1") })
				land := func() error { return nil }
				if !landed {
					land = late(ctx, completesDel)
				}
				// The own replay's head op is the first write to set olh.ver, the
				// unlink's init on a head with an OLH tag setting none; another
				// reader's replay, which read the log after the unlink, removes the
				// version first.
				before(func(w *radosclient.WriteOp) bool { return setsXattr(w, meta.AttrOLHVer) }, 1, func() {
					Expect(s.NewOLHIndexForTest(rec, version("v1")).RemoveInstance(ctx, version("v1"), nil)).To(Succeed())
					if landed {
						settle(s)
					}
				})
				c.ResetCounters()
				_, err := del(ctx, "v1", op.DeleteParams{Expect: expect})
				concurrent(err)
				Expect(links()).To(BeZero(), "nothing re-linked")
				Expect(land()).To(Succeed())
				settle(s)
				Expect(versionHead("v1")).To(BeNil())
				_, ok := instanceEntry("v1")
				Expect(ok).To(BeFalse())
				Expect(listed()).To(Equal([]string{"v2"}), "no list entry for a version with no head")
				settledOn(ctx, "v2")
			},
			Entry("its index completion landed, the instance entry gone", true),
			Entry("its index completion not yet landed, the instance entry still there", false),
		)

		DescribeTable("exactly one current entry after a fallback re-link",
			func(ctx SpecContext, arm func(ctx context.Context)) {
				put(ctx, "v1")
				put(ctx, "v2")
				was := listEntry("v2")
				expect := head(ctx, "v2")
				var release func()
				at(calls("bucket_unlink_instance"), 1, func() { release = attrWriteLate(ctx, "v2") })
				arm(ctx)
				_, err := del(ctx, "v2", op.DeleteParams{Expect: expect})
				concurrent(err)
				Expect(currents()).To(Equal([]string{"v3"}), "one entry flagged current while the attr write's completion is out")
				release()
				settle(s)
				Expect(listEntry("v2").VersionedEpoch).To(Equal(was.VersionedEpoch), "listed at its own epoch")
				Expect(listEntry("v2").Flags).To(Equal(rgwcls.FlagVer), "non-current")
				ie, ok := instanceEntry("v2")
				Expect(ok).To(BeTrue())
				Expect(ie.Flags).To(Equal(rgwcls.FlagVer), "its instance record carries FLAG_VER alone")
				Expect(listed()).To(Equal([]string{"v3", "v2", "v1"}))
				settledOn(ctx, "v3")
			},
			Entry("with a version linked and applied before the re-link reads the listing", func(ctx context.Context) {
				at(calls("bucket_trim_olh_log"), 1, func() { put(ctx, "v3") })
			}),
			// The inits are the unlink's, then the epoch-0 re-link's.
			Entry("with a version linked and applied between the re-link's read and its init", func(ctx context.Context) {
				before(inits, 2, func() { put(ctx, "v3") })
			}),
		)

		// The inits are the unlink's, then the epoch-0 re-link's first round's.
		It("re-links at epoch 0 in a later round when another writer's unlink moves the head before the first round's init", func(ctx SpecContext) {
			put(ctx, "v0")
			put(ctx, "v1")
			put(ctx, "v2")
			was := listEntry("v2")
			expect := head(ctx, "v2")
			at(calls("bucket_unlink_instance"), 1, func() { attrWrite(ctx, "v2") })
			before(inits, 2, func() {
				Expect(del(ctx, "v0", op.DeleteParams{})).To(Equal(&op.DeleteObjectResult{VersionID: "v0"}))
			})
			linked := links()
			_, err := del(ctx, "v2", op.DeleteParams{Expect: expect})
			concurrent(err)
			settle(s)
			Expect(links()-linked).To(Equal(1), "the first round links nothing over a head whose olh.ver alone moved")
			Expect(listed()).To(Equal([]string{"v2", "v1"}))
			Expect(listEntry("v2").VersionedEpoch).To(BeNumerically(">", was.VersionedEpoch), "current again at a fresh epoch")
			settledOn(ctx, "v2")

			Expect(del(ctx, "v1", op.DeleteParams{})).To(Equal(&op.DeleteObjectResult{VersionID: "v1"}))
			Expect(listed()).To(Equal([]string{"v2"}))
			settledOn(ctx, "v2")
			st, err := s.StatObject(ctx, rec, version(""))
			Expect(err).NotTo(HaveOccurred())
			Expect([]any{st.Exists, st.Key.Instance}).To(Equal([]any{true, "v2"}))
		})

		It("waits for another writer's pending modification before a round's link, and re-links at epoch 0 once it leaves", func(ctx SpecContext) {
			put(ctx, "v1")
			put(ctx, "v2")
			rw := newRGWWriter(c, s, rec, cephlink.Release(), "slow")
			rw.ReadHead(ctx)
			Expect(rw.Init(ctx)).To(BeTrue(), "a writer whose modification is pending")
			Expect(pending()).To(HaveLen(1))
			opTag := strings.TrimPrefix(pending()[0], meta.AttrOLHPendingPrefix)
			waits := 0
			driver.SetCondSleepForTest(s, func(ctx context.Context, _ time.Duration) error {
				if waits++; waits == 1 {
					s.OLHCancelModificationForTest(ctx, head(ctx, ""), opTag)
				}
				return nil
			})
			was := listEntry("v2")
			expect := head(ctx, "v2")
			at(calls("bucket_unlink_instance"), 1, func() { attrWrite(ctx, "v2") })
			_, err := del(ctx, "v2", op.DeleteParams{Expect: expect})
			concurrent(err)
			Expect(waits).To(Equal(1), "one wait, which the writer's modification left during")
			settle(s)
			Expect(listed()).To(Equal([]string{"v2", "v1"}))
			Expect(listEntry("v2").VersionedEpoch).To(BeNumerically(">", was.VersionedEpoch), "current again at a fresh epoch")
			settledOn(ctx, "v2")
		})

		It("re-links at epoch 0 past a pending attr expired since, removing it first", func(ctx SpecContext) {
			put(ctx, "v1")
			put(ctx, "v2")
			rw := newRGWWriter(c, s, rec, cephlink.Release(), "dead")
			rw.ReadHead(ctx)
			Expect(rw.Init(ctx)).To(BeTrue(), "a writer that dies after its init")
			clock.Add(int64(2 * time.Hour))
			was := listEntry("v2")
			expect := head(ctx, "v2")
			at(calls("bucket_unlink_instance"), 1, func() { attrWrite(ctx, "v2") })
			_, err := del(ctx, "v2", op.DeleteParams{Expect: expect})
			concurrent(err)
			settle(s)
			Expect(listed()).To(Equal([]string{"v2", "v1"}))
			Expect(listEntry("v2").VersionedEpoch).To(BeNumerically(">", was.VersionedEpoch), "current again at a fresh epoch")
			settledOn(ctx, "v2")
		})

		It("re-links at epoch 0 past a pending attr no writer removes, once its wait has passed", func(ctx SpecContext) {
			put(ctx, "v1")
			put(ctx, "v2")
			rw := newRGWWriter(c, s, rec, cephlink.Release(), "dead")
			rw.ReadHead(ctx)
			Expect(rw.Init(ctx)).To(BeTrue(), "a writer that dies after its init")
			stuck := pending()
			was := listEntry("v2")
			expect := head(ctx, "v2")
			at(calls("bucket_unlink_instance"), 1, func() { attrWrite(ctx, "v2") })
			_, err := del(ctx, "v2", op.DeleteParams{Expect: expect})
			concurrent(err)
			settle(s)
			Expect(listed()).To(Equal([]string{"v2", "v1"}))
			Expect(currents()).To(Equal([]string{"v2"}))
			Expect(listEntry("v2").VersionedEpoch).To(BeNumerically(">", was.VersionedEpoch), "current again at a fresh epoch")
			Expect(olhInfo().Target.Key.Instance).To(Equal("v2"))
			Expect(pending()).To(Equal(stuck), "the dead writer's pending attr alone stays")
		})

		It("removes, not writes, the placeholder its reset's prepare makes when another replay removed the version since the reset read it", func(ctx SpecContext) {
			put(ctx, "v1")
			put(ctx, "v2")
			expect := head(ctx, "v2")
			at(calls("bucket_unlink_instance"), 1, func() { attrWrite(ctx, "v2") })
			at(calls("bucket_trim_olh_log"), 1, func() { put(ctx, "v3") })
			// The prepares of an ADD of v2 are the attr write's, then the reset's.
			before(prepares("v2", rgwcls.OpAdd), 2, func() {
				Expect(s.NewOLHIndexForTest(rec, version("v2")).RemoveInstance(ctx, version("v2"), nil)).To(Succeed())
				settle(s)
			})
			_, err := del(ctx, "v2", op.DeleteParams{Expect: expect})
			concurrent(err)
			settle(s)
			Expect(versionHead("v2")).To(BeNil())
			_, ok := instanceEntry("v2")
			Expect(ok).To(BeFalse(), "no entry for a version with no head")
			Expect(listed()).To(Equal([]string{"v3", "v1"}))
			settledOn(ctx, "v3")
		})

		It("lists below a remade OLH a version whose OLH entry the refused removal's replay cleared", func(ctx SpecContext) {
			put(ctx, "v1")
			expect := head(ctx, "v1")
			at(calls("bucket_unlink_instance"), 1, func() { attrWrite(ctx, "v1") })
			at(calls("bucket_clear_olh"), 1, func() { put(ctx, "v2") })
			_, err := del(ctx, "v1", op.DeleteParams{Expect: expect})
			concurrent(err)
			settle(s)
			Expect(listed()).To(Equal([]string{"v2", "v1"}), "v1, epoch 2 of the cleared OLH, lists below v2, epoch 2 of the new one")
			Expect(listEntry("v1").Flags).To(Equal(rgwcls.FlagVer))
			settledOn(ctx, "v2")
		})

		It("tells a remade OLH by its tag once the new OLH's epochs have passed the version's own", func(ctx SpecContext) {
			put(ctx, "v1")
			expect := head(ctx, "v1")
			at(calls("bucket_unlink_instance"), 1, func() { attrWrite(ctx, "v1") })
			at(calls("bucket_clear_olh"), 1, func() {
				put(ctx, "v2")
				put(ctx, "v3")
			})
			_, err := del(ctx, "v1", op.DeleteParams{Expect: expect})
			concurrent(err)
			settle(s)
			Expect(listed()).To(Equal([]string{"v3", "v2", "v1"}), "v1, epoch 2 of the cleared OLH, below v2 at epoch 2 of the new one")
			Expect(listEntry("v1").VersionedEpoch).To(BeEquivalentTo(1))
			settledOn(ctx, "v3")
		})

		It("runs its own replay whatever SkipOLHUpdate says", func(ctx SpecContext) {
			put(ctx, "v1")
			put(ctx, "v2")
			Expect(del(ctx, "v1", op.DeleteParams{Expect: head(ctx, "v1"), SkipOLHUpdate: true})).To(Equal(&op.DeleteObjectResult{VersionID: "v1"}))
			settle(s)
			Expect(versionHead("v1")).To(BeNil(), "the replay that removes it ran")
			settledOn(ctx, "v2")
		})

		// A second delete of the refused version unlinks it while the refused
		// delete lists it again: a DeleteObjects entry, whose replay waits for
		// the request's last delete of the key, or a plain delete. Its removal
		// is in the log before the relist would link the version, or its
		// unlink changes the OLH entry the relist's link compares, so the
		// relist links nothing, and the second delete's replay removes the
		// version: a link logged after that removal would make the replay
		// keep it, undoing the second delete.
		DescribeTable("a second delete of the refused version during its relist is honored",
			func(ctx SpecContext, current, skip bool, when func(fn func())) {
				put(ctx, "v1")
				put(ctx, "v2")
				target, other := "v1", "v2"
				if current {
					target, other = "v2", "v1"
				}
				expect := head(ctx, target)
				at(calls("bucket_unlink_instance"), 1, func() { attrWrite(ctx, target) })
				var res *op.DeleteObjectResult
				var derr error
				when(func() { res, derr = del(ctx, target, op.DeleteParams{SkipOLHUpdate: skip}) })
				_, err := del(ctx, target, op.DeleteParams{Expect: expect})
				concurrent(err)
				Expect(derr).NotTo(HaveOccurred(), "the second delete")
				Expect(res).To(Equal(&op.DeleteObjectResult{VersionID: target}))
				settle(s)
				if skip {
					Expect(s.UpdateOLHForTest(ctx, rec, head(ctx, ""))).To(Succeed(), "the second delete's request replays the key")
				}
				settle(s)
				Expect(versionHead(target)).To(BeNil(), "the second delete removed the version")
				_, ok := instanceEntry(target)
				Expect(ok).To(BeFalse(), "its instance entry")
				Expect(listed()).To(Equal([]string{other}), "no list entry is left for it")
				settledOn(ctx, other)
			},
			// The trim is the refused delete's own replay's; the inits are the
			// refused delete's unlink's, then the relist's.
			Entry("the current version, a DeleteObjects entry before the relist reads the key", true, true,
				func(fn func()) { at(calls("bucket_trim_olh_log"), 1, fn) }),
			Entry("the current version, a DeleteObjects entry before the relist's init", true, true,
				func(fn func()) { before(inits, 2, fn) }),
			Entry("the current version, a DeleteObjects entry between the relist's init and its link", true, true,
				func(fn func()) { before(calls("bucket_link_olh"), 1, fn) }),
			Entry("the current version, a plain delete between the relist's init and its link", true, false,
				func(fn func()) { before(calls("bucket_link_olh"), 1, fn) }),
			Entry("the current version, a plain delete before the relist reads the key", true, false,
				func(fn func()) { at(calls("bucket_trim_olh_log"), 1, fn) }),
			Entry("a noncurrent version listed below, a DeleteObjects entry before the relist reads the key", false, true,
				func(fn func()) { at(calls("bucket_trim_olh_log"), 1, fn) }),
			Entry("a noncurrent version listed below, a DeleteObjects entry just before its link", false, true,
				func(fn func()) { before(calls("bucket_link_olh"), 1, fn) }),
			Entry("a noncurrent version listed below, a plain delete just before its link", false, false,
				func(fn func()) { before(calls("bucket_link_olh"), 1, fn) }),
		)

		// The log may name a removal of another version, whose delete stopped
		// before its replay: only the refused version's own ends its relist.
		DescribeTable("lists the refused version again over the logged removal of another version",
			func(ctx SpecContext, target, removed string) {
				put(ctx, "v1")
				put(ctx, "v2")
				put(ctx, "v3")
				expect := head(ctx, target)
				at(calls("bucket_unlink_instance"), 1, func() { attrWrite(ctx, target) })
				at(calls("bucket_trim_olh_log"), 1, func() {
					_, err := del(ctx, removed, op.DeleteParams{SkipOLHUpdate: true, LockDecided: true})
					Expect(err).NotTo(HaveOccurred(), "the delete of %s", removed)
					e, ok := c.OLHEntry(rookIndexPool, "", shard, "k")
					Expect(ok).To(BeTrue())
					Expect(e.PendingLog).To(ContainElement(ContainElement(And(
						HaveField("Op", rgwcls.OLHOpRemoveInstance), HaveField("Key.Instance", removed),
					))), "its removal waits in the log")
				})
				_, err := del(ctx, target, op.DeleteParams{Expect: expect})
				concurrent(err)
				settle(s)
				Expect(listed()).To(ContainElement(target), "listed again")
				Expect(s.UpdateOLHForTest(ctx, rec, head(ctx, ""))).To(Succeed())
				settle(s)
				Expect(versionHead(target)).NotTo(BeNil())
				Expect(versionHead(removed)).To(BeNil(), "a replay removes the other version")
				Expect(listed()).To(ConsistOf(slices.DeleteFunc([]string{"v1", "v2", "v3"}, func(v string) bool { return v == removed })))
			},
			Entry("a noncurrent version, below the current one's removal", "v1", "v3"),
			Entry("a noncurrent version, above another's removal", "v2", "v1"),
			Entry("the current version", "v3", "v1"),
		)

		// Another writer's link of the key just before each of the relist's
		// first n links changes the OLH entry the link compares, which refuses
		// it: contention, after which the relist reads again and tries again.
		DescribeTable("lists the refused version again once the writers contending with its relist stop",
			func(ctx SpecContext, current bool, n int) {
				put(ctx, "v1")
				put(ctx, "v2")
				target := "v1"
				if current {
					target = "v2"
				}
				backoffs := 0
				driver.SetCondSleepForTest(s, func(context.Context, time.Duration) error {
					backoffs++
					return nil
				})
				expect := head(ctx, target)
				at(calls("bucket_unlink_instance"), 1, func() { attrWrite(ctx, target) })
				for k := 1; k <= n; k++ {
					before(relinks, 1, func() { put(ctx, fmt.Sprintf("w%02d", k)) })
				}
				_, err := del(ctx, target, op.DeleteParams{Expect: expect})
				concurrent(err)
				settle(s)
				Expect(backoffs).To(BeNumerically(">=", n), "a backoff after each refused link")
				Expect(versionHead(target)).NotTo(BeNil())
				Expect(listed()).To(ContainElement(target), "listed again")
				Expect(listing(ctx, true)).To(ContainElement("k@"+target), "ListObjectVersions lists it")
				settledOn(ctx, fmt.Sprintf("w%02d", n))
			},
			Entry("a noncurrent version, six links in a row", false, 6),
			Entry("the current version, six links in a row", true, 6),
			Entry("a noncurrent version, a writer contending for twenty-five links", false, 25),
		)

		It("lists the refused version though its client cancels the request mid-relist", func(ctx SpecContext) {
			put(ctx, "v1")
			put(ctx, "v2")
			rctx, cancel := context.WithCancel(ctx)
			defer cancel()
			expect := head(ctx, "v1")
			at(calls("bucket_unlink_instance"), 1, func() { attrWrite(ctx, "v1") })
			for k := 1; k <= 3; k++ {
				before(relinks, 1, func() {
					put(ctx, fmt.Sprintf("w%02d", k))
					if k == 3 {
						cancel()
					}
				})
			}
			_, err := s.DeleteObject(rctx, rec, version("v1"), op.DeleteParams{Expect: expect})
			concurrent(err)
			settle(s)
			Expect(versionHead("v1")).NotTo(BeNil())
			Expect(listed()).To(ContainElement("v1"), "the relist went on past the cancellation")
			settledOn(ctx, "w03")
		})

		// contend has another writer link its one version w of the key, again
		// and again, just before each of the relist's links, until contending is
		// disarmed; sent counts its links. The relist's other bound, the cap on
		// its time, is put out of reach: a hundred tries on a busy cluster can
		// take longer than relistCap.
		contend := func(ctx context.Context) (contending *cephtap.Arm, sent *atomic.Int32) {
			GinkgoHelper()
			driver.SetRelistCapForTest(s, driver.RelistBackstop)
			sent = new(atomic.Int32)
			return writes(relinks).Every().Before(just(func() {
				if sent.Add(1) == 1 {
					put(ctx, "w")
					return
				}
				Expect(s.SetOLHForTest(ctx, rec, version("w"), driver.OLHLink{})).To(Succeed())
			})).Send(), sent
		}

		// Each of the relist's links meets another writer's link of the key
		// first: the relist stops at its bound, olhAttempts tries, and the
		// version stays stored and unlisted, the window the differences entry
		// records.
		It("leaves the refused version unlisted once an unbroken stream of other writers' links has refused its relist olhAttempts times", func(ctx SpecContext) {
			put(ctx, "v1")
			put(ctx, "v2")
			expect := head(ctx, "v1")
			at(calls("bucket_unlink_instance"), 1, func() { attrWrite(ctx, "v1") })
			_, sent := contend(ctx)
			_, err := del(ctx, "v1", op.DeleteParams{Expect: expect})
			concurrent(err)
			settle(s)
			Expect(sent.Load()).To(BeNumerically(">=", driver.OLHAttempts), "relist links sent")
			Expect(sent.Load()).To(BeNumerically("<", 2*driver.OLHAttempts), "the relist stopped at its bound")
			Expect(versionHead("v1")).NotTo(BeNil(), "stored")
			_, ok := instanceEntry("v1")
			Expect(ok).To(BeTrue(), "its instance entry")
			Expect(listed()).NotTo(ContainElement("v1"), "listed nowhere")
		})

		// The version the bound leaves stored and unlisted is the bucket's
		// last: its listing reads empty, and DeleteBucket refuses the bucket
		// rather than remove the index and leave v1's head behind.
		DescribeTable("keeps the bucket whose last version the relist left unlisted until a delete by its id removes it",
			func(ctx SpecContext, r denc.Release) {
				open(ctx, r)
				put(ctx, "v1")
				put(ctx, "v2")
				expect := head(ctx, "v1")
				at(calls("bucket_unlink_instance"), 1, func() { attrWrite(ctx, "v1") })
				contending, _ := contend(ctx)
				_, err := del(ctx, "v1", op.DeleteParams{Expect: expect})
				concurrent(err)
				settle(s)
				contending.Disarm()
				Expect(listed()).NotTo(ContainElement("v1"))
				for _, instance := range listed() {
					_, derr := del(ctx, instance, op.DeleteParams{})
					Expect(derr).NotTo(HaveOccurred(), instance)
				}
				settle(s)
				Expect(listing(ctx, true)).To(BeEmpty(), "no listing shows v1")
				stats, err := s.BucketStats(ctx, rec)
				Expect(err).NotTo(HaveOccurred())
				Expect(stats.NumObjects).To(BeEquivalentTo(1), "the header counts v1")

				Expect(s.DeleteBucket(ctx, rec)).To(MatchError(op.ErrBucketNotEmpty))
				Expect(versionHead("v1")).NotTo(BeNil(), "v1's head stays")
				_, ok := instanceEntry("v1")
				Expect(ok).To(BeTrue(), "and its instance entry")
				Expect(c.Object(rookMetaPool, rookRoot, ".bucket.meta.plain:"+rec.Info.Bucket.ID)).NotTo(BeNil(), "the instance")
				stats, err = s.BucketStats(ctx, rec)
				Expect(err).NotTo(HaveOccurred())
				Expect(stats.NumObjects).To(BeEquivalentTo(1))

				_, err = del(ctx, "v1", op.DeleteParams{})
				Expect(err).NotTo(HaveOccurred())
				settle(s)
				Expect(versionHead("v1")).To(BeNil())
				Expect(s.DeleteBucket(ctx, rec)).To(Succeed())
				Expect(c.Object(rookIndexPool, "", shard)).To(BeNil(), "clean_index")
				Expect(c.Object(rookMetaPool, rookRoot, ".bucket.meta.plain:"+rec.Info.Bucket.ID)).To(BeNil())
			},
			Entry("on Squid", cephtest.On(denc.Squid), denc.Squid),
			Entry("on Tentacle", cephtest.On(denc.Tentacle), denc.Tentacle),
		)

		// A versioned write whose link never landed, its outcome unknown,
		// leaves its head and a completed instance entry no listing shows,
		// which removeFailedVersion does not remove.
		DescribeTable("keeps the bucket whose only version a write left unlinked",
			func(ctx SpecContext, r denc.Release) {
				open(ctx, r)
				write(ctx, "v1")
				settle(s)
				Expect(listing(ctx, true)).To(BeEmpty())
				stats, err := s.BucketStats(ctx, rec)
				Expect(err).NotTo(HaveOccurred())
				Expect(stats.NumObjects).To(BeEquivalentTo(1))
				Expect(s.DeleteBucket(ctx, rec)).To(MatchError(op.ErrBucketNotEmpty))
				Expect(versionHead("v1")).NotTo(BeNil())
				_, ok := instanceEntry("v1")
				Expect(ok).To(BeTrue())
				stats, err = s.BucketStats(ctx, rec)
				Expect(err).NotTo(HaveOccurred())
				Expect(stats.NumObjects).To(BeEquivalentTo(1))
			},
			Entry("on Squid", cephtest.On(denc.Squid), denc.Squid),
			Entry("on Tentacle", cephtest.On(denc.Tentacle), denc.Tentacle),
		)

		// A writer's unlink of a version under a legal hold, logged and left to
		// a replay its gateway never ran, as radosgw's removal of a locked
		// version that an rgw-go replay applies first: another reader's replay
		// keeps the version for its hold, unlisted.
		DescribeTable("keeps the bucket whose last version a replay kept for its legal hold",
			func(ctx SpecContext, r denc.Release) {
				open(ctx, r)
				put(ctx, "v1")
				put(ctx, "v2")
				holdWrite(ctx, "v2")
				Expect(s.UnlinkObjInstanceForTest(ctx, rec, version("v2"), driver.OLHUnlink{SkipUpdate: true})).To(Succeed())
				Expect(s.UpdateOLHForTest(ctx, rec, head(ctx, ""))).To(Succeed(), "another reader's replay")
				settle(s)
				Expect(versionHead("v2")).NotTo(BeNil(), "kept for its hold")
				Expect(listed()).NotTo(ContainElement("v2"))
				_, err := del(ctx, "v1", op.DeleteParams{})
				Expect(err).NotTo(HaveOccurred())
				settle(s)
				Expect(listing(ctx, true)).To(BeEmpty())
				stats, err := s.BucketStats(ctx, rec)
				Expect(err).NotTo(HaveOccurred())
				Expect(stats.NumObjects).To(BeEquivalentTo(1), "the header counts v2")
				Expect(s.DeleteBucket(ctx, rec)).To(MatchError(op.ErrBucketNotEmpty))
				Expect(versionHead("v2")).NotTo(BeNil())
				Expect(versionHead("v2").Xattrs).To(HaveKey(meta.AttrObjectLegalHold))
				_, ok := instanceEntry("v2")
				Expect(ok).To(BeTrue())
				stats, err = s.BucketStats(ctx, rec)
				Expect(err).NotTo(HaveOccurred())
				Expect(stats.NumObjects).To(BeEquivalentTo(1))
			},
			Entry("on Squid", cephtest.On(denc.Squid), denc.Squid),
			Entry("on Tentacle", cephtest.On(denc.Tentacle), denc.Tentacle),
		)

		// The relist's bound left v1 unlisted, the bucket's last version, and
		// the replay that refused its removal recorded it before its trim. A
		// record younger than its settling age waits, so the index check
		// refuses the bucket as before; once it has settled, DeleteBucket lists
		// v1 again and refuses the bucket with v1 listed, which its owner then
		// removes by its id.
		DescribeTable("lists the last version a relist left unlisted again once its record settles, so its owner can remove it and delete the bucket",
			func(ctx SpecContext, r denc.Release) {
				open(ctx, r)
				put(ctx, "v1")
				put(ctx, "v2")
				expect := head(ctx, "v1")
				at(calls("bucket_unlink_instance"), 1, func() { attrWrite(ctx, "v1") })
				contending, _ := contend(ctx)
				_, err := del(ctx, "v1", op.DeleteParams{Expect: expect})
				concurrent(err)
				settle(s)
				contending.Disarm()
				for _, instance := range listed() {
					_, derr := del(ctx, instance, op.DeleteParams{})
					Expect(derr).NotTo(HaveOccurred(), instance)
				}
				settle(s)
				Expect(listing(ctx, true)).To(BeEmpty(), "no listing shows v1")
				Expect(records()).To(Equal([]string{recordOf("v1")}), "the refusing replay recorded v1")

				Expect(s.DeleteBucket(ctx, rec)).To(MatchError(ContainSubstring("its index holds 1 entries")), "the record has not settled; the index check refuses")
				Expect(listing(ctx, true)).To(BeEmpty())
				Expect(records()).To(Equal([]string{recordOf("v1")}))

				clock.Add(int64(driver.UnlistedSettle))
				err = s.DeleteBucket(ctx, rec)
				Expect(err).To(MatchError(op.ErrBucketNotEmpty))
				Expect(err).To(MatchError(ContainSubstring("1 versions no listing showed are listed again")))
				Expect(listing(ctx, true)).To(Equal([]string{"k@v1"}), "ListObjectVersions shows v1")
				Expect(records()).To(BeEmpty(), "its record is taken")
				stats, err := s.BucketStats(ctx, rec)
				Expect(err).NotTo(HaveOccurred())
				Expect(stats.NumObjects).To(BeEquivalentTo(1), "the header counts v1, the one version stored")
				Expect(c.Object(rookMetaPool, rookRoot, ".bucket.meta.plain:"+rec.Info.Bucket.ID)).NotTo(BeNil(), "the bucket stands")

				_, err = del(ctx, "v1", op.DeleteParams{})
				Expect(err).NotTo(HaveOccurred())
				settle(s)
				Expect(versionHead("v1")).To(BeNil())
				Expect(s.DeleteBucket(ctx, rec)).To(Succeed())
				Expect(c.Object(rookIndexPool, "", shard)).To(BeNil(), "clean_index")
				Expect(recordObject()).To(BeNil(), "the record object goes with the bucket")
				Expect(c.Object(rookMetaPool, rookRoot, ".bucket.meta.plain:"+rec.Info.Bucket.ID)).To(BeNil())
			},
			Entry("on Squid", cephtest.On(denc.Squid), denc.Squid),
			Entry("on Tentacle", cephtest.On(denc.Tentacle), denc.Tentacle),
		)

		// As above for a version another reader's replay kept for its legal
		// hold, whose writer never replayed its unlink. The record names that
		// writer's removal pending, which the listing leaves for the writer's
		// check, so the record stays until the next pass reads it, the version
		// listed, or the bucket goes.
		DescribeTable("lists the last version a replay kept for its legal hold again once its record settles",
			func(ctx SpecContext, r denc.Release) {
				open(ctx, r)
				put(ctx, "v1")
				put(ctx, "v2")
				holdWrite(ctx, "v2")
				Expect(s.UnlinkObjInstanceForTest(ctx, rec, version("v2"), driver.OLHUnlink{SkipUpdate: true})).To(Succeed())
				Expect(s.UpdateOLHForTest(ctx, rec, head(ctx, ""))).To(Succeed(), "another reader's replay")
				settle(s)
				Expect(listed()).NotTo(ContainElement("v2"))
				Expect(records()).To(Equal([]string{recordOf("v2")}), "the keeping replay recorded v2")
				_, err := del(ctx, "v1", op.DeleteParams{})
				Expect(err).NotTo(HaveOccurred())
				settle(s)
				Expect(listing(ctx, true)).To(BeEmpty())

				clock.Add(int64(driver.UnlistedSettle))
				Expect(s.DeleteBucket(ctx, rec)).To(MatchError(op.ErrBucketNotEmpty))
				Expect(listing(ctx, true)).To(Equal([]string{"k@v2"}), "ListObjectVersions shows v2")
				Expect(versionHead("v2").Xattrs).To(HaveKey(meta.AttrObjectLegalHold), "under its hold")
				rm, ok := s.UnlistedRemovalsForTest(ctx, rec, version("v2"))
				Expect(ok).To(BeTrue(), "v2's record, left for its writer's check")
				Expect(rm).To(ConsistOf(driver.RemovalPending))

				off := objectlock.EncodeLegalHold(meta.ObjectLegalHold{Status: "OFF"})
				Expect(s.SetObjectAttrs(ctx, head(ctx, "v2"), map[string][]byte{meta.AttrObjectLegalHold: off}, nil)).To(Succeed())
				settle(s)
				_, err = del(ctx, "v2", op.DeleteParams{LockDecided: true})
				Expect(err).NotTo(HaveOccurred())
				settle(s)
				Expect(versionHead("v2")).To(BeNil())
				Expect(s.DeleteBucket(ctx, rec)).To(Succeed())
				Expect(c.Object(rookIndexPool, "", shard)).To(BeNil())
				Expect(recordObject()).To(BeNil())
			},
			Entry("on Squid", cephtest.On(denc.Squid), denc.Squid),
			Entry("on Tentacle", cephtest.On(denc.Tentacle), denc.Tentacle),
		)

		DescribeTable("takes the record of a version listed again or gone, and of one that does not parse, and keeps one not yet settled",
			func(ctx SpecContext, r denc.Release) {
				open(ctx, r)
				put(ctx, "v1")
				Expect(s.RecordUnlistedForTest(ctx, rec, []meta.ObjKey{version("v1"), version("v9")}, nil)).To(Succeed())
				pool, err := c.Pool(ctx, rookIndexPool, "")
				Expect(err).NotTo(HaveOccurred())
				w := radosclient.NewWriteOp()
				w.OmapSet(map[string][]byte{"junk": []byte("{")})
				_, err = pool.Write(ctx, driver.UnlistedOIDForTest(&rec.Info), w, radosclient.OpFlagNone)
				Expect(err).NotTo(HaveOccurred())
				n, err := s.RelistUnlistedForTest(ctx, rec)
				Expect(err).NotTo(HaveOccurred())
				Expect(n).To(BeZero())
				Expect(records()).To(Equal([]string{recordOf("v1"), recordOf("v9")}), "the records not yet settled stay; the one that does not parse goes")

				clock.Add(int64(driver.UnlistedSettle))
				Expect(s.RecordUnlistedForTest(ctx, rec, []meta.ObjKey{version("v8")}, nil)).To(Succeed())
				n, err = s.RelistUnlistedForTest(ctx, rec)
				Expect(err).NotTo(HaveOccurred())
				Expect(n).To(BeZero(), "nothing to list again")
				Expect(records()).To(Equal([]string{recordOf("v8")}), "v1 listed and v9 gone take theirs; v8's has not settled")
				Expect(listed()).To(Equal([]string{"v1"}))
			},
			Entry("on Squid", cephtest.On(denc.Squid), denc.Squid),
			Entry("on Tentacle", cephtest.On(denc.Tentacle), denc.Tentacle),
		)

		It("removes the record object with a purged bucket", func(ctx SpecContext) {
			Expect(s.RecordUnlistedForTest(ctx, rec, []meta.ObjKey{version("v1")}, nil)).To(Succeed())
			Expect(recordObject()).NotTo(BeNil())
			Expect(deletePurged(ctx, s, rec)).To(Succeed())
			Expect(recordObject()).To(BeNil())
			Expect(c.Object(rookIndexPool, "", shard)).To(BeNil())
		})

		// keptForHold leaves v2, with v1 below it, unlisted and recorded: a
		// writer's unlink of v2 under a legal hold that its gateway never
		// replayed, which another reader's replay keeps for the hold.
		keptForHold := func(ctx context.Context) {
			GinkgoHelper()
			holdWrite(ctx, "v2")
			Expect(s.UnlinkObjInstanceForTest(ctx, rec, version("v2"), driver.OLHUnlink{SkipUpdate: true})).To(Succeed())
			Expect(s.UpdateOLHForTest(ctx, rec, head(ctx, ""))).To(Succeed(), "another reader's replay")
			settle(s)
			Expect(listed()).NotTo(ContainElement("v2"))
			Expect(records()).To(Equal([]string{recordOf("v2")}))
		}

		// A record's key holds no NUL, which librados would cut an omap
		// listing's start key at, so a reader pages past the first thousand
		// records. Here the thousand records of versions gone sort first and
		// v2's comes on the second page. v2's record names its writer's
		// removal pending, so it stays once v2 is listed, until the next pass.
		DescribeTable("lists again a version whose record lies past the first page of records",
			func(ctx SpecContext, r denc.Release) {
				open(ctx, r)
				put(ctx, "v1")
				put(ctx, "v2")
				keptForHold(ctx)
				gone := make([]meta.ObjKey, 0, 1000)
				for i := range 1000 {
					gone = append(gone, meta.ObjKey{Name: fmt.Sprintf("a%04d", i), Instance: "v1"})
				}
				Expect(s.RecordUnlistedForTest(ctx, rec, gone, nil)).To(Succeed())
				Expect(records()).To(HaveLen(1001))
				Expect(records()[1000]).To(Equal(recordOf("v2")), "v2's record sorts last")

				clock.Add(int64(driver.UnlistedSettle))
				n, err := s.RelistUnlistedForTest(ctx, rec)
				Expect(err).NotTo(HaveOccurred())
				Expect(n).To(Equal(1), "v2, from the second page")
				Expect(listed()).To(ContainElement("v2"))
				Expect(records()).To(Equal([]string{recordOf("v2")}), "the versions gone take theirs; v2's names a removal pending")
				n, err = s.RelistUnlistedForTest(ctx, rec)
				Expect(err).NotTo(HaveOccurred())
				Expect(n).To(BeZero())
				Expect(records()).To(BeEmpty(), "the next pass takes v2's, v2 listed")
			},
			Entry("on Squid", cephtest.On(denc.Squid), denc.Squid),
			Entry("on Tentacle", cephtest.On(denc.Tentacle), denc.Tentacle),
		)

		// onlyVersionRefused leaves v2, the key's only version, unlisted and
		// recorded, with the record settled: its guarded delete refused, the
		// relist ended at once by its backstop. The refused replay cleared the
		// key's OLH, so the OLH tag the record carries, which it returns, is
		// on no OLH entry any more.
		onlyVersionRefused := func(ctx context.Context) []byte {
			GinkgoHelper()
			put(ctx, "v2")
			tag := slices.Clone(olhHead().Xattrs[meta.AttrOLHIDTag])
			expect := head(ctx, "v2")
			at(calls("bucket_unlink_instance"), 1, func() { attrWrite(ctx, "v2") })
			driver.SetRelistBackstopForTest(s, time.Nanosecond)
			_, err := del(ctx, "v2", op.DeleteParams{Expect: expect})
			concurrent(err)
			driver.SetRelistBackstopForTest(s, 0)
			settle(s)
			Expect(olhHead()).To(BeNil(), "the refused replay cleared the key's OLH")
			Expect(listed()).To(BeEmpty())
			Expect(records()).To(Equal([]string{recordOf("v2")}))
			clock.Add(int64(driver.UnlistedSettle))
			return tag
		}
		// listedOnceCurrent checks v2 is k's one listed version, current.
		listedOnceCurrent := func(ctx context.Context) {
			GinkgoHelper()
			settle(s)
			Expect(listed()).To(Equal([]string{"v2"}), "v2, listed once")
			Expect(currents()).To(Equal([]string{"v2"}), "and current")
			Expect(listing(ctx, false)).To(Equal([]string{"k@v2"}), "a listing without versions shows k")
			Expect(records()).To(BeEmpty())
		}

		// The first relist's link makes a new OLH under a fresh tag; the second
		// would take that for an OLH made again and link v2 below it, taking
		// its current flag, but finds v2 listed and links nothing.
		DescribeTable("leaves the version current and listed once when the writer's relist and a reader's both run",
			func(ctx SpecContext, r denc.Release, order []string, readerListed int) {
				open(ctx, r)
				tag := onlyVersionRefused(ctx)
				for _, who := range order {
					switch who {
					case "writer":
						Expect(s.RunRelistForTest(ctx, rec, version("v2"), tag)).To(Succeed())
					case "reader":
						n, err := s.RelistUnlistedForTest(ctx, rec)
						Expect(err).NotTo(HaveOccurred())
						Expect(n).To(Equal(readerListed))
					}
				}
				listedOnceCurrent(ctx)
			},
			Entry("on Squid, the reader first", cephtest.On(denc.Squid), denc.Squid, []string{"reader", "writer"}, 1),
			Entry("on Tentacle, the reader first", cephtest.On(denc.Tentacle), denc.Tentacle, []string{"reader", "writer"}, 1),
			Entry("on Squid, the writer first", cephtest.On(denc.Squid), denc.Squid, []string{"writer", "reader"}, 0),
			Entry("on Tentacle, the writer first", cephtest.On(denc.Tentacle), denc.Tentacle, []string{"writer", "reader"}, 0),
		)

		// The second reader runs just before the first reader's link, having
		// read the record once the first claimed it.
		DescribeTable("relists a recorded version once when two readers take its record",
			func(ctx SpecContext, r denc.Release) {
				open(ctx, r)
				onlyVersionRefused(ctx)
				second := -1
				before(relinks, 1, func() {
					n, err := s.RelistUnlistedForTest(ctx, rec)
					Expect(err).NotTo(HaveOccurred())
					second = n
				})
				first, err := s.RelistUnlistedForTest(ctx, rec)
				Expect(err).NotTo(HaveOccurred())
				Expect([]int{first, second}).To(Equal([]int{1, 0}), "the second reader finds the record claimed and leaves it")
				listedOnceCurrent(ctx)
			},
			Entry("on Squid", cephtest.On(denc.Squid), denc.Squid),
			Entry("on Tentacle", cephtest.On(denc.Tentacle), denc.Tentacle),
		)

		// The writer's relist goes below v3, the newest listed, and is parked
		// at its reset's prepare while v3 is deleted, which clears the key's
		// OLH, and a reader lists v2 again, current. The reset compares the OLH
		// entry the writer read, so it is refused rather than taking the
		// current flag the reader's link set, and the writer then finds v2
		// listed.
		DescribeTable("leaves the version current when a reader's link lands at the writer's reset",
			func(ctx SpecContext, r denc.Release) {
				open(ctx, r)
				put(ctx, "v2")
				put(ctx, "v3")
				tag := slices.Clone(olhHead().Xattrs[meta.AttrOLHIDTag])
				expect := head(ctx, "v2")
				at(calls("bucket_unlink_instance"), 1, func() { attrWrite(ctx, "v2") })
				driver.SetRelistBackstopForTest(s, time.Nanosecond)
				_, err := del(ctx, "v2", op.DeleteParams{Expect: expect})
				concurrent(err)
				driver.SetRelistBackstopForTest(s, 0)
				settle(s)
				Expect(listed()).To(Equal([]string{"v3"}))
				Expect(records()).To(Equal([]string{recordOf("v2")}))
				clock.Add(int64(driver.UnlistedSettle))

				reader := -1
				before(resetPrepare("v2"), 1, func() {
					_, derr := del(ctx, "v3", op.DeleteParams{})
					Expect(derr).NotTo(HaveOccurred())
					settle(s)
					n, rerr := s.RelistUnlistedForTest(ctx, rec)
					Expect(rerr).NotTo(HaveOccurred())
					reader = n
				})
				Expect(s.RunRelistForTest(ctx, rec, version("v2"), tag)).To(Succeed())
				Expect(reader).To(Equal(1), "the reader listed v2 at the writer's reset")
				listedOnceCurrent(ctx)
				en, ok := instanceEntry("v2")
				Expect(ok).To(BeTrue())
				Expect(en.Flags&rgwcls.FlagCurrent).NotTo(BeZero(), "v2's instance entry stays flagged current")
			},
			Entry("on Squid", cephtest.On(denc.Squid), denc.Squid),
			Entry("on Tentacle", cephtest.On(denc.Tentacle), denc.Tentacle),
		)

		// A reader's client leaves once its claim has landed; the relist, the
		// read after it and the claim's release or the record's removal run on.
		DescribeTable("clears its claim when its client leaves during the relist",
			func(ctx SpecContext, r denc.Release, lists bool) {
				open(ctx, r)
				onlyVersionRefused(ctx)
				if !lists {
					driver.SetRelistBackstopForTest(s, time.Nanosecond)
					DeferCleanup(func() { driver.SetRelistBackstopForTest(s, 0) })
				}
				cctx, cancel := context.WithCancel(ctx)
				defer cancel()
				at(claimWrite, 1, cancel)
				n, err := s.RelistUnlistedForTest(cctx, rec)
				Expect(err).NotTo(HaveOccurred())
				Expect(cctx.Err()).To(HaveOccurred(), "the client left once the claim landed")
				if lists {
					Expect(n).To(Equal(1))
					listedOnceCurrent(ctx)
					return
				}
				Expect(n).To(BeZero())
				Expect(records()).To(Equal([]string{recordOf("v2")}), "the record stays for the next reader")
				Expect(string(recordObject().Omap[recordOf("v2")])).NotTo(ContainSubstring(`"claim"`), "without the claim")
			},
			Entry("on Squid, the relist listing the version", cephtest.On(denc.Squid), denc.Squid, true),
			Entry("on Tentacle, the relist listing the version", cephtest.On(denc.Tentacle), denc.Tentacle, true),
			Entry("on Squid, the relist ending at its backstop", cephtest.On(denc.Squid), denc.Squid, false),
			Entry("on Tentacle, the relist ending at its backstop", cephtest.On(denc.Tentacle), denc.Tentacle, false),
		)

		// One write that records several versions has its prune examine two
		// records for each: here the second write's two records lead the
		// prune past them to the first two records, whose versions are gone.
		DescribeTable("prunes two records for each record a write adds",
			func(ctx SpecContext, r denc.Release) {
				open(ctx, r)
				keys := func(names ...string) []meta.ObjKey {
					out := make([]meta.ObjKey, 0, len(names))
					for _, n := range names {
						out = append(out, meta.ObjKey{Name: n, Instance: "v1"})
					}
					return out
				}
				recorded := func(names ...string) []string {
					out := make([]string, 0, len(names))
					for _, k := range keys(names...) {
						out = append(out, driver.UnlistedKeyForTest(k))
					}
					return out
				}
				first := keys("g1", "g2", "g3", "g4", "g5", "g6")
				Expect(s.RecordUnlistedForTest(ctx, rec, first, nil)).To(Succeed())
				s.PruneUnlistedForTest(ctx, rec, first)
				Expect(records()).To(Equal(recorded("g1", "g2", "g3", "g4", "g5", "g6")), "a prune passes over the records its write added")
				second := keys("h1", "h2")
				Expect(s.RecordUnlistedForTest(ctx, rec, second, nil)).To(Succeed())
				s.PruneUnlistedForTest(ctx, rec, second)
				Expect(records()).To(Equal(recorded("g3", "g4", "g5", "g6", "h1", "h2")), "four examined: h1 and h2, then g1 and g2, whose versions are gone")
			},
			Entry("on Squid", cephtest.On(denc.Squid), denc.Squid),
			Entry("on Tentacle", cephtest.On(denc.Tentacle), denc.Tentacle),
		)

		// Each round's refusal is won by its delete's own relist, and a delete
		// by id then removes the version, leaving its record behind; each
		// record write prunes the records it examines whose versions are gone.
		DescribeTable("bounds the record object by the versions still unlisted",
			func(ctx SpecContext, r denc.Release) {
				open(ctx, r)
				put(ctx, "v0")
				for i := 1; i <= 10; i++ {
					inst := fmt.Sprintf("p%02d", i)
					put(ctx, inst)
					expect := head(ctx, inst)
					at(calls("bucket_unlink_instance"), 1, func() { attrWrite(ctx, inst) })
					_, err := del(ctx, inst, op.DeleteParams{Expect: expect})
					concurrent(err)
					settle(s)
					Expect(listed()).To(ContainElement(inst), "its own relist listed it again")
					_, err = del(ctx, inst, op.DeleteParams{})
					Expect(err).NotTo(HaveOccurred())
					settle(s)
				}
				Expect(len(records())).To(BeNumerically("<=", 2), "records of ten versions gone, pruned as later records were written")
			},
			Entry("on Squid", cephtest.On(denc.Squid), denc.Squid),
			Entry("on Tentacle", cephtest.On(denc.Tentacle), denc.Tentacle),
		)

		// The purge lists again every recorded version, however recent its
		// record, before it lists the bucket, so it removes it with the rest.
		DescribeTable("purges a version a replay kept and recorded, its record not yet settled",
			func(ctx SpecContext, r denc.Release) {
				const chunk = 4096
				openWith(ctx, r, map[string]string{"rgw_max_chunk_size": "4096", "rgw_obj_stripe_size": "4096"})
				put(ctx, "v1")
				body := strings.Repeat("t", 3*chunk)
				_, err := s.PutObject(ctx, rec, version("v2"), strings.NewReader(body), op.PutParams{Attrs: attrs, Size: int64(len(body))})
				Expect(err).NotTo(HaveOccurred())
				settle(s)
				tails := func() []string {
					var out []string
					for _, oid := range poolObjects(ctx, c, testDataPool, "") {
						if strings.Contains(oid, "__shadow") {
							out = append(out, oid)
						}
					}
					return out
				}
				Expect(tails()).To(HaveLen(2), "v2's tails")
				keptForHold(ctx)

				Expect(purgeBucket(ctx, c, s, rec)).To(Succeed())
				settle(s)
				Expect(versionHead("v1")).To(BeNil())
				Expect(versionHead("v2")).To(BeNil(), "v2's head")
				queued := map[string]bool{}
				for i := range 32 {
					for _, e := range c.GCEntries(gcPoolName, gcNS, fmt.Sprintf("gc.%d", i)) {
						for _, o := range e.Chain {
							queued[o.Key.Name] = true
						}
					}
				}
				for _, t := range tails() {
					Expect(queued).To(HaveKey(t), "tail %s, queued for the garbage collector", t)
				}
				Expect(c.Object(rookIndexPool, "", shard)).To(BeNil(), "the index")
				Expect(recordObject()).To(BeNil(), "the record object")
				Expect(c.Object(rookMetaPool, rookRoot, ".bucket.meta.plain:"+rec.Info.Bucket.ID)).To(BeNil(), "the bucket")
			},
			Entry("on Squid", cephtest.On(denc.Squid), denc.Squid),
			Entry("on Tentacle", cephtest.On(denc.Tentacle), denc.Tentacle),
		)

		// As above, each of the relist's links meets another writer's link of
		// the key first, and here each also takes 15 ms to send, under a cap of
		// 40 ms on its retries, whose clock the first lost link starts: the
		// relist ends at the cap, most of its tries unspent, and the version
		// stays stored and unlisted, as at the try bound.
		It("leaves the refused version unlisted once its relist's cap passes while its RADOS operations are slow", func(ctx SpecContext) {
			const slow, limit = 15 * time.Millisecond, 40 * time.Millisecond
			driver.SetRelistCapForTest(s, limit)
			logs := &syncBuffer{}
			DeferCleanup(driver.CaptureLog(logs))
			put(ctx, "v1")
			put(ctx, "v2")
			expect := head(ctx, "v1")
			at(calls("bucket_unlink_instance"), 1, func() { attrWrite(ctx, "v1") })
			sent := 0
			writes(relinks).Every().Before(just(func() {
				sent++
				put(ctx, fmt.Sprintf("w%03d", sent))
				time.Sleep(slow)
			})).Send()
			_, err := del(ctx, "v1", op.DeleteParams{Expect: expect})
			concurrent(err)
			settle(s)
			Expect(sent).To(BeNumerically("<", driver.OLHAttempts), "relist links sent: ended by the cap, not by the try bound")
			Expect(logs.String()).To(ContainSubstring(driver.ErrRelistCap.Error()), "the relist's end, as logged")
			Expect(versionHead("v1")).NotTo(BeNil(), "stored")
			_, ok := instanceEntry("v1")
			Expect(ok).To(BeTrue(), "its instance entry")
			Expect(listed()).NotTo(ContainElement("v1"), "listed nowhere")
		})

		// No other writer refuses the relist, so no retry starts the cap's
		// clock, and the relist's first read never returns: it answers only
		// when its context ends, as goceph's asynchronous completion modes
		// answer a call whose operation librados has not finished. The
		// backstop, 50 ms here, ends the relist, and the version stays stored
		// and unlisted.
		It("ends a relist whose first attempt's RADOS call never returns at its backstop", func(ctx SpecContext) {
			const backstop = 50 * time.Millisecond
			driver.SetRelistBackstopForTest(s, backstop)
			logs := &syncBuffer{}
			DeferCleanup(driver.CaptureLog(logs))
			put(ctx, "v1")
			put(ctx, "v2")
			expect := head(ctx, "v2")
			at(calls("bucket_unlink_instance"), 1, func() { attrWrite(ctx, "v2") })
			var stalled atomic.Int32
			var stop func()
			at(calls("bucket_trim_olh_log"), 1, func() {
				stop = c.Before(func(ctx context.Context, _ cephtap.Op) {
					if deadline, ok := ctx.Deadline(); !ok || time.Until(deadline) > time.Second {
						return
					}
					stalled.Add(1)
					select {
					case <-ctx.Done():
					case <-time.After(10 * time.Second):
						Fail("the stalled read outlived its spec")
					}
				}, cephtap.Reads)
			})
			start := time.Now()
			_, err := del(ctx, "v2", op.DeleteParams{Expect: expect})
			stop()
			concurrent(err)
			Expect(time.Since(start)).To(BeNumerically(">=", backstop), "the relist waited for its backstop")
			settle(s)
			Expect(stalled.Load()).To(BeEquivalentTo(1), "the relist's calls: its first, which stalled until the backstop")
			Expect(logs.String()).To(ContainSubstring(driver.ErrRelistBackstop.Error()), "the relist's end, as logged")
			Expect(versionHead("v2")).NotTo(BeNil(), "stored")
			_, ok := instanceEntry("v2")
			Expect(ok).To(BeTrue(), "its instance entry")
			Expect(listed()).To(Equal([]string{"v1"}), "listed nowhere, v1 current")
		})

		// The relist's first link meets a reshard of the bucket's index that
		// lasts 70 reshard waits, longer than half the backstop: the link's
		// reshard guard waits up to 90, up to ten calls each followed by up to
		// ten reads of the shard's status reshardWait apart. The reshard wait
		// and the backstop, 102.4 waits, are both scaled by the same factor from
		// their defaults, and the backstop lets the link wait the reshard out:
		// the version is listed, no pending attr stays. A backstop of half that,
		// 51.2 waits, would end the relist before the reshard ends; load only
		// lengthens the link's wait.
		It("lists the refused version when its link waits out a reshard that lasts longer than half its backstop", func(ctx SpecContext) {
			const wait = 20 * time.Millisecond
			lasts := 70 * wait
			s.SetReshardWaitForTest(wait)
			driver.SetRelistBackstopForTest(s, driver.RelistBackstop/(driver.ReshardWait/wait))
			logs := &syncBuffer{}
			DeferCleanup(driver.CaptureLog(logs))
			put(ctx, "v1")
			put(ctx, "v2")
			expect := head(ctx, "v2")
			at(calls("bucket_unlink_instance"), 1, func() { attrWrite(ctx, "v2") })
			index, err := c.Pool(ctx, rookIndexPool, "")
			Expect(err).NotTo(HaveOccurred())
			reshard := func(status uint8) error {
				w := radosclient.NewWriteOp()
				rgwcls.SetBucketResharding(w, rgwcls.InstanceEntry{ReshardStatus: status}, cephlink.Release())
				_, werr := index.Write(context.Background(), shard, w, radosclient.OpFlagNone)
				return werr
			}
			var started time.Time
			ended := make(chan error, 1)
			before(relinks, 1, func() {
				Expect(reshard(rgwcls.ReshardInProgress)).To(Succeed())
				started = time.Now()
				time.AfterFunc(lasts, func() { ended <- reshard(rgwcls.ReshardNone) })
			})
			atEnd(func() { Expect(reshard(rgwcls.ReshardNone)).To(Succeed()) })
			_, err = del(ctx, "v2", op.DeleteParams{Expect: expect})
			concurrent(err)
			Expect(started).NotTo(BeZero(), "the reshard began at the relist's link")
			Expect(<-ended).To(Succeed(), "the reshard's end")
			Expect(time.Since(started)).To(BeNumerically(">=", lasts), "the link waited the reshard out")
			settle(s)
			Expect(logs.String()).NotTo(ContainSubstring("it stays unlisted"), "the relist's end, as logged")
			Expect(listed()).To(Equal([]string{"v2", "v1"}), "the versions listed")
			Expect(pending()).To(BeEmpty(), "the pending attrs on the OLH head")
			settledOn(ctx, "v2")
		})

		// A relist resets the version's instance record with a prepare and a
		// cancel. A first link lost to another writer starts the cap's clock,
		// and the cap then passes at the retry's prepare: the cancel is sent all
		// the same. Left without it, the prepare's pending tag stays on the
		// record, which nothing expires, and a delete of the version then
		// leaves the record behind, marked as not existing. A cap is a second in
		// these specs, which the round trips between the lost link and the
		// request the cap is to pass at stay well below.
		DescribeTable("cancels a retry's reset though the cap passes at its prepare, leaving no pending tag on the version's record",
			func(ctx SpecContext, cut func(limit time.Duration)) {
				const limit = time.Second
				driver.SetRelistCapForTest(s, limit)
				put(ctx, "v1")
				put(ctx, "v2")
				expect := head(ctx, "v1")
				at(calls("bucket_unlink_instance"), 1, func() { attrWrite(ctx, "v1") })
				before(relinks, 1, func() { put(ctx, "w01") })
				cut(limit)
				_, err := del(ctx, "v1", op.DeleteParams{Expect: expect})
				concurrent(err)
				settle(s)
				ie, ok := instanceEntry("v1")
				Expect(ok).To(BeTrue(), "its instance entry")
				Expect(ie.PendingMap).To(BeEmpty(), "the pending tags on its instance record")
				Expect(versionHead("v1")).NotTo(BeNil(), "stored")
				Expect(listed()).NotTo(ContainElement("v1"), "the relist ended at its cap")
				Expect(del(ctx, "v1", op.DeleteParams{})).To(Equal(&op.DeleteObjectResult{VersionID: "v1"}))
				settle(s)
				_, ok = instanceEntry("v1")
				Expect(ok).To(BeFalse(), "the record a delete of the version by its id leaves")
			},
			// The prepares of an ADD of v1 are the attr write's, the first try's
			// reset's, then the retry's.
			Entry("the cap passes between the prepare and the cancel", func(limit time.Duration) {
				at(prepares("v1", rgwcls.OpAdd), 3, func() { time.Sleep(limit) })
			}),
			Entry("the cap abandons the prepare in flight, and it lands", func(limit time.Duration) {
				writes(prepares("v1", rgwcls.OpAdd)).Skip(2).After(just(func() { time.Sleep(limit) })).LoseReply()
			}),
		)

		// A link follows an init on the key's OLH head, which leaves a pending
		// attr there until the link's replay or a cancel removes it. The cap
		// passes between a retry's init and its link, and the link is sent all
		// the same, under its compare: the version is listed, and no pending
		// attr stays.
		DescribeTable("sends a retry's link though the cap passes after its init, leaving no pending attr on the head",
			func(ctx SpecContext, arm func(ctx context.Context, past time.Duration) (target string, want []string, current string)) {
				const limit = time.Second
				driver.SetRelistCapForTest(s, limit)
				put(ctx, "v0")
				put(ctx, "v1")
				put(ctx, "v2")
				target, want, current := arm(ctx, limit)
				expect := head(ctx, target)
				at(calls("bucket_unlink_instance"), 1, func() { attrWrite(ctx, target) })
				_, err := del(ctx, target, op.DeleteParams{Expect: expect})
				concurrent(err)
				settle(s)
				Expect(pending()).To(BeEmpty(), "the pending attrs on the OLH head")
				Expect(listed()).To(Equal(want), "the retry's link landed")
				settledOn(ctx, current)
			},
			// A writer's link refuses the first try's link, and the retry lists
			// the version below that writer's, at its own epoch.
			Entry("a link at the version's own epoch", func(ctx context.Context, past time.Duration) (string, []string, string) {
				before(relinks, 1, func() { put(ctx, "w01") })
				before(relinks, 1, func() { time.Sleep(past) })
				return "v1", []string{"w01", "v2", "v1", "v0"}, "w01"
			}),
			// The inits are the refused delete's unlink's, then the first try's,
			// which a delete of another version refuses by moving the head. The
			// retry then links the version current again, at epoch 0.
			Entry("a link at epoch 0", func(ctx context.Context, past time.Duration) (string, []string, string) {
				before(inits, 2, func() {
					Expect(del(ctx, "v0", op.DeleteParams{})).To(Equal(&op.DeleteObjectResult{VersionID: "v0"}))
				})
				before(relinks, 1, func() { time.Sleep(past) })
				return "v2", []string{"v2", "v1"}, "v2"
			}),
		)

		// As above, and another writer's link lands in the same gap, so the
		// retry's link is refused by its compare: the cancel of its pending
		// modification is sent past the cap too.
		It("cancels a retry's pending modification when the cap passes after its init and its link is then refused", func(ctx SpecContext) {
			const limit = time.Second
			driver.SetRelistCapForTest(s, limit)
			put(ctx, "v1")
			put(ctx, "v2")
			expect := head(ctx, "v1")
			at(calls("bucket_unlink_instance"), 1, func() { attrWrite(ctx, "v1") })
			before(relinks, 1, func() { put(ctx, "w01") })
			before(relinks, 1, func() {
				put(ctx, "w02")
				time.Sleep(limit)
			})
			_, err := del(ctx, "v1", op.DeleteParams{Expect: expect})
			concurrent(err)
			settle(s)
			Expect(pending()).To(BeEmpty(), "the pending attrs on the OLH head")
			Expect(versionHead("v1")).NotTo(BeNil(), "stored")
			Expect(listed()).NotTo(ContainElement("v1"), "the relist ended at its cap")
			settledOn(ctx, "w02")
		})

		// The cap passes while a retry's init is in flight: the init lands, and
		// its call answers its context's end only if that context has ended,
		// as goceph's asynchronous completion modes answer. The init and its
		// link are one pair, sent on the context the cap does not end, so the
		// link follows, and no pending attr stays. The inits are the refused
		// delete's unlink's, the first try's, the writer's, then the retry's.
		It("sends a retry's init and its link though the cap passes while the init is in flight, leaving no pending attr", func(ctx SpecContext) {
			const limit = time.Second
			driver.SetRelistCapForTest(s, limit)
			put(ctx, "v1")
			put(ctx, "v2")
			expect := head(ctx, "v1")
			at(calls("bucket_unlink_instance"), 1, func() { attrWrite(ctx, "v1") })
			before(relinks, 1, func() { put(ctx, "w01") })
			writes(inits).Skip(3).After(func(ctx context.Context, o cephtap.Op) {
				Expect(o.Err).NotTo(HaveOccurred(), "the retry's init landed")
				time.Sleep(limit)
				Expect(ctx.Err()).NotTo(HaveOccurred(), "the context the init was sent on, once the cap has passed")
			}).Send()
			_, err := del(ctx, "v1", op.DeleteParams{Expect: expect})
			concurrent(err)
			settle(s)
			Expect(pending()).To(BeEmpty(), "the pending attrs on the OLH head")
			Expect(listed()).To(Equal([]string{"w01", "v2", "v1"}), "the retry's link landed")
			settledOn(ctx, "w01")
		})

		// What a relist can still leave: the backstop passes while an init is
		// in flight, which lands. Its pair's link is held to the backstop too,
		// so nothing removes the pending attr until rgw_olh_pending_timeout_sec
		// expires it, as a writer's that stops between its init and its link.
		// The inits are the refused delete's unlink's, then the relist's.
		It("leaves the pending attr of an init the backstop cuts in flight, until it expires", func(ctx SpecContext) {
			const backstop = time.Second
			driver.SetRelistBackstopForTest(s, backstop)
			put(ctx, "v1")
			put(ctx, "v2")
			expect := head(ctx, "v2")
			at(calls("bucket_unlink_instance"), 1, func() { attrWrite(ctx, "v2") })
			writes(inits).Skip(1).After(func(ctx context.Context, o cephtap.Op) {
				Expect(o.Err).NotTo(HaveOccurred(), "the relist's init landed")
				select {
				case <-ctx.Done():
				case <-time.After(10 * time.Second):
					Fail("the stalled init outlived its spec")
				}
			}).LoseReply()
			_, err := del(ctx, "v2", op.DeleteParams{Expect: expect})
			concurrent(err)
			settle(s)
			Expect(pending()).To(HaveLen(1), "the cut init's pending attr")
			Expect(listed()).To(Equal([]string{"v1"}), "the relist ended there")
			clock.Add(int64(2 * time.Hour))
			st, err := s.StatObject(ctx, rec, version(""))
			Expect(err).NotTo(HaveOccurred())
			Expect(st.Key.Instance).To(Equal("v1"), "the key's current version, read by following its OLH")
			Expect(pending()).To(BeEmpty(), "expired, and removed by the read's follow")
		})

		// A writer inits and stalls before its link, and the relist's rounds
		// wait on its pending modification until their wait has passed, after
		// which that pending attr no longer refuses the relist's link. The
		// writer's link then lands between a round's read of the listing and
		// its read of the OLH entry, so the entry the relist's link compares
		// already holds it: the listing read after that entry shows the
		// writer's version, the round is lost, and the next lists v2 below it.
		// A relist that linked there would put v2 current over a write its
		// client is then told succeeded.
		It("lists the refused version below a writer's version whose link lands between a round's read of the listing and its read of the OLH entry", func(ctx SpecContext) {
			put(ctx, "v1")
			put(ctx, "v2")
			expect := head(ctx, "v2")
			at(calls("bucket_unlink_instance"), 1, func() { attrWrite(ctx, "v2") })
			w := theirPut(ctx)
			linked := false
			at(calls("bucket_trim_olh_log"), 1, func() {
				w.beforeLink(ctx)
				Expect(pending()).To(HaveLen(1), "the writer's modification is pending")
				afterListing(func() {
					w.beforeReplay(ctx)
					linked = true
				})
			})
			_, err := del(ctx, "v2", op.DeleteParams{Expect: expect})
			concurrent(err)
			Expect(linked).To(BeTrue(), "the writer linked between the relist's two reads")
			theirs := w.finish(ctx)
			settle(s)
			Expect(listed()).To(Equal([]string{theirs, "v2", "v1"}), "the writer's version current, v2 listed below it")
			Expect(listEntry("v2").Flags).To(Equal(rgwcls.FlagVer), "v2 non-current")
			settledOn(ctx, theirs)
		})

		// A link of the version logged after the delete's removal makes the
		// replay drop that removal: the delete removed nothing, and while a
		// lock holds the kept version it must not answer success.
		DescribeTable("a delete whose removal a later link of the version kept answers from the version's lock",
			func(ctx SpecContext, hold bool) {
				put(ctx, "v1")
				put(ctx, "v2")
				expect := head(ctx, "v2")
				at(calls("bucket_unlink_instance"), 1, func() {
					if hold {
						holdWrite(ctx, "v2")
					} else {
						attrWrite(ctx, "v2")
					}
					Expect(s.SetOLHForTest(ctx, rec, version("v2"), driver.OLHLink{KeepVersion: true, SkipUpdate: true})).To(Succeed(), "a link of v2, as a completion's retry sends")
				})
				res, err := del(ctx, "v2", op.DeleteParams{Expect: expect})
				settle(s)
				Expect(versionHead("v2")).NotTo(BeNil(), "the version is kept")
				Expect(listed()).To(ContainElement("v2"))
				if hold {
					concurrent(err)
					Expect(versionHead("v2").Xattrs).To(HaveKey(meta.AttrObjectLegalHold))
					return
				}
				Expect(err).NotTo(HaveOccurred())
				Expect(res).To(Equal(&op.DeleteObjectResult{VersionID: "v2"}))
			},
			Entry("under a legal hold: ConcurrentModification, which the lock check after it answers", true),
			Entry("with no lock: success, as for the version a later write lists again", false),
		)

		// Another replay that read the delete's removal keeps the version for
		// its hold and leaves the removal to the delete, and a link lists the
		// version again before the delete's own replay finds its entries gone
		// (checkRemoval).
		It("answers ConcurrentModification, not success, when another replay kept the version for its legal hold and a link listed it", func(ctx SpecContext) {
			put(ctx, "v1")
			put(ctx, "v2")
			expect := head(ctx, "v2")
			at(calls("bucket_unlink_instance"), 1, func() {
				holdWrite(ctx, "v2")
				Expect(s.UpdateOLHForTest(ctx, rec, head(ctx, ""))).To(Succeed(), "another reader's replay")
				Expect(versionHead("v2")).NotTo(BeNil(), "kept for its hold")
				Expect(s.SetOLHForTest(ctx, rec, version("v2"), driver.OLHLink{KeepVersion: true})).To(Succeed())
			})
			_, err := del(ctx, "v2", op.DeleteParams{Expect: expect})
			concurrent(err)
			settle(s)
			Expect(versionHead("v2")).NotTo(BeNil())
			Expect(versionHead("v2").Xattrs).To(HaveKey(meta.AttrObjectLegalHold))
			settledOn(ctx, "v2")
		})

		// A PutObject's replay reads the log while it holds the guarded
		// delete's removal of v2. The delete's own replay refuses that removal
		// and trims it, and its relist lists v2 again before the PutObject's
		// replay gets to the removal, which then finds v2 listed and keeps it.
		// With the PutObject's v3 listed above v2 the relist links v2 below
		// it, at v2's own epoch; with v2 the PutObject's own version, nothing
		// is listed above it and the relist links it current at a new epoch.
		DescribeTable("keeps the refused version another request's replay read the removal of, once its relist lists it",
			func(ctx SpecContext, r denc.Release, newer bool) {
				open(ctx, r)
				put(ctx, "v1")
				written := "v2"
				if newer {
					put(ctx, "v2")
					written = "v3"
				}
				linked, resume, atRemoval, removeNow := make(chan struct{}), make(chan struct{}), make(chan struct{}), make(chan struct{})
				resumePut, removeAfter := sync.OnceFunc(func() { close(resume) }), sync.OnceFunc(func() { close(removeNow) })
				atEnd(removeAfter)
				atEnd(resumePut)
				putDone := make(chan error, 1)
				at(calls("bucket_link_olh"), 1, func() {
					close(linked)
					<-resume
				})
				go func() {
					defer GinkgoRecover()
					_, err := s.PutObject(ctx, rec, version(written), strings.NewReader("data-"+written), op.PutParams{Attrs: attrs, Size: int64(len("data-" + written)), Tag: "tag-" + written})
					putDone <- err
				}()
				Eventually(linked).WithTimeout(10*time.Second).Should(BeClosed(), "the PutObject's link, its replay still to run")
				expect := head(ctx, "v2")
				at(calls("bucket_unlink_instance"), 1, func() {
					attrWrite(ctx, "v2")
					oid := instanceHeadOID(version("v2"))
					c.BeforeRead(testDataPool, "", oid, func() {
						c.BeforeRead(testDataPool, "", oid, nil)
						close(atRemoval)
						<-removeNow
					})
					resumePut()
					Eventually(atRemoval).WithTimeout(10*time.Second).Should(BeClosed(), "the PutObject's replay, about to remove v2")
				})
				_, err := del(ctx, "v2", op.DeleteParams{Expect: expect})
				concurrent(err)
				Expect(err).To(MatchError(driver.ErrRemovalRefused), "the delete's own replay refused the removal")
				Expect(listed()).To(ContainElement("v2"), "the relist listed v2 again")
				if newer {
					Expect(listEntry("v2").Flags).To(Equal(rgwcls.FlagVer), "below v3, at its own epoch")
				} else {
					Expect(listEntry("v2").Flags&rgwcls.FlagCurrent).To(Equal(rgwcls.FlagCurrent), "current again at a new epoch")
				}

				removeAfter()
				Eventually(putDone).WithTimeout(10*time.Second).Should(Receive(BeNil()), "the PutObject")
				settle(s)
				Expect(versionHead("v2")).NotTo(BeNil(), "the removal the PutObject's replay read found v2 listed again")
				_, ok := instanceEntry("v2")
				Expect(ok).To(BeTrue())
				Expect(listing(ctx, true)).To(ContainElement("k@v2"), "ListObjectVersions lists it")
				if newer {
					settledOn(ctx, "v3")
					return
				}
				settledOn(ctx, "v2")
			},
			Entry("v3 listed above it, on squid", cephtest.On(denc.Squid), denc.Squid, true),
			Entry("v3 listed above it, on tentacle", cephtest.On(denc.Tentacle), denc.Tentacle, true),
			Entry("nothing listed above it, on squid", cephtest.On(denc.Squid), denc.Squid, false),
			Entry("nothing listed above it, on tentacle", cephtest.On(denc.Tentacle), denc.Tentacle, false),
		)

		// removalPrepareOf takes a replay's prepare of x's removal.
		removalPrepareOf := func(x string) func(w *radosclient.WriteOp) bool {
			return func(w *radosclient.WriteOp) bool {
				k, ok := removalPrepareKey(w)
				return ok && k == x
			}
		}

		// Another request's replay reads a guarded delete's removal of x; its
		// first prepare of that removal is refused, another writer's prepare
		// having changed x's instance entry, and the delete's own replay then
		// refuses the removal and trims it. The other replay's removal has left
		// the log, so it stops there: a second prepare would land after the
		// relist's give-way found the log without it and before its link, and
		// its removal would leave the relist's list entry naming nothing. The
		// shapes are the harness's H4:220, a reader of the key, and H10:1547,
		// a suspended bucket's null delete marker over a refused delete of v1.
		DescribeTable("stops a replay's removal that a refused prepare would send round again once the removal has left the log",
			func(ctx SpecContext, r denc.Release, nullMarker bool) {
				open(ctx, r)
				x := "v2"
				var other func(ctx context.Context) error
				if nullMarker {
					suspend()
					nullPut(ctx, "tag-null", "null")
					rec.Info.Flags &^= meta.BucketVersionsSuspended
					put(ctx, "v1")
					suspend()
					x = "v1"
					other = func(ctx context.Context) error {
						_, err := del(ctx, "", op.DeleteParams{})
						return err
					}
				} else {
					put(ctx, "v1")
					put(ctx, "v2")
					other = func(ctx context.Context) error { return s.UpdateOLHForTest(ctx, rec, head(ctx, "")) }
				}
				expect := head(ctx, x)
				removalPrepare := removalPrepareOf(x)
				changer := s.NewIndexOpForTest(rec, version(x), "changer")
				parked1, go1, parked2, go2 := make(chan struct{}), make(chan struct{}), make(chan struct{}), make(chan struct{})
				done, finished := make(chan error, 1), make(chan struct{})
				letGo1, letGo2 := sync.OnceFunc(func() { close(go1) }), sync.OnceFunc(func() { close(go2) })
				atEnd(letGo2)
				atEnd(letGo1)
				before(removalPrepare, 1, func() {
					close(parked1)
					<-go1
					Expect(changer.Prepare(ctx, rgwcls.OpAdd)).To(Succeed(), "another writer's prepare, which changes x's instance entry")
				})
				second := writes(removalPrepare).MayTakeNone().After(just(func() {
					close(parked2)
					<-go2
				})).Send()
				at(calls("bucket_unlink_instance"), 1, func() {
					attrWrite(ctx, x)
					at(calls("bucket_trim_olh_log"), 1, func() {
						letGo1()
						select {
						case <-parked2:
						case <-finished:
						case <-time.After(10 * time.Second):
						}
					})
					go func() {
						defer GinkgoRecover()
						done <- other(ctx)
						close(finished)
					}()
					Eventually(parked1).WithTimeout(10*time.Second).Should(BeClosed(), "the other replay, about to send its first prepare of x's removal")
				})
				_, err := del(ctx, x, op.DeleteParams{Expect: expect})
				concurrent(err)
				letGo2()
				Eventually(done).WithTimeout(10 * time.Second).Should(Receive())
				Expect(second.Hits()).To(BeZero(), "the other replay prepares no removal of x once the log holds none")
				changer.Cancel()
				settle(s)
				Expect(versionHead(x)).NotTo(BeNil(), "x, which no delete was acknowledged for")
				_, ok := instanceEntry(x)
				Expect(ok).To(BeTrue())
				Expect(listing(ctx, true)).To(ContainElement("k@"+x), "ListObjectVersions lists it")
				if nullMarker {
					nullPut(ctx, "tag-later", "later")
					Expect(olhInfo().Target.Key.Instance).To(BeEmpty(), "a later write of the key links")
					return
				}
				_, err = s.PutObject(ctx, rec, version("v9"), strings.NewReader("data-v9"), op.PutParams{Attrs: attrs, Size: 7, Tag: "tag-v9"})
				Expect(err).NotTo(HaveOccurred(), "a later write of the key links")
				settledOn(ctx, "v9")
			},
			Entry("a reader's replay, on squid", cephtest.On(denc.Squid), denc.Squid, false),
			Entry("a reader's replay, on tentacle", cephtest.On(denc.Tentacle), denc.Tentacle, false),
			Entry("a null delete marker's replay, on squid", cephtest.On(denc.Squid), denc.Squid, true),
			Entry("a null delete marker's replay, on tentacle", cephtest.On(denc.Tentacle), denc.Tentacle, true),
		)

		// The harness's H1 writers=2 seed 626: another request's replay of a
		// guarded delete's removal of v2 has its first prepare refused, another
		// writer's prepare having changed v2's instance entry, and backs off.
		// During the backoff the delete's own replay refuses the removal and
		// trims it. The log is read again after the backoff, just before the
		// next round's head read, so the other replay stops there: a log read
		// before the backoff still held the removal, and its second prepare
		// would land before the relist's link and remove v2 from under it.
		DescribeTable("stops a replay's removal whose removal left the log during its backoff",
			func(ctx SpecContext, r denc.Release) {
				open(ctx, r)
				put(ctx, "v1")
				put(ctx, "v2")
				expect := head(ctx, "v2")
				removalPrepare := removalPrepareOf("v2")
				changer := s.NewIndexOpForTest(rec, version("v2"), "changer")
				inBackoff, trimmed, parked2, go2 := make(chan struct{}), make(chan struct{}), make(chan struct{}), make(chan struct{})
				done, finished := make(chan error, 1), make(chan struct{})
				letGo2, letTrimmed := sync.OnceFunc(func() { close(go2) }), sync.OnceFunc(func() { close(trimmed) })
				atEnd(letGo2)
				atEnd(letTrimmed)
				var sleeps atomic.Int32
				driver.SetCondSleepForTest(s, func(context.Context, time.Duration) error {
					if sleeps.Add(1) == 1 {
						close(inBackoff)
						<-trimmed
					}
					return nil
				})
				before(removalPrepare, 1, func() {
					Expect(changer.Prepare(ctx, rgwcls.OpAdd)).To(Succeed(), "another writer's prepare, which changes v2's instance entry")
				})
				second := writes(removalPrepare).MayTakeNone().After(just(func() {
					close(parked2)
					<-go2
				})).Send()
				at(calls("bucket_unlink_instance"), 1, func() {
					attrWrite(ctx, "v2")
					at(calls("bucket_trim_olh_log"), 1, func() {
						letTrimmed()
						select {
						case <-parked2:
						case <-finished:
						case <-time.After(10 * time.Second):
						}
					})
					go func() {
						defer GinkgoRecover()
						done <- s.UpdateOLHForTest(ctx, rec, head(ctx, ""))
						close(finished)
					}()
					Eventually(inBackoff).WithTimeout(10*time.Second).Should(BeClosed(), "the other replay, its first prepare refused, in its backoff")
				})
				_, err := del(ctx, "v2", op.DeleteParams{Expect: expect})
				concurrent(err)
				letGo2()
				Eventually(done).WithTimeout(10 * time.Second).Should(Receive())
				Expect(second.Hits()).To(BeZero(), "the other replay prepares no removal of v2 once the log holds none")
				changer.Cancel()
				settle(s)
				Expect(versionHead("v2")).NotTo(BeNil(), "v2, which no delete was acknowledged for")
				_, ok := instanceEntry("v2")
				Expect(ok).To(BeTrue())
				Expect(listing(ctx, true)).To(ContainElement("k@v2"), "ListObjectVersions lists it")
				_, err = s.PutObject(ctx, rec, version("v9"), strings.NewReader("data-v9"), op.PutParams{Attrs: attrs, Size: 7, Tag: "tag-v9"})
				Expect(err).NotTo(HaveOccurred(), "a later write of the key links")
				settledOn(ctx, "v9")
			},
			Entry("on squid", cephtest.On(denc.Squid), denc.Squid),
			Entry("on tentacle", cephtest.On(denc.Tentacle), denc.Tentacle),
		)

		// The harness's H1 writers=2 seed 668 and H10 seeds 392 and 1441:
		// another request's replay reads two removals, first's and then a
		// guarded delete's of x. Its prepare of first's removal is refused,
		// another writer's prepare having changed first's index entry, and it
		// backs off. Meanwhile the delete's own replay removes first, refuses
		// its own removal of x and trims the log. After the backoff the other
		// replay finds first's removal gone from the log, and its pass ends
		// there: it reads the log again, finds it empty, and never prepares
		// x's removal from the read the trim overtook, which would land
		// before the relist's link and remove x from under it.
		DescribeTable("ends a replay's pass once one of its removals has left the log, sending nothing more from that read",
			func(ctx SpecContext, r denc.Release, null bool) {
				open(ctx, r)
				first, x := "v2", "v3"
				if null {
					suspend()
					nullPut(ctx, "tag-null", "null")
					rec.Info.Flags &^= meta.BucketVersionsSuspended
					put(ctx, "v1")
					suspend()
					first, x = "", "v1"
				} else {
					put(ctx, "v1")
					put(ctx, "v2")
					put(ctx, "v3")
				}
				Expect(del(ctx, first, op.DeleteParams{SkipOLHUpdate: true, LockDecided: true})).Error().To(Succeed(), "first's removal logged, its replay left")
				expect := head(ctx, x)
				changer := s.NewIndexOpForTest(rec, version(first), "changer")
				inBackoff, trimmed, parked2, go2 := make(chan struct{}), make(chan struct{}), make(chan struct{}), make(chan struct{})
				done, finished := make(chan error, 1), make(chan struct{})
				letGo2, letTrimmed := sync.OnceFunc(func() { close(go2) }), sync.OnceFunc(func() { close(trimmed) })
				atEnd(letGo2)
				atEnd(letTrimmed)
				var sleeps atomic.Int32
				driver.SetCondSleepForTest(s, func(context.Context, time.Duration) error {
					if sleeps.Add(1) == 1 {
						close(inBackoff)
						<-trimmed
					}
					return nil
				})
				before(removalPrepareOf(first), 1, func() {
					Expect(changer.Prepare(ctx, rgwcls.OpAdd)).To(Succeed(), "another writer's prepare, which changes first's index entry")
				})
				second := writes(removalPrepareOf(x)).MayTakeNone().After(just(func() {
					close(parked2)
					<-go2
				})).Send()
				at(calls("bucket_unlink_instance"), 1, func() {
					attrWrite(ctx, x)
					at(calls("bucket_trim_olh_log"), 1, func() {
						letTrimmed()
						select {
						case <-parked2:
						case <-finished:
						case <-time.After(10 * time.Second):
						}
					})
					go func() {
						defer GinkgoRecover()
						done <- s.UpdateOLHForTest(ctx, rec, head(ctx, ""))
						close(finished)
					}()
					Eventually(inBackoff).WithTimeout(10*time.Second).Should(BeClosed(), "the other replay, its prepare of first's removal refused, in its backoff")
				})
				_, err := del(ctx, x, op.DeleteParams{Expect: expect})
				concurrent(err)
				letGo2()
				Eventually(done).WithTimeout(10 * time.Second).Should(Receive())
				Expect(second.Hits()).To(BeZero(), "the other replay prepares no removal of x once the log holds none")
				changer.Cancel()
				settle(s)
				Expect(versionHead(x)).NotTo(BeNil(), "x, which no delete was acknowledged for")
				_, ok := instanceEntry(x)
				Expect(ok).To(BeTrue())
				Expect(listing(ctx, true)).To(ContainElement("k@"+x), "ListObjectVersions lists it")
				if null {
					nullPut(ctx, "tag-later", "later")
					Expect(olhInfo().Target.Key.Instance).To(BeEmpty(), "a later write of the key links")
					return
				}
				Expect(versionHead(first)).To(BeNil(), "first, removed by the delete's replay")
				_, err = s.PutObject(ctx, rec, version("v9"), strings.NewReader("data-v9"), op.PutParams{Attrs: attrs, Size: 7, Tag: "tag-v9"})
				Expect(err).NotTo(HaveOccurred(), "a later write of the key links")
				settledOn(ctx, "v9")
			},
			Entry("a named version first (H1 writers=2:668), on squid", cephtest.On(denc.Squid), denc.Squid, false),
			Entry("a named version first (H1 writers=2:668), on tentacle", cephtest.On(denc.Tentacle), denc.Tentacle, false),
			Entry("the null version first (H10:392, :1441), on squid", cephtest.On(denc.Squid), denc.Squid, true),
			Entry("the null version first (H10:392, :1441), on tentacle", cephtest.On(denc.Tentacle), denc.Tentacle, true),
		)

		// An attribute write's head write lands; then a delete unlinks v2 and
		// two replays of its removal run, both prepared before either removes
		// the head; then the attribute write's index completion lands. The
		// second removal finds the head gone and completes at the version its
		// ENOENT reply carries, at or above the first's, so the attribute
		// write's completion, at its head write's lower version, is a cancel:
		// nothing of v2 is left. Completed at 0, the class would apply it and
		// make v2's instance entry again with no head, counted.
		DescribeTable("leaves nothing of a version an attribute write rewrote before two replays of its removal",
			func(ctx SpecContext, r denc.Release) {
				open(ctx, r)
				put(ctx, "v1")
				put(ctx, "v2")
				v2Head := instanceHeadOID(version("v2"))
				replay := func(ctx context.Context) error { return s.UpdateOLHForTest(ctx, rec, head(ctx, "")) }
				var replayed bool
				c.AfterWrite(testDataPool, "", v2Head, func() {
					defer GinkgoRecover()
					c.AfterWrite(testDataPool, "", v2Head, nil)
					written := c.Object(testDataPool, "", v2Head).Version
					Expect(del(ctx, "v2", op.DeleteParams{SkipOLHUpdate: true, LockDecided: true})).Error().To(Succeed(), "the delete, its replay left")
					// The first replay to reach the head's removal waits there
					// until the second has removed the head and completed.
					parked, release := make(chan struct{}), make(chan struct{})
					var removes atomic.Int32
					c.BeforeWrite(testDataPool, "", v2Head, func(*cephstate.Object) {
						if removes.Add(1) == 1 {
							close(parked)
							<-release
						}
					})
					first := make(chan error, 1)
					go func() {
						defer GinkgoRecover()
						first <- replay(ctx)
					}()
					Eventually(parked).WithTimeout(10*time.Second).Should(BeClosed(), "the first replay, prepared and about to remove the head")
					Expect(replay(ctx)).To(Succeed(), "the second replay, which removes the head")
					close(release)
					Eventually(first).WithTimeout(10*time.Second).Should(Receive(Succeed()), "the first replay, which meets the head gone")
					c.BeforeWrite(testDataPool, "", v2Head, nil)
					en, ok := instanceEntry("v2")
					Expect(ok).To(BeTrue(), "the DEL completions write the entry back while the attribute write's tag is pending")
					Expect(en.Exists).To(BeFalse())
					Expect(en.Ver.Epoch).To(BeNumerically(">", written), "above the attribute write's head write, whose completion is then stale")
					replayed = true
				})
				policy := encode(acl.DefaultPolicy(meta.UserOwner(meta.UserID{ID: "carol"}), "Carol"))
				Expect(s.SetObjectAttrs(ctx, head(ctx, "v2"), map[string][]byte{meta.AttrACL: policy}, nil)).To(Succeed(), "its head write landed")
				settle(s)
				Expect(replayed).To(BeTrue())
				Expect(versionHead("v2")).To(BeNil())
				_, ok := instanceEntry("v2")
				Expect(ok).To(BeFalse(), "no instance entry of v2 left without its head")
				Expect(listed()).NotTo(ContainElement("v2"))
				settledOn(ctx, "v1")
			},
			Entry("on squid", cephtest.On(denc.Squid), denc.Squid),
			Entry("on tentacle", cephtest.On(denc.Tentacle), denc.Tentacle),
		)

		// Another writer changes the version's instance entry between each of
		// the delete's reads of it and the prepare it compares it in. The
		// removal backs off between its rounds and, at its bound, leaves the
		// log to the next replay; the delete, whose unlink has landed, answers
		// as radosgw's does.
		It("answers a delete whose removal another writer keeps refusing, leaving the removal in the log for the next replay", func(ctx SpecContext) {
			put(ctx, "v1")
			put(ctx, "v2")
			var changers []*driver.IndexOp
			var sleeps atomic.Int32
			driver.SetCondSleepForTest(s, func(context.Context, time.Duration) error {
				sleeps.Add(1)
				return nil
			})
			keepsRefusing := writes(func(w *radosclient.WriteOp) bool {
				return callsMethod(w.Steps(), "bucket_prepare_op") && slices.ContainsFunc(w.Steps(), func(st radosclient.Step) bool {
					return comparesEntry(st)
				})
			}).Every().Before(just(func() {
				x := s.NewIndexOpForTest(rec, version("v2"), fmt.Sprintf("changer-%d", len(changers)))
				changers = append(changers, x)
				Expect(x.Prepare(ctx, rgwcls.OpAdd)).To(Succeed())
			})).Send()
			res, err := del(ctx, "v2", op.DeleteParams{})
			keepsRefusing.Disarm()
			Expect(err).NotTo(HaveOccurred())
			Expect(res).To(Equal(&op.DeleteObjectResult{VersionID: "v2"}))
			Expect(changers).To(HaveLen(driver.OLHAttempts), "one refused prepare a round, up to the bound")
			Expect(sleeps.Load()).To(BeEquivalentTo(driver.OLHAttempts-1), "a backoff after each lost round but the last")
			Expect(versionHead("v2")).NotTo(BeNil(), "nothing removed yet")
			Expect(olhLog()).To(ContainElement(ContainElement(SatisfyAll(
				HaveField("Op", rgwcls.OLHOpRemoveInstance), HaveField("Key.Instance", "v2")))), "the removal stays in the log")
			for _, x := range changers {
				x.Cancel()
			}
			settle(s)
			Expect(s.UpdateOLHForTest(ctx, rec, head(ctx, ""))).To(Succeed(), "the next replay")
			Expect(versionHead("v2")).To(BeNil(), "removed by the next replay")
			settledOn(ctx, "v1")
		})

		// A delete's replay meets two removals that other writers keep
		// refusing: v2's, another delete's left to the next replay, refused for
		// 20 rounds, and then the delete's own removal of v3, refused on every
		// round. Each backoff takes a second. The two share the delete's one
		// deadline, 32 s after v2's first lost round, so v3's removal is
		// deferred 14 rounds in, after 33 backoffs in all, and the delete
		// answers as radosgw's does. With a deadline of its own, v3's removal
		// would back off for 32 s more.
		It("shares one backoff deadline among the removals of a delete's replay, deferring once 32 s have passed", func(ctx SpecContext) {
			put(ctx, "v1")
			put(ctx, "v2")
			put(ctx, "v3")
			Expect(del(ctx, "v2", op.DeleteParams{SkipOLHUpdate: true, LockDecided: true})).Error().To(Succeed(), "v2's removal logged, its replay left")
			var sleeps atomic.Int32
			driver.SetCondSleepForTest(s, func(context.Context, time.Duration) error {
				sleeps.Add(1)
				clock.Add(int64(time.Second))
				return nil
			})
			refused := map[string]int{}
			var changers []*driver.IndexOp
			removalPrepares := func(w *radosclient.WriteOp) bool {
				_, ok := removalPrepareKey(w)
				return ok
			}
			keepsRefusing := writes(removalPrepares).Every().Before(func(_ context.Context, o cephtap.Op) {
				if x, _ := removalPrepareKey(o.Write); x == "v3" || x == "v2" && refused["v2"] < 20 {
					refused[x]++
					ch := s.NewIndexOpForTest(rec, version(x), fmt.Sprintf("changer-%d", len(changers)))
					changers = append(changers, ch)
					Expect(ch.Prepare(ctx, rgwcls.OpAdd)).To(Succeed(), "another writer's prepare, which changes %s's instance entry", x)
				}
			}).Send()
			res, err := del(ctx, "v3", op.DeleteParams{})
			keepsRefusing.Disarm()
			Expect(err).NotTo(HaveOccurred())
			Expect(res).To(Equal(&op.DeleteObjectResult{VersionID: "v3"}))
			Expect(refused).To(Equal(map[string]int{"v2": 20, "v3": 14}), "v3's last refused round, past the deadline, defers it")
			Expect(sleeps.Load()).To(BeEquivalentTo(33), "a backoff after every lost round but the deferred one")
			Expect(versionHead("v2")).To(BeNil(), "v2, removed on its 21st round")
			Expect(versionHead("v3")).NotTo(BeNil(), "v3, its removal deferred")
			Expect(olhLog()).To(ContainElement(ContainElement(SatisfyAll(
				HaveField("Op", rgwcls.OLHOpRemoveInstance), HaveField("Key.Instance", "v3")))), "v3's removal stays in the log")
			for _, x := range changers {
				x.Cancel()
			}
			settle(s)
			Expect(s.UpdateOLHForTest(ctx, rec, head(ctx, ""))).To(Succeed(), "the next replay")
			Expect(versionHead("v3")).To(BeNil(), "removed by the next replay")
			settledOn(ctx, "v1")
		})

		// A reader's replay meets, pass after pass, a removal another writer's
		// prepare refuses once, which another replay carries out and trims
		// during the reader's backoff, the next removal logged before the
		// reader reads the log again. Each of those passes ends there, the log
		// it read overtaken (errRemovalLeftLog). A reader whose replay runs out
		// of passes answers SlowDown, which a client retries, never NoSuchKey:
		// the key's current version is whole all along. With a pass to spare,
		// it answers that version.
		DescribeTable("answers a read whose replay other replays overtake on every pass SlowDown, never NoSuchKey",
			func(ctx SpecContext, r denc.Release, removals int) {
				open(ctx, r)
				put(ctx, "v1")
				var xs []string
				for i := range removals {
					x := fmt.Sprintf("x%02d", i)
					put(ctx, x)
					xs = append(xs, x)
				}
				put(ctx, "vtop")
				Expect(del(ctx, xs[0], op.DeleteParams{SkipOLHUpdate: true, LockDecided: true})).Error().To(Succeed(), "the first removal logged, its replay left")
				var other atomic.Bool
				next := 0
				driver.SetCondSleepForTest(s, func(context.Context, time.Duration) error {
					other.Store(true)
					defer other.Store(false)
					Expect(s.UpdateOLHForTest(ctx, rec, head(ctx, ""))).To(Succeed(), "another replay, which carries out %s's removal and trims it", xs[next])
					if next++; next < len(xs) {
						Expect(del(ctx, xs[next], op.DeleteParams{SkipOLHUpdate: true, LockDecided: true})).Error().To(Succeed(), "the next removal logged")
					}
					return nil
				})
				var changers []*driver.IndexOp
				removalPrepares := func(w *radosclient.WriteOp) bool {
					_, ok := removalPrepareKey(w)
					return ok
				}
				refusesOnce := writes(removalPrepares).Every().Before(func(_ context.Context, o cephtap.Op) {
					if x, _ := removalPrepareKey(o.Write); !other.Load() {
						ch := s.NewIndexOpForTest(rec, version(x), fmt.Sprintf("changer-%d", len(changers)))
						changers = append(changers, ch)
						Expect(ch.Prepare(ctx, rgwcls.OpAdd)).To(Succeed(), "another writer's prepare, which changes %s's instance entry", x)
					}
				}).Send()
				st, err := s.StatObject(ctx, rec, version(""))
				refusesOnce.Disarm()
				Expect(changers).To(HaveLen(removals), "one refused prepare a pass")
				Expect(next).To(Equal(removals), "every removal carried out by the other replays")
				for _, x := range changers {
					x.Cancel()
				}
				settle(s)
				if removals > driver.OLHReplayRetries {
					Expect(err).To(MatchError(op.ErrSlowDown))
					Expect(op.AsError(err).Status).To(Equal(http.StatusServiceUnavailable))
				} else {
					Expect(err).NotTo(HaveOccurred())
					Expect(st.Exists).To(BeTrue())
					Expect(st.Key.Instance).To(Equal("vtop"))
				}
				Expect(versionHead("vtop")).NotTo(BeNil(), "the current version's head")
				settledOn(ctx, "vtop")
				st, err = s.StatObject(ctx, rec, version(""))
				Expect(err).NotTo(HaveOccurred(), "a later read")
				Expect(st.Key.Instance).To(Equal("vtop"))
			},
			Entry("a pass to spare, on squid", cephtest.On(denc.Squid), denc.Squid, driver.OLHReplayRetries),
			Entry("a pass to spare, on tentacle", cephtest.On(denc.Tentacle), denc.Tentacle, driver.OLHReplayRetries),
			Entry("out of passes, on squid", cephtest.On(denc.Squid), denc.Squid, driver.OLHReplayRetries+1),
			Entry("out of passes, on tentacle", cephtest.On(denc.Tentacle), denc.Tentacle, driver.OLHReplayRetries+1),
		)
	})

	Describe("versionId=null", func() {
		It("removes the null version of a pre-versioning object no link has converted, the init's fresh write tag guarding the removal", func(ctx SpecContext) {
			write(ctx, "")
			Expect(del(ctx, "null", op.DeleteParams{Expect: head(ctx, "")})).To(Equal(&op.DeleteObjectResult{VersionID: "null"}))
			settle(s)
			Expect(olhHead()).To(BeNil())
			Expect(listed()).To(BeEmpty())
		})

		It("keeps the data of the key's only version, the null version, whose removal was refused, and lists it again", func(ctx SpecContext) {
			write(ctx, "")
			expect := head(ctx, "")
			at(calls("bucket_unlink_instance"), 1, func() { attrWrite(ctx, "") })
			_, err := del(ctx, "null", op.DeleteParams{Expect: expect})
			concurrent(err)
			settle(s)
			Expect(olhHead()).NotTo(BeNil(), "the OLH head, which holds the null version's data")
			Expect(olhHead().Data).To(Equal([]byte("data-")))
			_, ok := instanceEntry("")
			Expect(ok).To(BeTrue())
			settledOn(ctx, "")
		})

		// The conditions passed on the null version's entry, and the key's head
		// held its data when the delete read it; a null write landing after that
		// read replaces the head, so the unlink must not take what it finds.
		It("answers a conditional delete ConcurrentModification when a null write lands between its read of the head and its unlink, keeping the write", func(ctx SpecContext) {
			put(ctx, "v1")
			suspend()
			nullPut(ctx, "tag-old", "old")
			before(inits, 1, func() { nullPut(ctx, "tag-new", "new") })
			_, err := del(ctx, "null", op.DeleteParams{IfMatch: md5hex("old")})
			concurrent(err)
			settle(s)
			Expect(olhHead().Data).To(Equal([]byte("new")), "the new null version's data")
			_, ok := instanceEntry("")
			Expect(ok).To(BeTrue(), "its instance entry")
			Expect(listed()).To(Equal([]string{"", "v1"}))
			settledOn(ctx, "")
		})

		// A null write that has landed its head and not yet its index
		// completion leaves the entry the previous null version's while the head
		// shows the write's data. A delete's conditions passed on the entry, so
		// the head must still show what they judged: a write of the same bytes
		// has the ETag the entry has, and only its mtime tells it from the
		// version the condition checked. The write's init stands on the head
		// from its head write, which is what marks it in flight (headShows).
		It("answers a conditional delete by last-modified time SlowDown while the same bytes are being written again, keeping the write", func(ctx SpecContext) {
			put(ctx, "v1")
			suspend()
			nullPut(ctx, "tag-old", "old")
			settle(s)
			judged := listEntry("").Meta.Mtime
			clock.Add(int64(time.Hour))
			var (
				res  *op.DeleteObjectResult
				derr error
				ran  bool
			)
			at(func(w *radosclient.WriteOp) bool { return initsOLHSteps(w.Steps()) && writesData(w) }, 1, func() {
				ran = true
				Expect(pending()).NotTo(BeEmpty(), "the write's init stands on the head")
				res, derr = del(ctx, "null", op.DeleteParams{IfMatchLastModified: judged})
			})
			nullPut(ctx, "tag-new", "old")
			Expect(ran).To(BeTrue(), "the delete ran after the write's head write")
			Expect(res).To(BeNil())
			Expect(derr).To(MatchError(op.ErrSlowDown), "the write has not taken the version's entry")
			settle(s)
			Expect(olhHead().Data).To(Equal([]byte("old")), "the new null version's data")
			en, ok := instanceEntry("")
			Expect(ok).To(BeTrue(), "its instance entry")
			Expect(en.Meta.Mtime).To(BeTemporally(">", judged), "the write's, not the one the condition judged")
			Expect(listed()).To(Equal([]string{"", "v1"}))
			settledOn(ctx, "")
		})

		// radosgw's cancel of a modification and its expiry of a pending attr are
		// removals that set no mtime, so the head takes the client's clock while
		// the entry, which the delete's conditions and radosgw's listing judge,
		// keeps the write's. With no pending attr standing nothing is in flight,
		// and the listing's last-modified time deletes the version.
		It("passes a conditional delete by last-modified time for a head whose mtime radosgw moved", func(ctx SpecContext) {
			put(ctx, "v1")
			suspend()
			nullPut(ctx, "tag-old", "old")
			settle(s)
			judged := listEntry("").Meta.Mtime
			clock.Add(int64(time.Hour))
			pool, err := c.Pool(ctx, testDataPool, "")
			Expect(err).NotTo(HaveOccurred())
			attr := meta.AttrOLHPendingPrefix + "canceled-by-radosgw"
			w := radosclient.NewWriteOp()
			w.SetXattr(attr, []byte("x"))
			_, err = pool.Write(ctx, olhOID, w, radosclient.OpFlagNone)
			Expect(err).NotTo(HaveOccurred())
			w = radosclient.NewWriteOp()
			w.RmXattr(attr)
			_, err = pool.Write(ctx, olhOID, w, radosclient.OpFlagNone)
			Expect(err).NotTo(HaveOccurred())
			Expect(pending()).To(BeEmpty(), "no write in flight")
			Expect(head(ctx, "").Mtime).To(BeTemporally(">", judged), "the head's mtime moved")
			Expect(del(ctx, "null", op.DeleteParams{IfMatchLastModified: judged})).To(Equal(&op.DeleteObjectResult{VersionID: "null"}))
			settle(s)
			Expect(olhHead().Data).To(BeEmpty(), "the null version's data is gone")
			_, ok := instanceEntry("")
			Expect(ok).To(BeFalse(), "its instance entry")
			Expect(listed()).To(Equal([]string{"v1"}))
			settledOn(ctx, "v1")
		})

		// A pending attr that radosgw's removal of another attr left behind, or
		// whose writer died, expires after rgw_olh_pending_timeout_sec, an hour,
		// and an expired one marks no write in flight: the check that reads the
		// head's pending attrs counts it as none (checkPendingOLHEntries).
		It("passes a conditional delete by last-modified time for a head whose mtime moved under an expired pending attr", func(ctx SpecContext) {
			put(ctx, "v1")
			suspend()
			nullPut(ctx, "tag-old", "old")
			settle(s)
			judged := listEntry("").Meta.Mtime
			clock.Add(int64(2 * time.Hour))
			pool, err := c.Pool(ctx, testDataPool, "")
			Expect(err).NotTo(HaveOccurred())
			w := radosclient.NewWriteOp()
			w.SetXattr(meta.AttrOLHPendingPrefix+meta.NewOLHOpTag(judged), encode(meta.OLHPendingInfo{Time: judged}))
			_, err = pool.Write(ctx, olhOID, w, radosclient.OpFlagNone)
			Expect(err).NotTo(HaveOccurred())
			Expect(pending()).To(HaveLen(1), "the pending attr stands, two hours old")
			Expect(head(ctx, "").Mtime).To(BeTemporally(">", judged), "the head's mtime moved")
			Expect(del(ctx, "null", op.DeleteParams{IfMatchLastModified: judged})).To(Equal(&op.DeleteObjectResult{VersionID: "null"}))
			settle(s)
			Expect(olhHead().Data).To(BeEmpty(), "the null version's data is gone")
			_, ok := instanceEntry("")
			Expect(ok).To(BeFalse(), "its instance entry")
			Expect(listed()).To(Equal([]string{"v1"}))
		})

		// Only the size differs between the head and the entry here, which no
		// writer produces under one ETag, so the head is written under it.
		It("answers a conditional delete by size SlowDown when the head holds another size under the entry's ETag", func(ctx SpecContext) {
			put(ctx, "v1")
			suspend()
			put(ctx, "")
			settle(s)
			p, err := c.Pool(ctx, testDataPool, "")
			Expect(err).NotTo(HaveOccurred())
			w := radosclient.NewWriteOp()
			w.WriteFull([]byte("data-longer"))
			w.SetXattr(meta.AttrIDTag, []byte("idtag-other"))
			w.SetXattr(meta.AttrETag, []byte("etag-"))
			_, err = p.Write(ctx, olhOID, w, radosclient.OpFlagNone)
			Expect(err).NotTo(HaveOccurred())
			_, err = del(ctx, "null", op.DeleteParams{IfMatchSize: new(versionMeta(version("")).Size)})
			Expect(err).To(MatchError(op.ErrSlowDown))
			settle(s)
			Expect(olhHead().Data).To(Equal([]byte("data-longer")))
			Expect(listed()).To(Equal([]string{"", "v1"}))
		})

		// nullMarkerOverV1 is a suspended bucket whose current version is the
		// null delete marker, over v1, and that marker's state read by its
		// version.
		nullMarkerOverV1 := func(ctx context.Context) *op.ObjectState {
			GinkgoHelper()
			put(ctx, "v1")
			suspend()
			Expect(del(ctx, "", op.DeleteParams{})).To(Equal(&op.DeleteObjectResult{VersionID: "null", DeleteMarker: true}))
			expect, err := s.StatObject(ctx, rec, version(meta.NullInstance))
			Expect(err).NotTo(HaveOccurred())
			Expect(expect.DeleteMarker).To(BeTrue())
			return expect
		}

		// The unlink's op compares the marker's instance entry, which the null
		// PutObject's link removed, so nothing is unlinked.
		It("refuses the unlink when a null PutObject replaced the expected null marker before its init, leaving the PutObject as it linked", func(ctx SpecContext) {
			expect := nullMarkerOverV1(ctx)
			w := theirPut(ctx)
			w.beforeOLH(ctx)
			var linked uint64
			before(inits, 1, func() {
				w.beforeReplay(ctx)
				linked = listEntry("").VersionedEpoch
			})
			_, err := del(ctx, "null", op.DeleteParams{Expect: expect})
			concurrent(err)
			w.finish(ctx)
			settle(s)
			Expect(olhHead().Data).To(Equal([]byte("data-")), "the PutObject's data")
			_, ok := instanceEntry("")
			Expect(ok).To(BeTrue(), "its instance entry")
			Expect(nullMarker()).To(BeFalse())
			Expect(listed()).To(Equal([]string{"", "v1"}))
			Expect(listEntry("").VersionedEpoch).To(Equal(linked), "at the epoch its link gave it, not listed again")
			settledOn(ctx, "")
		})

		// The second null marker lands just before the unlink's op, after the
		// delete read the first.
		It("refuses the unlink when a second null delete marker replaced the expected one just before it", func(ctx SpecContext) {
			expect := nullMarkerOverV1(ctx)
			var second *op.ObjectState
			before(calls("bucket_unlink_instance"), 1, func() {
				clock.Add(int64(time.Second))
				Expect(del(ctx, "", op.DeleteParams{})).To(Equal(&op.DeleteObjectResult{VersionID: "null", DeleteMarker: true}))
				var err error
				second, err = s.StatObject(ctx, rec, version(meta.NullInstance))
				Expect(err).NotTo(HaveOccurred())
			})
			_, err := del(ctx, "null", op.DeleteParams{Expect: expect})
			concurrent(err)
			settle(s)
			Expect(nullMarker()).To(BeTrue(), "the second marker stays")
			st, err := s.StatObject(ctx, rec, version(meta.NullInstance))
			Expect(err).NotTo(HaveOccurred())
			Expect([]any{st.DeleteMarker, st.VersionedEpoch, st.Mtime}).To(Equal([]any{true, second.VersionedEpoch, second.Mtime}))
			Expect(currents()).To(Equal([]string{""}), "the second marker current")
			Expect(listEntry("v1").Flags&rgwcls.FlagCurrent).To(BeZero(), "v1 not current")
			Expect(olhInfo().Removed).To(BeTrue())
		})

		It("refuses the unlink when a null PutObject replaced the expected null marker just before it, unlinking nothing", func(ctx SpecContext) {
			expect := nullMarkerOverV1(ctx)
			var linked uint64
			var linksThen int
			before(calls("bucket_unlink_instance"), 1, func() {
				nullPut(ctx, "tag-new", "new")
				linked, linksThen = listEntry("").VersionedEpoch, links()
			})
			_, err := del(ctx, "null", op.DeleteParams{Expect: expect})
			concurrent(err)
			settle(s)
			Expect(olhHead().Data).To(Equal([]byte("new")), "the PutObject's data")
			Expect(nullMarker()).To(BeFalse())
			Expect(listed()).To(Equal([]string{"", "v1"}))
			Expect(listEntry("").VersionedEpoch).To(Equal(linked), "at the epoch its link gave it")
			Expect(links()).To(Equal(linksThen), "nothing listed again")
			settledOn(ctx, "")
		})

		// A version linked over the marker demotes it, rewriting its entry's
		// flags alone, so the unlink tries again with the entry read now.
		It("removes the expected null marker when a version linked over it just before the unlink", func(ctx SpecContext) {
			expect := nullMarkerOverV1(ctx)
			before(calls("bucket_unlink_instance"), 1, func() { put(ctx, "v2") })
			Expect(del(ctx, "null", op.DeleteParams{Expect: expect})).To(Equal(&op.DeleteObjectResult{VersionID: "null", DeleteMarker: true}))
			settle(s)
			Expect(nullMarker()).To(BeFalse())
			Expect(listed()).To(Equal([]string{"v2", "v1"}))
			settledOn(ctx, "v2")
		})

		// The unlink of the version above the marker promotes it, rewriting its
		// entry's flags alone.
		It("removes the expected null marker when the version above it was deleted just before the unlink", func(ctx SpecContext) {
			put(ctx, "v1")
			suspend()
			Expect(del(ctx, "", op.DeleteParams{})).To(Equal(&op.DeleteObjectResult{VersionID: "null", DeleteMarker: true}))
			put(ctx, "v2")
			expect, err := s.StatObject(ctx, rec, version(meta.NullInstance))
			Expect(err).NotTo(HaveOccurred())
			before(calls("bucket_unlink_instance"), 1, func() {
				Expect(del(ctx, "v2", op.DeleteParams{})).To(Equal(&op.DeleteObjectResult{VersionID: "v2"}))
			})
			Expect(del(ctx, "null", op.DeleteParams{Expect: expect})).To(Equal(&op.DeleteObjectResult{VersionID: "null", DeleteMarker: true}))
			settle(s)
			Expect(nullMarker()).To(BeFalse())
			Expect(listed()).To(Equal([]string{"v1"}))
			settledOn(ctx, "v1")
		})
	})

	Describe("the delete marker of an enabled bucket", func() {
		It("links while the expected version is current under its write tag", func(ctx SpecContext) {
			put(ctx, "v1")
			res, err := del(ctx, "", op.DeleteParams{Expect: head(ctx, "v1")})
			Expect(err).NotTo(HaveOccurred())
			Expect(res.DeleteMarker).To(BeTrue())
			Expect(currents()).To(Equal([]string{res.VersionID}))
		})

		It("links over the null version current while the OLH head, which holds its data, carries the expected write tag", func(ctx SpecContext) {
			suspend()
			nullPut(ctx, "tag-old", "old")
			rec.Info.Flags &^= meta.BucketVersionsSuspended
			res, err := del(ctx, "", op.DeleteParams{Expect: head(ctx, "")})
			Expect(err).NotTo(HaveOccurred())
			Expect(currents()).To(Equal([]string{res.VersionID}))
			Expect(olhHead().Data).To(Equal([]byte("old")), "a marker on an enabled bucket keeps the null version")
		})

		DescribeTable("refuses, linking no marker, when the version current is not the one expected",
			func(ctx SpecContext, null bool, stage func(context.Context) *op.ObjectState) {
				if null {
					suspend()
					nullPut(ctx, "tag-old", "old")
					rec.Info.Flags &^= meta.BucketVersionsSuspended
				} else {
					put(ctx, "v1")
				}
				expect := stage(ctx)
				was := listed()
				_, err := del(ctx, "", op.DeleteParams{Expect: expect})
				Expect(err).To(MatchError(op.ErrConcurrentModification))
				settle(s)
				Expect(listed()).To(Equal(was), "no marker")
			},
			Entry("another write tag", false, func(context.Context) *op.ObjectState {
				return &op.ObjectState{Key: version("v1"), Exists: true, Attrs: map[string][]byte{meta.AttrIDTag: []byte("idtag-other")}}
			}),
			Entry("an attr-only write since", false, func(ctx context.Context) *op.ObjectState {
				e := head(ctx, "v1")
				attrWrite(ctx, "v1")
				return e
			}),
			Entry("another instance under the current version's write tag", false, func(ctx context.Context) *op.ObjectState {
				e := head(ctx, "v1")
				e.Key = version("v0")
				return e
			}),
			Entry("a version put since", false, func(ctx context.Context) *op.ObjectState {
				e := head(ctx, "v1")
				put(ctx, "v2")
				return e
			}),
			Entry("the OLH head while another version is current", false, func(ctx context.Context) *op.ObjectState {
				return head(ctx, "")
			}),
			Entry("the null version current, given an attr-only write since", true, func(ctx context.Context) *op.ObjectState {
				e := head(ctx, "")
				attrWrite(ctx, "")
				return e
			}),
			Entry("the null version current, given a version put since", true, func(ctx context.Context) *op.ObjectState {
				e := head(ctx, "")
				put(ctx, "v2")
				return e
			}),
		)
	})

	Describe("the null delete marker of a suspended bucket", func() {
		// nullCurrent is a suspended bucket whose current version is the null
		// version under tag "tag-old", over v1.
		nullCurrent := func(ctx context.Context) {
			GinkgoHelper()
			put(ctx, "v1")
			suspend()
			nullPut(ctx, "tag-old", "old")
		}
		// refusedNull leaves body, the null data of a suspended bucket's key,
		// over v1 when older, kept below the null delete marker of a delete
		// whose removal of it an attr write refused after the marker's link and
		// whose relist ended before it linked, as it does when its gateway stops
		// after the refused replay's trim: here its backstop passes at once.
		refusedNull := func(ctx context.Context, older bool, body string) {
			GinkgoHelper()
			if older {
				put(ctx, "v1")
			}
			suspend()
			nullPut(ctx, "tag-old", body)
			expect := head(ctx, "")
			at(calls("bucket_link_olh"), 1, func() { attrWrite(ctx, "") })
			driver.SetRelistBackstopForTest(s, time.Nanosecond)
			_, err := del(ctx, "", op.DeleteParams{Expect: expect})
			concurrent(err)
			driver.SetRelistBackstopForTest(s, 0)
			Expect(nullMarker()).To(BeTrue(), "the refused delete's marker stays")
			Expect(olhHead().Data).NotTo(BeEmpty(), "the refusal kept the null data in the OLH head")
		}

		It("replaces the null version while the OLH head carries the expected write tag", func(ctx SpecContext) {
			nullCurrent(ctx)
			Expect(del(ctx, "", op.DeleteParams{Expect: head(ctx, "")})).To(Equal(&op.DeleteObjectResult{VersionID: "null", DeleteMarker: true}))
			settle(s)
			Expect(olhHead().Data).To(BeEmpty(), "the null version's data, removed")
			Expect(currents()).To(Equal([]string{""}))
			Expect(olhInfo().Removed).To(BeTrue())
		})

		DescribeTable("a null write between the expectation and the null marker refuses the marker",
			func(ctx SpecContext, r denc.Release, write func(ctx context.Context)) {
				open(ctx, r)
				nullCurrent(ctx)
				expect := head(ctx, "")
				write(ctx)
				written := olhHead().Xattrs[meta.AttrIDTag]
				c.ResetCounters()
				_, err := del(ctx, "", op.DeleteParams{Expect: expect})
				concurrent(err)
				Expect(links()).To(BeZero(), "no marker linked")
				Expect(nullMarker()).To(BeFalse())
				Expect(olhHead().Xattrs[meta.AttrIDTag]).To(Equal(written), "the new null version's head")
				_, ok := instanceEntry("")
				Expect(ok).To(BeTrue(), "its instance entry")
				settledOn(ctx, "")
			},
			Entry("a suspended PutObject, on squid", cephtest.On(denc.Squid), denc.Squid, func(ctx context.Context) { nullPut(ctx, "tag-new", "new") }),
			Entry("a suspended PutObject, on tentacle", cephtest.On(denc.Tentacle), denc.Tentacle, func(ctx context.Context) { nullPut(ctx, "tag-new", "new") }),
			Entry("an attr-only write, on squid", cephtest.On(denc.Squid), denc.Squid, func(ctx context.Context) { attrWrite(ctx, "") }),
		)

		// The specs in which the marker links first are in
		// radosgw_steps_delete_expect_test.go.
		DescribeTable("a null write after the marker's init and before its link ends current, with no marker",
			func(ctx SpecContext, r denc.Release, conditional bool) {
				open(ctx, r)
				nullCurrent(ctx)
				expect := head(ctx, "")
				// A marker with conditions and no Expect takes the write tag of
				// the head its attempt followed (olhLink.ExpectHead).
				params := op.DeleteParams{Expect: expect}
				if conditional {
					params = op.DeleteParams{IfMatch: md5hex("old")}
				}
				at(inits, 1, func() { nullPut(ctx, "tag-new", "new") })
				_, err := del(ctx, "", params)
				concurrent(err)
				settle(s)
				Expect(nullMarker()).To(BeFalse(), "no null delete marker")
				Expect(olhHead().Data).To(Equal([]byte("new")), "the new null version's data")
				_, ok := instanceEntry("")
				Expect(ok).To(BeTrue(), "its instance entry")
				Expect(listed()).To(Equal([]string{"", "v1"}))
				settledOn(ctx, "")
			},
			Entry("the null write linking first, on squid", cephtest.On(denc.Squid), denc.Squid, false),
			Entry("the null write linking first, on tentacle", cephtest.On(denc.Tentacle), denc.Tentacle, false),
			Entry("a marker with conditions, the null write linking first, on squid", cephtest.On(denc.Squid), denc.Squid, true),
			Entry("a marker with conditions, the null write linking first, on tentacle", cephtest.On(denc.Tentacle), denc.Tentacle, true),
		)

		// The marker linking first, the null write's link follows its removal
		// of the null version in the log, so the replay drops that removal and
		// the delete succeeds: it came first, and the write's data survives.
		DescribeTable("a null write after the marker's init and before its link ends current, with no marker",
			func(ctx SpecContext, r denc.Release, alongside, conditional bool) {
				open(ctx, r)
				nullCurrent(ctx)
				expect := head(ctx, "")
				// A marker with conditions and no Expect takes the write tag of
				// the head its attempt followed (olhLink.ExpectHead).
				params := op.DeleteParams{Expect: expect}
				if conditional {
					params = op.DeleteParams{IfMatch: md5hex("old")}
				}
				w := theirPut(ctx)
				at(inits, 1, func() { w.beforeOLH(ctx) })
				at(calls("bucket_link_olh"), 1, func() {
					w.beforeReplay(ctx)
					if alongside {
						Expect(s.UpdateOLHForTest(ctx, rec, head(ctx, ""))).To(Succeed(), "another reader's replay, before the marker's own")
					}
				})
				res, err := del(ctx, "", params)
				Expect(err).NotTo(HaveOccurred())
				Expect(res).To(Equal(&op.DeleteObjectResult{VersionID: "null", DeleteMarker: true}))
				w.finish(ctx)
				settle(s)
				Expect(nullMarker()).To(BeFalse(), "no null delete marker")
				Expect(olhHead().Data).To(Equal([]byte("data-")), "the new null version's data")
				_, ok := instanceEntry("")
				Expect(ok).To(BeTrue(), "its instance entry")
				Expect(listed()).To(Equal([]string{"", "v1"}))
				settledOn(ctx, "")
			},
			Entry("the marker linking first, on squid", cephtest.On(denc.Squid), denc.Squid, false, false),
			Entry("the marker linking first, on tentacle", cephtest.On(denc.Tentacle), denc.Tentacle, false, false),
			Entry("the marker linking first, another replay running alongside the marker's own", cephtest.On(denc.Squid), denc.Squid, true, false),
			Entry("a marker with conditions, the marker linking first, on squid", cephtest.On(denc.Squid), denc.Squid, false, true),
			Entry("a marker with conditions, the marker linking first, on tentacle", cephtest.On(denc.Tentacle), denc.Tentacle, false, true),
		)

		DescribeTable("another replay removes the refused null version before the re-link, which re-links nothing",
			func(ctx SpecContext, landed bool) {
				nullCurrent(ctx)
				expect := head(ctx, "")
				at(calls("bucket_link_olh"), 1, func() { attrWrite(ctx, "") })
				land := func() error { return nil }
				if !landed {
					land = late(ctx, completesDel)
				}
				// The marker's replay's head op is the first write to set olh.ver.
				before(func(w *radosclient.WriteOp) bool { return setsXattr(w, meta.AttrOLHVer) }, 1, func() {
					Expect(s.NewOLHIndexForTest(rec, version("")).RemoveInstance(ctx, version(""), nil)).To(Succeed())
					if landed {
						settle(s)
					}
				})
				c.ResetCounters()
				_, err := del(ctx, "", op.DeleteParams{Expect: expect})
				concurrent(err)
				Expect(links()).To(Equal(1), "the marker's link alone")
				Expect(land()).To(Succeed())
				settle(s)
				Expect(olhHead().Data).To(BeEmpty(), "the null version's data, which the other replay removed")
				_, ok := instanceEntry("")
				Expect(ok).To(BeFalse())
				Expect(listed()).To(Equal([]string{"", "v1"}), "the marker and v1, no list entry for the removed data")
				Expect(currents()).To(Equal([]string{""}))
				Expect(olhInfo().Removed).To(BeTrue(), "the marker current")
			},
			Entry("its index completion landed, the record gone", true),
			Entry("its index completion not yet landed, the record still there", false),
		)

		It("lists the null version again below a version another writer linked and applied after the marker", func(ctx SpecContext) {
			nullCurrent(ctx)
			was := listEntry("")
			expect := head(ctx, "")
			var release func()
			at(calls("bucket_link_olh"), 1, func() { release = attrWriteLate(ctx, "") })
			at(calls("bucket_trim_olh_log"), 1, func() { put(ctx, "v3") })
			_, err := del(ctx, "", op.DeleteParams{Expect: expect})
			concurrent(err)
			Expect(currents()).To(Equal([]string{"v3"}), "one entry flagged current while the attr write's completion is out")
			release()
			settle(s)
			Expect(listEntry("").VersionedEpoch).To(Equal(was.VersionedEpoch), "listed at its own epoch")
			Expect(listEntry("").Flags).To(Equal(rgwcls.FlagVer), "non-current")
			ie, ok := instanceEntry("")
			Expect(ok).To(BeTrue())
			Expect(ie.Flags).To(Equal(rgwcls.FlagVer), "its instance record carries FLAG_VER alone")
			Expect(nullMarker()).To(BeFalse(), "the class's null pair took the marker's entries")
			Expect(listed()).To(Equal([]string{"v3", "", "v1"}))
			settledOn(ctx, "v3")
		})

		It("makes current again the version the marker demoted when it is newer than the refused null version", func(ctx SpecContext) {
			nullCurrent(ctx)
			put(ctx, "v2")
			expect := head(ctx, "")
			at(calls("bucket_link_olh"), 1, func() { attrWrite(ctx, "") })
			_, err := del(ctx, "", op.DeleteParams{Expect: expect})
			concurrent(err)
			settle(s)
			Expect(nullMarker()).To(BeFalse())
			Expect(listEntry("").Flags).To(Equal(rgwcls.FlagVer))
			Expect(listed()).To(Equal([]string{"v2", "", "v1"}))
			settledOn(ctx, "v2")
		})

		// The inits below are the marker's, then the re-link's. Each writer in
		// these two leaves olh.info as the re-link read it and moves olh.ver.
		It("restores the null data past a pending attr expired since, removing it first", func(ctx SpecContext) {
			nullCurrent(ctx)
			rw := newRGWWriter(c, s, rec, cephlink.Release(), "dead")
			rw.ReadHead(ctx)
			Expect(rw.Init(ctx)).To(BeTrue(), "a writer that dies after its init")
			clock.Add(int64(2 * time.Hour))
			expect := head(ctx, "")
			at(calls("bucket_link_olh"), 1, func() { attrWrite(ctx, "") })
			_, err := del(ctx, "", op.DeleteParams{Expect: expect})
			concurrent(err)
			settle(s)
			Expect(nullMarker()).To(BeFalse())
			Expect(listed()).To(Equal([]string{"", "v1"}))
			settledOn(ctx, "")
		})

		It("restores the null data past a pending attr no writer removes, once its wait has passed", func(ctx SpecContext) {
			nullCurrent(ctx)
			rw := newRGWWriter(c, s, rec, cephlink.Release(), "dead")
			rw.ReadHead(ctx)
			Expect(rw.Init(ctx)).To(BeTrue(), "a writer that dies after its init")
			stuck := pending()
			expect := head(ctx, "")
			at(calls("bucket_link_olh"), 1, func() { attrWrite(ctx, "") })
			_, err := del(ctx, "", op.DeleteParams{Expect: expect})
			concurrent(err)
			settle(s)
			Expect(nullMarker()).To(BeFalse())
			Expect(listed()).To(Equal([]string{"", "v1"}))
			Expect(currents()).To(Equal([]string{""}))
			Expect(olhInfo().Target.Key.Instance).To(BeEmpty())
			Expect(pending()).To(Equal(stuck), "the dead writer's pending attr alone stays")
		})

		It("restores no version a client deleted by its id between the re-link's read and its init", func(ctx SpecContext) {
			nullCurrent(ctx)
			put(ctx, "v2")
			expect := head(ctx, "")
			at(calls("bucket_link_olh"), 1, func() { attrWrite(ctx, "") })
			var land func() error
			before(inits, 2, func() {
				land = late(ctx, completesDel)
				Expect(del(ctx, "v2", op.DeleteParams{})).To(Equal(&op.DeleteObjectResult{VersionID: "v2"}))
			})
			_, err := del(ctx, "", op.DeleteParams{Expect: expect})
			concurrent(err)
			Expect(land()).To(Succeed())
			settle(s)
			Expect(versionHead("v2")).To(BeNil())
			_, ok := instanceEntry("v2")
			Expect(ok).To(BeFalse())
			Expect(nullMarker()).To(BeFalse())
			Expect(listed()).To(Equal([]string{"", "v1"}), "the next newest, the null version, current again")
			settledOn(ctx, "")
		})

		// atOLHRead arms fn to run once, just before the first later read of
		// the key's OLH entry that a relist's link follows (relinkOLHEntry). The
		// one that directly follows a read of the listing is an earlier step of
		// the relist's round (heldNewer).
		atOLHRead := func(fn func()) {
			GinkgoHelper()
			var lastListed atomic.Bool
			beforeRead(func(r *radosclient.ReadOp) bool {
				steps := r.Steps()
				return !lastListed.Swap(callsMethod(steps, "bucket_list")) && slices.ContainsFunc(steps, getsOLHEntry)
			}, fn)
		}

		// v2 > v1 > the null data: the null marker demotes v2, and another
		// delete unlinks v2 just before the relist reads the OLH entry to link
		// it again. The relist gives way and its next round, which no longer
		// lists v2, makes v1 current again, listing the older null data below
		// it.
		It("makes current again the next version when another delete is removing the one the marker demoted, not the older null data", func(ctx SpecContext) {
			suspend()
			nullPut(ctx, "tag-old", "old")
			rec.Info.Flags &^= meta.BucketVersionsSuspended
			put(ctx, "v1")
			put(ctx, "v2")
			suspend()
			expect := head(ctx, "")
			at(calls("bucket_link_olh"), 1, func() { attrWrite(ctx, "") })
			at(calls("bucket_trim_olh_log"), 1, func() {
				atOLHRead(func() {
					Expect(del(ctx, "v2", op.DeleteParams{SkipOLHUpdate: true, LockDecided: true})).To(Equal(&op.DeleteObjectResult{VersionID: "v2"}))
				})
			})
			_, err := del(ctx, "", op.DeleteParams{Expect: expect})
			concurrent(err)
			settle(s)
			Expect(s.UpdateOLHForTest(ctx, rec, head(ctx, ""))).To(Succeed(), "the DeleteObjects request replays the key")
			settle(s)
			Expect(versionHead("v2")).To(BeNil(), "the second delete removed v2")
			Expect(nullMarker()).To(BeFalse())
			Expect(listed()).To(Equal([]string{"v1", ""}), "v1 current, the older null data below it")
			settledOn(ctx, "v1")
		})

		// A delete of a named delete marker logs no removal and takes the
		// marker's entries itself; landing just before the relist reads the
		// OLH entry, it is in the listing the relist reads after that entry.
		It("does not list again a delete marker the null marker demoted when a delete of it lands just before the relist reads the OLH entry", func(ctx SpecContext) {
			nullCurrent(ctx)
			rec.Info.Flags &^= meta.BucketVersionsSuspended
			res, err := del(ctx, "", op.DeleteParams{})
			Expect(err).NotTo(HaveOccurred())
			Expect(res.DeleteMarker).To(BeTrue())
			dm := res.VersionID
			suspend()
			expect := head(ctx, "")
			at(calls("bucket_link_olh"), 1, func() { attrWrite(ctx, "") })
			at(calls("bucket_trim_olh_log"), 1, func() {
				atOLHRead(func() {
					Expect(del(ctx, dm, op.DeleteParams{})).To(Equal(&op.DeleteObjectResult{VersionID: dm, DeleteMarker: true}), "the delete of the marker, answered")
				})
			})
			_, err = del(ctx, "", op.DeleteParams{Expect: expect})
			concurrent(err)
			settle(s)
			_, ok := instanceEntry(dm)
			Expect(ok).To(BeFalse(), "the deleted marker's entry")
			Expect(listed()).NotTo(ContainElement(dm), "not listed again")
			Expect(nullMarker()).To(BeFalse())
			Expect(listed()).To(Equal([]string{"", "v1"}), "the null data current again")
			settledOn(ctx, "")
		})

		// A newer version is listed, so the relist lists the null data below
		// it, at its own epoch. A null writer whose pending modification the
		// relist has waited out links between that link's read of the null
		// record and its read of the OLH entry, which then holds the writer's
		// link and passes the compare. The record read again after the entry
		// shows the writer's epoch, and the relist ends: its reset and its link
		// at the old epoch would leave the write, which the key's OLH names,
		// below v3 with no entry of the name flagged current.
		It("leaves a null write current when it links between the fallback's read of the null record and its read of the OLH entry", func(ctx SpecContext) {
			nullCurrent(ctx)
			expect := head(ctx, "")
			at(calls("bucket_link_olh"), 1, func() { attrWrite(ctx, "") })
			w := theirPut(ctx)
			linked := false
			at(calls("bucket_trim_olh_log"), 1, func() {
				put(ctx, "v3")
				w.beforeLink(ctx)
				Expect(pending()).To(HaveLen(1), "the null writer's modification is pending")
				atOLHRead(func() {
					w.beforeReplay(ctx)
					linked = true
				})
			})
			_, err := del(ctx, "", op.DeleteParams{Expect: expect})
			concurrent(err)
			Expect(linked).To(BeTrue(), "the null writer linked before the fallback's read of the OLH entry")
			w.finish(ctx)
			settle(s)
			Expect(olhHead().Data).To(Equal([]byte("data-")), "the null writer's data")
			Expect(nullMarker()).To(BeFalse())
			Expect(listed()).To(Equal([]string{"", "v3", "v1"}), "the null write lists first, at its own epoch")
			settledOn(ctx, "")
		})

		// A second null write links, and the relist of a second delete, which a tag
		// write refuses, ends before it links that write's data: the data has a
		// newer epoch and no list entry, so only the epoch tells the first relist
		// that it is not the data it is to list. The second delete's record has a
		// later pass list it, where it belongs.
		nullRecord := func() rgwcls.DirEntry {
			GinkgoHelper()
			en, ok := instanceEntry("")
			Expect(ok).To(BeTrue(), "the null data's record")
			return en
		}
		var left rgwcls.DirEntry
		refusedAgain := func(ctx context.Context) {
			GinkgoHelper()
			nullPut(ctx, "tag-new", "new")
			expect := head(ctx, "")
			at(calls("bucket_link_olh"), 1, func() { attrWrite(ctx, "") })
			driver.SetRelistBackstopForTest(s, time.Nanosecond)
			defer driver.SetRelistBackstopForTest(s, 0)
			_, err := del(ctx, "", op.DeleteParams{Expect: expect})
			concurrent(err)
			left = nullRecord()
		}
		leftToPass := func(ctx context.Context, below ...string) {
			GinkgoHelper()
			settle(s)
			Expect(olhHead().Data).To(Equal([]byte("new")))
			Expect(nullRecord()).To(Equal(left), "its record, not reset to what the first relist had read")
			Expect(nullMarker()).To(BeTrue(), "the second delete's marker, which the first relist left")
			Expect(listed()).To(Equal(append([]string{""}, below...)))
			clock.Add(int64(driver.UnlistedSettle) + int64(time.Second))
			_, err := s.RelistUnlistedForTest(ctx, rec)
			Expect(err).NotTo(HaveOccurred())
			settle(s)
			Expect(nullMarker()).To(BeFalse())
			Expect(listed()).To(Equal(append([]string{""}, below...)), "the newer null data, listed by the pass")
			settledOn(ctx, "")
		}
		It("leaves the data of a newer null write, unlisted by a second refused delete, when its epoch moved during the fallback", func(ctx SpecContext) {
			nullCurrent(ctx)
			expect := head(ctx, "")
			at(calls("bucket_link_olh"), 1, func() { attrWrite(ctx, "") })
			at(calls("bucket_trim_olh_log"), 1, func() {
				put(ctx, "v3")
				atOLHRead(func() { refusedAgain(ctx) })
			})
			_, err := del(ctx, "", op.DeleteParams{Expect: expect})
			concurrent(err)
			leftToPass(ctx, "v3", "v1")
		})
		It("leaves the data of a newer null write, unlisted by a second refused delete, when its epoch moved between two rounds", func(ctx SpecContext) {
			nullCurrent(ctx)
			expect := head(ctx, "")
			at(calls("bucket_link_olh"), 1, func() { attrWrite(ctx, "") })
			before(relinks, 1, func() { refusedAgain(ctx) })
			_, err := del(ctx, "", op.DeleteParams{Expect: expect})
			concurrent(err)
			leftToPass(ctx, "v1")
		})

		It("lists the null data again once six writers' links in a row have each refused its relist's link", func(ctx SpecContext) {
			nullCurrent(ctx)
			expect := head(ctx, "")
			at(calls("bucket_link_olh"), 1, func() { attrWrite(ctx, "") })
			for k := 1; k <= 6; k++ {
				before(relinks, 1, func() { put(ctx, fmt.Sprintf("w%02d", k)) })
			}
			_, err := del(ctx, "", op.DeleteParams{Expect: expect})
			concurrent(err)
			settle(s)
			Expect(listEntry("").Flags).To(Equal(rgwcls.FlagVer), "the null data listed again, non-current")
			Expect(nullMarker()).To(BeFalse())
			settledOn(ctx, "w06")
		})

		// The marker's replay finds its own entries gone: another replay kept
		// the null data for its hold, and a null link listed it again
		// (checkRemoval).
		It("answers ConcurrentModification, not success, when another replay kept the null data for its legal hold and a link listed it", func(ctx SpecContext) {
			nullCurrent(ctx)
			expect := head(ctx, "")
			at(calls("bucket_link_olh"), 1, func() {
				holdWrite(ctx, "")
				Expect(s.UpdateOLHForTest(ctx, rec, head(ctx, ""))).To(Succeed(), "another reader's replay")
				Expect(olhHead().Xattrs).To(HaveKey(meta.AttrETag), "the null data kept for its hold")
				Expect(s.SetOLHForTest(ctx, rec, version(""), driver.OLHLink{KeepVersion: true})).To(Succeed())
			})
			_, err := del(ctx, "", op.DeleteParams{Expect: expect})
			concurrent(err)
			settle(s)
			Expect(olhHead().Xattrs).To(HaveKey(meta.AttrETag), "the null data")
			Expect(olhHead().Xattrs).To(HaveKey(meta.AttrObjectLegalHold), "under its hold")
			Expect(listed()).To(ContainElement(""))
			Expect(nullMarker()).To(BeFalse())
		})

		// The links are the marker's, then the re-link's of the version the
		// marker demoted.
		It("honors a DeleteObjects entry of the demoted version that unlinks it between the re-link's init and its link", func(ctx SpecContext) {
			nullCurrent(ctx)
			put(ctx, "v2")
			expect := head(ctx, "")
			at(calls("bucket_link_olh"), 1, func() { attrWrite(ctx, "") })
			before(calls("bucket_link_olh"), 1, func() {
				Expect(del(ctx, "v2", op.DeleteParams{SkipOLHUpdate: true, LockDecided: true})).To(Equal(&op.DeleteObjectResult{VersionID: "v2"}))
			})
			_, err := del(ctx, "", op.DeleteParams{Expect: expect})
			concurrent(err)
			settle(s)
			Expect(s.UpdateOLHForTest(ctx, rec, head(ctx, ""))).To(Succeed(), "the DeleteObjects request replays the key")
			settle(s)
			Expect(versionHead("v2")).To(BeNil(), "the second delete removed v2")
			_, ok := instanceEntry("v2")
			Expect(ok).To(BeFalse())
			Expect(nullMarker()).To(BeFalse())
			Expect(listed()).To(Equal([]string{"", "v1"}), "the null version current again")
			settledOn(ctx, "")
		})

		It("leaves the null data unlisted when a second null delete marker lands between the re-link's read and its init", func(ctx SpecContext) {
			nullCurrent(ctx)
			expect := head(ctx, "")
			at(calls("bucket_link_olh"), 1, func() { attrWrite(ctx, "") })
			var land func() error
			before(inits, 2, func() {
				land = late(ctx, completesDel)
				Expect(del(ctx, "", op.DeleteParams{})).To(Equal(&op.DeleteObjectResult{VersionID: "null", DeleteMarker: true}))
			})
			_, err := del(ctx, "", op.DeleteParams{Expect: expect})
			concurrent(err)
			Expect(land()).To(Succeed())
			settle(s)
			Expect(olhHead().Data).To(BeEmpty(), "the second marker's replay removed the data")
			_, ok := instanceEntry("")
			Expect(ok).To(BeFalse())
			Expect(nullMarker()).To(BeTrue(), "the second marker")
			Expect(currents()).To(Equal([]string{""}))
			Expect(olhInfo().Removed).To(BeTrue())
			Expect(listed()).To(Equal([]string{"", "v1"}))
		})

		It("a second null write during the fallback keeps the key current, resetting and re-linking nothing", func(ctx SpecContext) {
			nullCurrent(ctx)
			expect := head(ctx, "")
			at(inits, 1, func() { nullPut(ctx, "tag-p1", "p1") })
			// The inits are the marker's, then the epoch-0 re-link's: P1's
			// rides in its head write. The delete of v1 moves the OLH entry's
			// epoch past P2's, so a reset of P2's record and a link at its
			// epoch would leave it non-current.
			before(inits, 1, func() {
				nullPut(ctx, "tag-p2", "p2")
				Expect(del(ctx, "v1", op.DeleteParams{})).To(Equal(&op.DeleteObjectResult{VersionID: "v1"}))
			})
			_, err := del(ctx, "", op.DeleteParams{Expect: expect})
			concurrent(err)
			settle(s)
			Expect(olhHead().Data).To(Equal([]byte("p2")))
			ie, ok := instanceEntry("")
			Expect(ok).To(BeTrue())
			Expect(ie.Flags).To(Equal(rgwcls.FlagVer|rgwcls.FlagCurrent), "P2's record, not reset")
			Expect(listEntry("").VersionedEpoch).To(Equal(ie.VersionedEpoch), "P2's list entry at its epoch")
			Expect(nullMarker()).To(BeFalse())
			Expect(listed()).To(Equal([]string{""}))
			settledOn(ctx, "")
		})

		// The null data, which has tails, stays stored and counted below the
		// marker a refused null delete left (refusedNull). Each delete naming
		// null then takes one version, the marker first, and with deleteV1 a
		// delete of v1, the key's last listed version once the marker is gone,
		// comes between the two. After each the bucket's count is the versions
		// stored, the null data's record is in the index exactly while its head
		// holds the data that a read naming null returns, and each tail belongs
		// to the data stored or is queued for the garbage collector.
		DescribeTable("deletes naming null after a refused null delete whose relist ended take the marker, then the data, leaving no record without its data",
			func(ctx SpecContext, r denc.Release, older, deleteV1 bool) {
				const chunk = 4096
				openWith(ctx, r, map[string]string{"rgw_max_chunk_size": "4096", "rgw_obj_stripe_size": "4096"})
				body := strings.Repeat("n", 3*chunk)
				refusedNull(ctx, older, body)
				nullStored := func() bool { return olhHead() != nil && len(olhHead().Data) > 0 }
				tails := func() []string {
					var out []string
					for _, oid := range poolObjects(ctx, c, testDataPool, "") {
						if strings.Contains(oid, "__shadow_") {
							out = append(out, oid)
						}
					}
					return out
				}
				Expect(tails()).To(HaveLen(2), "the null data's tails")
				queued := func() map[string]bool {
					out := map[string]bool{}
					for i := range 32 {
						for _, e := range c.GCEntries(gcPoolName, gcNS, fmt.Sprintf("gc.%d", i)) {
							for _, o := range e.Chain {
								out[o.Key.Name] = true
							}
						}
					}
					return out
				}
				check := func(step string) {
					GinkgoHelper()
					settle(s)
					want := 0
					if nullStored() {
						want++
					}
					if versionHead("v1") != nil {
						want++
					}
					Expect(c.Header(rookIndexPool, "", shard).Stats[rgwcls.CategoryMain].NumEntries).To(BeEquivalentTo(want), "%s: the index header's count of the versions stored", step)
					stats, err := s.BucketStats(ctx, rec)
					Expect(err).NotTo(HaveOccurred())
					Expect(stats.NumObjects).To(BeEquivalentTo(want), "%s: BucketStats", step)
					_, recorded := instanceEntry("")
					Expect(recorded).To(Equal(nullStored()), "%s: the null data's record is in the index exactly while its head holds the data", step)
					if nullStored() {
						st, err := s.StatObject(ctx, rec, version("null"))
						Expect(err).NotTo(HaveOccurred(), "%s: a read naming null", step)
						Expect(readBack(ctx, s, st, 0, st.Size)).To(Equal([]byte(body)), "%s: a read naming null returns the null data", step)
					}
					q := queued()
					var unnamed []string
					for _, t := range tails() {
						if !nullStored() && !q[t] || nullStored() && q[t] {
							unnamed = append(unnamed, t)
						}
					}
					Expect(unnamed).To(BeEmpty(), "%s: tails neither the stored null data's nor, once it is gone, queued for the garbage collector", step)
				}

				check("after the refused delete")

				Expect(del(ctx, "null", op.DeleteParams{})).To(Equal(&op.DeleteObjectResult{VersionID: "null", DeleteMarker: true}), "the first delete naming null takes the marker")
				Expect(nullMarker()).To(BeFalse())
				check("after the first delete naming null")
				Expect(nullStored()).To(BeTrue(), "the first delete naming null leaves the null data whole")
				cur, err := s.StatObject(ctx, rec, version(""))
				Expect(err).NotTo(HaveOccurred())
				if older {
					Expect(cur.Key.Instance).To(Equal("v1"), "the key reads the version below the marker")
					Expect(listing(ctx, true)).To(Equal([]string{"k@v1"}), "ListObjectVersions")
				} else {
					// olh.info still names the marker that went, so a read of the
					// key answers as for a current delete marker.
					Expect([]bool{cur.Exists, cur.DeleteMarker}).To(Equal([]bool{false, true}), "the key reads no version, as a delete marker")
					Expect(listing(ctx, true)).To(BeEmpty(), "ListObjectVersions")
				}
				if deleteV1 {
					Expect(del(ctx, "v1", op.DeleteParams{})).To(Equal(&op.DeleteObjectResult{VersionID: "v1"}), "the delete of v1")
					Expect(versionHead("v1")).To(BeNil())
					check("after the delete of v1")
					Expect(nullStored()).To(BeTrue(), "the delete of v1 leaves the null data whole")
					cur, err = s.StatObject(ctx, rec, version(""))
					Expect(err).NotTo(HaveOccurred())
					Expect([]bool{cur.Exists, cur.DeleteMarker}).To(Equal([]bool{false, false}), "the key reads no version, and no delete marker")
					Expect(listing(ctx, true)).To(BeEmpty(), "ListObjectVersions")
				}

				Expect(del(ctx, "null", op.DeleteParams{})).To(Equal(&op.DeleteObjectResult{VersionID: "null"}), "the second delete naming null takes the data")
				Expect(nullStored()).To(BeFalse())
				check("after the second delete naming null")
				_, err = del(ctx, "null", op.DeleteParams{})
				Expect(err).To(MatchError(op.ErrNoSuchKey), "a third delete naming null")

				Expect(nullMarker()).To(BeFalse(), "no null delete marker entry")
				q := queued()
				for _, t := range tails() {
					Expect(q).To(HaveKey(t), "tail %s, queued for the garbage collector", t)
				}
				if older && !deleteV1 {
					Expect(listed()).To(Equal([]string{"v1"}))
					settledOn(ctx, "v1")
					return
				}
				Expect(olhHead()).To(BeNil(), "the key's head")
				_, ok := c.OLHEntry(rookIndexPool, "", shard, "k")
				Expect(ok).To(BeFalse(), "the key's OLH entry")
				_, ok = c.Entry(rookIndexPool, "", shard, "k")
				Expect(ok).To(BeFalse(), "the key's plain entry")
				Expect(list()).To(BeEmpty(), "the key's list entries")
			},
			Entry("the key's only version, on squid", cephtest.On(denc.Squid), denc.Squid, false, false),
			Entry("the key's only version, on tentacle", cephtest.On(denc.Tentacle), denc.Tentacle, false, false),
			Entry("over an older version, on squid", cephtest.On(denc.Squid), denc.Squid, true, false),
			Entry("over an older version, on tentacle", cephtest.On(denc.Tentacle), denc.Tentacle, true, false),
			Entry("over an older version deleted once the marker is gone, on squid", cephtest.On(denc.Squid), denc.Squid, true, true),
			Entry("over an older version deleted once the marker is gone, on tentacle", cephtest.On(denc.Tentacle), denc.Tentacle, true, true),
		)

		// The null data a refused null delete kept, its relist ended, is the
		// key's only version: once a delete naming null takes the marker, no
		// listing shows the key. The refusing replay recorded the null data,
		// and once that record settles DeleteBucket lists it again, current.
		DescribeTable("lists again the null data a refused null delete kept once its record settles, so a delete naming null removes it and the bucket deletes",
			func(ctx SpecContext, r denc.Release) {
				open(ctx, r)
				refusedNull(ctx, false, "body")
				settle(s)
				Expect(records()).To(Equal([]string{recordOf("")}), "the refusing replay recorded the null data")
				Expect(del(ctx, "null", op.DeleteParams{})).To(Equal(&op.DeleteObjectResult{VersionID: "null", DeleteMarker: true}))
				settle(s)
				Expect(listing(ctx, true)).To(BeEmpty(), "no listing shows the key")

				clock.Add(int64(driver.UnlistedSettle))
				Expect(s.DeleteBucket(ctx, rec)).To(MatchError(op.ErrBucketNotEmpty))
				Expect(listing(ctx, true)).To(Equal([]string{"k@null"}), "ListObjectVersions shows the null data")
				Expect(nullMarker()).To(BeFalse())
				settledOn(ctx, "")
				Expect(records()).To(BeEmpty())

				Expect(del(ctx, "null", op.DeleteParams{})).To(Equal(&op.DeleteObjectResult{VersionID: "null"}))
				settle(s)
				Expect(olhHead()).To(BeNil())
				Expect(s.DeleteBucket(ctx, rec)).To(Succeed())
				Expect(c.Object(rookIndexPool, "", shard)).To(BeNil())
				Expect(recordObject()).To(BeNil())
			},
			Entry("on Squid", cephtest.On(denc.Squid), denc.Squid),
			Entry("on Tentacle", cephtest.On(denc.Tentacle), denc.Tentacle),
		)

		// A radosgw null write prepares its record, writes the OLH head and
		// dies before its index completion: its record is a placeholder not
		// marked as existing, which nothing counts. The delete of the key's
		// last listed version clears the OLH, the head with that write's data
		// included, as radosgw's replay clears it.
		It("clears the OLH, the head included, when the null data the head holds has a record not marked as existing", func(ctx SpecContext) {
			put(ctx, "v1")
			suspend()
			rw := newRGWWriter(c, s, rec, cephlink.Release(), "")
			rw.Prepare(ctx)
			rw.HeadWrite(ctx)
			placeholder, ok := instanceEntry("")
			Expect(ok).To(BeTrue(), "the null write's prepared record")
			Expect(placeholder.Exists).To(BeFalse(), "a placeholder")
			Expect(olhHead().Data).To(Equal([]byte("data-")), "the null write's data in the OLH head")
			Expect(del(ctx, "v1", op.DeleteParams{})).To(Equal(&op.DeleteObjectResult{VersionID: "v1"}))
			settle(s)
			Expect(olhHead()).To(BeNil(), "the OLH head")
			_, ok = c.OLHEntry(rookIndexPool, "", shard, "k")
			Expect(ok).To(BeFalse(), "the key's OLH entry")
			Expect(c.Header(rookIndexPool, "", shard).Stats[rgwcls.CategoryMain].NumEntries).To(BeZero(), "the index header's count")
		})

		// The same clear, with a legal hold written on that data after the
		// replay read the head without one: the removal compares the write tag
		// the hold's write changed, so the data stays.
		It("keeps the null data of a record not marked as existing when a legal hold lands just before the clear", func(ctx SpecContext) {
			put(ctx, "v1")
			suspend()
			rw := newRGWWriter(c, s, rec, cephlink.Release(), "")
			rw.Prepare(ctx)
			rw.HeadWrite(ctx)
			c.On(cephtap.Writes, c.At(testDataPool, "", olhOID), cephtap.Has[*radosclient.RemoveStep]).
				Before(just(func() { holdWrite(ctx, "") })).Send()
			Expect(del(ctx, "v1", op.DeleteParams{})).To(Equal(&op.DeleteObjectResult{VersionID: "v1"}))
			settle(s)
			Expect(olhHead()).NotTo(BeNil(), "the OLH head")
			Expect(olhHead().Data).To(Equal([]byte("data-")), "the null write's data")
			Expect(olhHead().Xattrs).To(HaveKey(meta.AttrObjectLegalHold))
		})

		// The null data a refused null delete kept below its marker gets a
		// legal hold once versioning is enabled again: first, while the marker
		// is current, or after the delete's init. A delete naming null without
		// Expect, whose caller decided the lock, takes the marker. The class logs
		// no removal for a marker's unlink, so no check after the replay removes
		// the data below, whichever replay applies the unlink first.
		DescribeTable("a delete naming null without Expect takes the null marker alone, whatever lock holds the null data below",
			func(ctx SpecContext, r denc.Release, older bool, lock string, race bool) {
				open(ctx, r)
				refusedNull(ctx, older, "null-body")
				rec.Info.Flags &^= meta.BucketVersionsSuspended
				if lock == "first" {
					holdWrite(ctx, "")
				}
				if race || lock == "after-init" {
					at(calls("bucket_unlink_instance"), 1, func() {
						if lock == "after-init" {
							holdWrite(ctx, "")
						}
						if race {
							Expect(s.UpdateOLHForTest(ctx, rec, head(ctx, ""))).To(Succeed(), "another reader's replay, before the delete's own")
						}
					})
				}
				Expect(del(ctx, "null", op.DeleteParams{LockDecided: true})).To(Equal(&op.DeleteObjectResult{VersionID: "null", DeleteMarker: true}))
				settle(s)
				Expect(nullMarker()).To(BeFalse(), "the marker taken")
				Expect(olhHead()).NotTo(BeNil(), "the OLH head")
				Expect(olhHead().Data).To(Equal([]byte("null-body")), "the null data kept")
				_, held := olhHead().Xattrs[meta.AttrObjectLegalHold]
				Expect(held).To(Equal(lock != "none"), "the null data's legal hold")
				ie, ok := instanceEntry("")
				Expect(ok).To(BeTrue(), "the null data's record")
				Expect(ie.Exists).To(BeTrue(), "the null data's record, marked as existing")
				want := 1
				if older {
					want = 2
					Expect(listed()).To(Equal([]string{"v1"}), "v1 current, the null data unlisted")
				}
				Expect(c.Header(rookIndexPool, "", shard).Stats[rgwcls.CategoryMain].NumEntries).To(BeEquivalentTo(want), "the index header's count of the versions stored")
			},
			Entry("the key's only version, a hold first, another replay first, on squid", cephtest.On(denc.Squid), denc.Squid, false, "first", true),
			Entry("the key's only version, a hold first, another replay first, on tentacle", cephtest.On(denc.Tentacle), denc.Tentacle, false, "first", true),
			Entry("over an older version, a hold first, another replay first, on squid", cephtest.On(denc.Squid), denc.Squid, true, "first", true),
			Entry("over an older version, a hold first, another replay first, on tentacle", cephtest.On(denc.Tentacle), denc.Tentacle, true, "first", true),
			Entry("the key's only version, a hold first, its own replay, on squid", cephtest.On(denc.Squid), denc.Squid, false, "first", false),
			Entry("the key's only version, a hold first, its own replay, on tentacle", cephtest.On(denc.Tentacle), denc.Tentacle, false, "first", false),
			Entry("over an older version, a hold first, its own replay, on squid", cephtest.On(denc.Squid), denc.Squid, true, "first", false),
			Entry("over an older version, a hold first, its own replay, on tentacle", cephtest.On(denc.Tentacle), denc.Tentacle, true, "first", false),
			Entry("the key's only version, a hold after the init, another replay first, on squid", cephtest.On(denc.Squid), denc.Squid, false, "after-init", true),
			Entry("the key's only version, a hold after the init, another replay first, on tentacle", cephtest.On(denc.Tentacle), denc.Tentacle, false, "after-init", true),
			Entry("over an older version, a hold after the init, another replay first, on squid", cephtest.On(denc.Squid), denc.Squid, true, "after-init", true),
			Entry("over an older version, a hold after the init, another replay first, on tentacle", cephtest.On(denc.Tentacle), denc.Tentacle, true, "after-init", true),
			Entry("the key's only version, no lock, another replay first, on squid", cephtest.On(denc.Squid), denc.Squid, false, "none", true),
			Entry("the key's only version, no lock, another replay first, on tentacle", cephtest.On(denc.Tentacle), denc.Tentacle, false, "none", true),
		)

		// A delete naming null without Expect reads the null marker; before its
		// init, another writer replaces that marker: a second suspended
		// delete's null marker, or a null write, conditional on no current
		// version or not. The unlink's compare of the marker it read refuses
		// the unlink, and the delete starts again from a fresh read and takes
		// what is then the null version, as a later delete naming null would:
		// the second marker, or the write's data.
		DescribeTable("a delete naming null without Expect takes what replaced the null marker it read",
			func(ctx SpecContext, r denc.Release, older bool, writer string) {
				open(ctx, r)
				if older {
					put(ctx, "v1")
				}
				suspend()
				nullPut(ctx, "tag-old", "old")
				Expect(del(ctx, "", op.DeleteParams{})).To(Equal(&op.DeleteObjectResult{VersionID: "null", DeleteMarker: true}))
				settle(s)
				Expect(nullMarker()).To(BeTrue(), "the null marker current")
				before(inits, 1, func() {
					switch writer {
					case "marker":
						Expect(del(ctx, "", op.DeleteParams{})).To(Equal(&op.DeleteObjectResult{VersionID: "null", DeleteMarker: true}), "a second null marker")
					case "write":
						nullPut(ctx, "tag-new", "new")
					case "conditional write":
						_, err := s.PutObject(ctx, rec, version(""), strings.NewReader("new"), op.PutParams{Attrs: attrs, Size: 3, Tag: "tag-new", IfNoneMatch: "*"})
						Expect(err).NotTo(HaveOccurred(), "the null write, If-None-Match: * while the marker is current")
					}
					settle(s)
				})
				want := &op.DeleteObjectResult{VersionID: "null", DeleteMarker: writer == "marker"}
				Expect(del(ctx, "null", op.DeleteParams{Again: permitted})).To(Equal(want), "the delete takes what replaced the marker")
				settle(s)
				Expect(nullMarker()).To(BeFalse(), "no null delete marker")
				_, ok := instanceEntry("")
				Expect(ok).To(BeFalse(), "no null record")
				if older {
					Expect(olhHead().Data).To(BeEmpty(), "no null data in the OLH head")
					Expect(listed()).To(Equal([]string{"v1"}))
					settledOn(ctx, "v1")
					return
				}
				Expect(olhHead()).To(BeNil(), "the key's head")
				Expect(list()).To(BeEmpty(), "the key's list entries")
				Expect(c.Header(rookIndexPool, "", shard).Stats[rgwcls.CategoryMain].NumEntries).To(BeZero(), "the index header's count")
			},
			Entry("a second null marker, over an older version, on squid", cephtest.On(denc.Squid), denc.Squid, true, "marker"),
			Entry("a second null marker, over an older version, on tentacle", cephtest.On(denc.Tentacle), denc.Tentacle, true, "marker"),
			Entry("a second null marker, the key's only version, on squid", cephtest.On(denc.Squid), denc.Squid, false, "marker"),
			Entry("a null write, over an older version, on squid", cephtest.On(denc.Squid), denc.Squid, true, "write"),
			Entry("a null write, over an older version, on tentacle", cephtest.On(denc.Tentacle), denc.Tentacle, true, "write"),
			Entry("a conditional null write, over an older version, on squid", cephtest.On(denc.Squid), denc.Squid, true, "conditional write"),
			Entry("a conditional null write, over an older version, on tentacle", cephtest.On(denc.Tentacle), denc.Tentacle, true, "conditional write"),
			Entry("a conditional null write, the key's only version, on squid", cephtest.On(denc.Squid), denc.Squid, false, "conditional write"),
			Entry("a conditional null write, the key's only version, on tentacle", cephtest.On(denc.Tentacle), denc.Tentacle, false, "conditional write"),
		)

		// A null delete marker's instance entry left under a plain entry that
		// is no version marker, as only multisite's unlink at an older epoch
		// leaves one, then an OLH clear and a suspended bucket's plain write:
		// the class resolves null to the plain entry, and a delete naming null
		// without Expect compares the marker's entry as absent, which refuses
		// every try. It answers SlowDown and removes nothing.
		DescribeTable("a delete naming null whose compare of the null marker refuses every try answers SlowDown, removing nothing",
			func(ctx SpecContext, r denc.Release) {
				open(ctx, r)
				suspend()
				nullPut(ctx, "tag-old", "plain-body")
				pe, ok := c.Entry(rookIndexPool, "", shard, "k")
				Expect(ok).To(BeTrue(), "the plain entry")
				Expect(pe.Flags&rgwcls.FlagVerMarker).To(BeZero(), "no version marker")
				orphan := rgwcls.DirEntry{Key: rgwcls.ObjKey{Name: "k"}, Flags: rgwcls.FlagVer | rgwcls.FlagDeleteMarker, VersionedEpoch: 3}
				c.PutEntry(rookIndexPool, "", shard, rgwcls.InstanceIndexKey(rgwcls.ObjKey{Name: "k"}, true), orphan)
				_, err := del(ctx, "null", op.DeleteParams{})
				Expect(err).To(MatchError(op.ErrSlowDown))
				Expect(err).NotTo(MatchError(op.ErrUnknown), "never UnknownError, 500")
				settle(s)
				Expect(olhHead()).NotTo(BeNil(), "the null data's head")
				Expect(olhHead().Data).To(Equal([]byte("plain-body")), "the null data")
				_, ok = c.Entry(rookIndexPool, "", shard, "k")
				Expect(ok).To(BeTrue(), "the plain entry")
			},
			Entry("on squid", cephtest.On(denc.Squid), denc.Squid),
			Entry("on tentacle", cephtest.On(denc.Tentacle), denc.Tentacle),
		)

		// A delete naming null with neither Expect nor a condition on the data
		// reads the null data; before its init, a null delete marker links
		// over that data and its removal is refused (refusedNull's). The class
		// would unlink that marker in the data's place: the unlink's compare of
		// the marker as absent refuses it, and the delete, read again, takes
		// the marker and answers a delete marker, the data kept below as the
		// refusal left it for the next delete naming null.
		DescribeTable("a delete naming null that read the null data takes a null marker linked over it before its unlink, answering a delete marker",
			func(ctx SpecContext, r denc.Release, older bool) {
				open(ctx, r)
				if older {
					put(ctx, "v1")
				}
				suspend()
				nullPut(ctx, "tag-old", "null-body")
				before(inits, 1, func() {
					expect := head(ctx, "")
					at(calls("bucket_link_olh"), 1, func() { attrWrite(ctx, "") })
					driver.SetRelistBackstopForTest(s, time.Nanosecond)
					_, err := del(ctx, "", op.DeleteParams{Expect: expect})
					concurrent(err)
					driver.SetRelistBackstopForTest(s, 0)
				})
				Expect(del(ctx, "null", op.DeleteParams{Again: permitted})).To(Equal(&op.DeleteObjectResult{VersionID: "null", DeleteMarker: true}))
				settle(s)
				Expect(nullMarker()).To(BeFalse(), "the marker taken")
				Expect(olhHead().Data).To(Equal([]byte("null-body")), "the null data, kept whole")
				_, ok := instanceEntry("")
				Expect(ok).To(BeTrue(), "the null data's record")
				want := 1
				if older {
					want = 2
				}
				Expect(c.Header(rookIndexPool, "", shard).Stats[rgwcls.CategoryMain].NumEntries).To(BeEquivalentTo(want), "the index header's count of the versions stored")
				Expect(del(ctx, "null", op.DeleteParams{})).To(Equal(&op.DeleteObjectResult{VersionID: "null"}), "the next delete naming null takes the data")
				settle(s)
				_, ok = instanceEntry("")
				Expect(ok).To(BeFalse(), "the null data's record")
				Expect(c.Header(rookIndexPool, "", shard).Stats[rgwcls.CategoryMain].NumEntries).To(BeEquivalentTo(want-1), "the index header's count")
			},
			Entry("the key's only version, on squid", cephtest.On(denc.Squid), denc.Squid, false),
			Entry("the key's only version, on tentacle", cephtest.On(denc.Tentacle), denc.Tentacle, false),
			Entry("over an older version, on squid", cephtest.On(denc.Squid), denc.Squid, true),
			Entry("over an older version, on tentacle", cephtest.On(denc.Tentacle), denc.Tentacle, true),
		)

		// The removal of versionId=null held to the version as StatForRemoval
		// reads it, as the op layer's object-lock check and lifecycle hold it,
		// once versioning and object lock are enabled: the read finds the null
		// delete marker above the data a refused null delete kept, which the
		// removal takes, and then the data, which the next removal takes.
		// StatObject, which a GET reads, answers the data throughout.
		DescribeTable("a removal of null held to StatForRemoval's read takes the null marker above the null data a refused null delete kept, then the data",
			func(ctx SpecContext, r denc.Release, older bool) {
				open(ctx, r)
				refusedNull(ctx, older, "null-body")
				rec.Info.Flags &^= meta.BucketVersionsSuspended
				rec.Info.Flags |= meta.BucketObjLockEnabled
				stat, err := s.StatObject(ctx, rec, version("null"))
				Expect(err).NotTo(HaveOccurred())
				Expect(stat.Exists).To(BeTrue(), "StatObject reads the head's data")
				st, err := s.StatForRemoval(ctx, rec, version("null"))
				Expect(err).NotTo(HaveOccurred())
				Expect([]bool{st.Exists, st.DeleteMarker}).To(Equal([]bool{false, true}), "StatForRemoval reads the marker first")
				Expect(del(ctx, "null", op.DeleteParams{Expect: st})).To(Equal(&op.DeleteObjectResult{VersionID: "null", DeleteMarker: true}))
				settle(s)
				Expect(nullMarker()).To(BeFalse(), "the marker taken")
				Expect(olhHead().Data).To(Equal([]byte("null-body")), "the null data, kept whole")
				want := 1
				if older {
					want = 2
				}
				Expect(c.Header(rookIndexPool, "", shard).Stats[rgwcls.CategoryMain].NumEntries).To(BeEquivalentTo(want), "the index header's count of the versions stored")
				st, err = s.StatForRemoval(ctx, rec, version("null"))
				Expect(err).NotTo(HaveOccurred())
				Expect(st.Exists).To(BeTrue(), "the data, read once the marker is gone")
				Expect(del(ctx, "null", op.DeleteParams{Expect: st})).To(Equal(&op.DeleteObjectResult{VersionID: "null"}))
				settle(s)
				_, ok := instanceEntry("")
				Expect(ok).To(BeFalse(), "the null data's record")
				Expect(c.Header(rookIndexPool, "", shard).Stats[rgwcls.CategoryMain].NumEntries).To(BeEquivalentTo(want-1), "the index header's count")
			},
			Entry("the key's only version, on squid", cephtest.On(denc.Squid), denc.Squid, false),
			Entry("the key's only version, on tentacle", cephtest.On(denc.Tentacle), denc.Tentacle, false),
			Entry("over an older version, on squid", cephtest.On(denc.Squid), denc.Squid, true),
			Entry("over an older version, on tentacle", cephtest.On(denc.Tentacle), denc.Tentacle, true),
		)

		// An Expect that found no version, as a delete marker read by its
		// version answers once an older-epoch unlink took its list entry,
		// carries no write tag, which expectTag reads as empty, as it reads a
		// head's absent one. A version whose head holds data and carries no tag
		// would match it: its removal, after a check that read no data, is
		// refused with nothing written. The null data is judged by the OLH
		// head's manifest, as the reads judge it, so a head that carries no
		// ETag either is refused too.
		DescribeTable("refuses a version whose head holds data for an Expect that found no version, though the head carries no write tag",
			func(ctx SpecContext, r denc.Release, instance string, noETag bool) {
				open(ctx, r)
				put(ctx, "v1")
				suspend()
				nullPut(ctx, "tag-old", "null-body")
				settle(s)
				oid := olhOID
				if instance != "" {
					oid = instanceHeadOID(version(instance))
				}
				c.Edit(testDataPool, "", oid, func(target *cephstate.Object) {
					Expect(target.Xattrs).To(HaveKey(meta.AttrIDTag))
					delete(target.Xattrs, meta.AttrIDTag)
					if noETag {
						Expect(target.Xattrs).To(HaveKey(meta.AttrManifest), "the null data's manifest")
						delete(target.Xattrs, meta.AttrETag)
					}
				})
				rec.Info.Flags &^= meta.BucketVersionsSuspended
				c.ResetCounters()
				_, err := del(ctx, orNull(instance), op.DeleteParams{Expect: &op.ObjectState{Bucket: rec, Key: version(orNull(instance))}})
				concurrent(err)
				Expect(c.WritesTo(rookIndexPool, "", shard)).To(BeEmpty(), "nothing written to the index")
				Expect(c.Writes(testDataPool, "", olhOID)).To(BeZero(), "nothing written to the OLH head")
				settle(s)
				_, ok := instanceEntry(instance)
				Expect(ok).To(BeTrue(), "the version's record")
				if instance == "" {
					Expect(olhHead().Data).To(Equal([]byte("null-body")), "the null data")
					return
				}
				Expect(versionHead(instance)).NotTo(BeNil(), "the version's head")
			},
			Entry("the null data, on squid", cephtest.On(denc.Squid), denc.Squid, "", false),
			Entry("the null data, on tentacle", cephtest.On(denc.Tentacle), denc.Tentacle, "", false),
			Entry("the null data, its head carrying no ETag either, on squid", cephtest.On(denc.Squid), denc.Squid, "", true),
			Entry("the null data, its head carrying no ETag either, on tentacle", cephtest.On(denc.Tentacle), denc.Tentacle, "", true),
			Entry("a named version, on squid", cephtest.On(denc.Squid), denc.Squid, "v1", false),
			Entry("a named version, on tentacle", cephtest.On(denc.Tentacle), denc.Tentacle, "v1", false),
		)
	})

	// With no other writer refusing its link, a relist has no bound in time:
	// the cap is on its retries, and its clock starts at the first try a
	// writer's change loses. Each read and write from the refused replay's
	// trim on takes longer here than the whole cap, as a call does that waits
	// for the gateway's in-flight budget or for a reshard, and the version is
	// listed again all the same, on each of the relist's paths.
	Describe("a relist no other writer refuses", func() {
		type slowRelist struct {
			instance string
			first    func(*radosclient.WriteOp) bool
			atTrim   func()
			listed   []string
			check    func()
		}

		DescribeTable("lists the refused version again however slow its reads and writes are",
			func(ctx SpecContext, arrange func(ctx context.Context) slowRelist) {
				const limit, slow = 2 * time.Millisecond, 5 * time.Millisecond
				driver.SetRelistCapForTest(s, limit)
				logs := &syncBuffer{}
				DeferCleanup(driver.CaptureLog(logs))
				r := arrange(ctx)
				expect := head(ctx, r.instance)
				at(r.first, 1, func() { attrWrite(ctx, r.instance) })
				var stop func()
				at(calls("bucket_trim_olh_log"), 1, func() {
					if r.atTrim != nil {
						r.atTrim()
					}
					stop = c.Before(just(func() { time.Sleep(slow) }))
				})
				_, err := del(ctx, r.instance, op.DeleteParams{Expect: expect})
				stop()
				concurrent(err)
				settle(s)
				Expect(logs.String()).NotTo(ContainSubstring("it stays unlisted"), "the relist's end, as logged")
				Expect(listed()).To(Equal(r.listed), "the versions listed")
				r.check()
			},
			Entry("a named version, current again at epoch 0", func(ctx context.Context) slowRelist {
				put(ctx, "v1")
				put(ctx, "v2")
				return slowRelist{instance: "v2", first: calls("bucket_unlink_instance"), listed: []string{"v2", "v1"}, check: func() { settledOn(ctx, "v2") }}
			}),
			Entry("a named version, below a newer one at its own epoch", func(ctx context.Context) slowRelist {
				put(ctx, "v1")
				put(ctx, "v2")
				return slowRelist{instance: "v1", first: calls("bucket_unlink_instance"), listed: []string{"v2", "v1"}, check: func() { settledOn(ctx, "v2") }}
			}),
			// The relist's rounds wait on the pending attr of a writer that
			// stopped after its init: a wait is no lost try, so it starts no
			// clock either.
			Entry("a named version whose rounds first wait on another writer's pending modification", func(ctx context.Context) slowRelist {
				put(ctx, "v1")
				put(ctx, "v2")
				rw := newRGWWriter(c, s, rec, cephlink.Release(), "dead")
				rw.ReadHead(ctx)
				Expect(rw.Init(ctx)).To(BeTrue(), "a writer that stops after its init")
				stuck := pending()
				return slowRelist{instance: "v2", first: calls("bucket_unlink_instance"), listed: []string{"v2", "v1"}, check: func() {
					Expect(currents()).To(Equal([]string{"v2"}))
					Expect(olhInfo().Target.Key.Instance).To(Equal("v2"))
					Expect(pending()).To(Equal(stuck), "the stopped writer's pending attr alone stays")
				}}
			}),
			Entry("the null version, current again at epoch 0", func(ctx context.Context) slowRelist {
				put(ctx, "v1")
				suspend()
				nullPut(ctx, "tag-old", "old")
				return slowRelist{first: calls("bucket_link_olh"), listed: []string{"", "v1"}, check: func() { settledOn(ctx, "") }}
			}),
			Entry("the null version, below a newer one at its own epoch", func(ctx context.Context) slowRelist {
				put(ctx, "v1")
				suspend()
				nullPut(ctx, "tag-old", "old")
				return slowRelist{first: calls("bucket_link_olh"), atTrim: func() { put(ctx, "v3") }, listed: []string{"v3", "", "v1"}, check: func() { settledOn(ctx, "v3") }}
			}),
		)
	})

	// Two guarded deletes of one key, each refused because an attr write moved
	// its version's write tag after its unlink or its null marker's link, so
	// that each relist runs while the other version is still out of the
	// listing.
	Describe("two refused deletes of one key", func() {
		// reads checks a GET of the key reads version instance.
		reads := func(ctx context.Context, instance string) {
			GinkgoHelper()
			st, err := s.StatObject(ctx, rec, version(""))
			Expect(err).NotTo(HaveOccurred())
			Expect([]any{st.Exists, st.Key.Instance}).To(Equal([]any{true, instance}), "a GET of the key")
		}
		// stored checks each of instances has its head and its instance entry.
		stored := func(instances ...string) {
			GinkgoHelper()
			for _, v := range instances {
				Expect(versionHead(v)).NotTo(BeNil(), "%s's head", v)
				_, ok := instanceEntry(v)
				Expect(ok).To(BeTrue(), "%s's instance entry", v)
			}
		}
		// olderNull is k's null data on a suspended bucket, then v1 over it.
		olderNull := func(ctx context.Context) {
			GinkgoHelper()
			suspend()
			nullPut(ctx, "tag-old", "old")
			rec.Info.Flags &^= meta.BucketVersionsSuspended
			put(ctx, "v1")
			suspend()
		}
		// nullDataKept checks the null data is stored and listed, non-current,
		// and the refused delete's null marker gone, the null data's link
		// having taken its entries.
		nullDataKept := func() {
			GinkgoHelper()
			Expect(olhHead().Data).To(Equal([]byte("old")), "the null data, in the OLH head")
			_, ok := instanceEntry("")
			Expect(ok).To(BeTrue(), "the null data's instance entry")
			Expect(listEntry("").Flags).To(Equal(rgwcls.FlagVer), "the null data, non-current")
			Expect(nullMarker()).To(BeFalse(), "no null delete marker")
		}

		// The outer delete unlinks first; once its refused replay has trimmed,
		// the inner one runs whole, its unlink, its refused replay and its
		// relist, before the outer delete's relist reads the listing.
		DescribeTable("keep the newer of two named versions current",
			func(ctx SpecContext, r denc.Release, outer, inner string) {
				open(ctx, r)
				put(ctx, "v1")
				put(ctx, "v2")
				put(ctx, "v3")
				eOuter, eInner := head(ctx, outer), head(ctx, inner)
				var innerErr error
				at(calls("bucket_unlink_instance"), 1, func() { attrWrite(ctx, outer) })
				at(calls("bucket_trim_olh_log"), 1, func() {
					at(calls("bucket_unlink_instance"), 1, func() { attrWrite(ctx, inner) })
					_, innerErr = del(ctx, inner, op.DeleteParams{Expect: eInner})
				})
				_, err := del(ctx, outer, op.DeleteParams{Expect: eOuter})
				concurrent(err)
				concurrent(innerErr)
				settle(s)
				stored("v1", "v2", "v3")
				Expect(listed()).To(Equal([]string{"v3", "v2", "v1"}))
				settledOn(ctx, "v3")
				reads(ctx, "v3")
			},
			Entry("v2's relist linking before v3's reads the listing, on squid", cephtest.On(denc.Squid), denc.Squid, "v3", "v2"),
			Entry("v2's relist linking before v3's reads the listing, on tentacle", cephtest.On(denc.Tentacle), denc.Tentacle, "v3", "v2"),
			Entry("v3's relist first, on squid", cephtest.On(denc.Squid), denc.Squid, "v2", "v3"),
			Entry("v3's relist first, on tentacle", cephtest.On(denc.Tentacle), denc.Tentacle, "v2", "v3"),
		)

		DescribeTable("keep v1 current over the older null data",
			func(ctx SpecContext, r denc.Release, nullFirst bool) {
				open(ctx, r)
				olderNull(ctx)
				eNull, e1 := head(ctx, ""), head(ctx, "v1")
				var errNull, err1 error
				deleteNull := func() {
					at(calls("bucket_link_olh"), 1, func() { attrWrite(ctx, "") })
					_, errNull = del(ctx, "", op.DeleteParams{Expect: eNull})
				}
				deleteV1 := func() {
					at(calls("bucket_unlink_instance"), 1, func() { attrWrite(ctx, "v1") })
					_, err1 = del(ctx, "v1", op.DeleteParams{Expect: e1})
				}
				// The inner delete runs whole once the outer one's refused
				// replay has trimmed, so the inner relist runs first.
				outer, inner := deleteNull, deleteV1
				if nullFirst {
					outer, inner = deleteV1, deleteNull
				}
				at(calls("bucket_trim_olh_log"), 1, inner)
				outer()
				concurrent(errNull)
				concurrent(err1)
				settle(s)
				stored("v1")
				nullDataKept()
				Expect(listed()).To(Equal([]string{"v1", ""}))
				settledOn(ctx, "v1")
				reads(ctx, "v1")
			},
			Entry("the null marker's link and v1's unlink before either relist, the null relist linking first, on squid", cephtest.On(denc.Squid), denc.Squid, true),
			Entry("the null marker's link and v1's unlink before either relist, the null relist linking first, on tentacle", cephtest.On(denc.Tentacle), denc.Tentacle, true),
			Entry("v1's relist first, on squid", cephtest.On(denc.Squid), denc.Squid, false),
			Entry("v1's relist first, on tentacle", cephtest.On(denc.Tentacle), denc.Tentacle, false),
		)

		// refusedAlone is a guarded delete of version instance refused for an
		// attr write after its unlink, whose relist ends before it links, as it
		// does when its gateway stops after its refused replay's trim: here its
		// backstop passes at once. The version is left stored, unlisted and
		// recorded.
		refusedAlone := func(ctx context.Context, instance string) {
			GinkgoHelper()
			expect := head(ctx, instance)
			at(calls("bucket_unlink_instance"), 1, func() { attrWrite(ctx, instance) })
			driver.SetRelistBackstopForTest(s, time.Nanosecond)
			_, err := del(ctx, instance, op.DeleteParams{Expect: expect})
			concurrent(err)
			driver.SetRelistBackstopForTest(s, 0)
			settle(s)
			Expect(listed()).NotTo(ContainElement(instance), "%s, unlisted", instance)
			Expect(records()).To(ContainElement(recordOf(instance)), "%s, recorded", instance)
		}

		// v3's delete is refused and its relist never links; later, alone, a
		// guarded delete of v2 is refused. v2's relist lists v3 again first, as
		// a reader of v3's record would, then lists v2 below it: the key reads
		// v3, the version current before either delete.
		DescribeTable("list a newer version an earlier refusal left unlisted before a later refused delete lists its own below it",
			func(ctx SpecContext, r denc.Release) {
				open(ctx, r)
				put(ctx, "v1")
				put(ctx, "v2")
				put(ctx, "v3")
				refusedAlone(ctx, "v3")
				Expect(listed()).To(Equal([]string{"v2", "v1"}), "v2 current, promoted by v3's unlink")
				e2 := head(ctx, "v2")
				at(calls("bucket_unlink_instance"), 1, func() { attrWrite(ctx, "v2") })
				_, err := del(ctx, "v2", op.DeleteParams{Expect: e2})
				concurrent(err)
				settle(s)
				stored("v1", "v2", "v3")
				Expect(listed()).To(Equal([]string{"v3", "v2", "v1"}))
				settledOn(ctx, "v3")
				reads(ctx, "v3")
				Expect(records()).NotTo(ContainElement(recordOf("v3")), "v3's record, taken once v3 was listed")
			},
			Entry("on squid", cephtest.On(denc.Squid), denc.Squid),
			Entry("on tentacle", cephtest.On(denc.Tentacle), denc.Tentacle),
		)

		// Once v2's relist has listed v3 and gone below it, a client deletes
		// v3 by its id: v3's unlink makes v2, the next listed, current.
		DescribeTable("leave the newest listed version current when a client deletes by its id the held version a relist listed",
			func(ctx SpecContext, r denc.Release) {
				open(ctx, r)
				put(ctx, "v1")
				put(ctx, "v2")
				put(ctx, "v3")
				e2, e3 := head(ctx, "v2"), head(ctx, "v3")
				var err2, errPlain error
				at(calls("bucket_unlink_instance"), 1, func() { attrWrite(ctx, "v3") })
				at(calls("bucket_trim_olh_log"), 1, func() {
					at(calls("bucket_unlink_instance"), 1, func() { attrWrite(ctx, "v2") })
					_, err2 = del(ctx, "v2", op.DeleteParams{Expect: e2})
					_, errPlain = del(ctx, "v3", op.DeleteParams{})
				})
				_, err3 := del(ctx, "v3", op.DeleteParams{Expect: e3})
				concurrent(err3)
				concurrent(err2)
				Expect(errPlain).NotTo(HaveOccurred(), "the delete of v3 by its id")
				settle(s)
				Expect(versionHead("v3")).To(BeNil(), "v3, removed")
				stored("v1", "v2")
				Expect(listed()).To(Equal([]string{"v2", "v1"}))
				settledOn(ctx, "v2")
				reads(ctx, "v2")
			},
			Entry("on squid", cephtest.On(denc.Squid), denc.Squid),
			Entry("on tentacle", cephtest.On(denc.Tentacle), denc.Tentacle),
		)

		// holdOff is a legal hold OFF written on version instance.
		holdOff := func(ctx context.Context, instance string) {
			GinkgoHelper()
			off := objectlock.EncodeLegalHold(meta.ObjectLegalHold{Status: "OFF"})
			Expect(s.SetObjectAttrs(ctx, head(ctx, instance), map[string][]byte{meta.AttrObjectLegalHold: off}, nil)).To(Succeed())
			settle(s)
		}

		// v3 is under a legal hold, unlinked by a writer with no Expect whose
		// replay never ran, and kept by another reader's replay, which records
		// it as lock-kept: its writer's check may still remove it. v2's refused
		// relist leaves it unlisted and links v2 at epoch 0, as the key read v2
		// before.
		DescribeTable("not list again a version another writer's replay kept for its lock, and link its own at epoch 0",
			func(ctx SpecContext, r denc.Release) {
				open(ctx, r)
				put(ctx, "v1")
				put(ctx, "v2")
				put(ctx, "v3")
				holdWrite(ctx, "v3")
				Expect(s.UnlinkObjInstanceForTest(ctx, rec, version("v3"), driver.OLHUnlink{SkipUpdate: true})).To(Succeed())
				Expect(s.UpdateOLHForTest(ctx, rec, head(ctx, ""))).To(Succeed(), "another reader's replay keeps v3 for its hold")
				settle(s)
				Expect(records()).To(ContainElement(recordOf("v3")))
				Expect(listed()).To(Equal([]string{"v2", "v1"}))
				e2 := head(ctx, "v2")
				at(calls("bucket_unlink_instance"), 1, func() { attrWrite(ctx, "v2") })
				_, err := del(ctx, "v2", op.DeleteParams{Expect: e2})
				concurrent(err)
				settle(s)
				stored("v1", "v2", "v3")
				Expect(listed()).To(Equal([]string{"v2", "v1"}), "v3, kept for its lock, left unlisted")
				settledOn(ctx, "v2")
				Expect(records()).To(ContainElement(recordOf("v3")), "v3's record, for its writer's check or a later reader")
			},
			Entry("on squid", cephtest.On(denc.Squid), denc.Squid),
			Entry("on tentacle", cephtest.On(denc.Tentacle), denc.Tentacle),
		)

		// A delete with no Expect unlinks v3; within its unlink-to-check gap a
		// legal hold on v3 goes on, a reader's replay keeps v3 for it and
		// records it as lock-kept, the hold goes off, v2's guarded delete is
		// refused and relists, and the hold goes on again. The relist does not
		// list v3, whose lock no longer holds when it reads it, so the
		// delete's check finds v3 unlisted, its lock holding, and removes it,
		// as it does at main: the delete is answered 204 with v3 gone.
		DescribeTable("leave a version another writer's replay kept for its lock to that writer's check, its hold having gone off and on",
			func(ctx SpecContext, r denc.Release) {
				open(ctx, r)
				put(ctx, "v1")
				put(ctx, "v2")
				put(ctx, "v3")
				e2 := head(ctx, "v2")
				var err2 error
				at(calls("bucket_unlink_instance"), 1, func() {
					holdWrite(ctx, "v3")
					Expect(s.UpdateOLHForTest(ctx, rec, head(ctx, ""))).To(Succeed(), "a reader's replay keeps v3 for its hold")
					settle(s)
					Expect(records()).To(ContainElement(recordOf("v3")))
					holdOff(ctx, "v3")
					at(calls("bucket_unlink_instance"), 1, func() { attrWrite(ctx, "v2") })
					_, err2 = del(ctx, "v2", op.DeleteParams{Expect: e2})
					holdWrite(ctx, "v3")
				})
				_, err := del(ctx, "v3", op.DeleteParams{LockDecided: true})
				Expect(err).NotTo(HaveOccurred(), "the delete of v3 with no Expect")
				concurrent(err2)
				settle(s)
				Expect(versionHead("v3")).To(BeNil(), "v3, removed by its delete's check")
				_, ok := instanceEntry("v3")
				Expect(ok).To(BeFalse(), "v3's instance entry, removed")
				stored("v1", "v2")
				Expect(listed()).To(Equal([]string{"v2", "v1"}))
				settledOn(ctx, "v2")
			},
			Entry("on squid", cephtest.On(denc.Squid), denc.Squid),
			Entry("on tentacle", cephtest.On(denc.Tentacle), denc.Tentacle),
		)

		// v3's guarded delete is refused for a legal hold written after its
		// check, its own replay recording v3 as refused, locked. v2's refused
		// relist, running first, lists v3 again, whatever its lock, and v2
		// below it.
		DescribeTable("list first a newer version its own delete was refused for, though a legal hold written since holds it",
			func(ctx SpecContext, r denc.Release) {
				open(ctx, r)
				put(ctx, "v1")
				put(ctx, "v2")
				put(ctx, "v3")
				e2, e3 := head(ctx, "v2"), head(ctx, "v3")
				var err2 error
				at(calls("bucket_unlink_instance"), 1, func() { holdWrite(ctx, "v3") })
				at(calls("bucket_trim_olh_log"), 1, func() {
					at(calls("bucket_unlink_instance"), 1, func() { attrWrite(ctx, "v2") })
					_, err2 = del(ctx, "v2", op.DeleteParams{Expect: e2})
				})
				_, err3 := del(ctx, "v3", op.DeleteParams{Expect: e3})
				concurrent(err3)
				concurrent(err2)
				settle(s)
				stored("v1", "v2", "v3")
				Expect(versionHead("v3").Xattrs).To(HaveKey(meta.AttrObjectLegalHold), "v3's hold")
				Expect(listed()).To(Equal([]string{"v3", "v2", "v1"}))
				settledOn(ctx, "v3")
				reads(ctx, "v3")
			},
			Entry("on squid", cephtest.On(denc.Squid), denc.Squid),
			Entry("on tentacle", cephtest.On(denc.Tentacle), denc.Tentacle),
		)

		// v3's refused record is rewritten as a gateway that named no removals
		// in its records wrote it, with a reason or without: it counts as a
		// removal still pending, and v2's refused relist links v2 at epoch 0,
		// leaving v3 unlisted.
		DescribeTable("take a record that names no removals as one naming a pending removal",
			func(ctx SpecContext, r denc.Release, value string) {
				open(ctx, r)
				put(ctx, "v1")
				put(ctx, "v2")
				put(ctx, "v3")
				refusedAlone(ctx, "v3")
				old := fmt.Sprintf(value, now().Format(time.RFC3339Nano))
				Expect(s.WriteUnlistedRecordForTest(ctx, rec, version("v3"), []byte(old))).To(Succeed())
				rm, ok := s.UnlistedRemovalsForTest(ctx, rec, version("v3"))
				Expect(ok).To(BeTrue())
				Expect(rm).To(Equal(map[string]string{driver.UnknownRemoval: driver.RemovalPending}), "one pending removal of a writer no tag names")
				e2 := head(ctx, "v2")
				at(calls("bucket_unlink_instance"), 1, func() { attrWrite(ctx, "v2") })
				_, err := del(ctx, "v2", op.DeleteParams{Expect: e2})
				concurrent(err)
				settle(s)
				stored("v1", "v2", "v3")
				Expect(listed()).To(Equal([]string{"v2", "v1"}), "v3 left unlisted")
				settledOn(ctx, "v2")
				Expect(records()).To(ContainElement(recordOf("v3")))
			},
			Entry("no reason, on squid", cephtest.On(denc.Squid), denc.Squid, `{"time":%q}`),
			Entry("no reason, on tentacle", cephtest.On(denc.Tentacle), denc.Tentacle, `{"time":%q}`),
			Entry("a reason of refused, on squid", cephtest.On(denc.Squid), denc.Squid, `{"time":%q,"reason":"refused"}`),
			Entry("a reason of refused, on tentacle", cephtest.On(denc.Tentacle), denc.Tentacle, `{"time":%q,"reason":"refused"}`),
		)

		// Each replay's record is merged into the version's, by its writer's
		// op tag: a removal recorded refused stays so when another replay
		// keeps it for its lock, and a refusal of another writer's removal
		// leaves the one pending pending.
		DescribeTable("merge each removal into the version's record",
			func(ctx SpecContext, r denc.Release) {
				open(ctx, r)
				v3 := version("v3")
				Expect(s.RecordRemovalForTest(ctx, rec, v3, "go-w", driver.RemovalRefused)).To(Succeed())
				Expect(s.RecordRemovalForTest(ctx, rec, v3, "go-w", driver.RemovalPending)).To(Succeed())
				Expect(s.RecordRemovalForTest(ctx, rec, v3, "go-p", driver.RemovalPending)).To(Succeed())
				Expect(s.RecordRemovalForTest(ctx, rec, v3, "go-q", driver.RemovalRefused)).To(Succeed())
				Expect(s.RecordRemovalForTest(ctx, rec, v3, "go-q", driver.RemovalPending)).To(Succeed())
				rm, ok := s.UnlistedRemovalsForTest(ctx, rec, v3)
				Expect(ok).To(BeTrue())
				Expect(rm).To(Equal(map[string]string{
					"go-w": driver.RemovalRefused, "go-p": driver.RemovalPending, "go-q": driver.RemovalRefused,
				}))
				Expect(s.RecordRemovalForTest(ctx, rec, v3, "go-p", driver.RemovalRefused)).To(Succeed())
				rm, _ = s.UnlistedRemovalsForTest(ctx, rec, v3)
				Expect(rm).To(HaveKeyWithValue("go-p", driver.RemovalRefused), "its own writer's refusal is final")
			},
			Entry("on squid", cephtest.On(denc.Squid), denc.Squid),
			Entry("on tentacle", cephtest.On(denc.Tentacle), denc.Tentacle),
		)

		// v3 is under a legal hold, unlinked by a writer with no Expect whose
		// replay never ran. Twelve readers' replays of that log entry each keep
		// v3 for its hold and reach their record of it together, the record
		// writes held until all twelve arrive. The first records the removal;
		// each other's compare refuses, and its merge then finds the removal
		// recorded as it would record it and writes nothing, so none runs out
		// of tries.
		DescribeTable("write a record once when replays of one logged removal record it at once",
			func(ctx SpecContext, r denc.Release) {
				const replays = 12
				open(ctx, r)
				put(ctx, "v1")
				put(ctx, "v2")
				put(ctx, "v3")
				holdWrite(ctx, "v3")
				Expect(s.UnlinkObjInstanceForTest(ctx, rec, version("v3"), driver.OLHUnlink{SkipUpdate: true})).To(Succeed())
				heads := make([]*op.ObjectState, replays)
				for i := range heads {
					heads[i] = head(ctx, "")
				}
				isRecord := recordWrite("v3")
				var arrived, landed atomic.Int32
				all := make(chan struct{})
				together := writes(isRecord).Every().Before(just(func() {
					if n := arrived.Add(1); n == replays {
						close(all)
					} else if n < replays {
						select {
						case <-all:
						case <-time.After(10 * time.Second):
						}
					}
				})).After(func(_ context.Context, o cephtap.Op) {
					if o.Err == nil {
						landed.Add(1)
					}
				}).Send()
				errs := make([]error, replays)
				var wg sync.WaitGroup
				for i := range replays {
					wg.Go(func() {
						defer GinkgoRecover()
						errs[i] = s.UpdateOLHForTest(ctx, rec, heads[i])
					})
				}
				wg.Wait()
				together.Disarm()
				settle(s)
				Expect(arrived.Load()).To(BeNumerically(">=", replays), "every replay reached its record")
				for i, err := range errs {
					Expect(err).NotTo(HaveOccurred(), "replay %d", i)
				}
				Expect(landed.Load()).To(BeEquivalentTo(1), "the record written once")
				rm, ok := s.UnlistedRemovalsForTest(ctx, rec, version("v3"))
				Expect(ok).To(BeTrue())
				Expect(rm).To(ConsistOf(driver.RemovalPending))
				stored("v1", "v2", "v3")
				Expect(listed()).To(Equal([]string{"v2", "v1"}), "v3, kept for its hold, unlisted")
				settledOn(ctx, "v2")
			},
			Entry("on squid", cephtest.On(denc.Squid), denc.Squid),
			Entry("on tentacle", cephtest.On(denc.Tentacle), denc.Tentacle),
		)

		// A delete with no Expect unlinks v3, and its replay waits. A guarded
		// delete of v3 unlinks it too and is refused, a legal hold or an attr
		// write having moved v3's write tag after its check, and its relist
		// ends before it links. One replay keeps the first delete's removal
		// for the hold and the guarded delete's own replay refuses its own:
		// the guarded delete's replay both, or a reader's replay first. v2's
		// refused relist leaves v3 unlisted, its record naming a removal still
		// pending, and links v2 at epoch 0; the first delete's check then
		// removes v3 and takes its removal out of the record.
		DescribeTable("leave a version to the check of a delete whose removal a replay kept, though another delete's removal of it was refused",
			func(ctx SpecContext, r denc.Release, readerFirst bool) {
				open(ctx, r)
				put(ctx, "v1")
				put(ctx, "v2")
				put(ctx, "v3")
				var errW, err2 error
				at(calls("bucket_unlink_instance"), 1, func() {
					if readerFirst {
						holdWrite(ctx, "v3")
						Expect(s.UpdateOLHForTest(ctx, rec, head(ctx, ""))).To(Succeed(), "a reader's replay keeps v3 for its hold")
						settle(s)
					}
					e3 := head(ctx, "v3")
					at(calls("bucket_unlink_instance"), 1, func() {
						if readerFirst {
							attrWrite(ctx, "v3")
							return
						}
						holdWrite(ctx, "v3")
					})
					driver.SetRelistBackstopForTest(s, time.Nanosecond)
					_, errW = del(ctx, "v3", op.DeleteParams{Expect: e3, LockDecided: true})
					driver.SetRelistBackstopForTest(s, 0)
					settle(s)
					rm, ok := s.UnlistedRemovalsForTest(ctx, rec, version("v3"))
					Expect(ok).To(BeTrue())
					Expect(rm).To(ConsistOf(driver.RemovalPending, driver.RemovalRefused), "one removal of v3 kept, the other refused")
					e2 := head(ctx, "v2")
					at(calls("bucket_unlink_instance"), 1, func() { attrWrite(ctx, "v2") })
					_, err2 = del(ctx, "v2", op.DeleteParams{Expect: e2})
					Expect(listed()).To(Equal([]string{"v2", "v1"}), "v3, its removal pending, left unlisted")
				})
				_, err := del(ctx, "v3", op.DeleteParams{LockDecided: true})
				Expect(err).NotTo(HaveOccurred(), "the delete of v3 with no Expect")
				concurrent(errW)
				concurrent(err2)
				settle(s)
				Expect(versionHead("v3")).To(BeNil(), "v3, removed by the first delete's check")
				_, ok := instanceEntry("v3")
				Expect(ok).To(BeFalse(), "v3's instance entry, removed")
				stored("v1", "v2")
				Expect(listed()).To(Equal([]string{"v2", "v1"}))
				settledOn(ctx, "v2")
				rm, _ := s.UnlistedRemovalsForTest(ctx, rec, version("v3"))
				Expect(rm).To(ConsistOf(driver.RemovalRefused), "the first delete's removal, taken out by its check")
			},
			Entry("one replay keeping one removal and refusing the other, on squid", cephtest.On(denc.Squid), denc.Squid, false),
			Entry("one replay keeping one removal and refusing the other, on tentacle", cephtest.On(denc.Tentacle), denc.Tentacle, false),
			Entry("a reader's replay keeping the first removal, on squid", cephtest.On(denc.Squid), denc.Squid, true),
			Entry("a reader's replay keeping the first removal, on tentacle", cephtest.On(denc.Tentacle), denc.Tentacle, true),
		)

		// A delete with no Expect unlinks v3, and its replay waits; a guarded
		// delete of v3 unlinks it too, and a legal hold goes on. The guarded
		// delete's replay keeps the first delete's removal for the hold and
		// refuses its own, and its relist lists v3 again. The first delete's
		// check finds v3 listed and its record naming that delete's removal:
		// no replay removed v3 for it, and v3 is still stored. It is held to
		// no state, so it begins again and removes v3.
		DescribeTable("begin a delete again whose removal a replay kept for its lock and a relist listed again",
			func(ctx SpecContext, r denc.Release) {
				open(ctx, r)
				put(ctx, "v1")
				put(ctx, "v2")
				put(ctx, "v3")
				var errW error
				at(calls("bucket_unlink_instance"), 1, func() {
					e3 := head(ctx, "v3")
					at(calls("bucket_unlink_instance"), 1, func() { holdWrite(ctx, "v3") })
					_, errW = del(ctx, "v3", op.DeleteParams{Expect: e3})
					settle(s)
					rm, ok := s.UnlistedRemovalsForTest(ctx, rec, version("v3"))
					Expect(ok).To(BeTrue())
					Expect(rm).To(ConsistOf(driver.RemovalPending, driver.RemovalRefused), "the first delete's removal kept, the guarded one's refused")
				})
				_, err := del(ctx, "v3", op.DeleteParams{Again: permitted})
				Expect(err).NotTo(HaveOccurred())
				concurrent(errW)
				settle(s)
				stored("v1", "v2")
				Expect(listed()).To(Equal([]string{"v2", "v1"}))
				settledOn(ctx, "v2")
				reads(ctx, "v2")
			},
			Entry("on squid", cephtest.On(denc.Squid), denc.Squid),
			Entry("on tentacle", cephtest.On(denc.Tentacle), denc.Tentacle),
		)

		// v3's guarded delete is refused for a legal hold written after its
		// unlink. Once its replay has recorded the refusal, before its head
		// op, another replay meets the same log entry and keeps the removal
		// for the hold: a reader's, or that of v2's guarded delete, refused
		// too. The record still names v3's removal refused, so v2's relist
		// lists v3 first, and v2 below it.
		DescribeTable("keep a refused removal refused when another replay keeps it for its lock",
			func(ctx SpecContext, r denc.Release, reader bool) {
				open(ctx, r)
				put(ctx, "v1")
				put(ctx, "v2")
				put(ctx, "v3")
				e2, e3 := head(ctx, "v2"), head(ctx, "v3")
				var err2 error
				delete2 := func() {
					at(calls("bucket_unlink_instance"), 1, func() { attrWrite(ctx, "v2") })
					_, err2 = del(ctx, "v2", op.DeleteParams{Expect: e2})
				}
				at(calls("bucket_unlink_instance"), 1, func() { holdWrite(ctx, "v3") })
				at(recordWrite("v3"), 1, func() {
					if !reader {
						delete2()
						return
					}
					Expect(s.UpdateOLHForTest(ctx, rec, head(ctx, ""))).To(Succeed(), "a reader's replay keeps v3 for its hold")
					rm, ok := s.UnlistedRemovalsForTest(ctx, rec, version("v3"))
					Expect(ok).To(BeTrue())
					Expect(rm).To(ConsistOf(driver.RemovalRefused), "v3's removal, still refused")
				})
				if reader {
					driver.SetRelistBackstopForTest(s, time.Nanosecond)
				}
				_, err3 := del(ctx, "v3", op.DeleteParams{Expect: e3})
				driver.SetRelistBackstopForTest(s, 0)
				concurrent(err3)
				settle(s)
				if reader {
					delete2()
				}
				concurrent(err2)
				settle(s)
				stored("v1", "v2", "v3")
				Expect(listed()).To(Equal([]string{"v3", "v2", "v1"}))
				settledOn(ctx, "v3")
				reads(ctx, "v3")
			},
			Entry("a reader's replay, on squid", cephtest.On(denc.Squid), denc.Squid, true),
			Entry("a reader's replay, on tentacle", cephtest.On(denc.Tentacle), denc.Tentacle, true),
			Entry("the replay of v2's refused delete, on squid", cephtest.On(denc.Squid), denc.Squid, false),
			Entry("the replay of v2's refused delete, on tentacle", cephtest.On(denc.Tentacle), denc.Tentacle, false),
		)

		// v3's guarded delete is refused for a legal hold written after its
		// unlink: its replay's first pass refuses its removal and records it
		// refused before its head op. Before that head op lands, v2's guarded
		// delete runs whole: its replay keeps v3's removal for the hold, the
		// record still naming it refused, refuses its own and trims, and its
		// relist lists v3 first, taking v3's record. The hold then goes off.
		// v3's delete's head op has lost, its next pass finds nothing of its
		// own, and its check finds v3 listed, no record naming its removal and
		// no lock: it answers the refusal its first pass met, v3 being still
		// stored, not success.
		DescribeTable("answer the refusal a pass of the delete's replay met once its record is gone and the hold off",
			func(ctx SpecContext, r denc.Release) {
				open(ctx, r)
				put(ctx, "v1")
				put(ctx, "v2")
				put(ctx, "v3")
				e2, e3 := head(ctx, "v2"), head(ctx, "v3")
				var err2 error
				at(calls("bucket_unlink_instance"), 1, func() { holdWrite(ctx, "v3") })
				at(recordWrite("v3"), 1, func() {
					at(calls("bucket_unlink_instance"), 1, func() { attrWrite(ctx, "v2") })
					_, err2 = del(ctx, "v2", op.DeleteParams{Expect: e2})
					Expect(listed()).To(Equal([]string{"v3", "v2", "v1"}), "v2's relist lists v3 first")
					Expect(records()).NotTo(ContainElement(recordOf("v3")), "and takes v3's record")
					holdOff(ctx, "v3")
				})
				_, err3 := del(ctx, "v3", op.DeleteParams{Expect: e3})
				concurrent(err3)
				Expect(err3).To(MatchError(driver.ErrRemovalRefused), "the refusal its first pass met")
				concurrent(err2)
				settle(s)
				stored("v1", "v2", "v3")
				Expect(versionHead("v3").Xattrs[meta.AttrObjectLegalHold]).To(Equal(objectlock.EncodeLegalHold(meta.ObjectLegalHold{Status: "OFF"})), "v3's hold, off")
				Expect(listed()).To(Equal([]string{"v3", "v2", "v1"}))
				settledOn(ctx, "v3")
				reads(ctx, "v3")
			},
			Entry("on squid", cephtest.On(denc.Squid), denc.Squid),
			Entry("on tentacle", cephtest.On(denc.Tentacle), denc.Tentacle),
		)

		// v3's delete is refused and its relist never links, its record naming
		// its removal refused. v2's guarded delete is refused, and its relist
		// lists v3 first; once its claim on v3's record has landed, another
		// replay merges a removal of v3 it kept for a lock. Once v3 is listed,
		// its record loses the refused removal it was listed on and keeps the
		// pending one, for that removal's writer's check.
		DescribeTable("take out of the record of a version listed first only the refused removals it was listed on",
			func(ctx SpecContext, r denc.Release) {
				open(ctx, r)
				put(ctx, "v1")
				put(ctx, "v2")
				put(ctx, "v3")
				refusedAlone(ctx, "v3")
				rm, ok := s.UnlistedRemovalsForTest(ctx, rec, version("v3"))
				Expect(ok).To(BeTrue())
				Expect(rm).To(ConsistOf(driver.RemovalRefused))
				e2 := head(ctx, "v2")
				at(calls("bucket_unlink_instance"), 1, func() { attrWrite(ctx, "v2") })
				at(claimWrite, 1, func() {
					Expect(s.RecordRemovalForTest(ctx, rec, version("v3"), "go-kept", driver.RemovalPending)).To(Succeed(), "another replay keeps a removal of v3 for its lock")
				})
				_, err := del(ctx, "v2", op.DeleteParams{Expect: e2})
				concurrent(err)
				settle(s)
				stored("v1", "v2", "v3")
				Expect(listed()).To(Equal([]string{"v3", "v2", "v1"}))
				settledOn(ctx, "v3")
				rm, ok = s.UnlistedRemovalsForTest(ctx, rec, version("v3"))
				Expect(ok).To(BeTrue(), "v3's record, naming a pending removal")
				Expect(rm).To(Equal(map[string]string{"go-kept": driver.RemovalPending}))
			},
			Entry("on squid", cephtest.On(denc.Squid), denc.Squid),
			Entry("on tentacle", cephtest.On(denc.Tentacle), denc.Tentacle),
		)

		// v3's delete is refused and its relist never links; another replay
		// keeps another writer's removal of v3 for a lock, still pending. A
		// lifecycle pass lists v3 once its record settles: the record loses
		// the refused removal and keeps the pending one, and the prune takes
		// it once it is the settle age old, v3 being listed.
		DescribeTable("keep in the record of a version a lifecycle pass lists again a removal still pending",
			func(ctx SpecContext, r denc.Release) {
				open(ctx, r)
				put(ctx, "v1")
				put(ctx, "v2")
				put(ctx, "v3")
				refusedAlone(ctx, "v3")
				Expect(s.RecordRemovalForTest(ctx, rec, version("v3"), "go-kept", driver.RemovalPending)).To(Succeed())
				clock.Add(int64(driver.UnlistedSettle))
				n, err := s.RelistUnlistedForTest(ctx, rec)
				Expect(err).NotTo(HaveOccurred())
				Expect(n).To(Equal(1))
				settle(s)
				stored("v1", "v2", "v3")
				Expect(listed()).To(Equal([]string{"v3", "v2", "v1"}))
				settledOn(ctx, "v3")
				rm, ok := s.UnlistedRemovalsForTest(ctx, rec, version("v3"))
				Expect(ok).To(BeTrue(), "v3's record, naming a pending removal")
				Expect(rm).To(Equal(map[string]string{"go-kept": driver.RemovalPending}))
				s.PruneUnlistedForTest(ctx, rec, []meta.ObjKey{version("v1")})
				Expect(records()).NotTo(ContainElement(recordOf("v3")), "pruned once the settle age old")
			},
			Entry("on squid", cephtest.On(denc.Squid), denc.Squid),
			Entry("on tentacle", cephtest.On(denc.Tentacle), denc.Tentacle),
		)

		// v3's guarded delete is refused for a legal hold written after its
		// unlink, and a reader's replay keeps its removal for the hold first,
		// recording it pending. The delete's check after its own replay
		// refuses the removal and marks it refused, so v2's later refused
		// relist lists v3 first.
		DescribeTable("list first a newer version whose delete's check refused the removal another replay kept",
			func(ctx SpecContext, r denc.Release) {
				open(ctx, r)
				put(ctx, "v1")
				put(ctx, "v2")
				put(ctx, "v3")
				e3 := head(ctx, "v3")
				at(calls("bucket_unlink_instance"), 1, func() {
					holdWrite(ctx, "v3")
					Expect(s.UpdateOLHForTest(ctx, rec, head(ctx, ""))).To(Succeed(), "a reader's replay keeps v3 for its hold")
					settle(s)
					rm, ok := s.UnlistedRemovalsForTest(ctx, rec, version("v3"))
					Expect(ok).To(BeTrue())
					Expect(rm).To(ConsistOf(driver.RemovalPending), "v3's removal, pending its delete's check")
				})
				driver.SetRelistBackstopForTest(s, time.Nanosecond)
				_, err3 := del(ctx, "v3", op.DeleteParams{Expect: e3})
				driver.SetRelistBackstopForTest(s, 0)
				concurrent(err3)
				settle(s)
				rm, _ := s.UnlistedRemovalsForTest(ctx, rec, version("v3"))
				Expect(rm).To(ConsistOf(driver.RemovalRefused), "marked refused by the delete's check")
				Expect(listed()).To(Equal([]string{"v2", "v1"}), "v3, unlisted")
				e2 := head(ctx, "v2")
				at(calls("bucket_unlink_instance"), 1, func() { attrWrite(ctx, "v2") })
				_, err2 := del(ctx, "v2", op.DeleteParams{Expect: e2})
				concurrent(err2)
				settle(s)
				stored("v1", "v2", "v3")
				Expect(listed()).To(Equal([]string{"v3", "v2", "v1"}))
				settledOn(ctx, "v3")
				reads(ctx, "v3")
			},
			Entry("on squid", cephtest.On(denc.Squid), denc.Squid),
			Entry("on tentacle", cephtest.On(denc.Tentacle), denc.Tentacle),
		)

		// v3 is listed, and its record names a removal still pending: a
		// replay's prune leaves it until it is the settle age old, as that
		// removal's writer's check reads it, then takes it. v2's record, of a
		// listed version with no pending removal, goes at once.
		DescribeTable("prune a listed version's record naming a pending removal only past the settle age",
			func(ctx SpecContext, r denc.Release) {
				open(ctx, r)
				put(ctx, "v1")
				put(ctx, "v2")
				put(ctx, "v3")
				Expect(s.RecordRemovalForTest(ctx, rec, version("v3"), "go-w", driver.RemovalPending)).To(Succeed())
				Expect(s.RecordRemovalForTest(ctx, rec, version("v2"), "go-x", driver.RemovalRefused)).To(Succeed())
				s.PruneUnlistedForTest(ctx, rec, []meta.ObjKey{version("v1")})
				Expect(records()).To(Equal([]string{recordOf("v3")}))
				clock.Add(int64(driver.UnlistedSettle))
				s.PruneUnlistedForTest(ctx, rec, []meta.ObjKey{version("v1")})
				Expect(records()).To(BeEmpty())
			},
			Entry("on squid", cephtest.On(denc.Squid), denc.Squid),
			Entry("on tentacle", cephtest.On(denc.Tentacle), denc.Tentacle),
		)

		// The deletes of v4, v3 and v2 each run whole once the one before has
		// trimmed, so the relists run v2's, v3's, then v4's.
		DescribeTable("keep the newest of three named versions current",
			func(ctx SpecContext, r denc.Release) {
				open(ctx, r)
				for _, v := range []string{"v1", "v2", "v3", "v4"} {
					put(ctx, v)
				}
				exp := map[string]*op.ObjectState{"v2": head(ctx, "v2"), "v3": head(ctx, "v3"), "v4": head(ctx, "v4")}
				errs := map[string]error{}
				var refused func(order []string)
				refused = func(order []string) {
					v := order[0]
					at(calls("bucket_unlink_instance"), 1, func() { attrWrite(ctx, v) })
					if len(order) > 1 {
						at(calls("bucket_trim_olh_log"), 1, func() { refused(order[1:]) })
					}
					_, errs[v] = del(ctx, v, op.DeleteParams{Expect: exp[v]})
				}
				refused([]string{"v4", "v3", "v2"})
				for _, v := range []string{"v2", "v3", "v4"} {
					concurrent(errs[v])
				}
				settle(s)
				stored("v1", "v2", "v3", "v4")
				Expect(listed()).To(Equal([]string{"v4", "v3", "v2", "v1"}))
				settledOn(ctx, "v4")
				reads(ctx, "v4")
			},
			Entry("on squid", cephtest.On(denc.Squid), denc.Squid),
			Entry("on tentacle", cephtest.On(denc.Tentacle), denc.Tentacle),
		)

		// beforeBelowRead arms fn to run once, just before the first later read
		// of the key's OLH entry that follows a read of the listing: a relist
		// that read v3 listed newer and goes below it reads the entry in
		// relistBelow next.
		beforeBelowRead := func(fn func()) {
			GinkgoHelper()
			var listing atomic.Bool
			beforeRead(func(r *radosclient.ReadOp) bool {
				if callsMethod(r.Steps(), "bucket_list") {
					listing.Store(true)
				}
				return listing.Load() && slices.ContainsFunc(r.Steps(), getsOLHEntry)
			}, fn)
		}

		// v2's refused relist reads v3 listed newer and goes below it; a
		// delete of v3 with no Expect lands before its link, its unlink making
		// v1 current. The relist reads the listing again and links v2 at epoch
		// 0, current.
		DescribeTable("read the listing again when the newer version a relist goes below is deleted before its link",
			func(ctx SpecContext, r denc.Release) {
				open(ctx, r)
				put(ctx, "v1")
				put(ctx, "v2")
				put(ctx, "v3")
				e2 := head(ctx, "v2")
				var errPlain error
				at(calls("bucket_unlink_instance"), 1, func() { attrWrite(ctx, "v2") })
				at(calls("bucket_trim_olh_log"), 1, func() {
					beforeBelowRead(func() { _, errPlain = del(ctx, "v3", op.DeleteParams{}) })
				})
				_, err := del(ctx, "v2", op.DeleteParams{Expect: e2})
				concurrent(err)
				Expect(errPlain).NotTo(HaveOccurred(), "the delete of v3 by its id")
				settle(s)
				Expect(versionHead("v3")).To(BeNil(), "v3, removed")
				stored("v1", "v2")
				Expect(listed()).To(Equal([]string{"v2", "v1"}))
				settledOn(ctx, "v2")
				reads(ctx, "v2")
			},
			Entry("on squid", cephtest.On(denc.Squid), denc.Squid),
			Entry("on tentacle", cephtest.On(denc.Tentacle), denc.Tentacle),
		)

		// A delete naming null unlinks the null data and v1's delete unlinks
		// v1, so no null delete marker is current: the null relist lists the
		// null data below v1, held out of the listing, as a named version's
		// relist goes below a newer one.
		DescribeTable("keep v1 current over the older null data a delete naming null unlinked",
			func(ctx SpecContext, r denc.Release, nullFirst bool) {
				open(ctx, r)
				olderNull(ctx)
				eNull, e1 := head(ctx, ""), head(ctx, "v1")
				var errNull, err1 error
				deleteNull := func() {
					at(calls("bucket_unlink_instance"), 1, func() { attrWrite(ctx, "") })
					_, errNull = del(ctx, meta.NullInstance, op.DeleteParams{Expect: eNull})
				}
				deleteV1 := func() {
					at(calls("bucket_unlink_instance"), 1, func() { attrWrite(ctx, "v1") })
					_, err1 = del(ctx, "v1", op.DeleteParams{Expect: e1})
				}
				outer, inner := deleteNull, deleteV1
				if nullFirst {
					outer, inner = deleteV1, deleteNull
				}
				at(calls("bucket_trim_olh_log"), 1, inner)
				outer()
				concurrent(errNull)
				concurrent(err1)
				settle(s)
				stored("v1")
				nullDataKept()
				Expect(listed()).To(Equal([]string{"v1", ""}))
				settledOn(ctx, "v1")
				reads(ctx, "v1")
			},
			Entry("the null relist first, on squid", cephtest.On(denc.Squid), denc.Squid, true),
			Entry("the null relist first, on tentacle", cephtest.On(denc.Tentacle), denc.Tentacle, true),
			Entry("v1's relist first, on squid", cephtest.On(denc.Squid), denc.Squid, false),
			Entry("v1's relist first, on tentacle", cephtest.On(denc.Tentacle), denc.Tentacle, false),
		)

		// unlinkOnly is the unlink of version instance by a writer whose replay
		// has not run, the removal logged, with its pending attr then expired,
		// so that no round waits on that attr. It returns the writer's op tag.
		unlinkOnly := func(ctx context.Context, instance string) string {
			GinkgoHelper()
			was := pending()
			Expect(s.UnlinkObjInstanceForTest(ctx, rec, version(instance), driver.OLHUnlink{SkipUpdate: true})).To(Succeed())
			var opTag string
			for _, p := range pending() {
				if !slices.Contains(was, p) {
					opTag = strings.TrimPrefix(p, meta.AttrOLHPendingPrefix)
				}
			}
			Expect(opTag).NotTo(BeEmpty(), "the unlink's pending attr")
			clock.Add(int64(2 * time.Hour))
			return opTag
		}

		// v3's writer unlinks v3 once v2's refused replay has trimmed, and its
		// replay runs during v2's relist's first wait, refusing the removal for
		// an attr write since: v2's relist then lists v3 again and v2 below it.
		DescribeTable("wait for a newer version's logged removal, and list that version first once its writer's replay refuses the removal",
			func(ctx SpecContext, r denc.Release) {
				open(ctx, r)
				put(ctx, "v1")
				put(ctx, "v2")
				put(ctx, "v3")
				e2, tag3 := head(ctx, "v2"), slices.Clone(head(ctx, "v3").Attrs[meta.AttrIDTag])
				var op3 string
				at(calls("bucket_unlink_instance"), 1, func() { attrWrite(ctx, "v2") })
				at(calls("bucket_trim_olh_log"), 1, func() {
					op3 = unlinkOnly(ctx, "v3")
					attrWrite(ctx, "v3")
				})
				waits := 0
				driver.SetCondSleepForTest(s, func(ctx context.Context, _ time.Duration) error {
					if waits++; waits == 1 {
						refused, err := s.ReplayOLHForTest(ctx, rec, head(ctx, ""), op3, tag3)
						Expect(err).NotTo(HaveOccurred())
						Expect(refused).To(MatchError(driver.ErrRemovalRefused), "v3's writer's replay refuses its removal")
					}
					return nil
				})
				_, err := del(ctx, "v2", op.DeleteParams{Expect: e2})
				concurrent(err)
				Expect(waits).To(Equal(1), "one wait, during which v3's writer's replay ran")
				settle(s)
				Expect(listed()).To(Equal([]string{"v3", "v2", "v1"}), "v3 listed again first, v2 below it")
				Expect(s.RunRelistForTest(ctx, rec, version("v3"), olhHead().Xattrs[meta.AttrOLHIDTag])).To(Succeed(), "v3's writer's relist, which finds it listed")
				settle(s)
				stored("v1", "v2", "v3")
				Expect(listed()).To(Equal([]string{"v3", "v2", "v1"}))
				settledOn(ctx, "v3")
			},
			Entry("on squid", cephtest.On(denc.Squid), denc.Squid),
			Entry("on tentacle", cephtest.On(denc.Tentacle), denc.Tentacle),
		)

		// v3 was refused and listed again before, its record left, and a
		// delete with no Expect unlinks it once v2's refused replay has
		// trimmed: the record names a version whose removal is logged, which
		// a reader's replay carries out during the relist's first wait.
		DescribeTable("wait for a newer version's logged removal though an earlier refusal's record names it, and link at epoch 0 once that removal lands",
			func(ctx SpecContext, r denc.Release) {
				open(ctx, r)
				put(ctx, "v1")
				put(ctx, "v2")
				put(ctx, "v3")
				Expect(s.RecordUnlistedForTest(ctx, rec, []meta.ObjKey{version("v3")}, nil)).To(Succeed())
				e2 := head(ctx, "v2")
				at(calls("bucket_unlink_instance"), 1, func() { attrWrite(ctx, "v2") })
				at(calls("bucket_trim_olh_log"), 1, func() { unlinkOnly(ctx, "v3") })
				waits := 0
				driver.SetCondSleepForTest(s, func(ctx context.Context, _ time.Duration) error {
					if waits++; waits == 1 {
						Expect(s.UpdateOLHForTest(ctx, rec, head(ctx, ""))).To(Succeed(), "a reader's replay")
					}
					return nil
				})
				_, err := del(ctx, "v2", op.DeleteParams{Expect: e2})
				concurrent(err)
				Expect(waits).To(Equal(1), "one wait, during which the reader's replay removed v3")
				settle(s)
				Expect(versionHead("v3")).To(BeNil(), "v3, removed")
				Expect(listed()).To(Equal([]string{"v2", "v1"}))
				settledOn(ctx, "v2")
			},
			Entry("on squid", cephtest.On(denc.Squid), denc.Squid),
			Entry("on tentacle", cephtest.On(denc.Tentacle), denc.Tentacle),
		)

		// v3's writer never replays: the relist links past its wait, and its
		// link's replay carries out v3's removal.
		DescribeTable("link at epoch 0 past the wait when no replay carries out a newer version's logged removal",
			func(ctx SpecContext, r denc.Release) {
				open(ctx, r)
				put(ctx, "v1")
				put(ctx, "v2")
				put(ctx, "v3")
				e2 := head(ctx, "v2")
				at(calls("bucket_unlink_instance"), 1, func() { attrWrite(ctx, "v2") })
				at(calls("bucket_trim_olh_log"), 1, func() { unlinkOnly(ctx, "v3") })
				waits := 0
				driver.SetCondSleepForTest(s, func(context.Context, time.Duration) error {
					waits++
					return nil
				})
				_, err := del(ctx, "v2", op.DeleteParams{Expect: e2})
				concurrent(err)
				Expect(waits).To(Equal(driver.OLHCondBackoffs), "the wait on pending modifications, spent on v3's logged removal")
				settle(s)
				Expect(versionHead("v3")).To(BeNil(), "v3, removed by v2's link's replay")
				Expect(listed()).To(Equal([]string{"v2", "v1"}))
				settledOn(ctx, "v2")
			},
			Entry("on squid", cephtest.On(denc.Squid), denc.Squid),
			Entry("on tentacle", cephtest.On(denc.Tentacle), denc.Tentacle),
		)

		// beforeRelinkRead arms fn to run once, just before the first later
		// read of the key's OLH entry that follows a relist's read of the
		// key's records of unlisted versions: a read the relist of the held
		// version makes, after the look for held versions.
		beforeRelinkRead := func(fn func()) {
			GinkgoHelper()
			var records atomic.Bool
			beforeRead(func(r *radosclient.ReadOp) bool {
				if slices.ContainsFunc(r.Steps(), func(st radosclient.Step) bool {
					x, ok := st.(*radosclient.OmapGetValsStep)
					return ok && x.FilterPrefix == "k/"
				}) {
					records.Store(true)
				}
				return records.Load() && slices.ContainsFunc(r.Steps(), getsOLHEntry)
			}, fn)
		}

		// Another replay, which read v1's removal before v1's refused replay
		// trimmed it, removes v1 while the null relist lists it again, as a
		// replay running alongside the own one can: the relist of v1 links
		// nothing, and the null relist's next round, finding v1 gone, makes the
		// null data current.
		DescribeTable("list nothing of a held version another replay removes while the null relist lists it, and make the null data current",
			func(ctx SpecContext, r denc.Release) {
				open(ctx, r)
				olderNull(ctx)
				eNull, e1 := head(ctx, ""), head(ctx, "v1")
				var errNull error
				at(calls("bucket_unlink_instance"), 1, func() { attrWrite(ctx, "v1") })
				at(calls("bucket_trim_olh_log"), 1, func() {
					at(calls("bucket_link_olh"), 1, func() { attrWrite(ctx, "") })
					at(calls("bucket_trim_olh_log"), 1, func() {
						beforeRelinkRead(func() {
							Expect(s.NewOLHIndexForTest(rec, version("v1")).RemoveInstance(ctx, version("v1"), nil)).To(Succeed())
							settle(s)
						})
					})
					_, errNull = del(ctx, "", op.DeleteParams{Expect: eNull})
				})
				_, err1 := del(ctx, "v1", op.DeleteParams{Expect: e1})
				concurrent(err1)
				concurrent(errNull)
				settle(s)
				Expect(versionHead("v1")).To(BeNil(), "v1, removed")
				_, ok := instanceEntry("v1")
				Expect(ok).To(BeFalse(), "v1's instance entry, removed")
				Expect(olhHead().Data).To(Equal([]byte("old")), "the null data, in the OLH head")
				Expect(nullMarker()).To(BeFalse(), "no null delete marker")
				Expect(listed()).To(Equal([]string{""}))
				settledOn(ctx, "")
			},
			Entry("on squid", cephtest.On(denc.Squid), denc.Squid),
			Entry("on tentacle", cephtest.On(denc.Tentacle), denc.Tentacle),
		)

		// v1's relist ends before it links. The null relist makes v1 current
		// again all the same, as nothing goes below a current null marker.
		DescribeTable("keep v1 current over the older null data when v1's relist never runs",
			func(ctx SpecContext, r denc.Release) {
				open(ctx, r)
				olderNull(ctx)
				eNull, e1 := head(ctx, ""), head(ctx, "v1")
				at(calls("bucket_unlink_instance"), 1, func() { attrWrite(ctx, "v1") })
				driver.SetRelistBackstopForTest(s, time.Nanosecond)
				_, err := del(ctx, "v1", op.DeleteParams{Expect: e1})
				concurrent(err)
				driver.SetRelistBackstopForTest(s, 0)
				Expect(listed()).To(Equal([]string{""}), "v1 unlisted, the null data current again, promoted by v1's unlink")
				at(calls("bucket_link_olh"), 1, func() { attrWrite(ctx, "") })
				_, err = del(ctx, "", op.DeleteParams{Expect: eNull})
				concurrent(err)
				settle(s)
				stored("v1")
				nullDataKept()
				Expect(listed()).To(Equal([]string{"v1", ""}))
				settledOn(ctx, "v1")
				reads(ctx, "v1")
			},
			Entry("on squid", cephtest.On(denc.Squid), denc.Squid),
			Entry("on tentacle", cephtest.On(denc.Tentacle), denc.Tentacle),
		)
	})
	Describe("a link of a version whose removal has sent its prepare", func() {
		// removalPrepareOf takes a replay's prepare of x's removal.
		removalPrepareOf := func(x string) func(w *radosclient.WriteOp) bool {
			return func(w *radosclient.WriteOp) bool {
				k, ok := removalPrepareKey(w)
				return ok && k == x
			}
		}
		// completeDelOf takes a DEL completion of version x's index entry.
		completeDelOf := func(x string) func(w *radosclient.WriteOp) bool {
			return func(w *radosclient.WriteOp) bool {
				for _, st := range w.Steps() {
					if e, ok := st.(*radosclient.ExecStep); ok && e.Method == "bucket_complete_op" {
						c := rgwcls.DecodeCompleteOp(denc.NewDecoder(e.In))
						return c.Op == rgwcls.OpDel && c.Key.Instance == x
					}
				}
				return false
			}
		}
		// remover is another request's replay removing version x, which a
		// trim no longer holds: it runs once start is called, and parks once
		// its prepare has landed, before its head removal, or, with
		// atCompletion, before its index completion, until release.
		type remover struct {
			parked   chan struct{}
			done     chan error
			release  func()
			finished func() error
		}
		newRemover := func(ctx context.Context, x string, atCompletion bool) (*remover, func()) {
			r := &remover{parked: make(chan struct{}), done: make(chan error, 1)}
			goOn := make(chan struct{})
			r.release = sync.OnceFunc(func() { close(goOn) })
			atEnd(r.release)
			park := func() {
				close(r.parked)
				<-goOn
			}
			if atCompletion {
				before(completeDelOf(x), 1, park)
			} else {
				at(removalPrepareOf(x), 1, park)
			}
			var got error
			r.finished = sync.OnceValue(func() error {
				r.release()
				select {
				case got = <-r.done:
				case <-time.After(10 * time.Second):
					got = errors.New("the removal never finished")
				}
				return got
			})
			start := func() {
				go func() {
					defer GinkgoRecover()
					r.done <- s.NewOLHIndexForTest(rec, version(x)).RemoveInstance(ctx, version(x), nil)
				}()
				Eventually(r.parked).WithTimeout(10*time.Second).Should(BeClosed(), "the other replay's removal, parked")
			}
			return r, start
		}
		// finishOnWait has the first backoff a linker waits after r parked
		// let r finish, and reports how many backoffs were waited since.
		finishOnWait := func(r *remover) func() int {
			var waits atomic.Int32
			driver.SetCondSleepForTest(s, func(context.Context, time.Duration) error {
				select {
				case <-r.parked:
					if waits.Add(1) == 1 {
						Expect(r.finished()).To(Succeed(), "the other replay's removal")
					}
				default:
				}
				return nil
			})
			return func() int { return int(waits.Load()) }
		}
		// countWaits counts the backoffs waited once r parked.
		countWaits := func(r *remover) func() int {
			var waits atomic.Int32
			driver.SetCondSleepForTest(s, func(context.Context, time.Duration) error {
				select {
				case <-r.parked:
					waits.Add(1)
				default:
				}
				return nil
			})
			return func() int { return int(waits.Load()) }
		}
		// pendingDels is the tags of the DELs pending on version x's entry.
		pendingDels := func(x string) []string {
			en, ok := instanceEntry(x)
			if !ok {
				return nil
			}
			var out []string
			for _, p := range en.PendingMap {
				if rgwcls.ModifyOp(p.Info.Op) == rgwcls.OpDel {
					out = append(out, p.Tag)
				}
			}
			return out
		}
		// gone checks version x's head, instance entry and list entry are
		// gone and the OLH does not name x.
		gone := func(x string) {
			GinkgoHelper()
			settle(s)
			Expect(versionHead(x)).To(BeNil(), "%s's head", x)
			_, ok := instanceEntry(x)
			Expect(ok).To(BeFalse(), "%s's instance entry", x)
			Expect(listed()).NotTo(ContainElement(x), "%s's list entry", x)
			Expect(olhInfo().Target.Key.Instance).NotTo(Equal(x), "the OLH names %s", x)
		}
		// refusedDelete is a guarded delete of x whose own replay refuses its
		// removal, an attr write having moved x's write tag after its unlink,
		// with start run once that replay has trimmed the removal, before the
		// relist; its answer is the delete's.
		refusedDelete := func(ctx context.Context, x string, start func()) error {
			expect := head(ctx, x)
			at(calls("bucket_unlink_instance"), 1, func() { attrWrite(ctx, x) })
			at(calls("bucket_trim_olh_log"), 1, start)
			_, err := del(ctx, x, op.DeleteParams{Expect: expect})
			return err
		}
		laterPut := func(ctx context.Context) {
			GinkgoHelper()
			_, err := s.PutObject(ctx, rec, version("v9"), strings.NewReader("data-v9"), op.PutParams{Attrs: attrs, Size: 7, Tag: "tag-v9"})
			Expect(err).NotTo(HaveOccurred(), "a later write of the key links")
			settledOn(ctx, "v9")
		}

		// Another request's replay read the guarded delete's removal of v2
		// before the delete's own replay refused and trimmed it, and has sent
		// its prepare, so the delete's relist finds a DEL pending on v2's
		// instance entry and the log empty. The relist waits, the removal
		// completes, and the relist links nothing: at epoch 0 with nothing
		// newer listed, and below v3 when it is.
		DescribeTable("the relist waits for the removal, then gives way, linking nothing",
			func(ctx SpecContext, r denc.Release, newer, atCompletion bool) {
				open(ctx, r)
				put(ctx, "v1")
				put(ctx, "v2")
				if newer {
					put(ctx, "v3")
				}
				rm, start := newRemover(ctx, "v2", atCompletion)
				waits := finishOnWait(rm)
				err := refusedDelete(ctx, "v2", start)
				concurrent(err)
				Expect(err).To(MatchError(driver.ErrRemovalRefused))
				if atCompletion {
					Expect(waits()).To(BeZero(), "v2's head is gone, so the relist links nothing without a wait")
				} else {
					Expect(waits()).To(BeNumerically(">=", 1), "the relist waited")
				}
				Expect(rm.finished()).To(Succeed())
				gone("v2")
				rmv, _ := s.UnlistedRemovalsForTest(ctx, rec, version("v2"))
				Expect(rmv).To(ConsistOf(driver.RemovalRefused), "the refusing replay's record alone: a give-way to a removal that completed records nothing")
				laterPut(ctx)
			},
			Entry("at epoch 0, the removal parked before its head removal, on squid", cephtest.On(denc.Squid), denc.Squid, false, false),
			Entry("at epoch 0, the removal parked before its head removal, on tentacle", cephtest.On(denc.Tentacle), denc.Tentacle, false, false),
			Entry("at epoch 0, the removal parked before its index completion, on squid", cephtest.On(denc.Squid), denc.Squid, false, true),
			Entry("at epoch 0, the removal parked before its index completion, on tentacle", cephtest.On(denc.Tentacle), denc.Tentacle, false, true),
			Entry("below v3, the removal parked before its head removal, on squid", cephtest.On(denc.Squid), denc.Squid, true, false),
			Entry("below v3, the removal parked before its head removal, on tentacle", cephtest.On(denc.Tentacle), denc.Tentacle, true, false),
			Entry("below v3, the removal parked before its index completion, on squid", cephtest.On(denc.Squid), denc.Squid, true, true),
			Entry("below v3, the removal parked before its index completion, on tentacle", cephtest.On(denc.Tentacle), denc.Tentacle, true, true),
		)

		// As above with the removal held past the wait, as one whose gateway
		// stopped there: the relist gives way, linking nothing, and records
		// v2 with the DEL it gave way to pending, beside the delete's own
		// refused removal. v2 stays as the removal left it. Parked before its
		// index completion, the removal has taken v2's head, and the relist
		// links nothing on its read of the head, with no wait and no record.
		DescribeTable("the relist gives way to a removal held past its wait, recording the version",
			func(ctx SpecContext, r denc.Release, newer, atCompletion bool) {
				open(ctx, r)
				put(ctx, "v1")
				put(ctx, "v2")
				if newer {
					put(ctx, "v3")
				}
				rm, start := newRemover(ctx, "v2", atCompletion)
				waits := countWaits(rm)
				concurrent(refusedDelete(ctx, "v2", start))
				Expect(listed()).NotTo(ContainElement("v2"), "nothing linked")
				Expect(versionHead("v2") != nil).To(Equal(!atCompletion), "v2's head, as the removal left it")
				en, ok := instanceEntry("v2")
				Expect(ok).To(BeTrue(), "v2's instance entry")
				Expect(en.Exists).To(BeTrue())
				dels := pendingDels("v2")
				Expect(dels).To(HaveLen(1), "the removal's DEL")
				rmv, ok := s.UnlistedRemovalsForTest(ctx, rec, version("v2"))
				Expect(ok).To(BeTrue(), "v2's record")
				Expect(rmv).To(ContainElement(driver.RemovalRefused), "the delete's own removal, refused")
				if atCompletion {
					Expect(waits()).To(BeZero())
					Expect(rmv).To(HaveLen(1), "nothing recorded for a version without its head")
				} else {
					Expect(waits()).To(Equal(driver.OLHCondBackoffs), "the relist's wait, to its bound")
					Expect(rmv).To(HaveKeyWithValue(dels[0], driver.RemovalStalled), "the DEL the relist gave way to, stalled")
					Expect(rmv).To(HaveLen(2))
				}

				Expect(rm.finished()).To(Succeed(), "the removal goes on")
				gone("v2")
				laterPut(ctx)
			},
			Entry("at epoch 0, before its head removal, on squid", cephtest.On(denc.Squid), denc.Squid, false, false),
			Entry("at epoch 0, before its head removal, on tentacle", cephtest.On(denc.Tentacle), denc.Tentacle, false, false),
			Entry("at epoch 0, before its index completion, on squid", cephtest.On(denc.Squid), denc.Squid, false, true),
			Entry("at epoch 0, before its index completion, on tentacle", cephtest.On(denc.Tentacle), denc.Tentacle, false, true),
			Entry("below v3, before its head removal, on squid", cephtest.On(denc.Squid), denc.Squid, true, false),
			Entry("below v3, before its head removal, on tentacle", cephtest.On(denc.Tentacle), denc.Tentacle, true, false),
			Entry("below v3, before its index completion, on squid", cephtest.On(denc.Squid), denc.Squid, true, true),
			Entry("below v3, before its index completion, on tentacle", cephtest.On(denc.Tentacle), denc.Tentacle, true, true),
		)
		// olhEntryTag is the OLH tag k's OLH entry carries now, the one a
		// transition reads its epoch under.
		olhEntryTag := func() []byte {
			e, _ := c.OLHEntry(rookIndexPool, "", shard, "k")
			return []byte(e.Tag)
		}
		// stoppedRemoval is the prepare of a removal of version x whose
		// gateway stopped straight after it: a DEL pending on x's data entry
		// that nothing completes or cancels.
		stoppedRemoval := func(ctx context.Context, x string) {
			GinkgoHelper()
			Expect(s.NewIndexOpForTest(rec, version(x), "stopped-"+x).Prepare(ctx, rgwcls.OpDel)).To(Succeed(), "the stopped removal's prepare")
		}
		// dropRecords removes the bucket's unlisted-version object, so that a
		// spec reads only the records written after.
		dropRecords := func(ctx context.Context) {
			GinkgoHelper()
			pool, err := c.Pool(ctx, rookIndexPool, "")
			Expect(err).NotTo(HaveOccurred())
			w := radosclient.NewWriteOp()
			w.Remove()
			_, err = pool.Write(ctx, driver.UnlistedOIDForTest(&rec.Info), w, radosclient.OpFlagNone)
			Expect(err).NotTo(HaveOccurred())
		}
		// clearsOrTrims takes the write that ends a replay: a clear of a key
		// whose last version went, a trim of its log otherwise.
		clearsOrTrims := func(w *radosclient.WriteOp) bool {
			return callsMethod(w.Steps(), "bucket_clear_olh") || callsMethod(w.Steps(), "bucket_trim_olh_log")
		}
		// youngDel is the prepare of a removal of version x under tag at the
		// spec's time, which has moved past the OSD's, by whose clock the class
		// stamps a pending op.
		youngDel := func(ctx context.Context, x, tag string) {
			GinkgoHelper()
			Expect(s.NewIndexOpForTest(rec, version(x), tag).Prepare(ctx, rgwcls.OpDel)).To(Succeed())
			en, ok := instanceEntry(x)
			Expect(ok).To(BeTrue(), "the entry the prepare is pending on")
			for i := range en.PendingMap {
				if en.PendingMap[i].Tag == tag {
					en.PendingMap[i].Info.Timestamp = now()
				}
			}
			c.PutEntry(rookIndexPool, "", shard, rgwcls.InstanceIndexKey(rgwcls.ObjKey{Name: "k", Instance: x}, false), en)
		}
		// dataListed reports whether version x of data, never a delete
		// marker, is listed.
		dataListed := func(x string) bool {
			return slices.ContainsFunc(list(), func(en rgwcls.DirEntry) bool {
				return en.Key.Instance == x && en.Flags&rgwcls.FlagDeleteMarker == 0
			})
		}
		// noWaits makes every backoff return at once and counts them.
		noWaits := func() func() int {
			var waits atomic.Int32
			driver.SetCondSleepForTest(s, func(context.Context, time.Duration) error {
				waits.Add(1)
				return nil
			})
			return func() int { return int(waits.Load()) }
		}
		// removedHere completes a removal of version x a spec sent the
		// prepare of under tag: x's head goes, then its index entry, by a DEL
		// completion under that tag above the entry's version.
		removedHere := func(ctx context.Context, x, tag string) {
			GinkgoHelper()
			c.Remove(testDataPool, "", instanceHeadOID(version(x)))
			s.NewIndexOpForTest(rec, version(x), tag).CompleteDel(rgwcls.EntryVer{Pool: c.PoolID(testDataPool), Epoch: 1 << 40}, now())
			settle(s)
		}
		// demotedV2 is v2 current on the key's OLH entry with its instance
		// entry non-current, as a transition's index completion leaves it
		// before its link, which lands below the entry's epoch once the
		// noncurrent v1's removal raised it: so keepCurrent links v2 again.
		demotedV2 := func(ctx context.Context) {
			GinkgoHelper()
			put(ctx, "v1")
			put(ctx, "v2")
			_, err := del(ctx, "v1", op.DeleteParams{})
			Expect(err).NotTo(HaveOccurred())
			settle(s)
			reset := s.NewIndexOpForTest(rec, version("v2"), "completion")
			Expect(reset.Prepare(ctx, rgwcls.OpAdd)).To(Succeed())
			reset.Cancel()
			settle(s)
			en, _ := instanceEntry("v2")
			Expect(en.Flags&rgwcls.FlagCurrent).To(BeZero(), "v2's instance entry, non-current")
			Expect(olhInfo().Target.Key.Instance).To(Equal("v2"), "the OLH names v2")
		}

		// The guarded delete's relist gives way to the removal held past its
		// wait, leaving v2 unlisted with the DEL pending; a transition of v2
		// then links it at its own epoch. It waits, then gives way, linking
		// nothing: once the removal completes, or, held, recording v2.
		DescribeTable("the transition's link waits for the removal, then gives way, linking nothing",
			func(ctx SpecContext, r denc.Release, held bool) {
				open(ctx, r)
				put(ctx, "v1")
				put(ctx, "v2")
				rm, start := newRemover(ctx, "v2", false)
				countWaits(rm)
				concurrent(refusedDelete(ctx, "v2", start))
				dropRecords(ctx)
				waits := countWaits(rm)
				if !held {
					waits = finishOnWait(rm)
				}
				en, _ := instanceEntry("v2")
				c.ResetCounters()
				err := s.LinkTransitionForTest(ctx, rec, version("v2"), "tag-transition", olhEntryTag(), driver.OLHLink{Epoch: en.VersionedEpoch, KeepVersion: true})
				Expect(err).To(MatchError(driver.ErrTransitionGaveWay))
				Expect(err).To(MatchError(op.ErrNoSuchKey))
				Expect(links()).To(BeZero(), "nothing linked")
				if held {
					Expect(waits()).To(Equal(driver.OLHCondBackoffs))
					rmv, ok := s.UnlistedRemovalsForTest(ctx, rec, version("v2"))
					Expect(ok).To(BeTrue(), "v2's record")
					Expect(rmv).To(Equal(map[string]string{pendingDels("v2")[0]: driver.RemovalStalled}), "the DEL the link gave way to")
					Expect(versionHead("v2")).NotTo(BeNil(), "v2, as the removal left it")
				} else {
					Expect(waits()).To(BeNumerically(">=", 1))
					Expect(records()).To(BeEmpty())
				}
				Expect(rm.finished()).To(Succeed())
				gone("v2")
				laterPut(ctx)
			},
			Entry("the removal completing, on squid", cephtest.On(denc.Squid), denc.Squid, false),
			Entry("the removal completing, on tentacle", cephtest.On(denc.Tentacle), denc.Tentacle, false),
			Entry("the removal held, on squid", cephtest.On(denc.Squid), denc.Squid, true),
			Entry("the removal held, on tentacle", cephtest.On(denc.Tentacle), denc.Tentacle, true),
		)

		// keepCurrent's link of v2 at the OLH entry's epoch meets a removal's
		// DEL on v2's instance entry: it waits, then gives way, linking
		// nothing, and records v2 when the DEL stays past the wait.
		DescribeTable("keepCurrent waits for the removal, then gives way, linking nothing",
			func(ctx SpecContext, r denc.Release, held bool) {
				open(ctx, r)
				demotedV2(ctx)
				x := s.NewIndexOpForTest(rec, version("v2"), "remover")
				Expect(x.Prepare(ctx, rgwcls.OpDel)).To(Succeed())
				var waits atomic.Int32
				driver.SetCondSleepForTest(s, func(ctx context.Context, _ time.Duration) error {
					if waits.Add(1) == 1 && !held {
						removedHere(ctx, "v2", "remover")
					}
					return nil
				})
				c.ResetCounters()
				err := s.KeepCurrentForTest(ctx, rec, version("v2"))
				Expect(err).To(MatchError(driver.ErrTransitionGaveWay))
				Expect(links()).To(BeZero(), "nothing linked")
				if held {
					Expect(int(waits.Load())).To(Equal(driver.OLHCondBackoffs))
					rmv, _ := s.UnlistedRemovalsForTest(ctx, rec, version("v2"))
					Expect(rmv).To(Equal(map[string]string{"remover": driver.RemovalStalled}))
					x.Cancel()
					return
				}
				Expect(int(waits.Load())).To(BeNumerically(">=", 1))
				_, ok := instanceEntry("v2")
				Expect(ok).To(BeFalse(), "the removal took v2's instance entry")
				Expect(records()).To(BeEmpty())
			},
			Entry("the removal completing, on squid", cephtest.On(denc.Squid), denc.Squid, false),
			Entry("the removal completing, on tentacle", cephtest.On(denc.Tentacle), denc.Tentacle, false),
			Entry("the removal held, on squid", cephtest.On(denc.Squid), denc.Squid, true),
			Entry("the removal held, on tentacle", cephtest.On(denc.Tentacle), denc.Tentacle, true),
		)

		// A prepare that lands between a linker's read of the version's data
		// entry and its link changes the entry its link compares: the link is
		// refused with nothing linked, and the linker's next round reads the
		// DEL, waits, and gives way.
		DescribeTable("a removal's prepare landing between a linker's read of the entry and its link refuses the link",
			func(ctx SpecContext, r denc.Release, linker string) {
				open(ctx, r)
				var run func() error
				switch linker {
				case "keepCurrent":
					demotedV2(ctx)
					run = func() error { return s.KeepCurrentForTest(ctx, rec, version("v2")) }
				case "the transition":
					put(ctx, "v1")
					put(ctx, "v2")
					run = func() error {
						e, _ := c.OLHEntry(rookIndexPool, "", shard, "k")
						return s.LinkTransitionForTest(ctx, rec, version("v2"), "tag-transition", olhEntryTag(), driver.OLHLink{Epoch: e.Epoch, KeepVersion: true})
					}
				default:
					put(ctx, "v1")
					put(ctx, "v2")
					if linker == "the relist below v3" {
						put(ctx, "v3")
					}
					run = func() error { return refusedDelete(ctx, "v2", func() {}) }
				}
				waits := noWaits()
				before(relinks, 1, func() { stoppedRemoval(ctx, "v2") })
				err := run()
				Expect(err).To(HaveOccurred())
				Expect(waits()).To(BeNumerically(">=", driver.OLHCondBackoffs), "the next round waited for the DEL")
				switch linker {
				case "keepCurrent":
					en, _ := instanceEntry("v2")
					Expect(en.Flags&rgwcls.FlagCurrent).To(BeZero(), "nothing linked: v2's instance entry still non-current")
				case "the transition":
					Expect(err).To(MatchError(driver.ErrTransitionGaveWay))
				default:
					Expect(listed()).NotTo(ContainElement("v2"), "nothing linked")
				}
				rmv, _ := s.UnlistedRemovalsForTest(ctx, rec, version("v2"))
				Expect(rmv).To(HaveKeyWithValue("stopped-v2", driver.RemovalStalled), "the DEL it gave way to")
			},
			Entry("the relist at epoch 0, on squid", cephtest.On(denc.Squid), denc.Squid, "the relist at epoch 0"),
			Entry("the relist at epoch 0, on tentacle", cephtest.On(denc.Tentacle), denc.Tentacle, "the relist at epoch 0"),
			Entry("the relist below v3, on squid", cephtest.On(denc.Squid), denc.Squid, "the relist below v3"),
			Entry("the relist below v3, on tentacle", cephtest.On(denc.Tentacle), denc.Tentacle, "the relist below v3"),
			Entry("the transition, on squid", cephtest.On(denc.Squid), denc.Squid, "the transition"),
			Entry("the transition, on tentacle", cephtest.On(denc.Tentacle), denc.Tentacle, "the transition"),
			Entry("keepCurrent, on squid", cephtest.On(denc.Squid), denc.Squid, "keepCurrent"),
			Entry("keepCurrent, on tentacle", cephtest.On(denc.Tentacle), denc.Tentacle, "keepCurrent"),
		)

		DescribeTable("links past an attribute write's pending op on the entry without waiting",
			func(ctx SpecContext, r denc.Release) {
				open(ctx, r)
				put(ctx, "v1")
				put(ctx, "v2")
				aw := s.NewIndexOpForTest(rec, version("v2"), "attr-write")
				waits := noWaits()
				concurrent(refusedDelete(ctx, "v2", func() { Expect(aw.Prepare(ctx, rgwcls.OpAdd)).To(Succeed()) }))
				Expect(waits()).To(BeZero(), "no wait on a pending ADD")
				Expect(listEntry("v2").Flags&rgwcls.FlagCurrent).To(Equal(rgwcls.FlagCurrent), "v2 listed again, current")
				aw.Cancel()
				settledOn(ctx, "v2")
			},
			Entry("on squid", cephtest.On(denc.Squid), denc.Squid),
			Entry("on tentacle", cephtest.On(denc.Tentacle), denc.Tentacle),
		)

		// The relist below v3 of a version whose head another replay removed,
		// leaving its instance entry, once the relist's round read the head.
		DescribeTable("links nothing for a version whose head is gone while its instance entry stays",
			func(ctx SpecContext, r denc.Release) {
				open(ctx, r)
				put(ctx, "v1")
				put(ctx, "v2")
				put(ctx, "v3")
				concurrent(refusedDelete(ctx, "v2", func() {
					before(resetPrepare("v2"), 1, func() { c.Remove(testDataPool, "", instanceHeadOID(version("v2"))) })
				}))
				Expect(listed()).To(Equal([]string{"v3", "v1"}), "v2 not listed")
				_, ok := instanceEntry("v2")
				Expect(ok).To(BeTrue(), "v2's instance entry stays")
				rmv, _ := s.UnlistedRemovalsForTest(ctx, rec, version("v2"))
				Expect(rmv).To(ConsistOf(driver.RemovalRefused), "no give-way recorded")
			},
			Entry("on squid", cephtest.On(denc.Squid), denc.Squid),
			Entry("on tentacle", cephtest.On(denc.Tentacle), denc.Tentacle),
		)

		// H5's shape: once the relist's round has read v2, another removal
		// takes it whole, and a later removal's prepare writes the
		// placeholder the class's link would land on. The relist gives way
		// at once, with no wait and no record.
		DescribeTable("gives way at once to the placeholder a later removal's prepare writes",
			func(ctx SpecContext, r denc.Release) {
				open(ctx, r)
				put(ctx, "v1")
				put(ctx, "v2")
				put(ctx, "v3")
				waits := noWaits()
				concurrent(refusedDelete(ctx, "v2", func() {
					before(resetPrepare("v2"), 1, func() {
						Expect(s.NewOLHIndexForTest(rec, version("v2")).RemoveInstance(ctx, version("v2"), nil)).To(Succeed(), "another replay takes v2")
						stoppedRemoval(ctx, "v2")
						en, ok := instanceEntry("v2")
						Expect(ok).To(BeTrue())
						Expect(en.Exists).To(BeFalse(), "the placeholder")
					})
				}))
				Expect(waits()).To(BeZero(), "no wait")
				Expect(listed()).To(Equal([]string{"v3", "v1"}), "v2 not listed")
				rmv, _ := s.UnlistedRemovalsForTest(ctx, rec, version("v2"))
				Expect(rmv).To(ConsistOf(driver.RemovalRefused), "no give-way recorded")
				s.NewIndexOpForTest(rec, version("v2"), "stopped-v2").CompleteDel(rgwcls.EntryVer{Pool: c.PoolID(testDataPool), Epoch: 1 << 40}, now())
				settle(s)
				gone("v2")
				laterPut(ctx)
			},
			Entry("on squid", cephtest.On(denc.Squid), denc.Squid),
			Entry("on tentacle", cephtest.On(denc.Tentacle), denc.Tentacle),
		)

		// A record the give-way writes that fails leaves the relist's answer.
		DescribeTable("answers as a give-way does when its record fails, logging it",
			func(ctx SpecContext, r denc.Release) {
				open(ctx, r)
				put(ctx, "v1")
				put(ctx, "v2")
				var waits atomic.Int32
				driver.SetCondSleepForTest(s, func(context.Context, time.Duration) error {
					if waits.Add(1) == driver.OLHCondBackoffs {
						c.FailNextWrite(rookIndexPool, "", driver.UnlistedOIDForTest(&rec.Info), syscall.EIO)
					}
					return nil
				})
				logs := &syncBuffer{}
				restore := driver.CaptureDebugLog(logs)
				err := refusedDelete(ctx, "v2", func() { stoppedRemoval(ctx, "v2") })
				restore()
				concurrent(err)
				Expect(logs.String()).To(ContainSubstring("could not record a version whose link gave way"))
				Expect(listed()).NotTo(ContainElement("v2"))
				rmv, _ := s.UnlistedRemovalsForTest(ctx, rec, version("v2"))
				Expect(rmv).To(ConsistOf(driver.RemovalRefused), "the give-way's record failed")
			},
			Entry("on squid", cephtest.On(denc.Squid), denc.Squid),
			Entry("on tentacle", cephtest.On(denc.Tentacle), denc.Tentacle),
		)

		// The relist's give-way to a removal whose gateway stopped after its
		// prepare records the version. Once its record has settled, the
		// lifecycle pass's relist of unlisted versions, and DeleteBucket on a
		// bucket without lifecycle, cancel the stale DEL and list it again,
		// DeleteBucket answering 409; its owner then removes it by its id,
		// and the bucket deletes with nothing of it left.
		DescribeTable("a reader of the record cancels the stale DEL of a stopped removal and lists the version again",
			func(ctx SpecContext, r denc.Release, null, bucketDelete bool) {
				open(ctx, r)
				x := "v2"
				if null {
					x = ""
					suspend()
					nullPut(ctx, "tag-old", "old")
					expect := head(ctx, "")
					at(calls("bucket_link_olh"), 1, func() { attrWrite(ctx, "") })
					at(calls("bucket_trim_olh_log"), 1, func() { stoppedRemoval(ctx, "") })
					noWaits()
					_, err := del(ctx, "", op.DeleteParams{Expect: expect})
					concurrent(err)
					Expect(olhHead().Data).To(Equal([]byte("old")), "the null data, kept")
					_, err = del(ctx, "null", op.DeleteParams{})
					Expect(err).NotTo(HaveOccurred(), "the delete naming null takes the null delete marker")
					Expect(nullMarker()).To(BeFalse())
				} else {
					put(ctx, "v1")
					put(ctx, "v2")
					noWaits()
					concurrent(refusedDelete(ctx, "v2", func() { stoppedRemoval(ctx, "v2") }))
					_, err := del(ctx, "v1", op.DeleteParams{})
					Expect(err).NotTo(HaveOccurred())
				}
				settle(s)
				Expect(dataListed(x)).To(BeFalse(), "x unlisted")
				rmv, _ := s.UnlistedRemovalsForTest(ctx, rec, version(x))
				Expect(rmv).To(HaveKeyWithValue("stopped-"+x, driver.RemovalStalled), "the give-way's record")

				clock.Add(int64(driver.UnlistedSettle))
				if bucketDelete {
					err := s.DeleteBucket(ctx, rec)
					Expect(err).To(MatchError(op.ErrBucketNotEmpty))
				} else {
					n, err := s.RelistUnlistedForTest(ctx, rec)
					Expect(err).NotTo(HaveOccurred())
					Expect(n).To(Equal(1), "x listed again")
				}
				settle(s)
				Expect(pendingDels(x)).To(BeEmpty(), "the stale DEL, canceled")
				Expect(dataListed(x)).To(BeTrue(), "x listed again")
				Expect(listing(ctx, true)).To(ContainElement("k@"+orNull(x)), "ListObjectVersions shows x")

				for _, v := range listed() {
					_, err := del(ctx, orNull(v), op.DeleteParams{})
					Expect(err).NotTo(HaveOccurred(), "the delete of %q by its id", v)
				}
				settle(s)
				Expect(listing(ctx, true)).To(BeEmpty())
				Expect(s.DeleteBucket(ctx, rec)).To(Succeed())
				Expect(c.Object(rookIndexPool, "", shard)).To(BeNil(), "no index entry left")
				Expect(recordObject()).To(BeNil(), "no record left")
				Expect(versionHead("v2")).To(BeNil())
				Expect(olhHead()).To(BeNil())
			},
			Entry("a named version, lifecycle's relist, on squid", cephtest.On(denc.Squid), denc.Squid, false, false),
			Entry("a named version, lifecycle's relist, on tentacle", cephtest.On(denc.Tentacle), denc.Tentacle, false, false),
			Entry("a named version, DeleteBucket, on squid", cephtest.On(denc.Squid), denc.Squid, false, true),
			Entry("a named version, DeleteBucket, on tentacle", cephtest.On(denc.Tentacle), denc.Tentacle, false, true),
			Entry("the null version, lifecycle's relist, on squid", cephtest.On(denc.Squid), denc.Squid, true, false),
			Entry("the null version, lifecycle's relist, on tentacle", cephtest.On(denc.Tentacle), denc.Tentacle, true, false),
			Entry("the null version, DeleteBucket, on squid", cephtest.On(denc.Squid), denc.Squid, true, true),
			Entry("the null version, DeleteBucket, on tentacle", cephtest.On(denc.Tentacle), denc.Tentacle, true, true),
		)

		// The transition's give-way to a stopped removal records the version
		// as the relist's does, and a reader lists it again the same way.
		DescribeTable("a reader lists again a version whose transition gave way to a stopped removal",
			func(ctx SpecContext, r denc.Release, null bool) {
				open(ctx, r)
				x := "v2"
				if null {
					x = ""
					suspend()
					nullPut(ctx, "tag-old", "old")
					expect := head(ctx, "")
					at(calls("bucket_link_olh"), 1, func() { attrWrite(ctx, "") })
					at(calls("bucket_trim_olh_log"), 1, func() { stoppedRemoval(ctx, "") })
					noWaits()
					_, err := del(ctx, "", op.DeleteParams{Expect: expect})
					concurrent(err)
				} else {
					put(ctx, "v1")
					put(ctx, "v2")
					noWaits()
					concurrent(refusedDelete(ctx, "v2", func() { stoppedRemoval(ctx, "v2") }))
				}
				dropRecords(ctx)
				en, _ := instanceEntry(x)
				err := s.LinkTransitionForTest(ctx, rec, version(x), "tag-transition", olhEntryTag(), driver.OLHLink{Epoch: en.VersionedEpoch, KeepVersion: true})
				Expect(err).To(MatchError(driver.ErrTransitionGaveWay))
				rmv, _ := s.UnlistedRemovalsForTest(ctx, rec, version(x))
				Expect(rmv).To(Equal(map[string]string{"stopped-" + x: driver.RemovalStalled}), "the transition's record")

				clock.Add(int64(driver.UnlistedSettle))
				n, err := s.RelistUnlistedForTest(ctx, rec)
				Expect(err).NotTo(HaveOccurred())
				Expect(n).To(Equal(1))
				settle(s)
				Expect(pendingDels(x)).To(BeEmpty(), "the stale DEL, canceled")
				Expect(listing(ctx, true)).To(ContainElement("k@" + orNull(x)))
			},
			Entry("a named version, on squid", cephtest.On(denc.Squid), denc.Squid, false),
			Entry("a named version, on tentacle", cephtest.On(denc.Tentacle), denc.Tentacle, false),
			Entry("the null version, on squid", cephtest.On(denc.Squid), denc.Squid, true),
			Entry("the null version, on tentacle", cephtest.On(denc.Tentacle), denc.Tentacle, true),
		)

		// A DEL younger than the tag timeout when the reader runs, one a
		// later removal sent, keeps the record and lists nothing; the next
		// pass, once that DEL is stale, lists the version.
		DescribeTable("a reader leaves the record while a DEL younger than the tag timeout is pending",
			func(ctx SpecContext, r denc.Release) {
				open(ctx, r)
				put(ctx, "v1")
				put(ctx, "v2")
				noWaits()
				concurrent(refusedDelete(ctx, "v2", func() { stoppedRemoval(ctx, "v2") }))
				before1, _ := s.UnlistedRemovalsForTest(ctx, rec, version("v2"))
				clock.Add(int64(driver.UnlistedSettle))
				youngDel(ctx, "v2", "later")
				logs := &syncBuffer{}
				restore := driver.CaptureDebugLog(logs)
				n, err := s.RelistUnlistedForTest(ctx, rec)
				restore()
				Expect(err).NotTo(HaveOccurred())
				Expect(n).To(BeZero(), "nothing listed")
				Expect(logs.String()).To(ContainSubstring("a removal younger than the tag timeout is pending on a recorded version; it leaves it"))
				Expect(listed()).NotTo(ContainElement("v2"))
				Expect(pendingDels("v2")).To(Equal([]string{"later"}), "the stale DEL canceled, the young one left")
				after1, _ := s.UnlistedRemovalsForTest(ctx, rec, version("v2"))
				Expect(after1).To(Equal(before1), "the record kept")

				clock.Add(int64(3 * time.Minute))
				n, err = s.RelistUnlistedForTest(ctx, rec)
				Expect(err).NotTo(HaveOccurred())
				Expect(n).To(Equal(1), "listed once the later DEL is stale")
				Expect(pendingDels("v2")).To(BeEmpty())
				settledOn(ctx, "v2")
			},
			Entry("on squid", cephtest.On(denc.Squid), denc.Squid),
			Entry("on tentacle", cephtest.On(denc.Tentacle), denc.Tentacle),
		)

		// The relist of the null data waits for another replay's removal of
		// it, then gives way once it completes.
		DescribeTable("the null data's relist waits for its removal, then gives way",
			func(ctx SpecContext, r denc.Release) {
				open(ctx, r)
				suspend()
				nullPut(ctx, "tag-old", "old")
				expect := head(ctx, "")
				rm, start := newRemover(ctx, "", false)
				waits := finishOnWait(rm)
				at(calls("bucket_link_olh"), 1, func() { attrWrite(ctx, "") })
				at(calls("bucket_trim_olh_log"), 1, start)
				_, err := del(ctx, "", op.DeleteParams{Expect: expect})
				concurrent(err)
				Expect(waits()).To(BeNumerically(">=", 1))
				Expect(rm.finished()).To(Succeed())
				settle(s)
				Expect(olhHead().Data).To(BeEmpty(), "the null data, removed")
				_, ok := c.Entry(rookIndexPool, "", shard, rgwcls.InstanceIndexKey(rgwcls.ObjKey{Name: "k"}, false))
				Expect(ok).To(BeFalse(), "the null data's entry")
				Expect(olhInfo().Removed).To(BeTrue(), "the null delete marker current")
				nullPut(ctx, "tag-later", "later")
				Expect(olhInfo().Target.Key.Instance).To(BeEmpty(), "a later write of the key links")
				Expect(olhInfo().Removed).To(BeFalse())
			},
			Entry("on squid", cephtest.On(denc.Squid), denc.Squid),
			Entry("on tentacle", cephtest.On(denc.Tentacle), denc.Tentacle),
		)
		// A delete marker's instance entry is not marked as existing, as the
		// class writes it, and is no placeholder: the null relist links again
		// the named delete marker the refused null delete marker demoted, then
		// the null data below it, with no wait.
		DescribeTable("links again a delete marker the null marker demoted, whose entry the class writes as not existing",
			func(ctx SpecContext, r denc.Release) {
				open(ctx, r)
				suspend()
				nullPut(ctx, "tag-old", "old")
				rec.Info.Flags &^= meta.BucketVersionsSuspended
				put(ctx, "v1")
				res, err := del(ctx, "", op.DeleteParams{})
				Expect(err).NotTo(HaveOccurred(), "a delete marker while versioning is enabled")
				dm := res.VersionID
				dmEntry, ok := instanceEntry(dm)
				Expect(ok).To(BeTrue())
				Expect(dmEntry.Exists).To(BeFalse(), "the class writes a delete marker's entry as not existing")
				suspend()
				expect := head(ctx, "")
				at(calls("bucket_link_olh"), 1, func() { attrWrite(ctx, "") })
				waits := noWaits()
				_, err = del(ctx, "", op.DeleteParams{Expect: expect})
				concurrent(err)
				settle(s)
				Expect(waits()).To(BeZero(), "no wait")
				Expect(currents()).To(Equal([]string{dm}), "the demoted delete marker, current again")
				Expect(dataListed("")).To(BeTrue(), "the null data, listed below it")
				Expect(nullMarker()).To(BeFalse(), "the refused delete's null marker, taken by the null data's link")
			},
			Entry("on squid", cephtest.On(denc.Squid), denc.Squid),
			Entry("on tentacle", cephtest.On(denc.Tentacle), denc.Tentacle),
		)

		// v3's refused delete's relist ended before its link, leaving v3
		// unlisted and recorded refused, and a removal of v3 whose gateway
		// stopped has sent its prepare. v2's refused delete's relist lists v3
		// first through its record's reader, which cancels the DEL once it is
		// past the tag timeout and lists v3, v2 then going below it; while the
		// DEL is younger, the reader lists nothing and the relist goes on to
		// v2's own link, as for a held version it could not list.
		DescribeTable("a relist listing a held newer version first leaves it to a young DEL and goes on",
			func(ctx SpecContext, r denc.Release, stale bool) {
				open(ctx, r)
				put(ctx, "v1")
				put(ctx, "v2")
				put(ctx, "v3")
				driver.SetRelistBackstopForTest(s, time.Nanosecond)
				concurrent(refusedDelete(ctx, "v3", func() {}))
				driver.SetRelistBackstopForTest(s, 0)
				Expect(listed()).NotTo(ContainElement("v3"), "v3's relist ended before its link")
				stoppedRemoval(ctx, "v3")
				if stale {
					clock.Add(int64(3 * time.Minute))
				}
				waits := noWaits()
				concurrent(refusedDelete(ctx, "v2", func() {}))
				Expect(waits()).To(BeZero(), "no wait on v3's DEL")
				settle(s)
				if stale {
					Expect(pendingDels("v3")).To(BeEmpty(), "the stale DEL, canceled")
					Expect(listed()).To(Equal([]string{"v3", "v2", "v1"}), "v3 listed first, v2 below it")
					settledOn(ctx, "v3")
					return
				}
				Expect(pendingDels("v3")).To(Equal([]string{"stopped-v3"}), "the young DEL, left")
				Expect(listed()).To(Equal([]string{"v2", "v1"}), "v3 not linked over its DEL; v2 linked at epoch 0")
				Expect(currents()).To(Equal([]string{"v2"}))
				rmv, _ := s.UnlistedRemovalsForTest(ctx, rec, version("v3"))
				Expect(rmv).To(ConsistOf(driver.RemovalRefused), "v3's record, given back")
			},
			Entry("its DEL young, on squid", cephtest.On(denc.Squid), denc.Squid, false),
			Entry("its DEL young, on tentacle", cephtest.On(denc.Tentacle), denc.Tentacle, false),
			Entry("its DEL stale, on squid", cephtest.On(denc.Squid), denc.Squid, true),
			Entry("its DEL stale, on tentacle", cephtest.On(denc.Tentacle), denc.Tentacle, true),
		)
		// instanceCurrent reports whether version x's instance entry is flagged
		// current.
		instanceCurrent := func(x string) bool {
			en, _ := instanceEntry(x)
			return en.Flags&rgwcls.FlagCurrent != 0
		}
		// reader runs the reader of the bucket's records, lifecycle's and a
		// bucket delete's, and answers how many versions it listed.
		reader := func(ctx context.Context) int {
			GinkgoHelper()
			n, err := s.RelistUnlistedForTest(ctx, rec)
			Expect(err).NotTo(HaveOccurred())
			settle(s)
			return n
		}
		// keepGaveWay leaves v2 as keepCurrent's give-way to a stopped
		// remover's DEL leaves it: listed, not current under the OLH entry that
		// names it, the DEL "stopped-v2" pending, and recorded under it.
		keepGaveWay := func(ctx context.Context) {
			GinkgoHelper()
			demotedV2(ctx)
			stoppedRemoval(ctx, "v2")
			noWaits()
			Expect(s.KeepCurrentForTest(ctx, rec, version("v2"))).To(MatchError(driver.ErrTransitionGaveWay))
			rmv, _ := s.UnlistedRemovalsForTest(ctx, rec, version("v2"))
			Expect(rmv).To(Equal(map[string]string{"stopped-v2": driver.RemovalStalled}), "keepCurrent's record")
			Expect(instanceCurrent("v2")).To(BeFalse(), "v2 not current")
			Expect(olhInfo().Target.Key.Instance).To(Equal("v2"), "the OLH names v2")
		}
		// cancelOf takes the cancel of the op pending under tag on k's entries.
		cancelOf := func(tag string) func(*radosclient.WriteOp) bool {
			return func(w *radosclient.WriteOp) bool {
				for _, st := range w.Steps() {
					if e, ok := st.(*radosclient.ExecStep); ok && e.Method == "bucket_complete_op" {
						co := rgwcls.DecodeCompleteOp(denc.NewDecoder(e.In))
						return co.Op == rgwcls.OpCancel && co.Tag == tag
					}
				}
				return false
			}
		}
		// fences takes a reader's fence of a head: a write tag set, no call.
		fences := func(w *radosclient.WriteOp) bool {
			tagged := false
			for _, st := range w.Steps() {
				switch x := st.(type) {
				case *radosclient.ExecStep:
					return false
				case *radosclient.SetXattrStep:
					tagged = tagged || x.Name == meta.AttrIDTag
				}
			}
			return tagged
		}
		// resumeGuarded is the next op of a remover of version x that read the
		// head's write tag tag before its prepare: the head's removal, guarded
		// on that tag, as every rgw-go removal sends it.
		resumeGuarded := func(ctx context.Context, x string, tag []byte) error {
			GinkgoHelper()
			pool, err := c.Pool(ctx, testDataPool, "")
			Expect(err).NotTo(HaveOccurred())
			w := radosclient.NewWriteOp()
			w.CmpXattr(meta.AttrIDTag, radosclient.CmpEQ, tag)
			w.Remove()
			_, err = pool.Write(ctx, instanceHeadOID(version(x)), w, radosclient.OpFlagNone)
			return err
		}
		// readsKey checks a GET of the key reads version x.
		readsKey := func(ctx context.Context, x string) {
			GinkgoHelper()
			st, err := s.StatObject(ctx, rec, version(""))
			Expect(err).NotTo(HaveOccurred())
			Expect([]any{st.Exists, st.Key.Instance}).To(Equal([]any{true, x}), "a GET of the key")
		}

		// keepCurrent gave way to a DEL a stopped remover left on v2, listed
		// and named by the OLH: the reader, after its claim, fences and
		// cancels the stale DEL and links v2 current by keepCurrent's own
		// link, while the OLH names v2 under the record's tag; never over a
		// newer write, never past a young DEL, and a give-way inside its link
		// is a lost round.
		DescribeTable("a reader lists current again the version keepCurrent's link gave way to",
			func(ctx SpecContext, r denc.Release, which string) {
				open(ctx, r)
				if which == "a listed version whose record holds no give-way's entry" {
					put(ctx, "v1")
					put(ctx, "v2")
					stoppedRemoval(ctx, "v2")
					Expect(s.RecordRemovalForTest(ctx, rec, version("v2"), "go-w", driver.RemovalPending)).To(Succeed())
					clock.Add(int64(driver.UnlistedSettle))
					Expect(reader(ctx)).To(BeZero())
					Expect(records()).To(BeEmpty(), "the record of a listed version, dropped as before")
					Expect(pendingDels("v2")).To(Equal([]string{"stopped-v2"}), "its DEL, left")
					return
				}
				keepGaveWay(ctx)
				tag0 := head(ctx, "v2").Attrs[meta.AttrIDTag]
				switch which {
				case "the DEL stale":
					mt0 := head(ctx, "v2").Mtime
					clock.Add(int64(driver.UnlistedSettle))
					logs := &syncBuffer{}
					restore := driver.CaptureDebugLog(logs)
					reader(ctx)
					restore()
					Expect(logs.String()).To(ContainSubstring("listed current again a version a linker gave way to, under the olh entry that names it"))
					Expect(logs.String()).NotTo(ContainSubstring("left a version a linker gave way to as the key's writers left it"))
					Expect(pendingDels("v2")).To(BeEmpty(), "the stale DEL, canceled")
					Expect(head(ctx, "v2").Attrs[meta.AttrIDTag]).NotTo(Equal(tag0), "the head fenced")
					Expect(head(ctx, "v2").Mtime).To(BeTemporally("==", mt0), "the fence keeps the head's mtime")
					Expect(instanceCurrent("v2")).To(BeTrue(), "v2 current again")
					Expect(records()).To(BeEmpty(), "the record, taken")
					settledOn(ctx, "v2")
				case "its claim lost":
					clock.Add(int64(driver.UnlistedSettle))
					before(claimWrite, 1, func() {
						Expect(s.RecordRemovalForTest(ctx, rec, version("v2"), "other-v2", driver.RemovalStalled)).To(Succeed())
					})
					reader(ctx)
					Expect(pendingDels("v2")).To(Equal([]string{"stopped-v2"}), "nothing canceled before the claim")
					Expect(head(ctx, "v2").Attrs[meta.AttrIDTag]).To(Equal(tag0), "nothing fenced")
					Expect(instanceCurrent("v2")).To(BeFalse(), "nothing linked")
				case "a young DEL":
					clock.Add(int64(driver.UnlistedSettle))
					youngDel(ctx, "v2", "later-v2")
					logs := &syncBuffer{}
					restore := driver.CaptureDebugLog(logs)
					reader(ctx)
					restore()
					Expect(logs.String()).To(ContainSubstring("a removal younger than the tag timeout is pending on a recorded version; it leaves it"))
					Expect(pendingDels("v2")).To(Equal([]string{"later-v2"}), "the stale DEL canceled, the young one left")
					Expect(instanceCurrent("v2")).To(BeFalse(), "nothing linked")
					rmv, _ := s.UnlistedRemovalsForTest(ctx, rec, version("v2"))
					Expect(rmv).To(HaveKeyWithValue("stopped-v2", driver.RemovalStalled), "the record kept for a later pass")
					clock.Add(int64(3 * time.Minute))
					reader(ctx)
					Expect(pendingDels("v2")).To(BeEmpty())
					Expect(instanceCurrent("v2")).To(BeTrue(), "the later pass links v2 current")
					Expect(records()).To(BeEmpty())
					settledOn(ctx, "v2")
				case "a newer write since":
					put(ctx, "v3")
					clock.Add(int64(driver.UnlistedSettle))
					reader(ctx)
					Expect(pendingDels("v2")).To(BeEmpty(), "the stale DEL, canceled")
					Expect(instanceCurrent("v2")).To(BeFalse(), "nothing linked over v3")
					Expect(records()).To(BeEmpty(), "the record, dropped")
					settledOn(ctx, "v3")
				case "the OLH under another tag":
					// No writer replaces the tag of a record that exists, so
					// the record of an earlier generation is written as that
					// generation's replay left it.
					Expect(s.WriteRecordForTest(ctx, rec, version("v2"), []byte("another-olh-tag"),
						map[string]string{"stopped-v2": driver.RemovalStalled})).To(Succeed())
					clock.Add(int64(driver.UnlistedSettle))
					reader(ctx)
					Expect(pendingDels("v2")).To(BeEmpty(), "the stale DEL, canceled")
					Expect(instanceCurrent("v2")).To(BeFalse(), "nothing linked under another OLH tag")
					Expect(records()).To(BeEmpty(), "the record, dropped")
				case "a give-way inside its link":
					clock.Add(int64(driver.UnlistedSettle))
					at(cancelOf("stopped-v2"), 1, func() {
						Expect(s.NewIndexOpForTest(rec, version("v2"), "racer-v2").Prepare(ctx, rgwcls.OpDel)).To(Succeed())
					})
					reader(ctx)
					Expect(pendingDels("v2")).To(Equal([]string{"racer-v2"}))
					Expect(instanceCurrent("v2")).To(BeFalse(), "a lost round: nothing linked")
					rmv, _ := s.UnlistedRemovalsForTest(ctx, rec, version("v2"))
					Expect(rmv).To(HaveKeyWithValue("racer-v2", driver.RemovalStalled), "the record kept, the give-way's DEL in it")
					clock.Add(int64(driver.UnlistedSettle))
					reader(ctx)
					Expect(pendingDels("v2")).To(BeEmpty())
					Expect(instanceCurrent("v2")).To(BeTrue(), "the next pass links v2 current")
					Expect(records()).To(BeEmpty())
				}
			},
			Entry("the DEL stale, on squid", cephtest.On(denc.Squid), denc.Squid, "the DEL stale"),
			Entry("the DEL stale, on tentacle", cephtest.On(denc.Tentacle), denc.Tentacle, "the DEL stale"),
			Entry("its claim lost, on squid", cephtest.On(denc.Squid), denc.Squid, "its claim lost"),
			Entry("its claim lost, on tentacle", cephtest.On(denc.Tentacle), denc.Tentacle, "its claim lost"),
			Entry("a young DEL, on squid", cephtest.On(denc.Squid), denc.Squid, "a young DEL"),
			Entry("a young DEL, on tentacle", cephtest.On(denc.Tentacle), denc.Tentacle, "a young DEL"),
			Entry("a newer write since, on squid", cephtest.On(denc.Squid), denc.Squid, "a newer write since"),
			Entry("a newer write since, on tentacle", cephtest.On(denc.Tentacle), denc.Tentacle, "a newer write since"),
			Entry("the OLH under another tag, on squid", cephtest.On(denc.Squid), denc.Squid, "the OLH under another tag"),
			Entry("the OLH under another tag, on tentacle", cephtest.On(denc.Tentacle), denc.Tentacle, "the OLH under another tag"),
			Entry("a give-way inside its link, on squid", cephtest.On(denc.Squid), denc.Squid, "a give-way inside its link"),
			Entry("a give-way inside its link, on tentacle", cephtest.On(denc.Tentacle), denc.Tentacle, "a give-way inside its link"),
			Entry("a listed version whose record holds no give-way's entry, on squid", cephtest.On(denc.Squid), denc.Squid, "a listed version whose record holds no give-way's entry"),
			Entry("a listed version whose record holds no give-way's entry, on tentacle", cephtest.On(denc.Tentacle), denc.Tentacle, "a listed version whose record holds no give-way's entry"),
		)

		// A remover parked after its prepare, a reader acting past the tag
		// timeout, then the remover resumed: the reader fenced it before its
		// cancel, so its head removal removes nothing and it answers
		// ConcurrentModification, and the version keeps its head, listed.
		DescribeTable("a reader fences the remover whose DEL it cancels",
			func(ctx SpecContext, r denc.Release, path string) {
				open(ctx, r)
				switch path {
				case "keepCurrent's reader":
					demotedV2(ctx)
					tag0 := head(ctx, "v2").Attrs[meta.AttrIDTag]
					stoppedRemoval(ctx, "v2")
					noWaits()
					Expect(s.KeepCurrentForTest(ctx, rec, version("v2"))).To(MatchError(driver.ErrTransitionGaveWay))
					clock.Add(int64(driver.UnlistedSettle))
					reader(ctx)
					Expect(resumeGuarded(ctx, "v2", tag0)).To(MatchError(radosclient.ErrCanceled), "the resumed head removal, fenced")
					Expect(versionHead("v2")).NotTo(BeNil(), "v2's head")
					settledOn(ctx, "v2")
					return
				case "listHeld":
					put(ctx, "v1")
					put(ctx, "v2")
					put(ctx, "v3")
					driver.SetRelistBackstopForTest(s, time.Nanosecond)
					concurrent(refusedDelete(ctx, "v3", func() {}))
					driver.SetRelistBackstopForTest(s, 0)
					rm, start := newRemover(ctx, "v3", false)
					start()
					clock.Add(int64(3 * time.Minute))
					noWaits()
					concurrent(refusedDelete(ctx, "v2", func() {}))
					Expect(rm.finished()).To(MatchError(op.ErrConcurrentModification), "the resumed remover of v3, fenced")
					Expect(versionHead("v3")).NotTo(BeNil(), "v3's head")
					settledOn(ctx, "v3")
					return
				}
				var rm *remover
				var start func()
				if path == "DeleteBucket" {
					// A bucket delete reads the record only once its listing
					// reads empty, so there v2 is the key's one version, whose
					// unlink the replay answers with a clear rather than a trim.
					put(ctx, "v2")
					rm, start = newRemover(ctx, "v2", false)
					noWaits()
					expect := head(ctx, "v2")
					at(calls("bucket_unlink_instance"), 1, func() { attrWrite(ctx, "v2") })
					at(calls("bucket_clear_olh"), 1, start)
					_, err := del(ctx, "v2", op.DeleteParams{Expect: expect})
					concurrent(err)
				} else {
					put(ctx, "v1")
					put(ctx, "v2")
					if path == "lifecycle's reader, below v3" {
						put(ctx, "v3")
					}
					rm, start = newRemover(ctx, "v2", false)
					noWaits()
					concurrent(refusedDelete(ctx, "v2", start))
				}
				rmv, _ := s.UnlistedRemovalsForTest(ctx, rec, version("v2"))
				Expect(rmv).To(ContainElement(driver.RemovalStalled), "the relist gave way to the parked remover")
				clock.Add(int64(driver.UnlistedSettle))
				if path == "DeleteBucket" {
					Expect(s.DeleteBucket(ctx, rec)).To(MatchError(op.ErrBucketNotEmpty))
					settle(s)
				} else {
					Expect(reader(ctx)).To(Equal(1), "v2 listed again")
				}
				Expect(rm.finished()).To(MatchError(op.ErrConcurrentModification), "the resumed remover, fenced")
				Expect(versionHead("v2")).NotTo(BeNil(), "v2's head")
				Expect(dataListed("v2")).To(BeTrue(), "v2 listed")
				if path == "lifecycle's reader, below v3" {
					settledOn(ctx, "v3")
					return
				}
				settledOn(ctx, "v2")
			},
			Entry("lifecycle's reader, on squid", cephtest.On(denc.Squid), denc.Squid, "lifecycle's reader"),
			Entry("lifecycle's reader, on tentacle", cephtest.On(denc.Tentacle), denc.Tentacle, "lifecycle's reader"),
			Entry("lifecycle's reader, below v3, on squid", cephtest.On(denc.Squid), denc.Squid, "lifecycle's reader, below v3"),
			Entry("lifecycle's reader, below v3, on tentacle", cephtest.On(denc.Tentacle), denc.Tentacle, "lifecycle's reader, below v3"),
			Entry("DeleteBucket, on squid", cephtest.On(denc.Squid), denc.Squid, "DeleteBucket"),
			Entry("DeleteBucket, on tentacle", cephtest.On(denc.Tentacle), denc.Tentacle, "DeleteBucket"),
			Entry("listHeld, on squid", cephtest.On(denc.Squid), denc.Squid, "listHeld"),
			Entry("listHeld, on tentacle", cephtest.On(denc.Tentacle), denc.Tentacle, "listHeld"),
			Entry("keepCurrent's reader, on squid", cephtest.On(denc.Squid), denc.Squid, "keepCurrent's reader"),
			Entry("keepCurrent's reader, on tentacle", cephtest.On(denc.Tentacle), denc.Tentacle, "keepCurrent's reader"),
		)

		// The remover resumes between the reader's read of the version and its
		// fence and removes the head: the fence finds the head gone, so the
		// reader cancels nothing and drops the record, and the remover's
		// completion removes the instance entry.
		DescribeTable("a reader whose fence finds the head gone drops the record and links nothing",
			func(ctx SpecContext, r denc.Release) {
				open(ctx, r)
				put(ctx, "v1")
				put(ctx, "v2")
				parked1, go1, parked2, go2, done := make(chan struct{}), make(chan struct{}), make(chan struct{}), make(chan struct{}), make(chan error, 1)
				release1, release2 := sync.OnceFunc(func() { close(go1) }), sync.OnceFunc(func() { close(go2) })
				atEnd(release2)
				atEnd(release1)
				at(removalPrepareOf("v2"), 1, func() {
					close(parked1)
					<-go1
				})
				noWaits()
				concurrent(refusedDelete(ctx, "v2", func() {
					go func() {
						defer GinkgoRecover()
						done <- s.NewOLHIndexForTest(rec, version("v2")).RemoveInstance(ctx, version("v2"), nil)
					}()
					Eventually(parked1).WithTimeout(10*time.Second).Should(BeClosed(), "the remover, parked after its prepare")
				}))
				before(completeDelOf("v2"), 1, func() {
					close(parked2)
					<-go2
				})
				before(fences, 1, func() {
					release1()
					Eventually(parked2).WithTimeout(10*time.Second).Should(BeClosed(), "the remover, its head removed, before its completion")
				})
				clock.Add(int64(driver.UnlistedSettle))
				Expect(reader(ctx)).To(BeZero(), "nothing listed")
				release2()
				Eventually(done).WithTimeout(10*time.Second).Should(Receive(Succeed()), "the remover finishes its removal")
				gone("v2")
				Expect(records()).To(BeEmpty(), "the record, dropped")
				settledOn(ctx, "v1")
			},
			Entry("on squid", cephtest.On(denc.Squid), denc.Squid),
			Entry("on tentacle", cephtest.On(denc.Tentacle), denc.Tentacle),
		)

		// v2's refused delete clears the OLH, v2 its last version, while a
		// stopped remover's DEL sits on v2, and a write of v9 makes the OLH
		// again. Whatever tag a give-way read, the record keeps the one v2's
		// removal was read under, so the reader lists v2 below v9.
		DescribeTable("a give-way keeps the OLH tag of the record it merges into",
			func(ctx SpecContext, r denc.Release, how string) {
				open(ctx, r)
				put(ctx, "v1")
				put(ctx, "v2")
				_, err := del(ctx, "v1", op.DeleteParams{})
				Expect(err).NotTo(HaveOccurred())
				settle(s)
				t1 := olhEntryTag()
				noWaits()
				expect := head(ctx, "v2")
				at(calls("bucket_unlink_instance"), 1, func() { attrWrite(ctx, "v2") })
				at(clearsOrTrims, 1, func() { stoppedRemoval(ctx, "v2") })
				_, err = del(ctx, "v2", op.DeleteParams{Expect: expect})
				concurrent(err)
				settle(s)
				en, _ := instanceEntry("v2")
				transition := func() {
					GinkgoHelper()
					terr := s.LinkTransitionForTest(ctx, rec, version("v2"), "tag-transition", olhEntryTag(), driver.OLHLink{Epoch: en.VersionedEpoch, KeepVersion: true})
					Expect(terr).To(MatchError(driver.ErrTransitionGaveWay))
				}
				if how == "the transition before the write" {
					transition()
				}
				_, err = s.PutObject(ctx, rec, version("v9"), strings.NewReader("data-v9"), op.PutParams{Attrs: attrs, Size: 7, Tag: "tag-v9"})
				Expect(err).NotTo(HaveOccurred())
				settle(s)
				if how == "the transition after the write" {
					transition()
				}
				tag, _ := s.UnlistedOLHTagForTest(ctx, rec, version("v2"))
				Expect(tag).To(Equal(t1), "the record keeps the tag v2's removal was read under")
				clock.Add(int64(driver.UnlistedSettle))
				reader(ctx)
				Expect(listed()).To(Equal([]string{"v9", "v2"}), "v2 below v9, of the OLH made again")
				settledOn(ctx, "v9")
			},
			Entry("no transition, on squid", cephtest.On(denc.Squid), denc.Squid, "no transition"),
			Entry("no transition, on tentacle", cephtest.On(denc.Tentacle), denc.Tentacle, "no transition"),
			Entry("the transition before the write, on squid", cephtest.On(denc.Squid), denc.Squid, "the transition before the write"),
			Entry("the transition before the write, on tentacle", cephtest.On(denc.Tentacle), denc.Tentacle, "the transition before the write"),
			Entry("the transition after the write, on squid", cephtest.On(denc.Squid), denc.Squid, "the transition after the write"),
			Entry("the transition after the write, on tentacle", cephtest.On(denc.Tentacle), denc.Tentacle, "the transition after the write"),
		)

		// As above with no earlier record, each give-way writing the record:
		// the relist records the tag it lists v2 under, the unlink's, and the
		// transition the tag it read its epoch under before the OLH was made
		// again between its head write and its link, never one read since.
		//
		// The transition row hands LinkTransitionForTest the tag of the
		// generation the OLH entry carried when v2 was unlinked, which is what
		// transitionEpoch answers to a transition that read its epoch before
		// that unlink cleared the entry; a transition deciding after the key's
		// next write would read the new generation's, and one deciding with no
		// entry at all none. So the row pins the rule recordRemovals follows
		// for the tag its linker hands it, not the read that produced it: the
		// production path from transitionEpoch through copyData to the link is
		// pinned by lc_transition_test.go, "records the version its link gave
		// way to under the OLH tag its epoch was read under", whose mutation
		// is N22.
		DescribeTable("a give-way that writes a record records the OLH tag its linker decided under",
			func(ctx SpecContext, r denc.Release, linker string) {
				open(ctx, r)
				put(ctx, "v1")
				put(ctx, "v2")
				_, err := del(ctx, "v1", op.DeleteParams{})
				Expect(err).NotTo(HaveOccurred())
				settle(s)
				t1 := olhEntryTag()
				noWaits()
				expect := head(ctx, "v2")
				at(calls("bucket_unlink_instance"), 1, func() { attrWrite(ctx, "v2") })
				at(calls("bucket_clear_olh"), 1, func() {
					dropRecords(ctx)
					stoppedRemoval(ctx, "v2")
				})
				_, err = del(ctx, "v2", op.DeleteParams{Expect: expect})
				concurrent(err)
				settle(s)
				en, _ := instanceEntry("v2")
				_, err = s.PutObject(ctx, rec, version("v9"), strings.NewReader("data-v9"), op.PutParams{Attrs: attrs, Size: 7, Tag: "tag-v9"})
				Expect(err).NotTo(HaveOccurred())
				settle(s)
				if linker == "the transition" {
					dropRecords(ctx)
					terr := s.LinkTransitionForTest(ctx, rec, version("v2"), "tag-transition", t1, driver.OLHLink{Epoch: en.VersionedEpoch, KeepVersion: true})
					Expect(terr).To(MatchError(driver.ErrTransitionGaveWay))
				}
				rmv, _ := s.UnlistedRemovalsForTest(ctx, rec, version("v2"))
				Expect(rmv).To(Equal(map[string]string{"stopped-v2": driver.RemovalStalled}), "the give-way's record")
				tag, _ := s.UnlistedOLHTagForTest(ctx, rec, version("v2"))
				Expect(tag).To(Equal(t1), "the tag the linker decided under")
				clock.Add(int64(driver.UnlistedSettle))
				reader(ctx)
				Expect(listed()).To(Equal([]string{"v9", "v2"}), "v2 below v9, of the OLH made again")
				settledOn(ctx, "v9")
			},
			Entry("the relist, on squid", cephtest.On(denc.Squid), denc.Squid, "the relist"),
			Entry("the relist, on tentacle", cephtest.On(denc.Tentacle), denc.Tentacle, "the relist"),
			Entry("the transition, on squid", cephtest.On(denc.Squid), denc.Squid, "the transition"),
			Entry("the transition, on tentacle", cephtest.On(denc.Tentacle), denc.Tentacle, "the transition"),
		)

		// v3's delete was refused and its relist ended before its link; a
		// remover of v3 stopped after its prepare; within the tag timeout a
		// delete of v2 is refused. The young DEL keeps v3 from being listed
		// first, v2's relist links v2 current, and the reader past the tag
		// timeout lists v3 below it, where it stays until the key's next write.
		DescribeTable("leaves a held newer version under a young DEL below the older version its relist links",
			func(ctx SpecContext, r denc.Release) {
				open(ctx, r)
				put(ctx, "v1")
				put(ctx, "v2")
				put(ctx, "v3")
				driver.SetRelistBackstopForTest(s, time.Nanosecond)
				concurrent(refusedDelete(ctx, "v3", func() {}))
				driver.SetRelistBackstopForTest(s, 0)
				stoppedRemoval(ctx, "v3")
				noWaits()
				concurrent(refusedDelete(ctx, "v2", func() {}))
				Expect(dataListed("v3")).To(BeFalse(), "v3, under its young DEL, not listed first")
				Expect(currents()).To(Equal([]string{"v2"}))
				clock.Add(int64(driver.UnlistedSettle))
				reader(ctx)
				Expect(pendingDels("v3")).To(BeEmpty(), "the stale DEL, canceled")
				Expect(listed()).To(Equal([]string{"v2", "v3", "v1"}), "v3 below v2")
				Expect(currents()).To(Equal([]string{"v2"}))
				readsKey(ctx, "v2")
				laterPut(ctx)
			},
			Entry("on squid", cephtest.On(denc.Squid), denc.Squid),
			Entry("on tentacle", cephtest.On(denc.Tentacle), denc.Tentacle),
		)

		// A purge deletes every version, so its reader cancels a DEL whatever
		// its age, lists the version and the purge deletes it: nothing of the
		// bucket is left in the data pool, whether the remover stopped or
		// resumes before or after the purge.
		DescribeTable("a purge cancels a DEL whatever its age and leaves nothing of the version",
			func(ctx SpecContext, r denc.Release, how string) {
				open(ctx, r)
				put(ctx, "v1")
				put(ctx, "v2")
				noWaits()
				var rm *remover
				if how == "the remover stopped" {
					concurrent(refusedDelete(ctx, "v2", func() { stoppedRemoval(ctx, "v2") }))
				} else {
					var start func()
					rm, start = newRemover(ctx, "v2", false)
					concurrent(refusedDelete(ctx, "v2", start))
				}
				if how == "a live remover, its head removal before the purge's" {
					Expect(rm.finished()).To(Succeed())
				}
				Expect(purgeBucket(ctx, c, s, rec)).To(Succeed())
				if how == "a live remover, its head removal after the purge's" {
					Expect(rm.finished()).To(Succeed(), "the resumed remover finds the head gone, as a removal that finds it gone answers")
				}
				settle(s)
				var left []string
				for oid := range c.Objects(testDataPool, "") {
					if strings.HasPrefix(oid, putBucketID) {
						left = append(left, oid)
					}
				}
				Expect(left).To(BeEmpty(), "nothing of the bucket left in the data pool")
				Expect(c.Object(rookIndexPool, "", shard)).To(BeNil(), "the index shard")
				Expect(recordObject()).To(BeNil(), "the record object")
			},
			Entry("the remover stopped, on squid", cephtest.On(denc.Squid), denc.Squid, "the remover stopped"),
			Entry("the remover stopped, on tentacle", cephtest.On(denc.Tentacle), denc.Tentacle, "the remover stopped"),
			Entry("a live remover, its head removal before the purge's, on squid", cephtest.On(denc.Squid), denc.Squid, "a live remover, its head removal before the purge's"),
			Entry("a live remover, its head removal before the purge's, on tentacle", cephtest.On(denc.Tentacle), denc.Tentacle, "a live remover, its head removal before the purge's"),
			Entry("a live remover, its head removal after the purge's, on squid", cephtest.On(denc.Squid), denc.Squid, "a live remover, its head removal after the purge's"),
			Entry("a live remover, its head removal after the purge's, on tentacle", cephtest.On(denc.Tentacle), denc.Tentacle, "a live remover, its head removal after the purge's"),
		)

		// The remover's DEL completes after the give-way recorded v2: the
		// reader finds v2 gone and drops the record.
		DescribeTable("a reader drops the record of a version whose removal completed after its give-way",
			func(ctx SpecContext, r denc.Release) {
				open(ctx, r)
				put(ctx, "v1")
				put(ctx, "v2")
				rm, start := newRemover(ctx, "v2", false)
				countWaits(rm)
				concurrent(refusedDelete(ctx, "v2", start))
				rmv, _ := s.UnlistedRemovalsForTest(ctx, rec, version("v2"))
				Expect(rmv).To(ContainElement(driver.RemovalStalled), "the give-way's record")
				Expect(rm.finished()).To(Succeed())
				gone("v2")
				clock.Add(int64(driver.UnlistedSettle))
				Expect(reader(ctx)).To(BeZero())
				Expect(records()).To(BeEmpty(), "the record of a version gone, dropped")
			},
			Entry("on squid", cephtest.On(denc.Squid), denc.Squid),
			Entry("on tentacle", cephtest.On(denc.Tentacle), denc.Tentacle),
		)

		// The reader that canceled the stale DEL and listed v2 takes out of
		// the record the refused removal and the stalled one, and with them
		// the record.
		DescribeTable("a reader that listed the version takes the canceled DEL's removal out of its record",
			func(ctx SpecContext, r denc.Release) {
				open(ctx, r)
				put(ctx, "v1")
				put(ctx, "v2")
				noWaits()
				concurrent(refusedDelete(ctx, "v2", func() { stoppedRemoval(ctx, "v2") }))
				clock.Add(int64(driver.UnlistedSettle))
				Expect(reader(ctx)).To(Equal(1))
				Expect(pendingDels("v2")).To(BeEmpty())
				Expect(records()).To(BeEmpty(), "no removal left in the record, nor the record")
				settledOn(ctx, "v2")
			},
			Entry("on squid", cephtest.On(denc.Squid), denc.Squid),
			Entry("on tentacle", cephtest.On(denc.Tentacle), denc.Tentacle),
		)

		// The epoch-0 relist reads v2's head after its data entry and before
		// its link: a head gone since the round's first read links nothing.
		DescribeTable("the epoch-0 relist links nothing once the version's head is gone since its round began",
			func(ctx SpecContext, r denc.Release) {
				open(ctx, r)
				put(ctx, "v1")
				put(ctx, "v2")
				concurrent(refusedDelete(ctx, "v2", func() {
					afterListing(func() { c.Remove(testDataPool, "", instanceHeadOID(version("v2"))) })
				}))
				settle(s)
				Expect(dataListed("v2")).To(BeFalse(), "v2 not listed with no head")
				_, ok := instanceEntry("v2")
				Expect(ok).To(BeTrue(), "v2's instance entry stays")
				Expect(currents()).To(Equal([]string{"v1"}))
			},
			Entry("on squid", cephtest.On(denc.Squid), denc.Squid),
			Entry("on tentacle", cephtest.On(denc.Tentacle), denc.Tentacle),
		)

		// radosgw's removal of the version a null delete marker demoted,
		// stopped after its prepare: the null relist's link of that version
		// waits, gives way, and loses the round, not the relist; once the DEL
		// is gone the next round links it, and the null data below it.
		DescribeTable("a give-way on the version the null marker demoted loses the round, not the relist",
			func(ctx SpecContext, r denc.Release) {
				open(ctx, r)
				suspend()
				nullPut(ctx, "tag-old", "old")
				rec.Info.Flags &^= meta.BucketVersionsSuspended
				put(ctx, "v1")
				suspend()
				x := s.NewIndexOpForTest(rec, version("v1"), "stopped-v1")
				Expect(x.Prepare(ctx, rgwcls.OpDel)).To(Succeed())
				var sleeps atomic.Int32
				driver.SetCondSleepForTest(s, func(context.Context, time.Duration) error {
					if sleeps.Add(1) == driver.OLHCondBackoffs+1 {
						x.Cancel()
						settle(s)
					}
					return nil
				})
				expect := head(ctx, "")
				at(calls("bucket_link_olh"), 1, func() { attrWrite(ctx, "") })
				_, err := del(ctx, "", op.DeleteParams{Expect: expect})
				concurrent(err)
				settle(s)
				Expect(int(sleeps.Load())).To(BeNumerically(">", driver.OLHCondBackoffs), "the relist went on past the give-way")
				Expect(currents()).To(Equal([]string{"v1"}), "v1 current again")
				Expect(dataListed("")).To(BeTrue(), "the null data, listed below")
				Expect(nullMarker()).To(BeFalse())
				Expect(records()).NotTo(ContainElement(recordOf("v1")), "no record of the demoted version")
			},
			Entry("on squid", cephtest.On(denc.Squid), denc.Squid),
			Entry("on tentacle", cephtest.On(denc.Tentacle), denc.Tentacle),
		)
		// radosgw's remover, stopped after its prepare, left a DEL on v1, the
		// version the null marker demoted, which only radosgw's removal can
		// prepare on while v1 is listed. The null relist's link of v1 gives
		// way every round, a lost round each, and records nothing; a reader of
		// the null data's record cancels DELs on the null data alone. So the
		// marker stays over the key and the null data unlisted, at the refusal
		// and at every pass after.
		DescribeTable("a stale DEL on the version the null marker demoted holds the null relist off at every pass",
			func(ctx SpecContext, r denc.Release) {
				open(ctx, r)
				suspend()
				nullPut(ctx, "tag-old", "old")
				rec.Info.Flags &^= meta.BucketVersionsSuspended
				put(ctx, "v1")
				suspend()
				x := s.NewIndexOpForTest(rec, version("v1"), "stopped-v1")
				Expect(x.Prepare(ctx, rgwcls.OpDel)).To(Succeed())
				noWaits()
				expect := head(ctx, "")
				at(calls("bucket_link_olh"), 1, func() { attrWrite(ctx, "") })
				_, err := del(ctx, "", op.DeleteParams{Expect: expect})
				concurrent(err)
				settle(s)
				held := func(when string) {
					GinkgoHelper()
					Expect(nullMarker()).To(BeTrue(), when+": the null marker stays")
					Expect(dataListed("")).To(BeFalse(), when+": the null data stays unlisted")
					Expect(records()).To(Equal([]string{recordOf("")}), when+": the null data's record alone, none of v1")
					Expect(pendingDels("v1")).To(Equal([]string{"stopped-v1"}), when+": the DEL stays")
					st, serr := s.StatObject(ctx, rec, version(""))
					Expect(serr).NotTo(HaveOccurred())
					Expect(st.Exists).To(BeFalse(), when+": the key reads as deleted")
				}
				held("after the refusal")
				clock.Add(int64(driver.UnlistedSettle))
				n, rerr := s.RelistUnlistedForTest(ctx, rec)
				Expect(rerr).NotTo(HaveOccurred())
				Expect(n).To(BeZero())
				settle(s)
				held("after a reader pass")
			},
			Entry("on squid", cephtest.On(denc.Squid), denc.Squid),
			Entry("on tentacle", cephtest.On(denc.Tentacle), denc.Tentacle),
		)
		// v3's refused delete's relist gave way to a stopped remover's DEL,
		// recording v3 with that DEL stalled. A refused delete of v2 past the
		// tag timeout does not list v3 first, as a stalled removal keeps a
		// version from being listed first: v2 goes current, and the reader
		// later cancels the DEL and lists v3 below it.
		DescribeTable("does not list first a held newer version a give-way recorded, leaving it to a pass",
			func(ctx SpecContext, r denc.Release) {
				open(ctx, r)
				put(ctx, "v1")
				put(ctx, "v2")
				put(ctx, "v3")
				noWaits()
				concurrent(refusedDelete(ctx, "v3", func() { stoppedRemoval(ctx, "v3") }))
				rmv, _ := s.UnlistedRemovalsForTest(ctx, rec, version("v3"))
				Expect(rmv).To(HaveKeyWithValue("stopped-v3", driver.RemovalStalled), "v3's record")
				clock.Add(int64(3 * time.Minute))
				concurrent(refusedDelete(ctx, "v2", func() {}))
				settle(s)
				Expect(pendingDels("v3")).To(Equal([]string{"stopped-v3"}), "v3 not taken up, its DEL left")
				Expect(listed()).To(Equal([]string{"v2", "v1"}), "v2 linked at epoch 0, v3 not listed first")
				clock.Add(int64(driver.UnlistedSettle))
				reader(ctx)
				Expect(pendingDels("v3")).To(BeEmpty(), "the stale DEL, canceled")
				Expect(listed()).To(Equal([]string{"v2", "v3", "v1"}), "v3 below v2")
				Expect(currents()).To(Equal([]string{"v2"}))
			},
			Entry("on squid", cephtest.On(denc.Squid), denc.Squid),
			Entry("on tentacle", cephtest.On(denc.Tentacle), denc.Tentacle),
		)

		// A replay's prune passes over keepCurrent's record, its version
		// listed, whatever its age, while the version is stored, and takes it
		// once the version is gone.
		DescribeTable("the prune keeps a give-way's record while its version is stored",
			func(ctx SpecContext, r denc.Release) {
				open(ctx, r)
				keepGaveWay(ctx)
				clock.Add(int64(driver.UnlistedSettle + time.Minute))
				s.PruneUnlistedForTest(ctx, rec, []meta.ObjKey{version("other")})
				Expect(records()).To(ContainElement(recordOf("v2")), "kept while v2 is stored, though listed and old")
				c.Remove(testDataPool, "", instanceHeadOID(version("v2")))
				s.PruneUnlistedForTest(ctx, rec, []meta.ObjKey{version("other")})
				Expect(records()).NotTo(ContainElement(recordOf("v2")), "taken once v2 is gone")
			},
			Entry("on squid", cephtest.On(denc.Squid), denc.Squid),
			Entry("on tentacle", cephtest.On(denc.Tentacle), denc.Tentacle),
		)
		// v2 is left stored and unlisted with a record, its OLH cleared by
		// that unlink, a later write of the key makes the OLH again, and a
		// second guarded delete of v2 is refused: its replay records the
		// removal it left under the OLH tag it read the log under, the new
		// generation's, and no writer of the record replaces the tag the first
		// record holds. The reader then lists v2 below v9, never current over
		// it.
		DescribeTable("a replay's record keeps the OLH tag of the record it merges into",
			func(ctx SpecContext, r denc.Release, second bool) {
				open(ctx, r)
				put(ctx, "v1")
				put(ctx, "v2")
				_, err := del(ctx, "v1", op.DeleteParams{})
				Expect(err).NotTo(HaveOccurred())
				settle(s)
				t1 := olhEntryTag()
				noWaits()
				expect := head(ctx, "v2")
				at(calls("bucket_unlink_instance"), 1, func() { attrWrite(ctx, "v2") })
				at(clearsOrTrims, 1, func() { stoppedRemoval(ctx, "v2") })
				_, err = del(ctx, "v2", op.DeleteParams{Expect: expect})
				concurrent(err)
				settle(s)
				Expect(olhHead()).To(BeNil(), "the unlink of the key's last version cleared the OLH")
				_, err = s.PutObject(ctx, rec, version("v9"), strings.NewReader("data-v9"), op.PutParams{Attrs: attrs, Size: 7, Tag: "tag-v9"})
				Expect(err).NotTo(HaveOccurred())
				settle(s)
				Expect(olhEntryTag()).NotTo(Equal(t1), "the OLH made again under a fresh tag")
				if second {
					expect2 := head(ctx, "v2")
					at(calls("bucket_unlink_instance"), 1, func() { attrWrite(ctx, "v2") })
					_, derr := del(ctx, "v2", op.DeleteParams{Expect: expect2})
					Expect(derr).To(MatchError(op.ErrConcurrentModification), "the second guarded delete of v2, refused")
					settle(s)
				}
				tag, _ := s.UnlistedOLHTagForTest(ctx, rec, version("v2"))
				Expect(tag).To(Equal(t1), "the record keeps the tag v2's unlink was sent under")
				clock.Add(int64(driver.UnlistedSettle))
				reader(ctx)
				Expect(listed()).To(Equal([]string{"v9", "v2"}), "v2 below v9, of the OLH made again")
				Expect(currents()).To(Equal([]string{"v9"}), "the acknowledged write stays current")
				readsKey(ctx, "v9")
			},
			Entry("the give-way's record alone, on squid", cephtest.On(denc.Squid), denc.Squid, false),
			Entry("the give-way's record alone, on tentacle", cephtest.On(denc.Tentacle), denc.Tentacle, false),
			Entry("a second refused delete recording the new generation's tag, on squid", cephtest.On(denc.Squid), denc.Squid, true),
			Entry("a second refused delete recording the new generation's tag, on tentacle", cephtest.On(denc.Tentacle), denc.Tentacle, true),
		)

		// The fence moves the head's write tag, which every request that read
		// the head holds: a read of head bytes compares it, so one whose state
		// was read before the fence answers 409 with no bytes and is retryable
		// from a fresh state, and an attribute write and a conditional delete
		// holding that state answer 409 too. The data, the mtime and the
		// index entry are as they were.
		DescribeTable("a fence refuses a request that holds the version's pre-fence head state",
			func(ctx SpecContext, r denc.Release) {
				open(ctx, r)
				put(ctx, "v1")
				put(ctx, "v2")
				noWaits()
				concurrent(refusedDelete(ctx, "v2", func() { stoppedRemoval(ctx, "v2") }))
				settle(s)
				st, err := s.StatObject(ctx, rec, version("v2"))
				Expect(err).NotTo(HaveOccurred())
				Expect(st.Exists).To(BeTrue(), "v2 is stored")
				var before strings.Builder
				Expect(s.ReadObject(ctx, st, op.ByteRange{Length: st.Size}, &before)).To(Succeed())
				Expect(before.String()).To(Equal("data-v2"), "the read before the fence")
				clock.Add(int64(driver.UnlistedSettle))
				Expect(reader(ctx)).To(Equal(1), "v2 listed again")
				fresh, err := s.StatObject(ctx, rec, version("v2"))
				Expect(err).NotTo(HaveOccurred())
				Expect(fresh.WriteTag).NotTo(Equal(st.WriteTag), "the head fenced")
				Expect(fresh.Mtime).To(BeTemporally("==", st.Mtime), "the mtime kept")
				var after strings.Builder
				Expect(s.ReadObject(ctx, st, op.ByteRange{Length: st.Size}, &after)).To(MatchError(op.ErrConcurrentModification), "a read holding the pre-fence state")
				Expect(after.String()).To(BeEmpty(), "no bytes of it")
				policy := encode(acl.DefaultPolicy(meta.UserOwner(meta.UserID{ID: "dave"}), "Dave"))
				Expect(s.SetObjectAttrs(ctx, st, map[string][]byte{meta.AttrACL: policy}, nil)).To(MatchError(op.ErrConcurrentModification), "an attribute write holding it")
				_, derr := del(ctx, "v2", op.DeleteParams{Expect: st})
				Expect(derr).To(MatchError(op.ErrConcurrentModification), "a delete given it as its expected state")
				var again strings.Builder
				Expect(s.ReadObject(ctx, fresh, op.ByteRange{Length: fresh.Size}, &again)).To(Succeed(), "a read from a fresh state")
				Expect(again.String()).To(Equal("data-v2"), "the version's data, unchanged")
			},
			Entry("on squid", cephtest.On(denc.Squid), denc.Squid),
			Entry("on tentacle", cephtest.On(denc.Tentacle), denc.Tentacle),
		)

		// A head that carries no write tag, which no release of radosgw or
		// rgw-go writes but a pre-atomic write left, is fenced as any other:
		// a version's removal compares the attr as absent, so a remover that
		// read that head before the fence removes nothing, and one nothing has
		// fenced removes the version.
		DescribeTable("a fence refuses the remover of a head that carries no write tag",
			func(ctx SpecContext, r denc.Release, fenced bool) {
				open(ctx, r)
				put(ctx, "v1")
				put(ctx, "v2")
				noWaits()
				concurrent(refusedDelete(ctx, "v2", func() { stoppedRemoval(ctx, "v2") }))
				settle(s)
				w := radosclient.NewWriteOp()
				w.RmXattr(meta.AttrIDTag)
				pool, perr := c.Pool(ctx, testDataPool, "")
				Expect(perr).NotTo(HaveOccurred())
				_, perr = pool.Write(ctx, instanceHeadOID(version("v2")), w, radosclient.OpFlagNone)
				Expect(perr).NotTo(HaveOccurred())
				st, serr := s.StatObject(ctx, rec, version("v2"))
				Expect(serr).NotTo(HaveOccurred())
				Expect(st.WriteTag).To(BeEmpty(), "v2's head carries no write tag")
				rm, start := newRemover(ctx, "v2", false)
				start()
				if fenced {
					clock.Add(int64(driver.UnlistedSettle))
					Expect(reader(ctx)).To(Equal(1), "v2 listed again")
					Expect(rm.finished()).To(MatchError(op.ErrConcurrentModification), "the resumed remover, fenced")
					Expect(versionHead("v2")).NotTo(BeNil(), "v2's head")
					Expect(dataListed("v2")).To(BeTrue(), "v2 listed")
					settledOn(ctx, "v2")
					return
				}
				Expect(rm.finished()).To(Succeed(), "a removal of a tagless head nothing fenced")
				settle(s)
				Expect(versionHead("v2")).To(BeNil(), "v2's head, removed")
				Expect(dataListed("v2")).To(BeFalse(), "v2's list entry")
			},
			Entry("the reader having fenced it, on squid", cephtest.On(denc.Squid), denc.Squid, true),
			Entry("the reader having fenced it, on tentacle", cephtest.On(denc.Tentacle), denc.Tentacle, true),
			Entry("nothing having fenced it, on squid", cephtest.On(denc.Squid), denc.Squid, false),
			Entry("nothing having fenced it, on tentacle", cephtest.On(denc.Tentacle), denc.Tentacle, false),
		)
		// The version a keepCurrent give-way recorded can be current again
		// before the pass runs, another writer's link having made it so: the
		// reader claims the record, cancels nothing, finds the OLH entry
		// naming the version under the record's tag, and keepCurrent answers
		// that the version is current already, linking nothing of its own. The
		// reader then logs what it left, not a link it did not make, and takes
		// the record.
		DescribeTable("a reader leaves a recorded version keepCurrent found current already, and says so",
			func(ctx SpecContext, r denc.Release) {
				open(ctx, r)
				put(ctx, "v1")
				put(ctx, "v2")
				Expect(instanceCurrent("v2")).To(BeTrue(), "v2 is current")
				Expect(s.WriteRecordForTest(ctx, rec, version("v2"), olhEntryTag(),
					map[string]string{"stopped-v2": driver.RemovalStalled})).To(Succeed())
				clock.Add(int64(driver.UnlistedSettle))
				logs := &syncBuffer{}
				restore := driver.CaptureDebugLog(logs)
				reader(ctx)
				restore()
				Expect(logs.String()).To(ContainSubstring("left a version a linker gave way to as the key's writers left it"))
				Expect(logs.String()).NotTo(ContainSubstring("listed current again a version a linker gave way to"))
				Expect(records()).To(BeEmpty(), "the record, taken")
				Expect(instanceCurrent("v2")).To(BeTrue(), "v2 still current")
				settledOn(ctx, "v2")
			},
			Entry("on squid", cephtest.On(denc.Squid), denc.Squid),
			Entry("on tentacle", cephtest.On(denc.Tentacle), denc.Tentacle),
		)
		// A fence that finds the head of a recorded version gone leaves the
		// reader nothing to link: a link under the tag the record holds would
		// list a version with no head, where the version's own removal is
		// what the record was written for. The reader drops the record
		// instead, linking nothing and canceling nothing, since the fence
		// stops the cancels where they are. The head goes between the
		// reader's read of the version and the fence, which is the window the
		// fence exists to close: versionStored reads what fenceHead reads.
		DescribeTable("a reader drops the record of a version whose head the fence finds gone",
			func(ctx SpecContext, r denc.Release) {
				open(ctx, r)
				keepGaveWay(ctx)
				Expect(versionHead("v2")).NotTo(BeNil(), "v2's head, which the reader reads as stored")
				clock.Add(int64(driver.UnlistedSettle))
				at(claimWrite, 1, func() { c.Remove(testDataPool, "", instanceHeadOID(version("v2"))) })
				logs := &syncBuffer{}
				restore := driver.CaptureDebugLog(logs)
				Expect(reader(ctx)).To(BeZero(), "nothing listed again")
				restore()
				Expect(versionHead("v2")).To(BeNil(), "v2's head went before the fence")
				Expect(records()).To(BeEmpty(), "the record of a version gone, dropped")
				Expect(instanceCurrent("v2")).To(BeFalse(), "nothing linked")
				Expect(pendingDels("v2")).To(Equal([]string{"stopped-v2"}), "the DEL, uncanceled: the fence stopped the cancels")
				Expect(logs.String()).NotTo(ContainSubstring("listed current again a version a linker gave way to"))
				Expect(logs.String()).NotTo(ContainSubstring("did not link it"))
			},
			Entry("on squid", cephtest.On(denc.Squid), denc.Squid),
			Entry("on tentacle", cephtest.On(denc.Tentacle), denc.Tentacle),
		)
		// A record with no OLH tag at all says nothing about the generation
		// its version's epoch belongs to, so the reader links nothing under
		// it: the keepCurrent link runs only under a tag the record holds,
		// never under whatever the OLH entry carries now. Only the null
		// version's linker can write such a record on this code
		// (transitionEpoch answers no tag with no OLH entry), and its reader
		// is relistNull, which takes no tag; the guard is what keeps the
		// generation hole a named version would otherwise fall into closed
		// until task V35 places a version by its own generation.
		DescribeTable("a reader links nothing for a recorded version whose record holds no OLH tag",
			func(ctx SpecContext, r denc.Release) {
				open(ctx, r)
				demotedV2(ctx)
				Expect(s.WriteRecordForTest(ctx, rec, version("v2"), nil,
					map[string]string{"stopped-v2": driver.RemovalStalled})).To(Succeed())
				tag, ok := s.UnlistedOLHTagForTest(ctx, rec, version("v2"))
				Expect([]any{len(tag), ok}).To(Equal([]any{0, true}), "the record holds no OLH tag")
				clock.Add(int64(driver.UnlistedSettle))
				logs := &syncBuffer{}
				restore := driver.CaptureDebugLog(logs)
				reader(ctx)
				restore()
				Expect(instanceCurrent("v2")).To(BeFalse(), "nothing linked under the current OLH tag")
				Expect(olhInfo().Target.Key.Instance).To(Equal("v2"), "the OLH entry still names v2")
				Expect(logs.String()).NotTo(ContainSubstring("listed current again a version a linker gave way to"))
				Expect(records()).To(BeEmpty(), "the record, dropped")
			},
			Entry("on squid", cephtest.On(denc.Squid), denc.Squid),
			Entry("on tentacle", cephtest.On(denc.Tentacle), denc.Tentacle),
		)
	})
})

// completesDel reports whether w sends a bucket index DEL completion.
func completesDel(w *radosclient.WriteOp) bool {
	for _, st := range w.Steps() {
		if x, ok := st.(*radosclient.ExecStep); ok && x.Method == "bucket_complete_op" {
			return rgwcls.DecodeCompleteOp(denc.NewDecoder(x.In)).Op == rgwcls.OpDel
		}
	}
	return false
}

// setsXattr reports whether w sets xattr name.
func setsXattr(w *radosclient.WriteOp, name string) bool {
	for _, st := range w.Steps() {
		if x, ok := st.(*radosclient.SetXattrStep); ok && x.Name == name {
			return true
		}
	}
	return false
}

// radosgwPut is a real radosgw's PUT of k with the data "data-", which stops
// between two of its requests where the spec has it stop. Each method lets it
// go on from its last stop, the first one from its start.
type radosgwPut struct {
	c             *site
	gw            *rgwpause.Gateway
	client        *s3.Client
	shard, olhOID string
	at            *rgwpause.Hold
	done          chan struct{} // closed once it is answered, out and err
	out           *s3.PutObjectOutput
	err           error
}

// stopBefore stops the PUT before the first later request at names.
func (w *radosgwPut) stopBefore(ctx context.Context, at rgwpause.At) {
	GinkgoHelper()
	next := w.gw.Hold(at)
	w.goOn(ctx)
	_, err := next.Reached(ctx)
	Expect(err).NotTo(HaveOccurred(), "radosgw's PUT before %+v", at)
	w.at = next
}

func (w *radosgwPut) goOn(ctx context.Context) {
	GinkgoHelper()
	if w.at != nil {
		Expect(w.at.Release()).To(Succeed())
		return
	}
	go func() {
		defer close(w.done)
		w.out, w.err = w.client.PutObject(ctx, &s3.PutObjectInput{Bucket: aws.String("plain"), Key: aws.String("k"), Body: strings.NewReader("data-")})
	}()
}

// beforeOLH stops the PUT between its version and set_olh: the head is written
// and the index entry complete, which radosgw does not wait for.
func (w *radosgwPut) beforeOLH(ctx context.Context) {
	GinkgoHelper()
	w.stopBefore(ctx, rgwpause.At{Object: w.shard, Step: "exec rgw.bucket_complete_op"})
	w.stopBefore(ctx, rgwpause.At{Object: w.olhOID})
	Eventually(w.c.PendingEntries).WithArguments(rookIndexPool, "", w.shard).WithContext(ctx).
		WithTimeout(10*time.Second).WithPolling(5*time.Millisecond).Should(BeEmpty(), "radosgw's completion")
}

// beforeLink stops the PUT once its OLH modification is pending.
func (w *radosgwPut) beforeLink(ctx context.Context) {
	GinkgoHelper()
	w.stopBefore(ctx, rgwpause.At{Object: w.shard, Step: "exec rgw.bucket_link_olh"})
}

// beforeReplay stops the PUT once its version is linked.
func (w *radosgwPut) beforeReplay(ctx context.Context) {
	GinkgoHelper()
	w.stopBefore(ctx, rgwpause.At{Object: w.shard, Step: "exec rgw.bucket_read_olh_log"})
	sent := slices.DeleteFunc(w.gw.Calls(), func(call rgwpause.Call) bool { return call.Object != w.shard })
	Expect(sent[len(sent)-2].Steps).To(ContainElement("exec rgw.bucket_link_olh"), "the request before %v", sent[len(sent)-1])
}

// finish has the PUT end, and returns its version.
func (w *radosgwPut) finish(ctx context.Context) string {
	GinkgoHelper()
	w.goOn(ctx)
	Eventually(w.done).WithContext(ctx).WithTimeout(30 * time.Second).WithPolling(5 * time.Millisecond).Should(BeClosed())
	Expect(w.err).NotTo(HaveOccurred(), "radosgw's PUT")
	return aws.ToString(w.out.VersionId)
}
