//go:build integration

package op_test

import (
	"bytes"
	"context"
	"crypto/md5" //nolint:gosec // a Content-MD5 is an MD5
	"encoding/base64"
	"net/http"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jhoblitt/rgw-go/internal/denc"
	"github.com/jhoblitt/rgw-go/internal/meta"
	"github.com/jhoblitt/rgw-go/internal/op"
	"github.com/jhoblitt/rgw-go/internal/op/opfakes"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephtest"
)

// radosgwCryptAttrs are the crypt attrs rgw_s3_prepare_encrypt gives the
// meta object of an upload a radosgw began with mode
// (https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_crypt.cc#L1045-L1315 at v20.2.4),
// SSE-C's naming sseCKey; for a mode it does not write, the mode alone.
func radosgwCryptAttrs(mode string) map[string][]byte {
	keySel := bytes.Repeat([]byte{9}, 32)
	attrs := map[string][]byte{meta.AttrCryptMode: []byte(mode)}
	switch mode {
	case "SSE-C-AES256":
		attrs[meta.AttrCryptKeyMD5] = sseCKeyMD5()
	case "SSE-KMS", "AES256":
		attrs[meta.AttrCryptKeyID] = []byte("kid")
		attrs[meta.AttrCryptPrefix+"keysel"] = keySel
		attrs[meta.AttrCryptPrefix+"context"] = []byte(`{"aws:s3:arn":"arn:aws:s3:::plain/k"}`)
	case "RGW-AUTO":
		attrs[meta.AttrCryptPrefix+"keysel"] = keySel
	}
	return attrs
}

// encryptedUpload starts alice's upload of key in plain as a radosgw stores
// one it began with mode (radosgwCryptAttrs), and returns its id.
func (f *writeFixture) encryptedUpload(ctx context.Context, key, mode string) string {
	GinkgoHelper()
	return f.encryptedUploadWith(ctx, key, mode, op.UploadChecksum{})
}

// encryptedUploadWith is encryptedUpload of an upload created with checksum
// uc, which the store keeps on Tentacle alone.
func (f *writeFixture) encryptedUploadWith(ctx context.Context, key, mode string, uc op.UploadChecksum) string {
	GinkgoHelper()
	attrs := radosgwCryptAttrs(mode)
	attrs[meta.AttrACL] = f.aliceACL
	up, err := f.store.CreateUpload(ctx, f.rec, meta.ObjKey{Name: key}, op.UploadParams{
		Owner: f.alice.Owner, OwnerName: "Alice", Placement: meta.PlacementRule{Name: "default-placement"}, Attrs: attrs, Checksum: uc,
	})
	Expect(err).NotTo(HaveOccurred())
	return up.ID
}

// undecodableDefault is the message of a refusal of a bucket's default
// encryption that does not decode.
const undecodableDefault = "Server side error - can't decode bucket_encryption_conf"

// namedEncryption is what a request whose encryption names hold asked asks
// for, as the handler gives it to an UploadPart.
func namedEncryption(asked map[string]string) *op.Encryption {
	GinkgoHelper()
	enc, err := op.EncryptionDefaults(&op.Request{BucketRec: &op.BucketRecord{}}, asked)
	Expect(err).NotTo(HaveOccurred())
	return &enc
}

