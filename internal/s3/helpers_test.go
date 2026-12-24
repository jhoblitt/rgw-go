package s3_test

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/onsi/gomega/types"

	"github.com/jhoblitt/rgw-go/internal/acl"
	"github.com/jhoblitt/rgw-go/internal/cors"
	"github.com/jhoblitt/rgw-go/internal/denc"
	"github.com/jhoblitt/rgw-go/internal/meta"
	"github.com/jhoblitt/rgw-go/internal/op"
	"github.com/jhoblitt/rgw-go/internal/s3"
)

// The helpers of this file serve specs of both kinds, those that make check
// runs and those that need a cluster, so it carries no build tag. Those that
// only the latter use are in helpers_integration_test.go.

// stores is what an op.Env takes its stores from: a *cephsite.Store.
type stores interface {
	op.ZoneInfo
	op.UserStore
	op.AccountStore
	op.BucketStore
	op.BucketAdminStore
	op.ObjectStore
	op.MultipartStore
	op.StatsStore
	op.UsageLogger
	op.MetadataStore
}

// testEnv is the specs' op.Env over store. A nil one, a storeless spec's,
// leaves its stores nil interfaces.
func testEnv(store stores) *op.Env {
	env := &op.Env{
		Authz: op.OwnerOnly{}, Metrics: op.NopMetrics{},
		Now: func() time.Time { return time.Unix(0x68d7a1b2, 0) }, HostID: "4155-z-zg",
	}
	if store != nil {
		env.Zone, env.Users, env.Accounts, env.Buckets, env.Objects = store, store, store, store, store
		env.Multipart, env.Stats, env.Usage, env.Metadata = store, store, store, store
	}
	return env
}

func testConfig(cfg s3.Config) s3.Config {
	if cfg.TransIDSuffix == "" {
		cfg.TransIDSuffix = "-4155-z"
	}
	if cfg.ServerHeader == "" {
		cfg.ServerHeader = "Ceph Object Gateway (squid)"
	}
	return cfg
}

func newHandler(store stores, auth s3.Authenticator, cfg s3.Config) *s3.Handler {
	return s3.NewHandler(testEnv(store), auth, testConfig(cfg))
}

// authAs authenticates every request as rec's user, on no named route.
func authAs(rec *op.UserRecord) s3.Authenticator { return authAsOn(rec, op.RouteUnknown) }

// authAsOn authenticates every request as rec's user on route.
func authAsOn(rec *op.UserRecord, route op.AuthRoute) s3.Authenticator {
	return s3.AuthenticatorFunc(func(context.Context, *http.Request, op.PayloadForms) (*op.AuthResult, error) {
		return &op.AuthResult{Identity: op.Identity{User: &rec.Info, Owner: meta.UserOwner(rec.Info.UserID), OpMask: rec.Info.OpMask}, Route: route}, nil
	})
}

