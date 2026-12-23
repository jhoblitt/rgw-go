// Package conformance declares the store-conformance specs: the behaviors
// every implementation of op's store interfaces shares, phrased only through
// those interfaces, so that memstore's suite and the RADOS driver's
// integration suite run the same specs and a difference between the two
// fails one of them.
package conformance

import (
	"context"
	"crypto/rand"
	"fmt"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2" //nolint:revive // Ginkgo's DSL is meant to be dot-imported
	. "github.com/onsi/gomega"    //nolint:revive // Gomega's DSL is meant to be dot-imported

	"github.com/jhoblitt/rgw-go/internal/acl"
	"github.com/jhoblitt/rgw-go/internal/denc"
	"github.com/jhoblitt/rgw-go/internal/meta"
	"github.com/jhoblitt/rgw-go/internal/op"
)

// attrProbe is the bucket attr the attr specs write, which no reader
// interprets.
const attrProbe = "user.rgw.rgwgo-conformance"

// UsageLog is what the usage spec needs of an Env's Usage: the logger, and a
// view of what reached the store's usage log once flushed.
type UsageLog interface {
	op.UsageLogger
	// Logged returns the usage-log records of user, in its string form, and
	// bucket that the entries logged so far make, one per hour as the usage
	// log merges them. How the entries reach it is the adapter's: one over a
	// store that holds entries until a flush makes the store flush them
	// first, or reads a store that flushes each entry as it is logged.
	Logged(ctx context.Context, user, bucket string) ([]op.UsageRecord, error)
}

