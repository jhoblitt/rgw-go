// Package corereport reads the cores of crashed Ceph clients and reports what
// of them may be published.
package corereport

import (
	"bytes"
	"cmp"
	"compress/gzip"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/jhoblitt/rgw-go/hack/internal/harness"
)

const (
	usage = "usage: corereport [--self-test] squid|tentacle [DIR]"

	// coreDir is where the kernel leaves a core, in the crashing process's
	// mount namespace: integration-cluster.yml sets the pattern, to a directory
	// that exists in the Ceph image and that its toolbox's user can write.
	coreDir = "/tmp"

	callTimeout    = time.Minute
	copyTimeout    = 5 * time.Minute
	installTimeout = 10 * time.Minute
	gdbTimeout     = 5 * time.Minute

	// selfTestInstall is an install's limit in the self-test, whose three have to
	// fit its step's 15 minutes when a mirror stalls.
	selfTestInstall = 3 * time.Minute
)

// Run is the command with args, its messages going to out.
func Run(ctx context.Context, args []string, out io.Writer) error {
	selfTest := len(args) > 0 && args[0] == "--self-test"
	if selfTest {
		args = args[1:]
	}
	want := 2
	if selfTest {
		want = 1
	}
	if len(args) != want || args[0] != "squid" && args[0] != "tentacle" {
		return errors.New(usage)
	}
	if err := checkTempDir(os.Getenv("TMPDIR")); err != nil {
		return err
	}
	r := newReporter(args[0])
	if selfTest {
		return r.selfTest(ctx, out)
	}
	file := filepath.Join(args[1], "cores.txt")
	if err := os.MkdirAll(args[1], 0o750); err != nil {
		return fmt.Errorf("creating the report's directory: %w", err)
	}
	if err := os.WriteFile(file, []byte(r.report(ctx)), 0o600); err != nil {
		return fmt.Errorf("writing the report: %w", err)
	}
	fmt.Fprintln(out, "corereport: wrote", file)
	return nil
}

// checkTempDir fails unless dir, TMPDIR, names a directory to copy a core to: the
// caller's choice and never /tmp, which os.MkdirTemp falls back to and which
// outlives what the caller cleans up.
func checkTempDir(dir string) error {
	if dir = filepath.Clean(dir); !filepath.IsAbs(dir) || dir == "/tmp" || strings.HasPrefix(dir, "/tmp/") {
		return errors.New("set TMPDIR to an absolute directory outside /tmp: a core, which can hold a key, is copied to a directory of its own there while it is read")
	}
	return nil
}

// reporter reports the cores of one cluster's toolbox.
type reporter struct {
	cl harness.Cluster
	// engine runs the container a core is read in.
	engine string
	// network is the container's, the engine's default when empty.
	network string
	// installLimit bounds the install of one package.
	installLimit time.Duration
	// outDir is the cluster's client config, whose keys no report may hold.
	outDir string
}

func newReporter(release string) reporter {
	outDir := filepath.Join("hack", "rooket", "out", release)
	if os.Getenv("RGW_GO_CLUSTER") == "shared" {
		outDir = filepath.Join("hack", "rooket", "out", "shared", release)
	}
	return reporter{
		cl: harness.Cluster{
			Exec: harness.NewExecer(harness.ExecWaitDelay), Rooket: cmp.Or(os.Getenv("ROOKET"), "rooket"),
			Release: release, CallTimeout: callTimeout,
		},
		engine:       cmp.Or(os.Getenv("RGW_GO_ENGINE"), "podman"),
		installLimit: installTimeout,
		outDir:       outDir,
	}
}

// report is the report of every core in the toolbox, fit to be published.
func (r reporter) report(ctx context.Context) string {
	var b strings.Builder
	pattern, err := os.ReadFile("/proc/sys/kernel/core_pattern")
	fmt.Fprintf(&b, "== core pattern of the runner's kernel\n%s%s\n", pattern, why(err))
	cores, err := r.cores(ctx)
	switch {
	case err != nil:
		fmt.Fprintf(&b, "== cores\n%s", why(fmt.Errorf("the toolbox's cores could not be listed: %w", err)))
	case len(cores) == 0:
		b.WriteString("== cores\n(none: no Ceph client crashed, or the kernel dropped the core)\n")
	default:
		text, _ := r.read(ctx, cores) //nolint:errcheck // the text says it too
		b.WriteString(text)
	}
	return r.publishable(b.String())
}

