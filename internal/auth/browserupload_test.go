package auth_test

import (
	"context"
	"crypto/hmac"
	"crypto/sha1" //nolint:gosec // SigV2 signs with HMAC-SHA1
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"fmt"
	"net/http"
	"strings"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jhoblitt/rgw-go/internal/auth"
	"github.com/jhoblitt/rgw-go/internal/op"
	"github.com/jhoblitt/rgw-go/internal/op/opfakes"
	"github.com/jhoblitt/rgw-go/internal/testutil/storeless"
)

// AWS's SigV4 POST example
// (https://docs.aws.amazon.com/AmazonS3/latest/API/sigv4-post-example.html):
// its key, secret, credential, base64 policy and signature.
const (
	awsPostKey        = "AKIAIOSFODNN7EXAMPLE"
	awsPostSecret     = "wJalrXUtnFEMI/K7MDENG/bPxRfiCYEXAMPLEKEY"
	awsPostCredential = "AKIAIOSFODNN7EXAMPLE/20151229/us-east-1/s3/aws4_request"
	awsPostPolicy     = "eyAiZXhwaXJhdGlvbiI6ICIyMDE1LTEyLTMwVDEyOjAwOjAwLjAwMFoiLA0KICAiY29uZGl0aW9ucyI6IFsNCiAgICB7ImJ1Y2tldCI6ICJzaWd2NGV4YW1wbGVidWNrZXQifSwNCiAgICBbInN0YXJ0cy13aXRoIiwgIiRrZXkiLCAidXNlci91c2VyMS8iXSwNCiAgICB7ImFjbCI6ICJwdWJsaWMtcmVhZCJ9LA0KICAgIHsic3VjY2Vzc19hY3Rpb25fcmVkaXJlY3QiOiAiaHR0cDovL3NpZ3Y0ZXhhbXBsZWJ1Y2tldC5zMy5hbWF6b25hd3MuY29tL3N1Y2Nlc3NmdWxfdXBsb2FkLmh0bWwifSwNCiAgICBbInN0YXJ0cy13aXRoIiwgIiRDb250ZW50LVR5cGUiLCAiaW1hZ2UvIl0sDQogICAgeyJ4LWFtei1tZXRhLXV1aWQiOiAiMTQzNjUxMjM2NTEyNzQifSwNCiAgICB7IngtYW16LXNlcnZlci1zaWRlLWVuY3J5cHRpb24iOiAiQUVTMjU2In0sDQogICAgWyJzdGFydHMtd2l0aCIsICIkeC1hbXotbWV0YS10YWciLCAiIl0sDQoNCiAgICB7IngtYW16LWNyZWRlbnRpYWwiOiAiQUtJQUlPU0ZPRE5ON0VYQU1QTEUvMjAxNTEyMjkvdXMtZWFzdC0xL3MzL2F3czRfcmVxdWVzdCJ9LA0KICAgIHsieC1hbXotYWxnb3JpdGhtIjogIkFXUzQtSE1BQy1TSEEyNTYifSwNCiAgICB7IngtYW16LWRhdGUiOiAiMjAxNTEyMjlUMDAwMDAwWiIgfQ0KICBdDQp9"
	awsPostSignature  = "8afdbf4008c03f22c2cd3cdb72e4afbb1f6a588f3255ac628749a66d7f09699e"
)

// s3testsPolicy and its signatures under alice's and carol's secrets are
// SigV2 form vectors computed outside Go, by Python's hmac, as s3-tests'
// test_s3.py signs a form: base64 of HMAC-SHA1 of the base64 policy.
// s3testsCRLFSignature signs the policy followed by a CRLF.
const (
	s3testsPolicy         = "eyJleHBpcmF0aW9uIjogIjIwMTUtMDgtMzBUMTM6MzY6MDBaIiwgImNvbmRpdGlvbnMiOiBbeyJidWNrZXQiOiAiYiJ9LCBbInN0YXJ0cy13aXRoIiwgIiRrZXkiLCAiZm9vIl0sIHsiYWNsIjogInByaXZhdGUifSwgWyJjb250ZW50LWxlbmd0aC1yYW5nZSIsIDAsIDEwMjRdXX0="
	s3testsAliceSignature = "YLXlDXCBzbGLZaboypMPiYnavrE="
	s3testsCarolSignature = "+UI9DPCVvaK2TLvzcO+RqplEVO4="
	s3testsCRLFSignature  = "JYwngcH09Uptie1jnrM4yqtTFZ0="
)

