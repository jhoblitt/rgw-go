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

// newErin is PUT /admin/user of erin with an access key and an email.
func newErin(key, email string) *op.CreateUser {
	o := op.NewCreateUser()
	o.UID, o.DisplayName, o.Email = meta.UserID{ID: "erin"}, "erin", email
	o.Key.AccessKey, o.Key.SecretKey = key, "s"
	return o
}

// asUser is o for another uid.
func asUser(uid string, o *op.CreateUser) *op.CreateUser {
	o.UID, o.DisplayName = meta.UserID{ID: uid}, uid
	return o
}

// userNow is the record of uid in RADOS, nil when there is none.
func (f *removalSite) userNow(uid string) *meta.UserInfo {
	GinkgoHelper()
	o := f.c.Object(rookMetaPool, "users.uid", uid)
	if o == nil {
		return nil
	}
	d := denc.NewDecoder(o.Data)
	u := meta.DecodeUserObject(d)
	Expect(d.Err()).NotTo(HaveOccurred())
	return &u.Info
}

// indexed is the user the object ns/oid of the metadata pool names.
func (f *removalSite) indexed(ns, oid string) string {
	GinkgoHelper()
	o := f.c.Object(rookMetaPool, ns, oid)
	if o == nil {
		return ""
	}
	d := denc.NewDecoder(o.Data)
	uid := meta.DecodeUID(d)
	Expect(d.Err()).NotTo(HaveOccurred())
	return string(uid)
}

// asMade checks that erin is as o made her, and that each index of hers names
// her.
func (f *removalSite) asMade(o *op.CreateUser, at string) {
	GinkgoHelper()
	u := f.userNow("erin")
	Expect(u).NotTo(BeNil(), at)
	Expect(u.AccessKeys).To(HaveLen(1), at)
	Expect(u.AccessKeys).To(HaveKey(o.Key.AccessKey), at)
	Expect(u.Email).To(Equal(o.Email), at)
	Expect(u.AccountID).To(Equal(o.AccountID), at)
	Expect([]string{
		f.indexed("users.keys", o.Key.AccessKey), f.indexed("users.keys.rgw-go-key-holders", o.Key.AccessKey), f.indexed("users.email", o.Email),
	}).To(HaveEach("erin"), at)
}

// accountList is the account's list of users as RADOS holds it.
func (f *removalSite) accountList(ctx context.Context) []string {
	GinkgoHelper()
	ids, _, err := f.other.ListAccountUsers(ctx, movedTo, "", 100)
	Expect(err).NotTo(HaveOccurred())
	return ids
}

