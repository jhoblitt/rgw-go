//go:build integration

package driver_test

import (
	"bytes"
	"context"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"syscall"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"golang.org/x/sync/errgroup"

	"github.com/jhoblitt/rgw-go/internal/authz"
	"github.com/jhoblitt/rgw-go/internal/denc"
	"github.com/jhoblitt/rgw-go/internal/driver"
	"github.com/jhoblitt/rgw-go/internal/meta"
	"github.com/jhoblitt/rgw-go/internal/op"
	"github.com/jhoblitt/rgw-go/internal/tags"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephtest"
)

// The keys of one DeleteObjects judged by their tags over the RADOS store,
// where a name's deletes skip their OLH update until its last
// (docs/differences.md, "DeleteObjects judges each key with the key's tags").
var _ = Describe("DeleteObjects over the RADOS store under a policy naming a tag", cephtest.CheckCluster, func() {
	for _, rel := range []denc.Release{denc.Squid, denc.Tentacle} {
		Describe("on "+rel.String(), cephtest.On(rel), func() {
			var (
				c     *site
				s     *driver.Store
				env   *op.Env
				alice op.Identity
			)
			BeforeEach(func(ctx SpecContext) {
				c = newPutSite(ctx)
				s = openPutStore(ctx, c, rel, map[string]string{"rgw_cache_enabled": "false"}, time.Date(2026, 12, 22, 12, 0, 0, 0, time.UTC))
				env = s.Env()
				env.Authz = authz.New(authz.DefaultConfig(rel))
				u := meta.NewUserInfo()
				u.UserID, u.DisplayName = meta.UserID{ID: "alice"}, "Alice"
				alice = op.Identity{User: &u, Owner: initiator, OpMask: op.OpTypeAll}
			})
			AfterEach(func() { settle(s) })

			const (
				denyOn = `{"Version":"2012-10-17","Statement":[{"Effect":"Deny","Principal":"*","Action":"s3:DeleteObject*",` +
					`"Resource":"arn:aws:s3:::b/*","Condition":{"StringEquals":{`
				denyTagged = denyOn + `"s3:ExistingObjectTag/protected":"true"}}}]}`
				denyAgent  = denyOn + `"aws:UserAgent":"nobody"}}}]}`
			)

			// bucket creates b with flags and policy, none when empty.
			bucket := func(ctx context.Context, flags uint32, policy string) *op.BucketRecord {
				GinkgoHelper()
				attrs := attrsWithACL(initiator)
				if policy != "" {
					attrs[op.AttrIAMPolicy] = []byte(policy)
				}
				rec, err := s.CreateBucket(ctx, op.CreateBucketParams{
					Name: "b", Owner: initiator, Zonegroup: "zg-ceph-objectstore",
					Placement: meta.PlacementRule{Name: "default-placement"}, Attrs: attrs, Exclusive: true,
				})
				Expect(err).NotTo(HaveOccurred())
				rec.Info.Flags |= flags
				rec.Info.Quota = meta.Quota{MaxSize: -1, MaxObjects: -1, Enabled: true}
				Expect(s.PutBucketInfo(ctx, rec)).To(Succeed())
				rec, err = s.GetBucket(ctx, "", "b")
				Expect(err).NotTo(HaveOccurred())
				return rec
			}
			put := func(ctx context.Context, rec *op.BucketRecord, key meta.ObjKey, protected bool) {
				GinkgoHelper()
				attrs := attrsWithACL(initiator)
				if protected {
					var set tags.Set
					Expect(set.Add("protected", "true", tags.MaxObjectTags)).To(Succeed())
					attrs[tags.Attr] = encode(set)
				}
				_, err := s.PutObject(ctx, rec, key, bytes.NewReader([]byte("x")), op.PutParams{Attrs: attrs, Size: 1})
				Expect(err).NotTo(HaveOccurred(), "the put of %s", key)
				settle(s)
			}
			// deleteKeys deletes keys, at most maxAIO at once, and returns each
			// key's error.
			deleteKeys := func(ctx context.Context, maxAIO string, keys ...meta.ObjKey) map[meta.ObjKey]error {
				GinkgoHelper()
				results := map[meta.ObjKey]error{}
				entries := make([]op.DeleteObjectsEntry, len(keys))
				for i, k := range keys {
					entries[i].Key = k
				}
				o := &op.DeleteObjects{
					Parse:  func([]byte) ([]op.DeleteObjectsEntry, error) { return entries, nil },
					Status: func(err error) { Expect(err).NotTo(HaveOccurred()) },
					Begin:  func() error { return nil },
					Result: func(res op.DeleteResult) { results[res.Key] = res.Err },
				}
				e := *env
				e.Conf = conf(map[string]string{"rgw_multi_obj_del_max_aio": maxAIO})
				Expect(op.Run(ctx, o, &op.Request{
					Method: http.MethodPost, Bucket: "b", Identity: alice, Env: &e,
					Header: http.Header{"Content-Length": {"1"}}, Query: url.Values{"delete": {""}}, Body: strings.NewReader("x"), ContentLength: 1,
				})).To(Succeed())
				settle(s)
				Expect(results).To(HaveLen(len(keys)))
				return results
			}

			// The deletes of v3 and v2 leave the OLH naming v3 until the
			// name's last delete, whose check must read v1, current by then.
			It("judges a key naming no version by the version its request's earlier deletes left current", func(ctx SpecContext) {
				rec := bucket(ctx, meta.BucketVersioned, denyTagged)
				v := func(instance string) meta.ObjKey { return meta.ObjKey{Name: "k", Instance: instance} }
				put(ctx, rec, v("v1"), true)
				put(ctx, rec, v("v2"), false)
				put(ctx, rec, v("v3"), false)
				results := deleteKeys(ctx, "1", v("v3"), v("v2"), v(""))
				Expect(results[v("v3")]).NotTo(HaveOccurred())
				Expect(results[v("v2")]).NotTo(HaveOccurred())
				Expect(results[v("")]).To(MatchError(op.ErrAccessDenied), "v1, protected, is current")
				st, err := s.StatObject(ctx, rec, v(""))
				Expect(err).NotTo(HaveOccurred())
				Expect(st.Key.Instance).To(Equal("v1"), "no delete marker over v1")
			})
			It("judges each version named by its own tags, whichever is current", func(ctx SpecContext) {
				rec := bucket(ctx, meta.BucketVersioned, denyTagged)
				v := func(instance string) meta.ObjKey { return meta.ObjKey{Name: "k", Instance: instance} }
				put(ctx, rec, v("v1"), true)
				put(ctx, rec, v("v2"), false)
				results := deleteKeys(ctx, "16", v("v1"), v(""))
				Expect(results[v("v1")]).To(MatchError(op.ErrAccessDenied))
				Expect(results[v("")]).NotTo(HaveOccurred(), "v2, untagged, is current")
				marker, err := s.StatObject(ctx, rec, v(""))
				Expect(err).NotTo(HaveOccurred())
				Expect(marker.DeleteMarker).To(BeTrue())
				Expect(deleteKeys(ctx, "1", v("v1"))[v("v1")]).To(MatchError(op.ErrAccessDenied), "under a delete marker")
				Expect(s.StatObject(ctx, rec, v("v1"))).To(HaveField("Exists", BeTrue()))
			})
			It("refuses and keeps a key whose head the check cannot read", func(ctx SpecContext) {
				rec := bucket(ctx, 0, denyTagged)
				key := meta.ObjKey{Name: "k"}
				put(ctx, rec, key, false)
				c.FailNextRead(testDataPool, "", rec.Info.Bucket.Marker+"_k", syscall.EIO)
				Expect(deleteKeys(ctx, "1", key)[key]).To(MatchError(op.ErrAccessDenied))
				Expect(s.StatObject(ctx, rec, key)).To(HaveField("Exists", BeTrue()))
			})

			// reads deletes a thousand keys of a bucket under policy and
			// returns the read ops their heads and the bucket's index took.
			reads := func(ctx context.Context, policy string) (heads, index int) {
				GinkgoHelper()
				rec := bucket(ctx, 0, policy)
				keys := make([]meta.ObjKey, 1000)
				shards := map[string]bool{}
				var puts errgroup.Group
				puts.SetLimit(16)
				for i := range keys {
					keys[i].Name = fmt.Sprintf("key%04d", i)
					shards[indexShardOID(rec, keys[i].Name)] = true
					puts.Go(func() error {
						_, err := s.PutObject(ctx, rec, keys[i], strings.NewReader("x"), op.PutParams{Attrs: attrsWithACL(initiator), Size: 1})
						return err
					})
				}
				Expect(puts.Wait()).To(Succeed())
				settle(s)
				c.ResetCounters()
				for k, err := range deleteKeys(ctx, "16", keys...) {
					Expect(err).NotTo(HaveOccurred(), "%s", k)
				}
				for _, k := range keys {
					heads += c.Reads(testDataPool, "", rec.Info.Bucket.Marker+"_"+k.Name)
				}
				for oid := range shards {
					index += c.Reads(rookIndexPool, "", oid)
				}
				AddReportEntry("reads of 1000 keys", fmt.Sprintf("heads %d, index %d", heads, index))
				return heads, index
			}
			DescribeTable("reads each key's head once more only when a policy names a tag",
				func(ctx SpecContext, policy string, heads int) {
					gotHeads, gotIndex := reads(ctx, policy)
					Expect(gotHeads).To(Equal(heads), "head reads")
					Expect(gotIndex).To(BeZero(), "index reads")
				},
				Entry("no policy", "", 1000),
				Entry("a policy naming no tag", denyAgent, 1000),
				Entry("a policy naming a tag", denyTagged, 2000),
			)
		})
	}
})
