package s3_test

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha1" //nolint:gosec // SigV2 signs with HMAC-SHA1
	"encoding/base64"
	"errors"
	"go/ast"
	"go/parser"
	"go/token"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	v4 "github.com/aws/aws-sdk-go-v2/aws/signer/v4"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jhoblitt/rgw-go/internal/admin"
	"github.com/jhoblitt/rgw-go/internal/auth"
	"github.com/jhoblitt/rgw-go/internal/denc"
	"github.com/jhoblitt/rgw-go/internal/meta"
	"github.com/jhoblitt/rgw-go/internal/op"
	"github.com/jhoblitt/rgw-go/internal/op/opfakes"
	"github.com/jhoblitt/rgw-go/internal/s3"
)

// paramOp is one op that reads a parameter document whole.
type paramOp struct {
	name string
	// caller is the function that reads the document, as bodyFuncs names it.
	caller         string
	method, target string
	doc            string
	// prepare, when set, readies the store and returns the target and the
	// document in place of the two above.
	prepare func(ctx context.Context, w *paramWorld) (target, doc string)
	// status is the success's.
	status int
}

// paramOps is every op whose caller the readers of a parameter document have.
// A spec below checks it against those callers.
func paramOps() []paramOp {
	locked := func(target, doc string) func(context.Context, *paramWorld) (string, string) {
		return func(ctx context.Context, w *paramWorld) (string, string) {
			w.setBucketInfo(ctx, func(i *meta.BucketInfo) { i.Flags |= meta.BucketVersioned | meta.BucketObjLockEnabled })
			return target, doc
		}
	}
	const adminQuota = `{"enabled":true,"max_size":-1,"max_objects":5}`
	return []paramOp{
		{
			name: "CreateBucket", caller: "createBucket", method: http.MethodPut, target: "/fresh", status: 200,
			doc: "<CreateBucketConfiguration><LocationConstraint></LocationConstraint></CreateBucketConfiguration>",
		},
		{name: "PutBucketAcl", caller: "putBucketACL", method: http.MethodPut, target: "/plain?acl", doc: publicACLDoc, status: 200},
		{name: "PutObjectAcl", caller: "putObjectACL", method: http.MethodPut, target: "/plain/src?acl", doc: publicACLDoc, status: 200},
		{name: "PutBucketCors", caller: "putBucketCORS", method: http.MethodPut, target: "/plain?cors", doc: setCORSDoc, status: 200},
		{name: "PutBucketWebsite", caller: "putBucketWebsite", method: http.MethodPut, target: "/plain?website", doc: websiteDoc, status: 200},
		{name: "PutBucketPolicy", caller: "putBucketPolicy", method: http.MethodPut, target: "/plain?policy", doc: allowAll, status: 204},
		{name: "PutBucketTagging", caller: "putBucketTags", method: http.MethodPut, target: "/plain?tagging", doc: taggingDoc(2), status: 200},
		{name: "PutObjectTagging", caller: "putObjectTags", method: http.MethodPut, target: "/plain/src?tagging", doc: taggingDoc(2), status: 200},
		{
			name: "PutBucketVersioning", caller: "putBucketVersioning", method: http.MethodPut, target: "/plain?versioning", status: 200,
			doc: "<VersioningConfiguration><Status>Enabled</Status></VersioningConfiguration>",
		},
		{
			name: "PutPublicAccessBlock", caller: "putPublicAccessBlock", method: http.MethodPut, target: "/plain?publicAccessBlock", status: 200,
			doc: "<PublicAccessBlockConfiguration><BlockPublicAcls>true</BlockPublicAcls></PublicAccessBlockConfiguration>",
		},
		{
			name: "PutBucketOwnershipControls", caller: "putBucketOwnershipControls", method: http.MethodPut, target: "/plain?ownershipControls", status: 200,
			doc: "<OwnershipControls><Rule><ObjectOwnership>ObjectWriter</ObjectOwnership></Rule></OwnershipControls>",
		},
		{
			name: "PutBucketEncryption", caller: "PutBucketEncryption.Execute", method: http.MethodPut, target: "/plain?encryption",
			doc: aesEncryptionDoc, status: 200,
		},
		{
			name: "PutBucketLifecycle", caller: "PutBucketLifecycle.Execute", method: http.MethodPut, target: "/plain?lifecycle",
			doc: lcDocument(lcSetRule), status: 200,
		},
		{
			name: "PutObjectLockConfiguration", caller: "PutObjectLockConfiguration.Execute", method: http.MethodPut, status: 200,
			prepare: locked("/plain?object-lock", lockConfigDoc),
		},
		{
			name: "PutObjectRetention", caller: "PutObjectRetention.Init", method: http.MethodPut, status: 200,
			prepare: locked("/plain/src?retention", retentionInForce),
		},
		{
			name: "PutObjectLegalHold", caller: "PutObjectLegalHold.Init", method: http.MethodPut, status: 200,
			prepare: locked("/plain/src?legal-hold", legalHoldBody("ON")),
		},
		{
			name: "DeleteObjects", caller: "DeleteObjects.Init", method: http.MethodPost, target: "/plain?delete",
			doc: deleteDoc("<Key>src</Key>"), status: 200,
		},
		{
			name: "CompleteMultipartUpload", caller: "CompleteMultipart.Execute", method: http.MethodPost, status: 200,
			prepare: func(_ context.Context, w *paramWorld) (string, string) {
				id := w.initUpload(w.alice, "/plain/k")
				Expect(w.send(w.alice, http.MethodPut, "/plain/k?uploadId="+id+"&partNumber=1", "part").Code).To(Equal(200))
				return "/plain/k?uploadId=" + id, completion(md5Hex("part"))
			},
		},
		{
			name: "the admin API's bucket quota", caller: "SetBucketQuota.Execute", method: http.MethodPut, doc: adminQuota, status: 200,
			target: "/admin/bucket?quota&uid=alice&bucket=plain&max-objects=3",
		},
		{
			name: "the admin API's user quota", caller: "SetUserQuota.Execute", method: http.MethodPut, doc: adminQuota, status: 200,
			target: "/admin/user?quota&uid=alice&quota-type=user&max-objects=3",
		},
		{
			name: "the admin API's metadata put", caller: "metadataPut.Execute", method: http.MethodPut, status: 204,
			prepare: func(_ context.Context, w *paramWorld) (string, string) {
				const target = "/admin/metadata/user?key=alice"
				rec := w.serve(http.MethodGet, target, nil)
				Expect(rec.Code).To(Equal(200), rec.Body.String())
				return target, strings.Replace(rec.Body.String(), `"display_name":"Alice"`, `"display_name":"Alicia"`, 1)
			},
		},
	}
}

