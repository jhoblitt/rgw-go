//go:build integration

package driver_test

import (
	"context"
	"fmt"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jhoblitt/rgw-go/internal/denc"
	"github.com/jhoblitt/rgw-go/internal/meta"
	"github.com/jhoblitt/rgw-go/internal/op"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephtap"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephtest"
)

// asStored checks that each index of erin's key, Swift key and email says what
// her record in RADOS does.
func (f *removalSite) asStored(at string) {
	GinkgoHelper()
	u := f.userNow("erin")
	want, got := map[string]string{}, map[string]string{}
	expect := func(ns, oid string, held bool) {
		got[ns+"/"+oid] = f.indexed(ns, oid)
		want[ns+"/"+oid] = ""
		if held {
			want[ns+"/"+oid] = "erin"
		}
	}
	key, keyed := meta.AccessKey{}, false
	if u != nil {
		key, keyed = u.AccessKeys["AKSECOND"]
	}
	expect(keyIndex, "AKSECOND", keyed && key.Active)
	expect(holders, "AKSECOND", keyed)
	expect(swiftIndex, "erin:sw", u != nil && u.SwiftKeys["erin:sw"].Active)
	expect(emailIndex, "erin@example.com", u != nil && u.Email == "erin@example.com")
	Expect(got).To(Equal(want), at)
}

var erinID = meta.UserID{ID: "erin"}

func mailsErin(email string) op.Op {
	o := op.NewModifyUser()
	o.UID, o.Email = erinID, &email
	return o
}

func activatesSecond(on bool) op.Op {
	o := addsErinKey("AKSECOND")
	o.Key.Active = &on
	return o
}

func dropsSecond() op.Op {
	o := op.NewRemoveKey()
	o.UID, o.Key.AccessKey = erinID, "AKSECOND"
	return o
}

func dropsSwift() op.Op {
	o := op.NewRemoveSubuser()
	o.UID, o.Subuser = erinID, "sw"
	return o
}

// A taking is a write that gives something of erin up, and the one that takes it back.
type taking struct{ drop, take func() op.Op }

var takings = map[string]taking{
	"an email":                 {func() op.Op { return mailsErin("") }, func() op.Op { return mailsErin("erin@example.com") }},
	"a key":                    {dropsSecond, func() op.Op { return addsErinKey("AKSECOND") }},
	"a key it deactivates":     {func() op.Op { return activatesSecond(false) }, func() op.Op { return activatesSecond(true) }},
	"a Swift key":              {dropsSwift, func() op.Op { return addsErinSubuser() }},
	"a deactivation it undoes": {func() op.Op { return activatesSecond(true) }, func() op.Op { return activatesSecond(false) }},
}

