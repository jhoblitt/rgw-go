//go:build integration

package op_test

import (
	"encoding/base64"
	"encoding/binary"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jhoblitt/rgw-go/internal/denc"
	"github.com/jhoblitt/rgw-go/internal/meta"
	"github.com/jhoblitt/rgw-go/internal/op"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephstate"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephtest"
)

// The specs of this file pin entries of docs/differences.md, "Object read
// differences", that no other spec pinned.
var _ = Describe("object reads, as docs/differences.md records them", cephtest.CheckCluster, func() {
	const (
		badKey    = "Requests specifying Server Side Encryption with Customer provided keys must provide an appropriate secret key."
		badKeyMD5 = "Requests specifying Server Side Encryption with Customer provided keys must provide an appropriate secret key md5."
	)
	var (
		f *objectReadFixture
		k meta.ObjKey
	)
	BeforeEach(func(ctx SpecContext) { f, k = newObjectReadSite(ctx), meta.ObjKey{Name: "k"} })
	storeSSEC := func() {
		GinkgoHelper()
		f.put("k", string(payload(1024)))
		f.editHead(k, func(o *cephstate.Object) {
			o.Xattrs[meta.AttrCryptMode] = []byte("SSE-C-AES256")
			o.Xattrs[meta.AttrCryptKeyMD5] = sseCKeyMD5()
		})
	}

	// docs/differences.md, "SSE-C reads": GetObjectAttributes makes
	// GetObject's checks and answers the same 501, where a v20.2.4 radosgw
	// sets up no decryption and answers the attributes.
	DescribeTable("answer GetObjectAttributes of an SSE-C object whose key headers pass 501, on both releases",
		func(ctx SpecContext) {
			storeSSEC()
			o := &op.GetObjectAttributes{Requested: op.AttrETag | op.AttrObjectSize}
			o.Secure = true
			o.SSECAlgorithm = new("AES256")
			o.SSECKey = base64.StdEncoding.EncodeToString(sseCKey())
			o.SSECKeyMD5 = base64.StdEncoding.EncodeToString(sseCKeyMD5())
			Expect(op.Run(ctx, o, f.req("k"))).To(MatchError(op.ErrNotImplemented))
		},
		Entry("on Squid, which answers ?attributes as a GET", cephtest.On(denc.Squid)),
		Entry("on Tentacle, whose get_decrypt_filter reads no data", cephtest.On(denc.Tentacle)),
	)

	// docs/differences.md, "SSE-C key headers that are all '='": rgw-go's
	// fromBase64 decodes them to no bytes, where radosgw's from_base64 reads
	// before the start of its input.
	DescribeTable("answer an SSE-C key or key-MD5 header of '=' alone 400 InvalidArgument, its length being neither size",
		func(ctx SpecContext, key, keyMD5, msg string) {
			storeSSEC()
			_, _, err := f.get(ctx, "k", func(o *op.GetObject) {
				o.Secure, o.SSECAlgorithm, o.SSECKey, o.SSECKeyMD5 = true, new("AES256"), key, keyMD5
			})
			Expect(err).To(MatchError(op.ErrInvalidArgument))
			Expect(op.AsError(err).Message).To(Equal(msg))
		},
		Entry("a key of one '='", "=", base64.StdEncoding.EncodeToString(sseCKeyMD5()), badKey),
		Entry("a key of four '='", "====", base64.StdEncoding.EncodeToString(sseCKeyMD5()), badKey),
		Entry("a key-MD5 of four '='", base64.StdEncoding.EncodeToString(sseCKey()), "====", badKeyMD5),
	)

	// docs/differences.md, "Conditionals use the object's mtime alone":
	// Tentacle compares the dates with the later of the mtime and
	// user.rgw.rgw-internal-mtime; rgw-go reads no such attr.
	Describe("on Tentacle, an object whose user.rgw.rgw-internal-mtime is an hour past its mtime", cephtest.On(denc.Tentacle), func() {
		// between is half an hour past the object's mtime.
		var between string
		BeforeEach(func() {
			between = smallMtime().Add(30 * time.Minute).Format(time.RFC1123)
			f.put("k", string(payload(1024)))
			// a ceph::real_time as utime_t encodes it: u32 seconds, u32 nanoseconds
			v := binary.LittleEndian.AppendUint32(nil, uint32(smallMtime().Add(time.Hour).Unix())) //nolint:gosec // in 2026
			f.setXattr(k, meta.AttrPrefix+"rgw-internal-mtime", binary.LittleEndian.AppendUint32(v, 0))
		})
		It("answers 304 to an If-Modified-Since between the two, where Tentacle serves it", func(ctx SpecContext) {
			_, _, err := f.get(ctx, "k", func(o *op.GetObject) { o.IfModifiedSince = between })
			Expect(err).To(MatchError(op.ErrNotModified))
		})
		It("serves an If-Unmodified-Since between the two, where Tentacle answers 412", func(ctx SpecContext) {
			_, _, err := f.get(ctx, "k", func(o *op.GetObject) { o.IfUnmodifiedSince = between })
			Expect(err).NotTo(HaveOccurred())
		})
	})
})