// publishable is text without what may not be published, or why it is withheld.
func (r reporter) publishable(text string) string {
	keys, err := knownKeys(r.outDir)
	if err == nil {
		text, err = clean(text, keys)
	}
	if err != nil {
		return fmt.Sprintf("corereport: WITHHELD: %v\n\nThe cores are in %s of the toolbox until the cluster is torn down.\n", err, coreDir)
	}
	return text
}

// why is err as a line of the report, or nothing.
func why(err error) string {
	if err == nil {
		return ""
	}
	return fmt.Sprintf("(%v)\n", err)
}

// cores are the paths of the toolbox's cores.
func (r reporter) cores(ctx context.Context) ([]string, error) {
	out, err := r.cl.Toolbox(ctx, "find", coreDir, "-maxdepth", "1", "-type", "f", "-name", "core.*", "-print0")
	if err != nil {
		return nil, err
	}
	cores := strings.Split(strings.TrimSuffix(string(out), "\x00"), "\x00")
	return slices.DeleteFunc(cores, func(c string) bool { return c == "" }), nil
}

// noGDB begins what a report says where dnf could not install gdb, before dnf's
// own message.
const noGDB = "gdb could not be installed"

// read reports cores, each read in one container of the toolbox's image. What
// fails is said where its result would be, and the rest is still tried. The
// error is errUnfetched when a package that a backtrace needs could not be.
func (r reporter) read(ctx context.Context, cores []string) (string, error) {
	var b strings.Builder
	dir, err := os.MkdirTemp("", "corereport")
	if err != nil {
		return why(fmt.Errorf("no directory to copy a core to: %w", err)), nil
	}
	defer func() {
		// A core left behind holds the admin keyring.
		if rmErr := os.RemoveAll(dir); rmErr != nil {
			fmt.Fprintln(os.Stderr, "corereport: removing the copied cores:", rmErr)
		}
	}()
	image, err := r.image(ctx)
	if err != nil {
		return why(err), nil
	}
	fmt.Fprintf(&b, "== image\n%s\n", image)
	box, err := r.start(ctx, image, dir)
	if err != nil {
		b.WriteString(why(err))
		return b.String(), nil
	}
	defer box.remove(ctx)
	b.WriteString(why(box.sameLibraries(ctx, r.cl)))
	gdbErr := box.install(ctx, "gdb")
	if gdbErr != nil {
		b.WriteString(why(fmt.Errorf("%s: %w", noGDB, gdbErr)))
	}
	var unfetched error
	if errors.Is(gdbErr, errUnfetched) {
		unfetched = gdbErr
	}
	installed := map[string]bool{}
	for i, core := range cores {
		fmt.Fprintf(&b, "\n== backtrace of %s\n", path.Base(core))
		if gdbErr != nil {
			b.WriteString("(none, without gdb)\n")
			continue
		}
		name := fmt.Sprintf("core.%d", i)
		if err := r.fetch(ctx, core, filepath.Join(dir, name)); err != nil {
			b.WriteString(why(fmt.Errorf("the core could not be copied out of the toolbox: %w", err)))
			continue
		}
		text, err := box.backtrace(ctx, "/cores/"+name, installed)
		b.WriteString(text)
		unfetched = errors.Join(unfetched, err)
	}
	return b.String(), unfetched
}

// image is the image the toolbox runs.
func (r reporter) image(ctx context.Context) (string, error) {
	out, err := r.cl.Kubectl(ctx, "-n", "rook-ceph", "get", "deploy", "rook-ceph-tools",
		"-o", "jsonpath={.spec.template.spec.containers[0].image}")
	if err != nil {
		return "", fmt.Errorf("the toolbox's image could not be read: %w", err)
	}
	return strings.TrimSpace(string(out)), nil
}

// fetch copies core out of the toolbox to file.
func (r reporter) fetch(ctx context.Context, core, file string) (err error) {
	cl := r.cl
	cl.CallTimeout = copyTimeout
	// gzip's checksum tells a copy that was cut short.
	packed, err := cl.Toolbox(ctx, "gzip", "-1", "-c", core)
	if err != nil {
		return err
	}
	z, err := gzip.NewReader(bytes.NewReader(packed))
	if err != nil {
		return fmt.Errorf("unpacking it: %w", err)
	}
	f, err := os.OpenFile(file, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600) //nolint:gosec // in the command's own directory
	if err != nil {
		return fmt.Errorf("creating its copy: %w", err)
	}
	defer func() { err = errors.Join(err, f.Close()) }()
	if _, err := io.Copy(f, z); err != nil { //nolint:gosec // the core is the cluster's own, not a stranger's archive
		return fmt.Errorf("unpacking it: %w", err)
	}
	return nil
}

