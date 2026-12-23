package driver_test

import (
	"context"
	"fmt"
	"syscall"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jhoblitt/rgw-go/internal/denc"
	"github.com/jhoblitt/rgw-go/internal/driver"
	"github.com/jhoblitt/rgw-go/internal/meta"
	"github.com/jhoblitt/rgw-go/internal/op"
	"github.com/jhoblitt/rgw-go/internal/testutil/fakerados"
)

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
