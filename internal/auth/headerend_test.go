package auth_test

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"maps"
	"net"
	"net/http"
	"slices"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jhoblitt/rgw-go/internal/auth"
	"github.com/jhoblitt/rgw-go/internal/denc"
	"github.com/jhoblitt/rgw-go/internal/frontend"
	"github.com/jhoblitt/rgw-go/internal/memstore"
	"github.com/jhoblitt/rgw-go/internal/meta"
	"github.com/jhoblitt/rgw-go/internal/op"
	"github.com/jhoblitt/rgw-go/internal/op/opfakes"
	"github.com/jhoblitt/rgw-go/internal/s3"
)

// frontendClient writes requests, byte for byte, to a frontend serving a
// handler on a loopback port.
type frontendClient struct {
	addr string
	conn net.Conn
	r    *bufio.Reader
}

// throughFrontend serves h as rgw-go does, until the spec ends.
func throughFrontend(ctx context.Context, h http.Handler) *frontendClient {
	GinkgoHelper()
	srv, err := frontend.New(frontend.Spec{
		Endpoints: []string{"127.0.0.1:0"}, RequestTimeout: 10 * time.Second, MaxHeaderSize: frontend.DefaultMaxHeaderSize,
	}, h)
	Expect(err).NotTo(HaveOccurred())
	Expect(srv.Listen()).To(Succeed())
	// The context of the BeforeEach that calls this ends with it.
	serveCtx, cancel := context.WithCancel(context.WithoutCancel(ctx))
	served := make(chan error, 1)
	go func() { served <- srv.Serve(serveCtx) }()
	c := &frontendClient{addr: srv.Addrs()[0].String()}
	DeferCleanup(func() {
		c.close()
		cancel()
		Eventually(served).WithTimeout(frontend.DrainTimeout).WithPolling(10 * time.Millisecond).Should(Receive(BeNil()))
	})
	return c
}

func (c *frontendClient) close() {
	GinkgoHelper()
	if c.conn != nil {
		Expect(c.conn.Close()).To(Succeed())
		c.conn = nil
	}
}

// send writes req with the text sent holds for a header, all that follows its
// colon up to the line end that ends the field, in place of the header's
// value, and returns the response's status and body.
func (c *frontendClient) send(ctx context.Context, req *http.Request, sent map[string]string) (int, string) {
	GinkgoHelper()
	if c.conn == nil {
		conn, err := (&net.Dialer{}).DialContext(ctx, "tcp", c.addr)
		Expect(err).NotTo(HaveOccurred())
		c.conn, c.r = conn, bufio.NewReader(conn)
	}
	var head strings.Builder
	fmt.Fprintf(&head, "%s %s HTTP/1.1\r\nHost: s3.example.com\r\n", req.Method, req.URL.RequestURI())
	for _, name := range slices.Sorted(maps.Keys(req.Header)) {
		if _, ok := sent[name]; ok {
			continue
		}
		for _, v := range req.Header[name] {
			fmt.Fprintf(&head, "%s: %s\r\n", name, v)
		}
	}
	for _, name := range slices.Sorted(maps.Keys(sent)) {
		fmt.Fprintf(&head, "%s:%s\r\n", name, sent[name])
	}
	body, err := io.ReadAll(req.Body)
	Expect(err).NotTo(HaveOccurred())
	if _, ok := req.Header["Content-Length"]; !ok && len(body) > 0 {
		fmt.Fprintf(&head, "Content-Length: %d\r\n", len(body))
	}
	Expect(c.conn.SetDeadline(time.Now().Add(10 * time.Second))).To(Succeed())
	_, err = io.WriteString(c.conn, head.String()+"\r\n"+string(body))
	Expect(err).NotTo(HaveOccurred())
	res, err := http.ReadResponse(c.r, req)
	Expect(err).NotTo(HaveOccurred(), head.String())
	answer, err := io.ReadAll(res.Body)
	Expect(err).NotTo(HaveOccurred())
	Expect(res.Body.Close()).To(Succeed())
	if res.Close {
		c.close()
	}
	return res.StatusCode, string(answer)
}

// signingRoute is a request for a path with a body and the headers hdr, signed
// or not.
type signingRoute func(ctx context.Context, method, path, body string, hdr map[string]string) *http.Request