// container is a container of the toolbox's image, its /cores the directory
// the cores are copied to.
type container struct {
	exec         harness.Execer
	engine, name string
	// installLimit bounds the install of one package.
	installLimit time.Duration
}

func (r reporter) start(ctx context.Context, image, dir string) (container, error) {
	c := container{exec: r.cl.Exec, engine: r.engine, name: fmt.Sprintf("rgw-go-corereport-%d", os.Getpid()), installLimit: r.installLimit}
	args := []string{
		"run", "--detach", "--rm", "--name", c.name, "--user", "0", "--security-opt", "label=disable",
		"--volume", dir + ":/cores:ro", "--entrypoint", "sleep",
	}
	if r.network != "" {
		args = append(args, "--network", r.network)
	}
	args = append(args, image, "infinity")
	if _, err := harness.Output(ctx, c.exec, installTimeout, harness.Cmd{Name: c.engine, Args: args}); err != nil {
		c.remove(ctx)
		return container{}, fmt.Errorf("no container of the image to read a core in: %w", err)
	}
	return c, nil
}

// remove removes the container, and does when the command was interrupted.
func (c container) remove(ctx context.Context) {
	if _, err := harness.Output(context.WithoutCancel(ctx), c.exec, callTimeout,
		harness.Cmd{Name: c.engine, Args: []string{"rm", "--force", c.name}}); err != nil {
		fmt.Fprintln(os.Stderr, "corereport: removing the container:", err)
	}
}

// run runs args in the container. Its error says how they failed and nothing of
// what they printed, which may be a line of the core's.
func (c container) run(ctx context.Context, timeout time.Duration, args ...string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	var out bytes.Buffer
	_, err := c.exec.Output(ctx, harness.Cmd{Name: c.engine, Args: append([]string{"exec", c.name}, args...), Out: &out})
	switch {
	case errors.Is(ctx.Err(), context.DeadlineExceeded):
		return out.String(), fmt.Errorf("%s: %w: it had %s", args[0], context.DeadlineExceeded, timeout)
	case err != nil:
		return out.String(), fmt.Errorf("%s: %w", args[0], errors.Unwrap(err))
	}
	return out.String(), nil
}

// errUnfetched is dnf's failure to fetch what it was to install.
var errUnfetched = errors.New("the packages could not be fetched")

// install has dnf install args, which are options of its own and packages. dnf
// reads no core, so its error holds the errors dnf printed.
func (c container) install(ctx context.Context, args ...string) error {
	args = append([]string{"dnf", "install", "-y", "-q", "--setopt=install_weak_deps=False"}, args...)
	out, err := c.run(ctx, c.installLimit, args...)
	if err == nil {
		return nil
	}
	said := dnfErrors(out)
	if errors.Is(err, context.DeadlineExceeded) || fetchFailure.MatchString(said) {
		err = fmt.Errorf("%w: %w", errUnfetched, err)
	}
	if said == "" {
		return err
	}
	return fmt.Errorf("%w: %s", err, said)
}

// cephLibraries are the two of Ceph's libraries that every client loads.
var cephLibraries = []string{"/usr/lib64/librados.so.2", "/usr/lib64/ceph/libceph-common.so.2"}

// sameLibraries fails when the container's Ceph libraries are not the
// toolbox's, as when the image's tag has moved since the cluster pulled it.
func (c container) sameLibraries(ctx context.Context, cl harness.Cluster) error {
	sum := append([]string{"sha256sum"}, cephLibraries...)
	want, err := cl.Toolbox(ctx, sum...)
	if err != nil {
		return fmt.Errorf("the toolbox's libraries could not be read: %w", err)
	}
	have, err := c.run(ctx, callTimeout, sum...)
	if err != nil {
		return fmt.Errorf("the image's libraries could not be read: %w", err)
	}
	if have != string(want) {
		return errors.New("the image's Ceph libraries are not those the toolbox runs, so the frames below may be misnamed")
	}
	return nil
}

