package auth_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	v4 "github.com/aws/aws-sdk-go-v2/aws/signer/v4"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jhoblitt/rgw-go/internal/auth"
	"github.com/jhoblitt/rgw-go/internal/meta"
	"github.com/jhoblitt/rgw-go/internal/op"
	"github.com/jhoblitt/rgw-go/internal/op/opfakes"
	"github.com/jhoblitt/rgw-go/internal/testutil/storeless"
)

func fixedNow() time.Time { return time.Date(2015, 8, 30, 12, 36, 0, 0, time.UTC) }

// anyPayload is put_obj's forms, the only route radosgw lets carry both, so
// a spec about identities never trips the payload whitelist.
const anyPayload = op.PayloadSigned | op.PayloadChunked

// accessKeyOf and secretOf are the credentials user gives id.
func accessKeyOf(id string) string { return "AK" + strings.ToUpper(meta.ParseUserID(id).ID) }
func secretOf(id string) string    { return "secret-" + meta.ParseUserID(id).ID }

// user is a user with one active access key, accessKeyOf(id), whose secret
// is secretOf(id).
func user(id string, mutate func(*meta.UserInfo)) meta.UserInfo {
	info := meta.NewUserInfo()
	info.UserID = meta.ParseUserID(id)
	info.DisplayName = id
	info.AccessKeys = map[string]meta.AccessKey{accessKeyOf(id): {ID: accessKeyOf(id), Secret: secretOf(id), Active: true}}
	if mutate != nil {
		mutate(&info)
	}
	return info
}

// sdkSigner signs as aws-sdk-go-v2's S3 client does: the path escaped once.
func sdkSigner() *v4.Signer {
	return v4.NewSigner(func(o *v4.SignerOptions) { o.DisableURIPathEscaping = true })
}

// signWith signs req with SigV4 header auth at t, the way the SDK's S3 client
// does. Its ContentSHA256Header middleware sends x-amz-content-sha256 before
// SignHTTP runs, which does not add the header itself, so it is set here
// unless the caller set one.
func signWith(ctx context.Context, req *http.Request, accessKey, secret string, t time.Time) *http.Request {
	hash := req.Header.Get("X-Amz-Content-Sha256")
	if hash == "" {
		hash = "UNSIGNED-PAYLOAD"
		req.Header.Set("X-Amz-Content-Sha256", hash)
	}
	creds := aws.Credentials{AccessKeyID: accessKey, SecretAccessKey: secret}
	Expect(sdkSigner().SignHTTP(ctx, creds, req, hash, "s3", "us-east-1", t)).To(Succeed())
	return req
}

// signedAt signs req as the user id at t.
func signedAt(ctx context.Context, req *http.Request, id string, t time.Time) *http.Request {
	return signWith(ctx, req, accessKeyOf(id), secretOf(id), t)
}

// signedAs signs req as the user id at fixedNow.
func signedAs(ctx context.Context, req *http.Request, id string) *http.Request {
	return signedAt(ctx, req, id, fixedNow())
}

func newGet(ctx context.Context, target string) *http.Request {
	return httptest.NewRequestWithContext(ctx, http.MethodGet, target, nil)
}

// captureLog sends slog's default logger to a buffer as JSON until the spec
// ends, through the request-id handler the binary installs. slog.SetDefault
// also points the log package at the new handler, and restoring the old
// default leaves it there, so log's writer and flags are restored too.
func captureLog() *bytes.Buffer {
	var buf bytes.Buffer
	oldLogger, oldWriter, oldFlags := slog.Default(), log.Writer(), log.Flags()
	slog.SetDefault(slog.New(op.NewLogHandler(slog.NewJSONHandler(&buf, nil))))
	DeferCleanup(func() {
		slog.SetDefault(oldLogger)
		log.SetOutput(oldWriter)
		log.SetFlags(oldFlags)
	})
	return &buf
}

// logRecords decodes the JSON lines captureLog collected.
func logRecords(buf *bytes.Buffer) []map[string]any {
	var recs []map[string]any
	for line := range strings.SplitSeq(strings.TrimSpace(buf.String()), "\n") {
		if line == "" {
			continue
		}
		var rec map[string]any
		Expect(json.Unmarshal([]byte(line), &rec)).To(Succeed())
		recs = append(recs, rec)
	}
	return recs
}

