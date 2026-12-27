//go:build integration

package driver_test

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/md5"  //nolint:gosec // Content-MD5
	"crypto/sha1" //nolint:gosec // the form's Signature V2
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"fmt"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strconv"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	v4 "github.com/aws/aws-sdk-go-v2/aws/signer/v4"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jhoblitt/rgw-go/internal/admin"
	"github.com/jhoblitt/rgw-go/internal/auth"
	"github.com/jhoblitt/rgw-go/internal/authz"
	"github.com/jhoblitt/rgw-go/internal/cephconf"
	"github.com/jhoblitt/rgw-go/internal/denc"
	"github.com/jhoblitt/rgw-go/internal/meta"
	"github.com/jhoblitt/rgw-go/internal/op"
	"github.com/jhoblitt/rgw-go/internal/s3"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephtest"
)

// afterAuth runs then once a request has authenticated, before it goes on.
type afterAuth struct {
	s3.Authenticator
	then func()
}

func (a afterAuth) Authenticate(ctx context.Context, r *http.Request, payloads op.PayloadForms) (*op.AuthResult, error) {
	res, err := a.Authenticator.Authenticate(ctx, r, payloads)
	if err == nil && !res.Identity.Anonymous {
		a.then()
	}
	return res, err
}

func (a afterAuth) AuthenticateBrowserUpload(ctx context.Context, creds op.BrowserUploadCredentials) (*op.AuthResult, error) {
	res, err := a.Authenticator.AuthenticateBrowserUpload(ctx, creds)
	if err == nil {
		a.then()
	}
	return res, err
}

// userWrite is a request of a user's that writes. A judged one judges the user
// again when it writes.
type userWrite struct {
	name, method, target, body string
	header                     map[string]string
	judged                     bool
}

// ask sends r signed with id's key, and runs then once it has authenticated.
func (w *suspendWorld) ask(ctx context.Context, rel denc.Release, id string, r userWrite, then func()) *httptest.ResponseRecorder {
	GinkgoHelper()
	env := w.s.Env()
	env.Authz, env.Metrics = authz.New(authz.DefaultConfig(rel)), op.NopMetrics{}
	env.Conf = cephconf.NewOptions(cephconf.MapGetter{"rgw_enable_static_website": "true"})
	verifier := afterAuth{auth.New(auth.DefaultConfig(), w.s, w.s), then}
	var h http.Handler = s3.NewHandler(env, verifier, s3.Config{})
	if id == "ann" {
		h = admin.NewHandler(env, verifier, admin.Config{Prefix: "admin"})
	}
	req := httptest.NewRequestWithContext(ctx, r.method, "http://127.0.0.1"+r.target, bytes.NewReader([]byte(r.body)))
	for k, v := range r.header {
		req.Header.Set(k, v)
	}
	if r.header["Content-Type"] == "" {
		sum := sha256.Sum256([]byte(r.body))
		hash := hex.EncodeToString(sum[:])
		req.Header.Set("X-Amz-Content-Sha256", hash)
		if r.body != "" {
			sum := md5.Sum([]byte(r.body)) //nolint:gosec // Content-MD5
			req.Header.Set("Content-MD5", base64.StdEncoding.EncodeToString(sum[:]))
		}
		creds := aws.Credentials{AccessKeyID: "AK" + id, SecretAccessKey: "SK" + id}
		Expect(v4.NewSigner().SignHTTP(ctx, creds, req, hash, "s3", "us-east-1", time.Now())).To(Succeed())
		if r.method != http.MethodDelete {
			req.Header.Set("Content-Length", strconv.Itoa(len(r.body))) // as a server has it
		}
	}
	got := httptest.NewRecorder()
	h.ServeHTTP(got, req)
	return got
}

// must is ask of a user who is not suspended, answered with success.
func (w *suspendWorld) must(ctx context.Context, rel denc.Release, id string, r userWrite) *httptest.ResponseRecorder {
	GinkgoHelper()
	got := w.ask(ctx, rel, id, r, func() {})
	Expect(got.Code).To(BeNumerically("<", 300), "%s: %s", r.name, got.Body)
	return got
}

