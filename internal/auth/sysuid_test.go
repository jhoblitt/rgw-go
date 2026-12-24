package auth_test

import (
	"context"
	"crypto/hmac"
	"crypto/sha1" //nolint:gosec // SigV2 signs with HMAC-SHA1
	"encoding/base64"
	"net/http"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jhoblitt/rgw-go/internal/auth"
	"github.com/jhoblitt/rgw-go/internal/meta"
	"github.com/jhoblitt/rgw-go/internal/op"
	"github.com/jhoblitt/rgw-go/internal/op/opfakes"
	"github.com/jhoblitt/rgw-go/internal/testutil/storeless"
)

// headerV2Get is a GET of target signed by id in its SigV2 Authorization
// header at v2Date, over the string to sign sts.
func headerV2Get(ctx context.Context, target, id, sts string) *http.Request {
	h := hmac.New(sha1.New, []byte(secretOf(id)))
	h.Write([]byte(sts))
	req := newGet(ctx, target)
	req.Header.Set("Date", v2Date)
	req.Header.Set("Authorization", "AWS "+accessKeyOf(id)+":"+base64.StdEncoding.EncodeToString(h.Sum(nil)))
	return req
}

var _ = Describe("A system user's rgwx-uid", func() {
	// sigV2 are carol's SigV2 requests of the query rgwx-uid=uid, which
	// neither route signs: the string to sign holds no rgwx- parameter.
	sigV2 := func(ctx context.Context, uid string) map[string]*http.Request {
		return map[string]*http.Request{
			"header-signed": headerV2Get(ctx, "http://s3.example.com/?rgwx-uid="+uid, "carol", "GET\n\n\n"+v2Date+"\n/"),
			"presigned": presignedV2(ctx, http.MethodGet, "/", "rgwx-uid="+uid, nil,
				accessKeyOf("carol"), secretOf("carol"), v2Expires, "GET\n\n\n"+v2Expires+"\n/"),
		}
	}

	It("is never looked up on a SigV2 request, so one naming no one is no refusal", storeless.Spec, func(ctx SpecContext) {
		rec := &op.UserRecord{Info: user("carol", func(u *meta.UserInfo) { u.System = 1 })}
		users := &opfakes.FakeUserStore{}
		users.GetUserByAccessKeyReturns(rec, nil)
		users.GetUserReturns(nil, op.ErrNoSuchUser)
		accounts := &opfakes.FakeAccountStore{}
		accounts.GetAccountReturns(nil, op.ErrNoSuchEntity)
		verifier := auth.New(auth.Config{UseRados: true, Now: fixedNow}, users, accounts)
		for _, uid := range []string{"nobody", "RGW99999999999999999"} {
			for route, req := range sigV2(ctx, uid) {
				_, err := verifier.Authenticate(ctx, req, anyPayload)
				Expect(err).NotTo(HaveOccurred(), "%s rgwx-uid=%s", route, uid)
			}
		}
		Expect(users.GetUserCallCount()).To(BeZero(), "the rgwx-uid user")
		Expect(accounts.GetAccountCallCount()).To(BeZero(), "the rgwx-uid account")
	})
})
