package clusterconf_test

import (
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jhoblitt/rgw-go/hack/s3tests/internal/clusterconf"
)

var _ = Describe("the check of what mfa create left", func() {
	const user = "s3tests-main"
	var device clusterconf.MFADevice

	BeforeEach(func() {
		device = clusterconf.MFADevice{ID: clusterconf.MFASerial, Seed: clusterconf.MFASeed, SeedType: "hex"}
	})

	It("passes a user whose record lists the device, which holds the conf's seed", func() {
		Expect(clusterconf.CheckMFA(user, []string{"other", clusterconf.MFASerial}, device)).To(Succeed())
	})

	It("fails when the serial is not in the user's mfa_ids", func() {
		Expect(clusterconf.CheckMFA(user, nil, device)).To(MatchError(
			"the user s3tests-main's record lists the MFA devices [], not s3tests-totp, after mfa create"))
	})

	It("fails when the user has no such device", func() {
		Expect(clusterconf.CheckMFA(user, []string{clusterconf.MFASerial})).To(MatchError(
			"the user s3tests-main has no MFA device s3tests-totp after mfa create"))
	})

	It("fails for another seed, which the message does not name", func() {
		device.Seed = "deadbeef"
		Expect(clusterconf.CheckMFA(user, []string{clusterconf.MFASerial}, device)).To(MatchError(
			"mfa create stored a hex seed other than the conf's in the user s3tests-main's MFA device s3tests-totp"))
	})
})
