package specreport

import (
	"context"
	"encoding/json"
	"fmt"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"

	"github.com/onsi/ginkgo/v2/types"

	"github.com/jhoblitt/rgw-go/hack/internal/specrun"
	"github.com/jhoblitt/rgw-go/internal/testutil/checkrun"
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

// pinned returns the Ceph version the checkout under root pins for release.
func pinned(ctx context.Context, root, release string) (string, error) {
	cmd := exec.CommandContext(ctx, filepath.Join(root, "hack", "rooket", "pins.sh"), release) //nolint:gosec // the checkout's own script
	out, err := cmd.Output()
	if err != nil {
		return "", fmt.Errorf("reading what hack/rooket pins for %s: %w", release, err)
	}
	var pins struct {
		Version string `json:"ceph_version"`
	}
	err = json.Unmarshal(out, &pins)
	if err != nil {
		return "", fmt.Errorf("decoding what hack/rooket pins for %s: %w", release, err)
	}
	return pins.Version, nil
}

// Judge returns a line for each reason why the runs do not prove that every
// expected spec passed on a cluster of its release, and once. pins are the
// releases' Ceph versions.
func Judge(want specrun.Expected, pins map[string]string, runs []Results) []string {
	var faults []string
	fault := func(format string, a ...any) { faults = append(faults, fmt.Sprintf(format, a...)) }
	passed := map[string]map[specrun.Spec]int{}
	clusters := map[string]string{}
	parts := map[string][]string{}
	for i := range runs {
		run := &runs[i]
		rec := run.Record
		if _, ok := want[rec.Release]; !ok {
			fault("%s: its release is %q, which has no expected specs", run.Dir, rec.Release)
			continue
		}
		parts[rec.Release] = append(parts[rec.Release], rec.Part)
		if rec.FSID == "" {
			fault("%s: it does not name its cluster", run.Dir)
		} else if other, ok := clusters[rec.FSID]; ok && other != rec.Release {
			fault("%s: the runs of %s and %s name one cluster, %s", run.Dir, other, rec.Release, rec.FSID)
		}
		clusters[rec.FSID] = rec.Release
		if !strings.HasPrefix(rec.CephVersion, "ceph version "+pins[rec.Release]+" ") {
			fault("%s: its cluster runs %q, and %s is pinned to %s", run.Dir, rec.CephVersion, rec.Release, pins[rec.Release])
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
				case rec.Part != "" && !slices.Contains(res.Labels, checkrun.PartLabel), !slices.Contains(want[rec.Release], res.Spec):
					// Ginkgo reports the specs the label filter leaves out as
					// skipped too, those of the other parts among them.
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
		faults = append(faults, missing(release, parts[release])...)
		faults = append(faults, compare(release, specs, ran)...)
	}
	slices.Sort(faults)
	return faults
}

// missing returns a line for each part of a release's specs that no run had, of
// as many as the runs say there are.
func missing(release string, ran []string) []string {
	var faults []string
	for _, s := range ran {
		p, err := checkrun.ParsePart(s)
		if err != nil {
			return []string{fmt.Sprintf("%s: %s", release, err)}
		}
		for no := range p.Of {
			due := checkrun.Part{No: no + 1, Of: p.Of}.String()
			line := fmt.Sprintf("%s: no run of part %s", release, due)
			if !slices.Contains(ran, due) && !slices.Contains(faults, line) {
				faults = append(faults, line)
			}
		}
	}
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
