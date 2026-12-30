//go:build integration

package authz_test

import (
	"crypto/md5"
	"encoding/hex"
	"fmt"
	"maps"
	"math/rand/v2"
	"net/http"
	"net/url"
	"slices"
	"strings"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/onsi/gomega/types"

	"github.com/jhoblitt/rgw-go/internal/acl"
	"github.com/jhoblitt/rgw-go/internal/denc"
	"github.com/jhoblitt/rgw-go/internal/meta"
	"github.com/jhoblitt/rgw-go/internal/op"
	"github.com/jhoblitt/rgw-go/internal/policy"
	"github.com/jhoblitt/rgw-go/internal/tags"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephtap"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephtest"
)

// tagUploadSteps are a multipart upload's two checks of s3:PutObject that name
// no part, by the query strings that make a POST each.
var tagUploadSteps = map[string]string{"CreateMultipartUpload": "uploads", "CompleteMultipartUpload": "uploadId"}

// tagUploadActions are the actions CreateMultipartUpload is authorized for:
// s3:PutObject, and those its ACL and tag headers need.
var tagUploadActions = []policy.Action{policy.S3PutObject, policy.S3PutObjectAcl, policy.S3PutObjectTagging}

// tagRows are a bucket and a key in it: k is 9, 1 or absent in each.
var tagRows = []struct{ bucket, key string }{
	{"nine", "bare"}, {"nine", "none"}, {"plain", "nine"}, {"nine", "nine"}, {"nine", "one"}, {"one", "nine"}, {"plain", "none"},
}

// tagRowBuckets are the tags of tagRows' buckets, and tagRowObjects those of
// their objects, which lack a key the bucket has.
var (
	tagRowBuckets = map[string][]string{"nine": {"k", "9", "j", "9", "who", "alice"}, "one": {"k", "1", "j", "9"}, "plain": nil}
	tagRowObjects = map[string][]string{"nine": {"k", "9"}, "one": {"k", "1", "j", "1", "who", "bob"}, "bare": nil}
)

// tagConditions are conditions on the tag k, whose values are 9 and 1, of
// every string operator, a typed one and Null, each in its forms, and those of
// a value that is another tag.
func tagConditions() []string {
	on := func(operator, value string) string {
		return `{"` + operator + `": {"s3:ResourceTag/k": ` + value + `}}`
	}
	var cs []string
	for _, o := range []string{"StringEquals", "StringEqualsIgnoreCase", "StringLike"} {
		negated := strings.Replace(o, "String", "StringNot", 1)
		for _, name := range []string{o, negated, "ForAnyValue:" + o, "ForAllValues:" + o} {
			cs = append(cs, on(name, `"9"`), on(name, `["9", "7"]`), on(name+"IfExists", `"9"`))
		}
	}
	for _, o := range []string{"NumericEquals", "NumericNotEquals", "NumericLessThan", "NumericGreaterThan"} {
		cs = append(cs, on(o, `"5"`), on(o, `"9"`), on(o+"IfExists", `"5"`))
	}
	for _, o := range []string{"StringEquals", "StringNotEquals", "StringLike", "ForAllValues:StringEquals"} {
		cs = append(cs, on(o, `"${s3:ResourceTag/j}"`), `{"`+o+`": {"aws:username": "${s3:ResourceTag/who}"}}`)
	}
	return append(cs, on("Null", `"true"`), on("Null", `"false"`))
}

