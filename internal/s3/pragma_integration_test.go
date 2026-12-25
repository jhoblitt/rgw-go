//go:build integration

package s3_test

import (
	"context"
	"crypto/md5" //nolint:gosec // S3's ETag
	"encoding/hex"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jhoblitt/rgw-go/internal/frontend"
	"github.com/jhoblitt/rgw-go/internal/meta"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephtest"
	"github.com/jhoblitt/rgw-go/internal/testutil/rgwpause"
)

// pragmaWrite is a write's two headers, and the Cache-Control each gateway
// stores for it, "" for none.
type pragmaWrite struct {
	hdr            []string
	rgwGo, radosgw string
}

var (
	pragmaAlone  = pragmaWrite{[]string{"Pragma", "no-cache"}, "no-cache", ""}
	pragmaWrites = []pragmaWrite{
		pragmaAlone,
		{nil, "", ""},
		{[]string{"Pragma", "no-cache", "Cache-Control", "no-cache"}, "no-cache", "no-cache"},
		{[]string{"Pragma", "no-cache", "Cache-Control", "max-age=60"}, "max-age=60", "max-age=60"},
	}
)

// net/http gives a request with Pragma: no-cache and no Cache-Control a
// Cache-Control: no-cache before any handler has it: docs/differences.md, "A
// write with Pragma: no-cache alone stores Cache-Control: no-cache".
var _ = Describe("the Cache-Control a write stores, beside a radosgw on the same site", cephtest.CheckCluster, func() {
	var (
		w        *ownWorld
		gateways []struct {
			name, url string
			stores    func(pragmaWrite) string
		}
	)
	BeforeEach(func(ctx SpecContext) {
		w = newOwnWorld(ctx)
		srv, err := frontend.New(frontend.Spec{
			Endpoints: []string{"127.0.0.1:0"}, RequestTimeout: 30 * time.Second, MaxHeaderSize: frontend.DefaultMaxHeaderSize,
		}, w.h(w.alice, nil, nil))
		Expect(err).NotTo(HaveOccurred())
		Expect(srv.Listen()).To(Succeed())
		serveCtx, cancel := context.WithCancel(context.WithoutCancel(ctx))
		served := make(chan error, 1)
		go func() { served <- srv.Serve(serveCtx) }()
		DeferCleanup(func() {
			cancel()
			Eventually(served).WithTimeout(frontend.DrainTimeout).WithPolling(10 * time.Millisecond).Should(Receive(BeNil()))
		})
		gateways = []struct {
			name, url string
			stores    func(pragmaWrite) string
		}{
			{"rgw-go", "http://" + srv.Addrs()[0].String(), func(c pragmaWrite) string { return c.rgwGo }},
			{"radosgw", rgwpause.Start(ctx, w.store).URL, func(c pragmaWrite) string { return c.radosgw }},
		}
		Expect(w.do(w.alice, http.MethodPut, "/plain/source", "x")).To(Equal(ownOK))
	})

	// served is an answer that must be a 200.
	served := func(rec *httptest.ResponseRecorder) *httptest.ResponseRecorder {
		GinkgoHelper()
		Expect(rec.Code).To(Equal(http.StatusOK), rec.Body.String())
		return rec
	}
	// begin begins an upload of plain's object key, and returns its id.
	begin := func(ctx context.Context, url, key string, hdr ...string) string {
		GinkgoHelper()
		_, after, _ := strings.Cut(served(aliceSends(ctx, url, http.MethodPost, "/plain/"+key+"?uploads", "", hdr...)).Body.String(), "<UploadId>")
		id, _, _ := strings.Cut(after, "</UploadId>")
		Expect(id).NotTo(BeEmpty())
		return id
	}
	// part puts the upload's one part, x.
	part := func(ctx context.Context, url, key, id, body string, hdr ...string) {
		GinkgoHelper()
		served(aliceSends(ctx, url, http.MethodPut, "/plain/"+key+"?partNumber=1&uploadId="+id, body, hdr...))
	}
	complete := func(ctx context.Context, url, key, id string) {
		GinkgoHelper()
		sum := md5.Sum([]byte("x")) //nolint:gosec // the ETag S3 gives a part
		served(aliceSends(ctx, url, http.MethodPost, "/plain/"+key+"?uploadId="+id,
			"<CompleteMultipartUpload><Part><PartNumber>1</PartNumber><ETag>"+hex.EncodeToString(sum[:])+"</ETag></Part></CompleteMultipartUpload>"))
	}
	// expectStored checks that plain's object key has the Cache-Control want
	// stored, and that each gateway's HEAD answers it.
	expectStored := func(ctx context.Context, key, want, what string) {
		GinkgoHelper()
		st, err := w.store.StatObject(ctx, w.bucket(ctx, "plain"), meta.ObjKey{Name: key})
		Expect(err).NotTo(HaveOccurred())
		Expect(st.Exists).To(BeTrue(), what)
		var attr []byte
		var header []string
		if want != "" {
			attr, header = []byte(want+"\x00"), []string{want}
		}
		Expect(st.Attrs[meta.AttrCacheControl]).To(Equal(attr), what)
		for _, g := range gateways {
			Expect(served(aliceSends(ctx, g.url, http.MethodHead, "/plain/"+key, "")).Header()["Cache-Control"]).To(Equal(header), "%s, from %s", what, g.name)
		}
	}

	DescribeTable("is the request's own, but for a Pragma: no-cache alone, of which rgw-go stores a Cache-Control and radosgw none",
		func(ctx SpecContext, write func(ctx context.Context, url, key string, hdr ...string)) {
			for i, c := range pragmaWrites {
				for _, g := range gateways {
					key := g.name + strconv.Itoa(i)
					write(ctx, g.url, key, c.hdr...)
					expectStored(ctx, key, g.stores(c), g.name+"'s write with "+strings.Join(c.hdr, " "))
				}
			}
		},
		Entry("PutObject", func(ctx context.Context, url, key string, hdr ...string) {
			served(aliceSends(ctx, url, http.MethodPut, "/plain/"+key, "x", hdr...))
		}),
		Entry("CopyObject that replaces the metadata", func(ctx context.Context, url, key string, hdr ...string) {
			served(aliceSends(ctx, url, http.MethodPut, "/plain/"+key, "",
				slices.Concat(hdr, []string{"X-Amz-Copy-Source", "/plain/source", "X-Amz-Metadata-Directive", "REPLACE"})...))
		}),
		Entry("CreateMultipartUpload", func(ctx context.Context, url, key string, hdr ...string) {
			id := begin(ctx, url, key, hdr...)
			part(ctx, url, key, id, "x")
			complete(ctx, url, key, id)
		}),
	)

	It("is not a copy's that keeps its source's metadata", func(ctx SpecContext) {
		for _, g := range gateways {
			served(aliceSends(ctx, g.url, http.MethodPut, "/plain/"+g.name, "", slices.Concat(pragmaAlone.hdr, []string{"X-Amz-Copy-Source", "/plain/source"})...))
			expectStored(ctx, g.name, "", g.name)
		}
	})

	It("is a part's with a Pragma: no-cache alone sent to rgw-go, and not the object's", func(ctx SpecContext) {
		for _, op := range []struct {
			name, body string
			hdr        []string
		}{{"UploadPart", "x", nil}, {"UploadPartCopy", "", []string{"X-Amz-Copy-Source", "/plain/source"}}} {
			for _, g := range gateways {
				key, what := g.name+op.name, op.name+" to "+g.name
				id := begin(ctx, g.url, key)
				part(ctx, g.url, key, id, op.body, slices.Concat(op.hdr, pragmaAlone.hdr)...)
				head := meta.ObjKey{NS: "multipart", Name: meta.MultipartPartName(meta.MultipartPrefix(key, id), 1)}
				stored := w.store.Site.Object(w.store.Head(w.bucket(ctx, "plain"), head))
				Expect(stored).NotTo(BeNil(), what)
				if want := g.stores(pragmaAlone); want != "" {
					Expect(stored.Xattrs).To(HaveKeyWithValue(meta.AttrCacheControl, []byte(want+"\x00")), what)
				} else {
					Expect(stored.Xattrs).NotTo(HaveKey(meta.AttrCacheControl), what)
				}
				complete(ctx, g.url, key, id)
				expectStored(ctx, key, "", what)
			}
		}
	})
})
