package rgwpause

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	. "github.com/onsi/ginkgo/v2" //nolint:revive // Ginkgo's DSL is meant to be dot-imported

	"github.com/jhoblitt/rgw-go/internal/testutil/cephtest"
)

// builder is where the spec process runs its gateways: the release's builder,
// or the process's own place when that is the builder. It starts with the
// process's first gateway and ends with the process, since a container and the
// library take several times as long to make as a radosgw to start.
type builder struct {
	// dir has the library, and a directory for each gateway. It is at the same
	// path on both sides, and short, as a socket's path is 107 bytes at most.
	dir string
	// via runs its arguments in the builder; none runs them here.
	via []string

	stdin    io.Closer // open while the process lives
	gateways atomic.Int64
}

// theBuilder is the process's one builder, of the run's release.
var theBuilder shared

// shared is a builder that starts when it is first asked for. The start belongs
// to nobody: whoever gives up waiting for it leaves it to the next who asks. A
// start that failed is not kept, and the next who asks has another.
type shared struct {
	mu   sync.Mutex
	last *starting
}

// starting is a builder, or the error of its start, once done is closed.
type starting struct {
	done chan struct{}
	b    *builder
	err  error
}

func (s *shared) get(ctx context.Context) (*builder, error) {
	GinkgoHelper()
	// What can fail the spec does so here: the goroutine below may outlive it.
	release, scripts := release(), cephtest.ModuleRelative("hack/image")
	s.mu.Lock()
	st := s.last
	if st == nil {
		st = &starting{done: make(chan struct{})}
		s.last = st
		go func() {
			defer close(st.done)
			st.b, st.err = startBuilder(release, scripts)
			if st.err != nil {
				s.mu.Lock()
				s.last = nil
				s.mu.Unlock()
			}
		}()
	}
	s.mu.Unlock()
	select {
	case <-st.done:
		return st.b, st.err
	case <-ctx.Done():
		return nil, fmt.Errorf("the builder is still starting, or its image is still being built, and that goes on: %w", ctx.Err())
	}
}

// builderScript runs its arguments after the first in the builder and removes
// the directory its first names once they end, which outlives the spec process
// by that much. The signals that end a run by its process group do not end it
// before that; SIGKILL does, and leaves the directory.
const builderScript = `trap : HUP INT TERM; dir=$1; shift; "$@"; rc=$?; rm -rf "$dir"; exit $rc`

// readyLine is what the builder writes once it has the library.
const readyLine = "rgwpause ready"

// startBuilder starts a builder of the release, by the scripts of hack/image,
// apart from the process unless that runs in the release's builder already, as
// on CI. It asserts nothing, since no spec need be there to fail.
//
// The first run after a bump of Ceph or Go finds no image for it. The first
// gateway of each of the run's processes then waits until one of them has
// fetched and built what is missing. No limit counts that but the run's and
// those of the specs that wait. A build that fails, or that the run's end cuts
// short, is the next gateway's to begin again.
func startBuilder(release, scripts string) (*builder, error) {
	apart := os.Getenv("RGW_GO_TEST_CEPH_VERSION") == ""
	if apart {
		err := buildImage(release, scripts)
		if err != nil {
			return nil, err
		}
	}
	dir, err := os.MkdirTemp("", "rgw")
	if err != nil {
		return nil, fmt.Errorf("making the gateways' directory: %w", err)
	}
	err = writeSource(dir)
	if err != nil {
		return nil, errors.Join(err, os.RemoveAll(dir))
	}
	b := &builder{dir: dir}
	cid := filepath.Join(dir, "cid")
	line := []string{"-c", builderScript, "rgwpause", dir}
	if apart {
		line = append(line, filepath.Join(scripts, "run.sh"), "-i", "--network=host", "--cidfile="+cid, "-v", dir+":"+dir, "--", release)
	}
	line = append(line, "sh", "-c", `cd "$1" && `+strings.Join(compile, " ")+` && echo `+readyLine+` && exec cat >/dev/null`, "rgwpause", dir)
	// Not exec.CommandContext: it outlives the spec that starts it.
	cmd := exec.Command("sh", line...) //nolint:noctx,gosec // see above
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return nil, errors.Join(err, os.RemoveAll(dir))
	}
	b.stdin = stdin
	out := &output{ready: make(chan struct{})}
	cmd.Stdout, cmd.Stderr = out, out
	if err := cmd.Start(); err != nil {
		return nil, errors.Join(fmt.Errorf("starting the builder: %w", err), os.RemoveAll(dir))
	}
	ended := make(chan error, 1)
	go func() { ended <- cmd.Wait() }()
	select {
	case <-out.ready:
	case err := <-ended:
		return nil, fmt.Errorf("the builder ended before it had the pause library (%w): %s", err, out)
	case <-time.After(startLimit):
		return nil, errors.Join(fmt.Errorf("the builder had no pause library after %s: %s", startLimit, out), stdin.Close())
	}
	if apart {
		id, err := os.ReadFile(cid) //nolint:gosec // the container's id, which run.sh's engine wrote
		if err != nil {
			return nil, errors.Join(fmt.Errorf("finding the builder: %w", err), stdin.Close())
		}
		engine, err := containerEngine()
		if err != nil {
			return nil, errors.Join(err, stdin.Close())
		}
		b.via = []string{engine, "exec", "-i", string(id)}
	}
	return b, nil
}

