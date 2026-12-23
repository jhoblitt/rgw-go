package driver_test

import (
	"context"
	"fmt"
	"strconv"
	"syscall"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jhoblitt/rgw-go/internal/authz"
	"github.com/jhoblitt/rgw-go/internal/denc"
	"github.com/jhoblitt/rgw-go/internal/driver"
	"github.com/jhoblitt/rgw-go/internal/meta"
	"github.com/jhoblitt/rgw-go/internal/op"
	"github.com/jhoblitt/rgw-go/internal/radosclient"
	"github.com/jhoblitt/rgw-go/internal/testutil/fakerados"
)

// requestBy is uid's S3 request for b through s, judged by the real
// authorizer.
func (f *removalFixture) requestBy(uid string) *op.Request {
	u := meta.NewUserInfo()
	u.UserID, u.DisplayName = meta.UserID{ID: uid}, uid
	env := *f.s.Env()
	env.Authz = authz.New(authz.DefaultConfig(env.Zone.Release()))
	return &op.Request{Env: &env, Bucket: "b", Identity: op.Identity{User: &u, Owner: meta.UserOwner(u.UserID), OpMask: op.OpTypeAll}}
}

func (f *removalFixture) deleteBy(ctx context.Context, uid string) error {
	return op.Run(ctx, &op.DeleteBucket{}, f.requestBy(uid))
}

// bobs checks that b is bob's, whole and claimed by no removal.
func (f *removalFixture) bobs(ctx context.Context) {
	GinkgoHelper()
	instance, ep, lists := f.owners(ctx)
	Expect([]string{instance, ep}).To(Equal([]string{"bob", "bob"}))
	Expect(lists).To(Equal([]string{"bob"}))
	rec, err := f.other.GetBucketUncached(ctx, "", "b")
	Expect(err).NotTo(HaveOccurred())
	Expect(f.indexObjects(rec)).NotTo(BeEmpty())
	Expect(rec.Attrs).NotTo(HaveKey(op.RemovingAttr))
}

// uploadBy starts an upload of each key in b through the other gateway.
func (f *removalFixture) uploadBy(ctx context.Context, owner meta.Owner, keys ...string) {
	GinkgoHelper()
	for _, key := range keys {
		_, err := f.other.CreateUpload(ctx, f.record(ctx, f.other), meta.ObjKey{Name: key}, op.UploadParams{
			Owner: owner, Placement: meta.PlacementRule{Name: "default-placement"}, Attrs: attrsWithACL(owner),
		})
		Expect(err).NotTo(HaveOccurred())
	}
	settle(f.other)
}

// uploadsLeft is how many upload meta objects the cluster holds.
func (f *removalFixture) uploadsLeft() int {
	GinkgoHelper()
	settle(f.s)
	return len(f.c.Objects(extraPoolName, ""))
}

// linkedAt runs change with b linked to bob, by the other gateway, at change's
// n-th read or write of b's entry point or instance, or first write of uid's
// bucket list, and reports whether there was an n-th and what the link answered.
func (f *removalFixture) linkedAt(ctx context.Context, rec *op.BucketRecord, uid string, n int, change func()) (reached bool, link error) {
	steps, linking := 0, false
	step := func() {
		if linking {
			return
		}
		if steps++; steps == n {
			linking = true
			link = f.link(ctx, "bob", "b", "")
			linking = false
		}
	}
	pool, list := driver.OwnerBucketsObj(f.s, meta.UserOwner(meta.UserID{ID: uid}))
	objects := [][3]string{{rookMetaPool, rookRoot, "b"}, {rookMetaPool, rookRoot, rec.Info.Bucket.InstanceOID()}, {pool.Name, pool.NS, list}}
	for i, o := range objects {
		if i < 2 {
			f.c.BeforeRead(o[0], o[1], o[2], step)
		}
		f.c.BeforeWrite(o[0], o[1], o[2], func(*fakerados.Object) { step() })
	}
	change()
	for _, o := range objects {
		f.c.BeforeRead(o[0], o[1], o[2], nil)
		f.c.BeforeWrite(o[0], o[1], o[2], nil)
	}
	return steps >= n, link
}

