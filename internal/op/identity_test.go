package op_test

import (
	"strings"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jhoblitt/rgw-go/internal/op"
)

// routeReads is what each route may take from the query: its x-amz-meta-*
// and its x-amz-server-side-encryption*.
var routeReads = []struct {
	name             string
	route            op.AuthRoute
	meta, encryption bool
}{
	{"a result that names no route, which fails closed", op.RouteUnknown, false, false},
	{"an anonymous request, which may send the same names as headers", op.RouteAnonymous, true, true},
	{"SigV2's header route, which signs no query parameter but the sub-resources", op.RouteSigV2Header, false, false},
	{"SigV2's presigned route, which signs the query's meta and no encryption setting", op.RouteSigV2Query, true, false},
	{"SigV4 in the header, whose canonical query names every parameter", op.RouteSigV4Header, true, true},
	{"presigned SigV4", op.RouteSigV4Query, true, true},
	{"a POST object form, whose signature covers its policy alone", op.RouteBrowserUpload, false, false},
}

var _ = Describe("AuthRoute", func() {
	It("reads neither the query's meta nor its encryption on the zero value", func() {
		var rt op.AuthRoute
		Expect(rt.ReadsQueryMeta()).To(BeFalse(), "x-amz-meta-*")
		Expect(rt.ReadsQueryEncryption()).To(BeFalse(), "x-amz-server-side-encryption*")
	})

	It("has an entry in the route table for every route", func() {
		listed := map[op.AuthRoute]bool{}
		for _, r := range routeReads {
			listed[r.route] = true
		}
		for rt := range op.NumAuthRoutesForTest {
			Expect(listed).To(HaveKey(rt), "route %d", rt)
		}
		Expect(listed).To(HaveLen(int(op.NumAuthRoutesForTest)))
	})

	It("lets a read take from the query only what the route's signature covers, or an anonymous request sends", func() {
		for _, r := range routeReads {
			Expect(r.route.ReadsQueryMeta()).To(Equal(r.meta), "x-amz-meta-* on %s", r.name)
			Expect(r.route.ReadsQueryEncryption()).To(Equal(r.encryption), "x-amz-server-side-encryption* on %s", r.name)
		}
	})
})

var _ = Describe("RefuseUnreadBody", func() {
	hash := func(s string) *string { return &s }
	const empty = "e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855"

	It("passes a request whose signature holds its body to no hash, or to the empty body's", func() {
		Expect(op.RefuseUnreadBody(&op.Request{})).To(Succeed())
		Expect(op.RefuseUnreadBody(&op.Request{BodySHA256: hash(empty)})).To(Succeed())
	})

	DescribeTable("refuses any other hash",
		func(h string) {
			Expect(op.RefuseUnreadBody(&op.Request{BodySHA256: &h})).To(MatchError(op.ErrContentSHA256Mismatch))
		},
		Entry("another body's", "2cf24dba5fb0a30e26e83b2ac5b9e29e1b161e5c1fa7425e73043362938b9824"),
		Entry("none", ""),
		Entry("the empty body's in upper case, which radosgw tells apart", strings.ToUpper(empty)),
		Entry("the empty body's with a byte more", empty+"0"),
	)
})
