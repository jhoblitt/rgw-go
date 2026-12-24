package authz_test

import (
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jhoblitt/rgw-go/internal/denc"
	"github.com/jhoblitt/rgw-go/internal/op"
	"github.com/jhoblitt/rgw-go/internal/tags"
)

// A tag set radosgw stored on the same zone may repeat a key, and reading it
// must not refuse it. radosgw adds the key to the environment once with
// several values; its typed condition operators read one of them, Squid's the
// value added last and Tentacle's the first, and its negated string ones hold
// on Tentacle only where no value matches. A Deny's typed or negated operator
// holds where one value alone makes it hold; an Allow's reads as radosgw's.
var _ = Describe("a stored tag set that repeats a key", func() {
	for _, rel := range []struct {
		name    string
		release denc.Release
		// lastValue is whether the release's typed operators read the value
		// added last, where Tentacle's read the first.
		lastValue bool
		// someDiffers is whether the release's negated string operators hold
		// where some pair of a value and a condition value differs, where
		// Tentacle's hold only where no pair matches.
		someDiffers bool
	}{{"Squid", denc.Squid, true, true}, {"Tentacle", denc.Tentacle, false, false}} {
		Describe("on "+rel.name, func() {
			var f *fixture
			numeric := func(effect, action, key, resource string) string {
				return stmt(effect, `"*"`, action, resource, `{"NumericGreaterThan": {"`+key+`": "5"}}`)
			}
			notEquals := func(effect, action, key, value, resource string) string {
				return stmt(effect, `"*"`, action, resource, `{"StringNotEquals": {"`+key+`": "`+value+`"}}`)
			}
			BeforeEach(func() {
				f = newLoadedFixture(rel.release)
				alice := userOwner("", "alice")
				for _, o := range []struct{ key, first, second string }{
					{"r91", "9", "1"}, {"r19", "1", "9"}, {"r12", "1", "2"}, {"r96", "9", "6"},
				} {
					f.object("priv", o.key, aclAttr(ownerACL(alice)), encodeTags("level", o.first, "level", o.second))
					f.object("polbkt", o.key, aclAttr(ownerACL(alice)), encodeTags("level", o.first, "level", o.second))
				}
				for _, o := range []struct{ key, first, second string }{
					{"sad", "approved", "draft"}, {"sda", "draft", "approved"}, {"saa", "approved", "approved"},
				} {
					f.object("priv", o.key, aclAttr(ownerACL(alice)), encodeTags("status", o.first, "status", o.second))
					f.object("polbkt", o.key, aclAttr(ownerACL(alice)), encodeTags("status", o.first, "status", o.second))
				}
				f.object("priv", "sa", aclAttr(ownerACL(alice)), encodeTags("status", "approved"))
				// The text form a copy under REPLACE leaves on radosgw.
				f.object("priv", "stext", aclAttr(ownerACL(alice)), []byte("status=approved&status=draft\x00"))
				for _, o := range []struct{ key, first, second string }{{"oca", "carol", "alice"}, {"oac", "alice", "carol"}} {
					f.object("priv", o.key, aclAttr(ownerACL(alice)), encodeTags("owner", o.first, "owner", o.second))
				}
				f.object("priv", "oa", aclAttr(ownerACL(alice)), encodeTags("owner", "alice"))
				f.object("priv", "oc", aclAttr(ownerACL(alice)), encodeTags("owner", "carol"))
				f.object("priv", "otext", aclAttr(ownerACL(alice)), []byte("owner=carol&owner=alice\x00"))
			})

			// notOwner denies action unless the tag key names the requester or
			// admin. radosgw reads the variable as a key it takes from the last
			// value, "mi", which it does not find: Squid's orrible over no value
			// is false and Tentacle's multimap_none true.
			notOwner := func(action, key, resource string) string {
				return stmt("Deny", `"*"`, action, resource, `{"StringNotEquals": {"`+key+`": ["${aws:username}", "admin"]}}`)
			}

			It("refuses a read under a Deny whose negated operator naming a policy variable either value makes hold, in either order", func() {
				f.setPolicy("priv", doc(notOwner("s3:GetObject", "s3:ExistingObjectTag/owner", "arn:aws:s3:::priv/*")))
				for _, key := range []string{"oca", "oac", "otext", "oc"} {
					Expect(f.getObject(alice(), "priv", key)).To(MatchError(op.ErrAccessDenied), "%s", key)
				}
				err := f.getObject(alice(), "priv", "oa")
				if rel.someDiffers {
					Expect(err).NotTo(HaveOccurred(), "owner alice alone, which Squid's radosgw serves")
				} else {
					Expect(err).To(MatchError(op.ErrAccessDenied), "owner alice alone, which Tentacle's radosgw refuses")
				}
			})

			It("refuses a bucket check under a Deny whose negated operator naming a policy variable either value makes hold, in either order", func() {
				f.setPolicy("priv", doc(notOwner("s3:ListBucket", "s3:ResourceTag/owner", "arn:aws:s3:::priv")))
				for _, kv := range [][]string{{"carol", "alice"}, {"alice", "carol"}} {
					f.setAttr("", "priv", tags.Attr, encodeTags("owner", kv[0], "owner", kv[1]))
					Expect(f.list(alice(), "priv")).To(MatchError(op.ErrAccessDenied), "owner %v", kv)
				}
				f.setAttr("", "priv", tags.Attr, encodeTags("owner", "alice"))
				err := f.list(alice(), "priv")
				if rel.someDiffers {
					Expect(err).NotTo(HaveOccurred(), "owner alice alone, which Squid's radosgw serves")
				} else {
					Expect(err).To(MatchError(op.ErrAccessDenied), "owner alice alone, which Tentacle's radosgw refuses")
				}
			})

			It("refuses a read under a Deny whose negated string operator either value makes hold, in either order", func() {
				f.setPolicy("priv", doc(notEquals("Deny", "s3:GetObject", "s3:ExistingObjectTag/status", "approved", "arn:aws:s3:::priv/*")))
				for _, key := range []string{"sad", "sda", "stext"} {
					Expect(f.getObject(alice(), "priv", key)).To(MatchError(op.ErrAccessDenied), "%s", key)
				}
				Expect(f.getObject(alice(), "priv", "saa")).To(Succeed(), "every value approved")
				Expect(f.getObject(alice(), "priv", "sa")).To(Succeed(), "one value, approved")
			})

			It("judges an Allow so conditioned as the release's radosgw does", func() {
				f.setPolicy("polbkt", doc(notEquals("Allow", "s3:GetObject", "s3:ExistingObjectTag/status", "approved", "arn:aws:s3:::polbkt/*")))
				for _, key := range []string{"sad", "sda"} {
					err := f.getObject(bob(), "polbkt", key)
					if rel.someDiffers {
						Expect(err).NotTo(HaveOccurred(), "%s: Squid's radosgw holds where some pair differs", key)
					} else {
						Expect(err).To(MatchError(op.ErrAccessDenied), "%s: Tentacle's radosgw holds only where no value matches", key)
					}
				}
				Expect(f.getObject(bob(), "polbkt", "saa")).To(MatchError(op.ErrAccessDenied), "every value approved")
			})

			It("refuses a read under a Deny whose typed operator either value makes hold, in either order", func() {
				f.setPolicy("priv", doc(numeric("Deny", "s3:GetObject", "s3:ExistingObjectTag/level", "arn:aws:s3:::priv/*")))
				for _, key := range []string{"r91", "r19", "r96"} {
					Expect(f.getObject(alice(), "priv", key)).To(MatchError(op.ErrAccessDenied), "%s", key)
				}
				Expect(f.getObject(alice(), "priv", "r12")).To(Succeed(), "no value over 5")
			})

			It("judges an Allow so conditioned on the value the release reads, as radosgw does", func() {
				f.setPolicy("polbkt", doc(numeric("Allow", "s3:GetObject", "s3:ExistingObjectTag/level", "arn:aws:s3:::polbkt/*")))
				// The tags are added in multimap order, the first value first.
				reads := func(first, second string) string {
					if rel.lastValue {
						return second
					}
					return first
				}
				for _, o := range []struct{ key, first, second string }{{"r91", "9", "1"}, {"r19", "1", "9"}} {
					err := f.getObject(bob(), "polbkt", o.key)
					if reads(o.first, o.second) == "9" {
						Expect(err).NotTo(HaveOccurred(), "%s reads 9", o.key)
					} else {
						Expect(err).To(MatchError(op.ErrAccessDenied), "%s reads 1", o.key)
					}
				}
				Expect(f.getObject(bob(), "polbkt", "r96")).To(Succeed(), "both values over 5")
				Expect(f.getObject(bob(), "polbkt", "r12")).To(MatchError(op.ErrAccessDenied), "no value over 5")
			})

			// A bucket's tag set radosgw stored may repeat a key too:
			// radosgw's PutBucketTagging takes one, and the key reaches a
			// bucket check as one s3:ResourceTag key of several values.
			It("refuses a bucket check under a Deny on a bucket tag key either value meets, in either order", func() {
				f.setPolicy("priv", doc(numeric("Deny", "s3:ListBucket", "s3:ResourceTag/level", "arn:aws:s3:::priv")))
				for _, kv := range [][]string{{"9", "1"}, {"1", "9"}} {
					f.setAttr("", "priv", tags.Attr, encodeTags("level", kv[0], "level", kv[1]))
					Expect(f.list(alice(), "priv")).To(MatchError(op.ErrAccessDenied), "level %v", kv)
				}
				f.setAttr("", "priv", tags.Attr, encodeTags("level", "1", "level", "2"))
				Expect(f.list(alice(), "priv")).To(Succeed(), "no value over 5")
			})

			It("refuses a bucket check under a negated string Deny on a bucket tag key either value meets, in either order", func() {
				f.setPolicy("priv", doc(notEquals("Deny", "s3:ListBucket", "s3:ResourceTag/team", "red", "arn:aws:s3:::priv")))
				for _, kv := range [][]string{{"red", "blue"}, {"blue", "red"}} {
					f.setAttr("", "priv", tags.Attr, encodeTags("team", kv[0], "team", kv[1]))
					Expect(f.list(alice(), "priv")).To(MatchError(op.ErrAccessDenied), "team %v", kv)
				}
				f.setAttr("", "priv", tags.Attr, encodeTags("team", "red"))
				Expect(f.list(alice(), "priv")).To(Succeed(), "team red alone")
			})
		})
	}
})
