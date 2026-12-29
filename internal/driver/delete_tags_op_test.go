//go:build integration

package driver_test

import (
	"bytes"
	"context"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"sync/atomic"
	"syscall"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jhoblitt/rgw-go/internal/authz"
	rgwcls "github.com/jhoblitt/rgw-go/internal/cls/rgw"
	"github.com/jhoblitt/rgw-go/internal/denc"
	"github.com/jhoblitt/rgw-go/internal/driver"
	"github.com/jhoblitt/rgw-go/internal/meta"
	"github.com/jhoblitt/rgw-go/internal/op"
	"github.com/jhoblitt/rgw-go/internal/tags"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephstate"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephtest"
)

// taggedDeletes is a bucket b whose key k holds what a spec writes, on the
// RADOS store under the policy evaluator.
type taggedDeletes struct {
	c   *site
	s   *driver.Store
	env *op.Env
	rec *op.BucketRecord
	// alice owns the bucket and bob does not.
	alice, bob op.Identity
	writes     int
}

func newTaggedDeletes(ctx context.Context, rel denc.Release) *taggedDeletes {
	GinkgoHelper()
	d := &taggedDeletes{c: newPutSite(ctx)}
	var err error
	d.s, err = openOn(ctx, d.c, map[string]string{"rgw_cache_enabled": "false"}, driver.Options{Release: &rel})
	Expect(err).NotTo(HaveOccurred())
	driver.SetCondSleepForTest(d.s, func(context.Context, time.Duration) error { return nil })
	DeferCleanup(func() { settle(d.s) })
	d.env = d.s.Env()
	d.env.Authz = authz.New(authz.DefaultConfig(rel))
	identity := func(id string) op.Identity {
		u := meta.NewUserInfo()
		u.UserID, u.DisplayName = meta.UserID{ID: id}, id
		return storedIdentity(ctx, d.s, u)
	}
	d.alice, d.bob = identity("alice"), identity("bob")
	d.rec, err = d.s.CreateBucket(ctx, op.CreateBucketParams{
		Name: "b", Owner: initiator, Zonegroup: "zg-ceph-objectstore",
		Placement: meta.PlacementRule{Name: "default-placement"}, Attrs: attrsWithACL(initiator), Exclusive: true,
	})
	Expect(err).NotTo(HaveOccurred())
	return d
}

// storedIdentity stores the user u and is what a request it signed carries.
func storedIdentity(ctx context.Context, s *driver.Store, u meta.UserInfo) op.Identity {
	GinkgoHelper()
	Expect(s.PutUser(ctx, &op.UserRecord{Info: u}, op.PutUserOptions{})).To(Succeed())
	rec, err := s.GetUser(ctx, u.UserID)
	Expect(err).NotTo(HaveOccurred())
	return op.Identity{User: &rec.Info, Attrs: rec.Attrs, Owner: meta.UserOwner(u.UserID), OpMask: op.OpTypeAll}
}

// store writes the bucket's record as edit leaves it.
func (d *taggedDeletes) store(ctx context.Context, edit func(*op.BucketRecord)) {
	GinkgoHelper()
	edit(d.rec)
	Expect(d.s.PutBucketInfo(ctx, d.rec)).To(Succeed())
	var err error
	d.rec, err = d.s.GetBucket(ctx, "", "b")
	Expect(err).NotTo(HaveOccurred())
}

func (d *taggedDeletes) enable(ctx context.Context) {
	GinkgoHelper()
	d.store(ctx, func(rec *op.BucketRecord) { rec.Info.Flags |= meta.BucketVersioned })
}

func (d *taggedDeletes) suspend(ctx context.Context) {
	GinkgoHelper()
	d.store(ctx, func(rec *op.BucketRecord) { rec.Info.Flags |= meta.BucketVersioned | meta.BucketVersionsSuspended })
}

func (d *taggedDeletes) policy(ctx context.Context, doc string) {
	GinkgoHelper()
	d.store(ctx, func(rec *op.BucketRecord) { rec.Attrs[op.AttrIAMPolicy] = []byte(doc) })
}

