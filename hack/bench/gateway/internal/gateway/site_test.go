package gateway_test

import (
	"os"
	"path/filepath"
	"slices"
	"strings"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jhoblitt/rgw-go/hack/bench/gateway/internal/gateway"
	"github.com/jhoblitt/rgw-go/hack/internal/harness"
)

// answered is a file of testdata, which has what a cluster answered.
func answered(name string) string {
	GinkgoHelper()
	data, err := os.ReadFile(filepath.Join("testdata", name))
	Expect(err).NotTo(HaveOccurred())
	return string(data)
}

var _ = Describe("what the lookup of a bucket says", func() {
	for _, release := range []string{"squid", "tentacle"} {
		Context("on "+release, func() {
			It("is the exit status on the script's last line", func() {
				Expect(gateway.ReadLookup("bench-small", []byte(answered(release+"-lookup-there.txt")))).To(BeTrue())
				Expect(gateway.ReadLookup("bench-small", []byte(answered(release+"-lookup-missing.txt")))).To(BeFalse())
			})

			It("is an error when radosgw-admin failed otherwise, with its message", func() {
				_, err := gateway.ReadLookup("bench-small", []byte(answered(release+"-lookup-failed.txt")))
				Expect(err).To(MatchError(MatchRegexp(`radosgw-admin bucket stats --bucket bench-small exited \d+: .+`)))
			})

			It("is an error when the output does not end in the status", func() {
				out := answered(release + "-lookup-missing.txt")
				status := strings.LastIndex(out, "radosgw-admin-status=")
				Expect(status).To(BeNumerically(">", 0))
				for _, torn := range []string{"", out[:status], out[:status+len("radosgw-admin-status=")], out + out[:status]} {
					exists, err := gateway.ReadLookup("bench-small", []byte(torn))
					Expect(err).To(MatchError(ContainSubstring("radosgw-admin bucket stats --bucket bench-small ended in no exit status")), "%q", torn)
					Expect(exists).To(BeFalse())
				}
			})
		})
	}
})

var _ = Describe("the radosgw's pod", func() {
	var (
		rgw        harness.Radosgw
		ips, names string // of every pod of the namespace
		ip, name   string
	)

	BeforeEach(func() {
		rgw = harness.Radosgw{Metadata: map[string]string{"frontend_config#0": "beast port=80 tcp_nodelay=1"}, Raw: "{raw}"}
		ips, names = answered("squid-pod-ips.txt"), answered("squid-pod-names.txt")
		i := slices.IndexFunc(strings.Fields(names), func(n string) bool { return strings.HasPrefix(n, "rook-ceph-rgw-") })
		Expect(i).To(BeNumerically(">=", 0))
		ip, name = strings.Fields(ips)[i], strings.Fields(names)[i]
	})

	It("gives the radosgw's endpoint, with the port its frontends name", func() {
		Expect(gateway.RadosgwEndpoint(ip, rgw)).To(Equal("http://" + ip + ":80"))
		Expect(gateway.RadosgwPod(name)).To(Equal(name))
		Expect(gateway.RadosgwPID(name, "4321\n")).To(Equal("4321"))
	})

	It("is refused when there are several, or none", func() {
		_, err := gateway.RadosgwEndpoint(ips, rgw)
		Expect(err).To(MatchError("want one radosgw pod IP, have '" + ips + "'"))
		_, err = gateway.RadosgwPod(names)
		Expect(err).To(MatchError("want one radosgw pod, have '" + names + "'"))
		_, err = gateway.RadosgwPod("")
		Expect(err).To(MatchError("want one radosgw pod, have ''"))
	})

	It("is refused when it names no port, or runs no single radosgw", func() {
		_, err := gateway.RadosgwEndpoint(ip, harness.Radosgw{Raw: "{raw}"})
		Expect(err).To(MatchError("no port in the radosgw's frontend config: {raw}"))
		_, err = gateway.RadosgwPID(name, "12\n34\n")
		Expect(err).To(MatchError("pod " + name + " runs no single process named radosgw: pids '12 34'"))
	})
})
