//go:build integration

package driver_test

import (
	"context"
	"fmt"
	"io"
	"math/rand/v2"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	awss3 "github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jhoblitt/rgw-go/internal/meta"
	"github.com/jhoblitt/rgw-go/internal/radosclient"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephtap"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephtest"
	"github.com/jhoblitt/rgw-go/internal/testutil/rgwpause"
)

// nullHistories runs histories on one bucket, whose keys have null versions alone.
type nullHistories struct {
	*mixedSite
	first, second *awss3.Client // stop before one of their writes
	taps          [2]*cephtap.Tap
	late          *awss3.Client     // whose clock has every lock lapsed
	stops         *rgwpause.Gateway // a radosgw that stops in a completion
	stopping      *awss3.Client
}

// nullHistory is a random history of an upload: completions by rgw-go and radosgw,
// each stopped before any of its writes while others go on, and aborts, parts sent
// again, deletes, PUTs, copies and passes of the GC between them.
type nullHistory struct {
	*nullHistories
	*upload        // as begun
	r              *rand.Rand
	cur            *upload // with the parts sent since
	resends        int
	stopped        bool              // whether a radosgw did, ever
	copies         map[string]string // the bodies of the copies made, by key
	held           *rgwpause.Hold    // the radosgw that stopped, whose completion ends heldDone
	heldDone       chan struct{}
	mu             sync.Mutex
	trace          []string
	bodies         map[string]bool // those the object may have
	changes, asked int64           // of the key, by others than completions: now, and as of the last 200
	by             []string        // who answered 200 since
	deleted        bool            // once, by a client

	// over is the body of the object that the key has from the start, or "". Such a
	// history has a radosgw abort where another has it complete, as an object that a
	// radosgw completed over parts queued for the GC is lost whatever rgw-go does.
	over string
	// locked is whether a request ever locked the upload, and replaced whether a
	// completion stalled that had replaced the object already, and may not hold its parts.
	locked, replaced atomic.Bool
	put              bool // once, by a client, over the object
}

// replacesHead matches a head write over an object.
func replacesHead(op cephtap.Op) bool {
	return setsManifest(op) && cephtap.Step(func(st *radosclient.CmpXattrStep) bool { return st.Name == meta.AttrIDTag })(op)
}

func (h *nullHistory) say(format string, args ...any) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.trace = append(h.trace, fmt.Sprintf(format, args...))
}

// changed has the 200s so far count for nothing, as a client changes the key.
func (h *nullHistory) changed() { atomic.AddInt64(&h.changes, 1) }

func (h *nullHistory) complete(ctx context.Context, who string, u *upload, g *awss3.Client) {
	at := atomic.LoadInt64(&h.changes)
	h.locked.Store(true)
	got := completeAs(ctx, u, g)
	h.say("%s completes: %d", who, statusOf(got.err))
	h.mu.Lock()
	defer h.mu.Unlock()
	if got.err != nil || at != atomic.LoadInt64(&h.changes) {
		return
	}
	if h.asked != at {
		h.by = nil
	}
	h.by, h.asked = append(h.by, who), at
}

// stopsAt completes the upload through g, an rgw-go, with a few events, at a depth,
// before its write n, if it makes as many.
func (h *nullHistory) stopsAt(ctx context.Context, who string, g *awss3.Client, tap *cephtap.Tap, n, most, depth int) {
	h.say("%s to its write %d {", who, n)
	done, first, wrote := make(chan struct{}), !h.locked.Load(), tap.Record(replacesHead)
	arm := tap.On(cephtap.Writes).Skip(n).MayTakeNone().Before(func(_ context.Context, at cephtap.Op) {
		defer GinkgoRecover()
		defer close(done)
		if replacesHead(at) || first && len(wrote.Ops()) > 0 {
			h.replaced.Store(true)
		}
		for range 1 + h.r.IntN(most) {
			h.event(ctx, depth)
		}
	}).Send()
	h.complete(ctx, who, h.cur, g)
	arm.Disarm()
	if len(arm.Ops()) > 0 {
		<-done
	}
	h.say("}")
}

