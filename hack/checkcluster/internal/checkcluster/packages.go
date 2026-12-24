package checkcluster

import (
	"bytes"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
)

// marker is how a spec's file names the label that puts it in a run.
var marker = []byte("cephtest.CheckCluster")

// walk visits the files under root that may be of a Go package.
func walk(root string, visit func(p string) error) error {
	return filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if !d.IsDir() {
			return visit(p)
		}
		if n := d.Name(); p != root && (n == "testdata" || n == "out" || n[0] == '.' || n[0] == '_') {
			return filepath.SkipDir
		}
		return nil
	})
}

// clusterPackages returns the directories under root, from it, whose test
// files hold a spec of make check-cluster's.
func clusterPackages(root string) ([]string, error) {
	var dirs []string
	err := walk(root, func(p string) error {
		dir := filepath.ToSlash(filepath.Dir(p))
		if !strings.HasSuffix(p, "_test.go") || (len(dirs) > 0 && dirs[len(dirs)-1] == dir) {
			return nil
		}
		b, err := os.ReadFile(p) //nolint:gosec // the checkout's own file
		if err == nil && bytes.Contains(b, marker) {
			dirs = append(dirs, dir)
		}
		return err
	})
	if err != nil {
		return nil, fmt.Errorf("finding the specs: %w", err)
	}
	for i, d := range dirs {
		if dirs[i], err = filepath.Rel(root, d); err != nil {
			return nil, fmt.Errorf("finding the specs: %w", err)
		}
	}
	slices.Sort(dirs)
	return slices.Compact(dirs), nil
}

// errNoSpecs is a run that would hold no spec.
var errNoSpecs = errors.New("no spec to run")

// pick returns those of all that patterns name, as go names packages:
// ./internal/s3 or internal/s3, and ./internal/... for what is under it. No
// pattern is all of them. A pattern without a cluster spec, as a package a
// change touches may be, is returned in none; a run of nothing is an error.
func pick(all, patterns []string) (picked, none []string, err error) {
	if len(patterns) == 0 {
		picked = all
	}
	for _, pattern := range patterns {
		dir, deep := strings.CutSuffix(pattern, "...")
		dir = path.Clean(dir)
		n := len(picked)
		for _, p := range all {
			if p == dir || deep && (dir == "." || strings.HasPrefix(p, dir+"/")) {
				picked = append(picked, p)
			}
		}
		if len(picked) == n {
			none = append(none, pattern)
		}
	}
	slices.Sort(picked)
	picked = slices.Compact(picked)
	if len(picked) == 0 {
		return nil, none, fmt.Errorf("%w: no package of %s holds a spec labeled %s", errNoSpecs, strings.Join(patterns, " "), marker)
	}
	return picked, none, nil
}
