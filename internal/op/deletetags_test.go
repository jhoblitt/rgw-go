//go:build integration

package op_test

import (
	"bytes"
	"context"
	"fmt"
	"net/http"
	"strings"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jhoblitt/rgw-go/internal/acl"
	"github.com/jhoblitt/rgw-go/internal/meta"
	"github.com/jhoblitt/rgw-go/internal/op"
	"github.com/jhoblitt/rgw-go/internal/op/opfakes"
	"github.com/jhoblitt/rgw-go/internal/policy"
	"github.com/jhoblitt/rgw-go/internal/tags"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephstate"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephtap"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephtest"
)

// The authorizer refuses a version tagged refusedTag, as an evaluator under a
// Deny on the tag does.
var _ = Describe("the tags a delete is checked with", cephtest.CheckCluster, func() {
	for _, multi := range []bool{false, true} {
		name := "DeleteObject"
		if multi {
			name = "DeleteObjects"
		}
		Describe("through "+name, func() {
			const (
				refusedTag = "protected"
				suspended  = uint32(meta.BucketVersioned | meta.BucketVersionsSuspended)
			)
			var (
				f *writeFixture
				w *deleteWatch
				// judged are the states the authorizer read.
				judged []*op.ObjectState
			)
			k := func(instance string) meta.ObjKey { return meta.ObjKey{Name: "k", Instance: instance} }
			tagged := func(tag string) map[string][]byte {
				GinkgoHelper()
				attrs := map[string][]byte{meta.AttrACL: f.aliceACL}
				if tag != "" {
					var set tags.Set
					Expect(set.Add("class", tag, tags.MaxObjectTags)).To(Succeed())
					attrs[tags.Attr] = encodeTags(set)
				}
				return attrs
			}
			// store has plain hold k's null version tagged null, and v1 over it
			// tagged current, and then have flags.
			store := func(ctx context.Context, current, null string, flags uint32) {
				GinkgoHelper()
				f.putObject(ctx, k(""), []byte("null"), tagged(null))
				f.setBucketFlags(ctx, meta.BucketVersioned)
				f.putObject(ctx, k("v1"), []byte("one"), tagged(current))
				f.rec = editBucket(ctx, f.store, func(rec *op.BucketRecord) { rec.Info.Flags = flags })
			}
			// tag tags k's version instance as another request does, and holds
			// it by a legal hold when hold is set.
			tag := func(ctx context.Context, instance, with string, hold bool) {
				GinkgoHelper()
				st, err := f.store.StatObject(ctx, f.rec, k(instance))
				Expect(err).NotTo(HaveOccurred())
				Expect(st.Exists).To(BeTrue())
				set := tagged(with)
				var rm []string
				if with == "" {
					rm = []string{tags.Attr}
				}
				if hold {
					set[meta.AttrObjectLegalHold] = legalHoldBytes("ON")
				}
				Expect(f.store.SetObjectAttrs(ctx, st, set, rm)).To(Succeed())
			}
			BeforeEach(func(ctx SpecContext) {
				f = newWriteSite(ctx)
				judged = nil
				w = &deleteWatch{ObjectStore: f.store}
				authz := &opfakes.FakeAuthorizer{}
				judge := func(ctx context.Context, r *op.Request) error {
					Expect(r.StatForTags).NotTo(BeNil(), "every delete says which version is checked")
					st, err := r.StatForTags(ctx)
					if err != nil {
						return op.ErrInternalError
					}
					judged = append(judged, st)
					if bytes.Contains(st.Attrs[tags.Attr], []byte(refusedTag)) {
						return op.ErrAccessDenied
					}
					return nil
				}
				authz.VerifyBucketStub = func(ctx context.Context, r *op.Request, _ policy.Action, _ acl.Permission) error {
					if multi {
						return nil // the request's own check, of no key
					}
					return judge(ctx, r)
				}
				authz.VerifyBucketInStub = func(ctx context.Context, r *op.Request, _ policy.Action, _ acl.Permission, _ *op.BucketRecord, _ meta.ObjKey) error {
					return judge(ctx, r)
				}
				f.env.Objects, f.env.Authz = w, authz
			})
			// del deletes k's version named instance as id.
			del := func(ctx context.Context, id op.Identity, instance string) error {
				GinkgoHelper()
				if !multi {
					r := f.req(http.MethodDelete, "plain", "k")
					r.Object, r.Identity = k(instance), id
					err := op.Run(ctx, &op.DeleteObject{}, r)
					Expect(r.StatForTags).To(BeNil(), "the request itself is left as it was")
					return err
				}
				m := &multiDelete{}
				r := f.multiReq("x")
				r.Identity = id
				Expect(op.Run(ctx, m.op([]op.DeleteObjectsEntry{{Key: k(instance)}}, nil), r)).To(Succeed())
				Expect(m.results).To(HaveLen(1))
				return m.results[0].Err
			}
			// held is the state the store's delete n, from 0, is held to.
			held := func(n int) op.DeleteParams {
				GinkgoHelper()
				Expect(len(w.removed())).To(BeNumerically(">", n))
				return w.removed()[n].p
			}
			admin := func() op.Identity {
				id := f.alice
				id.Admin = true
				return id
			}

			DescribeTable("are the current version's and the null version's, which the removal is held to",
				func(ctx SpecContext, flags uint32) {
					store(ctx, "", "", flags)
					Expect(del(ctx, f.alice, "")).To(Succeed())
					Expect(w.states()).To(HaveLen(2))
					current, null := w.states()[0], w.states()[1]
					Expect(current.Key.Instance).To(Equal("v1"))
					Expect(null.Key.Instance).To(Equal(meta.NullInstance))
					Expect(judged).To(HaveExactElements(BeIdenticalTo(current), BeIdenticalTo(null)))
					if flags == 0 {
						p := held(0)
						p.Again = nil // which no two of are equal
						Expect(p).To(Equal(op.DeleteParams{AssertEpoch: null.Epoch, MarkerOwner: p.MarkerOwner, MarkerOwnerDisplayName: p.MarkerOwnerDisplayName}))
					} else {
						Expect(held(0).Expect).To(BeIdenticalTo(null))
						Expect(held(0).AssertEpoch).To(BeZero())
					}
				},
				Entry("on a suspended bucket", suspended),
				Entry("on a bucket never versioned", uint32(0)),
			)
			DescribeTable("refuse the delete when either version's do, the current version's first",
				func(ctx SpecContext, current, null string, reads int) {
					store(ctx, current, null, suspended)
					Expect(del(ctx, f.alice, "")).To(Equal(op.ErrAccessDenied), "with nothing to say which version refused it")
					Expect(judged).To(HaveLen(reads))
					Expect(w.removed()).To(BeEmpty())
				},
				Entry("the current version's", refusedTag, "", 1),
				Entry("the null version's", "", refusedTag, 2),
				Entry("both", refusedTag, refusedTag, 1),
			)
			DescribeTable("hold the removal to a version that was not there",
				func(ctx SpecContext, flags uint32) {
					f.setBucketFlags(ctx, flags)
					Expect(del(ctx, f.alice, "")).To(Succeed())
					Expect(judged).To(HaveLen(1), "a missing key has no null version")
					Expect(held(0).Expect).To(HaveField("Exists", false))
				},
				Entry("on a suspended bucket", suspended),
				Entry("on a bucket never versioned", uint32(0)),
			)
			It("are the null version's under a current delete marker too", func(ctx SpecContext) {
				f.putObject(ctx, k(""), []byte("null"), tagged(refusedTag))
				f.setBucketFlags(ctx, meta.BucketVersioned)
				_, err := f.store.DeleteObject(ctx, f.rec, k(""), op.DeleteParams{})
				Expect(err).NotTo(HaveOccurred())
				f.setBucketFlags(ctx, suspended)
				Expect(del(ctx, f.alice, "")).To(MatchError(op.ErrAccessDenied))
				Expect(w.removed()).To(BeEmpty(), "the check refuses it, not the removal")
				Expect(w.states()[0].DeleteMarker).To(BeTrue())
			})
			It("are not judged again when the null version is gone by the removal, which leaves nothing to remove", func(ctx SpecContext) {
				store(ctx, "", "", suspended)
				w.beforeRemoval = onCall(0, func(ctx context.Context) {
					_, err := f.store.DeleteObject(ctx, f.rec, k(meta.NullInstance), op.DeleteParams{})
					Expect(err).NotTo(HaveOccurred())
				})
				Expect(del(ctx, f.alice, "")).To(Succeed())
				Expect(w.removed()).To(HaveLen(2))
				Expect(w.removed()[0].err).To(MatchError(op.ErrConcurrentModification))
				Expect(w.states()).To(HaveLen(5), "the version removed, then the check's own two")
				gone := w.states()[2]
				Expect(gone.Exists).To(BeFalse())
				Expect(judged).To(HaveLen(3), "the current version again: a policy that allows by a tag would refuse a version that is not there")
				Expect(held(1).Expect).To(BeIdenticalTo(gone))
			})
			It("are the current version's alone on an enabled bucket, where a delete naming none removes nothing and is not held", func(ctx SpecContext) {
				store(ctx, "", refusedTag, meta.BucketVersioned)
				Expect(del(ctx, f.alice, "")).To(Succeed())
				Expect(judged).To(HaveLen(1))
				Expect(held(0).Expect).To(BeNil())
				Expect(w.states()).To(HaveLen(1))
			})
			It("are, for a null delete marker over null data its removal clears, the data's too", func(ctx SpecContext) {
				store(ctx, "", "", meta.BucketVersioned)
				// A suspended bucket's delete replaces the null version by a
				// marker, and a null write after it fails once its data is
				// stored, which the index then has no record of.
				w.beforeRemoval = onCall(0, func(ctx context.Context) {
					rec := *f.rec
					rec.Info.Flags = suspended
					_, err := f.store.DeleteObject(ctx, &rec, k(""), op.DeleteParams{})
					Expect(err).NotTo(HaveOccurred())
					f.site().Settle(&rec)
					failed := f.site().Site.On(cephtap.Writes, cephtap.Calls("bucket_complete_op")).Refuse(cephtap.EIO)
					_, err = f.store.PutObject(ctx, &rec, k(""), strings.NewReader("again"), op.PutParams{Size: 5, Attrs: tagged(refusedTag)})
					Expect(err).To(HaveOccurred())
					Expect(failed.Hits()).To(Equal(1))
				})
				Expect(del(ctx, f.alice, meta.NullInstance)).To(MatchError(op.ErrAccessDenied))
				marker := w.states()[1]
				Expect(marker.DeleteMarker).To(BeTrue())
				Expect(marker.NullData).NotTo(BeNil())
				last := judged[len(judged)-1]
				Expect(last.Exists).To(BeTrue())
				Expect(last.Attrs).To(HaveKeyWithValue(tags.Attr, tagged(refusedTag)[tags.Attr]))
				Expect(w.removed()).To(HaveLen(1))
			})
			// The id is one only radosgw writes, on a versionId it is asked for:
			// its head has another name than the one the id gives, so the store
			// answers a read of it NoSuchKey.
			DescribeTable("take a current version whose id holds an underscore for none, and still judge the null version removed",
				func(ctx SpecContext, null string, want error) {
					store(ctx, "", null, suspended)
					p := f.headOf(k(""))
					f.site().Site.Edit(p.pool, p.ns, p.oid, func(o *cephstate.Object) {
						o.Xattrs[meta.AttrOLHInfo] = bytes.ReplaceAll(o.Xattrs[meta.AttrOLHInfo], []byte("v1"), []byte("_1"))
					})
					Expect(f.store.StatObject(ctx, f.rec, k(""))).Error().To(MatchError(op.ErrNoSuchKey))

					err := del(ctx, f.alice, "")
					Expect(judged).To(HaveLen(3))
					Expect(judged[0].Exists).To(BeFalse())
					Expect(judged[1].Exists).To(BeFalse(), "the current version, judged again")
					Expect(judged[2].Key.Instance).To(Equal(meta.NullInstance))
					Expect(w.removed()[0].p.Expect).To(BeIdenticalTo(judged[0]))
					Expect(w.removed()[0].err).To(MatchError(op.ErrConcurrentModification), "the null version is there")
					st, serr := f.store.StatObject(ctx, f.rec, k(meta.NullInstance))
					Expect(serr).NotTo(HaveOccurred())
					if want == nil {
						Expect(err).NotTo(HaveOccurred())
						Expect(st.Exists).To(BeFalse())
						return
					}
					Expect(err).To(MatchError(want))
					Expect(w.removed()).To(HaveLen(1))
					Expect(st.Exists).To(BeTrue())
				},
				Entry("untagged", "", nil),
				Entry("protected", refusedTag, op.ErrAccessDenied),
			)
			DescribeTable("refuse with 503 SlowDown, and remove nothing, once other writes have refused four removals",
				func(ctx SpecContext, flags uint32, checks int) {
					store(ctx, "", "", flags)
					w.beforeRemoval = func(ctx context.Context, n int) { tag(ctx, "v1", fmt.Sprint("other", n), false) }
					err := del(ctx, f.alice, "v1")
					Expect(err).To(MatchError(op.ErrSlowDown))
					Expect(op.AsError(err).Status).To(Equal(http.StatusServiceUnavailable))
					Expect(err).NotTo(MatchError(op.ErrConcurrentModification), "which DeleteObject answers as a success")
					Expect(w.removed()).To(HaveLen(lockedDeleteAttempts))
					Expect(judged).To(HaveLen(checks), "each try is judged, a later one on the check's own read too")
					st, err := f.store.StatObject(ctx, f.rec, k("v1"))
					Expect(err).NotTo(HaveOccurred())
					Expect(st.Exists).To(BeTrue(), "the version is kept")
				},
				Entry("on a versioned bucket", uint32(meta.BucketVersioned), 2*lockedDeleteAttempts-1),
				Entry("under object lock, whose own read is judged too", uint32(meta.BucketVersioned|meta.BucketObjLockEnabled), 2*lockedDeleteAttempts),
			)

			Describe("under object lock", func() {
				const locked = suspended | meta.BucketObjLockEnabled
				It("answer before the lock does", func(ctx SpecContext) {
					store(ctx, "", "", locked)
					tag(ctx, meta.NullInstance, refusedTag, true)
					err := del(ctx, f.alice, "")
					Expect(err).To(MatchError(op.ErrAccessDenied))
					Expect(op.AsError(err).Message).To(BeEmpty(), "not the lock's message")
					Expect(w.removed()).To(BeEmpty())
				})
				It("leave the lock's own answer to the lock", func(ctx SpecContext) {
					store(ctx, "", "", locked)
					tag(ctx, meta.NullInstance, "", true)
					err := del(ctx, f.alice, "")
					Expect(err).To(MatchError(op.ErrAccessDenied))
					Expect(op.AsError(err).Message).To(Equal(msgForbiddenByLock))
					Expect(w.removed()).To(BeEmpty())
				})
				It("are judged again, ahead of the lock, on the state read for the lock", func(ctx SpecContext) {
					store(ctx, "", "", locked)
					// The check reads the current version, then the null one, which the lock's read reads again.
					w.beforeRead = onCall(2, func(ctx context.Context) { tag(ctx, meta.NullInstance, refusedTag, true) })
					err := del(ctx, f.alice, "")
					Expect(err).To(MatchError(op.ErrAccessDenied))
					Expect(op.AsError(err).Message).To(BeEmpty())
					Expect(w.removed()).To(BeEmpty())
				})
				It("hold the removal to the state the lock was checked on", func(ctx SpecContext) {
					store(ctx, "", "", locked)
					Expect(del(ctx, f.alice, "")).To(Succeed())
					Expect(w.states()).To(HaveLen(3))
					Expect(held(0).Expect).To(BeIdenticalTo(w.states()[2]))
				})
			})

			It("bind an admin's DeleteObjects, and not its DeleteObject, which op.Run lets through a policy's refusal", func(ctx SpecContext) {
				store(ctx, "", refusedTag, suspended)
				err := del(ctx, admin(), "")
				if multi {
					Expect(err).To(MatchError(op.ErrAccessDenied))
					Expect(w.removed()).To(BeEmpty())
					tag(ctx, meta.NullInstance, "", false)
					Expect(del(ctx, admin(), "")).To(Succeed())
					Expect(held(0).Expect).To(BeIdenticalTo(w.states()[len(w.states())-1]))
					return
				}
				Expect(err).NotTo(HaveOccurred())
				Expect(held(0).Expect).To(BeNil())
				f.putObject(ctx, k(""), []byte("again"), tagged(""))
				Expect(del(ctx, admin(), "")).To(Succeed())
				Expect(held(1).Expect).To(BeNil(), "a tag written since would not refuse it either")
			})

			Describe("of a delete the store answers ErrVersioningSet", func() {
				// race has another request set flags, and tag the null version
				// null, once the request has loaded the bucket and checked k,
				// which v1 is over on a bucket whose flags say nothing of it.
				race := func(ctx context.Context, flags uint32, null string) {
					GinkgoHelper()
					store(ctx, "", "", 0)
					w.beforeRemoval = onCall(0, func(ctx context.Context) {
						tag(ctx, meta.NullInstance, null, false)
						editBucket(ctx, f.store, func(rec *op.BucketRecord) { rec.Info.Flags = flags })
					})
				}
				It("are read again under the bucket's stored record, and refuse it", func(ctx SpecContext) {
					race(ctx, suspended, refusedTag)
					Expect(del(ctx, f.alice, "")).To(MatchError(op.ErrAccessDenied))
					Expect(w.removed()).To(HaveLen(1))
					Expect(w.removed()[0].err).To(MatchError(op.ErrVersioningSet))
				})
				It("hold the second delete to the version read again", func(ctx SpecContext) {
					race(ctx, suspended, "other")
					Expect(del(ctx, f.alice, "")).To(Succeed())
					Expect(w.removed()[0].err).To(MatchError(op.ErrVersioningSet))
					Expect(w.states()).To(HaveLen(5))
					Expect(held(1).Expect).To(BeIdenticalTo(w.states()[2]))
				})
				It("do not hold a delete that writes a marker on the bucket enabled since", func(ctx SpecContext) {
					race(ctx, meta.BucketVersioned, refusedTag)
					Expect(del(ctx, f.alice, "")).To(Succeed())
					Expect(w.removed()).To(HaveLen(2))
					Expect(w.removed()[0].err).To(MatchError(op.ErrVersioningSet))
					Expect(held(1).Expect).To(BeNil())
				})
			})
		})
	}
})
