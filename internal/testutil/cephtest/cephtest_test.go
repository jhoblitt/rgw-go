package cephtest_test

import (
	"context"
	"os"
	"path/filepath"

	. "github.com/onsi/ginkgo/v2"
	"github.com/onsi/ginkgo/v2/types"
	. "github.com/onsi/gomega"

	"github.com/jhoblitt/rgw-go/internal/denc"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephtest"
	"github.com/jhoblitt/rgw-go/internal/testutil/checkrun"
)

// setEnv sets key to value, or unsets it for "", until the spec ends.
func setEnv(key, value string) {
	old, had := os.LookupEnv(key)
	if value == "" {
		Expect(os.Unsetenv(key)).To(Succeed())
	} else {
		Expect(os.Setenv(key, value)).To(Succeed())
	}
	DeferCleanup(func() {
		if had {
			Expect(os.Setenv(key, old)).To(Succeed())
		} else {
			Expect(os.Unsetenv(key)).To(Succeed())
		}
	})
}

var _ = Describe("ModuleRelative", func() {
	It("resolves a relative path from the module root", func() {
		got := cephtest.ModuleRelative("hack/rooket/out/squid/ceph.conf")
		root := filepath.Dir(filepath.Dir(filepath.Dir(filepath.Dir(filepath.Dir(got)))))
		Expect(filepath.Join(root, "go.mod")).To(BeAnExistingFile())
		Expect(got).To(HaveSuffix("/hack/rooket/out/squid/ceph.conf"))
	})

	It("leaves an absolute path and the empty path alone", func() {
		Expect(cephtest.ModuleRelative("/etc/ceph/ceph.conf")).To(Equal("/etc/ceph/ceph.conf"))
		Expect(cephtest.ModuleRelative("")).To(BeEmpty())
	})
})

var _ = Describe("Conf", func() {
	It("fails the spec, rather than skipping it, when the variable is unset", func() {
		setEnv(cephtest.ConfEnv, "")
		failures := InterceptGomegaFailures(func() { cephtest.Conf() })
		Expect(failures).To(ConsistOf(ContainSubstring(cephtest.ConfEnv + " is not set")))
	})

	It("returns the resolved path when the variable is set", func() {
		setEnv(cephtest.ConfEnv, "/etc/ceph/ceph.conf")
		Expect(cephtest.Conf()).To(Equal("/etc/ceph/ceph.conf"))
	})
})

var _ = Describe("ReadManifest", func() {
	It("decodes the manifest beside the conf", func() {
		dir := GinkgoT().TempDir()
		Expect(os.WriteFile(filepath.Join(dir, "manifest.json"), []byte(`{"release":"squid"}`), 0o600)).To(Succeed())
		var m struct{ Release string }
		cephtest.ReadManifest(filepath.Join(dir, "ceph.conf"), &m)
		Expect(m.Release).To(Equal("squid"))
	})
})

var _ = Describe("RadosgwAdmin", func() {
	DescribeTable("refuses a manifest that names no cluster of the harness's, running nothing",
		func(ctx context.Context, suffix, manifest string) {
			GinkgoT().Setenv("RGW_GO_CLUSTER", suffix)
			dir := GinkgoT().TempDir()
			Expect(os.WriteFile(filepath.Join(dir, "manifest.json"), []byte(manifest), 0o600)).To(Succeed())
			_, err := cephtest.RadosgwAdmin(ctx, filepath.Join(dir, "ceph.conf"), "user", "list")
			Expect(err).To(MatchError(ContainSubstring("not a hack/rooket cluster")))
		},
		Entry("another rooket cluster", "", `{"release":"squid","rooket_name":"prod"}`),
		Entry("a release the harness has no cluster for", "", `{"release":"reef","rooket_name":"rgw-go-reef"}`),
		Entry("a cluster RGW_GO_CLUSTER does not name", "", `{"release":"squid","rooket_name":"rgw-go-squid-c16"}`),
		Entry("the release's cluster, RGW_GO_CLUSTER naming another", "c16", `{"release":"squid","rooket_name":"rgw-go-squid"}`),
		Entry("a cluster of another RGW_GO_CLUSTER", "c16", `{"release":"squid","rooket_name":"rgw-go-squid-c160"}`),
	)
})

var _ = Describe("ClusterName", func() {
	DescribeTable("names the cluster hack/rooket/lib.sh does", func(suffix, want string) {
		GinkgoT().Setenv("RGW_GO_CLUSTER", suffix)
		Expect(cephtest.ClusterName("squid")).To(Equal(want))
	},
		Entry("by the release alone", "", "rgw-go-squid"),
		Entry("ended by RGW_GO_CLUSTER", "c16", "rgw-go-squid-c16"),
	)
})

var _ = Describe("a spec that one release can pass", func() {
	It("is left out of the runs on the others", func() {
		for _, r := range []denc.Release{denc.Squid, denc.Tentacle} {
			for _, on := range checkrun.Releases {
				picks, err := types.ParseLabelFilter(checkrun.Filter(on))
				Expect(err).NotTo(HaveOccurred())
				Expect(picks(append(cephtest.On(r), cephtest.CheckCluster...))).To(Equal(on == r.String()), "one of %s on %s", r, on)
			}
		}
	})
})
