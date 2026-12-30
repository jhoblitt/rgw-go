//go:build integration

package op_test

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"net/http"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jhoblitt/rgw-go/internal/acl"
	"github.com/jhoblitt/rgw-go/internal/cephconf"
	"github.com/jhoblitt/rgw-go/internal/cksum"
	"github.com/jhoblitt/rgw-go/internal/denc"
	"github.com/jhoblitt/rgw-go/internal/meta"
	"github.com/jhoblitt/rgw-go/internal/op"
	"github.com/jhoblitt/rgw-go/internal/op/opfakes"
	"github.com/jhoblitt/rgw-go/internal/policy"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephsite"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephstate"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephtest"
)

// These specs read objects whose heads hold what a radosgw, a later release or
// another zone may leave there, stored and then edited.
var _ = Describe("GetObject of a stored head", cephtest.CheckCluster, func() {
	var (
		f *objectReadFixture
		k meta.ObjKey
	)
	BeforeEach(func(ctx SpecContext) { f, k = newObjectReadSite(ctx), meta.ObjKey{Name: "k"} })
	// serve stores k, 10 KiB whose head edit changes unless it is nil, and
	// runs a GET of it.
	serve := func(ctx context.Context, edit func(o *cephstate.Object), mut func(o *op.GetObject)) (*op.GetObject, *captureSink, error) {
		GinkgoHelper()
		f.put("k", string(payload(10<<10)))
		if edit != nil {
			f.editHead(k, edit)
		}
		return f.get(ctx, "k", mut)
	}

	It("answers If-Match on an object without an etag attr as radosgw's -ENODATA", func(ctx SpecContext) {
		_, _, err := serve(ctx, func(o *cephstate.Object) { delete(o.Xattrs, meta.AttrETag) }, func(o *op.GetObject) { o.IfNoneMatch = "x" })
		Expect(err).To(MatchError(op.ErrUnknown))
		_, _, err = serve(ctx, func(o *cephstate.Object) { delete(o.Xattrs, meta.AttrETag) }, nil)
		Expect(err).NotTo(HaveOccurred(), "the etag is read only for If-Match and If-None-Match")
	})
	// main's get_attr fails first (docs/differences.md, "* in If-Match and
	// If-None-Match matches any object that exists").
	It("takes an object without an etag attr as one that exists for a star", func(ctx SpecContext) {
		noETag := func(o *cephstate.Object) { delete(o.Xattrs, meta.AttrETag) }
		_, _, err := serve(ctx, noETag, func(o *op.GetObject) { o.IfMatch = "*" })
		Expect(err).NotTo(HaveOccurred())
		_, _, err = serve(ctx, noETag, func(o *op.GetObject) { o.IfNoneMatch = "*" })
		Expect(err).To(MatchError(op.ErrNotModified))
		_, _, err = serve(ctx, noETag, func(o *op.GetObject) { o.IfMatch, o.IfNoneMatch = "*", "x" })
		Expect(err).To(MatchError(op.ErrUnknown))
		_, _, err = f.get(ctx, "nope", func(o *op.GetObject) { o.IfMatch = "*" })
		Expect(err).To(MatchError(op.ErrNoSuchKey))
		_, _, err = f.get(ctx, "nope", func(o *op.GetObject) { o.IfNoneMatch = "*" })
		Expect(err).To(MatchError(op.ErrNoSuchKey))
	})

	Describe("compression", func() {
		It("reports orig_size for a compressed object and asks ReadObject for the decompressed range", func(ctx SpecContext) {
			f = newObjectReadSiteOf(ctx, cephsite.Config{}, compressed)
			o, sink, err := serve(ctx, nil, func(o *op.GetObject) { o.Range = "bytes=100-199" })
			Expect(err).NotTo(HaveOccurred())
			Expect(o.State.Compression).NotTo(BeNil())
			Expect(o.State.Size).To(BeNumerically("<", 5000), "what is stored")
			Expect(o.ObjSize).To(BeEquivalentTo(10 << 10))
			Expect(sink.body.Bytes()).To(Equal(payload(10 << 10)[100:200]))
		})
		It("refuses compression info without blocks as radosgw's -EIO", func(ctx SpecContext) {
			_, _, err := serve(ctx, func(o *cephstate.Object) {
				o.Xattrs[meta.AttrCompression] = encoded(meta.CompressionInfo{Type: "zlib", OrigSize: 1})
			}, nil)
			Expect(err).To(MatchError(op.ErrUnknown))
		})
		It("serves compression info of type none with blocks at the stored size", func(ctx SpecContext) {
			o, sink, err := serve(ctx, func(o *cephstate.Object) {
				o.Xattrs[meta.AttrCompression] = encoded(meta.CompressionInfo{Type: "none", OrigSize: 1, Blocks: []meta.CompressionBlock{{Len: 5000}}})
			}, nil)
			Expect(err).NotTo(HaveOccurred())
			Expect(o.ObjSize).To(BeEquivalentTo(10 << 10))
			Expect(sink.body.Bytes()).To(Equal(payload(10 << 10)))
		})
	})

	Describe("cloud tier", func() {
		tiered := func(tierType, sc string, restore []byte) func(o *cephstate.Object) {
			return func(o *cephstate.Object) {
				f.changeManifest(o, func(m *meta.Manifest) { m.TierType = tierType })
				o.Xattrs[meta.AttrStorageClass] = []byte(sc)
				if restore != nil {
					o.Xattrs[meta.AttrRestoreStatus] = restore
				}
			}
		}
		DescribeTable("Squid: 403 InvalidObjectState on GET, headers on HEAD", cephtest.On(denc.Squid), func(ctx SpecContext, tier string) {
			stub := func(o *cephstate.Object) {
				o.Data = nil
				m := meta.NewManifest()
				m.TierType, m.TierConfig = tier, meta.NewObjTier()
				o.Xattrs[meta.AttrManifest] = encoded(m)
			}
			_, _, err := serve(ctx, stub, nil)
			Expect(err).To(MatchError(op.ErrInvalidObjectState))
			Expect(op.AsError(err).Message).To(Equal("This object was transitioned to cloud-s3"))
			_, _, err = serve(ctx, stub, func(o *op.GetObject) { o.GetData = false })
			Expect(err).NotTo(HaveOccurred())
		},
			Entry("cloud-s3", meta.TierTypeCloudS3),
			Entry("cloud-s3-glacier, which Squid does not know", meta.TierTypeCloudS3Glacier),
		)
		It("Squid serves the data of an object a Tentacle radosgw restored for a time", cephtest.On(denc.Squid), func(ctx SpecContext) {
			_, sink, err := serve(ctx, tiered(meta.TierTypeCloudS3, "STANDARD", []byte{byte(meta.CloudRestored)}), nil)
			Expect(err).NotTo(HaveOccurred())
			Expect(sink.body.Bytes()).To(Equal(payload(10 << 10)))
		})
		Context("Tentacle", cephtest.On(denc.Tentacle), func() {
			BeforeEach(func(ctx SpecContext) {
				f = newObjectReadSiteOf(ctx, cephsite.Config{ZoneGroup: meta.ZoneGroup{PlacementTargets: map[string]meta.ZoneGroupPlacementTarget{"default-placement": {Name: "default-placement", TierTargets: map[string]meta.ZoneGroupPlacementTier{
					"CLOUDTIER": {TierType: meta.TierTypeCloudS3, StorageClass: "CLOUDTIER"},
					"READTHRU":  {TierType: meta.TierTypeCloudS3, StorageClass: "READTHRU", AllowReadThrough: true},
					"GLACIER":   {TierType: meta.TierTypeCloudS3Glacier, StorageClass: "GLACIER"},
					"OTHER":     {TierType: "other", StorageClass: "OTHER"},
				}}}}}, nil)
			})
			It("a tier without read-through: 403 with radosgw's message", func(ctx SpecContext) {
				_, _, err := serve(ctx, tiered(meta.TierTypeCloudS3, "CLOUDTIER", nil), nil)
				Expect(err).To(MatchError(op.ErrInvalidObjectState))
				Expect(op.AsError(err).Message).To(Equal("Read through is not enabled for this config"))
			})
			It("a glacier manifest and tier are cloud tiers too", func(ctx SpecContext) {
				_, _, err := serve(ctx, tiered(meta.TierTypeCloudS3Glacier, "GLACIER", nil), nil)
				Expect(op.AsError(err).Message).To(Equal("Read through is not enabled for this config"))
			})
			It("a tier with read-through: 403, restore not implemented", func(ctx SpecContext) {
				_, _, err := serve(ctx, tiered(meta.TierTypeCloudS3, "READTHRU", nil), nil)
				Expect(err).To(MatchError(op.ErrInvalidObjectState))
				Expect(op.AsError(err).Message).To(Equal("This object was transitioned to cloud-s3"))
			})
			It("a restore in progress: 400 RequestTimeout", func(ctx SpecContext) {
				_, _, err := serve(ctx, tiered(meta.TierTypeCloudS3, "CLOUDTIER", []byte{byte(meta.RestoreAlreadyInProgress)}), nil)
				Expect(err).To(MatchError(op.ErrRequestTimeout))
				Expect(op.AsError(err).Status).To(Equal(http.StatusBadRequest))
				Expect(op.AsError(err).Message).To(Equal("restore is still in progress"))
			})
			It("a restored object is served", func(ctx SpecContext) {
				_, _, err := serve(ctx, tiered(meta.TierTypeCloudS3, "CLOUDTIER", []byte{byte(meta.CloudRestored)}), nil)
				Expect(err).NotTo(HaveOccurred())
			})
			It("an empty restore status ends the check, as its decode does, and the object is served", func(ctx SpecContext) {
				_, _, err := serve(ctx, tiered(meta.TierTypeCloudS3, "CLOUDTIER", []byte{}), nil)
				Expect(err).NotTo(HaveOccurred())
			})
			It("a failed restore looks the tier up again", func(ctx SpecContext) {
				_, _, err := serve(ctx, tiered(meta.TierTypeCloudS3, "CLOUDTIER", []byte{byte(meta.RestoreFailed)}), nil)
				Expect(op.AsError(err).Message).To(Equal("Read through is not enabled for this config"))
			})
			It("a storage class without a tier fails the lookup with NoSuchKey", func(ctx SpecContext) {
				_, _, err := serve(ctx, tiered(meta.TierTypeCloudS3, "NOPE", nil), nil)
				Expect(err).To(MatchError(op.ErrNoSuchKey))
			})
			It("a tier that is not an S3 tier is InvalidArgument", func(ctx SpecContext) {
				_, _, err := serve(ctx, tiered(meta.TierTypeCloudS3, "OTHER", nil), nil)
				Expect(err).To(MatchError(op.ErrInvalidArgument))
				Expect(op.AsError(err).Message).To(Equal("failed to restore object"))
			})
			It("takes the bucket rule's storage class when the object has no storage class attr", func(ctx SpecContext) {
				_, _, err := serve(ctx, func(o *cephstate.Object) {
					tiered(meta.TierTypeCloudS3, "", nil)(o)
					delete(o.Xattrs, meta.AttrStorageClass)
				}, nil)
				Expect(err).To(MatchError(op.ErrNoSuchKey), "the bucket rule names no storage class, and no tier is keyed by none")
			})
			It("serves an object whose manifest names no cloud tier, and checks nothing on HEAD", func(ctx SpecContext) {
				_, _, err := serve(ctx, tiered("", "CLOUDTIER", nil), nil)
				Expect(err).NotTo(HaveOccurred())
				_, _, err = serve(ctx, tiered(meta.TierTypeCloudS3, "CLOUDTIER", nil), func(o *op.GetObject) { o.GetData = false })
				Expect(err).NotTo(HaveOccurred())
			})
		})
	})

	It("refuses Swift large objects with NotImplemented", func(ctx SpecContext) {
		for _, a := range []string{meta.AttrUserManifest, meta.AttrSLOManifest} {
			_, _, err := serve(ctx, func(o *cephstate.Object) { o.Xattrs[a] = []byte("x") }, nil)
			Expect(err).To(MatchError(op.ErrNotImplemented), a)
		}
	})
	It("?torrent: NoSuchKey without the attr, NotImplemented with it, InvalidArgument for SSE-C", func(ctx SpecContext) {
		_, _, err := serve(ctx, nil, func(o *op.GetObject) { o.Torrent = true })
		Expect(err).To(MatchError(op.ErrNoSuchKey))
		_, _, err = serve(ctx, func(o *cephstate.Object) { o.Xattrs[meta.AttrTorrent] = []byte("d") }, func(o *op.GetObject) { o.Torrent = true })
		Expect(err).To(MatchError(op.ErrNotImplemented))
		_, _, err = serve(ctx, func(o *cephstate.Object) { o.Xattrs[meta.AttrCryptMode] = []byte("SSE-C-AES256") }, func(o *op.GetObject) { o.Torrent = true })
		Expect(err).To(MatchError(op.ErrInvalidArgument))
	})

	Describe("SSE", func() {
		key := func() string { return base64.StdEncoding.EncodeToString(sseCKey()) }
		keyMD5 := func() string { return base64.StdEncoding.EncodeToString(sseCKeyMD5()) }
		encrypted := func(mode string) func(o *cephstate.Object) {
			return func(o *cephstate.Object) {
				o.Xattrs[meta.AttrCryptMode] = []byte(mode)
				o.Xattrs[meta.AttrCryptKeyMD5] = sseCKeyMD5()
				o.Xattrs[meta.AttrCryptKeyID] = []byte("kid")
			}
		}
		const (
			badAlgorithm = "Requests specifying Server Side Encryption with Customer provided keys must provide a valid encryption algorithm."
			badKey       = "Requests specifying Server Side Encryption with Customer provided keys must provide an appropriate secret key."
			badKeyMD5    = "Requests specifying Server Side Encryption with Customer provided keys must provide an appropriate secret key md5."
			mismatch     = "The calculated MD5 hash of the key did not match the hash that was provided."
			notAES256    = "The requested encryption algorithm is not valid, must be AES256."
		)
		sseC := func(k, m string) func(o *op.GetObject) {
			return func(o *op.GetObject) { o.SSECAlgorithm, o.SSECKey, o.SSECKeyMD5 = new("AES256"), k, m }
		}
		DescribeTable("answers as rgw_s3_prepare_decrypt does",
			func(ctx SpecContext, mode string, mut func(o *op.GetObject), want error, msg string) {
				_, _, err := serve(ctx, encrypted(mode), func(o *op.GetObject) {
					o.Secure = true
					if mut != nil {
						mut(o)
					}
				})
				Expect(err).To(MatchError(want))
				Expect(op.AsError(err).Message).To(Equal(msg))
			},
			Entry("an x-amz-server-side-encryption header on GET", "SSE-C-AES256", func(o *op.GetObject) { o.SSEHeader = true }, op.ErrInvalidRequest, ""),
			Entry("an x-amz-server-side-encryption header on an unencrypted object", "", func(o *op.GetObject) { o.SSEHeader = true }, op.ErrInvalidRequest, ""),
			Entry("SSE-C without the algorithm", "SSE-C-AES256", nil, op.ErrInvalidArgument, badAlgorithm),
			Entry("SSE-C with the wrong algorithm", "SSE-C-AES256", func(o *op.GetObject) { o.SSECAlgorithm = new("AES128") }, op.ErrInvalidEncryptionAlgorithm, notAES256),
			Entry("SSE-C without a key", "SSE-C-AES256", sseC("", keyMD5()), op.ErrInvalidArgument, badKey),
			Entry("SSE-C with a short key", "SSE-C-AES256", sseC("c2hvcnQ=", keyMD5()), op.ErrInvalidArgument, badKey),
			Entry("SSE-C with a key that is not base64", "SSE-C-AES256", sseC("!"+key()[1:], keyMD5()), op.ErrInvalidArgument, badKey),
			Entry("SSE-C with a key ending in whitespace, which boost refuses", "SSE-C-AES256", sseC(key()[:43]+" ", keyMD5()), op.ErrInvalidArgument, badKey),
			Entry("SSE-C with an = inside the key, which boost reads as a zero", "SSE-C-AES256", sseC(key()[:10]+"="+key()[11:], keyMD5()), op.ErrInvalidArgument, mismatch),
			Entry("SSE-C with a bad md5", "SSE-C-AES256", sseC(key(), "!!"), op.ErrInvalidArgument, badKeyMD5),
			Entry("SSE-C with an md5 of 17 bytes", "SSE-C-AES256", sseC(key(), base64.StdEncoding.EncodeToString(make([]byte, 17))), op.ErrInvalidArgument, badKeyMD5),
			Entry("SSE-C with a mismatching md5", "SSE-C-AES256", sseC(key(), base64.StdEncoding.EncodeToString(make([]byte, 16))), op.ErrInvalidArgument, mismatch),
			Entry("SSE-C with valid headers: decryption is not implemented", "SSE-C-AES256", sseC(key(), keyMD5()), op.ErrNotImplemented, ""),
			Entry("SSE-C with a key boost decodes: unpadded, with whitespace inside", "SSE-C-AES256", sseC(key()[:20]+" \t"+key()[20:43], keyMD5()), op.ErrNotImplemented, ""),
			Entry("SSE-C with an = for an A, extra padding", "SSE-C-AES256", sseC("="+key()[1:]+"==", keyMD5()), op.ErrNotImplemented, ""),
			Entry("SSE-KMS: no key server", "SSE-KMS", nil, op.ErrInvalidArgument, "Failed to retrieve the actual key, kms-keyid: kid"),
			Entry("SSE-S3: no vault", "AES256", nil, op.ErrInvalidArgument, "Failed to retrieve the actual key"),
			Entry("RGW-AUTO: no default key, radosgw's -EIO", "RGW-AUTO", nil, op.ErrUnknown, ""),
		)
		// beast files an algorithm header sent empty as present, so
		// rgw_s3_prepare_decrypt's strcmp refuses it as no AES256, and the
		// algorithm is checked before the key headers are read.
		DescribeTable("answers an SSE-C object by the algorithm header as sent, GET and HEAD, on both releases",
			func(ctx SpecContext, algorithm *string, keyed bool, want error, msg string) {
				for _, getData := range []bool{true, false} {
					_, _, err := serve(ctx, encrypted("SSE-C-AES256"), func(o *op.GetObject) {
						o.Secure, o.GetData, o.SSECAlgorithm = true, getData, algorithm
						if keyed {
							o.SSECKey, o.SSECKeyMD5 = key(), keyMD5()
						}
					})
					Expect(err).To(MatchError(want), "GetData %t", getData)
					Expect(op.AsError(err).Message).To(Equal(msg), "GetData %t", getData)
				}
			},
			Entry("absent, no key headers", nil, false, op.ErrInvalidArgument, badAlgorithm),
			Entry("absent, the key headers sent", nil, true, op.ErrInvalidArgument, badAlgorithm),
			Entry("sent empty, no key headers", new(""), false, op.ErrInvalidEncryptionAlgorithm, notAES256),
			Entry("sent empty, the key headers sent", new(""), true, op.ErrInvalidEncryptionAlgorithm, notAES256),
			Entry("AES128, the key headers sent", new("AES128"), true, op.ErrInvalidEncryptionAlgorithm, notAES256),
			Entry("aes256, which strcmp tells from AES256", new("aes256"), true, op.ErrInvalidEncryptionAlgorithm, notAES256),
			Entry("AES256, no key headers", new("AES256"), false, op.ErrInvalidArgument, badKey),
			Entry("AES256, the key headers sent: decryption is not implemented", new("AES256"), true, op.ErrNotImplemented, ""),
		)
		It("reads the algorithm header only for an SSE-C object, so an empty one changes no other answer", func(ctx SpecContext) {
			_, _, err := serve(ctx, encrypted(""), func(o *op.GetObject) { o.Secure, o.SSECAlgorithm = true, new("") })
			Expect(err).NotTo(HaveOccurred(), "no crypt mode")
			_, _, err = serve(ctx, encrypted("SSE-KMS"), func(o *op.GetObject) { o.Secure, o.SSECAlgorithm = true, new("") })
			Expect(op.AsError(err).Message).To(Equal("Failed to retrieve the actual key, kms-keyid: kid"))
			_, _, err = serve(ctx, encrypted("AES256"), func(o *op.GetObject) { o.Secure, o.SSECAlgorithm = true, new("") })
			Expect(op.AsError(err).Message).To(Equal("Failed to retrieve the actual key"))
		})
		It("checks the md5 against the stored one as well as the key's", func(ctx SpecContext) {
			_, _, err := serve(ctx, func(o *cephstate.Object) {
				encrypted("SSE-C-AES256")(o)
				o.Xattrs[meta.AttrCryptKeyMD5] = make([]byte, 16)
			}, func(o *op.GetObject) { o.Secure = true; sseC(key(), keyMD5())(o) })
			Expect(op.AsError(err).Message).To(Equal(mismatch))
		})
		It("refuses SSE-C, SSE-KMS and SSE-S3 over plain HTTP on Squid when rgw_crypt_require_ssl is set", cephtest.On(denc.Squid), func(ctx SpecContext) {
			for _, mode := range []string{"SSE-C-AES256", "SSE-KMS", "AES256"} {
				_, _, err := serve(ctx, encrypted(mode), func(o *op.GetObject) { o.Secure = false })
				Expect(err).To(MatchError(op.ErrInvalidRequest), mode)
			}
		})
		It("takes SSE-S3 over plain HTTP on Tentacle, which checks no transport for it", cephtest.On(denc.Tentacle), func(ctx SpecContext) {
			_, _, err := serve(ctx, encrypted("AES256"), func(o *op.GetObject) { o.Secure = false })
			Expect(op.AsError(err).Message).To(Equal("Failed to retrieve the actual key"))
			_, _, err = serve(ctx, encrypted("SSE-KMS"), func(o *op.GetObject) { o.Secure = false })
			Expect(err).To(MatchError(op.ErrInvalidRequest))
		})
		It("takes plain HTTP when rgw_crypt_require_ssl is unset", func(ctx SpecContext) {
			f.env.Conf = cephconf.NewOptions(cephconf.MapGetter{"rgw_ignore_get_invalid_range": "false", "rgw_crypt_require_ssl": "false"})
			_, _, err := serve(ctx, encrypted("SSE-KMS"), func(o *op.GetObject) { o.Secure = false })
			Expect(op.AsError(err).Message).To(Equal("Failed to retrieve the actual key, kms-keyid: kid"))
		})
		It("HEAD runs the same checks", func(ctx SpecContext) {
			_, _, err := serve(ctx, encrypted("SSE-KMS"), func(o *op.GetObject) { o.GetData, o.Secure = false, true })
			Expect(err).To(MatchError(op.ErrInvalidArgument))
		})
		DescribeTable("refuses GET and HEAD of an object of a mode rgw-go does not know with NotImplemented, where radosgw serves its stored bytes",
			func(ctx SpecContext) {
				lent := f.lend()
				for _, getData := range []bool{true, false} {
					_, sink, err := serve(ctx, encrypted("AES256-GCM"), func(o *op.GetObject) { o.Secure, o.GetData = true, getData })
					Expect(err).To(MatchError(op.ErrNotImplemented), "GetData %t", getData)
					Expect(sink.headers).To(BeZero(), "GetData %t: no response is begun", getData)
				}
				Expect(lent.reads.Load()).To(BeZero(), "no byte of it is read")
			},
			Entry("on Squid", cephtest.On(denc.Squid)),
			Entry("on Tentacle", cephtest.On(denc.Tentacle)),
		)
		It("checks the range before the encryption", func(ctx SpecContext) {
			_, _, err := serve(ctx, encrypted("SSE-KMS"), func(o *op.GetObject) { o.Secure, o.Range = true, "bytes=20000000-" })
			Expect(err).To(MatchError(op.ErrInvalidRange))
		})
	})

	Describe("partNumber", func() {
		partData := func() []byte { return []byte(threeParts()[1]) }
		// multipart stores k as an upload of three parts and returns its state.
		// The head's crypt attrs are not part 2's, and its mtime is later.
		// Part 2's head has no manifest of its own, as radosgw writes it,
		// unless own is set.
		multipart := func(ctx context.Context, own bool) *op.ObjectState {
			GinkgoHelper()
			st := f.complete(ctx, k, threeParts())
			f.editHead(k, func(o *cephstate.Object) {
				o.Xattrs[meta.AttrCryptKeyID], o.Xattrs[meta.AttrCryptKeyMD5] = []byte("k"), []byte("head-md5")
				o.Mtime = time.Unix(1700000200, 0)
			})
			second := partOf(st, 2)
			f.editHead(second, func(o *cephstate.Object) {
				o.Xattrs[meta.AttrCryptKeyMD5] = []byte("part-md5")
				o.Mtime = time.Unix(1700000100, 0)
			})
			if own {
				m := *st.Manifest
				m.Obj.Key, m.ObjSize = second, 8<<10
				m.Rules = map[uint64]meta.ManifestRule{0: {StartPartNum: 2, StripeMaxSize: partStripe}}
				f.setRecord(second, meta.AttrManifest, m)
			}
			return st
		}
		// tailOf is the name readOf gives the second stripe of part 2 of st.
		tailOf := func(st *op.ObjectState) string {
			return "_shadow_" + partOf(st, 2).Name + "_1"
		}
		part := func(n int) func(o *op.GetObject) { return func(o *op.GetObject) { o.PartNumber = &n } }

		It("reads the multipart head, then the part head, both with the request's prefetch", func(ctx SpecContext) {
			st := multipart(ctx, true)
			reads := f.objectReads()
			_, _, err := f.get(ctx, "k", part(2))
			Expect(err).NotTo(HaveOccurred())
			Expect(f.readOf(reads)).To(HaveExactElements("k data", partHeads(st, 2)[0]+" data", tailOf(st)+" data"))
		})
		It("holds the multipart head's and the part head's buffers while the part is read, and gives both back when the op is over, the served copy's head dropped too", func(ctx SpecContext) {
			multipart(ctx, true)
			lent := f.lend()
			o, sink, err := f.get(ctx, "k", part(2))
			Expect(err).NotTo(HaveOccurred())
			Expect(sink.body.Bytes()).To(Equal(partData()))
			Expect(lent.reads.Load()).To(BeEquivalentTo(1))
			Expect(lent.lent()).To(Equal(2))
			Expect(lent.releasedAtRead.Load()).To(BeZero(), "both were held while the store read the part")
			Expect(lent.released.Load()).To(BeEquivalentTo(2))
			p := lent.prefetched[1]
			Expect(o.State).NotTo(BeIdenticalTo(p), "the part is served from a copy of its state")
			Expect([][]byte{o.State.Head, p.Head, o.CondState.Head}).To(Equal([][]byte{nil, nil, nil}), "no state of the op keeps a head")
		})
		It("reads both heads without a prefetch on HEAD", func(ctx SpecContext) {
			st := multipart(ctx, true)
			reads := f.objectReads()
			_, _, err := f.get(ctx, "k", func(o *op.GetObject) { part(2)(o); o.GetData = false })
			Expect(err).NotTo(HaveOccurred())
			Expect(f.readOf(reads)).To(HaveExactElements("k", partHeads(st, 2)[0]))
		})
		It("serves a part head with its own manifest: the part's attrs, the count, the head's crypt attrs where it has none", func(ctx SpecContext) {
			st := multipart(ctx, true)
			o, sink, err := f.get(ctx, "k", part(2))
			Expect(err).NotTo(HaveOccurred())
			Expect(*o.PartsCount).To(Equal(3))
			Expect(o.State.ETag).To(Equal(st.ETag), "the object's, not the part's")
			Expect(o.State.Attrs).To(HaveKeyWithValue(meta.AttrETag, []byte(st.ETag)))
			Expect(o.State.Attrs).To(HaveKeyWithValue(meta.AttrCryptKeyID, []byte("k")))
			Expect(o.State.Attrs).To(HaveKeyWithValue(meta.AttrCryptKeyMD5, []byte("part-md5")), "a crypt attr the part has is kept")
			Expect(o.Length).To(BeEquivalentTo(8 << 10))
			Expect(sink.body.Bytes()).To(Equal(partData()))
		})
		It("refuses a part of an object of a crypt mode rgw-go does not know, which the part takes from the head, reading none of it", func(ctx SpecContext) {
			multipart(ctx, true)
			f.setXattr(k, meta.AttrCryptMode, []byte("SSE-KMS-GCM"))
			lent := f.lend()
			_, _, err := f.get(ctx, "k", func(o *op.GetObject) { part(2)(o); o.Secure = true })
			Expect(err).To(MatchError(op.ErrNotImplemented))
			Expect(lent.reads.Load()).To(BeZero())
		})
		It("serves a part head without a manifest through the manifest get_part_obj_state builds for it", func(ctx SpecContext) {
			st := multipart(ctx, false)
			o, sink, err := f.get(ctx, "k", part(2))
			Expect(err).NotTo(HaveOccurred())
			Expect(o.State.ETag).To(Equal(st.ETag))
			Expect(o.State.Size).To(BeEquivalentTo(8<<10), "get_part_obj_state sizes the part from the manifest")
			Expect(o.ObjSize).To(BeEquivalentTo(8 << 10))
			Expect([]uint64{o.Offset, o.Length}).To(Equal([]uint64{0, 8 << 10}))
			Expect(sink.body.Bytes()).To(Equal(partData()))
			m := o.State.Manifest
			Expect(m.Rules).To(Equal(map[uint64]meta.ManifestRule{0: {StartPartNum: 2, StripeMaxSize: partStripe}}))
			Expect([]uint64{m.ObjSize, m.HeadSize, m.MaxHeadSize}).To(Equal([]uint64{8 << 10, 0, 0}))
			Expect(m.Obj.Key).To(Equal(partOf(st, 2)))
			stripes, err := m.Stripes()
			Expect(err).NotTo(HaveOccurred())
			whole, err := o.CondState.Manifest.Stripes()
			Expect(err).NotTo(HaveOccurred())
			var want []string
			for _, w := range whole {
				if w.Ofs >= 8<<10 && w.Ofs < 16<<10 {
					want = append(want, w.OID())
				}
			}
			got := make([]string, 0, len(stripes))
			for _, g := range stripes {
				got = append(got, g.OID())
			}
			Expect(got).To(Equal(want), "the multipart object's stripes of part 2")
			Expect(stripes[0].InHead).To(BeTrue(), "the part head is the part's first stripe")
		})
		It("reads a part's first chunk from its prefetch, as radosgw does", func(ctx SpecContext) {
			st := multipart(ctx, false)
			reads := f.objectReads()
			_, sink, err := f.get(ctx, "k", part(2))
			Expect(err).NotTo(HaveOccurred())
			Expect(sink.body.Bytes()).To(Equal(partData()))
			Expect(f.readOf(reads)).To(HaveExactElements("k data", partHeads(st, 2)[0]+" data", tailOf(st)+" data"),
				"the multipart head, the part head with its first 4 KiB, and the part's second stripe")
			reads.Clear()
			_, sink, err = f.get(ctx, "k", func(o *op.GetObject) { o.Range = "bytes=8192-16383" })
			Expect(err).NotTo(HaveOccurred())
			Expect(sink.body.Bytes()).To(Equal(partData()))
			Expect(f.readOf(reads)).To(ConsistOf("k", partHeads(st, 2)[0]+" data", tailOf(st)+" data"),
				"the multipart head holds none of the part, so reading through it reads the first chunk again")
		})
		It("applies a Range within the part", func(ctx SpecContext) {
			f.complete(ctx, k, []string{threeParts()[0], string(payload(8 << 10)), "c"})
			o, sink, err := f.get(ctx, "k", func(o *op.GetObject) { part(2)(o); o.Range = "bytes=10-19" })
			Expect(err).NotTo(HaveOccurred())
			Expect(o.Status).To(Equal(http.StatusPartialContent))
			Expect([]uint64{o.Offset, o.Length}).To(Equal([]uint64{10, 10}))
			Expect(sink.body.Bytes()).To(Equal(payload(8 << 10)[10:20]))
		})
		It("reads a compressed part with its own compression info, from its start", func(ctx SpecContext) {
			f = newObjectReadSiteOf(ctx, cephsite.Config{}, compressed)
			second := payload(12 << 10)
			f.complete(ctx, k, []string{threeParts()[1], string(second), threeParts()[2]})
			o, sink, err := f.get(ctx, "k", func(o *op.GetObject) { part(2)(o); o.Range = "bytes=100-" })
			Expect(err).NotTo(HaveOccurred())
			Expect(o.CondState.Compression).To(HaveField("OrigSize", BeEquivalentTo(24<<10)))
			Expect(o.State.Compression).To(HaveField("OrigSize", BeEquivalentTo(12<<10)))
			Expect(o.ObjSize).To(BeEquivalentTo(12 << 10))
			Expect([]uint64{o.Offset, o.Length}).To(Equal([]uint64{100, 12<<10 - 100}))
			Expect(sink.body.Bytes()).To(Equal(second[100:]))
		})
		It("compares If-Match with the multipart head's etag and dates with the part's mtime", func(ctx SpecContext) {
			st := multipart(ctx, false)
			_, _, err := f.get(ctx, "k", func(o *op.GetObject) { part(2)(o); o.IfMatch = st.ETag })
			Expect(err).NotTo(HaveOccurred())
			_, _, err = f.get(ctx, "k", func(o *op.GetObject) { part(2)(o); o.IfMatch = md5Hex(partData()) })
			Expect(err).To(MatchError(op.ErrPreconditionFailed))
			o, _, err := f.get(ctx, "k", func(o *op.GetObject) {
				part(2)(o)
				o.IfModifiedSince = time.Unix(1700000150, 0).UTC().Format(http.TimeFormat)
			})
			Expect(err).To(MatchError(op.ErrNotModified), "the part's mtime is before the date, the head's after")
			Expect(string(o.State.Attrs[meta.AttrETag])).To(Equal(st.ETag), "a 304 renders the part's headers and the object's ETag")
			_, _, err = f.get(ctx, "k", func(o *op.GetObject) { part(2)(o); o.IfNoneMatch = "*" })
			Expect(err).To(MatchError(op.ErrNotModified))
			_, _, err = f.get(ctx, "k", func(o *op.GetObject) { part(2)(o); o.IfMatch = "*" })
			Expect(err).NotTo(HaveOccurred())
		})
		It("names the part's etag where the object has none, as main does, and judges no condition on it", func(ctx SpecContext) {
			multipart(ctx, true)
			f.editHead(k, func(o *cephstate.Object) { delete(o.Xattrs, meta.AttrETag) })
			o, _, err := f.get(ctx, "k", part(2))
			Expect(err).NotTo(HaveOccurred())
			Expect(o.State.ETag).To(Equal(md5Hex(partData())))
			Expect(o.State.Attrs).To(HaveKeyWithValue(meta.AttrETag, []byte(md5Hex(partData()))))
			for _, cond := range []func(o *op.GetObject){
				func(o *op.GetObject) { o.IfMatch = md5Hex(partData()) },
				func(o *op.GetObject) { o.IfNoneMatch = md5Hex(partData()) },
			} {
				_, _, err := f.get(ctx, "k", func(o *op.GetObject) { part(2)(o); cond(o) })
				Expect(err).To(MatchError(op.ErrUnknown))
			}
		})
		It("reads the part head through the manifest's bucket", func(ctx SpecContext) {
			f = newColdReadSite(ctx)
			st := multipart(ctx, false)
			other := f.copyToOther(ctx, st)
			reads := f.objectReads()
			_, _, err := f.get(ctx, "k", part(2))
			Expect(err).NotTo(HaveOccurred())
			Expect(f.readOf(reads)).To(ContainElement(partHeads(st, 2)[0] + " data"))

			reads.Clear()
			sink := &captureSink{}
			r := f.req("k")
			r.Bucket = other.Info.Bucket.Name
			Expect(op.Run(ctx, &op.GetObject{GetData: true, Sink: sink, PartNumber: new(2)}, r)).To(Succeed())
			Expect(sink.body.Bytes()).To(Equal(partData()))
			ops := reads.Ops()
			Expect(ops).To(HaveLen(3))
			Expect(ops[0].OID).To(Equal(other.Info.Bucket.Marker + "_k"))
			Expect(ops[1].OID).To(Equal(f.headOf(partOf(st, 2)).oid), "a copy's parts live in its source bucket")
			Expect(ops[1].Pool).To(Equal(ops[0].Pool), "under the request bucket's placement")
		})
		It("answers InvalidPart past the count, for part 2 of a single-part object, and for a missing part head", func(ctx SpecContext) {
			second := partOf(multipart(ctx, false), 2)
			_, _, err := f.get(ctx, "k", part(5))
			Expect(err).To(MatchError(op.ErrInvalidPart))
			_, _, err = f.get(ctx, "small", part(2))
			Expect(err).To(MatchError(op.ErrInvalidPart))
			p := f.headOf(second)
			f.site().Site.Remove(p.pool, p.ns, p.oid)
			_, _, err = f.get(ctx, "k", part(2))
			Expect(err).To(MatchError(op.ErrInvalidPart))
		})
		It("answers part 1 of a single-part object with the whole object and no parts count", func(ctx SpecContext) {
			reads := f.objectReads()
			o, sink, err := f.get(ctx, "small", part(1))
			Expect(err).NotTo(HaveOccurred())
			Expect(o.PartsCount).To(BeNil())
			Expect(o.Length).To(BeEquivalentTo(1024))
			Expect(sink.body.Bytes()).To(Equal(payload(1024)))
			Expect(f.readOf(reads)).To(Equal([]string{"small data"}))
		})
		It("answers NoSuchKey for a missing object before it looks for the part", func(ctx SpecContext) {
			_, _, err := f.get(ctx, "nope", part(2))
			Expect(err).To(MatchError(op.ErrNoSuchKey))
		})
		It("parses the Range before it reads the part head", func(ctx SpecContext) {
			multipart(ctx, false)
			reads := f.objectReads()
			_, _, err := f.get(ctx, "k", func(o *op.GetObject) { part(9)(o); o.Range = "bytes=5" })
			Expect(err).To(MatchError(op.ErrInvalidRange))
			Expect(f.readOf(reads)).To(Equal([]string{"k"}), "the multipart head alone, and a Range header turns the prefetch off")
		})
		It("reports the parts count on a plain GET of a multipart object on Tentacle, not on Squid", func(ctx SpecContext) {
			multipart(ctx, false)
			o, _, err := f.get(ctx, "k", nil)
			Expect(err).NotTo(HaveOccurred())
			if f.store.Release() < denc.Tentacle {
				Expect(o.PartsCount).To(BeNil())
			} else {
				Expect(o.PartsCount).To(HaveValue(Equal(3)))
			}
		})
	})

	Describe("checksum mode", func() {
		// crcArmor and shaArmor are the armors of crc's and sha's digests.
		const (
			crcArmor = "3q2+7w=="
			shaArmor = "BwcHBwcHBwcHBwcHBwcHBwcHBwcHBwcHBwcHBwcHBwc="
		)
		crc := func(flags uint16) *cksum.Cksum {
			return &cksum.Cksum{Type: cksum.CRC32C, Digest: []byte{0xde, 0xad, 0xbe, 0xef}, Flags: flags}
		}
		sha := func(flags uint16) *cksum.Cksum {
			return &cksum.Cksum{Type: cksum.SHA256, Digest: bytes.Repeat([]byte{7}, 32), Flags: flags}
		}
		const (
			combinedCRC = cksum.FlagV2 | cksum.FlagCombined | cksum.FlagFullObject
			composite   = cksum.FlagV2 | cksum.FlagCombined | cksum.FlagComposite
		)
		// single stores k without parts, carrying c, and multipart stores it as
		// an upload of three.
		single := func(c *cksum.Cksum) func(ctx context.Context) {
			return func(context.Context) {
				f.put("k", string(payload(10<<10)))
				f.setChecksum(k, c)
			}
		}
		multipart := func(c *cksum.Cksum) func(ctx context.Context) {
			return func(ctx context.Context) {
				f.complete(ctx, k, threeParts())
				f.setChecksum(k, c)
			}
		}
		enabled := func(o *op.GetObject) { o.ChecksumMode = "enabled" }
		fullObject := func(t cksum.Type, v string) *op.ReadChecksum {
			return &op.ReadChecksum{Type: t, Value: v, ChecksumType: cksum.FullObjectType}
		}
		compositeOf := func(t cksum.Type, v string) *op.ReadChecksum {
			return &op.ReadChecksum{Type: t, Value: v, ChecksumType: cksum.CompositeType}
		}

		DescribeTable("shows the stored checksum only for x-amz-checksum-mode enabled, in any case, without a Range",
			func(ctx SpecContext, mode, rng string, getData bool, want *op.ReadChecksum) {
				single(crc(0))(ctx)
				o, _, err := f.get(ctx, "k", func(o *op.GetObject) { o.ChecksumMode, o.Range, o.GetData = mode, rng, getData })
				Expect(err).NotTo(HaveOccurred())
				Expect(o.Checksum).To(Equal(want))
			},
			Entry("enabled, on a GET", "enabled", "", true, fullObject(cksum.CRC32C, crcArmor)),
			Entry("ENABLED, on a HEAD", "ENABLED", "", false, fullObject(cksum.CRC32C, crcArmor)),
			Entry("no header", "", "", true, (*op.ReadChecksum)(nil)),
			Entry("another value", "disabled", "", true, (*op.ReadChecksum)(nil)),
			Entry("enabled with a trailing space, which iequals does not match", "enabled ", "", true, (*op.ReadChecksum)(nil)),
			Entry("a Range, even one that covers the object", "enabled", "bytes=0-", true, (*op.ReadChecksum)(nil)),
			Entry("a Range on a HEAD", "enabled", "bytes=0-9", false, (*op.ReadChecksum)(nil)),
		)
		DescribeTable("types the whole object's checksum by get_checksum_type over its parts count, on either release",
			func(ctx SpecContext, store func(ctx context.Context), want *op.ReadChecksum) {
				store(ctx)
				o, _, err := f.get(ctx, "k", enabled)
				Expect(err).NotTo(HaveOccurred())
				Expect(o.Checksum).To(Equal(want))
			},
			Entry("a PutObject's record", single(crc(0)), fullObject(cksum.CRC32C, crcArmor)),
			Entry("a multipart object's combined CRC, bare", multipart(crc(combinedCRC)), fullObject(cksum.CRC32C, crcArmor)),
			Entry("a multipart object's composite, with its parts count", multipart(sha(composite)), compositeOf(cksum.SHA256, shaArmor+"-3")),
			Entry("a multipart object's record without V2, which radosgw takes for a composite written before CRC combining",
				multipart(crc(cksum.FlagCombined|cksum.FlagFullObject)), compositeOf(cksum.CRC32C, crcArmor+"-3")),
			Entry("a composite on an object without parts, which shows nothing", single(sha(composite)), (*op.ReadChecksum)(nil)),
			Entry("a record of type none, which shows nothing", single(&cksum.Cksum{Flags: cksum.FlagV2}), (*op.ReadChecksum)(nil)),
			Entry("no record", single(nil), (*op.ReadChecksum)(nil)),
		)
		DescribeTable("shows a partNumber read's part head checksum bare, typed by its own flags",
			func(ctx SpecContext, c *cksum.Cksum, want *op.ReadChecksum) {
				st := f.complete(ctx, k, threeParts())
				f.setChecksum(k, sha(composite))
				f.setChecksum(partOf(st, 2), c)
				o, _, err := f.get(ctx, "k", func(o *op.GetObject) { enabled(o); o.PartNumber = new(2) })
				Expect(err).NotTo(HaveOccurred())
				Expect(*o.PartsCount).To(Equal(3))
				Expect(o.Checksum).To(Equal(want))
			},
			Entry("a CRC upload's part, FULL_OBJECT", crc(cksum.FlagFullObject), fullObject(cksum.CRC32C, crcArmor)),
			Entry("a digest upload's part, COMPOSITE", sha(cksum.FlagComposite), compositeOf(cksum.SHA256, shaArmor)),
			Entry("a Squid part's own, which carries no upload flags", crc(0), fullObject(cksum.CRC32C, crcArmor)),
			Entry("a part head without one, never the object's", nil, (*op.ReadChecksum)(nil)),
		)
		DescribeTable("shows part 1 of an object without parts, which is the whole object, by the whole object's rules",
			func(ctx SpecContext, store func(ctx context.Context), want *op.ReadChecksum) {
				store(ctx)
				o, _, err := f.get(ctx, "k", func(o *op.GetObject) { enabled(o); o.PartNumber = new(1) })
				Expect(err).NotTo(HaveOccurred())
				Expect(o.State).To(BeIdenticalTo(o.CondState), "no part head was read")
				Expect(o.Checksum).To(Equal(want))
			},
			Entry("a PutObject's record", single(crc(0)), fullObject(cksum.CRC32C, crcArmor)),
			Entry("a composite, which shows nothing", single(sha(composite)), (*op.ReadChecksum)(nil)),
		)
		It("shows nothing on a read it refuses", func(ctx SpecContext) {
			single(crc(0))(ctx)
			o, _, err := f.get(ctx, "k", func(o *op.GetObject) { enabled(o); o.IfNoneMatch = md5Hex(payload(10 << 10)) })
			Expect(err).To(MatchError(op.ErrNotModified))
			Expect(o.Checksum).To(BeNil())
		})
	})

	Describe("response-* overrides", func() {
		It("refuses them from an anonymous request", func(ctx SpecContext) {
			f.env.Authz = &opfakes.FakeAuthorizer{}
			f.put("k", "abc")
			o := &op.GetObject{GetData: true, Sink: &captureSink{}, ResponseOverrides: map[string]string{"Content-Type": "x"}}
			r := f.req("k")
			r.Identity = op.Anonymous()
			Expect(op.Run(ctx, o, r)).To(MatchError(op.ErrInvalidRequest))
		})
		DescribeTable("refuse a value with a byte C's iscntrl takes",
			func(ctx SpecContext, value string, want error) {
				_, _, err := serve(ctx, nil, func(o *op.GetObject) { o.ResponseOverrides = map[string]string{"Content-Type": value} })
				if want == nil {
					Expect(err).NotTo(HaveOccurred())
				} else {
					Expect(err).To(MatchError(want))
				}
			},
			Entry("CR LF", "a\r\nb", op.ErrInvalidRequest),
			Entry("NUL", "a\x00b", op.ErrInvalidRequest),
			Entry("DEL", "a\x7fb", op.ErrInvalidRequest),
			Entry("a C1 control, which is above 0x7f and a signed char iscntrl does not take", "a\u0085b", nil),
			Entry("an empty value", "", nil),
		)
	})

	It("returns a read error that happens before the first byte, and the sink saw no header", func(ctx SpecContext) {
		first := f.headOf(partOf(f.complete(ctx, k, threeParts()), 1))
		f.site().Site.Remove(first.pool, first.ns, first.oid)
		_, sink, err := f.get(ctx, "k", nil)
		Expect(err).To(MatchError(op.ErrNoSuchKey))
		Expect(sink.status).To(BeZero())
		Expect(sink.flushed).To(BeFalse())
	})

	Describe("Tentacle's denial message", func() {
		var authz *opfakes.FakeAuthorizer
		BeforeEach(func() {
			authz = &opfakes.FakeAuthorizer{}
			authz.VerifyObjectReturns(op.ErrAccessDenied)
			f.env.Authz = authz
			f.put("k", "abc")
		})
		It("names the missing permission on Tentacle", cephtest.On(denc.Tentacle), func(ctx SpecContext) {
			_, _, err := f.get(ctx, "k", func(o *op.GetObject) { o.Torrent = true })
			Expect(err).To(MatchError(op.ErrAccessDenied))
			Expect(op.AsError(err).Message).To(Equal("missing s3:GetObjectTorrent permission"))
		})
		It("says nothing on Squid", cephtest.On(denc.Squid), func(ctx SpecContext) {
			_, _, err := f.get(ctx, "k", nil)
			Expect(err).To(MatchError(op.ErrAccessDenied))
			Expect(op.AsError(err).Message).To(BeEmpty())
		})
		It("says nothing for a missing object, which radosgw refuses before verify_permission", cephtest.On(denc.Tentacle), func(ctx SpecContext) {
			_, _, err := f.get(ctx, "nope", nil)
			Expect(op.AsError(err).Message).To(BeEmpty())
		})
		It("leaves a refusal made before verify_permission alone", cephtest.On(denc.Tentacle), func(ctx SpecContext) {
			authz.VerifyObjectReturns(op.BeforeVerify(op.ErrAccessDenied))
			_, _, err := f.get(ctx, "k", nil)
			Expect(op.IsBeforeVerify(err)).To(BeTrue())
			Expect(op.AsError(err).Message).To(BeEmpty())
		})
	})

	Describe("a versioned key", func() {
		// read runs o for k naming instance.
		read := func(ctx context.Context, o op.Op, instance string) error {
			r := f.req("k")
			r.Object.Instance = instance
			return op.Run(ctx, o, r)
		}
		// run reads k in plain, naming instance, as a GET or a HEAD.
		run := func(ctx context.Context, instance string, getData bool) (*op.GetObject, error) {
			o := &op.GetObject{GetData: getData, Sink: &captureSink{}}
			return o, read(ctx, o, instance)
		}
		DescribeTable("names the version the read resolved, null for the null version on a bucket ever versioned",
			// versions are what is written of k, the last the current one: ""
			// is the null version, before plain is versioned when it is first.
			func(ctx SpecContext, flags uint32, versions []string, named, want string) {
				for i, v := range versions {
					if i > 0 || v != "" {
						f.setFlags(ctx, flags)
					}
					f.site().AddObject(f.rec, meta.ObjKey{Name: "k", Instance: v}, "of "+v, op.PutParams{Attrs: f.aliceACL()})
				}
				f.setFlags(ctx, flags)
				for _, getData := range []bool{true, false} {
					o, err := run(ctx, named, getData)
					Expect(err).NotTo(HaveOccurred())
					Expect(o.VersionID).To(Equal(want), "GetData %v", getData)
				}
			},
			Entry("an enabled bucket's current version, named by none", uint32(meta.BucketVersioned), []string{"v1", "v2"}, "", "v2"),
			Entry("a version named", uint32(meta.BucketVersioned), []string{"v1", "v2"}, "v1", "v1"),
			Entry("a suspended bucket's null current version, named by none", uint32(meta.BucketVersioned|meta.BucketVersionsSuspended), []string{"v1", ""}, "", "null"),
			Entry("an enabled bucket's plain object written before versioning, named by none", uint32(meta.BucketVersioned), []string{""}, "", "null"),
			Entry("the null version named", uint32(meta.BucketVersioned), []string{"", "v2"}, "null", "null"),
			Entry("a bucket never versioned", uint32(0), []string{""}, "", ""),
			Entry("the null version named on a bucket never versioned, as radosgw names it", uint32(0), []string{""}, "null", "null"),
			Entry("a version named on a bucket never versioned", uint32(0), []string{"v1"}, "v1", "v1"),
		)
		It("names the object's version for a partNumber read, not the instance of the part head's key", func(ctx SpecContext) {
			f.setFlags(ctx, meta.BucketVersioned)
			st := f.complete(ctx, meta.ObjKey{Name: "k", Instance: "v2"}, threeParts())
			o, _, err := f.get(ctx, "k", func(o *op.GetObject) { o.PartNumber = new(2) })
			Expect(err).NotTo(HaveOccurred())
			Expect(o.State.Key).To(Equal(partOf(st, 2)), "the part was read")
			Expect(o.VersionID).To(Equal("v2"))
		})

		Describe("naming a delete marker's own version", func() {
			var authz *opfakes.FakeAuthorizer
			BeforeEach(func() {
				authz = &opfakes.FakeAuthorizer{}
				authz.VerifyObjectReturns(op.BeforeVerify(op.ErrNoSuchKey))
				f.env.Authz = authz
			})
			// mark writes a delete marker over a version of k, the null one
			// where null is set, and returns its version id.
			mark := func(ctx context.Context, null bool) string {
				GinkgoHelper()
				f.setFlags(ctx, meta.BucketVersioned)
				f.site().AddObject(f.rec, meta.ObjKey{Name: "k", Instance: "v1"}, "abc", op.PutParams{Attrs: f.aliceACL()})
				if null {
					f.setFlags(ctx, meta.BucketVersioned|meta.BucketVersionsSuspended)
				}
				res, err := f.store.DeleteObject(ctx, f.rec, k, op.DeleteParams{MarkerOwner: f.alice.Owner})
				Expect(err).NotTo(HaveOccurred())
				Expect(res.DeleteMarker).To(BeTrue())
				if null {
					Expect(res.VersionID).To(Equal(meta.NullInstance))
				} else {
					Expect(res.VersionID).NotTo(Equal(meta.NullInstance))
				}
				f.store.Settle(f.rec)
				return res.VersionID
			}
			// expectMarker checks err is the 405 of k's version instance,
			// marked BeforeVerify, with the marker's mtime when
			// lastModified.
			expectMarker := func(err error, instance string, lastModified bool) {
				GinkgoHelper()
				Expect(err).To(MatchError(op.ErrMethodNotAllowed))
				Expect(op.IsBeforeVerify(err)).To(BeTrue())
				me, ok := errors.AsType[*op.MarkerVersionError](err)
				Expect(ok).To(BeTrue(), "a MarkerVersionError: %v", err)
				Expect(me.Key).To(Equal(meta.ObjKey{Name: "k", Instance: instance}))
				if lastModified {
					Expect(me.LastModified).To(HaveValue(BeTemporally("==", smallMtime())))
				} else {
					Expect(me.LastModified).To(BeNil())
				}
			}
			// checked are the actions VerifyMarkerIn was asked for, each
			// on plain's k at instance.
			checked := func(instance string) []policy.Action {
				GinkgoHelper()
				var as []policy.Action
				for i := range authz.VerifyMarkerInCallCount() {
					_, _, a, perm, bucket, key := authz.VerifyMarkerInArgsForCall(i)
					Expect([]any{perm, bucket.Info.Bucket.Name, key}).To(Equal([]any{acl.PermFor(a), "plain", meta.ObjKey{Name: "k", Instance: instance}}))
					as = append(as, a)
				}
				return as
			}
			DescribeTable("answers 405 MethodNotAllowed with the marker's mtime to a requester allowed the version's read, ahead of the op mask",
				func(ctx SpecContext, null bool, refusal error) {
					marker := mark(ctx, null)
					lent := f.lend()
					authz.VerifyObjectReturns(refusal)
					for _, getData := range []bool{true, false} {
						o, err := run(ctx, marker, getData)
						expectMarker(err, marker, true)
						Expect(o.VersionID).To(Equal(marker))
						Expect(lent.reads.Load()).To(BeZero())
					}
					Expect(checked(marker)).To(Equal([]policy.Action{policy.S3GetObjectVersion, policy.S3GetObjectVersion}))
				},
				Entry("a version id, refused 404 by read_obj_policy", false, op.BeforeVerify(op.ErrNoSuchKey)),
				Entry("the null version, a null delete marker", true, op.BeforeVerify(op.ErrNoSuchKey)),
				Entry("a version id, refused 403 by read_obj_policy to a requester who may not list", false, op.BeforeVerify(op.ErrAccessDenied)),
			)
			DescribeTable("keeps read_obj_policy's answer for a requester refused the version's read",
				func(ctx SpecContext, refusal, versionRefusal error) {
					marker := mark(ctx, false)
					authz.VerifyObjectReturns(refusal)
					authz.VerifyMarkerInReturns(versionRefusal)
					_, err := run(ctx, marker, true)
					Expect(err).To(MatchError(refusal))
					Expect(errors.As(err, new(*op.MarkerVersionError))).To(BeFalse(), "no MarkerVersionError: %v", err)
				},
				Entry("404 to one who may list", op.BeforeVerify(op.ErrNoSuchKey), op.ErrAccessDenied),
				Entry("403 to one who may not", op.BeforeVerify(op.ErrAccessDenied), op.ErrAccessDenied),
				Entry("404 when the version's check faults, which is no permission", op.BeforeVerify(op.ErrNoSuchKey), op.ErrInternalError),
			)
			It("passes on a refusal that is not read_obj_policy's without checking the version's read", func(ctx SpecContext) {
				marker := mark(ctx, false)
				authz.VerifyObjectReturns(op.BeforeVerify(op.ErrUserSuspended))
				_, err := run(ctx, marker, true)
				Expect(err).To(MatchError(op.ErrUserSuspended))
				Expect(authz.VerifyMarkerInCallCount()).To(BeZero())
			})
			It("answers a NoSuchKey of a version that is no delete marker as it is", func(ctx SpecContext) {
				mark(ctx, false)
				_, err := run(ctx, "v9", true)
				Expect(err).To(MatchError(op.ErrNoSuchKey))
				Expect(authz.VerifyMarkerInCallCount()).To(BeZero())
			})
			It("answers a current delete marker, named by no version, 404 NoSuchKey", func(ctx SpecContext) {
				mark(ctx, false)
				_, err := run(ctx, "", true)
				Expect(err).To(MatchError(op.ErrNoSuchKey))
				Expect(authz.VerifyMarkerInCallCount()).To(BeZero())
			})
			DescribeTable("answers the ACL, tagging and attribute reads 405 too, by their own version actions, without the mtime",
				func(ctx SpecContext, o op.Op, want ...policy.Action) {
					marker := mark(ctx, false)
					if _, ok := o.(*op.GetObjectAttributes); ok && f.store.Release() >= denc.Tentacle {
						want = append(want, policy.S3GetObjectVersionAttributes)
					}
					expectMarker(read(ctx, o, marker), marker, false)
					Expect(checked(marker)).To(Equal(want))
				},
				Entry("GetObjectAcl", &op.GetObjectACL{}, policy.S3GetObjectVersionAcl),
				Entry("GetObjectTagging", &op.GetObjectTagging{}, policy.S3GetObjectVersionTagging),
				Entry("GetObjectAttributes, by s3:GetObjectVersion", &op.GetObjectAttributes{}, policy.S3GetObjectVersion),
			)
			It("checks GetObjectAttributes' s3:GetObjectVersion alone on Squid", cephtest.On(denc.Squid), func(ctx SpecContext) {
				marker := mark(ctx, false)
				authz.VerifyMarkerInReturns(op.ErrAccessDenied)
				Expect(read(ctx, &op.GetObjectAttributes{}, marker)).To(MatchError(op.ErrNoSuchKey), "Squid knows no s3:GetObjectVersionAttributes")
				Expect(checked(marker)).To(Equal([]policy.Action{policy.S3GetObjectVersion}))
			})
			DescribeTable("answers GetObjectAttributes 405 on Tentacle only to a requester allowed both of its version actions", cephtest.On(denc.Tentacle),
				func(ctx SpecContext, versionErr, attrsErr error, want ...policy.Action) {
					marker := mark(ctx, false)
					authz.VerifyMarkerInReturnsOnCall(0, versionErr)
					authz.VerifyMarkerInReturnsOnCall(1, attrsErr)
					err := read(ctx, &op.GetObjectAttributes{}, marker)
					if versionErr == nil && attrsErr == nil {
						expectMarker(err, marker, false)
					} else {
						Expect(err).To(MatchError(op.ErrNoSuchKey))
						Expect(errors.As(err, new(*op.MarkerVersionError))).To(BeFalse(), "no MarkerVersionError: %v", err)
					}
					Expect(checked(marker)).To(Equal(want))
				},
				Entry("both allowed", nil, nil, policy.S3GetObjectVersion, policy.S3GetObjectVersionAttributes),
				Entry("s3:GetObjectVersion refused, never asking for the other", op.ErrAccessDenied, nil, policy.S3GetObjectVersion),
				Entry("s3:GetObjectVersionAttributes refused", nil, op.ErrAccessDenied, policy.S3GetObjectVersion, policy.S3GetObjectVersionAttributes),
			)
		})
	})
})
