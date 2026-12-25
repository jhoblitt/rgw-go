//go:build integration

package s3_test

import (
	"context"
	"encoding/hex"
	"log/slog"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jhoblitt/rgw-go/internal/cls/otp"
	"github.com/jhoblitt/rgw-go/internal/denc"
	"github.com/jhoblitt/rgw-go/internal/meta"
	"github.com/jhoblitt/rgw-go/internal/op"
	"github.com/jhoblitt/rgw-go/internal/radosclient"
	"github.com/jhoblitt/rgw-go/internal/s3"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephlink"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephsite"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephtap"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephtest"
	"github.com/jhoblitt/rgw-go/internal/testutil/otptest"
)

// mfaSerial is the device that addDevice gives a user. In the text of a header
// that mfaDevice.fill takes, CODE is its current code and WRONG one that it
// does not take.
const (
	mfaSerial = "SERIAL"
	mfaCode   = "CODE"
	mfaWrong  = "WRONG"
)

// mfaDevice holds two codes of a user's TOTP device.
type mfaDevice struct{ code, wrong string }

// addDevice stores the device mfaSerial for user, as radosgw-admin mfa create
// does. The class keeps a check for one step, so the step is the longest that
// rgw-go takes, and a slow cluster does not lose it. The window takes the code
// when the step turns before the check.
func addDevice(s *cephsite.Store, user *meta.UserInfo) mfaDevice {
	GinkgoHelper()
	secret := []byte("12345678901234567890")
	dev := otp.OTPInfo{
		Type: otp.TypeTOTP, ID: mfaSerial, Seed: hex.EncodeToString(secret), SeedType: otp.SeedHex,
		StepSize: op.MaxOTPStepSize, Window: 1,
	}
	pool, ns, oid := otpObject(s, user)
	s.Site.Apply(pool, ns, oid, func(w *radosclient.WriteOp, r denc.Release) {
		otp.Set(w, []otp.OTPInfo{dev}, r)
	})
	user.MFAIDs = []string{mfaSerial}

	step := uint64(time.Now().Unix()) / op.MaxOTPStepSize //nolint:gosec // the time is past 1970
	var near []string
	for c := step - 1; c <= step+2; c++ { // what the window takes in this step and the next
		near = append(near, otptest.HOTP(secret, c, 6))
	}
	wrong := 654321
	for slices.Contains(near, strconv.Itoa(wrong)) {
		wrong++
	}
	return mfaDevice{code: otptest.HOTP(secret, step, 6), wrong: strconv.Itoa(wrong)}
}

// fill is text with the device's codes in place of CODE and WRONG.
func (d mfaDevice) fill(text string) string {
	return strings.NewReplacer(mfaCode, d.code, mfaWrong, d.wrong).Replace(text)
}

// mfaChecks hands each check on to the store and records what it was asked.
type mfaChecks struct {
	op.MFAVerifier
	asked []mfaCheck
}

type mfaCheck struct {
	user        *meta.UserInfo
	serial, pin string
}

func (c *mfaChecks) VerifyMFA(ctx context.Context, user *meta.UserInfo, serial, pin string) (bool, error) {
	c.asked = append(c.asked, mfaCheck{user: user, serial: serial, pin: pin})
	return c.MFAVerifier.VerifyMFA(ctx, user, serial, pin)
}

// otpObject is the place of user's devices.
func otpObject(s *cephsite.Store, user *meta.UserInfo) (pool, ns, oid string) {
	p := s.ZoneParams().OTPPool
	return p.Name, p.NS, otp.OTPObject(user.UserID)
}

