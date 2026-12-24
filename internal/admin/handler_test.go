package admin_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jhoblitt/rgw-go/internal/admin"
	"github.com/jhoblitt/rgw-go/internal/meta"
	"github.com/jhoblitt/rgw-go/internal/op"
	"github.com/jhoblitt/rgw-go/internal/op/opfakes"
	"github.com/jhoblitt/rgw-go/internal/s3"
	"github.com/jhoblitt/rgw-go/internal/testutil/storeless"
	"github.com/jhoblitt/rgw-go/internal/vhost"
)

const (
	fsid   = "75d1938b-2949-4933-8386-fb2d1449ff03"
	hostID = "4107-z1-zg1"
	reqID  = `tx[0-9a-f]{21}-[0-9a-f]{10}-4107-z1`
)

// fixture is one admin handler over stores with two users, admin with every
// admin cap and nocaps with none, behind an authenticator that takes the user
// from X-Test-User. newStorelessFixture's has no store and so no user.
type fixture struct {
	users   op.UserStore // holds X-Test-User's users, whatever a spec puts in env
	env     *op.Env
	metrics *opfakes.FakeMetrics
	handler *admin.Handler
	server  *httptest.Server

	mu           sync.Mutex
	lastPayloads op.PayloadForms
	authCalls    int
}

// newStorelessFixture is a fixture without stores.
func newStorelessFixture(cfg admin.Config) *fixture {
	GinkgoHelper()
	fx := &fixture{metrics: new(opfakes.FakeMetrics)}
	fx.env = &op.Env{Metrics: fx.metrics, HostID: hostID, ClusterID: fsid}
	if cfg.Prefix == "" {
		cfg.Prefix = "admin"
	}
	cfg.TransIDSuffix = op.TransIDSuffix(4107, "z1")
	cfg.ServerHeader = "Ceph Object Gateway (squid)"
	fx.handler = admin.NewHandler(fx.env, s3.AuthenticatorFunc(fx.authenticate), cfg)
	fx.server = httptest.NewServer(fx.handler)
	DeferCleanup(fx.server.Close)
	return fx
}

// authenticate resolves X-Test-User as auth's identity does; X-Test-Body
// replaces the body as an aws-chunked decoder would. X-Test-Fail fails with
// an InternalError that carries the Authorization header, as a careless
// authenticator's error might. X-Test-Unverified marks the identity as one
// granted without a signature compare.
func (fx *fixture) authenticate(ctx context.Context, req *http.Request, payloads op.PayloadForms) (*op.AuthResult, error) {
	fx.mu.Lock()
	fx.lastPayloads = payloads
	fx.authCalls++
	fx.mu.Unlock()
	if req.Header.Get("X-Test-Fail") != "" {
		return nil, fmt.Errorf("%w: credentials %s", op.ErrInternalError, req.Header.Get("Authorization"))
	}
	name := req.Header.Get("X-Test-User")
	if name == "" {
		return &op.AuthResult{Identity: op.Anonymous()}, nil
	}
	rec, err := fx.users.GetUser(ctx, meta.ParseUserID(name))
	if errors.Is(err, op.ErrNoSuchUser) {
		return nil, op.ErrInvalidAccessKeyID
	}
	if err != nil {
		return nil, err
	}
	info := rec.Info
	owner := meta.UserOwner(info.UserID)
	if info.AccountID != "" {
		owner = meta.AccountOwner(info.AccountID)
	}
	res := &op.AuthResult{Identity: op.Identity{
		User: &info, Owner: owner, Tenant: info.UserID.Tenant, OpMask: info.OpMask,
		Caps: info.Caps, Admin: info.Admin != 0 || info.System != 0, System: info.System != 0,
		Unverified: req.Header.Get("X-Test-Unverified") != "",
	}}
	if b := req.Header.Get("X-Test-Body"); b != "" {
		res.Body, res.ContentLength = strings.NewReader(b), int64(len(b))
	}
	return res, nil
}

func (fx *fixture) payloads() op.PayloadForms {
	fx.mu.Lock()
	defer fx.mu.Unlock()
	return fx.lastPayloads
}

// authenticated counts the requests that reached the authenticator.
func (fx *fixture) authenticated() int {
	fx.mu.Lock()
	defer fx.mu.Unlock()
	return fx.authCalls
}

func (fx *fixture) request(method, path, user string, hdr ...string) *http.Response {
	GinkgoHelper()
	return fx.requestBody(method, path, user, nil, hdr...)
}

