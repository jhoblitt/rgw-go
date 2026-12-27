//go:build integration

package rooket_test

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"os"
	"os/exec"
	"regexp"
	"strconv"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jhoblitt/rgw-go/hack/internal/harness"
	"github.com/jhoblitt/rgw-go/hack/internal/harness/harnesstest"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephtest"
)

// The specs read the run's cluster, which other runs may share, and start
// nothing in it but a shell that waits in its toolbox.

var _ = Describe("lib.sh's radosgw", cephtest.CheckCluster, func() {
	var (
		cl  harness.Cluster
		rgw harness.Radosgw
	)

	BeforeEach(func(ctx SpecContext) {
		cl = harnesstest.Cluster()
		var err error
		rgw, err = cl.OneRadosgw(ctx, harness.Poll{Now: time.Now, Sleep: harness.Sleep, Wait: time.Minute, Every: time.Second})
		Expect(err).NotTo(HaveOccurred())
	})

	It("is the one Rook runs, whatever rgw-gos the service map lists beside it", func(ctx SpecContext) {
		Expect(libLines(ctx, `use_release "$1"; rgw_daemon`, cl.Release)).To(HaveExactElements(MatchJSON(rgw.Raw)))
	})

	Context("in populate.sh's wait for its reload", func() {
		var waitReload string

		BeforeEach(func() {
			data, err := os.ReadFile("populate.sh")
			Expect(err).NotTo(HaveOccurred())
			waitReload = regexp.MustCompile(`(?ms)^wait_reload\(\) \{$.*?^\}$`).FindString(string(data))
			Expect(waitReload).To(ContainSubstring("wait_rgw "), "populate.sh's wait_reload")
		})

		// reload runs wait_reload after a use_site that read the radosgw under
		// gid. Its sleeps advance bash's clock by a minute and wait for nothing.
		reload := func(ctx context.Context, gid int64) (stderr string, err error) {
			_, stderr, err = libRun(ctx, `use_release "$1"; rgw="{\"gid\": $2}"; sleep() { SECONDS=$((SECONDS + 60)); }; eval "$3"; wait_reload`,
				cl.Release, strconv.FormatInt(gid, 10), waitReload)
			return stderr, err
		}

		It("ends once the radosgw has a new gid", func(ctx SpecContext) {
			stderr, err := reload(ctx, rgw.GID-1)
			Expect(err).NotTo(HaveOccurred(), stderr)
		})

		It("gives up on one that keeps its gid, whatever rgw-gos have new ones, and names the restart", func(ctx SpecContext) {
			stderr, err := reload(ctx, rgw.GID)
			Expect(err).To(HaveOccurred())
			Expect(stderr).To(And(
				HavePrefix("spec: the radosgw did not finish reloading the committed period in 180s (radosgw entries: ["),
				ContainSubstring("]); restart it with 'ROOKET_NAME="+cl.Name()+" "+cl.Rooket+" kubectl -n rook-ceph delete pod -l app=rook-ceph-rgw'")))
			listed := regexp.MustCompile(`(?s)entries: (\[.*\])\);`).FindStringSubmatch(stderr)
			Expect(listed).To(HaveLen(2))
			var entries []json.RawMessage
			Expect(json.Unmarshal([]byte(listed[1]), &entries)).To(Succeed())
			Expect(entries).To(HaveExactElements(MatchJSON(rgw.Raw)))
		})
	})
})

var _ = Describe("builder-rooket.sh, which stands in for rooket in a builder", cephtest.CheckCluster, func() {
	DescribeTable("runs kubectl on ROOKET_NAME's cluster, whatever KUBECONFIG says, and prints nothing of its own",
		func(ctx SpecContext, verb string) {
			cl := harnesstest.Cluster()
			stdout, stderr, err := runScript(ctx, append(os.Environ(), "ROOKET_NAME="+cl.Name(), "KUBECONFIG=/nonexistent"),
				"builder-rooket.sh", verb, "-n", "rook-ceph", "get", "configmap,deploy", "-l", "app in (rook-ceph-tools)", "-o", "name")
			Expect(err).NotTo(HaveOccurred(), stderr)
			Expect([]string{stdout, stderr}).To(Equal([]string{"deployment.apps/rook-ceph-tools\n", ""}))
		},
		Entry("as rooket kubectl does", "kubectl"), Entry("as rooket k does", "k"),
	)
})

var _ = Describe("no-lc-worker.sh", cephtest.CheckCluster, func() {
	It("names a worker left in the toolbox, and one left on the host, and passes when both are gone", func(ctx SpecContext) {
		cl := harnesstest.Cluster()
		// The name is this spec's alone, so that no other check on the cluster finds
		// its workers, nor it theirs.
		name := cl.Name() + "-" + strings.ToLower(rand.Text()[:12])
		run := func(ctx context.Context) (string, error) {
			out, err := exec.CommandContext(ctx, "./no-lc-worker.sh", cl.Release, name).CombinedOutput() //nolint:gosec // fixed names
			return string(out), err
		}
		// The shell takes a moment to be there, and to be gone.
		says := func(want string) {
			GinkgoHelper()
			Eventually(func(g Gomega, ctx context.Context) {
				out, err := run(ctx)
				g.Expect(err).To(HaveOccurred())
				g.Expect(out).To(MatchRegexp(want))
			}).WithContext(ctx).WithTimeout(time.Minute).WithPolling(time.Second).Should(Succeed())
		}

		// The shell ends with its input, which ends with this process too. The
		// commands that start it name the worker too, and so are found on the host.
		c := cl.KubectlCmd("-n", "rook-ceph", "exec", "-i", "deploy/rook-ceph-tools", "--",
			"sh", "-c", "read -r _", "--name=client.rgw.lc-worker."+name+".spec")
		inToolbox := exec.CommandContext(ctx, c.Name, c.Args...) //nolint:gosec // the run's rooket
		inToolbox.Env = append(os.Environ(), c.Env...)
		stdin, err := inToolbox.StdinPipe()
		Expect(err).NotTo(HaveOccurred())
		Expect(inToolbox.Start()).To(Succeed())
		says(`a lifecycle worker is left behind; kill it first: on the host (?s:.*), in the toolbox /proc/\d+/cmdline`)
		Expect(stdin.Close()).To(Succeed())
		_ = inToolbox.Wait() //nolint:errcheck // read exits 1 at the end of its input

		path, end := worker(ctx, name)
		says("on the host " + path + ", in the toolbox none")
		end()

		Eventually(run).WithContext(ctx).WithTimeout(time.Minute).WithPolling(time.Second).Should(BeEmpty())
	}, SpecTimeout(5*time.Minute))
})
