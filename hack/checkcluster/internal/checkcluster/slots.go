package checkcluster

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"syscall"
	"time"
)

// Slots is how many spec processes a cluster runs at once, over every run on
// it. One OSD serves few more any faster.
const Slots = 16

// slotPoll is how often the run at the head of the queue looks for a slot.
const slotPoll = 200 * time.Millisecond

// lockDir holds the clusters' locks. It is the user's runtime directory, the
// one place every shell and checkout of the user's on the host has in common.
// Locks in any other would keep nobody off, so without it there are none.
func lockDir() (string, error) {
	return runtimeDir(os.Getenv("XDG_RUNTIME_DIR"), "/run/user", os.Getuid())
}

// runtimeDir is the directory named, or else uid's own in users, where a login
// makes it.
func runtimeDir(named, users string, uid int) (string, error) {
	if named != "" {
		return named, nil
	}
	dir := filepath.Join(users, strconv.Itoa(uid))
	info, err := os.Lstat(dir)
	if err == nil {
		if st, ok := info.Sys().(*syscall.Stat_t); info.IsDir() && ok && int(st.Uid) == uid {
			return dir, nil
		}
		err = errors.New("it is not a directory of this user's")
	}
	return "", fmt.Errorf("set XDG_RUNTIME_DIR to a directory of yours, the same one for everything that uses the cluster on this host: "+
		"it holds the locks that keep a cluster up under a run, and %s cannot stand in for it: %w", dir, err)
}

// locks are the locks of the cluster name, in dir.
type locks struct{ dir, name string }

func (l locks) path(what string) string {
	return filepath.Join(l.dir, "rgw-go-check."+l.name+"."+what)
}

// tryLock takes the lock on path unless another process holds it, and returns
// nil if one does. Closing the file, as the process's end does, lets it go.
func tryLock(path string) (*os.File, error) {
	return lock(path, syscall.LOCK_EX|syscall.LOCK_NB)
}

func lock(path string, how int) (*os.File, error) {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR|syscall.O_NOFOLLOW, 0o600) //nolint:gosec // a lock file named after the cluster
	if err != nil {
		return nil, fmt.Errorf("opening a lock: %w", err)
	}
	for {
		err = syscall.Flock(int(f.Fd()), how)
		if !errors.Is(err, syscall.EINTR) {
			break
		}
	}
	if err == nil {
		return f, nil
	}
	err = errors.Join(err, f.Close())
	if errors.Is(err, syscall.EWOULDBLOCK) {
		return nil, nil //nolint:nilnil // no lock and no error is "held by another", as documented
	}
	return nil, fmt.Errorf("locking %s: %w", path, err)
}

// wait takes the lock on path, in the order the callers came, which is the
// order the kernel hands a contended lock on in. It returns early only when
// ctx ends, and then leaves the wait behind for the process's end to clear.
func wait(ctx context.Context, path string) (*os.File, error) {
	type got struct {
		f   *os.File
		err error
	}
	c := make(chan got, 1)
	go func() {
		f, err := lock(path, syscall.LOCK_EX)
		c <- got{f, err}
	}()
	select {
	case g := <-c:
		return g.f, g.err
	case <-ctx.Done():
		return nil, fmt.Errorf("waiting for %s: %w", path, ctx.Err())
	}
}

// take takes the lock on what, after a call of waiting if another holds it.
func (l locks) take(ctx context.Context, what string, waiting func()) (*os.File, error) {
	f, err := tryLock(l.path(what))
	if f != nil || err != nil {
		return f, err
	}
	waiting()
	return wait(ctx, l.path(what))
}

// lease takes the lock of a run's name unless it is held. The run holds it,
// and so does every process of its specs, so it is free only when all of them
// are gone. hack/rooket/in-builder.sh gives a builder the locks of the host.
func (l locks) lease(run string) (*os.File, error) {
	dir := l.path("runs")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, fmt.Errorf("making the leases' directory: %w", err)
	}
	return tryLock(filepath.Join(dir, run))
}

func (l locks) slot(i int) string { return l.path(fmt.Sprintf("slot%d", i)) }

// holder names this process in the slots it holds, for those that wait.
func holder() string {
	dir, err := os.Getwd()
	if err != nil {
		dir = "an unknown directory"
	}
	return fmt.Sprintf("pid %d in %s", os.Getpid(), dir)
}

// busy names the other processes that hold the cluster's slots.
func (l locks) busy() []string {
	var names []string
	for i := range Slots {
		f, err := tryLock(l.slot(i))
		if f != nil || err != nil {
			letGo([]*os.File{f})
			continue
		}
		name, err := os.ReadFile(l.slot(i))
		if err != nil || len(name) == 0 {
			name = []byte("a process that left no name")
		}
		if string(name) != holder() {
			names = append(names, string(name))
		}
	}
	slices.Sort(names)
	return slices.Compact(names)
}

// free takes the slots nobody holds, up to n of them beside held.
func (l locks) free(held []*os.File, n int) ([]*os.File, error) {
	for i := 0; i < Slots && len(held) < n; i++ {
		f, err := tryLock(l.slot(i))
		if err != nil {
			return held, err
		}
		if f == nil {
			continue
		}
		held = append(held, f)
		// A killed run leaves its name behind.
		_, err = f.WriteAt([]byte(holder()), 0)
		if err = errors.Join(f.Truncate(int64(len(holder()))), err); err != nil {
			return held, fmt.Errorf("naming the holder of a slot: %w", err)
		}
	}
	return held, nil
}

// letGo lets go of the slots held. One that a child has too stays held until
// the child ends.
func letGo(held []*os.File) {
	for _, f := range held {
		_ = errors.Join(f.Truncate(0), f.Close()) //nolint:errcheck // the lock goes with the process at the latest
	}
}

// idle takes every slot of a cluster no spec runs on. It returns none, and
// takes none, when a run holds one.
func (l locks) idle() ([]*os.File, error) {
	held, err := l.free(nil, Slots)
	if err != nil || len(held) < Slots {
		letGo(held)
		return nil, err
	}
	return held, nil
}

// slots takes n of the cluster's slots, which letGo lets go. Runs are served
// in the order they came: one that waits for many slots is not passed over by
// a later one that needs few. waiting is called once, with who holds the
// slots, if the run has to wait.
func (l locks) slots(ctx context.Context, n int, waiting func(busy []string)) (held []*os.File, err error) {
	if n < 1 || n > Slots {
		return nil, fmt.Errorf("%d processes: a cluster runs 1 to %d", n, Slots)
	}
	said := false
	say := func() {
		if !said {
			waiting(l.busy())
		}
		said = true
	}
	queue, err := l.take(ctx, "queue", say)
	if err != nil {
		return nil, err
	}
	defer queue.Close() //nolint:errcheck // a lock file nothing was written to
	for {
		if held, err = l.free(held, n); err != nil {
			letGo(held)
			return nil, err
		}
		if len(held) == n {
			return held, nil
		}
		say()
		select {
		case <-ctx.Done():
			letGo(held)
			return nil, fmt.Errorf("waiting for %d slots on %s: %w", n, l.name, ctx.Err())
		case <-time.After(slotPoll):
		}
	}
}
