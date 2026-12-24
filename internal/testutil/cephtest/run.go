package cephtest

import (
	"crypto/rand"
	"os"
	"strings"

	. "github.com/onsi/ginkgo/v2" //nolint:revive // Ginkgo's DSL is meant to be dot-imported
	. "github.com/onsi/gomega"    //nolint:revive // Gomega's DSL is meant to be dot-imported

	"github.com/jhoblitt/rgw-go/internal/denc"
	"github.com/jhoblitt/rgw-go/internal/testutil/checkrun"
)

// CheckCluster labels a spec that make check-cluster runs. Such a spec shares
// its cluster with other runs: it keeps to namespaces of its own, from
// Namespace, in the run's pools, and changes nothing of the cluster's.
var CheckCluster = Label(checkrun.Label)

// On labels a spec of CheckCluster's that release alone can pass, so that the
// runs on the others leave it out. cephsite.Config.Release fails the spec that
// lost the label.
func On(release denc.Release) Labels { return Label(release.String()) }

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
// another. The spec empties it: cephlink.Namespace does, and so do cephstate
// and cephsite with theirs. A run whose specs left an object fails, and finds
// the spec by the line this writes to its output.
func Namespace() string {
	ns := strings.ToLower(rand.Text()[:12])
	GinkgoWriter.Println(checkrun.NamespaceLine(ns))
	return ns
}
