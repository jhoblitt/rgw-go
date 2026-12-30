//go:build integration

package s3_test

import (
	"bytes"
	"crypto/hmac"
	"crypto/sha1" //nolint:gosec // SigV2 signs with HMAC-SHA1
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"fmt"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	v4 "github.com/aws/aws-sdk-go-v2/aws/signer/v4"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jhoblitt/rgw-go/internal/acl"
	"github.com/jhoblitt/rgw-go/internal/auth"
	"github.com/jhoblitt/rgw-go/internal/authz"
	"github.com/jhoblitt/rgw-go/internal/denc"
	"github.com/jhoblitt/rgw-go/internal/meta"
	"github.com/jhoblitt/rgw-go/internal/op"
	"github.com/jhoblitt/rgw-go/internal/s3"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephsite"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephtest"
)

// A bucket's Deny on s3:signatureAge behind the verifier, whose clock is the
// evaluator's (docs/differences.md, "A Deny reads the condition keys Amazon S3
// sets").
var _ = Describe("a Deny of old signatures behind the verifier", cephtest.CheckCluster, func() {
	for _, rel := range []denc.Release{denc.Squid, denc.Tentacle} {
		Describe("on "+rel.String(), Label(rel.String()), func() {
			const (
				host = "http://s3.example.com"
				key  = "AKALICE"
				sec  = "secret-alice"
			)
			var (
				h      *s3.Handler
				store  *cephsite.Store
				signer *v4.Signer
				creds  aws.Credentials
			)
			BeforeEach(func(ctx SpecContext) {
				signer = v4.NewSigner(func(o *v4.SignerOptions) { o.DisableURIPathEscaping = true })
				creds = aws.Credentials{AccessKeyID: key, SecretAccessKey: sec}
				store = newStore(ctx, storeConfig{Release: rel, Now: at(unverifiedNow)})
				u := meta.NewUserInfo()
				u.UserID = meta.UserID{ID: "alice"}
				u.OpMask = op.OpTypeAll
				u.AccessKeys = map[string]meta.AccessKey{key: {ID: key, Secret: sec, Active: true}}
				store.AddUser(u)
				owner := meta.UserOwner(u.UserID)
				public, err := acl.Canned(acl.Owner{ID: meta.ParseOwner("alice")}, acl.Owner{ID: meta.ParseOwner("alice")}, "public-read")
				Expect(err).NotTo(HaveOccurred())
				rec, err := store.CreateBucket(ctx, op.CreateBucketParams{
					Name: "plain", Owner: owner, Placement: meta.PlacementRule{Name: "default-placement"},
					Attrs: map[string][]byte{meta.AttrACL: encodeACL(acl.DefaultPolicy(owner, ""))},
				})
				Expect(err).NotTo(HaveOccurred())
				_, err = store.PutObject(ctx, rec, meta.ObjKey{Name: "k"}, strings.NewReader("data"),
					op.PutParams{Size: 4, Attrs: map[string][]byte{meta.AttrACL: encodeACL(public)}})
				Expect(err).NotTo(HaveOccurred())
				env := testEnv(store)
				az := authz.DefaultConfig(rel)
				az.Now = at(unverifiedNow)
				az.TrustForwardedHTTPS = true
				env.Authz = authz.New(az)
				env.Now = at(unverifiedNow)
				cfg := auth.DefaultConfig()
				cfg.Now = at(unverifiedNow)
				h = s3.NewHandler(env, auth.New(cfg, store, store), testConfig(s3.Config{}))
			})
			setDeny := func(ctx SpecContext, cond string) {
				GinkgoHelper()
				rec, err := store.GetBucket(ctx, "", "plain")
				Expect(err).NotTo(HaveOccurred())
				deny := `{"Version": "2012-10-17", "Statement": [{"Effect": "Deny", "Principal": "*", "Action": ["s3:GetObject", "s3:PutObject"],` +
					` "Resource": "arn:aws:s3:::plain/*", "Condition": ` + cond + `}]}`
				Expect(store.PutBucketAttrs(ctx, rec, map[string][]byte{op.AttrIAMPolicy: []byte(deny)}, nil)).To(Succeed())
			}
			serve := func(req *http.Request) int {
				rec := httptest.NewRecorder()
				h.ServeHTTP(rec, req)
				return rec.Code
			}
			hmacSHA1 := func(text string) string {
				m := hmac.New(sha1.New, []byte(sec))
				m.Write([]byte(text))
				return base64.StdEncoding.EncodeToString(m.Sum(nil))
			}
			get := func(ctx SpecContext, target string) *http.Request {
				return httptest.NewRequestWithContext(ctx, http.MethodGet, host+target, nil)
			}

			// presigned is a SigV4 presigned GET of plain/k signed ago before
			// the clock and good for an hour.
			presigned := func(ctx SpecContext, ago time.Duration) *http.Request {
				GinkgoHelper()
				u, _, err := signer.PresignHTTP(ctx, creds, get(ctx, "/plain/k?X-Amz-Expires=3600"), "UNSIGNED-PAYLOAD", "s3", "us-east-1", unverifiedNow.Add(-ago))
				Expect(err).NotTo(HaveOccurred())
				p, err := url.Parse(u)
				Expect(err).NotTo(HaveOccurred())
				return get(ctx, p.RequestURI())
			}
			// moved is presigned's URL with its signature in the header.
			moved := func(ctx SpecContext, ago time.Duration) *http.Request {
				GinkgoHelper()
				p := presigned(ctx, ago)
				q := p.URL.Query()
				target, _, found := strings.Cut(p.URL.RequestURI(), "&X-Amz-Signature=")
				Expect(found).To(BeTrue())
				req := get(ctx, target)
				req.Header.Set("Date", q.Get("X-Amz-Date"))
				req.Header.Set("Authorization", "AWS4-HMAC-SHA256 Credential="+q.Get("X-Amz-Credential")+
					", SignedHeaders=host, Signature="+q.Get("X-Amz-Signature"))
				return req
			}
			v4Header := func(ctx SpecContext, ago time.Duration) *http.Request {
				GinkgoHelper()
				req := get(ctx, "/plain/k")
				req.Header.Set("X-Amz-Content-Sha256", "UNSIGNED-PAYLOAD")
				Expect(signer.SignHTTP(ctx, creds, req, "UNSIGNED-PAYLOAD", "s3", "us-east-1", unverifiedNow.Add(-ago))).To(Succeed())
				return req
			}
			v2Query := func(ctx SpecContext) *http.Request {
				expires := strconv.FormatInt(unverifiedNow.Add(time.Hour).Unix(), 10)
				return get(ctx, "/plain/k?AWSAccessKeyId="+key+"&Expires="+expires+"&Signature="+
					url.QueryEscape(hmacSHA1("GET\n\n\n"+expires+"\n/plain/k")))
			}
			v2Header := func(ctx SpecContext) *http.Request {
				date := unverifiedNow.Format(http.TimeFormat)
				req := get(ctx, "/plain/k")
				req.Header.Set("Date", date)
				req.Header.Set("Authorization", "AWS "+key+":"+hmacSHA1("GET\n\n\n"+date+"\n/plain/k"))
				return req
			}
			// formUnder is alice's POST object of plain/up, signed by SigV4
			// with date as its x-amz-date and dated as its policy's condition
			// on it, or by SigV2 for an empty date.
			formUnder := func(ctx SpecContext, dated, date string) *http.Request {
				GinkgoHelper()
				fields := [][2]string{{"key", "up"}}
				conds := `{"bucket": "plain"}, ["starts-with", "$key", ""]`
				policyOf := func() string {
					return base64.StdEncoding.EncodeToString([]byte(`{"expiration": "` +
						unverifiedNow.Add(time.Hour).Format("2006-01-02T15:04:05.000Z") + `", "conditions": [` + conds + `]}`))
				}
				if date == "" {
					p := policyOf()
					fields = append(fields, [2]string{"policy", p}, [2]string{"AWSAccessKeyId", key}, [2]string{"signature", hmacSHA1(p)})
				} else {
					const scope = "20150830/us-east-1/s3/aws4_request"
					sum := []byte("AWS4" + sec)
					conds += `, ` + dated + `, ["starts-with", "$x-amz-algorithm", ""], ["starts-with", "$x-amz-credential", ""]`
					p := policyOf()
					for _, part := range append(strings.Split(scope, "/"), p) {
						m := hmac.New(sha256.New, sum)
						m.Write([]byte(part))
						sum = m.Sum(nil)
					}
					fields = append(fields, [2]string{"policy", p}, [2]string{"x-amz-algorithm", "AWS4-HMAC-SHA256"},
						[2]string{"x-amz-credential", key + "/" + scope}, [2]string{"x-amz-date", date},
						[2]string{"x-amz-signature", hex.EncodeToString(sum)})
				}
				var b bytes.Buffer
				w := multipart.NewWriter(&b)
				for _, f := range fields {
					Expect(w.WriteField(f[0], f[1])).To(Succeed())
				}
				file, err := w.CreateFormFile("file", "f")
				Expect(err).NotTo(HaveOccurred())
				fmt.Fprint(file, "data")
				Expect(w.Close()).To(Succeed())
				req := httptest.NewRequestWithContext(ctx, http.MethodPost, host+"/plain", &b)
				req.Header.Set("Content-Type", w.FormDataContentType())
				req.Header.Set("Content-Length", strconv.Itoa(b.Len()))
				return req
			}

			// form is formUnder whose policy fixes the date, as the SDKs' do.
			form := func(ctx SpecContext, date string) *http.Request {
				GinkgoHelper()
				return formUnder(ctx, `{"x-amz-date": "`+date+`"}`, date)
			}

			It("refuses the presigned URLs and the forms past its bound, and no other request", func(ctx SpecContext) {
				setDeny(ctx, `{"NumericGreaterThan": {"s3:signatureAge": 600000}}`)
				Expect(serve(presigned(ctx, 11*time.Minute))).To(Equal(403), "dated 11 minutes ago")
				Expect(serve(presigned(ctx, 0))).To(Equal(200), "dated now")
				Expect(serve(presigned(ctx, -11*time.Minute))).To(Equal(403), "dated 11 minutes ahead")
				Expect(serve(presigned(ctx, 59*time.Minute+59*time.Second))).To(Equal(403), "in its last second")
				Expect(serve(v4Header(ctx, 11*time.Minute))).To(Equal(200), "a SigV4 header 11 minutes old")
				Expect(serve(v2Query(ctx))).To(Equal(200), "a SigV2 presigned URL")
				Expect(serve(v2Header(ctx))).To(Equal(200), "a SigV2 header")
				Expect(serve(get(ctx, "/plain/k"))).To(Equal(200), "an anonymous request")

				const basic = "20060102T150405Z"
				Expect(serve(form(ctx, unverifiedNow.Add(-11*time.Minute).Format(basic)))).To(Equal(403), "a SigV4 form 11 minutes old")
				Expect(serve(form(ctx, unverifiedNow.Format(basic)))).To(Equal(204), "a SigV4 form of now")
				Expect(serve(form(ctx, ""))).To(Equal(204), "a SigV2 form")
			})

			// docs/differences.md, "A Deny reads the condition keys Amazon S3
			// sets".
			It("refuses under a Deny of old TLS a request whose trusted proxy says more than http", func(ctx SpecContext) {
				setDeny(ctx, `{"NumericLessThan": {"s3:TlsVersion": "1.2"}}`)
				for forwarded, want := range map[string]int{
					"": 200, "for=1.2.3.4;proto=http": 200, "for=1.2.3.4;proto=https": 403, "for=1.2.3.4": 403,
					"for=1.2.3.4 proto=https": 403, "for=1.2.3.4\tproto=https": 403, "for=1.2.3.4&proto=https": 403,
					"for=1.2.3.4|proto=https": 403, "for=1.2.3.4:proto=https": 403, "for=1.2.3.4/proto=https": 403,
					"pr%6fto=https": 403, "proto\u00a0=https": 403,
				} {
					req := v4Header(ctx, 0)
					if forwarded != "" {
						req.Header.Set("Forwarded", forwarded)
					}
					Expect(serve(req)).To(Equal(want), "Forwarded: %q", forwarded)
				}
			})

			// Its holder could otherwise shed the age (docs/differences.md, "A
			// request that carries a presigned URL's parameters is not
			// authenticated by its Authorization header"). A policy that
			// cannot be read refuses every request it is read for with a 403.
			It("refuses a presigned URL's signature sent in the header before any policy is read", func(ctx SpecContext) {
				for _, cond := range []string{`{"NumericGreaterThan": {"s3:signatureAge": 600000}}`, `{"NumericLessThan": {"s3:signatureAge": 0}}`, "not a policy"} {
					setDeny(ctx, cond)
					for _, ago := range []time.Duration{0, 11 * time.Minute} {
						Expect(serve(moved(ctx, ago))).To(Equal(400), "dated %s ago, under %s", ago, cond)
					}
				}
				Expect(serve(presigned(ctx, 0))).To(Equal(403), "the policy cannot be read")
			})

			It("refuses a SigV4 form whose signing time its signature does not tell", func(ctx SpecContext) {
				const prefix, whole = `["starts-with", "$x-amz-date", "20150830T"]`, "20150830T123600Z"
				forms := map[string][2]string{
					"a dated prefix and a junk suffix": {prefix, whole + "junk"},
					"a fresh date under a prefix":      {prefix, whole},
					"a date under any prefix":          {`["starts-with", "$x-amz-date", ""]`, whole},
					"text its policy fixes":            {`{"x-amz-date": "now"}`, "now"},
				}
				for _, cond := range []string{
					`{"NumericGreaterThan": {"s3:signatureAge": 600000}}`, `{"NumericLessThan": {"s3:signatureAge": 1}}`,
					`{"NumericEquals": {"s3:signatureAge": 7}}`,
				} {
					setDeny(ctx, cond)
					for name, f := range forms {
						Expect(serve(formUnder(ctx, f[0], f[1]))).To(Equal(403), "%s, under %s", name, cond)
					}
				}
				setDeny(ctx, `{"StringEquals": {"s3:authType": "REST-HEADER"}}`)
				for name, f := range forms {
					Expect(serve(formUnder(ctx, f[0], f[1]))).To(Equal(204), "%s, under a Deny on another key", name)
				}
			})

			It("refuses a signed request whose own date does not read, before any policy", func(ctx SpecContext) {
				setDeny(ctx, `{"NumericGreaterThan": {"s3:signatureAge": 600000}}`)
				for _, dated := range []string{"", "20150830T123600Zjunk", "junk"} {
					q := presigned(ctx, 0)
					vals := q.URL.Query()
					vals.Set("X-Amz-Date", dated)
					Expect(serve(get(ctx, "/plain/k?"+vals.Encode()))).To(Equal(403), "a SigV4 URL dated %q", dated)
					hdr := v4Header(ctx, 0)
					hdr.Header.Set("X-Amz-Date", dated)
					Expect(serve(hdr)).To(Equal(403), "a SigV4 header dated %q", dated)
					old := v2Header(ctx)
					old.Header.Set("Date", dated)
					Expect(serve(old)).To(Equal(403), "a SigV2 header dated %q", dated)
					Expect(serve(get(ctx, "/plain/k?AWSAccessKeyId="+key+"&Expires="+url.QueryEscape(dated)+"&Signature="+
						url.QueryEscape(hmacSHA1("GET\n\n\n"+dated+"\n/plain/k"))))).To(Equal(403), "a SigV2 URL that expires at %q", dated)
				}
			})

			It("reads SigV2's age as zero, and none on a header-signed or an anonymous request", func(ctx SpecContext) {
				setDeny(ctx, `{"NumericEquals": {"s3:signatureAge": 0}}`)
				Expect(serve(v2Query(ctx))).To(Equal(403), "a SigV2 presigned URL")
				Expect(serve(form(ctx, ""))).To(Equal(403), "a SigV2 form")
				Expect(serve(v2Header(ctx))).To(Equal(200), "a SigV2 header")
				Expect(serve(v4Header(ctx, 0))).To(Equal(200), "a SigV4 header")
				setDeny(ctx, `{"NumericNotEquals": {"s3:signatureAge": 0}}`)
				Expect(serve(v2Query(ctx))).To(Equal(200), "a SigV2 presigned URL, under the negated operator")
				Expect(serve(v4Header(ctx, 0))).To(Equal(403), "a SigV4 header, under the negated operator")
				Expect(serve(get(ctx, "/plain/k"))).To(Equal(403), "an anonymous request, under the negated operator")
			})
		})
	}
})