// versionOfK is k's version named instance, k alone for none.
func versionOfK(instance string) meta.ObjKey { return meta.ObjKey{Name: "k", Instance: instance} }

func tagAttr(tag string) []byte {
	GinkgoHelper()
	k, v, _ := strings.Cut(tag, "=")
	var set tags.Set
	Expect(set.Add(k, v, tags.MaxObjectTags)).To(Succeed())
	return encode(set)
}

// put writes k's version named instance with a body of its own and tag,
// "key=value", or no tag for "".
func (d *taggedDeletes) put(ctx context.Context, instance, tag string) {
	GinkgoHelper()
	d.writes++
	attrs, body := attrsWithACL(initiator), fmt.Appendf(nil, "write %d", d.writes)
	if tag != "" {
		attrs[tags.Attr] = tagAttr(tag)
	}
	_, err := d.s.PutObject(ctx, d.rec, versionOfK(instance), bytes.NewReader(body), op.PutParams{Attrs: attrs, Size: int64(len(body))})
	Expect(err).NotTo(HaveOccurred(), "the put of %q", instance)
	settle(d.s)
}

// tag gives k's version named instance tag, as PutObjectTagging does.
func (d *taggedDeletes) tag(ctx context.Context, instance, tag string) {
	GinkgoHelper()
	Expect(d.s.SetObjectAttrs(ctx, d.stat(ctx, instance), map[string][]byte{tags.Attr: tagAttr(tag)}, nil)).To(Succeed())
	settle(d.s)
}

func (d *taggedDeletes) stat(ctx context.Context, instance string) *op.ObjectState {
	GinkgoHelper()
	st, err := d.s.StatObject(ctx, d.rec, versionOfK(instance))
	Expect(err).NotTo(HaveOccurred())
	return st
}

// exists reports whether k's version named instance can be read, with tag.
func (d *taggedDeletes) exists(ctx context.Context, instance string) bool {
	GinkgoHelper()
	return d.stat(ctx, instance).Exists
}

// listed are k's versions as the bucket index lists them, newest first.
func (d *taggedDeletes) listed() []string {
	var out []string
	for _, en := range d.c.ListEntries(rookIndexPool, "", indexShardOID(d.rec, "k"), "k") {
		v := en.Key.Instance
		if v == "" {
			v = meta.NullInstance
		}
		if en.Flags&rgwcls.FlagDeleteMarker != 0 {
			v += " marker"
		}
		if en.Flags&rgwcls.FlagCurrent != 0 {
			v += ", current"
		}
		out = append(out, v)
	}
	return out
}

// del deletes k's version named instance as id, through DeleteObjects when
// multi is set, and returns the answer. A since that is not nil runs once,
// after the check's first read: a write landing between a delete's check of the
// policies and its removal.
func (d *taggedDeletes) del(ctx context.Context, id op.Identity, multi bool, instance string, since func()) error {
	GinkgoHelper()
	defer settle(d.s)
	env := *d.env
	if since != nil {
		env.Objects = &statHook{ObjectStore: d.env.Objects, fn: since}
	}
	r := &op.Request{Method: http.MethodDelete, Bucket: "b", Object: versionOfK(instance), Identity: id, Env: &env, Header: http.Header{}, Query: url.Values{}}
	if !multi {
		if instance != "" {
			r.Query.Set("versionId", instance)
		}
		return op.Run(ctx, &op.DeleteObject{}, r)
	}
	r.Method, r.Object, r.Query = http.MethodPost, meta.ObjKey{}, url.Values{"delete": {""}}
	r.Header.Set("Content-Length", "1")
	r.Body, r.ContentLength = strings.NewReader("x"), 1
	var results []op.DeleteResult
	Expect(op.Run(ctx, &op.DeleteObjects{
		Parse: func([]byte) ([]op.DeleteObjectsEntry, error) {
			return []op.DeleteObjectsEntry{{Key: versionOfK(instance)}}, nil
		},
		Status: func(err error) { Expect(err).NotTo(HaveOccurred()) },
		Begin:  func() error { return nil },
		Result: func(res op.DeleteResult) { results = append(results, res) },
	}, r)).To(Succeed())
	Expect(results).To(HaveLen(1))
	return results[0].Err
}

