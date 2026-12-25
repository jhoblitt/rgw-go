package specreport_test

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"

	. "github.com/onsi/ginkgo/v2"
	"github.com/onsi/ginkgo/v2/types"
	. "github.com/onsi/gomega"

	"github.com/jhoblitt/rgw-go/hack/internal/specrun"
	"github.com/jhoblitt/rgw-go/hack/specreport/internal/specreport"
	"github.com/jhoblitt/rgw-go/internal/testutil/checkrun"
)

const pkg = "internal/cls/gc"

func spec(text string) specrun.Spec { return specrun.Spec{Package: pkg, Text: text} }

func result(text string, state types.SpecState, labels ...string) specrun.Result {
	return specrun.Result{Spec: spec(text), State: state, Labels: labels, Files: []string{pkg + "/gc_test.go"}}
}

// files are the files behind the integration tag.
var files = []string{pkg + "/gc_test.go"}

var _ = Describe("what a dry run lists", func() {
	list := func(results ...specrun.Result) (specrun.Expected, []string) {
		GinkgoHelper()
		want, faults, err := specreport.List([]specrun.Suite{{Package: pkg, Results: results}}, files)
		Expect(err).NotTo(HaveOccurred())
		return want, faults
	}

	It("is each release's specs, sorted, a repeated text as often as it is there", func() {
		want, faults := list(
			result("b", types.SpecStatePassed, "check-cluster"),
			result("a", types.SpecStatePassed, "check-cluster"),
			result("b", types.SpecStatePassed, "check-cluster"),
			result("s", types.SpecStatePassed, "check-cluster", "squid"),
			result("i", types.SpecStatePassed, "integration"),
		)
		Expect(faults).To(BeEmpty())
		Expect(want).To(Equal(specrun.Expected{
			"squid": {spec("a"), spec("b"), spec("b"), spec("s")}, "tentacle": {spec("a"), spec("b"), spec("b")},
		}))
		Expect(specreport.Count(want)).To(Equal(4))
	})

	DescribeTable("faults a spec that does not run in one place", func(files, labels []string, state types.SpecState, want string) {
		r := result("x", state, labels...)
		r.Files = files
		_, faults := list(r)
		Expect(faults).To(ConsistOf(ContainSubstring(want)))
	},
		Entry("in two", files, []string{"check-cluster", "integration"}, types.SpecStatePassed, "a spec runs in one place"),
		Entry("in none", files, nil, types.SpecStatePassed, "nothing runs it"),
		Entry("in none, labeled as a measurement in another's file", files, []string{"measure"}, types.SpecStatePassed, "nothing runs it"),
		Entry("in none, its It in a file that needs no cluster", []string{pkg + "/gc_test.go", pkg + "/helper_test.go"}, nil,
			types.SpecStatePassed, pkg+"/gc_test.go needs a cluster"),
		Entry("in make test, without a cluster", []string{pkg + "/unit_test.go"}, []string{"check-cluster"}, types.SpecStatePassed, "make test runs it too"),
		Entry("in none, as it has every release's label", files, []string{"check-cluster", "squid", "tentacle"}, types.SpecStatePassed, "none runs it"),
		Entry("in none, as it is pending", files, []string{"check-cluster"}, types.SpecStatePending, "it is pending"),
		Entry("in none, pending in make integration", files, []string{"integration"}, types.SpecStatePending, "it is pending"),
	)

	It("lets a measurement be run by hand, on no release", func() {
		file := pkg + "/gc_measure_test.go"
		r := result("x", types.SpecStatePassed, "measure")
		r.Files = []string{file}
		want, faults, err := specreport.List([]specrun.Suite{{Package: pkg, Results: []specrun.Result{r}}}, []string{file})
		Expect(err).NotTo(HaveOccurred())
		Expect(faults).To(BeEmpty())
		Expect(specreport.Count(want)).To(BeZero())
	})

	It("lets a spec's own file be one that needs no cluster", func() {
		r := result("x", types.SpecStatePassed, "check-cluster")
		r.Files = []string{pkg + "/gc_test.go", "internal/testutil/shared.go"}
		_, faults := list(r)
		Expect(faults).To(BeEmpty())
	})

	DescribeTable("faults a file of specs that no suite has", func(src string, listed, want bool) {
		root := GinkgoT().TempDir()
		Expect(os.WriteFile(filepath.Join(root, "x_test.go"), []byte("//go:build integration\n\npackage x\n"+src), 0o600)).To(Succeed())
		var suites []specrun.Suite
		if listed {
			suites = []specrun.Suite{{Results: []specrun.Result{{Files: []string{"x_test.go", "helper_test.go"}}}}}
		}
		faults, err := specreport.Unlisted(root, []string{"x_test.go"}, suites)
		Expect(err).NotTo(HaveOccurred())
		if want {
			Expect(faults).To(ConsistOf(HavePrefix("x_test.go: it declares specs and no suite has one")))
			return
		}
		Expect(faults).To(BeEmpty())
	},
		Entry("a Describe", `var _ = Describe("a", func() {})`, false, true),
		Entry("one that is in a suite", `var _ = Describe("a", func() {})`, true, false),
		Entry("a focused table", `var _ = FDescribeTable("a", func() {})`, false, true),
		Entry("in a function nothing calls", `func specs() { It("a", func() {}) }`, false, true),
		Entry("by the package's name", `var _ = ginkgo.Describe("a", func() {})`, false, true),
		Entry("a helper without specs", `func f(cmd *C) { cmd.Context(); g() }`, false, false),
	)

	It("leaves a unit spec of the same package alone", func() {
		r := result("x", types.SpecStatePassed)
		r.Files = []string{pkg + "/unit_test.go"}
		_, faults := list(r)
		Expect(faults).To(BeEmpty())
	})
})

