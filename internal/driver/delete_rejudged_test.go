//go:build integration

package driver_test

import (
	"context"
	"fmt"
	"maps"
	"net/http"
	"net/url"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jhoblitt/rgw-go/internal/acl"
	rgwcls "github.com/jhoblitt/rgw-go/internal/cls/rgw"
	"github.com/jhoblitt/rgw-go/internal/meta"
	"github.com/jhoblitt/rgw-go/internal/objectlock"
	"github.com/jhoblitt/rgw-go/internal/op"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephlink"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephstate"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephtap"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephtest"
)

// permitted is op.DeleteParams.Again for a delete whose every round is allowed.
func permitted(context.Context, *op.BucketRecord, *op.ObjectState) error { return nil }

// A delete whose removal another request's write of attributes refused begins
// again, and what permitted its first round permits no later one: each input of
// the permission may have changed in between, acknowledged before the write that
// the later round finds.
var _ = Describe("a later round of a delete", cephtest.CheckCluster, func() {
	// recordReads is more than one round makes of the bucket's record.
	const recordReads = 3
	const allowBob = `{"Version":"2012-10-17","Statement":[{"Effect":"Allow","Principal":%s,"Action":"s3:DeleteObject*","Resource":"arn:aws:s3:::b/*"}]}`
	const denyBypass = `{"Version":"2012-10-17","Statement":[{"Effect":"Deny","Principal":"*","Action":"s3:BypassGovernanceRetention","Resource":"arn:aws:s3:::b/*"}]}`
	var d *taggedDeletes
	var bypass bool // the deletes ask for the governance bypass
	BeforeEach(func(ctx SpecContext) { d, bypass = newTaggedDeletes(ctx, cephlink.Release()), false })

	// A shape is a delete of k: seed writes k, named is the version the delete
	// names and removed the one it removes.
	type shape struct {
		name           string
		seed           func(ctx context.Context)
		named, removed string
		cond           bool // it names the version's ETag
	}
	lockable := func(ctx context.Context, instance string) {
		GinkgoHelper()
		d.store(ctx, func(rec *op.BucketRecord) { rec.Info.Flags |= meta.BucketVersioned | meta.BucketObjLockEnabled })
		d.put(ctx, instance, "")
	}
	plain := shape{"a plain object", func(ctx context.Context) { d.put(ctx, "", "") }, "", "", false} //nolint:ginkgolinter // the specs are generated from it
	null := shape{"a null version by its id and ETag", func(ctx context.Context) {                    //nolint:ginkgolinter // the specs are generated from it
		d.put(ctx, "", "")
		d.enable(ctx)
	}, meta.NullInstance, "", true}
	shapes := []shape{ //nolint:ginkgolinter // the specs are generated from it
		plain,
		{"a null version under an OLH head on a bucket never versioned", func(ctx context.Context) {
			d.put(ctx, "v1", "")
			d.put(ctx, "", "")
		}, "", "", false},
		{"a null version that a delete marker replaces on a suspended bucket", func(ctx context.Context) {
			d.suspend(ctx)
			d.put(ctx, "", "")
		}, "", "", true},
		null,
		{"a named version", func(ctx context.Context) {
			d.enable(ctx)
			d.put(ctx, "v1", "")
		}, "v1", "v1", false},
		{"a null version by its id", null.seed, meta.NullInstance, "", false},
		{"a null version that a delete marker with no condition replaces on a suspended bucket", func(ctx context.Context) {
			d.suspend(ctx)
			d.put(ctx, "", "")
		}, "", "", false},
		{"a null version on a bucket with object lock", func(ctx context.Context) { lockable(ctx, "") }, meta.NullInstance, "", false},
		{"a named version on a bucket with object lock", func(ctx context.Context) { lockable(ctx, "v1") }, "v1", "v1", false},
	}

	run := func(ctx context.Context, sh shape, id op.Identity, multi bool) error {
		GinkgoHelper()
		defer settle(d.s)
		var etag *string
		if sh.cond {
			etag = new(d.stat(ctx, orNull(sh.removed)).ETag)
		}
		r := &op.Request{Method: http.MethodDelete, Bucket: "b", Object: versionOfK(sh.named), Identity: id, Env: d.env, Header: http.Header{}, Query: url.Values{}}
		if !multi {
			return op.Run(ctx, &op.DeleteObject{IfMatch: etag, BypassHeader: bypass}, r)
		}
		r.Method, r.Object, r.Body, r.ContentLength = http.MethodPost, meta.ObjKey{}, strings.NewReader("x"), 1
		r.Header.Set("Content-Length", "1")
		var results []op.DeleteResult
		Expect(op.Run(ctx, &op.DeleteObjects{
			Parse: func([]byte) ([]op.DeleteObjectsEntry, error) {
				return []op.DeleteObjectsEntry{{Key: versionOfK(sh.named), IfMatch: etag}}, nil
			},
			Status: func(err error) { Expect(err).NotTo(HaveOccurred()) },
			Begin:  func() error { return nil },
			Result: func(res op.DeleteResult) { results = append(results, res) },

			BypassHeader: bypass,
		}, r)).To(Succeed())
		Expect(results).To(HaveLen(1))
		return results[0].Err
	}
	oid := func(sh shape) string {
		if sh.removed == "" {
			return d.rec.Info.Bucket.Marker + "_k"
		}
		return d.rec.Info.Bucket.Marker + "__:" + sh.removed + "_k"
	}
	// before runs each of fns before one of the next removals of sh's data.
	before := func(sh shape, fns ...func()) {
		GinkgoHelper()
		head, n := oid(sh), 0
		c := d.c.On(func(o cephtap.Op) bool {
			return o.Kind == cephtap.KindWrite && o.OID == head && cephtap.Calls("obj_remove")(o) && !storesHead(o.Write)
		})
		c.Times(len(fns)).Before(func(context.Context, cephtap.Op) {
			defer GinkgoRecover()
			n++
			fns[n-1]()
		}).Send()
	}
	touch := func(ctx context.Context, sh shape, tag string) {
		GinkgoHelper()
		d.tag(ctx, orNull(sh.removed), tag)
	}
	protect := func(ctx context.Context, sh shape) {
		GinkgoHelper()
		d.policy(ctx, denyProtected)
		touch(ctx, sh, tagProtected)
	}
	expectKept := func(ctx context.Context, sh shape) {
		GinkgoHelper()
		Expect(d.exists(ctx, orNull(sh.removed))).To(BeTrue(), "it is still stored")
		Expect(allGCEntries(d.c)).To(BeEmpty())
	}

	for _, sh := range shapes {
		for _, multi := range []bool{false, true} {
			name := sh.name + ", through DeleteObject"
			if multi {
				name = sh.name + ", through DeleteObjects"
			}
			It("keeps what a policy written before the version's tag protects: "+name, func(ctx SpecContext) {
				sh.seed(ctx)
				before(sh, func() { protect(ctx, sh) })
				Expect(run(ctx, sh, d.alice, multi)).To(MatchError(op.ErrAccessDenied))
				expectKept(ctx, sh)
			})
			It("removes the version once the write beside it forbids nothing: "+name, func(ctx SpecContext) {
				sh.seed(ctx)
				before(sh, func() {
					d.policy(ctx, denyProtected)
					touch(ctx, sh, tagOpen)
				})
				Expect(run(ctx, sh, d.alice, multi)).To(Succeed())
				Expect(d.exists(ctx, orNull(sh.removed))).To(BeFalse())
			})
		}
		// What lands once the round has read the bucket's record is not in what it
		// judges, so the version it is held to must be read by then. A refused
		// removal's own reads of the record may come first.
		for nth := 1; nth <= recordReads; nth++ {
			It(fmt.Sprintf("is held to a version read before the policy it is judged on, at read %d of the bucket's record: %s", nth, sh.name), func(ctx SpecContext) {
				sh.seed(ctx)
				n, own := 0, false
				before(sh, func() {
					touch(ctx, sh, tagOpen)
					d.c.On(cephtap.Reads, cephtap.Object(d.rec.Info.Bucket.InstanceOID())).Every().After(func(context.Context, cephtap.Op) {
						defer GinkgoRecover()
						if own {
							return
						}
						if n++; n == nth {
							own = true
							protect(ctx, sh)
							own = false
						}
					}).Send()
				})
				err := run(ctx, sh, d.alice, false)
				if n < nth {
					Expect(nth).To(BeNumerically(">", 1), "each later round reads the record")
					Expect(err).NotTo(HaveOccurred())
					return
				}
				Expect(err).To(MatchError(op.ErrAccessDenied))
				expectKept(ctx, sh)
			})
		}
		It("is held to the version it judged: "+sh.name, func(ctx SpecContext) {
			sh.seed(ctx)
			before(sh, func() { touch(ctx, sh, tagOpen) }, func() { protect(ctx, sh) })
			Expect(run(ctx, sh, d.alice, false)).To(MatchError(op.ErrAccessDenied))
			expectKept(ctx, sh)
		})
	}

	// All but the first two rows end what let bob, who does not own the bucket,
	// delete.
	world, bobOnly := fmt.Sprintf(allowBob, `"*"`), fmt.Sprintf(allowBob, `{"AWS":"arn:aws:iam:::user/bob"}`) //nolint:ginkgolinter // the specs are generated from it
	writable := func(g acl.Grant) func(*op.BucketRecord) {
		return func(rec *op.BucketRecord) {
			p := acl.DefaultPolicy(initiator, "Alice")
			p.ACL.AddGrant(g)
			rec.Attrs[meta.AttrACL] = encode(p)
		}
	}
	policyIs := func(doc string) func(*op.BucketRecord) {
		return func(rec *op.BucketRecord) { rec.Attrs[op.AttrIAMPolicy] = []byte(doc) }
	}
	bob := func() op.Identity { return d.bob }
	alice := func() op.Identity { return d.alice }
	toBob := acl.Grant{Type: acl.GranteeCanonUser, ID: meta.ParseOwner("bob"), Name: "bob", Permission: acl.PermWrite} //nolint:ginkgolinter // the specs are generated from it
	for _, in := range []struct {
		name          string
		as            func() op.Identity
		start, change func(*op.BucketRecord)
		want          error
	}{
		{"the policy's Deny of every delete", alice, nil, policyIs(strings.ReplaceAll(fmt.Sprintf(allowBob, `"*"`), "Allow", "Deny")), op.ErrAccessDenied},
		{"the bucket's suspension", alice, nil, func(rec *op.BucketRecord) { rec.Info.Flags |= meta.BucketSuspended }, op.ErrUserSuspended},
		{"the policy's Allow", bob, policyIs(bobOnly), func(rec *op.BucketRecord) { delete(rec.Attrs, op.AttrIAMPolicy) }, op.ErrAccessDenied},
		{"the public-access block, over a public policy", bob, policyIs(world), func(rec *op.BucketRecord) {
			rec.Attrs[op.AttrPublicAccess] = encode(acl.PublicAccessBlock{RestrictPublicBuckets: true})
		}, op.ErrAccessDenied},
		{"the public-access block, over a public ACL", bob, writable(acl.Grant{Type: acl.GranteeGroup, Group: acl.GroupAllUsers, Permission: acl.PermWrite}), func(rec *op.BucketRecord) {
			rec.Attrs[op.AttrPublicAccess] = encode(acl.PublicAccessBlock{IgnorePublicACLs: true})
		}, op.ErrAccessDenied},
		{"the bucket's ACL", bob, writable(toBob), func(rec *op.BucketRecord) { rec.Attrs[meta.AttrACL] = encode(acl.DefaultPolicy(initiator, "Alice")) }, op.ErrAccessDenied},
		{"the bucket's object ownership", bob, writable(toBob), func(rec *op.BucketRecord) {
			rec.Attrs[acl.AttrOwnershipControls] = encode(acl.BucketOwnerEnforced)
		}, op.ErrAccessDenied},
		{"who pays", bob, policyIs(bobOnly), func(rec *op.BucketRecord) { rec.Info.RequesterPays = true }, op.ErrAccessDenied},
	} {
		for _, sh := range shapes {
			It("is judged on "+in.name+" as it is then: "+sh.name, func(ctx SpecContext) {
				sh.seed(ctx)
				if in.start != nil {
					d.store(ctx, in.start)
				}
				before(sh, func() {
					d.store(ctx, in.change)
					touch(ctx, sh, tagOpen)
				})
				Expect(run(ctx, sh, in.as(), false)).To(MatchError(in.want))
				expectKept(ctx, sh)
			})
		}
	}

	for _, sh := range shapes {
		It("is refused once the requester's own record changed: "+sh.name, func(ctx SpecContext) {
			sh.seed(ctx)
			before(sh, func() {
				Expect(d.s.PutUser(ctx, &op.UserRecord{Info: *d.alice.User, Attrs: map[string][]byte{meta.AttrPrefix + "user-policy": []byte("a Deny")}}, op.PutUserOptions{})).To(Succeed())
				touch(ctx, sh, tagOpen)
			})
			Expect(run(ctx, sh, d.alice, false)).To(MatchError(op.ErrSlowDown))
			expectKept(ctx, sh)
		})
	}

	for _, sh := range []shape{null, shapes[4], shapes[5], shapes[7], shapes[8]} {
		It("asks for the MFA code that the bucket has asked for since: "+sh.name, func(ctx SpecContext) {
			sh.seed(ctx)
			before(sh, func() {
				d.store(ctx, func(rec *op.BucketRecord) { rec.Info.Flags |= meta.BucketMFAEnabled })
				touch(ctx, sh, tagOpen)
			})
			Expect(run(ctx, sh, d.alice, false)).To(MatchError(op.ErrMFARequired))
			expectKept(ctx, sh)
		})
	}
	for _, sh := range shapes[3:] {
		It("meets the legal hold set since: "+sh.name, func(ctx SpecContext) {
			sh.seed(ctx)
			before(sh, func() {
				d.store(ctx, func(rec *op.BucketRecord) { rec.Info.Flags |= meta.BucketObjLockEnabled })
				hold := map[string][]byte{meta.AttrObjectLegalHold: objectlock.EncodeLegalHold(meta.ObjectLegalHold{Status: "ON"})}
				Expect(d.s.SetObjectAttrs(ctx, d.stat(ctx, orNull(sh.removed)), hold, nil)).To(Succeed())
			})
			Expect(run(ctx, sh, d.alice, false)).To(MatchError(op.ErrAccessDenied))
			expectKept(ctx, sh)
		})
	}

	for _, sh := range shapes[7:] {
		for _, multi := range []bool{false, true} {
			name := sh.name + ", through DeleteObject"
			if multi {
				name = sh.name + ", through DeleteObjects"
			}
			retain := func(ctx context.Context) {
				GinkgoHelper()
				sh.seed(ctx)
				governance := encode(meta.ObjectRetention{Mode: "GOVERNANCE", RetainUntil: time.Now().Add(24 * time.Hour)})
				Expect(d.s.SetObjectAttrs(ctx, d.stat(ctx, orNull(sh.removed)), map[string][]byte{meta.AttrObjectRetention: governance}, nil)).To(Succeed())
				bypass = true
			}
			It("judges the governance bypass on the policy written since: "+name, func(ctx SpecContext) {
				retain(ctx)
				before(sh, func() {
					d.policy(ctx, denyBypass)
					touch(ctx, sh, tagOpen)
				})
				Expect(run(ctx, sh, d.alice, multi)).To(And(MatchError(op.ErrAccessDenied), MatchError(objectlock.ErrLocked)))
				expectKept(ctx, sh)
			})
			It("removes what a governance bypass still allowed lets it remove: "+name, func(ctx SpecContext) {
				retain(ctx)
				before(sh, func() { touch(ctx, sh, tagOpen) })
				Expect(run(ctx, sh, d.alice, multi)).To(Succeed())
				Expect(d.exists(ctx, orNull(sh.removed))).To(BeFalse())
			})
		}
	}

	It("judges the null version that replaced a delete marker the delete had read", func(ctx SpecContext) {
		d.suspend(ctx)
		Expect(d.s.DeleteObject(ctx, d.rec, versionOfK(""), op.DeleteParams{})).Error().NotTo(HaveOccurred())
		settle(d.s)
		sh := shape{named: meta.NullInstance}
		d.c.On(cephtap.Writes, cephtap.Object(indexShardOID(d.rec, "k")), cephtap.Calls("bucket_unlink_instance")).Before(func(context.Context, cephtap.Op) {
			defer GinkgoRecover()
			d.policy(ctx, denyProtected)
			d.put(ctx, "", tagProtected)
		}).Send()
		Expect(run(ctx, sh, d.alice, false)).To(MatchError(op.ErrAccessDenied))
		expectKept(ctx, sh)
	})
	It("is held to the null version it judged in a delete marker's place", func(ctx SpecContext) {
		d.suspend(ctx)
		Expect(d.s.DeleteObject(ctx, d.rec, versionOfK(""), op.DeleteParams{})).Error().NotTo(HaveOccurred())
		settle(d.s)
		sh := shape{named: meta.NullInstance}
		n := 0
		d.c.On(cephtap.Writes, cephtap.Object(indexShardOID(d.rec, "k")), cephtap.Calls("bucket_unlink_instance")).Times(2).Before(func(context.Context, cephtap.Op) {
			defer GinkgoRecover()
			if n++; n == 1 {
				d.put(ctx, "", tagOpen)
				return
			}
			protect(ctx, sh)
		}).Send()
		Expect(run(ctx, sh, d.alice, false)).To(MatchError(op.ErrAccessDenied))
		expectKept(ctx, sh)
	})

	It("takes the delete marker that replaced the null version it had read, and not the data of a failed write below it", func(ctx SpecContext) {
		d.suspend(ctx)
		d.put(ctx, "", "")
		d.c.On(cephtap.Writes, cephtap.Object(indexShardOID(d.rec, "k")), cephtap.Calls("bucket_unlink_instance")).Before(func(context.Context, cephtap.Op) {
			defer GinkgoRecover()
			Expect(d.s.DeleteObject(ctx, d.rec, versionOfK(""), op.DeleteParams{})).Error().NotTo(HaveOccurred())
			settle(d.s)
			d.c.On(cephtap.Writes, cephtap.Calls("bucket_complete_op")).Refuse(cephtap.EIO)
			Expect(d.s.PutObject(ctx, d.rec, versionOfK(""), strings.NewReader("again"), op.PutParams{Size: 5, Attrs: attrsWithACL(initiator)})).Error().To(HaveOccurred())
			settle(d.s)
			st, err := d.s.StatForRemoval(ctx, d.rec, versionOfK(meta.NullInstance))
			Expect(err).NotTo(HaveOccurred())
			Expect(st.DeleteMarker).To(BeTrue())
			Expect(st.NullData).NotTo(BeNil())
		}).Send()
		Expect(run(ctx, shape{named: meta.NullInstance}, d.alice, false)).To(Succeed())
		Expect(d.listed()).To(BeEmpty())
	})

	// An attribute write that a delete of the null version overtook leaves the
	// key's head a write tag and no data.
	Describe("of a null version listed without data", func() {
		var sh shape
		BeforeEach(func(ctx SpecContext) {
			sh = shape{named: meta.NullInstance}
			d.put(ctx, "", "")
			lockable(ctx, "v1")
			d.c.Edit(testDataPool, "", oid(sh), func(o *cephstate.Object) {
				o.Data = nil
				maps.DeleteFunc(o.Xattrs, func(name string, _ []byte) bool {
					return name != meta.AttrIDTag && !strings.HasPrefix(name, meta.AttrOLHPrefix)
				})
			})
			Expect(d.listed()).To(HaveLen(2))
		})
		It("takes its entry", func(ctx SpecContext) {
			Expect(run(ctx, sh, d.alice, false)).To(Succeed())
			Expect(d.listed()).To(Equal([]string{"v1, current"}))
			_, ok := d.c.Entry(rookIndexPool, "", indexShardOID(d.rec, "k"), rgwcls.InstanceIndexKey(rgwcls.ObjKey{Name: "k"}, false))
			Expect(ok).To(BeFalse())
		})
		It("is held to finding none", func(ctx SpecContext) {
			d.c.On(cephtap.Writes, cephtap.Object(indexShardOID(d.rec, "k")), cephtap.Calls("bucket_unlink_instance")).Before(func(context.Context, cephtap.Op) {
				defer GinkgoRecover()
				d.policy(ctx, denyProtected)
				d.store(ctx, func(rec *op.BucketRecord) { rec.Info.Flags |= meta.BucketVersionsSuspended })
				d.put(ctx, "", tagProtected)
				d.store(ctx, func(rec *op.BucketRecord) { rec.Info.Flags &^= meta.BucketVersionsSuspended })
			}).Send()
			Expect(run(ctx, sh, d.alice, false)).To(MatchError(op.ErrAccessDenied))
			expectKept(ctx, sh)
		})
	})

	It("has no policy to stop an admin", func(ctx SpecContext) {
		plain.seed(ctx)
		before(plain, func() { protect(ctx, plain) })
		admin := d.alice
		admin.Admin = true
		Expect(run(ctx, plain, admin, false)).To(Succeed())
		Expect(d.exists(ctx, "")).To(BeFalse())
	})
	It("is refused where nothing judges it", func(ctx SpecContext) {
		plain.seed(ctx)
		before(plain, func() { touch(ctx, plain, tagOpen) })
		Expect(d.s.DeleteObject(ctx, d.rec, versionOfK(""), op.DeleteParams{})).Error().To(MatchError(op.ErrSlowDown))
		expectKept(ctx, plain)
		settle(d.s)
		d.enable(ctx)
		before(null, func() { touch(ctx, null, "b=c") })
		Expect(d.s.DeleteObject(ctx, d.rec, versionOfK(meta.NullInstance), op.DeleteParams{IfMatch: d.stat(ctx, "").ETag})).Error().To(MatchError(op.ErrSlowDown))
		expectKept(ctx, null)
	})
	It("is refused on a head without a write tag, which nothing could hold it to", func(ctx SpecContext) {
		plain.seed(ctx)
		before(plain, func() {
			d.c.Edit(testDataPool, "", oid(plain), func(o *cephstate.Object) { delete(o.Xattrs, meta.AttrIDTag) })
		})
		Expect(run(ctx, plain, d.alice, false)).To(MatchError(op.ErrSlowDown))
		expectKept(ctx, plain)
	})
})