// ops is how many RADOS ops ran since the last reset of the counters on the
// heads of k and of its versions named, and on the bucket's index.
func (d *taggedDeletes) ops(instances ...string) string {
	marker := d.rec.Info.Bucket.Marker
	heads := []string{marker + "_k"}
	for _, v := range instances {
		heads = append(heads, marker+"__:"+v+"_k")
	}
	var reads, writes, index int
	for _, oid := range heads {
		reads += d.c.Reads(testDataPool, "", oid)
		writes += d.c.Writes(testDataPool, "", oid)
	}
	oid := indexShardOID(d.rec, "k")
	index = d.c.Reads(rookIndexPool, "", oid) + d.c.Writes(rookIndexPool, "", oid)
	return fmt.Sprintf("head reads %d, head writes %d, index %d", reads, writes, index)
}

const (
	tagsPolicy = `{"Version":"2012-10-17","Statement":[{"Effect":"%s","Principal":%s,"Action":"s3:DeleteObject*",` +
		`"Resource":"arn:aws:s3:::b/*","Condition":{"%s":{"%s":"%s"}}}]}`
	tagProtected = "protected=true"
	tagOpen      = "open=yes"
)

var (
	denyProtected = fmt.Sprintf(tagsPolicy, "Deny", `"*"`, "StringEquals", "s3:ExistingObjectTag/protected", "true")
	// denyClosed refuses what does not carry open=yes, what carries no tag
	// included.
	denyClosed = fmt.Sprintf(tagsPolicy, "Deny", `"*"`, "StringNotEquals", "s3:ExistingObjectTag/open", "yes")
	// allowOpen is bob's only grant.
	allowOpen = fmt.Sprintf(tagsPolicy, "Allow", `{"AWS":"arn:aws:iam:::user/bob"}`, "StringEquals", "s3:ExistingObjectTag/open", "yes")
	// denyAgent names no tag and binds no request here.
	denyAgent = fmt.Sprintf(tagsPolicy, "Deny", `"*"`, "StringEquals", "aws:UserAgent", "nobody")
)

