package op_test

import (
	"bytes"
	"context"
	"fmt"
	"net/http"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jhoblitt/rgw-go/internal/acl"
	"github.com/jhoblitt/rgw-go/internal/denc"
	"github.com/jhoblitt/rgw-go/internal/meta"
	"github.com/jhoblitt/rgw-go/internal/op"
	"github.com/jhoblitt/rgw-go/internal/op/opfakes"
	"github.com/jhoblitt/rgw-go/internal/policy"
	"github.com/jhoblitt/rgw-go/internal/tags"
)

// The store is a fake that answers each version's reads from versions, and the
// authorizer one that refuses a version tagged refusedTag, as an evaluator
// under a Deny on the tag does.
var _ = Describe("the tags a delete is checked with", func() {
	for _, multi := range []bool{false, true} {
		name := "DeleteObject"
		if multi {
			name = "DeleteObjects"
		}
		Describe("through "+name, func() {
			const refusedTag = "protected"
			var (
				f     *writeFixture
				stub  *opfakes.FakeObjectStore
				authz *opfakes.FakeAuthorizer
				// versions are the states a read of each instance returns, in
				// turn, the last for every read past them, and an instance it
				// does not name is none. judged are the states the authorizer
				// read.
				versions map[string][]*op.ObjectState
				judged   []*op.ObjectState
			)
			k := func(instance string) meta.ObjKey { return meta.ObjKey{Name: "k", Instance: instance} }
			version := func(instance, tag string) *op.ObjectState {
				st := &op.ObjectState{Bucket: f.rec, Key: k(instance), Exists: true, Epoch: 7, Attrs: map[string][]byte{}}
				if tag != "" {
					st.Attrs[tags.Attr] = []byte(tag)
				}
				return st
			}
			locked := func(st *op.ObjectState) *op.ObjectState {
				st.Attrs[meta.AttrObjectLegalHold] = legalHoldBytes("ON")
				return st
			}
			BeforeEach(func(ctx SpecContext) {
				f = newWriteFixture(ctx, denc.Squid)
				versions, judged = map[string][]*op.ObjectState{}, nil
				stub, authz = &opfakes.FakeObjectStore{}, &opfakes.FakeAuthorizer{}
				read := func(_ context.Context, rec *op.BucketRecord, key meta.ObjKey) (*op.ObjectState, error) {
					states := versions[key.Instance]
					if len(states) == 0 {
						return nil, fmt.Errorf("no version: %w", op.ErrNoSuchKey)
					}
					if len(states) > 1 {
						versions[key.Instance] = states[1:]
					}
					return states[0], nil
				}
				stub.StatObjectStub, stub.StatForRemovalStub = read, read
				stub.DeleteObjectReturns(&op.DeleteObjectResult{}, nil)
				judge := func(ctx context.Context, r *op.Request) error {
					Expect(r.StatForTags).NotTo(BeNil(), "every delete says which version is checked")
					st, err := r.StatForTags(ctx)
					if err != nil {
						return op.ErrInternalError
					}
					judged = append(judged, st)
					if bytes.Equal(st.Attrs[tags.Attr], []byte(refusedTag)) {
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
				f.env.Objects, f.env.Authz = stub, authz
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
				Expect(stub.DeleteObjectCallCount()).To(BeNumerically(">", n))
				_, _, _, p := stub.DeleteObjectArgsForCall(n)
				return p
			}
			admin := func() op.Identity {
				id := f.alice
				id.Admin = true
				return id
			}

			DescribeTable("are the current version's and the null version's, which the removal is held to",
				func(ctx SpecContext, flags uint32) {
					f.setBucketFlags(ctx, flags)
					current, null := version("v1", ""), version(meta.NullInstance, "")
					versions[""], versions[meta.NullInstance] = []*op.ObjectState{current}, []*op.ObjectState{null}
					Expect(del(ctx, f.alice, "")).To(Succeed())
					Expect(judged).To(HaveExactElements(BeIdenticalTo(current), BeIdenticalTo(null)))
					if flags == 0 {
						Expect(held(0)).To(Equal(op.DeleteParams{AssertEpoch: null.Epoch, MarkerOwner: held(0).MarkerOwner, MarkerOwnerDisplayName: held(0).MarkerOwnerDisplayName}))
					} else {
						Expect(held(0).Expect).To(BeIdenticalTo(null))
						Expect(held(0).AssertEpoch).To(BeZero())
					}
				},
				Entry("on a suspended bucket", uint32(meta.BucketVersioned|meta.BucketVersionsSuspended)),
				Entry("on a bucket never versioned", uint32(0)),
			)
			DescribeTable("refuse the delete when either version's do, the current version's first",
				func(ctx SpecContext, current, null string, reads int) {
					f.setBucketFlags(ctx, meta.BucketVersioned|meta.BucketVersionsSuspended)
					versions[""] = []*op.ObjectState{version("v1", current)}
					versions[meta.NullInstance] = []*op.ObjectState{version(meta.NullInstance, null)}
					Expect(del(ctx, f.alice, "")).To(Equal(op.ErrAccessDenied), "with nothing to say which version refused it")
					Expect(judged).To(HaveLen(reads))
					Expect(stub.DeleteObjectCallCount()).To(BeZero())
				},
				Entry("the current version's", refusedTag, "", 1),
				Entry("the null version's", "", refusedTag, 2),
				Entry("both", refusedTag, refusedTag, 1),
			)
			DescribeTable("hold the removal to a version that was not there",
				func(ctx SpecContext, flags uint32) {
					f.setBucketFlags(ctx, flags)
					Expect(del(ctx, f.alice, "")).To(Succeed(), "NoSuchKey from a read is a version that does not exist")
					Expect(judged).To(HaveLen(1), "a missing key has no null version")
					Expect(held(0).Expect).To(HaveField("Exists", false))
				},
				Entry("on a suspended bucket", uint32(meta.BucketVersioned|meta.BucketVersionsSuspended)),
				Entry("on a bucket never versioned", uint32(0)),
			)
			It("are the null version's under a current delete marker too", func(ctx SpecContext) {
				f.setBucketFlags(ctx, meta.BucketVersioned|meta.BucketVersionsSuspended)
				versions[""] = []*op.ObjectState{{Bucket: f.rec, Key: k("m1"), DeleteMarker: true}}
				versions[meta.NullInstance] = []*op.ObjectState{version(meta.NullInstance, refusedTag)}
				Expect(del(ctx, f.alice, "")).To(MatchError(op.ErrAccessDenied))
				Expect(stub.DeleteObjectCallCount()).To(BeZero(), "the check refuses it, not the removal")
			})
			It("are not judged again when the null version is gone by the removal, which leaves nothing to remove", func(ctx SpecContext) {
				f.setBucketFlags(ctx, meta.BucketVersioned|meta.BucketVersionsSuspended)
				gone := &op.ObjectState{Bucket: f.rec, Key: k(meta.NullInstance)}
				versions[""] = []*op.ObjectState{version("v1", "")}
				versions[meta.NullInstance] = []*op.ObjectState{version(meta.NullInstance, ""), gone}
				stub.DeleteObjectReturnsOnCall(0, nil, op.ErrConcurrentModification)
				Expect(del(ctx, f.alice, "")).To(Succeed())
				Expect(judged).To(HaveLen(2), "a policy that allows by a tag would refuse a version that is not there")
				Expect(held(1).Expect).To(BeIdenticalTo(gone))
			})
			It("are the current version's alone on an enabled bucket, where a delete naming none removes nothing and is not held", func(ctx SpecContext) {
				f.setBucketFlags(ctx, meta.BucketVersioned)
				versions[""], versions[meta.NullInstance] = []*op.ObjectState{version("v1", "")}, []*op.ObjectState{version(meta.NullInstance, refusedTag)}
				Expect(del(ctx, f.alice, "")).To(Succeed())
				Expect(judged).To(HaveLen(1))
				Expect(held(0).Expect).To(BeNil())
				Expect(stub.StatObjectCallCount() + stub.StatForRemovalCallCount()).To(Equal(1))
			})
			It("are, for a null delete marker over null data its removal clears, the data's too", func(ctx SpecContext) {
				f.setBucketFlags(ctx, meta.BucketVersioned)
				marker := &op.ObjectState{Bucket: f.rec, Key: k(meta.NullInstance), DeleteMarker: true, NullData: version(meta.NullInstance, refusedTag)}
				versions[meta.NullInstance] = []*op.ObjectState{version(meta.NullInstance, ""), marker}
				stub.DeleteObjectReturns(nil, op.ErrConcurrentModification)
				Expect(del(ctx, f.alice, meta.NullInstance)).To(MatchError(op.ErrAccessDenied))
				Expect(judged[len(judged)-1]).To(BeIdenticalTo(marker.NullData))
				Expect(stub.DeleteObjectCallCount()).To(Equal(1))
			})
			DescribeTable("refuse with 503 SlowDown, and remove nothing, once other writes have refused four removals",
				func(ctx SpecContext, flags uint32, checks int) {
					f.setBucketFlags(ctx, flags)
					versions["v1"] = []*op.ObjectState{version("v1", "")}
					stub.DeleteObjectReturns(nil, op.ErrConcurrentModification)
					err := del(ctx, f.alice, "v1")
					Expect(err).To(MatchError(op.ErrSlowDown))
					Expect(op.AsError(err).Status).To(Equal(http.StatusServiceUnavailable))
					Expect(err).NotTo(MatchError(op.ErrConcurrentModification), "which DeleteObject answers as a success")
					Expect(stub.DeleteObjectCallCount()).To(Equal(lockedDeleteAttempts))
					Expect(judged).To(HaveLen(checks), "each try is judged")
				},
				Entry("on a versioned bucket", uint32(meta.BucketVersioned), lockedDeleteAttempts),
				Entry("under object lock, whose own read is judged too", uint32(meta.BucketVersioned|meta.BucketObjLockEnabled), 1+lockedDeleteAttempts),
			)

			Describe("under object lock", func() {
				BeforeEach(func(ctx SpecContext) {
					f.setBucketFlags(ctx, meta.BucketVersioned|meta.BucketVersionsSuspended|meta.BucketObjLockEnabled)
					versions[""] = []*op.ObjectState{version("v1", "")}
				})
				It("answer before the lock does", func(ctx SpecContext) {
					versions[meta.NullInstance] = []*op.ObjectState{locked(version(meta.NullInstance, refusedTag))}
					err := del(ctx, f.alice, "")
					Expect(err).To(MatchError(op.ErrAccessDenied))
					Expect(op.AsError(err).Message).To(BeEmpty(), "not the lock's message")
					Expect(stub.DeleteObjectCallCount()).To(BeZero())
				})
				It("leave the lock's own answer to the lock", func(ctx SpecContext) {
					versions[meta.NullInstance] = []*op.ObjectState{locked(version(meta.NullInstance, ""))}
					err := del(ctx, f.alice, "")
					Expect(err).To(MatchError(op.ErrAccessDenied))
					Expect(op.AsError(err).Message).To(Equal(msgForbiddenByLock))
					Expect(stub.DeleteObjectCallCount()).To(BeZero())
				})
				It("are judged again, ahead of the lock, on the state read for the lock", func(ctx SpecContext) {
					versions[meta.NullInstance] = []*op.ObjectState{version(meta.NullInstance, ""), locked(version(meta.NullInstance, refusedTag))}
					err := del(ctx, f.alice, "")
					Expect(err).To(MatchError(op.ErrAccessDenied))
					Expect(op.AsError(err).Message).To(BeEmpty())
					Expect(stub.DeleteObjectCallCount()).To(BeZero())
				})
				It("hold the removal to the state the lock was checked on", func(ctx SpecContext) {
					again := version(meta.NullInstance, "")
					versions[meta.NullInstance] = []*op.ObjectState{version(meta.NullInstance, ""), again}
					Expect(del(ctx, f.alice, "")).To(Succeed())
					Expect(held(0).Expect).To(BeIdenticalTo(again))
				})
			})

			It("bind an admin's DeleteObjects, and not its DeleteObject, which op.Run lets through a policy's refusal", func(ctx SpecContext) {
				f.setBucketFlags(ctx, meta.BucketVersioned|meta.BucketVersionsSuspended)
				versions[""] = []*op.ObjectState{version("v1", "")}
				null := version(meta.NullInstance, refusedTag)
				versions[meta.NullInstance] = []*op.ObjectState{null}
				err := del(ctx, admin(), "")
				if multi {
					Expect(err).To(MatchError(op.ErrAccessDenied))
					Expect(stub.DeleteObjectCallCount()).To(BeZero())
					null.Attrs = nil
					Expect(del(ctx, admin(), "")).To(Succeed())
					Expect(held(0).Expect).To(BeIdenticalTo(null))
					return
				}
				Expect(err).NotTo(HaveOccurred())
				Expect(held(0).Expect).To(BeNil())
				null.Attrs = nil
				Expect(del(ctx, admin(), "")).To(Succeed())
				Expect(held(1).Expect).To(BeNil(), "a tag written since would not refuse it either")
			})

			Describe("of a delete the store answers ErrVersioningSet", func() {
				// race makes the store's first delete find flags set since the
				// request loaded the bucket.
				race := func(flags uint32) {
					stub.DeleteObjectReturns(&op.DeleteObjectResult{}, nil)
					stub.DeleteObjectCalls(func(ctx context.Context, rec *op.BucketRecord, _ meta.ObjKey, _ op.DeleteParams) (*op.DeleteObjectResult, error) {
						if rec.Info.Versioned() {
							return &op.DeleteObjectResult{}, nil
						}
						f.setBucketFlags(ctx, flags)
						return nil, op.ErrVersioningSet
					})
				}
				It("are read again under the bucket's stored record, and refuse it", func(ctx SpecContext) {
					race(meta.BucketVersioned | meta.BucketVersionsSuspended)
					versions[""] = []*op.ObjectState{version("v1", "")}
					versions[meta.NullInstance] = []*op.ObjectState{version(meta.NullInstance, ""), version(meta.NullInstance, refusedTag)}
					Expect(del(ctx, f.alice, "")).To(MatchError(op.ErrAccessDenied))
					Expect(stub.DeleteObjectCallCount()).To(Equal(1))
				})
				It("hold the second delete to the version read again", func(ctx SpecContext) {
					race(meta.BucketVersioned | meta.BucketVersionsSuspended)
					versions[""] = []*op.ObjectState{version("v1", "")}
					again := version(meta.NullInstance, "")
					versions[meta.NullInstance] = []*op.ObjectState{version(meta.NullInstance, ""), again}
					Expect(del(ctx, f.alice, "")).To(Succeed())
					Expect(held(1).Expect).To(BeIdenticalTo(again))
				})
				It("do not hold a delete that writes a marker on the bucket enabled since", func(ctx SpecContext) {
					race(meta.BucketVersioned)
					versions[""] = []*op.ObjectState{version("v1", "")}
					versions[meta.NullInstance] = []*op.ObjectState{version(meta.NullInstance, ""), version(meta.NullInstance, refusedTag)}
					Expect(del(ctx, f.alice, "")).To(Succeed())
					Expect(stub.DeleteObjectCallCount()).To(Equal(2))
					Expect(held(1).Expect).To(BeNil())
				})
			})
		})
	}
})
