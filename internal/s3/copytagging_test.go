//go:build integration

package s3_test

import (
	"net/http"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jhoblitt/rgw-go/internal/denc"
	"github.com/jhoblitt/rgw-go/internal/meta"
	"github.com/jhoblitt/rgw-go/internal/tags"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephtest"
)

// tagSet is the set of the pairs k1, v1, k2, v2, ..., given in key order.
func tagSet(kv ...string) tags.Set {
	var set tags.Set
	for i := 0; i+1 < len(kv); i += 2 {
		set.Tags = append(set.Tags, tags.Tag{Key: kv[i], Value: kv[i+1]})
	}
	return set
}

// sourceTags are the tags of the copy specs' source.
func sourceTags() tags.Set { return tagSet("key1", "value1", "key2", "value2") }

// A copy's tags follow x-amz-tagging-directive, whatever its
// x-amz-metadata-directive: the source's under COPY, the default, and the
// request's x-amz-tagging under REPLACE, none when it is absent.
var _ = Describe("a copy's x-amz-tagging-directive", cephtest.CheckCluster, func() {
	for _, rel := range []denc.Release{denc.Squid, denc.Tentacle} {
		Describe("on "+rel.String(), Label(rel.String()), func() {
			var w *writeWorld
			BeforeEach(func(ctx SpecContext) {
				w = newWriteWorld(ctx, rel)
				rec := w.send(w.alice, http.MethodPut, "/plain/tagged", "hello",
					"X-Amz-Tagging", "key1=value1&key2=value2", "X-Amz-Meta-Old", "o")
				Expect(rec.Code).To(Equal(200), rec.Body.String())
			})

			DescribeTable("stores the tags the directive names and GetObjectTagging reads them back",
				func(ctx SpecContext, hdr []string, want tags.Set, wantMeta string) {
					rec := w.send(w.alice, http.MethodPut, "/plain/dst", "",
						append([]string{"X-Amz-Copy-Source", "/plain/tagged", "X-Amz-Meta-New", "n"}, hdr...)...)
					Expect(rec.Code).To(Equal(200), rec.Body.String())
					got := w.send(w.alice, http.MethodGet, "/plain/dst?tagging", "")
					Expect(got.Code).To(Equal(200), got.Body.String())
					Expect(got.Body.String()).To(HaveSuffix(string(want.MarshalS3XML())), "GetObjectTagging")
					st := w.stat(ctx, "dst")
					if want.Len() == 0 {
						Expect(st.Attrs).NotTo(HaveKey(tags.Attr), "no tags attr for no tags")
					} else {
						Expect(st.Attrs).To(HaveKeyWithValue(tags.Attr, encodeTags(want)),
							"RGWObjTags' encoding, as PutObject stores a tag set")
					}
					Expect(st.Attrs).To(HaveKey(meta.AttrMetaPrefix+wantMeta), "the metadata the metadata directive names")
				},
				Entry("COPY, the default, ignoring x-amz-tagging",
					[]string{"X-Amz-Tagging", "key3=value3"}, sourceTags(), "old"),
				Entry("COPY, named in any case",
					[]string{"X-Amz-Tagging-Directive", "copy", "X-Amz-Tagging", "key3=value3"}, sourceTags(), "old"),
				Entry("REPLACE, with x-amz-tagging",
					[]string{"X-Amz-Tagging-Directive", "REPLACE", "X-Amz-Tagging", "key3=value3&key4=value4"},
					tagSet("key3", "value3", "key4", "value4"), "old"),
				Entry("REPLACE, named in any case",
					[]string{"X-Amz-Tagging-Directive", "Replace", "X-Amz-Tagging", "key3=value3"}, tagSet("key3", "value3"), "old"),
				Entry("REPLACE, without x-amz-tagging",
					[]string{"X-Amz-Tagging-Directive", "REPLACE"}, tags.Set{}, "old"),
				Entry("REPLACE, with an empty x-amz-tagging",
					[]string{"X-Amz-Tagging-Directive", "REPLACE", "X-Amz-Tagging", ""}, tags.Set{}, "old"),
				Entry("COPY, under metadata REPLACE",
					[]string{"X-Amz-Metadata-Directive", "REPLACE", "X-Amz-Tagging", "key3=value3"}, sourceTags(), "new"),
				Entry("COPY named, under metadata REPLACE",
					[]string{"X-Amz-Metadata-Directive", "REPLACE", "X-Amz-Tagging-Directive", "COPY"}, sourceTags(), "new"),
				Entry("REPLACE, under metadata REPLACE",
					[]string{"X-Amz-Metadata-Directive", "REPLACE", "X-Amz-Tagging-Directive", "REPLACE", "X-Amz-Tagging", "key3=value3"},
					tagSet("key3", "value3"), "new"),
				Entry("REPLACE without x-amz-tagging, under metadata REPLACE",
					[]string{"X-Amz-Metadata-Directive", "REPLACE", "X-Amz-Tagging-Directive", "REPLACE"}, tags.Set{}, "new"),
			)

			It("refuses any other directive 400 InvalidArgument before it reads the source, and copies nothing", func(ctx SpecContext) {
				for _, d := range []string{"FOO", "", "REPLACEX", "COPY "} {
					rec := w.send(w.alice, http.MethodPut, "/plain/dst", "",
						"X-Amz-Copy-Source", "/plain/missing", "X-Amz-Tagging-Directive", d, "X-Amz-Tagging", "key3=value3")
					expectError(rec, 400, "InvalidArgument")
					Expect(rec.Body.String()).To(ContainSubstring("<Message>Unknown tagging directive.</Message>"), "%q", d)
				}
				Expect(w.send(w.alice, http.MethodHead, "/plain/dst", "").Code).To(Equal(404))
			})

			It("refuses a tag header REPLACE would store that does not parse, under either metadata directive, and ignores it under COPY", func(ctx SpecContext) {
				for _, md := range []string{"COPY", "REPLACE"} {
					for _, bad := range []string{"k=v&", "a=1&b=2&c=3&d=4&e=5&f=6&g=7&h=8&i=9&j=10&k=11", "project=a&z=1\t2"} {
						rec := w.send(w.alice, http.MethodPut, "/plain/dst", "", "X-Amz-Copy-Source", "/plain/tagged",
							"X-Amz-Metadata-Directive", md, "X-Amz-Tagging-Directive", "REPLACE", "X-Amz-Tagging", bad)
						expectError(rec, 400, "InvalidArgument")
						Expect(w.send(w.alice, http.MethodHead, "/plain/dst", "").Code).To(Equal(404), "metadata %s, %q", md, bad)
						rec = w.send(w.alice, http.MethodPut, "/plain/kept", "", "X-Amz-Copy-Source", "/plain/tagged",
							"X-Amz-Metadata-Directive", md, "X-Amz-Tagging-Directive", "COPY", "X-Amz-Tagging", bad)
						Expect(rec.Code).To(Equal(200), "metadata %s, tagging COPY, %q: %s", md, bad, rec.Body.String())
						Expect(w.stat(ctx, "kept").Attrs).To(HaveKeyWithValue(tags.Attr, encodeTags(sourceTags())), "metadata %s, %q", md, bad)
					}
				}
			})

			It("still refuses a copy onto itself that replaces only its tags, as check_storage_class does", func(ctx SpecContext) {
				rec := w.send(w.alice, http.MethodPut, "/plain/tagged", "", "X-Amz-Copy-Source", "/plain/tagged",
					"X-Amz-Tagging-Directive", "REPLACE", "X-Amz-Tagging", "key3=value3")
				expectError(rec, 400, "InvalidRequest")
				Expect(w.stat(ctx, "tagged").Attrs).To(HaveKeyWithValue(tags.Attr, encodeTags(sourceTags())))
			})
		})
	}
})