// buildImage has the release's image built if the engine lacks it, by one
// process of the host at a time: each that built it beside another would leave
// an image of its own behind, without a name.
func buildImage(release, scripts string) error {
	path := filepath.Join(cmp.Or(os.Getenv("XDG_RUNTIME_DIR"), os.TempDir()), "rgw-go-builder."+release)
	lock, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR|syscall.O_NOFOLLOW, 0o600) //nolint:gosec // named after the release
	if err != nil {
		return fmt.Errorf("opening the lock on the builder's image: %w", err)
	}
	defer lock.Close() //nolint:errcheck // nothing was written, and the lock goes with it
	for {
		err = syscall.Flock(int(lock.Fd()), syscall.LOCK_EX)
		if !errors.Is(err, syscall.EINTR) {
			break
		}
	}
	if err != nil {
		return fmt.Errorf("locking %s: %w", path, err)
	}
	// Not exec.CommandContext: it outlives the spec that starts it.
	out, err := exec.Command(filepath.Join(scripts, "builder.sh"), release).CombinedOutput() //nolint:noctx,gosec // see above
	if err != nil {
		return fmt.Errorf("building the builder's image: %w: %s", err, out)
	}
	return nil
}

// gatewayDir makes the directory of one more gateway.
func (b *builder) gatewayDir() (string, error) {
	dir := filepath.Join(b.dir, strconv.FormatInt(b.gateways.Add(1), 10))
	if err := os.Mkdir(dir, 0o700); err != nil {
		return "", fmt.Errorf("making a gateway's directory: %w", err)
	}
	return dir, nil
}

// containerEngine is the engine that hack/image/run.sh picks.
func containerEngine() (string, error) {
	if engine := os.Getenv("RGW_GO_ENGINE"); engine != "" {
		return engine, nil
	}
	engine, err := exec.LookPath("podman")
	if err != nil {
		engine, err = exec.LookPath("docker")
	}
	if err != nil {
		return "", fmt.Errorf("no podman or docker on PATH: %w", err)
	}
	return engine, nil
}

// release is the run's: make check-cluster names the directory of its
// ceph.conf after it.
func release() string { return filepath.Base(filepath.Dir(cephtest.Conf())) }

// output is what the builder writes. ready is closed at its readyLine.
type output struct {
	mu    sync.Mutex
	buf   bytes.Buffer
	seen  bool
	ready chan struct{}
}

func (o *output) Write(p []byte) (int, error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	n, err := o.buf.Write(p)
	if !o.seen && bytes.Contains(o.buf.Bytes(), []byte(readyLine+"\n")) {
		o.seen = true
		close(o.ready)
	}
	return n, err
}

func (o *output) String() string {
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.buf.String()
}
