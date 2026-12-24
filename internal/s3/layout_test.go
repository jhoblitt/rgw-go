//go:build integration

package s3_test

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jhoblitt/rgw-go/internal/acl"
	"github.com/jhoblitt/rgw-go/internal/denc"
	"github.com/jhoblitt/rgw-go/internal/meta"
	"github.com/jhoblitt/rgw-go/internal/op"
	"github.com/jhoblitt/rgw-go/internal/op/opfakes"
	"github.com/jhoblitt/rgw-go/internal/s3"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephlink"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephstate"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephtest"
)

// layouts is a site's layout store, noting whose layouts it is asked for. Where
// a spec sets doc or err, that is what it hands out in place of the layout.
type layouts struct {
	op.LayoutStore
	asked []meta.ObjKey
	doc   op.LayoutDocument
	err   error
}

func (l *layouts) ObjectLayout(ctx context.Context, st *op.ObjectState) (op.LayoutDocument, error) {
	l.asked = append(l.asked, st.Key)
	if l.doc != nil || l.err != nil {
		return l.doc, l.err
	}
	return l.LayoutStore.ObjectLayout(ctx, st)
}

// writeCounter counts the writes the response gets.
type writeCounter struct {
	*httptest.ResponseRecorder
	writes int
}

func (c *writeCounter) Write(p []byte) (int, error) {
	c.writes++
	return c.ResponseRecorder.Write(p)
}

// leaver is a client that goes away once the first bytes reach it.
type leaver struct {
	*httptest.ResponseRecorder
	leave func()
}

func (c leaver) Write(p []byte) (int, error) {
	c.leave()
	return c.ResponseRecorder.Write(p)
}

