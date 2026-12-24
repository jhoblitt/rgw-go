package rgwpause

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2" //nolint:revive // Ginkgo's DSL is meant to be dot-imported
	. "github.com/onsi/gomega"    //nolint:revive // Gomega's DSL is meant to be dot-imported

	"github.com/jhoblitt/rgw-go/internal/testutil/cephtest"
)

const (
	// holdLimit is how long a request waits for its release before it goes on
	// by itself.
	holdLimit = time.Minute
	// startLimit bounds radosgw's start, and its builder's.
	startLimit = 2 * time.Minute
	// frontendThreads is how many requests the gateway works on at once, one
	// held request a thread. radosgw's default is 512, and the gateways of a
	// run's processes share the 2,048 threads podman lets a builder have.
	frontendThreads = 32
)

// Site is where a radosgw finds its zone: the options that name it, as a
// command line takes them. A cephsite.Store is one.
type Site interface{ Args() []string }

// Gateway is a real radosgw whose requests to RADOS a spec can hold.
type Gateway struct {
	// URL is where it answers.
	URL string

	listener *Listener
	process  *cephtest.Kept
	atEnd    func(check func() error)
	holds    []*Hold
	killed   bool
}

type options struct {
	slot    *slot
	address string
	limit   time.Duration
	// atEnd has a check made at the spec's end, the last one first.
	atEnd func(check func() error)
}

// Start starts the release's radosgw on site, as the client of the
// make check-cluster run the spec is part of, and returns once it answers. Its
// garbage collection, lifecycle, quota, sync, reshard and restore threads are
// off. The spec's end ends it, and fails the spec if it ended before that and
// not by Kill.
//
// The specs of a host have 16 radosgw at once between them, and a process of
// them two. Start waits for a radosgw to end while there are 16, as long as ctx
// allows, and fails the spec at once if the process has two.
func Start(ctx context.Context, site Site) *Gateway {
	GinkgoHelper()
	s := takeHostSlot(ctx)
	return start(ctx, site, options{
		slot: s, address: s.address(), limit: holdLimit, atEnd: func(check func() error) { DeferCleanup(check) },
	})
}

func start(ctx context.Context, site Site, opts options) *Gateway {
	GinkgoHelper()
	conf, client := cephtest.Conf(), cephtest.RunClient()
	// make check-cluster names the directory after the release.
	release := filepath.Base(filepath.Dir(conf))
	dir := GinkgoT().TempDir()
	Expect(writeSource(dir)).To(Succeed())
	locked := func(Call) bool { return false }
	if release == "squid" {
		locked = lockedOnSquid
	}
	listener, err := listen(ctx, dir, opts.limit, locked)
	Expect(err).NotTo(HaveOccurred())
	DeferCleanup(func() { Expect(listener.Close()).To(Succeed()) })

	argv := slices.Concat(
		[]string{"sh", "-c", `cd "$1" && shift && ` + strings.Join(compile, " ") + ` && exec env "$@"`, "rgwpause", dir},
		listener.Env(filepath.Join(dir, library)),
		[]string{
			"radosgw", "--foreground", "--conf=" + conf, "--name=" + client, "--rgw-frontends=beast endpoint=" + opts.address,
			"--default-log-to-stderr=true", "--default-err-to-stderr=true", "--default-log-to-file=false",
			"--run-dir=" + dir, "--rgw-data=" + dir, "--crash-dir=" + dir, "--admin-socket=" + filepath.Join(dir, "asok"),
			"--rgw-enable-gc-threads=false", "--rgw-enable-lc-threads=false", "--rgw-enable-quota-threads=false",
			"--rgw-run-sync-thread=false", "--rgw-dynamic-resharding=false",
			fmt.Sprintf("--rgw-thread-pool-size=%d", frontendThreads),
		},
		site.Args(),
	)
	if release == "tentacle" { // Squid has no such option
		argv = append(argv, "--rgw-enable-restore-threads=false")
	}
	g := &Gateway{URL: "http://" + opts.address, listener: listener, atEnd: opts.atEnd}
	g.process = opts.slot.start(ctx, inBuilder(release, dir), argv)
	Eventually(g.answers).WithArguments(ctx).WithContext(ctx).WithTimeout(startLimit).WithPolling(100 * time.Millisecond).Should(Succeed())
	g.atEnd(func() error {
		if g.killed {
			return nil
		}
		return g.running()
	})
	return g
}

