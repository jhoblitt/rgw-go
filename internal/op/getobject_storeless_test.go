package op_test

import (
	"bytes"
	"context"
	"crypto/md5" //nolint:gosec // a Content-MD5 is an MD5
	"encoding/base64"
	"encoding/hex"
	"errors"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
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
	"github.com/jhoblitt/rgw-go/internal/testutil/storeless"
)

// payload is n bytes that differ from offset to offset.
func payload(n int) []byte {
	b := make([]byte, n)
	for i := range b {
		b[i] = byte(i % 251)
	}
	return b
}

func md5Hex(b []byte) string {
	sum := md5.Sum(b) //nolint:gosec // an S3 ETag is an MD5
	return hex.EncodeToString(sum[:])
}

// captureSink records what GetObject hands its sink.
type captureSink struct {
	status  int
	headers int
	body    bytes.Buffer
	flushed bool
}

func (s *captureSink) WriteHeader(status int, _ http.Header) {
	s.status = status
	s.headers++
}

func (s *captureSink) Write(p []byte) (int, error) { return s.body.Write(p) }

func (s *captureSink) Flush() error {
	s.flushed = true
	return nil
}

// smallMtime is when the specs' objects are written.
func smallMtime() time.Time { return time.Date(2026, 9, 27, 1, 2, 3, 456_000_000, time.UTC) }

// sseCKey is the customer key the SSE specs use: 32 bytes of 1.
func sseCKey() []byte { return bytes.Repeat([]byte{1}, 32) }

// sseCKeyMD5 is sseCKey's MD5.
func sseCKeyMD5() []byte {
	sum := md5.Sum(sseCKey()) //nolint:gosec // SSE-C sends the MD5 of its key
	return sum[:]
}

// dataReads counts the RADOS reads ReadObject makes for rng of st, as
// get_obj_iterate_cb makes them and the driver after it: one per stripe the
// range touches, except a stripe of head, whose object offsets st.Head holds,
// which it serves from the prefetch. radosgw and the driver split a stripe
// larger than rgw_get_obj_max_req_size into several reads; the specs' stripes
// are 4 MiB, the option's default, so one read a stripe agrees with them.
func dataReads(st *op.ObjectState, rng op.ByteRange, head meta.Obj) int {
	GinkgoHelper()
	stripes, err := st.Manifest.Stripes()
	Expect(err).NotTo(HaveOccurred())
	reads := 0
	for _, s := range stripes {
		lo, hi := max(s.Ofs, rng.Offset), min(s.Ofs+s.Size, rng.Offset+rng.Length)
		if lo >= hi || s.Obj == head && hi <= uint64(len(st.Head)) {
			continue
		}
		reads++
	}
	return reads
}

// decodeGoldenManifest decodes a manifest radosgw wrote, from meta's goldens.
func decodeGoldenManifest(name string) meta.Manifest {
	GinkgoHelper()
	b, err := os.ReadFile(filepath.Join("..", "meta", "testdata", "manifests", name+".bin"))
	Expect(err).NotTo(HaveOccurred())
	d := denc.NewDecoder(b)
	m := meta.DecodeManifest(d)
	Expect(d.Err()).NotTo(HaveOccurred())
	return m
}