func (h *nullHistory) lapses(ctx context.Context) {
	p, oid := h.uploads(ctx), metaOID(h.bucket(ctx), h.key, h.id)
	lockers, err := p.ListLockers(ctx, oid, "RGWCompleteMultipart")
	if err != nil {
		return // the upload is gone
	}
	for _, l := range lockers {
		_ = p.BreakLock(ctx, oid, "RGWCompleteMultipart", l.Client, l.Cookie) //nolint:errcheck // its holder may let it go first
	}
}

// goesOn has the radosgw that stopped finish.
func (h *nullHistory) goesOn() {
	if h.held != nil {
		h.say("the stopped radosgw goes on")
		Expect(h.held.Release()).To(Succeed())
		<-h.heldDone
		h.held = nil
	}
}

func (h *nullHistory) gateway() (*awss3.Client, string) {
	if h.r.IntN(2) == 0 {
		return h.radosgw, "radosgw"
	}
	return h.rgwGo, "rgw-go"
}

// anyVersion is one of the versions the key lists, or "".
func (h *nullHistory) anyVersion(ctx context.Context) string {
	ids := listed(ctx, h.rgwGo, h.key)
	if len(ids) == 0 {
		return ""
	}
	slices.Sort(ids)
	return ids[h.r.IntN(len(ids))]
}

func (h *nullHistory) deletes(ctx context.Context, g *awss3.Client, id string) int {
	h.changed()
	h.deleted = true
	_, err := g.DeleteObject(ctx, &awss3.DeleteObjectInput{Bucket: aws.String("mixed"), Key: aws.String(h.key), VersionId: aws.String(id)})
	return statusOf(err)
}

// event is one more thing that happens. The order of its draws is what a seed's
// histories are.
func (h *nullHistory) event(ctx context.Context, depth int) {
	if h.r.IntN(5) > 0 {
		h.lapses(ctx)
		h.say("the lock lapses")
	}
	switch h.r.IntN(16) {
	case 0:
		if h.resends < 4 && h.stands(ctx, h.upload) < 300 {
			h.sendsAgain(ctx)
		}
	case 1, 2:
		if h.held != nil {
			h.goesOn()
			return
		}
		h.radosgwStops(ctx)
	case 3:
		if h.over != "" {
			h.aborts(ctx, "radosgw", h.radosgw)
			return
		}
		h.complete(ctx, "radosgw", h.cur, h.radosgw)
	case 4, 5:
		h.complete(ctx, "a late rgw-go", h.cur, h.late)
	case 6, 7:
		if depth == 0 {
			h.stopsAt(ctx, "a second rgw-go", h.second, h.taps[1], h.r.IntN(20), 2, 1)
		}
	case 8:
		if id := h.anyVersion(ctx); id != "" {
			g, name := h.gateway()
			h.say("%s deletes the object: %d", name, h.deletes(ctx, g, id))
			h.changed()
		}
	case 9:
		h.collect(ctx)
		h.say("the GC runs")
	case 10:
		g, name := h.gateway()
		h.aborts(ctx, name, g)
	case 11, 12:
		if h.anyVersion(ctx) != "" && !h.deleted {
			h.copied(ctx)
		}
	case 13:
		if h.anyVersion(ctx) != "" {
			_, err := h.rgwGo.PutObjectTagging(ctx, &awss3.PutObjectTaggingInput{
				Bucket: aws.String("mixed"), Key: aws.String(h.key), Tagging: &types.Tagging{TagSet: []types.Tag{{Key: aws.String("a"), Value: aws.String("b")}}},
			})
			h.say("rgw-go tags the object: %d", statusOf(err))
		}
	case 14:
		g, name := h.gateway()
		h.changed()
		h.put = true
		_, err := g.PutObject(ctx, &awss3.PutObjectInput{Bucket: aws.String("mixed"), Key: aws.String(h.key), Body: strings.NewReader("a put")})
		h.changed()
		h.say("%s puts: %d", name, statusOf(err))
	case 15:
		if id := h.anyVersion(ctx); id != "" {
			var both sync.WaitGroup
			h.changed()
			both.Go(func() { h.deletes(ctx, h.rgwGo, id) })
			both.Go(func() { h.complete(ctx, "beside its delete, a late rgw-go", h.cur, h.late) })
			both.Wait()
			h.changed()
		}
	}
}

func (h *nullHistory) aborts(ctx context.Context, who string, g *awss3.Client) {
	h.locked.Store(true)
	h.say("%s aborts: %d", who, statusOf(abort(ctx, g, h.upload)))
}