// Run declares the store-conformance specs against an op.Env factory: the
// behaviors every implementation of the store interfaces shares (users,
// buckets, listing, stats, usage). memstore's suite and the driver's
// integration suite both call it.
//
// newEnv returns an Env whose Usage is a UsageLog, and a function that
// releases it once the spec has removed what it created. Every name a spec
// creates starts with a prefix of its own, so specs share a store without
// meeting, and each spec removes what it created.
func Run(newEnv func(ctx context.Context) (*op.Env, func())) {
	Describe("store conformance", func() {
		var (
			env    *op.Env
			prefix string
		)
		BeforeEach(func(ctx SpecContext) {
			var done func()
			env, done = newEnv(ctx)
			DeferCleanup(done)
			prefix = "rgwgo-" + strings.ToLower(rand.Text()[:10])
		})

		// newUser puts a user named prefix-suffix with one access key and
		// an email, and removes it when the spec ends, after the buckets the
		// spec created for it.
		newUser := func(ctx context.Context, suffix string) *op.UserRecord {
			GinkgoHelper()
			id := meta.UserID{ID: prefix + "-" + suffix}
			key := rand.Text()[:20]
			info := meta.NewUserInfo()
			info.UserID = id
			info.DisplayName = "Conformance " + suffix
			info.Email = id.ID + "@example.com"
			info.AccessKeys = map[string]meta.AccessKey{key: {ID: key, Secret: rand.Text(), Active: true}}
			rec := &op.UserRecord{Info: info}
			Expect(env.Users.PutUser(ctx, rec, op.PutUserOptions{Exclusive: true})).To(Succeed(), "putting %s", id)
			DeferCleanup(func(ctx context.Context) {
				cur, err := env.Users.GetUser(ctx, id)
				Expect(err).NotTo(HaveOccurred(), "reading %s back to remove it", id)
				Expect(env.Users.RemoveUser(ctx, cur)).To(Succeed(), "removing %s", id)
			})
			return rec
		}

		ownerOf := func(u *op.UserRecord) meta.Owner { return meta.UserOwner(u.Info.UserID) }

		aclOf := func(u *op.UserRecord) []byte {
			e := denc.NewEncoder()
			acl.DefaultPolicy(ownerOf(u), u.Info.DisplayName).Encode(e, env.Zone.Release())
			return e.Bytes()
		}

		createParams := func(u *op.UserRecord, name string, quota meta.Quota) op.CreateBucketParams {
			zg := env.Zone.ZoneGroup()
			return op.CreateBucketParams{
				Name: name, Owner: ownerOf(u), Zonegroup: zg.ID, Placement: zg.DefaultPlacement,
				Attrs: map[string][]byte{meta.AttrACL: aclOf(u)}, Quota: quota, Exclusive: true,
			}
		}

		// newBucket creates the bucket for u and, when the spec ends,
		// removes its objects and then it.
		newBucket := func(ctx context.Context, u *op.UserRecord, name string, quota meta.Quota) *op.BucketRecord {
			GinkgoHelper()
			rec, err := env.Buckets.CreateBucket(ctx, createParams(u, name, quota))
			Expect(err).NotTo(HaveOccurred(), "creating %s", name)
			DeferCleanup(func(ctx context.Context) {
				cur, err := env.Buckets.GetBucket(ctx, "", name)
				Expect(err).NotTo(HaveOccurred(), "reading %s back to remove it", name)
				for {
					res, err := env.Buckets.ListObjects(ctx, cur, op.ListObjectsParams{MaxKeys: 1000})
					Expect(err).NotTo(HaveOccurred(), "listing %s to empty it", name)
					for i := range res.Entries {
						key := res.Entries[i].Key
						Expect(env.Objects.DeleteObject(ctx, cur, key, op.DeleteParams{})).Error().To(Succeed(), "deleting %s/%s", name, key.Name)
					}
					if !res.Truncated {
						break
					}
				}
				Expect(env.Buckets.DeleteBucket(ctx, cur)).To(Succeed(), "deleting %s", name)
			})
			return rec
		}

		put := func(ctx context.Context, rec *op.BucketRecord, u *op.UserRecord, key, body string) {
			GinkgoHelper()
			_, err := env.Objects.PutObject(ctx, rec, meta.ObjKey{Name: key}, strings.NewReader(body),
				op.PutParams{Size: int64(len(body)), Attrs: map[string][]byte{meta.AttrACL: aclOf(u)}})
			Expect(err).NotTo(HaveOccurred(), "putting %s", key)
		}

		It("puts a user and reads it back by uid, access key and email", func(ctx SpecContext) {
			u := newUser(ctx, "u")
			var key string
			for k := range u.Info.AccessKeys {
				key = k
			}
			byID, err := env.Users.GetUser(ctx, u.Info.UserID)
			Expect(err).NotTo(HaveOccurred(), "by uid")
			byKey, err := env.Users.GetUserByAccessKey(ctx, key)
			Expect(err).NotTo(HaveOccurred(), "by access key")
			byEmail, err := env.Users.GetUserByEmail(ctx, u.Info.Email)
			Expect(err).NotTo(HaveOccurred(), "by email")
			for what, got := range map[string]*op.UserRecord{"by uid": byID, "by access key": byKey, "by email": byEmail} {
				Expect(got.Info.UserID).To(Equal(u.Info.UserID), what)
				Expect(got.Info.DisplayName).To(Equal(u.Info.DisplayName), what)
				Expect(got.Info.Email).To(Equal(u.Info.Email), what)
				Expect(got.Info.AccessKeys).To(HaveKeyWithValue(key, HaveField("Secret", u.Info.AccessKeys[key].Secret)), what)
				Expect(got.Version).To(Equal(u.Version), "%s: the version PutUser left in the record", what)
			}
		})

		It("finds a user by email in any case, as the email index is lower-cased", func(ctx SpecContext) {
			u := newUser(ctx, "mail")
			got, err := env.Users.GetUserByEmail(ctx, strings.ToUpper(u.Info.Email))
			Expect(err).NotTo(HaveOccurred())
			Expect(got.Info.UserID).To(Equal(u.Info.UserID))
		})

		It("refuses an exclusive put of a user that exists", func(ctx SpecContext) {
			u := newUser(ctx, "twice")
			again := &op.UserRecord{Info: u.Info}
			Expect(env.Users.PutUser(ctx, again, op.PutUserOptions{Exclusive: true})).To(MatchError(op.ErrUserAlreadyExists))
		})

		// keyOf is the one access key newUser gave u.
		keyOf := func(u *op.UserRecord) string {
			GinkgoHelper()
			Expect(u.Info.AccessKeys).To(HaveLen(1))
			for k := range u.Info.AccessKeys {
				return k
			}
			return ""
		}

		It("finds a key's holder, active or not, and refuses its id to another user", func(ctx SpecContext) {
			u := newUser(ctx, "holder")
			key := keyOf(u)
			holder, err := env.Users.FindKeyHolder(ctx, key)
			Expect(err).NotTo(HaveOccurred())
			Expect(holder).To(Equal(u.Info.UserID), "an active key")
			cur, err := env.Users.GetUser(ctx, u.Info.UserID)
			Expect(err).NotTo(HaveOccurred())
			k := cur.Info.AccessKeys[key]
			k.Active = false
			cur.Info.AccessKeys[key] = k
			Expect(env.Users.PutUser(ctx, cur, op.PutUserOptions{IfVersion: &cur.Version})).To(Succeed())
			holder, err = env.Users.FindKeyHolder(ctx, key)
			Expect(err).NotTo(HaveOccurred())
			Expect(holder).To(Equal(u.Info.UserID), "a deactivated key")
			for _, active := range []bool{false, true} {
				other := meta.NewUserInfo()
				other.UserID = meta.UserID{ID: prefix + "-taker"}
				other.AccessKeys = map[string]meta.AccessKey{key: {ID: key, Secret: rand.Text(), Active: active}}
				err = env.Users.PutUser(ctx, &op.UserRecord{Info: other}, op.PutUserOptions{Exclusive: true})
				Expect(err).To(MatchError(op.ErrKeyExists), "active %t", active)
				Expect(err.Error()).NotTo(ContainSubstring(key), "the error names no key")
				_, err = env.Users.GetUser(ctx, other.UserID)
				Expect(err).To(MatchError(op.ErrNoSuchUser), "nothing written, active %t", active)
			}
		})

		It("releases a key's id once its holder drops it or is removed", func(ctx SpecContext) {
			u := newUser(ctx, "dropper")
			key := keyOf(u)
			cur, err := env.Users.GetUser(ctx, u.Info.UserID)
			Expect(err).NotTo(HaveOccurred())
			cur.Info.AccessKeys = nil
			Expect(env.Users.PutUser(ctx, cur, op.PutUserOptions{IfVersion: &cur.Version})).To(Succeed())
			_, err = env.Users.FindKeyHolder(ctx, key)
			Expect(err).To(MatchError(op.ErrNoSuchUser), "a dropped key")

			gone := meta.NewUserInfo()
			gone.UserID = meta.UserID{ID: prefix + "-gone"}
			gone.AccessKeys = map[string]meta.AccessKey{key: {ID: key, Secret: rand.Text(), Active: false}}
			rec := &op.UserRecord{Info: gone}
			Expect(env.Users.PutUser(ctx, rec, op.PutUserOptions{Exclusive: true})).To(Succeed(), "the id is free again")
			Expect(env.Users.RemoveUser(ctx, rec)).To(Succeed())
			_, err = env.Users.FindKeyHolder(ctx, key)
			Expect(err).To(MatchError(op.ErrNoSuchUser), "a removed user's key")
		})

		It("refuses to remove a user written since it was read, its keys left working", func(ctx SpecContext) {
			u := newUser(ctx, "written")
			key := keyOf(u)
			read, err := env.Users.GetUser(ctx, u.Info.UserID)
			Expect(err).NotTo(HaveOccurred())
			cur, err := env.Users.GetUser(ctx, u.Info.UserID)
			Expect(err).NotTo(HaveOccurred())
			Expect(env.Users.PutUser(ctx, cur, op.PutUserOptions{IfVersion: &cur.Version})).To(Succeed())
			Expect(env.Users.RemoveUser(ctx, read)).To(MatchError(op.ErrConcurrentModification))
			got, err := env.Users.GetUserByAccessKey(ctx, key)
			Expect(err).NotTo(HaveOccurred())
			Expect(got.Info.UserID).To(Equal(u.Info.UserID))
			holder, err := env.Users.FindKeyHolder(ctx, key)
			Expect(err).NotTo(HaveOccurred())
			Expect(holder).To(Equal(u.Info.UserID))
		})

		It("refuses to remove a user who owns a bucket, the user's keys left working", func(ctx SpecContext) {
			u := newUser(ctx, "holder")
			newBucket(ctx, u, prefix+"-held", meta.Quota{})
			cur, err := env.Users.GetUser(ctx, u.Info.UserID)
			Expect(err).NotTo(HaveOccurred())
			Expect(env.Users.RemoveUser(ctx, cur)).To(MatchError(op.ErrBucketAlreadyExists))
			ents, _, _, err := env.Users.ListUserBuckets(ctx, ownerOf(u), "", 10)
			Expect(err).NotTo(HaveOccurred())
			Expect(ents).To(HaveLen(1))
			got, err := env.Users.GetUserByAccessKey(ctx, keyOf(u))
			Expect(err).NotTo(HaveOccurred())
			Expect(got.Info.UserID).To(Equal(u.Info.UserID))
		})

		It("removes a shared email's index only while it names the departing user", func(ctx SpecContext) {
			email := prefix + "-shared@example.com"
			sharer := func(suffix string) *op.UserRecord {
				GinkgoHelper()
				info := meta.NewUserInfo()
				info.UserID = meta.UserID{ID: prefix + "-" + suffix}
				info.Email = email
				rec := &op.UserRecord{Info: info}
				Expect(env.Users.PutUser(ctx, rec, op.PutUserOptions{Exclusive: true, SharedEmail: true})).To(Succeed(), "putting %s", suffix)
				DeferCleanup(func(ctx context.Context) {
					if cur, err := env.Users.GetUser(ctx, info.UserID); err == nil {
						Expect(env.Users.RemoveUser(ctx, cur)).To(Succeed())
					}
				})
				return rec
			}
			alice, carol, bob := sharer("alice"), sharer("carol"), sharer("bob")
			got, err := env.Users.GetUserByEmail(ctx, email)
			Expect(err).NotTo(HaveOccurred())
			Expect(got.Info.UserID).To(Equal(bob.Info.UserID), "the last sharer's write holds the index")
			cur, err := env.Users.GetUser(ctx, bob.Info.UserID)
			Expect(err).NotTo(HaveOccurred())
			Expect(env.Users.RemoveUser(ctx, cur)).To(Succeed())
			_, err = env.Users.GetUserByEmail(ctx, email)
			Expect(err).To(MatchError(op.ErrNoSuchUser), "the departing sharer leaves alice unindexed")

			acct := &op.AccountRecord{Info: meta.AccountInfo{
				ID: fmt.Sprintf("RGW%017d", time.Now().UnixNano()%1e17), Name: prefix + "-acct", Email: email,
			}}
			Expect(env.Accounts.PutAccount(ctx, acct, nil, op.PutAccountOptions{Exclusive: true})).To(Succeed(), "the email is free")
			DeferCleanup(func(ctx context.Context) {
				if stored, gerr := env.Accounts.GetAccount(ctx, acct.Info.ID); gerr == nil {
					Expect(env.Accounts.RemoveAccount(ctx, stored)).To(Succeed())
				}
			})
			cur, err = env.Users.GetUser(ctx, alice.Info.UserID)
			Expect(err).NotTo(HaveOccurred())
			cur.Info.Email = prefix + "-alice@example.com"
			Expect(env.Users.PutUser(ctx, cur, op.PutUserOptions{IfVersion: &cur.Version, SharedEmail: true})).To(Succeed())
			byEmail, err := env.Accounts.GetAccountByEmail(ctx, email)
			Expect(err).NotTo(HaveOccurred(), "alice's change of email leaves the account's index")
			Expect(byEmail.Info.ID).To(Equal(acct.Info.ID))
			cur, err = env.Users.GetUser(ctx, carol.Info.UserID)
			Expect(err).NotTo(HaveOccurred())
			Expect(env.Users.RemoveUser(ctx, cur)).To(Succeed())
			byEmail, err = env.Accounts.GetAccountByEmail(ctx, email)
			Expect(err).NotTo(HaveOccurred(), "carol's removal leaves the account's index")
			Expect(byEmail.Info.ID).To(Equal(acct.Info.ID))
		})

		It("creates a bucket and reads it back with its attrs and both versions", func(ctx SpecContext) {
			u := newUser(ctx, "owner")
			name := prefix + "-b"
			rec := newBucket(ctx, u, name, meta.Quota{})
			got, err := env.Buckets.GetBucket(ctx, "", name)
			Expect(err).NotTo(HaveOccurred())
			Expect(got.Info.Bucket).To(Equal(rec.Info.Bucket), "the bucket")
			Expect(got.EntryPoint.Bucket).To(Equal(rec.Info.Bucket), "the entry point's bucket")
			Expect(got.Info.Owner).To(Equal(ownerOf(u)), "the owner")
			Expect(got.Info.PlacementRule).To(Equal(env.Zone.ZoneGroup().DefaultPlacement), "the placement rule")
			Expect(got.Attrs).To(HaveKeyWithValue(meta.AttrACL, aclOf(u)), "the ACL")
			Expect(got.Version.Ver).To(BeNumerically(">", 0), "the instance version")
			Expect(got.Version).To(Equal(rec.Version), "the instance version CreateBucket returned")
			Expect(got.EPVersion.Ver).To(BeNumerically(">", 0), "the entry point version")
			Expect(got.EPVersion).To(Equal(rec.EPVersion), "the entry point version CreateBucket returned")
		})

		It("answers a same-owner recreate with the existing record and BucketAlreadyExists", func(ctx SpecContext) {
			u := newUser(ctx, "owner")
			name := prefix + "-b"
			rec := newBucket(ctx, u, name, meta.Quota{})
			again, err := env.Buckets.CreateBucket(ctx, createParams(u, name, meta.Quota{}))
			Expect(err).To(MatchError(op.ErrBucketAlreadyExists))
			Expect(again).NotTo(BeNil(), "the existing record")
			Expect(again.Info.Bucket).To(Equal(rec.Info.Bucket), "the existing bucket")
			got, err := env.Buckets.GetBucket(ctx, "", name)
			Expect(err).NotTo(HaveOccurred())
			Expect(got.Info.Bucket.ID).To(Equal(rec.Info.Bucket.ID), "the name still names the first instance")
		})

		It("refuses PutBucketInfo under a stale version", func(ctx SpecContext) {
			u := newUser(ctx, "owner")
			name := prefix + "-b"
			newBucket(ctx, u, name, meta.Quota{})
			first, err := env.Buckets.GetBucket(ctx, "", name)
			Expect(err).NotTo(HaveOccurred())
			stale, err := env.Buckets.GetBucket(ctx, "", name)
			Expect(err).NotTo(HaveOccurred())
			Expect(env.Buckets.PutBucketInfo(ctx, first)).To(Succeed())
			Expect(first.Version.Ver).To(Equal(stale.Version.Ver+1), "the version moved on")
			Expect(env.Buckets.PutBucketInfo(ctx, stale)).To(MatchError(op.ErrConcurrentModification))
		})

		It("refuses to delete a bucket of another zonegroup with PermanentRedirect and keeps it", func(ctx SpecContext) {
			u := newUser(ctx, "owner")
			name := prefix + "-b"
			newBucket(ctx, u, name, meta.Quota{})
			rec, err := env.Buckets.GetBucket(ctx, "", name)
			Expect(err).NotTo(HaveOccurred())
			local := rec.Info.Zonegroup
			rec.Info.Zonegroup = prefix + "-elsewhere"
			Expect(env.Buckets.PutBucketInfo(ctx, rec)).To(Succeed())
			Expect(env.Buckets.DeleteBucket(ctx, rec)).To(MatchError(op.ErrPermanentRedirect))
			got, err := env.Buckets.GetBucket(ctx, "", name)
			Expect(err).NotTo(HaveOccurred(), "the bucket stays")
			got.Info.Zonegroup = local
			Expect(env.Buckets.PutBucketInfo(ctx, got)).To(Succeed(), "restoring the zonegroup so the cleanup can delete the bucket")
		})

		It("pages the owner's buckets in name order", func(ctx SpecContext) {
			u := newUser(ctx, "owner")
			for _, s := range []string{"c", "a", "b"} {
				newBucket(ctx, u, prefix+"-"+s, meta.Quota{})
			}
			names := func(ents []meta.BucketEnt) []string {
				var out []string
				for i := range ents {
					out = append(out, ents[i].Bucket.Name)
				}
				return out
			}
			ents, next, more, err := env.Users.ListUserBuckets(ctx, ownerOf(u), "", 2)
			Expect(err).NotTo(HaveOccurred())
			Expect(names(ents)).To(Equal([]string{prefix + "-a", prefix + "-b"}), "the first page")
			Expect(more).To(BeTrue(), "more after the first page")
			Expect(next).To(Equal(prefix+"-b"), "the first page's next marker")
			ents, _, more, err = env.Users.ListUserBuckets(ctx, ownerOf(u), next, 2)
			Expect(err).NotTo(HaveOccurred())
			Expect(names(ents)).To(Equal([]string{prefix + "-c"}), "the second page")
			Expect(more).To(BeFalse(), "more after the second page")
		})

		Context("ListObjects", func() {
			var rec *op.BucketRecord
			BeforeEach(func(ctx SpecContext) {
				u := newUser(ctx, "owner")
				rec = newBucket(ctx, u, prefix+"-list", meta.Quota{})
				for _, k := range []string{"e", "d/2", "a", "d/1"} {
					put(ctx, rec, u, k, k)
				}
			})
			list := func(ctx context.Context, p op.ListObjectsParams) (names []string, res op.ListObjectsResult) {
				GinkgoHelper()
				res, err := env.Buckets.ListObjects(ctx, rec, p)
				Expect(err).NotTo(HaveOccurred())
				for i := range res.Entries {
					names = append(names, res.Entries[i].Key.Name)
				}
				return names, res
			}

			It("rolls keys holding the delimiter into common prefixes", func(ctx SpecContext) {
				names, res := list(ctx, op.ListObjectsParams{Delimiter: "/", MaxKeys: 10})
				Expect(names).To(Equal([]string{"a", "e"}))
				Expect(res.CommonPrefixes).To(Equal([]string{"d/"}))
				Expect(res.Truncated).To(BeFalse())
			})

			It("starts after the marker", func(ctx SpecContext) {
				names, res := list(ctx, op.ListObjectsParams{Marker: "a", MaxKeys: 10})
				Expect(names).To(Equal([]string{"d/1", "d/2", "e"}))
				Expect(res.Truncated).To(BeFalse())
			})

			It("pages with a next marker", func(ctx SpecContext) {
				names, res := list(ctx, op.ListObjectsParams{MaxKeys: 2})
				Expect(names).To(Equal([]string{"a", "d/1"}))
				Expect(res.Truncated).To(BeTrue(), "truncated")
				Expect(res.NextMarker).To(Equal("d/1"), "the next marker")
			})

			It("returns nothing but truncation for max-keys 0", func(ctx SpecContext) {
				names, res := list(ctx, op.ListObjectsParams{MaxKeys: 0})
				Expect(names).To(BeEmpty(), "entries")
				Expect(res.CommonPrefixes).To(BeEmpty(), "common prefixes")
				Expect(res.Truncated).To(BeTrue(), "truncated")
			})
		})

		It("writes the record's attrs with PutBucketInfo, as put_info writes the bucket's attrs", func(ctx SpecContext) {
			u := newUser(ctx, "owner")
			name := prefix + "-info"
			newBucket(ctx, u, name, meta.Quota{})
			rec, err := env.Buckets.GetBucket(ctx, "", name)
			Expect(err).NotTo(HaveOccurred())
			rec.Attrs[attrProbe] = []byte("info")
			Expect(env.Buckets.PutBucketInfo(ctx, rec)).To(Succeed())
			got, err := env.Buckets.GetBucket(ctx, "", name)
			Expect(err).NotTo(HaveOccurred())
			Expect(got.Attrs).To(Equal(map[string][]byte{meta.AttrACL: aclOf(u), attrProbe: []byte("info")}))
		})

		It("creates a bucket with object lock versioned, its lock enabled with no rule, and one without with neither", func(ctx SpecContext) {
			u := newUser(ctx, "owner")
			for _, lock := range []bool{true, false} {
				name := fmt.Sprintf("%s-lock-%t", prefix, lock)
				p := createParams(u, name, meta.Quota{})
				p.ObjectLock = lock
				rec, err := env.Buckets.CreateBucket(ctx, p)
				Expect(err).NotTo(HaveOccurred(), "creating %s", name)
				DeferCleanup(func(ctx context.Context) {
					cur, gerr := env.Buckets.GetBucket(ctx, "", name)
					Expect(gerr).NotTo(HaveOccurred(), "reading %s back to remove it", name)
					Expect(env.Buckets.DeleteBucket(ctx, cur)).To(Succeed(), "deleting %s", name)
				})
				want, wantLock := uint32(0), meta.ObjectLock{}
				if lock {
					want, wantLock = meta.BucketVersioned|meta.BucketObjLockEnabled, meta.ObjectLock{Enabled: true}
				}
				Expect(rec.Info.Flags).To(Equal(want), "the record CreateBucket returned, lock %t", lock)
				got, err := env.Buckets.GetBucket(ctx, "", name)
				Expect(err).NotTo(HaveOccurred())
				Expect(got.Info.Flags).To(Equal(want), "lock %t", lock)
				Expect(got.Info.ObjectLock()).To(Equal(wantLock), "lock %t", lock)
			}
		})

		It("writes a bucket's object lock with PutBucketInfo, which GetBucket reads back, rule replaced and removed", func(ctx SpecContext) {
			u := newUser(ctx, "owner")
			name := prefix + "-lock"
			newBucket(ctx, u, name, meta.Quota{})
			rule := func(mode string, days, years int32) meta.ObjectLock {
				return meta.ObjectLock{Enabled: true, Rule: &meta.ObjectLockRule{DefaultRetention: meta.DefaultRetention{Mode: mode, Days: days, Years: years}}}
			}
			for _, want := range []meta.ObjectLock{rule("GOVERNANCE", 1, 0), rule("COMPLIANCE", 0, 3), {Enabled: true}} {
				rec, err := env.Buckets.GetBucket(ctx, "", name)
				Expect(err).NotTo(HaveOccurred())
				rec.Info.Flags |= meta.BucketVersioned | meta.BucketObjLockEnabled
				rec.Info.SetObjectLock(want)
				Expect(env.Buckets.PutBucketInfo(ctx, rec)).To(Succeed())
				got, err := env.Buckets.GetBucket(ctx, "", name)
				Expect(err).NotTo(HaveOccurred())
				Expect(got.Info.Flags & (meta.BucketVersioned | meta.BucketObjLockEnabled)).To(Equal(uint32(meta.BucketVersioned | meta.BucketObjLockEnabled)))
				Expect(got.Info.ObjectLock()).To(Equal(want))
				e := denc.NewEncoder()
				want.Encode(e, env.Zone.Release())
				Expect([]byte(got.Info.ObjLock)).To(Equal(e.Bytes()), "RGWObjectLock::encode's bytes")
			}
		})

		It("lays PutBucketAttrs' set over the record's attrs, not the stored ones", func(ctx SpecContext) {
			u := newUser(ctx, "owner")
			name := prefix + "-attrs"
			newBucket(ctx, u, name, meta.Quota{})
			rec, err := env.Buckets.GetBucket(ctx, "", name)
			Expect(err).NotTo(HaveOccurred())
			rec.Attrs[attrProbe] = []byte("record")
			Expect(env.Buckets.PutBucketAttrs(ctx, rec, map[string][]byte{attrProbe + "-set": []byte("set")}, nil)).To(Succeed())
			want := map[string][]byte{meta.AttrACL: aclOf(u), attrProbe: []byte("record"), attrProbe + "-set": []byte("set")}
			Expect(rec.Attrs).To(Equal(want), "the caller's record")
			got, err := env.Buckets.GetBucket(ctx, "", name)
			Expect(err).NotTo(HaveOccurred())
			Expect(got.Attrs).To(Equal(want), "stored")
		})

		// set_attrs names the index entry's owner through decode_policy,
		// which decodes the ACL's owner alone
		// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/driver/rados/rgw_rados.cc#L6694-L6700
		// and
		// https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/driver/rados/rgw_rados.cc#L1754-L1768 at v19.2.6,
		// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/driver/rados/rgw_rados.cc#L7494-L7500
		// and
		// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/driver/rados/rgw_rados.cc#L1857-L1871 at v20.2.4).
		DescribeTable("names the owner of an object ACL that set_attrs wrote as decode_policy reads it",
			func(ctx SpecContext, policy func(u *op.UserRecord) []byte, owned bool) {
				u := newUser(ctx, "owner")
				rec := newBucket(ctx, u, prefix+"-acl", meta.Quota{})
				put(ctx, rec, u, "owned", "v")
				st, err := env.Objects.StatObject(ctx, rec, meta.ObjKey{Name: "owned"})
				Expect(err).NotTo(HaveOccurred())
				Expect(env.Objects.SetObjectAttrs(ctx, st, map[string][]byte{meta.AttrACL: policy(u)}, nil)).To(Succeed())
				res, err := env.Buckets.ListObjects(ctx, rec, op.ListObjectsParams{Prefix: "owned", MaxKeys: 1})
				Expect(err).NotTo(HaveOccurred())
				Expect(res.Entries).To(HaveLen(1))
				if owned {
					Expect(res.Entries[0].Owner).To(Equal(ownerOf(u)))
					Expect(res.Entries[0].OwnerDisplayName).To(Equal(u.Info.DisplayName))
				} else {
					Expect(res.Entries[0].Owner).To(Equal(meta.Owner{}))
					Expect(res.Entries[0].OwnerDisplayName).To(BeEmpty())
				}
			},
			Entry("grants that do not decode still name the owner", func(u *op.UserRecord) []byte {
				e := denc.NewEncoder()
				f := e.BeginStruct(2, 2)
				acl.Owner{ID: u.Info.UserID.String(), DisplayName: u.Info.DisplayName}.Encode(e, env.Zone.Release())
				e.Raw([]byte{0xff, 0xff})
				e.EndStruct(f)
				return e.Bytes()
			}, true),
			Entry("an owner that does not decode names none", func(*op.UserRecord) []byte { return []byte{1, 2, 3} }, false),
		)

		It("takes the unversioned delete on a bucket whose flags lack BUCKET_VERSIONED, whatever others they hold", func(ctx SpecContext) {
			u := newUser(ctx, "owner")
			name := prefix + "-flags"
			rec := newBucket(ctx, u, name, meta.Quota{})
			key := meta.ObjKey{Name: "k"}
			setFlags := func(ctx context.Context, flags uint32) *op.BucketRecord {
				GinkgoHelper()
				cur, err := env.Buckets.GetBucket(ctx, "", name)
				Expect(err).NotTo(HaveOccurred())
				cur.Info.Flags = flags
				Expect(env.Buckets.PutBucketInfo(ctx, cur)).To(Succeed(), "flags %#x", flags)
				return cur
			}
			DeferCleanup(func(ctx context.Context) { setFlags(ctx, rec.Info.Flags) })
			// Flags radosgw never writes without BUCKET_VERSIONED; its delete
			// reads that flag alone.
			for _, flag := range []uint32{meta.BucketVersionsSuspended, meta.BucketObjLockEnabled} {
				put(ctx, setFlags(ctx, rec.Info.Flags), u, "k", "v")
				cur := setFlags(ctx, rec.Info.Flags|flag)
				Expect(env.Objects.DeleteObject(ctx, cur, key, op.DeleteParams{})).To(Equal(&op.DeleteObjectResult{}), "flag %#x", flag)
				st, err := env.Objects.StatObject(ctx, cur, key)
				Expect(err).NotTo(HaveOccurred())
				Expect(st.Exists).To(BeFalse(), "k after the delete under flag %#x", flag)
			}
		})

		It("reports zero stats for an empty bucket", func(ctx SpecContext) {
			u := newUser(ctx, "owner")
			rec := newBucket(ctx, u, prefix+"-empty", meta.Quota{})
			Expect(env.Stats.BucketStats(ctx, rec)).To(Equal(op.Stats{}))
		})

		It("refuses the second object under a bucket quota of one object", func(ctx SpecContext) {
			u := newUser(ctx, "owner")
			quota := meta.Quota{Enabled: true, MaxObjects: 1, MaxSize: -1}
			rec := newBucket(ctx, u, prefix+"-quota", quota)
			Expect(env.Stats.CheckQuota(ctx, rec, ownerOf(u), 1, 1)).To(Succeed(), "the first object")
			put(ctx, rec, u, "one", "1")
			Expect(env.Stats.AdjustStats(ctx, rec, ownerOf(u), 1, 1, 0)).To(Succeed())
			Expect(env.Stats.CheckQuota(ctx, rec, ownerOf(u), 1, 1)).To(MatchError(op.ErrQuotaExceeded), "the second object")
		})

		It("logs usage the usage log shows once flushed", func(ctx SpecContext) {
			ul, ok := env.Usage.(UsageLog)
			Expect(ok).To(BeTrue(), "the Env's Usage, %T, is no conformance.UsageLog", env.Usage)
			u := newUser(ctx, "usage")
			bucket := prefix + "-usage"
			ul.Log(ctx, op.UsageEntry{
				Owner: ownerOf(u), Bucket: bucket, Time: env.Clock(), Category: "put_obj",
				BytesReceived: 4321, Ops: 1, SuccessfulOps: 1,
			})
			recs, err := ul.Logged(ctx, u.Info.UserID.String(), bucket)
			Expect(err).NotTo(HaveOccurred())
			Expect(recs).To(ConsistOf(And(
				HaveField("Owner", u.Info.UserID.String()),
				HaveField("Bucket", bucket),
				HaveField("Categories", HaveKeyWithValue("put_obj", op.UsageData{BytesReceived: 4321, Ops: 1, SuccessfulOps: 1})),
			)))
		})
	})
}