const publicACLDoc = `<AccessControlPolicy xmlns="http://s3.amazonaws.com/doc/2006-03-01/"><Owner><ID>alice</ID></Owner><AccessControlList><Grant>` +
	`<Grantee xmlns:xsi="http://www.w3.org/2001/XMLSchema-instance" xsi:type="Group"><URI>http://acs.amazonaws.com/groups/global/AllUsers</URI></Grantee>` +
	`<Permission>READ</Permission></Grant></AccessControlList></AccessControlPolicy>`

// paramWorld is a writeWorld whose alice holds the admin caps too, and
// whose requests reach the admin API or S3 by their path, as the gateway's
// do.
type paramWorld struct {
	*writeWorld
	lifecycle *opfakes.FakeLifecycleStore
	// verdict, when set, is what the payload's last read returns.
	verdict error
}

func newParamWorld(ctx context.Context, rel denc.Release) *paramWorld {
	GinkgoHelper()
	w := &paramWorld{writeWorld: newWriteWorld(ctx, rel), lifecycle: &opfakes.FakeLifecycleStore{}}
	w.conf["rgw_enable_static_website"] = "true"
	w.env.BucketAdmin = w.store
	w.env.Lifecycle = w.lifecycle
	return w
}

// serve sends alice's request with body, whose length is unknown when it is
// no reader httptest knows the length of.
func (w *paramWorld) serve(method, target string, body io.Reader, hdr ...string) *httptest.ResponseRecorder {
	GinkgoHelper()
	var caps meta.Caps
	Expect(caps.AddString("users=*;buckets=*;metadata=*")).To(Succeed())
	as := s3.AuthenticatorFunc(func(_ context.Context, r *http.Request, _ op.PayloadForms) (*op.AuthResult, error) {
		res := &op.AuthResult{Identity: op.Identity{
			User: &w.alice.Info, Owner: meta.UserOwner(w.alice.Info.UserID), OpMask: w.alice.Info.OpMask, Caps: caps,
		}}
		if w.verdict != nil {
			res.Body, res.ContentLength = &failingBody{r: r.Body, err: w.verdict}, r.ContentLength
		}
		return res, nil
	})
	var h http.Handler = s3.NewHandler(w.env, as, testConfig(s3.Config{}))
	if strings.HasPrefix(target, "/admin/") {
		h = admin.NewHandler(w.env, as, admin.Config{Prefix: "admin"})
	}
	return serveReq(h, method, target, body, hdr...)
}

