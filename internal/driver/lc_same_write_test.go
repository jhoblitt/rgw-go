//go:build integration

package driver_test

import (
	"bytes"
	"cmp"
	"context"
	"fmt"
	"maps"
	"math"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/onsi/gomega/gbytes"

	"github.com/jhoblitt/rgw-go/internal/acl"
	rgwcls "github.com/jhoblitt/rgw-go/internal/cls/rgw"
	"github.com/jhoblitt/rgw-go/internal/denc"
	"github.com/jhoblitt/rgw-go/internal/driver"
	"github.com/jhoblitt/rgw-go/internal/lifecycle"
	"github.com/jhoblitt/rgw-go/internal/meta"
	"github.com/jhoblitt/rgw-go/internal/op"
	"github.com/jhoblitt/rgw-go/internal/radosclient"
	"github.com/jhoblitt/rgw-go/internal/tags"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephstate"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephtap"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephtest"
)

// A version whose attrs were written after it was linked, and one whose data
// was written again since it was listed, over one key k of a bucket ever
// versioned: the lifecycle acts on the first and leaves the second.
var _ = Describe("the lifecycle pass on a version written since it was linked", cephtest.CheckCluster, func() {
	const suspended = meta.BucketVersioned | meta.BucketVersionsSuspended
	for _, r := range []denc.Release{denc.Squid, denc.Tentacle} {
		Describe(fmt.Sprintf("on %s", r), cephtest.On(r), func() {
			var (
				c     *site
				clk   *specClock
				s     *driver.Store // the gateway whose worker runs
				other *driver.Store // the gateway the clients write through
				h     *driver.LCHarness
				alice op.Identity
			)
			// The spec's clock starts at the hosts' time: the class stamps a
			// pending op by the OSD's, and tells the age of one the spec stages by
			// it.
			BeforeEach(func(ctx SpecContext) {
				c = newPutSite(ctx)
				editRoot(c, meta.PeriodOID("period-ceph-objectstore", 1), meta.DecodePeriod, func(p *meta.Period) {
					p.PeriodConfig.BucketQuota = meta.Quota{MaxSize: -1, MaxObjects: -1}
				})
				clk = &specClock{t: time.Now().UTC().Truncate(time.Second)}
				kv := map[string]string{
					"rgw_lc_debug_interval": "10", "rgw_lc_max_objs": "1", "rgw_lc_max_wp_worker": "1", "rgw_cache_enabled": "false",
					// A listing reads every shard, and k is in one.
					"rgw_override_bucket_index_max_shards": "1",
				}
				var err error
				s, err = openOn(ctx, c, kv, driver.Options{Release: &r})
				Expect(err).NotTo(HaveOccurred())
				other, err = openOn(ctx, c, kv, driver.Options{Release: &r})
				Expect(err).NotTo(HaveOccurred())
				for _, st := range []*driver.Store{s, other} {
					driver.SetClock(st, clk.Now)
					driver.SetCondSleepForTest(st, func(context.Context, time.Duration) error { return nil })
				}
				h = s.LCHarnessForTest(clk.Now)
				u := meta.NewUserInfo()
				u.UserID, u.DisplayName = meta.UserID{ID: "alice"}, "Alice"
				alice = op.Identity{User: &u, Owner: initiator, OpMask: op.OpTypeAll}
			})
			// A listing sends its suggestions to the index past its end.
			AfterEach(func() {
				for _, st := range []*driver.Store{s, other} {
					settle(st)
					settleSuggestions(st)
				}
			})
			record := func(ctx context.Context) *op.BucketRecord {
				GinkgoHelper()
				rec, err := other.GetBucket(ctx, "", "b")
				Expect(err).NotTo(HaveOccurred())
				return rec
			}
			create := func(ctx context.Context, flags uint32, rule lifecycle.Rule) {
				GinkgoHelper()
				rec, err := s.CreateBucket(ctx, op.CreateBucketParams{
					Name: "b", Owner: initiator, Zonegroup: "zg-ceph-objectstore", Placement: meta.PlacementRule{Name: "default-placement"},
					Attrs: attrsWithACL(initiator), Exclusive: true,
				})
				Expect(err).NotTo(HaveOccurred())
				rec.Info.Flags |= flags
				Expect(s.PutBucketInfo(ctx, rec)).To(Succeed())
				Expect(s.PutBucketAttrs(ctx, record(ctx), map[string][]byte{op.AttrLC: lcAttr(rule)}, nil)).To(Succeed())
				Expect(s.SetEntry(ctx, record(ctx))).To(Succeed())
			}
			// version is k's version instance, "" the null one as a write
			// names it.
			version := func(instance string) meta.ObjKey { return meta.ObjKey{Name: "k", Instance: instance} }
			// put writes k's version instance, in place where it exists, as
			// radosgw's PUT ?versionId= of a suspended bucket does.
			putAt := func(ctx context.Context, instance, data string, attrs map[string][]byte, mtime time.Time) {
				GinkgoHelper()
				a := attrsWithACL(initiator)
				maps.Copy(a, attrs)
				_, err := other.PutObject(ctx, record(ctx), version(instance), strings.NewReader(data), op.PutParams{Attrs: a, Size: int64(len(data)), Mtime: mtime})
				Expect(err).NotTo(HaveOccurred())
				settle(other)
			}
			put := func(ctx context.Context, instance string, attrs map[string][]byte) {
				GinkgoHelper()
				putAt(ctx, instance, "v", attrs, time.Time{})
			}
			stat := func(ctx context.Context, instance string) *op.ObjectState {
				GinkgoHelper()
				if instance == "" {
					instance = meta.NullInstance
				}
				st, err := other.StatObject(ctx, record(ctx), version(instance))
				Expect(err).NotTo(HaveOccurred())
				return st
			}
			setAttrs := func(ctx context.Context, instance string, set map[string][]byte, rm ...string) {
				GinkgoHelper()
				Expect(other.SetObjectAttrs(ctx, stat(ctx, instance), set, rm)).To(Succeed())
				settle(other)
			}
			note := func() map[string][]byte { return map[string][]byte{meta.AttrMetaPrefix + "note": []byte("n\x00")} }
			hold := func(status string) map[string][]byte {
				return map[string][]byte{meta.AttrObjectLegalHold: encode(meta.ObjectLegalHold{Status: status})}
			}
			tagged := func(v string) map[string][]byte {
				return map[string][]byte{tags.Attr: encode(tags.Set{Tags: []tags.Tag{{Key: "keep", Value: v}}})}
			}
			// olhHead is the oid of k's OLH head, and shard the index shard of k.
			olhHead := func(ctx context.Context) string { return record(ctx).Info.Bucket.Marker + "_k" }
			shard := func(ctx context.Context) string { return indexShardOID(record(ctx), "k") }
			// setHead has edit change k's OLH head past the gateways, its mtime
			// kept unless edit sets it.
			setHead := func(ctx context.Context, edit func(o *cephstate.Object)) {
				GinkgoHelper()
				c.Edit(testDataPool, "", olhHead(ctx), edit)
			}
			// drift is a radosgw gateway's removal of a pending attr from k's
			// OLH head, which stamps the head with its clock's time.
			drift := func(ctx context.Context) {
				GinkgoHelper()
				c.Apply(testDataPool, "", olhHead(ctx), func(w *radosclient.WriteOp, _ denc.Release) {
					w.RmXattr(meta.AttrOLHPendingPrefix + "00000000000000000radosgwpending")
					w.SetMtime(clk.Now())
				})
			}
			// diedAfterInit leaves on k's head, which has no OLH, what a write of a
			// radosgw gateway that dies after its OLH init leaves there: a pending
			// attr, an olh.info that names the head itself, an empty olh.ver and new
			// tags, one of them the write tag
			// (https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/driver/rados/rgw_rados.cc#L7799-L7910 at v19.2.7,
			// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/driver/rados/rgw_rados.cc#L8462-L8573 at v20.2.4).
			diedAfterInit := func(ctx context.Context) {
				GinkgoHelper()
				at := clk.Now()
				self := meta.OLHInfo{Target: meta.Obj{Bucket: record(ctx).Info.Bucket, Key: version("")}}
				setHead(ctx, func(o *cephstate.Object) {
					Expect(o.Xattrs).To(HaveKey(meta.AttrIDTag))
					Expect(o.Xattrs).NotTo(HaveKey(meta.AttrOLHIDTag), "the head has an OLH")
					maps.Copy(o.Xattrs, map[string][]byte{
						meta.AttrIDTag: []byte(meta.NewOLHTag()), meta.AttrOLHIDTag: []byte(meta.NewOLHTag()),
						meta.AttrOLHInfo: encodeAt(self, r), meta.AttrOLHVer: {},
						meta.AttrOLHPendingPrefix + meta.NewOLHOpTag(at): encodeAt(meta.OLHPendingInfo{Time: at}, r),
					})
				})
			}
			// asRadosgw takes the pending attrs off k's OLH head, if it has any: a
			// radosgw gateway's head write carries none.
			asRadosgw := func(ctx context.Context) {
				GinkgoHelper()
				pending := func(n string, _ []byte) bool { return strings.HasPrefix(n, meta.AttrOLHPendingPrefix) }
				o := c.Object(testDataPool, "", olhHead(ctx))
				if o == nil || !slices.ContainsFunc(slices.Collect(maps.Keys(o.Xattrs)), func(n string) bool { return pending(n, nil) }) {
					return
				}
				setHead(ctx, func(o *cephstate.Object) { maps.DeleteFunc(o.Xattrs, pending) })
			}
			list := func(ctx context.Context) []op.ObjectEntry {
				GinkgoHelper()
				settle(s)
				settle(other)
				res, err := other.ListObjects(ctx, record(ctx), op.ListObjectsParams{MaxKeys: 1000, ListVersions: true})
				Expect(err).NotTo(HaveOccurred())
				settleSuggestions(other)
				return res.Entries
			}
			// versions is k's versions as listed, newest first: each one's
			// instance, "null" for the null version and "DM" for a delete
			// marker, its storage class unless STANDARD, and "*" for the
			// current one.
			versions := func(ctx context.Context) []string {
				GinkgoHelper()
				out := []string{}
				for _, e := range list(ctx) {
					v := e.Key.Instance
					switch {
					case e.DeleteMarker:
						v = "DM"
					case v == "":
						v = meta.NullInstance
					}
					if e.StorageClass != "" && e.StorageClass != meta.StorageClassStandard {
						v += " " + e.StorageClass
					}
					if e.IsLatest {
						v += "*"
					}
					out = append(out, v)
				}
				return out
			}
			pass := func(ctx context.Context) {
				GinkgoHelper()
				settle(s)
				h.Pass(ctx)
				settle(s)
			}
			// at runs do once, when the pass reaches step, and returns whether
			// it ran.
			at := func(step driver.LCStep, do func(ctx context.Context)) *bool {
				ran := new(bool)
				h.SetHook(func(ctx context.Context, got driver.LCStep, _ meta.ObjKey) {
					defer GinkgoRecover()
					if got == step && !*ran {
						*ran = true
						do(ctx)
					}
				})
				return ran
			}
			noncurrent := func() lifecycle.Rule {
				return lifecycle.Rule{ID: "noncurrent", Status: "Enabled", NoncurExpiration: lifecycle.Expiration{Days: "1"}}
			}

			// shapes are the actions on a version: the bucket's flags and rule,
			// the versions put, oldest first, the one written since, and what
			// the versions then are.
			type shape struct {
				name   string
				flags  uint32
				rule   lifecycle.Rule
				puts   []string
				target string
				want   []string
			}
			shapes := func() []shape {
				return []shape{
					{"an expiration, by a delete marker", meta.BucketVersioned, expireRule("expire", ""), []string{"v1"}, "v1", []string{"DM*", "v1"}},
					{"an expiration of a null version, by the null delete marker", suspended, expireRule("expire", ""), []string{"v0", ""}, "", []string{"DM*", "v0"}},
					{"a noncurrent expiration", meta.BucketVersioned, noncurrent(), []string{"v1", "v2"}, "v1", []string{"v2*"}},
					{"a noncurrent expiration of a null version", suspended, noncurrent(), []string{"", "v2"}, "", []string{"v2*"}},
					{"a transition", meta.BucketVersioned, transitionTo("move", "", "COLD"), []string{"v1"}, "v1", []string{"v1 COLD*"}},
					{"a transition of a null version", suspended, transitionTo("move", "", "COLD"), []string{"v0", ""}, "", []string{"null COLD*", "v0"}},
					{"a noncurrent transition", meta.BucketVersioned, noncurrentTo("move", "COLD"), []string{"v1", "v2"}, "v1", []string{"v2*", "v1 COLD"}},
					{"a noncurrent transition of a null version", suspended, noncurrentTo("move", "COLD"), []string{"", "v2"}, "", []string{"v2*", "null COLD"}},
				}
			}
			setUp := func(ctx context.Context, sh shape, flags uint32) {
				GinkgoHelper()
				create(ctx, sh.flags|flags, sh.rule)
				for _, v := range sh.puts {
					put(ctx, v, tagged("no"))
					clk.Advance(time.Second)
				}
			}
			// editEntries has edit change k's entries in the index, by their
			// index keys, but for the OLH entry.
			editEntries := func(ctx context.Context, edit func(idx string, en *rgwcls.DirEntry)) {
				GinkgoHelper()
				settle(other)
				encoded := func(en rgwcls.DirEntry) []byte {
					e := denc.NewEncoder()
					en.Encode(e, r)
					return e.Bytes()
				}
				oid := shard(ctx)
				for idx, v := range c.Object(rookIndexPool, "", oid).Omap {
					if strings.Contains(idx, "1001_") {
						continue
					}
					d := denc.NewDecoder(v)
					en := rgwcls.DecodeDirEntry(d)
					Expect(d.Err()).NotTo(HaveOccurred())
					was := encoded(en)
					edit(idx, &en)
					if !bytes.Equal(encoded(en), was) {
						c.PutEntry(rookIndexPool, "", oid, idx, en)
					}
				}
			}
			// upload uploads the one part of an upload of k's version instance
			// and returns its completion.
			upload := func(ctx context.Context, instance string) (complete func(ctx context.Context) error) {
				GinkgoHelper()
				up, err := other.CreateUpload(ctx, record(ctx), version(""), op.UploadParams{
					Owner: initiator, OwnerName: "Alice", Placement: meta.PlacementRule{Name: "default-placement"}, Attrs: attrsWithACL(initiator),
				})
				Expect(err).NotTo(HaveOccurred())
				part, err := other.PutPart(ctx, up, 1, strings.NewReader("v"), op.PutParams{Attrs: attrsWithACL(initiator), Size: 1})
				Expect(err).NotTo(HaveOccurred())
				settle(other)
				up.Key = version(instance)
				return func(ctx context.Context) error {
					_, err := other.Complete(ctx, up, []op.CompletePart{{Number: 1, ETag: `"` + part.ETag + `"`}})
					settle(other)
					return err
				}
			}

			Describe("acts on a version whose attrs alone were written since", func() {
				run := func(ctx context.Context, instance string, o op.Op, query, body string) {
					GinkgoHelper()
					if instance == "" {
						instance = meta.NullInstance
					}
					env := other.Env()
					env.Authz, env.Now = op.OwnerOnly{}, clk.Now
					req := &op.Request{
						Method: http.MethodPut, Bucket: "b", Object: version(instance), Identity: alice, Env: env,
						Header: http.Header{"Content-Length": {strconv.Itoa(len(body))}}, Query: url.Values{query: {""}},
						Body: strings.NewReader(body), ContentLength: int64(len(body)),
					}
					Expect(op.Run(ctx, o, req)).To(Succeed(), o.Name())
					settle(other)
				}
				type attrWrite struct {
					name  string
					flags uint32
					write func(ctx context.Context, instance string)
				}
				writes := func() []attrWrite {
					return []attrWrite{
						{"SetObjectAttrs", 0, func(ctx context.Context, v string) { setAttrs(ctx, v, note()) }},
						{"PutObjectTagging", 0, func(ctx context.Context, v string) {
							run(ctx, v, &op.PutObjectTagging{Set: tags.Set{Tags: []tags.Tag{{Key: "a", Value: "b"}}}}, "tagging", "")
						}},
						{"DeleteObjectTagging", 0, func(ctx context.Context, v string) { run(ctx, v, &op.DeleteObjectTagging{}, "tagging", "") }},
						{"PutObjectAcl", 0, func(ctx context.Context, v string) {
							run(ctx, v, &op.PutObjectACL{Build: func(p acl.Policy) (acl.Policy, error) { return p, nil }}, "acl", "")
						}},
						{"PutObjectRetention", meta.BucketObjLockEnabled, func(ctx context.Context, v string) {
							run(ctx, v, &op.PutObjectRetention{}, "retention", "<Retention><Mode>GOVERNANCE</Mode><RetainUntilDate>"+
								clk.Now().Add(2*time.Second).Format("2006-01-02T15:04:05Z")+"</RetainUntilDate></Retention>")
						}},
						{"PutObjectLegalHold, set and lifted", meta.BucketObjLockEnabled, func(ctx context.Context, v string) {
							run(ctx, v, &op.PutObjectLegalHold{}, "legal-hold", "<LegalHold><Status>ON</Status></LegalHold>")
							run(ctx, v, &op.PutObjectLegalHold{}, "legal-hold", "<LegalHold><Status>OFF</Status></LegalHold>")
						}},
					}
				}
				for _, sh := range shapes() {
					for _, w := range writes() {
						It(sh.name+" after "+w.name, func(ctx SpecContext) {
							setUp(ctx, sh, w.flags)
							w.write(ctx, sh.target)
							clk.Advance(lcDay)
							pass(ctx)
							Expect(versions(ctx)).To(Equal(sh.want))
						})
					}

					// An attr write that takes the head's mtime over a second is
					// refused by no condition on the listed one.
					It(sh.name+" after an attr write that crosses a second", func(ctx SpecContext) {
						create(ctx, sh.flags, sh.rule)
						clk.Advance(time.Second - time.Nanosecond)
						for _, v := range sh.puts {
							put(ctx, v, nil)
						}
						before := stat(ctx, sh.target).Mtime
						setAttrs(ctx, sh.target, note())
						Expect(stat(ctx, sh.target).Mtime.Unix()).To(Equal(before.Unix() + 1))
						clk.Advance(lcDay)
						pass(ctx)
						Expect(versions(ctx)).To(Equal(sh.want))
					})
				}

				It("both the versions a transition finds, one written since and one not, at the mtimes they were put with", func(ctx SpecContext) {
					create(ctx, meta.BucketVersioned, noncurrentTo("move", "COLD"))
					for _, v := range []string{"v1", "v2", "v3"} {
						put(ctx, v, nil)
					}
					was := stat(ctx, "v1").Mtime
					setAttrs(ctx, "v1", note())
					clk.Advance(lcDay)
					pass(ctx)
					Expect(versions(ctx)).To(Equal([]string{"v3*", "v2 COLD", "v1 COLD"}))
					Expect(stat(ctx, "v1").Mtime).To(BeTemporally("==", was))
				})
			})

			Describe("under object lock", func() {
				DescribeTable("keeps a version held or retained since",
					func(ctx SpecContext, attrs func() map[string][]byte) {
						create(ctx, meta.BucketVersioned|meta.BucketObjLockEnabled, noncurrent())
						put(ctx, "v1", nil)
						put(ctx, "v2", nil)
						setAttrs(ctx, "v1", attrs())
						clk.Advance(lcDay)
						pass(ctx)
						Expect(versions(ctx)).To(Equal([]string{"v2*", "v1"}))
						setAttrs(ctx, "v1", hold("OFF"), meta.AttrObjectRetention)
						clk.Advance(lcDay)
						pass(ctx)
						Expect(versions(ctx)).To(Equal([]string{"v2*"}), "once released")
					},
					Entry("a legal hold", func() map[string][]byte { return hold("ON") }),
					Entry("a GOVERNANCE retention", func() map[string][]byte {
						return map[string][]byte{meta.AttrObjectRetention: encode(meta.ObjectRetention{Mode: "GOVERNANCE", RetainUntil: clk.Now().Add(time.Hour)})}
					}),
				)

				DescribeTable("keeps a version, its attrs written once already, that a hold lands on",
					func(ctx SpecContext, step driver.LCStep, null bool) {
						target, flags := "v1", uint32(meta.BucketVersioned)
						if null {
							target, flags = "", suspended
						}
						create(ctx, flags|meta.BucketObjLockEnabled, noncurrent())
						put(ctx, target, nil)
						put(ctx, "v2", nil)
						setAttrs(ctx, target, note())
						clk.Advance(lcDay)
						ran := at(step, func(ctx context.Context) { setAttrs(ctx, target, hold("ON")) })
						pass(ctx)
						Expect(*ran).To(BeTrue())
						Expect(versions(ctx)).To(HaveLen(2))
						Expect(stat(ctx, target).Attrs).To(HaveKeyWithValue(meta.AttrObjectLegalHold, hold("ON")[meta.AttrObjectLegalHold]))
					},
					Entry("before the read again", driver.LCStepDecided, false),
					Entry("after the read again, which the removal's Expect refuses", driver.LCStepReread, false),
					Entry("after the bucket's read again", driver.LCStepRechecked, false),
					Entry("on a null version, before the read again", driver.LCStepDecided, true),
					Entry("on a null version, after the read again", driver.LCStepReread, true),
				)
			})

			for _, sh := range shapes() {
				It("leaves to the next pass, of "+sh.name+", a version whose attrs land after its read again", func(ctx SpecContext) {
					setUp(ctx, sh, 0)
					setAttrs(ctx, sh.target, note())
					clk.Advance(lcDay)
					before := versions(ctx)
					ran := at(driver.LCStepReread, func(ctx context.Context) { setAttrs(ctx, sh.target, tagged("yes")) })
					pass(ctx)
					Expect(*ran).To(BeTrue())
					Expect(versions(ctx)).To(Equal(before))
					clk.Advance(lcDay)
					pass(ctx)
					Expect(versions(ctx)).To(Equal(sh.want))
				})

				It("leaves, of "+sh.name+", a version an attr write took out of the rule's filter", func(ctx SpecContext) {
					sh := sh
					sh.rule.Filter = lifecycle.Filter{Tags: tags.Set{Tags: []tags.Tag{{Key: "keep", Value: "no"}}}}
					setUp(ctx, sh, 0)
					setAttrs(ctx, sh.target, tagged("yes"))
					clk.Advance(lcDay)
					before := versions(ctx)
					pass(ctx)
					Expect(versions(ctx)).To(Equal(before))
				})

				// The same bytes in place: the null version by any gateway, and a
				// named one by a radosgw gateway on a suspended bucket, which
				// keeps the versionId a PUT, a copy or a completion names
				// (docs/differences.md, "A write's versionId is ignored"). The
				// ETag stays, and the versioned epoch until the write links.
				Describe("leaves, of "+sh.name+", a version written again with the same bytes", func() {
					rewritten := func(ctx context.Context, wrote time.Time) {
						GinkgoHelper()
						st := stat(ctx, sh.target)
						Expect(st.Exists).To(BeTrue(), "the version written")
						Expect(st.Mtime).To(BeTemporally("==", wrote), "at its own mtime")
						Expect(st.Attrs[meta.AttrStorageClass]).NotTo(Equal([]byte("COLD")))
						for _, e := range list(ctx) {
							if e.Key.Instance == sh.target && !e.DeleteMarker {
								Expect(e.IsLatest).To(BeTrue(), "current")
								Expect(e.Mtime).To(BeTemporally("==", wrote))
								return
							}
						}
						Fail("the version written is not listed")
					}
					suspend := func(ctx context.Context) {
						GinkgoHelper()
						rec := record(ctx)
						rec.Info.Flags |= suspended
						Expect(other.PutBucketInfo(ctx, rec)).To(Succeed())
					}
					// Each writer puts the version first, and returns the write
					// of the same bytes, ready to run.
					type writer = func(ctx context.Context) (again func(ctx context.Context))
					byPut := func(ctx context.Context) func(context.Context) {
						put(ctx, sh.target, nil)
						return func(ctx context.Context) { put(ctx, sh.target, nil) }
					}
					byCopy := func(ctx context.Context) func(context.Context) {
						put(ctx, sh.target, nil)
						return func(ctx context.Context) {
							GinkgoHelper()
							from := version(sh.target)
							if sh.target == "" {
								from.Instance = meta.NullInstance
							}
							src, err := other.PrefetchObject(ctx, record(ctx), from)
							Expect(err).NotTo(HaveOccurred())
							defer src.ReleaseHead()
							_, err = other.CopyObject(ctx, src, record(ctx), version(sh.target), op.CopyParams{Attrs: attrsWithACL(initiator), ReplaceAttrs: true})
							Expect(err).NotTo(HaveOccurred())
							settle(other)
						}
					}
					byUpload := func(ctx context.Context) func(context.Context) {
						GinkgoHelper()
						Expect(upload(ctx, sh.target)(ctx)).To(Succeed())
						complete := upload(ctx, sh.target)
						return func(ctx context.Context) {
							GinkgoHelper()
							Expect(complete(ctx)).To(Succeed())
						}
					}
					// start is the shape's versions, the target put by w, all
					// due, on a bucket suspended since.
					start := func(ctx context.Context, w writer) (again func(ctx context.Context)) {
						GinkgoHelper()
						create(ctx, sh.flags, sh.rule)
						for _, v := range sh.puts {
							if v == sh.target {
								again = w(ctx)
							} else {
								put(ctx, v, nil)
							}
							clk.Advance(time.Second)
						}
						suspend(ctx)
						clk.Advance(lcDay)
						return again
					}
					DescribeTable("between its listing and its read again", func(ctx SpecContext, w writer) {
						again := start(ctx, w)
						wrote := clk.Now()
						ran := at(driver.LCStepDecided, again)
						pass(ctx)
						Expect(*ran).To(BeTrue())
						rewritten(ctx, wrote)
					},
						Entry("a put", byPut),
						Entry("a copy onto itself", byCopy),
						Entry("a completion of the same parts", byUpload),
					)
					for _, w := range []struct {
						name   string
						before string // the class method whose write is held back
					}{
						{"head written and its index completion still to come", "bucket_complete_op"},
						{"index completion made and its link still to come", "bucket_link_olh"},
					} {
						DescribeTable("the write's "+w.name, func(ctx SpecContext, wr writer, byRadosgw bool) {
							again := start(ctx, wr)
							wrote := clk.Now()
							c.On(cephtap.Writes, cephtap.Calls(w.before)).Before(func(context.Context, cephtap.Op) {
								if byRadosgw {
									asRadosgw(ctx)
								}
								h.Pass(ctx)
								settle(s)
							}).Send()
							again(ctx)
							rewritten(ctx, wrote)
						},
							Entry("a radosgw gateway's put", byPut, true),
							Entry("a put", byPut, false),
							Entry("a radosgw gateway's copy onto itself", byCopy, true),
							Entry("a copy onto itself", byCopy, false),
							Entry("a radosgw gateway's completion of the same parts", byUpload, true),
							Entry("a completion of the same parts", byUpload, false),
						)
					}
				})
			}

			// A page's entries may be acted on long after the page was listed.
			It("keeps a null version written again with the same bytes, and linked, long before the action on its listing", func(ctx SpecContext) {
				create(ctx, suspended, expireRule("expire", ""))
				put(ctx, "v0", nil)
				put(ctx, "", nil)
				clk.Advance(lcDay)
				ran := at(driver.LCStepDecided, func(ctx context.Context) {
					put(ctx, "", nil)
					clk.Advance(2 * time.Hour)
				})
				pass(ctx)
				Expect(*ran).To(BeTrue())
				Expect(versions(ctx)).To(Equal([]string{"null*", "v0"}))
			})

			DescribeTable("leaves a version written again with other bytes at the listed mtime, as a system request's rgwx-mtime gives it",
				func(ctx SpecContext, rule lifecycle.Rule) {
					create(ctx, suspended, rule)
					put(ctx, "v1", nil)
					was := stat(ctx, "v1").Mtime
					clk.Advance(lcDay)
					ran := at(driver.LCStepDecided, func(ctx context.Context) { putAt(ctx, "v1", "other", nil, was) })
					pass(ctx)
					Expect(*ran).To(BeTrue())
					Expect(versions(ctx)).To(Equal([]string{"v1*"}))
				},
				Entry("an expiration", expireRule("expire", "")),
				Entry("a transition", transitionTo("move", "", "COLD")),
			)

			// The marker's Expect is the null version's, which none of these
			// writes.
			DescribeTable("writes no null delete marker over a version written after the read again, by a radosgw gateway's versionId",
				func(ctx SpecContext, instance, data string, after time.Duration) {
					create(ctx, meta.BucketVersioned, expireRule("expire", ""))
					put(ctx, "v1", nil)
					rec := record(ctx)
					rec.Info.Flags |= suspended
					Expect(other.PutBucketInfo(ctx, rec)).To(Succeed())
					was := stat(ctx, "v1").Mtime
					clk.Advance(lcDay)
					ran := at(driver.LCStepReread, func(ctx context.Context) { putAt(ctx, instance, data, nil, was.Add(after)) })
					pass(ctx)
					Expect(*ran).To(BeTrue())
					Expect(versions(ctx)[0]).To(Equal(instance + "*"))
				},
				Entry("the version itself, with the same bytes", "v1", "v", lcDay),
				Entry("the version itself, with other bytes at the same mtime", "v1", "other", time.Duration(0)),
				Entry("another, with the same bytes", "v2", "v", lcDay),
			)

			// The attr write then leaves a new tag, and the removal another
			// mtime: a write of the data whose link is still to come leaves the
			// same.
			It("leaves a null version whose attrs were written after a radosgw gateway moved its head's mtime, until a link lists it again", func(ctx SpecContext) {
				create(ctx, suspended, noncurrent())
				put(ctx, "", nil)
				clk.Advance(time.Minute)
				put(ctx, "v2", nil)
				drift(ctx)
				setAttrs(ctx, "", note())
				clk.Advance(3 * lcDay)
				pass(ctx)
				Expect(versions(ctx)).To(Equal([]string{"v2*", "null"}))
				_, err := other.DeleteObject(ctx, record(ctx), version("v2"), op.DeleteParams{})
				Expect(err).NotTo(HaveOccurred())
				settle(other)
				put(ctx, "v3", nil)
				clk.Advance(lcDay)
				pass(ctx)
				Expect(versions(ctx)).To(Equal([]string{"v3*"}))
			})

			// A null write in flight whose head the key's OLH init has written
			// since leaves the head and the entry the same.
			It("leaves a null version put before its key had an OLH, on whose entry a stopped gateway left an op, until its attrs are written", func(ctx SpecContext) {
				create(ctx, suspended, noncurrent())
				put(ctx, "", nil)
				put(ctx, "v2", nil)
				newRGWWriter(c, other, record(ctx), r, "").Prepare(ctx)
				clk.Advance(3 * lcDay)
				pass(ctx)
				Expect(versions(ctx)).To(Equal([]string{"v2*", "null"}))
				setAttrs(ctx, "", note())
				clk.Advance(lcDay)
				pass(ctx)
				Expect(versions(ctx)).To(Equal([]string{"v2*"}), "the attr write's completion says what the head holds")
			})
			It("removes a null version put to a key with an OLH though a stopped gateway left an op pending on its entry and a radosgw gateway moved its head's mtime", func(ctx SpecContext) {
				create(ctx, suspended, noncurrent())
				put(ctx, "v0", nil)
				put(ctx, "", nil)
				put(ctx, "v2", nil)
				newRGWWriter(c, other, record(ctx), r, "").Prepare(ctx)
				clk.Advance(time.Minute)
				drift(ctx)
				pass(ctx)
				Expect(versions(ctx)).To(Equal([]string{"v2*"}))
			})

			It("removes a null version whose upload's completion is replayed, which writes nothing", func(ctx SpecContext) {
				create(ctx, suspended, noncurrent())
				complete := upload(ctx, "")
				Expect(complete(ctx)).To(Succeed())
				put(ctx, "v2", nil)
				clk.Advance(lcDay)
				ran := at(driver.LCStepDecided, func(ctx context.Context) {
					Expect(complete(ctx)).NotTo(Succeed(), "the upload is gone, which CompleteMultipartUpload answers from the object")
				})
				pass(ctx)
				Expect(*ran).To(BeTrue())
				Expect(versions(ctx)).To(Equal([]string{"v2*"}))
			})

			// A write of the data that has not linked is acknowledged once it
			// has, so a pass that runs meanwhile, or acts long after on what it
			// listed before, may remove none of it.
			Describe("keeps a write the listing did not show", func() {
				// A window is just before the write of the class method before.
				type window struct{ name, before string }
				windows := func() []window {
					return []window{
						{"before its index completion", "bucket_complete_op"},
						{"before its link", "bucket_link_olh"},
					}
				}
				// during runs do once, at w of write, which byRadosgw makes a
				// radosgw gateway's.
				during := func(ctx context.Context, w window, byRadosgw bool, write, do func()) {
					GinkgoHelper()
					held := c.On(cephtap.Writes, cephtap.Calls(w.before)).Before(func(context.Context, cephtap.Op) {
						if byRadosgw {
							asRadosgw(ctx)
						}
						do()
						settle(s)
					}).Send()
					write()
					Expect(held.Hits()).To(Equal(1))
				}
				kept := func(ctx context.Context, instance, data string) {
					GinkgoHelper()
					st := stat(ctx, instance)
					Expect(st.Exists).To(BeTrue(), "the data of a write acknowledged; listed: %v", versions(ctx))
					Expect(st.Size).To(BeEquivalentTo(len(data)))
					Expect(st.Attrs[meta.AttrStorageClass]).NotTo(Equal([]byte("COLD")))
				}
				named := func(instance string) string {
					if instance == "" {
						return "the null version"
					}
					return "a named version"
				}
				by := func(radosgw bool) string {
					if radosgw {
						return "a radosgw gateway"
					}
					return "rgw-go"
				}

				for _, w := range windows() {
					for _, target := range []string{"", "v1"} {
						for _, radosgw := range []bool{true, false} {
							// An op pending on the list entry has the listing answer
							// the entry with the head's values.
							for _, data := range []string{"v", "other"} {
								It(fmt.Sprintf("of %q over %s by %s, %s, its list entry left with a stopped gateway's op", data, named(target), by(radosgw), w.name), func(ctx SpecContext) {
									create(ctx, suspended, noncurrent())
									put(ctx, target, nil)
									newRGWWriter(c, other, record(ctx), r, target).Prepare(ctx)
									clk.Advance(time.Second)
									put(ctx, "v2", nil)
									clk.Advance(lcDay)
									during(ctx, w, radosgw, func() { putAt(ctx, target, data, nil, time.Time{}) }, func() { h.Pass(ctx) })
									kept(ctx, target, data)
								})
							}
						}
						It(fmt.Sprintf("under a legal hold, over %s, %s", named(target), w.name), func(ctx SpecContext) {
							create(ctx, suspended|meta.BucketObjLockEnabled, noncurrent())
							put(ctx, target, nil)
							newRGWWriter(c, other, record(ctx), r, target).Prepare(ctx)
							put(ctx, "v2", nil)
							clk.Advance(lcDay)
							during(ctx, w, true, func() { putAt(ctx, target, "other", hold("ON"), time.Time{}) }, func() { h.Pass(ctx) })
							kept(ctx, target, "other")
						})
					}
					for _, off := range []time.Duration{-24 * time.Hour, -2 * time.Hour, -time.Minute, 2 * time.Hour} {
						It(fmt.Sprintf("by a gateway whose clock is %s off, %s", off, w.name), func(ctx SpecContext) {
							create(ctx, suspended, noncurrent())
							put(ctx, "", nil)
							put(ctx, "v2", nil)
							clk.Advance(3 * lcDay)
							during(ctx, w, true, func() { putAt(ctx, "", "v", nil, clk.Now().Add(off)) }, func() { h.Pass(ctx) })
							kept(ctx, "", "v")
						})
					}
					for _, had := range []bool{false, true} {
						for _, radosgw := range []bool{true, false} {
							It(fmt.Sprintf("of the null version by %s, %s, from the null delete marker over a named version, the key's null version before it %v", by(radosgw), w.name, had), func(ctx SpecContext) {
								create(ctx, suspended, expireRule("expire", ""))
								if had {
									put(ctx, "", nil)
								}
								put(ctx, "v1", nil)
								clk.Advance(lcDay)
								during(ctx, w, radosgw, func() { putAt(ctx, "", "other", nil, time.Time{}) }, func() { h.Pass(ctx) })
								kept(ctx, "", "other")
							})
						}
					}
				}

				// The link of v2 copies the null version's entry, the attr
				// write's op with it, to the list, where nothing clears it.
				It("where an attr write in flight as a newer version linked left its op on the list entry", func(ctx SpecContext) {
					create(ctx, suspended, noncurrent())
					put(ctx, "v0", nil)
					put(ctx, "", nil)
					clk.Advance(time.Second)
					during(ctx, windows()[0], false, func() { setAttrs(ctx, "", note()) }, func() {
						_, err := s.PutObject(ctx, record(ctx), version("v2"), strings.NewReader("w"), op.PutParams{Attrs: attrsWithACL(initiator), Size: 1})
						Expect(err).NotTo(HaveOccurred())
					})
					clk.Advance(lcDay)
					during(ctx, windows()[1], true, func() { putAt(ctx, "", "other", nil, time.Time{}) }, func() { h.Pass(ctx) })
					kept(ctx, "", "other")
				})

				// docs/ceph-upstream-bugs.md, "radosgw's OLH init, replay and
				// repair set back the mtime of a null write landing after their
				// read".
				for _, w := range windows() {
					It("whose head a radosgw gateway set back to the mtime of the version it replaced, "+w.name, func(ctx SpecContext) {
						create(ctx, suspended, noncurrent())
						put(ctx, "", nil)
						put(ctx, "v2", nil)
						was := stat(ctx, "").Mtime
						clk.Advance(lcDay)
						during(ctx, w, true, func() { put(ctx, "", nil) }, func() {
							setHead(ctx, func(o *cephstate.Object) { o.Mtime = was })
							h.Pass(ctx)
						})
						kept(ctx, "", "v")
					})
				}

				// The init gives the head a tag no index op carries, and the
				// null version's entry has the listed one until the write
				// completes.
				It("to a key without an OLH, before its index completion, as another write's OLH init gives the head a tag", func(ctx SpecContext) {
					create(ctx, suspended, expireRule("expire", ""))
					put(ctx, "", nil)
					clk.Advance(lcDay)
					ran := at(driver.LCStepDecided, func(ctx context.Context) {
						during(ctx, windows()[0], false, func() { put(ctx, "", nil) }, func() {
							diedAfterInit(ctx)
							h.SetHook(nil)
							h.Pass(ctx)
						})
					})
					pass(ctx)
					Expect(*ran).To(BeTrue())
					kept(ctx, "", "v")
				})
				for _, late := range []time.Duration{time.Minute, 2 * time.Hour} {
					// The key's first null write after its removal starts its
					// epochs again.
					It(fmt.Sprintf("after the key was removed whole, %s before the action", late), func(ctx SpecContext) {
						create(ctx, suspended, expireRule("expire", ""))
						put(ctx, "", nil)
						clk.Advance(lcDay)
						ran := at(driver.LCStepDecided, func(ctx context.Context) {
							_, err := other.DeleteObject(ctx, record(ctx), version(meta.NullInstance), op.DeleteParams{})
							Expect(err).NotTo(HaveOccurred())
							settle(other)
							put(ctx, "", nil)
							clk.Advance(late)
						})
						pass(ctx)
						Expect(*ran).To(BeTrue())
						kept(ctx, "", "v")
					})
					// No write of a null version of a key without an OLH links,
					// so its epoch is 0 before and after.
					for _, a := range []struct {
						name string
						rule lifecycle.Rule
					}{{"an expiration", expireRule("expire", "")}, {"a transition", transitionTo("move", "", "COLD")}} {
						It(fmt.Sprintf("to a key without an OLH, %s before %s", late, a.name), func(ctx SpecContext) {
							create(ctx, suspended, a.rule)
							put(ctx, "", nil)
							clk.Advance(lcDay)
							var wrote time.Time
							ran := at(driver.LCStepDecided, func(ctx context.Context) {
								wrote = clk.Now()
								put(ctx, "", nil)
								clk.Advance(late)
							})
							pass(ctx)
							Expect(*ran).To(BeTrue())
							kept(ctx, "", "v")
							Expect(stat(ctx, "").Mtime).To(BeTemporally("==", wrote))
						})
					}
				}

				It("over the null version, linked at the listed mtime, from the null delete marker", func(ctx SpecContext) {
					create(ctx, suspended, expireRule("expire", ""))
					put(ctx, "v0", nil)
					put(ctx, "", nil)
					was := stat(ctx, "").Mtime
					clk.Advance(lcDay)
					ran := at(driver.LCStepDecided, func(ctx context.Context) { putAt(ctx, "", "v", nil, was) })
					pass(ctx)
					Expect(*ran).To(BeTrue())
					Expect(versions(ctx)).To(Equal([]string{"null*", "v0"}))
				})

				It("of a null version without an ETag from the null delete marker over a named version", func(ctx SpecContext) {
					create(ctx, suspended, expireRule("expire", ""))
					put(ctx, "v1", nil)
					clk.Advance(lcDay)
					during(ctx, windows()[1], true, func() { put(ctx, "", nil) }, func() {
						setHead(ctx, func(o *cephstate.Object) { delete(o.Xattrs, meta.AttrETag) })
						h.Pass(ctx)
					})
					kept(ctx, "", "v")
				})

				It("too young by its index entry, which an op is pending on, though its head's mtime was set back", func(ctx SpecContext) {
					create(ctx, suspended, expireRule("expire", ""))
					put(ctx, "", nil)
					newRGWWriter(c, other, record(ctx), r, "").Prepare(ctx)
					setHead(ctx, func(o *cephstate.Object) { o.Mtime = clk.Now().Add(-30 * lcDay) })
					pass(ctx)
					kept(ctx, "", "v")
				})

				for _, a := range []struct {
					name string
					rule lifecycle.Rule
				}{{"an expiration", expireRule("expire", "")}, {"a transition", transitionTo("move", "", "COLD")}} {
					for _, off := range []time.Duration{driver.LCAttrDrift, time.Second / 2, -time.Nanosecond, -time.Hour} {
						It(fmt.Sprintf("of a named version's bytes again, at an mtime %s from the listed one, from %s", off, a.name), func(ctx SpecContext) {
							create(ctx, suspended, a.rule)
							put(ctx, "v1", nil)
							was := stat(ctx, "v1").Mtime
							clk.Advance(lcDay)
							ran := at(driver.LCStepDecided, func(ctx context.Context) { putAt(ctx, "v1", "v", nil, was.Add(off)) })
							pass(ctx)
							Expect(*ran).To(BeTrue())
							kept(ctx, "v1", "v")
							Expect(versions(ctx)).To(Equal([]string{"v1*"}))
						})
					}
				}
			})

			Describe("writes the null delete marker over a named version", func() {
				for _, a := range []struct {
					name  string
					since func(ctx context.Context)
				}{
					{"as it was linked", func(context.Context) {}},
					{"with its attrs written since", func(ctx context.Context) { setAttrs(ctx, "", note()) }},
					{"with its head's mtime moved by a radosgw gateway", drift},
				} {
					It("in place of a null version its key lists, "+a.name, func(ctx SpecContext) {
						create(ctx, suspended, expireRule("expire", ""))
						put(ctx, "", nil)
						put(ctx, "v1", nil)
						clk.Advance(time.Minute)
						a.since(ctx)
						clk.Advance(lcDay)
						pass(ctx)
						Expect(versions(ctx)).To(Equal([]string{"DM*", "v1"}))
						Expect(c.Object(testDataPool, "", olhHead(ctx)).Data).To(BeEmpty())
					})
				}
			})

			Describe("acts, after an attr write,", func() {
				for _, sh := range shapes() {
					It("by "+sh.name+" on a multipart upload's version", func(ctx SpecContext) {
						create(ctx, sh.flags, sh.rule)
						for _, v := range sh.puts {
							Expect(upload(ctx, v)(ctx)).To(Succeed())
							clk.Advance(time.Second)
						}
						Expect(stat(ctx, sh.target).ETag).To(HaveSuffix("-1"))
						setAttrs(ctx, sh.target, note())
						clk.Advance(lcDay)
						pass(ctx)
						Expect(versions(ctx)).To(Equal(sh.want))
					})
					It("by "+sh.name+" on a version without an ETag", func(ctx SpecContext) {
						setUp(ctx, sh, 0)
						editEntries(ctx, func(_ string, en *rgwcls.DirEntry) { en.Meta.ETag = "" })
						for oid, o := range c.Objects(testDataPool, "") {
							if _, ok := o.Xattrs[meta.AttrETag]; ok {
								c.Edit(testDataPool, "", oid, func(o *cephstate.Object) { delete(o.Xattrs, meta.AttrETag) })
							}
						}
						setAttrs(ctx, sh.target, note())
						Expect(stat(ctx, sh.target).ETag).To(BeEmpty())
						clk.Advance(lcDay)
						want := sh.want
						if sh.target == "" && strings.Contains(sh.name, "transition") {
							want = versions(ctx) // holdsNullData reads it as no data to link
						}
						pass(ctx)
						Expect(versions(ctx)).To(Equal(want))
						Expect(stat(ctx, sh.target).Exists).To(Equal(slices.ContainsFunc(want, func(v string) bool {
							return strings.HasPrefix(v, cmp.Or(sh.target, meta.NullInstance))
						})))
					})
					for _, step := range []struct {
						name string
						at   driver.LCStep
					}{{"its read again", driver.LCStepDecided}, {"the bucket's read again", driver.LCStepReread}, {"its last write", driver.LCStepRechecked}} {
						It("by "+sh.name+", at that pass or the next, where the index reshards before "+step.name, func(ctx SpecContext) {
							setUp(ctx, sh, 0)
							setAttrs(ctx, sh.target, note())
							clk.Advance(lcDay)
							before := versions(ctx)
							ran := at(step.at, func(ctx context.Context) {
								rec := record(ctx)
								was := indexShardOID(rec, "k")
								rec.Info.Layout.Current.Gen++
								seedShards(c, rec)
								c.CopyShard(rookIndexPool, "", was, indexShardOID(rec, "k"))
								Expect(other.PutBucketInfo(ctx, rec)).To(Succeed())
								c.Remove(rookIndexPool, "", was)
							})
							pass(ctx)
							Expect(*ran).To(BeTrue())
							Expect(versions(ctx)).To(BeElementOf(before, sh.want))
							clk.Advance(lcDay)
							pass(ctx)
							Expect(versions(ctx)).To(Equal(sh.want))
						})
					}
				}
			})

			DescribeTable("reads the index again, to tell the version listed, only for a null version whose head's tag is not the listed one",
				func(ctx SpecContext, puts []string, attrs bool, want int) {
					create(ctx, suspended, expireRule("expire", ""))
					for _, v := range puts {
						put(ctx, v, nil)
					}
					if attrs {
						setAttrs(ctx, puts[len(puts)-1], note())
					}
					clk.Advance(lcDay)
					reads, before, decided, oid := 0, 0, 0, shard(ctx)
					h.SetHook(func(_ context.Context, at driver.LCStep, _ meta.ObjKey) {
						switch at {
						case driver.LCStepDecided:
							decided++
							before = c.Reads(rookIndexPool, "", oid)
						case driver.LCStepReread:
							reads += c.Reads(rookIndexPool, "", oid) - before
						}
					})
					pass(ctx)
					Expect(decided).To(Equal(1), "the versions acted on")
					Expect(versions(ctx)[0]).To(Equal("DM*"))
					Expect(reads).To(Equal(want))
				},
				Entry("a null version of a key without an OLH", []string{""}, false, 0),
				Entry("one whose attrs were written since, which no list entry of its own keeps", []string{""}, true, 0),
				Entry("a null version put to a key with an OLH", []string{"v0", ""}, false, 0),
				Entry("one whose attrs were written since, its entry behind the version marker's", []string{"v0", ""}, true, 2),
			)

			It("leaves a version neither whose head nor whose entry has a tag, at another mtime than the listed one", func(ctx SpecContext) {
				create(ctx, meta.BucketVersioned, expireRule("expire", ""))
				put(ctx, "v1", nil)
				editEntries(ctx, func(_ string, en *rgwcls.DirEntry) { en.Tag = "" })
				for oid := range c.Objects(testDataPool, "") {
					c.Edit(testDataPool, "", oid, func(o *cephstate.Object) {
						delete(o.Xattrs, meta.AttrIDTag)
						o.Mtime = o.Mtime.Add(time.Minute)
					})
				}
				clk.Advance(lcDay)
				pass(ctx)
				Expect(versions(ctx)).To(Equal([]string{"v1*"}))
			})

			DescribeTable("leaves a noncurrent version whose instance entry is not of the write its list entry shows, which the removal's conditions refuse",
				func(ctx SpecContext, edit func(en *rgwcls.DirEntry)) {
					create(ctx, meta.BucketVersioned, noncurrent())
					put(ctx, "v1", nil)
					put(ctx, "v2", nil)
					editEntries(ctx, func(idx string, en *rgwcls.DirEntry) {
						if en.Key.Instance == "v1" && strings.Contains(idx, "1000_") {
							edit(en)
						}
					})
					clk.Advance(lcDay)
					pass(ctx)
					Expect(versions(ctx)).To(Equal([]string{"v2*", "v1"}))
				},
				Entry("by its ETag", func(en *rgwcls.DirEntry) { en.Meta.ETag = "other" }),
				Entry("by its mtime", func(en *rgwcls.DirEntry) { en.Meta.Mtime = en.Meta.Mtime.Add(time.Minute) }),
			)

			It("removes a version whose GOVERNANCE retention a bypass shortened during a pass, once that has passed", func(ctx SpecContext) {
				create(ctx, meta.BucketVersioned|meta.BucketObjLockEnabled, noncurrent())
				retain := func(until time.Time) map[string][]byte {
					return map[string][]byte{meta.AttrObjectRetention: encode(meta.ObjectRetention{Mode: "GOVERNANCE", RetainUntil: until})}
				}
				shorten := func(ctx context.Context) {
					GinkgoHelper()
					env := other.Env()
					env.Authz, env.Now = op.OwnerOnly{}, clk.Now
					body := "<Retention><Mode>GOVERNANCE</Mode><RetainUntilDate>" + clk.Now().Add(time.Second).Format("2006-01-02T15:04:05Z") + "</RetainUntilDate></Retention>"
					Expect(op.Run(ctx, &op.PutObjectRetention{BypassHeader: true}, &op.Request{
						Method: http.MethodPut, Bucket: "b", Object: version("v1"), Identity: alice, Env: env,
						Header: http.Header{"Content-Length": {strconv.Itoa(len(body))}}, Query: url.Values{"retention": {""}},
						Body: strings.NewReader(body), ContentLength: int64(len(body)),
					})).To(Succeed())
					settle(other)
				}
				put(ctx, "v1", nil)
				put(ctx, "v2", nil)
				setAttrs(ctx, "v1", retain(clk.Now().Add(30*lcDay)))
				clk.Advance(lcDay)
				ran := at(driver.LCStepListed, shorten)
				pass(ctx)
				Expect(*ran).To(BeTrue())
				Expect(versions(ctx)).To(Equal([]string{"v2*", "v1"}), "retained a second more")
				clk.Advance(lcDay)
				pass(ctx)
				Expect(versions(ctx)).To(Equal([]string{"v2*"}))
			})

			// A link copies the version's instance entry to the list, so one that
			// lands before the write's index completion leaves the list entry
			// prepared and never completed. A radosgw gateway's does while its
			// bucket reshards (docs/ceph-upstream-bugs.md, "radosgw links a
			// versioned write whose index completion the class refused, leaving
			// its list entry pending until the version is removed").
			Describe("a version linked before its index completion", func() {
				listOf := func(idx, instance string) bool {
					return strings.HasPrefix(idx, "k\x00v") && strings.HasSuffix(idx, "\x00i"+instance)
				}
				// linkedEarly leaves instance's list entry as that link does: of
				// no write, or of was, the null write before it, under the ops
				// pending then, the head's own unless ops names others.
				linkedEarly := func(ctx context.Context, instance string, was *rgwcls.DirEntry, ops ...string) {
					GinkgoHelper()
					if len(ops) == 0 {
						ops = []string{strings.TrimRight(string(stat(ctx, instance).Attrs[meta.AttrIDTag]), "\x00")}
					}
					hit := false
					editEntries(ctx, func(idx string, en *rgwcls.DirEntry) {
						if !listOf(idx, instance) {
							return
						}
						hit = true
						if was == nil {
							was = &rgwcls.DirEntry{}
						}
						en.Exists, en.Tag, en.Meta, en.Ver = was.Exists, was.Tag, was.Meta, was.Ver
						en.PendingMap = nil
						for _, tag := range ops {
							en.PendingMap = append(en.PendingMap, rgwcls.PendingEntry{Tag: tag, Info: rgwcls.PendingInfo{Op: uint8(rgwcls.OpAdd), Timestamp: clk.Now()}})
						}
					})
					Expect(hit).To(BeTrue(), "the list entry of %q", instance)
				}
				// instanceEntry has edit change instance's entry behind the list,
				// made newer than any repair a listing suggests from the head.
				instanceEntry := func(ctx context.Context, instance string, edit func(en *rgwcls.DirEntry)) {
					GinkgoHelper()
					hit := false
					editEntries(ctx, func(idx string, en *rgwcls.DirEntry) {
						if strings.Contains(idx, "1000_") && en.Key.Instance == instance && en.Flags&rgwcls.FlagDeleteMarker == 0 {
							hit = true
							en.IndexVer = math.MaxInt64
							edit(en)
						}
					})
					Expect(hit).To(BeTrue(), "the instance entry of %q", instance)
				}
				nullListed := func(ctx context.Context) rgwcls.DirEntry {
					GinkgoHelper()
					var was rgwcls.DirEntry
					editEntries(ctx, func(idx string, en *rgwcls.DirEntry) {
						if listOf(idx, "") {
							was = *en
						}
					})
					Expect(was.Exists).To(BeTrue())
					return was
				}
				opOf := func(tag string) []rgwcls.PendingEntry {
					return []rgwcls.PendingEntry{{Tag: tag, Info: rgwcls.PendingInfo{Op: uint8(rgwcls.OpAdd), Timestamp: clk.Now()}}}
				}

				It("ages the version below it from its own mtime, by a radosgw gateway's steps", func(ctx SpecContext) {
					create(ctx, meta.BucketVersioned, noncurrent())
					put(ctx, "v1", nil)
					clk.Advance(5 * lcDay)
					w := newRGWWriter(c, other, record(ctx), r, "v2")
					w.tag = versionWriteTag(w.key)
					w.Prepare(ctx)
					p, err := c.Pool(ctx, testDataPool, "")
					Expect(err).NotTo(HaveOccurred())
					hw := radosclient.NewWriteOp()
					hw.WriteFull([]byte("data-v2"))
					hw.SetXattr(meta.AttrIDTag, []byte(w.tag))
					hw.SetXattr(meta.AttrETag, []byte("etag-v2"))
					hw.SetMtime(clk.Now())
					w.headVer, err = p.Write(ctx, record(ctx).Info.Bucket.Marker+"_"+w.key.OID(), hw, radosclient.OpFlagNone)
					Expect(err).NotTo(HaveOccurred())
					w.ReadHead(ctx)
					w.InitRetrying(ctx)
					w.Link(ctx)
					w.Complete(ctx)
					clk.Advance(time.Second)
					Expect(versions(ctx)).To(Equal([]string{"v2*", "v1"}))
					pass(ctx)
					Expect(versions(ctx)).To(Equal([]string{"v2*", "v1"}), "v1 is noncurrent for a second of a ten-second day")
					clk.Advance(lcDay)
					pass(ctx)
					Expect(versions(ctx)).To(Equal([]string{"v2*"}))
				})

				DescribeTable("ages the version below it from its own mtime",
					func(ctx SpecContext, rule func() lifecycle.Rule, want []string) {
						create(ctx, meta.BucketVersioned, rule())
						put(ctx, "v1", nil)
						clk.Advance(5 * lcDay)
						put(ctx, "v2", nil)
						linkedEarly(ctx, "v2", nil)
						clk.Advance(time.Second)
						pass(ctx)
						Expect(versions(ctx)).To(Equal([]string{"v2*", "v1"}))
						clk.Advance(lcDay)
						pass(ctx)
						Expect(versions(ctx)).To(Equal(want))
					},
					Entry("for a noncurrent expiration", noncurrent, []string{"v2*"}),
					Entry("for a noncurrent transition", func() lifecycle.Rule { return noncurrentTo("move", "COLD") }, []string{"v2*", "v1 COLD"}),
				)

				// The head of the null version may itself hold the mtime of the
				// write before (docs/ceph-upstream-bugs.md, "radosgw's OLH init,
				// replay and repair set back the mtime of a null write landing
				// after their read"), which the instance entry does not.
				DescribeTable("ages the version below a null write from that write, its list entry of the null write before",
					func(ctx SpecContext, setBack bool, edit func(ctx context.Context), then []string) {
						create(ctx, suspended, noncurrent())
						put(ctx, "", nil)
						clk.Advance(5 * lcDay)
						put(ctx, "v2", nil)
						was := nullListed(ctx)
						clk.Advance(5 * lcDay)
						putAt(ctx, "", "other", nil, time.Time{})
						linkedEarly(ctx, "", &was)
						if setBack {
							setHead(ctx, func(o *cephstate.Object) { o.Mtime = was.Meta.Mtime })
						}
						if edit != nil {
							edit(ctx)
						}
						clk.Advance(time.Second)
						pass(ctx)
						Expect(versions(ctx)).To(Equal([]string{"null*", "v2"}), "v2 is noncurrent for a second")
						clk.Advance(lcDay)
						pass(ctx)
						Expect(versions(ctx)).To(Equal(then))
					},
					Entry("its head at its own mtime", false, nil, []string{"null*"}),
					Entry("its head set back to that write's mtime", true, nil, []string{"null*"}),
					Entry("its head set back, another op pending on its completed instance entry", true,
						func(ctx context.Context) {
							instanceEntry(ctx, "", func(en *rgwcls.DirEntry) { en.PendingMap = opOf("other") })
						}, []string{"null*"}),
					Entry("its head set back, its index completion still to come, so that nothing says its mtime", true,
						func(ctx context.Context) {
							instanceEntry(ctx, "", func(en *rgwcls.DirEntry) {
								en.PendingMap = opOf(en.Tag)
								en.Tag, en.Meta.Mtime = "before", en.Meta.Mtime.Add(-5*lcDay)
							})
						}, []string{"null*", "v2"}),
					Entry("its head set back, an op pending on its instance entry, and a write tag on none of the three", true,
						func(ctx context.Context) {
							editEntries(ctx, func(idx string, en *rgwcls.DirEntry) {
								if listOf(idx, "") {
									en.Tag = ""
								}
							})
							setHead(ctx, func(o *cephstate.Object) { delete(o.Xattrs, meta.AttrIDTag) })
							instanceEntry(ctx, "", func(en *rgwcls.DirEntry) {
								en.PendingMap = opOf("other")
								en.Tag, en.Meta.Mtime = "", en.Meta.Mtime.Add(-5*lcDay)
							})
						}, []string{"null*", "v2"}),
					Entry("its head set back, its instance entry gone", true,
						func(ctx context.Context) {
							settle(other)
							c.RemoveEntry(rookIndexPool, "", shard(ctx), "\x801000_k\x00i")
						}, []string{"null*", "v2"}),
				)

				It("ages the version below a null version by the write listed, where a stopped gateway's op is pending on both its entries", func(ctx SpecContext) {
					create(ctx, suspended, noncurrent())
					put(ctx, "v0", nil)
					put(ctx, "", nil)
					newRGWWriter(c, other, record(ctx), r, "").Prepare(ctx)
					put(ctx, "v2", nil)
					clk.Advance(lcDay)
					pass(ctx)
					Expect(versions(ctx)).To(Equal([]string{"v2*"}))
				})

				It("keeps the version below one that neither the index nor the head gives an mtime", func(ctx SpecContext) {
					create(ctx, meta.BucketVersioned, noncurrent())
					put(ctx, "v1", nil)
					put(ctx, "v2", nil)
					linkedEarly(ctx, "v2", nil)
					// The OSD keeps the stored mtime when a write sets the epoch itself.
					none := time.Unix(0, 1)
					c.Edit(testDataPool, "", record(ctx).Info.Bucket.Marker+"_"+version("v2").OID(), func(o *cephstate.Object) { o.Mtime = none })
					clk.Advance(5 * lcDay)
					buf := gbytes.NewBuffer()
					restore := driver.CaptureLog(buf)
					pass(ctx)
					restore()
					Expect(versions(ctx)).To(Equal([]string{"v2*", "v1"}))
					Expect(buf).To(gbytes.Say(`"unaged":1,"key":"k","instance":"v2"`))
				})

				DescribeTable("ages the version below a delete marker from the marker's own mtime, which an op pending on it has the listing answer from no head",
					func(ctx SpecContext, flags uint32) {
						create(ctx, flags, noncurrent())
						put(ctx, "v1", nil)
						clk.Advance(5 * lcDay)
						_, err := other.DeleteObject(ctx, record(ctx), version(""), op.DeleteParams{})
						Expect(err).NotTo(HaveOccurred())
						editEntries(ctx, func(_ string, en *rgwcls.DirEntry) {
							if en.Flags&rgwcls.FlagDeleteMarker != 0 {
								en.PendingMap = opOf("other")
							}
						})
						clk.Advance(time.Second)
						pass(ctx)
						Expect(versions(ctx)).To(Equal([]string{"DM*", "v1"}))
						clk.Advance(lcDay)
						pass(ctx)
						Expect(versions(ctx)).NotTo(ContainElement("v1"))
					},
					Entry("a named one", uint32(meta.BucketVersioned)),
					Entry("the null one", uint32(suspended)),
				)

				for _, sh := range shapes() {
					if sh.target != "" {
						It("is acted on by "+sh.name, func(ctx SpecContext) {
							setUp(ctx, sh, 0)
							was := stat(ctx, sh.target).Mtime
							linkedEarly(ctx, sh.target, nil)
							clk.Advance(5 * lcDay)
							pass(ctx)
							Expect(versions(ctx)).To(Equal(sh.want))
							if st := stat(ctx, sh.target); st.Exists {
								Expect(st.Mtime).To(BeTemporally("==", was))
							}
						})
						continue
					}
					// Its list entry may be the one the conversion of a key to
					// versions made of a write whose own link is still to come.
					It("is left by "+sh.name+", which cannot tell it from a write in flight", func(ctx SpecContext) {
						setUp(ctx, sh, 0)
						linkedEarly(ctx, "", nil)
						clk.Advance(5 * lcDay)
						before := versions(ctx)
						pass(ctx)
						Expect(versions(ctx)).To(Equal(before))
					})
				}
				It("is acted on, a null version, once a newer version's link has listed it again", func(ctx SpecContext) {
					create(ctx, suspended, noncurrent())
					put(ctx, "v0", nil)
					put(ctx, "", nil)
					linkedEarly(ctx, "", nil)
					put(ctx, "v2", nil)
					clk.Advance(lcDay)
					pass(ctx)
					Expect(versions(ctx)).To(Equal([]string{"v2*"}))
				})

				DescribeTable("is left where nothing proves its head holds the write linked",
					func(ctx SpecContext, spoil func(ctx context.Context)) {
						create(ctx, meta.BucketVersioned, noncurrent())
						put(ctx, "v1", nil)
						put(ctx, "v2", nil)
						linkedEarly(ctx, "v1", nil)
						spoil(ctx)
						clk.Advance(5 * lcDay)
						pass(ctx)
						Expect(versions(ctx)).To(Equal([]string{"v2*", "v1"}))
					},
					Entry("its attrs written since", func(ctx context.Context) { setAttrs(ctx, "v1", note()) }),
					Entry("two ops pending when it linked", func(ctx context.Context) {
						linkedEarly(ctx, "v1", nil, "other", strings.TrimRight(string(stat(ctx, "v1").Attrs[meta.AttrIDTag]), "\x00"))
					}),
					Entry("another op pending when it linked", func(ctx context.Context) { linkedEarly(ctx, "v1", nil, "other") }),
					Entry("an op pending on its instance entry", func(ctx context.Context) {
						instanceEntry(ctx, "v1", func(en *rgwcls.DirEntry) { en.PendingMap = opOf("other") })
					}),
					Entry("its instance entry of another write", func(ctx context.Context) {
						instanceEntry(ctx, "v1", func(en *rgwcls.DirEntry) { en.Tag = "other" })
					}),
					Entry("its instance entry of another ETag than its head's", func(ctx context.Context) {
						instanceEntry(ctx, "v1", func(en *rgwcls.DirEntry) { en.Meta.ETag = "other" })
					}),
					Entry("its instance entry linked at another epoch since", func(ctx context.Context) {
						instanceEntry(ctx, "v1", func(en *rgwcls.DirEntry) { en.VersionedEpoch++ })
					}),
					Entry("its list entry of a write once completed", func(ctx context.Context) {
						editEntries(ctx, func(idx string, en *rgwcls.DirEntry) {
							if listOf(idx, "v1") {
								en.Exists = true
							}
						})
					}),
					Entry("its instance entry gone", func(ctx context.Context) {
						settle(other)
						c.RemoveEntry(rookIndexPool, "", shard(ctx), rgwcls.InstanceIndexKey(rgwcls.ObjKey{Name: "k", Instance: "v1"}, false))
					}),
				)

				It("is transitioned at the mtime it was put with, a null version a stopped gateway's op is pending on, though a radosgw gateway moved its head's", func(ctx SpecContext) {
					create(ctx, suspended, transitionTo("move", "", "COLD"))
					put(ctx, "v0", nil)
					put(ctx, "", nil)
					wrote := stat(ctx, "").Mtime
					was := nullListed(ctx)
					linkedEarly(ctx, "", &was, "other")
					clk.Advance(time.Minute)
					drift(ctx)
					Expect(stat(ctx, "").Mtime).NotTo(BeTemporally("==", wrote))
					clk.Advance(lcDay)
					pass(ctx)
					Expect(versions(ctx)).To(Equal([]string{"null COLD*", "v0"}))
					Expect(stat(ctx, "").Mtime).To(BeTemporally("==", wrote))
				})

				It("is left, a null version rewritten, whose list entry has the write before it", func(ctx SpecContext) {
					create(ctx, suspended, expireRule("expire", ""))
					put(ctx, "v0", nil)
					put(ctx, "", nil)
					was := nullListed(ctx)
					clk.Advance(time.Second)
					putAt(ctx, "", "other", nil, time.Time{})
					linkedEarly(ctx, "", &was)
					clk.Advance(5 * lcDay)
					pass(ctx)
					Expect(versions(ctx)).To(Equal([]string{"null*", "v0"}))
				})
			})

			It("writes no null delete marker over null data no index entry records", func(ctx SpecContext) {
				create(ctx, suspended, expireRule("expire", ""))
				put(ctx, "", nil)
				put(ctx, "v1", nil)
				var gone []string
				editEntries(ctx, func(idx string, en *rgwcls.DirEntry) {
					if en.Key.Instance == "" && en.Flags&rgwcls.FlagVerMarker == 0 {
						gone = append(gone, idx)
					}
				})
				Expect(gone).To(HaveLen(2), "the null version's instance and list entries")
				for _, idx := range gone {
					c.RemoveEntry(rookIndexPool, "", shard(ctx), idx)
				}
				clk.Advance(lcDay)
				pass(ctx)
				Expect(versions(ctx)).To(Equal([]string{"v1*"}))
				Expect(c.Object(testDataPool, "", olhHead(ctx)).Data).To(Equal([]byte("v")))
			})

			// What the worker takes from the other writers of a null version, each
			// of which would keep it from the version for good.
			Describe("goes on after", func() {
				It("a fence of the null version's head, which leaves the head's mtime and the index as they were", func(ctx SpecContext) {
					create(ctx, suspended, noncurrent())
					put(ctx, "v0", nil)
					put(ctx, "", nil)
					put(ctx, "v2", nil)
					before := stat(ctx, "")
					gone, err := other.FenceHeadForTest(ctx, record(ctx), version(""))
					Expect(err).NotTo(HaveOccurred())
					Expect(gone).To(BeFalse())
					Expect(stat(ctx, "").Attrs[meta.AttrIDTag]).NotTo(Equal(before.Attrs[meta.AttrIDTag]))
					clk.Advance(lcDay)
					pass(ctx)
					Expect(versions(ctx)).To(Equal([]string{"v2*"}))
				})
				It("the removal of a null version, which leaves no attr of it on the head the null delete marker replaces", func(ctx SpecContext) {
					create(ctx, suspended, expireRule("expire", ""))
					put(ctx, "", tagged("no"))
					put(ctx, "v1", nil)
					_, err := other.DeleteObject(ctx, record(ctx), version(meta.NullInstance), op.DeleteParams{})
					Expect(err).NotTo(HaveOccurred())
					Expect(versions(ctx)).To(Equal([]string{"v1*"}))
					clk.Advance(lcDay)
					pass(ctx)
					Expect(versions(ctx)).To(Equal([]string{"DM*", "v1"}))
				})
			})

			Describe("tells the operator, once a bucket's pass, what it leaves", func() {
				lines := func(ctx context.Context, do func()) []string {
					GinkgoHelper()
					buf := gbytes.NewBuffer()
					restore := driver.CaptureLog(buf)
					do()
					restore()
					var out []string
					for l := range strings.SplitSeq(string(buf.Contents()), "\n") {
						if strings.Contains(l, "cannot prove") {
							out = append(out, l)
						}
					}
					return out
				}
				It("versions it cannot prove to be the ones listed", func(ctx SpecContext) {
					create(ctx, meta.BucketVersioned, noncurrent())
					puts := []string{"v1", "v2", "v3", "v4"}
					for _, v := range puts {
						put(ctx, v, nil)
					}
					editEntries(ctx, func(_ string, en *rgwcls.DirEntry) {
						if en.Key.Instance != "v4" {
							en.Tag, en.Meta.ETag = "other", "other"
						}
					})
					clk.Advance(lcDay)
					got := lines(ctx, func() { pass(ctx) })
					Expect(versions(ctx)).To(HaveLen(len(puts)))
					Expect(got).To(HaveLen(1))
					Expect(got[0]).To(And(ContainSubstring(`"level":"INFO"`), ContainSubstring(`"versions":3`), ContainSubstring(`"bucket":":b:`), ContainSubstring(`"key":"k"`)))
				})
				It("null delete markers it withholds", func(ctx SpecContext) {
					create(ctx, suspended, expireRule("expire", ""))
					put(ctx, "", nil)
					put(ctx, "v1", nil)
					editEntries(ctx, func(_ string, en *rgwcls.DirEntry) {
						if en.Key.Instance == "" {
							en.Tag, en.Meta.ETag = "other", "other"
						}
					})
					clk.Advance(lcDay)
					got := lines(ctx, func() { pass(ctx) })
					Expect(versions(ctx)).To(Equal([]string{"v1*", "null"}))
					Expect(got).To(HaveLen(1))
					Expect(got[0]).To(ContainSubstring(`"null_markers":1`))
				})
				It("nothing of a pass that leaves none", func(ctx SpecContext) {
					create(ctx, meta.BucketVersioned, noncurrent())
					put(ctx, "v1", nil)
					put(ctx, "v2", nil)
					clk.Advance(lcDay)
					Expect(lines(ctx, func() { pass(ctx) })).To(BeEmpty())
					Expect(versions(ctx)).To(Equal([]string{"v2*"}))
				})
			})

			// Each completion of a version's entry clears its current flag, which
			// keepCurrent reads: the transition's own does, and its link sets it.
			Describe("lists a transitioned current version current", func() {
				links := func(ctx context.Context) int {
					n := 0
					for _, w := range c.WritesTo(rookIndexPool, "", shard(ctx)) {
						if callsMethod(w.Steps(), "bucket_link_olh") {
							n++
						}
					}
					return n
				}
				current := func(ctx context.Context) {
					GinkgoHelper()
					Expect(versions(ctx)).To(Equal([]string{"v1 COLD*"}))
					en, ok := c.InstanceEntry(rookIndexPool, "", shard(ctx), rgwcls.ObjKey{Name: "k", Instance: "v1"})
					Expect(ok).To(BeTrue())
					Expect(en.VersionedEpoch).To(Equal(list(ctx)[0].VersionedEpoch))
				}
				It("by its own link alone after an attr write", func(ctx SpecContext) {
					create(ctx, meta.BucketVersioned, transitionTo("move", "", "COLD"))
					put(ctx, "v1", nil)
					setAttrs(ctx, "v1", note())
					clk.Advance(lcDay)
					before := links(ctx)
					pass(ctx)
					Expect(links(ctx) - before).To(Equal(1))
					current(ctx)
				})
				It("by one link more when an attr write completes after its link", func(ctx SpecContext) {
					create(ctx, meta.BucketVersioned, transitionTo("move", "", "COLD"))
					put(ctx, "v1", nil)
					setAttrs(ctx, "v1", note())
					clk.Advance(lcDay)
					before, ran := links(ctx), false
					c.AfterWrite(testDataPool, "", olhHead(ctx), func() {
						if links(ctx) == before || ran {
							return
						}
						ran = true
						setAttrs(ctx, "v1", tagged("yes"))
					})
					pass(ctx)
					Expect(ran).To(BeTrue())
					Expect(links(ctx) - before).To(Equal(2))
					current(ctx)
					Expect(stat(ctx, "v1").Attrs).To(HaveKeyWithValue(tags.Attr, tagged("yes")[tags.Attr]))
				})
			})
		})
	}
})
