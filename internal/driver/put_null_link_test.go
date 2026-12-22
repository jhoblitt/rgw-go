package driver_test

import (
	"bytes"
	"context"
	"errors"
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
	"github.com/jhoblitt/rgw-go/internal/objectlock"
	"github.com/jhoblitt/rgw-go/internal/op"
	"github.com/jhoblitt/rgw-go/internal/radosclient"
	"github.com/jhoblitt/rgw-go/internal/testutil/fakerados"
)

// The first link of a write of the null version lands on an entry a delete of
// the null data can be removing: the write's head write replaces the data on
// the key's OLH head, so a delete that read that head sends its removal's
// prepare before the link, and a link between that prepare and the removal's
// index completion would list a version the completion then takes from under
// its list entry (linkNull, link_removal.go).
var _ = Describe("the first link of a write of the null version", func() {
	var (
		c      *fakerados.Cluster
		ac     *aroundCluster
		hooks  *writeHooks
		s      *driver.Store
		rec    *op.BucketRecord
		clock  atomic.Int64
		shard  string
		olhOID string
		attrs  map[string][]byte
	)
	now := func() time.Time { return time.Unix(0, clock.Load()).UTC() }
	version := func(instance string) meta.ObjKey { return meta.ObjKey{Name: "k", Instance: instance} }
	open := func(ctx context.Context, r denc.Release) {
		GinkgoHelper()
		var err error
		s, err = driver.Open(ctx, ac, conf(nil), driver.Options{Release: &r})
		Expect(err).NotTo(HaveOccurred())
		driver.SetClock(s, now)
		s.SetReshardWaitForTest(0)
		s.SetRandForTest(fixedRand(putPrefix))
		driver.SetCondSleepForTest(s, func(context.Context, time.Duration) error { return nil })
	}
	BeforeEach(func(ctx SpecContext) {
		clock.Store(time.Date(2026, 11, 29, 12, 0, 0, 0, time.UTC).UnixNano())
		c = newPutCluster()
		c.SetClock(now)
		hooks = &writeHooks{}
		ac = &aroundCluster{Cluster: c}
		ac.set(hooks.around)
		open(ctx, denc.Squid)
		rec = testBucket(putBucketID, 11)
		rec.Info.Flags |= meta.BucketVersioned
		seedShards(c, rec)
		seedRecordInstance(c, rec)
		shard = indexShardOID(rec, "k")
		olhOID = olhHeadOID(version(""))
		attrs = map[string][]byte{meta.AttrACL: encode(acl.DefaultPolicy(alice, "Alice"))}
		DeferCleanup(func() {
			ac.set(nil)
			settle(s)
		})
	})

	suspend := func() { rec.Info.Flags |= meta.BucketVersionsSuspended }
	resume := func() { rec.Info.Flags &^= meta.BucketVersionsSuspended }
	// namedPut is a versioning-enabled PutObject of version instance.
	namedPut := func(ctx context.Context, instance, body string) {
		GinkgoHelper()
		_, err := s.PutObject(ctx, rec, version(instance), strings.NewReader(body),
			op.PutParams{Attrs: attrs, Size: int64(len(body)), Tag: "tag-" + instance})
		Expect(err).NotTo(HaveOccurred(), "the put of version %q", instance)
		settle(s)
	}
	// nullPut is a suspended bucket's PutObject of the null version under
	// write tag tag.
	nullPut := func(ctx context.Context, tag, body string, p op.PutParams) (*op.PutResult, error) {
		p.Attrs, p.Size, p.Tag = attrs, int64(len(body)), tag
		return s.PutObject(ctx, rec, version(""), strings.NewReader(body), p)
	}
	mustNullPut := func(ctx context.Context, tag, body string) {
		GinkgoHelper()
		_, err := nullPut(ctx, tag, body, op.PutParams{})
		Expect(err).NotTo(HaveOccurred(), "the null put under tag %q", tag)
		settle(s)
	}
	head := func(ctx context.Context, instance string) *op.ObjectState {
		GinkgoHelper()
		st, err := s.ReadOLHHeadForTest(ctx, rec, version(instance))
		Expect(err).NotTo(HaveOccurred())
		return st
	}
	del := func(ctx context.Context, instance string, p op.DeleteParams) (*op.DeleteObjectResult, error) {
		return s.DeleteObject(ctx, rec, version(instance), p)
	}
	// links takes a link op of the name, the write op the first link of a
	// version sends.
	links := func(w *radosclient.WriteOp) bool { return callsMethod(w.Steps(), "bucket_link_olh") }
	// fences takes a reader's fence of a head: its write tag compared and set,
	// with no call.
	fences := func(w *radosclient.WriteOp) bool {
		tagged := false
		for _, st := range w.Steps() {
			switch x := st.(type) {
			case *radosclient.ExecStep:
				return false
			case *radosclient.SetXattrStep:
				if x.Name != meta.AttrIDTag {
					return false
				}
				tagged = true
			}
		}
		return tagged
	}
	// listsUploads takes a listing of the uploads of k, the walk of the
	// reader's test of a recorded completion.
	listsUploads := func(o *radosclient.ReadOp) bool {
		for _, st := range o.Steps() {
			if x, ok := st.(*radosclient.ExecStep); ok && x.Method == "bucket_list" &&
				rgwcls.DecodeListOp(denc.NewDecoder(x.In)).FilterPrefix == "_"+meta.NSMultipart+"_k." {
				return true
			}
		}
		return false
	}
	// at arms fn to run once the n-th later write op match takes has landed,
	// and before to run it just before that op.
	at := func(match func(*radosclient.WriteOp) bool, n int, fn func()) {
		hooks.add(&writeHook{match: match, n: n, fn: fn})
	}
	before := func(match func(*radosclient.WriteOp) bool, n int, fn func()) {
		hooks.add(&writeHook{match: match, n: n, before: true, fn: fn})
	}

	olhHead := func() *fakerados.Object { return c.Object(testDataPool, "", olhOID) }
	// nullData is the null version's data on the key's OLH head, nil when the
	// head holds none.
	nullData := func() []byte {
		o := olhHead()
		if o == nil {
			return nil
		}
		if _, ok := o.Xattrs[meta.AttrManifest]; !ok {
			return nil
		}
		return o.Data
	}
	// headTag is the write tag the key's OLH head carries, which a fence moves.
	headTag := func() string {
		if o := olhHead(); o != nil {
			return string(o.Xattrs[meta.AttrIDTag])
		}
		return "<no head>"
	}
	// uploads is the number of multipart uploads the bucket lists.
	uploads := func(ctx context.Context) int {
		GinkgoHelper()
		res, err := s.ListUploads(ctx, rec, op.ListUploadsParams{MaxUploads: 10})
		Expect(err).NotTo(HaveOccurred())
		return len(res.Uploads)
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
	// nullDataListed is the list entries of the null version's data, never a
	// null delete marker's.
	nullDataListed := func() []rgwcls.DirEntry {
		var out []rgwcls.DirEntry
		for _, en := range list() {
			if en.Key.Instance == "" && en.Flags&rgwcls.FlagDeleteMarker == 0 {
				out = append(out, en)
			}
		}
		return out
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
	instanceEntry := func() (rgwcls.DirEntry, bool) {
		return c.InstanceEntry(rookIndexPool, "", shard, rgwcls.ObjKey{Name: "k"})
	}
	// pendingDels is the tags of the DELs pending on the null data entry.
	pendingDels := func() []string {
		en, ok := instanceEntry()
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
	// shardLinks is the link ops sent to k's shard.
	shardLinks := func() []fakerados.RecordedWrite {
		var out []fakerados.RecordedWrite
		for _, w := range c.WritesTo(rookIndexPool, "", shard) {
			if callsMethod(w.Steps(), "bucket_link_olh") {
				out = append(out, w)
			}
		}
		return out
	}
	// linkCmps is the number of OMAP_CMP steps the i-th link op carries.
	linkCmps := func(i int) int {
		GinkgoHelper()
		ws := shardLinks()
		Expect(len(ws)).To(BeNumerically(">", i), "link op %d", i)
		n := 0
		for _, st := range ws[i].Steps() {
			if _, ok := st.(*radosclient.OmapCmpStep); ok {
				n++
			}
		}
		return n
	}
	records := func(ctx context.Context) map[string]string {
		GinkgoHelper()
		out, _ := s.UnlistedRemovalsForTest(ctx, rec, version(""))
		return out
	}
	// cancels is the number of CANCEL completions sent to k's shard, which no
	// link of the null version may send.
	cancels := func() int {
		n := 0
		for _, w := range c.WritesTo(rookIndexPool, "", shard) {
			for _, st := range w.Steps() {
				x, ok := st.(*radosclient.ExecStep)
				if !ok || x.Method != "bucket_complete_op" {
					continue
				}
				if rgwcls.DecodeCompleteOp(denc.NewDecoder(x.In)).Op == rgwcls.OpCancel {
					n++
				}
			}
		}
		return n
	}
	// olhLog is the name's OLH entry's pending log, by epoch.
	olhLog := func() map[uint64][]rgwcls.OLHLogEntry {
		GinkgoHelper()
		e, ok := c.OLHEntry(rookIndexPool, "", shard, "k")
		Expect(ok).To(BeTrue(), "the OLH entry of k")
		return e.PendingLog
	}
	// loggedNullRemovals is the number of removals of the null version the
	// name's OLH log holds.
	loggedNullRemovals := func() int {
		n := 0
		if e, ok := c.OLHEntry(rookIndexPool, "", shard, "k"); ok {
			for _, entries := range e.PendingLog {
				for _, le := range entries {
					if le.Op == rgwcls.OLHOpRemoveInstance && le.Key.Instance == "" {
						n++
					}
				}
			}
		}
		return n
	}
	// headHoldsNullData reports whether the key's OLH head holds the null
	// version's data, which its manifest says (holdsNullData): a multipart
	// completion's head holds no bytes of its own, so the data alone does not.
	headHoldsNullData := func() bool {
		o := olhHead()
		if o == nil {
			return false
		}
		_, ok := o.Xattrs[meta.AttrManifest]
		return ok
	}
	// broken reports V25's review probe P2's state: the null version listed
	// while the key's OLH head holds no null data.
	broken := func() bool { return len(nullDataListed()) > 0 && !headHoldsNullData() }
	readNull := func(ctx context.Context) string {
		GinkgoHelper()
		st, err := s.StatObject(ctx, rec, version(""))
		Expect(err).NotTo(HaveOccurred(), "stat of the null version")
		var b bytes.Buffer
		Expect(s.ReadStoredForTest(ctx, st, 0, st.Size, &b)).To(Succeed())
		return b.String()
	}

	// deleter is another request's delete of the null version, run in its own
	// goroutine: it parks once its removal's prepare has landed, so before the
	// head's removal, or with atCompletion once the head is removed, before
	// the removal's index completion, and goes on at release. Its answer is
	// the delete's.
	type deleter struct {
		parked   chan struct{}
		done     chan error
		release  func()
		finished func() error
	}
	// removalPrepare takes a replay's prepare of the null version's removal.
	removalPrepare := func(w *radosclient.WriteOp) bool {
		k, ok := removalPrepareKey(w)
		return ok && k == ""
	}
	// nullDelCompletion takes a DEL completion of the null data entry.
	nullDelCompletion := func(w *radosclient.WriteOp) bool {
		for _, st := range w.Steps() {
			if e, ok := st.(*radosclient.ExecStep); ok && e.Method == "bucket_complete_op" {
				cp := rgwcls.DecodeCompleteOp(denc.NewDecoder(e.In))
				return cp.Op == rgwcls.OpDel && cp.Key.Instance == ""
			}
		}
		return false
	}
	newDeleter := func(ctx context.Context, instance string, p op.DeleteParams, atCompletion bool) (*deleter, func()) {
		d := &deleter{parked: make(chan struct{}), done: make(chan error, 1)}
		goOn := make(chan struct{})
		d.release = sync.OnceFunc(func() { close(goOn) })
		DeferCleanup(d.release)
		park := func() {
			close(d.parked)
			<-goOn
		}
		if atCompletion {
			before(nullDelCompletion, 1, park)
		} else {
			at(removalPrepare, 1, park)
		}
		var got error
		d.finished = sync.OnceValue(func() error {
			d.release()
			select {
			case got = <-d.done:
			case <-time.After(10 * time.Second):
				got = errors.New("the delete never finished")
			}
			return got
		})
		start := func() {
			GinkgoHelper()
			go func() {
				defer GinkgoRecover()
				_, err := del(ctx, instance, p)
				d.done <- err
			}()
			Eventually(d.parked).WithTimeout(10*time.Second).Should(BeClosed(), "the delete, parked at its removal")
		}
		return d, start
	}
	// finishOnWait has the first backoff a write waits once d parked let d
	// finish, and reports how many backoffs were waited since.
	finishOnWait := func(d *deleter) func() int {
		var waits atomic.Int32
		driver.SetCondSleepForTest(s, func(context.Context, time.Duration) error {
			select {
			case <-d.parked:
				if waits.Add(1) == 1 {
					d.finished() //nolint:errcheck // the spec asserts the delete's own answer
				}
			default:
			}
			return nil
		})
		return func() int { return int(waits.Load()) }
	}
	// countWaits counts the backoffs waited once d parked.
	countWaits := func(d *deleter) func() int {
		var waits atomic.Int32
		driver.SetCondSleepForTest(s, func(context.Context, time.Duration) error {
			select {
			case <-d.parked:
				waits.Add(1)
			default:
			}
			return nil
		})
		return func() int { return int(waits.Load()) }
	}
	// stoppedRemoval is another gateway's removal of the null data that
	// stopped after its prepare: the DEL it left pending on the entry, under
	// tag, which no completion or cancel follows.
	stoppedRemoval := func(ctx context.Context, tag string) *driver.IndexOp {
		GinkgoHelper()
		x := s.NewIndexOpForTest(rec, version(""), tag)
		x.SetBILogFlagsForTest(rgwcls.BILogFlagVersionedOp | rgwcls.BILogNullVersion)
		Expect(x.Prepare(ctx, rgwcls.OpDel)).To(Succeed())
		return x
	}

	// Each linker of the null version is a prepare, which sends whatever the
	// write needs before the delete is armed, and the write itself.
	plainPut := func(context.Context) func(context.Context) {
		return func(ctx context.Context) {
			GinkgoHelper()
			_, err := nullPut(ctx, "tag-new", "new", op.PutParams{})
			Expect(err).NotTo(HaveOccurred(), "the write stands")
		}
	}
	condPut := func(context.Context) func(context.Context) {
		return func(ctx context.Context) {
			GinkgoHelper()
			_, err := nullPut(ctx, "tag-new", "new", op.PutParams{IfMatch: md5hex("old")})
			Expect(err).NotTo(HaveOccurred(), "the write stands")
		}
	}
	// copySelf copies the null version onto itself, which rewrites its head in
	// place and keeps its tails (headWrite.expect).
	copySelf := func(ctx context.Context) func(context.Context) {
		GinkgoHelper()
		from, err := s.PrefetchObject(ctx, rec, version(""))
		Expect(err).NotTo(HaveOccurred())
		return func(ctx context.Context) {
			GinkgoHelper()
			_, cerr := s.CopyObject(ctx, from, rec, version(""), op.CopyParams{Attrs: attrs, ReplaceAttrs: true, Tag: "tx-self"})
			Expect(cerr).NotTo(HaveOccurred(), "the copy stands")
		}
	}
	// newUpload is a one-part upload of the null version, with the parts a
	// completion of it sends.
	newUpload := func(ctx context.Context, twice bool) (*op.Upload, []op.CompletePart) {
		GinkgoHelper()
		s.SetRandForTest(fixedRand("MPUPLOADMPUPLOADMPUPLOADMPUPLOADMP"))
		up, err := s.CreateUpload(ctx, rec, version(""), op.UploadParams{
			Owner: initiator, OwnerName: "Alice", Placement: meta.PlacementRule{Name: "default-placement"},
			Attrs: attrsWithACL(initiator),
		})
		Expect(err).NotTo(HaveOccurred())
		body := bytes.Repeat([]byte("a"), 8)
		pp := op.PutParams{Attrs: map[string][]byte{meta.AttrACL: attrs[meta.AttrACL]}, Size: int64(len(body))}
		part, err := s.PutPart(ctx, up, 1, bytes.NewReader(body), pp)
		Expect(err).NotTo(HaveOccurred())
		if twice {
			// A part sent again finds its first write's stripe and is written
			// again under MultipartPrefix(key, a fresh random), which for a
			// one-part upload becomes the completed head's whole prefix
			// (streamPart, meta.Manifest.Append). What every client retry does.
			part, err = s.PutPart(ctx, up, 1, bytes.NewReader(body), pp)
			Expect(err).NotTo(HaveOccurred(), "the part sent again")
		}
		settle(s)
		return up, []op.CompletePart{{Number: 1, ETag: `"` + part.ETag + `"`}}
	}
	// headPrefix is the object prefix the key's OLH head names, which a part
	// sent again makes the upload's no longer.
	headPrefix := func() string {
		GinkgoHelper()
		o := olhHead()
		Expect(o).NotTo(BeNil(), "the OLH head")
		b, ok := o.Xattrs[meta.AttrManifest]
		Expect(ok).To(BeTrue(), "the head's manifest")
		m := meta.DecodeManifest(denc.NewDecoder(b))
		return m.Prefix
	}
	// completeUpload completes a one-part upload into the null version, whose
	// first link is the completion's own.
	completeUpload := func(ctx context.Context) func(context.Context) {
		GinkgoHelper()
		up, parts := newUpload(ctx, false)
		return func(ctx context.Context) {
			GinkgoHelper()
			_, cerr := s.Complete(ctx, up, parts)
			Expect(cerr).NotTo(HaveOccurred(), "the completion stands")
		}
	}

	// The schedule the review's probe printed: the null write's head write and
	// its index completion have landed, the delete reads that head, unlinks,
	// and its replay sends its removal's prepare before the write's link. The
	// link compares the entry as the write read it, so the prepare refuses it;
	// the next round reads the DEL and waits; the removal completes while the
	// write waits, and the write finds the version gone and answers success
	// with nothing linked and nothing removed.
	DescribeTable("waits for a removal of the null data, finds the version gone and answers success",
		func(ctx SpecContext, r denc.Release, atCompletion bool) {
			open(ctx, r)
			namedPut(ctx, "v1", "one")
			suspend()
			rm, start := newDeleter(ctx, "null", op.DeleteParams{}, atCompletion)
			waits := finishOnWait(rm)
			before(links, 1, start)
			res, err := nullPut(ctx, "tag-null", "null-data", op.PutParams{})
			Expect(err).NotTo(HaveOccurred(), "the write stands: the delete took its version")
			Expect(res.Version).To(BeEmpty(), "the null version has no version id")
			Expect(rm.finished()).To(Succeed(), "the delete")
			Expect(waits()).To(Equal(1), "one backoff waited for the DEL")
			Expect(broken()).To(BeFalse(), "the null version listed with no data on the OLH head")
			settle(s)
			Expect(broken()).To(BeFalse(), "the null version listed with no data on the OLH head")
			Expect(nullDataListed()).To(BeEmpty(), "no list entry names the null version")
			Expect(listed()).To(Equal([]string{"v1"}))
			Expect(olhInfo().Target.Key.Instance).To(Equal("v1"), "the OLH names the version the delete made current")
			Expect(nullData()).To(BeNil(), "the OLH head holds no data")
			Expect(pending()).To(BeEmpty(), "the write's pending modification is canceled")
			_, ok := instanceEntry()
			Expect(ok).To(BeFalse(), "the null data entry")

			By("a later PutObject with versioning enabled links")
			resume()
			namedPut(ctx, "v2", "two")
			Expect(listed()).To(Equal([]string{"v2", "v1"}))

			By("a later null PutObject leaves one list entry for the null version")
			suspend()
			mustNullPut(ctx, "tag-again", "again")
			Expect(nullDataListed()).To(HaveLen(1))
			Expect(currents()).To(Equal([]string{""}))
			Expect(readNull(ctx)).To(Equal("again"))
			Expect(broken()).To(BeFalse(), "the null version listed with no data on the OLH head")
		},
		Entry("the removal parked after its prepare, before its head removal, on Squid", denc.Squid, false),
		Entry("the removal parked after its prepare, before its head removal, on Tentacle", denc.Tentacle, false),
		Entry("the removal parked before its index completion, on Squid", denc.Squid, true),
		Entry("the removal parked before its index completion, on Tentacle", denc.Tentacle, true),
	)

	// Every write that ends in the first link of the null version waits:
	// PutObject, a CopyObject of the null version onto itself, which rewrites
	// its head in place, CompleteMultipartUpload's first link, and a
	// conditional PutObject, whose condition writeNullVersion checks at its
	// head write and whose link carries none (linkCond).
	DescribeTable("waits and gives way for each linker of the null version",
		func(ctx SpecContext, r denc.Release, prepare func(ctx context.Context) func(ctx context.Context)) {
			open(ctx, r)
			namedPut(ctx, "v1", "one")
			suspend()
			mustNullPut(ctx, "tag-old", "old")
			// Whatever the linker needs before it writes is sent before the
			// delete is armed, so the delete parks at the link's own round.
			linker := prepare(ctx)
			rm, start := newDeleter(ctx, "null", op.DeleteParams{}, false)
			waits := finishOnWait(rm)
			before(links, 1, start)
			linker(ctx)
			Expect(rm.finished()).To(Succeed(), "the delete")
			Expect(waits()).To(Equal(1), "one backoff waited for the DEL")
			settle(s)
			Expect(nullDataListed()).To(BeEmpty(), "no list entry names the null version")
			Expect(olhInfo().Target.Key.Instance).To(Equal("v1"), "the OLH names the version the delete made current")
			Expect(nullData()).To(BeNil(), "the OLH head holds no data")
			Expect(pending()).To(BeEmpty(), "no pending modification is left")
		},
		Entry("PutObject on Squid", denc.Squid, plainPut),
		Entry("PutObject on Tentacle", denc.Tentacle, plainPut),
		Entry("a conditional PutObject on Squid", denc.Squid, condPut),
		Entry("a conditional PutObject on Tentacle", denc.Tentacle, condPut),
		Entry("a CopyObject of the null version onto itself on Squid", denc.Squid, copySelf),
		Entry("a CopyObject of the null version onto itself on Tentacle", denc.Tentacle, copySelf),
		Entry("CompleteMultipartUpload on Squid", denc.Squid, completeUpload),
		Entry("CompleteMultipartUpload on Tentacle", denc.Tentacle, completeUpload),
	)

	// A delete marker of a suspended bucket is linked over the null data,
	// whose removal the class logs with the link, so its replay removes that
	// data through the same removal.
	DescribeTable("waits for the removal a null delete marker's link logs, and answers success",
		func(ctx SpecContext, r denc.Release) {
			open(ctx, r)
			namedPut(ctx, "v1", "one")
			suspend()
			rm, start := newDeleter(ctx, "", op.DeleteParams{}, false)
			waits := finishOnWait(rm)
			before(links, 1, start)
			_, err := nullPut(ctx, "tag-null", "null-data", op.PutParams{})
			Expect(err).NotTo(HaveOccurred(), "the write stands: the marker's removal took its version")
			Expect(rm.finished()).To(Succeed(), "the delete")
			Expect(waits()).To(Equal(1), "one backoff waited for the DEL")
			settle(s)
			Expect(nullDataListed()).To(BeEmpty(), "no list entry names the null version's data")
			Expect(nullData()).To(BeNil(), "the OLH head holds no data")
			Expect(currents()).To(Equal([]string{""}), "the null delete marker is current")
			Expect(pending()).To(BeEmpty(), "the write's pending modification is canceled")
		},
		Entry("on Squid", denc.Squid),
		Entry("on Tentacle", denc.Tentacle),
	)

	// Lifecycle's expiration of the current version removes the null data
	// through a DeleteObject carrying the version as read again and its
	// listing's ETag and mtime (lcBucket.removeVersion,
	// internal/driver/lc_actions.go), a guarded removal.
	DescribeTable("waits for the removal lifecycle's expiration of the current version sends",
		func(ctx SpecContext, r denc.Release) {
			open(ctx, r)
			namedPut(ctx, "v1", "one")
			suspend()
			mustNullPut(ctx, "tag-old", "old")
			st := head(ctx, "")
			en := nullDataListed()
			Expect(en).To(HaveLen(1))
			p := op.DeleteParams{
				UnmodifiedSince: en[0].Meta.Mtime, IfMatchLastModified: en[0].Meta.Mtime,
				IfMatch: en[0].Meta.ETag, Expect: st,
			}
			// Its conditions judge the version the pass listed, so it reads
			// the head and unlinks before the write replaces that head, and
			// its removal is guarded on the write tag it read there: the
			// write's head write refuses it.
			rm, start := newDeleter(ctx, "null", p, false)
			start()
			waits := finishOnWait(rm)
			_, err := nullPut(ctx, "tag-new", "new", op.PutParams{})
			Expect(err).NotTo(HaveOccurred(), "the write links once the removal is refused")
			// The delete's own relist of the version whose removal was refused
			// backs off and links too, so neither count is the write's alone.
			Expect(waits()).To(BeNumerically(">=", 1), "the write waited for the DEL")
			Expect(rm.finished()).To(MatchError(op.ErrConcurrentModification), "lifecycle's delete, its removal refused")
			settle(s)
			Expect(nullDataListed()).To(HaveLen(1), "the write's data is listed, once")
			Expect(currents()).To(Equal([]string{""}))
			Expect(nullData()).To(Equal([]byte("new")), "the write's data")
			Expect(readNull(ctx)).To(Equal("new"))
			Expect(pendingDels()).To(BeEmpty(), "the refused removal canceled its prepare")
		},
		Entry("on Squid", denc.Squid),
		Entry("on Tentacle", denc.Tentacle),
	)

	DescribeTable("answers 503 SlowDown, links nothing and records the version when the removal is held past its wait",
		func(ctx SpecContext, r denc.Release) {
			open(ctx, r)
			namedPut(ctx, "v1", "one")
			suspend()
			rm, start := newDeleter(ctx, "null", op.DeleteParams{}, false)
			waits := countWaits(rm)
			// The write's own pending modification stands on the head from its
			// head write; the parked delete's stands beside it until its
			// replay ends.
			var mine []string
			before(links, 1, func() {
				mine = pending()
				start()
			})
			_, err := nullPut(ctx, "tag-null", "null-data", op.PutParams{})
			Expect(err).To(MatchError(op.ErrSlowDown), "the version is not gone, and the write is not acknowledged")
			Expect(waits()).To(Equal(driver.OLHCondBackoffs), "every backoff of the wait")
			Expect(nullDataListed()).To(BeEmpty(), "nothing linked")
			Expect(nullData()).To(Equal([]byte("null-data")), "the write's data stays as the removal leaves it")
			Expect(mine).To(HaveLen(1), "the write's pending modification stood on the head")
			Expect(pending()).NotTo(ContainElement(mine[0]), "the write's pending modification is canceled")
			Expect(records(ctx)).To(Equal(map[string]string{pendingDels()[0]: driver.RemovalStalled}),
				"the version recorded under the DEL's prepare tag")

			By("the key as the delete leaves it once the removal completes")
			Expect(rm.finished()).To(Succeed(), "the delete")
			settle(s)
			Expect(nullData()).To(BeNil(), "the OLH head holds no data")
			Expect(listed()).To(Equal([]string{"v1"}))
			Expect(pending()).To(BeEmpty(), "no pending modification is left")

			By("the write sent again")
			driver.SetCondSleepForTest(s, func(context.Context, time.Duration) error { return nil })
			mustNullPut(ctx, "tag-again", "again")
			Expect(nullDataListed()).To(HaveLen(1))
			Expect(currents()).To(Equal([]string{""}))
			Expect(readNull(ctx)).To(Equal("again"))
		},
		Entry("on Squid", denc.Squid),
		Entry("on Tentacle", denc.Tentacle),
	)

	// The trace the task settles: the write sent again after a 503 replaces,
	// with its own head write, the data the held removal read. An unguarded removal's
	// replay reads its pass again from a fresh head once a writer's guard has
	// refused it (applyOLHLog), and so takes the retry's data: the retry then
	// stands as any write whose version a delete removed before its link does
	// (versionTaken), with nothing linked and no entry left behind it. A
	// guarded removal, lifecycle's, cannot take it: its head op compares the
	// tag it read, and the retry's data is listed instead.
	DescribeTable("answers the write sent again after a 503 as a write whose data the removal took, leaving no entry without data",
		func(ctx SpecContext, r denc.Release) {
			open(ctx, r)
			namedPut(ctx, "v1", "one")
			suspend()
			rm, start := newDeleter(ctx, "null", op.DeleteParams{}, false)
			countWaits(rm)
			before(links, 1, start)
			_, err := nullPut(ctx, "tag-first", "first", op.PutParams{})
			Expect(err).To(MatchError(op.ErrSlowDown))
			Expect(pendingDels()).To(HaveLen(1), "the removal's DEL is still pending")

			By("the write sent again, which lets the removal go on while it waits")
			finishOnWait(rm)
			base := len(shardLinks())
			res, err := nullPut(ctx, "tag-second", "second", op.PutParams{})
			Expect(err).NotTo(HaveOccurred(), "the write stands: the removal took its data")
			Expect(res.Version).To(BeEmpty())
			Expect(rm.finished()).To(Succeed(), "the delete, whose replay read the head again and removed the retry's data")
			settle(s)
			Expect(len(shardLinks())-base).To(BeZero(), "the retry links nothing")
			Expect(nullDataListed()).To(BeEmpty(), "no list entry names the null version")
			_, ok := instanceEntry()
			Expect(ok).To(BeFalse(), "no entry is left without data")
			Expect(nullData()).To(BeNil(), "the OLH head holds no data")
			Expect(olhInfo().Target.Key.Instance).To(Equal("v1"), "the OLH names the version the delete made current")
			Expect(pendingDels()).To(BeEmpty())
			Expect(olhLog()).To(BeEmpty(), "no removal of the null version is left in the log")
		},
		Entry("on Squid", denc.Squid),
		Entry("on Tentacle", denc.Tentacle),
	)

	// A prepare landing between the write's read of the entry and its link
	// refuses that link: the link's op compares the entry as read. The next
	// round reads the DEL, waits, and links once the removal is canceled.
	DescribeTable("has its link refused by a prepare landing after its read of the entry, and links once the removal is canceled",
		func(ctx SpecContext, r denc.Release) {
			open(ctx, r)
			namedPut(ctx, "v1", "one")
			suspend()
			base := len(shardLinks())
			var rm *driver.IndexOp
			before(links, 1, func() { rm = stoppedRemoval(ctx, "go-other-gateway") })
			var waits atomic.Int32
			driver.SetCondSleepForTest(s, func(context.Context, time.Duration) error {
				if waits.Add(1) == 1 {
					rm.Cancel()
					settle(s)
				}
				return nil
			})
			_, err := nullPut(ctx, "tag-null", "null-data", op.PutParams{})
			Expect(err).NotTo(HaveOccurred(), "the write links once the removal is canceled")
			Expect(int(waits.Load())).To(Equal(1), "one backoff waited for the DEL")
			Expect(len(shardLinks())-base).To(Equal(2), "the first link was refused, and the second landed")
			Expect(linkCmps(base)).To(Equal(1), "the link compares the entry as read")
			settle(s)
			Expect(nullDataListed()).To(HaveLen(1), "one list entry for the null version")
			Expect(currents()).To(Equal([]string{""}))
			Expect(readNull(ctx)).To(Equal("null-data"))
			Expect(pendingDels()).To(BeEmpty())
			Expect(records(ctx)).To(BeEmpty(), "a link that landed records nothing")
		},
		Entry("on Squid", denc.Squid),
		Entry("on Tentacle", denc.Tentacle),
	)

	// An entry gone while the head still holds the write was removed by no
	// removal of the write's own data, and keeps the answer the write has
	// today: the link meets the class's ENOENT and `versionTaken` finds the
	// write still stored.
	DescribeTable("answers NoSuchKey when the entry goes while the head still holds the write",
		func(ctx SpecContext, r denc.Release) {
			open(ctx, r)
			namedPut(ctx, "v1", "one")
			suspend()
			var rm *driver.IndexOp
			before(links, 1, func() { rm = stoppedRemoval(ctx, "go-other-gateway") })
			var waits atomic.Int32
			driver.SetCondSleepForTest(s, func(context.Context, time.Duration) error {
				if waits.Add(1) == 1 {
					// The DEL's own completion takes the entry out, leaving
					// the write's data on the OLH head.
					rm.CompleteDel(rgwcls.EntryVer{Pool: -1}, now())
					settle(s)
				}
				return nil
			})
			_, err := nullPut(ctx, "tag-null", "null-data", op.PutParams{})
			Expect(err).To(MatchError(op.ErrNoSuchKey))
			Expect(int(waits.Load())).To(Equal(1), "one backoff waited for the DEL")
			settle(s)
			Expect(nullDataListed()).To(BeEmpty(), "nothing linked")
			Expect(nullData()).To(Equal([]byte("null-data")), "the write's data is left on the head")
			Expect(records(ctx)).To(BeEmpty(), "an entry gone records nothing")
		},
		Entry("on Squid", denc.Squid),
		Entry("on Tentacle", denc.Tentacle),
	)

	// A write cancels no removal, whatever its age: it cannot tell a removal
	// its own head write has already refused from one that read the head that
	// write left, and it cannot fence (linkNull). The record's consumer, which
	// fences before it cancels, is what repairs the key.
	Describe("a remover that stopped after its prepare", func() {
		DescribeTable("is given way to, never canceled, and the record's consumer lists the version again",
			func(ctx SpecContext, r denc.Release) {
				open(ctx, r)
				namedPut(ctx, "v1", "one")
				suspend()
				stoppedRemoval(ctx, "go-stopped")
				base := cancels()

				By("a write sent again before the tag timeout")
				_, err := nullPut(ctx, "tag-young", "young", op.PutParams{})
				Expect(err).To(MatchError(op.ErrSlowDown), "a DEL pending past the wait is given way to")
				Expect(pendingDels()).To(Equal([]string{"go-stopped"}))
				Expect(records(ctx)).To(Equal(map[string]string{"go-stopped": driver.RemovalStalled}))
				// Its first round gave way, before any link of its own, so the
				// modification its head write inited is its to cancel.
				Expect(pending()).To(BeEmpty(), "the write's pending modification is canceled")

				By("a write sent again after the tag timeout")
				clock.Add(int64(130 * time.Second))
				_, aerr := nullPut(ctx, "tag-old-enough", "old-enough", op.PutParams{})
				Expect(aerr).To(MatchError(op.ErrSlowDown), "a stale DEL is given way to too")
				Expect(pendingDels()).To(Equal([]string{"go-stopped"}), "the DEL is left for the record's consumer")
				Expect(nullDataListed()).To(BeEmpty(), "nothing linked")
				Expect(cancels()-base).To(BeZero(), "the write cancels nothing")
				Expect(nullData()).To(Equal([]byte("old-enough")), "its data stays as the removal leaves it")

				By("the record's consumer fencing the remover, canceling the DEL and listing the version")
				clock.Add(int64(driver.UnlistedSettle))
				n, rerr := s.RelistUnlistedForTest(ctx, rec)
				Expect(rerr).NotTo(HaveOccurred())
				Expect(n).To(Equal(1), "the version listed again")
				Expect(pendingDels()).To(BeEmpty(), "the consumer canceled the stale DEL")
				Expect(cancels()-base).NotTo(BeZero(), "the consumer's cancel, which the write did not send")
				// The relist lists the version again at its own epoch, which
				// leaves a newer version current, as a relist after a refused
				// removal does.
				Expect(nullDataListed()).To(HaveLen(1), "the version the write stored is listed")
				Expect(nullDataListed()[0].Tag).To(Equal("tag-old-enough"), "the write's own entry")
				Expect(nullData()).To(Equal([]byte("old-enough")), "its data")
				Expect(records(ctx)).To(BeEmpty(), "the record is dropped")
				Expect(broken()).To(BeFalse(), "the null version listed with no data on the OLH head")
			},
			Entry("on Squid", denc.Squid),
			Entry("on Tentacle", denc.Tentacle),
		)

		// A CompleteMultipartUpload of the null version records its write tag
		// on its meta object before its head write, and for the null version
		// that tag is the only thing that says the completion took effect
		// (recordedCompleted). So the record's consumer leaves such a head
		// unfenced while the upload can still be retried or aborted
		// (recordedCompletionHeld), and fences once the upload is gone.
		DescribeTable("leaves the head of a null completion answered 503 unfenced, so the upload stays retryable and abortable",
			func(ctx SpecContext, r denc.Release, twice bool) {
				open(ctx, r)
				namedPut(ctx, "v1", "one")
				suspend()
				up, parts := newUpload(ctx, twice)
				stoppedRemoval(ctx, "go-stopped")
				tag := headTag()

				By("the completion answered 503, its version recorded")
				_, cerr := s.Complete(ctx, up, parts)
				Expect(cerr).To(MatchError(op.ErrSlowDown))
				Expect(records(ctx)).To(Equal(map[string]string{"go-stopped": driver.RemovalStalled}))
				Expect(headTag()).NotTo(Equal(tag), "the completion's head write landed")
				completed := headTag()
				if twice {
					Expect(headPrefix()).NotTo(Equal("k."+up.ID), "a part sent again leaves the head naming no upload id")
				} else {
					Expect(headPrefix()).To(Equal("k."+up.ID), "the head names the upload")
				}

				By("a retry before any pass of the record's consumer")
				_, rerr := s.Complete(ctx, up, parts)
				Expect(rerr).To(MatchError(op.ErrInternalError), "the retry's link gives way to the same DEL")
				Expect(uploads(ctx)).To(Equal(1), "the upload is kept")

				By("a pass of the record's consumer, which does not fence the head")
				clock.Add(int64(130 * time.Second))
				clock.Add(int64(driver.UnlistedSettle))
				// A fence draws a fresh write tag, which fixedRand would make
				// the one the completion already wrote.
				s.SetRandForTest(fixedRand("FENCEFENCEFENCEFENCEFENCEFENCEFEN"))
				n, perr := s.RelistUnlistedForTest(ctx, rec)
				Expect(perr).NotTo(HaveOccurred())
				Expect(n).To(BeZero(), "nothing listed again")
				Expect(headTag()).To(Equal(completed), "the head still carries the completion's write tag")
				Expect(pendingDels()).To(Equal([]string{"go-stopped"}), "nothing canceled")
				Expect(records(ctx)).To(Equal(map[string]string{"go-stopped": driver.RemovalStalled}), "the record is kept")

				By("the abort, which reclaims the upload")
				Expect(s.Abort(ctx, up)).To(Succeed())
				settle(s)
				Expect(uploads(ctx)).To(BeZero(), "the upload is gone")

				By("a pass of the record's consumer once the upload is gone")
				n, perr = s.RelistUnlistedForTest(ctx, rec)
				Expect(perr).NotTo(HaveOccurred())
				Expect(n).To(Equal(1), "the version listed again")
				Expect(headTag()).NotTo(Equal(completed), "the head is fenced now")
				Expect(pendingDels()).To(BeEmpty(), "the stale DEL is canceled")
				Expect(nullDataListed()).To(HaveLen(1), "the completion's data is listed")
				Expect(records(ctx)).To(BeEmpty(), "the record is dropped")
				Expect(broken()).To(BeFalse(), "the null version listed with no data on the OLH head")
			},
			Entry("the part sent once, on Squid", denc.Squid, false),
			Entry("the part sent once, on Tentacle", denc.Tentacle, false),
			Entry("the part sent again, on Squid", denc.Squid, true),
			Entry("the part sent again, on Tentacle", denc.Tentacle, true),
		)

		// A retry gives way to the DEL that holds the repair, so it does not
		// release the fence; a later null write does, though its own answer is
		// 503, since its head write replaces the tag the upload's record names.
		DescribeTable("keeps such a head unfenced through the upload's retries, until another null write replaces it",
			func(ctx SpecContext, r denc.Release) {
				open(ctx, r)
				namedPut(ctx, "v1", "one")
				suspend()
				up, parts := newUpload(ctx, false)
				s.SetRandForTest(uniqueRand())
				stoppedRemoval(ctx, "go-stopped")
				_, err := s.Complete(ctx, up, parts)
				Expect(err).To(MatchError(op.ErrSlowDown))
				clock.Add(int64(130 * time.Second))
				for range 2 {
					clock.Add(int64(driver.UnlistedSettle))
					n, perr := s.RelistUnlistedForTest(ctx, rec)
					Expect(perr).NotTo(HaveOccurred())
					Expect(n).To(BeZero(), "nothing listed again")
					_, err = s.Complete(ctx, up, parts)
					Expect(err).To(MatchError(op.ErrInternalError), "the retry's link gives way to the same DEL")
					Expect(pendingDels()).To(Equal([]string{"go-stopped"}), "nothing canceled")
				}

				_, err = nullPut(ctx, "tag-over", "over", op.PutParams{})
				Expect(err).To(MatchError(op.ErrSlowDown), "the null write that replaces the head")
				clock.Add(int64(driver.UnlistedSettle))
				n, err := s.RelistUnlistedForTest(ctx, rec)
				Expect(err).NotTo(HaveOccurred())
				Expect(n).To(Equal(1), "the version listed again")
				Expect(pendingDels()).To(BeEmpty(), "the stale DEL is canceled")
				Expect(uploads(ctx)).To(Equal(1), "with the upload neither completed nor aborted")
				mustNullPut(ctx, "tag-after", "after")
				Expect(s.Abort(ctx, up)).To(Succeed())
				settle(s)
				Expect(uploads(ctx)).To(BeZero(), "the upload is gone")
				Expect(readNull(ctx)).To(Equal("after"))
			},
			Entry("on Squid", denc.Squid),
			Entry("on Tentacle", denc.Tentacle),
		)

		// aged takes the clock past the shard's tag timeout and the age a pass
		// acts on a record at.
		aged := func() { clock.Add(int64(130*time.Second) + int64(driver.UnlistedSettle)) }
		// duringCancel arms fn to run just before the reader cancels the DEL
		// under tag, after its last read of the head, and runs the reader. The
		// remover's own cancel of that DEL, sent outside the pass, does not
		// run it.
		duringCancel := func(ctx context.Context, tag string, fn func()) {
			GinkgoHelper()
			var inPass atomic.Bool
			ran := false
			before(func(w *radosclient.WriteOp) bool {
				for _, st := range w.Steps() {
					if e, ok := st.(*radosclient.ExecStep); ok && e.Method == "bucket_complete_op" {
						cp := rgwcls.DecodeCompleteOp(denc.NewDecoder(e.In))
						return inPass.Load() && cp.Op == rgwcls.OpCancel && cp.Tag == tag
					}
				}
				return false
			}, 1, func() {
				ran = true
				fn()
			})
			inPass.Store(true)
			_, err := s.RelistUnlistedForTest(ctx, rec)
			inPass.Store(false)
			Expect(err).NotTo(HaveOccurred())
			Expect(ran).To(BeTrue(), "the reader cancels the DEL")
		}
		// overPut is a null write that lands its head and gives way to the DEL.
		overPut := func(ctx context.Context, tag string) {
			GinkgoHelper()
			_, err := nullPut(ctx, tag, "data-"+tag, op.PutParams{})
			Expect(err).To(MatchError(op.ErrSlowDown), "the null write under tag %q", tag)
		}
		// sound checks that no entry of the null version stands over no data,
		// and that the key takes the next null write.
		sound := func(ctx context.Context) {
			GinkgoHelper()
			Expect(broken()).To(BeFalse(), "the null version listed with no data on the OLH head")
			if en, ok := instanceEntry(); ok && en.Exists {
				Expect(headHoldsNullData()).To(BeTrue(), "an index entry that exists over no data")
			}
			mustNullPut(ctx, "tag-after", "after")
			Expect(nullDataListed()).To(HaveLen(1))
			Expect(readNull(ctx)).To(Equal("after"))
		}
		// pass is a lifecycle pass or bucket delete's reader, which judges the
		// head, and purge a purge's, which does not.
		pass := func(ctx context.Context) (int, error) { return s.RelistUnlistedForTest(ctx, rec) }
		purge := func(ctx context.Context) (int, error) { return s.RelistUnlisted(ctx, rec) }

		// The reader judges the head by the write tag it read before it walked
		// the key's uploads, so a write landing during the walk, or between
		// the walk and the fence, leaves a head it never judged. Its fence
		// compares the judged tag in its own op, so that head keeps its tag,
		// which already refuses the DEL's remover, and the reader cancels the
		// DEL and lists the version as that write left it.
		DescribeTable("repairs the key without fencing the head a write put over the one it judged",
			func(ctx SpecContext, r denc.Release, when, by string) {
				open(ctx, r)
				rec.Info.Quota = meta.Quota{MaxSize: -1, MaxObjects: -1, Enabled: true}
				namedPut(ctx, "v1", "one")
				suspend()
				up, parts := newUpload(ctx, false)
				s.SetRandForTest(uniqueRand())
				stoppedRemoval(ctx, "go-stopped")
				overPut(ctx, "tag-judged")
				aged()

				var moves atomic.Int32
				var judged, moved string
				move := func() {
					if moves.Add(1) != 1 {
						return
					}
					judged = headTag()
					if by == "completion" {
						_, merr := s.Complete(ctx, up, parts)
						Expect(merr).To(MatchError(op.ErrSlowDown), "the completion, its link giving way to the same DEL")
					} else {
						overPut(ctx, "tag-over")
					}
					moved = headTag()
				}
				if when == "walk" {
					ac.setBeforeRead(func(o *radosclient.ReadOp) {
						if listsUploads(o) {
							move()
						}
					})
					DeferCleanup(func() { ac.setBeforeRead(nil) })
				} else {
					before(fences, 1, move)
				}
				n, err := pass(ctx)
				ac.setBeforeRead(nil)
				settle(s)
				Expect(err).NotTo(HaveOccurred())
				Expect(judged).To(HavePrefix("tag-judged"), "the write landed after the pass read the head")
				Expect(moved).NotTo(Equal(judged), "over the head it judged")
				Expect(headTag()).To(Equal(moved), "the head it never judged is not fenced")
				Expect(pendingDels()).To(BeEmpty(), "the stale DEL is canceled")
				Expect(n).To(Equal(1), "the version listed again")
				Expect(nullDataListed()).To(HaveLen(1))
				Expect(records(ctx)).To(BeEmpty(), "the record is dropped")

				if by == "completion" {
					By("the upload, whose retry finishes it")
					_, cerr := s.Complete(ctx, up, parts)
					Expect(cerr).NotTo(HaveOccurred())
				} else {
					Expect(s.Abort(ctx, up)).To(Succeed())
				}
				settle(s)
				Expect(uploads(ctx)).To(BeZero(), "the upload is gone")
				sound(ctx)
			},
			Entry("by a completion during the walk, on Squid", denc.Squid, "walk", "completion"),
			Entry("by a completion during the walk, on Tentacle", denc.Tentacle, "walk", "completion"),
			Entry("by a completion between the walk and the fence, on Squid", denc.Squid, "fence", "completion"),
			Entry("by a completion between the walk and the fence, on Tentacle", denc.Tentacle, "fence", "completion"),
			Entry("by a PutObject during the walk, on Squid", denc.Squid, "walk", "put"),
			Entry("by a PutObject during the walk, on Tentacle", denc.Tentacle, "walk", "put"),
		)

		DescribeTable("repairs the key though a null write lands inside every pass",
			func(ctx SpecContext, r denc.Release) {
				open(ctx, r)
				namedPut(ctx, "v1", "one")
				suspend()
				s.SetRandForTest(uniqueRand())
				for i := range 3 {
					del := fmt.Sprintf("go-stopped-%d", i)
					stoppedRemoval(ctx, del)
					overPut(ctx, fmt.Sprintf("tag-judged-%d", i))
					aged()
					in := fmt.Sprintf("tag-in-%d", i)
					before(fences, 1, func() { overPut(ctx, in) })
					n, err := pass(ctx)
					Expect(err).NotTo(HaveOccurred())
					settle(s)
					if i == 0 {
						Expect(n).To(Equal(1), "the version, listed from the first pass on")
					}
					Expect(nullDataListed()).To(HaveLen(1), "pass %d", i)
					Expect(pendingDels()).To(BeEmpty(), "pass %d cancels the DEL", i)
					Expect(headTag()).To(HavePrefix(in), "pass %d leaves the write's tag", i)
				}
				sound(ctx)
			},
			Entry("on Squid", denc.Squid),
			Entry("on Tentacle", denc.Tentacle),
		)

		// stalled parks a live delete of the null version after its prepare,
		// having read the head of the write that gave way to it: nothing but
		// the reader refuses that remover.
		stalled := func(ctx context.Context) *deleter {
			GinkgoHelper()
			namedPut(ctx, "v1", "one")
			suspend()
			mustNullPut(ctx, "tag-old", "old")
			s.SetRandForTest(uniqueRand())
			rm, start := newDeleter(ctx, "null", op.DeleteParams{}, false)
			before(links, 1, start)
			overPut(ctx, "tag-judged")
			aged()
			return rm
		}

		// The remover itself moves the head: it resumes before the fence,
		// passes its own compare and is parked before its index completion. A
		// cancel of its DEL there would have the class refuse that completion,
		// and leave the entry existing over no data.
		DescribeTable("cancels nothing once the stalled remover itself has taken the data it judged",
			func(ctx SpecContext, r denc.Release, purging, over bool) {
				open(ctx, r)
				run := pass
				if purging {
					run = purge
				}
				rm := stalled(ctx)
				atDel, goOn := make(chan struct{}), make(chan struct{})
				release := sync.OnceFunc(func() { close(goOn) })
				DeferCleanup(release)
				before(nullDelCompletion, 1, func() {
					close(atDel)
					<-goOn
				})
				before(fences, 1, func() {
					rm.release()
					Eventually(atDel).WithTimeout(10*time.Second).Should(BeClosed(), "the remover, the data taken")
					if over {
						overPut(ctx, "tag-over")
					}
				})
				base := cancels()
				_, err := run(ctx)
				Expect(err).NotTo(HaveOccurred())
				if !over {
					Expect(cancels()-base).To(BeZero(), "the DEL of a removal that took the data")
					Expect(records(ctx)).To(BeEmpty(), "the record of a version gone")
				}
				release()
				Expect(rm.finished()).To(Succeed(), "the delete")
				settle(s)
				if over {
					// The relist gives way to the delete's logged removal
					// until its replay is over, so a later pass lists it.
					aged()
					_, err = run(ctx)
					Expect(err).NotTo(HaveOccurred())
					Expect(nullData()).To(Equal([]byte("data-tag-over")), "the later write's data")
					Expect(nullDataListed()).To(HaveLen(1), "listed")
				} else {
					_, ok := instanceEntry()
					Expect(ok).To(BeFalse(), "the remover's completion took the entry")
				}
				sound(ctx)
			},
			Entry("on Squid", denc.Squid, false, false),
			Entry("on Tentacle", denc.Tentacle, false, false),
			Entry("a purge, on Squid", denc.Squid, true, false),
			Entry("a purge, on Tentacle", denc.Tentacle, true, false),
			Entry("a null write over it, on Squid", denc.Squid, false, true),
			Entry("a null write over it, on Tentacle", denc.Tentacle, false, true),
		)

		// A second removal that read the moved head has a DEL the pass did not
		// read: the pass leaves it, and its relist gives way to it.
		DescribeTable("leaves a second removal that prepared against the moved head",
			func(ctx SpecContext, r denc.Release) {
				open(ctx, r)
				namedPut(ctx, "v1", "one")
				suspend()
				s.SetRandForTest(uniqueRand())
				stoppedRemoval(ctx, "go-stopped")
				overPut(ctx, "tag-judged")
				aged()
				rm, start := newDeleter(ctx, "null", op.DeleteParams{}, false)
				before(fences, 1, func() {
					overPut(ctx, "tag-over")
					start()
				})
				n, err := pass(ctx)
				Expect(err).NotTo(HaveOccurred())
				Expect(n).To(BeZero(), "the relist gives way to the second DEL")
				Expect(pendingDels()).To(HaveLen(1))
				Expect(pendingDels()).NotTo(ContainElement("go-stopped"), "the first DEL alone is canceled")
				Expect(rm.finished()).To(Succeed(), "the second delete")
				settle(s)
				_, ok := instanceEntry()
				Expect(ok).To(BeFalse(), "the entry went with the data")
				sound(ctx)
			},
			Entry("on Squid", denc.Squid),
			Entry("on Tentacle", denc.Tentacle),
		)

		// A removal can begin and end between the reader's last read of the
		// head and its cancel. The class writes the entry back as not existing
		// while the stale DEL is pending, and that DEL's cancel then takes it.
		DescribeTable("leaves nothing behind a whole delete that runs before its cancel",
			func(ctx SpecContext, r denc.Release) {
				open(ctx, r)
				namedPut(ctx, "v1", "one")
				suspend()
				s.SetRandForTest(uniqueRand())
				stoppedRemoval(ctx, "go-stopped")
				overPut(ctx, "tag-judged")
				aged()
				before(fences, 1, func() { overPut(ctx, "tag-over") })
				duringCancel(ctx, "go-stopped", func() {
					_, derr := del(ctx, "null", op.DeleteParams{})
					Expect(derr).NotTo(HaveOccurred())
					Expect(headHoldsNullData()).To(BeFalse(), "the data is gone")
				})
				settle(s)
				_, ok := instanceEntry()
				Expect(ok).To(BeFalse(), "no entry is left")
				Expect(records(ctx)).To(BeEmpty())
				sound(ctx)
			},
			Entry("on Squid", denc.Squid),
			Entry("on Tentacle", denc.Tentacle),
		)

		// The one tag a head can carry twice is none at all, which the null
		// data's removal leaves. A remover that read the head so prepares a
		// DEL and compares an absent tag: no head holding null data passes it,
		// and once a delete has taken that data again it passes and takes
		// nothing.
		DescribeTable("is not undone by a remover whose tag the head carries again",
			func(ctx SpecContext, r denc.Release, late bool) {
				open(ctx, r)
				namedPut(ctx, "v1", "one")
				suspend()
				mustNullPut(ctx, "tag-old", "old")
				_, err := del(ctx, "null", op.DeleteParams{})
				Expect(err).NotTo(HaveOccurred())
				settle(s)
				Expect(headTag()).To(BeEmpty(), "a head with no data has no write tag")
				s.SetRandForTest(uniqueRand())

				parked, goOn, done := make(chan struct{}), make(chan struct{}), make(chan error, 1)
				release := sync.OnceFunc(func() { close(goOn) })
				DeferCleanup(release)
				// Its prepare finds no entry and so compares none, which
				// removalPrepare would look for.
				at(func(w *radosclient.WriteOp) bool { return callsMethod(w.Steps(), "bucket_prepare_op") }, 1, func() {
					close(parked)
					<-goOn
				})
				go func() {
					defer GinkgoRecover()
					done <- s.NewOLHIndexForTest(rec, version("")).RemoveInstance(ctx, version(""), nil)
				}()
				Eventually(parked).WithTimeout(10*time.Second).Should(BeClosed(), "the remover, parked after its prepare")
				Expect(pendingDels()).To(HaveLen(1))
				finish := func() {
					release()
					Eventually(done).WithTimeout(10 * time.Second).Should(Receive())
				}
				overPut(ctx, "tag-judged")
				aged()
				before(fences, 1, func() { overPut(ctx, "tag-over") })
				duringCancel(ctx, pendingDels()[0], func() {
					_, derr := del(ctx, "null", op.DeleteParams{})
					Expect(derr).NotTo(HaveOccurred())
					Expect(headTag()).To(BeEmpty(), "the head carries the remover's tag again: none")
					if !late {
						finish()
					}
				})
				if late {
					finish()
				}
				settle(s)
				_, ok := instanceEntry()
				Expect(ok).To(BeFalse(), "no entry is left")
				sound(ctx)
			},
			Entry("resuming before the cancel, on Squid", denc.Squid, false),
			Entry("resuming before the cancel, on Tentacle", denc.Tentacle, false),
			Entry("resuming after the pass, on Squid", denc.Squid, true),
			Entry("resuming after the pass, on Tentacle", denc.Tentacle, true),
		)

		// A completion that moved the head and answered 503 needs nothing of
		// the DEL: the pass lists its version under its own tag, and the
		// upload keeps an exit, whether or not the remover resumes.
		DescribeTable("leaves the upload of a completion that moved the head an exit",
			func(ctx SpecContext, r denc.Release, resume, retry bool) {
				open(ctx, r)
				rec.Info.Quota = meta.Quota{MaxSize: -1, MaxObjects: -1, Enabled: true}
				namedPut(ctx, "v1", "one")
				suspend()
				up, parts := newUpload(ctx, true)
				s.SetRandForTest(uniqueRand())
				rm, start := newDeleter(ctx, "null", op.DeleteParams{}, false)
				before(links, 1, start)
				overPut(ctx, "tag-judged")
				aged()
				before(fences, 1, func() {
					_, cerr := s.Complete(ctx, up, parts)
					Expect(cerr).To(MatchError(op.ErrSlowDown))
				})
				n, err := pass(ctx)
				Expect(err).NotTo(HaveOccurred())
				Expect(n).To(Equal(1), "the completion's version listed")
				if resume {
					Expect(rm.finished()).To(Succeed(), "the delete")
					settle(s)
				}
				if retry {
					_, cerr := s.Complete(ctx, up, parts)
					Expect(cerr).NotTo(HaveOccurred(), "the retry")
				} else {
					Expect(s.Abort(ctx, up)).To(Succeed())
				}
				settle(s)
				Expect(uploads(ctx)).To(BeZero(), "the upload is gone")
				Expect(headHoldsNullData()).To(BeTrue(), "the completion's data stands")
				Expect(nullDataListed()).To(HaveLen(1), "listed")
				Expect(rm.finished()).To(Succeed())
				settle(s)
				sound(ctx)
			},
			Entry("aborted, on Squid", denc.Squid, false, false),
			Entry("aborted, on Tentacle", denc.Tentacle, false, false),
			Entry("retried, on Squid", denc.Squid, false, true),
			Entry("retried, on Tentacle", denc.Tentacle, false, true),
			Entry("the remover resumed, then aborted, on Squid", denc.Squid, true, false),
			Entry("the remover resumed, then aborted, on Tentacle", denc.Tentacle, true, false),
			Entry("the remover resumed, then retried, on Squid", denc.Squid, true, true),
			Entry("the remover resumed, then retried, on Tentacle", denc.Tentacle, true, true),
		)

		// stoppedDelete is the state a delete leaves whose gateway stopped after
		// its removal's prepare, over the head and entry of a null write whose
		// link then gave way: the removal logged, its DEL pending, the write's
		// data under it and the version recorded. The delete stays parked.
		stoppedDelete := func(ctx context.Context, body string, p op.PutParams) *deleter {
			GinkgoHelper()
			namedPut(ctx, "v1", "one")
			suspend()
			s.SetRandForTest(uniqueRand())
			rm, start := newDeleter(ctx, "null", op.DeleteParams{}, false)
			before(links, 1, start)
			_, err := nullPut(ctx, "tag-first", body, p)
			Expect(err).To(MatchError(op.ErrSlowDown))
			settle(s)
			Expect(loggedNullRemovals()).To(Equal(1))
			Expect(pendingDels()).To(HaveLen(1))
			return rm
		}
		// laterPut is a null write sent once the logged removal is seconds old.
		laterPut := func(ctx context.Context, tag string) {
			GinkgoHelper()
			clock.Add(int64(5 * time.Second))
			overPut(ctx, tag)
		}
		// settledKey checks that nothing of the removal is left, and that the
		// null version is listed with body, or gone when body is empty.
		settledKey := func(ctx context.Context, body string) {
			GinkgoHelper()
			settle(s)
			Expect(pendingDels()).To(BeEmpty(), "no DEL")
			Expect(loggedNullRemovals()).To(BeZero(), "no logged removal")
			Expect(records(ctx)).To(BeEmpty(), "no record")
			Expect(broken()).To(BeFalse(), "the null version listed with no data on the OLH head")
			_, entry := instanceEntry()
			if body == "" {
				Expect(nullDataListed()).To(BeEmpty())
				Expect(headHoldsNullData()).To(BeFalse(), "the data is gone")
				Expect(entry).To(BeFalse(), "its entry is gone")
				Expect(currents()).To(Equal([]string{"v1"}))
				return
			}
			Expect(nullDataListed()).To(HaveLen(1), "listed")
			Expect(string(nullData())).To(Equal(body), "with its data")
			Expect(entry).To(BeTrue())
			Expect(currents()).To(HaveLen(1))
		}

		// A delete that stopped after its prepare left its removal in the key's
		// OLH log as well as its DEL, and a relist gives way to a logged removal
		// without replaying it. The pass replays it, held to the data the
		// removal names: what was written before the delete is removed, and what
		// was written since is listed.
		DescribeTable("is settled by one pass with the removal its delete logged",
			func(ctx SpecContext, r denc.Release, second string) {
				open(ctx, r)
				body := strings.Repeat("x", 5<<20)
				stoppedDelete(ctx, body, op.PutParams{})
				want := ""
				switch second {
				case "before the pass":
					laterPut(ctx, "tag-second")
					want = "data-tag-second"
					aged()
				case "before the fence":
					aged()
					before(fences, 1, func() { overPut(ctx, "tag-second") })
					want = "data-tag-second"
				default:
					aged()
				}
				queued := len(allGCEntries(c))
				n, err := pass(ctx)
				Expect(err).NotTo(HaveOccurred())
				settledKey(ctx, want)
				if want == "" {
					Expect(n).To(BeZero(), "nothing to list")
					Expect(allGCEntries(c)).To(HaveLen(queued+1), "its tails queued for the GC")
				} else {
					Expect(n).To(Equal(1))
				}
				sound(ctx)
			},
			Entry("one write, on Squid", denc.Squid, ""),
			Entry("one write, on Tentacle", denc.Tentacle, ""),
			Entry("a second write before the pass, on Squid", denc.Squid, "before the pass"),
			Entry("a second write before the pass, on Tentacle", denc.Tentacle, "before the pass"),
			Entry("a second write before the pass's fence, on Squid", denc.Squid, "before the fence"),
			Entry("a second write before the pass's fence, on Tentacle", denc.Tentacle, "before the fence"),
		)

		// The delete's gateway was frozen and not gone. Resumed before the
		// fence it takes the data itself; resumed later its compare is refused
		// and its replay finds the log settled.
		DescribeTable("removes nothing the pass listed when it resumes",
			func(ctx SpecContext, r denc.Release, late, second bool) {
				open(ctx, r)
				rm := stoppedDelete(ctx, "first", op.PutParams{})
				if second {
					laterPut(ctx, "tag-second")
				}
				aged()
				want := ""
				if late && second {
					want = "data-tag-second"
				}
				if !late {
					before(fences, 1, func() { Expect(rm.finished()).To(Succeed()) })
				}
				_, err := pass(ctx)
				Expect(err).NotTo(HaveOccurred())
				if late {
					settledKey(ctx, want)
				}
				Expect(rm.finished()).To(Succeed(), "the delete")
				settledKey(ctx, want)
				sound(ctx)
			},
			Entry("before the pass's cancel, on Squid", denc.Squid, false, false),
			Entry("before the pass's cancel, on Tentacle", denc.Tentacle, false, false),
			Entry("before the pass's cancel, over a second write, on Squid", denc.Squid, false, true),
			Entry("before the pass's cancel, over a second write, on Tentacle", denc.Tentacle, false, true),
			Entry("after the pass, on Squid", denc.Squid, true, false),
			Entry("after the pass, on Tentacle", denc.Tentacle, true, false),
			Entry("after the pass, over a second write, on Squid", denc.Squid, true, true),
			Entry("after the pass, over a second write, on Tentacle", denc.Tentacle, true, true),
		)

		// Every write op of the pass from its fence on, with a whole null write
		// sent just before it. That write is no data the removal names, however
		// far the pass has got with it.
		DescribeTable("never costs a null write that lands during the pass",
			func(ctx SpecContext, r denc.Release, behind bool) {
				for n := 2; ; n++ {
					By(fmt.Sprintf("a null write before the pass's write %d", n))
					c = newPutCluster()
					c.SetClock(now)
					ac = &aroundCluster{Cluster: c}
					hooks = &writeHooks{}
					ac.set(hooks.around)
					open(ctx, r)
					rec.Info.Flags = meta.BucketVersioned
					seedShards(c, rec)
					seedRecordInstance(c, rec)
					stoppedDelete(ctx, "first", op.PutParams{})
					aged()
					ran := false
					var perr error
					before(func(*radosclient.WriteOp) bool { return true }, n, func() {
						ran = true
						at := clock.Load()
						if behind {
							clock.Store(at - int64(time.Hour))
						}
						_, perr = nullPut(ctx, "tag-during", "during", op.PutParams{})
						clock.Store(at)
					})
					_, err := pass(ctx)
					Expect(err).NotTo(HaveOccurred())
					settle(s)
					if !ran {
						// The stopped remover resumes when the spec's context
						// ends, and must not meet this hook.
						ac.set(nil)
						Expect(n).To(BeNumerically(">", 8), "the pass's writes")
						return
					}
					if perr != nil {
						Expect(perr).To(MatchError(op.ErrSlowDown))
					}
					Expect(broken()).To(BeFalse())
					Expect(string(nullData())).To(Equal("during"), "write %d: the write's data stands", n)
					aged()
					_, err = pass(ctx)
					Expect(err).NotTo(HaveOccurred())
					settledKey(ctx, "during")
				}
			},
			Entry("on Squid", denc.Squid, false),
			Entry("on Tentacle", denc.Tentacle, false),
			Entry("from a gateway whose clock is behind the removal, on Squid", denc.Squid, true),
			Entry("from a gateway whose clock is behind the removal, on Tentacle", denc.Tentacle, true),
		)

		// The pass's own gateway stops after each of its writes in turn. The
		// next passes settle what it left, whichever way it was going.
		DescribeTable("is settled by a later pass when a pass stops between two of its writes",
			func(ctx SpecContext, r denc.Release, second bool) {
				for n := 1; ; n++ {
					By(fmt.Sprintf("a pass that stops after %d writes", n))
					c = newPutCluster()
					c.SetClock(now)
					ac = &aroundCluster{Cluster: c}
					hooks = &writeHooks{}
					ac.set(hooks.around)
					open(ctx, r)
					rec.Info.Flags = meta.BucketVersioned
					seedShards(c, rec)
					seedRecordInstance(c, rec)
					stoppedDelete(ctx, "first", op.PutParams{})
					want := ""
					if second {
						laterPut(ctx, "tag-second")
						want = "data-tag-second"
					}
					aged()
					var sent atomic.Int32
					ac.set(func(_ *radosclient.WriteOp, send sendFunc) (uint64, error) {
						if int(sent.Add(1)) > n {
							return 0, &radosclient.Error{Errno: int32(syscall.ETIMEDOUT), Op: "write"}
						}
						return send()
					})
					_, _ = pass(ctx) //nolint:errcheck // its gateway is gone
					settle(s)
					ac.set(hooks.around)
					Expect(broken()).To(BeFalse(), "after %d writes", n)
					if second {
						Expect(string(nullData())).To(Equal(want), "after %d writes", n)
					}
					for range 2 {
						aged()
						_, err := pass(ctx)
						Expect(err).NotTo(HaveOccurred())
					}
					settle(s)
					settledKey(ctx, want)
					if int(sent.Load()) <= n {
						Expect(n).To(BeNumerically(">", 6), "the pass's writes")
						return
					}
				}
			},
			Entry("one write, on Squid", denc.Squid, false),
			Entry("one write, on Tentacle", denc.Tentacle, false),
			Entry("a second write, on Squid", denc.Squid, true),
			Entry("a second write, on Tentacle", denc.Tentacle, true),
		)

		// Another replay, a GET's or radosgw's, takes the data and the logged
		// removal and leaves the stopped delete's DEL on an entry that no longer
		// exists, to which every null write of the key would give way.
		DescribeTable("is finished where another replay took the data and left the DEL",
			func(ctx SpecContext, r denc.Release) {
				open(ctx, r)
				stoppedDelete(ctx, "first", op.PutParams{})
				dels := pendingDels()
				Expect(s.UpdateOLHForTest(ctx, rec, head(ctx, ""))).To(Succeed())
				settle(s)
				Expect(headHoldsNullData()).To(BeFalse())
				Expect(loggedNullRemovals()).To(BeZero())
				Expect(pendingDels()).To(Equal(dels))
				// The replay's prune takes the record or, past its batch, leaves it.
				Expect(s.WriteRecordForTest(ctx, rec, version(""), nil, map[string]string{dels[0]: driver.RemovalStalled})).To(Succeed())
				aged()
				_, err := pass(ctx)
				Expect(err).NotTo(HaveOccurred())
				settledKey(ctx, "")
				mustNullPut(ctx, "tag-after", "after")
				settledKey(ctx, "after")
			},
			Entry("on Squid", denc.Squid),
			Entry("on Tentacle", denc.Tentacle),
		)

		// The remover stopped between taking the data and its completion. The
		// pass finishes that removal under the remover's own DEL and sends none
		// of its own: a second DEL's stale completion would write its epoch over
		// a null write's, and another replay's DEL would then take that write's
		// entry. A null write lands before each of the pass's writes in turn.
		DescribeTable("is finished under its own tag, and never costs a null write that lands meanwhile",
			func(ctx SpecContext, r denc.Release) {
				for n := 1; ; n++ {
					By(fmt.Sprintf("a null write before the pass's write %d", n))
					c = newPutCluster()
					c.SetClock(now)
					ac = &aroundCluster{Cluster: c}
					hooks = &writeHooks{}
					ac.set(hooks.around)
					open(ctx, r)
					rec.Info.Flags = meta.BucketVersioned
					seedShards(c, rec)
					seedRecordInstance(c, rec)
					stoppedDelete(ctx, "first", op.PutParams{})
					pool, err := c.Pool(ctx, testDataPool, "")
					Expect(err).NotTo(HaveOccurred())
					w := radosclient.NewWriteOp()
					rgwcls.ObjRemove(w, []string{meta.AttrOLHPrefix}, r)
					_, err = pool.Write(ctx, olhOID, w, radosclient.OpFlagNone)
					Expect(err).NotTo(HaveOccurred(), "the remover's removal of the data")
					Expect(headHoldsNullData()).To(BeFalse())
					aged()
					ran := false
					prepares := 0
					ac.set(func(w *radosclient.WriteOp, send sendFunc) (uint64, error) {
						if !ran && callsMethod(w.Steps(), "bucket_prepare_op") {
							prepares++
						}
						return hooks.around(w, send)
					})
					before(func(*radosclient.WriteOp) bool { return true }, n, func() {
						ran = true
						if _, perr := nullPut(ctx, "tag-during", "during", op.PutParams{}); perr != nil {
							Expect(perr).To(MatchError(op.ErrSlowDown))
						}
					})
					_, err = pass(ctx)
					Expect(err).NotTo(HaveOccurred())
					settle(s)
					// The stopped remover resumes when the spec's context ends, and
					// must not meet a hook the pass did not reach.
					hooks = &writeHooks{}
					ac.set(hooks.around)
					Expect(prepares).To(BeZero(), "a removal of data that is gone")
					if !ran {
						settledKey(ctx, "")
						Expect(n).To(BeNumerically(">", 3), "the pass's writes")
						return
					}
					Expect(string(nullData())).To(Equal("during"), "write %d: the write's data stands", n)
					for range 2 {
						aged()
						_, err = pass(ctx)
						Expect(err).NotTo(HaveOccurred())
					}
					settledKey(ctx, "during")
				}
			},
			Entry("on Squid", denc.Squid),
			Entry("on Tentacle", denc.Tentacle),
		)

		// logRemoval logs a removal of the null version as an unlink does, and
		// replays nothing.
		logRemoval := func(ctx context.Context) {
			GinkgoHelper()
			Expect(s.UnlinkObjInstanceForTest(ctx, rec, version(""), driver.OLHUnlink{NullVersion: true, SkipUpdate: true})).To(Succeed())
		}
		// addCompletion matches the index completion of a write's ADD.
		addCompletion := func(w *radosclient.WriteOp) bool {
			return slices.ContainsFunc(w.Steps(), func(st radosclient.Step) bool {
				e, ok := st.(*radosclient.ExecStep)
				return ok && e.Method == "bucket_complete_op" && rgwcls.DecodeCompleteOp(denc.NewDecoder(e.In)).Op == rgwcls.OpAdd
			})
		}
		// refuse answers the first write op match matches with errno, sending
		// nothing, once first has run.
		refuse := func(match func(*radosclient.WriteOp) bool, errno syscall.Errno, first func()) {
			around, done := hooks.around, false
			ac.set(func(w *radosclient.WriteOp, send sendFunc) (uint64, error) {
				if done || !match(w) {
					return around(w, send)
				}
				done = true
				if first != nil {
					first()
				}
				return 0, &radosclient.Error{Errno: int32(errno), Op: "write"}
			})
		}

		// A delete whose removal lands in the log after the reader has judged
		// it: the reader neither refuses nor trims it, or the delete, finding
		// the log empty, would answer success with its data listed.
		DescribeTable("a delete logged while a reader settles the one before is not undone once answered",
			func(ctx SpecContext, r denc.Release, reader, who, when string) {
				open(ctx, r)
				stoppedDelete(ctx, "first", op.PutParams{})
				if when != "over a write after the judgement" {
					laterPut(ctx, "tag-second")
				}
				aged()
				answer := make(chan error, 1)
				var finish func()
				logged := func() {
					if when == "over a write after the judgement" {
						_, perr := nullPut(ctx, "tag-over", "over", op.PutParams{})
						Expect(perr).NotTo(HaveOccurred(), "the write is acknowledged")
					}
					if who == "radosgw" {
						logRemoval(ctx)
						finish = func() { answer <- s.UpdateOLHForTest(ctx, rec, head(ctx, "")) }
						return
					}
					parked, goOn := make(chan struct{}), make(chan struct{})
					finish = sync.OnceFunc(func() { close(goOn) })
					DeferCleanup(finish)
					at(func(w *radosclient.WriteOp) bool { return callsMethod(w.Steps(), "bucket_unlink_instance") }, 1, func() { close(parked); <-goOn })
					go func() { _, derr := del(ctx, "null", op.DeleteParams{}); answer <- derr }()
					Eventually(parked).WithTimeout(10 * time.Second).Should(BeClosed())
				}
				if when == "before the replay's retry" {
					refuse(func(w *radosclient.WriteOp) bool {
						return slices.ContainsFunc(w.Steps(), func(st radosclient.Step) bool {
							x, ok := st.(*radosclient.SetXattrStep)
							return ok && x.Name == meta.AttrOLHVer
						})
					}, syscall.ECANCELED, logged)
				} else {
					var ran atomic.Bool // logged's own requests read the log too
					ac.setBeforeRead(func(o *radosclient.ReadOp) {
						if callsMethod(o.Steps(), "bucket_read_olh_log") && ran.CompareAndSwap(false, true) {
							logged()
						}
					})
				}
				if reader == "purge" {
					_, err := purge(ctx)
					Expect(err).NotTo(HaveOccurred())
				} else {
					_, err := pass(ctx)
					Expect(err).NotTo(HaveOccurred())
				}
				ac.setBeforeRead(nil)
				Expect(finish).NotTo(BeNil(), "the delete was logged")
				if reader == "pass" {
					Expect(loggedNullRemovals()).NotTo(BeZero(), "the delete's removal is left to it")
					Expect(headHoldsNullData()).To(BeTrue())
				} else {
					Expect(loggedNullRemovals()).To(BeZero(), "a purge has no later pass: it judges the log again")
					Expect(headHoldsNullData()).To(BeFalse())
				}
				finish()
				var derr error
				Eventually(answer).WithTimeout(10 * time.Second).Should(Receive(&derr))
				Expect(derr).NotTo(HaveOccurred())
				settle(s)
				Expect(headHoldsNullData()).To(BeFalse(), "the delete answered success")
				Expect(nullDataListed()).To(BeEmpty())
				aged()
				_, err := pass(ctx)
				Expect(err).NotTo(HaveOccurred())
				settledKey(ctx, "")
			},
			Entry("radosgw's, on Squid", denc.Squid, "pass", "radosgw", ""),
			Entry("radosgw's, on Tentacle", denc.Tentacle, "pass", "radosgw", ""),
			Entry("rgw-go's, on Squid", denc.Squid, "pass", "rgw-go", ""),
			Entry("rgw-go's, on Tentacle", denc.Tentacle, "pass", "rgw-go", ""),
			Entry("before the replay's retry, on Squid", denc.Squid, "pass", "radosgw", "before the replay's retry"),
			Entry("before the replay's retry, on Tentacle", denc.Tentacle, "pass", "radosgw", "before the replay's retry"),
			Entry("over a write after the judgement, on Squid", denc.Squid, "pass", "rgw-go", "over a write after the judgement"),
			Entry("over a write after the judgement, on Tentacle", denc.Tentacle, "pass", "rgw-go", "over a write after the judgement"),
			Entry("beside a purge, on Squid", denc.Squid, "purge", "radosgw", ""),
			Entry("beside a purge, on Tentacle", denc.Tentacle, "purge", "radosgw", ""),
		)

		// Each writer of the null version, on a gateway whose clock is hours
		// behind the delete's, with its data on the head and its link still to
		// land when the pass runs: its own pending attr on the head keeps it where the
		// removal is still logged.
		DescribeTable("never costs a write in flight whose clock is behind the delete's",
			func(ctx SpecContext, r denc.Release, who string, completed bool) {
				open(ctx, r)
				var up *op.Upload
				var parts []op.CompletePart
				if who == "complete" {
					namedPut(ctx, "v0", "zero")
					suspend()
					up, parts = newUpload(ctx, false)
					resume()
				}
				stoppedDelete(ctx, "first", op.PutParams{})
				aged()
				from, err := s.PrefetchObject(ctx, rec, version("v1"))
				Expect(err).NotTo(HaveOccurred())
				parked, goOn := make(chan struct{}), make(chan struct{})
				release := sync.OnceFunc(func() { close(goOn) })
				DeferCleanup(release)
				park := func() { close(parked); <-goOn }
				if completed {
					at(addCompletion, 1, park)
				} else {
					before(addCompletion, 1, park)
				}
				t := clock.Load()
				clock.Store(t - int64(5*time.Hour))
				answer := make(chan error, 1)
				go func() {
					var werr error
					switch who {
					case "put":
						_, werr = nullPut(ctx, "tag-w", "one", op.PutParams{})
					case "conditional put":
						_, werr = nullPut(ctx, "tag-w", "one", op.PutParams{IfMatch: md5hex("one")})
					case "copy":
						_, werr = s.CopyObject(ctx, from, rec, version(""), op.CopyParams{Attrs: attrs, ReplaceAttrs: true, Tag: "tx-w"})
					case "complete":
						_, werr = s.Complete(ctx, up, parts)
					}
					answer <- werr
				}()
				Eventually(parked).WithTimeout(10 * time.Second).Should(BeClosed())
				clock.Store(t)
				if who == "conditional put" || who == "complete" {
					// Its read of the current version replayed the log first, so no
					// removal is left for the pass to carry out.
					Expect(loggedNullRemovals()).To(BeZero())
				} else {
					Expect(loggedNullRemovals()).To(Equal(1))
				}
				_, err = pass(ctx)
				Expect(err).NotTo(HaveOccurred())
				Expect(headHoldsNullData()).To(BeTrue(), "the write's data")
				Expect(records(ctx)).NotTo(BeEmpty(), "the record is left")
				release()
				var werr error
				Eventually(answer).WithTimeout(10 * time.Second).Should(Receive(&werr))
				if who == "complete" {
					// The pass leaves the DEL on a recorded completion's head, so
					// the completion is refused, for the client to retry over it.
					Expect(werr).To(MatchError(ContainSubstring("SlowDown")))
					Expect(headHoldsNullData()).To(BeTrue(), "the retry needs the head")
					return
				}
				Expect(werr).NotTo(HaveOccurred())
				settle(s)
				aged()
				_, err = pass(ctx)
				Expect(err).NotTo(HaveOccurred())
				Expect(headHoldsNullData()).To(BeTrue(), "an acknowledged write is stored")
				settledKey(ctx, "one")
				Expect(nullDataListed()).To(HaveLen(1))
				Expect(loggedNullRemovals()).To(BeZero())
			},
			Entry("a put, on Squid", denc.Squid, "put", false),
			Entry("a put, on Tentacle", denc.Tentacle, "put", false),
			Entry("a put, its index entry completed, on Squid", denc.Squid, "put", true),
			Entry("a put, its index entry completed, on Tentacle", denc.Tentacle, "put", true),
			Entry("a conditional put, on Squid", denc.Squid, "conditional put", false),
			Entry("a conditional put, on Tentacle", denc.Tentacle, "conditional put", false),
			Entry("a copy, on Squid", denc.Squid, "copy", false),
			Entry("a copy, on Tentacle", denc.Tentacle, "copy", false),
			Entry("a multipart completion, on Squid", denc.Squid, "complete", false),
			Entry("a multipart completion, on Tentacle", denc.Tentacle, "complete", false),
		)

		// A gateway that stopped left its pending attr on the head: the pass
		// cannot tell whose it is, so it leaves the record until a read of the
		// key past the attr's timeout has dropped it. A purge waits for none.
		DescribeTable("waits for a pending attr no log entry names",
			func(ctx SpecContext, r denc.Release, purged bool) {
				open(ctx, r)
				stoppedDelete(ctx, "first", op.PutParams{})
				pool, err := c.Pool(ctx, testDataPool, "")
				Expect(err).NotTo(HaveOccurred())
				w := radosclient.NewWriteOp()
				w.SetXattr(meta.AttrOLHPendingPrefix+meta.NewOLHOpTag(now()), encode(meta.OLHPendingInfo{Time: now()}))
				w.SetMtime(now())
				_, err = pool.Write(ctx, olhOID, w, radosclient.OpFlagNone)
				Expect(err).NotTo(HaveOccurred())
				if purged {
					_, err = purge(ctx)
					Expect(err).NotTo(HaveOccurred())
					settledKey(ctx, "first")
					return
				}
				aged()
				n, err := pass(ctx)
				Expect(err).NotTo(HaveOccurred())
				Expect(n).To(BeZero())
				Expect(string(nullData())).To(Equal("first"), "kept")
				Expect(records(ctx)).NotTo(BeEmpty(), "the record is left")
				clock.Add(int64(2 * time.Hour))
				_, err = s.StatObject(ctx, rec, version(""))
				Expect(err).NotTo(HaveOccurred())
				_, err = pass(ctx)
				Expect(err).NotTo(HaveOccurred())
				settledKey(ctx, "")
			},
			Entry("a pass, on Squid", denc.Squid, false),
			Entry("a pass, on Tentacle", denc.Tentacle, false),
			Entry("a purge, on Squid", denc.Squid, true),
			Entry("a purge, on Tentacle", denc.Tentacle, true),
		)

		// Of two deletes that stopped, the later one was logged after the write
		// between them, so that write is what it names.
		DescribeTable("is judged by the newest removal logged",
			func(ctx SpecContext, r denc.Release) {
				open(ctx, r)
				stoppedDelete(ctx, "first", op.PutParams{})
				laterPut(ctx, "tag-second")
				clock.Add(int64(5 * time.Second))
				logRemoval(ctx)
				Expect(loggedNullRemovals()).To(Equal(2))
				aged()
				_, err := pass(ctx)
				Expect(err).NotTo(HaveOccurred())
				settledKey(ctx, "")
			},
			Entry("on Squid", denc.Squid),
			Entry("on Tentacle", denc.Tentacle),
		)

		// A write later than the delete whose index completion failed, so the
		// entry still holds the time of the write before it: with its ADD
		// pending, the same bytes again, or its ADD canceled, other bytes.
		DescribeTable("takes no write for older by the entry of the one before it",
			func(ctx SpecContext, r denc.Release, errno syscall.Errno, body string) {
				open(ctx, r)
				stoppedDelete(ctx, "first", op.PutParams{})
				clock.Add(int64(5 * time.Second))
				refuse(addCompletion, errno, nil)
				_, err := nullPut(ctx, "tag-second", body, op.PutParams{})
				Expect(err).To(HaveOccurred())
				settle(s)
				Expect(string(nullData())).To(Equal(body))
				Expect(headTag()).To(HavePrefix("tag-second"))
				aged()
				_, err = pass(ctx)
				Expect(err).NotTo(HaveOccurred())
				settledKey(ctx, body)
			},
			Entry("the same bytes, its ADD pending, on Squid", denc.Squid, syscall.ETIMEDOUT, "first"),
			Entry("the same bytes, its ADD pending, on Tentacle", denc.Tentacle, syscall.ETIMEDOUT, "first"),
			Entry("other bytes, its ADD canceled, on Squid", denc.Squid, syscall.EIO, "second"),
			Entry("other bytes, its ADD canceled, on Tentacle", denc.Tentacle, syscall.EIO, "second"),
		)

		// A purge removes the bucket with its uploads, so it asks no upload
		// whether the head it settles is a completion's.
		DescribeTable("is carried out by a purge on a recorded completion's head",
			func(ctx SpecContext, r denc.Release) {
				open(ctx, r)
				namedPut(ctx, "v1", "one")
				suspend()
				up, parts := newUpload(ctx, false)
				s.SetRandForTest(uniqueRand())
				_, start := newDeleter(ctx, "null", op.DeleteParams{}, false)
				before(links, 1, start)
				_, err := s.Complete(ctx, up, parts)
				Expect(err).To(MatchError(op.ErrSlowDown))
				// With a DEL pending the purge's fence replaces the completion's
				// tag, by which its upload is known, before the head is judged.
				s.NewIndexOpForTest(rec, version(""), pendingDels()[0]).Cancel()
				settle(s)
				Expect(pendingDels()).To(BeEmpty(), "the DEL, canceled by a pass that then stopped")
				aged()
				_, err = purge(ctx)
				Expect(err).NotTo(HaveOccurred())
				settledKey(ctx, "")
			},
			Entry("on Squid", denc.Squid),
			Entry("on Tentacle", denc.Tentacle),
		)

		// A completion's own replay of the logged removal leaves a pass no head
		// to fence or empty between that completion's read of it and its write,
		// so that write compares no tag. guarded has the pass run before one
		// that does, so not at all; otherwise it runs before the write over the
		// head read, the second after the exclusive create, and settles the DEL
		// the completion's link would have given way to.
		DescribeTable("never costs a completion its upload to a pass just before its head write",
			func(ctx SpecContext, r denc.Release, second, guarded bool) {
				open(ctx, r)
				namedPut(ctx, "v0", "zero")
				suspend()
				up, parts := newUpload(ctx, false)
				resume()
				stoppedDelete(ctx, "first", op.PutParams{})
				if second {
					laterPut(ctx, "tag-second")
				}
				aged()
				ran, n := false, 2
				if guarded {
					n = 1
				}
				before(func(w *radosclient.WriteOp) bool {
					writes, compares := false, false
					for _, st := range w.Steps() {
						switch x := st.(type) {
						case *radosclient.SetXattrStep:
							writes = writes || x.Name == meta.AttrManifest
						case *radosclient.CmpXattrStep:
							compares = compares || x.Name == meta.AttrIDTag
						}
					}
					return writes && (compares || !guarded)
				}, n, func() {
					ran = true
					_, perr := pass(ctx)
					Expect(perr).NotTo(HaveOccurred())
				})
				_, err := s.Complete(ctx, up, parts)
				settle(s)
				Expect(ran).To(Equal(!guarded))
				Expect(headHoldsNullData()).To(BeTrue())
				Expect(string(olhHead().Xattrs[meta.AttrETag])).To(HaveSuffix("-1"), "the completion's data")
				if guarded {
					Expect(err).To(MatchError(op.ErrSlowDown))
					Expect(uploads(ctx)).To(Equal(1), "the client can send it again")
					return
				}
				Expect(err).NotTo(HaveOccurred())
				Expect(uploads(ctx)).To(BeZero())
				Expect(nullDataListed()).To(HaveLen(1))
				Expect(currents()).To(Equal([]string{""}))
			},
			Entry("a guarded one, on Squid", denc.Squid, false, true),
			Entry("a guarded one, on Tentacle", denc.Tentacle, false, true),
			Entry("a guarded one over a later write, on Squid", denc.Squid, true, true),
			Entry("a guarded one over a later write, on Tentacle", denc.Tentacle, true, true),
			Entry("the one that lands, on Squid", denc.Squid, false, false),
			Entry("the one that lands, on Tentacle", denc.Tentacle, false, false),
			Entry("the one that lands, over a later write, on Squid", denc.Squid, true, false),
			Entry("the one that lands, over a later write, on Tentacle", denc.Tentacle, true, false),
		)

		// The reader of a named version's record fences that version's head and
		// not the null data's, whose tag is then no sign of a later write.
		DescribeTable("is carried out for a named version's reader that fenced its own head",
			func(ctx SpecContext, r denc.Release) {
				open(ctx, r)
				namedPut(ctx, "v1", "one")
				suspend()
				mustNullPut(ctx, "tag-null", "null")
				s.SetRandForTest(uniqueRand())
				logRemoval(ctx)
				Expect(s.UnlinkObjInstanceForTest(ctx, rec, version("v1"), driver.OLHUnlink{SkipUpdate: true})).To(Succeed())
				x := s.NewIndexOpForTest(rec, version("v1"), "go-stopped")
				x.SetBILogFlagsForTest(rgwcls.BILogFlagVersionedOp)
				Expect(x.Prepare(ctx, rgwcls.OpDel)).To(Succeed())
				Expect(s.WriteRecordForTest(ctx, rec, version("v1"), nil, map[string]string{"go-stopped": driver.RemovalStalled})).To(Succeed())
				aged()
				_, err := pass(ctx)
				Expect(err).NotTo(HaveOccurred())
				settle(s)
				Expect(head(ctx, "v1").Exists).To(BeFalse(), "v1's own removal is carried out")
				Expect(headHoldsNullData()).To(BeFalse(), "the data the null removal names")
				Expect(nullDataListed()).To(BeEmpty())
				Expect(loggedNullRemovals()).To(BeZero())
			},
			Entry("on Squid", denc.Squid),
			Entry("on Tentacle", denc.Tentacle),
		)

		// A named version's record, with the null version's removal logged
		// beside its own and the null data gone: the replay trims both and
		// sends no removal of the null data, as for the null version's record.
		DescribeTable("a named version's reader sends no removal of null data that is gone",
			func(ctx SpecContext, r denc.Release) {
				open(ctx, r)
				namedPut(ctx, "v0", "zero")
				namedPut(ctx, "v1", "one")
				suspend()
				mustNullPut(ctx, "tag-null", "null")
				s.SetRandForTest(uniqueRand())
				logRemoval(ctx)
				Expect(s.UnlinkObjInstanceForTest(ctx, rec, version("v1"), driver.OLHUnlink{SkipUpdate: true})).To(Succeed())
				pool, err := c.Pool(ctx, testDataPool, "")
				Expect(err).NotTo(HaveOccurred())
				w := radosclient.NewWriteOp()
				rgwcls.ObjRemove(w, []string{meta.AttrOLHPrefix}, r)
				_, err = pool.Write(ctx, olhOID, w, radosclient.OpFlagNone)
				Expect(err).NotTo(HaveOccurred(), "another replay's removal of the null data")
				Expect(headHoldsNullData()).To(BeFalse())
				Expect(s.WriteRecordForTest(ctx, rec, version("v1"), nil, map[string]string{"go-stopped": driver.RemovalStalled})).To(Succeed())
				aged()
				prepares := 0
				ac.set(func(w *radosclient.WriteOp, send sendFunc) (uint64, error) {
					if callsMethod(w.Steps(), "bucket_prepare_op") {
						if instance, ok := removalPrepareKey(w); !ok || instance == "" {
							prepares++
						}
					}
					return send()
				})
				_, err = pass(ctx)
				Expect(err).NotTo(HaveOccurred())
				settle(s)
				Expect(prepares).To(BeZero(), "a removal of null data that is gone")
				Expect(loggedNullRemovals()).To(BeZero())
				Expect(head(ctx, "v1").Exists).To(BeFalse(), "v1's own removal is carried out")
				Expect(listed()).To(Equal([]string{"v0"}))
			},
			Entry("on Squid", denc.Squid),
			Entry("on Tentacle", denc.Tentacle),
		)

		// A live delete's removal has a gateway to carry it out: the pass leaves
		// it until it is older than the shard's tag timeout.
		DescribeTable("is not settled while its delete may be about to replay it",
			func(ctx SpecContext, r denc.Release) {
				open(ctx, r)
				namedPut(ctx, "v1", "one")
				suspend()
				s.SetRandForTest(uniqueRand())
				stoppedRemoval(ctx, "go-stopped")
				overPut(ctx, "tag-first")
				aged()
				Expect(s.UnlinkObjInstanceForTest(ctx, rec, version(""), driver.OLHUnlink{NullVersion: true, SkipUpdate: true})).To(Succeed())
				n, err := pass(ctx)
				Expect(err).NotTo(HaveOccurred())
				Expect(n).To(BeZero())
				Expect(loggedNullRemovals()).To(Equal(1), "the removal is left to its delete")
				Expect(headHoldsNullData()).To(BeTrue())
				Expect(records(ctx)).To(HaveKey("go-stopped"), "the record is left")
				clock.Add(int64(130 * time.Second))
				_, err = pass(ctx)
				Expect(err).NotTo(HaveOccurred())
				settledKey(ctx, "")
			},
			Entry("on Squid", denc.Squid),
			Entry("on Tentacle", denc.Tentacle),
		)

		// The removal names a recorded completion's data, whose upload has the
		// retry and the abort V33 left it: the pass takes neither.
		DescribeTable("is not carried out on a recorded completion's head",
			func(ctx SpecContext, r denc.Release) {
				open(ctx, r)
				namedPut(ctx, "v1", "one")
				suspend()
				up, parts := newUpload(ctx, false)
				s.SetRandForTest(uniqueRand())
				_, start := newDeleter(ctx, "null", op.DeleteParams{}, false)
				before(links, 1, start)
				_, err := s.Complete(ctx, up, parts)
				Expect(err).To(MatchError(op.ErrSlowDown))
				s.NewIndexOpForTest(rec, version(""), pendingDels()[0]).Cancel()
				settle(s)
				Expect(pendingDels()).To(BeEmpty(), "the DEL, canceled by a pass that then stopped")
				aged()
				tag := headTag()
				_, err = pass(ctx)
				Expect(err).NotTo(HaveOccurred())
				Expect(headTag()).To(Equal(tag), "the head is left as it is")
				Expect(headHoldsNullData()).To(BeTrue())
				Expect(records(ctx)).NotTo(BeEmpty(), "the record is left")
				Expect(s.Abort(ctx, up)).To(Succeed())
				settle(s)
				Expect(uploads(ctx)).To(BeZero())
			},
			Entry("on Squid", denc.Squid),
			Entry("on Tentacle", denc.Tentacle),
		)

		// As any other replay does, the pass keeps another writer's version
		// while a lock no delete passes holds it, and lists it.
		DescribeTable("is not carried out on data under a legal hold, which the pass lists",
			func(ctx SpecContext, r denc.Release) {
				open(ctx, r)
				plain := attrs
				attrs = maps.Clone(attrs)
				attrs[meta.AttrObjectLegalHold] = objectlock.EncodeLegalHold(meta.ObjectLegalHold{Status: "ON"})
				stoppedDelete(ctx, "held", op.PutParams{})
				attrs = plain
				aged()
				n, err := pass(ctx)
				Expect(err).NotTo(HaveOccurred())
				settle(s)
				Expect(n).To(Equal(1))
				Expect(nullDataListed()).To(HaveLen(1))
				Expect(string(nullData())).To(Equal("held"))
				Expect(loggedNullRemovals()).To(BeZero())
				Expect(records(ctx)).To(HaveLen(1), "its writer's check reads the removal kept")
				aged()
				_, err = pass(ctx)
				Expect(err).NotTo(HaveOccurred())
				settledKey(ctx, "held")
			},
			Entry("on Squid", denc.Squid),
			Entry("on Tentacle", denc.Tentacle),
		)

		// radosgw stamps an OLH head with its own clock when it removes an
		// expired pending attr, so the head's mtime is no proof of a later
		// write: the data the delete removed is not listed again for it.
		DescribeTable("is carried out on data whose head radosgw has touched since",
			func(ctx SpecContext, r denc.Release) {
				open(ctx, r)
				stoppedDelete(ctx, "first", op.PutParams{})
				aged()
				touch := func() {
					w := radosclient.NewWriteOp()
					w.SetXattr("user.rgw.touched", []byte("x"))
					w.SetMtime(now())
					pool, err := c.Pool(ctx, testDataPool, "")
					Expect(err).NotTo(HaveOccurred())
					_, err = pool.Write(ctx, olhOID, w, radosclient.OpFlagNone)
					Expect(err).NotTo(HaveOccurred())
				}
				touch()
				_, err := pass(ctx)
				Expect(err).NotTo(HaveOccurred())
				settledKey(ctx, "")
			},
			Entry("on Squid", denc.Squid),
			Entry("on Tentacle", denc.Tentacle),
		)

		DescribeTable("leaves nothing stored behind a purge",
			func(ctx SpecContext, r denc.Release, second bool) {
				open(ctx, r)
				stoppedDelete(ctx, "first", op.PutParams{})
				if second {
					laterPut(ctx, "tag-second")
				}
				_, err := purge(ctx)
				Expect(err).NotTo(HaveOccurred())
				want := ""
				if second {
					want = "data-tag-second"
				}
				settledKey(ctx, want)
				for _, instance := range listed() {
					if instance == "" {
						instance = "null"
					}
					_, derr := del(ctx, instance, op.DeleteParams{})
					Expect(derr).NotTo(HaveOccurred())
				}
				settle(s)
				Expect(listed()).To(BeEmpty())
				Expect(olhHead()).To(BeNil(), "nothing stored")
				Expect(c.Object(testDataPool, "", olhHeadOID(version("v1")))).To(BeNil())
			},
			Entry("one write, on Squid", denc.Squid, false),
			Entry("one write, on Tentacle", denc.Tentacle, false),
			Entry("a second write, on Squid", denc.Squid, true),
			Entry("a second write, on Tentacle", denc.Tentacle, true),
		)

		// A named version recorded while another delete's removal of it is
		// logged is held the same way: the relist gives way to the log.
		DescribeTable("is settled for a named version too",
			func(ctx SpecContext, r denc.Release) {
				open(ctx, r)
				namedPut(ctx, "v1", "one")
				namedPut(ctx, "v2", "two")
				s.SetRandForTest(uniqueRand())
				Expect(s.UnlinkObjInstanceForTest(ctx, rec, version("v2"), driver.OLHUnlink{SkipUpdate: true})).To(Succeed())
				x := s.NewIndexOpForTest(rec, version("v2"), "go-stopped")
				x.SetBILogFlagsForTest(rgwcls.BILogFlagVersionedOp)
				Expect(x.Prepare(ctx, rgwcls.OpDel)).To(Succeed())
				Expect(s.WriteRecordForTest(ctx, rec, version("v2"), nil, map[string]string{"go-stopped": driver.RemovalStalled})).To(Succeed())
				aged()
				_, err := pass(ctx)
				Expect(err).NotTo(HaveOccurred())
				settle(s)
				Expect(listed()).To(Equal([]string{"v1"}))
				Expect(head(ctx, "v2").Exists).To(BeFalse(), "v2, whose delete was logged, is gone")
				Expect(olhLog()).To(BeEmpty())
				_, ok := s.UnlistedRemovalsForTest(ctx, rec, version("v2"))
				Expect(ok).To(BeFalse(), "its record is gone")
			},
			Entry("on Squid", denc.Squid),
			Entry("on Tentacle", denc.Tentacle),
		)

		// A delete logged once the pass has read the log, whose removal the
		// relist then gives way to: the pass lists nothing and says why.
		DescribeTable("is named by the log line of a pass that lists nothing",
			func(ctx SpecContext, r denc.Release) {
				open(ctx, r)
				namedPut(ctx, "v1", "one")
				suspend()
				s.SetRandForTest(uniqueRand())
				stoppedRemoval(ctx, "go-stopped")
				overPut(ctx, "tag-first")
				aged()
				resets := func(w *radosclient.WriteOp) bool { return callsMethod(w.Steps(), "bucket_prepare_op") }
				before(resets, 1, func() {
					Expect(s.UnlinkObjInstanceForTest(ctx, rec, version(""), driver.OLHUnlink{NullVersion: true, SkipUpdate: true})).To(Succeed())
				})
				logs := &syncBuffer{}
				restore := driver.CaptureDebugLog(logs)
				n, err := pass(ctx)
				restore()
				Expect(err).NotTo(HaveOccurred())
				Expect(n).To(BeZero())
				Expect(logs.String()).To(ContainSubstring("did not list it"))
				Expect(logs.String()).To(ContainSubstring("another delete's removal of the version is pending"))
				Expect(logs.String()).NotTo(ContainSubstring("error=<nil>"))
			},
			Entry("on Squid", denc.Squid),
			Entry("on Tentacle", denc.Tentacle),
		)

		// Both callers leave a completion's head alone, and neither may log
		// the stale DEL as a young one: the version unlisted, the completion
		// having given way, and listed, its link landed and its reply lost.
		DescribeTable("logs a completion's head as held, not as a young removal",
			func(ctx SpecContext, r denc.Release, listed bool) {
				open(ctx, r)
				namedPut(ctx, "v1", "one")
				suspend()
				up, parts := newUpload(ctx, false)
				s.SetRandForTest(uniqueRand())
				if listed {
					hooks.add(&writeHook{match: links, n: 1, abandoned: func() error {
						return &radosclient.Error{Errno: int32(syscall.ETIMEDOUT), Op: "write"}
					}})
					_, err := s.Complete(ctx, up, parts)
					Expect(err).To(MatchError(op.ErrRequestTimedOut))
					settle(s)
					stoppedRemoval(ctx, "go-stopped")
					Expect(s.WriteRecordForTest(ctx, rec, version(""), nil, map[string]string{"go-stopped": driver.RemovalStalled})).To(Succeed())
				} else {
					stoppedRemoval(ctx, "go-stopped")
					_, err := s.Complete(ctx, up, parts)
					Expect(err).To(MatchError(op.ErrSlowDown))
				}
				Expect(nullDataListed()).To(HaveLen(map[bool]int{true: 1}[listed]))
				aged()
				logs := &syncBuffer{}
				restore := driver.CaptureDebugLog(logs)
				_, err := pass(ctx)
				restore()
				Expect(err).NotTo(HaveOccurred())
				Expect(pendingDels()).To(Equal([]string{"go-stopped"}), "nothing canceled")
				Expect(records(ctx)).To(HaveKey("go-stopped"), "the record is left")
				Expect(logs.String()).To(ContainSubstring("a recorded multipart completion wrote the head of a recorded version"))
				Expect(logs.String()).NotTo(ContainSubstring("a removal younger than the tag timeout"))
			},
			Entry("unlisted, on Squid", denc.Squid, false),
			Entry("unlisted, on Tentacle", denc.Tentacle, false),
			Entry("listed, on Squid", denc.Squid, true),
			Entry("listed, on Tentacle", denc.Tentacle, true),
		)

		// A purge judges no completion. The write that refused its fence moved
		// the tag, which refuses the DEL's remover as the fence would have.
		DescribeTable("a purge cancels though a write refused its fence",
			func(ctx SpecContext, r denc.Release) {
				open(ctx, r)
				namedPut(ctx, "v1", "one")
				suspend()
				stoppedRemoval(ctx, "go-stopped")
				_, err := nullPut(ctx, "tag-read", "read", op.PutParams{})
				Expect(err).To(MatchError(op.ErrSlowDown))
				s.SetRandForTest(uniqueRand())
				var moved string
				before(fences, 1, func() {
					_, merr := nullPut(ctx, "tag-over", "over", op.PutParams{})
					Expect(merr).To(MatchError(op.ErrSlowDown))
					moved = headTag()
				})
				n, err := s.RelistUnlisted(ctx, rec)
				Expect(err).NotTo(HaveOccurred())
				Expect(moved).To(HavePrefix("tag-over"), "the write landed before the fence")
				Expect(n).To(Equal(1), "the version listed, for the purge to delete")
				Expect(pendingDels()).To(BeEmpty(), "the DEL is canceled whatever its age")
				Expect(headTag()).To(Equal(moved), "the write's tag, which the refused fence left")
				Expect(broken()).To(BeFalse(), "the null version listed with no data on the OLH head")
			},
			Entry("on Squid", denc.Squid),
			Entry("on Tentacle", denc.Tentacle),
		)

		// A named version's head is judged by no completion's record either,
		// so an attribute write that refuses the fence stops nothing: the tag
		// it moved refuses the DEL's remover.
		DescribeTable("a pass cancels a named version's DEL though an attribute write refused its fence",
			func(ctx SpecContext, r denc.Release) {
				open(ctx, r)
				namedPut(ctx, "v1", "one")
				s.SetRandForTest(uniqueRand())
				x := s.NewIndexOpForTest(rec, version("v1"), "go-stopped")
				x.SetBILogFlagsForTest(rgwcls.BILogFlagVersionedOp)
				Expect(x.Prepare(ctx, rgwcls.OpDel)).To(Succeed())
				Expect(s.WriteRecordForTest(ctx, rec, version("v1"), nil, map[string]string{"go-stopped": driver.RemovalStalled})).To(Succeed())
				clock.Add(int64(130 * time.Second))
				clock.Add(int64(driver.UnlistedSettle))
				dels := func() int {
					en, ok := c.InstanceEntry(rookIndexPool, "", shard, rgwcls.ObjKey{Name: "k", Instance: "v1"})
					Expect(ok).To(BeTrue(), "v1's instance entry")
					n := 0
					for _, p := range en.PendingMap {
						if rgwcls.ModifyOp(p.Info.Op) == rgwcls.OpDel {
							n++
						}
					}
					return n
				}
				Expect(dels()).To(Equal(1), "the stopped remover's DEL")
				var moved []byte
				before(fences, 1, func() {
					Expect(s.SetObjectAttrs(ctx, head(ctx, "v1"), attrs, nil)).To(Succeed())
					moved = head(ctx, "v1").Attrs[meta.AttrIDTag]
				})
				_, err := s.RelistUnlistedForTest(ctx, rec)
				Expect(err).NotTo(HaveOccurred())
				settle(s)
				Expect(moved).NotTo(BeEmpty(), "the attribute write landed before the fence")
				Expect(head(ctx, "v1").Attrs[meta.AttrIDTag]).To(Equal(moved), "its tag, which the refused fence left")
				Expect(dels()).To(BeZero(), "the DEL is canceled")
			},
			Entry("on Squid", denc.Squid),
			Entry("on Tentacle", denc.Tentacle),
		)

		// The uploads of a key are listed under the prefix the multipart
		// namespace gives them, "<key>.", which every upload of a key named
		// "<key>.<rest>" shares. A reader that stopped at one page would have
		// spent it on another key's rows, which it discards, or on its own
		// key's rows that hold nothing, and held the fence for as long as they
		// were there, which ordinary write permission can arrange. The filter
		// keeps another key's rows from the page at all, and the pages this
		// key's own uploads fill are read to the listing's end.
		DescribeTable("reads past another key's rows and its own to repair the key",
			func(ctx SpecContext, r denc.Release) {
				open(ctx, r)
				// One row a page, so one row fills the first.
				page := driver.SetRecordedUploadsPageForTest(1)
				DeferCleanup(func() { driver.SetRecordedUploadsPageForTest(page) })
				// The fixture's period allows the bucket seven objects, which
				// the uploads below pass; this spec is about the listing, not
				// the quota (effectiveQuotas).
				rec.Info.Quota = meta.Quota{MaxSize: -1, MaxObjects: -1, Enabled: true}
				namedPut(ctx, "v1", "one")
				suspend()
				// The sibling's uploads sort before the key's own: their meta
				// names are "k.0sib.<id>.meta" and the key's "k.<id>.meta".
				// Two of them, so that they fill a one-row page and leave it
				// truncated with no row of the key in it.
				for _, seed := range []string{"SIBLINGONESIBLINGONESIBLINGONESI", "SIBLINGTWOSIBLINGTWOSIBLINGTWOSI"} {
					s.SetRandForTest(fixedRand(seed))
					_, serr := s.CreateUpload(ctx, rec, meta.ObjKey{Name: "k.0sib"}, op.UploadParams{
						Owner: initiator, OwnerName: "Alice", Placement: meta.PlacementRule{Name: "default-placement"},
						Attrs: attrsWithACL(initiator),
					})
					Expect(serr).NotTo(HaveOccurred())
				}
				// Two uploads of the key itself, whose ids sort before the
				// completing upload's, so that its row is not on the first
				// page and, once it is aborted, the pages the key's own rows
				// fill end without a match.
				for _, seed := range []string{"AAAAONEAAAAONEAAAAONEAAAAONEAAAA", "BBBBTWOBBBBTWOBBBBTWOBBBBTWOBBBB"} {
					s.SetRandForTest(fixedRand(seed))
					_, derr := s.CreateUpload(ctx, rec, version(""), op.UploadParams{
						Owner: initiator, OwnerName: "Alice", Placement: meta.PlacementRule{Name: "default-placement"},
						Attrs: attrsWithACL(initiator),
					})
					Expect(derr).NotTo(HaveOccurred())
				}
				settle(s)
				up, parts := newUpload(ctx, true)
				stoppedRemoval(ctx, "go-stopped")

				By("the completion answered 503, its version recorded")
				_, cerr := s.Complete(ctx, up, parts)
				Expect(cerr).To(MatchError(op.ErrSlowDown))
				completed := headTag()

				By("the reader's test, which reads past the other rows to the completion's own")
				clock.Add(int64(130 * time.Second))
				clock.Add(int64(driver.UnlistedSettle))
				Expect(uploads(ctx)).To(Equal(5), "two of the sibling, two of the key, and the completion's")
				held, herr := s.RecordedCompletionHeldForTest(ctx, rec, version(""))
				Expect(herr).NotTo(HaveOccurred())
				Expect(held).To(BeTrue(), "the sibling's rows spent none of the key's page, and its own pages were read to the end")

				By("a pass of the record's consumer, which does not fence")
				s.SetRandForTest(fixedRand("FENCEFENCEFENCEFENCEFENCEFENCEFEN"))
				_, perr := s.RelistUnlistedForTest(ctx, rec)
				Expect(perr).NotTo(HaveOccurred())
				Expect(headTag()).To(Equal(completed), "the head still carries the completion's write tag")

				By("the abort, after which nothing holds the fence")
				Expect(s.Abort(ctx, up)).To(Succeed())
				settle(s)
				held, herr = s.RecordedCompletionHeldForTest(ctx, rec, version(""))
				Expect(herr).NotTo(HaveOccurred())
				Expect(held).To(BeFalse(), "the completion's upload is gone, and the rows left, of the key and of the sibling, hold nothing")

				By("the pass that must then repair the key")
				n, perr := s.RelistUnlistedForTest(ctx, rec)
				Expect(perr).NotTo(HaveOccurred())
				Expect(n).To(Equal(1), "the version listed again, the sibling's upload notwithstanding")
				Expect(headTag()).NotTo(Equal(completed), "the head is fenced now")
				Expect(pendingDels()).To(BeEmpty(), "the stale DEL is canceled")
				Expect(records(ctx)).To(BeEmpty(), "the record is dropped")
				Expect(broken()).To(BeFalse(), "the null version listed with no data on the OLH head")
			},
			Entry("on Squid", denc.Squid),
			Entry("on Tentacle", denc.Tentacle),
		)
	})

	DescribeTable("leaves a named version's first link as it was: no entry read and no compare",
		func(ctx SpecContext, r denc.Release) {
			open(ctx, r)
			namedPut(ctx, "v1", "one")
			Expect(shardLinks()).To(HaveLen(1))
			Expect(linkCmps(0)).To(BeZero(), "a named version's first link compares no index entry")
			suspend()
			mustNullPut(ctx, "tag-null", "null-data")
			Expect(shardLinks()).To(HaveLen(2))
			Expect(linkCmps(1)).To(Equal(1), "the null version's first link compares its data entry")
		},
		Entry("on Squid", denc.Squid),
		Entry("on Tentacle", denc.Tentacle),
	)
})