var _ = Describe("an admin's creation of a user", cephtest.CheckCluster, func() {
	for _, rel := range []denc.Release{denc.Squid, denc.Tentacle} {
		Context(fmt.Sprintf("on %v", rel), cephtest.On(rel), func() {
			for what, second := range map[string]func() *op.CreateUser{
				"the same key and email":                  func() *op.CreateUser { return newErin("AKERIN", "erin@example.com") },
				"another key and email":                   func() *op.CreateUser { return newErin("AKOTHER", "other@example.com") },
				"another key and email, in an account":    func() *op.CreateUser { o := newErin("AKOTHER", "other@example.com"); o.AccountID = movedTo; return o },
				"the same key and email, in the account":  func() *op.CreateUser { o := newErin("AKERIN", "erin@example.com"); o.AccountID = movedTo; return o },
				"the same key and email, by another name": func() *op.CreateUser { o := newErin("AKERIN", "erin@example.com"); o.DisplayName = "Erin.2"; return o },
			} {
				It("makes one of two, whole, and leaves nothing of the other, with "+what+", landing at any op of the first", func(ctx SpecContext) {
					won := map[bool]int{}
					for n, more := 1, true; more; n++ {
						f := newRemovalSite(ctx)
						f.createAccount(ctx)
						first, other := newErin("AKERIN", "erin@example.com"), second()
						if what != "another key and email, in an account" {
							first.AccountID = other.AccountID
						}
						var firstErr, secondErr error
						more = f.atOp(n, func() { firstErr = f.run(ctx, f.s.Env(), first) }, func() { secondErr = f.run(ctx, f.other.Env(), other) })
						at := fmt.Sprintf("op %d: %v, %v", n, firstErr, secondErr)
						if !more {
							Expect(firstErr).NotTo(HaveOccurred())
							break
						}
						Expect([]error{firstErr, secondErr}).To(ContainElement(BeNil()), at)
						Expect([]error{firstErr, secondErr}).To(ContainElement(HaveOccurred()), at)
						winner, loser, lost := first, other, secondErr
						if firstErr != nil {
							winner, loser, lost = other, first, firstErr
						}
						won[firstErr == nil]++
						Expect(lost).To(MatchError(op.ErrUserAlreadyExists), at)
						f.asMade(winner, at)
						members := []string{}
						if winner.AccountID != "" {
							members = append(members, "erin")
						}
						Expect(f.accountList(ctx)).To(HaveExactElements(members), at)
						if loser.Key.AccessKey != winner.Key.AccessKey {
							Expect(f.run(ctx, f.other.Env(), asUser("dan", newErin(loser.Key.AccessKey, loser.Email)))).To(Succeed(), at)
						}
					}
					Expect(won[true]).To(BeNumerically(">", 0))
					Expect(won[false]).To(BeNumerically(">", 0))
				})
			}

			It("is refused, with the user as it was, on a gateway that holds the user as missing", func(ctx SpecContext) {
				for _, o := range []*op.CreateUser{newErin("AKERIN", "erin@example.com"), newErin("AKOTHER", "other@example.com")} {
					f := newRemovalSite(ctx)
					_, err := f.s.GetUser(ctx, meta.UserID{ID: "erin"})
					Expect(err).To(MatchError(op.ErrNoSuchUser))
					f.loseNotifies()
					made := newErin("AKERIN", "erin@example.com")
					Expect(f.run(ctx, f.other.Env(), made)).To(Succeed())
					before := f.c.Object(rookMetaPool, "users.uid", "erin")
					Expect(f.run(ctx, f.s.Env(), o)).To(MatchError(op.ErrUserAlreadyExists))
					Expect(f.c.Object(rookMetaPool, "users.uid", "erin").Data).To(Equal(before.Data))
					f.asMade(made, "after the refusal")
				}
			})

			It("goes through over the indexes a removal of the user left", func(ctx SpecContext) {
				f := newRemovalSite(ctx)
				for ns, oid := range map[string]string{"users.keys": "AKERIN", "users.keys.rgw-go-key-holders": "AKERIN", "users.email": "erin@example.com"} {
					f.c.store(rookMetaPool, ns, oid, &stored{Data: encode(meta.UID("erin")), Xattrs: withVersion(nil, meta.ObjVersion{Ver: 1, Tag: "left"})})
				}
				o := newErin("AKERIN", "erin@example.com")
				Expect(f.run(ctx, f.s.Env(), o)).To(Succeed())
				f.asMade(o, "after the creation")
			})

			It("makes the user whole, or not at all, though the client leaves at any op", func(ctx SpecContext) {
				made := map[bool]int{}
				for n, more := 1, true; more; n++ {
					f := newRemovalSite(ctx)
					f.createAccount(ctx)
					o := newErin("AKERIN", "erin@example.com")
					o.AccountID = movedTo
					client, leave := context.WithCancel(ctx)
					more = f.atOp(n, func() { GinkgoWriter.Println(f.run(client, f.s.Env(), o)) }, leave)
					leave()
					if f.userNow("erin") == nil {
						made[false]++
						Expect(f.accountList(ctx)).To(BeEmpty(), "op %d", n)
						Expect(f.run(ctx, f.other.Env(), asUser("dan", newErin("AKERIN", "erin@example.com")))).To(Succeed(), "op %d", n)
						continue
					}
					made[true]++
					f.asMade(o, fmt.Sprintf("op %d", n))
					Expect(f.accountList(ctx)).To(Equal([]string{"erin"}), "op %d", n)
				}
				Expect(made[true]).To(BeNumerically(">", 1))
				Expect(made[false]).To(BeNumerically(">", 0))
			})

			// The email's index names dan, whom nothing else does, so that the look
			// for the email's user finds nobody and the claim refuses it.
			taken := func(ctx context.Context) *removalSite {
				GinkgoHelper()
				f := newRemovalSite(ctx)
				f.createAccount(ctx)
				f.c.store(rookMetaPool, "users.email", "taken@example.com", &stored{Data: encode(meta.UID("dan"))})
				return f
			}

			It("gives up its key and its place in the account when its email is another's", func(ctx SpecContext) {
				f := taken(ctx)
				o := newErin("AKERIN", "taken@example.com")
				o.AccountID = movedTo
				Expect(f.run(ctx, f.s.Env(), o)).To(MatchError(op.ErrEmailExists))
				Expect(f.userNow("erin")).To(BeNil())
				Expect(f.accountList(ctx)).To(BeEmpty())
				Expect(f.run(ctx, f.other.Env(), asUser("fay", newErin("AKERIN", "fay@example.com")))).To(Succeed())
			})

			It("gives up nothing another creation of the user rests on, landing at any op of the refused one", func(ctx SpecContext) {
				for n, more := 1, true; more; n++ {
					f := taken(ctx)
					refused, other := newErin("AKERIN", "taken@example.com"), newErin("AKERIN", "erin@example.com")
					refused.AccountID, other.AccountID = movedTo, movedTo
					var otherErr error
					more = f.atOp(n, func() { Expect(f.run(ctx, f.s.Env(), refused)).NotTo(Succeed()) }, func() { otherErr = f.run(ctx, f.other.Env(), other) })
					if !more {
						break
					}
					Expect(otherErr).NotTo(HaveOccurred(), "op %d", n)
					f.asMade(other, fmt.Sprintf("op %d", n))
					Expect(f.accountList(ctx)).To(Equal([]string{"erin"}), "op %d", n)
				}
			})

			It("keeps its claims when the store of the user fails any other way", func(ctx SpecContext) {
				f := newRemovalSite(ctx)
				f.c.On(cephtap.Writes, f.c.At(rookMetaPool, "users.uid", "erin")).LoseReply()
				Expect(f.run(ctx, f.s.Env(), newErin("AKERIN", "erin@example.com"))).NotTo(Succeed())
				Expect(f.userNow("erin")).NotTo(BeNil())
				Expect(f.indexed("users.keys.rgw-go-key-holders", "AKERIN")).To(Equal("erin"))
				Expect(f.indexed("users.email", "erin@example.com")).To(Equal("erin"))
			})

			It("costs no read more than a write over what is there did", func(ctx SpecContext) {
				for account, want := range map[string][2]int{"": {13, 4}, movedTo: {16, 5}} {
					f := newRemovalSite(ctx)
					f.createAccount(ctx)
					reads, writes := f.c.Record(cephtap.Reads), f.c.Record(cephtap.Writes)
					o := asUser("erin"+account, newErin("AK"+account, "e"+account+"@example.com"))
					o.AccountID = account
					Expect(f.run(ctx, f.s.Env(), o)).To(Succeed())
					Expect([2]int{len(reads.Ops()), len(writes.Ops())}).To(Equal(want), "account %q", account)
				}
			})
		})
	}
})
