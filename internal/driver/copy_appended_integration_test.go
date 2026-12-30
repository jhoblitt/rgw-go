//go:build integration

package driver_test

import (
	"bytes"
	"context"
	"encoding/xml"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	v4 "github.com/aws/aws-sdk-go-v2/aws/signer/v4"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	rgwcls "github.com/jhoblitt/rgw-go/internal/cls/rgw"
	"github.com/jhoblitt/rgw-go/internal/meta"
	"github.com/jhoblitt/rgw-go/internal/op"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephstate"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephtest"
	"github.com/jhoblitt/rgw-go/internal/testutil/rgwpause"
)

// appendTo is alice's AppendObject of data at pos, and the code radosgw answers
// it with, "" for a success.
func appendTo(ctx context.Context, gw *rgwpause.Gateway, bucket, key string, pos int, data []byte) string {
	GinkgoHelper()
	req, err := http.NewRequestWithContext(ctx, http.MethodPut, fmt.Sprintf("%s/%s/%s?append=&position=%d", gw.URL, bucket, key, pos), bytes.NewReader(data))
	Expect(err).NotTo(HaveOccurred())
	const unsigned = "UNSIGNED-PAYLOAD"
	req.Header.Set("X-Amz-Content-Sha256", unsigned)
	Expect(v4.NewSigner().SignHTTP(ctx, aws.Credentials{AccessKeyID: "ALICE", SecretAccessKey: "secret"}, req, unsigned, "s3", "us-east-1", time.Now())).To(Succeed())
	res, err := http.DefaultClient.Do(req)
	Expect(err).NotTo(HaveOccurred())
	defer func() { Expect(res.Body.Close()).To(Succeed()) }()
	b, err := io.ReadAll(res.Body)
	Expect(err).NotTo(HaveOccurred())
	if res.StatusCode == http.StatusOK {
		return ""
	}
	var answer struct{ Code string }
	Expect(xml.Unmarshal(b, &answer)).To(Succeed(), "%d %s", res.StatusCode, b)
	return answer.Code
}

