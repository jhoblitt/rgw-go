package specreport

import (
	"fmt"
	"path/filepath"
	"slices"

	"github.com/onsi/ginkgo/v2/types"

	"github.com/jhoblitt/rgw-go/hack/internal/specrun"
)

// Results are one run's: its record and its suites.
type Results struct {
	Dir    string
	Record specrun.Record
	Suites []specrun.Suite
}

// read reads the results in dir.
func read(dir string) (Results, error) {
	res := Results{Dir: dir}
	if err := specrun.ReadJSON(filepath.Join(dir, specrun.RecordFile), &res.Record); err != nil {
		return res, err
	}
	var err error
	res.Suites, err = specrun.ReadReport(filepath.Join(dir, specrun.ReportFile), res.Record.Root)
	return res, err
}

// Judge returns a line for each reason why the runs do not prove that every
// expected spec passed on a cluster of its release, and once.
func Judge(want specrun.Expected, runs []Results) []string {
	var faults []string
	fault := func(format string, a ...any) { faults = append(faults, fmt.Sprintf(format, a...)) }
	passed := map[string]map[specrun.Spec]int{}
	for i := range runs {
		run := &runs[i]
		rec := run.Record
		if _, ok := want[rec.Release]; !ok {
			fault("%s: its release is %q, which has no expected specs", run.Dir, rec.Release)
			continue
		}
		if rec.FSID == "" {
			fault("%s: it does not name its cluster", run.Dir)
		}
		if rec.CephVersion == "" {
			fault("%s: it does not say which Ceph it ran on", run.Dir)
		}
		if rec.Writes <= 0 {
			fault("%s: Ceph counted no write to its pools", run.Dir)
		}
		if passed[rec.Release] == nil {
			passed[rec.Release] = map[specrun.Spec]int{}
		}
		for _, s := range run.Suites {
			for _, f := range s.Faults {
				fault("%s: %s: %s", rec.Release, s.Package, f)
			}
			for i := range s.Results {
				res := &s.Results[i]
				switch {
				case res.State.Is(types.SpecStatePassed):
					passed[rec.Release][res.Spec]++
				case res.State.Is(types.SpecStateFailureStates):
					fault("%s: failed: %s: %s", rec.Release, res, res.Message)
				case !slices.Contains(want[rec.Release], res.Spec):
					// Ginkgo reports the specs the label filter leaves out as
					// skipped too.
				case res.State.Is(types.SpecStateSkipped) && res.Message != "":
					fault("%s: skipped: %s: %s", rec.Release, res, res.Message)
				default:
					fault("%s: %s: %s", rec.Release, res.State, res)
				}
			}
		}
	}
	for release, specs := range want {
		ran, ok := passed[release]
		if !ok {
			fault("%s: no run", release)
			continue
		}
		faults = append(faults, compare(release, specs, ran)...)
	}
	slices.Sort(faults)
	return faults
}

// compare returns a line for each expected spec that did not pass, and for
// each that passed and is not expected, or passed more often than expected.
func compare(release string, specs []specrun.Spec, passed map[specrun.Spec]int) []string {
	var faults []string
	left := map[specrun.Spec]int{}
	for _, s := range specs {
		left[s]++
	}
	for s, n := range passed {
		left[s] -= n
	}
	for s, n := range left {
		switch {
		case n > 0:
			faults = append(faults, fmt.Sprintf("%s: did not pass: %s", release, s))
		case n < 0:
			faults = append(faults, fmt.Sprintf("%s: passed %d times more than the dry run lists it: %s", release, -n, s))
		}
	}
	return faults
}
