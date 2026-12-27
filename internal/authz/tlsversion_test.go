package authz_test

import (
	"crypto/tls"
	"errors"
	"math/rand/v2"
	"net/http"
	"net/http/httptest"
	"regexp"
	"slices"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jhoblitt/rgw-go/internal/acl"
	"github.com/jhoblitt/rgw-go/internal/authz"
	"github.com/jhoblitt/rgw-go/internal/denc"
	"github.com/jhoblitt/rgw-go/internal/op"
	"github.com/jhoblitt/rgw-go/internal/policy"
	"github.com/jhoblitt/rgw-go/internal/s3"
)

// The version is the one the client's own handshake settles on, through
// ParseRequest (docs/differences.md, "A Deny reads the condition keys Amazon S3
// sets").
var _ = DescribeTable("a Deny reads the TLS version of the client's connection",
	func(ctx SpecContext, highest uint16, cond string, want int) {
		f := newLoadedFixture(denc.Tentacle)
		f.setPolicy("priv", doc(stmt("Deny", `"*"`, "s3:GetObject", "arn:aws:s3:::priv/*", cond)))
		srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
			p, err := s3.ParseRequest(req, s3.Config{}, time.Now())
			if err != nil {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			r := f.req(alice(), "priv", "o")
			r.AuthRoute, r.TLS, r.TLSVersion, r.Header = op.RouteSigV4Header, p.Req.TLS, p.Req.TLSVersion, p.Req.Header
			err = f.eval.VerifyObject(ctx, r, policy.S3GetObject, acl.PermRead)
			switch {
			case errors.Is(err, op.ErrAccessDenied):
				w.WriteHeader(http.StatusForbidden)
			case err != nil:
				w.WriteHeader(http.StatusInternalServerError)
			}
		}))
		if highest == 0 {
			srv.Start()
		} else {
			srv.TLS = &tls.Config{MinVersion: tls.VersionTLS12}
			srv.StartTLS()
		}
		DeferCleanup(srv.Close)
		client := srv.Client()
		if highest != 0 {
			tr, ok := client.Transport.(*http.Transport)
			Expect(ok).To(BeTrue())
			tr.TLSClientConfig.MaxVersion = highest
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, srv.URL+"/priv/o", nil)
		Expect(err).NotTo(HaveOccurred())
		req.Header.Set("X-Forwarded-Proto", "https")
		res, err := client.Do(req)
		Expect(err).NotTo(HaveOccurred())
		DeferCleanup(res.Body.Close)
		Expect(res.StatusCode).To(Equal(want))
	},
	Entry("TLS 1.2, under one of versions below 1.2", uint16(tls.VersionTLS12), `{"NumericLessThan": {"s3:TlsVersion": 1.2}}`, 200),
	Entry("TLS 1.2, under one of versions below 1.3", uint16(tls.VersionTLS12), `{"NumericLessThan": {"s3:TlsVersion": 1.3}}`, 403),
	Entry("TLS 1.3, under one of versions below 1.3", uint16(tls.VersionTLS13), `{"NumericLessThan": {"s3:TlsVersion": 1.3}}`, 200),
	Entry("TLS 1.3, under one of versions below 1.4", uint16(tls.VersionTLS13), `{"NumericLessThan": {"s3:TlsVersion": 1.4}}`, 403),
	Entry("plain HTTP, under one of versions below 1.4", uint16(0), `{"NumericLessThan": {"s3:TlsVersion": 1.4}}`, 200),
	Entry("plain HTTP, under one of versions but 1.3", uint16(0), `{"NumericNotEquals": {"s3:TlsVersion": 1.3}}`, 403),
)

// The grammar of a line of Forwarded (https://www.rfc-editor.org/rfc/rfc7239#section-4),
// with white space let stand about each part of a pair and a list's empty
// elements, and of a line of X-Forwarded-Proto that names one scheme alone.
const (
	forwardedToken = "[-!#$%&'*+.^_`|~0-9A-Za-z]+"
	forwardedPair  = `[ \t]*(` + forwardedToken + `)[ \t]*=[ \t]*(` + forwardedToken + `|"(?:[^"\\]|\\.)*")[ \t]*`
)

