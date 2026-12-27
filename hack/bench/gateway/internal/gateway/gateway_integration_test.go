//go:build integration

package gateway_test

import (
	"compress/gzip"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jhoblitt/rgw-go/hack/bench/gateway/internal/gateway"
	"github.com/jhoblitt/rgw-go/hack/internal/harness/harnesstest"
	"github.com/jhoblitt/rgw-go/internal/meta"
	"github.com/jhoblitt/rgw-go/internal/op"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephsite"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephtest"
)

// The specs run a part of a run at a time: a whole run compacts the OSD and
// benchmarks the radosgw that every spec's cluster shares.

// clusterRun is a Runner with waits a spec can afford, and the state of a run
// on the run's cluster in the site that args name.
func clusterRun(s gateway.Settings, args ...string) (*gateway.Runner, gateway.State) {
	GinkgoHelper()
	cl := harnesstest.Cluster()
	s.Release, s.Gateway, s.Repo, s.Rooket, s.GoTags = cl.Release, "radosgw", GinkgoT().TempDir(), cl.Rooket, "ceph_preview"
	cfg, err := s.Check()
	Expect(err).NotTo(HaveOccurred())
	r := gateway.NewRunner(io.Discard, GinkgoWriter, func(w io.Writer) slog.Handler { return slog.NewJSONHandler(w, nil) })
	r.SiteWait, r.SitePoll, r.GCWait, r.GCPoll = time.Minute, time.Second, time.Minute, time.Second
	r.SpaceWait, r.SpacePoll, r.PurgeTimeout = 0, time.Second, 2*time.Minute
	st := gateway.NewState(cfg, time.Now(), gateway.Facts{
		Cluster: cl, Site: args, DataPool: cephtest.RunPool(), Placement: "default-placement",
		Log: slog.New(slog.NewJSONHandler(GinkgoWriter, nil)),
	})
	Expect(os.MkdirAll(st.Dir(), 0o750)).To(Succeed())
	return r, st
}

var _ = Describe("a run on the cluster's radosgw, which it only reads", cephtest.CheckCluster, func() {
	It("finds its site, endpoint, entity and pod, and samples its process", func(ctx SpecContext) {
		r, st := clusterRun(gateway.Settings{})
		Expect(r.UseSite(ctx, st)).To(Succeed())
		f := st.Learned()
		Expect(f.Site).To(Equal([]string{"--rgw-realm=ceph-objectstore", "--rgw-zonegroup=ceph-objectstore", "--rgw-zone=ceph-objectstore"}))
		Expect(f.RadosgwEndpoint).To(MatchRegexp(`^http://[0-9.]+:\d+$`))
		Expect(f.RadosgwEntity).To(Equal("client.rgw.ceph.objectstore.a"))
		Expect(f.RadosgwPod).To(HavePrefix("rook-ceph-rgw-ceph-objectstore-a-"))

		st = gateway.NewState(gateway.Config{}, time.Now(), gateway.Facts{
			Cluster: harnesstest.Cluster(), Target: "pod:" + f.RadosgwPod, Log: slog.New(slog.NewJSONHandler(GinkgoWriter, nil)),
		})
		path := filepath.Join(GinkgoT().TempDir(), "samples.csv")
		stop := make(chan struct{})
		time.AfterFunc(3*time.Second, func() { close(stop) })
		Expect(r.SampleTarget(ctx, st, stop, path)).To(Succeed())
		data, err := os.ReadFile(path)
		Expect(err).NotTo(HaveOccurred())
		Expect(string(data)).To(MatchRegexp(`^time,utime,stime,threads,rss_kib\n(\d+\.\d{3},\d+\.\d\d,\d+\.\d\d,\d+,\d+\n)+$`))
	})

	It("holds it to the parity options, by what it runs with and by what the monitors give", func(ctx SpecContext) {
		r, st := clusterRun(gateway.Settings{})
		Expect(r.UseSite(ctx, st)).To(Succeed())
		entity := st.Learned().RadosgwEntity
		repo := filepath.Join("..", "..", "..", "..", "..") // this checkout
		Expect(st.SetParity(repo, nil)).To(Succeed())
		Expect(r.WriteConfig(ctx, st)).To(Succeed())
		data, err := os.ReadFile(filepath.Join(st.Dir(), "config.json"))
		Expect(err).NotTo(HaveOccurred())
		var config map[string]struct {
			Source  string            `json:"source"`
			Options map[string]string `json:"options"`
		}
		Expect(json.Unmarshal(data, &config)).To(Succeed())
		Expect(config[entity].Source).To(Equal("config show"))
		Expect(config["client.rgw.rgw-go"].Source).To(Equal("config get"))

		// What the radosgw runs with now passes; any other value is refused.
		running := config[entity].Options
		Expect(st.SetParity(repo, maps.Clone(running))).To(Succeed())
		Expect(r.ParityCheck(ctx, st, entity, "show")).To(Succeed())
		Expect(st.SetParity(repo, map[string]string{"rgw_enable_gc_threads": "neither"})).To(Succeed())
		Expect(r.ParityCheck(ctx, st, entity, "show")).To(MatchError(ContainSubstring(", not the parity setting neither: run make ")))
		running["rgw_go_no_such_option"] = "1"
		Expect(st.SetParity(repo, running)).To(Succeed())
		Expect(r.ParityCheck(ctx, st, entity, "show")).To(
			MatchError(ContainSubstring("ceph config show " + entity + " rgw_go_no_such_option failed: ")))
	})

	It("wants twice a profile's dataset free in the data pool", func(ctx SpecContext) {
		r, st := clusterRun(gateway.Settings{Smoke: "1"})
		Expect(r.NeedSpace(ctx, st, "small-get")).To(Succeed())
		r, st = clusterRun(gateway.Settings{Profiles: []string{"large-get"}, LargeObjects: "1000000"})
		Expect(r.NeedSpace(ctx, st, "large-get")).To(MatchError(MatchRegexp(
			`^large-get: the data pool can take \d+ B, under twice the \d+ B its dataset holds$`)))
	})
})