func (h *nullHistory) sendsAgain(ctx context.Context) {
	h.resends++
	body := fmt.Sprintf("again%d", h.resends)
	if h.r.IntN(3) == 0 {
		body = "bbbb"
	}
	out, err := h.rgwGo.UploadPart(ctx, &awss3.UploadPartInput{
		Bucket: aws.String("mixed"), Key: aws.String(h.key), UploadId: aws.String(h.id), PartNumber: aws.Int32(2), Body: strings.NewReader(body),
	})
	if err != nil {
		return
	}
	next := *h.cur
	next.parts, next.body = []types.CompletedPart{h.cur.parts[0], {PartNumber: aws.Int32(2), ETag: out.ETag}}, "aaaa"+body
	h.cur, h.bodies[next.body] = &next, true
	h.say("part 2 is sent again, as %q", body)
}

func (h *nullHistory) radosgwStops(ctx context.Context) {
	at, where := rgwpause.At{Object: metaOID(h.bucket(ctx), h.key, h.id), Step: "exec rgw.obj_remove"}, "removal of the upload"
	if h.over == "" && h.r.IntN(3) == 0 {
		at, where = rgwpause.At{Pool: *h.ZoneParams().PlacementPools["default-placement"].StorageClasses["STANDARD"].DataPool, Step: "setxattr user.rgw.manifest"}, "head"
	}
	at.MayTakeNone = true
	hold, done, u := h.stops.Hold(at), make(chan struct{}), h.cur
	go func() {
		defer close(done)
		if h.over != "" {
			h.aborts(ctx, "the stopped radosgw", h.stopping)
			return
		}
		h.complete(ctx, "the stopped radosgw", u, h.stopping)
	}()
	reached := make(chan error, 1)
	waiting, waits := context.WithCancel(ctx)
	defer waits()
	go func() {
		_, err := hold.Reached(waiting)
		reached <- err
	}()
	select {
	case err := <-reached:
		Expect(err).NotTo(HaveOccurred())
		h.say("a radosgw stops before its %s", where)
		h.held, h.heldDone, h.stopped = hold, done, true
	case <-done:
		_ = hold.Release() //nolint:errcheck // that it held nothing
	}
}

func (h *nullHistory) copied(ctx context.Context) {
	body, err := objectBody(ctx, h.rgwGo, h.key)
	if err != nil {
		return
	}
	g, name := h.gateway()
	h.r.IntN(3)
	to := fmt.Sprintf("%s-copy%d", h.key, len(h.copies))
	if _, err = g.CopyObject(ctx, &awss3.CopyObjectInput{Bucket: aws.String("mixed"), Key: aws.String(to), CopySource: aws.String("mixed/" + h.key)}); err == nil {
		h.copies[to] = body
	}
	h.say("%s copies the object: %d", name, statusOf(err))
}

func objectBody(ctx context.Context, g *awss3.Client, key string) (string, error) {
	out, err := g.GetObject(ctx, &awss3.GetObjectInput{Bucket: aws.String("mixed"), Key: aws.String(key)})
	if err != nil {
		return "", err
	}
	defer out.Body.Close() //nolint:errcheck // read to its end
	b, err := io.ReadAll(out.Body)
	return string(b), err
}

// left is the objects of the key, its parts and its copies that are stored.
func (h *nullHistory) left(ctx context.Context) []string {
	return slices.DeleteFunc(h.stored(ctx), func(oid string) bool {
		return !strings.Contains(oid, "_"+h.key+".") && !strings.HasSuffix(oid, "_"+h.key) && !strings.Contains(oid, "_"+h.key+"-copy")
	})
}

