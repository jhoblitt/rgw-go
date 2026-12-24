package checkcluster

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/jhoblitt/rgw-go/internal/testutil/checkrun"
)

const (
	// sharedSuffix ends the shared cluster's name, and is RGW_GO_CLUSTER for
	// the scripts that act on it.
	sharedSuffix = "shared"
	clusterEnv   = "RGW_GO_CLUSTER"

	// attachLimit bounds the reading of a cluster's client config, which a
	// dead cluster never answers.
	attachLimit = time.Minute
	// startLimit bounds a cluster's start.
	startLimit = 40 * time.Minute
	// removalLimit is how long a cluster's removal, a minute's work, is waited
	// for.
	removalLimit = 10 * time.Minute
	// soundTries is how often a running cluster fails the health check,
	// soundPause apart, before it counts as broken.
	soundTries = 3
	soundPause = 10 * time.Second
	// drainLimit is over what a run's watch takes to stop it on a cluster that
	// no longer answers, and what its specs' cleanup may take after that.
	drainLimit = 5 * time.Minute
	// sharedAge is when an idle shared cluster is replaced.
	sharedAge = 24 * time.Hour
)

// scripts runs hack/rooket's scripts for one cluster of a release.
type scripts struct {
	root, release string
	suffix        string // the cluster's RGW_GO_CLUSTER
	stdout        io.Writer
	stderr        io.Writer
}

func (s scripts) command(ctx context.Context, argv ...string) *exec.Cmd {
	cmd := exec.CommandContext(ctx, argv[0], argv[1:]...) //nolint:gosec // the checkout's own scripts, or the wrapper its caller named
	cmd.Dir, cmd.Stderr = s.root, s.stderr
	cmd.Env = append(os.Environ(), clusterEnv+"="+s.suffix)
	endWhole(cmd, syscall.SIGTERM, stopLimit)
	return cmd
}

func (s scripts) path(name string) string { return filepath.Join(s.root, "hack", "rooket", name) }

// site asks pins.sh what the checkout pins for the cluster.
func (s scripts) site(ctx context.Context) (site, error) {
	out, err := s.command(ctx, s.path("pins.sh"), s.release).Output()
	if err != nil {
		return site{}, fmt.Errorf("reading what hack/rooket pins: %w", err)
	}
	var st site
	if err := json.Unmarshal(out, &st); err != nil {
		return site{}, fmt.Errorf("decoding what hack/rooket pins: %w", err)
	}
	return st, nil
}

// sharer keeps a release's shared cluster up.
type sharer struct {
	scripts
	// replace asks for a new cluster even when the running one is sound.
	replace bool
	// start is a command that starts the cluster in its own time: it is run
	// with the cluster's suffix, the release and the start's command line.
	start []string
	// look is the health check of the cluster the checkout is attached to, and
	// that cluster's age.
	look func(ctx context.Context, st site) (health, time.Duration)
	// pause is between two tries at a cluster, drain is how long one that is
	// broken waits for the runs on it to end, and limit is how long its
	// removal is waited for.
	pause, drain, limit time.Duration
}

// found is what there is under the shared cluster's name.
type found struct {
	health
	// none is no such cluster.
	none bool
	// unread is why its client config could not be read, which leaves its
	// health unknown.
	unread error
	age    time.Duration
}

// share leaves the checkout with the client config of a sound shared cluster.
// It attaches to the one that runs, and starts one when there is none, when
// the one there is breaks, or when that one is a day old and idle. It takes
// none down before it holds every slot, so none goes from under a run. One
// caller on the host does so at a time.
func (s sharer) share(ctx context.Context) error {
	dir, err := checkrun.LockDir()
	if err != nil {
		return err
	}
	st, err := s.site(ctx)
	if err != nil {
		return err
	}
	name := slog.String("cluster", st.Name)
	l := locks{dir: dir, name: st.Name}
	held, err := l.take(ctx, "start", func() {
		slog.InfoContext(ctx, "waiting for another make cluster-shared to end", name)
	})
	if err != nil {
		return err
	}
	defer held.Close() //nolint:errcheck // a lock file nothing was written to

	f := s.find(ctx, st)
	why, err := s.why(st, f)
	if err != nil {
		return err
	}
	if why == "" {
		return s.ready(st)
	}
	slots, err := s.clear(ctx, l, f)
	if err != nil {
		return err
	}
	if slots == nil {
		return s.ready(st)
	}
	defer letGo(slots)
	// The cluster may have been busy, and not broken, and be sound now.
	if why, err = s.why(st, s.find(ctx, st)); err != nil {
		return err
	}
	if why == "" {
		return s.ready(st)
	}
	slog.InfoContext(ctx, "starting the shared cluster", name, slog.String("reason", why))
	err = s.remove(ctx, st, slots)
	if err != nil {
		return err
	}
	err = s.up(ctx)
	if err != nil {
		return err
	}
	f = s.find(ctx, st)
	err = errors.Join(f.unread, f.err())
	if f.none {
		err = errors.New("there is none")
	}
	if err != nil {
		return fmt.Errorf("the shared cluster %s started and is not sound: %w", st.Name, err)
	}
	return s.ready(st)
}