var _ = Describe("the files whose specs need a cluster", func() {
	DescribeTable("are told by their build constraint", func(src string, want bool) {
		Expect(specreport.Tagged(src)).To(Equal(want))
	},
		Entry("the tag", "//go:build integration\n\npackage x", true),
		Entry("the tag and another", "// a comment\n//go:build integration && linux\n\npackage x", true),
		Entry("no constraint", "package x", false),
		Entry("without the tag", "//go:build !integration\n\npackage x", false),
		Entry("with it or not", "//go:build integration || linux\n\npackage x", false),
		Entry("the text of a string", "package x\nconst s = `\n//go:build integration\n`", false),
	)

	It("are found under the root, testdata aside", func() {
		root := GinkgoT().TempDir()
		for _, name := range []string{"b/b_test.go", "a/a_test.go", "a/testdata/t_test.go", "a/lib.go"} {
			Expect(os.MkdirAll(filepath.Join(root, filepath.Dir(name)), 0o755)).To(Succeed())
			Expect(os.WriteFile(filepath.Join(root, name), []byte("//go:build integration\n\npackage x\n"), 0o600)).To(Succeed())
		}
		Expect(specreport.TaggedFiles(root)).To(Equal([]string{"a/a_test.go", "b/b_test.go"}))
	})
})

// pins are the releases' Ceph versions.
var pins = map[string]string{"squid": "19.2.7", "tentacle": "20.2.4"}

// run is a run's results on a cluster of release.
func run(release string, results ...specrun.Result) specreport.Results {
	return specreport.Results{
		Dir:    "d-" + release,
		Record: specrun.Record{Release: release, FSID: "f-" + release, CephVersion: "ceph version " + pins[release] + " (abc) (stable)", Writes: 3},
		Suites: []specrun.Suite{{Package: pkg, Results: results}},
	}
}

var (
	want     = specrun.Expected{"squid": {spec("a"), spec("b")}, "tentacle": {spec("a")}}
	a, b     = result("a", types.SpecStatePassed), result("b", types.SpecStatePassed)
	tentacle = run("tentacle", a)
)

