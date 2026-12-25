package s3_test

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jhoblitt/rgw-go/internal/cksum"
	"github.com/jhoblitt/rgw-go/internal/cors"
	"github.com/jhoblitt/rgw-go/internal/denc"
	"github.com/jhoblitt/rgw-go/internal/meta"
	"github.com/jhoblitt/rgw-go/internal/op"
	"github.com/jhoblitt/rgw-go/internal/op/opfakes"
	"github.com/jhoblitt/rgw-go/internal/s3"
	"github.com/jhoblitt/rgw-go/internal/testutil/storeless"
	"github.com/jhoblitt/rgw-go/internal/xmltext"
)

// The specs of this file need no store, unlike the rest of their subjects',
// which need a cluster's.

var _ = Describe("bucket versioning routes", func() {
	It("binds both routes in every handler", storeless.Spec, func() {
		h := newHandler(nil, s3.AnonymousOnly{}, s3.Config{})
		Expect(s3.BoundRoutesForTest(h)).To(ContainElements("bucket/get_bucket_versioning", "bucket/set_bucket_versioning"))
	})
})

var _ = Describe("the bucket policy status route", func() {
	It("binds get_bucket_policy_status in every handler", storeless.Spec, func() {
		h := newHandler(nil, s3.AnonymousOnly{}, s3.Config{})
		Expect(s3.BoundRoutesForTest(h)).To(ContainElement("bucket/get_bucket_policy_status"))
	})
})

var _ = Describe("bucket public access block routes", func() {
	It("binds the three routes in every handler", storeless.Spec, func() {
		h := newHandler(nil, s3.AnonymousOnly{}, s3.Config{})
		Expect(s3.BoundRoutesForTest(h)).To(ContainElements("bucket/get_bucket_public_access_block",
			"bucket/put_bucket_public_access_block", "bucket/delete_bucket_public_access_block"))
	})
})

// alwaysBoundRoutes is every route NewHandler must always bind, as
// scope/name, whichever unit map or feature set binds it.
var alwaysBoundRoutes = []string{
	"service/list_buckets",

	"bucket/list_bucket", "bucket/list_bucket_v2", "bucket/create_bucket", "bucket/delete_bucket",
	"bucket/stat_bucket", "bucket/get_bucket_location", "bucket/get_acls", "bucket/put_acls",
	"bucket/get_bucket_policy", "bucket/put_bucket_policy", "bucket/delete_bucket_policy",
	"bucket/get_bucket_tags", "bucket/put_bucket_tags", "bucket/delete_bucket_tags",
	"bucket/get_lifecycle", "bucket/put_lifecycle", "bucket/delete_lifecycle",
	"bucket/multi_object_delete", "bucket/list_bucket_multiparts", "bucket/post_obj",

	"object/get_obj", "object/get_obj_tags", "object/get_obj_attrs", "object/get_acls", "object/put_obj", "object/post_obj",
	"object/copy_obj", "object/delete_obj", "object/put_acls", "object/put_obj_tags", "object/delete_obj_tags",
	"object/init_multipart", "object/complete_multipart", "object/abort_multipart", "object/list_multipart",
}

var _ = Describe("route sets", func() {
	build := func(u s3.UnitHandlersForTest) *s3.Handler {
		return s3.NewHandlerWithForTest(testEnv(nil), s3.AnonymousOnly{}, testConfig(s3.Config{}), u)
	}
	unreached := func(context.Context, http.ResponseWriter, *op.Request) error { return nil }

	It("binds nothing for an empty set", storeless.Spec, func() {
		h := build(s3.UnitHandlersForTest{Sets: []s3.RouteSetForTest{
			{Scope: op.ScopeBucket},
			{Scope: op.ScopeObject, Handlers: map[string]s3.HandlerFunc{}},
		}})
		Expect(s3.BoundRoutesForTest(h)).To(BeEmpty())
	})
	DescribeTable("refuses", storeless.Spec,
		func(want string, u s3.UnitHandlersForTest) {
			Expect(func() { build(u) }).To(PanicWith(ContainSubstring(want)))
		},
		Entry("a route two sets bind in one scope", `bucket route "get_bucket_versioning" is bound twice`,
			s3.UnitHandlersForTest{Sets: []s3.RouteSetForTest{
				{Scope: op.ScopeBucket, Handlers: map[string]s3.HandlerFunc{"get_bucket_versioning": unreached}},
				{Scope: op.ScopeBucket, Handlers: map[string]s3.HandlerFunc{"get_bucket_versioning": unreached}},
			}}),
		Entry("a route a set binds that a unit's map binds too", `bucket route "get_lifecycle" is bound twice`,
			s3.UnitHandlersForTest{
				Bucket: map[string]s3.HandlerFunc{"get_lifecycle": unreached},
				Sets: []s3.RouteSetForTest{
					{Scope: op.ScopeBucket, Handlers: map[string]s3.HandlerFunc{"get_lifecycle": unreached}},
				},
			}),
		Entry("a set naming a route its scope never dispatches", `no object route is named "get_bucket_versioning"`,
			s3.UnitHandlersForTest{Sets: []s3.RouteSetForTest{
				{Scope: op.ScopeObject, Handlers: map[string]s3.HandlerFunc{"get_bucket_versioning": unreached}},
			}}),
		Entry("a set in a scope Dispatch never routes", `route "get_acls" names scope 3, which Dispatch never routes`,
			s3.UnitHandlersForTest{Sets: []s3.RouteSetForTest{
				{Scope: op.ScopeUser, Handlers: map[string]s3.HandlerFunc{"get_acls": unreached}},
			}}),
	)
	It("keeps NewHandler binding every route it must always bind, beside the features' sets", storeless.Spec, func() {
		h := newHandler(nil, s3.AnonymousOnly{}, s3.Config{})
		Expect(s3.BoundRoutesForTest(h)).To(ContainElements(alwaysBoundRoutes))
	})
})