var _ = Describe("UploadPart of an upload radosgw began encrypted", cephtest.CheckCluster, func() {
	key := func() string { return base64.StdEncoding.EncodeToString(sseCKey()) }
	keyMD5 := func() string { return base64.StdEncoding.EncodeToString(sseCKeyMD5()) }
	withKey := func(o *op.UploadPart) { o.SSECAlgorithm, o.SSECKey, o.SSECKeyMD5 = new("AES256"), key(), keyMD5() }
	otherKey := func(o *op.UploadPart) {
		k := bytes.Repeat([]byte{2}, 32)
		sum := md5.Sum(k) //nolint:gosec // SSE-C names its key by the key's MD5
		o.SSECAlgorithm = new("AES256")
		o.SSECKey, o.SSECKeyMD5 = base64.StdEncoding.EncodeToString(k), base64.StdEncoding.EncodeToString(sum[:])
	}
	const (
		badAlgorithm = "Requests specifying Server Side Encryption with Customer provided keys must provide a valid encryption algorithm."
		notAES256    = "The requested encryption algorithm is not valid, must be AES256."
		badKey       = "Requests specifying Server Side Encryption with Customer provided keys must provide an appropriate secret key."
		mismatch     = "The calculated MD5 hash of the key did not match the hash that was provided."
	)

	// partFor is alice's part 1 of upload id, copied from plain's src, or
	// else with a body the spec fails if it is read.
	partFor := func(f *writeFixture, id string, copied bool) *op.UploadPart {
		if copied {
			return f.copyPartOf(id, 1, "src", "")
		}
		o := f.partOf(id, 1, "")
		o.Body, o.Size = failingReader{}, 1
		return o
	}

	DescribeTable("refuses the part on both releases, uploaded or copied, before a byte of it is read or stored",
		func(ctx SpecContext, mode string, secure bool, set func(*op.UploadPart), want error, msg string) {
			for _, copied := range []bool{false, true} {
				f := newMPSite(ctx)
				f.put(ctx, "src", []byte("hello"))
				id := f.encryptedUpload(ctx, "k", mode)
				o := partFor(f, id, copied)
				o.Secure = secure
				if set != nil {
					set(o)
				}
				err := op.Run(ctx, o, f.req(http.MethodPut, "plain", "k"))
				Expect(err).To(MatchError(want), "copied %t", copied)
				Expect(messageOf(err)).To(Equal(msg), "copied %t", copied)
				Expect(f.parts(ctx, "k", id)).To(BeEmpty(), "copied %t", copied)
			}
		},
		Entry("SSE-C, the request naming no key, as radosgw refuses it", "SSE-C-AES256", true, nil, op.ErrInvalidArgument, badAlgorithm),
		Entry("SSE-C, the request naming another key than the upload's", "SSE-C-AES256", true, otherKey, op.ErrInvalidArgument, mismatch),
		Entry("SSE-C, the request naming the upload's key, with which radosgw encrypts and rgw-go cannot", "SSE-C-AES256", true, withKey, op.ErrNotImplemented, ""),
		Entry("SSE-C over plain HTTP, its key named, under rgw_crypt_require_ssl", "SSE-C-AES256", false, withKey, op.ErrInvalidRequest, ""),
		Entry("SSE-KMS, with no key server", "SSE-KMS", true, nil, op.ErrInvalidArgument, "Failed to retrieve the actual key, kms-keyid: kid"),
		Entry("SSE-KMS over plain HTTP, under rgw_crypt_require_ssl", "SSE-KMS", false, nil, op.ErrInvalidRequest, ""),
		Entry("SSE-S3, with no vault", "AES256", true, nil, op.ErrInvalidArgument, "Failed to retrieve the actual key"),
		Entry("RGW-AUTO over plain HTTP, with no default key: radosgw's -EIO, and no transport check", "RGW-AUTO", false, nil, op.ErrUnknown, ""),
		Entry("a GCM mode v20.2.5 adds, which rgw-go does not know, the request naming the key", "SSE-C-AES256-GCM", true, withKey, op.ErrNotImplemented, ""),
		Entry("a mode a NUL ends, which names no mode", "SSE-KMS\x00", true, nil, op.ErrNotImplemented, ""),
		Entry("a mode rgw-go does not know over plain HTTP, which no transport check answers first", "SSE-KMS-GCM", false, nil, op.ErrNotImplemented, ""),
	)

	// get_encrypt_filter runs rgw_s3_prepare_decrypt over the upload's attrs
	// with copy_source false, so the request's own algorithm header decides,
	// as beast files it: an absent one is EINVAL, and one sent empty is no
	// AES256, before the key headers are read.
	DescribeTable("takes the algorithm header of a part of an SSE-C upload as sent, on both releases, uploaded or copied",
		func(ctx SpecContext, algorithm *string, keyed bool, want error, msg string) {
			for _, copied := range []bool{false, true} {
				f := newMPSite(ctx)
				f.put(ctx, "src", []byte("hello"))
				id := f.encryptedUpload(ctx, "k", "SSE-C-AES256")
				o := partFor(f, id, copied)
				o.Secure, o.SSECAlgorithm = true, algorithm
				if keyed {
					o.SSECKey, o.SSECKeyMD5 = key(), keyMD5()
				}
				err := op.Run(ctx, o, f.req(http.MethodPut, "plain", "k"))
				Expect(err).To(MatchError(want), "copied %t", copied)
				Expect(messageOf(err)).To(Equal(msg), "copied %t", copied)
				Expect(f.parts(ctx, "k", id)).To(BeEmpty(), "copied %t", copied)
			}
		},
		Entry("absent, no key headers", nil, false, op.ErrInvalidArgument, badAlgorithm),
		Entry("absent, the key headers sent", nil, true, op.ErrInvalidArgument, badAlgorithm),
		Entry("sent empty, no key headers", new(""), false, op.ErrInvalidEncryptionAlgorithm, notAES256),
		Entry("sent empty, the key headers sent", new(""), true, op.ErrInvalidEncryptionAlgorithm, notAES256),
		Entry("AES128, the key headers sent", new("AES128"), true, op.ErrInvalidEncryptionAlgorithm, notAES256),
		Entry("AES256, no key headers", new("AES256"), false, op.ErrInvalidArgument, badKey),
		Entry("AES256, the key headers sent: radosgw encrypts, rgw-go cannot", new("AES256"), true, op.ErrNotImplemented, ""),
	)

	It("reads the algorithm header only for an SSE-C upload, so a part of an upload without a crypt mode is stored whatever it says", func(ctx SpecContext) {
		for name, algorithm := range map[string]*string{"absent": nil, "empty": new(""), "AES128": new("AES128")} {
			for _, copied := range []bool{false, true} {
				f := newMPSite(ctx)
				f.put(ctx, "src", []byte("hello"))
				id := f.initUpload(ctx, "k")
				o := f.partOf(id, 1, "hello")
				if copied {
					o = f.copyPartOf(id, 1, "src", "")
				}
				o.Secure, o.SSECAlgorithm = true, algorithm
				Expect(op.Run(ctx, o, f.req(http.MethodPut, "plain", "k"))).To(Succeed(), "copied %t, algorithm %s", copied, name)
				Expect(f.parts(ctx, "k", id)).To(HaveLen(1), "copied %t, algorithm %s", copied, name)
			}
		}
	})

	// Encryption is what the request's names ask for. radosgw stores a part
	// whatever algorithm it names, or sends empty, and rgw-go refuses it, for
	// an upload that stores no crypt mode: an upload that stores one answers by
	// its mode and the SSE-C headers as sent.
	DescribeTable("refuses a part of an upload without a crypt mode for the encryption the request names, on both releases, uploaded or copied",
		func(ctx SpecContext, mode string, asked map[string]string, want string) {
			for _, copied := range []bool{false, true} {
				f := newMPSite(ctx)
				f.put(ctx, "src", []byte("hello"))
				var id string
				if mode == "none" {
					id = f.initUpload(ctx, "k")
				} else {
					id = f.encryptedUpload(ctx, "k", mode)
				}
				o := partFor(f, id, copied)
				o.Secure, o.Encryption = true, namedEncryption(asked)
				err := op.Run(ctx, o, f.req(http.MethodPut, "plain", "k"))
				Expect(err).To(MatchError(op.ErrInvalidArgument), "copied %t", copied)
				Expect(messageOf(err)).To(Equal(want), "copied %t", copied)
				Expect(f.parts(ctx, "k", id)).To(BeEmpty(), "copied %t", copied)
			}
		},
		Entry("no value, for an upload with no mode attr", "none", map[string]string{op.EncryptionName: ""}, op.EncryptionAlgorithmMessage),
		Entry("no value, for an upload with an empty mode attr, which radosgw takes for none", "", map[string]string{op.EncryptionName: ""}, op.EncryptionAlgorithmMessage),
		Entry("aws:kms, for an upload with no mode attr", "none", map[string]string{op.EncryptionName: "aws:kms"}, op.EncryptionKeyIDMessage),
		Entry("aws:kms, for an upload with an empty mode attr", "", map[string]string{op.EncryptionName: "aws:kms"}, op.EncryptionKeyIDMessage),
	)

	DescribeTable("leaves a part of an upload with a crypt mode to that mode's own refusal, whatever Encryption says",
		func(ctx SpecContext, mode string, algorithm *string, want error, msg string) {
			for _, copied := range []bool{false, true} {
				f := newMPSite(ctx)
				f.put(ctx, "src", []byte("hello"))
				id := f.encryptedUpload(ctx, "k", mode)
				o := partFor(f, id, copied)
				o.Secure, o.SSECAlgorithm = true, algorithm
				o.Encryption = namedEncryption(map[string]string{op.EncryptionName: "ROT13"})
				err := op.Run(ctx, o, f.req(http.MethodPut, "plain", "k"))
				Expect(err).To(MatchError(want), "copied %t", copied)
				Expect(messageOf(err)).To(Equal(msg), "copied %t", copied)
				Expect(f.parts(ctx, "k", id)).To(BeEmpty(), "copied %t", copied)
			}
		},
		Entry("SSE-C, the algorithm sent empty: no AES256, the exception WP-29 keeps", "SSE-C-AES256", new(""), op.ErrInvalidEncryptionAlgorithm, notAES256),
		Entry("SSE-C, the algorithm not sent", "SSE-C-AES256", nil, op.ErrInvalidArgument, badAlgorithm),
		Entry("SSE-KMS", "SSE-KMS", new(""), op.ErrInvalidArgument, "Failed to retrieve the actual key, kms-keyid: kid"),
		Entry("SSE-S3", "AES256", new(""), op.ErrInvalidArgument, "Failed to retrieve the actual key"),
	)

	It("refuses SSE-S3 over plain HTTP as each release's radosgw does: Squid checks the transport, Tentacle does not", func(ctx SpecContext) {
		for _, copied := range []bool{false, true} {
			f := newMPSite(ctx)
			f.put(ctx, "src", []byte("hello"))
			id := f.encryptedUpload(ctx, "k", "AES256")
			want := map[denc.Release]error{denc.Squid: op.ErrInvalidRequest, denc.Tentacle: op.ErrInvalidArgument}[f.store.Release()]
			err := op.Run(ctx, partFor(f, id, copied), f.req(http.MethodPut, "plain", "k"))
			Expect(err).To(MatchError(want), "copied %t", copied)
			Expect(f.parts(ctx, "k", id)).To(BeEmpty(), "copied %t", copied)
		}
	})

	It("stores the part of an upload without a crypt mode, on both releases, uploaded or copied", func(ctx SpecContext) {
		for _, copied := range []bool{false, true} {
			f := newMPSite(ctx)
			f.put(ctx, "src", []byte("hello"))
			id := f.initUpload(ctx, "k")
			o := f.partOf(id, 1, "hello")
			if copied {
				o = f.copyPartOf(id, 1, "src", "")
			}
			Expect(op.Run(ctx, o, f.req(http.MethodPut, "plain", "k"))).To(Succeed(), "copied %t", copied)
			Expect(o.ETag).To(Equal(md5Hex([]byte("hello"))), "copied %t", copied)
			Expect(f.parts(ctx, "k", id)).To(HaveLen(1), "copied %t", copied)
		}
	})

	It("asks the store for nothing past the upload's read", func(ctx SpecContext) {
		for _, copied := range []bool{false, true} {
			f := newMPSite(ctx)
			f.put(ctx, "src", []byte("hello"))
			id := f.encryptedUpload(ctx, "k", "SSE-KMS")
			o := partFor(f, id, copied)
			o.Secure = true
			sent, uploads := f.written(), f.site().Site.Record(f.at(f.uploadOf("k", id)))
			Expect(op.Run(ctx, o, f.req(http.MethodPut, "plain", "k"))).To(MatchError(op.ErrInvalidArgument), "copied %t", copied)
			Expect(uploads.Ops()).To(HaveLen(1), "only the upload's read, copied %t", copied)
			Expect(sent.Ops()).To(BeEmpty(), "copied %t", copied)
		}
	})

	It("reads the upload first, so a missing one is NoSuchUpload", func(ctx SpecContext) {
		for _, copied := range []bool{false, true} {
			f := newMPSite(ctx)
			f.put(ctx, "src", []byte("hello"))
			Expect(op.Run(ctx, partFor(f, "2~nope", copied), f.req(http.MethodPut, "plain", "k"))).To(MatchError(op.ErrNoSuchUpload), "copied %t", copied)
		}
	})

	It("refuses before the part's checksum request is read, as get_encrypt_filter runs before the checksum Factory", func(ctx SpecContext) {
		f := newMPSite(ctx)
		id := f.encryptedUpload(ctx, "k", "RGW-AUTO")
		o := partFor(f, id, false)
		o.ChecksumField = checksumFields("x-amz-checksum-algorithm", "MD5")
		Expect(op.Run(ctx, o, f.req(http.MethodPut, "plain", "k"))).To(MatchError(op.ErrUnknown), "not the checksum's InvalidArgument")
	})

	Describe("copied", func() {
		var (
			f  *writeFixture
			id string
		)
		BeforeEach(func(ctx SpecContext) {
			f = newMPSite(ctx)
			f.put(ctx, "src", []byte("hello"))
			id = f.encryptedUpload(ctx, "k", "RGW-AUTO")
		})

		It("answers a missing source first, for an admin let through its refusal, as radosgw's unranged copy checks it before get_encrypt_filter", func(ctx SpecContext) {
			fake := &opfakes.FakeAuthorizer{}
			fake.VerifyObjectInReturns(op.ErrAccessDenied)
			f.env.Authz = fake
			r := f.req(http.MethodPut, "plain", "k")
			r.Identity.Admin = true
			Expect(op.Run(ctx, f.copyPartOf(id, 1, "missing", ""), r)).To(MatchError(op.ErrNoSuchKey))
		})
		It("refuses a source transitioned to a cloud tier first, as radosgw checks the source before get_encrypt_filter", func(ctx SpecContext) {
			f.put(ctx, "src", nil)
			f.tiered("src", meta.TierTypeCloudS3)
			Expect(op.Run(ctx, f.copyPartOf(id, 1, "src", ""), f.req(http.MethodPut, "plain", "k"))).To(MatchError(op.ErrInvalidObjectState))
		})
		It("refuses the part ahead of a range past the source, which radosgw meets only in its copy loop", func(ctx SpecContext) {
			Expect(op.Run(ctx, f.copyPartOf(id, 1, "src", "bytes=10-20"), f.req(http.MethodPut, "plain", "k"))).To(MatchError(op.ErrUnknown))
			Expect(f.parts(ctx, "k", id)).To(BeEmpty())
		})
		It("refuses the part ahead of a copy-source condition that fails", func(ctx SpecContext) {
			o := f.copyPartOf(id, 1, "src", "")
			o.IfMatch = new("other")
			Expect(op.Run(ctx, o, f.req(http.MethodPut, "plain", "k"))).To(MatchError(op.ErrUnknown))
			Expect(f.parts(ctx, "k", id)).To(BeEmpty())
		})
		It("checks the request's own SSE-C headers for an SSE-C upload, as get_encrypt_filter passes copy_source false", func(ctx SpecContext) {
			sseC := f.encryptedUpload(ctx, "j", "SSE-C-AES256")
			r := f.req(http.MethodPut, "plain", "j")
			o := f.copyPartOf(sseC, 1, "src", "")
			o.Secure = true
			withKey(o)
			Expect(op.Run(ctx, o, r)).To(MatchError(op.ErrNotImplemented))
			o = f.copyPartOf(sseC, 1, "src", "")
			o.Secure = true
			Expect(messageOf(op.Run(ctx, o, r))).To(Equal(badAlgorithm))
			Expect(f.parts(ctx, "j", sseC)).To(BeEmpty())
		})
	})

	It("keeps the upload's attrs out of the part's head, whose attrs are the request's", func(ctx SpecContext) {
		f := newMPSite(ctx)
		up, err := f.store.CreateUpload(ctx, f.rec, meta.ObjKey{Name: "k"}, op.UploadParams{
			Owner: f.alice.Owner, OwnerName: "Alice", Placement: meta.PlacementRule{Name: "default-placement"},
			Attrs: map[string][]byte{meta.AttrACL: encodedPolicy(publicReadOf(f.alice.Owner)), meta.AttrContentType: []byte("x\x00")},
		})
		Expect(err).NotTo(HaveOccurred())
		Expect(op.Run(ctx, f.partOf(up.ID, 1, "hello"), f.req(http.MethodPut, "plain", "k"))).To(Succeed())
		head := f.partHead("k", up.ID, 1).Xattrs
		Expect(head).To(HaveKeyWithValue(meta.AttrACL, f.aliceACL))
		Expect(head).NotTo(HaveKey(meta.AttrContentType))
	})
})