var _ = Describe("the ?layout route", cephtest.CheckCluster, func() {
	var (
		w      *subresWorld
		layout *layouts
		// carol holds admin=read and neither owns plain nor holds a grant on it.
		carol op.Identity
	)
	as := func(id op.Identity) s3.Authenticator {
		return s3.AuthenticatorFunc(func(context.Context, *http.Request, op.PayloadForms) (*op.AuthResult, error) {
			return &op.AuthResult{Identity: id}, nil
		})
	}
	identityOf := func(rec *op.UserRecord) op.Identity {
		return op.Identity{User: &rec.Info, Owner: meta.UserOwner(rec.Info.UserID), OpMask: rec.Info.OpMask, Caps: rec.Info.Caps}
	}
	put := func(ctx context.Context, key meta.ObjKey, data string) {
		GinkgoHelper()
		_, err := w.store.PutObject(ctx, w.bucket(ctx), key, strings.NewReader(data), op.PutParams{
			Size: int64(len(data)), Attrs: map[string][]byte{meta.AttrACL: encodeACL(acl.DefaultPolicy(meta.UserOwner(w.alice.Info.UserID), "Alice"))},
		})
		Expect(err).NotTo(HaveOccurred())
	}
	BeforeEach(func(ctx SpecContext) {
		w = newSubresWorld(ctx, cephlink.Release())
		carol = identityOf(w.store.AddUser(meta.UserInfo{
			UserID: meta.UserID{ID: "carol"}, DisplayName: "Carol", OpMask: op.OpTypeAll, Caps: meta.Caps{"admin": meta.CapRead},
		}))
		layout = &layouts{LayoutStore: ceph(w.store)}
		w.env.Layout = layout
		put(ctx, meta.ObjKey{Name: "k"}, "data")
	})
	// editHead changes the attrs of k's head past the gateway.
	editHead := func(ctx context.Context, edit func(attrs map[string][]byte)) {
		GinkgoHelper()
		pool, ns, oid := ceph(w.store).Head(w.bucket(ctx), meta.ObjKey{Name: "k"})
		ceph(w.store).Site.Edit(pool, ns, oid, func(o *cephstate.Object) { edit(o.Xattrs) })
	}
	editManifest := func(ctx context.Context, edit func(m *meta.Manifest)) {
		GinkgoHelper()
		editHead(ctx, func(attrs map[string][]byte) {
			d := denc.NewDecoder(attrs[meta.AttrManifest])
			m := meta.DecodeManifest(d)
			Expect(d.Err()).NotTo(HaveOccurred())
			edit(&m)
			e := denc.NewEncoder()
			m.Encode(e, cephlink.Release())
			attrs[meta.AttrManifest] = e.Bytes()
		})
	}
	// stretch makes k an object of stripes stripes, of which its head alone
	// is there.
	stretch := func(ctx context.Context, stripes uint64) {
		GinkgoHelper()
		put(ctx, meta.ObjKey{Name: "k"}, strings.Repeat("\x00", 4<<20))
		editManifest(ctx, func(m *meta.Manifest) { m.ObjSize = stripes << 22 })
	}
	// document is k's layout as the store writes it.
	document := func(ctx context.Context) string {
		GinkgoHelper()
		st, err := w.store.StatObject(ctx, w.bucket(ctx), meta.ObjKey{Name: "k"})
		Expect(err).NotTo(HaveOccurred())
		doc, err := ceph(w.store).ObjectLayout(ctx, st)
		Expect(err).NotTo(HaveOccurred())
		var out strings.Builder
		_, err = doc.WriteTo(&out)
		Expect(err).NotTo(HaveOccurred())
		return out.String()
	}
	handler := func(id op.Identity) *s3.Handler { return s3.NewHandler(w.env, as(id), testConfig(s3.Config{})) }
	send := func(id op.Identity, method, target string) *httptest.ResponseRecorder {
		return serveReq(handler(id), method, target, nil)
	}
	expectRouteError := func(rec *httptest.ResponseRecorder, status int, code string) {
		GinkgoHelper()
		Expect(rec.Code).To(Equal(status), rec.Body.String())
		Expect(rec.Header().Get("Content-Type")).To(Equal("application/xml"))
		Expect(rec.Body.String()).To(ContainSubstring("<Code>" + code + "</Code>"))
	}

	DescribeTable("sends the document as it is, as application/json with its length, no Accept-Ranges, and its writes buffered",
		func(ctx SpecContext, prepare func(ctx context.Context), stripes int) {
			prepare(ctx)
			want := document(ctx)
			Expect(strings.Count(want, `"loc_size":`)).To(Equal(stripes))
			req := httptest.NewRequestWithContext(ctx, http.MethodGet, "/plain/k?layout", nil)
			rec := &writeCounter{ResponseRecorder: httptest.NewRecorder()}
			handler(carol).ServeHTTP(rec, req)
			Expect(rec.Code).To(Equal(http.StatusOK), rec.Body.String())
			Expect(rec.Header().Get("Content-Type")).To(Equal("application/json"))
			Expect(rec.Header().Get("Content-Length")).To(Equal(strconv.Itoa(len(want))))
			Expect(rec.Header()).NotTo(HaveKey("Accept-Ranges"), "the buffering filter's length, not dump_content_length's")
			Expect(exactHeader(rec.Header(), "x-amz-request-id")).NotTo(BeEmpty())
			Expect(rec.Body.String()).To(Equal(want))
			Expect(rec.writes).To(BeNumerically("<=", len(want)/4096+1), "%d stripes", stripes)
		},
		Entry("an object in its head, one stripe", func(context.Context) {}, 1),
		Entry("an empty object, no stripes", func(ctx context.Context) { put(ctx, meta.ObjKey{Name: "k"}, "") }, 0),
		Entry("a striped object whose entries run past the response's buffer", func(ctx context.Context) { stretch(ctx, 4096) }, 4096),
	)

	It("observes the request as get_obj_layout with the document's bytes out", func(ctx SpecContext) {
		m := &opfakes.FakeMetrics{}
		w.env.Metrics = m
		rec := send(carol, http.MethodGet, "/plain/k?layout")
		Expect(rec.Code).To(Equal(http.StatusOK))
		Expect(m.ObserveCallCount()).To(Equal(1))
		name, status, _, _, out := m.ObserveArgsForCall(0)
		Expect(name).To(Equal("get_obj_layout"))
		Expect(status).To(Equal(http.StatusOK))
		Expect(out).To(Equal(int64(len(document(ctx)))))
	})

	It("refuses the bucket's owner without admin=read with 403 AccessDenied, laying nothing out", func() {
		expectRouteError(send(identityOf(w.alice), http.MethodGet, "/plain/k?layout"), http.StatusForbidden, "AccessDenied")
		Expect(layout.asked).To(BeEmpty())
	})

	DescribeTable("answers a missing object before the cap check, by who may list the bucket",
		func(marker string) {
			rec := send(identityOf(w.alice), http.MethodGet, "/plain/nope?layout")
			expectRouteError(rec, http.StatusNotFound, "NoSuchKey")
			Expect(exactHeader(rec.Header(), "x-amz-delete-marker")).To(Equal(marker))
			denied := send(carol, http.MethodGet, "/plain/nope?layout")
			expectRouteError(denied, http.StatusForbidden, "AccessDenied")
			Expect(denied.Header()).NotTo(haveHeaderAnyCase("x-amz-delete-marker"))
			Expect(layout.asked).To(BeEmpty())
		},
		Entry("on Squid, without x-amz-delete-marker", cephtest.On(denc.Squid), ""),
		Entry("on Tentacle, with x-amz-delete-marker: false, as read_permissions adds it", cephtest.On(denc.Tentacle), "false"),
	)

	It("lays out the version versionId names", func(ctx SpecContext) {
		rec := w.bucket(ctx)
		rec.Info.Flags |= meta.BucketVersioned
		Expect(w.store.PutBucketInfo(ctx, rec)).To(Succeed())
		put(ctx, meta.ObjKey{Name: "k", Instance: "v1"}, "data")
		put(ctx, meta.ObjKey{Name: "k", Instance: "v2"}, "newer")
		Expect(send(carol, http.MethodGet, "/plain/k?layout&versionId=v1").Code).To(Equal(http.StatusOK))
		Expect(layout.asked).To(Equal([]meta.ObjKey{{Name: "k", Instance: "v1"}}))
	})

	It("serves HEAD ?layout as a HEAD of the object, which op_head has no ?layout branch to divert", func() {
		rec := send(identityOf(w.alice), http.MethodHead, "/plain/k?layout")
		Expect(rec.Code).To(Equal(http.StatusOK))
		Expect(rec.Header().Get("Content-Length")).To(Equal("4"), "the object's length")
		Expect(exactHeader(rec.Header(), "ETag")).NotTo(BeEmpty())
		expectRouteError(send(carol, http.MethodHead, "/plain/k?layout"), http.StatusForbidden, "AccessDenied")
		Expect(layout.asked).To(BeEmpty())
	})

	DescribeTable("answers a layout that fails as its error, sending nothing of the document",
		func(ctx SpecContext, fail func(ctx context.Context), status int, code string) {
			fail(ctx)
			rec := send(carol, http.MethodGet, "/plain/k?layout")
			expectRouteError(rec, status, code)
			Expect(layout.asked).To(HaveLen(1), "the layout's own error")
			Expect(rec.Body.String()).NotTo(ContainSubstring(`"head"`))
		},
		Entry("an object without a manifest", func(ctx context.Context) {
			editHead(ctx, func(attrs map[string][]byte) { delete(attrs, meta.AttrManifest) })
		}, http.StatusInternalServerError, "InternalError"),
		Entry("a manifest walk that stops moving", func(ctx context.Context) {
			editManifest(ctx, func(m *meta.Manifest) {
				m.ObjSize, m.MaxHeadSize = 8, 4
				m.Rules = map[uint64]meta.ManifestRule{0: {StartOfs: 4}}
			})
		}, http.StatusInternalServerError, "UnknownError"),
		Entry("a store that keeps no RADOS objects", func(context.Context) {
			layout.err = fmt.Errorf("%w: laying out k", op.ErrNotImplemented)
		}, http.StatusNotImplemented, "NotImplemented"),
	)

	It("ends the connection when the document fails after its header, never ending a 200 as if whole", func(ctx SpecContext) {
		logs := captureLog()
		whole := document(ctx)
		d := &opfakes.FakeLayoutDocument{}
		d.LenReturns(int64(len(whole)))
		d.WriteToCalls(func(out io.Writer) (int64, error) {
			n, err := io.WriteString(out, whole[:len(whole)/2])
			Expect(err).NotTo(HaveOccurred())
			return int64(n), fmt.Errorf("%w: walking the manifest of plain/k", op.ErrUnknown)
		})
		layout.doc = d
		req := httptest.NewRequestWithContext(ctx, http.MethodGet, "/plain/k?layout", nil)
		rec := httptest.NewRecorder()
		Expect(func() { handler(carol).ServeHTTP(rec, req) }).To(PanicWith(http.ErrAbortHandler))
		Expect(rec.Code).To(Equal(http.StatusOK))
		Expect(rec.Header().Get("Content-Length")).To(Equal(strconv.Itoa(len(whole))))
		Expect(rec.Body.String()).NotTo(ContainSubstring("<Error>"), "no error document after the header")
		Expect(logs.String()).To(ContainSubstring(`"level":"WARN"`))
		Expect(logs.String()).To(ContainSubstring("failed after the response started"))
	})

	It("ends the connection without a warning when the request's context ends mid-document", func(ctx SpecContext) {
		logs := captureLogAt(slog.LevelDebug)
		reqCtx, cancel := context.WithCancel(ctx)
		DeferCleanup(cancel)
		stretch(ctx, 2*4096) // the store looks at the context every 4096 stripes
		req := httptest.NewRequestWithContext(reqCtx, http.MethodGet, "/plain/k?layout", nil)
		rec := leaver{ResponseRecorder: httptest.NewRecorder(), leave: cancel}
		Expect(func() { handler(carol).ServeHTTP(rec, req) }).To(PanicWith(http.ErrAbortHandler))
		Expect(rec.Code).To(Equal(http.StatusOK))
		Expect(logs.String()).To(ContainSubstring("client went away"))
		Expect(logs.String()).NotTo(ContainSubstring("failed after the response started"))
	})
})