var _ = Describe("copy_obj", func() {
	It("refuses a source with no key before authenticating, as RGWHandler_REST_S3::init does", storeless.Spec, func() {
		h := newHandler(nil, authAs(&op.UserRecord{Info: meta.UserInfo{UserID: meta.UserID{ID: "alice"}, OpMask: op.OpTypeAll}}), s3.Config{})
		expectError(serveReq(h, http.MethodPut, "/plain/dst", nil, "X-Amz-Copy-Source", "nothing"), 400, "InvalidArgument")
	})
})

var _ = Describe("parseCopySource", func() {
	DescribeTable("is parse_copy_location with postauth_init's tenant split",
		func(v, tenant, bucket string, key meta.ObjKey, ok bool) {
			gotTenant, gotBucket, gotKey, gotOK := s3.ParseCopySourceForTest(v, "t0")
			Expect(gotOK).To(Equal(ok), v)
			if ok {
				Expect([]any{gotTenant, gotBucket, gotKey}).To(Equal([]any{tenant, bucket, key}), v)
			}
		},
		Entry("a leading slash", "/b/k", "t0", "b", meta.ObjKey{Name: "k"}, true),
		Entry("no leading slash, and slashes in the key", "b/k/l", "t0", "b", meta.ObjKey{Name: "k/l"}, true),
		Entry("one leading slash removed", "//b/k", "t0", "", meta.ObjKey{Name: "b/k"}, true),
		Entry("a version", "b/k?versionId=v7", "t0", "b", meta.ObjKey{Name: "k", Instance: "v7"}, true),
		Entry("a version among other parameters", "b/k?x=1&versionId=v7", "t0", "b", meta.ObjKey{Name: "k", Instance: "v7"}, true),
		Entry("a ? escaped in the key is the key's", "b/k%3Fv", "t0", "b", meta.ObjKey{Name: "k?v"}, true),
		Entry("the name decoded once", "b/a%2520b", "t0", "b", meta.ObjKey{Name: "a%20b"}, true),
		Entry("a tenant", "t1:b/k", "t1", "b", meta.ObjKey{Name: "k"}, true),
		Entry("the legacy tenant named", ":b/k", "", "b", meta.ObjKey{Name: "k"}, true),
		Entry("no slash", "nothing", "", "", meta.ObjKey{}, false),
		Entry("no key", "b/", "", "", meta.ObjKey{}, false),
		Entry("empty", "", "", "", meta.ObjKey{}, false),
		Entry("a tenant and no bucket", "t1:/k", "", "", meta.ObjKey{}, false),
	)
})

var startTag = regexp.MustCompile(`<[A-Za-z]`)

// deleteObject is an Object holding every element a multi-object delete can
// name, for key number i.
func deleteObject(i int) string {
	return fmt.Sprintf("<Key>%s%d</Key><VersionId>%032x</VersionId><ETag>%032x</ETag>"+
		"<LastModifiedTime>Mon, 28 Sep 2026 12:00:00 GMT</LastModifiedTime><Size>%d</Size>",
		strings.Repeat("k", 100), i, i, i, i)
}

var _ = Describe("parseDelete against the bounds on a document's elements and depth", func() {
	// rgw_delete_multi_obj_max_num is checked once the document is read, so
	// the most keys a body holds is what 1 MiB of the shortest ones allows.
	DescribeTable("reads the largest document radosgw's limits allow",
		func(object func(int) string, n int) {
			objects := make([]string, n)
			for i := range objects {
				objects[i] = object(i)
			}
			doc := deleteDoc(objects...)
			Expect(len(doc)).To(BeNumerically("<=", 1<<20), "within rgw_max_put_param_size")
			for _, rel := range []denc.Release{denc.Squid, denc.Tentacle} {
				entries, _, err := s3.ParseDeleteForTest([]byte(doc), rel)
				Expect(err).NotTo(HaveOccurred(), rel.String())
				Expect(entries).To(HaveLen(n), rel.String())
			}
			elements := len(startTag.FindAllStringIndex(doc, -1)) + strings.Count(doc, `="`)
			Expect(elements * 3 / 2).To(BeNumerically("<=", xmltext.MaxElements))
		},
		Entry("rgw_delete_multi_obj_max_num keys, each with every element", deleteObject, 1000),
		Entry("the most keys 1 MiB holds", func(i int) string { return fmt.Sprintf("<Key>%d</Key>", i) }, 31000),
	)

	It("answers its own error for a document past the bound, as it does for one that does not parse", func() {
		const object = "<Object><Key>k</Key></Object>"
		past := "<Delete>" + object + strings.Repeat("<x/>", xmltext.MaxElements) + "</Delete>"
		nested := "<Delete>" + object + strings.Repeat("<x>", xmltext.MaxDepth) + strings.Repeat("</x>", xmltext.MaxDepth) + "</Delete>"
		for _, doc := range []string{past, nested} {
			_, _, err := s3.ParseDeleteForTest([]byte(doc), denc.Squid)
			Expect(err).To(MatchError(op.ErrInvalidArgument))
			_, _, err = s3.ParseDeleteForTest([]byte(doc), denc.Tentacle)
			Expect(err).To(MatchError(op.ErrMalformedXML))
			Expect(op.AsError(err).Message).To(Equal("Failed to parse xml input"))
		}
	})
})

