//go:build integration

package op_test

import (
	"context"
	"net/http"
	"strings"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jhoblitt/rgw-go/internal/meta"
	"github.com/jhoblitt/rgw-go/internal/op"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephtap"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephtest"
)

var _ = Describe("the writes that create a head on a versioned bucket", cephtest.CheckCluster, func() {
	// writeFunc runs one of the writes as requester's request for k in
	// plain, naming instance, and returns the key it stored and the version id
	// it reported.
	type writeFunc func(ctx context.Context, instance string) (meta.ObjKey, string, error)
	var (
		f         *writeFixture
		requester op.Identity
		writes    map[string]writeFunc
	)
	BeforeEach(func(ctx SpecContext) {
		f = newMPSite(ctx)
		requester = f.alice
		writes = map[string]writeFunc{"PutObject": func(ctx context.Context, instance string) (meta.ObjKey, string, error) {
			r := f.req(http.MethodPut, "plain", "k")
			r.Object.Instance, r.Identity = instance, requester
			o := &op.PutObject{Body: strings.NewReader("x"), Size: 1}
			if err := op.Run(ctx, o, r); err != nil {
				return meta.ObjKey{}, "", err
			}
			return f.stat(ctx, "k").Key, o.VersionID, nil
		}, "CopyObject": func(ctx context.Context, instance string) (meta.ObjKey, string, error) {
			r := f.req(http.MethodPut, "plain", "k")
			r.Object.Instance, r.Identity = instance, requester
			o := f.copyOf("small")
			if err := op.Run(ctx, o, r); err != nil {
				return meta.ObjKey{}, "", err
			}
			return f.stat(ctx, "k").Key, o.VersionID, nil
		}, "CompleteMultipartUpload": func(ctx context.Context, instance string) (meta.ObjKey, string, error) {
			up := f.site().AddUpload(f.rec, meta.ObjKey{Name: "k"}, op.UploadParams{Attrs: map[string][]byte{meta.AttrACL: f.aliceACL}}, "x")
			r := f.bodyReq(http.MethodPost, "k", completeDoc(xmlPart("1", md5Hex([]byte("x")))))
			r.Object.Instance, r.Identity = instance, requester
			o := &op.CompleteMultipart{UploadID: up.ID}
			if err := op.Run(ctx, o, r); err != nil {
				return meta.ObjKey{}, "", err
			}
			return f.stat(ctx, "k").Key, o.VersionID, nil
		}}
	})

	DescribeTable("write the plain object, or the null version, on a bucket whose versioning is not enabled, ignoring a versionId",
		func(ctx SpecContext, flags uint32, wantID string) {
			if flags != 0 {
				f.setBucketFlags(ctx, flags)
			}
			for name, w := range writes {
				for _, instance := range []string{"", "null", "v1"} {
					key, id, err := w(ctx, instance)
					Expect(err).NotTo(HaveOccurred(), "%s naming %q", name, instance)
					Expect(key).To(Equal(meta.ObjKey{Name: "k"}), "%s naming %q", name, instance)
					Expect(id).To(Equal(wantID), "%s naming %q", name, instance)
				}
			}
		},
		Entry("never versioned, where the object has no version id", uint32(0), ""),
		Entry("suspended, where the null version's id is null", flagsSuspended, "null"),
	)
	It("report the version a completion's store answers with, which for a completion it finishes is the version that completion wrote", func(ctx SpecContext) {
		// complete runs a completion of up, a new version as its request sees the
		// bucket, and returns the version id it reported.
		complete := func(ctx context.Context, up *op.Upload) string {
			GinkgoHelper()
			o := &op.CompleteMultipart{UploadID: up.ID}
			Expect(op.Run(ctx, o, f.bodyReq(http.MethodPost, up.Key.Name, completeDoc(xmlPart("1", md5Hex([]byte("x"))))))).To(Succeed())
			return o.VersionID
		}
		// recorded is an upload of key whose completion under flags wrote its
		// version, which it returns, and died before it removed the upload.
		recorded := func(ctx context.Context, key string, flags uint32) (*op.Upload, string) {
			GinkgoHelper()
			f.setBucketFlags(ctx, flags)
			up := f.site().AddUpload(f.rec, meta.ObjKey{Name: key}, op.UploadParams{Attrs: map[string][]byte{meta.AttrACL: f.aliceACL}}, "x")
			f.site().Site.On(cephtap.Calls("obj_remove"), f.at(f.uploadOf(key, up.ID))).Refuse(cephtap.EIO)
			return up, complete(ctx, up)
		}
		up, wrote := recorded(ctx, "k", flagsEnabled)
		Expect(wrote).To(MatchRegexp(instanceForm))
		Expect(complete(ctx, up)).To(Equal(wrote))
		up, wrote = recorded(ctx, "k2", flagsSuspended)
		Expect(wrote).To(Equal("null"))
		f.setBucketFlags(ctx, flagsEnabled)
		Expect(complete(ctx, up)).To(Equal("null"), "a recorded null version")
	})
	It("write a new version on a bucket whose versioning is enabled, ignoring a versionId, and report its id", func(ctx SpecContext) {
		f.setBucketFlags(ctx, flagsEnabled)
		for name, w := range writes {
			seen := map[string]bool{}
			for _, instance := range []string{"", "null", "v1"} {
				key, id, err := w(ctx, instance)
				Expect(err).NotTo(HaveOccurred(), "%s naming %q", name, instance)
				Expect(key.Name).To(Equal("k"))
				Expect(key.Instance).To(MatchRegexp(instanceForm), "%s naming %q", name, instance)
				Expect(id).To(Equal(key.Instance), "%s naming %q", name, instance)
				Expect(seen).NotTo(HaveKey(key.Instance), "%s writes a new instance each time", name)
				seen[key.Instance] = true
			}
		}
	})
	DescribeTable("write a bucket with object lock as its versioning has it, leaving the lock to the store",
		func(ctx SpecContext, flags uint32, wantID string) {
			f.setBucketFlags(ctx, flags)
			for name, w := range writes {
				key, id, err := w(ctx, "")
				Expect(err).NotTo(HaveOccurred(), name)
				Expect(key.Name).To(Equal("k"), name)
				Expect(id).To(MatchRegexp(wantID), name)
			}
		},
		Entry("versioned with object lock, a new version", flagsLocked, instanceForm),
		Entry("suspended with object lock, the null version", flagsLocked|uint32(meta.BucketVersionsSuspended), "^null$"),
		Entry("the object-lock flag alone, which radosgw never writes, the plain object", uint32(meta.BucketObjLockEnabled), "^$"),
	)

	Describe("CopyObject's source", func() {
		// copyReading is alice's copy of plain's small, naming instance, whose
		// read resolves to resolved.
		copyReading := func(ctx context.Context, instance, resolved string) *op.CopyObject {
			GinkgoHelper()
			if resolved != "" && resolved != "null" {
				f.putVersion(ctx, "small", resolved, "the data of "+resolved)
			}
			want, err := f.store.StatObject(ctx, f.rec, meta.ObjKey{Name: "small", Instance: instance})
			Expect(err).NotTo(HaveOccurred())
			Expect(want.Key.Instance).To(Equal(resolved))
			o := f.copyOf("small")
			o.SrcKey.Instance = instance
			Expect(op.Run(ctx, o, f.req(http.MethodPut, "plain", "k"))).To(Succeed())
			Expect(f.stat(ctx, "k").Attrs[meta.AttrETag]).To(Equal(want.Attrs[meta.AttrETag]), "the copy is of the version read")
			return o
		}

		DescribeTable("is the version read, named by its bucket's versioning",
			func(ctx SpecContext, flags uint32, instance, resolved, want string) {
				if flags != 0 {
					f.setBucketFlags(ctx, flags)
				}
				Expect(copyReading(ctx, instance, resolved).SrcVersionID).To(Equal(want))
			},
			Entry("a version named", flagsEnabled, "v1", "v1", "v1"),
			Entry("the version current on the key, which the read followed to", flagsEnabled, "", "v2", "v2"),
			Entry("the null version current on the key", flagsEnabled, "", "", "null"),
			Entry("the null version named on a suspended bucket", flagsSuspended, "null", "null", "null"),
			Entry("an object of a bucket never versioned", uint32(0), "", "", ""),
			Entry("the null version named on a bucket never versioned", uint32(0), "null", "null", ""),
		)
		It("is named by the source bucket's versioning, not the destination's", func(ctx SpecContext) {
			_, err := f.store.CreateBucket(ctx, op.CreateBucketParams{
				Name: "versioned", Owner: f.alice.Owner, Placement: meta.PlacementRule{Name: "default-placement"},
				Attrs: map[string][]byte{meta.AttrACL: f.aliceACL},
			})
			Expect(err).NotTo(HaveOccurred())
			rec, err := f.store.GetBucket(ctx, "", "versioned")
			Expect(err).NotTo(HaveOccurred())
			rec.Info.Flags |= flagsSuspended
			Expect(f.store.PutBucketInfo(ctx, rec)).To(Succeed())
			f.site().AddObject(rec, meta.ObjKey{Name: "small"}, "x", op.PutParams{Attrs: map[string][]byte{meta.AttrACL: f.aliceACL}})
			o := f.copyOf("small")
			o.SrcBucket = "versioned"
			Expect(op.Run(ctx, o, f.req(http.MethodPut, "plain", "k"))).To(Succeed())
			Expect(o.SrcVersionID).To(Equal("null"))
			Expect(o.VersionID).To(BeEmpty(), "plain was never versioned")
		})
	})

	Describe("an append", func() {
		appendTo := func(ctx context.Context, r *op.Request) error {
			return op.Run(ctx, &op.PutObject{Body: failingReader{}, Size: 1, Append: true}, r)
		}
		DescribeTable("is 409 InvalidBucketState on a bucket whose versioning was ever enabled, as RGWPutObj::execute answers, before the body is read",
			func(ctx SpecContext, flags uint32) {
				f.setBucketFlags(ctx, flags)
				Expect(appendTo(ctx, f.req(http.MethodPut, "plain", "k"))).To(MatchError(op.ErrInvalidBucketState))
				Expect(f.stat(ctx, "k").Exists).To(BeFalse())
			},
			Entry("enabled", flagsEnabled),
			Entry("suspended", flagsSuspended),
			Entry("with object lock, which radosgw refuses so ahead of any lock", flagsLocked),
		)
		It("is 409 on a versioned bucket with a default encryption, which radosgw's append never applies", func(ctx SpecContext) {
			f.setBucketAttrs(ctx, map[string][]byte{op.AttrBucketEncryption: encryptionAttr(aesEncryption())})
			f.setBucketFlags(ctx, flagsEnabled)
			Expect(appendTo(ctx, f.req(http.MethodPut, "plain", "k"))).To(MatchError(op.ErrInvalidBucketState))
		})
		DescribeTable("is 501 NotImplemented on a bucket whose versioning was never enabled, where rgw-go does not append",
			func(ctx SpecContext, flags uint32) {
				if flags != 0 {
					f.setBucketFlags(ctx, flags)
				}
				Expect(appendTo(ctx, f.req(http.MethodPut, "plain", "k"))).To(MatchError(op.ErrNotImplemented))
				Expect(f.stat(ctx, "k").Exists).To(BeFalse())
			},
			Entry("no flags", uint32(0)),
			Entry("the suspended flag alone, which radosgw takes for an unversioned bucket", uint32(meta.BucketVersionsSuspended)),
		)
		It("is refused only once the requester is authorized", func(ctx SpecContext) {
			f.setBucketFlags(ctx, flagsEnabled)
			r := f.req(http.MethodPut, "plain", "k")
			r.Identity = f.bob
			Expect(appendTo(ctx, r)).To(MatchError(op.ErrAccessDenied))
		})
		It("is refused after the quota, which execute checks first", func(ctx SpecContext) {
			f.setBucketFlags(ctx, flagsEnabled)
			editBucket(ctx, f.store, func(rec *op.BucketRecord) {
				rec.Info.Quota.Enabled, rec.Info.Quota.MaxObjects = true, 1 // small
			})
			Expect(appendTo(ctx, f.req(http.MethodPut, "plain", "k"))).To(MatchError(op.ErrQuotaExceeded))
		})
	})
})
