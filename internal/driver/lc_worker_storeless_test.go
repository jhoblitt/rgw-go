package driver

import (
	"context"
	"slices"
	"sync"
	"time"
	_ "time/tzdata" // the zone specs load zones a host may lack

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jhoblitt/rgw-go/internal/meta"
	"github.com/jhoblitt/rgw-go/internal/radosclient"
	"github.com/jhoblitt/rgw-go/internal/testutil/storeless"
)

// lcClock is the clock the worker specs run a cluster's locks and the
// workers on.
type lcClock struct {
	mu sync.Mutex
	t  time.Time
}

func (k *lcClock) now() time.Time {
	k.mu.Lock()
	defer k.mu.Unlock()
	return k.t
}

func (k *lcClock) advance(d time.Duration) {
	k.mu.Lock()
	defer k.mu.Unlock()
	k.t = k.t.Add(d)
}

// lcWaits records the waits a worker asks for, each answered by on, nil
// for at once.
type lcWaits struct {
	mu    sync.Mutex
	waits []time.Duration
	on    func(ctx context.Context, d time.Duration) error
}

func (f *lcWaits) sleep(ctx context.Context, d time.Duration) error {
	f.mu.Lock()
	f.waits = append(f.waits, d)
	on := f.on
	f.mu.Unlock()
	if on != nil {
		return on(ctx, d)
	}
	return nil
}

func (f *lcWaits) recorded() []time.Duration {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.waits)
}

// lcRun is one bucket pass a recorder ran.
type lcRun struct {
	cookie string
	claim  lcClaim
	stopAt time.Time
}

// lcRecorder is the bucket pass of the worker specs: it refuses the keys in
// refused, records each run, and answers result's error for its key, or
// what during returns when set.
type lcRecorder struct {
	mu      sync.Mutex
	refused map[string]bool
	result  map[string]error
	during  func(ctx context.Context, w *lcWorker, c lcClaim) error
	runs    []lcRun
}

func (r *lcRecorder) claimable(_ context.Context, _ *lcWorker, key string) (bool, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return !r.refused[key], nil
}

func (r *lcRecorder) run(ctx context.Context, w *lcWorker, c lcClaim, stopAt time.Time) error {
	r.mu.Lock()
	r.runs = append(r.runs, lcRun{cookie: w.cookie, claim: c, stopAt: stopAt})
	during, res := r.during, r.result[c.entry.Bucket]
	r.mu.Unlock()
	if during != nil {
		return during(ctx, w, c)
	}
	return res
}

// keys returns the keys of the runs since the last take, in order, and
// forgets them.
func (r *lcRecorder) take() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	keys := make([]string, 0, len(r.runs))
	for _, run := range r.runs {
		keys = append(keys, run.claim.entry.Bucket)
	}
	r.runs = nil
	return keys
}

func (r *lcRecorder) lastRun() lcRun {
	GinkgoHelper()
	r.mu.Lock()
	defer r.mu.Unlock()
	Expect(r.runs).NotTo(BeEmpty())
	return r.runs[len(r.runs)-1]
}

// newLCWorkerStore is a Store holding what the lifecycle worker reads, with
// radosgw's defaults: one worker, a 90 s lock, the window 00:00-06:00, no
// debug interval and sessions cleared.
func newLCWorkerStore(c radosclient.Cluster, shards uint32) *Store {
	return &Store{
		pools: newPoolCache(c),
		zone:  &zoneConfig{Params: meta.ZoneParams{LCPool: meta.Pool{Name: lcSpecPool, NS: lcSpecNS}}},
		opts: options{
			lcMaxObjs: shards, lcThreads: true, lcMaxWorker: 1, lcMaxWPWorker: 1, lcLockMaxTime: 90 * time.Second,
			lcDebugInterval: -time.Second, lcWorkTime: lcWorkTime{endHour: 6}, lcAutoSessionClear: true,
		},
	}
}

func identityPerm(n int) []int {
	p := make([]int, n)
	for i := range p {
		p[i] = i
	}
	return p
}

// lcIST is five and a half hours ahead of UTC, so a local day and a UTC
// day part at 18:30Z, and lcT0 is 01:30 there on 2026-10-21, inside the
// default work window.
var (
	lcIST = time.FixedZone("IST", 5*3600+1800)
	lcT0  = time.Date(2026, 10, 21, 1, 30, 0, 0, lcIST)
)

