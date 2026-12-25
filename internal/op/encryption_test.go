package op_test

import (
	"encoding/base64"
	"net/http"
	"runtime"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jhoblitt/rgw-go/internal/op"
	"github.com/jhoblitt/rgw-go/internal/sse"
)

// secureTransport is a Secure for a request over TLS.
func secureTransport(*op.Request) bool { return true }

// requestTo is a PUT into a bucket whose stored default is stored, nil for
// none. It has no zone, so a rule that asks for the release panics.
func requestTo(stored []byte) *op.Request {
	r := newWriteUsers().req(http.MethodPut, "plain", "k")
	r.BucketRec = &op.BucketRecord{Attrs: map[string][]byte{}}
	if stored != nil {
		r.BucketRec.Attrs[op.AttrBucketEncryption] = stored
	}
	return r
}

// defaultRule is a bucket's stored default of one algorithm, key and bucket key.
func defaultRule(algorithm, keyID string, bucketKey bool) []byte {
	return encryptionAttr(sse.BucketEncryptionConfig{Rule: &sse.ServerSideEncryptionConfiguration{
		Apply:            sse.ApplyServerSideEncryptionByDefault{SSEAlgorithm: algorithm, KMSMasterKeyID: keyID},
		BucketKeyEnabled: bucketKey,
	}})
}

