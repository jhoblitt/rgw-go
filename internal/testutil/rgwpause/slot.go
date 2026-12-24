package rgwpause

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"sync"
	"syscall"
	"time"

	. "github.com/onsi/ginkgo/v2" //nolint:revive // Ginkgo's DSL is meant to be dot-imported
	. "github.com/onsi/gomega"    //nolint:revive // Gomega's DSL is meant to be dot-imported

	"github.com/jhoblitt/rgw-go/internal/testutil/cephtest"
	"github.com/jhoblitt/rgw-go/internal/testutil/checkrun"
)

const (
	// hostSlots is how many radosgw the specs of a host have at once, over
	// every checkout and cluster. One has some 100 threads and 90 MB.
	hostSlots = 16
	// processSlots is how many of them one spec process has.
	processSlots = 2
	// slotPort is below the ports the kernel hands out, and not radosgw's own.
	slotPort = "7489"
	// slotPoll is how often the first in line looks for a free lock.
	slotPoll = 100 * time.Millisecond
)

// ErrTooMany is the error for a radosgw more than a process may have.
var ErrTooMany = fmt.Errorf("this spec process has %d radosgw, and may have no more: Kill one before the next Start or Admin", processSlots)

// host hands out the slots of a host's radosgw. A slot is a lock file in dir,
// which the kernel lets go once no process has it open.
//
// A process that has a slot can wait for a second, and two of them cannot lock
// each other out. A process takes a seat before its first slot and leaves it
// after its last, and there is one seat fewer than there are slots. So when
// every slot is taken, a process has two: it waits for none, and its end lets
// the next in line go on.
type host struct {
	dir   string
	slots int
	port  string        // of each slot's addresses
	turn  chan struct{} // full while one of the process's Starts waits

	mu   sync.Mutex
	held []*slot // the process's, those it waits for included
	seat *os.File
}

func newHost(dir string, slots int, port string) *host {
	return &host{dir: dir, slots: slots, port: port, turn: make(chan struct{}, 1)}
}

// theHost has its locks where every checkout finds them, and a builder those
// of its host (hack/rooket/in-builder.sh).
var theHost = sync.OnceValues(func() (*host, error) { return hostIn(checkrun.LockDir()) })

// hostIn is the host whose locks are in dir. Without one there is no host, as
// a count of one process's radosgw would limit nothing.
func hostIn(dir string, err error) (*host, error) {
	if err != nil {
		return nil, err
	}
	return newHost(filepath.Join(dir, "rgw-go-radosgw"), hostSlots, slotPort), nil
}

// slot is one radosgw's place on the host, from before its start until it is
// gone.
type slot struct {
	host    *host
	address string // where its radosgw answers
	lock    *os.File
	kept    *cephtest.Kept
	dropped bool
}

// takeHostSlot takes one of the host's slots for the spec, as takeSlot does.
func takeHostSlot(ctx context.Context) *slot {
	GinkgoHelper()
	h, err := theHost()
	Expect(err).NotTo(HaveOccurred())
	return h.takeSlot(ctx)
}

// takeSlot takes a slot for the spec, which waits for one no longer than ctx
// allows and says so in its report.
func (h *host) takeSlot(ctx context.Context) *slot {
	GinkgoHelper()
	s, err := h.take(ctx, func(holders []string) {
		AddReportEntry("waited for one of the host's slots for a radosgw", fmt.Sprintf("held by %q", holders))
	})
	Expect(err).NotTo(HaveOccurred())
	DeferCleanup(s.drop)
	return s
}

// freeAddress is the first of the addresses of slot n, 127.0.1.n, 127.0.2.n
// and so on, that no server listens on. They are the slot's own, so nothing
// else binds one between two radosgw. A radosgw that outlived its keeper has
// one still when the slot is free, and passing the slot over for that would
// take the spare one that host counts on.
func freeAddress(ctx context.Context, n int, port string) (string, error) {
	var first error
	for block := 1; block < 255; block++ {
		address := net.JoinHostPort(fmt.Sprintf("127.0.%d.%d", block, n), port)
		l, err := new(net.ListenConfig).Listen(ctx, "tcp", address)
		if err == nil {
			return address, l.Close()
		}
		if !errors.Is(err, syscall.EADDRINUSE) {
			return "", err
		}
		first = cmp.Or(first, err)
	}
	return "", fmt.Errorf("every address of the slot is in use: %w", first)
}

// keeper runs its arguments and has the slot's lock open until they end. They
// do not get it, since a container engine leaves processes behind.
const keeper = `"$@" 3<&-; exit $?`

// start is cephtest.StartKept of a radosgw that has the slot until it is gone,
// also when the spec process is killed before it. setsid keeps the keeper out
// of a signal to the spec process's group.
func (s *slot) start(ctx context.Context, via, argv []string) *cephtest.Kept {
	GinkgoHelper()
	via = slices.Concat([]string{"setsid", "sh", "-c", keeper, "slot"}, via)
	k := cephtest.StartKept(ctx, via, os.Environ(), nil, argv, s.lock)
	s.host.mu.Lock()
	s.kept = k
	s.host.mu.Unlock()
	_ = s.lock.Close() //nolint:errcheck // the keeper's copy is what counts
	return k
}

// drop gives up the slot, unless its radosgw has it still.
func (s *slot) drop() {
	s.host.mu.Lock()
	if s.kept == nil {
		s.dropped = true
		_ = s.lock.Close() //nolint:errcheck // nil in a slot that was never found
	}
	s.host.mu.Unlock()
	s.host.settle()
}

