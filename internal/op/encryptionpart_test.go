//go:build integration

package op_test

import (
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jhoblitt/rgw-go/internal/op"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephtest"
)

// What a refusal without aws:kms needs of the zone is its release.
var _ = Describe("EncryptionDefaults", cephtest.CheckCluster, func() {
	It("lets PartRefusal pass a default that encrypts, and nothing the request itself asks for beside it", func(ctx SpecContext) {
		r := requestTo(defaultRule("AES256", "", false))
		r.Env = newWriteSite(ctx).env
		partRefusal := func(asked map[string]string) error {
			GinkgoHelper()
			enc, err := op.EncryptionDefaults(r, asked)
			Expect(err).NotTo(HaveOccurred())
			return enc.PartRefusal(r, secureTransport)
		}
		Expect(partRefusal(nil)).To(Succeed())
		Expect(partRefusal(map[string]string{op.EncryptionName + "-other": "v"})).To(Succeed())
		Expect(partRefusal(map[string]string{op.EncryptionName: "AES256"})).To(MatchError(op.ErrInvalidArgument))
		Expect(partRefusal(map[string]string{op.EncryptionCustomerPrefix + "algorithm": ""})).To(MatchError(op.ErrInvalidArgument))
		Expect(partRefusal(map[string]string{op.CopySourceEncryptionPrefix + "-customer-key": "a2V5"})).To(MatchError(op.ErrNotImplemented))
	})
})
