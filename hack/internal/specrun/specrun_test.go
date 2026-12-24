package specrun_test

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	"github.com/onsi/ginkgo/v2/types"
	. "github.com/onsi/gomega"

	"github.com/jhoblitt/rgw-go/hack/internal/specrun"
)

var _ = Describe("ReadReport", func() {
	It("reads the specs by package and text, and the failures outside them", func() {
		start := time.Unix(1766500000, 0).UTC()
		b, err := json.Marshal([]types.Report{{
			SuitePath: "/src/internal/cls/gc", SuiteDescription: "gc", SuiteLabels: []string{"tentacle"}, StartTime: start, SpecialSuiteFailureReasons: []string{"timed out"},
			SpecReports: types.SpecReports{
				{LeafNodeType: types.NodeTypeBeforeSuite, State: types.SpecStateFailed, Failure: types.Failure{Message: "no pool"}},
				{LeafNodeType: types.NodeTypeAfterSuite, State: types.SpecStatePassed},
				{
					LeafNodeType: types.NodeTypeIt, ContainerHierarchyTexts: []string{"a queue"}, LeafNodeText: "lists",
					ContainerHierarchyLabels: [][]string{{"check-cluster"}}, LeafNodeLabels: []string{"squid"},
					ContainerHierarchyLocations: []types.CodeLocation{{FileName: "/src/internal/cls/gc/gc_test.go"}, {FileName: "/src/internal/cls/gc/gc_test.go"}},
					LeafNodeLocation:            types.CodeLocation{FileName: "/src/internal/testutil/shared.go"},
					State:                       types.SpecStatePassed, StartTime: start, RunTime: time.Second,
					CapturedGinkgoWriterOutput: "a line of its own",
				},
			},
		}})
		Expect(err).NotTo(HaveOccurred())
		path := filepath.Join(GinkgoT().TempDir(), specrun.ReportFile)
		Expect(os.WriteFile(path, b, 0o600)).To(Succeed())
		suites, err := specrun.ReadReport(path, "/src")
		Expect(err).NotTo(HaveOccurred())
		Expect(suites).To(Equal([]specrun.Suite{{
			Package: "internal/cls/gc", Name: "gc", Start: start, Faults: []string{"timed out", "BeforeSuite: no pool"},
			Results: []specrun.Result{{
				Package: "internal/cls/gc", Text: "a queue lists",
				Labels: []string{"check-cluster", "squid", "tentacle"}, Files: []string{"internal/cls/gc/gc_test.go", "internal/testutil/shared.go"},
				State: types.SpecStatePassed, Output: "a line of its own", Start: start, Time: time.Second,
			}},
		}}))
	})

	DescribeTable("faults a suite that did not succeed", func(succeeded bool, state types.SpecState, want string) {
		b, err := json.Marshal([]types.Report{{SuitePath: "/src/a", SuiteSucceeded: succeeded, SpecReports: types.SpecReports{{
			LeafNodeType: types.NodeTypeIt, LeafNodeLocation: types.CodeLocation{FileName: "/src/a/a_test.go"}, State: state,
		}}}})
		Expect(err).NotTo(HaveOccurred())
		path := filepath.Join(GinkgoT().TempDir(), specrun.ReportFile)
		Expect(os.WriteFile(path, b, 0o600)).To(Succeed())
		suites, err := specrun.ReadReport(path, "/src")
		Expect(err).NotTo(HaveOccurred())
		Expect(suites).To(HaveLen(1))
		Expect(strings.Join(suites[0].Faults, "\n")).To(Equal(want))
	},
		Entry("unless a spec says why", false, types.SpecStateFailed, ""),
		Entry("though its specs passed", false, types.SpecStatePassed, "the suite did not succeed, and its report does not say why"),
		Entry("and no other", true, types.SpecStatePassed, ""),
	)

	It("fails on a report that is missing or torn", func() {
		path := filepath.Join(GinkgoT().TempDir(), specrun.ReportFile)
		Expect(specrun.ReadReport(path, "/src")).Error().To(MatchError(os.ErrNotExist))
		Expect(os.WriteFile(path, []byte(`[{"SuitePath"`), 0o600)).To(Succeed())
		Expect(specrun.ReadReport(path, "/src")).Error().To(HaveOccurred())
	})
})