var _ = Describe("SetHeader", func() {
	// RFC 9110's field-content is field-vchar (VCHAR %x21-7E and obs-text
	// %x80-FF) with SP and HTAB between them (section 5.5).
	It("keeps each byte a field value may hold and writes every other as a space", func() {
		for c := range 256 {
			h := http.Header{}
			s3.SetHeader(h, "x-test", "a"+string([]byte{byte(c)})+"z")
			want := []byte{'a', ' ', 'z'}
			if c == '\t' || 0x20 <= c && c <= 0x7e || 0x80 <= c {
				want[1] = byte(c)
			}
			Expect(h).To(HaveKeyWithValue("x-test", []string{string(want)}), "byte %#02x", c)
		}
	})
	It("leaves a value holding no other byte as it is", func() {
		h := http.Header{}
		v := "attachment; filename=\"r\xc3\xa9sum\xc3\xa9.pdf\"\t"
		s3.SetHeader(h, "Content-Disposition", v)
		Expect(h["Content-Disposition"]).To(Equal([]string{v}))
	})
})

// paramCallers is every function that reads a parameter document whole, as
// bodyFuncs names it.
var paramCallers = []string{
	"createBucket",
	"putBucketACL",
	"putObjectACL",
	"putBucketCORS",
	"putBucketWebsite",
	"putBucketPolicy",
	"putBucketTags",
	"putObjectTags",
	"putBucketVersioning",
	"putPublicAccessBlock",
	"putBucketOwnershipControls",
	"PutBucketEncryption.Execute",
	"PutBucketLifecycle.Execute",
	"PutObjectLockConfiguration.Execute",
	"PutObjectRetention.Init",
	"PutObjectLegalHold.Init",
	"DeleteObjects.Init",
	"CompleteMultipart.Execute",
	"SetBucketQuota.Execute",
	"SetUserQuota.Execute",
	"metadataPut.Execute",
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

var _ = Describe("the Content-MD5 of a parameter document", func() {
	It("covers every op that reads one, and no other function reads the request's body", storeless.Spec, func() {
		dirs := []string{".", "../op", "../admin"}
		Expect(bodyFuncs(dirs, "readParamBody", "ReadParamBody", "readWholeParam", "readMetadataBody")).To(ConsistOf(paramCallers),
			"paramOps holds one entry for each op that reads a document")
		Expect(bodyFuncs(dirs, "readWholeParam")).To(ConsistOf("ReadParamBody", "PutBucketLifecycle.Execute"),
			"the read that makes no comparison is for the op that makes its own")
		Expect(bodyFuncs(dirs)).To(ConsistOf(
			"readWholeParam", "readBodyUpTo", "readMetadataBody",
			"objectWrites.putObject", "objectWrites.uploadPart",
			"Handler.serve", "ApplyAuth",
		), "a function that reads the body in a new place answers for its Content-MD5")
	})
})

var _ = Describe("bucket object-lock configuration routes", func() {
	It("binds both routes in every handler", storeless.Spec, func() {
		h := newHandler(nil, s3.AnonymousOnly{}, s3.Config{})
		Expect(s3.BoundRoutesForTest(h)).To(ContainElements("bucket/get_bucket_object_lock", "bucket/put_bucket_object_lock"))
	})
})

var _ = Describe("bucket CORS configuration routes", func() {
	It("binds the three configuration routes at bucket scope and the preflight at bucket and object scope", storeless.Spec, func() {
		h := newHandler(nil, s3.AnonymousOnly{}, s3.Config{})
		Expect(s3.BoundRoutesForTest(h)).To(ContainElements(
			"bucket/get_cors", "bucket/put_cors", "bucket/delete_cors", "bucket/options_cors", "object/options_cors"))
	})
})

var _ = Describe("the website endpoint", func() {
	It("sends a HEAD the page's length and no body, for a refusal before dispatch too", storeless.Spec, func(ctx SpecContext) {
		srv := httptest.NewServer(s3.NewHandler(testEnv(nil), s3.AnonymousOnly{}, testConfig(websiteGateway("s3, s3website"))))
		DeferCleanup(srv.Close)
		req, err := http.NewRequestWithContext(ctx, http.MethodHead, srv.URL+"/k", nil)
		Expect(err).NotTo(HaveOccurred())
		req.Host = siteHost
		req.Header.Set("X-Amz-Copy-Source", "nobucket")
		resp, err := srv.Client().Do(req)
		Expect(err).NotTo(HaveOccurred())
		DeferCleanup(resp.Body.Close)
		Expect(resp.StatusCode).To(Equal(http.StatusBadRequest))
		body, err := io.ReadAll(resp.Body)
		Expect(err).NotTo(HaveOccurred())
		Expect(body).To(BeEmpty(), "rgw_flush_formatter_and_reset sends no HEAD a body, rgw_rest.cc:303-314")
		Expect(resp.Header.Get("Content-Type")).To(Equal("text/html"))
		page := htmlPage("400 Bad Request", "Code: InvalidArgument", "Message: ",
			"RequestId: "+resp.Header.Get("x-amz-request-id"), "HostId: 4155-z-zg")
		Expect(resp.Header.Get("Content-Length")).To(Equal(strconv.Itoa(len(page))),
			"RGWHandler_REST_S3::init refuses the copy source with the formatter allocated, rgw_rest_s3.cc:5026-5041 at v19.2.6")
	})
})

// unverifiedAlice is the identity a forged preflight of alice's key is
// granted: her user, with no signature compared.
func unverifiedAlice() op.Identity {
	alice := meta.UserInfo{UserID: meta.UserID{ID: "alice"}}
	return op.Identity{User: &alice, Owner: meta.UserOwner(alice.UserID), OpMask: op.OpTypeAll, AccessKey: unverifiedKey, Unverified: true}
}

var _ = Describe("CORS headers on S3 responses", func() {
	// The preflight's answer must not depend on who sent it: a signed
	// preflight is granted on its key's id alone.
	Describe("on an OPTIONS response", func() {
		DescribeTable("add neither x-amz-request-charged nor Access-Control headers, which a GET of the same requester-pays bucket gets", storeless.Spec,
			func(ctx context.Context, identity func() op.Identity, status int) {
				rec := &op.BucketRecord{
					Info:  meta.BucketInfo{Owner: meta.UserOwner(meta.UserID{ID: "bob"}), RequesterPays: true},
					Attrs: map[string][]byte{op.AttrCORS: corsConfig().Encode()},
				}
				answer := func(method string) *httptest.ResponseRecorder {
					r := &op.Request{
						ID: "tx1", Method: method, Bucket: "plain", Identity: identity(), BucketRec: rec, Env: &op.Env{HostID: "4155-z-zg"},
						Header: http.Header{"Origin": {appOrigin}, "Access-Control-Request-Method": {http.MethodGet}, "Authorization": {signedAuth}},
					}
					out := httptest.NewRecorder()
					if status == http.StatusOK {
						s3.SetCommonHeaders(out, r)
						out.WriteHeader(status)
					} else {
						s3.WriteError(ctx, out, r, op.ErrPermanentRedirect)
					}
					Expect(out.Code).To(Equal(status))
					return out
				}
				get := answer(http.MethodGet)
				Expect(exactHeader(get.Header(), "x-amz-request-charged")).To(Equal("requester"))
				Expect(corsOf(get.Header())).To(Equal(appHeaders(http.MethodGet)))

				opts := answer(http.MethodOptions)
				Expect(opts.Header()).NotTo(haveHeaderAnyCase("x-amz-request-charged"))
				Expect(corsOf(opts.Header())).To(BeEmpty())
				Expect(exactHeader(opts.Header(), "x-amz-request-id")).To(Equal("tx1"))
			},
			Entry("a 200, anonymous", op.Anonymous, http.StatusOK),
			Entry("a 200, granted on a key's id alone", unverifiedAlice, http.StatusOK),
			Entry("the 301 of another zonegroup's bucket, anonymous", op.Anonymous, http.StatusMovedPermanently),
			Entry("the 301 of another zonegroup's bucket, granted on a key's id alone", unverifiedAlice, http.StatusMovedPermanently),
		)
	})
})

var _ = Describe("SetPreflightHeaders", func() {
	It("sends the Origin as sent on a rule that allows every origin, with the rule's other headers", func() {
		o := &op.OptionsCORS{
			Rule: &cors.Rule{
				MaxAge: 300, Methods: cors.MethodGet | cors.MethodPut, AllowedOrigins: []string{"*"},
				AllowedHeaders: []string{"x-amz-*"}, ExposeHeaders: []string{"ETag"},
			},
			Origin: "https://example.org", Method: http.MethodPut, Headers: []string{"X-Amz-Date", "x-amz-meta-a"},
		}
		rec := httptest.NewRecorder()
		s3.SetPreflightHeaders(rec, o)
		Expect(corsOf(rec.Header())).To(Equal(map[string][]string{
			"Access-Control-Allow-Origin":   {"https://example.org"},
			"Vary":                          {"Origin"},
			"Access-Control-Allow-Methods":  {"PUT"},
			"Access-Control-Allow-Headers":  {"X-Amz-Date,x-amz-meta-a"},
			"Access-Control-Expose-Headers": {"ETag"},
			"Access-Control-Max-Age":        {"300"},
		}), "RGWOptionsCORS_ObjStore_S3::send_response, rgw_rest_s3.cc:3872-3873 at v19.2.7")
	})
	It("sends nothing for an op that found no rule", func() {
		rec := httptest.NewRecorder()
		s3.SetPreflightHeaders(rec, &op.OptionsCORS{Origin: "https://example.org", Method: http.MethodGet})
		Expect(rec.Header()).To(BeEmpty())
	})
})

var _ = Describe("bucket encryption configuration routes", func() {
	It("binds the three routes in every handler", storeless.Spec, func() {
		h := newHandler(nil, s3.AnonymousOnly{}, s3.Config{})
		Expect(s3.BoundRoutesForTest(h)).To(ContainElements("bucket/get_bucket_encryption",
			"bucket/put_bucket_encryption", "bucket/delete_bucket_encryption"))
	})
})

var _ = Describe("the ?layout route", func() {
	It("binds get_obj_layout in every handler", storeless.Spec, func() {
		h := newHandler(nil, s3.AnonymousOnly{}, s3.Config{})
		Expect(s3.BoundRoutesForTest(h)).To(ContainElement("object/get_obj_layout"))
	})
})

var _ = Describe("bucket lifecycle routes", func() {
	It("binds the three routes in every handler", storeless.Spec, func() {
		h := newHandler(nil, s3.AnonymousOnly{}, s3.Config{})
		Expect(s3.BoundRoutesForTest(h)).To(ContainElements("bucket/get_lifecycle", "bucket/put_lifecycle", "bucket/delete_lifecycle"))
	})
})

var _ = Describe("object retention and legal hold routes", func() {
	It("binds the four routes in every handler", storeless.Spec, func() {
		h := newHandler(nil, s3.AnonymousOnly{}, s3.Config{})
		Expect(s3.BoundRoutesForTest(h)).To(ContainElements("object/put_obj_retention", "object/get_obj_retention",
			"object/put_obj_legal_hold", "object/get_obj_legal_hold"))
	})
})

var _ = Describe("bucket website routes", func() {
	It("binds the three routes in every handler", storeless.Spec, func() {
		h := newHandler(nil, s3.AnonymousOnly{}, s3.Config{})
		Expect(s3.BoundRoutesForTest(h)).To(ContainElements(
			"bucket/get_bucket_website", "bucket/set_bucket_website", "bucket/delete_bucket_website"))
	})
})

var _ = Describe("checksums on writes", func() {
	It("answers no checksum header for a type AWS does not define, as radosgw's aws() check sends none", storeless.Spec, func() {
		h := http.Header{}
		s3.SetChecksumHeadersForTest(h, &cksum.Cksum{Type: cksum.BLAKE3, Digest: make([]byte, 32)})
		Expect(h).To(BeEmpty())
		s3.SetChecksumHeadersForTest(h, nil)
		Expect(h).To(BeEmpty())
	})
	It("answers no CopyPartResult checksum for a type AWS does not define, which the document has no element for", storeless.Spec, func() {
		Expect(s3.CopyPartChecksumForTest(&cksum.Cksum{Type: cksum.BLAKE3, Digest: make([]byte, 32)})).To(BeFalse())
		Expect(s3.CopyPartChecksumForTest(nil)).To(BeFalse())
		Expect(s3.CopyPartChecksumForTest(&cksum.Cksum{Type: cksum.SHA1, Digest: make([]byte, 20)})).To(BeTrue())
	})
})

var _ = Describe("checksums on reads", func() {
	// The op builds every checksum a read reports from a record
	// cksum.DecodeAttr accepted; the handler still refuses to render one that
	// is not well-formed, so no byte the store holds reaches a header raw.
	DescribeTable("renders no read checksum it is handed that is not well-formed", storeless.Spec,
		func(c *op.ReadChecksum) {
			h := http.Header{}
			s3.SetReadChecksumForTest(h, c)
			Expect(h).To(BeEmpty())
			Expect(s3.ObjectAttrsChecksumForTest(c)).To(Equal("<Checksum></Checksum>"))
		},
		Entry("nil", nil),
		Entry("a CR and LF inside the armor, which encoding/base64 skips",
			&op.ReadChecksum{Type: cksum.SHA256, Value: digestArmor[:20] + "\r\n" + digestArmor[20:], ChecksumType: cksum.FullObjectType}),
		Entry("a NUL after the armor", &op.ReadChecksum{Type: cksum.SHA256, Value: digestArmor + "\x00", ChecksumType: cksum.FullObjectType}),
		Entry("a header after the part count", &op.ReadChecksum{Type: cksum.SHA256, Value: digestArmor + "-2\r\nX-Injected: yes", ChecksumType: cksum.CompositeType}),
		Entry("an empty part count", &op.ReadChecksum{Type: cksum.SHA256, Value: digestArmor + "-", ChecksumType: cksum.CompositeType}),
		Entry("a digest shorter than the type's", &op.ReadChecksum{Type: cksum.SHA256, Value: "q6urqw==", ChecksumType: cksum.FullObjectType}),
		Entry("the armor without its padding", &op.ReadChecksum{Type: cksum.SHA256, Value: strings.TrimRight(digestArmor, "="), ChecksumType: cksum.FullObjectType}),
		Entry("type none", &op.ReadChecksum{Type: cksum.None, ChecksumType: cksum.FullObjectType}),
		Entry("a type with no id", &op.ReadChecksum{Type: 9, Value: "q6urq6urq6urq6urq6urqw==", ChecksumType: cksum.FullObjectType}),
		Entry("another checksum type", &op.ReadChecksum{Type: cksum.SHA256, Value: digestArmor, ChecksumType: "FULL_OBJECT\r\nX-Injected: yes"}),
	)
	It("renders a well-formed read checksum, a composite's part count included", storeless.Spec, func() {
		c := &op.ReadChecksum{Type: cksum.SHA256, Value: digestArmor + "-10000", ChecksumType: cksum.CompositeType}
		h := http.Header{}
		s3.SetReadChecksumForTest(h, c)
		Expect(checksumHeaders(h)).To(Equal(map[string]string{"x-amz-checksum-sha256": digestArmor + "-10000", "x-amz-checksum-type": "COMPOSITE"}))
		Expect(s3.ObjectAttrsChecksumForTest(c)).To(Equal("<Checksum><ChecksumSHA256>" + digestArmor + "-10000</ChecksumSHA256><ChecksumType>COMPOSITE</ChecksumType></Checksum>"))
	})
	DescribeTable("renders a listed part's checksum only for a record Valid accepts", storeless.Spec,
		func(c *cksum.Cksum, want string) {
			Expect(s3.PartChecksumForTest(c)).To(Equal(want))
		},
		Entry("a SHA256", &cksum.Cksum{Type: cksum.SHA256, Digest: storedDigest()}, "<ChecksumSHA256>"+digestArmor+"</ChecksumSHA256>"),
		Entry("a BLAKE3, whatever AWS defines", &cksum.Cksum{Type: cksum.BLAKE3, Digest: storedDigest()}, "<ChecksumBLAKE3>"+digestArmor+"</ChecksumBLAKE3>"),
		Entry("nil", (*cksum.Cksum)(nil), ""),
		Entry("type none", &cksum.Cksum{}, ""),
		Entry("a digest shorter than the type's", &cksum.Cksum{Type: cksum.SHA256, Digest: storedDigest()[:4]}, ""),
		Entry("a type with no id", &cksum.Cksum{Type: 9, Digest: storedDigest()[:16]}, ""),
	)
})

var _ = Describe("deleteResultElement", func() {
	DescribeTable("renders send_partial_response's elements", storeless.Spec,
		func(res op.DeleteResult, quiet bool, want string) {
			Expect(s3.DeleteResultElementForTest(res, quiet)).To(Equal(want))
		},
		Entry("a plain delete", op.DeleteResult{Key: meta.ObjKey{Name: "k"}}, false, "<Deleted><Key>k</Key></Deleted>"),
		Entry("a versioned delete without a versionId that created a marker",
			op.DeleteResult{Key: meta.ObjKey{Name: "key"}, DeleteMarker: true, MarkerVersionID: "mv1"}, false,
			"<Deleted><Key>key</Key><DeleteMarker>true</DeleteMarker><DeleteMarkerVersionId>mv1</DeleteMarkerVersionId></Deleted>"),
		Entry("a delete of one version names it",
			op.DeleteResult{Key: meta.ObjKey{Name: "key", Instance: "v7"}}, false,
			"<Deleted><Key>key</Key><VersionId>v7</VersionId></Deleted>"),
		Entry("quiet hides a success", op.DeleteResult{Key: meta.ObjKey{Name: "k"}}, true, ""),
		Entry("quiet still reports a failure, with its empty VersionId",
			op.DeleteResult{Key: meta.ObjKey{Name: "k"}, Err: op.ErrAccessDenied}, true,
			"<Error><Key>k</Key><VersionId></VersionId><Code>AccessDenied</Code><Message>AccessDenied</Message></Error>"),
		Entry("a failure names the key's version",
			op.DeleteResult{Key: meta.ObjKey{Name: "k", Instance: "v1"}, Err: op.ErrPreconditionFailed}, false,
			"<Error><Key>k</Key><VersionId>v1</VersionId><Code>PreconditionFailed</Code><Message>PreconditionFailed</Message></Error>"),
		Entry("names are escaped as xml_stream_escaper escapes them",
			op.DeleteResult{Key: meta.ObjKey{Name: "a&b<c>\"d'e\x01"}}, false,
			"<Deleted><Key>a&amp;b&lt;c&gt;&quot;d&apos;e&#x01;</Key></Deleted>"),
	)
})

var _ = Describe("parseDelete", func() {
	DescribeTable("fails a document as each release's execute answers it", storeless.Spec,
		func(body string, squid, tentacle error, tentacleMsg string) {
			_, _, err := s3.ParseDeleteForTest([]byte(body), denc.Squid)
			Expect(err).To(MatchError(squid), "-EINVAL, rgw_op.cc:7025-7039 at v19.2.6")
			Expect(op.AsError(err).Message).To(BeEmpty())
			_, _, err = s3.ParseDeleteForTest([]byte(body), denc.Tentacle)
			Expect(err).To(MatchError(tentacle))
			Expect(op.AsError(err).Message).To(Equal(tentacleMsg), "v20.2.4 rgw_op.cc:7935-7946")
		},
		Entry("a document that does not parse", "<Delete>", op.ErrInvalidArgument, op.ErrMalformedXML, "Failed to parse xml input"),
		Entry("an Object without a Key", "<Delete><Object/></Delete>", op.ErrInvalidArgument, op.ErrMalformedXML, "Failed to parse xml input"),
		Entry("a root other than Delete", "<Remove/>", op.ErrInvalidArgument, op.ErrMalformedXML, "Missing require element Delete"),
	)
	It("reads the entries, their conditions and Quiet", storeless.Spec, func() {
		entries, quiet, err := s3.ParseDeleteForTest([]byte("<Delete><Quiet>true</Quiet><Object><Key>k</Key><VersionId>v</VersionId>"+
			"<ETag>e</ETag><Size>5</Size><LastModifiedTime>Mon, 28 Sep 2026 12:00:00 GMT</LastModifiedTime></Object></Delete>"), denc.Squid)
		Expect(err).NotTo(HaveOccurred())
		Expect(quiet).To(BeTrue())
		Expect(entries).To(HaveLen(1))
		Expect(entries[0].Key).To(Equal(meta.ObjKey{Name: "k", Instance: "v"}))
		Expect(entries[0].IfMatch).To(HaveValue(Equal("e")))
		Expect(entries[0].IfMatchSize).To(HaveValue(BeEquivalentTo(5)))
		Expect(entries[0].IfMatchLastModified).To(Equal(writeMtime))
	})
})

var _ = Describe("Handler", storeless.Spec, func() {
	var h *s3.Handler
	BeforeEach(func() { h = newHandler(nil, s3.AnonymousOnly{}, s3.Config{}) })

	It("answers 400 for a NUL in the path before dispatch", func() {
		rec := serveReq(h, http.MethodGet, "/plain/a%00b", nil)
		Expect(rec.Code).To(Equal(400))
		Expect(rec.Body.String()).To(ContainSubstring("<Code>InvalidRequest</Code>"))
		Expect(rec.Body.String()).NotTo(ContainSubstring("<BucketName>"))
	})
	Describe("names the bucket in an error document only once postauth_init has run", func() {
		It("an object subresource on a bucket, refused in get_handler", func() {
			rec := serveReq(h, http.MethodGet, "/plain?partNumber=1", nil)
			Expect(rec.Body.String()).To(ContainSubstring("<Code>MethodNotAllowed</Code>"))
			Expect(rec.Body.String()).NotTo(ContainSubstring("<BucketName>"))
		})
	})
	// The order radosgw reads a copy source in is handler_test.go's table's.
	DescribeTable("refuses a copy source radosgw cannot parse where RGWHandler_REST_S3::init does",
		func(method, target string, code int, errCode string, hdr ...string) {
			rec := serveReq(h, method, target, nil, hdr...)
			Expect(rec.Code).To(Equal(code), rec.Body.String())
			Expect(rec.Body.String()).To(ContainSubstring("<Code>" + errCode + "</Code>"))
		},
		Entry("on any method and scope", http.MethodGet, "/plain/k", 400, "InvalidArgument", "x-amz-copy-source", "/src"),
		Entry("with an empty key", http.MethodPut, "/plain/k", 400, "InvalidArgument", "x-amz-copy-source", "src/"),
		Entry("before get_op's refusal of an unknown method", "PATCH", "/plain/k", 400, "InvalidArgument", "x-amz-copy-source", "/src"),
		Entry("before get_op's refusal of a route without an op", http.MethodPut, "/plain?logging", 400, "InvalidArgument", "x-amz-copy-source", "/src"),
		Entry("before authentication", http.MethodGet, "/plain/k", 400, "InvalidArgument",
			"x-amz-copy-source", "/src", "Authorization", "AWS4-HMAC-SHA256 Credential=x"),
		Entry("after get_handler's refusal of an object subresource on a bucket", http.MethodPut, "/plain?partNumber=1", 405, "MethodNotAllowed",
			"x-amz-copy-source", "/src"),
	)
	Describe("route binding", func() {
		route := func(context.Context, http.ResponseWriter, *op.Request) error { return nil }
		It("refuses an entry whose scope never routes its name", func() {
			Expect(func() {
				s3.NewHandlerWithForTest(testEnv(nil), s3.AnonymousOnly{}, s3.Config{}, s3.UnitHandlersForTest{
					Object: map[string]s3.HandlerFunc{"list_buckets": route},
				})
			}).To(PanicWith(ContainSubstring(`"list_buckets"`)))
		})
		It("refuses a multipart entry routed in more than one scope", func() {
			Expect(func() {
				s3.NewHandlerWithForTest(testEnv(nil), s3.AnonymousOnly{}, s3.Config{}, s3.UnitHandlersForTest{
					Multipart: map[string]s3.HandlerFunc{"get_acls": route},
				})
			}).To(PanicWith(ContainSubstring(`"get_acls"`)))
		})
		It("refuses a scope and name bound twice", func() {
			Expect(func() {
				s3.NewHandlerWithForTest(testEnv(nil), s3.AnonymousOnly{}, s3.Config{}, s3.UnitHandlersForTest{
					Object:    map[string]s3.HandlerFunc{"list_multipart": route},
					Multipart: map[string]s3.HandlerFunc{"list_multipart": route},
				})
			}).To(PanicWith(ContainSubstring(`"list_multipart"`)))
		})
	})
	Describe("the request id is on every line of a request that fails, once", func() {
		It("refused before dispatch", func() {
			buf := captureLogAt(slog.LevelDebug)
			rec := serveReq(h, "PATCH", "/", nil)
			recs := logRecords(buf)
			Expect(recs).To(ContainElement(HaveKeyWithValue("msg", "request done")))
			for _, r := range recs {
				Expect(r).To(HaveKeyWithValue("request_id", exactHeader(rec.Header(), "x-amz-request-id")), "line %q", r["msg"])
			}
			Expect(strings.Count(buf.String(), `"request_id"`)).To(Equal(len(recs)), "one request_id a line")
		})
	})
})

var _ = Describe("response writer", func() {
	It("sets a length the op names together with Accept-Ranges, as dump_content_length does", storeless.Spec, func() {
		h := http.Header{}
		s3.SetContentLength(h, 1024)
		Expect(h).To(Equal(http.Header{"Content-Length": {"1024"}, "Accept-Ranges": {"bytes"}}))
	})
})

// errReader fails every read with err.
type errReader struct{ err error }

func (e errReader) Read([]byte) (int, error) { return 0, e.err }

var _ = Describe("AnonymousOnly", func() {
	It("authenticates an unsigned request as anonymous, its payload unsigned", func(ctx SpecContext) {
		req := httptest.NewRequestWithContext(ctx, http.MethodGet, "/?versionId=x", errReader{errors.New("unread")})
		res, err := s3.AnonymousOnly{}.Authenticate(ctx, req, op.PayloadSigned)
		Expect(err).NotTo(HaveOccurred())
		Expect(res.Identity).To(Equal(op.Anonymous()))
		Expect(res.PayloadSHA256).To(Equal("UNSIGNED-PAYLOAD"))
		Expect(res.Body).To(BeNil(), "the request keeps its own body")
		Expect(res.Route).To(Equal(op.RouteAnonymous), "an unset route would read nothing of the query")
	})
	It("refuses credentials however the query spells their names", func(ctx SpecContext) {
		for _, target := range []string{"/?X-AMZ-CREDENTIAL=a", "/?awsaccesskeyid=a", "/?signature=a"} {
			_, err := s3.AnonymousOnly{}.Authenticate(ctx, httptest.NewRequestWithContext(ctx, http.MethodGet, target, nil), 0)
			Expect(err).To(MatchError(op.ErrNotImplemented), target)
		}
		req := httptest.NewRequestWithContext(ctx, http.MethodGet, "/", bytes.NewReader(nil))
		req.Header.Set("Authorization", "")
		_, err := s3.AnonymousOnly{}.Authenticate(ctx, req, 0)
		Expect(err).To(MatchError(op.ErrNotImplemented), "an empty Authorization header")
	})
	It("refuses every browser upload's credentials, as does a function adapted to Authenticate", func(ctx SpecContext) {
		creds := op.BrowserUploadCredentials{AccessKey: "AKALICE", Signature: "sig", Policy: "e30="}
		res, err := s3.AnonymousOnly{}.AuthenticateBrowserUpload(ctx, creds)
		Expect(err).To(MatchError(op.ErrNotImplemented), "AnonymousOnly")
		Expect(res).To(BeNil(), "AnonymousOnly")
		anon := s3.AuthenticatorFunc(func(context.Context, *http.Request, op.PayloadForms) (*op.AuthResult, error) {
			return &op.AuthResult{Identity: op.Anonymous(), Route: op.RouteAnonymous}, nil
		})
		res, err = anon.AuthenticateBrowserUpload(ctx, creds)
		Expect(err).To(MatchError(op.ErrNotImplemented), "AuthenticatorFunc")
		Expect(res).To(BeNil(), "AuthenticatorFunc never answers its function's anonymous identity")
	})
})

var _ = Describe("PostAuthInit's x-amz-mfa", storeless.Spec, func() {
	It("notes the header in an env without a verifier", func(ctx SpecContext) {
		p := mfaParsed(ctx, "/plain/k", &meta.UserInfo{UserID: meta.UserID{ID: "alice"}, MFAIDs: []string{"SERIAL"}}, nil, "SERIAL 123456")
		Expect(s3.PostAuthInit(ctx, p)).To(Succeed())
		Expect(p.Req.MFAPresent).To(BeTrue())
		Expect(p.Req.MFAVerified).To(BeFalse())
	})
	It("checks no code in an env without a verifier", func(ctx SpecContext) {
		p := mfaParsed(ctx, "/plain/k", &meta.UserInfo{UserID: meta.UserID{ID: "alice"}, MFAIDs: []string{"SERIAL"}}, nil, "SERIAL 123456")
		Expect(s3.PostAuthInit(ctx, p)).To(Succeed())
		Expect(p.Req.MFAVerified).To(BeFalse())
	})

	// The driver's verifier, the only one there is, never gives a true verdict
	// beside an error, so no cluster can answer this.
	DescribeTable("logs a check that could not run and carries on unverified",
		func(ctx SpecContext, verdict bool) {
			buf := captureLogAt(slog.LevelDebug)
			verifier := &opfakes.FakeMFAVerifier{}
			verifier.VerifyMFAReturns(verdict, errors.New("otp check of device \"SERIAL\" in user:alice: rados: ret=-5"))
			alice := &meta.UserInfo{UserID: meta.UserID{ID: "alice"}, MFAIDs: []string{"SERIAL"}}
			p := mfaParsed(ctx, "/plain/k", alice, verifier, "SERIAL 123456")
			Expect(s3.PostAuthInit(ctx, p)).To(Succeed())
			Expect(p.Req.MFAVerified).To(BeFalse())
			Expect(logRecords(buf)).To(ContainElement(SatisfyAll(
				HaveKeyWithValue("level", "WARN"),
				HaveKeyWithValue("error", ContainSubstring("rados: ret=-5")),
			)), buf.String())
			Expect(loggedValues(buf)).NotTo(ContainSubstring("123456"))
		},
		Entry("even a true verdict beside the error", true),
	)
})

var _ = Describe("the handler's x-amz-mfa", storeless.Spec, func() {
	// net/textproto refuses the header line, and net/http answers the bare
	// 400 it gives a request it cannot read.
	It("never sees a NUL: net/http answers 400 to a header value holding one before any handler runs", func(ctx SpecContext) {
		env := testEnv(nil)
		var seen *op.Request
		h := s3.NewHandler(env, s3.AnonymousOnly{}, testConfig(s3.Config{}))
		h.Register("get_obj", ok(&seen))
		srv := httptest.NewServer(h)
		DeferCleanup(srv.Close)
		var d net.Dialer
		conn, err := d.DialContext(ctx, "tcp", srv.Listener.Addr().String())
		Expect(err).NotTo(HaveOccurred())
		DeferCleanup(conn.Close)
		_, err = fmt.Fprintf(conn, "GET /plain/k HTTP/1.1\r\nHost: %s\r\nX-Amz-Mfa: SERIAL 123456\x00\r\nConnection: close\r\n\r\n", srv.Listener.Addr())
		Expect(err).NotTo(HaveOccurred())
		resp, err := http.ReadResponse(bufio.NewReader(conn), nil)
		Expect(err).NotTo(HaveOccurred())
		DeferCleanup(resp.Body.Close)
		Expect(resp.StatusCode).To(Equal(http.StatusBadRequest))
		Expect(resp.Header.Get("x-amz-request-id")).To(BeEmpty(), "the handler never ran")
		Expect(seen).To(BeNil())
	})
})
