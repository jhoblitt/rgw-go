package specreport

import (
	"context"
	"errors"
	"fmt"
	"go/ast"
	"go/build/constraint"
	"go/parser"
	"go/token"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"slices"
	"strings"

	"github.com/onsi/ginkgo/v2/types"

	"github.com/jhoblitt/rgw-go/hack/internal/specrun"
	"github.com/jhoblitt/rgw-go/internal/testutil/checkrun"
)

// clusterTag is the build tag of the files whose specs need a cluster, and
// integrationLabel labels those that make integration runs.
const clusterTag, integrationLabel = "integration", "integration"

// measureLabel labels a measurement, which is run by hand alone, as it takes
// minutes and proves nothing. Its file's name ends in measureFile, so that the
// label alone hides no other spec.
const measureLabel, measureFile = "measure", "_measure_test.go"

// taggedFiles returns the test files under root, from it, that build only
// with clusterTag, sorted.
func taggedFiles(root string) ([]string, error) {
	var files []string
	err := filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			if n := d.Name(); p != root && (n == "testdata" || n == "out" || n[0] == '.' || n[0] == '_') {
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(p, "_test.go") {
			return nil
		}
		b, err := os.ReadFile(p) //nolint:gosec // the checkout's own file
		if err != nil {
			return err
		}
		if !tagged(string(b)) {
			return nil
		}
		rel, err := filepath.Rel(root, p)
		files = append(files, filepath.ToSlash(rel))
		return err
	})
	if err != nil {
		return nil, fmt.Errorf("finding the specs that need a cluster: %w", err)
	}
	slices.Sort(files)
	return files, nil
}

// tagged reports whether a Go file's build constraint needs clusterTag.
func tagged(src string) bool {
	for line := range strings.Lines(src) {
		line = strings.TrimSpace(line)
		if strings.HasPrefix(line, "package ") {
			return false
		}
		if !constraint.IsGoBuild(line) {
			continue
		}
		expr, err := constraint.Parse(line)
		return err == nil && expr.Eval(func(string) bool { return true }) && !expr.Eval(func(t string) bool { return t != clusterTag })
	}
	return false
}

// dirsOf returns the files' directories.
func dirsOf(files []string) []string {
	var dirs []string
	for _, f := range files {
		dirs = append(dirs, path.Dir(f))
	}
	slices.Sort(dirs)
	return slices.Compact(dirs)
}

// dryRun builds the packages' suites and has Ginkgo list their specs, running
// none.
func dryRun(ctx context.Context, root, tags string, pkgs []string, stderr io.Writer) (suites []specrun.Suite, err error) {
	dir, err := os.MkdirTemp("", "specreport")
	if err != nil {
		return nil, fmt.Errorf("listing the specs: %w", err)
	}
	defer func() { err = errors.Join(err, os.RemoveAll(dir)) }()
	args := []string{
		"run", "github.com/onsi/ginkgo/v2/ginkgo", "run", "--dry-run", "--race", "--vet=off", "--succinct", "--no-color",
		"--tags=" + tags, "--output-dir=" + dir, "--json-report=" + specrun.ReportFile,
	}
	for _, p := range pkgs {
		args = append(args, "./"+p)
	}
	cmd := exec.CommandContext(ctx, "go", args...) //nolint:gosec // the go command, on the checkout's own packages
	cmd.Dir = root
	out, err := cmd.CombinedOutput()
	if err != nil {
		return nil, errors.Join(fmt.Errorf("listing the specs: %w", err), write(stderr, out))
	}
	return specrun.ReadReport(filepath.Join(dir, specrun.ReportFile), root)
}

func write(w io.Writer, b []byte) error {
	_, err := w.Write(b)
	return err
}

