//go:build integration

package auth_test

import (
	"context"
	"strings"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/credentials"
	awss3 "github.com/aws/aws-sdk-go-v2/service/s3"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jhoblitt/rgw-go/internal/auth"
	"github.com/jhoblitt/rgw-go/internal/meta"
	"github.com/jhoblitt/rgw-go/internal/op"
	"github.com/jhoblitt/rgw-go/internal/radosclient"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephsite"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephtap"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephtest"
)

var _ = Describe("Verifier.AuthenticateBrowserUpload", cephtest.CheckCluster, func() {
	var (
		store *cephsite.Store
		cfg   auth.Config
		v     *auth.Verifier
	)

	BeforeEach(func(ctx SpecContext) {
		cfg = auth.DefaultConfig()
		cfg.Now = fixedNow
		store = newUncachedStore(ctx)
		store.AddUser(user("alice", func(u *meta.UserInfo) {
			u.OpMask = op.OpTypeRead
			u.Caps = meta.Caps{"users": 1}
		}))
		store.AddUser(user("t1$bob", nil))
		store.AddUser(user("carol", func(u *meta.UserInfo) { u.System = 1 }))
		store.AddUser(user("dave", func(u *meta.UserInfo) { u.Admin = 1 }))
		store.AddUser(user("erin", func(u *meta.UserInfo) {
			u.AccessKeys["AKERINAPP"] = meta.AccessKey{ID: "AKERINAPP", Secret: "secret-erin-app", Subuser: "erin:app", Active: true}
			u.SubUsers = map[string]meta.SubUser{"erin:app": {Name: "erin:app", Perm: 0x1}}
		}))
		store.AddUser(user("frank", func(u *meta.UserInfo) { u.AccountID = "RGW00000000000000001" }))
		store.AddAccount(meta.AccountInfo{ID: "RGW00000000000000001", Tenant: "acct-tenant", Name: "acme", MaxBuckets: 7})
		store.AddUser(user("grace", func(u *meta.UserInfo) {
			k := u.AccessKeys["AKGRACE"]
			k.Active = false
			u.AccessKeys["AKGRACE"] = k
		}))
		store.AddUser(user("henry", func(u *meta.UserInfo) { u.AccountID = "RGW00000000000000009" })) // no such account
		store.AddUser(user("example", func(u *meta.UserInfo) {
			u.AccessKeys = map[string]meta.AccessKey{awsPostKey: {ID: awsPostKey, Secret: awsPostSecret, Active: true}}
		}))
		v = auth.New(cfg, store, store)
	})

	// headerIdentity is the identity the header path gives id's request.
	headerIdentity := func(ctx context.Context, id string) op.Identity {
		res, err := v.Authenticate(ctx, signedAs(ctx, newGet(ctx, "http://s3.example.com/"), id), anyPayload)
		Expect(err).NotTo(HaveOccurred(), "user %q", id)
		return res.Identity
	}

	Context("with SigV2", func() {
		It("authenticates s3-tests' form as the key's user, with the identity the header path gives", func(ctx SpecContext) {
			res, err := v.AuthenticateBrowserUpload(ctx, op.BrowserUploadCredentials{
				AccessKey: accessKeyOf("alice"), Signature: s3testsAliceSignature, Policy: s3testsPolicy,
			})
			Expect(err).NotTo(HaveOccurred())
			Expect(res.Identity).To(Equal(headerIdentity(ctx, "alice")))
			Expect(res.Identity.Anonymous).To(BeFalse())
			Expect(res.Identity.Unverified).To(BeFalse())
			Expect(res.Route).To(Equal(op.RouteBrowserUpload))
			Expect(res.FormSigV4).To(BeFalse(), "a SigV2 form")
			Expect(res.PayloadSHA256).To(Equal("UNSIGNED-PAYLOAD"))
			Expect(res.Body).To(BeNil(), "the form's body is the request's own")
			Expect(res.QueryMeta).To(BeEmpty())
			Expect(res.Trailers).To(BeNil())
		})

		It("authenticates a system user's s3-tests form", func(ctx SpecContext) {
			res, err := v.AuthenticateBrowserUpload(ctx, op.BrowserUploadCredentials{
				AccessKey: accessKeyOf("carol"), Signature: s3testsCarolSignature, Policy: s3testsPolicy,
			})
			Expect(err).NotTo(HaveOccurred())
			Expect(res.Identity.User.UserID).To(Equal(meta.UserID{ID: "carol"}))
			Expect(res.Identity.System).To(BeTrue())
			Expect(res.Identity.Admin).To(BeTrue(), "is_admin_of is admin || system")
		})

		It("signs the policy field as sent, untrimmed", func(ctx SpecContext) {
			withCRLF := op.BrowserUploadCredentials{AccessKey: accessKeyOf("alice"), Signature: s3testsCRLFSignature, Policy: s3testsPolicy + "\r\n"}
			_, err := v.AuthenticateBrowserUpload(ctx, withCRLF)
			Expect(err).NotTo(HaveOccurred(), "a signature over the policy and its CRLF")
			withCRLF.Signature = s3testsAliceSignature
			res, err := v.AuthenticateBrowserUpload(ctx, withCRLF)
			refusedAsAccessDenied(res, err, "a signature over the policy without its CRLF")
		})

		It("reads AWSAccessKeyId alone, whatever x-amz-credential names", func(ctx SpecContext) {
			creds := v2Form(accessKeyOf("alice"), secretOf("alice"), s3testsPolicy)
			creds.Credential = accessKeyOf("t1$bob") + "/20150830/us-east-1/s3/aws4_request"
			res, err := v.AuthenticateBrowserUpload(ctx, creds)
			Expect(err).NotTo(HaveOccurred())
			Expect(res.Identity.AccessKey).To(Equal(accessKeyOf("alice")))
		})

		It("takes every algorithm but AWS4-HMAC-SHA256 for SigV2, AWS4-HMAC-SHA256 in another case included", func(ctx SpecContext) {
			for _, alg := range []string{"", "aws4-hmac-sha256", "AWS4-HMAC-SHA256 ", "AWS4-ECDSA-P256-SHA256"} {
				creds := v2Form(accessKeyOf("alice"), secretOf("alice"), s3testsPolicy)
				creds.Algorithm = alg
				res, err := v.AuthenticateBrowserUpload(ctx, creds)
				Expect(err).NotTo(HaveOccurred(), "algorithm %q", alg)
				Expect(res.Identity.AccessKey).To(Equal(accessKeyOf("alice")), "algorithm %q", alg)
				Expect(res.FormSigV4).To(BeFalse(), "algorithm %q", alg)
			}
			creds := aliceV4()
			creds.Algorithm = "aws4-hmac-sha256"
			res, err := v.AuthenticateBrowserUpload(ctx, creds)
			refusedAsAccessDenied(res, err, "SigV4 fields under another case of the algorithm read as SigV2, which has no key")
		})

		DescribeTable("refuses a form that does not authenticate as AccessDenied",
			func(ctx SpecContext, creds func() op.BrowserUploadCredentials) {
				res, err := v.AuthenticateBrowserUpload(ctx, creds())
				refusedAsAccessDenied(res, err, "")
			},
			Entry("a signature over another policy", func() op.BrowserUploadCredentials {
				c := v2Form(accessKeyOf("alice"), secretOf("alice"), "e30=")
				c.Policy = s3testsPolicy
				return c
			}),
			Entry("another user's secret", func() op.BrowserUploadCredentials {
				return v2Form(accessKeyOf("alice"), secretOf("t1$bob"), s3testsPolicy)
			}),
			Entry("a signature without its base64 padding", func() op.BrowserUploadCredentials {
				return op.BrowserUploadCredentials{
					AccessKey: accessKeyOf("alice"), Signature: strings.TrimRight(s3testsAliceSignature, "="), Policy: s3testsPolicy,
				}
			}),
			Entry("an unknown key", func() op.BrowserUploadCredentials {
				return v2Form("AKNOBODY", "secret-nobody", s3testsPolicy)
			}),
			Entry("an inactive key", func() op.BrowserUploadCredentials {
				return v2Form(accessKeyOf("grace"), secretOf("grace"), s3testsPolicy)
			}),
		)
	})

	Context("with SigV4", func() {
		It("authenticates AWS's published SigV4 POST example", func(ctx SpecContext) {
			res, err := v.AuthenticateBrowserUpload(ctx, op.BrowserUploadCredentials{
				Algorithm: "AWS4-HMAC-SHA256", Credential: awsPostCredential, Signature: awsPostSignature, Policy: awsPostPolicy,
			})
			Expect(err).NotTo(HaveOccurred())
			Expect(res.Identity.User.UserID).To(Equal(meta.UserID{ID: "example"}))
			Expect(res.Identity.AccessKey).To(Equal(awsPostKey))
			Expect(res.Route).To(Equal(op.RouteBrowserUpload))
			Expect(res.FormSigV4).To(BeTrue(), "a SigV4 form")
		})

		It("authenticates a form aws-sdk-go-v2 presigns, as the key's user with the header path's identity", func(ctx SpecContext) {
			client := awss3.NewPresignClient(awss3.NewFromConfig(aws.Config{
				Region:      "us-east-1",
				Credentials: credentials.NewStaticCredentialsProvider(accessKeyOf("alice"), secretOf("alice"), ""),
			}))
			post, err := client.PresignPostObject(ctx, &awss3.PutObjectInput{Bucket: aws.String("b"), Key: aws.String("foo")})
			Expect(err).NotTo(HaveOccurred())
			res, err := v.AuthenticateBrowserUpload(ctx, op.BrowserUploadCredentials{
				Algorithm:  post.Values["X-Amz-Algorithm"],
				Credential: post.Values["X-Amz-Credential"],
				Signature:  post.Values["X-Amz-Signature"],
				Policy:     post.Values["policy"],
			})
			Expect(err).NotTo(HaveOccurred(), "fields %v", post.Values)
			Expect(res.Identity).To(Equal(headerIdentity(ctx, "alice")))
		})

		It("checks neither the scope's date, region nor service, nor what follows the service", func(ctx SpecContext) {
			for _, scope := range []string{
				"19700101/nowhere/sqs/aws4_request",
				"20150830/us-east-1/s3/not_aws4_request",
				"20150830/us-east-1/s3/aws4_request/extra",
			} {
				res, err := v.AuthenticateBrowserUpload(ctx, v4Form(accessKeyOf("alice")+"/"+scope, scope, secretOf("alice"), s3testsPolicy))
				Expect(err).NotTo(HaveOccurred(), "scope %q", scope)
				Expect(res.Identity.AccessKey).To(Equal(accessKeyOf("alice")), "scope %q", scope)
			}
		})

		It("reads a scope of fewer than three fields as parse_cred_scope does, a missing field taking the rest whole", func(ctx SpecContext) {
			for scope, signed := range map[string]string{
				"20150830":           "20150830/20150830/20150830",
				"20150830/us-east-1": "20150830/us-east-1/us-east-1",
				"":                   "//",
			} {
				res, err := v.AuthenticateBrowserUpload(ctx, v4Form(accessKeyOf("alice")+"/"+scope, signed, secretOf("alice"), s3testsPolicy))
				Expect(err).NotTo(HaveOccurred(), "scope %q", scope)
				Expect(res.Identity.AccessKey).To(Equal(accessKeyOf("alice")), "scope %q", scope)
			}
		})

		It("takes the key id up to the credential's first '/', a subuser's key included", func(ctx SpecContext) {
			const scope = "20150830/us-east-1/s3/aws4_request"
			res, err := v.AuthenticateBrowserUpload(ctx, v4Form("AKERINAPP/"+scope, scope, "secret-erin-app", s3testsPolicy))
			Expect(err).NotTo(HaveOccurred())
			Expect(res.Identity.AccessKey).To(Equal("AKERINAPP"))
			Expect(res.Identity.SubUser).To(Equal("erin:app"))
			Expect(res.Identity.User.UserID).To(Equal(meta.UserID{ID: "erin"}))
		})

		It("reads x-amz-credential alone, whatever AWSAccessKeyId names", func(ctx SpecContext) {
			creds := aliceV4()
			creds.AccessKey = accessKeyOf("t1$bob")
			res, err := v.AuthenticateBrowserUpload(ctx, creds)
			Expect(err).NotTo(HaveOccurred())
			Expect(res.Identity.AccessKey).To(Equal(accessKeyOf("alice")))
		})

		DescribeTable("refuses a form that does not authenticate as AccessDenied",
			func(ctx SpecContext, creds func() op.BrowserUploadCredentials) {
				res, err := v.AuthenticateBrowserUpload(ctx, creds())
				refusedAsAccessDenied(res, err, "")
			},
			Entry("a signature under another scope than the credential's", func() op.BrowserUploadCredentials {
				return v4Form(accessKeyOf("alice")+"/20150830/us-east-1/s3/aws4_request", "20150831/us-east-1/s3/aws4_request",
					secretOf("alice"), s3testsPolicy)
			}),
			Entry("another user's secret", func() op.BrowserUploadCredentials {
				const scope = "20150830/us-east-1/s3/aws4_request"
				return v4Form(accessKeyOf("alice")+"/"+scope, scope, secretOf("t1$bob"), s3testsPolicy)
			}),
			Entry("a signature in upper-case hex", func() op.BrowserUploadCredentials {
				c := aliceV4()
				c.Signature = strings.ToUpper(c.Signature)
				return c
			}),
			Entry("a signature over another policy", func() op.BrowserUploadCredentials {
				c := aliceV4()
				c.Policy = "e30="
				return c
			}),
			Entry("an unknown key", func() op.BrowserUploadCredentials {
				const scope = "20150830/us-east-1/s3/aws4_request"
				return v4Form("AKNOBODY/"+scope, scope, "secret-nobody", s3testsPolicy)
			}),
			Entry("an inactive key", func() op.BrowserUploadCredentials {
				const scope = "20150830/us-east-1/s3/aws4_request"
				return v4Form(accessKeyOf("grace")+"/"+scope, scope, secretOf("grace"), s3testsPolicy)
			}),
		)
	})

	Context("the identity", func() {
		DescribeTable("is the one the header path gives the key",
			func(ctx SpecContext, id string) {
				res, err := v.AuthenticateBrowserUpload(ctx, v2Form(accessKeyOf(id), secretOf(id), s3testsPolicy))
				Expect(err).NotTo(HaveOccurred())
				Expect(res.Identity).To(Equal(headerIdentity(ctx, id)))
			},
			Entry("a tenant's user, under the tenant", "t1$bob"),
			Entry("an admin", "dave"),
			Entry("an account's user, owning as the account", "frank"),
		)

		It("takes no rgwx-uid for a system user: the form signs nothing of the query", func(ctx SpecContext) {
			res, err := v.AuthenticateBrowserUpload(ctx, v2Form(accessKeyOf("carol"), secretOf("carol"), s3testsPolicy))
			Expect(err).NotTo(HaveOccurred())
			Expect(res.Identity.Owner).To(Equal(meta.UserOwner(meta.UserID{ID: "carol"})))
			Expect(res.Identity.Tenant).To(BeEmpty())
		})

		It("is refused for an account user whose account does not load, or with no account store", func(ctx SpecContext) {
			buf := captureLog()
			res, err := v.AuthenticateBrowserUpload(ctx, v2Form(accessKeyOf("henry"), secretOf("henry"), s3testsPolicy))
			Expect(logRecords(buf)).To(ConsistOf(HaveKeyWithValue("account_id", "RGW00000000000000009")))
			refusedAsAccessDenied(res, err, "no such account")
			res, err = auth.New(cfg, store, nil).AuthenticateBrowserUpload(ctx, v2Form(accessKeyOf("frank"), secretOf("frank"), s3testsPolicy))
			refusedAsAccessDenied(res, err, "no account store")
		})

		It("ignores a session token, as the local engine does on the header path", func(ctx SpecContext) {
			creds := v2Form(accessKeyOf("alice"), secretOf("alice"), s3testsPolicy)
			creds.SecurityToken = "not-a-token"
			res, err := v.AuthenticateBrowserUpload(ctx, creds)
			Expect(err).NotTo(HaveOccurred())
			Expect(res.Identity).To(Equal(headerIdentity(ctx, "alice")))
			v4 := aliceV4()
			v4.SecurityToken = "not-a-token"
			_, err = v.AuthenticateBrowserUpload(ctx, v4)
			Expect(err).NotTo(HaveOccurred(), "SigV4")
		})
	})

	It("authenticates with rgw_s3_auth_disable_signature_url set, which the browser-upload abstractor does not read", func(ctx SpecContext) {
		cfg.DisablePresignedURLs = true
		res, err := auth.New(cfg, store, store).AuthenticateBrowserUpload(ctx, aliceV4())
		Expect(err).NotTo(HaveOccurred())
		Expect(res.Identity.AccessKey).To(Equal(accessKeyOf("alice")))
	})

	Context("the identity", func() {
		It("carries the key's user's stored attrs, where its identity policies live", func(ctx SpecContext) {
			attrs := map[string][]byte{"user.rgw.user-policy": []byte("policies")}
			Expect(store.PutUser(ctx, &op.UserRecord{Info: user("ivan", nil), Attrs: attrs}, op.PutUserOptions{})).To(Succeed())
			asked := lookups(store)
			res, err := v.AuthenticateBrowserUpload(ctx, v2Form(accessKeyOf("ivan"), secretOf("ivan"), s3testsPolicy))
			Expect(err).NotTo(HaveOccurred())
			Expect(res.Identity.Attrs).To(Equal(attrs))
			Expect(objects(asked)).To(Equal([]string{accessKeyOf("ivan"), "ivan"}))
		})
	})

	It("ends a key lookup its client's departure cut short as a gone client's", func(ctx SpecContext) {
		rctx, cancel := context.WithCancel(ctx)
		defer cancel()
		store.Site.On(cephtap.Reads, store.Site.At(store.AccessKey(accessKeyOf("alice")))).
			Before(func(context.Context, cephtap.Op) { cancel() }).Send()
		res, err := v.AuthenticateBrowserUpload(rctx, aliceV4())
		refusedAsAccessDenied(res, err, "")
		Expect(err).To(MatchError(context.Canceled), "the protocol handler ends the request instead of answering it")
	})

	It("names none of the form's credentials in a refusal or in its log", func(ctx SpecContext) {
		buf := captureLog()
		store.Site.On(cephtap.Reads, store.Site.At(store.AccessKey(accessKeyOf("alice")))).Refuse(cephtap.ETIMEDOUT)
		creds := aliceV4()
		res, err := v.AuthenticateBrowserUpload(ctx, creds)
		refusedAsAccessDenied(res, err, "a store failure")
		Expect(err).NotTo(MatchError(radosclient.ErrTimedOut), "the store's error stays out of the answer")
		Expect(logRecords(buf)).To(ConsistOf(failedKeyLookup("RequestTimeout")))
		for _, secret := range []string{accessKeyOf("alice"), secretOf("alice"), creds.Signature, creds.Credential} {
			Expect(err.Error()).NotTo(ContainSubstring(secret))
			Expect(buf.String()).NotTo(ContainSubstring(secret))
		}
		for _, c := range []op.BrowserUploadCredentials{v2Form("AKNOBODY", "x", s3testsPolicy), v2Form(accessKeyOf("alice"), "x", s3testsPolicy)} {
			_, err := v.AuthenticateBrowserUpload(ctx, c)
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).NotTo(ContainSubstring(c.AccessKey))
			Expect(err.Error()).NotTo(ContainSubstring(c.Signature))
		}
	})
})