var _ = Describe("Verifier identities", func() {
	var cfg auth.Config

	BeforeEach(func() {
		cfg = auth.DefaultConfig()
		cfg.Now = fixedNow
	})

	It("takes the access key id from the lookup, not from the stored key", storeless.Spec, func(ctx SpecContext) {
		rec := &op.UserRecord{Info: user("alice", nil)}
		k := rec.Info.AccessKeys["AKALICE"]
		k.ID = ""
		rec.Info.AccessKeys["AKALICE"] = k
		users := &opfakes.FakeUserStore{}
		users.GetUserByAccessKeyReturns(rec, nil)
		res, err := auth.New(cfg, users, nil).Authenticate(ctx, signedAs(ctx, newGet(ctx, "http://s3.example.com/"), "alice"), anyPayload)
		Expect(err).NotTo(HaveOccurred())
		Expect(res.Identity.AccessKey).To(Equal("AKALICE"))
		Expect(users.GetUserByAccessKeyCallCount()).To(Equal(1))
		_, key := users.GetUserByAccessKeyArgsForCall(0)
		Expect(key).To(Equal("AKALICE"))
	})

	DescribeTable("logs a key lookup's store failure once, under the request's id, with its code and none of the request's credentials", storeless.Spec,
		func(ctx SpecContext, storeErr error, code string) {
			const id = "tx000000000000000000001-0068d7a1b2-4155-z"
			buf := captureLog()
			users := &opfakes.FakeUserStore{}
			users.GetUserByAccessKeyReturns(nil, storeErr)
			req := signedAs(ctx, newGet(ctx, "http://s3.example.com/"), "alice")
			_, err := auth.New(cfg, users, nil).Authenticate(op.WithRequestID(ctx, id), req, anyPayload)
			Expect(err).To(MatchError(op.ErrInvalidAccessKeyID), "LocalEngine::authenticate denies any lookup failure")
			recs := logRecords(buf)
			Expect(recs).To(ConsistOf(SatisfyAll(
				HaveKeyWithValue("level", "ERROR"),
				HaveKeyWithValue("request_id", id),
				HaveKeyWithValue("code", code),
			)))
			_, sig, _ := strings.Cut(req.Header.Get("Authorization"), "Signature=")
			Expect(sig).NotTo(BeEmpty())
			Expect(buf.String()).NotTo(ContainSubstring("AKALICE"), "the access key")
			Expect(buf.String()).NotTo(ContainSubstring(secretOf("alice")), "the secret")
			Expect(buf.String()).NotTo(ContainSubstring(sig), "the signature")
		},
		Entry("a store error naming the key's index object",
			fmt.Errorf("%w: reading users.keys/AKALICE: rados: timed out", op.ErrServiceUnavailable), "ServiceUnavailable"),
		Entry("a bare expired deadline, radosgw's RequestTimeout", context.DeadlineExceeded, "RequestTimeout"),
	)

	It("refuses a key lookup its client's departure cut short as a gone client's, logging no error", storeless.Spec, func(ctx SpecContext) {
		buf := captureLog()
		rctx, cancel := context.WithCancel(ctx)
		defer cancel()
		users := &opfakes.FakeUserStore{}
		users.GetUserByAccessKeyStub = func(ctx context.Context, _ string) (*op.UserRecord, error) {
			cancel() // net/http cancels a request's context once its connection is gone
			return nil, fmt.Errorf("reading users.keys/AKALICE: %w", ctx.Err())
		}
		_, err := auth.New(cfg, users, nil).Authenticate(rctx, signedAs(ctx, newGet(ctx, "http://s3.example.com/"), "alice"), anyPayload)
		Expect(err).To(MatchError(op.ErrInvalidAccessKeyID))
		Expect(err).To(MatchError(context.Canceled), "the protocol handler ends the request instead of answering it")
		Expect(err.Error()).NotTo(ContainSubstring("AKALICE"))
		Expect(logRecords(buf)).To(BeEmpty(), "logged at debug: the store did nothing wrong")
	})

	It("denies an rgwx-uid user that does not load, and logs a failure other than a missing user without the rgwx-uid", storeless.Spec, func(ctx SpecContext) {
		buf := captureLog()
		rec := &op.UserRecord{Info: user("carol", func(u *meta.UserInfo) { u.System = 1 })}
		users := &opfakes.FakeUserStore{}
		users.GetUserByAccessKeyReturns(rec, nil)
		users.GetUserReturns(nil, errors.New("decoding user t1$bob: rados: timed out"))
		verifier := auth.New(cfg, users, nil)
		_, err := verifier.Authenticate(ctx, signedAs(ctx, newGet(ctx, "http://s3.example.com/?rgwx-uid=t1%24bob"), "carol"), anyPayload)
		Expect(err).To(MatchError(op.ErrAccessDenied))
		Expect(err.Error()).NotTo(ContainSubstring("bob"))
		Expect(users.GetUserCallCount()).To(Equal(1))
		_, id := users.GetUserArgsForCall(0)
		Expect(id).To(Equal(meta.UserID{Tenant: "t1", ID: "bob"}))
		recs := logRecords(buf)
		Expect(recs).To(HaveLen(1))
		Expect(recs[0]).To(HaveKeyWithValue("level", "ERROR"))
		Expect(recs[0]).To(HaveKeyWithValue("code", "InternalError"))
		Expect(buf.String()).NotTo(ContainSubstring("bob"))

		buf.Reset()
		users.GetUserReturns(nil, fmt.Errorf("user t1$bob: %w", op.ErrNoSuchUser))
		_, err = verifier.Authenticate(ctx, signedAs(ctx, newGet(ctx, "http://s3.example.com/?rgwx-uid=t1%24bob"), "carol"), anyPayload)
		Expect(err).To(MatchError(op.ErrAccessDenied))
		Expect(err).NotTo(MatchError(op.ErrNoSuchUser), "the store's error stays out of the answer")
		Expect(logRecords(buf)).To(BeEmpty(), "a missing user is not an error to log")
	})
})