var _ = Describe("Judge", func() {
	It("passes runs that between them passed what the dry run lists", func() {
		filtered := result("not of this release", types.SpecStateSkipped)
		Expect(specreport.Judge(want, pins, []specreport.Results{run("squid", a, filtered), run("squid", b), tentacle})).To(BeEmpty())
	})

	DescribeTable("faults", func(squid specreport.Results, faults ...string) {
		Expect(specreport.Judge(want, pins, []specreport.Results{squid, tentacle})).To(Equal(faults))
	},
		Entry("a spec that did not run", run("squid", a), "squid: did not pass: internal/cls/gc: b"),
		Entry("one that ran twice", run("squid", a, b, b), "squid: passed 1 times more than the dry run lists it: internal/cls/gc: b"),
		Entry("one the dry run does not list", run("squid", a, b, result("c", types.SpecStatePassed)),
			"squid: passed 1 times more than the dry run lists it: internal/cls/gc: c"),
		Entry("one that skipped itself", run("squid", a, func() specrun.Result {
			r := result("b", types.SpecStateSkipped)
			r.Message = "no alice"
			return r
		}()), "squid: did not pass: internal/cls/gc: b", "squid: skipped: internal/cls/gc: b: no alice"),
		Entry("one that is pending", run("squid", a, result("b", types.SpecStatePending)),
			"squid: did not pass: internal/cls/gc: b", "squid: pending: internal/cls/gc: b"),
		Entry("one that failed", run("squid", a, func() specrun.Result {
			r := result("b", types.SpecStateFailed)
			r.Message = "boom"
			return r
		}()), "squid: did not pass: internal/cls/gc: b", "squid: failed: internal/cls/gc: b: boom"),
		Entry("a run without a cluster, a version or a write", func() specreport.Results {
			r := run("squid", a, b)
			r.Record = specrun.Record{Release: "squid"}
			return r
		}(), "d-squid: Ceph counted no write to its pools", "d-squid: it does not name its cluster", `d-squid: its cluster runs "", and squid is pinned to 19.2.7`),
		Entry("a run on another release's Ceph", func() specreport.Results {
			r := run("squid", a, b)
			r.Record.CephVersion = tentacle.Record.CephVersion
			return r
		}(), `d-squid: its cluster runs "ceph version 20.2.4 (abc) (stable)", and squid is pinned to 19.2.7`),
		Entry("a suite that failed outside its specs", func() specreport.Results {
			r := run("squid", a, b)
			r.Suites[0].Faults = []string{"timed out"}
			return r
		}(), "squid: internal/cls/gc: timed out"),
	)

	Describe("of the parts of a release's specs", func() {
		part := func(p string, results ...specrun.Result) specreport.Results {
			r := run("squid", results...)
			r.Record.Part = p
			return r
		}

		It("passes them when all are there", func() {
			others := func(text string) specrun.Result { return result(text, types.SpecStateSkipped) }
			Expect(specreport.Judge(want, pins, []specreport.Results{part("2/2", others("a"), b), part("1/2", a, others("b")), tentacle})).To(BeEmpty())
		})

		DescribeTable("faults", func(squid []specreport.Results, faults ...string) {
			Expect(specreport.Judge(want, pins, append(squid, tentacle))).To(Equal(faults))
		},
			Entry("one that no run had, though no spec is missing", []specreport.Results{part("1/3", a), part("3/3", b)}, "squid: no run of part 2/3"),
			Entry("one that no run had, with its specs", []specreport.Results{part("1/2", a)},
				"squid: did not pass: internal/cls/gc: b", "squid: no run of part 2/2"),
			Entry("one of the part's own that skipped itself", []specreport.Results{part("1/2", a), part("2/2", result("b", types.SpecStateSkipped, checkrun.PartLabel))},
				"squid: did not pass: internal/cls/gc: b", "squid: skipped: internal/cls/gc: b"),
			Entry("a spec that ran in none", []specreport.Results{part("1/2", a), part("2/2")}, "squid: did not pass: internal/cls/gc: b"),
			Entry("a spec that ran in two", []specreport.Results{part("1/2", a, b), part("2/2", b)},
				"squid: passed 1 times more than the dry run lists it: internal/cls/gc: b"),
			Entry("runs that do not agree on how many there are", []specreport.Results{part("1/2", a), part("2/3", b)},
				"squid: no run of part 1/3", "squid: no run of part 2/2", "squid: no run of part 3/3"),
			Entry("a part that is none", []specreport.Results{part("1", a, b)}, `squid: the part of the specs is "1", not like 2/3, the second of three`),
		)
	})

	It("faults two releases' runs on one cluster", func() {
		one := run("squid", a, b)
		one.Record.FSID = tentacle.Record.FSID
		Expect(specreport.Judge(want, pins, []specreport.Results{one, tentacle})).To(Equal([]string{
			"d-tentacle: the runs of squid and tentacle name one cluster, f-tentacle",
		}))
	})

	It("faults a release no run is for, and a run of an unknown one", func() {
		Expect(specreport.Judge(want, pins, []specreport.Results{tentacle, run("reef")})).To(Equal([]string{
			`d-reef: its release is "reef", which has no expected specs`, "squid: no run",
		}))
	})
})

