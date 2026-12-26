//go:build integration

package cephlink_test

import (
	"context"
	"errors"
	"os"
	"os/exec"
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
	laterSpec  = "is over after it"
)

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

	It("fails, and names the first spec that was over with a client open", func(ctx SpecContext) {
		s := run(ctx, leavesSpec+"|"+laterSpec)
		Expect(s.ExitCode()).To(Equal(1))
		out := string(s.Out.Contents())
		Expect(out).To(ContainSubstring("2 Passed"))
		Expect(out).To(MatchRegexp(`(?s)a client of librados is open that no spec will close.*len:1.*\[\s+"a process that ends ` + leavesSpec + `",\s+\]`))
	}, SpecTimeout(3*time.Minute))
})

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
	It(laterSpec, func() {})
})