// overSuspension sends r of id's, whom an administrator suspends once it has
// authenticated, and checks its answer. id is enabled again then, and a judged
// request sent once more, to see that only the suspension refused it.
func (w *suspendWorld) overSuspension(ctx context.Context, rel denc.Release, id string, r userWrite) {
	GinkgoHelper()
	held := false
	got := w.ask(ctx, rel, id, r, func() {
		held = true
		Expect(w.send(ctx, w.s, "root", http.MethodPost, "/admin/user?suspended=true&uid="+id)).To(Equal("200"))
	})
	Expect(held).To(BeTrue(), "%s: %s", r.name, got.Body)
	if r.judged {
		Expect(got.Code).To(Equal(http.StatusForbidden), "%s: %s", r.name, got.Body)
		Expect(got.Body.String()).To(Or(ContainSubstring("<Code>UserSuspended<"), ContainSubstring(`"Code":"UserSuspended"`)), r.name)
	} else {
		Expect(got.Code).To(BeNumerically("<", 300), "%s: %s", r.name, got.Body)
	}
	Expect(w.send(ctx, w.s, "root", http.MethodPost, "/admin/user?suspended=false&uid="+id)).To(Equal("200"))
	if r.judged && r.name != "CreateBucket" {
		w.must(ctx, rel, id, r)
	}
}

// browserForm is bob's POST of an object into b.
func browserForm() userWrite {
	GinkgoHelper()
	policy := base64.StdEncoding.EncodeToString([]byte(`{"expiration":"` + time.Now().Add(time.Hour).UTC().Format("2006-01-02T15:04:05.000Z") +
		`","conditions":[{"bucket":"b"},["starts-with","$key",""]]}`))
	mac := hmac.New(sha1.New, []byte("SKbob"))
	mac.Write([]byte(policy))
	var body bytes.Buffer
	m := multipart.NewWriter(&body)
	for _, f := range [][2]string{{"key", "form"}, {"AWSAccessKeyId", "AKbob"}, {"policy", policy}, {"signature", base64.StdEncoding.EncodeToString(mac.Sum(nil))}} {
		Expect(m.WriteField(f[0], f[1])).To(Succeed())
	}
	file, err := m.CreateFormFile("file", "f")
	Expect(err).NotTo(HaveOccurred())
	_, err = file.Write([]byte("v"))
	Expect(err).NotTo(HaveOccurred())
	Expect(m.Close()).To(Succeed())
	return userWrite{name: "PostObject", method: http.MethodPost, target: "/b", body: body.String(), header: map[string]string{"Content-Type": m.FormDataContentType()}}
}

var uploadIDOf = regexp.MustCompile(`<UploadId>([^<]+)</UploadId>`)

