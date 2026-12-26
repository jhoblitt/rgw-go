package auth_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	v4 "github.com/aws/aws-sdk-go-v2/aws/signer/v4"
	. "github.com/onsi/gomega"

	"github.com/jhoblitt/rgw-go/internal/meta"
	"github.com/jhoblitt/rgw-go/internal/op"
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