// A delete naming no version removes the null version for good on every bucket
// whose versioning is not enabled, whatever version is current, and radosgw
// checks the tags of the current one
// (https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_op.cc#L5138-L5151 at v19.2.7,
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_op.cc#L5528-L5541 at v20.2.4;
// docs/differences.md, "A delete is checked with the tags of the version it
// removes").
var _ = Describe("a delete over the RADOS store under a policy naming a tag", cephtest.CheckCluster, func() {
	for _, rel := range []denc.Release{denc.Squid, denc.Tentacle} {
		for _, multi := range []bool{false, true} {
			name := "DeleteObject"
			if multi {
				name = "DeleteObjects"
			}
			Describe("on "+rel.String()+", through "+name, cephtest.On(rel), func() {
				var d *taggedDeletes
				BeforeEach(func(ctx SpecContext) { d = newTaggedDeletes(ctx, rel) })

				// nullBelow leaves k with a null version tagged null under v1,
				// tagged current, and nullOnTop the null version over v1. Each
				// leaves the bucket suspended, or never versioned, where v1 is
				// what a radosgw's write naming a versionId leaves.
				nullBelow := func(ctx context.Context, suspended bool, null, current string) {
					GinkgoHelper()
					d.put(ctx, "", null)
					if suspended {
						d.enable(ctx)
					}
					d.put(ctx, "v1", current)
					if suspended {
						d.suspend(ctx)
					}
					Expect(d.stat(ctx, "").Key.Instance).To(Equal("v1"), "v1 is current")
				}
				nullOnTop := func(ctx context.Context, suspended bool, null, below string) {
					GinkgoHelper()
					if suspended {
						d.enable(ctx)
					}
					d.put(ctx, "v1", below)
					if suspended {
						d.suspend(ctx)
					}
					d.put(ctx, "", null)
					Expect(d.stat(ctx, "").Key.Instance).To(BeEmpty(), "the null version is current")
				}
				// expectRefused deletes k's version named as id and checks that
				// it is refused as any delete is, with nothing written.
				expectRefused := func(ctx context.Context, id op.Identity, instance string) {
					GinkgoHelper()
					d.c.ResetCounters()
					Expect(d.del(ctx, id, multi, instance, nil)).To(Equal(op.ErrAccessDenied), "with no message of its own")
					Expect(d.c.WriteOrder(testDataPool, "")).To(BeEmpty())
					Expect(d.c.WriteOrder(rookIndexPool, "")).To(BeEmpty())
				}

				for _, b := range []struct {
					name      string
					suspended bool
				}{{"a suspended bucket", true}, {"a bucket never versioned", false}} {
					DescribeTable("naming no version on "+b.name+", is refused by the current version's tags or by the null version's",
						func(ctx SpecContext, policy string, as func() op.Identity, null, current string, allowed bool) {
							nullBelow(ctx, b.suspended, null, current)
							d.policy(ctx, policy)
							if !allowed {
								expectRefused(ctx, as(), "")
								Expect(d.exists(ctx, meta.NullInstance)).To(BeTrue(), "the null version stays")
								Expect(d.stat(ctx, "").Key.Instance).To(Equal("v1"), "v1 stays current")
								return
							}
							Expect(d.del(ctx, as(), multi, "", nil)).To(Succeed())
							Expect(d.exists(ctx, meta.NullInstance)).To(BeFalse(), "the null version is gone")
							Expect(d.exists(ctx, "v1")).To(BeTrue(), "v1 stays")
							Expect(d.stat(ctx, "").DeleteMarker).To(Equal(b.suspended), "a delete marker hides v1 on a suspended bucket alone")
						},
						Entry("a Deny, the null version tagged", denyProtected, func() op.Identity { return d.alice }, tagProtected, "", false),
						Entry("a Deny, the current version tagged", denyProtected, func() op.Identity { return d.alice }, "", tagProtected, false),
						Entry("a Deny, both tagged", denyProtected, func() op.Identity { return d.alice }, tagProtected, tagProtected, false),
						Entry("a Deny, neither tagged", denyProtected, func() op.Identity { return d.alice }, "", tagOpen, true),
						Entry("an Allow, the null version tagged", allowOpen, func() op.Identity { return d.bob }, tagOpen, "", false),
						Entry("an Allow, the current version tagged", allowOpen, func() op.Identity { return d.bob }, "", tagOpen, false),
						Entry("an Allow, both tagged", allowOpen, func() op.Identity { return d.bob }, tagOpen, tagOpen, true),
						Entry("an Allow, neither tagged", allowOpen, func() op.Identity { return d.bob }, "", "", false),
						Entry("a negated operator, the null version tagged", denyClosed, func() op.Identity { return d.alice }, tagOpen, "", false),
						Entry("a negated operator, the current version tagged", denyClosed, func() op.Identity { return d.alice }, "", tagOpen, false),
						Entry("a negated operator, both tagged", denyClosed, func() op.Identity { return d.alice }, tagOpen, tagOpen, true),
						Entry("a negated operator, neither tagged", denyClosed, func() op.Identity { return d.alice }, "", "", false),
					)
					It("naming no version on "+b.name+", is judged by the null version's tags alone when that is current", func(ctx SpecContext) {
						nullOnTop(ctx, b.suspended, tagOpen, tagProtected)
						d.policy(ctx, denyProtected)
						Expect(d.del(ctx, d.alice, multi, "", nil)).To(Succeed(), "v1's tag is not its own")
						Expect(d.exists(ctx, meta.NullInstance)).To(BeFalse())
						d.put(ctx, "", tagProtected)
						expectRefused(ctx, d.alice, "")
						Expect(d.exists(ctx, meta.NullInstance)).To(BeTrue())
					})
					It("naming no version on "+b.name+", is judged by the current version's tags alone when the key has no null version", func(ctx SpecContext) {
						if b.suspended {
							d.enable(ctx)
						}
						d.put(ctx, "v1", tagOpen)
						if b.suspended {
							d.suspend(ctx)
						}
						d.policy(ctx, allowOpen)
						Expect(d.del(ctx, d.bob, multi, "", nil)).To(Succeed(), "no check on a null version that is not there, which the Allow would not grant")
						Expect(d.exists(ctx, "v1")).To(BeTrue())
						d.policy(ctx, denyClosed)
						Expect(d.exists(ctx, meta.NullInstance)).To(BeFalse())
					})
				}

				It("naming no version on a suspended bucket, is refused by the tags of a null version below a delete marker", func(ctx SpecContext) {
					d.put(ctx, "", tagProtected)
					d.enable(ctx)
					Expect(d.del(ctx, d.alice, multi, "", nil)).To(Succeed(), "the delete marker")
					d.suspend(ctx)
					Expect(d.stat(ctx, "").DeleteMarker).To(BeTrue())
					d.policy(ctx, denyProtected)
					expectRefused(ctx, d.alice, "")
					Expect(d.exists(ctx, meta.NullInstance)).To(BeTrue())
				})
				DescribeTable("naming no version on a suspended bucket, is refused when the null version's tags cannot be read",
					func(ctx SpecContext, spoil func(head string)) {
						nullBelow(ctx, true, tagProtected, "")
						d.policy(ctx, denyProtected)
						head := d.rec.Info.Bucket.Marker + "_k"
						spoil(head)
						err := d.del(ctx, d.alice, multi, "", nil)
						d.c.BeforeRead(testDataPool, "", head, nil)
						if multi {
							Expect(err).To(Equal(op.ErrAccessDenied), "as any key refused")
						} else {
							Expect(err).To(MatchError(op.ErrInternalError))
						}
						Expect(d.exists(ctx, meta.NullInstance)).To(BeTrue())
						Expect(d.stat(ctx, "").Key.Instance).To(Equal("v1"), "v1 stays current")
					},
					Entry("since they do not decode", func(head string) {
						d.c.Edit(testDataPool, "", head, func(o *cephstate.Object) { o.Xattrs[tags.Attr] = []byte{0xff, '&'} })
					}),
					Entry("since its head's read fails", func(head string) {
						reads := 0
						d.c.BeforeRead(testDataPool, "", head, func() {
							// The first follows the OLH to v1.
							if reads++; reads == 2 {
								d.c.FailNextRead(testDataPool, "", head, syscall.EIO)
							}
						})
					}),
				)
				It("naming the null version, removes the null delete marker over null data whose replay has not run", func(ctx SpecContext) {
					nullOnTop(ctx, true, tagOpen, "")
					d.policy(ctx, denyProtected)
					Expect(d.s.DeleteObject(ctx, d.rec, versionOfK(""), op.DeleteParams{SkipOLHUpdate: true, LockDecided: true})).Error().NotTo(HaveOccurred())
					settle(d.s)
					Expect(d.listed()).To(Equal([]string{"null marker, current", "v1"}))
					Expect(d.exists(ctx, meta.NullInstance)).To(BeTrue(), "the head holds the data still, which the check reads")
					Expect(d.del(ctx, d.alice, multi, meta.NullInstance, nil)).To(Succeed(), "held to the marker the removal finds")
					Expect(d.listed()).To(Equal([]string{"v1, current"}))
					Expect(d.exists(ctx, meta.NullInstance)).To(BeFalse())
				})
				It("naming the null version, is judged by its own tags, whichever is current", func(ctx SpecContext) {
					nullBelow(ctx, true, tagProtected, "")
					d.policy(ctx, denyProtected)
					expectRefused(ctx, d.alice, meta.NullInstance)
					Expect(d.del(ctx, d.alice, multi, "v1", nil)).To(Succeed())
					Expect(d.exists(ctx, "v1")).To(BeFalse())
				})
				// Later radosgw releases remove the version instead
				// (https://tracker.ceph.com/issues/83175).
				It("naming no version on an enabled bucket, writes a delete marker and keeps every version", func(ctx SpecContext) {
					d.put(ctx, "", tagProtected)
					d.enable(ctx)
					d.put(ctx, "v1", "")
					d.policy(ctx, denyProtected)
					Expect(d.del(ctx, d.alice, multi, "", nil)).To(Succeed(), "nothing of the null version is removed, so its tags do not decide")
					Expect(d.stat(ctx, "").DeleteMarker).To(BeTrue())
					Expect(d.exists(ctx, "v1")).To(BeTrue())
					Expect(d.exists(ctx, meta.NullInstance)).To(BeTrue())
				})

				Describe("whose version changes between the check and the removal", func() {
					never := func(context.Context) {}
					// The deletes and what they remove: seed writes k,
					// named is the version the delete names, removed the one it
					// removes.
					for _, race := range []struct {
						name           string
						seed           func(context.Context)
						named, removed string
						versioned      bool
					}{
						{"a plain object", never, "", "", false},
						{"a plain object named null", never, meta.NullInstance, "", false},
						{"the null version over another on a bucket never versioned", func(ctx context.Context) { d.put(ctx, "v1", "") }, "", "", false},
						{"a version named on a bucket never versioned", func(ctx context.Context) { d.put(ctx, "v0", "") }, "v1", "v1", false},
						{"a version named on an enabled bucket", func(ctx context.Context) { d.enable(ctx); d.put(ctx, "v0", "") }, "v1", "v1", true},
						{"the null version named on a suspended bucket", func(ctx context.Context) { d.enable(ctx); d.put(ctx, "v0", ""); d.suspend(ctx) }, meta.NullInstance, "", true},
						{"a version named on a suspended bucket", func(ctx context.Context) { d.enable(ctx); d.put(ctx, "v0", ""); d.suspend(ctx) }, "v1", "v1", true},
						{"the null version of a suspended bucket", func(ctx context.Context) { d.enable(ctx); d.put(ctx, "v0", ""); d.suspend(ctx) }, "", "", true},
					} {
						expectKept := func(ctx context.Context, err error) {
							GinkgoHelper()
							Expect(err).To(Equal(op.ErrAccessDenied))
							removed := race.removed
							if removed == "" {
								removed = meta.NullInstance
							}
							st := d.stat(ctx, removed)
							Expect(st.Exists).To(BeTrue(), "the version stays")
							Expect(st.Attrs).To(HaveKeyWithValue(tags.Attr, tagAttr(tagProtected)))
							Expect(d.stat(ctx, "").Exists).To(BeTrue(), "no delete marker is written")
						}
						It("keeps "+race.name+" written again under a tag the policy denies", func(ctx SpecContext) {
							race.seed(ctx)
							d.put(ctx, race.removed, "")
							d.policy(ctx, denyProtected)
							err := d.del(ctx, d.alice, multi, race.named, func() { d.put(ctx, race.removed, tagProtected) })
							expectKept(ctx, err)
						})
						It("keeps "+race.name+" given a tag the policy denies", func(ctx SpecContext) {
							race.seed(ctx)
							d.put(ctx, race.removed, "")
							d.policy(ctx, denyProtected)
							instance := race.removed
							if instance == "" {
								instance = meta.NullInstance
							}
							err := d.del(ctx, d.alice, multi, race.named, func() { d.tag(ctx, instance, tagProtected) })
							expectKept(ctx, err)
						})
						It("keeps "+race.name+" written, under a tag the policy denies, where the check found none", func(ctx SpecContext) {
							race.seed(ctx)
							d.policy(ctx, denyProtected)
							err := d.del(ctx, d.alice, multi, race.named, func() { d.put(ctx, race.removed, tagProtected) })
							expectKept(ctx, err)
						})
						It("removes "+race.name+" written again under tags the policy allows", func(ctx SpecContext) {
							race.seed(ctx)
							d.put(ctx, race.removed, "")
							d.policy(ctx, denyProtected)
							err := d.del(ctx, d.alice, multi, race.named, func() { d.put(ctx, race.removed, tagOpen) })
							Expect(err).NotTo(HaveOccurred())
							removed := race.removed
							if removed == "" {
								removed = meta.NullInstance
							}
							Expect(d.exists(ctx, removed)).To(BeFalse())
						})
						for _, lock := range []bool{false, true} {
							name := "gives up on " + race.name + " with 503 SlowDown, and leaves it as it was, once a writer has tagged it before each of four removals"
							if lock {
								if !race.versioned {
									continue
								}
								name += ", under object lock"
							}
							It(name, func(ctx SpecContext) {
								race.seed(ctx)
								d.put(ctx, race.removed, "")
								if lock {
									d.store(ctx, func(rec *op.BucketRecord) { rec.Info.Flags |= meta.BucketObjLockEnabled })
								}
								d.policy(ctx, denyProtected)
								removed := race.removed
								if removed == "" {
									removed = meta.NullInstance
								}
								was := d.listed()
								var writing atomic.Bool
								writes := 0
								write := func() {
									if !writing.CompareAndSwap(false, true) {
										return
									}
									defer writing.Store(false)
									if d.exists(ctx, removed) {
										d.tag(ctx, removed, tagOpen)
										writes++
									}
								}
								index, head := indexShardOID(d.rec, "k"), d.rec.Info.Bucket.Marker+"_"+versionOfK(race.removed).OID()
								if race.versioned {
									// Between the index change and the replay that removes the head.
									d.c.AfterWrite(rookIndexPool, "", index, func() {
										defer GinkgoRecover()
										steps := d.c.LastWrite(rookIndexPool, "", index).Steps()
										if callsMethod(steps, "bucket_link_olh") || callsMethod(steps, "bucket_unlink_instance") {
											write()
										}
									})
								} else {
									d.c.BeforeWrite(testDataPool, "", head, func(*cephstate.Object) {
										defer GinkgoRecover()
										write()
									})
								}
								err := d.del(ctx, d.alice, multi, race.named, nil)
								d.c.AfterWrite(rookIndexPool, "", index, nil)
								d.c.BeforeWrite(testDataPool, "", head, nil)
								Expect(err).To(MatchError(op.ErrSlowDown))
								if race.versioned {
									Expect(writes).To(Equal(8), "one after each removal's index change, and one after the link that undoes it")
								} else {
									Expect(writes).To(Equal(4), "one before each removal")
								}
								Expect(op.AsError(err).Status).To(Equal(http.StatusServiceUnavailable))
								Expect(d.exists(ctx, removed)).To(BeTrue())
								Expect(d.listed()).To(Equal(was))
							})
						}
					}
				})

				// The counts under no policy and under one naming no tag are those
				// of a delete before its check read the version it removes.
				DescribeTable("costs a request whose policies name no tag nothing, and each other the reads its check needs",
					func(ctx SpecContext, seed func(context.Context), instance, untagged, tagged string) {
						for _, p := range []struct{ name, doc, want string }{{"no policy", "", untagged}, {"a policy naming no tag", denyAgent, untagged}, {"a policy naming a tag", denyProtected, tagged}} {
							d = newTaggedDeletes(ctx, rel)
							seed(ctx)
							if p.doc != "" {
								d.policy(ctx, p.doc)
							}
							d.c.ResetCounters()
							Expect(d.del(ctx, d.alice, multi, instance, nil)).To(Succeed())
							Expect(d.ops("v1", "v2")).To(Equal(p.want), "under %s", p.name)
						}
					},
					deleteCosts(func() *taggedDeletes { return d }),
				)
			})
		}
	}
})