var _ = Describe("PostAuthInit's x-amz-mfa", cephtest.CheckCluster, func() {
	var (
		store    *cephsite.Store
		alice    *meta.UserInfo
		device   mfaDevice
		verifier *mfaChecks
	)
	BeforeEach(func(ctx SpecContext) {
		store = newStore(ctx, storeConfig{Release: cephlink.Release()})
		alice = &meta.UserInfo{UserID: meta.UserID{ID: "alice"}}
		device = addDevice(store, alice)
		verifier = &mfaChecks{MFAVerifier: store}
	})
	// initWith runs PostAuthInit on a GET of /plain/k as alice carrying
	// values, with the device's codes, and returns the request.
	initWith := func(ctx context.Context, values ...string) *op.Request {
		GinkgoHelper()
		values = slices.Clone(values)
		for i, v := range values {
			values[i] = device.fill(v)
		}
		p := mfaParsed(ctx, "/plain/k", alice, verifier, values...)
		Expect(s3.PostAuthInit(ctx, p)).To(Succeed(), "nothing about MFA fails the request")
		return p.Req
	}
	expectChecked := func(serial, pin string) {
		GinkgoHelper()
		Expect(verifier.asked).To(HaveLen(1), "one check a request")
		asked := verifier.asked[0]
		Expect(asked.user).To(BeIdenticalTo(alice), "the requester's user record")
		Expect([]string{asked.serial, asked.pin}).To(Equal([]string{serial, device.fill(pin)}))
	}

	It("checks no code for a request without the header", func(ctx SpecContext) {
		r := initWith(ctx)
		Expect(r.MFAVerified).To(BeFalse())
		Expect(r.MFAPresent).To(BeFalse())
		Expect(verifier.asked).To(BeEmpty())
	})

	DescribeTable("notes a header that is present, whether or not its code verifies",
		func(ctx SpecContext, value string, verified bool) {
			r := initWith(ctx, value)
			Expect(r.MFAPresent).To(BeTrue(), "%q", value)
			Expect(r.MFAVerified).To(Equal(verified), "%q", value)
		},
		Entry("the device's current code", "SERIAL CODE", true),
		Entry("another code", "SERIAL WRONG", false),
		Entry("a value that does not split in two", "SERIAL", false),
		Entry("an empty value", "", false),
	)
	It("notes the header for an identity granted on its key's id alone, whose code it checks not", func(ctx SpecContext) {
		p := mfaParsed(ctx, "/plain/k", alice, verifier, device.fill("SERIAL CODE"))
		p.Req.Identity.Unverified = true
		Expect(s3.PostAuthInit(ctx, p)).To(Succeed())
		Expect(p.Req.MFAPresent).To(BeTrue())
		Expect(p.Req.MFAVerified).To(BeFalse())
	})
	DescribeTable("hands the verifier the two fields a split at spaces gives, as get_str_vec splits it, and takes its verdict",
		func(ctx SpecContext, value, serial, pin string, want bool) {
			Expect(initWith(ctx, value).MFAVerified).To(Equal(want))
			expectChecked(serial, pin)
		},
		Entry("the device's current code", "SERIAL CODE", mfaSerial, mfaCode, true),
		Entry("doubled spaces between them, which for_each_substr skips as a run", "SERIAL  CODE", mfaSerial, mfaCode, true),
		Entry("leading and trailing spaces, which it skips too", " SERIAL CODE ", mfaSerial, mfaCode, true),
		Entry("another code", "SERIAL WRONG", mfaSerial, mfaWrong, false),
		Entry("a serial the user has no device for", "OTHER CODE", "OTHER", mfaCode, false),
		Entry("a tab after the code, which is part of the code", "SERIAL CODE\t", mfaSerial, mfaCode+"\t", false),
		Entry("a NUL in the code, handed on whole for the verifier to refuse where radosgw's C string would end at it",
			"SERIAL CODE\x00junk", mfaSerial, mfaCode+"\x00junk", false),
	)

	DescribeTable("checks no code for a value that does not split in two, as verify_mfa answers EINVAL before mfa_ids and check_mfa",
		func(ctx SpecContext, value string) {
			Expect(initWith(ctx, value).MFAVerified).To(BeFalse())
			Expect(verifier.asked).To(BeEmpty(), "a code handed on as a pin would count toward the device's checks")
		},
		Entry("one field", "SERIALCODE"),
		Entry("three fields", "SERIAL CODE x"),
		Entry("a code a space splits", "SERIAL 123 456"),
		Entry("a tab between serial and code, which only a space separates", "SERIAL\tCODE"),
		Entry("a no-break space between them, which only a space separates", "SERIAL\u00a0CODE"),
		Entry("an empty value", ""),
		Entry("spaces alone", "   "),
	)

	DescribeTable("reads the last of a repeated header, the one radosgw's env keeps",
		func(ctx SpecContext, values []string, checks int, want bool) {
			Expect(initWith(ctx, values...).MFAVerified).To(Equal(want))
			Expect(verifier.asked).To(HaveLen(checks))
		},
		Entry("a good value last", []string{"SERIAL", "SERIAL CODE"}, 1, true),
		Entry("a malformed value last", []string{"SERIAL CODE", "SERIAL"}, 0, false),
	)

	DescribeTable("logs a check that could not run and carries on unverified",
		func(ctx SpecContext) {
			buf := captureLogAt(slog.LevelDebug)
			pool, ns, oid := otpObject(store, alice)
			store.Site.FailNextRead(pool, ns, oid, syscall.EIO)
			Expect(initWith(ctx, "SERIAL CODE").MFAVerified).To(BeFalse())
			recs := logRecords(buf)
			Expect(recs).To(ContainElement(SatisfyAll(
				HaveKeyWithValue("level", "WARN"),
				HaveKeyWithValue("error", ContainSubstring("input/output error")),
			)), buf.String())
			Expect(loggedValues(buf)).NotTo(ContainSubstring(device.code))
		},
		Entry("a false verdict"),
	)

	It("logs a check that ended with its request at debug, not warn: a client that goes away ends it", func(ctx SpecContext) {
		buf := captureLogAt(slog.LevelDebug)
		gone, cancel := context.WithCancel(ctx)
		defer cancel()
		pool, ns, oid := otpObject(store, alice)
		gate := store.Site.On(cephtap.Reads, store.Site.At(pool, ns, oid)).MayNotLand().Hold()
		p := mfaParsed(gone, "/plain/k", alice, verifier, device.fill("SERIAL CODE"))
		done := make(chan error, 1)
		go func() { done <- s3.PostAuthInit(gone, p) }()
		gate.Next(ctx)
		cancel()
		Eventually(ctx, done).Should(Receive(BeNil()))
		Expect(p.Req.MFAVerified).To(BeFalse())
		Expect(logRecords(buf)).To(ConsistOf(SatisfyAll(
			HaveKeyWithValue("level", "DEBUG"),
			HaveKeyWithValue("error", ContainSubstring("context canceled")),
		)), buf.String())
	})

	It("checks no code for an identity granted on its key's id alone, which proves nothing of the key's user", func(ctx SpecContext) {
		p := mfaParsed(ctx, "/plain/k", alice, verifier, device.fill("SERIAL CODE"))
		p.Req.Identity.Unverified = true
		Expect(s3.PostAuthInit(ctx, p)).To(Succeed())
		Expect(p.Req.MFAVerified).To(BeFalse())
		Expect(verifier.asked).To(BeEmpty(), "the check would record a try on the user's device")
	})

	It("checks no code for a request whose names it refuses, as postauth_init returns before the header", func(ctx SpecContext) {
		p := mfaParsed(ctx, "/t-1:plain/k", alice, verifier, device.fill("SERIAL CODE"))
		Expect(s3.PostAuthInit(ctx, p)).To(MatchError(op.ErrInvalidTenantName))
		Expect(verifier.asked).To(BeEmpty())
	})
})

