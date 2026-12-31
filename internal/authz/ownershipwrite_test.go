//go:build integration

package authz_test

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jhoblitt/rgw-go/internal/acl"
	"github.com/jhoblitt/rgw-go/internal/denc"
	"github.com/jhoblitt/rgw-go/internal/meta"
	"github.com/jhoblitt/rgw-go/internal/op"
	"github.com/jhoblitt/rgw-go/internal/s3"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephtest"
)

// aclAnswer is what a write naming an ACL gets when writer sends it into a
// bucket of owner's: the ACL its object stores, or the S3 error code that
// refuses it.
type aclAnswer func(writer, owner meta.Owner) (acl.Policy, string)

func answers(code string) aclAnswer {
	return func(meta.Owner, meta.Owner) (acl.Policy, string) { return acl.Policy{}, code }
}

// ownersAlone stores the private ACL of the bucket's owner.
func ownersAlone(_, owner meta.Owner) (acl.Policy, string) { return ownerACL(owner), "" }

// writersOwn stores the writer's private ACL and grants.
func writersOwn(grants ...acl.Grant) aclAnswer {
	return func(writer, _ meta.Owner) (acl.Policy, string) { return withGrants(ownerACL(writer), grants...), "" }
}

// writersShared stores the writer's private ACL and perm for the bucket's
// owner, whose own object needs no second grant.
func writersShared(perm acl.Permission) aclAnswer {
	return func(writer, owner meta.Owner) (acl.Policy, string) {
		if writer.String() == owner.String() {
			return ownerACL(writer), ""
		}
		return withGrant(ownerACL(writer), userGrant(owner.String(), perm)), ""
	}
}

// writersGrants stores an ACL of the writer's that holds grants alone.
func writersGrants(grants ...acl.Grant) aclAnswer {
	return func(writer, _ meta.Owner) (acl.Policy, string) {
		return withGrants(acl.Policy{Owner: ownerACL(writer).Owner}, grants...), ""
	}
}

func withGrants(p acl.Policy, grants ...acl.Grant) acl.Policy {
	for _, g := range grants {
		p.ACL.AddGrant(g)
	}
	return p
}

const (
	// notSupported is ERR_ACLS_NOT_SUPPORTED's code, and disabledMessage the
	// message create_canned_acl sets with it
	// (https://github.com/ceph/ceph/blob/v21.1.2/src/rgw/rgw_acl_s3.cc#L692-L697 at v21.1.2).
	notSupported    = "AccessControlListNotSupported"
	disabledMessage = "Cannot set ACLs when ObjectOwnership is BucketOwnerEnforced."

	ownerFull = "bucket-owner-full-control"
)

// newObject is an object a write makes, and its bucket.
type newObject struct{ bucket, key string }

func (o newObject) path() string { return "/" + o.bucket + "/" + o.key }

// aclWrite is a request that gives a new object its ACL: send makes o with
// the headers hdr, and answers what the request that carries them got.
type aclWrite struct {
	name string
	send func(ctx context.Context, h *s3.Handler, o newObject, hdr ...string) *httptest.ResponseRecorder
}

// newIn is the object w makes in bucket, which no other write there makes.
func (w aclWrite) newIn(bucket string) newObject { return newObject{bucket, "new" + w.name} }

// startUpload begins an upload of o, and is its id, empty when it is refused.
func startUpload(ctx context.Context, h *s3.Handler, o newObject, hdr ...string) (string, *httptest.ResponseRecorder) {
	rec := serveRec(ctx, h, http.MethodPost, o.path()+"?uploads", "", hdr...)
	_, after, _ := strings.Cut(rec.Body.String(), "<UploadId>")
	id, _, _ := strings.Cut(after, "</UploadId>")
	return id, rec
}

