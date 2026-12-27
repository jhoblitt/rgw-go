//go:build integration

package driver_test

import (
	"context"
	"fmt"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jhoblitt/rgw-go/internal/denc"
	"github.com/jhoblitt/rgw-go/internal/driver"
	"github.com/jhoblitt/rgw-go/internal/meta"
	"github.com/jhoblitt/rgw-go/internal/op"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephtap"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephtest"
)

const accountEmail = "acme@example.com"

// An account's and a user's place in it, decided on through a gateway whose
// cache misses what another did.
var _ = Describe("an account decided on through a cache that misses a change", cephtest.CheckCluster, func() {
	joins := func() *op.CreateUser {
		o := newErin("AKERIN", "")
		o.AccountID = movedTo
		return o
	}
	removeAccount := func() *op.RemoveAccount { return &op.RemoveAccount{Params: op.AccountParams{ID: movedTo}} }
	modify := func(p op.AccountParams) *op.ModifyAccount {
		p.ID = movedTo
		return &op.ModifyAccount{Params: p}
	}
	missing := func(ctx context.Context, f *removalSite, uid string) {
		GinkgoHelper()
		_, err := f.s.GetUser(ctx, meta.UserID{ID: uid})
		Expect(err).To(MatchError(op.ErrNoSuchUser))
	}
	for _, rel := range []denc.Release{denc.Squid, denc.Tentacle} {
		Context(fmt.Sprintf("on %v", rel), cephtest.On(rel), func() {
			var f *removalSite
			BeforeEach(func(ctx SpecContext) {
				f = newRemovalSite(ctx)
				f.createAccount(ctx)
			})

			It("is not removed while a user made since is in it", func(ctx SpecContext) {
				missing(ctx, f, "erin")
				f.loseNotifies()
				Expect(f.run(ctx, f.other.Env(), joins())).To(Succeed())
				Expect(f.run(ctx, f.s.Env(), removeAccount())).To(MatchError(op.ErrBucketNotEmpty))
				_, err := f.other.GetAccountUncached(ctx, movedTo)
				Expect(err).NotTo(HaveOccurred())
			})

			It("is not removed when a listed user cannot be read", func(ctx SpecContext) {
				Expect(f.run(ctx, f.other.Env(), joins())).To(Succeed())
				f.c.On(cephtap.Reads, f.c.At(rookMetaPool, "users.uid", "erin")).Refuse(cephtap.EIO)
				Expect(f.run(ctx, f.s.Env(), removeAccount())).NotTo(Succeed())
				_, err := f.other.GetAccountUncached(ctx, movedTo)
				Expect(err).NotTo(HaveOccurred())
			})

			It("takes no user once another gateway has removed it", func(ctx SpecContext) {
				_, err := f.s.GetAccount(ctx, movedTo)
				Expect(err).NotTo(HaveOccurred())
				f.loseNotifies()
				Expect(f.run(ctx, f.other.Env(), removeAccount())).To(Succeed())
				Expect(f.run(ctx, f.s.Env(), joins())).NotTo(Succeed())
				Expect(f.userNow("erin")).To(BeNil())
				Expect(f.moveBob(ctx)).NotTo(Succeed())
				Expect(f.userNow("bob").AccountID).To(BeEmpty())
			})

			It("gives no two users one name", func(ctx SpecContext) {
				missing(ctx, f, "erin")
				f.loseNotifies()
				Expect(f.run(ctx, f.other.Env(), joins())).To(Succeed())
				second := asUser("dan", joins())
				second.DisplayName, second.Key.AccessKey = "ERIN", "AKDAN"
				Expect(f.run(ctx, f.s.Env(), second)).NotTo(Succeed())
				Expect(f.userNow("dan")).To(BeNil())

				f.c.On(cephtap.Reads, f.c.At(rookMetaPool, "users.uid", "erin")).Refuse(cephtap.EIO)
				second.DisplayName = "Dan"
				Expect(f.run(ctx, f.s.Env(), second)).NotTo(Succeed(), "a user it cannot read may have the name")
			})

			It("takes no bucket for a user, or for itself, that another gateway has removed", func(ctx SpecContext) {
				f.create(ctx, 0)
				_, err := f.s.GetUser(ctx, meta.UserID{ID: "carol"})
				Expect(err).NotTo(HaveOccurred())
				_, err = f.s.GetAccount(ctx, movedTo)
				Expect(err).NotTo(HaveOccurred())
				f.loseNotifies()
				gone := op.NewRemoveUser()
				gone.UID = meta.UserID{ID: "carol"}
				Expect(f.run(ctx, f.other.Env(), gone)).To(Succeed())
				Expect(f.run(ctx, f.other.Env(), removeAccount())).To(Succeed())
				writes := f.c.Record(cephtap.Writes)
				l := op.NewLinkBucket()
				l.UID, l.Bucket = *carolOwner.User, "b"
				Expect(f.run(ctx, f.s.Env(), l)).To(MatchError(op.ErrNoSuchKey))
				l = op.NewLinkBucket()
				l.AccountID, l.Bucket = movedTo, "b"
				Expect(f.run(ctx, f.s.Env(), l)).To(MatchError(op.ErrNoSuchKey))
				Expect(writes.Ops()).To(BeEmpty())
			})

			It("links no bucket when the new owner cannot be read past the cache", func(ctx SpecContext) {
				f.create(ctx, 0)
				_, err := f.s.GetUser(ctx, meta.UserID{ID: "carol"})
				Expect(err).NotTo(HaveOccurred())
				f.c.On(cephtap.Reads, f.c.At(rookMetaPool, "users.uid", "carol")).Refuse(cephtap.EIO)
				writes := f.c.Record(cephtap.Writes)
				Expect(f.link(ctx, "carol", "b", "")).NotTo(Succeed())
				Expect(writes.Ops()).To(BeEmpty())
			})

			// missed leaves the first gateway's cache holding each redirect of the
			// account as missing, and the account at its latest.
			missed := func(ctx context.Context) {
				GinkgoHelper()
				_, err := f.s.GetAccountByEmail(ctx, accountEmail)
				Expect(err).To(HaveOccurred())
				_, err = f.s.GetAccountByName(ctx, "", "acme2")
				Expect(err).To(HaveOccurred())
				f.loseNotifies()
				Expect(f.run(ctx, f.other.Env(), modify(op.AccountParams{Email: accountEmail, Name: "acme2"}))).To(Succeed())
				driver.DropCachedAccount(f.s, movedTo)
			}
			It("gives its old email and name up by what RADOS holds", func(ctx SpecContext) {
				missed(ctx)
				Expect(f.run(ctx, f.s.Env(), modify(op.AccountParams{Email: "new@example.com", Name: "acme3"}))).To(Succeed())
				Expect(f.indexed(emailIndex, accountEmail)).To(BeEmpty())
				Expect(f.c.Object(rookMetaPool, "accounts", "name.$acme3")).NotTo(BeNil())
				Expect(f.c.Object(rookMetaPool, "accounts", "name.$acme2")).To(BeNil())
				o := newErin("AKERIN", accountEmail)
				Expect(f.run(ctx, f.other.Env(), o)).To(Succeed(), "the email is free")
			})

			It("changes nothing when it cannot read its old email's redirect", func(ctx SpecContext) {
				Expect(f.run(ctx, f.s.Env(), modify(op.AccountParams{Email: accountEmail}))).To(Succeed())
				f.c.On(cephtap.Reads, f.c.At(rookMetaPool, emailIndex, accountEmail)).Refuse(cephtap.EIO)
				Expect(f.run(ctx, f.s.Env(), modify(op.AccountParams{Email: "new@example.com"}))).NotTo(Succeed())
				rec, err := f.other.GetAccountUncached(ctx, movedTo)
				Expect(err).NotTo(HaveOccurred())
				Expect(rec.Info.Email).To(Equal(accountEmail))
			})

			// radosgw writes a redirect without a version of its own.
			for what, change := range map[string]func() op.Op{
				"a change of email": func() op.Op { return modify(op.AccountParams{Email: "new@example.com"}) },
				"its removal":       func() op.Op { return removeAccount() },
			} {
				It("leaves an email that a user took as "+what+" was under way, whose redirect had no version", func(ctx SpecContext) {
					Expect(f.run(ctx, f.s.Env(), modify(op.AccountParams{Email: accountEmail}))).To(Succeed())
					f.c.store(rookMetaPool, emailIndex, accountEmail, &stored{Data: encode(meta.UID(movedTo))})
					f.c.On(cephtap.Writes, cephtap.Object("account."+movedTo)).Before(func(context.Context, cephtap.Op) {
						f.c.store(rookMetaPool, emailIndex, accountEmail, &stored{Data: encode(meta.UID("dan"))})
					}).Send()
					Expect(f.run(ctx, f.s.Env(), change())).To(Succeed())
					Expect(f.indexed(emailIndex, accountEmail)).To(Equal("dan"))
				})

				It("gives up an email whose redirect has no version, for "+what, func(ctx SpecContext) {
					Expect(f.run(ctx, f.s.Env(), modify(op.AccountParams{Email: accountEmail}))).To(Succeed())
					f.c.store(rookMetaPool, emailIndex, accountEmail, &stored{Data: encode(meta.UID(movedTo))})
					Expect(f.run(ctx, f.s.Env(), change())).To(Succeed())
					Expect(f.indexed(emailIndex, accountEmail)).To(BeEmpty())
				})
			}

			It("costs one read more of each record it decides on", func(ctx SpecContext) {
				f.create(ctx, 0)
				for range 2 {
					_, err := f.s.GetUser(ctx, erinID)
					Expect(err).To(HaveOccurred())
				}
				reads := f.c.Record(cephtap.Reads, f.c.At(rookMetaPool, "users.uid", "carol"))
				Expect(f.link(ctx, "carol", "b", "")).To(Succeed())
				Expect(reads.Ops()).To(HaveLen(3), "one for the op, one once the bucket is in her list, one for her suspension once it is hers")
			})
		})
	}
})