// v2Form is a SigV2 form's credentials for key, signed with secret over
// policy.
func v2Form(key, secret, policy string) op.BrowserUploadCredentials {
	h := hmac.New(sha1.New, []byte(secret))
	h.Write([]byte(policy))
	return op.BrowserUploadCredentials{AccessKey: key, Signature: base64.StdEncoding.EncodeToString(h.Sum(nil)), Policy: policy}
}

// v4Form is a SigV4 form's credentials naming credential, signed with
// secret over policy under the signing key of signScope, AWS's derivation:
// HMAC-SHA256 down the scope's date, region and service, then
// aws4_request.
func v4Form(credential, signScope, secret, policy string) op.BrowserUploadCredentials {
	mac := func(key []byte, msg string) []byte {
		h := hmac.New(sha256.New, key)
		h.Write([]byte(msg))
		return h.Sum(nil)
	}
	f := strings.SplitN(signScope, "/", 4)
	for len(f) < 3 {
		f = append(f, "")
	}
	k := mac(mac(mac(mac([]byte("AWS4"+secret), f[0]), f[1]), f[2]), "aws4_request")
	return op.BrowserUploadCredentials{
		Algorithm: "AWS4-HMAC-SHA256", Credential: credential, Signature: hex.EncodeToString(mac(k, policy)), Policy: policy,
	}
}

// aliceV4 is a SigV4 form of alice's over the s3-tests policy.
func aliceV4() op.BrowserUploadCredentials {
	const scope = "20150830/us-east-1/s3/aws4_request"
	return v4Form(accessKeyOf("alice")+"/"+scope, scope, secretOf("alice"), s3testsPolicy)
}

// refusedAsAccessDenied asserts a refused browser upload: get_policy answers
// every failed authentication -EACCES, and no result stands in for one.
func refusedAsAccessDenied(res *op.AuthResult, err error, what string) {
	GinkgoHelper()
	Expect(err).To(HaveOccurred(), what)
	Expect(op.AsError(err)).To(SatisfyAll(
		HaveField("Code", "AccessDenied"), HaveField("Status", http.StatusForbidden), HaveField("Message", ""),
	), what)
	Expect(res).To(BeNil(), what)
}

