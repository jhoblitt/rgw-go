//go:build integration

package driver_test

import (
	"context"
	"encoding/json"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jhoblitt/rgw-go/internal/driver"
	"github.com/jhoblitt/rgw-go/internal/meta"
	"github.com/jhoblitt/rgw-go/internal/op"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephtest"
)

// A metadata put stores the document under the version the document carries,
// which is an older one than the record's when an earlier copy is edited and
// put back. The gateway here has its cache on and no watch, so its own notify
// does not reach it.
var _ = Describe("a metadata document put back while its notify is lost", cephtest.CheckCluster, func() {
	const lim = time.Minute
	var (
		s     *driver.Store
		alice meta.UserID
		rec   *op.BucketRecord
	)
	BeforeEach(func(ctx SpecContext) {
		c := newIndexSite(ctx)
		var err error
		s, err = openOn(ctx, c, nil, driver.Options{})
		Expect(err).NotTo(HaveOccurred())
		alice = meta.UserID{ID: "alice"}
		info := meta.NewUserInfo()
		info.UserID = alice
		info.AccessKeys = map[string]meta.AccessKey{"AK": {ID: "AK", Secret: "SK", Active: true}}
		Expect(s.PutUser(ctx, &op.UserRecord{Info: info}, op.PutUserOptions{Exclusive: true})).To(Succeed())
		rec = testBucket("zone-ceph-objectstore.4156.1", 11)
		Expect(driver.WriteInstance(s, ctx, rec.Info, true, meta.ObjVersion{Ver: 1, Tag: "b"})).To(Succeed())
		driver.EnableCacheForTest(s)
	})
	edit := func(doc []byte, change func(info map[string]any), path ...string) []byte {
		GinkgoHelper()
		var d map[string]any
		Expect(json.Unmarshal(doc, &d)).To(Succeed())
		at := d
		for _, p := range path {
			next, ok := at[p].(map[string]any)
			Expect(ok).To(BeTrue(), "%s in %v", p, at)
			at = next
		}
		change(at)
		out, err := json.Marshal(d)
		Expect(err).NotTo(HaveOccurred())
		return out
	}
	type record struct {
		section, key string
		path         []string
		change       func(info map[string]any)
		served       func(ctx context.Context) any
		was, want    any
	}
	for what, of := range map[string]func() record{
		"a user suspended": func() record {
			return record{
				section: "user", key: "alice", was: 0, want: 1,
				change: func(d map[string]any) { d["suspended"] = 1 },
				served: func(ctx context.Context) any {
					u, err := s.GetUser(ctx, alice)
					Expect(err).NotTo(HaveOccurred())
					return int(u.Info.Suspended)
				},
			}
		},
		"an access key given a new secret": func() record {
			return record{
				section: "user", key: "alice", was: "SK", want: "SK2",
				change: func(d map[string]any) {
					keys, ok := d["keys"].([]any)
					Expect(ok && len(keys) == 1).To(BeTrue(), "%v", d["keys"])
					key, ok := keys[0].(map[string]any)
					Expect(ok).To(BeTrue())
					key["secret_key"] = "SK2"
				},
				served: func(ctx context.Context) any {
					u, err := s.GetUserByAccessKey(ctx, "AK")
					Expect(err).NotTo(HaveOccurred())
					return u.Info.AccessKeys["AK"].Secret
				},
			}
		},
		"a bucket given to another user": func() record {
			return record{
				section: "bucket.instance", key: "plain:" + rec.Info.Bucket.ID, was: rec.Info.Owner.String(), want: "bob",
				path:   []string{"bucket_info"},
				change: func(d map[string]any) { d["owner"] = "bob" },
				served: func(ctx context.Context) any {
					b, err := s.GetBucketInstance(ctx, rec.Info.Bucket)
					Expect(err).NotTo(HaveOccurred())
					return b.Info.Owner.String()
				},
			}
		},
	} {
		for version, older := range map[string]bool{"an older version": true, "the version it has": false} {
			It("is what the gateway serves next: "+what+" by a document of "+version, func(ctx SpecContext) {
				r := of()
				doc, err := s.Get(ctx, r.section, r.key)
				Expect(err).NotTo(HaveOccurred())
				put := doc.Version
				if older { // the record is written again meanwhile
					Expect(s.Put(ctx, r.section, r.key, op.MetadataEntry{Data: doc.Data}, op.PutMetadataOptions{})).To(Succeed())
					now, err := s.Get(ctx, r.section, r.key)
					Expect(err).NotTo(HaveOccurred())
					Expect(now.Version.Tag).To(Equal(put.Tag))
					Expect(now.Version.Ver).To(BeNumerically(">", put.Ver))
				}
				Expect(r.served(ctx)).To(Equal(r.was))
				data := edit(doc.Data, r.change, r.path...)
				Expect(s.Put(ctx, r.section, r.key, op.MetadataEntry{Data: data, Version: put}, op.PutMetadataOptions{})).To(Succeed())
				Expect(r.served(ctx)).To(Equal(r.want))
			}, NodeTimeout(lim), GracePeriod(time.Second))
		}
	}
})
