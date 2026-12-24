package rgwpause

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"

	. "github.com/onsi/ginkgo/v2" //nolint:revive // Ginkgo's DSL is meant to be dot-imported
	. "github.com/onsi/gomega"    //nolint:revive // Gomega's DSL is meant to be dot-imported
	"github.com/onsi/gomega/gexec"

	"github.com/jhoblitt/rgw-go/internal/testutil/cephtest"
)

// Admin runs the release's radosgw-admin on site, as the client of the
// make check-cluster run the spec is part of, and returns its standard output.
// Nothing holds its requests, and ctx's end ends it. Until it is gone it has
// one of the slots Start takes.
//
// With "lc", "process" it is radosgw's lifecycle pass, an entry at a time: a
// call handles the one at the head of each shard, or skips it, and moves the
// head on (https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_lc.cc#L2460).
// It succeeds also when the head stays, as it does at an entry in the old pair
// form and at the one before it
// (https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_lc.cc#L2406), and a
// call after the last entry can start the shard over. So a spec makes a fixed
// number of calls, and checks after each what it did.
func Admin(ctx context.Context, site Site, args ...string) string {
	GinkgoHelper()
	b, err := theBuilder.get(ctx)
	Expect(err).NotTo(HaveOccurred())
	dir, err := b.gatewayDir()
	Expect(err).NotTo(HaveOccurred())
	out := filepath.Join(dir, "out")
	argv := slices.Concat(
		// A Kept process has its two streams in one.
		[]string{"sh", "-c", `out=$1 && shift && exec "$@" >"$out"`, "rgwpause", out},
		[]string{"radosgw-admin", "--conf=" + cephtest.Conf(), "--name=" + cephtest.RunClient(), "--run-dir=" + dir, "--crash-dir=" + dir},
		site.Args(), args,
	)
	k := takeHostSlot(ctx).start(ctx, b.via, argv)
	defer k.Kill()
	Eventually(k.Session).WithContext(ctx).Should(gexec.Exit(0), func() string {
		return "radosgw-admin " + strings.Join(args, " ") + ":\n" + string(k.Session.Out.Contents())
	})
	answer, err := os.ReadFile(out) //nolint:gosec // in the spec's directory
	Expect(err).NotTo(HaveOccurred())
	return string(answer)
}
