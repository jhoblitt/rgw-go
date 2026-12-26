//go:build integration

package driver_test

import (
	"context"
	"io"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jhoblitt/rgw-go/internal/driver"
	"github.com/jhoblitt/rgw-go/internal/meta"
	"github.com/jhoblitt/rgw-go/internal/op"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephlink"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephtap"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephtest"
	"github.com/jhoblitt/rgw-go/internal/testutil/rgwpause"
)

// Args are the site's for a radosgw. It finds the zone as open has rgw-go find
// it: as that of the default realm, which the root objects name.
func (c *site) Args() []string {
	return append(c.Site.Args(), "--rgw-zone-id=", "--rgw-zonegroup-id=", "--rgw-zone=", "--rgw-zonegroup=")
}

// startRadosgw starts a radosgw on the site, as rgwpause.Start does, and
// returns it with an S3 client of alice's. It stores what the fixtures leave
// out and radosgw asks for: keys for alice, whom stagePut stores, and for each
// of the buckets its entry point and its zonegroup. radosgw stamps what it
// writes with the real time, so rgw-go's clock in the spec starts there too.
func startRadosgw(ctx context.Context, c *site, buckets ...*op.BucketRecord) (*rgwpause.Gateway, *s3.Client) {
	GinkgoHelper()
	user := meta.NewUserInfo()
	user.UserID, user.DisplayName = meta.UserID{ID: "alice"}, "Alice"
	user.AccessKeys = map[string]meta.AccessKey{"ALICE": {ID: "ALICE", Secret: "secret", Active: true}}
	seedUser(c, user, nil, meta.ObjVersion{Ver: 1, Tag: "alice"})
	for _, rec := range buckets {
		rec.Info.Zonegroup = "zg-ceph-objectstore"
		seedBucket(c, rec.Info, rec.Attrs, meta.ObjVersion{Ver: 1, Tag: "ep"}, meta.ObjVersion{Ver: 1, Tag: "instance"})
	}
	gw := rgwpause.Start(ctx, c)
	return gw, cephtest.S3Client(gw.URL, "ALICE", "secret")
}

