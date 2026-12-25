package authz_test

import (
	"context"
	"errors"
	"log/slog"
	"strings"
	"sync"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/onsi/gomega/types"

	"github.com/jhoblitt/rgw-go/internal/acl"
	"github.com/jhoblitt/rgw-go/internal/denc"
	"github.com/jhoblitt/rgw-go/internal/meta"
	"github.com/jhoblitt/rgw-go/internal/op"
	"github.com/jhoblitt/rgw-go/internal/policy"
)

// parseLog counts the parses of the policies that carry a mark: a parse logs
// the principal it drops, and a mark is one.
type parseLog struct {
	slog.Handler
	mu    sync.Mutex
	marks map[string]int
}

// countParses counts them until the spec ends.
func countParses() *parseLog {
	l := &parseLog{Handler: slog.DiscardHandler, marks: map[string]int{}}
	old := slog.Default()
	slog.SetDefault(slog.New(l))
	DeferCleanup(func() { slog.SetDefault(old) })
	return l
}

func (l *parseLog) Enabled(context.Context, slog.Level) bool { return true }

func (l *parseLog) Handle(_ context.Context, r slog.Record) error {
	if r.Message != "ignored policy principal" {
		return nil
	}
	r.Attrs(func(a slog.Attr) bool {
		if a.Key == "principal" {
			l.mu.Lock()
			defer l.mu.Unlock()
			l.marks[a.Value.String()]++
		}
		return true
	})
	return nil
}

// since are the parses by mark since the last call.
func (l *parseLog) since() map[string]int {
	l.mu.Lock()
	defer l.mu.Unlock()
	marks := l.marks
	l.marks = map[string]int{}
	return marks
}

// marked is the policy of stmts whose parses countParses counts under mark.
func marked(mark string, stmts ...string) string {
	return doc(append([]string{markStmt(mark)}, stmts...)...)
}

// markStmt grants nobody anything.
func markStmt(mark string) string {
	return stmt("Allow", `{"CanonicalUser": "`+mark+`"}`, "s3:GetObject", "arn:aws:s3:::none/none", "")
}

// broken is a policy that does not parse, past its mark.
func broken(mark string) string { return strings.TrimSuffix(marked(mark), "]}") }

// checks is an op that makes them and nothing else.
type checks func(ctx context.Context, r *op.Request) error

func (checks) Name() string                                                { return "checks" }
func (checks) Action() policy.Action                                       { return policy.S3GetObject }
func (checks) OpMask() uint32                                              { return op.OpTypeRead }
func (checks) Init(context.Context, *op.Request) error                     { return nil }
func (c checks) VerifyPermission(ctx context.Context, r *op.Request) error { return c(ctx, r) }
func (checks) Execute(context.Context, *op.Request) error                  { return nil }
func (checks) Complete(context.Context, *op.Request)                       {}