// unsigned is a request that carries no signature.
func unsigned(ctx context.Context, method, path, body string, hdr map[string]string) *http.Request {
	req := newBodyRequest(ctx, method, "http://s3.example.com"+path, body)
	for name, v := range hdr {
		req.Header.Set(name, v)
	}
	return req
}

// amzLines are the lines hdr adds to a SigV2 string to sign.
func amzLines(hdr map[string]string) string {
	var b strings.Builder
	for _, name := range slices.Sorted(maps.Keys(hdr)) {
		if lower := strings.ToLower(name); strings.HasPrefix(lower, "x-amz-") {
			fmt.Fprintf(&b, "%s:%s\n", lower, hdr[name])
		}
	}
	return b.String()
}

// signingRoutes are the ways a request reaches an op, by name.
var signingRoutes = map[string]signingRoute{
	"SigV4 by header": func(ctx context.Context, method, path, body string, hdr map[string]string) *http.Request {
		return signedAs(ctx, unsigned(ctx, method, path, body, hdr), "alice")
	},
	"SigV4 presigned": func(ctx context.Context, method, path, body string, hdr map[string]string) *http.Request {
		u := presignedURL(ctx, unsigned(ctx, method, path, body, hdr), "alice")
		req := newBodyRequest(ctx, method, u, body)
		for name, v := range hdr {
			req.Header.Set(name, v)
		}
		return req
	},
	"SigV2 by header": func(ctx context.Context, method, path, body string, hdr map[string]string) *http.Request {
		return headerV2(ctx, method, path, body, hdr, method+"\n\n\n"+v2Date+"\n"+amzLines(hdr)+path)
	},
	"SigV2 presigned": func(ctx context.Context, method, path, body string, hdr map[string]string) *http.Request {
		req := aliceV2(ctx, method, path, "", hdr, method+"\n\n\n"+v2Expires+"\n"+amzLines(hdr)+path)
		req.Body = io.NopCloser(strings.NewReader(body))
		return req
	},
	"no signature": unsigned,
}

// blankLines are continuation lines that hold white space alone, each as it
// follows a header's value.
var blankLines = []string{"\r\n ", "\r\n\t", "\r\n \t ", "\r\n \r\n\t\r\n  ", " \t\r\n "}

