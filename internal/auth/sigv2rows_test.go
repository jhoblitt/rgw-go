package auth

import (
	"context"
	"encoding/json"
	"net/http/httptest"
	"net/url"
	"os"
	"slices"
	"strings"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jhoblitt/rgw-go/internal/denc"
	"github.com/jhoblitt/rgw-go/internal/s3"
)

// v2Rows is the query keys of one method's rows in the S3 dispatch table, by
// whether a SigV2 signature covers them.
type v2Rows struct {
	Signed  []string `json:"signed"`
	LeftOut []string `json:"left_out"`
}

// v2Resent is method on target signed with SigV2 over a query that names no
// sub-resource, header-signed or presigned, and then sent with query added,
// the signature kept.
func v2Resent(ctx context.Context, presigned bool, method, target, query string) *requestView {
	if presigned {
		sig := v2Sign(testSecret, method+"\n\n\n"+v2Expires+"\n"+target)
		return newRequestView(httptest.NewRequestWithContext(ctx, method, "http://s3.example.com"+target+"?AWSAccessKeyId="+testAccessKey+
			"&Expires="+v2Expires+"&Signature="+url.QueryEscape(sig)+"&"+query, nil))
	}
	req := httptest.NewRequestWithContext(ctx, method, "http://s3.example.com"+target+"?"+query, nil)
	req.Header.Set("Date", v2TestDate)
	req.Header.Set("Authorization", "AWS "+testAccessKey+":"+v2Sign(testSecret, method+"\n\n\n"+v2TestDate+"\n"+target))
	return newRequestView(req)
}

// v2Op is the op S3 dispatch picks for rv at rel, or its refusal.
func v2Op(rv *requestView, rel denc.Release) string {
	p, err := s3.ParseRequest(rv.req, s3.Config{}, signingTime)
	Expect(err).NotTo(HaveOccurred(), rv.rawQuery)
	route, err := s3.Dispatch(p.Req, rel)
	if err != nil {
		return err.Error()
	}
	return route.Name
}

// rgw-go serves what a SigV2 signature leaves out, as radosgw does
// (docs/differences.md, "A SigV2 signature leaves out most of the query").
// internal/s3's sigv2rows_test.go holds the record's keys to the dispatch
// table's.
var _ = Describe("a SigV2 signature made without the key of an S3 dispatch row", func() {
	DescribeTable("reaches the rows recorded as left out, and no other",
		func(ctx SpecContext, presigned bool) {
			b, err := os.ReadFile("../s3/testdata/sigv2-rows.json")
			Expect(err).NotTo(HaveOccurred())
			var recorded map[string]map[string]v2Rows
			Expect(json.Unmarshal(b, &recorded)).To(Succeed())
			cfg := DefaultConfig()
			targets := map[string]string{"service": "/", "bucket": "/b", "object": "/b/k"}
			for _, rel := range []denc.Release{denc.Squid, denc.Tentacle} {
				want := recorded[rel.String()]
				Expect(want).NotTo(BeEmpty(), "%s", rel)
				got := map[string]v2Rows{}
				for name, rows := range want {
					scope, method, _ := strings.Cut(name, " ")
					target := targets[scope]
					signedFor := v2Op(v2Resent(ctx, presigned, method, target, ""), rel)
					var r v2Rows
					for _, key := range slices.Concat(rows.Signed, rows.LeftOut) {
						rv := v2Resent(ctx, presigned, method, target, key+"=x")
						Expect(v2Op(rv, rel)).NotTo(Equal(signedFor), "%s %s?%s is dispatched by its key", rel, name, key)
						d, err := authDataV2(rv, &cfg, signingTime)
						Expect(err).NotTo(HaveOccurred(), "%s %s?%s", rel, name, key)
						verified, err := d.verify(testSecret)
						Expect(err).NotTo(HaveOccurred(), "%s %s?%s", rel, name, key)
						if verified {
							r.LeftOut = append(r.LeftOut, key)
						} else {
							r.Signed = append(r.Signed, key)
						}
					}
					got[name] = r
				}
				Expect(got).To(Equal(want), "%s", rel)
			}
		},
		Entry("header-signed", false),
		Entry("presigned", true),
	)
})