var _ = Describe("GetObject", func() {
	var (
		f     *writeFixture
		env   *op.Env
		alice op.Identity
		sink  *captureSink
	)
	BeforeEach(func() {
		f = newFakeFixture()
		env, alice = f.env, f.alice
		env.Conf = cephconf.NewOptions(cephconf.MapGetter{"rgw_ignore_get_invalid_range": "false", "rgw_crypt_require_ssl": "true"})
		sink = &captureSink{}
	})
	req := func(key string) *op.Request {
		return &op.Request{Method: http.MethodGet, Bucket: "plain", Object: meta.ObjKey{Name: key}, Identity: alice, Env: env, Header: http.Header{}, Query: url.Values{}}
	}
	get := func(key string, mut func(o *op.GetObject)) (*op.GetObject, *op.Request, error) {
		sink = &captureSink{}
		o := &op.GetObject{GetData: true, Sink: sink}
		if mut != nil {
			mut(o)
		}
		r := req(key)
		return o, r, op.Run(context.Background(), o, r)
	}
	tentacle := func() *opfakes.FakeZoneInfo {
		zone := &opfakes.FakeZoneInfo{}
		zone.ReleaseReturns(denc.Tentacle)
		return zone
	}

	It("is radosgw's get_obj for GET and HEAD, a read", storeless.Spec, func() {
		for _, getData := range []bool{true, false} {
			o := &op.GetObject{GetData: getData}
			Expect(o.Name()).To(Equal("get_obj"))
			Expect(o.OpMask()).To(Equal(op.OpTypeRead))
		}
	})
	DescribeTable("authorizes the action RGWGetObj::verify_permission picks", storeless.Spec,
		func(torrent, versioned bool, want policy.Action) {
			o := &op.GetObject{Torrent: torrent, Versioned: versioned}
			Expect(o.Action()).To(Equal(want))
		},
		Entry("a GET", false, false, policy.S3GetObject),
		Entry("a GET of a version", false, true, policy.S3GetObjectVersion),
		Entry("?torrent", true, false, policy.S3GetObjectTorrent),
		Entry("?torrent of a version", true, true, policy.S3GetObjectVersionTorrent),
	)

	Describe("on a fake store", func() {
		const etagAttr = "e"
		var objects *opfakes.FakeObjectStore
		state := func(mut func(st *op.ObjectState)) *op.ObjectState {
			st := &op.ObjectState{
				Exists: true, Size: 10 << 20, Mtime: time.Unix(1700000000, 0), ETag: etagAttr,
				Attrs: map[string][]byte{meta.AttrETag: []byte(etagAttr)}, Key: meta.ObjKey{Name: "k"},
			}
			if mut != nil {
				mut(st)
			}
			return st
		}
		BeforeEach(func() {
			objects = &opfakes.FakeObjectStore{}
			env.Objects = objects
		})
		serve := func(st *op.ObjectState, mut func(o *op.GetObject)) (*op.GetObject, error) {
			objects.StatObjectReturns(st, nil)
			objects.PrefetchObjectReturns(st, nil)
			o, _, err := get("k", mut)
			return o, err
		}

		It("answers If-Match on an object without an etag attr as radosgw's -ENODATA", func() {
			_, err := serve(state(func(st *op.ObjectState) { delete(st.Attrs, meta.AttrETag) }), func(o *op.GetObject) { o.IfNoneMatch = "x" })
			Expect(err).To(MatchError(op.ErrUnknown))
			_, err = serve(state(func(st *op.ObjectState) { delete(st.Attrs, meta.AttrETag) }), nil)
			Expect(err).NotTo(HaveOccurred(), "the etag is read only for If-Match and If-None-Match")
		})

		Describe("compression", func() {
			It("reports orig_size for a compressed object and asks ReadObject for the decompressed range", func() {
				st := state(func(st *op.ObjectState) {
					st.Size = 5000
					st.Compression = &meta.CompressionInfo{Type: "zlib", OrigSize: 10 << 20, Blocks: []meta.CompressionBlock{{Len: 5000}}}
				})
				o, err := serve(st, func(o *op.GetObject) { o.Range = "bytes=100-199" })
				Expect(err).NotTo(HaveOccurred())
				Expect(o.ObjSize).To(BeEquivalentTo(10 << 20))
				_, _, rng, _ := objects.ReadObjectArgsForCall(0)
				Expect(rng).To(Equal(op.ByteRange{Offset: 100, Length: 100}))
			})
			It("refuses compression info without blocks as radosgw's -EIO", func() {
				_, err := serve(state(func(st *op.ObjectState) { st.Compression = &meta.CompressionInfo{Type: "zlib", OrigSize: 1} }), nil)
				Expect(err).To(MatchError(op.ErrUnknown))
			})
			It("serves compression info of type none with blocks at the stored size", func() {
				o, err := serve(state(func(st *op.ObjectState) {
					st.Compression = &meta.CompressionInfo{Type: "none", OrigSize: 1, Blocks: []meta.CompressionBlock{{Len: 5000}}}
				}), nil)
				Expect(err).NotTo(HaveOccurred())
				Expect(o.ObjSize).To(BeEquivalentTo(10 << 20))
			})
		})

		Describe("cloud tier", func() {
			tiered := func(tierType, sc string, restore []byte) *op.ObjectState {
				return state(func(st *op.ObjectState) {
					m := meta.NewManifest()
					m.TierType = tierType
					st.Manifest = &m
					st.Attrs[meta.AttrStorageClass] = []byte(sc)
					if restore != nil {
						st.Attrs[meta.AttrRestoreStatus] = restore
					}
				})
			}
			It("Squid: 403 InvalidObjectState on GET, headers on HEAD", func() {
				_, err := serve(tiered(meta.TierTypeCloudS3, "CLOUDTIER", nil), nil)
				Expect(err).To(MatchError(op.ErrInvalidObjectState))
				Expect(op.AsError(err).Message).To(Equal("This object was transitioned to cloud-s3"))
				_, err = serve(tiered(meta.TierTypeCloudS3, "CLOUDTIER", nil), func(o *op.GetObject) { o.GetData = false })
				Expect(err).NotTo(HaveOccurred())
			})
			It("Squid serves a cloud-s3-glacier manifest, which only Tentacle knows", func() {
				_, err := serve(tiered(meta.TierTypeCloudS3Glacier, "CLOUDTIER", nil), nil)
				Expect(err).NotTo(HaveOccurred())
			})
			Context("Tentacle", func() {
				BeforeEach(func() {
					zone := tentacle()
					zone.ZoneGroupReturns(meta.ZoneGroup{PlacementTargets: map[string]meta.ZoneGroupPlacementTarget{"default-placement": {TierTargets: map[string]meta.ZoneGroupPlacementTier{
						"CLOUDTIER": {TierType: meta.TierTypeCloudS3, StorageClass: "CLOUDTIER"},
						"READTHRU":  {TierType: meta.TierTypeCloudS3, StorageClass: "READTHRU", AllowReadThrough: true},
						"GLACIER":   {TierType: meta.TierTypeCloudS3Glacier, StorageClass: "GLACIER"},
						"OTHER":     {TierType: "other", StorageClass: "OTHER"},
					}}}})
					env.Zone = zone
				})
				It("a tier without read-through: 403 with radosgw's message", func() {
					_, err := serve(tiered(meta.TierTypeCloudS3, "CLOUDTIER", nil), nil)
					Expect(err).To(MatchError(op.ErrInvalidObjectState))
					Expect(op.AsError(err).Message).To(Equal("Read through is not enabled for this config"))
				})
				It("a glacier manifest and tier are cloud tiers too", func() {
					_, err := serve(tiered(meta.TierTypeCloudS3Glacier, "GLACIER", nil), nil)
					Expect(op.AsError(err).Message).To(Equal("Read through is not enabled for this config"))
				})
				It("a tier with read-through: 403, restore not implemented", func() {
					_, err := serve(tiered(meta.TierTypeCloudS3, "READTHRU", nil), nil)
					Expect(err).To(MatchError(op.ErrInvalidObjectState))
					Expect(op.AsError(err).Message).To(Equal("This object was transitioned to cloud-s3"))
				})
				It("a restore in progress: 400 RequestTimeout", func() {
					_, err := serve(tiered(meta.TierTypeCloudS3, "CLOUDTIER", []byte{byte(meta.RestoreAlreadyInProgress)}), nil)
					Expect(err).To(MatchError(op.ErrRequestTimeout))
					Expect(op.AsError(err).Status).To(Equal(http.StatusBadRequest))
					Expect(op.AsError(err).Message).To(Equal("restore is still in progress"))
				})
				It("a restored object is served", func() {
					_, err := serve(tiered(meta.TierTypeCloudS3, "CLOUDTIER", []byte{byte(meta.CloudRestored)}), nil)
					Expect(err).NotTo(HaveOccurred())
				})
				It("an empty restore status ends the check, as its decode does, and the object is served", func() {
					_, err := serve(tiered(meta.TierTypeCloudS3, "CLOUDTIER", []byte{}), nil)
					Expect(err).NotTo(HaveOccurred())
				})
				It("a failed restore looks the tier up again", func() {
					_, err := serve(tiered(meta.TierTypeCloudS3, "CLOUDTIER", []byte{byte(meta.RestoreFailed)}), nil)
					Expect(op.AsError(err).Message).To(Equal("Read through is not enabled for this config"))
				})
				It("a storage class without a tier fails the lookup with NoSuchKey", func() {
					_, err := serve(tiered(meta.TierTypeCloudS3, "NOPE", nil), nil)
					Expect(err).To(MatchError(op.ErrNoSuchKey))
				})
				It("a tier that is not an S3 tier is InvalidArgument", func() {
					_, err := serve(tiered(meta.TierTypeCloudS3, "OTHER", nil), nil)
					Expect(err).To(MatchError(op.ErrInvalidArgument))
					Expect(op.AsError(err).Message).To(Equal("failed to restore object"))
				})
				It("takes the bucket rule's storage class when the object has no storage class attr", func() {
					st := tiered(meta.TierTypeCloudS3, "", nil)
					delete(st.Attrs, meta.AttrStorageClass)
					_, err := serve(st, nil)
					Expect(err).To(MatchError(op.ErrNoSuchKey), "the bucket rule names no storage class, and no tier is keyed by none")
				})
				It("serves an object whose manifest names no cloud tier, and checks nothing on HEAD", func() {
					_, err := serve(tiered("", "CLOUDTIER", nil), nil)
					Expect(err).NotTo(HaveOccurred())
					_, err = serve(tiered(meta.TierTypeCloudS3, "CLOUDTIER", nil), func(o *op.GetObject) { o.GetData = false })
					Expect(err).NotTo(HaveOccurred())
				})
			})
		})

		It("refuses Swift large objects with NotImplemented", func() {
			for _, a := range []string{meta.AttrUserManifest, meta.AttrSLOManifest} {
				_, err := serve(state(func(st *op.ObjectState) { st.Attrs[a] = []byte("x") }), nil)
				Expect(err).To(MatchError(op.ErrNotImplemented), a)
			}
		})
		It("?torrent: NoSuchKey without the attr, NotImplemented with it, InvalidArgument for SSE-C", func() {
			_, err := serve(state(nil), func(o *op.GetObject) { o.Torrent = true })
			Expect(err).To(MatchError(op.ErrNoSuchKey))
			_, err = serve(state(func(st *op.ObjectState) { st.Attrs[meta.AttrTorrent] = []byte("d") }), func(o *op.GetObject) { o.Torrent = true })
			Expect(err).To(MatchError(op.ErrNotImplemented))
			_, err = serve(state(func(st *op.ObjectState) { st.Attrs[meta.AttrCryptMode] = []byte("SSE-C-AES256") }), func(o *op.GetObject) { o.Torrent = true })
			Expect(err).To(MatchError(op.ErrInvalidArgument))
		})

		Describe("SSE", func() {
			key := func() string { return base64.StdEncoding.EncodeToString(sseCKey()) }
			keyMD5 := func() string { return base64.StdEncoding.EncodeToString(sseCKeyMD5()) }
			encrypted := func(mode string) *op.ObjectState {
				return state(func(st *op.ObjectState) {
					st.Attrs[meta.AttrCryptMode] = []byte(mode)
					st.Attrs[meta.AttrCryptKeyMD5] = sseCKeyMD5()
					st.Attrs[meta.AttrCryptKeyID] = []byte("kid")
				})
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
				func(mode string, mut func(o *op.GetObject), want error, msg string) {
					_, err := serve(encrypted(mode), func(o *op.GetObject) {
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
				func(algorithm *string, keyed bool, want error, msg string) {
					zones := map[denc.Release]op.ZoneInfo{denc.Squid: env.Zone, denc.Tentacle: tentacle()}
					for rel, zone := range zones {
						env.Zone = zone
						for _, getData := range []bool{true, false} {
							_, err := serve(encrypted("SSE-C-AES256"), func(o *op.GetObject) {
								o.Secure, o.GetData, o.SSECAlgorithm = true, getData, algorithm
								if keyed {
									o.SSECKey, o.SSECKeyMD5 = key(), keyMD5()
								}
							})
							Expect(err).To(MatchError(want), "release %d, GetData %t", rel, getData)
							Expect(op.AsError(err).Message).To(Equal(msg), "release %d, GetData %t", rel, getData)
						}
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
			It("reads the algorithm header only for an SSE-C object, so an empty one changes no other answer", func() {
				_, err := serve(encrypted(""), func(o *op.GetObject) { o.Secure, o.SSECAlgorithm = true, new("") })
				Expect(err).NotTo(HaveOccurred(), "no crypt mode")
				_, err = serve(encrypted("SSE-KMS"), func(o *op.GetObject) { o.Secure, o.SSECAlgorithm = true, new("") })
				Expect(op.AsError(err).Message).To(Equal("Failed to retrieve the actual key, kms-keyid: kid"))
				_, err = serve(encrypted("AES256"), func(o *op.GetObject) { o.Secure, o.SSECAlgorithm = true, new("") })
				Expect(op.AsError(err).Message).To(Equal("Failed to retrieve the actual key"))
			})
			It("checks the md5 against the stored one as well as the key's", func() {
				st := encrypted("SSE-C-AES256")
				st.Attrs[meta.AttrCryptKeyMD5] = make([]byte, 16)
				_, err := serve(st, func(o *op.GetObject) { o.Secure = true; sseC(key(), keyMD5())(o) })
				Expect(op.AsError(err).Message).To(Equal(mismatch))
			})
			It("refuses SSE-C, SSE-KMS and SSE-S3 over plain HTTP on Squid when rgw_crypt_require_ssl is set", func() {
				for _, mode := range []string{"SSE-C-AES256", "SSE-KMS", "AES256"} {
					_, err := serve(encrypted(mode), func(o *op.GetObject) { o.Secure = false })
					Expect(err).To(MatchError(op.ErrInvalidRequest), mode)
				}
			})
			It("takes SSE-S3 over plain HTTP on Tentacle, which checks no transport for it", func() {
				env.Zone = tentacle()
				_, err := serve(encrypted("AES256"), func(o *op.GetObject) { o.Secure = false })
				Expect(op.AsError(err).Message).To(Equal("Failed to retrieve the actual key"))
				_, err = serve(encrypted("SSE-KMS"), func(o *op.GetObject) { o.Secure = false })
				Expect(err).To(MatchError(op.ErrInvalidRequest))
			})
			It("takes plain HTTP when rgw_crypt_require_ssl is unset", func() {
				env.Conf = cephconf.NewOptions(cephconf.MapGetter{"rgw_ignore_get_invalid_range": "false", "rgw_crypt_require_ssl": "false"})
				_, err := serve(encrypted("SSE-KMS"), func(o *op.GetObject) { o.Secure = false })
				Expect(op.AsError(err).Message).To(Equal("Failed to retrieve the actual key, kms-keyid: kid"))
			})
			It("HEAD runs the same checks", func() {
				_, err := serve(encrypted("SSE-KMS"), func(o *op.GetObject) { o.GetData, o.Secure = false, true })
				Expect(err).To(MatchError(op.ErrInvalidArgument))
			})
			DescribeTable("refuses GET and HEAD of an object of a mode rgw-go does not know with NotImplemented, where radosgw serves its stored bytes",
				func(rel denc.Release) {
					if rel >= denc.Tentacle {
						env.Zone = tentacle()
					}
					for _, getData := range []bool{true, false} {
						_, err := serve(encrypted("AES256-GCM"), func(o *op.GetObject) { o.Secure, o.GetData = true, getData })
						Expect(err).To(MatchError(op.ErrNotImplemented), "GetData %t", getData)
						Expect(sink.headers).To(BeZero(), "GetData %t: no response is begun", getData)
					}
					Expect(objects.ReadObjectCallCount()).To(BeZero(), "no byte of it is read")
				},
				Entry("on Squid", denc.Squid),
				Entry("on Tentacle", denc.Tentacle),
			)
			It("checks the range before the encryption", func() {
				_, err := serve(encrypted("SSE-KMS"), func(o *op.GetObject) { o.Secure, o.Range = true, "bytes=20000000-" })
				Expect(err).To(MatchError(op.ErrInvalidRange))
			})
		})

		Describe("partNumber", func() {
			const partKey = "multipart.bin.2~vXcCS0UgSATwQOecOwRkZrWyEyux7jO.2"
			multipart := func() *op.ObjectState {
				m := decodeGoldenManifest("squid-multipart")
				return state(func(st *op.ObjectState) {
					st.Manifest = &m
					st.Size = m.ObjSize
					st.ETag = "mp-3"
					st.Attrs[meta.AttrETag] = []byte("mp-3")
					st.Mtime = time.Unix(1700000200, 0)
					st.Attrs[meta.AttrCryptKeyID] = []byte("k")
					st.Attrs[meta.AttrCryptKeyMD5] = []byte("head-md5")
				})
			}
			// partHead is a part head as radosgw writes it, with no manifest
			// of its own; withManifest gives it one.
			partHead := func(exists, withManifest bool) *op.ObjectState {
				st := &op.ObjectState{
					Exists: exists, Size: 4 << 20, ETag: "part2", Key: meta.ObjKey{Name: partKey, NS: meta.NSMultipart},
					Attrs: map[string][]byte{meta.AttrETag: []byte("part2"), meta.AttrCryptKeyMD5: []byte("part-md5")}, Mtime: time.Unix(1700000100, 0),
				}
				if withManifest {
					pm := meta.NewManifest()
					pm.ObjSize = 8 << 20
					st.Manifest, st.Size = &pm, 8<<20
				}
				return st
			}
			part := func(n int) func(o *op.GetObject) { return func(o *op.GetObject) { o.PartNumber = &n } }
			// serveParts runs a GET on a fresh fake store whose first read
			// returns head and second partSt.
			serveParts := func(head, partSt *op.ObjectState, mut func(o *op.GetObject)) (*op.GetObject, error) {
				objects = &opfakes.FakeObjectStore{}
				env.Objects = objects
				objects.PrefetchObjectReturnsOnCall(0, head, nil)
				objects.PrefetchObjectReturnsOnCall(1, partSt, nil)
				objects.StatObjectReturnsOnCall(0, head, nil)
				objects.StatObjectReturnsOnCall(1, partSt, nil)
				o, _, err := get("k", mut)
				return o, err
			}

			It("reads the multipart head, then the part head, both with the request's prefetch", func() {
				_, err := serveParts(multipart(), partHead(true, true), part(2))
				Expect(err).NotTo(HaveOccurred())
				Expect(objects.StatObjectCallCount()).To(BeZero())
				Expect(objects.PrefetchObjectCallCount()).To(Equal(2))
				_, _, key := objects.PrefetchObjectArgsForCall(0)
				Expect(key).To(Equal(meta.ObjKey{Name: "k"}))
				_, _, key = objects.PrefetchObjectArgsForCall(1)
				Expect(key).To(Equal(meta.ObjKey{Name: partKey, NS: meta.NSMultipart}))
			})
			It("holds the multipart head's and the part head's buffers while the part is read, and gives both back when the op is over, the served copy's head dropped too", func() {
				var headReleased, partReleased, headAtRead, partAtRead atomic.Int32
				head, p := multipart(), partHead(true, true)
				head.Head, head.HeadRelease = []byte("multipart"), sync.OnceFunc(func() { headReleased.Add(1) })
				p.Head, p.HeadRelease = []byte("part"), sync.OnceFunc(func() { partReleased.Add(1) })
				objects = &opfakes.FakeObjectStore{}
				env.Objects = objects
				objects.PrefetchObjectReturnsOnCall(0, head, nil)
				objects.PrefetchObjectReturnsOnCall(1, p, nil)
				objects.ReadObjectCalls(func(context.Context, *op.ObjectState, op.ByteRange, io.Writer) error {
					headAtRead.Store(headReleased.Load())
					partAtRead.Store(partReleased.Load())
					return nil
				})
				o, _, err := get("k", part(2))
				Expect(err).NotTo(HaveOccurred())
				Expect(objects.ReadObjectCallCount()).To(Equal(1))
				Expect([]int32{headAtRead.Load(), partAtRead.Load()}).To(Equal([]int32{0, 0}), "both were held while the store read the part")
				Expect([]int32{headReleased.Load(), partReleased.Load()}).To(Equal([]int32{1, 1}))
				Expect(o.State).NotTo(BeIdenticalTo(p), "the part is served from a copy of its state")
				Expect([][]byte{o.State.Head, p.Head, o.CondState.Head}).To(Equal([][]byte{nil, nil, nil}), "no state of the op keeps a head")
			})
			It("reads both heads without a prefetch on HEAD", func() {
				_, err := serveParts(multipart(), partHead(true, true), func(o *op.GetObject) { part(2)(o); o.GetData = false })
				Expect(err).NotTo(HaveOccurred())
				Expect(objects.StatObjectCallCount()).To(Equal(2))
				Expect(objects.PrefetchObjectCallCount()).To(BeZero())
			})
			It("serves a part head with its own manifest: the part's attrs, the count, the head's crypt attrs where it has none", func() {
				o, err := serveParts(multipart(), partHead(true, true), part(2))
				Expect(err).NotTo(HaveOccurred())
				Expect(*o.PartsCount).To(Equal(3))
				Expect(o.State.ETag).To(Equal("part2"))
				Expect(o.CondState.ETag).To(Equal("mp-3"))
				Expect(o.State.Attrs).To(HaveKeyWithValue(meta.AttrCryptKeyID, []byte("k")))
				Expect(o.State.Attrs).To(HaveKeyWithValue(meta.AttrCryptKeyMD5, []byte("part-md5")), "a crypt attr the part has is kept")
				Expect(o.Length).To(BeEquivalentTo(8 << 20))
				_, st, rng, _ := objects.ReadObjectArgsForCall(0)
				Expect(st).To(BeIdenticalTo(o.State))
				Expect(rng).To(Equal(op.ByteRange{Offset: 0, Length: 8 << 20}))
			})
			It("refuses a part of an object of a crypt mode rgw-go does not know, which the part takes from the head, reading none of it", func() {
				head := multipart()
				head.Attrs[meta.AttrCryptMode] = []byte("SSE-KMS-GCM")
				_, err := serveParts(head, partHead(true, true), func(o *op.GetObject) { part(2)(o); o.Secure = true })
				Expect(err).To(MatchError(op.ErrNotImplemented))
				Expect(objects.ReadObjectCallCount()).To(BeZero())
			})
			It("serves a part head without a manifest through the manifest get_part_obj_state builds for it", func() {
				o, err := serveParts(multipart(), partHead(true, false), part(2))
				Expect(err).NotTo(HaveOccurred())
				Expect(o.State.ETag).To(Equal("part2"))
				Expect(o.State.Size).To(BeEquivalentTo(8<<20), "get_part_obj_state sizes the part from the manifest")
				Expect(o.ObjSize).To(BeEquivalentTo(8 << 20))
				Expect([]uint64{o.Offset, o.Length}).To(Equal([]uint64{0, 8 << 20}))
				_, st, rng, _ := objects.ReadObjectArgsForCall(0)
				Expect(st).To(BeIdenticalTo(o.State))
				Expect(rng).To(Equal(op.ByteRange{Offset: 0, Length: 8 << 20}))
				m := st.Manifest
				Expect(m.Rules).To(Equal(map[uint64]meta.ManifestRule{0: {StartPartNum: 2, StripeMaxSize: 4 << 20}}))
				Expect([]uint64{m.ObjSize, m.HeadSize, m.MaxHeadSize}).To(Equal([]uint64{8 << 20, 0, 0}))
				Expect(m.Obj.Key).To(Equal(meta.ObjKey{Name: partKey, NS: meta.NSMultipart}))
				stripes, err := m.Stripes()
				Expect(err).NotTo(HaveOccurred())
				whole, err := o.CondState.Manifest.Stripes()
				Expect(err).NotTo(HaveOccurred())
				var want []string
				for _, w := range whole {
					if w.Ofs >= 8<<20 && w.Ofs < 16<<20 {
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
			It("reads a part's first chunk from its prefetch, as radosgw does", func() {
				p := partHead(true, false)
				p.Head = make([]byte, 4<<20)
				o, err := serveParts(multipart(), p, part(2))
				Expect(err).NotTo(HaveOccurred())
				_, rec, key := objects.PrefetchObjectArgsForCall(1)
				_, st, rng, _ := objects.ReadObjectArgsForCall(0)
				Expect(st.Head).To(HaveLen(4<<20), "the part head's prefetched bytes go to ReadObject")
				partReads := dataReads(st, rng, meta.Obj{Bucket: rec.Info.Bucket, Key: key})
				Expect(objects.PrefetchObjectCallCount()+partReads).To(Equal(3),
					"the multipart head, the part head with its first 4 MiB, and the part's second stripe")
				Expect(dataReads(o.CondState, op.ByteRange{Offset: 8 << 20, Length: 8 << 20}, meta.Obj{Bucket: rec.Info.Bucket, Key: meta.ObjKey{Name: "k"}})).
					To(Equal(2), "the multipart head holds none of the part, so reading through it reads the first chunk again")
			})
			It("applies a Range within the part", func() {
				o, err := serveParts(multipart(), partHead(true, false), func(o *op.GetObject) { part(2)(o); o.Range = "bytes=10-19" })
				Expect(err).NotTo(HaveOccurred())
				Expect(o.Status).To(Equal(http.StatusPartialContent))
				Expect([]uint64{o.Offset, o.Length}).To(Equal([]uint64{10, 10}))
				_, st, rng, _ := objects.ReadObjectArgsForCall(0)
				Expect(st).To(BeIdenticalTo(o.State))
				Expect(rng).To(Equal(op.ByteRange{Offset: 10, Length: 10}))
			})
			It("reads a compressed part with its own compression info, from its start", func() {
				head := multipart()
				head.Compression = &meta.CompressionInfo{Type: "zlib", OrigSize: 30 << 20, Blocks: []meta.CompressionBlock{
					{OldOfs: 0, NewOfs: 0, Len: 8 << 20}, {OldOfs: 12 << 20, NewOfs: 8 << 20, Len: 8 << 20}, {OldOfs: 24 << 20, NewOfs: 16 << 20, Len: 4 << 20},
				}}
				p := partHead(true, false)
				p.Compression = &meta.CompressionInfo{Type: "zlib", OrigSize: 12 << 20, Blocks: []meta.CompressionBlock{{Len: 8 << 20}}}
				o, err := serveParts(head, p, func(o *op.GetObject) { part(2)(o); o.Range = "bytes=100-" })
				Expect(err).NotTo(HaveOccurred())
				Expect(o.ObjSize).To(BeEquivalentTo(12 << 20))
				_, st, rng, _ := objects.ReadObjectArgsForCall(0)
				Expect(st.Compression).To(BeIdenticalTo(p.Compression))
				Expect(rng).To(Equal(op.ByteRange{Offset: 100, Length: 12<<20 - 100}))
			})
			It("compares If-Match with the multipart head's etag and dates with the part's mtime", func() {
				_, err := serveParts(multipart(), partHead(true, false), func(o *op.GetObject) { part(2)(o); o.IfMatch = "mp-3" })
				Expect(err).NotTo(HaveOccurred())
				_, err = serveParts(multipart(), partHead(true, false), func(o *op.GetObject) { part(2)(o); o.IfMatch = "part2" })
				Expect(err).To(MatchError(op.ErrPreconditionFailed))
				o, err := serveParts(multipart(), partHead(true, false), func(o *op.GetObject) {
					part(2)(o)
					o.IfModifiedSince = time.Unix(1700000150, 0).UTC().Format(http.TimeFormat)
				})
				Expect(err).To(MatchError(op.ErrNotModified), "the part's mtime is before the date, the head's after")
				Expect(o.State.ETag).To(Equal("part2"), "a 304 renders the part's headers")
			})
			It("reads the part head through the manifest's bucket", func() {
				rec := f.rec
				_, err := serveParts(multipart(), partHead(true, false), part(2))
				Expect(err).NotTo(HaveOccurred())
				_, got, _ := objects.PrefetchObjectArgsForCall(1)
				Expect(got.Info.Bucket.ID).To(Equal("e7bceed5-d2a6-4b0b-b484-cac20e0beb53.4156.1"), "a copy's parts live in its source bucket")
				Expect(got.Info.PlacementRule).To(Equal(rec.Info.PlacementRule), "under the request bucket's placement")

				head := multipart()
				head.Manifest.TailPlacement.Bucket = rec.Info.Bucket
				_, err = serveParts(head, partHead(true, false), part(2))
				Expect(err).NotTo(HaveOccurred())
				_, first, _ := objects.PrefetchObjectArgsForCall(0)
				_, second, _ := objects.PrefetchObjectArgsForCall(1)
				Expect(second).To(BeIdenticalTo(first), "the request's bucket record when the part is in it")
			})
			It("answers InvalidPart past the count, for part 2 of a single-part object, and for a missing or unreadable part head", func() {
				_, err := serveParts(multipart(), partHead(true, false), part(5))
				Expect(err).To(MatchError(op.ErrInvalidPart))
				_, err = serveParts(state(nil), nil, part(2))
				Expect(err).To(MatchError(op.ErrInvalidPart))
				_, err = serveParts(multipart(), partHead(false, false), part(2))
				Expect(err).To(MatchError(op.ErrInvalidPart))
				objects = &opfakes.FakeObjectStore{}
				env.Objects = objects
				objects.PrefetchObjectReturnsOnCall(0, multipart(), nil)
				objects.PrefetchObjectReturnsOnCall(1, nil, op.ErrServiceUnavailable)
				_, _, err = get("k", part(2))
				Expect(err).To(MatchError(op.ErrInvalidPart))
				Expect(errors.Is(err, op.ErrServiceUnavailable)).To(BeFalse(), "radosgw answers InvalidPart whatever the read failed with")
			})
			It("answers part 1 of a single-part object with the whole object and no parts count", func() {
				o, err := serveParts(state(nil), nil, part(1))
				Expect(err).NotTo(HaveOccurred())
				Expect(o.PartsCount).To(BeNil())
				Expect(o.Length).To(BeEquivalentTo(10 << 20))
				Expect(objects.PrefetchObjectCallCount()).To(Equal(1))
			})
			It("answers NoSuchKey for a missing object before it looks for the part", func() {
				_, err := serveParts(state(func(st *op.ObjectState) { st.Exists = false }), nil, part(2))
				Expect(err).To(MatchError(op.ErrNoSuchKey))
			})
			It("parses the Range before it reads the part head", func() {
				_, err := serveParts(multipart(), partHead(true, false), func(o *op.GetObject) { part(9)(o); o.Range = "bytes=5" })
				Expect(err).To(MatchError(op.ErrInvalidRange))
				Expect(objects.PrefetchObjectCallCount()).To(BeZero(), "a Range header turns the prefetch off")
				Expect(objects.StatObjectCallCount()).To(Equal(1), "the multipart head alone")
			})
			It("reports the parts count on a plain GET of a multipart object on Tentacle, not on Squid", func() {
				objects.PrefetchObjectReturns(multipart(), nil)
				o, _, err := get("k", nil)
				Expect(err).NotTo(HaveOccurred())
				Expect(o.PartsCount).To(BeNil())
				env.Zone = tentacle()
				o, _, err = get("k", nil)
				Expect(err).NotTo(HaveOccurred())
				Expect(*o.PartsCount).To(Equal(3))
			})
		})

		Describe("checksum mode", func() {
			const partKey = "multipart.bin.2~vXcCS0UgSATwQOecOwRkZrWyEyux7jO.2"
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
			// single is an object without parts carrying c, multipart the
			// golden three-part object carrying it.
			single := func(c *cksum.Cksum) func() *op.ObjectState {
				return func() *op.ObjectState { return state(func(st *op.ObjectState) { st.Checksum = c }) }
			}
			multipart := func(c *cksum.Cksum) func() *op.ObjectState {
				return func() *op.ObjectState {
					m := decodeGoldenManifest("squid-multipart")
					return state(func(st *op.ObjectState) { st.Manifest, st.Size, st.Checksum = &m, m.ObjSize, c })
				}
			}
			partHead := func(c *cksum.Cksum) *op.ObjectState {
				return &op.ObjectState{Exists: true, Size: 4 << 20, Key: meta.ObjKey{Name: partKey, NS: meta.NSMultipart}, Attrs: map[string][]byte{}, Checksum: c}
			}
			enabled := func(o *op.GetObject) { o.ChecksumMode = "enabled" }
			// serveParts answers the head with head and the part head with
			// partSt.
			serveParts := func(head, partSt *op.ObjectState, mut func(o *op.GetObject)) (*op.GetObject, error) {
				objects.PrefetchObjectReturnsOnCall(0, head, nil)
				objects.PrefetchObjectReturnsOnCall(1, partSt, nil)
				o, _, err := get("k", mut)
				return o, err
			}
			fullObject := func(t cksum.Type, v string) *op.ReadChecksum {
				return &op.ReadChecksum{Type: t, Value: v, ChecksumType: cksum.FullObjectType}
			}
			compositeOf := func(t cksum.Type, v string) *op.ReadChecksum {
				return &op.ReadChecksum{Type: t, Value: v, ChecksumType: cksum.CompositeType}
			}

			DescribeTable("shows the stored checksum only for x-amz-checksum-mode enabled, in any case, without a Range",
				func(mode, rng string, getData bool, want *op.ReadChecksum) {
					o, err := serve(single(crc(0))(), func(o *op.GetObject) { o.ChecksumMode, o.Range, o.GetData = mode, rng, getData })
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
				func(st func() *op.ObjectState, want *op.ReadChecksum) {
					for _, zone := range []op.ZoneInfo{env.Zone, tentacle()} {
						env.Zone = zone
						o, err := serve(st(), enabled)
						Expect(err).NotTo(HaveOccurred(), "release %d", zone.Release())
						Expect(o.Checksum).To(Equal(want), "release %d", zone.Release())
					}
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
				func(c *cksum.Cksum, want *op.ReadChecksum) {
					o, err := serveParts(multipart(sha(composite))(), partHead(c), func(o *op.GetObject) { enabled(o); o.PartNumber = new(2) })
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
				func(st func() *op.ObjectState, want *op.ReadChecksum) {
					o, err := serveParts(st(), nil, func(o *op.GetObject) { enabled(o); o.PartNumber = new(1) })
					Expect(err).NotTo(HaveOccurred())
					Expect(o.State).To(BeIdenticalTo(o.CondState), "no part head was read")
					Expect(o.Checksum).To(Equal(want))
				},
				Entry("a PutObject's record", single(crc(0)), fullObject(cksum.CRC32C, crcArmor)),
				Entry("a composite, which shows nothing", single(sha(composite)), (*op.ReadChecksum)(nil)),
			)
			It("shows nothing on a read it refuses", func() {
				o, err := serve(single(crc(0))(), func(o *op.GetObject) { enabled(o); o.IfNoneMatch = etagAttr })
				Expect(err).To(MatchError(op.ErrNotModified))
				Expect(o.Checksum).To(BeNil())
			})
		})

		Describe("response-* overrides", func() {
			It("refuses them from an anonymous request", func() {
				env.Authz = &opfakes.FakeAuthorizer{}
				objects.PrefetchObjectReturns(state(nil), nil)
				o := &op.GetObject{GetData: true, Sink: sink, ResponseOverrides: map[string]string{"Content-Type": "x"}}
				r := req("k")
				r.Identity = op.Anonymous()
				Expect(op.Run(context.Background(), o, r)).To(MatchError(op.ErrInvalidRequest))
			})
			DescribeTable("refuse a value with a byte C's iscntrl takes",
				func(value string, want error) {
					_, err := serve(state(nil), func(o *op.GetObject) { o.ResponseOverrides = map[string]string{"Content-Type": value} })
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

		It("returns a read error that happens before the first byte, and the sink saw no header", func() {
			objects.PrefetchObjectReturns(state(nil), nil)
			objects.ReadObjectReturns(op.ErrNoSuchKey)
			_, _, err := get("k", nil)
			Expect(err).To(MatchError(op.ErrNoSuchKey))
			Expect(sink.status).To(BeZero())
			Expect(sink.flushed).To(BeFalse())
		})

		Describe("Tentacle's denial message", func() {
			var authz *opfakes.FakeAuthorizer
			BeforeEach(func() {
				authz = &opfakes.FakeAuthorizer{}
				authz.VerifyObjectReturns(op.ErrAccessDenied)
				env.Authz = authz
				objects.PrefetchObjectReturns(state(nil), nil)
			})
			It("names the missing permission on Tentacle", func() {
				env.Zone = tentacle()
				_, _, err := get("k", func(o *op.GetObject) { o.Torrent = true })
				Expect(err).To(MatchError(op.ErrAccessDenied))
				Expect(op.AsError(err).Message).To(Equal("missing s3:GetObjectTorrent permission"))
			})
			It("says nothing on Squid", func() {
				_, _, err := get("k", nil)
				Expect(err).To(MatchError(op.ErrAccessDenied))
				Expect(op.AsError(err).Message).To(BeEmpty())
			})
			It("says nothing for a missing object, which radosgw refuses before verify_permission", func() {
				env.Zone = tentacle()
				objects.PrefetchObjectReturns(state(func(st *op.ObjectState) { st.Exists = false }), nil)
				_, _, err := get("k", nil)
				Expect(op.AsError(err).Message).To(BeEmpty())
			})
			It("leaves a refusal made before verify_permission alone", func() {
				env.Zone = tentacle()
				authz.VerifyObjectReturns(op.BeforeVerify(op.ErrAccessDenied))
				_, _, err := get("k", nil)
				Expect(op.IsBeforeVerify(err)).To(BeTrue())
				Expect(op.AsError(err).Message).To(BeEmpty())
			})
		})

		Describe("a versioned key", func() {
			// resolve sets plain's flags and has the store resolve every
			// read to st.
			resolve := func(flags uint32, st *op.ObjectState) {
				f.rec.Info.Flags |= flags
				objects.StatObjectReturns(st, nil)
				objects.PrefetchObjectReturns(st, nil)
			}
			// read runs o for k naming instance.
			read := func(ctx context.Context, o op.Op, instance string) error {
				r := req("k")
				r.Object.Instance = instance
				return op.Run(ctx, o, r)
			}
			// run reads k in plain, its flags set, naming instance, as a GET
			// or a HEAD, the store resolving the key to st.
			run := func(ctx context.Context, flags uint32, instance string, getData bool, st *op.ObjectState) (*op.GetObject, error) {
				GinkgoHelper()
				resolve(flags, st)
				sink = &captureSink{}
				o := &op.GetObject{GetData: getData, Sink: sink}
				return o, read(ctx, o, instance)
			}
			DescribeTable("names the version the read resolved, null for the null version on a bucket ever versioned",
				func(ctx SpecContext, flags uint32, named, resolved, want string) {
					for _, getData := range []bool{true, false} {
						o, err := run(ctx, flags, named, getData, state(func(st *op.ObjectState) { st.Key.Instance = resolved }))
						Expect(err).NotTo(HaveOccurred())
						Expect(o.VersionID).To(Equal(want), "GetData %v", getData)
					}
				},
				Entry("an enabled bucket's current version, named by none", uint32(meta.BucketVersioned), "", "v2", "v2"),
				Entry("a version named", uint32(meta.BucketVersioned), "v1", "v1", "v1"),
				Entry("a suspended bucket's null current version, named by none", uint32(meta.BucketVersioned|meta.BucketVersionsSuspended), "", "", "null"),
				Entry("an enabled bucket's plain object written before versioning, named by none", uint32(meta.BucketVersioned), "", "", "null"),
				Entry("the null version named", uint32(meta.BucketVersioned), "null", "null", "null"),
				Entry("a bucket never versioned", uint32(0), "", "", ""),
				Entry("the null version named on a bucket never versioned, as radosgw names it", uint32(0), "null", "null", "null"),
				Entry("a version named on a bucket never versioned", uint32(0), "v1", "v1", "v1"),
			)
			It("names the object's version for a partNumber read, not the instance of the part head's key", func(ctx SpecContext) {
				m := decodeGoldenManifest("squid-multipart")
				head := state(func(st *op.ObjectState) {
					st.Manifest, st.Size, st.Key.Instance = &m, m.ObjSize, "v2"
				})
				part := &op.ObjectState{
					Exists: true, Size: 4 << 20, Key: meta.ObjKey{Name: "multipart.bin.2~vXcCS0UgSATwQOecOwRkZrWyEyux7jO.2", NS: meta.NSMultipart},
					Attrs: map[string][]byte{meta.AttrETag: []byte("part2")},
				}
				objects.PrefetchObjectReturnsOnCall(0, head, nil)
				objects.PrefetchObjectReturnsOnCall(1, part, nil)
				o, _, err := get("k", func(o *op.GetObject) { o.PartNumber = new(2) })
				Expect(err).NotTo(HaveOccurred())
				Expect(o.State.Key).To(Equal(part.Key), "the part was read")
				Expect(o.VersionID).To(Equal("v2"))
			})

			Describe("naming a delete marker's own version", func() {
				var (
					authz       *opfakes.FakeAuthorizer
					markerMtime time.Time
				)
				marker := func(instance string) *op.ObjectState {
					st := &op.ObjectState{Key: meta.ObjKey{Name: "k", Instance: instance}, DeleteMarker: true}
					if instance != "" {
						st.Mtime = markerMtime
					}
					return st
				}
				BeforeEach(func() {
					markerMtime = time.Unix(1700000300, 0)
					authz = &opfakes.FakeAuthorizer{}
					authz.VerifyObjectReturns(op.BeforeVerify(op.ErrNoSuchKey))
					env.Authz = authz
				})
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
						Expect(me.LastModified).To(HaveValue(Equal(markerMtime)))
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
					func(ctx SpecContext, instance string, refusal error) {
						authz.VerifyObjectReturns(refusal)
						for _, getData := range []bool{true, false} {
							o, err := run(ctx, meta.BucketVersioned, instance, getData, marker(instance))
							expectMarker(err, instance, true)
							Expect(o.VersionID).To(Equal(instance))
							Expect(objects.ReadObjectCallCount()).To(BeZero())
						}
						Expect(checked(instance)).To(Equal([]policy.Action{policy.S3GetObjectVersion, policy.S3GetObjectVersion}))
					},
					Entry("a version id, refused 404 by read_obj_policy", "m1", op.BeforeVerify(op.ErrNoSuchKey)),
					Entry("the null version, a null delete marker", "null", op.BeforeVerify(op.ErrNoSuchKey)),
					Entry("a version id, refused 403 by read_obj_policy to a requester who may not list", "m1", op.BeforeVerify(op.ErrAccessDenied)),
				)
				DescribeTable("keeps read_obj_policy's answer for a requester refused the version's read",
					func(ctx SpecContext, refusal, versionRefusal error) {
						authz.VerifyObjectReturns(refusal)
						authz.VerifyMarkerInReturns(versionRefusal)
						_, err := run(ctx, meta.BucketVersioned, "m1", true, marker("m1"))
						Expect(err).To(MatchError(refusal))
						Expect(errors.As(err, new(*op.MarkerVersionError))).To(BeFalse(), "no MarkerVersionError: %v", err)
					},
					Entry("404 to one who may list", op.BeforeVerify(op.ErrNoSuchKey), op.ErrAccessDenied),
					Entry("403 to one who may not", op.BeforeVerify(op.ErrAccessDenied), op.ErrAccessDenied),
					Entry("404 when the version's check faults, which is no permission", op.BeforeVerify(op.ErrNoSuchKey), op.ErrInternalError),
				)
				It("passes on a refusal that is not read_obj_policy's without checking the version's read", func(ctx SpecContext) {
					authz.VerifyObjectReturns(op.BeforeVerify(op.ErrUserSuspended))
					_, err := run(ctx, meta.BucketVersioned, "m1", true, marker("m1"))
					Expect(err).To(MatchError(op.ErrUserSuspended))
					Expect(authz.VerifyMarkerInCallCount()).To(BeZero())
				})
				It("answers a NoSuchKey of a version that is no delete marker as it is", func(ctx SpecContext) {
					_, err := run(ctx, meta.BucketVersioned, "v9", true, &op.ObjectState{Key: meta.ObjKey{Name: "k", Instance: "v9"}})
					Expect(err).To(MatchError(op.ErrNoSuchKey))
					Expect(authz.VerifyMarkerInCallCount()).To(BeZero())
				})
				It("answers a current delete marker, named by no version, 404 NoSuchKey", func(ctx SpecContext) {
					_, err := run(ctx, meta.BucketVersioned, "", true, marker(""))
					Expect(err).To(MatchError(op.ErrNoSuchKey))
					Expect(authz.VerifyMarkerInCallCount()).To(BeZero())
				})
				DescribeTable("answers the ACL, tagging and attribute reads 405 too, by their own version actions, without the mtime",
					func(ctx SpecContext, o op.Op, want ...policy.Action) {
						resolve(meta.BucketVersioned, marker("m1"))
						authz.VerifyMarkerInReturns(op.ErrAccessDenied)
						authz.VerifyMarkerInReturnsOnCall(len(want)-1, nil)
						expectMarker(read(ctx, o, "m1"), "m1", false)
						Expect(checked("m1")).To(Equal(want))
					},
					Entry("GetObjectAcl", &op.GetObjectACL{}, policy.S3GetObjectVersionAcl),
					Entry("GetObjectTagging", &op.GetObjectTagging{}, policy.S3GetObjectVersionTagging),
					Entry("GetObjectAttributes, by s3:GetObjectVersion", &op.GetObjectAttributes{}, policy.S3GetObjectVersion),
				)
				It("checks GetObjectAttributes' s3:GetObjectVersion alone on Squid", func(ctx SpecContext) {
					resolve(meta.BucketVersioned, marker("m1"))
					authz.VerifyMarkerInReturns(op.ErrAccessDenied)
					Expect(read(ctx, &op.GetObjectAttributes{}, "m1")).To(MatchError(op.ErrNoSuchKey), "Squid knows no s3:GetObjectVersionAttributes")
					Expect(checked("m1")).To(Equal([]policy.Action{policy.S3GetObjectVersion}))
				})
				DescribeTable("answers GetObjectAttributes 405 on Tentacle only to a requester allowed both of its version actions",
					func(ctx SpecContext, versionErr, attrsErr error, want ...policy.Action) {
						env.Zone = tentacle()
						resolve(meta.BucketVersioned, marker("m1"))
						authz.VerifyMarkerInReturnsOnCall(0, versionErr)
						authz.VerifyMarkerInReturnsOnCall(1, attrsErr)
						err := read(ctx, &op.GetObjectAttributes{}, "m1")
						if versionErr == nil && attrsErr == nil {
							expectMarker(err, "m1", false)
						} else {
							Expect(err).To(MatchError(op.ErrNoSuchKey))
							Expect(errors.As(err, new(*op.MarkerVersionError))).To(BeFalse(), "no MarkerVersionError: %v", err)
						}
						Expect(checked("m1")).To(Equal(want))
					},
					Entry("both allowed", nil, nil, policy.S3GetObjectVersion, policy.S3GetObjectVersionAttributes),
					Entry("s3:GetObjectVersion refused, never asking for the other", op.ErrAccessDenied, nil, policy.S3GetObjectVersion),
					Entry("s3:GetObjectVersionAttributes refused", nil, op.ErrAccessDenied, policy.S3GetObjectVersion, policy.S3GetObjectVersionAttributes),
				)
			})
		})
	})
})
