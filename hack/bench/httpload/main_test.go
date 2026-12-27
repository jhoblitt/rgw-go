package main

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

// How httpload takes a gateway's answers is in main_integration_test.go,
// against a real radosgw and a real rgw-go.

var _ = Describe("httpload", func() {
	var stdout, stderr *bytes.Buffer

	BeforeEach(func() { stdout, stderr = &bytes.Buffer{}, &bytes.Buffer{} })

	It("counts a refused connection as an error", func(ctx SpecContext) {
		out := filepath.Join(GinkgoT().TempDir(), "noop-1.json")
		// Port 1 is outside the ephemeral range. A port that was free a moment ago
		// is not: another package's server can take it and receive this load.
		Expect(run(ctx, []string{"-url", "http://127.0.0.1:1/", "-threads", "1", "-duration", "1s", "-out", out}, stdout, stderr)).To(Equal(1))
		data, err := os.ReadFile(out)
		Expect(err).NotTo(HaveOccurred())
		var r Result
		Expect(json.Unmarshal(data, &r)).To(Succeed())
		Expect(r.Errors).To(BeNumerically(">", 0))
	})

	DescribeTable("refuses a bad command line with status 2",
		func(ctx SpecContext, args []string, want string) {
			Expect(run(ctx, args, stdout, stderr)).To(Equal(2))
			Expect(stderr.String()).To(ContainSubstring(want))
		},
		Entry("no url", []string{"-threads", "1", "-duration", "1s"}, "-url is required"),
		Entry("no threads", []string{"-url", "http://127.0.0.1:1/", "-threads", "0", "-duration", "1s"}, "-threads must be at least 1"),
		Entry("no duration", []string{"-url", "http://127.0.0.1:1/", "-threads", "1", "-duration", "0s"}, "-duration must be positive"),
		Entry("an unknown flag", []string{"-url", "http://127.0.0.1:1/", "-sign"}, "flag provided but not defined: -sign"),
	)
})