var _ = Describe("a run in its radosgw's site", cephtest.CheckCluster, func() {
	var (
		store *cephsite.Store
		owner meta.UserID
		r     *gateway.Runner
		st    gateway.State
	)

	admin := func(ctx context.Context, args ...string) []byte {
		GinkgoHelper()
		out, err := harnesstest.Cluster().Toolbox(ctx, slices.Concat([]string{"radosgw-admin"}, args, store.Args())...)
		Expect(err).NotTo(HaveOccurred())
		return out
	}
	BeforeEach(func(ctx SpecContext) {
		owner = meta.UserID{ID: "bench"}
		store = cephsite.New(ctx, cephsite.Config{ZoneGroup: meta.ZoneGroup{APIName: "bench-region"}})
		r, st = clusterRun(gateway.Settings{}, store.Args()...)
	})

	It("reads the zonegroup's region and default placement", func(ctx SpecContext) {
		apiName, placement, err := r.Zonegroup(ctx, st)
		Expect(err).NotTo(HaveOccurred())
		Expect([]string{apiName, placement}).To(Equal([]string{"bench-region", "default-placement"}))
	})

	It("needs the comp profiles' class in the default placement, with a compressor", func(ctx SpecContext) {
		Expect(r.CheckClass(ctx, st)).To(MatchError(ContainSubstring("the placement default-placement has no storage class COMP_ZLIB: run make populate")))
		pool := store.ZoneParams().PlacementPools["default-placement"].StorageClasses[meta.StorageClassStandard].DataPool.String()
		admin(ctx, "zonegroup", "placement", "add", "--placement-id=default-placement", "--storage-class=COMP_ZLIB")
		admin(ctx, "zone", "placement", "add", "--placement-id=default-placement", "--storage-class=COMP_ZLIB", "--data-pool="+pool)
		Expect(r.CheckClass(ctx, st)).To(MatchError(ContainSubstring("has no compressor, so the comp profiles would write uncompressed")))
		admin(ctx, "zone", "placement", "modify", "--placement-id=default-placement", "--storage-class=COMP_ZLIB", "--compression=zlib")
		Expect(r.CheckClass(ctx, st)).To(Succeed())
	})

	It("creates its user, finds it again, and leaves one that has other keys alone", func(ctx SpecContext) {
		for range 2 {
			ours, err := r.EnsureUser(ctx, st)
			Expect(err).NotTo(HaveOccurred())
			Expect(ours).To(BeTrue())
		}
		admin(ctx, "user", "rm", "--uid=bench")
		admin(ctx, "user", "create", "--uid=bench", "--display-name=someone", "--access-key=SOMEONE", "--secret-key=else")
		_, other := clusterRun(gateway.Settings{}, store.Args()...)
		ours, err := r.EnsureUser(ctx, other)
		Expect(err).To(MatchError("the user bench exists without the key BENCH0000000000000AK; remove it and rerun"))
		Expect(ours).To(BeFalse(), "so the run does not remove it")
	})

	It("tells a bucket that exists from one that does not, and from a lookup that tells nothing", func(ctx SpecContext) {
		Expect(st.BucketExists(ctx, "bench-small")).To(BeFalse())
		store.AddBucket("bench-small", meta.Owner{User: &owner}, nil)
		Expect(st.BucketExists(ctx, "bench-small")).To(BeTrue())
		// The name is an argument, never part of the toolbox's script.
		Expect(st.BucketExists(ctx, "bench-small; exit 0")).To(BeFalse())
		_, lost := clusterRun(gateway.Settings{}, append(store.Args(), "--rgw-go-no-such-option")...)
		_, err := lost.BucketExists(ctx, "bench-small")
		Expect(err).To(MatchError(ContainSubstring("radosgw-admin bucket stats --bucket bench-small exited ")))
	})

	It("finds the bench buckets there are, the versioned one apart", func(ctx SpecContext) {
		for _, name := range []string{"bench-list", "bench-ver", "bench-small", "other"} {
			store.AddBucket(name, meta.Owner{User: &owner}, nil)
		}
		plain, versioned, err := st.PresentBuckets(ctx)
		Expect(err).NotTo(HaveOccurred())
		Expect(plain).To(ConsistOf("bench-small", "bench-list"))
		Expect(versioned).To(BeTrue())
	})

	It("removes the versioned bucket with every version in it", func(ctx SpecContext) {
		rec := store.AddBucket("bench-ver", meta.Owner{User: &owner}, func(rec *op.BucketRecord) { rec.Info.Flags |= meta.BucketVersioned })
		for i := range 3 {
			store.AddObject(rec, meta.ObjKey{Name: "key", Instance: fmt.Sprintf("version%d", i)}, "data", op.PutParams{})
		}
		Expect(r.PurgeBucket(ctx, st, "bench-ver")).To(Succeed())
		Expect(st.BucketExists(ctx, "bench-ver")).To(BeFalse())
	})

	It("names the versioned bucket and the time its removal had when that fails", func(ctx SpecContext) {
		_, lost := clusterRun(gateway.Settings{}, append(store.Args(), "--rgw-go-no-such-option")...)
		Expect(r.PurgeBucket(ctx, lost, "bench-ver")).To(MatchError(MatchRegexp(`^removing bench-ver with its versions failed after \d+ s of the 120 s allowed: `)))
	})

	It("empties the garbage collection queue, expired or not", func(ctx SpecContext) {
		rec := store.AddBucket("bench-large", meta.Owner{User: &owner}, nil)
		for range 2 {
			store.AddObject(rec, meta.ObjKey{Name: "key"}, strings.Repeat("x", 9<<20), op.PutParams{})
		}
		queued := func() (entries []json.RawMessage) {
			GinkgoHelper()
			Expect(json.Unmarshal(admin(ctx, "gc", "list", "--include-all"), &entries)).To(Succeed())
			return entries
		}
		Expect(queued()).NotTo(BeEmpty(), "the second write leaves the first one's tail")
		Expect(r.DrainGC(ctx, st)).To(Succeed())
		Expect(queued()).To(BeEmpty())
	})
})

var _ = Describe("the CPU profile's fetch from a real rgw-go", cephtest.CheckCluster, func() {
	var (
		st   gateway.State
		addr string
	)

	BeforeEach(func(ctx SpecContext) {
		_, st = clusterRun(gateway.Settings{Seconds: "1"})
		addr = harnesstest.StartRgwGo(ctx, cephsite.New(ctx, cephsite.Config{})).Metrics
	})

	It("writes the profile over BENCH_SECONDS", func(ctx SpecContext) {
		start := time.Now()
		Expect(st.FetchProfile(ctx, addr, "list")).To(Succeed())
		Expect(time.Since(start)).To(BeNumerically(">=", time.Second))
		f, err := os.Open(filepath.Join(st.Dir(), "cpu-list.pprof"))
		Expect(err).NotTo(HaveOccurred())
		DeferCleanup(f.Close)
		_, err = gzip.NewReader(f)
		Expect(err).NotTo(HaveOccurred(), "a pprof profile is gzipped")
	})

	It("fails for an answer that is no profile", func(ctx SpecContext) {
		Expect(st.FetchProfile(ctx, addr+"/elsewhere", "list")).To(MatchError(ContainSubstring("404 Not Found")))
	})
})
