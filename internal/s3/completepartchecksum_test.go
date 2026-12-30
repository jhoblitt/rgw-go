//go:build integration

package s3_test

import (
	"net/http"
	"strings"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jhoblitt/rgw-go/internal/denc"
	"github.com/jhoblitt/rgw-go/internal/op"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephtest"
)

// The checksum of a part of "x" that no spec uploads, well formed for each
// algorithm.
const (
	otherCRC32     = "AAAAAA=="
	otherCRC64NVME = "AAAAAAAAAAA="
	otherSHA256    = "AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA="
)

// What Amazon S3 answers to a part's checksum element, as its evaluation suite
// records it
// (https://github.com/aws/aws-emulator-evaluation-suite/tree/8105249defdbe2bc58a38aabfe5ac240df3eb4e3/wire/s3).
const (
	msgPartNotFound = "One or more of the specified parts could not be found.  The part may not have been uploaded, " +
		"or the specified entity tag may not match the part&apos;s entity tag."
	msgBadPartChecksum = "Invalid Base64 or multiple checksums present in request"
)

// helloCompletion is a completion of an upload whose one part is "hello", elements
// following the part's ETag.
func helloCompletion(elements string) string {
	return `<CompleteMultipartUpload xmlns="http://s3.amazonaws.com/doc/2006-03-01/">` + helloPartNumbered("1", elements) + `</CompleteMultipartUpload>`
}

// helloPartNumbered is the Part element of such a part under the number num.
func helloPartNumbered(num, elements string) string {
	return `<Part><PartNumber>` + num + `</PartNumber><ETag>"` + md5Hex("hello") + `"</ETag>` + elements + `</Part>`
}

// The headers that begin an upload of each kind of checksum.
var (
	sha256Composite = []string{"X-Amz-Checksum-Algorithm", "SHA256"}
	crc32Full       = []string{"X-Amz-Checksum-Algorithm", "CRC32", "X-Amz-Checksum-Type", "FULL_OBJECT"}
	crc64Full       = []string{"X-Amz-Checksum-Algorithm", "CRC64NVME"}
)

// sentCRC32 is the header that sends "hello" with its checksum.
var sentCRC32 = []string{"X-Amz-Checksum-Crc32", helloCRC32}