// finishUpload gives o's upload its one part and completes it, and is the
// completed object's version, empty in a bucket without versioning.
func finishUpload(ctx context.Context, h *s3.Handler, o newObject, id string) string {
	GinkgoHelper()
	rec := serveRec(ctx, h, http.MethodPut, o.path()+"?partNumber=1&uploadId="+id, "x")
	Expect(rec.Code).To(Equal(http.StatusOK), rec.Body.String())
	rec = serveRec(ctx, h, http.MethodPost, o.path()+"?uploadId="+id, completeOne)
	Expect(rec.Code).To(Equal(http.StatusOK), rec.Body.String())
	return headerAsSent(rec, "x-amz-version-id")
}

// headerAsSent is the header name spelled as radosgw spells it, which
// Header.Get, looking for the canonical form, misses.
func headerAsSent(rec *httptest.ResponseRecorder, name string) string {
	return strings.Join(rec.Header()[name], ",")
}

// everyone is public-read's grant.
var everyone = groupGrant(acl.GroupAllUsers, acl.PermRead)

var aclWrites = []aclWrite{
	{"PutObject", func(ctx context.Context, h *s3.Handler, o newObject, hdr ...string) *httptest.ResponseRecorder {
		return serveRec(ctx, h, http.MethodPut, o.path(), "x", hdr...)
	}},
	{"CopyObject", func(ctx context.Context, h *s3.Handler, o newObject, hdr ...string) *httptest.ResponseRecorder {
		return serveRec(ctx, h, http.MethodPut, o.path(), "", append([]string{"X-Amz-Copy-Source", "/bobbkt/o"}, hdr...)...)
	}},
	{"CreateMultipartUpload", func(ctx context.Context, h *s3.Handler, o newObject, hdr ...string) *httptest.ResponseRecorder {
		id, rec := startUpload(ctx, h, o, hdr...)
		if rec.Code == http.StatusOK {
			finishUpload(ctx, h, o, id)
		}
		return rec
	}},
}

// forEach runs check for each of cases, side by side.
func forEach[T any](f *fixture, cases []T, check func(c T)) {
	GinkgoHelper()
	var steps []func()
	for _, c := range cases {
		steps = append(steps, func() { check(c) })
	}
	f.atOnce(steps...)
}