// A radosgw appends under the prefix of the object's manifest, at the part
// number its append attr gives. rgw-go serves no append (docs/differences.md).
var _ = Describe("an object a radosgw appended to", cephtest.CheckCluster, func() {
	var (
		f      *lcSite
		gw     *rgwpause.Gateway
		client *s3.Client
		body   []byte
		other  *op.BucketRecord

		third, fourth []byte
	)
	BeforeEach(func() { third, fourth = []byte("the copy's third"), []byte("the source's third part") })
	// both reads name of bucket through each gateway.
	both := func(ctx context.Context, bucket *op.BucketRecord, name string, want []byte) {
		GinkgoHelper()
		st, err := f.s.StatObject(ctx, bucket, meta.ObjKey{Name: name})
		Expect(err).NotTo(HaveOccurred())
		Expect(st.Exists).To(BeTrue(), "%s in rgw-go", name)
		Expect(bytes.Equal(readBack(ctx, f.s, st, 0, st.Size), want)).To(BeTrue(), "the bytes of %s from rgw-go, %d of %d", name, st.Size, len(want))
		res, err := client.GetObject(ctx, &s3.GetObjectInput{Bucket: aws.String(bucket.Info.Bucket.Name), Key: aws.String(name)})
		Expect(err).NotTo(HaveOccurred(), "%s from radosgw", name)
		b, err := io.ReadAll(res.Body)
		Expect(err).NotTo(HaveOccurred())
		Expect(res.Body.Close()).To(Succeed())
		Expect(bytes.Equal(b, want)).To(BeTrue(), "the bytes of %s from radosgw, %d of %d", name, len(b), len(want))
	}
	remove := func(ctx context.Context, bucket *op.BucketRecord, name string) {
		GinkgoHelper()
		_, err := f.s.DeleteObject(ctx, bucket, meta.ObjKey{Name: name}, op.DeleteParams{Again: permitted})
		Expect(err).NotTo(HaveOccurred())
		settle(f.s)
	}
	copyTo := func(ctx context.Context, bucket *op.BucketRecord, name string, p op.CopyParams) {
		GinkgoHelper()
		src, err := f.s.PrefetchObject(ctx, f.rec, f.key)
		Expect(err).NotTo(HaveOccurred())
		defer src.ReleaseHead()
		p.Attrs = attrsWithACL(attrsOwner)
		_, err = f.s.CopyObject(ctx, src, bucket, meta.ObjKey{Name: name}, p)
		Expect(err).NotTo(HaveOccurred())
		settle(f.s)
	}
	BeforeEach(func(ctx SpecContext) {
		f = newLCSite(ctx)
		other = f.bucket(ctx, "other")
		gw, client = startRadosgw(ctx, f.c)
		first, second := bytes.Repeat([]byte("first"), (5<<20)/5), []byte("the second part")
		Expect(appendTo(ctx, gw, "plain", "k", 0, first)).To(BeEmpty())
		Expect(appendTo(ctx, gw, "plain", "k", len(first), second)).To(BeEmpty())
		body = append(first, second...)
	})

	DescribeTable("gives a copy data of its own, to which nothing is appended", func(ctx SpecContext, bucket, class string, replace bool) {
		to := f.rec
		if bucket == "other" {
			to = other
		}
		copyTo(ctx, to, "copy", op.CopyParams{StorageClass: class, ReplaceAttrs: replace})
		Expect(appendTo(ctx, gw, bucket, "copy", len(body), third)).To(Equal("ObjectNotAppendable"), "an append to the copy")
		Expect(appendTo(ctx, gw, "plain", "k", len(body), fourth)).To(BeEmpty(), "an append to the source")
		both(ctx, to, "copy", body)
		both(ctx, f.rec, "k", append(bytes.Clone(body), fourth...))
		remove(ctx, f.rec, "k")
		rgwpause.Admin(ctx, f.c, "gc", "process", "--include-all")
		both(ctx, to, "copy", body)
		remove(ctx, to, "copy")
		rgwpause.Admin(ctx, f.c, "gc", "process", "--include-all")
		Expect(poolObjects(ctx, f.c, testDataPool, "")).To(BeEmpty())
		Expect(poolObjects(ctx, f.c, coldPool, "")).To(BeEmpty())
	},
		Entry("under another key", "plain", "", false),
		Entry("under another key, with new metadata", "plain", "", true),
		Entry("in another bucket", "other", "", false),
		Entry("in another storage class", "plain", "COLD", false),
	)

	// A radosgw's append then goes on from the manifest that the copy kept.
	DescribeTable("stays one through a copy onto itself that keeps its data", func(ctx SpecContext, replace bool) {
		copyTo(ctx, f.rec, "k", op.CopyParams{ReplaceAttrs: replace, ReplaceTags: true})
		Expect(f.stat(ctx).Attrs).To(HaveKey(meta.AttrAppendPartNum))
		Expect(appendTo(ctx, gw, "plain", "k", len(body), third)).To(BeEmpty())
		both(ctx, f.rec, "k", append(bytes.Clone(body), third...))
		remove(ctx, f.rec, "k")
		rgwpause.Admin(ctx, f.c, "gc", "process", "--include-all")
		Expect(poolObjects(ctx, f.c, testDataPool, "")).To(BeEmpty())
	},
		Entry("with new metadata", true),
		Entry("with its own metadata", false),
	)

	// From the second append on, radosgw stores the ETag with a NUL at its end,
	// which the head's read drops.
	DescribeTable("meets an If-Match with its ETag", func(ctx SpecContext, appends int, nul bool) {
		part := []byte("abcde")
		for key, write := range map[string]func(etag string) error{
			"by-radosgw": func(etag string) error {
				_, err := client.PutObject(ctx, &s3.PutObjectInput{Bucket: aws.String("plain"), Key: aws.String("by-radosgw"), Body: strings.NewReader("new"), IfMatch: &etag})
				return err
			},
			"by-put": func(etag string) error {
				_, err := f.s.PutObject(ctx, f.rec, meta.ObjKey{Name: "by-put"}, strings.NewReader("new"), op.PutParams{Size: 3, IfMatch: etag, Attrs: attrsWithACL(attrsOwner)})
				return err
			},
			"by-copy": func(etag string) error {
				st, err := f.s.StatObject(ctx, f.rec, meta.ObjKey{Name: "by-copy"})
				Expect(err).NotTo(HaveOccurred())
				dest := op.DestConditions{IfMatch: etag}.Holding(st)
				Expect(dest.Check(st)).To(Succeed())
				src, err := f.s.PrefetchObject(ctx, f.rec, f.key)
				Expect(err).NotTo(HaveOccurred())
				defer src.ReleaseHead()
				_, err = f.s.CopyObject(ctx, src, f.rec, meta.ObjKey{Name: "by-copy"}, op.CopyParams{Attrs: attrsWithACL(attrsOwner), Dest: dest})
				return err
			},
		} {
			for i := range appends {
				Expect(appendTo(ctx, gw, "plain", key, i*len(part), part)).To(BeEmpty())
			}
			stored := f.c.Object(testDataPool, "", f.rec.Info.Bucket.Marker+"_"+key).Xattrs[meta.AttrETag]
			Expect(bytes.HasSuffix(stored, []byte{0})).To(Equal(nul), "the stored ETag %q", stored)
			head, err := client.HeadObject(ctx, &s3.HeadObjectInput{Bucket: aws.String("plain"), Key: aws.String(key)})
			Expect(err).NotTo(HaveOccurred())
			Expect(write(aws.ToString(head.ETag))).To(Succeed(), key)
			settle(f.s)
			st, err := f.s.StatObject(ctx, f.rec, meta.ObjKey{Name: key})
			Expect(err).NotTo(HaveOccurred())
			Expect(`"`+st.ETag+`"`).NotTo(Equal(aws.ToString(head.ETag)), "%s wrote over it", key)
		}
	},
		Entry("after one append", 1, false),
		Entry("after two", 2, true),
		Entry("after three", 3, true),
	)

	DescribeTable("is an ordinary object once its data was moved", func(ctx SpecContext, move func(ctx context.Context)) {
		move(ctx)
		Expect(f.listed()).To(Equal([]any{rgwcls.CategoryMain, "COLD"}))
		Expect(appendTo(ctx, gw, "plain", "k", len(body), third)).To(Equal("ObjectNotAppendable"))
		both(ctx, f.rec, "k", body)
		remove(ctx, f.rec, "k")
		rgwpause.Admin(ctx, f.c, "gc", "process", "--include-all")
		Expect(poolObjects(ctx, f.c, testDataPool, "")).To(BeEmpty())
		Expect(poolObjects(ctx, f.c, coldPool, "")).To(BeEmpty())
	},
		Entry("by a copy onto itself in another storage class", func(ctx context.Context) { copyTo(ctx, f.rec, "k", op.CopyParams{StorageClass: "COLD"}) }),
		Entry("by lifecycle", func(ctx context.Context) {
			f.rules(ctx, datedTo("COLD"))
			f.h.Pass(ctx)
			settle(f.s)
		}),
	)
})

