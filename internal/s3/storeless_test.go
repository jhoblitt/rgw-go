package s3_test

import (
	"context"
	"fmt"
	"net/http"
	"regexp"
	"strings"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jhoblitt/rgw-go/internal/denc"
	"github.com/jhoblitt/rgw-go/internal/meta"
	"github.com/jhoblitt/rgw-go/internal/op"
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
	"bucket/multi_object_delete", "bucket/list_bucket_multiparts",

	"object/get_obj", "object/get_obj_tags", "object/get_obj_attrs", "object/get_acls", "object/put_obj",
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
	It("refuses a source with no key before authenticating, as RGWHandler_REST_S3::init does", storeless.Spec, func(ctx SpecContext) {
		w := newWriteWorld(ctx, denc.Squid)
		expectError(w.send(w.alice, http.MethodPut, "/plain/dst", "", "X-Amz-Copy-Source", "nothing"), 400, "InvalidArgument")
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