var _ = Describe("a request's parses of its policies", func() {
	for _, rel := range []denc.Release{denc.Squid, denc.Tentacle} {
		Describe("on "+rel.String(), func() {
			var (
				f      *fixture
				parses *parseLog
			)
			BeforeEach(func() {
				f = newLoadedFixture(rel)
				parses = countParses()
			})

			// during makes c's checks within the run of r.
			during := func(ctx context.Context, r *op.Request, c func(ctx context.Context, r *op.Request)) {
				GinkgoHelper()
				Expect(op.Run(ctx, checks(func(ctx context.Context, r *op.Request) error {
					c(ctx, r)
					return nil
				}), r)).To(Succeed())
			}
			getIn := func(ctx context.Context, r *op.Request, rec *op.BucketRecord) error {
				return f.eval.VerifyBucketIn(ctx, r, policy.S3GetObject, acl.PermRead, rec, meta.ObjKey{Name: "o"})
			}
			bobGets := func(effect string) string {
				return stmt(effect, awsPrincipal("arn:aws:iam:::user/bob"), "s3:*", "*", "")
			}

			It("are one for each policy, whichever checks it makes, on copies of it too", func(ctx SpecContext) {
				f.setPolicy("priv", marked("bucket", bobGets("Allow")))
				id := withUserPolicy(bob(), marked("user", stmt("Allow", "", "s3:*", "*", "")))
				during(ctx, f.req(id, "priv", "o"), func(ctx context.Context, r *op.Request) {
					for range 2 {
						kr := *r
						for _, r := range []*op.Request{r, &kr} {
							rec := r.BucketRec
							Expect(f.eval.VerifyUser(ctx, r, policy.S3ListAllMyBuckets)).To(Succeed())
							Expect(f.eval.VerifyBucket(ctx, r, policy.S3ListBucket, acl.PermRead)).To(Succeed())
							Expect(f.eval.VerifyBucketOwnerOrPolicy(ctx, r, policy.S3BypassGovernanceRetention, acl.PermWrite)).To(Succeed())
							Expect(f.eval.VerifyObjectPrelude(ctx, r)).To(Succeed())
							Expect(f.eval.VerifyObject(ctx, r, policy.S3GetObject, acl.PermRead)).To(Succeed())
							Expect(getIn(ctx, r, rec)).To(Succeed())
							Expect(f.eval.VerifyObjectIn(ctx, r, policy.S3GetObject, acl.PermRead, rec, r.ObjState)).To(Succeed())
							Expect(f.eval.VerifyMarkerIn(ctx, r, policy.S3DeleteObjectVersion, acl.PermWrite, rec, r.Object)).To(Succeed())
						}
					}
				})
				Expect(parses.since()).To(Equal(map[string]int{"bucket": 1, "user": 1}))
			})

			It("belong each to its record, not to its bucket's name", func(ctx SpecContext) {
				f.setPolicy("priv", marked("first", bobGets("Allow")))
				r := f.req(bob(), "priv", "")
				f.setPolicy("priv", marked("again", bobGets("Deny")))
				again := f.record("", "priv")
				f.setAttr("", "priv", attrIAMPolicy, []byte(broken("third")))
				third := f.record("", "priv")
				none := f.record("", "priv")
				delete(none.Attrs, attrIAMPolicy)
				during(ctx, r, func(ctx context.Context, r *op.Request) {
					first := r.BucketRec
					for range 2 {
						r.BucketRec = first
						Expect(f.eval.VerifyBucket(ctx, r, policy.S3ListBucket, acl.PermRead)).To(Succeed())
						Expect(getIn(ctx, r, again)).To(MatchError(op.ErrAccessDenied))
						Expect(getIn(ctx, r, first)).To(Succeed())
						Expect(op.IsBeforeVerify(getIn(ctx, r, third))).To(BeTrue())
						Expect(getIn(ctx, r, none)).To(MatchError(op.ErrAccessDenied))
						r.BucketRec = again
						Expect(f.eval.VerifyBucket(ctx, r, policy.S3ListBucket, acl.PermRead)).To(MatchError(op.ErrAccessDenied))
						Expect(getIn(ctx, r, first)).To(Succeed())
					}
				})
				Expect(parses.since()).To(Equal(map[string]int{"first": 1, "again": 1, "third": 1}))
			})

			It("are two for one text in the buckets of two tenants, where it means two things", func(ctx SpecContext) {
				text := marked("bucket", stmt("Deny", awsPrincipal("arn:aws:iam:::user/bob"), "s3:GetObject", "arn:aws:s3:::*", ""))
				f.setPolicy("priv", text)
				f.setAttr("t2", "cb", attrIAMPolicy, []byte(text))
				id := withUserPolicy(bob(), doc(stmt("Allow", "", "s3:*", "*", "")))
				theirs := f.record("t2", "cb")
				during(ctx, f.req(id, "priv", "o"), func(ctx context.Context, r *op.Request) {
					for range 2 {
						Expect(f.eval.VerifyBucket(ctx, r, policy.S3PutObject, acl.PermWrite)).To(Succeed())
						Expect(f.eval.VerifyObjectIn(ctx, r, policy.S3GetObject, acl.PermRead, theirs, f.state(theirs, "o"))).To(MatchError(op.ErrAccessDenied))
					}
				})
				Expect(parses.since()).To(Equal(map[string]int{"bucket": 2}))
			})

			It("follow a record and an identity whose policies are replaced", func(ctx SpecContext) {
				f.setPolicy("priv", marked("old", bobGets("Allow")))
				during(ctx, f.req(withUserPolicy(bob(), marked("user")), "priv", ""), func(ctx context.Context, r *op.Request) {
					list := func() error { return f.eval.VerifyBucket(ctx, r, policy.S3ListBucket, acl.PermRead) }
					Expect(list()).To(Succeed())
					r.BucketRec.Attrs[attrIAMPolicy] = []byte(marked("new", bobGets("Deny")))
					Expect(list()).To(MatchError(op.ErrAccessDenied))
					delete(r.BucketRec.Attrs, attrIAMPolicy)
					Expect(list()).To(MatchError(op.ErrAccessDenied))
					r.Identity.Attrs = withUserPolicy(bob(), marked("user2", stmt("Allow", "", "s3:*", "*", ""))).Attrs
					Expect(list()).To(Succeed())
					r.Identity.Attrs = map[string][]byte{}
					Expect(list()).To(MatchError(op.ErrAccessDenied))
					r.Identity.Attrs[attrUserPolicy] = []byte{}
					Expect(op.IsBeforeVerify(list())).To(BeTrue(), "an attr of no bytes is not one that is absent")
				})
				Expect(parses.since()).To(Equal(map[string]int{"old": 1, "new": 1, "user": 1, "user2": 1}))
			})

			It("follow a replaced policy of the same length, and parse it once", func(ctx SpecContext) {
				allow := func(mark, user string) []byte {
					return []byte(marked(mark, stmt("Allow", awsPrincipal("arn:aws:iam:::user/"+user), "s3:*", "*", "")))
				}
				f.setPolicy("priv", string(allow("one", "bob")))
				during(ctx, f.req(bob(), "priv", ""), func(ctx context.Context, r *op.Request) {
					list := func() error { return f.eval.VerifyBucket(ctx, r, policy.S3ListBucket, acl.PermRead) }
					Expect(list()).To(Succeed())
					r.BucketRec.Attrs[attrIAMPolicy] = allow("two", "ann")
					for range 3 {
						Expect(list()).To(MatchError(op.ErrAccessDenied))
					}
				})
				Expect(parses.since()).To(Equal(map[string]int{"one": 1, "two": 1}))
			})

			It("follow an identity whose managed policies are replaced", func(ctx SpecContext) {
				id := bob()
				id.Attrs = map[string][]byte{attrManagedPolicy: encodeManagedPolicies("arn:aws:iam::aws:policy/AmazonS3FullAccess")}
				during(ctx, f.req(id, "priv", ""), func(ctx context.Context, r *op.Request) {
					put := func() error { return f.eval.VerifyBucket(ctx, r, policy.S3PutObject, acl.PermWrite) }
					Expect(put()).To(Succeed())
					r.Identity.Attrs[attrManagedPolicy] = encodeManagedPolicies("arn:aws:iam::aws:policy/AmazonS3ReadOnlyAccess")
					Expect(put()).To(MatchError(op.ErrAccessDenied))
				})
			})

			It("are of the release each is asked for", func(ctx SpecContext) {
				f.setPolicy("priv", doc(stmt("Allow", `"*"`, "s3:GetObjectAttributes", "*", "")))
				during(ctx, f.req(bob(), "priv", ""), func(ctx context.Context, r *op.Request) {
					_, err := r.BucketPolicy(ctx, r.BucketRec, denc.Squid)
					Expect(err).To(HaveOccurred(), "squid has no such action")
					_, err = r.BucketPolicy(ctx, r.BucketRec, denc.Tentacle)
					Expect(err).NotTo(HaveOccurred())
				})
			})

			type answer int
			const (
				passes answer = iota
				unparsed
				suspended
			)
			// always is one answer for a check of the request's bucket and for one of an
			// explicit bucket.
			always := func(a answer) [2]answer { return [2]answer{a, a} }
			breakBlock := func() { f.setAttr("", "blocked", attrPublicAccess, []byte{0xff}) }

			// mark is the one policy the refused checks parse.
			DescribeTable("keep the refusal of a policy that does not parse",
				func(ctx SpecContext, id func() op.Identity, bucket, mark string, prepare func(), want [2]answer) {
					if prepare != nil {
						prepare()
					}
					f.setPolicy(bucket, broken("bucket"))
					for _, c := range []struct {
						name  string
						want  answer
						check func(ctx context.Context, r *op.Request) error
					}{
						{"the request's bucket", want[0], func(ctx context.Context, r *op.Request) error {
							return f.eval.VerifyBucket(ctx, r, policy.S3ListBucket, acl.PermRead)
						}},
						{"an object of the request's bucket", want[0], func(ctx context.Context, r *op.Request) error {
							return f.eval.VerifyObject(ctx, r, policy.S3GetObject, acl.PermRead)
						}},
						{"an explicit bucket", want[1], func(ctx context.Context, r *op.Request) error {
							return getIn(ctx, r, r.BucketRec)
						}},
						{"an object of an explicit bucket", want[1], func(ctx context.Context, r *op.Request) error {
							return f.eval.VerifyObjectIn(ctx, r, policy.S3GetObject, acl.PermRead, r.BucketRec, r.ObjState)
						}},
					} {
						during(ctx, f.req(id(), bucket, "o"), func(ctx context.Context, r *op.Request) {
							for _, nth := range []string{"first", "second"} {
								by := c.name + ", " + nth + " check"
								err := c.check(ctx, r)
								var pe *policy.ParseError
								Expect(errors.As(err, &pe)).To(Equal(c.want == unparsed), "%s: %v", by, err)
								Expect(op.IsBeforeVerify(err)).To(Equal(c.want == unparsed), "%s: %v", by, err)
								switch c.want {
								case passes:
									Expect(err).NotTo(HaveOccurred(), by)
								case unparsed:
									Expect(err).To(MatchError(op.ErrAccessDenied), by)
								case suspended:
									Expect(err).To(MatchError(op.ErrUserSuspended), by)
								}
							}
						})
						parsed := map[string]int{mark: 1}
						if c.want == suspended {
							parsed = map[string]int{}
						}
						Expect(parses.since()).To(Equal(parsed), c.name)
					}
				},
				Entry("to the bucket's owner", alice, "polbkt", "bucket", nil, always(unparsed)),
				Entry("to another user", bob, "polbkt", "bucket", nil, always(unparsed)),
				Entry("to an anonymous requester", anon, "polbkt", "bucket", nil, always(unparsed)),
				Entry("to an account's user", func() op.Identity { return accountIdentity(ownAcct, "u1", meta.IdentityRGW) },
					"polbkt", "bucket", nil, always(unparsed)),
				Entry("to an admin, for an explicit bucket alone", func() op.Identity { return adminOf(alice()) },
					"polbkt", "bucket", nil, [2]answer{passes, unparsed}),
				Entry("in place of a suspended bucket's, but for an explicit bucket", alice, "susp", "bucket", nil, [2]answer{unparsed, suspended}),
				Entry("beside a public access block's that does not decode", alice, "blocked", "bucket", breakBlock, always(unparsed)),
				Entry("of the identity's own, ahead of the bucket's", func() op.Identity { return withUserPolicy(alice(), broken("user")) },
					"polbkt", "user", nil, always(unparsed)),
				Entry("of the identity's own, to an admin too", func() op.Identity { return adminOf(withUserPolicy(alice(), broken("user"))) },
					"polbkt", "user", nil, always(unparsed)),
			)

			It("end with it", func(ctx SpecContext) {
				rec := f.record("", "priv")
				id := withUserPolicy(bob(), marked("user"))
				ask := func(want types.GomegaMatcher) {
					GinkgoHelper()
					r := f.req(id, "priv", "")
					r.BucketRec = rec
					during(ctx, r, func(ctx context.Context, r *op.Request) {
						Expect(f.eval.VerifyBucket(ctx, r, policy.S3ListBucket, acl.PermRead)).To(want)
						Expect(getIn(ctx, r, rec)).To(want)
					})
				}
				rec.Attrs[attrIAMPolicy] = []byte(marked("bucket", bobGets("Allow")))
				ask(Succeed())
				ask(Succeed())
				Expect(parses.since()).To(Equal(map[string]int{"bucket": 2, "user": 2}), "two requests on one record")
				rec.Attrs[attrIAMPolicy] = []byte(marked("bucket", bobGets("Deny")))
				ask(MatchError(op.ErrAccessDenied))
			})

			It("serve checks made side by side, which leave them as they were", func(ctx SpecContext) {
				condition := `{"StringLike": {"aws:UserAgent": ["x*", "*[a-c]?*"]}, "StringNotEquals": {"aws:Referer": "${aws:username}"},` +
					` "NotIpAddress": {"aws:SourceIp": "10.1.0.0/16"}, "Null": {"s3:prefix": "true"}}`
				statements := []string{
					stmt("Deny", `"*"`, "s3:Put*", "arn:aws:s3:::*/s*", condition),
					stmt("Allow", awsPrincipal("arn:aws:iam:::user/bob"), "s3:Get*", "arn:aws:s3:::*/o", condition),
				}
				f.setPolicy("priv", marked("dest", statements...))
				f.setPolicy("polbkt", marked("source", statements...))
				source := f.record("", "polbkt")
				id := withUserPolicy(bob(), marked("user", stmt("Deny", "", "s3:Get*", "arn:aws:s3:::*/s*", condition)))
				during(ctx, f.req(id, "priv", "o", "User-Agent", "xab", "Referer", "http://r"), func(ctx context.Context, r *op.Request) {
					var wg sync.WaitGroup
					for i := range 32 {
						wg.Go(func() {
							defer GinkgoRecover()
							kr := *r
							rec, key := kr.BucketRec, meta.ObjKey{Name: "o"}
							if i%2 == 1 {
								rec = source
							}
							want := Succeed()
							if i%4 > 1 {
								key.Name, want = "s1", MatchError(op.ErrAccessDenied)
							}
							Expect(f.eval.VerifyBucketIn(ctx, &kr, policy.S3GetObject, acl.PermRead, rec, key)).To(want)
						})
					}
					wg.Wait()
					Expect(parses.since()).To(Equal(map[string]int{"dest": 1, "source": 1, "user": 1}))
					held, err := r.BucketPolicy(ctx, source, rel)
					Expect(err).NotTo(HaveOccurred())
					Expect(parses.since()).To(BeEmpty(), "it is the policy the checks used")
					fresh, err := new(op.Request).BucketPolicy(ctx, source, rel)
					Expect(err).NotTo(HaveOccurred())
					Expect(held).To(Equal(fresh))
				})
			})
		})
	}
})
