package checkcluster_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"

	. "github.com/onsi/ginkgo/v2"
	"github.com/onsi/ginkgo/v2/types"
	. "github.com/onsi/gomega"

	"github.com/jhoblitt/rgw-go/hack/checkcluster/internal/checkcluster"
	"github.com/jhoblitt/rgw-go/hack/internal/specrun"
	"github.com/jhoblitt/rgw-go/internal/testutil/checkrun"
)

var errExit = errors.New("exit status 1")

func spec(text string, state types.SpecState, message string, labels ...string) types.SpecReport {
	return types.SpecReport{
		LeafNodeType: types.NodeTypeIt, LeafNodeText: text, LeafNodeLabels: append(labels, checkrun.Label), State: state,
		LeafNodeLocation: types.CodeLocation{FileName: "/src/internal/a/a_test.go"}, Failure: types.Failure{Message: message},
	}
}

var passed = spec("a", types.SpecStatePassed, "")

var _ = Describe("the verdict on a run", func() {
	// verdict is that on suite a with the specs given and, beside it, on a
	// suite b that passed.
	verdict := func(ctx context.Context, focus string, check, specs error, reports ...types.SpecReport) (string, error) {
		GinkgoHelper()
		out := GinkgoT().TempDir()
		b, err := json.Marshal([]types.Report{
			{SuitePath: "/src/internal/a", SuiteDescription: "the as", SuiteSucceeded: true, SpecReports: reports},
			{SuitePath: "/src/internal/b", SuiteSucceeded: true, SpecReports: types.SpecReports{passed}},
		})
		Expect(err).NotTo(HaveOccurred())
		Expect(os.WriteFile(filepath.Join(out, specrun.ReportFile), b, 0o600)).To(Succeed())
		return checkcluster.Verdict(ctx, "/src", out, focus, func(context.Context) error { return check }, []string{"internal/a", "internal/b"}, specs)
	}

	It("passes one whose specs passed, whatever the filter and the focus left out", func(ctx SpecContext) {
		said, err := verdict(ctx, "^the as a", nil, nil, passed, spec("x", types.SpecStateSkipped, ""),
			spec("a, on the other release", types.SpecStatePending, "", "tentacle"), spec("x", types.SpecStatePending, ""),
			spec("a, on the other release", types.SpecStateSkipped, "", "tentacle"))
		Expect(err).NotTo(HaveOccurred())
		Expect(said).To(Equal("check-cluster: 2 specs passed on c, Ceph 19.2.7\n"))
	})

	DescribeTable("fails one, though Ginkgo exits 0, with", func(ctx SpecContext, report types.SpecReport, want string) {
		said, err := verdict(ctx, "^the as", nil, nil, passed, report)
		Expect(err).To(MatchError("not every spec passed: 1 failures, and the cluster c is sound"))
		Expect(said).To(Equal(want + "\n"))
	},
		Entry("a spec that skipped itself", spec("s", types.SpecStateSkipped, "no alice"), "skipped: internal/a: s: no alice"),
		Entry("a spec that skipped itself and gives no reason", spec("s", types.SpecStateSkipped, ""), "skipped: internal/a: s: it gives no reason"),
		Entry("a pending spec", spec("p", types.SpecStatePending, ""), "pending: internal/a: p"),
		Entry("a failed spec", spec("f", types.SpecStateFailed, "boom"), "failed: internal/a: f"),
		Entry("a failure outside the specs", types.SpecReport{
			LeafNodeType: types.NodeTypeAfterSuite, State: types.SpecStateFailed, Failure: types.Failure{Message: "boom"},
		}, "failed: internal/a: AfterSuite: boom"),
	)

	It("fails one that has no suite of a package", func(ctx SpecContext) {
		out := GinkgoT().TempDir()
		b, err := json.Marshal([]types.Report{{SuitePath: "/src/internal/b", SuiteSucceeded: true, SpecReports: types.SpecReports{passed}}})
		Expect(err).NotTo(HaveOccurred())
		Expect(os.WriteFile(filepath.Join(out, specrun.ReportFile), b, 0o600)).To(Succeed())
		said, err := checkcluster.Verdict(ctx, "/src", out, "", func(context.Context) error { return nil }, []string{"internal/a", "internal/b"}, nil)
		Expect(err).To(HaveOccurred())
		Expect(said).To(HavePrefix("no suite ran: internal/a"))
	})

	It("fails one Ginkgo fails, whatever its report says", func(ctx SpecContext) {
		Expect(verdict(ctx, "", nil, errExit, passed)).Error().To(MatchError(errExit))
	})

	It("fails one that ran no spec", func(ctx SpecContext) {
		out := GinkgoT().TempDir()
		b, err := json.Marshal([]types.Report{{SuitePath: "/src/internal/a", SuiteSucceeded: true, SpecReports: types.SpecReports{spec("x", types.SpecStateSkipped, "")}}})
		Expect(err).NotTo(HaveOccurred())
		Expect(os.WriteFile(filepath.Join(out, specrun.ReportFile), b, 0o600)).To(Succeed())
		_, err = checkcluster.Verdict(ctx, "/src", out, "y", func(context.Context) error { return nil }, []string{"internal/a"}, nil)
		Expect(err).To(MatchError(checkcluster.ErrNoSpecs))
	})

	It("blames the cluster when the watch stopped the run, whatever the report says", func(ctx SpecContext) {
		said, err := verdict(ctx, "", nil, fmt.Errorf("%w: osd.0 is gone", checkcluster.ErrStopped), spec("f", types.SpecStateFailed, "boom"))
		Expect(err).To(MatchError(And(ContainSubstring("osd.0 is gone"), ContainSubstring("says nothing of rgw-go"), ContainSubstring("RELEASE=squid"))))
		Expect(err).To(MatchError(checkcluster.ErrStopped))
		Expect(said).To(BeEmpty())
	})

	It("blames the cluster when it fails its health check now", func(ctx SpecContext) {
		_, err := verdict(ctx, "", errBroken, errExit, spec("f", types.SpecStateFailed, "boom"))
		Expect(err).To(MatchError(And(ContainSubstring("the cluster broke"), ContainSubstring(errBroken.Error()))))
	})
})
