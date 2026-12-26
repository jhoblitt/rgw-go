// Package cephlink connects the specs of make check-cluster to the run's
// cluster, as the run's client.
package cephlink

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/ceph/go-ceph/rados"
	. "github.com/onsi/ginkgo/v2" //nolint:revive // Ginkgo's DSL is meant to be dot-imported
	. "github.com/onsi/gomega"    //nolint:revive // Gomega's DSL is meant to be dot-imported
	"golang.org/x/sync/errgroup"

	"github.com/jhoblitt/rgw-go/internal/denc"
	"github.com/jhoblitt/rgw-go/internal/radosclient"
	"github.com/jhoblitt/rgw-go/internal/radosclient/goceph"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephtest"
)

// link is the process's connection and the cluster's release.
type link struct {
	cluster radosclient.Cluster
	release denc.Release
}

var connect = sync.OnceValues(func() (link, error) {
	ctx := context.Background()
	c, err := goceph.Connect(ctx, Config())
	if err != nil {
		return link{}, err
	}
	atEnd(c.Close)
	r, err := goceph.Release(ctx, c)
	return link{cluster: c, release: r}, err
})

func connected() link {
	GinkgoHelper()
	Expect(cephtest.Run()).NotTo(BeEmpty())
	l, err := connect()
	Expect(err).NotTo(HaveOccurred(), "connecting to the run's cluster")
	return l
}

// Config is how the run's client connects, for a spec that needs a
// connection of its own.
func Config() goceph.Config {
	GinkgoHelper()
	return goceph.Config{ConfigFile: cephtest.Conf(), Name: cephtest.RunClient()}
}

// Cluster is the process's connection to the run's cluster. Every spec of the
// process shares it, and none closes it, so no other connection of the process
// can take another completion mode. The suite's end does.
func Cluster() radosclient.Cluster {
	GinkgoHelper()
	return connected().cluster
}

// Release is the cluster's.
func Release() denc.Release {
	GinkgoHelper()
	return connected().release
}

// emptyLimit bounds the removal of what a spec stored.
const emptyLimit = time.Minute

// Namespace returns a RADOS namespace of the spec's own, which the spec's end
// empties in each of the run's pools. The pools a spec opens on it are to be
// closed by then, which a DeferCleanup after this call sees to: a write that
// lands later stays, and fails the run.
func Namespace() string {
	GinkgoHelper()
	c, ns := Cluster(), cephtest.Namespace()
	pools := []string{cephtest.RunPool(), cephtest.RunDataPool()}
	DeferCleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), emptyLimit)
		defer cancel()
		for _, pool := range pools {
			Expect(Empty(ctx, c, pool, ns)).To(Succeed(), "removing what the spec stored")
		}
	})
	return ns
}

// Pool opens a namespace of the spec's own in the run's pool.
func Pool(ctx context.Context) radosclient.Pool {
	GinkgoHelper()
	p, err := Cluster().Pool(ctx, cephtest.RunPool(), Namespace())
	Expect(err).NotTo(HaveOccurred())
	DeferCleanup(p.Close)
	return p
}

// removers is how many objects Empty, and how many EmptyEach, removes at once.
const removers = 8

// Empty removes every object of a namespace.
func Empty(ctx context.Context, c radosclient.Cluster, pool, ns string) error {
	p, err := c.Pool(ctx, pool, ns)
	if err != nil {
		return err
	}
	g, ctx := errgroup.WithContext(ctx)
	g.SetLimit(removers)
	err = p.ListObjects(ctx, func(oid, locator string) error {
		g.Go(func() error { return remove(ctx, p, oid, locator) })
		return nil
	})
	return errors.Join(g.Wait(), err, p.Close())
}

// lister is a connection of librados's own, since radosclient lists one
// namespace at a time.
var lister = sync.OnceValues(func() (*rados.Conn, error) {
	name := cephtest.RunClient()
	conn, err := rados.NewConnWithClusterAndUser("ceph", name)
	if err != nil {
		return nil, fmt.Errorf("connecting as %s: %w", name, err)
	}
	limit := strconv.Itoa(int(emptyLimit.Seconds()))
	err = errors.Join(conn.ReadConfigFile(cephtest.Conf()),
		conn.SetConfigOption("client_mount_timeout", limit), conn.SetConfigOption("rados_osd_op_timeout", limit))
	if err == nil {
		err = conn.Connect()
	}
	if err != nil {
		conn.Shutdown()
		return nil, fmt.Errorf("connecting as %s: %w", name, err)
	}
	atEnd(func() error { conn.Shutdown(); return nil })
	return conn, nil
})

// EmptyEach removes every object of the namespaces in one of the run's own
// pools. It lists the pool once, where Empty lists each namespace: a site has
// some thirty, most of them empty, and to list one asks every placement group.
func EmptyEach(ctx context.Context, c radosclient.Cluster, pool string, namespaces []string) error {
	return emptyWhere(ctx, c, pool, func(ns string) bool { return slices.Contains(namespaces, ns) })
}

// EmptyOf is EmptyEach for all that belongs to each owner, a namespace that
// cephtest.Namespace returned: that one, and those of a site named by it.
func EmptyOf(ctx context.Context, c radosclient.Cluster, pool string, owners []string) error {
	return emptyWhere(ctx, c, pool, func(ns string) bool {
		owner, _, _ := strings.Cut(ns, ".")
		return slices.Contains(owners, owner)
	})
}

func emptyWhere(ctx context.Context, c radosclient.Cluster, pool string, match func(ns string) bool) error {
	conn, err := lister()
	if err != nil {
		return err
	}
	ioctx, err := conn.OpenIOContext(pool)
	if err != nil {
		return fmt.Errorf("opening pool %s: %w", pool, err)
	}
	defer ioctx.Destroy()
	ioctx.SetNamespace(rados.AllNamespaces)
	it, err := ioctx.Iter()
	if err != nil {
		return fmt.Errorf("listing pool %s: %w", pool, err)
	}
	defer it.Close()

	pools := map[string]radosclient.Pool{}
	g, removal := errgroup.WithContext(ctx)
	g.SetLimit(removers)
	var errs []error
	for it.Next() {
		ns := it.Namespace()
		if !match(ns) {
			continue
		}
		p, ok := pools[ns]
		if !ok {
			if p, err = c.Pool(ctx, pool, ns); err != nil {
				errs = append(errs, err)
				break
			}
			pools[ns] = p
		}
		oid, locator := it.Value(), it.Locator()
		g.Go(func() error { return remove(removal, p, oid, locator) })
	}
	errs = append(errs, it.Err(), g.Wait())
	for _, p := range pools {
		errs = append(errs, p.Close())
	}
	return errors.Join(errs...)
}

func remove(ctx context.Context, p radosclient.Pool, oid, locator string) error {
	w := radosclient.NewWriteOp()
	w.Remove()
	_, err := p.WithLocator(locator).Write(ctx, oid, w, radosclient.OpFlagNone)
	return err
}
