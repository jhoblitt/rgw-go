// Package cephbuild holds a spec to the librados of the cluster it runs on. It
// adds nothing to a suite that imports it, as cephlink does its AfterSuite, of
// which Ginkgo takes one a suite.
package cephbuild

import (
	"context"
	"errors"
	"fmt"
	"strings"

	. "github.com/onsi/ginkgo/v2" //nolint:revive // Ginkgo's DSL is meant to be dot-imported
	. "github.com/onsi/gomega"    //nolint:revive // Gomega's DSL is meant to be dot-imported

	"github.com/jhoblitt/rgw-go/internal/radosclient"
	"github.com/jhoblitt/rgw-go/internal/radosclient/goceph"
)

// errOtherBuild is a librados of another Ceph version than the cluster's.
var errOtherBuild = errors.New("the librados this process links is not the cluster's")

// MayRegister fails the spec unless the process links the librados of c's Ceph
// version. A spec calls it before it registers a connection, or starts an
// rgw-go that registers its own, in the manager's service map. The map gives
// the connection's librados as a daemon of the cluster, and while it names
// another version than the cluster's, the health check of make check-cluster
// refuses the cluster to every run that starts.
func MayRegister(ctx context.Context, c radosclient.Cluster) {
	GinkgoHelper()
	out, _, err := c.MonCommand(ctx, []byte(`{"prefix": "version"}`))
	Expect(err).NotTo(HaveOccurred(), "reading the cluster's version")
	Expect(sameBuild(goceph.LibradosVersion(), string(out))).To(Succeed(), "nothing was registered")
}

// sameBuild holds linked, a version such as 19.2.7, to the one that a
// monitor's answer to the version command names.
func sameBuild(linked, answer string) error {
	rest, ok := strings.CutPrefix(strings.TrimSpace(answer), "ceph version ")
	cluster, _, _ := strings.Cut(rest, " ")
	if !ok || cluster == "" || linked != cluster {
		return fmt.Errorf("%w: librados is %q and a monitor says %q: "+
			"run the specs in the release's builder, with hack/rooket/in-builder.sh", errOtherBuild, linked, answer)
	}
	return nil
}