var _ = Describe("the handler's x-amz-mfa", cephtest.CheckCluster, func() {
	var (
		store    *cephsite.Store
		alice    *op.UserRecord
		device   mfaDevice
		verifier *mfaChecks
		h        *s3.Handler
		seen     *op.Request
	)
	BeforeEach(func(ctx SpecContext) {
		store = newStore(ctx, storeConfig{Release: cephlink.Release()})
		alice = store.AddUser(meta.UserInfo{UserID: meta.UserID{ID: "alice"}, OpMask: op.OpTypeAll})
		device = addDevice(store, &alice.Info)
		verifier = &mfaChecks{MFAVerifier: store}
		env := testEnv(store)
		env.MFA = verifier
		h = s3.NewHandler(env, authAs(alice), testConfig(s3.Config{}))
		seen = nil
		h.Register("get_obj", ok(&seen))
	})

	It("checks the code once for a request whose op needs no MFA, and gives the op the verdict", func() {
		rec := serveReq(h, http.MethodGet, "/plain/k", nil, "x-amz-mfa", device.fill("SERIAL CODE"))
		Expect(rec.Code).To(Equal(http.StatusOK), rec.Body.String())
		Expect(seen.MFAVerified).To(BeTrue())
		Expect(verifier.asked).To(HaveLen(1))
	})

	It("gives the op no verdict for a code the device took before", func() {
		for _, first := range []bool{true, false} {
			rec := serveReq(h, http.MethodGet, "/plain/k", nil, "x-amz-mfa", device.fill("SERIAL CODE"))
			Expect(rec.Code).To(Equal(http.StatusOK), rec.Body.String())
			Expect(seen.MFAVerified).To(Equal(first))
		}
	})

	DescribeTable("logs nothing of the header value",
		func(value string, fail bool) {
			buf := captureLogAt(slog.LevelDebug)
			if fail {
				pool, ns, oid := otpObject(store, &alice.Info)
				store.Site.FailNextRead(pool, ns, oid, syscall.EIO)
			}
			Expect(serveReq(h, http.MethodGet, "/plain/k", nil, "x-amz-mfa", device.fill(value)).Code).To(Equal(http.StatusOK))
			Expect(logRecords(buf)).NotTo(BeEmpty(), "the request was logged")
			Expect(loggedValues(buf)).NotTo(ContainSubstring(device.code))
		},
		Entry("a value that does not split in two", "SERIAL CODE x", false),
		Entry("a tab between serial and code", "SERIAL\tCODE", false),
		Entry("a verified code", "SERIAL CODE", false),
		Entry("a code another device's serial names", "OTHER CODE", false),
		Entry("a check that could not run", "SERIAL CODE", true),
	)
})