var _ = Describe("the ACL a write stores under a bucket's object ownership", cephtest.CheckCluster, func() {
	alices := func() acl.Policy { return ownerACL(userOwner("", "alice")) }
	admin := func() op.Identity { return adminOf(userIdentity("", "admin")) }
	system := func() op.Identity {
		i := adminOf(userIdentity("", "system"))
		i.System = true
		return i
	}
	for _, rel := range []struct {
		name    string
		release denc.Release
	}{{"Squid", denc.Squid}, {"Tentacle", denc.Tentacle}} {
		Describe("on "+rel.name, cephtest.On(rel.release), func() {
			var (
				f       *fixture
				buckets atomic.Int64
			)
			// Everyone reads bob's bucket, a copy's source.
			BeforeEach(func(ctx SpecContext) {
				f = newOwnershipFixture(ctx, rel.release)
				f.setPolicy("bobbkt", doc(stmt("Allow", `"*"`, "s3:GetObject", "arn:aws:s3:::bobbkt/*", "")))
			})
			as := func(id op.Identity) *s3.Handler {
				return writeHandler(f, func() *op.AuthResult { return &op.AuthResult{Identity: id} })
			}
			// open has a policy give everyone allow's actions in bucket, and sets
			// its ownership to o.
			open := func(bucket string, o storedOwnership, allow string) {
				GinkgoHelper()
				f.setPolicy(bucket, doc(stmt("Allow", `"*"`, allow, "arn:aws:s3:::"+bucket+"/*", "")))
				f.setOwnership(bucket, o)
			}
			// fresh is a new bucket of alice's under o, which a policy opens to
			// allow's actions for everyone.
			fresh := func(o storedOwnership, allow string) string {
				GinkgoHelper()
				bucket := fmt.Sprintf("shared%d", buckets.Add(1))
				f.addSharedBucket(bucket)
				open(bucket, o, allow)
				return bucket
			}
			decode := func(b []byte) acl.Policy {
				GinkgoHelper()
				d := denc.NewDecoder(b)
				p := acl.DecodePolicy(d)
				Expect(d.Err()).NotTo(HaveOccurred())
				return p
			}
			// expectStoredAt checks the version of o, "" for its plain one,
			// carries want, and that a listing names want's owner.
			expectStoredAt := func(ctx context.Context, o newObject, version string, want acl.Policy, what string) {
				GinkgoHelper()
				st, err := f.store.StatObject(ctx, f.record("", o.bucket), meta.ObjKey{Name: o.key, Instance: version})
				Expect(err).NotTo(HaveOccurred(), what)
				Expect(st.Exists).To(BeTrue(), what)
				Expect(decode(st.Attrs[meta.AttrACL])).To(Equal(decode(aclAttr(want))), what)
				Expect(serveRec(ctx, as(admin()), http.MethodGet, "/"+o.bucket+"?prefix="+o.key, "").Body.String()).
					To(ContainSubstring("<Owner><ID>"+want.Owner.ID.String()+"</ID><DisplayName>"+want.Owner.DisplayName+"</DisplayName></Owner>"), what)
			}
			expectStored := func(ctx context.Context, o newObject, want acl.Policy, what string) {
				GinkgoHelper()
				expectStoredAt(ctx, o, "", want, what)
			}
			expectRefused := func(rec *httptest.ResponseRecorder, o newObject, status int, code, what string) {
				GinkgoHelper()
				Expect(rec.Code).To(Equal(status), what)
				Expect(rec.Body.String()).To(ContainSubstring("<Code>"+code+"</Code>"), what)
				if code == notSupported {
					Expect(rec.Body.String()).To(ContainSubstring("<Message>"+disabledMessage+"</Message>"), what)
				}
				Expect(f.state(f.record("", o.bucket), o.key).Exists).To(BeFalse(), what)
			}

			DescribeTable("for an object sent",
				func(ctx SpecContext, hdr []string, enforced, preferred, writer aclAnswer) {
					type writes struct {
						name string
						id   func() op.Identity
					}
					type target struct {
						owner meta.Owner
						by    []writes
					}
					forEach(f, []target{
						{userOwner("", "alice"), []writes{
							{"bob's in alice's bucket", bob},
							{"alice's in her own", alice},
							{"an admin's in alice's", admin},
							{"a system user's in alice's", system},
						}},
						{meta.AccountOwner(ownAcct), []writes{{"bob's in an account's", bob}}},
					}, func(to target) {
						forEach(f, storedOwnerships, func(o storedOwnership) {
							want := writer
							switch {
							case o.enforced:
								want = enforced
							case o.name == "BucketOwnerPreferred":
								want = preferred
							}
							bucket := fmt.Sprintf("owned%d", buckets.Add(1))
							f.bucket(bucket, to.owner, aclAttr(ownerACL(to.owner)))
							open(bucket, o, "s3:*")
							forEach(f, to.by, func(by writes) {
								id := by.id()
								policy, code := want(id.Owner, to.owner)
								forEach(f, aclWrites, func(w aclWrite) {
									made := newObject{bucket, w.name + "-by-" + id.User.UserID.ID}
									what := w.name + ", " + by.name + " under " + o.name
									rec := w.send(ctx, as(id), made, hdr...)
									if code != "" {
										expectRefused(rec, made, http.StatusBadRequest, code, what)
										return
									}
									Expect(rec.Code).To(Equal(http.StatusOK), what)
									expectStored(ctx, made, policy, what)
								})
							})
						})
					})
				},
				Entry("without an ACL", nil, aclAnswer(ownersAlone), writersOwn(), writersOwn()),
				Entry("with an empty canned ACL", []string{"X-Amz-Acl", ""}, aclAnswer(ownersAlone), writersOwn(), writersOwn()),
				Entry("with bucket-owner-full-control", []string{"X-Amz-Acl", ownerFull},
					aclAnswer(ownersAlone), aclAnswer(ownersAlone), writersShared(acl.PermFullControl)),
				Entry("with private", []string{"X-Amz-Acl", "private"}, answers(notSupported), writersOwn(), writersOwn()),
				Entry("with public-read", []string{"X-Amz-Acl", "public-read"},
					answers(notSupported), writersOwn(everyone), writersOwn(everyone)),
				Entry("with public-read-write", []string{"X-Amz-Acl", "public-read-write"}, answers(notSupported),
					writersOwn(everyone, groupGrant(acl.GroupAllUsers, acl.PermWrite)),
					writersOwn(everyone, groupGrant(acl.GroupAllUsers, acl.PermWrite))),
				Entry("with authenticated-read", []string{"X-Amz-Acl", "authenticated-read"}, answers(notSupported),
					writersOwn(groupGrant(acl.GroupAuthenticatedUsers, acl.PermRead)),
					writersOwn(groupGrant(acl.GroupAuthenticatedUsers, acl.PermRead))),
				Entry("with bucket-owner-read", []string{"X-Amz-Acl", "bucket-owner-read"},
					answers(notSupported), writersShared(acl.PermRead), writersShared(acl.PermRead)),
				Entry("with a canned ACL no release knows", []string{"X-Amz-Acl", "nope"},
					answers(notSupported), answers("InvalidArgument"), answers("InvalidArgument")),
				Entry("with bucket-owner-full-control in another case", []string{"X-Amz-Acl", "Bucket-Owner-Full-Control"},
					answers(notSupported), answers("InvalidArgument"), answers("InvalidArgument")),
				Entry("with a grant header", []string{"X-Amz-Grant-Read", `id="alice"`}, answers(notSupported),
					writersGrants(userGrant("alice", acl.PermRead)), writersGrants(userGrant("alice", acl.PermRead))),
				Entry("with a grant header giving alice full control", []string{"X-Amz-Grant-Full-Control", `id="alice"`}, answers(notSupported),
					writersGrants(userGrant("alice", acl.PermFullControl)), writersGrants(userGrant("alice", acl.PermFullControl))),
				Entry("with an empty grant header", []string{"X-Amz-Grant-Read", ""}, answers(notSupported), writersGrants(), writersGrants()),
				Entry("with a grant header naming nobody", []string{"X-Amz-Grant-Read", "junk"},
					answers(notSupported), answers("InvalidArgument"), answers("InvalidArgument")),
				Entry("with a grant header beside bucket-owner-full-control", []string{"X-Amz-Grant-Read", `id="alice"`, "X-Amz-Acl", ownerFull},
					answers("InvalidRequest"), answers("InvalidRequest"), answers("InvalidRequest")),
			)

			It("gives an anonymous writer's object to the bucket's owner, and the writer nothing where the bucket's owner owns it", func(ctx SpecContext) {
				writers := withGrant(acl.Policy{Owner: alices().Owner}, acl.Grant{Type: acl.GranteeCanonUser, ID: meta.ParseOwner("anonymous"), Permission: acl.PermFullControl})
				shared := withGrant(withGrant(acl.Policy{Owner: alices().Owner}, acl.Grant{Type: acl.GranteeCanonUser, ID: meta.ParseOwner("anonymous"), Permission: acl.PermFullControl}),
					userGrant("alice", acl.PermFullControl))
				forEach(f, storedOwnerships, func(o storedOwnership) {
					plain, full := writers, shared
					switch {
					case o.enforced:
						plain, full = alices(), alices()
					case o.name == "BucketOwnerPreferred":
						full = alices()
					}
					for _, c := range []struct {
						canned string
						want   acl.Policy
					}{{"", plain}, {ownerFull, full}} {
						bucket := fresh(o, "s3:*")
						forEach(f, aclWrites, func(w aclWrite) {
							made := w.newIn(bucket)
							Expect(w.send(ctx, as(anon()), made, "X-Amz-Acl", c.canned).Code).To(Equal(http.StatusOK))
							expectStored(ctx, made, c.want, w.name+" with "+c.canned+" under "+o.name)
						})
					}
				})
			})

			It("gives an object to the owner the bucket's ACL names, not its instance record's", func(ctx SpecContext) {
				carols := ownerACL(userOwner("", "carol"))
				type sent struct {
					o      storedOwnership
					canned string
				}
				forEach(f, []sent{{enforcedOwnership, ""}, {enforcedOwnership, ownerFull}, {storedOwnerships[1], ownerFull}}, func(c sent) {
					bucket := fresh(c.o, "s3:*")
					f.setAttr("", bucket, meta.AttrACL, aclAttr(carols))
					forEach(f, aclWrites, func(w aclWrite) {
						made := w.newIn(bucket)
						what := w.name + " with " + c.canned + " under " + c.o.name
						Expect(w.send(ctx, as(bob()), made, "X-Amz-Acl", c.canned).Code).To(Equal(http.StatusOK), what)
						stored := decode(f.state(f.record("", bucket), made.key).Attrs[meta.AttrACL])
						Expect(stored).To(Equal(decode(aclAttr(carols))), what)
					})
				})
			})

			It("leaves the writer no right to an object the bucket's owner owns, once ACLs decide again", func(ctx SpecContext) {
				type written struct {
					o      storedOwnership
					canned string
					bobs   int
				}
				forEach(f, []written{
					{enforcedOwnership, "", http.StatusForbidden},
					{enforcedOwnership, ownerFull, http.StatusForbidden},
					{storedOwnerships[1], ownerFull, http.StatusForbidden},
					{storedOwnerships[1], "", http.StatusOK},
					{storedOwnerships[2], ownerFull, http.StatusOK},
				}, func(c written) {
					bucket := fresh(c.o, "s3:*")
					forEach(f, aclWrites, func(w aclWrite) {
						Expect(w.send(ctx, as(bob()), w.newIn(bucket), "X-Amz-Acl", c.canned).Code).To(Equal(http.StatusOK), "%s with %s under %s", w.name, c.canned, c.o.name)
					})
					f.setOwnership(bucket, storedOwnerships[2])
					f.setPolicy(bucket, doc(stmt("Allow", `"*"`, "s3:ListBucket", "arn:aws:s3:::"+bucket, "")))
					forEach(f, aclWrites, func(w aclWrite) {
						what := w.name + " with " + c.canned + " under " + c.o.name
						Expect(serveRec(ctx, as(bob()), http.MethodGet, w.newIn(bucket).path(), "").Code).To(Equal(c.bobs), "bob, %s", what)
						if c.canned == ownerFull || c.o.enforced {
							Expect(serveRec(ctx, as(alice()), http.MethodGet, w.newIn(bucket).path(), "").Code).To(Equal(http.StatusOK), "alice, %s", what)
						}
					})
				})
			})

			DescribeTable("completes an upload begun before BucketOwnerEnforced into the bucket owner's object, and any other with the ACL it was begun with",
				func(ctx SpecContext, by func() op.Identity, versioned bool) {
					id := by()
					forEach(f, storedOwnerships, func(begun storedOwnership) {
						bucket := fresh(begun, "s3:*")
						haveVersion := BeEmpty()
						if versioned {
							haveVersion = Not(BeEmpty())
							f.update("", bucket, func(i *meta.BucketInfo) { i.Flags |= meta.BucketVersioned })
							f.setOwnership(bucket, begun)
						}
						uploads := make([]string, len(storedOwnerships))
						made := func(i int) newObject { return newObject{bucket, fmt.Sprintf("new%d", i)} }
						hdr := []string{"X-Amz-Acl", "public-read"}
						if begun.enforced {
							hdr = nil
						}
						for i := range uploads {
							var rec *httptest.ResponseRecorder
							uploads[i], rec = startUpload(ctx, as(id), made(i), hdr...)
							Expect(rec.Code).To(Equal(http.StatusOK), "begun under %s", begun.name)
						}
						for i, done := range storedOwnerships {
							what := "begun under " + begun.name + ", completed under " + done.name
							want := publicRead(id.Owner)
							if begun.enforced || done.enforced {
								want = alices()
							}
							f.setOwnershipTo(bucket, done)
							version := finishUpload(ctx, as(id), made(i), uploads[i])
							Expect(version).To(haveVersion, what)
							expectStoredAt(ctx, made(i), version, want, what)
						}
					})
				},
				Entry("another user's", bob, false),
				Entry("another user's, versioned", bob, true),
				Entry("the bucket owner's", alice, false),
				Entry("the bucket owner's, versioned", alice, true),
			)

			It("names the upload's owner in ListParts, and in ListMultipartUploads its initiator as the owner too", func(ctx SpecContext) {
				forEach(f, storedOwnerships, func(o storedOwnership) {
					for _, canned := range []string{"", ownerFull} {
						want := "bob"
						if o.enforced || o.name == "BucketOwnerPreferred" && canned == ownerFull {
							want = "alice"
						}
						made := newObject{fresh(o, "s3:*"), "new"}
						upload, _ := startUpload(ctx, as(bob()), made, "X-Amz-Acl", canned)
						Expect(serveRec(ctx, as(bob()), http.MethodGet, made.path()+"?uploadId="+upload, "").Body.String()).
							To(ContainSubstring("<Owner><ID>"+want+"</ID>"), "%q under %s", canned, o.name)
						Expect(serveRec(ctx, as(alice()), http.MethodGet, "/"+made.bucket+"?uploads", "").Body.String()).
							To(ContainSubstring("<Initiator><ID>bob</ID><DisplayName>bob</DisplayName></Initiator>"+
								"<Owner><ID>bob</ID><DisplayName>bob</DisplayName></Owner>"), "%q under %s", canned, o.name)
					}
				})
			})

			It("refuses a requester before it judges the ACL", func(ctx SpecContext) {
				denied, puts, gets := fresh(enforcedOwnership, "s3:PutObject"), fresh(enforcedOwnership, "s3:PutObject"), fresh(enforcedOwnership, "s3:GetObject")
				f.setPolicy(denied, doc(stmt("Allow", `"*"`, "s3:PutObject", "arn:aws:s3:::"+denied+"/*", ""),
					stmt("Deny", `"*"`, "s3:PutObjectAcl", "arn:aws:s3:::"+denied+"/*", "")))
				forEach(f, aclWrites, func(w aclWrite) {
					send := func(bucket string, status int, code, what string, hdr ...string) {
						GinkgoHelper()
						expectRefused(w.send(ctx, as(bob()), w.newIn(bucket), hdr...), w.newIn(bucket), status, code, w.name+what)
					}
					send(denied, http.StatusForbidden, "AccessDenied", " denied s3:PutObjectAcl", "X-Amz-Acl", "public-read")
					send(denied, http.StatusForbidden, "AccessDenied", " denied s3:PutObjectAcl", "X-Amz-Grant-Read", `id="alice"`)
					send(puts, http.StatusBadRequest, notSupported, " with s3:PutObject alone", "X-Amz-Acl", "public-read")
					send(puts, http.StatusBadRequest, notSupported, " with s3:PutObject alone", "X-Amz-Grant-Read", `id="alice"`)
					Expect(w.send(ctx, as(bob()), w.newIn(puts), "X-Amz-Acl", ownerFull).Code).To(Equal(http.StatusOK), "%s with s3:PutObject alone", w.name)
					send(gets, http.StatusForbidden, "AccessDenied", " without s3:PutObject", "X-Amz-Acl", "private")
				})
			})

			It("answers a public ACL under a block of public ACLs as v21 orders the two", func(ctx SpecContext) {
				bucket := fresh(enforcedOwnership, "s3:*")
				f.setAttr("", bucket, op.AttrPublicAccess, pabAttr(acl.PublicAccessBlock{BlockPublicACLs: true}))
				forEach(f, aclWrites, func(w aclWrite) {
					status, code := http.StatusBadRequest, notSupported
					if w.name == "PutObject" {
						status, code = http.StatusForbidden, "AccessDenied"
					}
					made := w.newIn(bucket)
					expectRefused(w.send(ctx, as(bob()), made, "X-Amz-Acl", "public-read"), made, status, code, w.name)
					expectRefused(w.send(ctx, as(bob()), made, "X-Amz-Grant-Read", `uri="http://acs.amazonaws.com/groups/global/AllUsers"`),
						made, http.StatusBadRequest, notSupported, w.name+" with a grant header")
					Expect(w.send(ctx, as(bob()), made, "X-Amz-Acl", ownerFull).Code).To(Equal(http.StatusOK), w.name)
				})
			})

			It("gives an object another account's user writes to the bucket's account under BucketOwnerEnforced", func(ctx SpecContext) {
				f.underEach(func(o storedOwnership, bucket string) {
					f.addAccountBucket(bucket)
					f.setPolicy(bucket, doc(stmt("Allow", awsPrincipal("arn:aws:iam::"+otherAcct+":root"), "s3:*", "arn:aws:s3:::"+bucket+"/*", "")))
					f.setOwnership(bucket, o)
					id := withUserPolicy(accountIdentity(otherAcct, "u2", meta.IdentityRGW), doc(stmt("Allow", "", "s3:*", "*", "")))
					Expect(serveRec(ctx, as(id), http.MethodPut, "/"+bucket+"/new", "x").Code).To(Equal(http.StatusOK), o.name)
					want := otherAcct
					if o.enforced {
						want = ownAcct
					}
					p := decode(f.state(f.record("", bucket), "new").Attrs[meta.AttrACL])
					Expect(p.Owner.ID.String()).To(Equal(want), o.name)
					Expect(p.ACL.Grants).To(HaveLen(1), o.name)
					Expect(p.ACL.Grants[0].Grant.ID.String()).To(Equal(want), o.name)
				})
			})

			It("keeps the owner of an object whose ACL PutObjectAcl sets to bucket-owner-full-control", func(ctx SpecContext) {
				forEach(f, storedOwnerships, func(o storedOwnership) {
					if o.enforced {
						return
					}
					made := newObject{fresh(o, "s3:*"), "new"}
					Expect(serveRec(ctx, as(bob()), http.MethodPut, made.path(), "x").Code).To(Equal(http.StatusOK), o.name)
					Expect(serveRec(ctx, as(bob()), http.MethodPut, made.path()+"?acl", "", "X-Amz-Acl", ownerFull, "Content-Length", "0").Code).
						To(Equal(http.StatusOK), o.name)
					expectStored(ctx, made, withGrant(ownerACL(userOwner("", "bob")), userGrant("alice", acl.PermFullControl)), o.name)
				})
			})
		})
	}
})

// setOwnershipTo is setOwnership for a bucket that may hold another setting,
// which a nil attr removes.
func (f *fixture) setOwnershipTo(bucket string, o storedOwnership) {
	GinkgoHelper()
	if o.attr != nil {
		f.setOwnership(bucket, o)
		return
	}
	rec := f.record("", bucket)
	Expect(f.store.PutBucketAttrs(f.ctx, rec, nil, []string{acl.AttrOwnershipControls})).To(Succeed())
}
