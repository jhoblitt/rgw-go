package checkcluster

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strconv"
	"strings"

	"github.com/ceph/go-ceph/rados"

	"github.com/jhoblitt/rgw-go/internal/testutil/checkrun"
)

// align has hack/rooket/aligned-pools.sh make the aligned pools the cluster
// lacks, which only its first run finds missing. One run at a time does so.
func (r *runner) align(ctx context.Context, c *cluster, l locks) error {
	held, err := l.take(ctx, "aligned-pools", func() {
		slog.InfoContext(ctx, "waiting for another run to make the aligned pools", slog.String("cluster", r.site.Name))
	})
	if err != nil {
		return err
	}
	defer held.Close() //nolint:errcheck // a lock file nothing was written to
	pools, err := c.pools(ctx)
	if err != nil {
		return err
	}
	argv := []string{r.release}
	for _, a := range checkrun.Alignments {
		if !slices.Contains(pools, checkrun.AlignedPool(a)) {
			argv = append(argv, strconv.FormatUint(a>>20, 10))
		}
	}
	if len(argv) == 1 {
		return nil
	}
	s := scripts{root: r.root, release: r.release, suffix: r.site.suffix(r.release), stderr: r.stderr}
	cmd := s.command(ctx, append([]string{s.path("aligned-pools.sh")}, argv...)...)
	cmd.Stdout = r.stderr
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("making the aligned pools: %w", err)
	}
	return nil
}

// suffix is the RGW_GO_CLUSTER that names the cluster to hack/rooket.
func (s site) suffix(release string) string {
	return strings.TrimPrefix(strings.TrimPrefix(s.Name, "rgw-go-"+release), "-")
}

// empty removes what the run stored in the aligned pools.
func (c *cluster) empty(run string) error {
	conn, err := dial(c.site.conf())
	if err != nil {
		return err
	}
	defer conn.Shutdown()
	objects, err := inAligned(conn, run)
	if err != nil {
		return err
	}
	return removeAll(conn, objects)
}

func removeAll(conn *rados.Conn, objects []object) error {
	for _, o := range objects {
		if err := remove(conn, o); err != nil {
			return fmt.Errorf("removing %q in namespace %q of %s: %w", o.OID, o.NS, o.Pool, err)
		}
	}
	return nil
}

// remove removes an object, which another run's sweep may have done first.
func remove(conn *rados.Conn, o object) error {
	ioctx, err := conn.OpenIOContext(o.Pool)
	if err != nil {
		return err
	}
	defer ioctx.Destroy()
	ioctx.SetNamespace(o.NS)
	ioctx.SetLocator(o.Locator)
	if err := ioctx.Delete(o.OID); err != nil && !errors.Is(err, rados.ErrNotFound) {
		return err
	}
	return nil
}