var _ = Describe("the writes of a user suspended once the request has authenticated", cephtest.CheckCluster, func() {
	const (
		aclOfBob = `<AccessControlPolicy><Owner><ID>%s</ID></Owner><AccessControlList><Grant><Grantee xmlns:xsi="http://www.w3.org/2001/XMLSchema-instance" ` +
			`xsi:type="Group"><URI>http://acs.amazonaws.com/groups/global/AllUsers</URI></Grantee><Permission>READ</Permission></Grant></AccessControlList></AccessControlPolicy>`
		tagging   = `<Tagging><TagSet><Tag><Key>k</Key><Value>v</Value></Tag></TagSet></Tagging>`
		policyFor = `{"Version":"2012-10-17","Statement":[{"Effect":"Allow","Principal":{"AWS":"arn:aws:iam:::user/bob"},"Action":"s3:*","Resource":["arn:aws:s3:::%[1]s","arn:aws:s3:::%[1]s/*"]}]}`
	)
	for _, rel := range []denc.Release{denc.Squid, denc.Tentacle} {
		Context(fmt.Sprintf("on %v", rel), cephtest.On(rel), func() {
			// Every op of the S3 API whose OpMask writes or deletes, in another owner's
			// bucket: the user's own are suspended with the user.
			It("are refused where they change a bucket's settings or an object's ACL, and done where they write objects", func(ctx SpecContext) {
				w := newSuspendWorld(ctx)
				for _, b := range []string{"locked", "gone"} {
					r := userWrite{name: "create " + b, method: http.MethodPut, target: "/" + b}
					if b == "locked" {
						r.header = map[string]string{"X-Amz-Bucket-Object-Lock-Enabled": "true"}
					}
					w.must(ctx, rel, "bob", r)
				}
				for _, b := range []string{"b", "locked", "gone"} {
					Expect(w.link(ctx, "carol", b, "")).To(Succeed())
					rec, err := w.other.GetBucketUncached(ctx, "", b)
					Expect(err).NotTo(HaveOccurred())
					rec.Info.Quota = meta.Quota{Enabled: true, MaxSize: -1, MaxObjects: -1}
					Expect(w.other.PutBucketInfo(ctx, rec)).To(Succeed())
					Expect(w.other.PutBucketAttrs(ctx, rec, map[string][]byte{op.AttrIAMPolicy: fmt.Appendf(nil, policyFor, b)}, nil)).To(Succeed())
					Eventually(func() []byte {
						rec, err := w.s.GetBucket(ctx, "", b)
						Expect(err).NotTo(HaveOccurred())
						return rec.Attrs[op.AttrIAMPolicy]
					}).WithTimeout(soon).ShouldNot(BeEmpty())
				}
				put, del, post := http.MethodPut, http.MethodDelete, http.MethodPost
				for _, target := range []string{"/b/o", "/b/dead", "/b/dead2", "/locked/o"} {
					w.must(ctx, rel, "bob", userWrite{name: "put " + target, method: put, target: target, body: "v"})
				}
				begin := func(key string) string {
					GinkgoHelper()
					got := w.must(ctx, rel, "bob", userWrite{name: "begin", method: post, target: "/b/" + key + "?uploads"})
					return uploadIDOf.FindStringSubmatch(got.Body.String())[1]
				}
				up, dropped := begin("up"), begin("dropped")
				part := w.must(ctx, rel, "bob", userWrite{name: "part", method: put, target: "/b/up?partNumber=1&uploadId=" + up, body: "v"}).Header()["ETag"][0] //nolint:staticcheck // the handler sets the name as radosgw spells it
				until := time.Now().Add(time.Hour).UTC().Format(time.RFC3339)

				for _, r := range []userWrite{
					{name: "CreateBucket", method: put, target: "/nnn", judged: true},

					{name: "PutBucketAcl", method: put, target: "/b?acl", body: fmt.Sprintf(aclOfBob, "carol"), judged: true},
					{name: "PutBucketTagging", method: put, target: "/b?tagging", body: tagging, judged: true},
					{name: "DeleteBucketTagging", method: del, target: "/b?tagging", judged: true},
					{name: "PutBucketVersioning", method: put, target: "/b?versioning", body: `<VersioningConfiguration><Status>Suspended</Status></VersioningConfiguration>`, judged: true},
					{name: "PutBucketCors", method: put, target: "/b?cors", body: `<CORSConfiguration><CORSRule><AllowedMethod>GET</AllowedMethod><AllowedOrigin>*</AllowedOrigin></CORSRule></CORSConfiguration>`, judged: true},
					{name: "DeleteBucketCors", method: del, target: "/b?cors", judged: true},
					{name: "PutBucketLifecycle", method: put, target: "/b?lifecycle", body: `<LifecycleConfiguration><Rule><ID>r</ID><Filter><Prefix>x/</Prefix></Filter><Status>Enabled</Status><Expiration><Days>900</Days></Expiration></Rule></LifecycleConfiguration>`, judged: true},
					{name: "DeleteBucketLifecycle", method: del, target: "/b?lifecycle", judged: true},
					{name: "PutBucketEncryption", method: put, target: "/b?encryption", body: `<ServerSideEncryptionConfiguration><Rule><ApplyServerSideEncryptionByDefault><SSEAlgorithm>AES256</SSEAlgorithm></ApplyServerSideEncryptionByDefault></Rule></ServerSideEncryptionConfiguration>`, judged: true},
					{name: "DeleteBucketEncryption", method: del, target: "/b?encryption", judged: true},
					{name: "PutBucketWebsite", method: put, target: "/b?website", body: `<WebsiteConfiguration><IndexDocument><Suffix>i.html</Suffix></IndexDocument></WebsiteConfiguration>`, judged: true},
					{name: "DeleteBucketWebsite", method: del, target: "/b?website", judged: true},
					{name: "PutBucketOwnershipControls", method: put, target: "/b?ownershipControls", body: `<OwnershipControls><Rule><ObjectOwnership>ObjectWriter</ObjectOwnership></Rule></OwnershipControls>`, judged: true},
					{name: "DeleteBucketOwnershipControls", method: del, target: "/b?ownershipControls", judged: true},
					{name: "PutPublicAccessBlock", method: put, target: "/b?publicAccessBlock", body: `<PublicAccessBlockConfiguration><BlockPublicAcls>false</BlockPublicAcls></PublicAccessBlockConfiguration>`, judged: true},
					{name: "DeletePublicAccessBlock", method: del, target: "/b?publicAccessBlock", judged: true},
					{name: "PutObjectLockConfiguration", method: put, target: "/locked?object-lock", body: `<ObjectLockConfiguration><ObjectLockEnabled>Enabled</ObjectLockEnabled></ObjectLockConfiguration>`, judged: true},
					{name: "PutObjectAcl", method: put, target: "/b/o?acl", body: fmt.Sprintf(aclOfBob, "bob"), judged: true},

					{name: "PutObject", method: put, target: "/b/new", body: "v"},
					browserForm(),
					{name: "CopyObject", method: put, target: "/b/copy", header: map[string]string{"X-Amz-Copy-Source": "/b/o"}},
					{name: "CreateMultipartUpload", method: post, target: "/b/other?uploads"},
					{name: "UploadPart", method: put, target: "/b/dropped?partNumber=1&uploadId=" + dropped, body: "v"},
					{name: "UploadPartCopy", method: put, target: "/b/dropped?partNumber=2&uploadId=" + dropped, header: map[string]string{"X-Amz-Copy-Source": "/b/o"}},
					{name: "AbortMultipartUpload", method: del, target: "/b/dropped?uploadId=" + dropped},
					{name: "CompleteMultipartUpload", method: post, target: "/b/up?uploadId=" + up, body: `<CompleteMultipartUpload><Part><PartNumber>1</PartNumber><ETag>` + part + `</ETag></Part></CompleteMultipartUpload>`},
					{name: "PutObjectTagging", method: put, target: "/b/o?tagging", body: tagging},
					{name: "DeleteObjectTagging", method: del, target: "/b/o?tagging"},
					{name: "PutObjectRetention", method: put, target: "/locked/o?retention", body: `<Retention><Mode>GOVERNANCE</Mode><RetainUntilDate>` + until + `</RetainUntilDate></Retention>`},
					{name: "PutObjectLegalHold", method: put, target: "/locked/o?legal-hold", body: `<LegalHold><Status>ON</Status></LegalHold>`},
					{name: "DeleteObject", method: del, target: "/b/dead"},
					{name: "DeleteObjects", method: post, target: "/b?delete", body: `<Delete><Object><Key>dead2</Key></Object></Delete>`},
					{name: "DeleteBucket", method: del, target: "/gone"},

					{name: "PutBucketPolicy", method: put, target: "/b?policy", body: fmt.Sprintf(policyFor, "b"), judged: true},
					{name: "DeleteBucketPolicy", method: del, target: "/b?policy", judged: true},
				} {
					By(r.name)
					w.overSuspension(ctx, rel, "bob", r)
				}
				Expect(w.bucketSuspended(ctx, "nnn")).To(BeFalse(), "the enable of its owner opened it")
			})

			// Every admin route that writes. The metadata put, the one with a body, is
			// judged again once that is in.
			It("are done in the admin API", func(ctx SpecContext) {
				w := newSuspendWorld(ctx)
				ann := meta.NewUserInfo()
				ann.UserID, ann.DisplayName, ann.Admin = meta.UserID{ID: "ann"}, "ann", 1
				ann.AccessKeys = map[string]meta.AccessKey{"AKann": {ID: "AKann", Secret: "SKann", Active: true}}
				seedUser(w.c, ann, nil, meta.ObjVersion{Ver: 1, Tag: "ann"})
				for _, b := range []string{"xxx", "yyy"} {
					w.must(ctx, rel, "bob", userWrite{name: "create " + b, method: http.MethodPut, target: "/" + b})
				}
				w.must(ctx, rel, "bob", userWrite{name: "put", method: http.MethodPut, target: "/xxx/k", body: "v"})
				const acct = "RGW00000000000000077"
				put, del, post := http.MethodPut, http.MethodDelete, http.MethodPost
				for _, r := range []userWrite{
					{name: "create_user", method: put, target: "/admin/user?uid=zed&display-name=zed"},
					{name: "modify_user", method: post, target: "/admin/user?uid=zed&display-name=zeb"},
					{name: "create_subuser", method: put, target: "/admin/user?subuser=zed:s&uid=zed&access=read"},
					{name: "modify_subuser", method: post, target: "/admin/user?subuser=zed:s&uid=zed&access=full"},
					{name: "remove_subuser", method: del, target: "/admin/user?subuser=zed:s&uid=zed"},
					{name: "create_access_key", method: put, target: "/admin/user?key&uid=zed&access-key=ZK&secret-key=ZS"},
					{name: "remove_access_key", method: del, target: "/admin/user?key&uid=zed&access-key=ZK"},
					{name: "add_user_caps", method: put, target: "/admin/user?caps&uid=zed&user-caps=users%3Dread"},
					{name: "remove_user_caps", method: del, target: "/admin/user?caps&uid=zed&user-caps=users%3Dread"},
					{name: "set_quota_info", method: put, target: "/admin/user?quota&uid=zed&quota-type=user&max-objects=5&enabled=true"},
					{name: "put_ratelimit_info", method: post, target: "/admin/ratelimit?ratelimit-scope=user&uid=zed&max-read-ops=9&enabled=true"},
					{name: "link_bucket", method: put, target: "/admin/bucket?bucket=xxx&uid=zed"},
					{name: "set_bucket_quota", method: put, target: "/admin/bucket?quota&bucket=xxx&uid=zed&max-objects=5&enabled=true"},
					{name: "check_bucket_index", method: http.MethodGet, target: "/admin/bucket?index&bucket=xxx&fix=true"},
					{name: "remove_object", method: del, target: "/admin/bucket?object=k&bucket=xxx"},
					{name: "unlink_bucket", method: post, target: "/admin/bucket?bucket=xxx&uid=zed"},
					{name: "remove_bucket", method: del, target: "/admin/bucket?bucket=yyy"},
					{name: "trim_usage", method: del, target: "/admin/usage?uid=zed"},
					{name: "create_account", method: post, target: "/admin/account?id=" + acct + "&name=acct"},
					{name: "modify_account", method: put, target: "/admin/account?id=" + acct + "&name=acct2"},
					{name: "set_account_quota_info", method: put, target: "/admin/account?quota&id=" + acct + "&quota-type=account&max-objects=5&enabled=true"},
					{name: "delete_account", method: del, target: "/admin/account?id=" + acct},
					{name: "set_metadata", method: put, target: "/admin/metadata/user?key=zed", judged: true},
					{name: "remove_metadata", method: del, target: "/admin/metadata/user?key=zed"},
					{name: "remove_user", method: del, target: "/admin/user?uid=zed2"},
				} {
					By(r.name)
					switch r.name {
					case "set_metadata":
						r.body = w.must(ctx, rel, "ann", userWrite{name: "get", method: http.MethodGet, target: r.target}).Body.String()
					case "remove_metadata":
						w.must(ctx, rel, "ann", userWrite{name: "link", method: put, target: "/admin/bucket?bucket=xxx&uid=bob"})
					case "remove_user":
						w.must(ctx, rel, "ann", userWrite{name: "create", method: put, target: "/admin/user?uid=zed2&display-name=zed2"})
					}
					w.overSuspension(ctx, rel, "ann", r)
				}
			})
		})
	}
})