var _ = Describe("Run", func() {
	run := func(ctx context.Context, args ...string) (string, error) {
		var out bytes.Buffer
		err := specreport.Run(ctx, args, nil, &out, GinkgoWriter)
		return out.String(), err
	}
	expected := func(want specrun.Expected) string {
		GinkgoHelper()
		path := filepath.Join(GinkgoT().TempDir(), "expected.json")
		Expect(specrun.WriteJSON(path, want)).To(Succeed())
		return path
	}

	It("says how many specs did not run", func(ctx SpecContext) {
		path := expected(specrun.Expected{"squid": {spec("a"), spec("b")}, "tentacle": {spec("a"), spec("c")}})
		Expect(run(ctx, "remind", "--expected", path)).
			To(Equal("3 specs need a cluster and did not run: make check-cluster RELEASE=squid|tentacle\n"))
	})

	It("judges the results a run leaves, and refuses an empty list", func(ctx SpecContext) {
		root, dir := GinkgoT().TempDir(), GinkgoT().TempDir()
		script := filepath.Join(root, "hack", "rooket", "pins.sh")
		Expect(os.MkdirAll(filepath.Dir(script), 0o755)).To(Succeed())
		Expect(os.WriteFile(script, []byte("#!/bin/sh\n[ $1 = squid ] && echo '{\"ceph_version\":\"19.2.7\"}'\n"), 0o700)).To(Succeed()) //nolint:gosec // a script the spec runs
		GinkgoT().Chdir(root)
		Expect(specrun.WriteJSON(filepath.Join(dir, specrun.RecordFile), specrun.Record{
			Release: "squid", Root: "/src", FSID: "f", CephVersion: "ceph version 19.2.7 (abc)", Writes: 9, Part: "1/1", Seconds: map[string]float64{"to_first_spec": 12, "specs": 40},
		})).To(Succeed())
		report, err := json.Marshal([]types.Report{{SuitePath: "/src/" + pkg, SuiteSucceeded: true, SpecReports: types.SpecReports{{
			LeafNodeType: types.NodeTypeIt, LeafNodeText: "a", State: types.SpecStatePassed,
			LeafNodeLocation: types.CodeLocation{FileName: "/src/" + pkg + "/gc_test.go"},
		}}}})
		Expect(err).NotTo(HaveOccurred())
		Expect(os.WriteFile(filepath.Join(dir, specrun.ReportFile), report, 0o600)).To(Succeed())

		out, err := run(ctx, "judge", "--expected", expected(specrun.Expected{"squid": {spec("a")}}), dir)
		Expect(err).NotTo(HaveOccurred())
		Expect(out).To(Equal("squid 1/1: cluster f, ceph version 19.2.7 (abc), 9 writes, first spec after 12 s, the specs took 40 s\ninternal/cls/gc/gc_test.go: squid: 1 passed in 0s\n"))

		out, err = run(ctx, "judge", "--expected", expected(specrun.Expected{"squid": {spec("a"), spec("b")}}), dir)
		Expect(err).To(MatchError(ContainSubstring("1 faults")))
		Expect(out).To(ContainSubstring("squid: did not pass: internal/cls/gc: b"))

		Expect(run(ctx, "judge", "--expected", expected(specrun.Expected{"squid": {}}), dir)).Error().To(MatchError(ContainSubstring("lists no spec for squid")))
	})
})