var _ = Describe("a DeleteBucket of a bucket that has changed hands", func() {
	for _, rel := range []denc.Release{denc.Squid, denc.Tentacle} {
		Context(fmt.Sprintf("on %v", rel), func() {
			var (
				f   *removalFixture
				rec *op.BucketRecord
			)
			toBob := func(ctx context.Context) {
				GinkgoHelper()
				Expect(f.link(ctx, "bob", "b", "")).To(Succeed())
			}
			BeforeEach(func(ctx SpecContext) {
				f = newRemovalFixture(ctx, rel)
				rec = f.create(ctx, 0)
			})

			It("is refused to the former owner when any one of the link's notifies is lost", func(ctx SpecContext) {
				stale := 0
				for i := range 8 {
					f = newRemovalFixture(ctx, rel)
					f.create(ctx, 0)
					f.c.FailNotify(removalControl, "", "notify."+strconv.Itoa(i), 100000, radosclient.ErrTimedOut)
					toBob(ctx)
					if f.record(ctx, f.s).Info.Owner.String() == "alice" {
						stale++
					}
					Expect(f.deleteBy(ctx, "alice")).To(MatchError(op.ErrAccessDenied), "notify.%d", i)
					f.bobs(ctx)
				}
				Expect(stale).To(BeNumerically(">", 0))
			})

			It("is refused to the former owner when the gateway missed the link and evicted the entry point", func(ctx SpecContext) {
				f.missed(ctx, func() { toBob(ctx) })
				driver.DropCachedEntryPoint(f.s, rec.Info.Bucket)
				Expect(f.deleteBy(ctx, "alice")).To(MatchError(op.ErrAccessDenied))
				f.bobs(ctx)
			})

			It("is refused to the former owner when the gateway missed the link", func(ctx SpecContext) {
				f.missed(ctx, func() { toBob(ctx) })
				Expect(f.deleteBy(ctx, "alice")).To(MatchError(op.ErrAccessDenied))
				f.bobs(ctx)
			})

			It("is refused to the former owner when the link lands after the permission check, no notify lost", func(ctx SpecContext) {
				o, r := &op.DeleteBucket{}, f.requestBy("alice")
				Expect(o.Init(ctx, r)).To(Succeed())
				Expect(o.VerifyPermission(ctx, r)).To(Succeed())
				toBob(ctx)
				Expect(o.Execute(ctx, r)).To(MatchError(op.ErrAccessDenied))
				f.bobs(ctx)
			})

			It("leaves the new owner's uploads when the former owner's gateway missed the link", func(ctx SpecContext) {
				f.missed(ctx, func() {
					toBob(ctx)
					f.uploadBy(ctx, bobOwner, "u1", "u2")
				})
				Expect(f.uploadsLeft()).To(Equal(2))
				Expect(f.deleteBy(ctx, "alice")).To(MatchError(op.ErrAccessDenied))
				Expect(f.uploadsLeft()).To(Equal(2))
				f.bobs(ctx)
			})

			It("aborts no more than the page of uploads in hand once a link has given the bucket away", func(ctx SpecContext) {
				left := f.uploads(ctx, 1100)
				for oid := range f.c.Objects(extraPoolName, "") {
					f.c.BeforeWrite(extraPoolName, "", oid, func(*fakerados.Object) {
						if f.record(ctx, f.other).Info.Owner.String() == "alice" {
							toBob(ctx)
						}
					})
				}
				Expect(f.deleteBy(ctx, "alice")).To(MatchError(op.ErrAccessDenied))
				Expect(left()).To(HaveLen(100))
				f.bobs(ctx)
			})

			It("aborts the owner's uploads, for one read of the instance more", func(ctx SpecContext) {
				f.uploadBy(ctx, aliceOwner, "u1", "u2")
				ep, instance := f.readsOf(rec, func() { Expect(f.deleteBy(ctx, "alice")).To(Succeed()) })
				Expect([]int{ep, instance}).To(Equal([]int{1, 2}))
				Expect(f.uploadsLeft()).To(BeZero())
				f.gone(ctx, rec)
			})

			It("fails, with the uploads kept, when the bucket cannot be read again before they are aborted", func(ctx SpecContext) {
				f.uploadBy(ctx, aliceOwner, "u1")
				f.record(ctx, f.s)
				f.c.FailNextRead(rookMetaPool, rookRoot, rec.Info.Bucket.InstanceOID(), syscall.EIO)
				Expect(f.deleteBy(ctx, "alice")).NotTo(Succeed())
				Expect(f.uploadsLeft()).To(Equal(1))
				Expect(f.lists()).To(Equal([]string{"alice"}))
			})

			It("never takes the bucket from an owner a link gave it to, wherever the link lands", func(ctx SpecContext) {
				kept := 0
				for n, more := 1, true; more; n++ {
					f = newRemovalFixture(ctx, rel)
					rec = f.create(ctx, 0)
					var link, err error
					more, link = f.linkedAt(ctx, rec, "alice", n, func() { err = f.deleteBy(ctx, "alice") })
					if more && link == nil {
						kept++
						Expect(err).To(HaveOccurred(), "the link landed at step %d", n)
						f.bobs(ctx)
					}
				}
				Expect(kept).To(BeNumerically(">", 0))
			})

			It("is refused to a user whose permission was taken away", func(ctx SpecContext) {
				f.via(ctx, "b", func(rec *op.BucketRecord) {
					rec.Attrs[op.AttrIAMPolicy] = []byte(`{"Version":"2012-10-17","Statement":[{"Effect":"Allow","Principal":{"AWS":"arn:aws:iam:::user/carol"},"Action":"s3:DeleteBucket","Resource":"arn:aws:s3:::b"}]}`)
				})
				Eventually(func() bool { return f.record(ctx, f.s).Attrs[op.AttrIAMPolicy] != nil }).Should(BeTrue())
				f.missed(ctx, func() { f.via(ctx, "b", func(rec *op.BucketRecord) { delete(rec.Attrs, op.AttrIAMPolicy) }) })
				Expect(f.deleteBy(ctx, "carol")).To(MatchError(op.ErrAccessDenied))
				Expect(f.lists()).To(Equal([]string{"alice"}))
			})

			It("goes through for the owner past a change that leaves the bucket the owner's", func(ctx SpecContext) {
				f.missed(ctx, func() { f.via(ctx, "b", versioned) })
				Expect(f.deleteBy(ctx, "alice")).To(Succeed())
				f.gone(ctx, rec)
			})

			It("goes through on the first try for the new owner and an admin, whose gateway holds the old entry point", func(ctx SpecContext) {
				for what, remove := range map[string]func() error{
					"bob": func() error { return f.deleteBy(ctx, "bob") },
					"an admin": func() error {
						o := op.NewRemoveBucketAdmin()
						o.Bucket = "b"
						return f.run(ctx, f.s.Env(), o)
					},
				} {
					f = newRemovalFixture(ctx, rel)
					rec = f.create(ctx, 0)
					f.missed(ctx, func() { toBob(ctx) })
					if what == "bob" {
						driver.DropCachedInstance(f.s, rec.Info.Bucket)
					}
					Expect(remove()).To(Succeed(), what)
					f.gone(ctx, rec)
					Expect(f.lists()).To(BeEmpty())
				}
			})

			It("reads the entry point and the instance once each when the cache is current", func(ctx SpecContext) {
				ep, instance := f.readsOf(rec, func() { Expect(f.deleteBy(ctx, "alice")).To(Succeed()) })
				Expect([]int{ep, instance}).To(Equal([]int{1, 1}))
			})
		})
	}
})

