//go:build integration

package rgwpause_test

import (
	"context"
	"io"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jhoblitt/rgw-go/internal/denc"
	"github.com/jhoblitt/rgw-go/internal/meta"
	"github.com/jhoblitt/rgw-go/internal/op"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephsite"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephstate"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephtap"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephtest"
	"github.com/jhoblitt/rgw-go/internal/testutil/rgwpause"
)

var _ = Describe("an rgw-go and a radosgw on one site", cephtest.CheckCluster, func() {
	var (
		site   *cephsite.Store
		client *s3.Client
		owner  meta.Owner
	)
	BeforeEach(func(ctx SpecContext) {
		user := meta.NewUserInfo()
		user.UserID, user.DisplayName = meta.UserID{ID: "alice"}, "Alice"
		user.AccessKeys = map[string]meta.AccessKey{"ALICE": {Secret: "secret", Active: true}}
		owner = meta.UserOwner(user.UserID)
		zone := meta.NewZone()
		zone.ID, zone.Name = "zone-id", "zone"
		// radosgw needs no name to find a zone called default.
		site = cephsite.New(ctx, cephsite.Config{Zone: zone, ZoneGroup: meta.ZoneGroup{ID: "zonegroup-id", Name: "zonegroup", IsMaster: true}})
		site.AddUser(user)
		client = cephtest.S3Client(rgwpause.Start(ctx, site).URL, "ALICE", "secret")
	})

	// A request to radosgw, by an S3 client.
	put := func(ctx context.Context, bucket, key, body string) {
		GinkgoHelper()
		_, err := client.PutObject(ctx, &s3.PutObjectInput{Bucket: aws.String(bucket), Key: aws.String(key), Body: strings.NewReader(body)})
		Expect(err).NotTo(HaveOccurred())
	}
	get := func(ctx context.Context, bucket, key string) string {
		GinkgoHelper()
		out, err := client.GetObject(ctx, &s3.GetObjectInput{Bucket: aws.String(bucket), Key: aws.String(key)})
		Expect(err).NotTo(HaveOccurred(), "radosgw's GET of %s/%s", bucket, key)
		defer out.Body.Close() //nolint:errcheck // read to its end below
		b, err := io.ReadAll(out.Body)
		Expect(err).NotTo(HaveOccurred())
		return string(b)
	}
	// read is what rgw-go gives of the object, past any cache.
	read := func(ctx context.Context, rec *op.BucketRecord, key string) string {
		GinkgoHelper()
		st, err := site.StatObject(ctx, rec, meta.ObjKey{Name: key})
		Expect(err).NotTo(HaveOccurred())
		Expect(st.Exists).To(BeTrue(), "rgw-go's %s", key)
		var b strings.Builder
		Expect(site.ReadObject(ctx, st, op.ByteRange{Length: st.Size}, &b)).To(Succeed())
		return b.String()
	}

	It("each read, list and overwrite what the other wrote", func(ctx SpecContext) {
		ours := site.AddBucket("by-rgw-go", owner, nil)
		_, err := client.CreateBucket(ctx, &s3.CreateBucketInput{Bucket: aws.String("by-radosgw")})
		Expect(err).NotTo(HaveOccurred())
		theirs, err := site.GetBucket(ctx, "", "by-radosgw")
		Expect(err).NotTo(HaveOccurred())

		for _, rec := range []*op.BucketRecord{ours, theirs} {
			bucket := rec.Info.Bucket.Name
			site.AddObject(rec, meta.ObjKey{Name: "a"}, "rgw-go's a", op.PutParams{})
			put(ctx, bucket, "b", "radosgw's b")
			Expect([]string{get(ctx, bucket, "a"), read(ctx, rec, "b")}).To(Equal([]string{"rgw-go's a", "radosgw's b"}), bucket)

			listed, err := client.ListObjectsV2(ctx, &s3.ListObjectsV2Input{Bucket: aws.String(bucket)})
			Expect(err).NotTo(HaveOccurred())
			Expect(listed.Contents).To(HaveExactElements(HaveField("Key", HaveValue(Equal("a"))), HaveField("Key", HaveValue(Equal("b")))), bucket)
			Expect(site.ListObjects(ctx, rec, op.ListObjectsParams{MaxKeys: 10})).
				To(HaveField("Entries", HaveExactElements(HaveField("Key.Name", "a"), HaveField("Key.Name", "b"))), bucket)

			put(ctx, bucket, "a", "radosgw's a")
			site.AddObject(rec, meta.ObjKey{Name: "b"}, "rgw-go's b", op.PutParams{})
			Expect([]string{read(ctx, rec, "a"), get(ctx, bucket, "b")}).To(Equal([]string{"radosgw's a", "rgw-go's b"}), bucket)
		}
	})

	It("have radosgw serve a whole request while rgw-go is held between two of its own", func(ctx SpecContext) {
		rec, key := site.AddBucket("b", owner, nil), meta.ObjKey{Name: "k"}
		gate := site.Site.Tap.On(cephtap.Writes, site.Site.At(site.Head(rec, key))).Hold()
		done := make(chan error, 1)
		go func() {
			_, err := site.PutObject(ctx, rec, key, strings.NewReader("rgw-go's"), op.PutParams{Size: 8})
			done <- err
		}()
		held := gate.Next(ctx) // rgw-go found no object, and is about to create it
		put(ctx, "b", "k", "radosgw's")
		Expect([]string{get(ctx, "b", "k"), read(ctx, rec, "k")}).To(Equal([]string{"radosgw's", "radosgw's"}))
		Expect(done).NotTo(Receive())

		held.Send()
		Eventually(done).WithContext(ctx).WithTimeout(30 * time.Second).WithPolling(10 * time.Millisecond).Should(Receive(BeNil()))
		Expect(gate.Ops()).To(ConsistOf(HaveField("Err", HaveOccurred())), "the object is there by now, so rgw-go writes it anew")
		Expect([]string{get(ctx, "b", "k"), read(ctx, rec, "k")}).To(Equal([]string{"rgw-go's", "rgw-go's"}))
	})

	It("have radosgw hear of what rgw-go writes to a bucket's record, and not of what a spec does", func(ctx SpecContext) {
		rec := site.AddBucket("b", owner, nil)
		status := func() types.BucketVersioningStatus {
			GinkgoHelper()
			out, err := client.GetBucketVersioning(ctx, &s3.GetBucketVersioningInput{Bucket: aws.String("b")})
			Expect(err).NotTo(HaveOccurred())
			return out.Status
		}
		Expect(status()).To(BeEmpty())
		rec.Info.Flags |= meta.BucketVersioned
		pool, ns, oid := site.Instance(rec.Info.Bucket)
		site.Site.Edit(pool, ns, oid, func(o *cephstate.Object) {
			e := denc.NewEncoder()
			rec.Info.Encode(e, site.Release())
			o.Data = e.Bytes()
		})
		Expect(status()).To(BeEmpty(), "radosgw's cache has the record")
		Expect(site.PutBucketInfo(ctx, rec)).To(Succeed())
		Expect(status()).To(Equal(types.BucketVersioningStatusEnabled))
	})
})