// why says why a cluster is to be started, in place of the one found if there
// is one. It is empty for one to use as it is, and an error for one to leave
// alone.
func (s sharer) why(st site, f found) (string, error) {
	switch {
	case f.none:
		return "there is none", nil
	case s.replace:
		return "a new one was asked for", nil
	case f.unread != nil:
		return "", fmt.Errorf("the client config of the shared cluster %s could not be read, which does not make it a broken one, so it "+
			"was left alone. Try again; make cluster-shared RELEASE=%s REPLACE=true replaces it for everybody, once no run is on it: %w",
			st.Name, s.release, f.unread)
	case f.broken != nil:
		return fmt.Sprintf("it is broken: %v", f.broken), nil //nolint:nilerr // the reason to replace it, and no failure to look
	case f.other != nil:
		return "", fmt.Errorf("the shared cluster %s is sound, but not the one this checkout pins, and was left alone. If this checkout is behind "+
			"main, rebase it; if its values are the newer ones, replace the cluster for everybody with make cluster-shared RELEASE=%s "+
			"REPLACE=true; or use a cluster of your own (make cluster-up): %w", st.Name, s.release, f.other)
	case f.age > sharedAge:
		return "it is " + f.age.Round(time.Minute).String() + " old", nil
	}
	return "", nil
}

// clear takes every slot of the cluster found. It returns none for a cluster that is in use and only old. For the runs on a
// broken one it waits no longer than their watch takes to stop them: a
// cluster whose runs go on is not broken for them.
func (s sharer) clear(ctx context.Context, l locks, f found) (held []*os.File, err error) {
	if !f.none && !s.replace && f.broken == nil {
		return l.idle()
	}
	if !s.replace {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, s.drain)
		defer cancel()
	}
	held, err = l.slots(ctx, Slots, func(busy []string) {
		slog.InfoContext(ctx, "waiting for the runs on the shared cluster to end", slog.String("cluster", l.name), slog.Any("held_by", busy))
	})
	if err != nil {
		return nil, fmt.Errorf("the shared cluster %s was left alone, as runs are still on it, held by %q: %w",
			l.name, l.busy(), errors.Join(err, f.broken))
	}
	return held, nil
}

func (s sharer) ready(st site) error {
	_, err := fmt.Fprintf(s.stdout, "%s is ready: make check-cluster RELEASE=%s [PKGS=\"./internal/s3 ...\"] [FOCUS=...]\n", st.Name, s.release)
	return err
}

// find looks at the cluster, for which it gives the checkout the cluster's
// client config unless it has it already. One that is only slow for a moment
// has to fail more than once.
func (s sharer) find(ctx context.Context, st site) (f found) {
	if f.health, f.age = s.look(ctx, st); f.broken == nil {
		return f
	}
	attached := false
	for try := 1; ; try++ {
		if !attached {
			f = s.attach(ctx, st)
			attached = f.unread == nil
		}
		if attached && !f.none {
			f.health, f.age = s.look(ctx, st)
		}
		if f.none || f.unread == nil && f.broken == nil || try == soundTries {
			return f
		}
		slog.InfoContext(ctx, "the shared cluster fails its health check; trying again",
			slog.String("cluster", st.Name), slog.Any("reason", errors.Join(f.unread, f.broken)))
		select {
		case <-ctx.Done():
			return found{unread: ctx.Err()}
		case <-time.After(s.pause):
		}
	}
}

// noCluster is attach.sh's exit status when no cluster has the name.
const noCluster = 3

