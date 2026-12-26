package auth_test

import (
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jhoblitt/rgw-go/internal/auth"
	"github.com/jhoblitt/rgw-go/internal/op"
	"github.com/jhoblitt/rgw-go/internal/testutil/storeless"
)

// noUsers is a store no spec may ask for a user: each of its methods panics.
type noUsers struct{ op.UserStore }

var _ = Describe("a NUL in a credential that names a RADOS object", func() {
	var v *auth.Verifier
	BeforeEach(func() {
		cfg := auth.DefaultConfig()
		cfg.Now = fixedNow
		v = auth.New(cfg, noUsers{}, nil)
	})

	DescribeTable("answers an access key holding one InvalidAccessKeyId without looking it up", storeless.Spec,
		func(ctx SpecContext, target string) {
			_, err := v.Authenticate(ctx, newGet(ctx, target), anyPayload)
			Expect(err).To(MatchError(op.ErrInvalidAccessKeyID))
		},
		Entry("a SigV2 query's AWSAccessKeyId",
			"http://s3.example.com/?AWSAccessKeyId=AKCAROL%00x&Expires=1441000000&Signature=x"),
		Entry("a SigV4 query's X-Amz-Credential",
			"http://s3.example.com/?X-Amz-Algorithm=AWS4-HMAC-SHA256&X-Amz-Credential=AKCAROL%00x%2F20150830%2Fus-east-1%2Fs3%2Faws4_request"+
				"&X-Amz-Date=20150830T123600Z&X-Amz-Expires=60&X-Amz-SignedHeaders=host&X-Amz-Signature=00"),
	)
})
