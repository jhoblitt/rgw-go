//go:build integration

package cephlink_test

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"runtime"
	"syscall"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/onsi/gomega/gexec"

	"github.com/jhoblitt/rgw-go/internal/radosclient"
	"github.com/jhoblitt/rgw-go/internal/radosclient/goceph"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephlink"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephtest"
)

// endingEnv, when it is set, makes this binary a spec process that a spec of
// its own has end.
const endingEnv = "CEPHLINK_TEST_ENDING"

const (
	sharesSpec = "uses the shared clients until its process is over"
	leavesSpec = "leaves a client of its own open"
	dropsSpec  = "drops a client of its own without closing it"
	laterSpec  = "is over after it"
	lingerSpec = "leaves the thread of a client that was shut down listed for a moment"
)

// collectedEarly is what a process says whose garbage collector shut the client
// of dropsSpec down before the end counted, so that none was open there.
const collectedEarly = "the dropped client was shut down before the count"

// left is the client of leavesSpec. It is reachable until the process is over,
// since go-ceph has the garbage collector shut down one that is not.
var left radosclient.Cluster

var _ = Describe("the end of a spec process", cephtest.CheckCluster, func() {
	run := func(ctx context.Context, focus string) *gexec.Session {
		GinkgoHelper()
		self, err := os.Executable()
		Expect(err).NotTo(HaveOccurred())
		cmd := exec.CommandContext(ctx, self, "-test.run=^TestCephlink$", "-ginkgo.no-color", "-ginkgo.focus="+focus) //nolint:gosec // this binary
		cmd.Env = append(os.Environ(), endingEnv+"=true")
		s, err := gexec.Start(cmd, GinkgoWriter, GinkgoWriter)
		Expect(err).NotTo(HaveOccurred())
		Eventually(s).WithContext(ctx).Should(gexec.Exit())
		return s
	}

	It("is in order with requests under way on the clients its specs share", func(ctx SpecContext) {
		s := run(ctx, sharesSpec)
		Expect(s.ExitCode()).To(BeZero())
		Expect(string(s.Out.Contents())).To(ContainSubstring("1 Passed"))
	}, SpecTimeout(3*time.Minute))

	DescribeTable("fails, and names the first spec that was over with a client open", func(ctx SpecContext, spec string) {
		var s *gexec.Session
		Eventually(func(ctx context.Context) string {
			s = run(ctx, spec+"|"+laterSpec)
			return string(s.Out.Contents())
		}).WithContext(ctx).ShouldNot(ContainSubstring(collectedEarly))
		Expect(s.ExitCode()).To(Equal(1))
		out := string(s.Out.Contents())
		Expect(out).To(ContainSubstring("2 Passed"))
		Expect(out).To(MatchRegexp(`(?s)a client of librados is open that no spec will close.*len:1.*\[\s+"a process that ends ` + spec + `",\s+\]`))
	},
		Entry("that the process still holds", SpecTimeout(3*time.Minute), leavesSpec),
		Entry("that nothing holds, which the garbage collector would shut down", SpecTimeout(3*time.Minute), dropsSpec),
	)

	It("waits for the kernel to take away the thread of a client that was shut down", func(ctx SpecContext) {
		s := run(ctx, lingerSpec)
		Expect(s.ExitCode()).To(BeZero())
		Expect(string(s.Out.Contents())).To(ContainSubstring("1 Passed"))
	}, SpecTimeout(3*time.Minute))
})

// linger lists a thread by the name of one that a client's messenger
// dispatches on, and ends it after d. listed is closed once it is listed.
func linger(d time.Duration, listed chan<- struct{}) {
	// A goroutine that ends while it is locked to its thread ends the thread,
	// but for the process's first, which another goroutine is kept off.
	runtime.LockOSThread()
	if syscall.Gettid() == os.Getpid() {
		done := make(chan struct{})
		go func() {
			defer close(done)
			linger(d, listed)
		}()
		<-done
		runtime.UnlockOSThread()
		return
	}
	defer GinkgoRecover()
	Expect(os.WriteFile(fmt.Sprintf("/proc/self/task/%d/comm", syscall.Gettid()), []byte("ms_dispatch"), 0)).To(Succeed())
	close(listed)
	time.Sleep(d)
}

var _ = Describe("a process that ends", Ordered, func() {
	if os.Getenv(endingEnv) == "" {
		return
	}
	It(sharesSpec, func(ctx SpecContext) {
		Expect(cephlink.EmptyEach(ctx, cephlink.Cluster(), cephtest.RunPool(), nil)).To(Succeed())
		p, err := cephlink.Cluster().Pool(ctx, cephtest.RunPool(), cephtest.Namespace())
		Expect(err).NotTo(HaveOccurred())
		for range 8 {
			go func() {
				for err := error(nil); !errors.Is(err, radosclient.ErrClosed); {
					r := radosclient.NewReadOp()
					r.Stat()
					_, err = p.Read(context.WithoutCancel(ctx), "o", r, radosclient.OpFlagNone)
				}
			}()
		}
	})
	It(leavesSpec, func(ctx SpecContext) {
		var err error
		left, err = goceph.Connect(ctx, cephlink.Config())
		Expect(err).NotTo(HaveOccurred())
	})
	It(dropsSpec, func(ctx SpecContext) {
		_, err := goceph.Connect(ctx, cephlink.Config())
		Expect(err).NotTo(HaveOccurred())
		// The end runs this before it counts. A collection that ended just then has
		// shut the client down well within the wait.
		cephlink.AtEnd(func() error {
			time.Sleep(200 * time.Millisecond)
			open, err := cephlink.Clients()
			if err == nil && len(open) == 0 {
				fmt.Println(collectedEarly)
			}
			return err
		})
	})
	It(laterSpec, func() {})
	It(lingerSpec, func() {
		// Nothing but the count is left once this spec is over, so the thread
		// is there when it begins.
		listed := make(chan struct{})
		go linger(2*time.Second, listed)
		Eventually(listed).Should(BeClosed())
	})
})
