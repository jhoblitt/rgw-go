//go:build integration

package authz_test

import (
	"context"
	"crypto/md5"
	"encoding/base64"
	"encoding/hex"
	"fmt"
	"net/http"
	"slices"
	"strings"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jhoblitt/rgw-go/internal/acl"
	"github.com/jhoblitt/rgw-go/internal/denc"
	"github.com/jhoblitt/rgw-go/internal/meta"
	"github.com/jhoblitt/rgw-go/internal/op"
	"github.com/jhoblitt/rgw-go/internal/policy"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephsite"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephstate"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephtest"
)

// storedOwnership is a bucket's user.rgw.ownership-controls, in enforcedAttr's
// form, nil for a bucket without the attr.
type storedOwnership struct {
	name     string
	attr     []byte
	enforced bool
}

var enforcedOwnership = storedOwnership{"BucketOwnerEnforced", enforcedAttr, true}

// storedOwnerships are what a bucket may hold. One that cannot be read counts
// as BucketOwnerEnforced, and under the other two the ACLs decide, as in a
// bucket that has none.
var storedOwnerships = []storedOwnership{
	{"no setting", nil, false},
	{"BucketOwnerPreferred", []byte{1, 1, 1, 0, 0, 0, 1}, false},
	{"ObjectWriter", []byte{1, 1, 1, 0, 0, 0, 2}, false},
	enforcedOwnership,
	{"a byte no setting has", []byte{1, 1, 1, 0, 0, 0, 3}, true},
	{"a setting that does not decode", []byte{0xff}, true},
	{"an empty setting", []byte{}, true},
	{"a setting cut short", []byte{1, 1, 1, 0, 0, 0}, true},
	{"ObjectWriter in a version this one cannot read", []byte{2, 2, 1, 0, 0, 0, 2}, true},
}

// newOwnershipFixture is newSiteFixture with bob's object o in his own bucket.
// Its gateway keeps no copy of a bucket's record, as setOwnership goes past it.
func newOwnershipFixture(ctx context.Context, r denc.Release) *fixture {
	GinkgoHelper()
	f := newSiteFixtureWith(ctx, r, cephsite.Config{Options: map[string]string{"rgw_cache_enabled": "false"}})
	f.object("bobbkt", "o", aclAttr(ownerACL(userOwner("", "bob"))), nil)
	return f
}

// setOwnership stores o, last of what is stored in the bucket's record: an
// empty attribute goes into the record's object itself, as neither gateway
// writes one, and a gateway's next write of the record leaves it out
// (https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/services/svc_sys_obj_core.cc#L520-L523 at v19.2.7).
func (f *fixture) setOwnership(bucket string, o storedOwnership) {
	GinkgoHelper()
	switch {
	case o.attr == nil:
	case len(o.attr) == 0:
		store := f.site()
		pool, ns, oid := store.Instance(f.record("", bucket).Info.Bucket)
		store.Site.Edit(pool, ns, oid, func(rec *cephstate.Object) { rec.Xattrs[acl.AttrOwnershipControls] = o.attr })
	default:
		f.setAttr("", bucket, acl.AttrOwnershipControls, o.attr)
	}
}

// underEach runs check under each of storedOwnerships, side by side, with the
// name of a bucket to make for it.
func (f *fixture) underEach(check func(o storedOwnership, bucket string)) {
	GinkgoHelper()
	var steps []func()
	for i, o := range storedOwnerships {
		steps = append(steps, func() { check(o, fmt.Sprintf("shared%d", i)) })
	}
	f.atOnce(steps...)
}

// addSharedBucket adds alice's bucket name, which her ACLs open to bob as
// far as ACLs can: the bucket's ACL and her object gift's give him
// FULL_CONTROL, and his is the only name on the object he wrote. Its bucket
// ACL is not private, as a floor radosgw's PutBucketAcl can leave it whatever
// the bucket's ownership setting.
func (f *fixture) addSharedBucket(name string) {
	GinkgoHelper()
	alice := userOwner("", "alice")
	f.bucket(name, alice, aclAttr(withGrant(publicRead(alice), userGrant("bob", acl.PermFullControl))))
	f.object(name, "gift", aclAttr(withGrant(ownerACL(alice), userGrant("bob", acl.PermFullControl))), nil)
	f.object(name, "public", aclAttr(publicRead(alice)), nil)
	f.object(name, "bobs", aclAttr(ownerACL(userOwner("", "bob"))), nil)
}