// state is what the ops of paramOps change: the buckets, the objects, their
// attrs, the uploads and the user.
func (w *paramWorld) state(ctx context.Context) []any {
	GinkgoHelper()
	b := w.bucket(ctx)
	out := []any{b.Info, b.Attrs, len(w.uploads(ctx)), w.lifecycle.SetEntryCallCount()}
	for _, key := range []string{"src", "k"} {
		st := w.stat(ctx, key)
		out = append(out, st.Exists, st.Attrs)
	}
	_, err := w.store.GetBucket(ctx, "", "fresh")
	out = append(out, errors.Is(err, op.ErrNoSuchBucket))
	u, err := w.store.GetUser(ctx, w.alice.Info.UserID)
	Expect(err).NotTo(HaveOccurred())
	return append(out, u.Info)
}

func expectCode(rec *httptest.ResponseRecorder, status int, code string) {
	GinkgoHelper()
	Expect(rec.Code).To(Equal(status), rec.Body.String())
	Expect(rec.Body.String()).To(Or(ContainSubstring("<Code>"+code+"</Code>"), ContainSubstring(`"Code":"`+code+`"`)))
}

// bodyFuncs is every function of the packages in dirs, their tests aside,
// that calls one of readers or, with none, that names the request's Body
// itself. A method is "Type.Method". An unexported function other functions
// of its package call is replaced by them, so that a helper several ops share
// stands for each.
func bodyFuncs(dirs []string, readers ...string) []string {
	GinkgoHelper()
	var out []string
	for _, dir := range dirs {
		files, err := filepath.Glob(filepath.Join(dir, "*.go"))
		Expect(err).NotTo(HaveOccurred())
		calls := map[string][]string{} // callee to callers
		var found []string
		for _, name := range files {
			if strings.HasSuffix(name, "_test.go") {
				continue
			}
			src, err := os.ReadFile(name)
			Expect(err).NotTo(HaveOccurred())
			f, err := parser.ParseFile(token.NewFileSet(), name, src, 0)
			Expect(err).NotTo(HaveOccurred())
			for _, d := range f.Decls {
				fn, ok := d.(*ast.FuncDecl)
				if !ok || fn.Body == nil {
					continue
				}
				self := funcName(fn)
				ast.Inspect(fn.Body, func(n ast.Node) bool {
					switch n := n.(type) {
					case *ast.CallExpr:
						switch f := n.Fun.(type) {
						case *ast.Ident:
							calls[f.Name] = append(calls[f.Name], self)
							if slices.Contains(readers, f.Name) {
								found = append(found, self)
							}
						case *ast.SelectorExpr:
							if slices.Contains(readers, f.Sel.Name) {
								found = append(found, self)
							}
						}
					case *ast.SelectorExpr:
						if x, ok := n.X.(*ast.Ident); ok && len(readers) == 0 && x.Name == "r" && n.Sel.Name == "Body" {
							found = append(found, self)
						}
					}
					return true
				})
			}
		}
		if len(readers) == 0 {
			out = append(out, found...)
			continue
		}
		for seen := map[string]bool{}; len(found) > 0; {
			fn := found[0]
			found = found[1:]
			if seen[fn] || slices.Contains(readers, fn) {
				continue
			}
			seen[fn] = true
			if up := calls[fn]; len(up) > 0 && !ast.IsExported(fn) {
				found = append(found, up...)
				continue
			}
			out = append(out, fn)
		}
	}
	slices.Sort(out)
	return slices.Compact(out)
}