var (
	forwardedPairs = regexp.MustCompile(`(?s)` + forwardedPair)
	forwardedLine  = regexp.MustCompile(`(?s)^(?:` + forwardedPair + `|[ \t]*)(?:[;,](?:` + forwardedPair + `|[ \t]*))*$`)
	quotedPair     = regexp.MustCompile(`(?s)\\(.)`)
)

// schemesOf are the schemes, in small letters, a line of either header names by
// the grammar above, false for a line it does not derive or a blank one.
func schemesOf(name, line string) (schemes []string, ok bool) {
	if name == "X-Forwarded-Proto" {
		for scheme := range strings.SplitSeq(line, ",") {
			schemes = append(schemes, strings.ToLower(strings.Trim(scheme, " \t")))
		}
		return schemes, true
	}
	if strings.Trim(line, " \t") == "" || !forwardedLine.MatchString(line) {
		return nil, false
	}
	for _, m := range forwardedPairs.FindAllStringSubmatch(line, -1) {
		value := m[2]
		if inner, quoted := strings.CutPrefix(value, `"`); quoted {
			value = quotedPair.ReplaceAllString(strings.TrimSuffix(inner, `"`), "$1")
		}
		if strings.ToLower(m[1]) == "proto" {
			schemes = append(schemes, strings.ToLower(value))
		}
	}
	return schemes, true
}