// addAccountBucket adds ownAcct's bucket name.
func (f *fixture) addAccountBucket(name string) {
	GinkgoHelper()
	acct := meta.AccountOwner(ownAcct)
	f.bucket(name, acct, aclAttr(ownerACL(acct)))
}

var _ = Describe("a bucket's object ownership", cephtest.CheckCluster, func() {
	for _, rel := range []struct {
		name    string
		release denc.Release
	}{{"Squid", denc.Squid}, {"Tentacle", denc.Tentacle}} {
		Describe("on "+rel.name, cephtest.On(rel.release), func() {
			var f *fixture
			BeforeEach(func(ctx SpecContext) {
				f = newOwnershipFixture(ctx, rel.release)
			})

			const (
				ok      = http.StatusOK
				gone    = http.StatusNoContent
				refused = http.StatusForbidden
			)
			copyOf := func(source string, more ...string) []string {
				return append([]string{"X-Amz-Copy-Source", source}, more...)
			}
			// Each request is sent by who with the ACLs deciding, and again with
			// them disabled, where bob and the anonymous user hold nothing and
			// alice owns every object. The bucket shared stands for the one of
			// the setting, and the key c in bobbkt for one that no other
			// setting's copy writes.
			DescribeTable("decides a request through the S3 handler",
				func(ctx SpecContext, who func() op.Identity, method, target, body string, hdr []string, open, enforced int) {
					f.underEach(func(o storedOwnership, bucket string) {
						f.addSharedBucket(bucket)
						id := bob()
						h := writeHandler(f, func() *op.AuthResult { return &op.AuthResult{Identity: id} })
						rec := serveRec(ctx, h, http.MethodPost, "/"+bucket+"/up?uploads", "")
						Expect(rec.Code).To(Equal(ok), rec.Body.String())
						_, after, _ := strings.Cut(rec.Body.String(), "<UploadId>")
						upload, _, _ := strings.Cut(after, "</UploadId>")
						Expect(serveRec(ctx, h, http.MethodPut, "/"+bucket+"/up?partNumber=1&uploadId="+upload, "x").Code).To(Equal(ok))

						f.setOwnership(bucket, o)
						id = who()
						want := open
						if o.enforced {
							want = enforced
						}
						here := strings.NewReplacer("/shared", "/"+bucket, "/bobbkt/c", "/bobbkt/"+bucket, "UPLOAD", upload)
						sent := slices.Clone(hdr)
						for i := range sent {
							sent[i] = here.Replace(sent[i])
						}
						Expect(serveRec(ctx, h, method, here.Replace(target), body, sent...).Code).
							To(Equal(want), "%s %s under %s", method, target, o.name)
					})
				},
				Entry("GET by an object ACL's grantee", bob, "GET", "/shared/gift", "", nil, ok, refused),
				Entry("GET by the object's writer", bob, "GET", "/shared/bobs", "", nil, ok, refused),
				Entry("GET of another's object by the bucket's owner", alice, "GET", "/shared/bobs", "", nil, refused, ok),
				Entry("GET of a public-read object by the anonymous user", anon, "GET", "/shared/public", "", nil, ok, refused),
				Entry("HEAD by an object ACL's grantee", bob, "HEAD", "/shared/gift", "", nil, ok, refused),
				Entry("HEAD of another's object by the bucket's owner", alice, "HEAD", "/shared/bobs", "", nil, refused, ok),
				Entry("GetObjectAcl by the object's writer", bob, "GET", "/shared/bobs?acl", "", nil, ok, refused),
				Entry("GetObjectAcl of another's object by the bucket's owner", alice, "GET", "/shared/bobs?acl", "", nil, refused, ok),
				Entry("PutObjectAcl by the object's writer", bob, "PUT", "/shared/bobs?acl", "", []string{"X-Amz-Acl", "public-read", "Content-Length", "0"}, ok, refused),
				Entry("GetObjectTagging by the object's writer", bob, "GET", "/shared/bobs?tagging", "", nil, ok, refused),
				Entry("GetObjectTagging of another's object by the bucket's owner", alice, "GET", "/shared/bobs?tagging", "", nil, refused, ok),
				Entry("PutObjectTagging by the object's writer", bob, "PUT", "/shared/bobs?tagging", oneTag, nil, ok, refused),
				Entry("PutObjectTagging of another's object by the bucket's owner", alice, "PUT", "/shared/bobs?tagging", oneTag, nil, refused, ok),
				Entry("DeleteObjectTagging by the object's writer", bob, "DELETE", "/shared/bobs?tagging", "", nil, gone, refused),
				Entry("ListObjects by the anonymous user", anon, "GET", "/shared", "", nil, ok, refused),
				Entry("ListObjects by the bucket's owner", alice, "GET", "/shared", "", nil, ok, ok),
				Entry("ListObjectVersions by a bucket ACL's grantee", bob, "GET", "/shared?versions", "", nil, ok, refused),
				Entry("ListMultipartUploads by a bucket ACL's grantee", bob, "GET", "/shared?uploads", "", nil, ok, refused),
				Entry("HeadBucket by a bucket ACL's grantee", bob, "HEAD", "/shared", "", nil, ok, refused),
				Entry("GetBucketAcl by a bucket ACL's grantee", bob, "GET", "/shared?acl", "", nil, ok, refused),
				Entry("PutBucketAcl by a bucket ACL's grantee", bob, "PUT", "/shared?acl", "", []string{"X-Amz-Grant-Read", `id="bob"`, "Content-Length", "0"}, ok, refused),
				Entry("PutObject by a bucket ACL's grantee", bob, "PUT", "/shared/new", "x", nil, ok, refused),
				Entry("PutObject by the bucket's owner", alice, "PUT", "/shared/new", "x", nil, ok, ok),
				Entry("DeleteObject by a bucket ACL's grantee", bob, "DELETE", "/shared/gift", "", nil, gone, refused),
				Entry("CreateMultipartUpload by a bucket ACL's grantee", bob, "POST", "/shared/m?uploads", "", nil, ok, refused),
				Entry("UploadPart of the requester's own upload", bob, "PUT", "/shared/up?partNumber=2&uploadId=UPLOAD", "x", nil, ok, refused),
				Entry("ListParts of the requester's own upload", bob, "GET", "/shared/up?uploadId=UPLOAD", "", nil, ok, refused),
				Entry("ListParts of another's upload by the bucket's owner", alice, "GET", "/shared/up?uploadId=UPLOAD", "", nil, refused, ok),
				Entry("CompleteMultipartUpload of the requester's own upload", bob, "POST", "/shared/up?uploadId=UPLOAD", completeOne, nil, ok, refused),
				Entry("AbortMultipartUpload of the requester's own upload", bob, "DELETE", "/shared/up?uploadId=UPLOAD", "", nil, gone, refused),
				Entry("CopyObject out of the bucket by the source's ACL grantee", bob, "PUT", "/bobbkt/c", "", copyOf("/shared/gift"), ok, refused),
				Entry("CopyObject out of the bucket by the source's writer", bob, "PUT", "/bobbkt/c", "", copyOf("/shared/bobs"), ok, refused),
				Entry("CopyObject into the bucket by its ACL's grantee", bob, "PUT", "/shared/c", "", copyOf("/bobbkt/o"), ok, refused),
				Entry("CopyObject of another's object by the bucket's owner", alice, "PUT", "/shared/c", "", copyOf("/shared/bobs"), refused, ok),
				Entry("UploadPartCopy into the requester's own upload", bob, "PUT", "/shared/up?partNumber=2&uploadId=UPLOAD", "", copyOf("/bobbkt/o", "Content-Length", "0"), ok, refused),
				Entry("a missing object, to one the bucket's ACL lets list", bob, "GET", "/shared/missing", "", nil, http.StatusNotFound, refused),
				Entry("a missing object, to the bucket's owner", alice, "GET", "/shared/missing", "", nil, http.StatusNotFound, http.StatusNotFound),
			)

			It("decides each key of a DeleteObjects", func(ctx SpecContext) {
				f.underEach(func(o storedOwnership, bucket string) {
					f.addSharedBucket(bucket)
					id := bob()
					h := writeHandler(f, func() *op.AuthResult { return &op.AuthResult{Identity: id} })
					f.setOwnership(bucket, o)
					body := `<Delete><Object><Key>gift</Key></Object></Delete>`
					sum := md5.Sum([]byte(body))
					hdr := []string{"Content-Md5", base64.StdEncoding.EncodeToString(sum[:])}
					want := `<Deleted><Key>gift</Key></Deleted>`
					if o.enforced {
						want = `<Error><Key>gift</Key>`
					}
					rec := serveRec(ctx, h, http.MethodPost, "/"+bucket+"?delete", body, hdr...)
					Expect(rec.Code).To(Equal(ok), "bob under %s", o.name)
					Expect(rec.Body.String()).To(ContainSubstring(want), "bob under %s", o.name)
					id = alice()
					rec = serveRec(ctx, h, http.MethodPost, "/"+bucket+"?delete", body, hdr...)
					Expect(rec.Body.String()).To(ContainSubstring(`<Deleted><Key>gift</Key></Deleted>`), "alice under %s", o.name)
				})
			})

			It("judges a copy's source by the source bucket's setting, never the destination's", func(ctx SpecContext) {
				f.addSharedBucket("shared")
				f.bucket("strict", userOwner("", "bob"), aclAttr(ownerACL(userOwner("", "bob"))))
				f.setOwnership("strict", enforcedOwnership)
				readInto := func(dest string) []error {
					r, src := f.req(bob(), dest, "c"), f.record("", "shared")
					return []error{
						f.eval.VerifyBucketIn(ctx, r, policy.S3GetObject, acl.PermRead, src, meta.ObjKey{Name: "gift"}),
						f.eval.VerifyObjectIn(ctx, r, policy.S3GetObject, acl.PermRead, src, f.state(src, "gift")),
					}
				}
				Expect(readInto("strict")).To(HaveEach(BeNil()), "an enforced destination leaves the source's ACLs alone")
				f.setOwnership("shared", enforcedOwnership)
				Expect(readInto("bobbkt")).To(HaveEach(MatchError(op.ErrAccessDenied)), "an enforced source, into a bucket whose ACLs decide")
			})

			// A write's tag and ACL headers ask for an action of their own, which
			// only a policy's Deny refuses a requester outside an account. An ACL
			// the policies let through is one BucketOwnerEnforced refuses. A copy that
			// sets tags needs an Allow or WRITE on the bucket, which the shared bucket's ACL
			// grants bob alone, and grants nobody under BucketOwnerEnforced.
			DescribeTable("leaves the actions a write's headers need to the policies, whatever the setting",
				func(ctx SpecContext, who func() op.Identity, add func(f *fixture, bucket string), policies []string, plain, tags, acls, copiedTags int) {
					f.underEach(func(o storedOwnership, bucket string) {
						add(f, bucket)
						f.object(bucket, "src", nil, nil)
						f.setPolicy(bucket, doc(policies...))
						f.setOwnership(bucket, o)
						h := writeHandler(f, func() *op.AuthResult { return &op.AuthResult{Identity: who()} })
						for _, w := range aclTagWrites {
							for _, hdr := range []struct {
								want int
								kv   []string
							}{
								{plain, nil},
								{tags, []string{"X-Amz-Tagging", "k=v"}},
								{tags, []string{"X-Amz-Tagging", ""}},
								{acls, []string{"X-Amz-Acl", "public-read"}},
								{acls, []string{"X-Amz-Acl", "bucket-owner-read"}},
								{acls, []string{"X-Amz-Grant-Read", `id="alice"`}},
							} {
								want := hdr.want
								if o.enforced && want == ok && hdr.kv != nil && hdr.kv[0] != "X-Amz-Tagging" {
									want = http.StatusBadRequest
								}
								if w.name == "CopyObject" && hdr.kv != nil && hdr.kv[0] == "X-Amz-Tagging" {
									want = copiedTags
									if o.enforced {
										want = refused
									}
								}
								Expect(w.send(ctx, h, bucket, "src", hdr.kv...)).To(Equal(want), "%s with %q under %s", w.name, hdr.kv, o.name)
							}
						}
					})
				},
				Entry("a user a bucket policy allows s3:PutObject, whom the ACL grants WRITE", bob, (*fixture).addSharedBucket, []string{mayWrite}, ok, ok, ok, ok),
				Entry("the anonymous user a bucket policy allows s3:PutObject", anon, (*fixture).addSharedBucket, []string{mayWrite}, ok, ok, ok, refused),
				Entry("another account's root a bucket policy allows s3:PutObject", func() op.Identity {
					return accountIdentity(otherAcct, "r2", meta.IdentityRoot)
				}, (*fixture).addSharedBucket, []string{mayWrite}, ok, ok, ok, refused),
				Entry("another account's user its own policy allows every action", func() op.Identity {
					return withUserPolicy(accountIdentity(otherAcct, "u2", meta.IdentityRGW), doc(policyStmt("Allow", "Action", "*", "s3:*")))
				}, (*fixture).addSharedBucket, []string{mayWrite}, ok, ok, ok, refused),
				Entry("another account's user its own policy allows s3:PutObject alone", func() op.Identity {
					return withUserPolicy(accountIdentity(otherAcct, "u2", meta.IdentityRGW), doc(policyStmt("Allow", "Action", "*", "s3:PutObject", "s3:GetObject")))
				}, (*fixture).addSharedBucket, []string{mayWrite}, ok, refused, refused, refused),
				Entry("a user a bucket policy denies both actions", bob, (*fixture).addSharedBucket,
					[]string{mayWrite, stmt("Deny", `"*"`, "s3:PutObjectTagging", "arn:aws:s3:::*", ""), stmt("Deny", `"*"`, "s3:PutObjectAcl", "arn:aws:s3:::*", "")}, ok, refused, refused, refused),
				Entry("a user of the bucket's account a bucket policy allows s3:PutObject alone", func() op.Identity {
					return accountIdentity(ownAcct, "u1", meta.IdentityRGW)
				}, (*fixture).addAccountBucket, []string{mayWrite}, ok, refused, refused, refused),
			)

			It("reads an object ACL that does not decode while the ACLs decide, and never under BucketOwnerEnforced", func(ctx SpecContext) {
				f.bucket("alices", userOwner("", "alice"), aclAttr(ownerACL(userOwner("", "alice"))))
				f.underEach(func(o storedOwnership, bucket string) {
					f.addSharedBucket(bucket)
					f.object(bucket, "garbled", []byte{0xff}, nil)
					garbled := "/" + bucket + "/garbled"
					f.setOwnership(bucket, o)
					id := alice()
					h := writeHandler(f, func() *op.AuthResult { return &op.AuthResult{Identity: id} })
					rec := serveRec(ctx, h, http.MethodPost, "/alices/up?uploads", "")
					_, after, _ := strings.Cut(rec.Body.String(), "<UploadId>")
					upload, _, _ := strings.Cut(after, "</UploadId>")
					want, stranger := http.StatusInternalServerError, http.StatusInternalServerError
					if o.enforced {
						want, stranger = ok, refused
					}
					for _, q := range []struct {
						method, target string
						hdr            []string
					}{
						{"GET", garbled, nil},
						{"HEAD", garbled, nil},
						{"GET", garbled + "?acl", nil},
						{"GET", garbled + "?tagging", nil},
						{"PUT", "/alices/" + bucket, copyOf(garbled)},
						{"PUT", "/alices/up?partNumber=1&uploadId=" + upload, copyOf(garbled, "Content-Length", "0")},
					} {
						Expect(serve(ctx, h, q.method, q.target, "", q.hdr...)).To(Equal(want), "%s %s under %s", q.method, q.target, o.name)
					}
					id = bob()
					Expect(serve(ctx, h, "GET", garbled, "")).To(Equal(stranger), "bob under %s", o.name)
				})
			})

			Describe("under BucketOwnerEnforced", func() {
				BeforeEach(func() {
					f.addSharedBucket("shared")
					f.setOwnership("shared", enforcedOwnership)
				})
				allow := func(who, action, key string) string {
					return stmt("Allow", awsPrincipal(who), action, "arn:aws:s3:::shared/"+key, "")
				}

				It("leaves policies to decide", func() {
					f.setPolicy("shared", doc(allow("arn:aws:iam:::user/bob", "s3:GetObject", "*"),
						stmt("Deny", awsPrincipal("arn:aws:iam:::user/alice"), "s3:GetObject", "arn:aws:s3:::shared/bobs", "")))
					Expect(f.getObject(bob(), "shared", "gift")).To(Succeed(), "a bucket policy's Allow")
					Expect(f.getObject(alice(), "shared", "bobs")).To(MatchError(op.ErrAccessDenied), "a bucket policy's Deny of the owner")
					Expect(f.putObject(bob(), "shared", "new")).To(MatchError(op.ErrAccessDenied), "an action no policy allows")
					denied := withUserPolicy(bob(), doc(stmt("Deny", "", "s3:GetObject", "arn:aws:s3:::shared/*", "")))
					Expect(f.getObject(denied, "shared", "gift")).To(MatchError(op.ErrAccessDenied), "an identity policy's Deny")
					f.setPolicy("shared", doc(allow("arn:aws:iam:::user/carl", "s3:GetObject", "*")))
					Expect(f.getObject(withUserPolicy(bob(), allowGet), "shared", "gift")).To(Succeed(), "an identity policy's Allow")
					Expect(f.getObject(bob(), "shared", "gift")).To(MatchError(op.ErrAccessDenied), "no policy's Allow")
				})

				It("holds the bucket's owner to its subuser's permission mask", func() {
					sub := alice()
					sub.SubUser = "reader"
					sub.User.SubUsers = map[string]meta.SubUser{"reader": {Name: "reader", Perm: uint32(acl.PermRead)}}
					Expect(f.getObject(sub, "shared", "bobs")).To(Succeed(), "READ")
					Expect(f.eval.VerifyObject(f.ctx, f.req(sub, "shared", "bobs"), policy.S3PutObjectTagging, acl.PermWrite)).
						To(MatchError(op.ErrAccessDenied), "WRITE")
					Expect(f.eval.VerifyObject(f.ctx, f.req(sub, "shared", "bobs"), policy.S3GetObjectAcl, acl.PermReadACP)).
						To(MatchError(op.ErrAccessDenied), "READ_ACP")
				})

				// A link writes both. They differ after a rename that did not finish,
				// or a raw metadata write.
				It("takes the bucket's owner from its ACL, not from its instance record", func() {
					f.bucket("linked", userOwner("", "alice"), aclAttr(ownerACL(userOwner("", "bob"))))
					f.object("linked", "o", aclAttr(ownerACL(userOwner("", "alice"))), nil)
					f.setOwnership("linked", enforcedOwnership)
					Expect(f.getObject(bob(), "linked", "o")).To(Succeed(), "an object, to the ACL's owner")
					Expect(f.putObject(bob(), "linked", "new")).To(Succeed(), "the bucket, to the ACL's owner")
					Expect(f.getObject(alice(), "linked", "o")).To(MatchError(op.ErrAccessDenied), "an object, to the record's owner")
					Expect(f.putObject(alice(), "linked", "new")).To(MatchError(op.ErrAccessDenied), "the bucket, to the record's owner")
				})

				It("never takes the anonymous user for the bucket's owner, but lets a policy allow it", func() {
					anonymous := userOwner("", "anonymous")
					f.bucket("nobodys", userOwner("", "alice"), aclAttr(ownerACL(anonymous)))
					f.object("nobodys", "o", aclAttr(ownerACL(userOwner("", "alice"))), nil)
					f.object("nobodys", "own", aclAttr(ownerACL(anonymous)), nil)
					// Last, since a write reads its bucket's owner, and no
					// gateway loads a user of this name.
					f.update("", "nobodys", func(info *meta.BucketInfo) { info.Owner = anonymous })
					f.setOwnership("nobodys", enforcedOwnership)
					requests := func() []error {
						tag := func(key string) error {
							return f.eval.VerifyObject(f.ctx, f.req(anon(), "nobodys", key), policy.S3PutObjectTagging, acl.PermWrite)
						}
						return []error{
							f.getObject(anon(), "nobodys", "o"), f.getObject(anon(), "nobodys", "own"), tag("o"), tag("own"),
							f.putObject(anon(), "nobodys", "new"), f.list(anon(), "nobodys"),
							f.eval.VerifyBucketOwnerOrPolicy(f.ctx, f.req(anon(), "nobodys", ""), policy.S3GetBucketOwnershipControls, acl.PermReadACP),
						}
					}
					Expect(requests()).To(HaveEach(MatchError(op.ErrAccessDenied)))
					f.setPolicy("nobodys", doc(stmt("Allow", `"*"`, "s3:*", "arn:aws:s3:::*", "")))
					Expect(requests()).To(HaveEach(BeNil()), "a policy")
				})

				It("grants nothing through a Swift container's read and write lists", func() {
					alice := userOwner("", "alice")
					f.bucket("container", alice, aclAttr(withGrant(swiftReadACL(alice, "*"), userGrant("bob", acl.PermReadObjs|acl.PermWriteObjs))))
					f.object("container", "o", aclAttr(ownerACL(alice)), nil)
					reads := func() []error {
						return []error{
							f.list(anon(), "container"), f.getObject(anon(), "container", "o"), f.getObject(bob(), "container", "o"),
							f.putObject(bob(), "container", "o"),
						}
					}
					Expect(reads()).To(HaveEach(BeNil()), "with the ACLs deciding")
					f.setOwnership("container", enforcedOwnership)
					Expect(reads()).To(HaveEach(MatchError(op.ErrAccessDenied)))
				})
			})

			// An object otherAcct's user wrote into ownAcct's bucket, whose ACL
			// names otherAcct as its owner.
			Describe("between two accounts", func() {
				var (
					root, user, writerRoot, writer op.Identity
					allowAll                       string
				)
				BeforeEach(func() {
					allowAll = doc(stmt("Allow", "", "s3:*", "*", ""))
					root = accountIdentity(ownAcct, "r1", meta.IdentityRoot)
					user = accountIdentity(ownAcct, "u1", meta.IdentityRGW)
					writerRoot = accountIdentity(otherAcct, "r2", meta.IdentityRoot)
					writer = accountIdentity(otherAcct, "u2", meta.IdentityRGW)
					f.object("acctbkt", "theirs", aclAttr(ownerACL(meta.AccountOwner(otherAcct))), nil)
				})

				It("takes the object for its writer's account's while the ACLs decide", func() {
					for _, o := range storedOwnerships {
						if o.enforced {
							continue
						}
						f.setOwnership("acctbkt", o)
						Expect(f.getObject(writerRoot, "acctbkt", "theirs")).To(Succeed(), "the writer's root, %s", o.name)
						Expect(f.getObject(withUserPolicy(writer, allowAll), "acctbkt", "theirs")).To(Succeed(), "the writer by its own policy, %s", o.name)
						Expect(f.getObject(root, "acctbkt", "theirs")).To(MatchError(op.ErrAccessDenied), "the bucket owner's root, %s", o.name)
					}
				})

				It("takes the object for the bucket owner's account's under BucketOwnerEnforced", func() {
					f.setOwnership("acctbkt", enforcedOwnership)
					Expect(f.getObject(root, "acctbkt", "theirs")).To(Succeed(), "the bucket owner's root")
					Expect(f.getObject(withUserPolicy(user, allowAll), "acctbkt", "theirs")).To(Succeed(), "the bucket owner's user by its own policy")
					Expect(f.getObject(user, "acctbkt", "theirs")).To(MatchError(op.ErrAccessDenied), "the bucket owner's user no policy allows")
					Expect(f.getObject(writerRoot, "acctbkt", "theirs")).To(MatchError(op.ErrAccessDenied), "the writer's root")
					Expect(f.getObject(withUserPolicy(writer, allowAll), "acctbkt", "theirs")).
						To(MatchError(op.ErrAccessDenied), "the writer by its own policy alone")
					f.setPolicy("acctbkt", doc(stmt("Allow", awsPrincipal("arn:aws:iam::"+otherAcct+":root"), "s3:GetObject", "arn:aws:s3:::acctbkt/*", "")))
					Expect(f.getObject(withUserPolicy(writer, allowAll), "acctbkt", "theirs")).To(Succeed(), "the writer by both policies")
					Expect(f.getObject(writer, "acctbkt", "theirs")).To(MatchError(op.ErrAccessDenied), "the writer by the bucket's policy alone")
				})

				It("grants an account nothing through an ACL under BucketOwnerEnforced, whoever owns the bucket", func() {
					for bucket, owner := range map[string]meta.Owner{"accts": meta.AccountOwner(ownAcct), "users": userOwner("", "alice")} {
						open := aclAttr(withGrant(ownerACL(owner), userGrant(otherAcct, acl.PermFullControl)))
						f.bucket(bucket, owner, open)
						f.object(bucket, "o", open, nil)
						requests := func() []error {
							var errs []error
							for _, id := range []op.Identity{writerRoot, withUserPolicy(writer, allowAll)} {
								errs = append(errs, f.getObject(id, bucket, "o"), f.putObject(id, bucket, "new"), f.list(id, bucket))
							}
							return errs
						}
						Expect(requests()).To(HaveEach(BeNil()), "%s with the ACLs deciding", bucket)
						f.setOwnership(bucket, enforcedOwnership)
						Expect(requests()).To(HaveEach(MatchError(op.ErrAccessDenied)), bucket)
					}
				})

				It("tells a request within the account by the owner the bucket's ACL names, not its instance record's", func() {
					theirs := ownerACL(meta.AccountOwner(otherAcct))
					f.bucket("linked", meta.AccountOwner(ownAcct), aclAttr(theirs))
					f.object("linked", "o", aclAttr(ownerACL(meta.AccountOwner(ownAcct))), nil)
					f.setOwnership("linked", enforcedOwnership)
					for _, get := range []func(op.Identity) error{
						func(id op.Identity) error { return f.getObject(id, "linked", "o") },
						func(id op.Identity) error { return f.putObject(id, "linked", "new") },
					} {
						Expect(get(withUserPolicy(writer, allowAll))).To(Succeed(), "a user of the ACL's owner by its own policy")
						Expect(get(withUserPolicy(user, allowAll))).To(MatchError(op.ErrAccessDenied), "a user of the record's owner by its own policy")
						Expect(get(root)).To(MatchError(op.ErrAccessDenied), "the record's owner's root")
					}
					f.setPolicy("linked", doc(stmt("Allow", `"*"`, "s3:*", "arn:aws:s3:::*", "")))
					Expect(f.getObject(writer, "linked", "o")).To(Succeed(), "a user of the ACL's owner by the bucket's policy alone")
					Expect(f.getObject(user, "linked", "o")).To(MatchError(op.ErrAccessDenied), "a user of the record's owner by the bucket's policy alone")
				})

				It("tells whose object a copy's source is by the source bucket's setting", func() {
					copyInto := func(id op.Identity, dest string) error {
						src := f.record("", "acctbkt")
						return f.eval.VerifyObjectIn(f.ctx, f.req(id, dest, "c"), policy.S3GetObject, acl.PermRead, src, f.state(src, "theirs"))
					}
					f.addSharedBucket("shared")
					f.setOwnership("shared", enforcedOwnership)
					Expect(copyInto(writerRoot, "shared")).To(Succeed(), "the writer's root, into an enforced bucket")
					Expect(copyInto(root, "shared")).To(MatchError(op.ErrAccessDenied), "the bucket owner's root, into an enforced bucket")
					f.setOwnership("acctbkt", enforcedOwnership)
					Expect(copyInto(writerRoot, "bobbkt")).To(MatchError(op.ErrAccessDenied), "the writer's root, out of an enforced bucket")
					Expect(copyInto(root, "bobbkt")).To(Succeed(), "the bucket owner's root, out of an enforced bucket")
				})

				It("takes an upload's parts for the bucket owner's account's to list under BucketOwnerEnforced", func(ctx SpecContext) {
					f.setPolicy("acctbkt", doc(stmt("Allow", awsPrincipal("arn:aws:iam::"+otherAcct+":root"), "s3:PutObject", "arn:aws:s3:::acctbkt/*", "")))
					id := writerRoot
					h := writeHandler(f, func() *op.AuthResult { return &op.AuthResult{Identity: id} })
					rec := serveRec(ctx, h, http.MethodPost, "/acctbkt/up?uploads", "")
					Expect(rec.Code).To(Equal(ok), rec.Body.String())
					_, after, _ := strings.Cut(rec.Body.String(), "<UploadId>")
					upload, _, _ := strings.Cut(after, "</UploadId>")
					for _, o := range storedOwnerships {
						f.setOwnership("acctbkt", o)
						writers, owners := ok, refused
						if o.enforced {
							writers, owners = refused, ok
						}
						id = writerRoot
						Expect(serve(ctx, h, http.MethodGet, "/acctbkt/up?uploadId="+upload, "")).To(Equal(writers), "the root whose upload it is, under %s", o.name)
						id = root
						Expect(serve(ctx, h, http.MethodGet, "/acctbkt/up?uploadId="+upload, "")).To(Equal(owners), "the bucket owner's root, under %s", o.name)
					}
				})
			})

			It("reads nothing from the store to learn the setting", func() {
				f.addSharedBucket("shared")
				asked := f.site().Site.Record()
				for _, o := range storedOwnerships {
					f.setOwnership("shared", o)
					r := f.req(alice(), "shared", "gift")
					asked.Clear()
					Expect(f.eval.VerifyObject(f.ctx, r, policy.S3GetObject, acl.PermRead)).To(Succeed(), o.name)
					Expect(f.eval.VerifyBucket(f.ctx, r, policy.S3PutObject, acl.PermWrite)).To(Succeed(), o.name)
					Expect(asked.Ops()).To(BeEmpty(), o.name)
				}
			})
		})
	}
})

// mayWrite lets everyone write an object, and read a copy's source, in any
// bucket, and names neither of the actions a write's ACL and tag headers need.
const mayWrite = `{"Effect": "Allow", "Principal": "*", "Action": ["s3:PutObject", "s3:GetObject"], "Resource": "arn:aws:s3:::*"}`

// oneTag is a PutObjectTagging body.
const oneTag = `<Tagging><TagSet><Tag><Key>k</Key><Value>v</Value></Tag></TagSet></Tagging>`

// completeOne completes an upload of one part holding "x".
var completeOne = func() string {
	sum := md5.Sum([]byte("x"))
	return "<CompleteMultipartUpload><Part><PartNumber>1</PartNumber><ETag>" + hex.EncodeToString(sum[:]) + "</ETag></Part></CompleteMultipartUpload>"
}()