var _ = Describe("what a write of a user gives up", cephtest.CheckCluster, func() {
	for _, rel := range []denc.Release{denc.Squid, denc.Tentacle} {
		Context(fmt.Sprintf("on %v", rel), cephtest.On(rel), func() {
			whole := func(ctx context.Context) *removalSite {
				GinkgoHelper()
				f := newRemovalSite(ctx)
				for _, o := range []op.Op{newErin("AKFIRST", "erin@example.com"), addsErinKey("AKSECOND"), addsErinSubuser()} {
					Expect(f.run(ctx, f.other.Env(), o)).To(Succeed())
				}
				return f
			}
			for what, th := range takings {
				It("ends as the stored user says when another write takes it back at any op, for "+what, func(ctx SpecContext) {
					both := 0
					for n, more := 1, true; more; n++ {
						f := whole(ctx)
						if what == "a deactivation it undoes" {
							Expect(f.run(ctx, f.other.Env(), activatesSecond(false))).To(Succeed())
						}
						var dropErr, takeErr error
						more = f.atOp(n, func() { dropErr = f.run(ctx, f.s.Env(), th.drop()) }, func() { takeErr = f.run(ctx, f.other.Env(), th.take()) })
						at := fmt.Sprintf("op %d: %v, %v", n, dropErr, takeErr)
						Expect(dropErr == nil || takeErr == nil).To(BeTrue(), at)
						if dropErr == nil && takeErr == nil && more {
							both++
						}
						f.asStored(at)
					}
					Expect(both).To(BeNumerically(">", 0), "the second write landed after the first's")
				})

				It("stays with the user when she is removed and made again with it at any op, for "+what, func(ctx SpecContext) {
					for n, more := 1, true; more; n++ {
						f := whole(ctx)
						var dropErr error
						more = f.atOp(n, func() { dropErr = f.run(ctx, f.s.Env(), th.drop()) }, func() {
							o := op.NewRemoveUser()
							o.UID = erinID
							Expect(f.run(ctx, f.other.Env(), o)).To(Succeed())
							Expect(f.run(ctx, f.other.Env(), newErin("AKFIRST", "erin@example.com"))).To(Succeed(), "op %d", n)
							// Refused while the index of the key she gave up is not yet gone.
							Expect(f.run(ctx, f.other.Env(), addsErinKey("AKSECOND"))).To(Or(Succeed(), MatchError(op.ErrKeyExists)), "op %d", n)
							Expect(f.run(ctx, f.other.Env(), addsErinSubuser())).To(Or(Succeed(), MatchError(op.ErrKeyExists)), "op %d", n)
						})
						f.asStored(fmt.Sprintf("op %d: %v", n, dropErr))
						Expect(f.indexed(keyIndex, "AKFIRST")).To(Equal("erin"), "op %d", n)
					}
				})
			}

			// Each index a removal of the user releases is hers again when she is made
			// between the release's read of the user and its read, or delete, of it.
			for what, ix := range map[string][2]string{
				"the key's index": {keyIndex, "AKFIRST"}, "the key's holder": {holders, "AKFIRST"}, "the email's": {emailIndex, "erin@example.com"},
			} {
				for _, at := range []struct {
					what string
					op   cephtap.Match
				}{{"reads", cephtap.Reads}, {"deletes", cephtap.Writes}} {
					It(fmt.Sprintf("is given back to a user made again just before a write that found her gone %s it, for %s", at.what, what), func(ctx SpecContext) {
						f := whole(ctx)
						f.c.On(cephtap.Writes, f.c.At(rookMetaPool, "users.uid", "erin")).After(func(context.Context, cephtap.Op) {
							o := op.NewRemoveUser()
							o.UID = erinID
							Expect(f.run(ctx, f.other.Env(), o)).To(Succeed())
							f.c.store(rookMetaPool, ix[0], ix[1], &stored{Data: encode(meta.UID("erin")), Xattrs: withVersion(nil, meta.ObjVersion{Ver: 1, Tag: "left"})})
							f.c.On(at.op, f.c.At(rookMetaPool, ix[0], ix[1])).Before(func(context.Context, cephtap.Op) {
								Expect(f.run(ctx, f.other.Env(), newErin("AKFIRST", "erin@example.com"))).To(Succeed())
							}).Send()
						}).Send()
						o := op.NewModifyUser()
						o.UID, o.DisplayName, o.Key.AccessKey, o.Key.SecretKey = erinID, "Erin", "AKTHIRD", "s"
						GinkgoWriter.Println(f.run(ctx, f.s.Env(), o))
						u := f.userNow("erin")
						Expect(u).NotTo(BeNil(), "the write came to the delete")
						Expect(f.indexed(ix[0], ix[1])).To(Equal("erin"))
					})
				}
			}

			It("keeps the index of an email with capitals", func(ctx SpecContext) {
				f := newRemovalSite(ctx)
				o := newErin("AKFIRST", "Erin@Example.com")
				Expect(f.run(ctx, f.s.Env(), o)).To(Succeed())
				Expect(f.indexed(emailIndex, "erin@example.com")).To(Equal("erin"))
				Expect(f.run(ctx, f.s.Env(), mailsErin("ERIN@example.com"))).To(Succeed())
				Expect(f.indexed(emailIndex, "erin@example.com")).To(Equal("erin"))
			})

			It("goes whole though the client leaves as the user's write is sent", func(ctx SpecContext) {
				f := whole(ctx)
				// Whatever bounds the wait of a client that left for its change
				// (sysobjs.run) bounds no write of a user.
				f.s.EndWaits()
				client, leave := context.WithCancel(ctx)
				DeferCleanup(leave)
				f.c.On(cephtap.Writes, f.c.At(rookMetaPool, "users.uid", "erin")).Before(func(context.Context, cephtap.Op) { leave() }).Send()
				Expect(f.run(client, f.s.Env(), dropsSecond())).To(Succeed())
				Expect(f.userNow("erin").AccessKeys).NotTo(HaveKey("AKSECOND"))
				f.asStored("after the client left")
			})

			It("costs one read of the user for each thing given up, and none when nothing is", func(ctx SpecContext) {
				f := whole(ctx)
				reads := func(o op.Op) int {
					GinkgoHelper()
					_, err := f.s.GetUser(ctx, erinID)
					Expect(err).NotTo(HaveOccurred())
					log := f.c.Record(cephtap.Reads, f.c.At(rookMetaPool, "users.uid", "erin"))
					Expect(f.run(ctx, f.s.Env(), o)).To(Succeed())
					return len(log.Ops())
				}
				name := op.NewModifyUser()
				name.UID, name.DisplayName = erinID, "Erin"
				plain := reads(name)
				Expect(reads(mailsErin(""))).To(Equal(plain + 1))
				Expect(reads(activatesSecond(false))).To(Equal(plain + 1))
				Expect(reads(dropsSecond())).To(Equal(plain+1), "the holder's entry")
			})
		})
	}
})
