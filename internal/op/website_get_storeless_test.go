package op_test

import (
	"bytes"
	"context"
	"log"
	"log/slog"
	"net/http"
	"net/url"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jhoblitt/rgw-go/internal/cephconf"
	"github.com/jhoblitt/rgw-go/internal/meta"
	"github.com/jhoblitt/rgw-go/internal/op"
	"github.com/jhoblitt/rgw-go/internal/op/opfakes"
	"github.com/jhoblitt/rgw-go/internal/testutil/storeless"
)

// captureDebugLogs is captureLogs at debug level.
func captureDebugLogs() *bytes.Buffer {
	var buf bytes.Buffer
	oldLogger, oldWriter, oldFlags := slog.Default(), log.Writer(), log.Flags()
	slog.SetDefault(slog.New(slog.NewJSONHandler(&buf, &slog.HandlerOptions{Level: slog.LevelDebug})))
	DeferCleanup(func() {
		slog.SetDefault(oldLogger)
		log.SetOutput(oldWriter)
		log.SetFlags(oldFlags)
	})
	return &buf
}

var _ = Describe("GetObject's website retarget", func() {
	var (
		env   *op.Env
		alice op.Identity
	)
	// rule is a routing rule for keys under prefix, to example.com with code
	// and the prefix replaced by "new/".
	rule := func(prefix string, code uint16) meta.RoutingRule {
		return meta.RoutingRule{
			Condition:    meta.RoutingCondition{KeyPrefixEquals: prefix},
			RedirectInfo: meta.RoutingRedirect{Redirect: meta.RedirectInfo{Hostname: "example.com", HTTPRedirectCode: code}, ReplaceKeyPrefixWith: "new/"},
		}
	}
	withRules := func(rules ...meta.RoutingRule) *meta.WebsiteConf {
		return &meta.WebsiteConf{IndexDocSuffix: "index.html", RoutingRules: rules}
	}
	BeforeEach(func(ctx SpecContext) {
		env = &op.Env{
			Authz: op.OwnerOnly{}, Metrics: op.NopMetrics{},
			Conf: cephconf.NewOptions(cephconf.MapGetter{"rgw_ignore_get_invalid_range": "false", "rgw_crypt_require_ssl": "true"}),
		}
		alice = op.Identity{}
	})
	webReq := func(key string) *op.Request {
		return &op.Request{
			Method: http.MethodGet, Bucket: "site", Object: meta.ObjKey{Name: key}, Website: true,
			HTTPHost: new("site.web.example.com"), Identity: alice, Env: env, Header: http.Header{}, Query: url.Values{},
		}
	}
	run := func(ctx context.Context, r *op.Request, mut func(o *op.GetObject)) (*op.GetObject, *captureSink, error) {
		sink := &captureSink{}
		o := &op.GetObject{GetData: true, Sink: sink, Retarget: &op.WebsiteRetarget{}}
		if mut != nil {
			mut(o)
		}
		return o, sink, op.Run(ctx, o, r)
	}

	Describe("its refusals, before any object is read", func() {
		var objects *opfakes.FakeObjectStore
		BeforeEach(func() {
			objects = &opfakes.FakeObjectStore{}
			env.Objects = objects
		})
		AfterEach(func() {
			Expect(objects.StatObjectCallCount()).To(BeZero())
			Expect(objects.PrefetchObjectCallCount()).To(BeZero())
		})
		It("answers NoSuchBucket for a request that names no bucket, which init_permissions does not load", storeless.Spec, func(ctx SpecContext) {
			buckets := &opfakes.FakeBucketStore{}
			env.Buckets = buckets
			r := webReq("")
			r.Bucket = ""
			_, _, err := run(ctx, r, nil)
			Expect(err).To(MatchError(op.ErrNoSuchBucket))
			Expect(buckets.GetBucketCallCount()).To(BeZero(), "the OSD refuses the empty oid an entry point read names, PrimaryLogPG.cc:2067-2071 at v19.2.7")
		})
	})

	DescribeTable("WebsiteRedirect matches one key at a status and builds the Location from another", storeless.Spec,
		func(status int, ok bool) {
			r404 := rule("old/", 0)
			r404.Condition.HTTPErrorCodeReturnedEquals = http.StatusNotFound
			loc, code, matched, err := op.WebsiteRedirect(webReq("x"), *withRules(r404), "old/page", "old/other", status, false)
			Expect(err).NotTo(HaveOccurred())
			Expect(matched).To(Equal(ok))
			if ok {
				Expect([]any{loc, code}).To(Equal([]any{"http://example.com/new/other", http.StatusMovedPermanently}))
			}
		},
		Entry("the error handler's status matches the rule", http.StatusNotFound, true),
		Entry("retarget's 0 does not", 0, false),
	)
})