var _ = Describe("a part's checksum element in a CompleteMultipartUpload", cephtest.CheckCluster, func() {
	// begun is a world whose upload of k, begun with create's headers, holds
	// "hello" as part 1, sent with part's headers.
	begun := func(ctx SpecContext, rel denc.Release, create []string, part ...string) (*writeWorld, string) {
		GinkgoHelper()
		w := newWriteWorld(ctx, rel)
		id := w.initUpload(w.alice, "/plain/k", create...)
		rec := w.send(w.alice, http.MethodPut, "/plain/k?uploadId="+id+"&partNumber=1", "hello", part...)
		Expect(rec.Code).To(Equal(200), rec.Body.String())
		return w, id
	}
	complete := func(w *writeWorld, id, doc string) (int, string) {
		rec := w.send(w.alice, http.MethodPost, "/plain/k?uploadId="+id, doc)
		return rec.Code, rec.Body.String()
	}

	DescribeTable("is refused as Amazon S3 refuses it on an upload with a checksum type, the upload kept and nothing completed", cephtest.On(denc.Tentacle),
		func(ctx SpecContext, create []string, elements, code, message string) {
			w, id := begun(ctx, denc.Tentacle, create)
			status, body := complete(w, id, helloCompletion(elements))
			Expect(status).To(Equal(400), body)
			Expect(body).To(ContainSubstring("<Code>" + code + "</Code>"))
			Expect(strings.ReplaceAll(body, "&#39;", "&apos;")).To(ContainSubstring("<Message>" + message + "</Message>"))
			expectNotCompleted(ctx, w, id, denc.Tentacle)
			status, body = complete(w, id, helloCompletion(""))
			Expect(status).To(Equal(200), "the upload completes after the refusal: %s", body)
		},
		Entry("another value, on a COMPOSITE upload", sha256Composite, "<ChecksumSHA256>"+otherSHA256+"</ChecksumSHA256>", "InvalidPart", msgPartNotFound),
		Entry("another value, on a FULL_OBJECT upload", crc32Full, "<ChecksumCRC32>"+otherCRC32+"</ChecksumCRC32>", "InvalidPart", msgPartNotFound),
		Entry("another value, on a CRC64NVME upload", crc64Full, "<ChecksumCRC64NVME>"+otherCRC64NVME+"</ChecksumCRC64NVME>", "InvalidPart", msgPartNotFound),
		Entry("another algorithm's value of the same bytes", sha256Composite, "<ChecksumCRC32>"+helloCRC32+"</ChecksumCRC32>",
			"BadDigest", "The crc32 you specified for part 1 did not match what we received."),
		Entry("an algorithm's that no gateway computes", crc32Full, "<ChecksumMD5>XUFAKrxLKna5cZ2REBfFkg==</ChecksumMD5>",
			"BadDigest", "The md5 you specified for part 1 did not match what we received."),
		Entry("a value that is not base64", crc32Full, "<ChecksumCRC32>!!!!!!!!</ChecksumCRC32>", "InvalidArgument", msgBadPartChecksum),
		Entry("base64 of too few bytes", crc32Full, "<ChecksumCRC32>AAAA</ChecksumCRC32>", "InvalidArgument", msgBadPartChecksum),
		Entry("another algorithm's of too few bytes", crc32Full, "<ChecksumSHA256>AAAA</ChecksumSHA256>", "InvalidArgument", msgBadPartChecksum),
		Entry("the part's own value beside another algorithm's", crc32Full,
			"<ChecksumCRC32>"+helloCRC32+"</ChecksumCRC32><ChecksumSHA256>"+helloSHA256+"</ChecksumSHA256>", "InvalidArgument", msgBadPartChecksum),
		Entry("the part's own value twice", crc32Full,
			"<ChecksumCRC32>"+helloCRC32+"</ChecksumCRC32><ChecksumCRC32>"+helloCRC32+"</ChecksumCRC32>", "InvalidArgument", msgBadPartChecksum),
		Entry("the part's own value between spaces", crc32Full, "<ChecksumCRC32> "+helloCRC32+" </ChecksumCRC32>", "InvalidArgument", msgBadPartChecksum),
	)

	DescribeTable("is taken on an upload with a checksum type", cephtest.On(denc.Tentacle),
		func(ctx SpecContext, create []string, doc string) {
			w, id := begun(ctx, denc.Tentacle, create)
			status, body := complete(w, id, doc)
			Expect(status).To(Equal(200), body)
			Expect(w.stat(ctx, "k").Exists).To(BeTrue())
		},
		Entry("the part's value, COMPOSITE", sha256Composite, helloCompletion("<ChecksumSHA256>"+helloSHA256+"</ChecksumSHA256>")),
		Entry("the part's value, FULL_OBJECT", crc32Full, helloCompletion("<ChecksumCRC32>"+helloCRC32+"</ChecksumCRC32>")),
		Entry("the part's value, CRC64NVME", crc64Full, helloCompletion("<ChecksumCRC64NVME>"+helloCRC64NVME+"</ChecksumCRC64NVME>")),
		Entry("none, on a COMPOSITE upload, where Amazon S3 asks for one", sha256Composite, helloCompletion("")),
		Entry("an empty one, which the AWS CRT sends for a part whose checksum it does not know", sha256Composite, helloCompletion("<ChecksumSHA256></ChecksumSHA256>")),
		Entry("the part's value beside another algorithm's empty one", crc32Full, helloCompletion("<ChecksumCRC32>"+helloCRC32+"</ChecksumCRC32><ChecksumSHA256/>")),
		Entry("a name in another case, no element of S3's, read past like any other", crc32Full, helloCompletion("<ChecksumCrc32>"+otherCRC32+"</ChecksumCrc32>")),
		Entry("the last Part's of a repeated number, whose ETag is kept, right after a wrong one", crc32Full,
			"<CompleteMultipartUpload>"+helloPartNumbered("1", "<ChecksumCRC32>"+otherCRC32+"</ChecksumCRC32>")+
				helloPartNumbered("1", "<ChecksumCRC32>"+helloCRC32+"</ChecksumCRC32>")+"</CompleteMultipartUpload>"),
		Entry("none in the last Part of a repeated number, after a wrong one", crc32Full,
			"<CompleteMultipartUpload>"+helloPartNumbered("1", "<ChecksumCRC32>"+otherCRC32+"</ChecksumCRC32>")+helloPartNumbered("1", "")+"</CompleteMultipartUpload>"),
	)

	It("is the last Part's of a repeated number, refused where it is wrong and an earlier Part's right", cephtest.On(denc.Tentacle), func(ctx SpecContext) {
		w, id := begun(ctx, denc.Tentacle, crc32Full)
		status, body := complete(w, id, "<CompleteMultipartUpload>"+helloPartNumbered("1", "<ChecksumCRC32>"+helloCRC32+"</ChecksumCRC32>")+
			helloPartNumbered("1", "<ChecksumCRC32>"+otherCRC32+"</ChecksumCRC32>")+"</CompleteMultipartUpload>")
		Expect(status).To(Equal(400), body)
		Expect(body).To(ContainSubstring("<Code>InvalidPart</Code>"))
		expectNotCompleted(ctx, w, id, denc.Tentacle)
	})

	DescribeTable("is held to what the part was sent with on an upload without a checksum type", cephtest.On(denc.Tentacle),
		func(ctx SpecContext, part []string, elements string, want *op.Error) {
			w, id := begun(ctx, denc.Tentacle, nil, part...)
			status, body := complete(w, id, helloCompletion(elements))
			if want != nil {
				Expect(status).To(Equal(want.Status), body)
				Expect(body).To(ContainSubstring("<Code>" + want.Code + "</Code>"))
				expectNotCompleted(ctx, w, id, denc.Tentacle)
				status, body = complete(w, id, helloCompletion(""))
			}
			Expect(status).To(Equal(200), body)
		},
		Entry("the part's value", sentCRC32, "<ChecksumCRC32>"+helloCRC32+"</ChecksumCRC32>", nil),
		Entry("another value", sentCRC32, "<ChecksumCRC32>"+otherCRC32+"</ChecksumCRC32>", op.ErrInvalidPart),
		Entry("another algorithm's value of the same bytes", sentCRC32, "<ChecksumSHA256>"+helloSHA256+"</ChecksumSHA256>", op.ErrInvalidPart),
		Entry("a value that is not base64", sentCRC32, "<ChecksumCRC32>!!</ChecksumCRC32>", op.ErrInvalidArgument),
		Entry("the part's value beside another algorithm's", sentCRC32,
			"<ChecksumCRC32>"+helloCRC32+"</ChecksumCRC32><ChecksumSHA256>"+helloSHA256+"</ChecksumSHA256>", op.ErrInvalidArgument),
		Entry("none", sentCRC32, "", nil),
		Entry("an empty one, as the AWS CRT sends", sentCRC32, "<ChecksumCRC32/>", nil),
		Entry("the right value of a part sent with none", nil, "<ChecksumCRC32>"+helloCRC32+"</ChecksumCRC32>", op.ErrInvalidPart),
		Entry("an empty one, of a part sent with none", nil, "<ChecksumCRC32></ChecksumCRC32>", nil),
	)

	DescribeTable("is not compared on Squid, whose part records hold no checksum", cephtest.On(denc.Squid),
		func(ctx SpecContext, elements string) {
			w, id := begun(ctx, denc.Squid, crc32Full, sentCRC32...)
			status, body := complete(w, id, helloCompletion(elements))
			Expect(status).To(Equal(200), body)
		},
		Entry("another value", "<ChecksumCRC32>"+otherCRC32+"</ChecksumCRC32>"),
		Entry("a value that is not base64, of two algorithms", "<ChecksumCRC32>!!</ChecksumCRC32><ChecksumSHA1>x</ChecksumSHA1>"),
	)

	DescribeTable("leaves the completion's own checksum header as it was", cephtest.On(denc.Tentacle),
		func(ctx SpecContext, header, element string, want *op.Error) {
			w, id := begun(ctx, denc.Tentacle, crc32Full)
			rec := w.send(w.alice, http.MethodPost, "/plain/k?uploadId="+id, helloCompletion("<ChecksumCRC32>"+element+"</ChecksumCRC32>"), "X-Amz-Checksum-Crc32", header)
			if want == nil {
				Expect(rec.Code).To(Equal(200), rec.Body.String())
				return
			}
			Expect(rec.Code).To(Equal(want.Status), rec.Body.String())
			Expect(rec.Body.String()).To(ContainSubstring("<Code>" + want.Code + "</Code>"))
			expectNotCompleted(ctx, w, id, denc.Tentacle)
		},
		Entry("both right", helloCRC32, helloCRC32, nil),
		Entry("the header wrong, the element right", otherCRC32, helloCRC32, op.ErrBadDigest),
		Entry("the header right, the element wrong", helloCRC32, otherCRC32, op.ErrInvalidPart),
	)
})
