//go:build integration

package op_test

import (
	"net/http"
	"strings"
	"syscall"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jhoblitt/rgw-go/internal/denc"
	"github.com/jhoblitt/rgw-go/internal/lifecycle"
	"github.com/jhoblitt/rgw-go/internal/meta"
	"github.com/jhoblitt/rgw-go/internal/op"
	"github.com/jhoblitt/rgw-go/internal/tags"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephtap"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephtest"
)

// lifecycleAttr is a lifecycle configuration holding rules, as the bucket
// stores it.
func lifecycleAttr(rules ...lifecycle.Rule) map[string][]byte {
	c := lifecycle.Configuration{Rules: rules}
	e := denc.NewEncoder()
	c.Encode(e, denc.Squid)
	return map[string][]byte{op.AttrLC: e.Bytes()}
}

var _ = Describe("what the ops report for the lifecycle headers", cephtest.CheckCluster, func() {
	var f *writeFixture
	BeforeEach(func(ctx SpecContext) { f = newMPSite(ctx) })
	// tagged is the tags attr of the tag set k=v.
	tagged := func() []byte {
		var s tags.Set
		Expect(s.Add("k", "v", tags.MaxObjectTags)).To(Succeed())
		return encodeTags(s)
	}

	Describe("CopyObject", func() {
		It("reports the destination's tags and size before compression as the store gives them", func(ctx SpecContext) {
			f = newCompressedSite(ctx)
			data := strings.Repeat("a", 4096)
			f.putAttrs(ctx, "src", data, map[string][]byte{tags.Attr: tagged()})
			o := f.copyOf("src")
			Expect(op.Run(ctx, o, f.req(http.MethodPut, "plain", "dst"))).To(Succeed())
			Expect([]any{o.Tags, o.OrigSize}).To(Equal([]any{tagged(), uint64(len(data))}))
			Expect(f.stat(ctx, "dst").Size).To(BeNumerically("<", len(data)), "the copy is compressed")
		})
	})

	Describe("CompleteMultipart", func() {
		It("reports the completed object's tags and size before compression as the store gives them", func(ctx SpecContext) {
			f = newCompressedSite(ctx)
			f.env.Multipart = f.store
			data := strings.Repeat("a", 4096)
			up := f.site().AddUpload(f.rec, meta.ObjKey{Name: "k"}, op.UploadParams{Placement: f.rec.Info.PlacementRule, Attrs: map[string][]byte{
				meta.AttrACL: f.aliceACL, tags.Attr: tagged(),
			}}, data)
			body := `<CompleteMultipartUpload><Part><PartNumber>1</PartNumber><ETag>"` + md5Hex([]byte(data)) + `"</ETag></Part></CompleteMultipartUpload>`
			o := &op.CompleteMultipart{UploadID: up.ID}
			Expect(op.Run(ctx, o, f.bodyReq(http.MethodPost, "k", body))).To(Succeed())
			Expect([]any{o.Tags, o.OrigSize}).To(Equal([]any{tagged(), uint64(len(data))}))
			Expect(f.stat(ctx, "k").Size).To(BeNumerically("<", len(data)), "the object is compressed")
		})
	})

	Describe("ListParts", func() {
		aborting := func(id, prefix string) lifecycle.Rule {
			return lifecycle.Rule{ID: id, Prefix: prefix, Status: "Enabled", MPExpiration: lifecycle.Expiration{Days: "1"}}
		}
		var (
			id string
			// entry is where the upload's index entry is, the one record of its
			// initiation, and initiation takes what reads it.
			entry      place
			entryKey   string
			initiation *cephtap.Arm
		)
		BeforeEach(func() {
			up := f.site().AddUpload(f.rec, meta.ObjKey{Name: "k"}, op.UploadParams{Attrs: map[string][]byte{meta.AttrACL: f.aliceACL}})
			id = up.ID
			entry, entryKey = placeOf(f.site().Shard(f.rec, "k")), "_multipart_k."+id+".meta"
			initiation = f.watch(cephtap.Reads, f.site().Site.At(entry.pool, entry.ns, entry.oid))
		})
		list := func(ctx SpecContext) (*op.ListParts, error) {
			GinkgoHelper()
			o := &op.ListParts{UploadID: id, MaxParts: 10}
			return o, op.Run(ctx, o, f.req(http.MethodGet, "plain", "k"))
		}

		It("reads the upload's initiation for a bucket whose lifecycle aborts uploads of the key", func(ctx SpecContext) {
			f.setBucketAttrs(ctx, lifecycleAttr(aborting("a", "")))
			o, err := list(ctx)
			Expect(err).NotTo(HaveOccurred())
			en, ok := f.site().Site.Entry(entry.pool, entry.ns, entry.oid, entryKey)
			Expect(ok).To(BeTrue(), "the upload GetUpload read has an entry")
			Expect(o.Initiated).To(BeTemporally("==", en.Meta.Mtime))
			Expect(initiation.Hits()).To(Equal(1))
		})

		DescribeTable("reads no initiation where no abort header could follow",
			func(ctx SpecContext, set func() map[string][]byte) {
				if attrs := set(); attrs != nil {
					f.setBucketAttrs(ctx, attrs)
				}
				o, err := list(ctx)
				Expect(err).NotTo(HaveOccurred())
				Expect(o.Initiated).To(BeZero())
				Expect(initiation.Hits()).To(BeZero())
			},
			Entry("a bucket without a lifecycle configuration", func() map[string][]byte { return nil }),
			Entry("a configuration whose rules abort no upload", func() map[string][]byte {
				return lifecycleAttr(lifecycle.Rule{ID: "e", Status: "Enabled", Expiration: lifecycle.Expiration{Days: "1"}})
			}),
			Entry("an abort rule of another prefix", func() map[string][]byte { return lifecycleAttr(aborting("a", "logs/")) }),
			Entry("a disabled abort rule", func() map[string][]byte {
				r := aborting("a", "")
				r.Status = "Disabled"
				return lifecycleAttr(r)
			}),
			Entry("a configuration that does not decode", func() map[string][]byte { return map[string][]byte{op.AttrLC: {1}} }),
		)

		It("is the zero time for an upload whose index entry the store does not find", func(ctx SpecContext) {
			f.setBucketAttrs(ctx, lifecycleAttr(aborting("a", "")))
			f.site().Site.RemoveEntry(entry.pool, entry.ns, entry.oid, entryKey)
			o, err := list(ctx)
			Expect(err).NotTo(HaveOccurred())
			Expect(o.Initiated).To(BeZero())
			Expect(initiation.Hits()).To(Equal(1))
		})

		It("fails with the store's error when the initiation cannot be read", func(ctx SpecContext) {
			f.setBucketAttrs(ctx, lifecycleAttr(aborting("a", "")))
			Expect(initiation.Hits()).To(BeZero())
			initiation.Disarm()
			f.site().Site.FailNextRead(entry.pool, entry.ns, entry.oid, syscall.EIO)
			_, err := list(ctx)
			Expect(err).To(MatchError(op.ErrUnknown))
		})
	})
})
