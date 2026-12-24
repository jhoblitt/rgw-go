package cli_test

import (
	"bufio"
	"context"
	"io"
	"net"
	"net/http"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jhoblitt/rgw-go/internal/cli"
	"github.com/jhoblitt/rgw-go/internal/denc"
	"github.com/jhoblitt/rgw-go/internal/frontend"
	"github.com/jhoblitt/rgw-go/internal/memstore"
	"github.com/jhoblitt/rgw-go/internal/op"
	"github.com/jhoblitt/rgw-go/internal/s3"
	"github.com/jhoblitt/rgw-go/internal/testutil/storeless"
)

// startFrontend serves root on a loopback port through the frontend serve
// builds, until the spec ends, and returns its address.
func startFrontend(ctx context.Context, root http.Handler) string {
	GinkgoHelper()
	srv, err := frontend.New(frontend.Spec{
		Endpoints: []string{"127.0.0.1:0"}, RequestTimeout: time.Second, MaxHeaderSize: frontend.DefaultMaxHeaderSize,
	}, root)
	Expect(err).NotTo(HaveOccurred())
	Expect(srv.Listen()).To(Succeed())
	serveCtx, cancel := context.WithCancel(ctx)
	served := make(chan error, 1)
	go func() { served <- srv.Serve(serveCtx) }()
	DeferCleanup(func() {
		cancel()
		Eventually(served).WithTimeout(frontend.DrainTimeout).WithPolling(10 * time.Millisecond).Should(Receive(BeNil()))
	})
	return srv.Addrs()[0].String()
}

// addStore fills env's stores with store.
func addStore(env *op.Env, store *memstore.Store) {
	env.Zone, env.Users, env.Accounts, env.Buckets, env.Objects = store, store, store, store, store
	env.Multipart, env.Stats, env.Usage, env.Metadata = store, store, store, store
}

// ask sends request to a frontend serving root and returns the response and
// its body. Each call starts a frontend.Server of its own and dials it once,
// so no request shares a server or a connection with another.
func ask(ctx context.Context, root http.Handler, request string) (*http.Response, string) {
	GinkgoHelper()
	var d net.Dialer
	c, err := d.DialContext(ctx, "tcp", startFrontend(ctx, root))
	Expect(err).NotTo(HaveOccurred())
	DeferCleanup(func() { Expect(c.Close()).To(Or(Succeed(), MatchError(net.ErrClosed))) })
	Expect(c.SetDeadline(time.Now().Add(10 * time.Second))).To(Succeed())
	_, err = io.WriteString(c, request)
	Expect(err).NotTo(HaveOccurred())
	res, err := http.ReadResponse(bufio.NewReader(c), nil)
	Expect(err).NotTo(HaveOccurred())
	defer func() { Expect(res.Body.Close()).To(Succeed()) }()
	body, err := io.ReadAll(res.Body)
	Expect(err).NotTo(HaveOccurred())
	return res, string(body)
}

// radosgw answers `OPTIONS *` 405 MethodNotAllowed: init_from_header names no
// bucket for a target that does not start with '/'
// (https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_rest_s3.cc#L4938-L4939 at v19.2.7,
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_rest_s3.cc#L5468-L5469 at v20.2.4),
// the service handler has no op_options
// (https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_rest.h#L549 at v19.2.7,
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_rest.h#L561 at v20.2.4),
// and process_request refuses an op that is null
// (https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_process.cc#L325-L329 at v19.2.7,
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_process.cc#L327-L331 at v20.2.4).
// net/http would answer it itself, 200 with no request id, so these specs run
// through the frontend rather than the router alone.
var _ = Describe("a request target of *, which net/http answers itself", func() {
	for _, rel := range []denc.Release{denc.Squid, denc.Tentacle} {
		Describe("on "+rel.String(), func() {
			var (
				env  *op.Env
				cfg  s3.Config
				root http.Handler
			)

			BeforeEach(func() {
				env = &op.Env{Authz: op.OwnerOnly{}, Metrics: op.NopMetrics{}, HostID: "4107-zone-a-zonegroup"}
				if !storeless.Current() {
					addStore(env, memstore.New(memstore.Config{Release: rel}))
				}
				cfg = s3.Config{
					DNSNames:      []string{"s3.example.com"},
					TransIDSuffix: op.TransIDSuffix(4107, "zone-a"),
					ServerHeader:  "Ceph Object Gateway (" + rel.String() + ")",
				}
				root = cli.NewRouter(s3.NewHandler(env, s3.AnonymousOnly{}, cfg), env, cfg, []string{"/swift"})
			})

			// request is one request for target on host, answered and closed.
			request := func(method, target, host string) string {
				return method + " " + target + " HTTP/1.1\r\nHost: " + host + "\r\nConnection: close\r\n\r\n"
			}

			It("answers OPTIONS * as it answers OPTIONS /, 405 MethodNotAllowed with a request id", func(ctx SpecContext) {
				control, controlBody := ask(ctx, root, request(http.MethodOptions, "/", "127.0.0.1"))
				Expect(control).To(HaveHTTPStatus(http.StatusMethodNotAllowed))
				Expect(controlBody).To(ContainSubstring("<Code>MethodNotAllowed</Code>"))

				res, body := ask(ctx, root, request(http.MethodOptions, "*", "127.0.0.1"))
				Expect(res).To(HaveHTTPStatus(http.StatusMethodNotAllowed))
				Expect(body).To(ContainSubstring("<Code>MethodNotAllowed</Code>"))
				Expect(res.Header.Get("x-amz-request-id")).To(MatchRegexp(`^tx[0-9a-f]{21}-[0-9a-f]{10}-4107-zone-a$`))
				Expect(res.Header.Get("Server")).To(Equal(cfg.ServerHeader))
			})

			// preprocess puts a bucket the Host names in front of the target,
			// so `*` is that bucket's object `*` and the request is its CORS
			// preflight, which loads the bucket first.
			It("answers OPTIONS * on a Host that names a bucket where routing sends it, the bucket's preflight", func(ctx SpecContext) {
				res, body := ask(ctx, root, request(http.MethodOptions, "*", "nosuch.s3.example.com"))
				Expect(res).To(HaveHTTPStatus(http.StatusNotFound))
				Expect(body).To(ContainSubstring("<Code>NoSuchBucket</Code>"))
				Expect(body).To(ContainSubstring("<BucketName>nosuch</BucketName>"))
			})

			It("answers OPTIONS * as it answers OPTIONS / with S3 off", storeless.Spec, func(ctx SpecContext) {
				off := cli.NewRouter(nil, env, cfg, nil)
				control, controlBody := ask(ctx, off, request(http.MethodOptions, "/", "127.0.0.1"))
				res, body := ask(ctx, off, request(http.MethodOptions, "*", "127.0.0.1"))
				Expect(res.StatusCode).To(Equal(control.StatusCode))
				Expect(res).To(HaveHTTPStatus(http.StatusMethodNotAllowed))
				Expect(body).To(ContainSubstring("<Code>MethodNotAllowed</Code>"))
				Expect(controlBody).To(ContainSubstring("<Code>MethodNotAllowed</Code>"))
			})
		})
	}
})
