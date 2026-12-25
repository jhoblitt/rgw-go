package rgwpause

import (
	"context"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"runtime"
	"syscall"

	. "github.com/onsi/ginkgo/v2"

	"github.com/jhoblitt/rgw-go/internal/testutil/cephtest"
	"github.com/jhoblitt/rgw-go/internal/testutil/checkrun"
)

type (
	Host = host
	Slot = slot
)

const (
	HostSlots    = hostSlots
	ProcessSlots = processSlots
	SlotPort     = slotPort
)

// NewHost has its locks in dir. Each stands for a spec process, as a lock is
// the file's that opened it. Its port is not SlotPort, on which the host's
// radosgw are. It lives as long as the spec, as theHost does as long as its
// process: a host that nothing refers to is collected, and the kernel lets go
// of its seat.
func NewHost(dir string, slots int, port string) *Host {
	h := newHost(dir, slots, port)
	DeferCleanup(func() { runtime.KeepAlive(h) })
	return h
}

func (h *host) Take(ctx context.Context, waiting func(holders []string)) (*Slot, error) {
	return h.take(ctx, waiting)
}

func (h *host) TakeSlot(ctx context.Context) *Slot { return h.takeSlot(ctx) }

func (s *slot) Address() string { return s.address }
func (s *slot) Drop()           { s.drop() }

func (s *slot) Start(ctx context.Context, via, argv []string) *cephtest.Kept {
	return s.start(ctx, via, argv)
}

// TakeHostSlot takes a slot as Start does, on a host that has dir, err for the
// directory of its locks, and port for SlotPort.
func TakeHostSlot(ctx context.Context, dir string, err error, port string) *Slot {
	was := theHost
	defer func() { theHost = was }()
	theHost = func() (*host, error) {
		h, none := hostIn(dir, err)
		if none == nil {
			h.port = port
		}
		return h, none
	}
	return takeHostSlot(ctx)
}

// HasSlot reports whether this process has the slot whose address url names.
// Another's radosgw may have it before this one's start and after its end.
func HasSlot(url string) (bool, error) {
	dir, err := checkrun.LockDir()
	if err != nil {
		return false, err
	}
	for i := 1; i <= hostSlots; i++ {
		if ok, err := path.Match(fmt.Sprintf("http://127.0.*.%d:%s", i, slotPort), url); err != nil || !ok {
			continue
		}
		name := filepath.Join(dir, "rgw-go-radosgw", fmt.Sprintf("slot%d", i))
		f, err := flock(name, syscall.LOCK_EX|syscall.LOCK_NB)
		if err != nil {
			return false, err
		}
		if f != nil {
			return false, f.Close()
		}
		holder, err := os.ReadFile(name)
		return string(holder) == signature(), err
	}
	return false, fmt.Errorf("no slot has the address %s", url)
}
