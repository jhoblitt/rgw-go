//go:build integration

package cli_test

import (
	"net/http"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jhoblitt/rgw-go/internal/cli"
	"github.com/jhoblitt/rgw-go/internal/denc"
	"github.com/jhoblitt/rgw-go/internal/op"
	"github.com/jhoblitt/rgw-go/internal/s3"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephtest"
)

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
var _ = Describe("a request target of *, which net/http answers itself", cephtest.CheckCluster, func() {
	for _, rel := range []denc.Release{denc.Squid, denc.Tentacle} {
		Describe("on "+rel.String(), cephtest.On(rel), func() {
			var (
				env  *op.Env
				cfg  s3.Config
				root http.Handler
			)

			BeforeEach(func(ctx SpecContext) {
				env = &op.Env{Authz: op.OwnerOnly{}, Metrics: op.NopMetrics{}, HostID: "4107-zone-a-zonegroup"}
				addSite(ctx, env)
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
		})
	}
})
