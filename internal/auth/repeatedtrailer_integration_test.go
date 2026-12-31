//go:build integration

package auth_test

import (
	"bufio"
	"context"
	"encoding/xml"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jhoblitt/rgw-go/internal/auth"
	"github.com/jhoblitt/rgw-go/internal/denc"
	"github.com/jhoblitt/rgw-go/internal/meta"
	"github.com/jhoblitt/rgw-go/internal/op"
	"github.com/jhoblitt/rgw-go/internal/op/opfakes"
	"github.com/jhoblitt/rgw-go/internal/s3"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephlink"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephsite"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephtest"
)

var _ = Describe("a write that sends x-amz-trailer more than once", cephtest.CheckCluster, func() {
	const (
		crc    = "x-amz-checksum-crc32"
		note   = "x-amz-meta-b"
		target = "/b/k"
	)
	var (
		store *cephsite.Store
		rec   *op.BucketRecord
		h     http.Handler
	)
	BeforeEach(func(ctx SpecContext) {
		cfg := auth.DefaultConfig()
		cfg.Now = fixedNow
		store = cephsite.New(ctx, cephsite.Config{Now: fixedNow})
		alice := store.AddUser(user("alice", nil))
		rec = store.AddBucket("b", meta.UserOwner(alice.Info.UserID), nil)
		env := store.Env()
		env.Authz, env.Metrics = &opfakes.FakeAuthorizer{}, op.NopMetrics{}
		h = s3.NewHandler(env, auth.New(cfg, store, store), s3.Config{})
	})

	// A request on each route that signs, where it signs one, the last list.
	sentWith := func(req *http.Request, lists []string) *http.Request {
		req.Header.Del("X-Amz-Trailer")
		for _, l := range lists {
			req.Header.Add("X-Amz-Trailer", l)
		}
		return req
	}
	type route struct {
		name string
		put  func(ctx context.Context, lists ...string) *http.Request
	}
	routes := func() []route {
		return []route{
			{"anonymous", func(ctx context.Context, lists ...string) *http.Request {
				return sentWith(newBodyRequest(ctx, http.MethodPut, "http://s3.example.com"+target, "x"), lists)
			}},
			{"SigV2", func(ctx context.Context, lists ...string) *http.Request {
				last := lists[len(lists)-1]
				return sentWith(headerV2(ctx, http.MethodPut, target, "x", map[string]string{"X-Amz-Trailer": last},
					"PUT\n\n\n"+v2Date+"\nx-amz-trailer:"+last+"\n"+target), lists)
			}},
			{"SigV4", func(ctx context.Context, lists ...string) *http.Request {
				return sentPut(ctx, false, target, "x", "X-Amz-Trailer", lists[len(lists)-1], lists...)
			}},
			{"SigV4 with UNSIGNED-PAYLOAD", func(ctx context.Context, lists ...string) *http.Request {
				req := withPayloadHash(newBodyRequest(ctx, http.MethodPut, "http://s3.example.com"+target, "x"), "UNSIGNED-PAYLOAD")
				req.Header.Set("X-Amz-Trailer", lists[len(lists)-1])
				return sentWith(signedAs(ctx, req, "alice"), lists)
			}},
			{"presigned SigV4", func(ctx context.Context, lists ...string) *http.Request {
				return sentPut(ctx, true, target, "x", "X-Amz-Trailer", lists[len(lists)-1], lists...)
			}},
		}
	}
	serve := func(req *http.Request) (int, string) {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		var doc struct{ Code string }
		if rec.Code >= 300 {
			Expect(xml.Unmarshal(rec.Body.Bytes(), &doc)).To(Succeed(), rec.Body.String())
		}
		return rec.Code, doc.Code
	}
	stored := func() []string {
		pool, ns, _ := store.Head(rec, meta.ObjKey{Name: "k"})
		names := []string{}
		for oid := range store.Site.Objects(pool, ns) {
			names = append(names, oid)
		}
		return names
	}

	It("is 400 InvalidArgument on every route, with nothing stored", func(ctx SpecContext) {
		for _, r := range routes() {
			for _, lists := range [][]string{{crc, note}, {note, crc}, {note, note}, {"", note}, {crc, note, note}} {
				code, name := serve(r.put(ctx, lists...))
				Expect([]any{code, name}).To(Equal([]any{http.StatusBadRequest, "InvalidArgument"}), "%s, %q", r.name, lists)
			}
		}
		Expect(stored()).To(BeEmpty())
	})

	It("is served or refused as before when it sends one", func(ctx SpecContext) {
		for _, r := range routes() {
			for _, list := range []string{crc, note + ", " + crc, note + "," + strings.ToUpper(crc)} {
				code, name := serve(r.put(ctx, list))
				Expect([]any{code, name}).To(Equal([]any{http.StatusBadRequest, "BadDigest"}), "%s, %q: no payload here brings a trailer", r.name, list)
			}
			Expect(stored()).To(BeEmpty(), r.name)
			code, name := serve(r.put(ctx, note+",x-amz-meta-c"))
			Expect(code).To(Equal(http.StatusOK), "%s: %s", r.name, name)
			Expect(stored()).To(HaveLen(1), r.name)
			st, err := store.StatObject(ctx, rec, meta.ObjKey{Name: "k"})
			Expect(err).NotTo(HaveOccurred())
			Expect(st.Checksum).To(BeNil(), r.name)
			_, err = store.DeleteObject(ctx, rec, meta.ObjKey{Name: "k"}, op.DeleteParams{})
			Expect(err).NotTo(HaveOccurred())
			store.Settle(rec, meta.ObjKey{Name: "k"})
		}
	})

	It("is refused of a form, which reads its own field before them", func(ctx SpecContext) {
		form := func(field string, lists ...string) (int, string) {
			body := "--X\r\nContent-Disposition: form-data; name=\"key\"\r\n\r\nk\r\n"
			if field != "" {
				body += "--X\r\nContent-Disposition: form-data; name=\"x-amz-trailer\"\r\n\r\n" + field + "\r\n"
			}
			body += "--X\r\nContent-Disposition: form-data; name=\"file\"; filename=\"f\"\r\n\r\nx\r\n--X--\r\n"
			req := sentWith(newBodyRequest(ctx, http.MethodPost, "http://s3.example.com/b", body), lists)
			req.Header.Set("Content-Type", "multipart/form-data; boundary=X")
			return serve(req)
		}
		for _, lists := range [][]string{{crc, note}, {note, crc}, {note, note}} {
			code, name := form("", lists...)
			Expect([]any{code, name}).To(Equal([]any{http.StatusBadRequest, "InvalidArgument"}), "%q", lists)
		}
		Expect(stored()).To(BeEmpty())
		code, name := form("", note)
		Expect(code).To(Equal(http.StatusNoContent), name)
		code, name = form(note, crc, note)
		Expect(code).To(Equal(http.StatusNoContent), "the form's field stands for the headers: %s", name)
	})

	It("is refused whichever case each spells the header's name in, whichever write it is", func(ctx SpecContext) {
		srv := httptest.NewServer(h)
		DeferCleanup(srv.Close)
		up := store.AddUpload(rec, meta.ObjKey{Name: "parts"}, op.UploadParams{})
		before := stored()
		send := func(line string) (int, string) {
			GinkgoHelper()
			conn, err := (&net.Dialer{}).DialContext(ctx, "tcp", srv.Listener.Addr().String())
			Expect(err).NotTo(HaveOccurred())
			defer conn.Close() //nolint:errcheck // the answer is read
			Expect(conn.SetDeadline(time.Now().Add(time.Minute))).To(Succeed())
			_, err = fmt.Fprintf(conn, "%s HTTP/1.1\r\nHost: s3\r\nX-AMZ-TRAILER: %s\r\nx-amz-trailer: %s\r\nContent-Length: 1\r\nConnection: close\r\n\r\nx", line, crc, note)
			Expect(err).NotTo(HaveOccurred())
			resp, err := http.ReadResponse(bufio.NewReader(conn), nil)
			Expect(err).NotTo(HaveOccurred())
			defer resp.Body.Close() //nolint:errcheck // read to its end
			body, err := io.ReadAll(resp.Body)
			Expect(err).NotTo(HaveOccurred())
			return resp.StatusCode, string(body)
		}
		lines := []string{"PUT /b/k", "PUT /b/parts?partNumber=1&uploadId=" + up.ID}
		if cephlink.Release() >= denc.Tentacle {
			lines = append(lines, "POST /b/new?uploads") // a Squid upload keeps no checksum, and none is read
		}
		for _, line := range lines {
			code, body := send(line)
			Expect(code).To(Equal(http.StatusBadRequest), "%s: %s", line, body)
			Expect(body).To(ContainSubstring("<Code>InvalidArgument</Code>"), line)
		}
		Expect(stored()).To(ConsistOf(before))
	})
})