// backtrace is the backtrace of core, once the debuginfo of the Ceph packages
// it had loaded is installed; installed holds those that are. The error is
// errUnfetched when one of them could not be fetched.
func (c container) backtrace(ctx context.Context, core string, installed map[string]bool) (text string, unfetched error) {
	var b strings.Builder
	notes, err := c.run(ctx, callTimeout, "readelf", "--notes", "--wide", core)
	files := mappedFiles(notes)
	if len(files) == 0 {
		return why(errors.Join(errors.New("the core names no file that was mapped, so it is cut short or no core"), err)), nil
	}
	fmt.Fprintf(&b, "program: %s\n", files[0])
	// rpm fails when no package owns one of the files, and still answers for
	// the rest.
	owners, _ := c.run(ctx, callTimeout, append([]string{"rpm", "-qf", "--qf", ownerFormat}, files...)...) //nolint:errcheck // see above
	for _, p := range cephPackages(owners) {
		if installed[p.debuginfo()] {
			continue
		}
		if dnfErr := c.install(ctx, p.source()...); dnfErr != nil {
			if errors.Is(dnfErr, errUnfetched) {
				unfetched = errors.Join(unfetched, dnfErr)
			}
			b.WriteString(why(fmt.Errorf("%s could not be installed, so its frames stay as offsets: %w", p.debuginfo(), dnfErr)))
			continue
		}
		installed[p.debuginfo()] = true
	}
	out, err := c.run(ctx, gdbTimeout, gdbArgs(files[0], core)...)
	b.WriteString(frames(out))
	if err != nil {
		b.WriteString(why(fmt.Errorf("gdb failed: %w", err)))
	}
	return b.String(), unfetched
}

// crash is a process that waits in librados for a completion that nothing
// completes, until a timer of its own ends it with a core. It opens no cluster
// and reads no keyring. Its pid is what the shell prints.
const crash = `ulimit -c unlimited
python3 -I -c '
import ctypes, os, signal, threading
rados = ctypes.CDLL("librados.so.2")
c = ctypes.c_void_p()
rados.rados_aio_create_completion2(None, None, ctypes.byref(c))
threading.Timer(2, os.kill, (os.getpid(), signal.SIGSEGV)).start()
rados.rados_aio_wait_for_complete(c)
' & pid=$!
wait "$pid"
echo "$pid"`

// crashed is what the report of that process's core names: a function that is
// inlined in librados, which its debuginfo alone knows of.
const crashed = "librados::AioCompletionImpl::wait_for_complete"

// selfTest fails unless a crash in the toolbox yields a report that names
// crashed, and one that says why it does not where gdb cannot be installed. A
// package mirror that is down leaves the first unproven, which it says, and is
// no failure. It removes the core.
func (r reporter) selfTest(ctx context.Context, out io.Writer) (err error) {
	said, err := r.cl.Toolbox(ctx, "sh", "-c", crash)
	if err != nil {
		return fmt.Errorf("crashing a process in the toolbox: %w", err)
	}
	pid := strings.TrimSpace(string(said))
	cores, err := r.cores(ctx)
	if err != nil {
		return fmt.Errorf("listing the toolbox's cores: %w", err)
	}
	cores = slices.DeleteFunc(cores, func(c string) bool { return !strings.Contains(path.Base(c), "."+pid+".") })
	if len(cores) != 1 {
		return fmt.Errorf("the process %s that crashed left %d cores in %s, want 1", pid, len(cores), coreDir)
	}
	defer func() {
		_, rmErr := r.cl.Toolbox(context.WithoutCancel(ctx), "rm", cores[0])
		err = errors.Join(err, rmErr)
	}()
	r.installLimit = selfTestInstall
	offline := r
	offline.network = "none"
	text, _ := offline.read(ctx, cores) //nolint:errcheck // it is to say that nothing could be fetched
	report := offline.publishable(text)
	fmt.Fprint(out, "== without a network\n", report, "\n")
	if !strings.Contains(report, noGDB) {
		return errors.New("the report above, made without a network, does not say that gdb could not be installed")
	}
	text, unfetched := r.read(ctx, cores)
	report = r.publishable(text)
	fmt.Fprint(out, report)
	notice, err := verdict(report, errors.Is(unfetched, errUnfetched))
	fmt.Fprint(out, notice)
	return err
}

// verdict is the self-test's on the report of its crash, for which a package
// was unfetched or not: what it says of a mirror that is down, which GitHub shows
// on the run as a warning, or why the self-test fails.
func verdict(report string, unfetched bool) (notice string, err error) {
	switch {
	case strings.Contains(report, crashed):
		return "", nil
	case unfetched:
		return "\n::warning title=corereport::NOT CHECKED: gdb or the debuginfo could not be fetched, so nothing here shows that a crash yields a backtrace. " +
			"No client crashed, so the job goes on. A crash's report would be as the one above.\n", nil
	}
	return "", fmt.Errorf("the report above does not name %s", crashed)
}
