package auth_test

import (
	"fmt"
	"math/rand/v2"
	"net/http"
	"strings"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jhoblitt/rgw-go/internal/auth"
	"github.com/jhoblitt/rgw-go/internal/op"
	"github.com/jhoblitt/rgw-go/internal/testutil/storeless"
)

// presignNames are the parameters of a SigV4 presigned URL.
var presignNames = []string{
	"X-Amz-Algorithm", "X-Amz-Credential", "X-Amz-Date", "X-Amz-Expires", "X-Amz-SignedHeaders", "X-Amz-Signature",
}

// The refusal comes before the key is looked up, so these need no store
// (docs/differences.md, "A request that carries a presigned URL's parameters
// is not authenticated by its Authorization header").
var _ = Describe("Verifier on an Authorization header beside a presigned URL's parameters", func() {
	verify := func(ctx SpecContext, target, authorization string) error {
		cfg := auth.DefaultConfig()
		cfg.Now = fixedNow
		req := newRequest(ctx, http.MethodGet, target, http.Header{
			"Date": {"20150830T123600Z"}, "Authorization": {authorization}, "X-Amz-Content-Sha256": {"STREAMING-AWS4-HMAC-SHA256-PAYLOAD"},
		})
		_, err := auth.New(cfg, noUsers{}, nil).Authenticate(ctx, req, 0)
		return err
	}
	const (
		v4   = "AWS4-HMAC-SHA256 Credential=AKNOBODY/20150830/us-east-1/s3/aws4_request, SignedHeaders=host, Signature=00"
		mark = "Only one auth mechanism allowed"
	)

	It("refuses each parameter alone, whatever the header's scheme", storeless.Spec, func(ctx SpecContext) {
		for _, name := range presignNames {
			for _, authorization := range []string{v4, "AWS AKNOBODY:sig", "Bearer token"} {
				for _, query := range []string{name + "=v", name + "=", name, "a=b&" + name + "=v&c=d"} {
					err := verify(ctx, "/plain/k?"+query, authorization)
					Expect(err).To(MatchError(op.ErrInvalidArgument), "%s with %s", query, authorization)
					Expect(err).To(MatchError(ContainSubstring(mark)), "%s with %s", query, authorization)
				}
			}
		}
	})

	// The canonical query a signature is over is of the names once they are
	// decoded, so an encoding does not break the signature.
	It("refuses a name in any case and with any of its bytes percent-encoded", storeless.Spec, func(ctx SpecContext) {
		rnd := rand.New(rand.NewPCG(1, 46)) //nolint:gosec // a spec's own, repeatable
		for range 2000 {
			name := presignNames[rnd.IntN(len(presignNames))]
			var b strings.Builder
			for _, c := range []byte(name) {
				if rnd.IntN(3) == 0 && c != '-' {
					c ^= 0x20
				}
				if rnd.IntN(3) == 0 {
					fmt.Fprintf(&b, []string{"%%%02x", "%%%02X"}[rnd.IntN(2)], c)
				} else {
					b.WriteByte(c)
				}
			}
			Expect(verify(ctx, "/plain/k?"+b.String()+"=v", v4)).To(MatchError(ContainSubstring(mark)), b.String())
		}
	})

	// The payload's headers are read after the parameters are and before the
	// key is looked up.
	It("reads on in a header-signed request with any other parameter", storeless.Spec, func(ctx SpecContext) {
		for _, query := range []string{
			"", "X-Amz-Meta=1", "x-amz-acl=private", "X-Amz-Security-Token=t", "X-Amz-Algorithms=1", "X-Amz=1", "Date=1", "Expires=1", "x-id=X-Amz-Date",
			"X-Amz-Algorithm%00=1", "prefix=X-Amz-Signature",
		} {
			Expect(verify(ctx, "/plain/k?"+query, v4)).To(MatchError(op.ErrContentSHA256Mismatch), query)
		}
	})
})
