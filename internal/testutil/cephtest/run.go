package cephtest

import (
	"crypto/rand"
	"os"
	"strings"

	. "github.com/onsi/ginkgo/v2" //nolint:revive // Ginkgo's DSL is meant to be dot-imported
	. "github.com/onsi/gomega"    //nolint:revive // Gomega's DSL is meant to be dot-imported

	"github.com/jhoblitt/rgw-go/internal/testutil/checkrun"
)

// CheckCluster labels a spec that make check-cluster runs. Such a spec shares
// its cluster with other runs: it keeps to namespaces of its own, from
// Namespace, in the run's pools, and changes nothing of the cluster's.
var CheckCluster = Label(checkrun.Label)

// Run returns the name of the check-cluster run the spec is part of. It fails
// the spec outside one, and never skips it.
func Run() string {
	GinkgoHelper()
	run := os.Getenv(checkrun.RunEnv)
	Expect(run).NotTo(BeEmpty(), "%s is not set: make check-cluster RELEASE=squid|tentacle runs this spec", checkrun.RunEnv)
	return run
}

// RunClient is the run's Ceph client, which may write the run's pools alone.
func RunClient() string {
	GinkgoHelper()
	return checkrun.Client(Run())
}

// RunPool is the run's pool for everything but object data.
func RunPool() string {
	GinkgoHelper()
	return checkrun.MetaPool(Run())
}

// RunDataPool is the run's pool for object data.
func RunDataPool() string {
	GinkgoHelper()
	return checkrun.DataPool(Run())
}

// Namespace returns a RADOS namespace no other spec has, of this run or of
// another. The run's end removes what it holds, with the pools.
func Namespace() string { return strings.ToLower(rand.Text()[:12]) }