// The answers of the writes that use it, over each name, default, transport
// and release, are internal/s3's askedencryption_test.go.
var _ = Describe("EncryptionDefaults", func() {
	DescribeTable("reads what a write is encrypted with from the names that ask and the bucket's default, and gives the policy what radosgw's map holds",
		func(stored []byte, asked map[string]string, want op.Encryption, attrs map[string]string) {
			enc, err := op.EncryptionDefaults(requestTo(stored), asked)
			Expect(err).NotTo(HaveOccurred())
			Expect(op.Encryption{Algorithm: enc.Algorithm, KeyID: enc.KeyID, BucketKeyEnabled: enc.BucketKeyEnabled, Context: enc.Context}).To(Equal(want))
			Expect(enc.CryptAttrs(asked)).To(Equal(attrs))
		},
		Entry("neither", nil, nil, op.Encryption{}, nil),
		Entry("the request's, its bucket key in either case", nil,
			map[string]string{op.EncryptionName: "aws:kms", op.EncryptionKeyIDName: "k", op.EncryptionBucketKeyName: "True", op.EncryptionContextName: "e30="},
			op.Encryption{Algorithm: "aws:kms", KeyID: "k", BucketKeyEnabled: true, Context: "e30="},
			map[string]string{op.EncryptionName: "aws:kms", op.EncryptionKeyIDName: "k", op.EncryptionBucketKeyName: "True", op.EncryptionContextName: "e30="}),
		Entry("the default's", defaultRule("aws:kms", "kid", true), nil,
			op.Encryption{Algorithm: "aws:kms", KeyID: "kid", BucketKeyEnabled: true},
			map[string]string{op.EncryptionName: "aws:kms", op.EncryptionKeyIDName: "kid", op.EncryptionBucketKeyName: "true"}),
		Entry("the request's algorithm, with nothing of the default's", defaultRule("aws:kms", "kid", true),
			map[string]string{op.EncryptionName: "aws:kms"}, op.Encryption{Algorithm: "aws:kms"}, map[string]string{op.EncryptionName: "aws:kms"}),
		Entry("the default's, beside a request's name that means nothing", defaultRule("AES256", "", false),
			map[string]string{op.EncryptionName + "-other": "v"}, op.Encryption{Algorithm: "AES256"},
			map[string]string{op.EncryptionName + "-other": "v", op.EncryptionName: "AES256"}),
		Entry("aws:kms for a default of a key id alone, whose algorithm the policy does not see", defaultRule("", "kid", false), nil,
			op.Encryption{Algorithm: "aws:kms", KeyID: "kid"}, map[string]string{op.EncryptionKeyIDName: "kid"}),
		Entry("none for a default of a bucket key alone", defaultRule("", "", true), nil, op.Encryption{}, nil),
	)

	It("refuses by a default that does not decode the names radosgw judges after it, and not the pair it judges before", func() {
		r := requestTo([]byte{1})
		for _, c := range []struct {
			asked map[string]string
			names string
		}{
			{map[string]string{op.EncryptionKeyIDName: "k"}, "not valid without kms"},
			{map[string]string{op.EncryptionName: "AES256", op.EncryptionKeyIDName: "k"}, "got sse-kms attributes"},
			{map[string]string{op.EncryptionCustomerPrefix + "key": "a2V5"}, ""},
		} {
			enc, err := op.EncryptionDefaults(r, c.asked)
			if c.names == "" {
				Expect(err).NotTo(HaveOccurred())
				Expect(enc.RequestRefusal()).To(MatchError(op.ErrNotImplemented))
			} else {
				Expect(err).To(MatchError(ContainSubstring(c.names)))
			}
			Expect(enc.DefaultRefusal()).To(MatchError(ContainSubstring("can't decode bucket_encryption_conf")), "%v", c.asked)
		}
		enc, err := op.EncryptionDefaults(r, map[string]string{op.EncryptionCustomerPrefix + "key": "a2V5", op.EncryptionName: "AES256"})
		Expect(err).To(MatchError(ContainSubstring("can't do sse-c")))
		Expect(enc.DefaultRefusal()).To(Succeed())
	})

	// make_canonical_context calls itself once per level of the context's
	// nesting, on a stack of 512 KiB (docs/ceph-upstream-bugs.md).
	Describe("of a deeply nested context", func() {
		nested := func(open, inner, shut string, levels int) string {
			return strings.Repeat(open, levels) + inner + strings.Repeat(shut, levels)
		}
		refusal := func(r *op.Request, context string) error {
			GinkgoHelper()
			enc, err := op.EncryptionDefaults(r, map[string]string{
				op.EncryptionName: "aws:kms", op.EncryptionKeyIDName: "k", op.EncryptionContextName: base64.StdEncoding.EncodeToString([]byte(context)),
			})
			Expect(err).NotTo(HaveOccurred())
			return enc.Refusal(r, secureTransport)
		}

		DescribeTable("refuses it at any depth, on a stack that does not grow with it",
			func(context func(levels int) string, want error, msg string) {
				r := requestTo(nil)
				for _, levels := range []int{100, 2000, 9000, 200_000} {
					text := context(levels)
					var err error
					var before, after runtime.MemStats
					read, done := make(chan struct{}), make(chan struct{})
					runtime.ReadMemStats(&before)
					// A goroutine of its own starts on a small stack, and keeps
					// what it grew to until it ends.
					go func() {
						defer GinkgoRecover()
						err = refusal(r, text)
						close(read)
						<-done
					}()
					<-read
					runtime.ReadMemStats(&after)
					close(done)
					Expect(err).To(HaveOccurred())
					if levels <= 9000 {
						Expect(err).To(MatchError(want))
						Expect(err).To(MatchError(ContainSubstring(msg)))
					}
					Expect(int64(after.StackInuse)-int64(before.StackInuse)).To(BeNumerically("<", 256<<10), "%d levels", levels)
				}
			},
			Entry("of arrays", func(n int) string { return nested("[", "", "]", n) }, op.ErrInvalidRequest, "internal error adding defaults"),
			Entry("of arrays left open", func(n int) string { return nested("[", "", "", n) }, op.ErrInvalidRequest, "parse error"),
			Entry("of objects", func(n int) string { return nested(`{"a":`, `"b"`, "}", n) }, op.ErrInvalidArgument, "Failed to retrieve the actual key"),
			Entry("of objects around a number", func(n int) string { return nested(`{"a":`, "1", "}", n) }, op.ErrInvalidRequest, "can't make canonical"),
			Entry("of objects left open", func(n int) string { return nested(`{"a":`, "", "", n) }, op.ErrInvalidRequest, "parse error"),
		)

		It("costs no more than its length, however it is nested", func(_ SpecContext) {
			r := requestTo(nil)
			// The header is 16 KiB at most by default; these are 1 MiB and 4.
			// Work that grew with the square of the length would take hours.
			perByte := func(groups int) float64 {
				text := `{"a":[` + strings.TrimSuffix(strings.Repeat(nested("[", "", "]", 5000)+",", groups), ",") + `]}`
				var before, after runtime.MemStats
				runtime.ReadMemStats(&before)
				Expect(refusal(r, text)).To(MatchError(op.ErrInvalidArgument))
				runtime.ReadMemStats(&after)
				return float64(after.TotalAlloc-before.TotalAlloc) / float64(len(text))
			}
			small, large := perByte(100), perByte(400)
			Expect(large).To(BeNumerically("<", 2*small), "bytes allocated for each byte of the context")
		}, SpecTimeout(time.Minute))
	})

	It("keeps a default that does not decode from the error, which a caller answers before it authorizes, and out of the policy's keys", func() {
		for _, asked := range []map[string]string{nil, {op.EncryptionName: "AES256"}} {
			enc, err := op.EncryptionDefaults(requestTo([]byte{1}), asked)
			Expect(err).NotTo(HaveOccurred())
			Expect(enc.RequestRefusal()).To(Succeed())
			Expect(enc.DefaultRefusal()).To(MatchError(ContainSubstring("can't decode bucket_encryption_conf")))
			Expect(enc.CryptAttrs(asked)).To(Equal(asked))
		}
	})

	It("refuses from Refusal alone what the two refusals before it do, for a caller that made neither", func() {
		for stored, asked := range map[string]map[string]string{
			"":                                      {op.EncryptionCustomerPrefix + "key": "a2V5"},
			"\x01":                                  nil,
			string(defaultRule("AES256", "", true)): nil,
		} {
			var b []byte
			if stored != "" {
				b = []byte(stored)
			}
			r := requestTo(b)
			enc, err := op.EncryptionDefaults(r, asked)
			Expect(err).NotTo(HaveOccurred())
			first := enc.RequestRefusal()
			if first == nil {
				first = enc.DefaultRefusal()
			}
			Expect(first).To(HaveOccurred())
			Expect(enc.Refusal(r, secureTransport)).To(BeIdenticalTo(first))
		}
	})
})
