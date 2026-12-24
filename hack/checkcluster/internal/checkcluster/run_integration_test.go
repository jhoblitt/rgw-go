//go:build integration

package checkcluster_test

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	"github.com/onsi/ginkgo/v2/types"
	. "github.com/onsi/gomega"

	"github.com/jhoblitt/rgw-go/hack/checkcluster/internal/checkcluster"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephtest"
	"github.com/jhoblitt/rgw-go/internal/testutil/checkrun"
)

// fakeGinkgo stands for Ginkgo: it names its run in the file ran, waits for
// the file seen, and reports a spec that passed.
const fakeGinkgo = `#!/bin/bash
echo "$` + checkrun.RunEnv + `" >run
mv run ran
until [ -e seen ]; do sleep 0.1; done
for a; do
	case "$a" in --output-dir=*) cp report.json "${a#*=}/ginkgo.json" ;; esac
done
`

var _ = Describe("a run", Label("integration"), func() {
	var (
		c    checkcluster.Admin
		root string
	)

	write := func(name, content string) {
		GinkgoHelper()
		p := filepath.Join(root, name)
		Expect(os.MkdirAll(filepath.Dir(p), 0o755)).To(Succeed())
		Expect(os.WriteFile(p, []byte(content), 0o700)).To(Succeed()) //nolint:gosec // some are scripts the spec runs
	}

	BeforeEach(func(ctx SpecContext) {
		var err error
		c, err = checkcluster.Connect(ctx, cephtest.Conf())
		Expect(err).NotTo(HaveOccurred())
		DeferCleanup(c.Close)
		root = GinkgoT().TempDir()
		write("go.mod", "module m\n")
		write("internal/a/a_test.go", "package a // "+checkcluster.Marker+"\n")
		write("bin/go", fakeGo)
		GinkgoT().Setenv("PATH", filepath.Join(root, "bin")+":"+os.Getenv("PATH"))
		Expect(checkcluster.Build(ctx, root, "t")).To(Succeed())
		Expect(os.Remove(filepath.Join(root, "hack/checkcluster/out/bin/ginkgo"))).To(Succeed())
		write("hack/checkcluster/out/bin/ginkgo", fakeGinkgo)
		b, err := json.Marshal([]types.Report{{SuitePath: filepath.Join(root, "internal/a"), SuiteSucceeded: true, SpecReports: types.SpecReports{passed}}})
		Expect(err).NotTo(HaveOccurred())
		write("report.json", string(b))
	})

	It("has pools and a client of its own while its specs run, and removes them", func(ctx SpecContext) {
		fsid, err := c.FSID()
		Expect(err).NotTo(HaveOccurred())
		done := make(chan error)
		go func() { done <- c.Run(ctx, root, fsid) }()
		var b []byte
		Eventually(ctx, func() (err error) {
			select {
			case err = <-done:
				return StopTrying("the run ended without its specs").Wrap(err)
			default:
				b, err = os.ReadFile(filepath.Join(root, "ran"))
				return err
			}
		}).Should(Succeed())
		run := strings.TrimSpace(string(b))
		Expect(c.Names(ctx)).To(ContainElements(checkrun.MetaPool(run), checkrun.DataPool(run), checkrun.Client(run)))
		write("seen", "")
		Eventually(ctx, done).Should(Receive(BeNil()))
		Expect(c.Names(ctx)).NotTo(ContainElement(ContainSubstring(run)))
	}, SpecTimeout(5*time.Minute))

	It("runs no spec on another cluster than its client config was written for", func(ctx SpecContext) {
		write("seen", "")
		Expect(c.Run(ctx, root, "11111111-2222-3333-4444-555555555555")).To(MatchError(And(
			ContainSubstring("no spec ran"), ContainSubstring("it was replaced"))))
		Expect(filepath.Join(root, "ran")).NotTo(BeAnExistingFile())
	}, SpecTimeout(5*time.Minute))
})
