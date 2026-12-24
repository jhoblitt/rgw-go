//go:build integration

package signtest_test

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"

	"github.com/aws/aws-sdk-go-v2/aws"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jhoblitt/rgw-go/internal/auth"
	"github.com/jhoblitt/rgw-go/internal/meta"
	"github.com/jhoblitt/rgw-go/internal/op"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephsite"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephtest"
	"github.com/jhoblitt/rgw-go/internal/testutil/signtest"
)

// verdict is what a gateway saw of a request: its request line's target, and
// what rgw-go's verifier made of its signature.
type verdict struct {
	target    string
	accessKey string
	err       error
}

var _ = Describe("Sign", cephtest.CheckCluster, func() {
	var (
		srv *httptest.Server
		got chan verdict
	)

	BeforeEach(func(ctx SpecContext) {
		alice := meta.NewUserInfo()
		alice.UserID = meta.ParseUserID("alice")
		alice.AccessKeys = map[string]meta.AccessKey{accessKey: {ID: accessKey, Secret: secretKey, Active: true}}
		store := cephsite.New(ctx, cephsite.Config{})
		store.AddUser(alice)
		verifier := auth.New(auth.DefaultConfig(), store, store)

		answers := make(chan verdict, 1)
		got = answers
		srv = httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
			v := verdict{target: r.RequestURI}
			res, err := verifier.Authenticate(r.Context(), r, op.PayloadSigned)
			if err != nil {
				v.err = err
			} else {
				v.accessKey = res.Identity.AccessKey
			}
			answers <- v
		}))
		DeferCleanup(srv.Close)
	})

	newRequest := func(ctx context.Context, target string) *http.Request {
		GinkgoHelper()
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, srv.URL+target, http.NoBody)
		Expect(err).NotTo(HaveOccurred())
		req.Header.Set("X-Amz-Content-Sha256", unsignedPayload)
		return req
	}
	sign := func(ctx context.Context, req *http.Request) error {
		return signtest.Sign(ctx, req, aws.Credentials{AccessKeyID: accessKey, SecretAccessKey: secretKey}, unsignedPayload, "us-east-1")
	}
	send := func(req *http.Request) verdict {
		GinkgoHelper()
		resp, err := srv.Client().Do(req)
		Expect(err).NotTo(HaveOccurred())
		Expect(resp.Body.Close()).To(Succeed())
		var v verdict
		Expect(got).To(Receive(&v))
		return v
	}

	DescribeTable("sends the target as written, under a signature rgw-go's verifier accepts",
		func(ctx SpecContext, target string) {
			req := newRequest(ctx, target)
			Expect(sign(ctx, req)).To(Succeed())
			v := send(req)
			Expect(v.target).To(Equal(target), "the request line's target")
			Expect(v.err).NotTo(HaveOccurred(), "rgw-go's verifier")
			Expect(v.accessKey).To(Equal(accessKey))
		},
		Entry("names out of order", "/b?policy=x&object=y"),
		Entry("a bare name", "/b?versions&max-keys=1"),
		Entry("a name with an empty value", "/b?versions=&max-keys=1"),
		Entry("values escaped where they need not be, and not where they may be", "/b?prefix=%61%2fb&marker=c/d:e"),
		Entry("a '+' for a space", "/b?prefix=a+b&delimiter=%20"),
		Entry("a repeated name", "/b?tag=1&object=y&tag=2"),
		Entry("a repeated name whose values are in order only once encoded", "/b?tag=a/b&tag=a-b"),
		Entry("all of them together", "/b?versions&prefix=%61%2fb+c&max-keys=1&key-marker=a&key-marker=b"),
		Entry("no query", "/b/k"),
		Entry("an empty query", "/b/k?"),
		Entry("reserved characters in the path", "/b/a=b:c+d@e?versionId=v"),
		Entry("an escaped path", "/b/a%20b%2Fc%3Dd?versionId=v"),
	)

	// Some 8,800 pairs, each with a request the verifier looks alice up for.
	const parts = 8
	for part := range parts {
		It(fmt.Sprintf("signs one order of any two values of a repeated name, which the verifier accepts, and refuses the other, part %d of %d", part+1, parts), func(ctx SpecContext) {
			var values []string
			for c := range 0x80 {
				values = append(values, "a"+string(rune(c))+"b")
			}
			values = append(values, "", "a", "a%2Fb", "\u00e9", "\xff")
			for i, a := range values {
				if i%parts != part {
					continue
				}
				for _, b := range values[i+1:] {
					signed := 0
					for _, pair := range [][2]string{{a, b}, {b, a}} {
						req := newRequest(ctx, "/b?tag="+url.QueryEscape(pair[0])+"&object&tag="+url.QueryEscape(pair[1]))
						if sign(ctx, req) != nil {
							continue
						}
						signed++
						Expect(send(req).err).NotTo(HaveOccurred(), "rgw-go's verifier on %s", req.URL.RawQuery)
					}
					Expect(signed).To(Equal(1), "the orders of %q and %q Sign signs", a, b)
				}
			}
		})
	}

	It("signs over the payload hash, region and session token given, for S3", func(ctx SpecContext) {
		const body, token = "<Delete></Delete>", "a-session-token"
		sum := sha256.Sum256([]byte(body))
		hash := hex.EncodeToString(sum[:])
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, srv.URL+"/b?delete", strings.NewReader(body))
		Expect(err).NotTo(HaveOccurred())
		req.Header.Set("X-Amz-Content-Sha256", hash)
		creds := aws.Credentials{AccessKeyID: accessKey, SecretAccessKey: secretKey, SessionToken: token}
		Expect(signtest.Sign(ctx, req, creds, hash, "eu-west-7")).To(Succeed())

		Expect(req.Header.Get("X-Amz-Security-Token")).To(Equal(token))
		Expect(req.Header.Get("Authorization")).To(MatchRegexp(
			`Credential=` + accessKey + `/\d{8}/eu-west-7/s3/aws4_request, SignedHeaders=[^,]*x-amz-security-token[^,]*, `))
		v := send(req)
		Expect(v.err).NotTo(HaveOccurred(), "rgw-go's verifier, which takes the payload hash from the header")
		Expect(v.accessKey).To(Equal(accessKey))
	})
})
