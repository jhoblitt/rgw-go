//go:build integration

package s3_test

import (
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"runtime"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jhoblitt/rgw-go/internal/auth"
	"github.com/jhoblitt/rgw-go/internal/authz"
	"github.com/jhoblitt/rgw-go/internal/driver"
	"github.com/jhoblitt/rgw-go/internal/frontend"
	"github.com/jhoblitt/rgw-go/internal/op"
	"github.com/jhoblitt/rgw-go/internal/s3"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephlink"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephsite"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephtap"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephtest"
	"github.com/jhoblitt/rgw-go/internal/testutil/signtest"
)

// A change of a bucket's record goes on when its client leaves, and holds the
// record, the notify and a thread of the client library. The gateway counts it
// as a request until it is over, so its cap on requests bounds them all.
var _ = Describe("requests whose client left while the bucket's record was changed", cephtest.CheckCluster, func() {
	const (
		maxRequests = 4
		departed    = 400
	)
	var (
		site *cephsite.Site
		g    *cephsite.Gateway
		h    http.Handler
		isTo cephtap.Match // an operation on the bucket's record
	)
	BeforeEach(func(ctx SpecContext) {
		site = cephsite.Stage(ctx, cephsite.Config{})
		g = site.Gateway(ctx, map[string]string{"rgw_enable_quota_threads": "false"}, driver.Options{})
		alice := ownUser(g.Store, "alice")
		g.AddBucket("plain", alice.Owner, nil)
		rec, err := g.GetBucketUncached(ctx, "", "plain")
		Expect(err).NotTo(HaveOccurred())
		isTo = site.At(g.Instance(rec.Info.Bucket))
		Expect(g.PutBucketAttrs(ctx, rec, map[string][]byte{"user.rgw.x-amz-meta-large": bytes.Repeat([]byte("x"), 200<<10)}, nil)).To(Succeed())
		env := g.Env()
		env.Authz, env.Metrics = authz.New(authz.DefaultConfig(cephlink.Release())), op.NopMetrics{}
		env.Now, env.HostID = time.Now, "4155-default-default"
		h = s3.NewHandler(env, auth.New(auth.DefaultConfig(), g, g), s3.Config{TransIDSuffix: "-4155-default", MaxConcurrent: maxRequests})
	})
	// tag asks url for a change of the bucket's tags. It returns the answer, or
	// nil when ctx ended first and the client left.
	tag := func(ctx context.Context, url string) *ownAnswer {
		GinkgoHelper()
		const (
			unsigned = "UNSIGNED-PAYLOAD"
			body     = `<Tagging xmlns="http://s3.amazonaws.com/doc/2006-03-01/"><TagSet><Tag><Key>a</Key><Value>b</Value></Tag></TagSet></Tagging>`
		)
		req, err := http.NewRequestWithContext(ctx, http.MethodPut, url+"/plain?tagging", strings.NewReader(body))
		Expect(err).NotTo(HaveOccurred())
		req.Header.Set("X-Amz-Content-Sha256", unsigned)
		Expect(signtest.Sign(ctx, req, aws.Credentials{AccessKeyID: "alice", SecretAccessKey: ownSecret}, unsigned, "us-east-1")).To(Succeed())
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			Expect(ctx.Err()).To(HaveOccurred(), "%v", err)
			return nil
		}
		defer res.Body.Close() //nolint:errcheck // read below
		rec := httptest.NewRecorder()
		rec.Code = res.StatusCode
		_, err = rec.Body.ReadFrom(res.Body)
		if err != nil {
			return nil
		}
		return new(ownAnswerOf(rec))
	}
	// leaveMany sends the requests one after another, and expects of each that it
	// was admitted, and left, or that it was refused. It calls each after each.
	leaveMany := func(ctx context.Context, url string, each func()) {
		GinkgoHelper()
		refused := 0
		for range departed {
			client, leave := context.WithTimeout(ctx, 50*time.Millisecond)
			a := tag(client, url)
			leave()
			if a != nil {
				Expect(*a).To(Equal(ownAnswer{http.StatusServiceUnavailable, "SlowDown"}))
				refused++
			}
			each()
		}
		Expect(refused).To(BeNumerically(">", departed/2), "what the clients past the cap see")
		http.DefaultClient.CloseIdleConnections()
	}

	It("hold no more than the cap on requests lets in, while RADOS does not answer", func(ctx SpecContext) {
		srv := httptest.NewServer(h)
		DeferCleanup(srv.Close)
		Expect(*tag(ctx, srv.URL)).To(Equal(ownOK))
		gate := g.Tap.On(cephtap.Writes, isTo).Every().MayNotLand().Hold()
		before := runtime.NumGoroutine()
		leaveMany(ctx, srv.URL, func() {})
		Expect(gate.Held()).To(HaveLen(maxRequests))
		Eventually(ctx, runtime.NumGoroutine).WithPolling(10*time.Millisecond).
			Should(BeNumerically("<=", before+10*maxRequests), "goroutines")
		gate.Open()
		Eventually(ctx, func() *ownAnswer { return tag(ctx, srv.URL) }).WithPolling(10*time.Millisecond).
			Should(HaveValue(Equal(ownOK)), "their places are free again")
	}, NodeTimeout(2*time.Minute), GracePeriod(time.Second))

	It("take no more threads than the cap on requests lets in, while a gateway does not answer their notifies", func(ctx SpecContext) {
		srv := httptest.NewServer(h)
		DeferCleanup(srv.Close)
		Expect(*tag(ctx, srv.URL)).To(Equal(ownOK))
		control := g.ZoneParams().ControlPool
		pool, err := site.Pool(ctx, control.Name, control.NS)
		Expect(err).NotTo(HaveOccurred())
		DeferCleanup(pool.Close)
		oids := site.Objects(control.Name, control.NS)
		Expect(oids).NotTo(BeEmpty())
		answer := make(chan struct{})
		for oid := range oids {
			w, err := pool.Watch(ctx, oid, func(uint64, uint64, []byte) { <-answer })
			Expect(err).NotTo(HaveOccurred())
			DeferCleanup(w.Close)
		}
		DeferCleanup(func() { close(answer) })
		notifies := g.Tap.Record(cephtap.Is(cephtap.KindNotify))
		gate := g.Tap.On(cephtap.Writes, isTo).Every().Hold()
		before, most := threads(), 0
		leaveMany(ctx, srv.URL, func() {
			for _, held := range gate.Held() { // its client has left
				held.Send()
			}
			most = max(most, threads())
		})
		Expect(notifies.Ops()).To(HaveLen(maxRequests), "their changes landed")
		Expect(most).To(BeNumerically("<=", before+3*maxRequests))
	}, NodeTimeout(2*time.Minute), GracePeriod(time.Second))

	It("are over, their change announced, before the frontend has stopped", func(ctx SpecContext) {
		srv, err := frontend.New(frontend.Spec{
			Endpoints: []string{"127.0.0.1:0"}, RequestTimeout: 30 * time.Second, MaxHeaderSize: frontend.DefaultMaxHeaderSize,
		}, h)
		Expect(err).NotTo(HaveOccurred())
		Expect(srv.Listen()).To(Succeed())
		serving, stop := context.WithCancel(context.WithoutCancel(ctx))
		served := make(chan error, 1)
		go func() { served <- srv.Serve(serving) }()
		DeferCleanup(stop)
		notifies := g.Tap.Record(cephtap.Is(cephtap.KindNotify))
		gate := g.Tap.On(cephtap.Writes, isTo).Hold()
		client, leave := context.WithCancel(ctx)
		left := make(chan struct{})
		go func() {
			defer GinkgoRecover()
			defer close(left)
			Expect(tag(client, "http://"+srv.Addrs()[0].String())).To(BeNil())
		}()
		held := gate.Next(ctx)
		leave()
		Eventually(ctx, left).Should(BeClosed())
		stop()
		Consistently(ctx, served).WithTimeout(500 * time.Millisecond).ShouldNot(Receive())
		Expect(notifies.Ops()).To(BeEmpty())
		held.Send()
		Eventually(ctx, served).Should(Receive(Succeed()))
		Expect(notifies.Ops()).To(HaveLen(1))
	}, NodeTimeout(time.Minute), GracePeriod(time.Second))
})

// threads is the count of the process's OS threads.
func threads() int {
	GinkgoHelper()
	tasks, err := os.ReadDir("/proc/self/task")
	Expect(err).NotTo(HaveOccurred())
	return len(tasks)
}