var _ = Describe("Verifier.AuthenticateBrowserUpload", func() {
	var (
		cfg auth.Config
		v   *auth.Verifier
	)

	BeforeEach(func() {
		cfg = auth.DefaultConfig()
		cfg.Now = fixedNow
		v = auth.New(cfg, nil, nil)
	})

	Context("with SigV2", func() {
		DescribeTable("refuses a form that does not authenticate as AccessDenied",
			func(ctx SpecContext, creds func() op.BrowserUploadCredentials) {
				res, err := v.AuthenticateBrowserUpload(ctx, creds())
				refusedAsAccessDenied(res, err, "")
			},
			Entry("an empty signature", storeless.Spec, func() op.BrowserUploadCredentials {
				return op.BrowserUploadCredentials{AccessKey: accessKeyOf("alice"), Policy: s3testsPolicy}
			}),
			Entry("an empty access key", storeless.Spec, func() op.BrowserUploadCredentials {
				c := v2Form(accessKeyOf("alice"), secretOf("alice"), s3testsPolicy)
				c.AccessKey = ""
				return c
			}),
			Entry("no field at all", storeless.Spec, func() op.BrowserUploadCredentials { return op.BrowserUploadCredentials{} }),
			Entry("a key holding a NUL", storeless.Spec, func() op.BrowserUploadCredentials {
				return v2Form(accessKeyOf("alice")+"\x00", secretOf("alice"), s3testsPolicy)
			}),
			Entry("SigV4's fields alone", storeless.Spec, func() op.BrowserUploadCredentials {
				c := aliceV4()
				c.Algorithm = ""
				return c
			}),
		)
	})

	Context("with SigV4", func() {
		It("signs as these specs do: their signer reproduces AWS's example", storeless.Spec, func() {
			Expect(v4Form(awsPostCredential, "20151229/us-east-1/s3/aws4_request", awsPostSecret, awsPostPolicy).Signature).
				To(Equal(awsPostSignature))
		})

		DescribeTable("refuses a form that does not authenticate as AccessDenied",
			func(ctx SpecContext, creds func() op.BrowserUploadCredentials) {
				res, err := v.AuthenticateBrowserUpload(ctx, creds())
				refusedAsAccessDenied(res, err, "")
			},
			Entry("an empty signature", storeless.Spec, func() op.BrowserUploadCredentials {
				c := aliceV4()
				c.Signature = ""
				return c
			}),
			Entry("an empty credential", storeless.Spec, func() op.BrowserUploadCredentials {
				c := aliceV4()
				c.Credential = ""
				return c
			}),
			Entry("a credential with an empty key id", storeless.Spec, func() op.BrowserUploadCredentials {
				const scope = "20150830/us-east-1/s3/aws4_request"
				return v4Form("/"+scope, scope, secretOf("alice"), s3testsPolicy)
			}),
			Entry("a credential with no '/', signed as radosgw takes it, whole as the key id and the scope", storeless.Spec, func() op.BrowserUploadCredentials {
				k := accessKeyOf("alice")
				return v4Form(k, k+"/"+k+"/"+k, secretOf("alice"), s3testsPolicy)
			}),
			Entry("SigV2's fields alone", storeless.Spec, func() op.BrowserUploadCredentials {
				c := v2Form(accessKeyOf("alice"), secretOf("alice"), s3testsPolicy)
				c.Algorithm = "AWS4-HMAC-SHA256"
				return c
			}),
		)
	})

	Context("the identity", func() {
		It("carries the key's user's stored attrs, where its identity policies live", storeless.Spec, func(ctx SpecContext) {
			rec := &op.UserRecord{Info: user("alice", nil), Attrs: map[string][]byte{"user.rgw.user-policy": []byte("policies")}}
			users := &opfakes.FakeUserStore{}
			users.GetUserByAccessKeyReturns(rec, nil)
			res, err := auth.New(cfg, users, nil).AuthenticateBrowserUpload(ctx, v2Form(accessKeyOf("alice"), secretOf("alice"), s3testsPolicy))
			Expect(err).NotTo(HaveOccurred())
			Expect(res.Identity.Attrs).To(Equal(rec.Attrs))
			_, key := users.GetUserByAccessKeyArgsForCall(0)
			Expect(key).To(Equal(accessKeyOf("alice")))
		})
	})

	It("refuses an empty key id or signature before it looks the key up, as AWSEngine::authenticate does", storeless.Spec, func(ctx SpecContext) {
		users := &opfakes.FakeUserStore{}
		users.GetUserByAccessKeyReturns(nil, op.ErrNoSuchUser)
		verifier := auth.New(cfg, users, nil)
		for what, creds := range map[string]op.BrowserUploadCredentials{
			"SigV2 without a signature":    {AccessKey: accessKeyOf("alice"), Policy: s3testsPolicy},
			"SigV2 without a key":          {Signature: s3testsAliceSignature, Policy: s3testsPolicy},
			"SigV4 without a signature":    {Algorithm: "AWS4-HMAC-SHA256", Credential: accessKeyOf("alice") + "/20150830/us-east-1/s3/aws4_request", Policy: s3testsPolicy},
			"SigV4 with an empty key id":   {Algorithm: "AWS4-HMAC-SHA256", Credential: "/20150830/us-east-1/s3/aws4_request", Signature: "00", Policy: s3testsPolicy},
			"SigV4 with a credential of /": {Algorithm: "AWS4-HMAC-SHA256", Credential: "/", Signature: "00", Policy: s3testsPolicy},
		} {
			res, err := verifier.AuthenticateBrowserUpload(ctx, creds)
			refusedAsAccessDenied(res, err, what)
		}
		Expect(users.GetUserByAccessKeyCallCount()).To(BeZero())
	})

	It("is refused when rgw_s3_auth_use_rados leaves no backend", storeless.Spec, func(ctx SpecContext) {
		cfg.UseRados = false
		res, err := auth.New(cfg, nil, nil).AuthenticateBrowserUpload(ctx, v2Form(accessKeyOf("alice"), secretOf("alice"), s3testsPolicy))
		refusedAsAccessDenied(res, err, "SigV2")
		res, err = auth.New(cfg, nil, nil).AuthenticateBrowserUpload(ctx, aliceV4())
		refusedAsAccessDenied(res, err, "SigV4")
	})

	It("ends a key lookup its client's departure cut short as a gone client's", storeless.Spec, func(ctx SpecContext) {
		rctx, cancel := context.WithCancel(ctx)
		defer cancel()
		users := &opfakes.FakeUserStore{}
		users.GetUserByAccessKeyStub = func(ctx context.Context, _ string) (*op.UserRecord, error) {
			cancel()
			return nil, fmt.Errorf("reading users.keys/AKALICE: %w", ctx.Err())
		}
		res, err := auth.New(cfg, users, nil).AuthenticateBrowserUpload(rctx, aliceV4())
		refusedAsAccessDenied(res, err, "")
		Expect(err).To(MatchError(context.Canceled), "the protocol handler ends the request instead of answering it")
	})
})
