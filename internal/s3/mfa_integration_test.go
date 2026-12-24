//go:build integration

package s3_test

import (
	"errors"
	"fmt"
	"log/slog"
	"net/http"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jhoblitt/rgw-go/internal/meta"
	"github.com/jhoblitt/rgw-go/internal/op"
	"github.com/jhoblitt/rgw-go/internal/op/opfakes"
	"github.com/jhoblitt/rgw-go/internal/s3"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephlink"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephsite"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephtest"
)

var _ = Describe("the handler's x-amz-mfa", cephtest.CheckCluster, func() {
	var (
		store    *cephsite.Store
		alice    *op.UserRecord
		verifier *opfakes.FakeMFAVerifier
		h        *s3.Handler
		seen     *op.Request
	)
	BeforeEach(func(ctx SpecContext) {
		store = newStore(ctx, storeConfig{Release: cephlink.Release()})
		alice = store.AddUser(meta.UserInfo{UserID: meta.UserID{ID: "alice"}, OpMask: op.OpTypeAll, MFAIDs: []string{mfaSerial}})
		verifier = deviceVerifier()
		env := testEnv(store)
		env.MFA = verifier
		h = s3.NewHandler(env, authAs(alice), testConfig(s3.Config{}))
		seen = nil
		h.Register("get_obj", ok(&seen))
	})

	It("checks the code once for a request whose op needs no MFA, and gives the op the verdict", func() {
		rec := serveReq(h, http.MethodGet, "/plain/k", nil, "x-amz-mfa", "SERIAL 123456")
		Expect(rec.Code).To(Equal(http.StatusOK), rec.Body.String())
		Expect(seen.MFAVerified).To(BeTrue())
		Expect(verifier.VerifyMFACallCount()).To(Equal(1))
	})

	DescribeTable("logs nothing of the header value",
		func(value string, fail bool) {
			buf := captureLogAt(slog.LevelDebug)
			if fail {
				verifier.VerifyMFAStub = nil
				verifier.VerifyMFAReturns(false, fmt.Errorf("otp check of device %q in user:alice: %w", mfaSerial, errors.New("rados: ret=-5")))
			}
			Expect(serveReq(h, http.MethodGet, "/plain/k", nil, "x-amz-mfa", value).Code).To(Equal(http.StatusOK))
			Expect(logRecords(buf)).NotTo(BeEmpty(), "the request was logged")
			Expect(loggedValues(buf)).NotTo(ContainSubstring(mfaCode))
		},
		Entry("a value that does not split in two", "SERIAL 123456 x", false),
		Entry("a tab between serial and code", "SERIAL\t123456", false),
		Entry("a verified code", "SERIAL 123456", false),
		Entry("a code another device's serial names", "OTHER 123456", false),
		Entry("a check that could not run", "SERIAL 123456", true),
	)
})
