// Package specrun reads what the runs of the specs that need a cluster leave
// behind: Ginkgo's JSON report, and the record of the cluster it ran on.
package specrun

import (
	"cmp"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"time"

	"github.com/onsi/ginkgo/v2/types"
)

// Spec names one spec: its package, by directory from the repository's root,
// and its full text.
type Spec struct {
	Package string `json:"package"`
	Text    string `json:"text"`
}

func (s Spec) String() string { return s.Package + ": " + s.Text }

// Compare orders specs by package, then text.
func Compare(a, b Spec) int {
	return cmp.Or(cmp.Compare(a.Package, b.Package), cmp.Compare(a.Text, b.Text))
}

// Result is one spec of a Ginkgo report.
type Result struct {
	Spec
	// Labels are the spec's, its containers' and its suite's.
	Labels []string
	// Files hold the spec: its outermost container's first, and its own last,
	// by path from the repository's root.
	Files []string
	State types.SpecState
	// Message is why it failed, or what Skip said.
	Message string
	// Output is what it wrote to GinkgoWriter.
	Output string
	Start  time.Time
	Time   time.Duration
}

// Suite is one suite of a Ginkgo report.
type Suite struct {
	Package string
	// Name is what the suite calls itself, which a focus matches too.
	Name    string
	Start   time.Time
	Results []Result
	// Faults are failures outside any spec: a setup node, or the suite.
	Faults []string
}

// ReadReport reads the Ginkgo JSON report in path, of suites under root.
func ReadReport(path, root string) ([]Suite, error) {
	b, err := os.ReadFile(path) //nolint:gosec // the caller's own report
	if err != nil {
		return nil, fmt.Errorf("reading Ginkgo's report: %w", err)
	}
	var reports []types.Report
	if err := json.Unmarshal(b, &reports); err != nil {
		return nil, fmt.Errorf("decoding Ginkgo's report %s: %w", path, err)
	}
	var suites []Suite
	for i := range reports {
		r := &reports[i]
		pkg, err := filepath.Rel(root, r.SuitePath)
		if err != nil {
			return nil, fmt.Errorf("suite %s: %w", r.SuitePath, err)
		}
		s := Suite{Package: filepath.ToSlash(pkg), Name: r.SuiteDescription, Start: r.StartTime, Faults: slices.Clone(r.SpecialSuiteFailureReasons)}
		for i := range r.SpecReports {
			sr := &r.SpecReports[i]
			if sr.LeafNodeType != types.NodeTypeIt {
				if sr.State.Is(types.SpecStateFailureStates) {
					s.Faults = append(s.Faults, fmt.Sprintf("%s: %s", sr.LeafNodeType, sr.Failure.Message))
				}
				continue
			}
			var files []string
			for _, l := range append(slices.Clone(sr.ContainerHierarchyLocations), sr.LeafNodeLocation) {
				file, err := filepath.Rel(root, l.FileName)
				if err != nil {
					return nil, fmt.Errorf("spec in %s: %w", l.FileName, err)
				}
				files = append(files, filepath.ToSlash(file))
			}
			s.Results = append(s.Results, Result{
				Package: s.Package, Text: sr.FullText(), Labels: append(sr.Labels(), r.SuiteLabels...), Files: slices.Compact(files),
				State: sr.State, Message: sr.Failure.Message, Output: sr.CapturedGinkgoWriterOutput, Start: sr.StartTime, Time: sr.RunTime,
			})
		}
		failed := slices.ContainsFunc(s.Results, func(r Result) bool { return r.State.Is(types.SpecStateFailureStates) })
		if !r.SuiteSucceeded && len(s.Faults) == 0 && !failed {
			s.Faults = append(s.Faults, "the suite did not succeed, and its report does not say why")
		}
		suites = append(suites, s)
	}
	return suites, nil
}

// Expected are the specs each release runs, sorted. A text a suite gives two
// specs is there twice.
type Expected map[string][]Spec

// Record is what a run says of the cluster it ran on.
type Record struct {
	Release string `json:"release"`
	Run     string `json:"run"`
	// Part is the part of the release's specs the run had, as checkrun.Part
	// writes it, and empty when it had them all.
	Part string `json:"part,omitempty"`
	// Root is the checkout the suites' paths in the report start with.
	Root string `json:"root"`
	// FSID and CephVersion are what the cluster reports of itself.
	FSID        string `json:"fsid"`
	CephVersion string `json:"ceph_version"`
	// Writes counts the write operations the run's pools took, as Ceph
	// counts them. Ceph may not have heard of a narrowed run's yet.
	Writes int64 `json:"writes"`
	Procs  int   `json:"procs"`
	// Packages and Focus narrow the run; a full run has neither.
	Packages []string `json:"packages,omitempty"`
	Focus    string   `json:"focus,omitempty"`
	// Seconds are the run's phases, in seconds, by name.
	Seconds map[string]float64 `json:"seconds"`
}

// RecordFile and ReportFile are a run's record and Ginkgo's report, in the
// directory of its results.
const (
	RecordFile = "run.json"
	ReportFile = "ginkgo.json"
)

// WriteJSON writes v to path as indented JSON.
func WriteJSON(path string, v any) error {
	b, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return fmt.Errorf("encoding %s: %w", path, err)
	}
	if err := os.WriteFile(path, append(b, '\n'), 0o644); err != nil { //nolint:gosec // a report CI uploads
		return fmt.Errorf("writing %s: %w", path, err)
	}
	return nil
}

// ReadJSON reads path into v.
func ReadJSON(path string, v any) error {
	b, err := os.ReadFile(path) //nolint:gosec // the caller's own file
	if err != nil {
		return fmt.Errorf("reading a run's results: %w", err)
	}
	if err := json.Unmarshal(b, v); err != nil {
		return fmt.Errorf("decoding %s: %w", path, err)
	}
	return nil
}
