package harness_test

import (
	"bytes"
	"os"
	"path/filepath"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jhoblitt/rgw-go/hack/internal/harness"
)

// recorded is what a cluster of release answered, which testdata/README.md
// says how to record again.
func recorded(release, name string) []byte {
	GinkgoHelper()
	b, err := os.ReadFile(filepath.Join("testdata", release+"-"+name))
	Expect(err).NotTo(HaveOccurred())
	return b
}

var _ = Describe("DecodePoolAvail", func() {
	DescribeTable("reads the pool's max_avail",
		func(release string, want int) {
			Expect(harness.DecodePoolAvail(recorded(release, "df.json"), "rgw-go-test")).To(BeEquivalentTo(want))
		},
		Entry("of Squid", "squid", 4718853120),
		Entry("of Tentacle", "tentacle", 3998424064),
	)

	It("refuses output that lists no such pool", func() {
		_, err := harness.DecodePoolAvail(recorded("squid", "df.json"), "rgw-go-missing")
		Expect(err).To(MatchError("ceph df lists no pool rgw-go-missing"))
	})

	It("refuses a pool with no max_avail rather than reading it as zero", func() {
		without := bytes.ReplaceAll(recorded("squid", "df.json"), []byte(`"max_avail"`), []byte(`"max_unavail"`))
		_, err := harness.DecodePoolAvail(without, "rgw-go-test")
		Expect(err).To(MatchError("ceph df gives pool rgw-go-test no max_avail"))
	})

	It("refuses output that is cut short", func() {
		df := recorded("squid", "df.json")
		_, err := harness.DecodePoolAvail(df[:len(df)/2], "rgw-go-test")
		Expect(err).To(MatchError(ContainSubstring("decoding ceph df")))
	})
})

var _ = Describe("Cluster", func() {
	var cl harness.Cluster

	BeforeEach(func() { cl = harness.Cluster{Rooket: "/opt/bin/rooket", Release: "squid"} })

	It("runs rooket's kubectl naming the cluster", func() {
		Expect(cl.KubectlCmd("-n", "rook-ceph", "get", "pods", "-l", "app=rook-ceph-rgw")).To(Equal(harness.Cmd{
			Name: "/opt/bin/rooket",
			Args: []string{"kubectl", "-n", "rook-ceph", "get", "pods", "-l", "app=rook-ceph-rgw"},
			Env:  []string{"ROOKET_NAME=rgw-go-squid"},
		}))
	})

	It("forwards a toolbox command's stdin when it has one", func() {
		Expect(cl.ToolboxCmd(nil, "rados", "ls").String()).
			To(Equal("/opt/bin/rooket kubectl -n rook-ceph exec deploy/rook-ceph-tools -- rados ls"))
		withInput := cl.ToolboxCmd([]byte("in"), "cat")
		Expect(withInput.String()).To(Equal("/opt/bin/rooket kubectl -n rook-ceph exec -i deploy/rook-ceph-tools -- cat"))
		Expect(withInput.Stdin).To(BeEquivalentTo("in"))
	})

	It("names the cluster of every rooket call through ROOKET_NAME", func() {
		Expect(cl.Env()).To(Equal([]string{"ROOKET_NAME=rgw-go-squid"}))
	})

	It("ends the cluster's name with RGW_GO_CLUSTER, as hack/rooket/lib.sh does", func() {
		GinkgoT().Setenv("RGW_GO_CLUSTER", "c16")
		Expect(cl.Env()).To(Equal([]string{"ROOKET_NAME=rgw-go-squid-c16"}))
	})
})
