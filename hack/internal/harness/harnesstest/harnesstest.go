// Package harnesstest gives the specs of the hack commands the cluster that
// make check-cluster runs them on.
package harnesstest

import (
	"cmp"
	"os"
	"slices"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2" //nolint:revive // Ginkgo's DSL is meant to be dot-imported
	. "github.com/onsi/gomega"    //nolint:revive // Gomega's DSL is meant to be dot-imported

	"github.com/jhoblitt/rgw-go/hack/internal/harness"
	"github.com/jhoblitt/rgw-go/internal/testutil/checkrun"
)

// Cluster is the run's cluster, which other runs may share: a spec changes
// nothing in it but objects, pools and a site of its own. RGW_GO_CLUSTER is
// set for the spec to what ends the cluster's name, since a tool names its
// cluster by it.
func Cluster() harness.Cluster {
	GinkgoHelper()
	name := os.Getenv(checkrun.ClusterEnv)
	release, suffix, _ := strings.Cut(strings.TrimPrefix(name, "rgw-go-"), "-")
	Expect(slices.Contains(checkrun.Releases, release)).To(BeTrue(),
		"%s is %q: make check-cluster RELEASE=squid|tentacle runs this spec", checkrun.ClusterEnv, name)
	GinkgoT().Setenv("RGW_GO_CLUSTER", suffix)
	return harness.Cluster{
		Exec:        harness.NewExecer(harness.ExecWaitDelay),
		Rooket:      cmp.Or(os.Getenv("ROOKET"), "rooket"),
		Release:     release,
		CallTimeout: time.Minute,
	}
}
