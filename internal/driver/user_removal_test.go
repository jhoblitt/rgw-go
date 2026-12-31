//go:build integration

package driver_test

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync/atomic"
	"syscall"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/onsi/gomega/types"

	"github.com/jhoblitt/rgw-go/internal/cls/version"
	"github.com/jhoblitt/rgw-go/internal/denc"
	"github.com/jhoblitt/rgw-go/internal/driver"
	"github.com/jhoblitt/rgw-go/internal/meta"
	"github.com/jhoblitt/rgw-go/internal/op"
	"github.com/jhoblitt/rgw-go/internal/radosclient"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephstate"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephtap"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephtest"
)

// longest bounds a wait for a step that a broken change never takes.
const longest = 20 * time.Second

var _ = Describe("taking a user's keys away", cephtest.CheckCluster, func() {
	const (
		keysNS    = "users.keys"
		swiftNS   = "users.swift"
		emailNS   = "users.email"
		uidNS     = "users.uid"
		holdersNS = "users.keys.rgw-go-key-holders"
		swiftName = "alice:swift"
	)
	for _, rel := range []denc.Release{denc.Squid, denc.Tentacle} {
		Describe("on "+rel.String(), cephtest.On(rel), func() {
			var (
				f        *removalSite
				c        *site
				s, other *driver.Store

				alice, bob meta.UserID
			)
			BeforeEach(func(ctx SpecContext) {
				f = newRemovalSite(ctx)
				c, s, other = f.c, f.s, f.other
				alice, bob = meta.UserID{ID: "alice"}, meta.UserID{ID: "bob"}
				c.Remove(rookMetaPool, uidNS, "alice")
			})
			names := func(ns, oid string) string {
				GinkgoHelper()
				o := c.Object(rookMetaPool, ns, oid)
				if o == nil {
					return ""
				}
				d := denc.NewDecoder(o.Data)
				uid := meta.DecodeUID(d)
				Expect(d.Err()).NotTo(HaveOccurred())
				return string(uid)
			}
			get := func(ctx context.Context, st *driver.Store, id meta.UserID) *op.UserRecord {
				GinkgoHelper()
				rec, err := st.GetUser(ctx, id)
				Expect(err).NotTo(HaveOccurred())
				return rec
			}
			// change writes id through st with edit made to its record.
			change := func(ctx context.Context, st *driver.Store, id meta.UserID, edit func(*meta.UserInfo)) {
				GinkgoHelper()
				rec := get(ctx, st, id)
				edit(&rec.Info)
				Expect(st.PutUser(ctx, rec, op.PutUserOptions{IfVersion: &rec.Version})).To(Succeed())
			}
			give := func(key string, active bool) func(*meta.UserInfo) {
				return func(u *meta.UserInfo) {
					if u.AccessKeys == nil {
						u.AccessKeys = map[string]meta.AccessKey{}
					}
					u.AccessKeys[key] = meta.AccessKey{ID: key, Secret: "s", Active: active}
				}
			}
			drop := func(key string) func(*meta.UserInfo) {
				return func(u *meta.UserInfo) { delete(u.AccessKeys, key) }
			}
			create := func(ctx context.Context, st *driver.Store) {
				GinkgoHelper()
				u := meta.NewUserInfo()
				u.UserID, u.Email = alice, "alice@example.com"
				give("AKONE", true)(&u)
				give("AKTWO", true)(&u)
				give("AKOFF", false)(&u)
				u.SwiftKeys = map[string]meta.AccessKey{swiftName: {ID: swiftName, Secret: "s", Active: true}}
				Expect(st.PutUser(ctx, &op.UserRecord{Info: u}, op.PutUserOptions{Exclusive: true})).To(Succeed())
			}
			// stale leaves s holding alice as other's later writes, whose
			// notifies are lost, do not leave her.
			stale := func(ctx context.Context) *op.UserRecord {
				GinkgoHelper()
				var rec *op.UserRecord
				Eventually(func() bool {
					rec = get(ctx, s, alice)
					n := c.Reads(rookMetaPool, uidNS, "alice")
					get(ctx, s, alice)
					return c.Reads(rookMetaPool, uidNS, "alice") == n
				}).WithTimeout(5*time.Second).WithPolling(time.Millisecond).Should(BeTrue(), "s's cache serves alice")
				f.loseNotifies()
				return rec
			}
			// works checks that every index of alice as create writes her
			// names her.
			works := func() {
				GinkgoHelper()
				Expect([]string{
					names(keysNS, "AKONE"), names(keysNS, "AKTWO"), names(swiftNS, swiftName), names(emailNS, "alice@example.com"),
					names(holdersNS, "AKONE"), names(holdersNS, "AKTWO"), names(holdersNS, "AKOFF"),
				}).To(HaveEach("alice"))
			}
			gone := func() {
				GinkgoHelper()
				for ns, oids := range map[string][]string{
					uidNS: {"alice", "alice.buckets"}, keysNS: {"AKONE", "AKTWO"}, swiftNS: {swiftName},
					emailNS: {"alice@example.com"}, holdersNS: {"AKONE", "AKTWO", "AKOFF"},
				} {
					for _, oid := range oids {
						Expect(c.Object(rookMetaPool, ns, oid)).To(BeNil(), "%s/%s", ns, oid)
					}
				}
			}

			It("refuses a removal on a stale record before it takes anything, a key another user now holds among it", func(ctx SpecContext) {
				create(ctx, other)
				rec := stale(ctx)
				change(ctx, other, alice, drop("AKONE"))
				change(ctx, other, bob, give("AKONE", true))
				Expect(get(ctx, s, alice).Version).To(Equal(rec.Version), "s's cache still holds alice as she was")
				Expect(s.RemoveUser(ctx, rec)).To(MatchError(op.ErrConcurrentModification))
				Expect(names(keysNS, "AKONE")).To(Equal("bob"))
				Expect(names(holdersNS, "AKONE")).To(Equal("bob"))
				Expect(names(keysNS, "AKTWO")).To(Equal("alice"))
				Expect(names(swiftNS, swiftName)).To(Equal("alice"))
				Expect(names(emailNS, "alice@example.com")).To(Equal("alice"))

				Expect(s.RemoveUser(ctx, get(ctx, s, alice))).To(Succeed(), "a retry reads alice again")
				Expect(names(keysNS, "AKONE")).To(Equal("bob"))
				Expect(names(holdersNS, "AKONE")).To(Equal("bob"))
				holder, err := s.GetUserByAccessKey(ctx, "AKONE")
				Expect(err).NotTo(HaveOccurred())
				Expect(holder.Info.UserID).To(Equal(bob))
			})

			It("refuses a stale record through the admin route, then removes the user on a retry", func(ctx SpecContext) {
				create(ctx, other)
				stale(ctx)
				change(ctx, other, alice, func(u *meta.UserInfo) { u.DisplayName = "Alice" })
				Expect(f.removeUser(ctx, "alice")).To(MatchError(op.ErrConcurrentModification))
				works()
				Expect(f.removeUser(ctx, "alice")).To(Succeed())
				gone()
			})

			It("removes the indexes RADOS holds for the user it holds, whatever a record without a version says", func(ctx SpecContext) {
				create(ctx, other)
				rec := stale(ctx)
				change(ctx, other, alice, drop("AKONE"))
				change(ctx, other, alice, give("AKNEW", true))
				change(ctx, other, bob, give("AKONE", true))
				rec.Version = meta.ObjVersion{}
				Expect(s.RemoveUser(ctx, rec)).To(Succeed())
				Expect(names(keysNS, "AKONE")).To(Equal("bob"))
				Expect(names(holdersNS, "AKONE")).To(Equal("bob"))
				Expect([]string{names(keysNS, "AKNEW"), names(holdersNS, "AKNEW")}).To(HaveEach(BeEmpty()))
			})

			It("leaves an index that names another user, and one that names nobody left is no failure", func(ctx SpecContext) {
				create(ctx, s)
				reads := func() int {
					n := c.Reads(rookMetaPool, keysNS, "AKONE")
					Expect(s.GetUserByAccessKey(ctx, "AKONE")).Error().NotTo(HaveOccurred())
					return c.Reads(rookMetaPool, keysNS, "AKONE") - n
				}
				Eventually(reads).WithTimeout(5*time.Second).WithPolling(time.Millisecond).Should(BeZero(), "s's cache serves alice's index")
				c.Put(rookMetaPool, keysNS, "AKONE", encode(meta.UID("bob")))
				c.Put(rookMetaPool, swiftNS, swiftName, encode(meta.UID("bob")))
				c.Remove(rookMetaPool, keysNS, "AKTWO")
				Expect(s.RemoveUser(ctx, get(ctx, s, alice))).To(Succeed())
				Expect(names(keysNS, "AKONE")).To(Equal("bob"))
				Expect(names(swiftNS, swiftName)).To(Equal("bob"))
				Expect(c.Object(rookMetaPool, uidNS, "alice")).To(BeNil())
				holder, err := s.GetUserByAccessKey(ctx, "AKONE")
				Expect(err).NotTo(HaveOccurred(), "s no longer serves the index it had cached")
				Expect(holder.Info.UserID).To(Equal(bob))
			})

			It("releases a key holder entry its cache holds as missing", func(ctx SpecContext) {
				Expect(s.FindKeyHolder(ctx, "AKONE")).Error().To(MatchError(op.ErrNoSuchUser))
				stale := func() bool {
					n := c.Reads(rookMetaPool, holdersNS, "AKONE")
					Expect(s.FindKeyHolder(ctx, "AKONE")).Error().To(MatchError(op.ErrNoSuchUser))
					return c.Reads(rookMetaPool, holdersNS, "AKONE") == n
				}
				Expect(stale()).To(BeTrue(), "s's cache holds the entry as missing")
				f.loseNotifies()
				create(ctx, other)
				Expect(s.RemoveUser(ctx, get(ctx, s, alice))).To(Succeed())
				gone()
				change(ctx, other, bob, give("AKONE", true))
				Expect(names(holdersNS, "AKONE")).To(Equal("bob"), "the id is free")
			})

			It("releases a dropped key's index and holder entry its cache holds as missing", func(ctx SpecContext) {
				Expect(s.FindKeyHolder(ctx, "AKONE")).Error().To(MatchError(op.ErrNoSuchUser))
				Expect(s.GetUserByEmail(ctx, "alice@example.com")).Error().To(MatchError(op.ErrNoSuchUser))
				f.loseNotifies()
				create(ctx, other)
				change(ctx, s, alice, func(u *meta.UserInfo) { drop("AKONE")(u); u.Email = "" })
				Expect([]string{names(keysNS, "AKONE"), names(holdersNS, "AKONE"), names(emailNS, "alice@example.com")}).To(HaveEach(BeEmpty()))
			})

			DescribeTable("keeps an index given away between a removal's read of it and its removal",
				func(ctx SpecContext, ns, oid string, drops, gives func(*meta.UserInfo), removes bool) {
					create(ctx, other)
					ran := false
					c.BeforeWrite(rookMetaPool, ns, oid, func(*cephstate.Object) {
						c.BeforeWrite(rookMetaPool, ns, oid, nil)
						ran = true
						if removes {
							change(ctx, other, alice, drops)
						} else {
							if ns == keysNS {
								c.Remove(rookMetaPool, holdersNS, oid)
							}
							c.Remove(rookMetaPool, ns, oid)
						}
						change(ctx, other, bob, gives)
					})
					if removes {
						Expect(s.RemoveUser(ctx, get(ctx, s, alice))).To(MatchError(op.ErrConcurrentModification))
					} else {
						change(ctx, s, alice, drops)
					}
					Expect(ran).To(BeTrue())
					Expect(names(ns, oid)).To(Equal("bob"))
				},
				Entry("an access key, by a user's removal", keysNS, "AKONE", drop("AKONE"), give("AKONE", true), true),
				Entry("a Swift key, by a user's removal", swiftNS, swiftName,
					func(u *meta.UserInfo) { u.SwiftKeys = nil },
					func(u *meta.UserInfo) {
						u.SwiftKeys = map[string]meta.AccessKey{swiftName: {ID: swiftName, Active: true}}
					}, true),
				Entry("an email, by a user's removal", emailNS, "alice@example.com",
					func(u *meta.UserInfo) { u.Email = "" }, func(u *meta.UserInfo) { u.Email = "alice@example.com" }, true),
				Entry("an access key, by a write that drops it", keysNS, "AKONE", drop("AKONE"), give("AKONE", true), false),
				Entry("a Swift key, by a write that drops it", swiftNS, swiftName,
					func(u *meta.UserInfo) { u.SwiftKeys = nil },
					func(u *meta.UserInfo) {
						u.SwiftKeys = map[string]meta.AccessKey{swiftName: {ID: swiftName, Active: true}}
					}, false),
			)

			DescribeTable("fails on a read that fails, and a second removal finishes", func(ctx SpecContext, ns, oid string) {
				create(ctx, s)
				rec := get(ctx, s, alice)
				c.FailNextRead(rookMetaPool, ns, oid, syscall.EIO)
				Expect(s.RemoveUser(ctx, rec)).To(And(HaveOccurred(), Not(MatchError(op.ErrNoSuchUser))))
				Expect(names(ns, oid)).To(Equal("alice"), "what could not be read stays")
				Expect(get(ctx, other, alice).Info.AccessKeys).To(HaveLen(3), "and so does the user, who lists it")
				Expect(s.RemoveUser(ctx, get(ctx, s, alice))).To(Succeed())
				gone()
			},
				Entry("an access key's index", keysNS, "AKONE"),
				Entry("a Swift key's index", swiftNS, swiftName),
				Entry("the email's index", emailNS, "alice@example.com"),
				Entry("a key holder entry", holdersNS, "AKOFF"),
			)

			It("takes nothing when the user cannot be read", func(ctx SpecContext) {
				create(ctx, s)
				rec := get(ctx, s, alice)
				c.FailNextRead(rookMetaPool, uidNS, "alice", syscall.EIO)
				Expect(s.RemoveUser(ctx, rec)).To(And(HaveOccurred(), Not(MatchError(op.ErrNoSuchUser))))
				works()
			})

			DescribeTable("leaves a removal that stops between two steps to a second one", func(ctx SpecContext, ns, oid string) {
				create(ctx, s)
				c.Put(rookMetaPool, uidNS, "alice.buckets", nil)
				c.FailNextWrite(rookMetaPool, ns, oid, syscall.EIO)
				Expect(s.RemoveUser(ctx, get(ctx, s, alice))).NotTo(Succeed())
				Expect(c.Object(rookMetaPool, uidNS, "alice")).NotTo(BeNil(), "the user goes last")
				Expect(s.RemoveUser(ctx, get(ctx, s, alice))).To(Succeed())
				gone()
			},
				Entry("at an access key's index", keysNS, "AKTWO"),
				Entry("at a Swift key's index", swiftNS, swiftName),
				Entry("at the email's index", emailNS, "alice@example.com"),
				Entry("at a key holder entry", holdersNS, "AKOFF"),
				Entry("at the bucket list", uidNS, "alice.buckets"),
				Entry("at the user", uidNS, "alice"),
			)

			It("leaves every key working when a write of the user gets in before the user's own removal", func(ctx SpecContext) {
				create(ctx, s)
				c.BeforeWrite(rookMetaPool, uidNS, "alice", func(*cephstate.Object) {
					c.BeforeWrite(rookMetaPool, uidNS, "alice", nil)
					change(ctx, other, alice, func(u *meta.UserInfo) { drop("AKOFF")(u); give("AKNEW", true)(u) })
				})
				Expect(s.RemoveUser(ctx, get(ctx, s, alice))).To(MatchError(op.ErrConcurrentModification))
				Expect(get(ctx, s, alice).Info.AccessKeys).To(HaveLen(3))
				Expect([]string{
					names(keysNS, "AKONE"), names(keysNS, "AKTWO"), names(keysNS, "AKNEW"), names(swiftNS, swiftName), names(emailNS, "alice@example.com"),
					names(holdersNS, "AKONE"), names(holdersNS, "AKTWO"), names(holdersNS, "AKNEW"),
				}).To(HaveEach("alice"))
				Expect(names(holdersNS, "AKOFF")).To(BeEmpty())
				Expect(s.RemoveUser(ctx, get(ctx, s, alice))).To(Succeed())
				Expect(names(keysNS, "AKNEW")).To(BeEmpty())
				gone()
			})

			It("puts back no index of a key the user drops while a refused removal puts them back", func(ctx SpecContext) {
				create(ctx, s)
				c.BeforeWrite(rookMetaPool, uidNS, "alice", func(*cephstate.Object) {
					c.BeforeWrite(rookMetaPool, uidNS, "alice", nil)
					change(ctx, other, alice, func(u *meta.UserInfo) { u.DisplayName = "Alice" })
					c.BeforeWrite(rookMetaPool, keysNS, "AKONE", func(*cephstate.Object) {
						c.BeforeWrite(rookMetaPool, keysNS, "AKONE", nil)
						change(ctx, other, alice, drop("AKONE"))
					})
				})
				Expect(s.RemoveUser(ctx, get(ctx, s, alice))).To(MatchError(op.ErrConcurrentModification))
				Expect([]string{names(keysNS, "AKONE"), names(holdersNS, "AKONE")}).To(HaveEach(BeEmpty()))
				Expect(names(keysNS, "AKTWO")).To(Equal("alice"))
			})

			It("leaves an email another user takes before a refused removal puts it back", func(ctx SpecContext) {
				create(ctx, s)
				c.BeforeWrite(rookMetaPool, uidNS, "alice", func(*cephstate.Object) {
					c.BeforeWrite(rookMetaPool, uidNS, "alice", nil)
					change(ctx, other, alice, func(u *meta.UserInfo) { u.DisplayName = "Alice" })
					change(ctx, other, bob, func(u *meta.UserInfo) { u.Email = "alice@example.com" })
				})
				Expect(s.RemoveUser(ctx, get(ctx, s, alice))).To(MatchError(op.ErrConcurrentModification))
				Expect(names(emailNS, "alice@example.com")).To(Equal("bob"))
				Expect(names(keysNS, "AKONE")).To(Equal("alice"))
				Expect(f.logs.String()).To(ContainSubstring(`"step":"the email's index","error":"it names bob"`))
			})

			DescribeTable("logs what a refused removal cannot put back, and a second removal takes the rest",
				func(ctx SpecContext, fail func(), logged string) {
					create(ctx, s)
					c.BeforeWrite(rookMetaPool, uidNS, "alice", func(*cephstate.Object) {
						c.BeforeWrite(rookMetaPool, uidNS, "alice", nil)
						change(ctx, other, alice, func(u *meta.UserInfo) { u.DisplayName = "Alice" })
						fail()
					})
					Expect(s.RemoveUser(ctx, get(ctx, s, alice))).To(MatchError(op.ErrConcurrentModification))
					Expect(f.logs.String()).To(And(ContainSubstring("settling a user's keys and email after a removal"), ContainSubstring(logged)))
					Expect(f.logs.String()).NotTo(ContainSubstring("AKONE"))
					Expect(s.RemoveUser(ctx, get(ctx, s, alice))).To(Succeed())
					gone()
				},
				Entry("the user, which cannot be read", func() { c.FailNextRead(rookMetaPool, uidNS, "alice", syscall.EIO) }, "reading the user"),
				Entry("an index, which cannot be written", func() { c.FailNextWrite(rookMetaPool, keysNS, "AKONE", syscall.EIO) }, "an access key's index"),
			)

			It("fails on an index that does not decode, the user staying", func(ctx SpecContext) {
				create(ctx, s)
				c.Put(rookMetaPool, keysNS, "AKONE", []byte{1})
				err := s.RemoveUser(ctx, get(ctx, s, alice))
				Expect(err).To(MatchError(op.ErrInternalError))
				Expect(err.Error()).NotTo(ContainSubstring("AKONE"))
				Expect(c.Object(rookMetaPool, uidNS, "alice")).NotTo(BeNil())
			})

			It("removes a user stored without a version", func(ctx SpecContext) {
				create(ctx, s)
				c.Edit(rookMetaPool, uidNS, "alice", func(o *cephstate.Object) { o.Xattrs = nil })
				Expect(s.RemoveUser(ctx, get(ctx, other, alice))).To(Succeed())
				gone()
			})

			It("answers NoSuchUser when another removal finished first, leaving nothing", func(ctx SpecContext) {
				create(ctx, s)
				rec := get(ctx, s, alice)
				c.BeforeWrite(rookMetaPool, uidNS, "alice", func(*cephstate.Object) {
					c.BeforeWrite(rookMetaPool, uidNS, "alice", nil)
					Expect(other.RemoveUser(ctx, get(ctx, other, alice))).To(Succeed())
				})
				Expect(s.RemoveUser(ctx, rec)).To(MatchError(op.ErrNoSuchUser))
				gone()
			})

			It("takes no key of another user on the word of a stale record, nor its index", func(ctx SpecContext) {
				create(ctx, other)
				rec := stale(ctx)
				change(ctx, other, alice, drop("AKONE"))
				change(ctx, other, bob, give("AKONE", true))
				rec.Info.DisplayName = "Alice"
				Expect(s.PutUser(ctx, rec, op.PutUserOptions{})).To(MatchError(op.ErrKeyExists), "keeping a key alice gave up is a gain")
				drop("AKONE")(&rec.Info)
				Expect(s.PutUser(ctx, rec, op.PutUserOptions{})).To(Succeed())
				Expect(names(keysNS, "AKONE")).To(Equal("bob"))
				Expect(names(holdersNS, "AKONE")).To(Equal("bob"))
			})

			It("releases a key an unchecked write drops that its cache did not know the user held", func(ctx SpecContext) {
				create(ctx, other)
				rec := stale(ctx)
				change(ctx, other, alice, give("AKNEW", true))
				Expect(s.PutUser(ctx, rec, op.PutUserOptions{})).To(Succeed())
				Expect([]string{names(keysNS, "AKNEW"), names(holdersNS, "AKNEW")}).To(HaveEach(BeEmpty()))
			})

			It("releases such a key on a write checked against a version its cache does not hold", func(ctx SpecContext) {
				create(ctx, other)
				stale(ctx)
				change(ctx, other, alice, give("AKNEW", true))
				rec := get(ctx, other, alice)
				drop("AKNEW")(&rec.Info)
				Expect(s.PutUser(ctx, rec, op.PutUserOptions{IfVersion: &rec.Version})).To(Succeed())
				Expect([]string{names(keysNS, "AKNEW"), names(holdersNS, "AKNEW")}).To(HaveEach(BeEmpty()))
			})

			// objects are what a removal of alice as create writes her touches.
			objects := func() []struct{ ns, oid string } {
				return []struct{ ns, oid string }{
					{emailNS, "alice@example.com"},
					{keysNS, "AKONE"},
					{keysNS, "AKTWO"},
					{swiftNS, swiftName},
					{holdersNS, "AKOFF"},
					{holdersNS, "AKONE"},
					{holdersNS, "AKTWO"},
					{uidNS, "alice.buckets"},
					{uidNS, "alice"},
				}
			}
			// step runs fn once, at the next op of kind on ns/oid, and reports
			// whether it ran.
			step := func(kind, ns, oid string, fn func()) *bool {
				ran := new(bool)
				once := func() {
					if !*ran {
						*ran = true
						fn()
					}
				}
				switch kind {
				case "read":
					c.BeforeRead(rookMetaPool, ns, oid, once)
				case "write":
					c.BeforeWrite(rookMetaPool, ns, oid, func(*cephstate.Object) { once() })
				case "after a write":
					c.AfterWrite(rookMetaPool, ns, oid, once)
				}
				return ran
			}
			unhook := func() {
				for _, o := range objects() {
					c.BeforeRead(rookMetaPool, o.ns, o.oid, nil)
					c.BeforeWrite(rookMetaPool, o.ns, o.oid, nil)
					c.AfterWrite(rookMetaPool, o.ns, o.oid, nil)
				}
			}
			// disagree lists each key and email of a user that no index names the
			// user for, and each index and holder entry naming a user without it.
			disagree := func() []string {
				GinkgoHelper()
				var bad []string
				held := map[string]string{}
				for oid, o := range c.Objects(rookMetaPool, uidNS) {
					if strings.HasSuffix(oid, ".buckets") {
						continue
					}
					d := denc.NewDecoder(o.Data)
					u := meta.DecodeUserObject(d).Info
					Expect(d.Err()).NotTo(HaveOccurred())
					for key, k := range u.AccessKeys {
						held[holdersNS+"/"+key+"/"+oid] = ""
						if k.Active {
							held[keysNS+"/"+key+"/"+oid] = ""
						}
					}
					for name := range u.SwiftKeys {
						held[swiftNS+"/"+name+"/"+oid] = ""
					}
					if u.Email != "" {
						held[emailNS+"/"+u.Email+"/"+oid] = ""
					}
				}
				for _, ns := range []string{keysNS, holdersNS, swiftNS, emailNS} {
					for oid := range c.Objects(rookMetaPool, ns) {
						at := ns + "/" + oid + "/" + names(ns, oid)
						if _, ok := held[at]; !ok {
							bad = append(bad, "left "+at)
						}
						delete(held, at)
					}
				}
				for at := range held {
					bad = append(bad, "missing "+at)
				}
				return bad
			}
			try := func(ctx context.Context, st *driver.Store, id meta.UserID, edit func(*meta.UserInfo)) error {
				rec, err := st.GetUser(ctx, id)
				if err != nil {
					return err
				}
				edit(&rec.Info)
				return st.PutUser(ctx, rec, op.PutUserOptions{IfVersion: &rec.Version})
			}
			rename := func(u *meta.UserInfo) { u.DisplayName = "Alice" }

			It("takes no more of the user's indexes once the client has gone", func(ctx SpecContext) {
				create(ctx, s)
				client, leave := context.WithCancel(ctx)
				defer leave()
				step("after a write", keysNS, "AKONE", leave)
				err := s.RemoveUser(client, get(ctx, s, alice))
				Expect(err).To(MatchError(context.Canceled))
				Expect(strings.Count(err.Error(), context.Canceled.Error())).To(Equal(1), "%v", err)
				Expect(names(keysNS, "AKTWO")).To(Equal("alice"))
				Expect(s.RemoveUser(ctx, get(ctx, s, alice))).To(Succeed())
				gone()
			})

			It("puts back no index of a key the user gained since the removal's read and drops while a refused removal puts them back", func(ctx SpecContext) {
				create(ctx, s)
				var dropped *bool
				step("write", uidNS, "alice", func() {
					change(ctx, other, alice, give("AKNEW", true))
					dropped = step("write", holdersNS, "AKNEW", func() { change(ctx, other, alice, drop("AKNEW")) })
				})
				Expect(s.RemoveUser(ctx, get(ctx, s, alice))).To(MatchError(op.ErrConcurrentModification))
				Expect(dropped).To(HaveValue(BeTrue()))
				Expect(disagree()).To(BeEmpty())
				works()
			})

			for _, kind := range []string{"read", "write", "after a write"} {
				DescribeTable("leaves every index and holder entry with the user who holds the key, whatever comes in at whatever step of a removal, "+kind,
					func(ctx SpecContext, comes func(ctx context.Context) error) {
						ran := 0
						for _, o := range objects() {
							create(ctx, other)
							c.Put(rookMetaPool, uidNS, "alice.buckets", nil)
							rec := get(ctx, s, alice)
							var came error
							at := step(kind, o.ns, o.oid, func() { came = comes(ctx) })
							c.MayNotRun(rookMetaPool, o.ns, o.oid)
							err := s.RemoveUser(ctx, rec)
							unhook()
							if *at {
								ran++
							}
							where := fmt.Sprintf("at the %s of %s/%s, which answered %v, the removal %v", kind, o.ns, o.oid, came, err)
							Expect(disagree()).To(BeEmpty(), where)
							if err := other.RemoveUser(ctx, &op.UserRecord{Info: meta.UserInfo{UserID: alice}}); !errors.Is(err, op.ErrNoSuchUser) {
								Expect(err).NotTo(HaveOccurred(), where)
							}
							Expect(try(ctx, other, bob, func(u *meta.UserInfo) { u.AccessKeys, u.Email = nil, "" })).To(Succeed())
							Expect(disagree()).To(BeEmpty(), "%s, alice removed again", where)
							gone()
						}
						Expect(ran).To(BeNumerically(">=", 7))
					},
					Entry("a write of the user", func(ctx context.Context) error { return try(ctx, other, alice, rename) }),
					Entry("a write that gives up a key, then another user's that takes it", func(ctx context.Context) error {
						return errors.Join(try(ctx, other, alice, drop("AKONE")), try(ctx, other, bob, give("AKONE", true)))
					}),
					Entry("another user's write that wants a key", func(ctx context.Context) error { return try(ctx, other, bob, give("AKOFF", true)) }),
					Entry("another user's write that wants the email", func(ctx context.Context) error {
						return try(ctx, other, bob, func(u *meta.UserInfo) { u.Email = "alice@example.com" })
					}),
					Entry("a second removal", func(ctx context.Context) error {
						return other.RemoveUser(ctx, &op.UserRecord{Info: meta.UserInfo{UserID: alice}})
					}),
					Entry("a second removal, and the user made again", func(ctx context.Context) error {
						err := other.RemoveUser(ctx, &op.UserRecord{Info: meta.UserInfo{UserID: alice}})
						create(ctx, other)
						return err
					}),
				)
			}

			It("keeps the keys of a user made again at any step after the user went", func(ctx SpecContext) {
				ran := 0
				for _, kind := range []string{"read", "write", "after a write"} {
					for _, o := range objects() {
						create(ctx, other)
						var at *bool
						step("after a write", uidNS, "alice", func() {
							at = step(kind, o.ns, o.oid, func() { create(ctx, other) })
							c.MayNotRun(rookMetaPool, o.ns, o.oid)
						})
						Expect(s.RemoveUser(ctx, get(ctx, s, alice))).To(Succeed())
						unhook()
						if *at {
							ran++
							works()
							Expect(other.RemoveUser(ctx, get(ctx, other, alice))).To(Succeed())
						}
						gone()
					}
				}
				Expect(ran).To(BeNumerically(">=", 8))
			})

			It("takes no key, not for a moment, from a user made again while a removal looks at the indexes once more", func(ctx SpecContext) {
				create(ctx, s)
				var again *bool
				var taken []string
				step("after a write", uidNS, "alice", func() {
					again = step("read", emailNS, "alice@example.com", func() {
						create(ctx, other)
						for _, o := range objects() {
							if o.ns == uidNS {
								continue
							}
							c.AfterWrite(rookMetaPool, o.ns, o.oid, func() {
								if names(o.ns, o.oid) == "" {
									taken = append(taken, o.ns+"/"+o.oid)
								}
							})
							c.MayNotRun(rookMetaPool, o.ns, o.oid)
						}
					})
				})
				Expect(s.RemoveUser(ctx, get(ctx, s, alice))).To(Succeed())
				Expect(again).To(HaveValue(BeTrue()))
				Expect(taken).To(BeEmpty())
				works()
			})

			DescribeTable("leaves nothing claimed for a user that is gone by a write whose claims came after the removal took the keys",
				func(ctx SpecContext, late bool) {
					create(ctx, other)
					rec := stale(ctx)
					give("AKNEW", true)(&rec.Info)
					rec.Info.Email = "new@example.com"
					write := func() error { return s.PutUser(ctx, rec, op.PutUserOptions{IfVersion: &rec.Version}) }
					if late {
						Expect(other.RemoveUser(ctx, get(ctx, other, alice))).To(Succeed())
						gone()
						Expect(write()).To(MatchError(op.ErrConcurrentModification))
					} else {
						var writes atomic.Int32
						claimed, removed, wrote := make(chan struct{}), make(chan struct{}), make(chan error, 1)
						c.BeforeWrite(rookMetaPool, uidNS, "alice", func(*cephstate.Object) {
							switch writes.Add(1) {
							case 1:
								go func() { wrote <- write() }()
								Eventually(claimed).WithTimeout(longest).Should(BeClosed())
							case 2:
								close(claimed)
								<-removed
							}
						})
						err := other.RemoveUser(ctx, get(ctx, other, alice))
						close(removed)
						Expect(err).NotTo(HaveOccurred())
						Eventually(wrote).WithTimeout(longest).Should(Receive(MatchError(op.ErrConcurrentModification)))
					}
					Expect(disagree()).To(BeEmpty())
					gone()
				},
				Entry("before the user went", false),
				Entry("after the removal ended", true),
			)

			DescribeTable("leaves nothing claimed for a user removed between a write of the user and the indexes it writes after",
				func(ctx SpecContext, ns, oid string, edit func(*meta.UserInfo), shared bool) {
					create(ctx, other)
					change(ctx, other, bob, func(u *meta.UserInfo) { u.Email = "bob@example.com" })
					rec := get(ctx, other, alice)
					edit(&rec.Info)
					ran := false
					c.BeforeWrite(rookMetaPool, ns, oid, func(o *cephstate.Object) {
						// A claim creates the email's index before the user is written.
						if !ran && (ns != emailNS || o != nil && c.Writes(rookMetaPool, uidNS, "alice") > 1) {
							ran = true
							Expect(other.RemoveUser(ctx, &op.UserRecord{Info: meta.UserInfo{UserID: alice}})).To(Succeed())
						}
					})
					f.loseNotifies()
					Expect(s.PutUser(ctx, rec, op.PutUserOptions{IfVersion: &rec.Version, SharedEmail: shared})).To(Succeed())
					Expect(ran).To(BeTrue())
					gone()
					Expect(names(ns, oid)).To(BeEmpty())
					Expect(f.logs.String()).NotTo(ContainSubstring("does not name the user written"))
				},
				Entry("an access key's", keysNS, "AKNEW", give("AKNEW", true), false),
				Entry("a Swift key's", swiftNS, "alice:new", func(u *meta.UserInfo) {
					u.SwiftKeys["alice:new"] = meta.AccessKey{ID: "alice:new", Secret: "s", Active: true}
				}, false),
				Entry("another user's email, shared", emailNS, "bob@example.com", func(u *meta.UserInfo) { u.Email = "bob@example.com" }, true),
			)

			It("leaves nothing claimed for a removed user by a write whose client goes between two of its indexes", func(ctx SpecContext) {
				create(ctx, other)
				rec := get(ctx, other, alice)
				give("AKNEW", true)(&rec.Info)
				rec.Info.SwiftKeys["alice:new"] = meta.AccessKey{ID: "alice:new", Secret: "s", Active: true}
				client, leave := context.WithCancel(ctx)
				defer leave()
				removed := step("write", keysNS, "AKNEW", func() {
					Expect(s.RemoveUser(ctx, &op.UserRecord{Info: meta.UserInfo{UserID: alice}})).To(Succeed())
				})
				step("after a write", keysNS, "AKNEW", leave)
				Expect(other.PutUser(client, rec, op.PutUserOptions{IfVersion: &rec.Version})).To(Succeed())
				Expect(*removed).To(BeTrue())
				gone()
				Expect(names(keysNS, "AKNEW")).To(BeEmpty())
			})

			// removedAt has other remove alice whole at the first op of kind on
			// ns/oid, then runs then.
			removedAt := func(ctx context.Context, kind, ns, oid string, then func()) *bool {
				return step(kind, ns, oid, func() {
					Expect(other.RemoveUser(ctx, &op.UserRecord{Info: meta.UserInfo{UserID: alice}})).To(Succeed())
					then()
				})
			}
			newEmail := func(u *meta.UserInfo) { u.Email = "new@example.com" }

			DescribeTable("leaves nothing claimed for a user removed while a write of the user claims, however the write ends",
				func(ctx SpecContext, kind, ns, oid string, edit func(*meta.UserInfo), then func(ctx context.Context, leave func()), ends types.GomegaMatcher) {
					create(ctx, other)
					client, leave := context.WithCancel(ctx)
					defer leave()
					ran := removedAt(ctx, kind, ns, oid, func() { then(ctx, leave) })
					err := try(client, s, alice, edit)
					Expect(*ran).To(BeTrue())
					Expect(err).To(ends)
					Expect(disagree()).To(BeEmpty())
					gone()
					for _, key := range []string{"AKONE", "AKNEW"} {
						Expect(try(ctx, other, bob, give(key, true))).To(Succeed(), key)
					}
				},
				Entry("refused as the user has changed", "write", holdersNS, "AKOFF", rename,
					func(context.Context, func()) {}, MatchError(op.ErrConcurrentModification)),
				Entry("refused an email another user takes meanwhile", "write", holdersNS, "AKOFF", newEmail,
					func(ctx context.Context, _ func()) { Expect(try(ctx, other, bob, newEmail)).To(Succeed()) }, MatchError(op.ErrEmailExists)),
				Entry("its client gone during the claims", "write", holdersNS, "AKOFF", rename,
					func(_ context.Context, leave func()) { step("write", holdersNS, "AKTWO", leave) }, MatchError(context.Canceled)),
				Entry("its client gone before the user's write", "write", holdersNS, "AKOFF", rename,
					func(_ context.Context, leave func()) { step("write", uidNS, "alice", leave) }, MatchError(op.ErrConcurrentModification)),
				Entry("its client gone after the email's claim", "write", emailNS, "new@example.com", newEmail,
					func(_ context.Context, leave func()) { step("after a write", emailNS, "new@example.com", leave) }, MatchError(context.Canceled)),
				Entry("the user's write failing", "write", holdersNS, "AKOFF", rename,
					func(context.Context, func()) { c.FailNextWrite(rookMetaPool, uidNS, "alice", syscall.EIO) }, MatchError(op.ErrUnknown)),
				Entry("its client gone once it has made an inactive key's entry again", "after a write", uidNS, "alice", give("AKNEW", false),
					func(_ context.Context, leave func()) { step("after a write", holdersNS, "AKNEW", leave) }, Succeed()),
				Entry("its client gone once it has made the email's index again", "after a write", uidNS, "alice", newEmail,
					func(_ context.Context, leave func()) { step("after a write", emailNS, "new@example.com", leave) }, Succeed()),
			)

			DescribeTable("leaves nothing claimed for a removed user by a write refused an email, whatever it knew of the user",
				func(ctx SpecContext, stored bool) {
					create(ctx, other)
					change(ctx, other, bob, newEmail)
					var ran *bool
					if stored {
						c.Edit(rookMetaPool, uidNS, "alice", func(o *cephstate.Object) { o.Xattrs = nil })
						ran = removedAt(ctx, "write", holdersNS, "AKOFF", func() {})
					}
					rec := get(ctx, other, alice)
					newEmail(&rec.Info)
					if !stored {
						Expect(other.RemoveUser(ctx, get(ctx, other, alice))).To(Succeed())
					}
					Expect(other.PutUser(ctx, rec, op.PutUserOptions{IfVersion: &rec.Version})).To(MatchError(op.ErrEmailExists))
					Expect(ran).To(Or(BeNil(), HaveValue(BeTrue())))
					gone()
					Expect(disagree()).To(BeEmpty())
				},
				Entry("a user stored without a version", true),
				Entry("a user already gone when it reads the user", false),
			)

			DescribeTable("finishes a write of a user whose client leaves once the user is written",
				func(ctx SpecContext, kind, ns, oid string) {
					create(ctx, other)
					client, leave := context.WithCancel(ctx)
					defer leave()
					Expect(client.Err()).NotTo(HaveOccurred())
					step(kind, ns, oid, leave)
					Expect(try(client, s, alice, func(u *meta.UserInfo) {
						newEmail(u)
						give("AKNEW", true)(u)
						drop("AKONE")(u)
						u.SwiftKeys = map[string]meta.AccessKey{"alice:new": {ID: "alice:new", Secret: "s", Active: true}}
					})).To(Succeed())
					Expect(client.Err()).To(HaveOccurred())
					Expect(disagree()).To(BeEmpty())
				},
				Entry("before the user's write", "write", uidNS, "alice"),
				Entry("after the user's write", "after a write", uidNS, "alice"),
				Entry("at a gained key's index", "write", keysNS, "AKNEW"),
				Entry("at a dropped key's index", "write", keysNS, "AKONE"),
				Entry("at a dropped key's holder entry", "write", holdersNS, "AKONE"),
			)

			It("keeps the entry of a key of a user made again while a write looks at a claim once more", func(ctx SpecContext) {
				create(ctx, other)
				var again *bool
				ran := removedAt(ctx, "after a write", uidNS, "alice", func() {
					step("after a write", holdersNS, "AKNEW", func() {
						again = step("read", holdersNS, "AKNEW", func() {
							create(ctx, other)
							change(ctx, other, alice, give("AKNEW", true))
						})
					})
				})
				Expect(try(ctx, s, alice, give("AKNEW", true))).To(Succeed())
				Expect(*ran).To(BeTrue())
				Expect(again).To(HaveValue(BeTrue()))
				works()
				Expect(disagree()).To(BeEmpty())
			})

			It("leaves the claims of a write that failed to make a user to the next one that makes the user", func(ctx SpecContext) {
				u := meta.NewUserInfo()
				u.UserID, u.Email = alice, "alice@example.com"
				give("AKONE", true)(&u)
				c.FailNextWrite(rookMetaPool, uidNS, "alice", syscall.EIO)
				Expect(s.PutUser(ctx, &op.UserRecord{Info: u}, op.PutUserOptions{Exclusive: true})).To(MatchError(op.ErrUnknown))
				Expect([]string{names(holdersNS, "AKONE"), names(emailNS, "alice@example.com")}).To(HaveEach("alice"))
				Expect(try(ctx, other, bob, give("AKONE", true))).To(MatchError(op.ErrKeyExists))
				create(ctx, other)
				works()
			})

			It("keeps the email of a user made again whose claim a removal's last look takes before the user is written", func(ctx SpecContext) {
				create(ctx, s)
				claimed, removed, made := make(chan struct{}), make(chan struct{}), make(chan struct{})
				step("after a write", uidNS, "alice", func() {
					step("write", uidNS, "alice", func() {
						close(claimed)
						<-removed
					})
					go func() {
						defer GinkgoRecover()
						defer close(made)
						create(ctx, other)
					}()
					Eventually(claimed).WithTimeout(longest).Should(BeClosed())
				})
				err := s.RemoveUser(ctx, get(ctx, s, alice))
				Expect(names(emailNS, "alice@example.com")).To(BeEmpty(), "the removal took the claim")
				close(removed)
				Expect(err).NotTo(HaveOccurred())
				Eventually(made).WithTimeout(longest).Should(BeClosed())
				works()
				Expect(disagree()).To(BeEmpty())
			})

			It("makes no index of an email a later write of the user has dropped, or another user has taken, since the claim", func(ctx SpecContext) {
				create(ctx, other)
				for _, taken := range []bool{false, true} {
					rec := get(ctx, s, alice)
					rec.Info.Email = "new@example.com"
					ran := step("after a write", uidNS, "alice", func() {
						Expect(try(ctx, other, alice, func(u *meta.UserInfo) { u.Email = fmt.Sprintf("%v@example.com", taken) })).To(Succeed())
						Expect(names(emailNS, "new@example.com")).To(BeEmpty())
						if taken {
							Expect(try(ctx, other, bob, newEmail)).To(Succeed())
						}
					})
					Expect(s.PutUser(ctx, rec, op.PutUserOptions{IfVersion: &rec.Version})).To(Succeed())
					Expect(*ran).To(BeTrue())
					Expect(disagree()).To(BeEmpty())
				}
				Expect(names(emailNS, "new@example.com")).To(Equal("bob"))
				Expect(f.logs.String()).To(ContainSubstring("email's index, does not name the user written"))
			})

			It("leaves nothing claimed for a removed user by a write whose Swift key's index is written and not answered for", func(ctx SpecContext) {
				create(ctx, other)
				ran := removedAt(ctx, "write", swiftNS, "alice:new", func() {
					c.On(cephtap.Writes, c.At(rookMetaPool, swiftNS, "alice:new")).
						After(func(context.Context, cephtap.Op) { Expect(names(swiftNS, "alice:new")).To(Equal("alice")) }).LoseReply()
				})
				Expect(try(ctx, s, alice, func(u *meta.UserInfo) {
					u.SwiftKeys["alice:new"] = meta.AccessKey{ID: "alice:new", Secret: "s", Active: true}
				})).To(MatchError(radosclient.ErrTimedOut))
				Expect(*ran).To(BeTrue())
				gone()
				Expect(names(swiftNS, "alice:new")).To(BeEmpty())
			})

			It("leaves nothing claimed when a second removal finishes while a refused one puts the keys back", func(ctx SpecContext) {
				create(ctx, s)
				var writes atomic.Int32
				reached, back, removed := make(chan struct{}), make(chan struct{}), make(chan error, 1)
				c.BeforeWrite(rookMetaPool, uidNS, "alice", func(*cephstate.Object) {
					switch writes.Add(1) {
					case 1:
						change(ctx, other, alice, rename)
						c.Remove(rookMetaPool, holdersNS, "AKOFF")
						step("write", holdersNS, "AKOFF", func() {
							go func() {
								removed <- other.RemoveUser(ctx, &op.UserRecord{Info: meta.UserInfo{UserID: alice}})
							}()
							Eventually(reached).WithTimeout(longest).Should(BeClosed())
						})
					case 3:
						close(reached)
						<-back
					}
				})
				err := s.RemoveUser(ctx, get(ctx, s, alice))
				close(back)
				Expect(err).To(MatchError(op.ErrConcurrentModification))
				Eventually(removed).WithTimeout(longest).Should(Receive(Succeed()))
				Expect(disagree()).To(BeEmpty())
				gone()
			})

			It("leaves nothing claimed when a second removal runs whole before a refused one has put the keys back", func(ctx SpecContext) {
				create(ctx, s)
				var second *bool
				step("write", uidNS, "alice", func() {
					change(ctx, other, alice, rename)
					second = step("write", holdersNS, "AKOFF", func() {
						Expect(other.RemoveUser(ctx, &op.UserRecord{Info: meta.UserInfo{UserID: alice}})).To(Succeed())
					})
				})
				Expect(s.RemoveUser(ctx, get(ctx, s, alice))).To(MatchError(op.ErrNoSuchUser))
				Expect(second).To(HaveValue(BeTrue()))
				Expect(disagree()).To(BeEmpty())
				gone()
			})

			DescribeTable("refuses a user's key ids to another on a gateway that does not know the user, while a removal has let them go",
				func(ctx SpecContext, refused bool) {
					Expect(s.GetUser(ctx, alice)).Error().To(MatchError(op.ErrNoSuchUser))
					f.loseNotifies()
					create(ctx, other)
					takes := func() {
						GinkgoHelper()
						for _, key := range []string{"AKONE", "AKOFF"} {
							Expect(names(holdersNS, key)).To(BeEmpty())
							Expect(s.FindKeyHolder(ctx, key)).To(Equal(alice))
							Expect(try(ctx, s, bob, give(key, true))).To(MatchError(op.ErrKeyExists))
						}
					}
					if refused {
						step("write", uidNS, "alice", func() { takes(); change(ctx, other, alice, rename) })
						Expect(other.RemoveUser(ctx, get(ctx, other, alice))).To(MatchError(op.ErrConcurrentModification))
						works()
					} else {
						c.FailNextWrite(rookMetaPool, uidNS, "alice", syscall.EIO)
						Expect(other.RemoveUser(ctx, get(ctx, other, alice))).NotTo(Succeed())
						takes()
					}
					Expect(get(ctx, other, bob).Info.AccessKeys).To(BeEmpty())
				},
				Entry("one that failed", false),
				Entry("one a write of the user refuses", true),
			)

			DescribeTable("takes the rest past an index that does not decode, which a second removal finds gone once it is deleted",
				func(ctx SpecContext, ns, oid string) {
					create(ctx, s)
					c.Put(rookMetaPool, ns, oid, []byte{1})
					err := s.RemoveUser(ctx, get(ctx, s, alice))
					Expect(err).To(MatchError(op.ErrInternalError))
					Expect(err.Error()).NotTo(ContainSubstring("AK"))
					Expect(get(ctx, other, alice).Info.AccessKeys).To(HaveLen(3), "the user, who lists it, stays")
					for _, o := range objects() {
						if o.ns != uidNS && (o.ns != ns || o.oid != oid) {
							Expect(names(o.ns, o.oid)).To(BeEmpty(), "%s/%s", o.ns, o.oid)
						}
					}
					c.Remove(rookMetaPool, ns, oid)
					Expect(s.RemoveUser(ctx, get(ctx, s, alice))).To(Succeed())
					gone()
				},
				Entry("an access key's", keysNS, "AKONE"),
				Entry("a Swift key's", swiftNS, swiftName),
				Entry("the email's", emailNS, "alice@example.com"),
				Entry("a key holder entry", holdersNS, "AKOFF"),
			)

			It("lets a write give up a key whose index does not decode, after which the user can be removed", func(ctx SpecContext) {
				create(ctx, s)
				c.Put(rookMetaPool, keysNS, "AKONE", []byte{1})
				Expect(try(ctx, s, alice, func(u *meta.UserInfo) { drop("AKONE")(u); drop("AKTWO")(u) })).To(MatchError(op.ErrInternalError))
				Expect([]string{names(keysNS, "AKTWO"), names(holdersNS, "AKTWO"), names(holdersNS, "AKONE")}).To(HaveEach(BeEmpty()))
				Expect(get(ctx, other, alice).Info.AccessKeys).To(HaveLen(1))
				Expect(s.RemoveUser(ctx, get(ctx, s, alice))).To(Succeed())
				c.Remove(rookMetaPool, keysNS, "AKONE")
				gone()
			})

			DescribeTable("refuses a removal a write of the user gets in before, whatever version is known",
				func(ctx SpecContext, stored, asked bool) {
					create(ctx, s)
					if !stored {
						c.Edit(rookMetaPool, uidNS, "alice", func(o *cephstate.Object) { o.Xattrs = nil })
					}
					rec := get(ctx, other, alice)
					if !asked {
						rec.Version = meta.ObjVersion{}
					}
					stale(ctx)
					step("write", uidNS, "alice", func() { change(ctx, other, alice, give("AKNEW", true)) })
					Expect(s.RemoveUser(ctx, rec)).To(MatchError(op.ErrConcurrentModification))
					works()
					Expect(disagree()).To(BeEmpty())
					Expect(get(ctx, s, alice).Info.AccessKeys).To(HaveKey("AKNEW"), "s's cache lets go of the user it could not remove")
				},
				Entry("the user stored without one", false, false),
				Entry("the removal asked for without one", true, false),
			)

			It("puts everything back after a write of radosgw, which writes no holder entry, though the client has gone", func(ctx SpecContext) {
				create(ctx, s)
				gone, cancel := context.WithCancel(ctx)
				defer cancel()
				step("write", uidNS, "alice", func() {
					rec := get(ctx, other, alice)
					rec.Info.DisplayName = "Alice"
					c.Edit(rookMetaPool, uidNS, "alice", func(o *cephstate.Object) {
						o.Data = encode(meta.UserObject{UID: "alice", Info: rec.Info})
						o.Xattrs[version.XattrName] = encode(meta.ObjVersion{Ver: rec.Version.Ver + 1, Tag: rec.Version.Tag})
					})
				})
				c.After(func(context.Context, cephtap.Op) { cancel() }, cephtap.Writes, c.At(rookMetaPool, uidNS, "alice"))
				Expect(s.RemoveUser(gone, get(ctx, s, alice))).To(MatchError(op.ErrConcurrentModification))
				Expect(gone.Err()).To(HaveOccurred())
				works()
				Expect(disagree()).To(BeEmpty(), "the inactive key has no index")
				Expect(c.Object(rookMetaPool, emailNS, "alice@example.com").Xattrs).NotTo(BeEmpty(), "the version a write over a shared email's index checks")
			})

			It("removes an access key's index by the key's own id, as radosgw does", func(ctx SpecContext) {
				create(ctx, s)
				rec := get(ctx, s, alice)
				rec.Info.AccessKeys["AKMAP"] = meta.AccessKey{ID: "AKOWN", Secret: "s", Active: true}
				seedUser(c, rec.Info, nil, rec.Version)
				c.Put(rookMetaPool, keysNS, "AKOWN", encode(meta.UID("alice")))
				Expect(s.RemoveUser(ctx, &op.UserRecord{Info: meta.UserInfo{UserID: alice}})).To(Succeed())
				Expect(c.Object(rookMetaPool, keysNS, "AKOWN")).To(BeNil())
			})

			DescribeTable("tells every gateway to drop an index it removed, or may have",
				func(ctx SpecContext, change func(ctx context.Context) error, cutOff bool) {
					create(ctx, s)
					reads := func() int {
						n := c.Reads(rookMetaPool, keysNS, "AKONE")
						_, err := s.GetUserByAccessKey(ctx, "AKONE")
						Expect(err).To(Or(BeNil(), MatchError(op.ErrNoSuchUser)))
						return c.Reads(rookMetaPool, keysNS, "AKONE") - n
					}
					Eventually(reads).WithTimeout(5*time.Second).WithPolling(time.Millisecond).Should(BeZero(), "s's cache serves the index")
					client, leave := context.WithCancel(ctx)
					defer leave()
					if cutOff {
						c.On(cephtap.Writes, c.At(rookMetaPool, keysNS, "AKONE")).After(func(context.Context, cephtap.Op) { leave() }).LoseReply()
						Expect(change(client)).To(MatchError(op.ErrRequestTimedOut))
					} else {
						Expect(change(client)).To(Succeed())
					}
					Expect(reads()).To(Equal(1))
				},
				Entry("removed", func(ctx context.Context) error { return try(ctx, other, alice, drop("AKONE")) }, false),
				Entry("cut off by its context", func(ctx context.Context) error {
					return other.RemoveUser(ctx, &op.UserRecord{Info: meta.UserInfo{UserID: alice}})
				}, true),
			)

			DescribeTable("refuses to remove a user who has been given a bucket, whose list stays",
				func(ctx SpecContext, kind, ns, oid string, refusal *op.Error) {
					create(ctx, s)
					c.Put(rookMetaPool, uidNS, "alice.buckets", nil)
					ran := step(kind, ns, oid, func() { f.otherCreates(ctx, "bbb", aliceOwner) })
					Expect(s.RemoveUser(ctx, get(ctx, s, alice))).To(MatchError(refusal))
					Expect(*ran).To(BeTrue())
					Expect(f.listing("bbb")).To(ConsistOf("alice"))
					works()
				},
				Entry("before the removal takes the keys", "read", uidNS, "alice", op.ErrBucketAlreadyExists),
				Entry("as it marks the list", "write", uidNS, "alice.buckets", op.ErrBucketAlreadyExists),
				Entry("while it takes the keys", "write", holdersNS, "AKTWO", op.ErrConcurrentModification),
			)

			It("refuses to remove a user given a bucket its cache holds as another's", func(ctx SpecContext) {
				create(ctx, other)
				rec := f.otherCreates(ctx, "bbb", bobOwner)
				Eventually(func() int {
					n := c.Reads(rookMetaPool, rookRoot, "bbb")
					Expect(s.GetBucket(ctx, "", "bbb")).To(HaveField("Info.Owner", bobOwner))
					return c.Reads(rookMetaPool, rookRoot, "bbb") - n
				}).WithTimeout(5*time.Second).WithPolling(time.Millisecond).Should(BeZero(), "s's cache serves the bucket")
				f.loseNotifies()
				Expect(other.ChownBucket(ctx, rec, aliceOwner, "Alice")).To(Succeed())
				Expect(s.RemoveUser(ctx, get(ctx, s, alice))).To(MatchError(op.ErrBucketAlreadyExists))
				c.Remove(rookMetaPool, rookRoot, "bbb")
				Expect(s.RemoveUser(ctx, get(ctx, s, alice))).To(MatchError(op.ErrBucketAlreadyExists), "by the instance alone")
				Expect(f.listing("bbb")).To(ConsistOf("alice"))
				works()
			})

			DescribeTable("removes no user while a bucket of the user's list, or the list, cannot be read",
				func(ctx SpecContext, account string, fail func(rec *op.BucketRecord)) {
					create(ctx, s)
					rec := f.otherCreates(ctx, "bbb", aliceOwner)
					if account != "" {
						change(ctx, s, alice, func(u *meta.UserInfo) { u.AccountID = account })
					}
					fail(rec)
					err := s.RemoveUser(ctx, get(ctx, s, alice))
					Expect(err).To(MatchError(op.ErrUnknown))
					Expect(f.listing("bbb")).To(ConsistOf("alice"))
					Expect(s.RemoveUser(ctx, get(ctx, s, alice))).To(MatchError(op.ErrBucketAlreadyExists))
					works()
				},
				Entry("the bucket's entry point", "", func(*op.BucketRecord) { c.FailNextRead(rookMetaPool, rookRoot, "bbb", syscall.EIO) }),
				Entry("the bucket's instance", "", func(rec *op.BucketRecord) {
					c.FailNextRead(rookMetaPool, rookRoot, rec.Info.Bucket.InstanceOID(), syscall.EIO)
				}),
				Entry("the list", "", func(*op.BucketRecord) { c.FailNextRead(rookMetaPool, uidNS, "alice.buckets", syscall.EIO) }),
				Entry("the bucket's entry point, of a user in an account", movedTo, func(*op.BucketRecord) { c.FailNextRead(rookMetaPool, rookRoot, "bbb", syscall.EIO) }),
				Entry("the list, of a user in an account", movedTo, func(*op.BucketRecord) { c.FailNextRead(rookMetaPool, uidNS, "alice.buckets", syscall.EIO) }),
				Entry("the list's entries, of a user in an account", movedTo, func(*op.BucketRecord) {
					step("read", uidNS, "alice.buckets", func() {
						step("read", uidNS, "alice.buckets", func() { c.FailNextRead(rookMetaPool, uidNS, "alice.buckets", syscall.EIO) })
					})
				}),
			)

			It("refuses to remove a user whose bucket a delete that stopped left without its name, until a link by its id", func(ctx SpecContext) {
				create(ctx, s)
				rec := f.create(ctx, 0)
				Expect(f.stopped(3, func() { Expect(f.deleteBucket(ctx)).NotTo(Succeed()) })).To(BeTrue())
				Expect(c.Object(rookMetaPool, rookRoot, "b")).To(BeNil())
				Expect(c.Object(rookMetaPool, rookRoot, rec.Info.Bucket.InstanceOID())).NotTo(BeNil())
				Expect(s.RemoveUser(ctx, get(ctx, s, alice))).To(MatchError(op.ErrBucketAlreadyExists))
				Expect(f.listing("b")).To(ConsistOf("alice"))
				works()
				f.ahead.Add(int64(time.Hour))
				Expect(f.linkByID(ctx, rec, "carol")).To(Succeed())
				Expect(s.RemoveUser(ctx, get(ctx, s, alice))).To(Succeed())
				gone()
			})

			It("puts the keys back when the user is given a bucket as the removal would take the user", func(ctx SpecContext) {
				create(ctx, s)
				c.Put(rookMetaPool, uidNS, "alice.buckets", nil)
				changes, inside := 0, false
				c.BeforeWrite(rookMetaPool, uidNS, "alice", func(*cephstate.Object) {
					if inside {
						return
					}
					inside = true
					changes++
					Expect(other.LinkBucketForTest(ctx, aliceOwner, meta.BucketID{Name: "lost", ID: "id", Marker: "id"})).To(Succeed())
					inside = false
				})
				Expect(s.RemoveUser(ctx, get(ctx, s, alice))).To(MatchError(op.ErrConcurrentModification))
				Expect(changes).To(Equal(1))
				works()
				c.BeforeWrite(rookMetaPool, uidNS, "alice", nil)
				Expect(s.RemoveUser(ctx, get(ctx, s, alice))).To(Succeed())
				gone()
			})

			DescribeTable("refuses to remove a user in an account whose own list names a bucket of the user's",
				func(ctx SpecContext, remove func(ctx context.Context) error) {
					create(ctx, s)
					f.otherCreates(ctx, "bbb", aliceOwner)
					change(ctx, s, alice, func(u *meta.UserInfo) { u.AccountID = movedTo })
					Expect(remove(ctx)).To(MatchError(op.ErrBucketAlreadyExists))
					Expect(f.listing("bbb")).To(ConsistOf("alice"))
					works()
				},
				Entry("by the store", func(ctx context.Context) error { return s.RemoveUser(ctx, get(ctx, s, alice)) }),
				Entry("by the metadata route", func(ctx context.Context) error { return s.Remove(ctx, "user", "alice") }),
			)

			It("judges a user in an account by the own list as one outside it, which the store keeps when no bucket of it is the user's", func(ctx SpecContext) {
				create(ctx, s)
				theirs := f.otherCreates(ctx, "theirs", bobOwner)
				Expect(other.LinkBucketForTest(ctx, aliceOwner, theirs.Info.Bucket)).To(Succeed())
				change(ctx, s, alice, func(u *meta.UserInfo) { u.AccountID = movedTo })
				remove := op.NewRemoveUser()
				remove.UID = alice
				Expect(f.run(ctx, s.Env(), remove)).To(MatchError(op.ErrBucketAlreadyExists))
				Expect(s.Remove(ctx, "user", "alice")).To(MatchError(op.ErrBucketAlreadyExists))
				works()
				Expect(s.RemoveUser(ctx, get(ctx, s, alice))).To(Succeed())
				Expect(f.listing("theirs")).To(ConsistOf("alice", "bob"))
			})

			It("refuses to remove a user made again with a bucket since another removal", func(ctx SpecContext) {
				create(ctx, s)
				step("write", holdersNS, "AKTWO", func() {
					Expect(other.RemoveUser(ctx, get(ctx, other, alice))).To(Succeed())
					create(ctx, other)
					f.otherCreates(ctx, "bbb", aliceOwner)
				})
				Expect(s.RemoveUser(ctx, get(ctx, s, alice))).To(MatchError(op.ErrConcurrentModification))
				Expect(f.listing("bbb")).To(ConsistOf("alice"))
				works()
			})

			It("removes a user whose list names a bucket that is gone or another's", func(ctx SpecContext) {
				create(ctx, s)
				f.otherCreates(ctx, "theirs", bobOwner)
				for _, name := range []string{"theirs", "lost"} {
					Expect(other.LinkBucketForTest(ctx, aliceOwner, meta.BucketID{Name: name, ID: "id", Marker: "id"})).To(Succeed())
				}
				Expect(s.RemoveUser(ctx, get(ctx, s, alice))).To(Succeed())
				gone()
				Expect(f.listing("theirs")).To(ConsistOf("bob"))
			})

			It("keeps the list when the stored user is in an account, whatever the record says, and stops when it cannot be read", func(ctx SpecContext) {
				create(ctx, s)
				c.Put(rookMetaPool, uidNS, "alice.buckets", nil)
				c.FailNextRead(rookMetaPool, uidNS, "alice.buckets", syscall.EIO)
				Expect(s.RemoveUser(ctx, get(ctx, s, alice))).To(And(HaveOccurred(), Not(MatchError(op.ErrBucketAlreadyExists))))
				Expect(c.Object(rookMetaPool, uidNS, "alice")).NotTo(BeNil())
				change(ctx, s, alice, func(u *meta.UserInfo) { u.AccountID = "RGW00000000000000001" })
				rec := get(ctx, s, alice)
				rec.Info.AccountID = ""
				Expect(s.RemoveUser(ctx, rec)).To(Succeed())
				Expect(c.Object(rookMetaPool, uidNS, "alice.buckets")).NotTo(BeNil())
			})
		})
	}
})