// run plays the history, and returns what is wrong at its end.
func (h *nullHistory) run(ctx context.Context) (faults []string) {
	n := h.r.IntN(20)
	if h.r.IntN(3) == 0 {
		h.event(ctx, 1)
	}
	h.stopsAt(ctx, "an rgw-go", h.first, h.taps[0], n, 4, 0)
	h.goesOn()
	if h.r.IntN(2) == 0 {
		h.lapses(ctx)
		h.complete(ctx, "at the end, rgw-go", h.cur, h.rgwGo)
	}
	h.collect(ctx)
	clients := map[string]*awss3.Client{"rgw-go": h.rgwGo, "radosgw": h.radosgw}
	if h.asked == atomic.LoadInt64(&h.changes) && slices.ContainsFunc(h.by, func(who string) bool { return strings.Contains(who, "rgw-go") }) {
		for name, g := range clients {
			if body, err := objectBody(ctx, g, h.key); err != nil || !h.bodies[body] {
				faults = append(faults, fmt.Sprintf("%s reads %q (%v), answered 200 for by %v", name, body, err, h.by))
			}
		}
	}
	if h.over != "" && atomic.LoadInt64(&h.changes) == 0 && !h.replaced.Load() {
		for name, g := range clients {
			if body, err := objectBody(ctx, g, h.key); err != nil || body != h.over && !h.bodies[body] {
				faults = append(faults, fmt.Sprintf("%s reads %q (%v), over %q", name, body, err, h.over))
			}
		}
	}
	for to, want := range h.copies {
		for name, g := range clients {
			if body, err := objectBody(ctx, g, to); err != nil || body != want {
				faults = append(faults, fmt.Sprintf("%s reads the copy %s as %q (%v)", name, to, body, err))
			}
		}
		removeNullVersion(ctx, h.mixedSite, h.rgwGo, to)
	}
	// By its name, since a radosgw's delete beside a write can leave it unlisted.
	Expect(h.deletes(ctx, h.rgwGo, "null")).To(BeNumerically("<", 300))
	if h.stands(ctx, h.upload) < 300 {
		h.lapses(ctx)
		Expect(abort(ctx, h.late, h.upload)).To(Succeed())
	}
	h.collect(ctx)
	// docs/differences.md says why a part sent since a lock lapsed may stay stored, and
	// why all may where a radosgw ends the upload while rgw-go gives its object
	// references. docs/ceph-upstream-bugs.md, "A CompleteMultipartUpload that loses its
	// head write's race leaks its parts", is why those stay that a PUT kept an object
	// from being written over.
	if left := h.left(ctx); len(left) > 0 && h.resends == 0 && !h.stopped && (h.over == "" || !h.put) {
		faults = append(faults, fmt.Sprintf("LEFT %v", left))
	}
	return faults
}

var _ = Describe("random histories of an upload and its null version", cephtest.CheckCluster, func() {
	for _, status := range nullStates {
		runs := func(ctx context.Context, seed, part uint64, over string) {
			GinkgoHelper()
			w := &nullHistories{mixedSite: newMixedSite(ctx, status)}
			w.first, w.taps[0] = w.tapped(ctx)
			w.second, w.taps[1] = w.tapped(ctx)
			w.late, w.stops = w.later(ctx, 5*time.Minute), rgwpause.Start(ctx, w)
			w.stopping = cephtest.S3Client(w.stops.URL, "ALICE", "secret")
			var faults []string
			for i := range uint64(35) {
				key := fmt.Sprintf("h%d", i)
				if over != "" {
					put(ctx, w.rgwGo, key, over, "")
				}
				u := begin(ctx, w.rgwGo, key, "", "aaaa", "bbbb")
				h := &nullHistory{
					nullHistories: w, upload: u, cur: u, asked: -1, over: over,
					r:      rand.New(rand.NewPCG(seed*10+part, i)), //nolint:gosec // a history to repeat, no secret
					copies: map[string]string{}, bodies: map[string]bool{u.body: true},
				}
				for _, fault := range h.run(ctx) {
					faults = append(faults, fmt.Sprintf("history %d: %s\n\t%s", i, fault, strings.Join(h.trace, "\n\t")))
				}
			}
			Expect(faults).To(BeEmpty())
		}
		for part := range uint64(2) {
			for _, seed := range []uint64{201, 202, 203, 204, 205, 206, 207, 208, 209, 303} {
				It(fmt.Sprintf("lose no object rgw-go answered 200 for, versioning %q, seed %d, part %d", status, seed, part), func(ctx SpecContext) {
					runs(ctx, seed, part, "")
				}, SpecTimeout(5*time.Minute))
			}
			for _, seed := range []uint64{401, 402, 403, 404} {
				It(fmt.Sprintf("lose no object that the key had, versioning %q, seed %d, part %d", status, seed, part), func(ctx SpecContext) {
					runs(ctx, seed, part, "old")
				}, SpecTimeout(5*time.Minute))
			}
		}
	}
})