var _ = Describe("a header value a blank continuation line follows", func() {
	type gateway struct {
		rel   denc.Release
		store *memstore.Store
		h     *s3.Handler
		c     *frontendClient
	}
	var gateways []*gateway

	BeforeEach(func(ctx SpecContext) {
		gateways = nil
		for _, rel := range []denc.Release{denc.Squid, denc.Tentacle} {
			g := &gateway{rel: rel, store: memstore.New(memstore.Config{Release: rel, Now: fixedNow})}
			alice := g.store.AddUser(user("alice", nil))
			_, err := g.store.CreateBucket(ctx, op.CreateBucketParams{Name: "b", Owner: meta.UserOwner(alice.Info.UserID)})
			Expect(err).NotTo(HaveOccurred())
			cfg := auth.DefaultConfig()
			cfg.Now = fixedNow
			g.h = s3.NewHandler(&op.Env{
				Zone: g.store, Users: g.store, Accounts: g.store, Buckets: g.store, Objects: g.store, Multipart: g.store,
				Stats: g.store, Usage: g.store, Metadata: g.store, Authz: &opfakes.FakeAuthorizer{}, Metrics: op.NopMetrics{},
			}, auth.New(cfg, g.store, g.store), s3.Config{})
			g.c = throughFrontend(ctx, g.h)
			gateways = append(gateways, g)
		}
	})

	// put stores body under key and returns its ETag.
	put := func(ctx context.Context, g *gateway, key, body string) string {
		GinkgoHelper()
		code, answer := g.c.send(ctx, unsigned(ctx, http.MethodPut, "/b/"+key, body, nil), nil)
		Expect(code).To(Equal(http.StatusOK), answer)
		b, err := g.store.GetBucket(ctx, "", "b")
		Expect(err).NotTo(HaveOccurred())
		st, err := g.store.StatObject(ctx, b, meta.ObjKey{Name: key})
		Expect(err).NotTo(HaveOccurred())
		return strings.TrimSuffix(string(st.Attrs[meta.AttrPrefix+"etag"]), "\x00")
	}
	// content is what key holds.
	content := func(ctx context.Context, g *gateway, key string) string {
		GinkgoHelper()
		code, answer := g.c.send(ctx, unsigned(ctx, http.MethodGet, "/b/"+key, "", nil), nil)
		Expect(code).To(Equal(http.StatusOK), answer)
		return answer
	}

	for _, how := range slices.Sorted(maps.Keys(signingRoutes)) {
		sign := signingRoutes[how]
		It("is a condition, a range and a copy source without it: "+how, func(ctx SpecContext) {
			for _, g := range gateways {
				etag := put(ctx, g, "k", "0123456789")
				for _, tail := range blankLines {
					what := fmt.Sprintf("%s, %s, tail %q", g.rel, how, tail)
					// with sends hdr's one header with tail behind its value, signed without it.
					with := func(method, path, body, name, value string) (int, string) {
						return g.c.send(ctx, sign(ctx, method, path, body, map[string]string{name: value}), map[string]string{name: " " + value + tail})
					}
					code, answer := with(http.MethodPut, "/b/k", "replaced", "If-None-Match", "*")
					Expect(code).To(Equal(http.StatusPreconditionFailed), "%s: %s", what, answer)
					Expect(content(ctx, g, "k")).To(Equal("0123456789"), what)

					code, answer = with(http.MethodGet, "/b/k", "", "If-Match", `"`+etag+`"`)
					Expect(code).To(Equal(http.StatusOK), "%s: %s", what, answer)

					code, answer = with(http.MethodGet, "/b/k", "", "Range", "bytes=4-")
					Expect(code).To(Equal(http.StatusPartialContent), "%s: %s", what, answer)
					Expect(answer).To(Equal("456789"), what)

					code, answer = with(http.MethodPut, "/b/copy", "", "X-Amz-Copy-Source", "/b/k")
					Expect(code).To(Equal(http.StatusOK), "%s: %s", what, answer)
					Expect(content(ctx, g, "copy")).To(Equal("0123456789"), what)
					put(ctx, g, "copy", "none")
				}
			}
		})
	}

	It("replaces no object where a SigV4 request leaves If-None-Match unsigned, or repeats it", func(ctx SpecContext) {
		for _, g := range gateways {
			put(ctx, g, "k", "one")
			for _, tail := range blankLines {
				req := signingRoutes["SigV4 by header"](ctx, http.MethodPut, "/b/k", "two", nil)
				code, answer := g.c.send(ctx, req, map[string]string{"If-None-Match": "*" + tail})
				Expect(code).To(Equal(http.StatusPreconditionFailed), "%s, tail %q: %s", g.rel, tail, answer)
				req = signingRoutes["no signature"](ctx, http.MethodPut, "/b/k", "two", nil)
				code, answer = g.c.send(ctx, req, map[string]string{"If-None-Match": `"other"` + tail + "\r\nIf-None-Match:\r\n *" + tail})
				Expect(code).To(Equal(http.StatusPreconditionFailed), "%s, repeated, tail %q: %s", g.rel, tail, answer)
			}
			Expect(content(ctx, g, "k")).To(Equal("one"), "%s", g.rel)
		}
	})

	// The headers the verifier reads for itself.
	It("authenticates where it carries the signature, the date or the payload hash", func(ctx SpecContext) {
		for _, g := range gateways {
			for _, tail := range blankLines {
				for how, names := range map[string][]string{
					"SigV4 by header": {"Authorization", "X-Amz-Date", "X-Amz-Content-Sha256", "Content-Length"},
					"SigV2 by header": {"Authorization", "Date", "Content-Length"},
				} {
					for _, name := range names {
						req := signingRoutes[how](ctx, http.MethodPut, "/b/k", "x", nil)
						code, answer := g.c.send(ctx, req, map[string]string{name: " " + req.Header.Get(name) + tail})
						Expect(code).To(Equal(http.StatusOK), "%s, %s, %s, tail %q: %s", g.rel, how, name, tail, answer)
					}
				}
				for _, name := range []string{"Authorization", "X-Amz-Content-Sha256", "X-Amz-Decoded-Content-Length"} {
					req := signedChunkedPut(ctx, func() *http.Request { return unsigned(ctx, http.MethodPut, "/b/chunked", "", nil) }, "alice", []byte("hello"), 3, fixedNow())
					code, answer := g.c.send(ctx, req, map[string]string{name: req.Header.Get(name) + tail})
					Expect(code).To(Equal(http.StatusOK), "%s, aws-chunked, %s, tail %q: %s", g.rel, name, tail, answer)
					Expect(content(ctx, g, "chunked")).To(Equal("hello"))
				}
			}
		}
	})

	It("reaches a browser upload, whose policy signs no header, without it", func(ctx SpecContext) {
		for _, g := range gateways {
			var ran []string
			g.h.Register("post_obj", func(_ context.Context, w http.ResponseWriter, r *op.Request) error {
				ran = append(ran, r.Header.Get("Content-Type"), r.Header.Get("X-Amz-Meta-A"))
				w.WriteHeader(http.StatusNoContent)
				return nil
			})
			for _, tail := range blankLines {
				ran = nil
				const contentType = "multipart/form-data; boundary=X"
				req := unsigned(ctx, http.MethodPost, "/b", "--X--\r\n", nil)
				code, answer := g.c.send(ctx, req, map[string]string{"Content-Type": contentType + tail, "X-Amz-Meta-A": "v" + tail})
				Expect(code).To(Equal(http.StatusNoContent), "%s, tail %q: %s", g.rel, tail, answer)
				Expect(ran).To(Equal([]string{contentType, "v"}), "%s, tail %q", g.rel, tail)
			}
		}
	})

	// The trim comes before the signature is checked, so it must not have a
	// handler act on a value the signature does not cover.
	It("reaches an op exactly when its signature covers the value the op is given", func(ctx SpecContext) {
		const name = "X-Amz-Tagging"
		for _, g := range gateways {
			var ran []string
			g.h.Register("put_obj", func(_ context.Context, w http.ResponseWriter, r *op.Request) error {
				ran = append(ran, r.Header.Values(name)...)
				w.WriteHeader(http.StatusNoContent)
				return nil
			})
			served, refused := 0, 0
			var spelt []string
			pieces(4, []string{" ", "\r\n\t", "a"}, func(v string) { spelt = append(spelt, v) })
			for _, sent := range spelt {
				// What a handler is given for sent, and what it was signed as.
				lines := strings.Split(sent, "\r\n")
				for i := range lines {
					lines[i] = strings.Trim(lines[i], " \t")
				}
				given := strings.Trim(strings.Join(lines, " "), " ")
				for _, signed := range []string{given, given + " ", " " + given, strings.Join(strings.Fields(given), " ")} {
					for how, covers := range map[string]string{
						"SigV4 by header": strings.Join(strings.Fields(signed), " "),
						"SigV4 presigned": strings.Join(strings.Fields(signed), " "),
						"SigV2 by header": signed,
						"SigV2 presigned": signed,
					} {
						ran = nil
						code, answer := g.c.send(ctx, signingRoutes[how](ctx, http.MethodPut, "/b/k", "x", map[string]string{name: signed}), map[string]string{name: sent})
						what := fmt.Sprintf("%s, %s, signed %q, sent %q: %d %s", g.rel, how, signed, sent, code, answer)
						want := http.StatusNoContent
						switch {
						case strings.HasPrefix(how, "SigV4") && strings.Join(strings.Fields(given), " ") != given:
							want = http.StatusBadRequest // a run its canonical form shortens
						case covers != given:
							want = http.StatusForbidden
						}
						Expect(code).To(Equal(want), what)
						if code != http.StatusNoContent {
							refused++
							Expect(ran).To(BeEmpty(), what)
							continue
						}
						served++
						Expect(ran).To(Equal([]string{covers}), what)
					}
				}
			}
			Expect(served).To(BeNumerically(">", 100), "%s", g.rel)
			Expect(refused).To(BeNumerically(">", 100), "%s", g.rel)
		}
	})
})

// pieces calls yield with every concatenation of 1 to n of parts.
func pieces(n int, parts []string, yield func(string)) {
	var add func(prefix string, n int)
	add = func(prefix string, n int) {
		for _, p := range parts {
			yield(prefix + p)
			if n > 1 {
				add(prefix+p, n-1)
			}
		}
	}
	add("", n)
}