// attach gives the checkout the running cluster's client config.
func (s sharer) attach(ctx context.Context, st site) found {
	ctx, cancel := context.WithTimeout(ctx, attachLimit)
	defer cancel()
	cmd := s.command(ctx, s.path("attach.sh"), s.release)
	cmd.Stdout = s.stdout
	err := cmd.Run()
	if exit, ok := errors.AsType[*exec.ExitError](err); ok && exit.ExitCode() == noCluster {
		return found{none: true}
	}
	if err != nil {
		return found{unread: fmt.Errorf("attaching to %s: %w", st.Name, errors.Join(err, ctx.Err()))}
	}
	return found{}
}

// look checks the cluster the checkout's client config is for.
func look(ctx context.Context, st site) (health, time.Duration) {
	st, err := st.attached()
	if err != nil {
		return health{broken: err}, 0
	}
	c, err := connect(ctx, st)
	if err != nil {
		return health{broken: err}, 0
	}
	h := c.check(ctx)
	age, err := c.age(ctx, time.Now())
	h.broken = errors.Join(h.broken, err, c.Close())
	return h, age
}

// remove removes what there is of the cluster. The removal has the cluster's
// slots too, and so holds them until it is over even if this process is
// killed. An interruption waits for it: root's podman service removes the
// nodes, and goes on when the scripts that asked it to are gone. A removal
// that outlasts s.limit is left to end by itself, with the slots.
func (s sharer) remove(ctx context.Context, st site, slots []*os.File) error {
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("the shared cluster %s was left alone: %w", st.Name, err)
	}
	cmd := s.command(context.WithoutCancel(ctx), s.path("down.sh"), s.release)
	cmd.Stdout, cmd.ExtraFiles = s.stdout, slots
	cmd.Env = append(cmd.Env, "RGW_GO_SHARED_DOWN=true")
	if err := cmd.Start(); err != nil {
		return fmt.Errorf("removing the shared cluster %s: %w", st.Name, err)
	}
	defer context.AfterFunc(ctx, func() {
		slog.InfoContext(ctx, "interrupted: waiting for the removal of the shared cluster to end", slog.String("cluster", st.Name))
	})()
	ended := make(chan error, 1)
	go func() { ended <- cmd.Wait() }()
	select {
	case err := <-ended:
		if err != nil {
			return fmt.Errorf("removing the shared cluster %s: %w. Its nodes: %s", st.Name, err, s.nodes(ctx))
		}
		return nil
	case <-time.After(s.limit):
	}
	who := fmt.Sprintf("the removal of %s, process group %d", st.Name, cmd.Process.Pid)
	return errors.Join(fmt.Errorf("%s, is not over after %s and goes on. Until it ends no run gets a slot of the cluster, and none is "+
		"started in its place. Its nodes: %s", who, s.limit, s.nodes(ctx)), handOver(slots, who))
}

// nodes says which of the cluster's nodes there are.
func (s sharer) nodes(ctx context.Context) string {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), attachLimit)
	defer cancel()
	out, err := s.command(ctx, s.path("nodes.sh"), s.release).Output()
	if err != nil {
		return fmt.Sprintf("unknown, as they could not be listed (%v)", err)
	}
	if len(out) == 0 {
		return "none"
	}
	return strings.Join(strings.Split(strings.TrimSpace(string(out)), "\n"), ", ")
}

// up starts the cluster. It has none of the slots: what it leaves running
// would never let them go.
func (s sharer) up(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, startLimit)
	defer cancel()
	up := []string{s.path("up.sh"), s.release}
	if len(s.start) > 0 {
		up = append(append(append([]string{}, s.start...), s.suffix, s.release), up...)
	}
	cmd := s.command(ctx, up...)
	cmd.Stdout = s.stdout
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("%s: %w", strings.Join(cmd.Args, " "), errors.Join(err, ctx.Err()))
	}
	return nil
}

// age is how long ago the cluster was made.
func (c *cluster) age(ctx context.Context, now time.Time) (time.Duration, error) {
	var m struct {
		Created string `json:"created"`
	}
	if err := c.mon(ctx, &m, "mon dump", nil); err != nil {
		return 0, err
	}
	made, err := time.Parse(cephTime, m.Created)
	if err != nil {
		return 0, fmt.Errorf("reading the cluster's age: %w", err)
	}
	return now.Sub(made), nil
}

// cephTime is how Ceph prints a time as JSON.
const cephTime = "2006-01-02T15:04:05.999999999Z0700"