var _ = Describe("the lifecycle worker", func() {
	var (
		s  *Store
		ws *lcWorkers
		w  *lcWorker
	)
	BeforeEach(func() {
		s = newLCWorkerStore(nil, 1)
		ws = newLCWorkers(s, &lcRecorder{})
		ws.loc = lcIST
		w = ws.worker(0)
	})

	Describe("the schedule", func() {
		DescribeTable("works inside rgw_lifecycle_work_time, local time, both ends included", storeless.Spec,
			func(window lcWorkTime, at time.Time, want bool) {
				s.opts.lcWorkTime = window
				Expect(w.shouldWork(at)).To(Equal(want))
			},
			Entry("01:30 local in 00:00-06:00, 20:00Z the day before", lcWorkTime{endHour: 6}, time.Date(2026, 10, 20, 20, 0, 0, 0, time.UTC), true),
			Entry("06:30 local in 00:00-06:00, 01:00Z", lcWorkTime{endHour: 6}, time.Date(2026, 10, 21, 1, 0, 0, 0, time.UTC), false),
			Entry("06:00:59 local, the end minute", lcWorkTime{endHour: 6}, time.Date(2026, 10, 21, 6, 0, 59, 0, lcIST), true),
			Entry("06:01 local", lcWorkTime{endHour: 6}, time.Date(2026, 10, 21, 6, 1, 0, 0, lcIST), false),
			Entry("23:00 local in 22:30-02:15", lcWorkTime{22, 30, 2, 15}, time.Date(2026, 10, 21, 23, 0, 0, 0, lcIST), true),
			Entry("01:00 local in 22:30-02:15, past midnight", lcWorkTime{22, 30, 2, 15}, time.Date(2026, 10, 21, 1, 0, 0, 0, lcIST), true),
			Entry("02:15 local in 22:30-02:15", lcWorkTime{22, 30, 2, 15}, time.Date(2026, 10, 21, 2, 15, 0, 0, lcIST), true),
			Entry("02:16 local in 22:30-02:15", lcWorkTime{22, 30, 2, 15}, time.Date(2026, 10, 21, 2, 16, 0, 0, lcIST), false),
			Entry("22:29 local in 22:30-02:15", lcWorkTime{22, 30, 2, 15}, time.Date(2026, 10, 21, 22, 29, 0, 0, lcIST), false),
		)

		It("always works in debug mode", storeless.Spec, func() {
			s.opts.lcDebugInterval = 10 * time.Second
			Expect(w.shouldWork(time.Date(2026, 10, 21, 12, 0, 0, 0, lcIST))).To(BeTrue())
		})

		DescribeTable("waits until the window's next local start", storeless.Spec,
			func(window lcWorkTime, end time.Time, want time.Duration) {
				s.opts.lcWorkTime = window
				Expect(w.nextStart(end.Add(-time.Hour), end)).To(Equal(want))
			},
			Entry("from 23:30 local, 18:00Z, to 00:00 local", lcWorkTime{endHour: 6}, time.Date(2026, 10, 20, 18, 0, 0, 0, time.UTC), 30*time.Minute),
			Entry("from 01:30 local to the next day's 00:00", lcWorkTime{endHour: 6}, lcT0, 22*time.Hour+30*time.Minute),
			Entry("from the start itself, a day", lcWorkTime{endHour: 6}, time.Date(2026, 10, 21, 0, 0, 0, 0, lcIST), 24*time.Hour),
			Entry("from 21:00 local to 22:30 local", lcWorkTime{22, 30, 2, 15}, time.Date(2026, 10, 21, 21, 0, 0, 0, lcIST), 90*time.Minute),
			Entry("the end's fraction dropped, as time_t drops it", lcWorkTime{endHour: 6}, time.Date(2026, 10, 21, 23, 59, 59, 500e6, lcIST), time.Second),
		)

		DescribeTable("in debug mode waits what remains of the interval since the pass started, in whole seconds", storeless.Spec,
			func(took, want time.Duration) {
				s.opts.lcDebugInterval = 10 * time.Second
				Expect(w.nextStart(lcT0, lcT0.Add(took))).To(Equal(want))
			},
			Entry("3.5 s taken", 3500*time.Millisecond, 6*time.Second),
			Entry("the whole interval taken", 10*time.Second, time.Duration(0)),
			Entry("more than the interval taken", 12*time.Second, time.Duration(0)),
		)
	})

	Describe("startup", func() {
		It("names worker ix's cookie lc_thrd: <ix>", storeless.Spec, func() {
			Expect(ws.worker(0).cookie).To(Equal("lc_thrd: 0"))
			Expect(ws.worker(2).cookie).To(Equal("lc_thrd: 2"))
		})
	})
})

var _ = Describe("lcLocalTime", func() {
	DescribeTable("is mktime of the local day's fields at hour:minute, keeping the reference's daylight-saving flag",
		func(ref time.Time, hour, minute int, zone string, want time.Time) {
			loc, err := time.LoadLocation(zone)
			Expect(err).NotTo(HaveOccurred())
			Expect(lcLocalTime(ref, hour, minute, loc)).To(BeTemporally("==", want))
		},
		Entry("midnight of the local day ahead of UTC", time.Date(2026, 10, 20, 19, 0, 0, 0, time.UTC), 0, 0,
			"Asia/Kolkata", time.Date(2026, 10, 20, 18, 30, 0, 0, time.UTC)),
		Entry("an hour past a day, carried to the next", time.Date(2026, 10, 20, 12, 0, 0, 0, time.UTC), 25, 0,
			"UTC", time.Date(2026, 10, 21, 1, 0, 0, 0, time.UTC)),
		Entry("a negative minute, carried back", time.Date(2026, 10, 20, 12, 0, 0, 0, time.UTC), 0, -30,
			"UTC", time.Date(2026, 10, 19, 23, 30, 0, 0, time.UTC)),
		Entry("New York's midnight the day it springs forward, read at the reference's EDT", time.Date(2026, 3, 8, 16, 0, 0, 0, time.UTC), 0, 0,
			"America/New_York", time.Date(2026, 3, 8, 4, 0, 0, 0, time.UTC)),
		Entry("New York's 02:30 that day, which the zone skips, read at the reference's EDT", time.Date(2026, 3, 8, 16, 0, 0, 0, time.UTC), 2, 30,
			"America/New_York", time.Date(2026, 3, 8, 6, 30, 0, 0, time.UTC)),
		Entry("New York's midnight the day before, the zone's own", time.Date(2026, 3, 7, 16, 0, 0, 0, time.UTC), 0, 0,
			"America/New_York", time.Date(2026, 3, 7, 5, 0, 0, 0, time.UTC)),
	)
})