func funcName(fn *ast.FuncDecl) string {
	if fn.Recv == nil {
		return fn.Name.Name
	}
	t := fn.Recv.List[0].Type
	if p, ok := t.(*ast.StarExpr); ok {
		t = p.X
	}
	if id, ok := t.(*ast.Ident); ok {
		return id.Name + "." + fn.Name.Name
	}
	return fn.Name.Name
}

// md5Key signs the requests of the specs that sign, each a policy put on
// md5Target.
const md5Key, md5Secret, md5Target = "AKALICE", "secret-alice", "/plain?policy"

func md5Request(ctx context.Context, uri, body string, digests ...string) *http.Request {
	req := httptest.NewRequestWithContext(ctx, http.MethodPut, "http://s3.example.com"+uri, strings.NewReader(body))
	for _, d := range digests {
		req.Header.Add("Content-MD5", d)
	}
	return req
}

func md5SignatureV2(date, digest string) string {
	mac := hmac.New(sha1.New, []byte(md5Secret))
	mac.Write([]byte("PUT\n" + digest + "\n\n" + date + "\n" + md5Target))
	return base64.StdEncoding.EncodeToString(mac.Sum(nil))
}

// md5Routes is each route whose signature covers the digest and not the body.
// Each signs a PUT of allowAll with its digest and sends body with digests in
// its place.
func md5Routes() map[string]func(ctx context.Context, body string, digests ...string) *http.Request {
	creds := aws.Credentials{AccessKeyID: md5Key, SecretAccessKey: md5Secret}
	return map[string]func(ctx context.Context, body string, digests ...string) *http.Request{
		"SigV2's header route": func(ctx context.Context, body string, digests ...string) *http.Request {
			const date = "Sun, 30 Aug 2015 12:36:00 GMT"
			req := md5Request(ctx, md5Target, body, digests...)
			req.Header.Set("Date", date)
			req.Header.Set("Authorization", "AWS "+md5Key+":"+md5SignatureV2(date, md5B64(allowAll)))
			return req
		},
		"SigV2's query route": func(ctx context.Context, body string, digests ...string) *http.Request {
			return md5Request(ctx, md5Target+"&AWSAccessKeyId="+md5Key+"&Expires="+v2Expiry+"&Signature="+
				url.QueryEscape(md5SignatureV2(v2Expiry, md5B64(allowAll))), body, digests...)
		},
		"SigV4's header route over UNSIGNED-PAYLOAD": func(ctx context.Context, body string, digests ...string) *http.Request {
			signed := md5Request(ctx, md5Target, allowAll, md5B64(allowAll))
			signed.Header.Set("X-Amz-Content-Sha256", "UNSIGNED-PAYLOAD")
			Expect(v4.NewSigner().SignHTTP(ctx, creds, signed, "UNSIGNED-PAYLOAD", "s3", "us-east-1", unverifiedNow)).To(Succeed())
			Expect(signed.Header.Get("Authorization")).To(ContainSubstring("content-md5"))
			req := md5Request(ctx, md5Target, body, digests...)
			for _, h := range []string{"X-Amz-Content-Sha256", "X-Amz-Date", "Authorization"} {
				req.Header.Set(h, signed.Header.Get(h))
			}
			return req
		},
		"SigV4's query route": func(ctx context.Context, body string, digests ...string) *http.Request {
			signed := md5Request(ctx, md5Target+"&X-Amz-Expires=300", allowAll, md5B64(allowAll))
			u, _, err := v4.NewSigner().PresignHTTP(ctx, creds, signed, "UNSIGNED-PAYLOAD", "s3", "us-east-1", unverifiedNow)
			Expect(err).NotTo(HaveOccurred())
			parsed, err := url.Parse(u)
			Expect(err).NotTo(HaveOccurred())
			Expect(parsed.Query().Get("X-Amz-SignedHeaders")).To(ContainSubstring("content-md5"))
			return md5Request(ctx, parsed.RequestURI(), body, digests...)
		},
	}
}

