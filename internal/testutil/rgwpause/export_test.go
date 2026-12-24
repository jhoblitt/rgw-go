package rgwpause

import (
	"context"
	"errors"
	"slices"
	"syscall"
	"time"

	. "github.com/onsi/ginkgo/v2"
)

// KillKeeper kills the shell that has the lock of the gateway's slot, and
// nothing else.
func (g *Gateway) KillKeeper() error {
	return syscall.Kill(g.process.Session.Command.Process.Pid, syscall.SIGKILL)
}

// StartApart is Start at address, or at its slot's when that is empty, with a
// limit of its own. It hands the spec the checks that Start has made at the
// spec's end.
func StartApart(ctx context.Context, site Site, address string, limit time.Duration) (*Gateway, func() error) {
	GinkgoHelper()
	s := takeHostSlot(ctx)
	if address == "" {
		address = s.address()
	}
	var checks []func() error
	g := start(ctx, site, options{slot: s, address: address, limit: limit, atEnd: func(check func() error) { checks = append(checks, check) }})
	return g, func() error {
		var errs []error
		for _, check := range slices.Backward(checks) {
			errs = append(errs, check())
		}
		return errors.Join(errs...)
	}
}
