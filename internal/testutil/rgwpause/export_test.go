package rgwpause

import (
	"context"
	"errors"
	"slices"
	"syscall"
	"time"

	. "github.com/onsi/ginkgo/v2"

	"github.com/jhoblitt/rgw-go/internal/testutil/cephtest"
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
		address = s.address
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

// BuilderScript is the shell's line that a builder runs under.
const BuilderScript = builderScript

// Shared is a builder that a spec asks for as the process's gateways ask for
// theirs.
type Shared struct{ shared shared }

// Get is the builder's directory, and end, which ends it as the process's end
// does.
func (s *Shared) Get(ctx context.Context) (dir string, end func() error, err error) {
	GinkgoHelper()
	b, err := s.shared.get(ctx)
	if err != nil {
		return "", nil, err
	}
	return b.dir, b.stdin.Close, nil
}

// StartBuilder starts a builder beside the process's, which end ends as the
// process's end does.
func StartBuilder() (dir string, via []string, end func() error, err error) {
	GinkgoHelper()
	b, err := startBuilder(release(), cephtest.ModuleRelative("hack/image"))
	if err != nil {
		return "", nil, nil, err
	}
	return b.dir, b.via, b.stdin.Close, nil
}