// over reports whether the slot was dropped, or its radosgw is gone.
func (s *slot) over() bool {
	return s.dropped || s.kept != nil && s.kept.Session.ExitCode() != -1
}

// settle forgets the slots that are over, and leaves the seat if none is left.
func (h *host) settle() {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.held = slices.DeleteFunc(h.held, (*slot).over)
	if len(h.held) == 0 && h.seat != nil {
		_ = h.seat.Close() //nolint:errcheck // nothing is lost in it
		h.seat = nil
	}
}

// take takes a slot, in the order the host's processes came. It fails at once
// for a process that has as many as it may, and calls waiting once, with who
// has the locks, if it has to wait.
func (h *host) take(ctx context.Context, waiting func(holders []string)) (*slot, error) {
	s := &slot{host: h}
	h.settle()
	h.mu.Lock()
	full := len(h.held) >= processSlots
	if !full {
		h.held = append(h.held, s)
	}
	h.mu.Unlock()
	if full {
		return nil, ErrTooMany
	}
	var once sync.Once
	if err := h.fill(ctx, s, func(holders []string) { once.Do(func() { waiting(holders) }) }); err != nil {
		s.drop()
		return nil, fmt.Errorf("taking one of the host's %d slots for a radosgw: %w", h.slots, err)
	}
	return s, nil
}

// fill finds s its lock, after the process's seat.
func (h *host) fill(ctx context.Context, s *slot, waiting func([]string)) error {
	select {
	case h.turn <- struct{}{}:
		defer func() { <-h.turn }()
	case <-ctx.Done():
		return context.Cause(ctx)
	}
	if err := os.MkdirAll(h.dir, 0o700); err != nil {
		return err
	}
	if h.seat == nil {
		_, seat, err := h.anyOf(ctx, "seat", h.slots-1, waiting)
		if err != nil {
			return err
		}
		h.mu.Lock()
		h.seat = seat
		h.mu.Unlock()
	}
	n, lock, err := h.anyOf(ctx, "slot", h.slots, waiting)
	if err != nil {
		return err
	}
	address, err := freeAddress(ctx, n, h.port)
	h.mu.Lock()
	defer h.mu.Unlock()
	s.address, s.lock = address, lock
	return err
}

func (h *host) path(kind string, n int) string {
	return filepath.Join(h.dir, kind+strconv.Itoa(n))
}

// anyOf takes one of the n locks of a kind. Seats and slots have a line each,
// since a process with a seat may be in the other.
func (h *host) anyOf(ctx context.Context, kind string, n int, waiting func([]string)) (int, *os.File, error) {
	line, err := inLine(ctx, filepath.Join(h.dir, kind+"s"), func() { waiting(h.holders(kind, n)) })
	if err != nil {
		return 0, nil, err
	}
	defer line.Close() //nolint:errcheck // nothing was written to it
	for {
		for i := 1; i <= n; i++ {
			f, err := flock(h.path(kind, i), syscall.LOCK_EX|syscall.LOCK_NB)
			if err != nil {
				return 0, nil, err
			}
			if f != nil {
				return i, f, sign(f)
			}
		}
		waiting(h.holders(kind, n))
		select {
		case <-ctx.Done():
			return 0, nil, context.Cause(ctx)
		case <-time.After(slotPoll):
		}
	}
}

// signature is what this process writes into its locks.
func signature() string {
	dir, err := os.Getwd()
	if err != nil {
		dir = "an unknown directory"
	}
	return fmt.Sprintf("pid %d in %s", os.Getpid(), dir)
}

// sign writes who holds the lock into it, for those that wait.
func sign(f *os.File) error {
	if err := f.Truncate(0); err != nil {
		return errors.Join(err, f.Close())
	}
	if _, err := f.WriteAt([]byte(signature()), 0); err != nil {
		return errors.Join(err, f.Close())
	}
	return nil
}

func (h *host) holders(kind string, n int) []string {
	var names []string
	for i := 1; i <= n; i++ {
		name, err := os.ReadFile(h.path(kind, i))
		if err == nil && len(name) > 0 {
			names = append(names, string(name))
		}
	}
	slices.Sort(names)
	return slices.Compact(names)
}

// inLine takes the lock on path in the order the callers came, which is how
// the kernel hands on a lock, after a call of waiting if another has it.
func inLine(ctx context.Context, path string, waiting func()) (*os.File, error) {
	f, err := flock(path, syscall.LOCK_EX|syscall.LOCK_NB)
	if f != nil || err != nil {
		return f, err
	}
	waiting()
	type result struct {
		f   *os.File
		err error
	}
	got := make(chan result)
	go func() {
		f, err := flock(path, syscall.LOCK_EX)
		select {
		case got <- result{f, err}:
		case <-ctx.Done():
			_ = f.Close() //nolint:errcheck // so the line goes on without the caller
		}
	}()
	select {
	case r := <-got:
		return r.f, r.err
	case <-ctx.Done():
		return nil, context.Cause(ctx)
	}
}

// flock opens path and locks it. It returns nil when how has LOCK_NB and
// another has the lock.
func flock(path string, how int) (*os.File, error) {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR|syscall.O_NOFOLLOW, 0o600) //nolint:gosec // a lock file of the host's
	if err != nil {
		return nil, err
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
