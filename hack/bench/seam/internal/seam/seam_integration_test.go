//go:build integration

package seam_test

import (
	"context"
	"io"
	"log/slog"
	"strconv"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jhoblitt/rgw-go/hack/bench/seam/internal/seam"
	"github.com/jhoblitt/rgw-go/hack/internal/harness/harnesstest"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephtest"
)

// The specs hold the run's conversation with its pool: a whole sweep takes the
// host and the cluster for hours.
var _ = Describe("the benchmark's pool", cephtest.CheckCluster, func() {
	var (
		pool seam.Pool
		log  *slog.Logger
	)

	BeforeEach(func() {
		pool = seam.NewPool(harnesstest.Cluster(), cephtest.RunPool())
		log = slog.New(slog.NewJSONHandler(GinkgoWriter, nil))
	})

	// write has rados bench leave count objects of 4 KiB in ns, as a floor run
	// that is stopped does, and the spec's end removes them. It writes one
	// object for each write it has in flight, whatever --max-objects says.
	write := func(ctx context.Context, ns string, count int) {
		GinkgoHelper()
		DeferCleanup(func(ctx SpecContext) { Expect(pool.Purge(ctx, log, ns)).To(Succeed()) })
		_, err := pool.Toolbox(ctx, "rados", "-p", cephtest.RunPool(), "-N", ns, "bench", "60", "write", "-t", strconv.Itoa(min(count, 16)), "-b", "4096",
			"--max-objects", strconv.Itoa(count), "--no-cleanup", "--no-hints")
		Expect(err).NotTo(HaveOccurred())
		Expect(pool.Objects(ctx, ns)).To(HaveLen(count+1), "rados bench's objects and its metadata")
	}

	It("lists a namespace's objects, none in one that has none, and every namespace's", func(ctx SpecContext) {
		ns := cephtest.Namespace()
		Expect(pool.Objects(ctx, ns)).To(BeEmpty())
		write(ctx, ns, 3)
		Expect(pool.Objects(ctx, "")).To(ContainElement(HavePrefix(ns + "\t")))
	})

	It("is purged of what a benchmark process left in its namespace, in more batches than one rados rm takes", func(ctx SpecContext) {
		ns, other := cephtest.Namespace(), cephtest.Namespace()
		write(ctx, ns, 2100)
		write(ctx, other, 2)
		Expect(pool.Purge(ctx, log, ns)).To(Succeed())
		Expect(pool.Objects(ctx, ns)).To(BeEmpty())
		Expect(pool.Objects(ctx, other)).To(HaveLen(3), "another namespace keeps its objects")
	})

	It("is purged of what a failed run left, the floor's and the process's, whose failure stands", func(ctx SpecContext) {
		// A floor namespace is one by its prefix.
		bench, floor := cephtest.Namespace(), "bench-floor-"+cephtest.Namespace()
		write(ctx, bench, 2)
		write(ctx, floor, 5)
		r := seam.NewRunner(io.Discard, io.Discard, nil)
		interrupted, cancel := context.WithCancel(ctx)
		cancel()
		Expect(r.CleanUp(interrupted, pool, log, seam.ErrProcess, bench, floor)).To(BeIdenticalTo(seam.ErrProcess), "a run's interrupt does not stop its removal")
		Expect(pool.Objects(ctx, bench)).To(BeEmpty())
		Expect(pool.Objects(ctx, floor)).To(BeEmpty())
	})

	It("reports a removal that failed beside the run's failure", func(ctx SpecContext) {
		r := seam.NewRunner(io.Discard, io.Discard, nil)
		err := r.CleanUp(ctx, seam.NewPool(harnesstest.Cluster(), "rgw-go-check-no-pool"), log, seam.ErrProcess, "bench-1")
		Expect(err).To(MatchError(seam.ErrProcess))
		Expect(err).To(MatchError(And(ContainSubstring("listing the objects in bench-1 of rgw-go-check-no-pool: "),
			ContainSubstring("error opening pool rgw-go-check-no-pool"))))
	})

	It("ends a removal at the purge's wait", func(ctx SpecContext) {
		r := seam.NewRunner(io.Discard, io.Discard, nil)
		r.PurgeWait = time.Millisecond
		start := time.Now()
		Expect(r.CleanUp(ctx, pool, log, seam.ErrProcess, cephtest.Namespace())).To(MatchError(ContainSubstring("listing the objects in ")))
		Expect(time.Since(start)).To(BeNumerically("<", 30*time.Second))
	})

	It("is waited for until it has the space, and names what lacked it", func(ctx SpecContext) {
		r := seam.NewRunner(io.Discard, io.Discard, nil)
		r.AvailWait = 0
		Expect(r.WaitAvail(ctx, seam.Config{}, pool, log, "a cell")).To(Succeed())
		Expect(r.WaitAvail(ctx, seam.Config{MinAvailGiB: 1 << 32}, pool, log, "the write4m floor at 16")).To(MatchError(MatchRegexp(
			`^not enough space for the write4m floor at 16: the pool has \d+ bytes available, under 4294967296 GiB$`)))
		none := seam.NewPool(harnesstest.Cluster(), "rgw-go-check-no-pool")
		Expect(r.WaitAvail(ctx, seam.Config{}, none, log, "a cell")).To(MatchError(
			"not enough space for a cell: ceph df lists no pool rgw-go-check-no-pool"))
	})

	It("has the client's objecter options, or unknown", func(ctx SpecContext) {
		Expect(pool.Objecter(ctx, "objecter_inflight_ops")).To(MatchRegexp(`^\d+$`))
		Expect(pool.Objecter(ctx, "objecter_inflight_op_bytes")).To(MatchRegexp(`^\d+$`))
		Expect(pool.Objecter(ctx, "rgw_go_no_such_option")).To(Equal("unknown"))
	})
})