// list returns the specs each release runs under make check-cluster, and a
// line for each spec outside test/ of the files that need a cluster that not
// exactly one of make integration and make check-cluster runs.
func list(suites []specrun.Suite, files []string) (specrun.Expected, []string, error) {
	want := specrun.Expected{}
	filters := map[string]types.LabelFilter{}
	for _, r := range checkrun.Releases {
		f, err := types.ParseLabelFilter(checkrun.Filter(r))
		if err != nil {
			return nil, nil, fmt.Errorf("%s's label filter: %w", r, err)
		}
		filters[r], want[r] = f, []specrun.Spec{}
	}
	var faults []string
	for _, s := range suites {
		for i := range s.Results {
			res := &s.Results[i]
			shared := slices.Contains(res.Labels, checkrun.Label)
			own := slices.Contains(res.Labels, integrationLabel)
			tagged := slices.IndexFunc(res.Files, func(f string) bool { return slices.Contains(files, f) })
			releases := 0
			for r, runs := range filters {
				if runs(res.Labels) {
					want[r] = append(want[r], res.Spec)
					releases++
				}
			}
			switch {
			case strings.HasPrefix(s.Package, "test/"):
			case shared && own:
				faults = append(faults, fmt.Sprintf("%s: it has the labels %s and %s: a spec runs in one place", res, checkrun.Label, integrationLabel))
			case !shared && !own && tagged >= 0 && slices.Contains(res.Labels, measureLabel) && strings.HasSuffix(res.Files[tagged], measureFile):
			case !shared && !own && tagged >= 0:
				faults = append(faults, fmt.Sprintf("%s: %s needs a cluster and the spec has neither label, %s nor %s: nothing runs it",
					res, res.Files[tagged], checkrun.Label, integrationLabel))
			case shared && tagged < 0:
				faults = append(faults, fmt.Sprintf("%s: it has the label %s, and %s builds without the tag %s: make test runs it too",
					res, checkrun.Label, res.Files[0], clusterTag))
			case shared && releases == 0:
				faults = append(faults, fmt.Sprintf("%s: it has the labels of %s: a release leaves out the others' specs, so none runs it",
					res, strings.Join(checkrun.Releases, " and ")))
			case (shared || own) && res.State.Is(types.SpecStatePending):
				faults = append(faults, res.String()+": it is pending: nothing runs it")
			}
		}
	}
	for _, specs := range want {
		slices.SortFunc(specs, specrun.Compare)
	}
	return want, faults, nil
}

// unlisted returns a line for each of the files under root that declares specs
// of which the suites hold none.
func unlisted(root string, files []string, suites []specrun.Suite) ([]string, error) {
	listed := map[string]bool{}
	for _, s := range suites {
		for i := range s.Results {
			for _, f := range s.Results[i].Files {
				listed[f] = true
			}
		}
	}
	var faults []string
	for _, f := range files {
		if listed[f] {
			continue
		}
		specs, err := declaresSpecs(filepath.Join(root, f))
		if err != nil {
			return nil, err
		}
		if specs {
			faults = append(faults, fmt.Sprintf("%s: it declares specs and no suite has one of them: nothing runs them. Either the file needs "+
				"a build tag the run does not set, or its package calls no RunSpecs, or nothing calls the function they are in", f))
		}
	}
	return faults, nil
}

// specNodes are Ginkgo's functions that declare specs, each of which is there
// focused and pending too.
var specNodes = []string{"Describe", "Context", "When", "DescribeTable", "DescribeTableSubtree", "It", "Specify"}

// declaresSpecs reports whether a Go file calls one of specNodes.
func declaresSpecs(name string) (found bool, err error) {
	file, err := parser.ParseFile(token.NewFileSet(), name, nil, parser.SkipObjectResolution)
	if err != nil {
		return false, fmt.Errorf("looking for specs: %w", err)
	}
	ast.Inspect(file, func(n ast.Node) bool {
		call, ok := n.(*ast.CallExpr)
		if !ok {
			return !found
		}
		var name string
		switch f := call.Fun.(type) {
		case *ast.Ident:
			name = f.Name
		case *ast.SelectorExpr:
			if x, ok := f.X.(*ast.Ident); ok && x.Name == "ginkgo" {
				name = f.Sel.Name
			}
		}
		found = found || slices.Contains(specNodes, name) || name != "" && slices.Contains(specNodes, name[1:])
		return !found
	})
	return found, nil
}

// count is how many specs some release runs, each once.
func count(want specrun.Expected) int {
	n := 0
	seen := map[specrun.Spec]int{}
	for _, specs := range want {
		here := map[specrun.Spec]int{}
		for _, s := range specs {
			here[s]++
		}
		for s, k := range here {
			seen[s] = max(seen[s], k)
		}
	}
	for _, k := range seen {
		n += k
	}
	return n
}