var _ = Describe("a multipart upload under a policy on s3:ResourceTag", cephtest.CheckCluster, func() {
	for _, rel := range []denc.Release{denc.Squid, denc.Tentacle} {
		Context("on "+rel.String(), cephtest.On(rel), func() {
			var f *fixture
			BeforeEach(func(ctx SpecContext) { f = newSiteFixture(ctx, rel) })

			// tagged adds alice's bucket with the tags kv.
			tagged := func(bucket string, kv ...string) {
				GinkgoHelper()
				f.bucket(bucket, userOwner("", "alice"), aclAttr(ownerACL(userOwner("", "alice"))))
				if kv != nil {
					f.setAttr("", bucket, tags.Attr, encodeTags(kv...))
				}
			}
			objectTagged := func(bucket, key string, kv ...string) {
				GinkgoHelper()
				var b []byte
				if kv != nil {
					b = encodeTags(kv...)
				}
				f.object(bucket, key, aclAttr(ownerACL(userOwner("", "alice"))), b)
			}
			// versioned adds alice's versioned bucket without tags, and to it each
			// of keys with two versions: v1, whose tag k is 1, and v2, the current
			// one, whose tag k is 9.
			versioned := func(bucket string, keys ...string) {
				GinkgoHelper()
				tagged(bucket)
				f.update("", bucket, func(i *meta.BucketInfo) { i.Flags |= meta.BucketVersioned })
				for _, key := range keys {
					for _, v := range []struct{ id, value string }{{"v1", "1"}, {"v2", "9"}} {
						f.site().AddObject(f.record("", bucket), meta.ObjKey{Name: key, Instance: v.id}, "x", op.PutParams{Attrs: map[string][]byte{
							meta.AttrACL: aclAttr(ownerACL(userOwner("", "alice"))), tags.Attr: encodeTags("k", v.value),
						}})
					}
				}
			}
			// under is rec with statement as its policy.
			under := func(rec *op.BucketRecord, statement string) *op.BucketRecord {
				r := *rec
				r.Attrs = maps.Clone(rec.Attrs)
				r.Attrs[op.AttrIAMPolicy] = []byte(doc(statement))
				return &r
			}
			// judge is the check of a that a request by who for key in rec's bucket
			// makes.
			judge := func(ctx SpecContext, who op.Identity, rec *op.BucketRecord, key, method, query string, a policy.Action, st *op.ObjectState) error {
				GinkgoHelper()
				q, err := url.ParseQuery(query)
				Expect(err).NotTo(HaveOccurred())
				return f.eval.VerifyBucket(ctx, &op.Request{
					Method: method, Header: http.Header{}, Query: q, RemoteAddr: "10.9.9.9:1",
					Bucket: rec.Info.Bucket.Name, Object: meta.ObjKey{Name: key}, Identity: who, Env: f.env,
					BucketRec: rec, ObjState: st,
				}, a, acl.PermWrite)
			}
			upload := func(ctx SpecContext, who op.Identity, rec *op.BucketRecord, key, step string, a policy.Action) error {
				GinkgoHelper()
				return judge(ctx, who, rec, key, http.MethodPost, tagUploadSteps[step], a, nil)
			}

			Describe("and a bucket and an object that hold it or not", func() {
				var records map[string]*op.BucketRecord
				BeforeEach(func() {
					records = map[string]*op.BucketRecord{}
					var steps []func()
					for bucket, kv := range tagRowBuckets {
						steps = append(steps, func() {
							tagged(bucket, kv...)
							for key, kv := range tagRowObjects {
								objectTagged(bucket, key, kv...)
							}
						})
					}
					f.atOnce(steps...)
					for bucket := range tagRowBuckets {
						records[bucket] = f.record("", bucket)
					}
				})

				DescribeTable("refuses under a Deny of alice's own upload what the bucket's tags refuse or the object's do",
					func(ctx SpecContext, condition string, refused ...int) {
						for i, r := range tagRows {
							want := Succeed()
							if slices.Contains(refused, i) {
								want = MatchError(op.ErrAccessDenied)
							}
							for _, a := range tagUploadActions {
								rec := under(records[r.bucket], stmt("Deny", `"*"`, a.String(), "*", condition))
								for step := range tagUploadSteps {
									Expect(upload(ctx, alice(), rec, r.key, step, a)).To(want, "%s of %s, bucket %s, object %s", step, a, r.bucket, r.key)
								}
							}
						}
					},
					Entry("of a value", `{"StringEquals": {"s3:ResourceTag/k": "9"}}`, 0, 1, 2, 3, 4, 5),
					Entry("of any other value", `{"StringNotEquals": {"s3:ResourceTag/k": "9"}}`, 2, 4, 5, 6),
					Entry("of the key's absence, which the bucket alone decides where the object lacks it", `{"Null": {"s3:ResourceTag/k": "true"}}`, 2, 6),
					Entry("of every value being one", `{"ForAllValues:StringEquals": {"s3:ResourceTag/k": "9"}}`, 0, 1, 2, 3, 4, 5, 6),
					Entry("of every value being the other", `{"ForAllValues:StringEquals": {"s3:ResourceTag/k": "1"}}`, 2, 4, 5, 6),
					Entry("of a number", `{"NumericGreaterThan": {"s3:ResourceTag/k": "5"}}`, 0, 1, 2, 3, 4, 5),
				)

				DescribeTable("grants bob under an Allow what the bucket's tags grant, and nothing the object's do",
					func(ctx SpecContext, condition string, granted ...int) {
						for i, r := range tagRows {
							want := MatchError(op.ErrAccessDenied)
							if slices.Contains(granted, i) {
								want = Succeed()
							}
							for _, a := range tagUploadActions {
								statement := stmt("Allow", awsPrincipal("arn:aws:iam:::user/bob"), a.String(), "*", condition)
								for step := range tagUploadSteps {
									Expect(upload(ctx, bob(), under(records[r.bucket], statement), r.key, step, a)).To(want, "%s of %s, bucket %s, object %s", step, a, r.bucket, r.key)
								}
							}
						}
					},
					Entry("of a value", `{"StringEquals": {"s3:ResourceTag/k": "9"}}`, 0, 1, 3, 4),
					Entry("of any other value", `{"StringNotEquals": {"s3:ResourceTag/k": "9"}}`, 5),
					Entry("of the key's absence", `{"Null": {"s3:ResourceTag/k": "true"}}`, 2, 6),
					Entry("of every value being one", `{"ForAllValues:StringEquals": {"s3:ResourceTag/k": "9"}}`, 0, 1, 2, 3, 4, 6),
				)

				// The answers are a PutObject's of the same policy, in the bucket
				// as it is and in one that holds the object's tags too.
				for _, effect := range []string{"Deny", "Allow"} {
					It("answers for each condition operator as a PutObject to the bucket does, and refuses what one to the object's tags is refused, under an "+effect, func(ctx SpecContext) {
						who := map[string]op.Identity{"Deny": alice(), "Allow": bob()}[effect]
						for _, condition := range tagConditions() {
							for _, r := range tagRows {
								for _, a := range tagUploadActions {
									put := func(rec *op.BucketRecord) error {
										return judge(ctx, who, under(rec, stmt(effect, `"*"`, a.String(), "*", condition)), r.key, http.MethodPut, "", a, nil)
									}
									want := put(records[r.bucket])
									if effect == "Deny" && want == nil && tagRowObjects[r.key] != nil {
										both := under(records[r.bucket], "")
										both.Attrs[tags.Attr] = encodeTags(overlaid(tagRowObjects[r.key], tagRowBuckets[r.bucket])...)
										want = put(both)
									}
									for step := range tagUploadSteps {
										got := upload(ctx, who, under(records[r.bucket], stmt(effect, `"*"`, a.String(), "*", condition)), r.key, step, a)
										Expect(got == nil).To(Equal(want == nil), "%s of %s under %s, bucket %s, object %s: %v", step, a, condition, r.bucket, r.key, got)
									}
								}
							}
						}
					})
				}
			})

			It("refuses, whatever its statements, what a PutObject or the object's tags alone are refused, and grants what a PutObject is granted", func(ctx SpecContext) {
				tagged("drawn")
				stored := f.record("", "drawn")
				rng := rand.New(rand.NewPCG(uint64(GinkgoRandomSeed()), uint64(GinkgoParallelProcess())))
				pick := func(of ...string) string { return of[rng.IntN(len(of))] }
				drawnSet := func() []string {
					var kv []string
					for _, key := range []string{"k", "K", "j"} {
						if rng.IntN(2) == 0 {
							kv = append(kv, key, pick("9", "1"))
						}
					}
					return kv
				}
				drawnConditions := func() string {
					byOperator := map[string]string{}
					for range 1 + rng.IntN(3) {
						o := pick("StringEquals", "StringNotEquals", "StringEqualsIgnoreCase", "StringNotEqualsIgnoreCase", "StringLike", "StringNotLike",
							"ForAnyValue:StringEquals", "ForAllValues:StringEquals", "ForAnyValue:StringLike", "ForAllValues:StringLike",
							"NumericEquals", "NumericNotEquals", "NumericLessThan", "Null")
						value := pick(`"9"`, `"1"`, `["9", "1"]`, `["9", "7"]`, `"${s3:ResourceTag/j}"`, `"${s3:ResourceTag/K}"`)
						if o == "Null" {
							value = pick(`"true"`, `"false"`)
						} else {
							o += pick("", "IfExists")
						}
						byOperator[o] = `{"s3:ResourceTag/` + pick("k", "K", "j") + `": ` + value + `}`
					}
					var cs []string
					for _, o := range slices.Sorted(maps.Keys(byOperator)) {
						cs = append(cs, `"`+o+`": `+byOperator[o])
					}
					return "{" + strings.Join(cs, ", ") + "}"
				}
				denied, granted := 0, 0
				for range 3000 {
					bucketSet, objectSet := drawnSet(), drawnSet()
					rec := under(stored, "")
					rec.Attrs[tags.Attr] = encodeTags(bucketSet...)
					object := &op.ObjectState{Bucket: rec, Key: meta.ObjKey{Name: "o"}, Exists: true, Attrs: map[string][]byte{tags.Attr: encodeTags(objectSet...)}}
					merged := &op.ObjectState{Bucket: rec, Key: meta.ObjKey{Name: "o"}, Exists: true, Attrs: map[string][]byte{tags.Attr: encodeTags(overlaid(objectSet, bucketSet)...)}}
					effect, condition, inUser := pick("Deny", "Deny", "Allow"), drawnConditions(), rng.IntN(2) == 0
					step := pick("uploads", "uploadId")
					check := func(method, query string, a policy.Action, st *op.ObjectState) error {
						who, statement := bob(), stmt(effect, `"*"`, a.String(), "*", condition)
						if effect == "Deny" {
							who = alice()
						}
						if !inUser {
							return judge(ctx, who, under(rec, statement), "o", method, query, a, st)
						}
						bare := *rec
						bare.Attrs = maps.Clone(rec.Attrs)
						delete(bare.Attrs, op.AttrIAMPolicy)
						return judge(ctx, withUserPolicy(who, doc(stmt(effect, "", a.String(), "*", condition))), &bare, "o", method, query, a, st)
					}
					got := check(http.MethodPost, step, policy.S3PutObject, object)
					put := check(http.MethodPut, "", policy.S3PutObject, nil)
					drawn := fmt.Sprintf("%s %s, bucket %v, object %v, the user's policy %t", effect, condition, bucketSet, objectSet, inUser)
					if effect == "Allow" {
						Expect(got == nil).To(Equal(put == nil), drawn)
						if got == nil {
							granted++
						}
						continue
					}
					if put != nil {
						Expect(got).To(MatchError(op.ErrAccessDenied), "refused a PutObject: %s", drawn)
					}
					// An abort reads the object's tags alone, as these steps did.
					if check(http.MethodDelete, "uploadId=u", policy.S3AbortMultipartUpload, merged) != nil {
						Expect(got).To(MatchError(op.ErrAccessDenied), "refused by the object's tags: %s", drawn)
						denied++
					}
				}
				Expect(denied).To(BeNumerically(">", 100))
				Expect(granted).To(BeNumerically(">", 100))
			})

			DescribeTable("keeps a Deny that the object's tags alone make hold",
				func(ctx SpecContext, a policy.Action, conditions string, bucketSet, objectSet []string) {
					tagged("deny", bucketSet...)
					objectTagged("deny", "o", objectSet...)
					rec := under(f.record("", "deny"), stmt("Deny", `"*"`, a.String(), "*", conditions))
					Expect(judge(ctx, alice(), rec, "o", http.MethodPut, "", a, nil)).To(Succeed(), "a PutObject")
					for step := range tagUploadSteps {
						Expect(upload(ctx, alice(), rec, "o", step, a)).To(MatchError(op.ErrAccessDenied), step)
					}
				},
				Entry("by two conditions on two of them", policy.S3PutObject,
					`{"StringEquals": {"s3:ResourceTag/k": "9"}, "StringNotEquals": {"s3:ResourceTag/j": "9"}}`, []string{"k", "1", "j", "9"}, []string{"k", "9", "j", "1"}),
				Entry("by one of them and one of the bucket's", policy.S3PutObject,
					`{"StringEquals": {"s3:ResourceTag/k": "9", "s3:ResourceTag/j": "9"}}`, []string{"k", "1", "j", "9"}, []string{"k", "9"}),
				Entry("by one of them and one of the bucket's under a variable", policy.S3PutObject,
					`{"StringEquals": {"s3:ResourceTag/k": "${s3:ResourceTag/j}"}}`, []string{"k", "1", "j", "9"}, []string{"k", "9"}),
				Entry("by two that are equal, whatever the bucket's are", policy.S3PutObject,
					`{"StringEquals": {"s3:ResourceTag/k": "${s3:ResourceTag/j}"}}`, []string{"k", "1", "j", "9"}, []string{"k", "7", "j", "7"}),
				Entry("by the absence of a key they hold in another case, as before", policy.S3PutObject,
					`{"Null": {"s3:ResourceTag/K": "true"}}`, []string{"K", "9"}, []string{"k", "9"}),
				Entry("by a variable they hold in another case than the bucket", policy.S3PutObject,
					`{"StringEquals": {"s3:ResourceTag/j": "${s3:ResourceTag/K}"}, "Null": {"s3:ResourceTag/K": "true"}}`, []string{"K", "9"}, []string{"j", "1", "k", "1"}),
				Entry("by the request's aws:CurrentTime, which is a date", policy.S3PutObject,
					`{"StringLike": {"aws:CurrentTime": "${s3:ResourceTag/k}"}}`, []string{"k", "1"}, []string{"k", "*T*Z"}),
				Entry("beside the absence of an ACL header the request does not send", policy.S3PutObjectAcl,
					`{"StringEquals": {"s3:ResourceTag/k": "9"}, "Null": {"s3:x-amz-acl": "true"}}`, []string{"k", "1"}, []string{"k", "9"}),
			)

			It("does not change the object's s3:ExistingObjectTag, nor what aborts an upload", func(ctx SpecContext) {
				tagged("other", "k", "1")
				objectTagged("other", "o", "k", "9")
				rec := f.record("", "other")
				for _, o := range []struct {
					key, value string
					upload     types.GomegaMatcher
					abort      types.GomegaMatcher
				}{
					{"s3:ExistingObjectTag/k", "9", MatchError(op.ErrAccessDenied), MatchError(op.ErrAccessDenied)},
					{"s3:ExistingObjectTag/k", "1", Succeed(), Succeed()},
					{"s3:ResourceTag/k", "9", MatchError(op.ErrAccessDenied), MatchError(op.ErrAccessDenied)},
					{"s3:ResourceTag/k", "1", MatchError(op.ErrAccessDenied), Succeed()},
				} {
					condition := `{"StringEquals": {"` + o.key + `": "` + o.value + `"}}`
					for step := range tagUploadSteps {
						Expect(upload(ctx, alice(), under(rec, stmt("Deny", `"*"`, "s3:PutObject", "*", condition)), "o", step, policy.S3PutObject)).To(o.upload, "%s, %s", step, condition)
					}
					Expect(judge(ctx, alice(), under(rec, stmt("Deny", `"*"`, "s3:AbortMultipartUpload", "*", condition)), "o",
						http.MethodDelete, "uploadId=u", policy.S3AbortMultipartUpload, nil)).To(o.abort, condition)
				}
				allow := func(key, value string) string {
					return stmt("Allow", `"*"`, "s3:PutObject", "*", `{"StringEquals": {"`+key+`": "`+value+`"}}`)
				}
				Expect(upload(ctx, bob(), under(rec, allow("s3:ExistingObjectTag/k", "9")), "o", "CreateMultipartUpload", policy.S3PutObject)).To(Succeed())
				Expect(upload(ctx, bob(), under(rec, allow("s3:ExistingObjectTag/k", "1")), "o", "CreateMultipartUpload", policy.S3PutObject)).To(MatchError(op.ErrAccessDenied))
			})

			It("reads the value of a repeated s3:ExistingObjectTag key that an abort reads, where the policy names s3:ResourceTag too", func(ctx SpecContext) {
				// Tentacle reads the last of the two, as Squid always does, where
				// the environment holds more than 20 pairs once the first is in: a
				// request's own and two of each tag before the last.
				tagged("repeated", "k", "1")
				set := tags.Set{Tags: []tags.Tag{{Key: "level", Value: "1"}}}
				for i := range 7 {
					set.Tags = append(set.Tags, tags.Tag{Key: fmt.Sprintf("a%d", i), Value: "x"})
				}
				set.Tags = append(set.Tags, tags.Tag{Key: "level", Value: "9"})
				f.object("repeated", "o", aclAttr(ownerACL(userOwner("", "alice"))), encoded(func(e *denc.Encoder) { set.Encode(e, denc.Squid) }))
				for value, want := range map[string]types.GomegaMatcher{"5": MatchError(op.ErrAccessDenied), "10": Succeed()} {
					rec := under(f.record("", "repeated"), stmt("Allow", `"*"`, "s3:*", "*",
						`{"NumericLessThan": {"s3:ExistingObjectTag/level": "`+value+`"}, "StringNotEqualsIfExists": {"s3:ResourceTag/none": "x"}}`))
					Expect(judge(ctx, bob(), rec, "o", http.MethodDelete, "uploadId=u", policy.S3AbortMultipartUpload, nil)).To(want, "an abort, %s", value)
					for step := range tagUploadSteps {
						Expect(upload(ctx, bob(), rec, "o", step, policy.S3PutObject)).To(want, "%s, %s", step, value)
					}
				}
			})

			It("reads the tags of a versioned key's current version, and none of a deleted one's", func(ctx SpecContext) {
				tagged("versions", "k", "1")
				f.update("", "versions", func(i *meta.BucketInfo) { i.Flags |= meta.BucketVersioned })
				add := func(id, value string) {
					GinkgoHelper()
					f.site().AddObject(f.record("", "versions"), meta.ObjKey{Name: "o", Instance: id}, "x", op.PutParams{Attrs: map[string][]byte{
						meta.AttrACL: aclAttr(ownerACL(userOwner("", "alice"))), tags.Attr: encodeTags("k", value),
					}})
				}
				judged := func(want types.GomegaMatcher, why string) {
					GinkgoHelper()
					rec := under(f.record("", "versions"), stmt("Deny", `"*"`, "s3:PutObject", "*", `{"StringEquals": {"s3:ResourceTag/k": "9"}}`))
					for step := range tagUploadSteps {
						Expect(upload(ctx, alice(), rec, "o", step, policy.S3PutObject)).To(want, "%s, %s", step, why)
					}
				}
				add("v1", "9")
				judged(MatchError(op.ErrAccessDenied), "the only version holds it")
				add("v2", "1")
				judged(Succeed(), "the current version does not")
				add("v3", "9")
				judged(MatchError(op.ErrAccessDenied), "the current version does")
				h := writeHandler(f, func() *op.AuthResult { return &op.AuthResult{Identity: alice()} })
				Expect(serveRec(ctx, h, http.MethodDelete, "/versions/o", "").Code).To(Equal(http.StatusNoContent))
				judged(Succeed(), "a delete marker is current")
			})

			// upload, other and write are whether the policy serves the creation and
			// the completion of an upload, its list and its abort, and a write that
			// reads no tag of the object it replaces.
			DescribeTable("judges a request by the current version's tags, whatever version it names",
				func(ctx SpecContext, effect, condition string, upload, other, write bool) {
					versions := []string{"", "&versionId=v1", "&versionId=v2", "&versionId=null", "&versionId=nosuch"}
					var keys []string
					for i := range versions {
						keys = append(keys, fmt.Sprintf("o%d", i))
					}
					versioned("named", keys...)
					bobs := awsPrincipal("arn:aws:iam:::user/bob")
					var statements []string
					for _, action := range []string{"s3:PutObject", "s3:AbortMultipartUpload", "s3:ListMultipartUploadParts"} {
						if effect == "Deny" {
							statements = append(statements, stmt("Allow", bobs, action, "*", ""))
						}
						statements = append(statements, stmt(effect, bobs, action, "*", condition))
					}
					f.setPolicy("named", doc(statements...))
					who := alice()
					h := writeHandler(f, func() *op.AuthResult { return &op.AuthResult{Identity: who} })
					etag := md5.Sum([]byte("x"))
					completion := "<CompleteMultipartUpload><Part><PartNumber>1</PartNumber><ETag>" + hex.EncodeToString(etag[:]) + "</ETag></Part></CompleteMultipartUpload>"
					for i, version := range versions {
						key := keys[i]
						// Two uploads of the owner's, who the policy does not name: one
						// to end and one to abort.
						who = alice()
						var ids []string
						for range 2 {
							rec := serveRec(ctx, h, http.MethodPost, "/named/"+key+"?uploads", "")
							Expect(rec.Code).To(Equal(http.StatusOK), rec.Body.String())
							_, after, _ := strings.Cut(rec.Body.String(), "<UploadId>")
							id, _, _ := strings.Cut(after, "</UploadId>")
							ids = append(ids, id)
						}
						Expect(serveRec(ctx, h, http.MethodPut, "/named/"+key+"?partNumber=1&uploadId="+ids[0], "x").Code).To(Equal(http.StatusOK))

						who = bob()
						for _, r := range []struct {
							name, method, query, body string
							served                    bool
						}{
							{"CreateMultipartUpload", http.MethodPost, "uploads", "", upload},
							{"ListParts", http.MethodGet, "uploadId=" + ids[0], "", other},
							{"UploadPart", http.MethodPut, "partNumber=1&uploadId=" + ids[1], "x", write},
							{"AbortMultipartUpload", http.MethodDelete, "uploadId=" + ids[1], "", other},
							{"CompleteMultipartUpload", http.MethodPost, "uploadId=" + ids[0], completion, upload},
							{"PutObject", http.MethodPut, "x-id=PutObject", "x", write},
						} {
							want := BeElementOf(http.StatusOK, http.StatusNoContent)
							if !r.served {
								want = Equal(http.StatusForbidden)
							}
							Expect(serveRec(ctx, h, r.method, "/named/"+key+"?"+r.query+version, r.body).Code).To(want, "%s%s", r.name, version)
						}
						current := Equal("v2")
						if upload || write {
							current = Not(BeElementOf("v1", "v2"))
						}
						Expect(f.state(f.record("", "named"), key).Key.Instance).To(current, "the version a write leaves current%s", version)
					}
				},
				Entry("under a Deny of the current version's s3:ExistingObjectTag", "Deny", `{"StringEquals": {"s3:ExistingObjectTag/k": "9"}}`, false, false, true),
				Entry("under a Deny of an old version's s3:ExistingObjectTag", "Deny", `{"StringEquals": {"s3:ExistingObjectTag/k": "1"}}`, true, true, true),
				Entry("under an Allow of the current version's s3:ExistingObjectTag", "Allow", `{"StringEquals": {"s3:ExistingObjectTag/k": "9"}}`, true, true, false),
				Entry("under an Allow of an old version's s3:ExistingObjectTag", "Allow", `{"StringEquals": {"s3:ExistingObjectTag/k": "1"}}`, false, false, false),
				Entry("under a Deny of the current version's s3:ResourceTag", "Deny", `{"StringEquals": {"s3:ResourceTag/k": "9"}}`, false, false, true),
				Entry("under a Deny of an old version's s3:ResourceTag", "Deny", `{"StringEquals": {"s3:ResourceTag/k": "1"}}`, true, true, true),
				Entry("under an Allow of the current version's s3:ResourceTag, which is the bucket's to an upload's start and end", "Allow",
					`{"StringEquals": {"s3:ResourceTag/k": "9"}}`, false, true, false),
				Entry("under an Allow of an old version's s3:ResourceTag", "Allow", `{"StringEquals": {"s3:ResourceTag/k": "1"}}`, false, false, false),
				Entry("under an Allow of a key without the tag", "Allow", `{"Null": {"s3:ExistingObjectTag/k": "true"}}`, false, false, true),
			)

			It("judges what a creation's headers need by the current version's tags, whatever version it names", func(ctx SpecContext) {
				versioned("headers", "o")
				h := writeHandler(f, func() *op.AuthResult { return &op.AuthResult{Identity: alice()} })
				for action, header := range map[string][]string{"s3:PutObjectAcl": {"X-Amz-Acl", "public-read"}, "s3:PutObjectTagging": {"X-Amz-Tagging", "a=b"}} {
					for value, want := range map[string]int{"9": http.StatusForbidden, "1": http.StatusOK} {
						f.setPolicy("headers", doc(stmt("Deny", `"*"`, action, "*", `{"StringEquals": {"s3:ResourceTag/k": "`+value+`"}}`)))
						for _, version := range []string{"", "&versionId=v1", "&versionId=v2", "&versionId=nosuch"} {
							Expect(serveRec(ctx, h, http.MethodPost, "/headers/o?uploads"+version, "", header...).Code).To(Equal(want), "%s on %s%s", action, value, version)
						}
					}
				}
			})

			It("compares the object's tag with a tag the request sets", func(ctx SpecContext) {
				tagged("compared", "team", "x")
				objectTagged("compared", "o", "team", "a")
				h := writeHandler(f, func() *op.AuthResult { return &op.AuthResult{Identity: alice()} })
				for _, action := range []string{"s3:PutObject", "s3:PutObjectTagging"} {
					f.setPolicy("compared", doc(stmt("Deny", `"*"`, action, "*", `{"StringEquals": {"s3:RequestObjectTag/team": "${s3:ResourceTag/team}"}}`)))
					for value, want := range map[string]int{"a": http.StatusForbidden, "x": http.StatusForbidden, "b": http.StatusOK} {
						Expect(serveRec(ctx, h, http.MethodPost, "/compared/o?uploads", "", "X-Amz-Tagging", "team="+value).Code).To(Equal(want), "%s, team=%s", action, value)
					}
				}
			})

			It("compares the object's tag with the type of an anonymous principal", func(ctx SpecContext) {
				tagged("public", "kind", "x")
				objectTagged("public", "closed", "kind", "Anonymous")
				objectTagged("public", "open", "kind", "Account")
				rec := under(f.record("", "public"), stmt("Allow", `"*"`, "s3:PutObject", "*", "")+", "+
					stmt("Deny", `"*"`, "s3:PutObject", "*", `{"StringEquals": {"aws:PrincipalType": "${s3:ResourceTag/kind}"}}`))
				for step := range tagUploadSteps {
					Expect(upload(ctx, op.Anonymous(), rec, "closed", step, policy.S3PutObject)).To(MatchError(op.ErrAccessDenied), step)
					Expect(upload(ctx, op.Anonymous(), rec, "open", step, policy.S3PutObject)).To(Succeed(), step)
					Expect(upload(ctx, alice(), rec, "closed", step, policy.S3PutObject)).To(Succeed(), "%s, signed", step)
				}
			})

			It("refuses every requester where a policy names the key and the bucket's tags or the object's do not decode", func(ctx SpecContext) {
				garbage := []byte{0xff, '&'}
				tagged("garbled")
				f.setAttr("", "garbled", tags.Attr, garbage)
				tagged("whole", "k", "1")
				f.object("whole", "garbled", aclAttr(ownerACL(userOwner("", "alice"))), garbage)
				admin := alice()
				admin.Admin = true
				for _, o := range []struct{ bucket, key, whose string }{
					{"garbled", "none", "bucket garbled"}, {"whole", "garbled", "garbled"},
				} {
					for _, a := range tagUploadActions {
						for _, effect := range []string{"Deny", "Allow"} {
							named := under(f.record("", o.bucket), stmt(effect, `"*"`, a.String(), "*", `{"StringEquals": {"s3:ResourceTag/k": "7"}}`))
							unnamed := under(f.record("", o.bucket), stmt(effect, `"*"`, a.String(), "*", `{"StringEquals": {"aws:username": "carol"}}`))
							for step := range tagUploadSteps {
								for _, who := range []op.Identity{alice(), admin} {
									Expect(upload(ctx, who, named, o.key, step, a)).To(MatchError(ContainSubstring("reading the tags of "+o.whose)), "%s of %s", step, a)
								}
								Expect(upload(ctx, alice(), unnamed, o.key, step, a)).To(Succeed(), "%s of %s", step, a)
							}
						}
					}
				}
			})

			It("reads nothing for a policy that names no tag, and the object's head once for one that does", func(ctx SpecContext) {
				tagged("counted", "k", "1")
				objectTagged("counted", "o", "k", "1")
				rec := f.record("", "counted")
				reads := f.site().Site.Record(cephtap.Reads)
				for step := range tagUploadSteps {
					for condition, want := range map[string]int{
						"": 0, `{"StringEquals": {"aws:username": "carol"}}`: 0,
						`{"StringEquals": {"s3:ResourceTag/k": "7"}}`:               1,
						`{"StringEquals": {"aws:username": "${s3:ResourceTag/k}"}}`: 1,
						`{"StringEquals": {"s3:ExistingObjectTag/k": "7"}}`:         1,
					} {
						policed := under(rec, stmt("Deny", awsPrincipal("arn:aws:iam:::user/carol"), "s3:PutObject", "*", condition))
						reads.Clear()
						Expect(upload(ctx, alice(), policed, "o", step, policy.S3PutObject)).To(Succeed(), "%s under %s", step, condition)
						Expect(reads.Ops()).To(HaveLen(want), "%s under %s", step, condition)
					}
				}
			})

			It("stores nothing for a completion of parts put before the Deny", func(ctx SpecContext) {
				tagged("closed", "team", "a")
				tagged("open", "team", "b")
				h := writeHandler(f, func() *op.AuthResult { return &op.AuthResult{Identity: bob()} })
				allow := stmt("Allow", awsPrincipal("arn:aws:iam:::user/bob"), "s3:PutObject", "*", "")
				deny := stmt("Deny", awsPrincipal("arn:aws:iam:::user/bob"), "s3:PutObject", "*", `{"StringEquals": {"s3:ResourceTag/team": "a"}}`)
				etag := md5.Sum([]byte("x"))
				for bucket, want := range map[string]int{"closed": http.StatusForbidden, "open": http.StatusOK} {
					f.setPolicy(bucket, doc(allow))
					rec := serveRec(ctx, h, http.MethodPost, "/"+bucket+"/k?uploads", "")
					Expect(rec.Code).To(Equal(http.StatusOK), rec.Body.String())
					_, after, _ := strings.Cut(rec.Body.String(), "<UploadId>")
					id, _, _ := strings.Cut(after, "</UploadId>")
					Expect(serveRec(ctx, h, http.MethodPut, "/"+bucket+"/k?partNumber=1&uploadId="+id, "x").Code).To(Equal(http.StatusOK))

					f.setPolicy(bucket, doc(allow, deny))
					Expect(serveRec(ctx, h, http.MethodPut, "/"+bucket+"/put", "x").Code).To(Equal(want), "PutObject, %s", bucket)
					Expect(serveRec(ctx, h, http.MethodPost, "/"+bucket+"/new?uploads", "").Code).To(Equal(want), "CreateMultipartUpload, %s", bucket)
					complete := func() int {
						return serveRec(ctx, h, http.MethodPost, "/"+bucket+"/k?uploadId="+id, "<CompleteMultipartUpload><Part><PartNumber>1</PartNumber><ETag>"+
							hex.EncodeToString(etag[:])+"</ETag></Part></CompleteMultipartUpload>").Code
					}
					Expect(complete()).To(Equal(want), "CompleteMultipartUpload, %s", bucket)
					Expect(f.state(f.record("", bucket), "k").Exists).To(Equal(want == http.StatusOK), "the object, %s", bucket)
					if want == http.StatusOK {
						continue
					}
					f.setPolicy(bucket, doc(allow))
					Expect(complete()).To(Equal(http.StatusOK), "the upload is left as it was")
				}
			})

			It("judges the ACL and the tags a CreateMultipartUpload sets under the bucket's tags too", func(ctx SpecContext) {
				tagged("headers", "team", "a")
				h := writeHandler(f, func() *op.AuthResult { return &op.AuthResult{Identity: alice()} })
				create := func(hdr ...string) int {
					return serveRec(ctx, h, http.MethodPost, "/headers/k?uploads", "", hdr...).Code
				}
				for action, hdr := range map[string][]string{
					"s3:PutObjectAcl": {"X-Amz-Acl", "public-read"}, "s3:PutObjectTagging": {"X-Amz-Tagging", "a=b"},
				} {
					for value, want := range map[string]int{"a": http.StatusForbidden, "b": http.StatusOK} {
						f.setPolicy("headers", doc(stmt("Deny", `"*"`, action, "*", `{"StringEquals": {"s3:ResourceTag/team": "`+value+`"}}`)))
						Expect(create(hdr...)).To(Equal(want), "%s, a Deny of %s", action, value)
						Expect(create()).To(Equal(http.StatusOK), "%s, no header", action)
					}
				}
			})
		})
	}
})

// overlaid is the tags of an object, as key, value pairs, and those of its
// bucket whose keys the object holds in no case.
func overlaid(object, bucket []string) []string {
	kv := slices.Clone(object)
	for i := 0; i+1 < len(bucket); i += 2 {
		held := false
		for j := 0; j < len(object); j += 2 {
			held = held || strings.EqualFold(object[j], bucket[i])
		}
		if !held {
			kv = append(kv, bucket[i], bucket[i+1])
		}
	}
	return kv
}