// These sources hold what a radosgw's restore from a cloud, its deduplication
// or a release before the tail tag left on them.
var _ = Describe("a copy of an object a radosgw left more on than its data", cephtest.CheckCluster, func() {
	const size = 6 << 20
	var (
		f    *lcSite
		body string
	)
	BeforeEach(func(ctx SpecContext) {
		f = newLCSite(ctx)
		body = strings.Repeat("0123456789abcdef", size/16)
		f.put(ctx, body)
	})
	mark := func(attrs ...string) {
		GinkgoHelper()
		f.c.Edit(testDataPool, "", f.headOID(), func(o *cephstate.Object) {
			for _, name := range attrs {
				o.Xattrs[name] = []byte("a radosgw's")
			}
		})
	}
	// copied copies the key to name and returns the copy as stored, which reads
	// as an ordinary object of the same data.
	copied := func(ctx context.Context, name string, p op.CopyParams) *op.ObjectState {
		GinkgoHelper()
		src, err := f.s.PrefetchObject(ctx, f.rec, f.key)
		Expect(err).NotTo(HaveOccurred())
		defer src.ReleaseHead()
		p.Attrs = attrsWithACL(attrsOwner)
		_, err = f.s.CopyObject(ctx, src, f.rec, meta.ObjKey{Name: name}, p)
		Expect(err).NotTo(HaveOccurred())
		settle(f.s)
		st, err := f.s.StatObject(ctx, f.rec, meta.ObjKey{Name: name})
		Expect(err).NotTo(HaveOccurred())
		Expect(string(readBack(ctx, f.s, st, 0, st.Size))).To(Equal(body))
		en, ok := f.c.Entry(rookIndexPool, "", indexShardOID(f.rec, name), name)
		Expect(ok).To(BeTrue())
		Expect(en.Meta.Category).To(Equal(rgwcls.CategoryMain))
		Expect(st.Manifest.TierType).To(BeEmpty())
		return st
	}
	var cloudAttrs, dedupAttrs []string
	BeforeEach(func() {
		cloudAttrs = []string{
			meta.AttrTransitionTime, meta.AttrCloudTierStorageClass, meta.AttrRestoreStatus, meta.AttrRestoreType,
			meta.AttrRestoreTime, meta.AttrRestoreExpiryDate, meta.AttrRestoreVersionedEpoch, meta.AttrDeleteAt,
		}
		dedupAttrs = []string{meta.AttrSharedManifest, meta.AttrBlake3}
	})
	clean := func(st *op.ObjectState, attrs []string) {
		GinkgoHelper()
		for _, name := range attrs {
			Expect(st.Attrs).NotTo(HaveKey(name))
		}
	}

	DescribeTable("that was restored from a cloud for a time has data of its own and nothing of the cloud", func(ctx SpecContext, name string, p op.CopyParams) {
		mark(meta.AttrTransitionTime, meta.AttrRestoreTime, meta.AttrRestoreVersionedEpoch)
		f.store(restores()[2])
		prefix := f.stat(ctx).Manifest.Prefix
		st := copied(ctx, name, p)
		clean(st, cloudAttrs)
		Expect(st.Manifest.Prefix).NotTo(Equal(prefix))
	},
		Entry("under another key", "copy", op.CopyParams{}),
		Entry("under another key, with new metadata", "copy", op.CopyParams{ReplaceAttrs: true}),
		Entry("in another storage class", "copy", op.CopyParams{StorageClass: "COLD"}),
		Entry("onto itself", "k", op.CopyParams{ReplaceAttrs: true}),
	)

	DescribeTable("that was restored for good shares its data and has nothing of the restore", func(ctx SpecContext, name string) {
		mark(meta.AttrTransitionTime, meta.AttrRestoreTime)
		f.store(restores()[3])
		prefix := f.stat(ctx).Manifest.Prefix
		st := copied(ctx, name, op.CopyParams{})
		clean(st, cloudAttrs)
		Expect(st.Manifest.Prefix).To(Equal(prefix))
	},
		Entry("under another key", "copy"),
		Entry("onto itself", "k"),
	)

	DescribeTable("that was deduplicated does not pass for one", func(ctx SpecContext, name string, p op.CopyParams) {
		mark(dedupAttrs...)
		clean(copied(ctx, name, p), dedupAttrs)
	},
		Entry("under another key", "copy", op.CopyParams{}),
		Entry("in another storage class", "copy", op.CopyParams{StorageClass: "COLD"}),
		Entry("onto itself", "k", op.CopyParams{}),
	)

	It("moves a deduplicated object without the attrs that described its old manifest", func(ctx SpecContext) {
		mark(dedupAttrs...)
		f.rules(ctx, datedTo("COLD"))
		f.h.Pass(ctx)
		Expect(f.listed()).To(Equal([]any{rgwcls.CategoryMain, "COLD"}))
		clean(f.stat(ctx), dedupAttrs)
	})

	It("that has no tail tag has data of its own, which outlives the source", func(ctx SpecContext) {
		f.c.Edit(testDataPool, "", f.headOID(), func(o *cephstate.Object) { delete(o.Xattrs, meta.AttrTailTag) })
		Expect(copied(ctx, "copy", op.CopyParams{}).Manifest.Prefix).NotTo(Equal(f.stat(ctx).Manifest.Prefix))
		_, err := f.s.DeleteObject(ctx, f.rec, f.key, op.DeleteParams{Again: permitted})
		Expect(err).NotTo(HaveOccurred())
		rgwpause.Admin(ctx, f.c, "gc", "process", "--include-all")
		st, err := f.s.StatObject(ctx, f.rec, meta.ObjKey{Name: "copy"})
		Expect(err).NotTo(HaveOccurred())
		Expect(string(readBack(ctx, f.s, st, 0, st.Size))).To(Equal(body))
	})
})
