// Package cephlink connects the specs of make check-cluster to the run's
// cluster, as the run's client.
package cephlink

import (
	"context"
	"sync"

	. "github.com/onsi/ginkgo/v2" //nolint:revive // Ginkgo's DSL is meant to be dot-imported
	. "github.com/onsi/gomega"    //nolint:revive // Gomega's DSL is meant to be dot-imported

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
// can take another completion mode.
func Cluster() radosclient.Cluster {
	GinkgoHelper()
	return connected().cluster
}

// Release is the cluster's.
func Release() denc.Release {
	GinkgoHelper()
	return connected().release
}

// Pool opens a namespace of the spec's own in the run's pool.
func Pool(ctx context.Context) radosclient.Pool {
	GinkgoHelper()
	p, err := Cluster().Pool(ctx, cephtest.RunPool(), cephtest.Namespace())
	Expect(err).NotTo(HaveOccurred())
	DeferCleanup(p.Close)
	return p
}