func (fx *fixture) requestBody(method, path, user string, body io.Reader, hdr ...string) *http.Response {
	GinkgoHelper()
	req, err := http.NewRequestWithContext(context.Background(), method, fx.server.URL+path, body)
	Expect(err).NotTo(HaveOccurred())
	if user != "" {
		req.Header.Set("X-Test-User", user)
	}
	for i := 0; i+1 < len(hdr); i += 2 {
		req.Header.Set(hdr[i], hdr[i+1])
	}
	return do(req)
}

// do sends req and returns its response with the body read and the
// connection released.
func do(req *http.Request) *http.Response {
	GinkgoHelper()
	res, err := http.DefaultClient.Do(req)
	Expect(err).NotTo(HaveOccurred())
	b, err := io.ReadAll(res.Body)
	Expect(err).NotTo(HaveOccurred())
	Expect(res.Body.Close()).To(Succeed())
	res.Body = io.NopCloser(bytes.NewReader(b))
	return res
}

func (fx *fixture) get(path, user string) *http.Response {
	GinkgoHelper()
	return fx.request(http.MethodGet, path, user)
}

func body(res *http.Response) string {
	GinkgoHelper()
	b, err := io.ReadAll(res.Body)
	Expect(err).NotTo(HaveOccurred())
	Expect(res.Body.Close()).To(Succeed())
	return string(b)
}

// errCode is the Code of a JSON error document.
func errCode(res *http.Response) string {
	GinkgoHelper()
	var doc map[string]string
	Expect(json.Unmarshal([]byte(body(res)), &doc)).To(Succeed())
	return doc["Code"]
}

func (fx *fixture) suspend(name string) {
	GinkgoHelper()
	ctx := context.Background()
	rec, err := fx.users.GetUser(ctx, meta.UserID{ID: name})
	Expect(err).NotTo(HaveOccurred())
	rec.Info.Suspended = 1
	Expect(fx.users.PutUser(ctx, rec, op.PutUserOptions{})).To(Succeed())
}

var _ = Describe("admin handler", func() {
	var fx *fixture
	BeforeEach(func() { fx = newStorelessFixture(admin.Config{}) })

	It("answers 400 InvalidRequest in JSON for a NUL in the path, which preprocess refuses first", storeless.Spec, func() {
		res := fx.get("/admin/info%00?format=xml", "admin")
		Expect(res.StatusCode).To(Equal(400))
		Expect(res.Header.Get("Content-Type")).To(Equal("application/json"))
		Expect(body(res)).To(HavePrefix(`{"Code":"InvalidRequest",`))
	})
	It("panics on a route name Dispatch never yields", storeless.Spec, func() {
		Expect(func() {
			fx.handler.Register("sync_bucket", func(context.Context, http.ResponseWriter, *op.Request, admin.Request) error { return nil })
		}).To(PanicWith(ContainSubstring("sync_bucket")))
	})
	DescribeTable("parses a website Host's path as the router reads it",
		func(websiteAPI bool, want int) { expectWebsiteHost(newStorelessFixture(websiteHost(websiteAPI)), want) },
		Entry("without it, /admin.web/info, which is under no admin resource", storeless.Spec, false, http.StatusMethodNotAllowed),
	)
})

// websiteHost is the config of a gateway with a website name under its S3
// name. Under the S3 name example.com alone, admin.web.example.com names the
// bucket admin.web; under the website API the website name web.example.com
// reads it first as the bucket admin, as the router reads it before it sends
// the request here.
func websiteHost(websiteAPI bool) admin.Config {
	return admin.Config{HostNames: vhost.Names{
		S3: []string{"example.com"}, Website: []string{"web.example.com"}, WebsiteAPI: websiteAPI,
	}}
}

// expectWebsiteHost expects a GET of /info from admin.web.example.com to be
// answered want.
func expectWebsiteHost(fx *fixture, want int) {
	GinkgoHelper()
	req, err := http.NewRequestWithContext(context.Background(), http.MethodGet, fx.server.URL+"/info", nil)
	Expect(err).NotTo(HaveOccurred())
	req.Host = "admin.web.example.com"
	req.Header.Set("X-Test-User", "admin")
	res := do(req)
	b := body(res)
	Expect(res.StatusCode).To(Equal(want), b)
	if want == http.StatusOK {
		Expect(b).To(ContainSubstring(fsid))
	}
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