// squidLocked are the steps of what a Squid radosgw sends to every shard of a
// bucket's index: to create it, remove it, list it, read its headers, check,
// rebuild or reshard it, and its log's.
var squidLocked = []string{
	"exec rgw.bucket_init_index", "remove", "exec rgw.bucket_list", "exec rgw.bucket_check_index", "exec rgw.bucket_rebuild_index",
	"exec rgw.set_bucket_resharding", "exec rgw.bucket_set_tag_timeout",
	"exec rgw.bi_log_list", "exec rgw.bi_log_trim", "exec rgw.bi_log_resync", "exec rgw.bi_log_stop",
}

// lockedOnSquid reports whether a Squid radosgw sends the request under a lock
// that all its other requests need: it sends one to each shard under the lock
// that the completion of an earlier one takes
// (https://github.com/ceph/ceph/blob/v19.2.7/src/cls/rgw/cls_rgw_client.h#L122-L155),
// and one thread runs every completion. The first shard's stops nothing, and
// is not told apart.
func lockedOnSquid(c Call) bool {
	return strings.HasPrefix(c.Form, "aio_operate ") && strings.HasPrefix(c.Object, ".dir.") && slices.ContainsFunc(squidLocked, c.Has)
}

// inBuilder is the command that runs its arguments in the release's builder,
// on the host's network and with dir, or none when this is that builder.
func inBuilder(release, dir string) []string {
	if os.Getenv("RGW_GO_TEST_CEPH_VERSION") != "" {
		return nil
	}
	return []string{cephtest.ModuleRelative("hack/image/run.sh"), "-i", "--network=host", "-v", dir + ":" + dir, "--", release}
}

// whoAnswers is the bucket answers asks for. radosgw looks it up in RADOS
// before it answers, so an answer without that request is another server's.
const whoAnswers = "rgwpause-who-answers"

func (g *Gateway) answers(ctx context.Context) error {
	if err := g.running(); err != nil {
		return StopTrying(err.Error())
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, g.URL+"/"+whoAnswers, http.NoBody)
	if err != nil {
		return err
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return err
	}
	if err := resp.Body.Close(); err != nil {
		return err
	}
	if !slices.ContainsFunc(g.Calls(), func(c Call) bool { return c.Object == whoAnswers }) {
		return StopTrying("another server answers at " + g.URL)
	}
	return nil
}

// running is nil while the gateway runs. A request it was held before tells
// of its end sooner than its exit status.
func (g *Gateway) running() error {
	if code := g.process.Session.ExitCode(); code != -1 {
		return fmt.Errorf("%w: it exited %d", ErrGone, code)
	}
	for _, h := range g.holds {
		if err := h.lost(); errors.Is(err, ErrGone) {
			return err
		}
	}
	return nil
}

// Hold holds one request, the one at names among those the gateway sends from
// now on, until its Release or the spec's end, and for a minute at the most.
// The spec fails at its end when no request matched, with those that came, and
// when the request went on or the gateway ended before the Release, unless the
// spec called Kill. A request that Squid sends under a lock, one of those to
// every shard of a bucket's index, is not held but ends the Hold with
// ErrLocked.
func (g *Gateway) Hold(at At) *Hold {
	GinkgoHelper()
	h, err := g.listener.Hold(at)
	Expect(err).NotTo(HaveOccurred())
	g.holds = append(g.holds, h)
	g.atEnd(func() error {
		if err := h.Release(); err != nil && (!g.killed || !errors.Is(err, ErrGone)) {
			return fmt.Errorf("the hold %+v: %w", at, err)
		}
		return nil
	})
	return h
}

// Calls are the requests the gateway has sent or is held before, in the order
// they came, from its start on. Not among them are the listing of a pool, a
// watch and a command to a monitor. Those of Tentacle's data log and restore
// queue are there without a pool and an object, so no At names one.
func (g *Gateway) Calls() []Call { return g.listener.Calls() }

// Kill ends the gateway as a crash does. The requests it is held before are
// never sent, and the spec fails if one that was held went on before the Kill.
// Requests sent earlier are Ceph's by then and may still land. The URL is
// nobody's from then on: the next radosgw a spec of the host starts may answer
// there, so a spec sends it nothing more.
func (g *Gateway) Kill() {
	GinkgoHelper()
	Expect(g.kill()).To(Succeed())
}

func (g *Gateway) kill() error {
	if err := g.running(); err != nil {
		return fmt.Errorf("before the Kill: %w", err)
	}
	g.killed = true
	g.process.Kill()
	var errs []error
	for _, h := range g.holds {
		if err := h.Release(); err != nil && !errors.Is(err, ErrGone) {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}