var _ = Describe("an unlink a link of the bucket races", func() {
	for _, rel := range []denc.Release{denc.Squid, denc.Tentacle} {
		Context(fmt.Sprintf("on %v", rel), func() {
			for what, stage := range map[string]func(ctx context.Context, f *removalFixture){
				"another user's": func(context.Context, *removalFixture) {},
				"unlinked":       func(ctx context.Context, f *removalFixture) { Expect(f.unlinkBy(ctx, f.other, "alice")).To(Succeed()) },
			} {
				It("never answers that it is done with a bucket linked to its user and off the list, the bucket "+what+" before", func(ctx SpecContext) {
					again := 0
					for n, more := 1, true; more; n++ {
						f := newRemovalFixture(ctx, rel)
						rec := f.create(ctx, 0)
						stage(ctx, f)
						var link, err error
						more, link = f.linkedAt(ctx, rec, "bob", n, func() { err = f.unlinkBy(ctx, f.s, "bob") })
						if !more || link != nil {
							continue
						}
						ep := f.entryPoint(ctx)
						if ep.Linked && ep.Owner.String() == "bob" && len(f.lists()) == 0 {
							Expect(err).To(MatchError(op.ErrConcurrentModification), "the link landed at step %d", n)
							again++
							Expect(f.unlinkBy(ctx, f.s, "bob")).To(Succeed())
							Expect(f.entryPoint(ctx).Linked).To(BeFalse())
						}
					}
					Expect(again).To(BeNumerically(">", 0))
				})
			}

			It("takes the entry of a link that stopped before the entry point, and says whose bucket it is", func(ctx SpecContext) {
				f := newRemovalFixture(ctx, rel)
				f.create(ctx, 0)
				f.via(ctx, "b", func(rec *op.BucketRecord) { rec.Info.Owner = bobOwner })
				Expect(f.other.LinkBucketForTest(ctx, bobOwner, f.record(ctx, f.other).Info.Bucket)).To(Succeed())
				Expect(f.unlinkBy(ctx, f.s, "bob")).To(MatchError(op.ErrInvalidArgument))
				Expect(f.lists()).To(Equal([]string{"alice"}))
			})

			It("is refused while a link that has written the list has yet to write the entry point", func(ctx SpecContext) {
				f := newRemovalFixture(ctx, rel)
				f.create(ctx, 0)
				pool, oid := driver.OwnerBucketsObj(f.s, bobOwner)
				f.c.BeforeWrite(pool.Name, pool.NS, oid, func(*fakerados.Object) {
					f.c.BeforeWrite(pool.Name, pool.NS, oid, nil)
					f.via(ctx, "b", func(rec *op.BucketRecord) { rec.Info.Owner = bobOwner })
					Expect(f.other.LinkBucketForTest(ctx, bobOwner, f.record(ctx, f.other).Info.Bucket)).To(Succeed())
				})
				Expect(f.unlinkBy(ctx, f.s, "bob")).To(MatchError(op.ErrConcurrentModification))
				Expect(f.lists()).To(Equal([]string{"alice"}))
			})

			It("fails, with nothing written, when the instance cannot be read and there is no entry point", func(ctx SpecContext) {
				f := newRemovalFixture(ctx, rel)
				rec := f.create(ctx, 0)
				f.missed(ctx, func() { Expect(driver.RemoveEntryPoint(f.other, ctx, "", "b", meta.ObjVersion{})).To(Succeed()) })
				f.c.FailNextRead(rookMetaPool, rookRoot, rec.Info.Bucket.InstanceOID(), syscall.EIO)
				Expect(f.writesNothing(func() error { return f.unlinkBy(ctx, f.s, "alice") })).NotTo(MatchError(op.ErrNoSuchKey))
				Expect(f.lists()).To(Equal([]string{"alice"}))
			})

			It("loses to a link that writes the entry point just before it does", func(ctx SpecContext) {
				f := newRemovalFixture(ctx, rel)
				f.create(ctx, 0)
				f.before("b", func() { Expect(f.link(ctx, "bob", "b", "")).To(Succeed()) })
				Expect(f.unlinkBy(ctx, f.s, "alice")).To(MatchError(op.ErrConcurrentModification))
				f.bobs(ctx)
			})
		})
	}
})

var _ = Describe("a link through a gateway whose cache is stale", func() {
	for _, rel := range []denc.Release{denc.Squid, denc.Tentacle} {
		for what, stage := range map[string]func(ctx context.Context, f *removalFixture){
			"holds no such bucket":                func(ctx context.Context, f *removalFixture) { f.missedCreate(ctx, aliceOwner) },
			"holds an earlier bucket of the name": func(ctx context.Context, f *removalFixture) { f.missedReplace(ctx, aliceOwner) },
			"names another user": func(ctx context.Context, f *removalFixture) {
				f.create(ctx, 0)
				f.missed(ctx, func() { Expect(f.link(ctx, "carol", "b", "")).To(Succeed()) })
			},
		} {
			It(fmt.Sprintf("goes through on the first try when the cache %s, on %v", what, rel), func(ctx SpecContext) {
				f := newRemovalFixture(ctx, rel)
				stage(ctx, f)
				l := op.NewLinkBucket()
				l.UID, l.Bucket = meta.UserID{ID: "bob"}, "b"
				Expect(f.run(ctx, f.s.Env(), l)).To(Succeed())
				f.bobs(ctx)
			})
		}
	}
})