// deleteCosts is, for each bucket state and form of delete, what a delete
// costs under policies that name no tag, and under one that names one.
func deleteCosts(d func() *taggedDeletes) []TableEntry {
	below := func(state func(*taggedDeletes, context.Context)) func(context.Context) {
		return func(ctx context.Context) {
			GinkgoHelper()
			d().put(ctx, "", "")
			d().enable(ctx)
			d().put(ctx, "v1", "")
			state(d(), ctx)
		}
	}
	enabled := func(*taggedDeletes, context.Context) {}
	suspended := (*taggedDeletes).suspend
	return []TableEntry{
		Entry("a plain object", func(ctx context.Context) { d().put(ctx, "", "") }, "", "head reads 1, head writes 1, index 2", "head reads 2, head writes 1, index 2"),
		Entry("a plain object named null", func(ctx context.Context) { d().put(ctx, "", "") }, meta.NullInstance, "head reads 1, head writes 1, index 2", "head reads 2, head writes 1, index 2"),
		Entry("a missing key", func(context.Context) {}, "", "head reads 1, head writes 0, index 0", "head reads 2, head writes 0, index 0"),
		Entry("a missing key on a suspended bucket", func(ctx context.Context) { d().suspend(ctx) }, "", "head reads 1, head writes 2, index 3", "head reads 4, head writes 2, index 3"),
		Entry("a missing key on an enabled bucket", func(ctx context.Context) { d().enable(ctx) }, "", "head reads 1, head writes 2, index 3", "head reads 2, head writes 2, index 3"),
		Entry("a key with versions on a bucket never versioned, the null version current", func(ctx context.Context) {
			d().put(ctx, "v1", "")
			d().put(ctx, "", "")
		}, "", "head reads 5, head writes 3, index 21", "head reads 6, head writes 3, index 21"),
		Entry("a key with versions on a bucket never versioned, the null version below", func(ctx context.Context) {
			d().put(ctx, "", "")
			d().put(ctx, "v1", "")
		}, "", "head reads 5, head writes 3, index 20", "head reads 8, head writes 3, index 20"),
		Entry("the current version on an enabled bucket", below(enabled), "", "head reads 1, head writes 2, index 3", "head reads 3, head writes 2, index 3"),
		Entry("the null version named on an enabled bucket", below(enabled), meta.NullInstance, "head reads 2, head writes 3, index 11", "head reads 5, head writes 3, index 11"),
		Entry("a version named on an enabled bucket", below(enabled), "v1", "head reads 3, head writes 3, index 7", "head reads 5, head writes 3, index 7"),
		Entry("the null version below another on a suspended bucket", below(suspended), "", "head reads 2, head writes 3, index 8", "head reads 6, head writes 3, index 8"),
		Entry("the null version current on a suspended bucket", func(ctx context.Context) {
			d().enable(ctx)
			d().put(ctx, "v1", "")
			d().suspend(ctx)
			d().put(ctx, "", "")
		}, "", "head reads 2, head writes 3, index 8", "head reads 4, head writes 3, index 8"),
		Entry("a null delete marker current on a suspended bucket", func(ctx context.Context) {
			d().enable(ctx)
			d().put(ctx, "v1", "")
			d().suspend(ctx)
			Expect(d().del(ctx, d().alice, false, "", nil)).To(Succeed())
		}, "", "head reads 1, head writes 2, index 3", "head reads 5, head writes 2, index 6"),
		Entry("a version current, and no null version, on a suspended bucket", func(ctx context.Context) {
			d().enable(ctx)
			d().put(ctx, "v1", "")
			d().suspend(ctx)
		}, "", "head reads 1, head writes 2, index 3", "head reads 6, head writes 2, index 6"),
		Entry("the null version named on a suspended bucket", below(suspended), meta.NullInstance, "head reads 2, head writes 3, index 11", "head reads 5, head writes 3, index 11"),
		Entry("a version named on a suspended bucket", below(suspended), "v1", "head reads 3, head writes 3, index 7", "head reads 5, head writes 3, index 7"),
	}
}
