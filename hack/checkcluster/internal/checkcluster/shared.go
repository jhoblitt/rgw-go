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
	"time"
)

const (
	// sharedSuffix ends the shared cluster's name, and is RGW_GO_CLUSTER for
	// the scripts that act on it.
	sharedSuffix = "shared"
	clusterEnv   = "RGW_GO_CLUSTER"

	// attachLimit bounds the reading of a cluster's client config, which a
	// dead cluster never answers.
	attachLimit = time.Minute
	// startLimit bounds a cluster's removal and its start.
	startLimit = 40 * time.Minute
	// soundTries is how often a running cluster fails the health check,
	// soundPause apart, before it is replaced.
	soundTries = 3
	soundPause = 10 * time.Second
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
}

// share leaves the checkout with the client config of a sound shared cluster.
// It attaches to the one that runs, and starts one when there is none, when
// the one there is fails the health check, or when that one is a day old and
// idle. One caller on the host does so at a time.
func (s sharer) share(ctx context.Context) error {
	st, err := s.site(ctx)
	if err != nil {
		return err
	}
	l := locks{dir: lockDir(), name: st.Name}
	held, err := wait(ctx, l.path("start"))
	if err != nil {
		return err
	}
	defer held.Close() //nolint:errcheck // a lock file nothing was written to

	age, err := s.attach(ctx, st)
	switch {
	case s.replace && (err == nil || onlyOtherValues(err)):
		release, slotErr := l.slots(ctx, Slots, func() {
			slog.InfoContext(ctx, "waiting for the runs on the shared cluster to end", slog.String("cluster", st.Name))
		})
		if slotErr != nil {
			return slotErr
		}
		defer release()
		slog.InfoContext(ctx, "replacing the shared cluster, as asked", slog.String("cluster", st.Name))
	case err == nil && age > sharedAge:
		release, slotErr := l.idle()
		if slotErr != nil {
			return slotErr
		}
		if release == nil {
			return s.ready(st)
		}
		defer release()
		slog.InfoContext(ctx, "replacing the shared cluster, which is idle and over a day old",
			slog.String("cluster", st.Name), slog.String("age", age.Round(time.Minute).String()))
	case err == nil:
		return s.ready(st)
	case onlyOtherValues(err):
		return fmt.Errorf("the shared cluster %s is sound, but %w. If this checkout is behind main, rebase it; "+
			"if its values are the newer ones, replace the cluster for everybody with make cluster-shared RELEASE=%s REPLACE=true; "+
			"or use a cluster of your own (make cluster-up)", st.Name, err, s.release)
	default:
		slog.InfoContext(ctx, "no sound shared cluster; starting one", slog.String("cluster", st.Name), slog.Any("reason", err))
	}

	if err := s.restart(ctx); err != nil {
		return err
	}
	if _, err := s.attach(ctx, st); err != nil {
		return fmt.Errorf("the shared cluster %s started and is not sound: %w", st.Name, err)
	}
	return s.ready(st)
}

func (s sharer) ready(st site) error {
	_, err := fmt.Fprintf(s.stdout, "%s is ready: make check-cluster RELEASE=%s [PKGS=\"./internal/s3 ...\"] [FOCUS=...]\n", st.Name, s.release)
	return err
}

// attach gives the checkout the running cluster's client config, unless it
// has it already, checks the cluster's health and returns its age.
func (s sharer) attach(ctx context.Context, st site) (age time.Duration, err error) {
	if age, err = s.sound(ctx, st); err == nil || onlyOtherValues(err) {
		return age, err
	}
	attach, cancel := context.WithTimeout(ctx, attachLimit)
	defer cancel()
	cmd := s.command(attach, s.path("attach.sh"), s.release)
	cmd.Stdout = s.stdout
	err = cmd.Run()
	if err != nil {
		return 0, fmt.Errorf("attaching to it: %w", errors.Join(err, attach.Err()))
	}
	// A cluster is replaced under the runs on it, so one that is only slow for
	// a moment has to fail more than once.
	for try := 1; ; try++ {
		if age, err = s.sound(ctx, st); err == nil || onlyOtherValues(err) || try == soundTries {
			return age, err
		}
		slog.InfoContext(ctx, "the shared cluster fails its health check; trying again", slog.String("cluster", st.Name), slog.Any("reason", err))
		select {
		case <-ctx.Done():
			return 0, fmt.Errorf("checking %s: %w", st.Name, ctx.Err())
		case <-time.After(soundPause):
		}
	}
}

// sound checks the cluster the checkout's client config is for.
func (s sharer) sound(ctx context.Context, st site) (age time.Duration, err error) {
	if st, err = st.attached(); err != nil {
		return 0, err
	}
	c, err := connect(ctx, st)
	if err != nil {
		return 0, err
	}
	defer func() { err = errors.Join(err, c.Close()) }()
	err = c.check(ctx)
	if err != nil {
		return 0, err
	}
	return c.age(ctx, time.Now())
}

// restart removes what there is of the cluster and starts it anew.
func (s sharer) restart(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, startLimit)
	defer cancel()
	up := []string{s.path("up.sh"), s.release}
	if len(s.start) > 0 {
		up = append(append(append([]string{}, s.start...), s.suffix, s.release), up...)
	}
	for _, argv := range [][]string{{s.path("down.sh"), s.release}, up} {
		cmd := s.command(ctx, argv...)
		cmd.Stdout = s.stdout
		if err := cmd.Run(); err != nil {
			return fmt.Errorf("%s: %w", strings.Join(argv, " "), errors.Join(err, ctx.Err()))
		}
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
