package main

import (
	"bytes"
	"compress/flate"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"path/filepath"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

const (
	benchKey    = "BENCH0000000000000AK"
	benchSecret = "bench-secret-0123456789abcdefghijklmnopqrstuv"
)

// What s3send sends a gateway, and how it takes the answers, is in
// main_integration_test.go, against a real radosgw and a real rgw-go.

var _ = Describe("s3send", func() {
	DescribeTable("writes bytes deflate shrinks to about half with -compressible, and bytes it does not shrink otherwise",
		func(compressible bool, least, most float64) {
			body := payload(1<<20, compressible)
			Expect(body).To(HaveLen(1 << 20))
			var packed bytes.Buffer
			zw, err := flate.NewWriter(&packed, flate.DefaultCompression)
			Expect(err).NotTo(HaveOccurred())
			Expect(zw.Write(body)).Error().NotTo(HaveOccurred())
			Expect(zw.Close()).To(Succeed())
			Expect(float64(packed.Len()) / float64(len(body))).To(And(BeNumerically(">", least), BeNumerically("<", most)))
		},
		Entry("-compressible", true, 0.4, 0.6), Entry("otherwise", false, 0.99, 1.01),
	)

	It("names an abort that ran out of its own bound for that bound", func() {
		Expect(kind(&abortError{err: errors.New("500 InternalError"), abort: context.DeadlineExceeded})).
			To(Equal("500 InternalError, and its abort: no answer within the abort's own 30s"))
	})

	It("puts no watch on a request at all with -request-timeout 0", func() {
		Expect(watched(http.DefaultTransport, 0)).To(BeIdenticalTo(http.DefaultTransport))
	})

	It("counts a refused connection as an error", func(ctx SpecContext) {
		GinkgoT().Setenv("AWS_SECRET_ACCESS_KEY", benchSecret)
		out := filepath.Join(GinkgoT().TempDir(), "result.json")
		var stdout, stderr bytes.Buffer
		// Port 1 is outside the ephemeral range. A port that was free a moment ago
		// is not: another package's server can take it and receive this load.
		Expect(run(ctx, []string{
			"-endpoint", "http://127.0.0.1:1", "-key", benchKey, "-bucket", "b", "-objects", "2", "-size", "10", "-out", out,
		}, &stdout, &stderr)).To(Equal(1))
		data, err := os.ReadFile(out)
		Expect(err).NotTo(HaveOccurred())
		var r Result
		Expect(json.Unmarshal(data, &r)).To(Succeed())
		Expect([]any{r.Objects, r.Errors}).To(Equal([]any{int64(0), int64(2)}))
		Expect(stderr.String()).To(ContainSubstring("connection refused ×2"))
	})

	DescribeTable("refuses a bad command line with status 2",
		func(ctx SpecContext, env string, a []string, want string) {
			GinkgoT().Setenv("AWS_SECRET_ACCESS_KEY", env)
			var stdout, stderr bytes.Buffer
			Expect(run(ctx, a, &stdout, &stderr)).To(Equal(2))
			Expect(stderr.String()).To(ContainSubstring(want))
		},
		Entry("no endpoint", benchSecret, []string{"-key", "k", "-bucket", "b"}, "-endpoint is required"),
		Entry("no bucket", benchSecret, []string{"-endpoint", "http://127.0.0.1:1", "-key", "k"}, "-bucket is required"),
		Entry("no key", benchSecret, []string{"-endpoint", "http://127.0.0.1:1", "-bucket", "b"}, "-key is required"),
		Entry("no secret in the environment", "", []string{"-endpoint", "http://127.0.0.1:1", "-key", "k", "-bucket", "b"},
			"AWS_SECRET_ACCESS_KEY is not set"),
		Entry("an unknown op", benchSecret, []string{"-endpoint", "http://127.0.0.1:1", "-key", "k", "-bucket", "b", "-op", "get"},
			`-op is "get", not put or versioning`),
		Entry("no threads", benchSecret, []string{"-endpoint", "http://127.0.0.1:1", "-key", "k", "-bucket", "b", "-threads", "0"},
			"-threads must be at least 1"),
		Entry("no objects", benchSecret, []string{"-endpoint", "http://127.0.0.1:1", "-key", "k", "-bucket", "b", "-objects", "0"},
			"-objects must be at least 1"),
		Entry("an empty object", benchSecret, []string{"-endpoint", "http://127.0.0.1:1", "-key", "k", "-bucket", "b", "-size", "0"},
			"-size must be from 1 to 1073741824"),
		Entry("an object past a gibibyte", benchSecret,
			[]string{"-endpoint", "http://127.0.0.1:1", "-key", "k", "-bucket", "b", "-size", "1073741825"}, "-size must be from 1 to 1073741824"),
		Entry("a negative block", benchSecret, []string{"-endpoint", "http://127.0.0.1:1", "-key", "k", "-bucket", "b", "-block", "-1"},
			"-block must not be negative"),
		Entry("a negative duration", benchSecret, []string{"-endpoint", "http://127.0.0.1:1", "-key", "k", "-bucket", "b", "-duration", "-1s"},
			"-duration must not be negative"),
		Entry("a negative request timeout", benchSecret,
			[]string{"-endpoint", "http://127.0.0.1:1", "-key", "k", "-bucket", "b", "-request-timeout", "-1s"}, "-request-timeout must not be negative"),
		Entry("a checksum algorithm it does not send", benchSecret,
			[]string{"-endpoint", "http://127.0.0.1:1", "-key", "k", "-bucket", "b", "-checksum", "sha256"}, `-checksum is "sha256", not crc32`),
		Entry("a checksum on a multipart upload, which would need the algorithm on every part", benchSecret,
			[]string{"-endpoint", "http://127.0.0.1:1", "-key", "k", "-bucket", "b", "-size", "20", "-block", "8", "-checksum", "crc32"},
			"-checksum applies to whole-object PUTs only"),
		Entry("an unknown flag", benchSecret, []string{"-endpoint", "http://127.0.0.1:1", "-sign"}, "flag provided but not defined: -sign"),
	)
})
