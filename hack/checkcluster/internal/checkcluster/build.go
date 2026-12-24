package checkcluster

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/jhoblitt/rgw-go/hack/internal/specrun"
	"github.com/jhoblitt/rgw-go/internal/testutil/checkrun"
)

const (
	manifestFile  = "build.json"
	ginkgoPackage = "github.com/onsi/ginkgo/v2/ginkgo"
	// binaryAge is when a run's binary is surely no longer waiting or running.
	binaryAge = 24 * time.Hour
)

// checkout is where specs are compiled and run.
type checkout struct {
	root   string
	tags   string
	stdout io.Writer
	stderr io.Writer
}

// build is what checkcluster build compiled, for either release's runs.
type build struct {
	Sources  string   `json:"sources"` // their digest
	Tags     string   `json:"tags"`
	Packages []string `json:"packages"`
}

// buildDir holds a build: checkcluster, ginkgo, each package's test binary
// under the package's name, and the manifest.
func buildDir(root string) string { return filepath.Join(root, "hack", "checkcluster", "out", "bin") }

// sources is a digest of the Go files and the module versions a checkout
// compiles from. No spec's package embeds a file or has one in C.
func sources(root string) (string, error) {
	h := sha256.New()
	err := walk(root, func(p string) error {
		if n := filepath.Base(p); filepath.Ext(n) != ".go" && n != "go.mod" && n != "go.sum" {
			return nil
		}
		b, err := os.ReadFile(p) //nolint:gosec // the checkout's own file
		if err != nil {
			return err
		}
		_, err = fmt.Fprintf(h, "%s\x00%d\x00%s", strings.TrimPrefix(p, root), len(b), b)
		return err
	})
	if err != nil {
		return "", fmt.Errorf("reading the sources: %w", err)
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

// command is a child in a process group of its own, which ctx's end
// interrupts, so that a spec's cleanup still runs, and then kills.
func (c checkout) command(ctx context.Context, env []string, name string, args ...string) *exec.Cmd {
	cmd := exec.CommandContext(ctx, name, args...) //nolint:gosec // the go command or Ginkgo, on the checkout's own packages
	cmd.Dir, cmd.Stdout, cmd.Stderr = c.root, c.stdout, c.stderr
	cmd.Env = append(os.Environ(), env...)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error { return syscall.Kill(-cmd.Process.Pid, syscall.SIGINT) }
	cmd.WaitDelay = stopLimit
	return cmd
}

// packages are those that patterns name whose specs need a cluster.
func (c checkout) packages(ctx context.Context, patterns []string) ([]string, error) {
	all, err := clusterPackages(c.root)
	if err != nil {
		return nil, err
	}
	pkgs, none, err := pick(all, patterns)
	if err != nil {
		return nil, err
	}
	if len(none) > 0 {
		slog.InfoContext(ctx, "no spec here needs a cluster", slog.Any("packages", none))
	}
	return pkgs, removeOld(c.root, pkgs, time.Now())
}

// removeOld removes the binaries that killed runs left in the packages'
// directories over a day ago.
func removeOld(root string, pkgs []string, now time.Time) error {
	var errs []error
	for _, p := range pkgs {
		entries, err := os.ReadDir(filepath.Join(root, p))
		errs = append(errs, err)
		for _, e := range entries {
			_, started, ok := checkrun.RunOf(e.Name())
			if ok && now.Sub(started) > binaryAge {
				errs = append(errs, os.Remove(filepath.Join(root, p, e.Name())))
			}
		}
	}
	return errors.Join(errs...)
}

// compile builds the packages' test binaries into dir.
func (c checkout) compile(ctx context.Context, dir string, pkgs []string) error {
	args := []string{"test", "-c", "-race", "-vet=off", "-tags=" + c.tags, "-o", dir + string(filepath.Separator)}
	for _, p := range pkgs {
		args = append(args, "./"+p)
	}
	if err := c.command(ctx, nil, "go", args...).Run(); err != nil {
		return fmt.Errorf("compiling the specs: %w", err)
	}
	return nil
}

// build compiles what the packages' runs need, so that a run needs no
// compiler while it waits for the cluster and uses it.
func (c checkout) build(ctx context.Context, patterns []string) (err error) {
	pkgs, err := c.packages(ctx, patterns)
	if err != nil {
		return err
	}
	to := buildDir(c.root)
	err = os.MkdirAll(filepath.Dir(to), 0o755) //nolint:gosec // beside the results CI uploads
	if err != nil {
		return fmt.Errorf("making the build's directory: %w", err)
	}
	held, err := wait(ctx, to+".lock")
	if err != nil {
		return err
	}
	defer held.Close() //nolint:errcheck // a lock file nothing was written to
	// A build that fails leaves none, and not the one before it.
	dir := to + ".new"
	err = errors.Join(os.RemoveAll(to), os.RemoveAll(dir), os.Mkdir(dir, 0o700))
	if err != nil {
		return fmt.Errorf("making the build's directory: %w", err)
	}
	defer func() { err = errors.Join(err, os.RemoveAll(dir)) }()
	err = c.buildIn(ctx, dir, pkgs)
	if err != nil {
		return err
	}
	if err = os.Rename(dir, to); err != nil {
		return fmt.Errorf("keeping the build: %w", err)
	}
	return nil
}

// buildIn compiles the packages, the runner and Ginkgo into dir, and says in
// the manifest from what.
func (c checkout) buildIn(ctx context.Context, dir string, pkgs []string) error {
	before, err := sources(c.root)
	if err != nil {
		return err
	}
	err = c.compile(ctx, dir, pkgs)
	if err != nil {
		return err
	}
	for _, p := range pkgs {
		file := filepath.Join(dir, "specs", p+".test")
		err = os.MkdirAll(filepath.Dir(file), 0o700)
		if err == nil {
			err = os.Rename(filepath.Join(dir, filepath.Base(p)+".test"), file)
		}
		if err != nil {
			return fmt.Errorf("keeping the binary of %s: %w", p, err)
		}
	}
	err = c.command(ctx, nil, "go", "build", "-tags="+c.tags, "-o", dir+string(filepath.Separator), "./hack/checkcluster", ginkgoPackage).Run()
	if err != nil {
		return fmt.Errorf("compiling the runner: %w", err)
	}
	after, err := sources(c.root)
	if err != nil {
		return err
	}
	if after != before {
		return errors.New("the sources changed while they compiled: build again")
	}
	return specrun.WriteJSON(filepath.Join(dir, manifestFile), build{Sources: before, Tags: c.tags, Packages: pkgs})
}

// errNoBuild is a run that has no build of the checkout's sources to run.
var errNoBuild = errors.New("make check-cluster-build first, with the same PKGS")

// binaries are a run's own, which it removes when it ends.
type binaries struct {
	// specs are the packages', each in its package's directory, where Ginkgo
	// runs it and its specs find their testdata.
	specs []string
	// ginkgo is the command that runs them.
	ginkgo []string
	// files are the binaries that are to go.
	files []string
}

func (b *binaries) remove() error {
	var errs []error
	for _, f := range b.files {
		errs = append(errs, os.Remove(f))
	}
	return errors.Join(errs...)
}

// add gives a run of the name its binary of pkg, which put puts there.
func (b *binaries) add(root, pkg, name string, put func(to string) error) error {
	to := filepath.Join(root, pkg, name+".test")
	if err := put(to); err != nil {
		return fmt.Errorf("the binary of %s: %w", pkg, err)
	}
	b.specs, b.files = append(b.specs, to), append(b.files, to)
	return nil
}

// fresh compiles the packages' binaries for a run of the name, by way of out.
func (c checkout) fresh(ctx context.Context, out, name string, pkgs []string) (b binaries, err error) {
	b.ginkgo = []string{"go", "run", ginkgoPackage}
	dir, err := os.MkdirTemp(out, "bin")
	if err != nil {
		return b, fmt.Errorf("compiling the specs: %w", err)
	}
	defer func() { err = errors.Join(err, os.RemoveAll(dir)) }()
	if err := c.compile(ctx, dir, pkgs); err != nil {
		return b, err
	}
	for _, p := range pkgs {
		err := b.add(c.root, p, name, func(to string) error { return os.Rename(filepath.Join(dir, filepath.Base(p)+".test"), to) })
		if err != nil {
			return b, err
		}
	}
	return b, nil
}

// built gives a run of the name the packages' binaries of the checkout's
// build, and in out its ginkgo, all of which a later build leaves alone. It
// fails unless the build is of the sources as they are and has every package.
func (c checkout) built(ctx context.Context, out, name string, pkgs []string) (b binaries, err error) {
	from := buildDir(c.root)
	held, err := wait(ctx, from+".lock")
	if err != nil {
		return b, fmt.Errorf("%w: %w", errNoBuild, err)
	}
	defer held.Close()                                         //nolint:errcheck // a lock file nothing was written to
	raw, err := os.ReadFile(filepath.Join(from, manifestFile)) //nolint:gosec // the checkout's own file
	if err != nil {
		return b, fmt.Errorf("%w: %w", errNoBuild, err)
	}
	var is build
	err = json.Unmarshal(raw, &is)
	if err != nil {
		return b, fmt.Errorf("%w: %w", errNoBuild, err)
	}
	now, err := sources(c.root)
	if err != nil {
		return b, err
	}
	if is.Sources != now || is.Tags != c.tags {
		return b, fmt.Errorf("%w: the sources or the tags are not the build's", errNoBuild)
	}
	for _, p := range pkgs {
		if !slices.Contains(is.Packages, p) {
			return b, fmt.Errorf("%w: %s is not in the build", errNoBuild, p)
		}
	}
	for _, p := range pkgs {
		err := b.add(c.root, p, name, func(to string) error { return os.Link(filepath.Join(from, "specs", p+".test"), to) })
		if err != nil {
			return b, err
		}
	}
	ginkgo := filepath.Join(out, "ginkgo")
	if err := os.Link(filepath.Join(from, "ginkgo"), ginkgo); err != nil {
		return b, fmt.Errorf("the build's ginkgo: %w", err)
	}
	b.ginkgo, b.files = []string{ginkgo}, append(b.files, ginkgo)
	return b, nil
}
