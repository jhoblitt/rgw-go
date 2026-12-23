package checkcluster

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"syscall"
	"time"
)

// Slots is how many spec processes a cluster runs at once, over every run on
// it.
const Slots = 8

// slotPoll is how often the run at the head of the queue looks for a slot.
const slotPoll = 200 * time.Millisecond

// lockDir holds a cluster's locks. It is the user's runtime directory, which
// every checkout on the host shares, and which the kernel's locks outlive no
// process in.
func lockDir() string {
	if dir := os.Getenv("XDG_RUNTIME_DIR"); dir != "" {
		return dir
	}
	return os.TempDir()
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

// free takes the slots nobody holds, up to n of them beside held.
func (l locks) free(held []*os.File, n int) ([]*os.File, error) {
	for i := 0; i < Slots && len(held) < n; i++ {
		f, err := tryLock(l.path(fmt.Sprintf("slot%d", i)))
		if err != nil {
			return held, err
		}
		if f != nil {
			held = append(held, f)
		}
	}
	return held, nil
}

// letGo lets go of the slots held.
func letGo(held []*os.File) {
	for _, f := range held {
		_ = f.Close() //nolint:errcheck // a lock file nothing was written to
	}
}

// idle takes every slot of a cluster no spec runs on, and returns what lets
// them go. It returns nil, and takes none, when a run holds one.
func (l locks) idle() (release func(), err error) {
	held, err := l.free(nil, Slots)
	if err != nil || len(held) < Slots {
		letGo(held)
		return nil, err
	}
	return func() { letGo(held) }, nil
}

// slots takes n of the cluster's slots and returns what lets them go. Runs
// are served in the order they came: one that waits for many slots is not
// passed over by a later one that needs few. waiting is called once, if the
// run has to wait.
func (l locks) slots(ctx context.Context, n int, waiting func()) (release func(), err error) {
	if n < 1 || n > Slots {
		return nil, fmt.Errorf("%d processes: a cluster runs 1 to %d", n, Slots)
	}
	queue, err := tryLock(l.path("queue"))
	if err != nil {
		return nil, err
	}
	if queue == nil {
		waiting()
		waiting = func() {}
		if queue, err = wait(ctx, l.path("queue")); err != nil {
			return nil, err
		}
	}
	defer queue.Close() //nolint:errcheck // a lock file nothing was written to
	var held []*os.File
	for {
		if held, err = l.free(held, n); err != nil {
			letGo(held)
			return nil, err
		}
		if len(held) == n {
			return func() { letGo(held) }, nil
		}
		waiting()
		waiting = func() {}
		select {
		case <-ctx.Done():
			letGo(held)
			return nil, fmt.Errorf("waiting for %d slots on %s: %w", n, l.name, ctx.Err())
		case <-time.After(slotPoll):
		}
	}
}