// A trusted proxy's element, well formed or not, may stand among bytes of a
// client's choosing, in either header and in more than one line.
var _ = Describe("a Deny of TLS below 1.2 behind a trusted proxy", func() {
	for _, rel := range []denc.Release{denc.Squid, denc.Tentacle} {
		It("serves plain HTTP on "+rel.String()+" only for headers that say http and nothing else", func() {
			f := newLoadedFixture(rel)
			cfg := evalConfig(rel)
			cfg.TrustForwardedHTTPS = true
			eval := authz.New(cfg)
			f.setPolicy("priv", doc(stmt("Deny", `"*"`, "s3:GetObject", "arn:aws:s3:::priv/*", `{"NumericLessThan": {"s3:TlsVersion": "1.2"}}`)))
			rng := rand.New(rand.NewPCG(uint64(GinkgoRandomSeed()), 17)) //nolint:gosec // a generator replayed from the suite's seed
			pick := func(of []string) string { return of[rng.IntN(len(of))] }
			parts := []string{
				" ", "\t", ";", ",", "=", `"`, `\`, "&", "|", ":", "/", "%6f", "\u00a0", "for", "proto", "http", "https", "HTTPS",
				"for=192.0.2.1", "proto=https", "proto=http", ";proto=http", `host="a;proto=https"`,
			}
			noise := func() string {
				var b strings.Builder
				for range rng.IntN(4) {
					if rng.IntN(3) == 0 {
						b.WriteByte(byte(rng.UintN(256)))
					} else {
						b.WriteString(pick(parts))
					}
				}
				return b.String()
			}
			elements := map[string][]string{
				"Forwarded": {
					"for=1.2.3.4;proto=http", `for="[2001:db8::1]:80";proto="http"`, "proto=HTTP,for=1.2.3.4;proto=http",
					"for=1.2.3.4;proto=https", `proto="https"`, "for=1.2.3.4", "for=1.2.3.4 proto=https", "for=1.2.3.4&proto=https",
					"for=[2001:db8::1]:80;proto=http", "pr%6fto=https", "proto\u00a0=https", `proto="http`,
				},
				"X-Forwarded-Proto": {"http", "HTTP, http", "https", "https, http", "http https", ""},
			}
			served, readAsHTTPS, noised := 0, 0, 0
			for range 40_000 {
				h, bare := http.Header{}, true
				for _, name := range []string{"Forwarded", "X-Forwarded-Proto"} {
					for range rng.IntN(3) {
						before, after := noise(), noise()
						bare = bare && before+after == ""
						h.Add(name, before+pick(elements[name])+after)
					}
				}
				closed, named, https := true, len(h) == 0, false
				for name, lines := range h {
					for i, line := range lines {
						schemes, ok := schemesOf(name, line)
						closed = closed && ok && !slices.ContainsFunc(schemes, func(s string) bool { return s != "http" })
						named = named || len(schemes) > 0
						if i == len(lines)-1 && ok {
							isHTTPS := func(s string) bool { return s == "https" }
							https = https || name == "Forwarded" && slices.ContainsFunc(schemes, isHTTPS) ||
								name != "Forwarded" && !slices.ContainsFunc(schemes, func(s string) bool { return !isHTTPS(s) })
						}
					}
				}
				r := f.req(alice(), "priv", "o")
				r.AuthRoute, r.Header = op.RouteSigV4Header, h
				err := eval.VerifyObject(f.ctx, r, policy.S3GetObject, acl.PermRead)
				if closed && named {
					Expect(err).NotTo(HaveOccurred(), "%q", h)
					served++
					if !bare {
						noised++
					}
				} else {
					Expect(err).To(MatchError(op.ErrAccessDenied), "%q", h)
				}
				Expect(op.ForwardedHTTPS(h)).To(Equal(https), "%q", h)
				if https {
					readAsHTTPS++
				}
			}
			Expect([]int{served, noised, readAsHTTPS}).To(HaveEach(BeNumerically(">", 50)), "the headers reach every answer")
		})
	}

	DescribeTable("takes a request the proxy marks http, or not at all, for plain HTTP and no other",
		func(ctx SpecContext, name, value string, want int) {
			for _, rel := range []denc.Release{denc.Squid, denc.Tentacle} {
				f := newLoadedFixture(rel)
				cfg := evalConfig(rel)
				cfg.TrustForwardedHTTPS = true
				eval := authz.New(cfg)
				f.setPolicy("priv", doc(stmt("Deny", `"*"`, "s3:GetObject", "arn:aws:s3:::priv/*", `{"NumericLessThan": {"s3:TlsVersion": "1.2"}}`)))
				srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
					p, err := s3.ParseRequest(req, s3.Config{}, time.Now())
					if err != nil {
						w.WriteHeader(http.StatusBadRequest)
						return
					}
					r := f.req(alice(), "priv", "o")
					r.AuthRoute, r.Header = op.RouteSigV4Header, p.Req.Header
					if errors.Is(eval.VerifyObject(ctx, r, policy.S3GetObject, acl.PermRead), op.ErrAccessDenied) {
						w.WriteHeader(http.StatusForbidden)
					}
				}))
				DeferCleanup(srv.Close)
				req, err := http.NewRequestWithContext(ctx, http.MethodGet, srv.URL+"/priv/o", nil)
				Expect(err).NotTo(HaveOccurred())
				if name != "" {
					req.Header.Set(name, value)
				}
				res, err := srv.Client().Do(req)
				Expect(err).NotTo(HaveOccurred())
				DeferCleanup(res.Body.Close)
				Expect(res.StatusCode).To(Equal(want), rel.String())
			}
		},
		Entry("neither header", "", "", 200),
		Entry("http", "Forwarded", "for=1.2.3.4;proto=http", 200),
		Entry("X-Forwarded-Proto http", "X-Forwarded-Proto", "http", 200),
		Entry("https", "Forwarded", "for=1.2.3.4;proto=https", 403),
		Entry("no scheme", "Forwarded", "for=1.2.3.4", 403),
		Entry("a space for a separator", "Forwarded", "for=1.2.3.4 proto=https", 403),
		Entry("a tab for a separator", "Forwarded", "for=1.2.3.4\tproto=https", 403),
		Entry("& for a separator", "Forwarded", "for=1.2.3.4&proto=https", 403),
		Entry("| for a separator", "Forwarded", "for=1.2.3.4|proto=https", 403),
		Entry(": for a separator", "Forwarded", "for=1.2.3.4:proto=https", 403),
		Entry("/ for a separator", "Forwarded", "for=1.2.3.4/proto=https", 403),
		Entry("a percent-encoded name", "Forwarded", "pr%6fto=https", 403),
		Entry("a no-break space in the name", "Forwarded", "proto\u00a0=https", 403),
		Entry("X-Forwarded-Proto with a space for a separator", "X-Forwarded-Proto", "http https", 403),
	)
})