var _ = Describe("UploadPartCopy of a source radosgw encrypted", cephtest.CheckCluster, func() {
	// keyFor names sseCKey with SSE-C headers: the copy-source ones when
	// copySource, else the request's own.
	keyFor := func(copySource bool) func(*op.UploadPart) {
		return func(o *op.UploadPart) {
			k, m := base64.StdEncoding.EncodeToString(sseCKey()), base64.StdEncoding.EncodeToString(sseCKeyMD5())
			if copySource {
				o.CopySourceSSECAlgorithm, o.CopySourceSSECKey, o.CopySourceSSECKeyMD5 = new("AES256"), k, m
				return
			}
			o.SSECAlgorithm, o.SSECKey, o.SSECKeyMD5 = new("AES256"), k, m
		}
	}
	const (
		badAlgorithm = "Requests specifying Server Side Encryption with Customer provided keys must provide a valid encryption algorithm."
		notAES256    = "The requested encryption algorithm is not valid, must be AES256."
		badKey       = "Requests specifying Server Side Encryption with Customer provided keys must provide an appropriate secret key."
	)

	// copyFrom copies plain's enc, which holds hello under attrs, into part 1
	// of a new upload of k, over a secure transport unless set says
	// otherwise, and returns the parts the upload holds and the error.
	copyFrom := func(ctx context.Context, attrs map[string][]byte, rng string, set func(*op.UploadPart)) ([]op.Part, error) {
		GinkgoHelper()
		f := newMPSite(ctx)
		f.putAttrs(ctx, "enc", "hello", attrs)
		id := f.initUpload(ctx, "k")
		o := f.copyPartOf(id, 1, "enc", rng)
		o.Secure = true
		if set != nil {
			set(o)
		}
		err := op.Run(ctx, o, f.req(http.MethodPut, "plain", "k"))
		return f.parts(ctx, "k", id), err
	}

	DescribeTable("decides the source on both releases as radosgw's get_data does, copying nothing when it refuses",
		func(ctx SpecContext, attrs map[string][]byte, set func(*op.UploadPart), want error, msg string) {
			parts, err := copyFrom(ctx, attrs, "", set)
			Expect(err).To(MatchError(want))
			Expect(messageOf(err)).To(Equal(msg))
			Expect(parts).To(BeEmpty())
		},
		Entry("SSE-C, the request naming no key", radosgwCryptAttrs("SSE-C-AES256"), nil, op.ErrInvalidArgument, badAlgorithm),
		Entry("SSE-KMS, with no key server", radosgwCryptAttrs("SSE-KMS"), nil, op.ErrInvalidArgument, "Failed to retrieve the actual key, kms-keyid: kid"),
		Entry("SSE-KMS over plain HTTP, under rgw_crypt_require_ssl", radosgwCryptAttrs("SSE-KMS"), func(o *op.UploadPart) { o.Secure = false }, op.ErrInvalidRequest, ""),
		Entry("SSE-S3, with no vault", radosgwCryptAttrs("AES256"), nil, op.ErrInvalidArgument, "Failed to retrieve the actual key"),
		Entry("RGW-AUTO, with no default key: radosgw's -EIO", radosgwCryptAttrs("RGW-AUTO"), nil, op.ErrUnknown, ""),
		Entry("a GCM mode v20.2.5 adds, whose stored bytes an older radosgw copies", radosgwCryptAttrs("AES256-GCM"), nil, op.ErrNotImplemented, ""),
	)

	DescribeTable("takes an SSE-C source's key from the copy-source headers on Tentacle and the request's own on Squid, and answers it 501",
		func(ctx SpecContext, copySource bool, want error) {
			parts, err := copyFrom(ctx, radosgwCryptAttrs("SSE-C-AES256"), "", keyFor(copySource))
			Expect(err).To(MatchError(want))
			Expect(parts).To(BeEmpty())
		},
		Entry("Squid, the request's own headers naming it", cephtest.On(denc.Squid), false, op.ErrNotImplemented),
		Entry("Squid, which reads no copy-source header", cephtest.On(denc.Squid), true, op.ErrInvalidArgument),
		Entry("Tentacle, the copy-source headers naming it", cephtest.On(denc.Tentacle), true, op.ErrNotImplemented),
		Entry("Tentacle, which reads not the request's own", cephtest.On(denc.Tentacle), false, op.ErrInvalidArgument),
	)

	// get_data's get_decrypt_filter passes copy_source true on Tentacle, so
	// its copy-source algorithm header decides as beast files it, and the
	// request's own is not read; on Squid the request's own decides and the
	// copy-source one is not read.
	DescribeTable("takes an SSE-C source's algorithm header as sent, from the header the release reads",
		func(ctx SpecContext, set func(*op.UploadPart), want error, msg string) {
			parts, err := copyFrom(ctx, radosgwCryptAttrs("SSE-C-AES256"), "", set)
			Expect(err).To(MatchError(want))
			Expect(messageOf(err)).To(Equal(msg))
			Expect(parts).To(BeEmpty())
		},
		Entry("Squid, the request's own sent empty", cephtest.On(denc.Squid),
			func(o *op.UploadPart) { o.SSECAlgorithm = new("") }, op.ErrInvalidEncryptionAlgorithm, notAES256),
		Entry("Squid, the request's own AES256 with its key, the copy-source one sent empty and not read", cephtest.On(denc.Squid),
			func(o *op.UploadPart) { keyFor(false)(o); o.CopySourceSSECAlgorithm = new("") }, op.ErrNotImplemented, ""),
		Entry("Squid, the copy-source one sent empty and the request's own not sent: the copy-source one is not read, so the algorithm is missing", cephtest.On(denc.Squid),
			func(o *op.UploadPart) { o.CopySourceSSECAlgorithm = new("") }, op.ErrInvalidArgument, badAlgorithm),
		Entry("Tentacle, the copy-source one sent empty", cephtest.On(denc.Tentacle),
			func(o *op.UploadPart) { o.CopySourceSSECAlgorithm = new("") }, op.ErrInvalidEncryptionAlgorithm, notAES256),
		Entry("Tentacle, the copy-source one AES128", cephtest.On(denc.Tentacle),
			func(o *op.UploadPart) { keyFor(true)(o); o.CopySourceSSECAlgorithm = new("AES128") }, op.ErrInvalidEncryptionAlgorithm, notAES256),
		Entry("Tentacle, the copy-source one AES256 without a key", cephtest.On(denc.Tentacle),
			func(o *op.UploadPart) { o.CopySourceSSECAlgorithm = new("AES256") }, op.ErrInvalidArgument, badKey),
		Entry("Tentacle, the copy-source one AES256 with its key, the request's own sent empty and not read", cephtest.On(denc.Tentacle),
			func(o *op.UploadPart) { keyFor(true)(o); o.SSECAlgorithm = new("") }, op.ErrNotImplemented, ""),
		Entry("Tentacle, the request's own sent empty and the copy-source one not sent: the request's own is not read, so the algorithm is missing", cephtest.On(denc.Tentacle),
			func(o *op.UploadPart) { o.SSECAlgorithm = new("") }, op.ErrInvalidArgument, badAlgorithm),
	)

	It("copies a source whose mode is empty, as radosgw takes it for none, where CopyObject's store refuses one", func(ctx SpecContext) {
		attrs := map[string][]byte{meta.AttrCryptMode: {}}
		parts, err := copyFrom(ctx, attrs, "", nil)
		Expect(err).NotTo(HaveOccurred())
		Expect(parts).To(HaveLen(1))
		Expect(op.RefuseEncryptedSource(&op.ObjectState{Attrs: attrs})).To(MatchError(op.ErrNotImplemented), "copy_obj's rule, on presence")
	})

	It("copies a source without a crypt mode", func(ctx SpecContext) {
		parts, err := copyFrom(ctx, map[string][]byte{meta.AttrCryptKeyID: []byte("kid")}, "", nil)
		Expect(err).NotTo(HaveOccurred())
		Expect(parts).To(HaveLen(1))
	})

	Describe("an empty source", func() {
		It("copies nothing without a range, which radosgw's copy loop never reads, so it decides nothing", func(ctx SpecContext) {
			f := newMPSite(ctx)
			f.putAttrs(ctx, "enc", "", radosgwCryptAttrs("SSE-KMS"))
			id := f.initUpload(ctx, "k")
			o := f.copyPartOf(id, 1, "enc", "")
			Expect(op.Run(ctx, o, f.req(http.MethodPut, "plain", "k"))).To(Succeed())
			Expect(o.ETag).To(Equal(md5Hex(nil)))
		})
		It("decides the source for a copy with a range, whose get_data radosgw calls once", func(ctx SpecContext) {
			f := newMPSite(ctx)
			f.putAttrs(ctx, "enc", "", radosgwCryptAttrs("SSE-KMS"))
			id := f.initUpload(ctx, "k")
			o := f.copyPartOf(id, 1, "enc", "bytes=0-0")
			o.Secure = true
			Expect(op.Run(ctx, o, f.req(http.MethodPut, "plain", "k"))).To(MatchError(op.ErrInvalidArgument))
		})
	})

	Describe("the decision's place", func() {
		var f *writeFixture
		BeforeEach(func(ctx SpecContext) {
			f = newMPSite(ctx)
			f.putAttrs(ctx, "enc", "hello", radosgwCryptAttrs("RGW-AUTO"))
		})

		It("comes after the upload's own refusal, as radosgw runs get_encrypt_filter before it reads the source", func(ctx SpecContext) {
			id := f.encryptedUpload(ctx, "k", "SSE-KMS")
			o := f.copyPartOf(id, 1, "enc", "")
			o.Secure = true
			err := op.Run(ctx, o, f.req(http.MethodPut, "plain", "k"))
			Expect(err).To(MatchError(op.ErrInvalidArgument))
			Expect(messageOf(err)).To(Equal("Failed to retrieve the actual key, kms-keyid: kid"), "the upload's mode, not the source's")
		})
		DescribeTable("comes ahead of the range and the copy-source conditions, as radosgw decrypts before range_to_ofs",
			func(ctx SpecContext, rng string, set func(*op.UploadPart)) {
				id := f.initUpload(ctx, "k")
				o := f.copyPartOf(id, 1, "enc", rng)
				if set != nil {
					set(o)
				}
				Expect(op.Run(ctx, o, f.req(http.MethodPut, "plain", "k"))).To(MatchError(op.ErrUnknown))
				Expect(f.parts(ctx, "k", id)).To(BeEmpty())
			},
			Entry("a range past the source", "bytes=10-20", nil),
			Entry("an If-Match the source fails", "", func(o *op.UploadPart) { o.IfMatch = new("other") }),
		)
	})
})