// serveReq sends method and target through h under the spec's context; hdr
// alternates header names and values.
func serveReq(h http.Handler, method, target string, body io.Reader, hdr ...string) *httptest.ResponseRecorder {
	req := httptest.NewRequestWithContext(GinkgoT().Context(), method, target, body)
	for i := 0; i+1 < len(hdr); i += 2 {
		req.Header.Set(hdr[i], hdr[i+1])
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

// exactHeader is the first value the handler's header map h holds under
// exactly name, or "" when there is none. net/http writes a key as the
// handler spelled it; http.Header.Get would look up the canonical spelling
// instead.
func exactHeader(h http.Header, name string) string {
	if v := h[name]; len(v) > 0 {
		return v[0]
	}
	return ""
}

// haveHeaderAnyCase matches a header map holding name in any spelling, so a
// negated check also catches a stray write under the canonical one. It
// fails with the spellings found.
func haveHeaderAnyCase(name string) types.GomegaMatcher {
	return WithTransform(func(h http.Header) []string {
		var found []string
		for k := range h {
			if strings.EqualFold(k, name) {
				found = append(found, k)
			}
		}
		return found
	}, Not(BeEmpty()))
}

// deleteDoc is a Delete document of objects, each an Object's inner XML.
func deleteDoc(objects ...string) string {
	return "<Delete><Object>" + strings.Join(objects, "</Object><Object>") + "</Object></Delete>"
}

// siteHost is the Host of bucket site on the website endpoint of
// websiteGateway.
const siteHost = "site.web.example.com"

// htmlPage is the page radosgw's website endpoint answers an error with:
// its title, then one list item per field.
func htmlPage(title string, items ...string) string {
	var b strings.Builder
	b.WriteString("<html>\n <head><title>" + title + "</title></head>\n <body>\n  <h1>" + title + "</h1>\n  <ul>\n")
	for _, it := range items {
		b.WriteString("   <li>" + it + "</li>\n")
	}
	b.WriteString("  </ul>\n </body>\n</html>\n")
	return b.String()
}

const appOrigin = "https://app.example"

// corsConfig is a rule for appOrigin that allows GET, HEAD, PUT, POST and
// DELETE, the x-amz-* headers, two expose headers and a max age, then a rule
// for every origin that allows GET alone.
func corsConfig() *cors.Configuration {
	return &cors.Configuration{Rules: []cors.Rule{
		{
			MaxAge: 600, Methods: cors.MethodGet | cors.MethodHead | cors.MethodPut | cors.MethodPost | cors.MethodDelete,
			AllowedOrigins: []string{appOrigin}, AllowedHeaders: []string{"x-amz-*"},
			ExposeHeaders: []string{"ETag", "x-amz-meta-color"},
		},
		{MaxAge: cors.MaxAgeInvalid, Methods: cors.MethodGet, AllowedOrigins: []string{"*"}},
	}}
}

// corsNames are the headers dump_access_control writes.
var corsNames = []string{
	"Access-Control-Allow-Origin", "Vary", "Access-Control-Allow-Methods",
	"Access-Control-Allow-Headers", "Access-Control-Expose-Headers", "Access-Control-Max-Age",
}

// corsOf is every header of h that dump_access_control writes, under the
// spelling h holds it, so a stray canonical or lower-case write shows.
func corsOf(h http.Header) map[string][]string {
	out := map[string][]string{}
	for k, v := range h {
		for _, n := range corsNames {
			if strings.EqualFold(k, n) {
				out[k] = v
			}
		}
	}
	return out
}

// appHeaders is what corsConfig's first rule answers appOrigin with for
// method on a request that carries an Authorization header.
func appHeaders(method string) map[string][]string {
	return map[string][]string{
		"Access-Control-Allow-Origin":   {appOrigin},
		"Vary":                          {"Origin"},
		"Access-Control-Allow-Methods":  {method},
		"Access-Control-Expose-Headers": {"ETag,x-amz-meta-color"},
		"Access-Control-Max-Age":        {"600"},
	}
}

// signedAuth is the Authorization header of a signed request; the specs'
// authenticators read none of it.
const signedAuth = "AWS4-HMAC-SHA256 Credential=AKALICE/20260927/us-east-1/s3/aws4_request, SignedHeaders=host, Signature=00"

// checksumHeaders is every header h holds under a name that starts with
// x-amz-checksum- or x-rgw-checksum-, in any case, keyed as spelled, so an
// Equal pins each header's spelling and value and that there is no other.
func checksumHeaders(h http.Header) map[string]string {
	got := map[string]string{}
	for k, v := range h {
		l := strings.ToLower(k)
		if strings.HasPrefix(l, "x-amz-checksum-") || strings.HasPrefix(l, "x-rgw-checksum-") {
			got[k] = strings.Join(v, ",")
		}
	}
	return got
}

// storedDigest is the 32-byte digest the retried completion specs plant,
// which digestArmor armors.
func storedDigest() []byte { return bytes.Repeat([]byte{0xab}, 32) }

const digestArmor = "q6urq6urq6urq6urq6urq6urq6urq6urq6urq6urq6s="

// captureLogAt sends slog's default logger at level to a buffer as JSON until
// the spec ends, through the request-id handler the binary installs.
// slog.SetDefault also points the log package at the new handler, and
// restoring the old default leaves it there, so log's writer and flags are
// restored too.
func captureLogAt(level slog.Level) *bytes.Buffer {
	var buf bytes.Buffer
	oldLogger, oldWriter, oldFlags := slog.Default(), log.Writer(), log.Flags()
	slog.SetDefault(slog.New(op.NewLogHandler(slog.NewJSONHandler(&buf, &slog.HandlerOptions{Level: level}))))
	DeferCleanup(func() {
		slog.SetDefault(oldLogger)
		log.SetOutput(oldWriter)
		log.SetFlags(oldFlags)
	})
	return &buf
}

// logRecords decodes the JSON lines captureLog collected.
func logRecords(buf *bytes.Buffer) []map[string]any {
	var recs []map[string]any
	for line := range strings.SplitSeq(strings.TrimSpace(buf.String()), "\n") {
		if line == "" {
			continue
		}
		var rec map[string]any
		Expect(json.Unmarshal([]byte(line), &rec)).To(Succeed())
		recs = append(recs, rec)
	}
	return recs
}

// ok is a route that answers 200 and records the request it served.
func ok(seen **op.Request) s3.HandlerFunc {
	return func(_ context.Context, w http.ResponseWriter, r *op.Request) error {
		*seen = r
		w.WriteHeader(http.StatusOK)
		return nil
	}
}

// unverifiedKey is the id of alice's access key in the specs of an identity
// granted on its key's id alone.
const unverifiedKey = "AKALICE"

// writeMtime is the write world's store clock, on a whole second.
var writeMtime = time.Date(2026, 9, 28, 12, 0, 0, 0, time.UTC)

// expectError checks rec is status with code in radosgw's error document,
// with its length and Accept-Ranges.
func expectError(rec *httptest.ResponseRecorder, status int, code string) {
	GinkgoHelper()
	Expect(rec.Code).To(Equal(status), rec.Body.String())
	Expect(rec.Body.String()).To(ContainSubstring("<Code>"+code+"</Code>"), "status %d", status)
	Expect(rec.Header().Get("Accept-Ranges")).To(Equal("bytes"), "end_header's error branch, rgw_rest.cc:620-624 at v19.2.6")
}

// loggedValues is the JSON of the records captureLog collected, less the
// attributes a digit run can fall into by chance: the time, the elapsed
// nanoseconds and the random request id.
func loggedValues(buf *bytes.Buffer) string {
	GinkgoHelper()
	recs := logRecords(buf)
	for _, rec := range recs {
		delete(rec, "time")
		delete(rec, "elapsed")
		delete(rec, "request_id")
	}
	data, err := json.Marshal(recs)
	Expect(err).NotTo(HaveOccurred())
	return string(data)
}

// mfaParsed is a GET of target as user, parsed, in an env whose verifier is
// v, carrying one x-amz-mfa header per value, in order.
func mfaParsed(ctx context.Context, target string, user *meta.UserInfo, v op.MFAVerifier, values ...string) s3.Parsed {
	GinkgoHelper()
	req := httptest.NewRequestWithContext(ctx, http.MethodGet, target, nil)
	for _, val := range values {
		req.Header.Add("X-Amz-Mfa", val)
	}
	p, err := s3.ParseRequest(req, s3.Config{}, time.Unix(1, 0))
	Expect(err).NotTo(HaveOccurred())
	p.Req.Identity = op.Identity{User: user, Owner: meta.UserOwner(user.UserID)}
	p.Req.Env = &op.Env{MFA: v}
	return p
}

func encodeACL(p acl.Policy) []byte {
	e := denc.NewEncoder()
	p.Encode(e, denc.Squid)
	return e.Bytes()
}
