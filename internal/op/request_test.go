package op_test

import (
	"net/http"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jhoblitt/rgw-go/internal/meta"
	"github.com/jhoblitt/rgw-go/internal/op"
)

var _ = Describe("Request scope", func() {
	DescribeTable("is decided by bucket and object",
		func(bucket, object string, want op.Scope) {
			r := &op.Request{Bucket: bucket, Object: meta.ObjKey{Name: object}}
			Expect(r.Scope()).To(Equal(want))
		},
		Entry("service", "", "", op.ScopeService),
		Entry("bucket", "b", "", op.ScopeBucket),
		Entry("object", "b", "k", op.ScopeObject),
	)
})

var _ = Describe("Anonymous", func() {
	It("is radosgw's anonymous user with the full op mask", func() {
		id := op.Anonymous()
		Expect(id.Anonymous).To(BeTrue())
		Expect(id.Owner.String()).To(Equal("anonymous"), "rgw_owner string")
		Expect(id.OpMask).To(Equal(op.OpTypeAll), "RGWUserInfo's default op_mask")
		Expect(id.User).NotTo(BeNil())
		Expect(id.User.UserID.ID).To(Equal(op.AnonymousUserID))
	})
	It("builds the user info as a default-constructed RGWUserInfo, as rgw_get_anon_user does", func() {
		want := meta.NewUserInfo()
		want.UserID = meta.UserID{ID: op.AnonymousUserID}
		Expect(*op.Anonymous().User).To(Equal(want))
	})
	It("hands out a fresh user info each time", func() {
		op.Anonymous().User.DisplayName = "changed"
		Expect(op.Anonymous().User.DisplayName).To(BeEmpty())
	})
})

var _ = Describe("HeaderValue", func() {
	It("is the last value of a repeated header, and reports a present empty one", func() {
		h := http.Header{}
		h.Add("X-Amz-Acl", "public-read")
		h.Add("X-Amz-Acl", "private")
		h.Add("X-Amz-Empty", "")
		v, ok := op.HeaderValue(h, "x-amz-acl")
		Expect([]any{v, ok}).To(Equal([]any{"private", true}))
		v, ok = op.HeaderValue(h, "X-Amz-Empty")
		Expect([]any{v, ok}).To(Equal([]any{"", true}))
		v, ok = op.HeaderValue(h, "X-Amz-Absent")
		Expect([]any{v, ok}).To(Equal([]any{"", false}))
	})
})

var _ = Describe("CopyTaggingDirective", func() {
	DescribeTable("reads x-amz-tagging-directive as get_params reads x-amz-metadata-directive",
		func(values []string, replace, valid bool) {
			h := http.Header{}
			for _, v := range values {
				h.Add("X-Amz-Tagging-Directive", v)
			}
			gotReplace, gotValid := op.CopyTaggingDirective(h)
			Expect([]bool{gotReplace, gotValid}).To(Equal([]bool{replace, valid}))
		},
		Entry("absent, which is COPY", nil, false, true),
		Entry("COPY", []string{"COPY"}, false, true),
		Entry("REPLACE", []string{"REPLACE"}, true, true),
		Entry("REPLACE in another case", []string{"rEpLaCe"}, true, true),
		Entry("COPY in another case", []string{"copy"}, false, true),
		Entry("REPLACE up to a NUL", []string{"REPLACE\x00junk"}, true, true),
		Entry("the last of a repeated header", []string{"COPY", "REPLACE"}, true, true),
		Entry("empty", []string{""}, false, false),
		Entry("another word", []string{"MERGE"}, false, false),
		Entry("REPLACE with more after it", []string{"REPLACED"}, false, false),
		Entry("REPLACE after a NUL", []string{"\x00REPLACE"}, false, false),
	)
})

var _ = Describe("WarnLimit", func() {
	It("lets its limit through and counts the rest", func() {
		l := op.NewWarnLimit(2)
		Expect([]bool{l.Allow(), l.Allow(), l.Allow()}).To(Equal([]bool{true, true, false}))
		Expect(l.Refused()).To(Equal(1))
	})
	It("lets every warning through, and so refuses none, when nil", func() {
		var l *op.WarnLimit
		Expect(l.Allow()).To(BeTrue())
		Expect(l.Refused()).To(BeZero())
	})
})