var _ = Describe("the Content-MD5 of a parameter document", func() {
	It("covers every op that reads one, and no other function reads the request's body", func() {
		dirs := []string{".", "../op", "../admin"}
		var callers []string
		for _, o := range paramOps() {
			callers = append(callers, o.caller)
		}
		Expect(bodyFuncs(dirs, "readParamBody", "ReadParamBody", "readWholeParam", "readMetadataBody")).To(ConsistOf(callers),
			"paramOps holds one entry for each op that reads a document")
		Expect(bodyFuncs(dirs, "readWholeParam")).To(ConsistOf("ReadParamBody", "PutBucketLifecycle.Execute"),
			"the read that makes no comparison is for the op that makes its own")
		Expect(bodyFuncs(dirs)).To(ConsistOf(
			"readWholeParam", "readBodyUpTo", "readMetadataBody",
			"objectWrites.putObject", "objectWrites.uploadPart",
			"Handler.serve", "ApplyAuth",
		), "a function that reads the body in a new place answers for its Content-MD5")
	})

	for _, rel := range []denc.Release{denc.Squid, denc.Tentacle} {
		Describe("on "+releaseName(rel), func() {
			for _, o := range paramOps() {
				Describe(o.name, func() {
					var (
						w           *paramWorld
						target, doc string
						before      []any
					)
					BeforeEach(func(ctx SpecContext) {
						w = newParamWorld(ctx, rel)
						target, doc = o.target, o.doc
						if o.prepare != nil {
							target, doc = o.prepare(ctx, w)
						}
						before = w.state(ctx)
					})
					send := func(body io.Reader, hdr ...string) *httptest.ResponseRecorder {
						return w.serve(o.method, target, body, hdr...)
					}

					It("refuses the digest of another body with 400 BadDigest, storing nothing", func(ctx SpecContext) {
						expectCode(send(strings.NewReader(doc), "Content-MD5", md5B64("other")), 400, "BadDigest")
						Expect(w.state(ctx)).To(Equal(before))
						expectCode(send(io.MultiReader(strings.NewReader(doc)), "Content-MD5", md5B64("other")), 400, "BadDigest")
						Expect(w.state(ctx)).To(Equal(before), "a body of unknown length")
					})
					It("refuses the digest of the document alone over the document and more with 400 BadDigest, storing nothing", func(ctx SpecContext) {
						// White space, which a digest of the trimmed document would miss.
						for _, body := range []string{doc + "  ", doc + "\n", " " + doc} {
							expectCode(send(strings.NewReader(body), "Content-MD5", md5B64(doc)), 400, "BadDigest")
							Expect(w.state(ctx)).To(Equal(before), "%q", body)
							expectCode(send(io.MultiReader(strings.NewReader(body)), "Content-MD5", md5B64(doc)), 400, "BadDigest")
							Expect(w.state(ctx)).To(Equal(before), "%q of unknown length", body)
						}
					})
					It("refuses a digest that does not decode with 400 InvalidDigest, storing nothing", func(ctx SpecContext) {
						for _, v := range []string{"", "nope", base64.StdEncoding.EncodeToString(make([]byte, 15))} {
							expectCode(send(strings.NewReader(doc), "Content-MD5", v), 400, "InvalidDigest")
							Expect(w.state(ctx)).To(Equal(before), "%q", v)
						}
					})
					It("serves the body's own digest", func(ctx SpecContext) {
						Expect(send(strings.NewReader(doc), "Content-MD5", md5B64(doc)).Code).To(Equal(o.status))
						Expect(w.state(ctx)).NotTo(Equal(before), "the state a refusal leaves as it was is what the op changes")
					})
					It("serves the body's own digest over a body of unknown length", func(ctx SpecContext) {
						Expect(send(io.MultiReader(strings.NewReader(doc)), "Content-MD5", md5B64(doc)).Code).To(Equal(o.status))
						Expect(w.state(ctx)).NotTo(Equal(before))
					})
					It("serves a body sent without a digest", func(ctx SpecContext) {
						Expect(send(strings.NewReader(doc)).Code).To(Equal(o.status))
						Expect(w.state(ctx)).NotTo(Equal(before))
					})
					It("answers the payload's verdict ahead of the digest's", func(ctx SpecContext) {
						w.verdict = op.ErrContentSHA256Mismatch
						expectCode(send(strings.NewReader(doc), "Content-MD5", md5B64("other")), 400, "XAmzContentSHA256Mismatch")
						Expect(w.state(ctx)).To(Equal(before))
						if o.name == "PutBucketLifecycle" {
							return // it refuses an undecodable digest before it reads the body
						}
						expectCode(send(strings.NewReader(doc), "Content-MD5", "nope"), 400, "XAmzContentSHA256Mismatch")
						Expect(w.state(ctx)).To(Equal(before))
					})
					It("changes nothing for a request that has lost the body its digest names", func(ctx SpecContext) {
						rec := send(nil, "Content-MD5", md5B64(doc))
						Expect(rec.Code).To(BeNumerically(">=", 400), rec.Body.String())
						Expect(w.state(ctx)).To(Equal(before))
						rec = send(nil, "Content-MD5", md5B64(doc), "Content-Length", "0")
						if o.caller == "metadataPut.Execute" {
							expectCode(rec, 411, "MissingContentLength")
						} else {
							expectCode(rec, 400, "BadDigest")
						}
						Expect(w.state(ctx)).To(Equal(before))
					})
				})
			}
		})
	}

	It("serves an op whose body is optional with none and the digest of an empty one", func() {
		w := newParamWorld(GinkgoT().Context(), denc.Squid)
		for _, target := range []string{
			"/fresh", "/admin/bucket?quota&uid=alice&bucket=plain&max-objects=3", "/admin/user?quota&uid=alice&quota-type=user&max-objects=3",
		} {
			Expect(w.serve(http.MethodPut, target, nil, "Content-MD5", md5B64("")).Code).To(Equal(200), target)
			expectCode(w.serve(http.MethodPut, target, nil, "Content-MD5", "nope"), 400, "InvalidDigest")
		}
	})

	DescribeTable("is read as PutObject's is",
		func(ctx SpecContext, value func(own string) []string, code string) {
			const body = allowAll
			for _, rel := range []denc.Release{denc.Squid, denc.Tentacle} {
				w := newParamWorld(ctx, rel)
				for _, target := range []string{"/plain/k", "/plain?policy"} {
					req := httptest.NewRequestWithContext(ctx, http.MethodPut, target, strings.NewReader(body))
					req.Header["Content-Md5"] = value(md5B64(body))
					rec := httptest.NewRecorder()
					w.handler(w.alice).ServeHTTP(rec, req)
					if code == "" {
						Expect(rec.Code).To(BeNumerically("<", 300), "%s %s: %s", releaseName(rel), target, rec.Body)
						continue
					}
					expectCode(rec, 400, code)
				}
			}
		},
		Entry("empty: InvalidDigest", func(string) []string { return []string{""} }, "InvalidDigest"),
		Entry("a space alone: InvalidDigest", func(string) []string { return []string{" "} }, "InvalidDigest"),
		Entry("a space inside the body's own: InvalidDigest", func(own string) []string { return []string{own[:4] + " " + own[4:]} }, "InvalidDigest"),
		Entry("a space ahead of the body's own: InvalidDigest", func(own string) []string { return []string{" " + own} }, "InvalidDigest"),
		Entry("the body's own without its padding: InvalidDigest", func(own string) []string { return []string{strings.TrimRight(own, "=")} }, "InvalidDigest"),
		Entry("the body's own with more after its padding", func(own string) []string { return []string{own + "x"} }, ""),
		Entry("the body's own but for its last byte: BadDigest", func(own string) []string {
			sum, err := base64.StdEncoding.DecodeString(own)
			Expect(err).NotTo(HaveOccurred())
			sum[len(sum)-1] ^= 1
			return []string{base64.StdEncoding.EncodeToString(sum)}
		}, "BadDigest"),
		Entry("a digest of 17 bytes: InvalidDigest", func(string) []string {
			return []string{base64.StdEncoding.EncodeToString(make([]byte, 17))}
		}, "InvalidDigest"),
		Entry("repeated, the last the body's own", func(own string) []string { return []string{md5B64("other"), own} }, ""),
		Entry("repeated, the first the body's own: BadDigest", func(own string) []string { return []string{own, md5B64("other")} }, "BadDigest"),
	)

	// The digest is worth what the signature over it is: the header compared
	// is the one instance the signature covers.
	Describe("under a signature", func() {
		var w *paramWorld
		addKey := func() {
			info := w.alice.Info
			info.AccessKeys = map[string]meta.AccessKey{md5Key: {ID: md5Key, Secret: md5Secret, Active: true}}
			w.store.AddUser(info)
		}
		serve := func(req *http.Request) *httptest.ResponseRecorder {
			cfg := auth.DefaultConfig()
			cfg.Now = func() time.Time { return unverifiedNow }
			// A server keeps the length in the headers, where SigV4 reads it.
			req.Header.Set("Content-Length", strconv.FormatInt(req.ContentLength, 10))
			rec := httptest.NewRecorder()
			s3.NewHandler(w.env, auth.New(cfg, w.store, w.store), testConfig(s3.Config{})).ServeHTTP(rec, req)
			return rec
		}
		for name, route := range md5Routes() {
			for _, rel := range []denc.Release{denc.Squid, denc.Tentacle} {
				It("holds the body to the digest "+name+" signs, on "+releaseName(rel), func(ctx SpecContext) {
					w = newParamWorld(ctx, rel)
					addKey()
					before := w.state(ctx)
					swapped := strings.Replace(allowAll, "GetObject", "PutObject", 1)
					own, other := md5B64(allowAll), md5B64(swapped)

					expectCode(serve(route(ctx, swapped, own)), 400, "BadDigest")
					expectCode(serve(route(ctx, swapped, other, own)), 400, "BadDigest")
					By("changing the header too, which the signature refuses")
					expectCode(serve(route(ctx, swapped, other)), 403, "SignatureDoesNotMatch")
					expectCode(serve(route(ctx, swapped, own, other)), 403, "SignatureDoesNotMatch")
					expectCode(serve(route(ctx, swapped)), 403, "SignatureDoesNotMatch")
					Expect(w.state(ctx)).To(Equal(before))
					Expect(serve(route(ctx, allowAll, own)).Code).To(Equal(204))
				})
			}
		}

		It("is not reached by an aws-chunked document, a form no op but PutObject takes", func(ctx SpecContext) {
			w = newParamWorld(ctx, denc.Squid)
			addKey()
			const hash = "STREAMING-UNSIGNED-PAYLOAD-TRAILER"
			framed := strconv.FormatInt(int64(len(allowAll)), 16) + "\r\n" + allowAll + "\r\n0\r\n\r\n"
			req := md5Request(ctx, md5Target, framed, md5B64(allowAll))
			req.Header.Set("X-Amz-Content-Sha256", hash)
			req.Header.Set("X-Amz-Decoded-Content-Length", strconv.Itoa(len(allowAll)))
			creds := aws.Credentials{AccessKeyID: md5Key, SecretAccessKey: md5Secret}
			Expect(v4.NewSigner().SignHTTP(ctx, creds, req, hash, "s3", "us-east-1", unverifiedNow)).To(Succeed())
			expectCode(serve(req), 501, "NotImplemented")
		})
	})

	It("is over the document itself where the transfer is chunked, not over its framing", func(ctx SpecContext) {
		w := newParamWorld(ctx, denc.Squid)
		srv := httptest.NewServer(w.handler(w.alice))
		DeferCleanup(srv.Close)
		put := func(digest string) int {
			req, err := http.NewRequestWithContext(ctx, http.MethodPut, srv.URL+"/plain?policy", io.MultiReader(bytes.NewReader([]byte(allowAll))))
			Expect(err).NotTo(HaveOccurred())
			Expect(req.ContentLength).To(BeZero(), "a length the client does not know, sent chunked")
			req.Header.Set("Content-MD5", digest)
			res, err := srv.Client().Do(req)
			Expect(err).NotTo(HaveOccurred())
			Expect(res.Body.Close()).To(Succeed())
			return res.StatusCode
		}
		Expect(put(md5B64("other"))).To(Equal(400))
		Expect(put(md5B64(allowAll))).To(Equal(204))
	})
})