var _ = Describe("a radosgw on the driver's site", cephtest.CheckCluster, func() {
	It("puts a version while rgw-go is held before the link of its own, and each serves both", func(ctx SpecContext) {
		c := newPutSite(ctx)
		s := openPutStore(ctx, c, cephlink.Release(), nil, time.Now())
		rec := testBucket(putBucketID, 11)
		rec.Info.Flags |= meta.BucketVersioned
		seedShards(c, rec)
		_, client := startRadosgw(ctx, c, rec)
		bucket, k := aws.String(rec.Info.Bucket.Name), aws.String("k")
		bothServe := func(key meta.ObjKey, body string) {
			GinkgoHelper()
			st, err := s.StatObject(ctx, rec, key)
			Expect(err).NotTo(HaveOccurred())
			Expect(string(readBack(ctx, s, st, 0, st.Size))).To(Equal(body), "from rgw-go")
			got, err := client.GetObject(ctx, &s3.GetObjectInput{Bucket: bucket, Key: k, VersionId: aws.String(key.Instance)})
			Expect(err).NotTo(HaveOccurred())
			b, err := io.ReadAll(got.Body)
			Expect(err).NotTo(HaveOccurred())
			Expect(got.Body.Close()).To(Succeed())
			Expect(string(b)).To(Equal(body), "from radosgw")
		}

		link := c.Tap.On(cephtap.Calls("bucket_link_olh")).Hold()
		ours := meta.ObjKey{Name: "k", Instance: "ours"}
		done := make(chan error, 1)
		go func() {
			_, err := s.PutObject(ctx, rec, ours, strings.NewReader("rgw-go's"), op.PutParams{Attrs: attrsWithACL(alice), Size: 8})
			done <- err
		}()
		held := link.Next(ctx)
		put, err := client.PutObject(ctx, &s3.PutObjectInput{Bucket: bucket, Key: k, Body: strings.NewReader("radosgw's")})
		Expect(err).NotTo(HaveOccurred())
		theirs := meta.ObjKey{Name: "k", Instance: aws.ToString(put.VersionId)}
		Expect(theirs.Instance).NotTo(BeEmpty())
		held.Send()
		Eventually(done).WithContext(ctx).WithTimeout(30 * time.Second).WithPolling(10 * time.Millisecond).Should(Receive(BeNil()))
		settle(s)

		bothServe(ours, "rgw-go's")
		bothServe(theirs, "radosgw's")
		listed, err := client.ListObjectVersions(ctx, &s3.ListObjectVersionsInput{Bucket: bucket})
		Expect(err).NotTo(HaveOccurred())
		Expect(listed.Versions).To(HaveExactElements(
			SatisfyAll(HaveField("VersionId", HaveValue(Equal("ours"))), HaveField("IsLatest", HaveValue(BeTrue()))),
			HaveField("VersionId", HaveValue(Equal(theirs.Instance))),
		), "rgw-go's link came last")
	})

	// A refused delete's relist links the version again behind the removal that
	// the unlink logged. radosgw's replay carries the removal out whatever follows
	// it (docs/ceph-upstream-bugs.md, "radosgw's replay of an OLH log removes a
	// version that a later entry of the same log links"), so on a fleet of both
	// the version is safe only once rgw-go has replayed the log, alone.
	DescribeTable("removes a version that rgw-go's refused delete has listed again, when it replays that log",
		func(ctx SpecContext, both bool) {
			c := newPutSite(ctx)
			s := openPutStore(ctx, c, cephlink.Release(), nil, time.Now())
			rec := testBucket(putBucketID, 11)
			rec.Info.Flags |= meta.BucketVersioned
			seedShards(c, rec)
			gw, client := startRadosgw(ctx, c, rec)
			bucket, k := aws.String(rec.Info.Bucket.Name), aws.String("k")
			v2 := meta.ObjKey{Name: "k", Instance: "v2"}
			for _, in := range []string{"v1", "v2"} {
				_, err := s.PutObject(ctx, rec, meta.ObjKey{Name: "k", Instance: in}, strings.NewReader(in), op.PutParams{Attrs: attrsWithACL(alice), Size: 2})
				Expect(err).NotTo(HaveOccurred())
			}
			Expect(s.UnlinkObjInstanceForTest(ctx, rec, v2, driver.OLHUnlink{SkipUpdate: true})).To(Succeed(), "the delete, its replay to come")
			Expect(s.SetOLHForTest(ctx, rec, v2, driver.OLHLink{KeepVersion: true, SkipUpdate: true})).To(Succeed(), "its relist's link")
			settle(s)

			get := func() error {
				_, err := client.GetObject(ctx, &s3.GetObjectInput{Bucket: bucket, Key: k})
				return err
			}
			if both {
				removal := gw.Hold(rgwpause.At{Pool: c.Place(testDataPool, ""), Object: instanceHeadOID(v2), Step: "exec rgw.obj_remove"})
				done := make(chan error, 1)
				go func() { done <- get() }()
				_, err := removal.Reached(ctx)
				Expect(err).NotTo(HaveOccurred(), "radosgw's removal of the version")
				st, err := s.StatObject(ctx, rec, meta.ObjKey{Name: "k"})
				Expect(err).NotTo(HaveOccurred())
				Expect(st.Key).To(Equal(v2), "rgw-go's replay, which keeps the version")
				Expect(removal.Release()).To(Succeed())
				Eventually(done).WithContext(ctx).WithTimeout(30 * time.Second).Should(Receive(HaveOccurred()))
			} else {
				Expect(get()).NotTo(Succeed())
			}
			Expect(c.Object(testDataPool, "", instanceHeadOID(v2))).To(BeNil())
			st, err := s.StatObject(ctx, rec, meta.ObjKey{Name: "k", Instance: "v1"})
			Expect(err).NotTo(HaveOccurred())
			Expect(string(readBack(ctx, s, st, 0, st.Size))).To(Equal("v1"), "the other version")
		},
		Entry("alone", false),
		Entry("having read it before rgw-go's own replay", true),
	)
})
