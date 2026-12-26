package auth

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/jhoblitt/rgw-go/internal/meta"
	"github.com/jhoblitt/rgw-go/internal/op"
	"github.com/jhoblitt/rgw-go/internal/rgwtext"
)

// CredentialStore is the part of op.UserStore the verifier reads: the key
// index (LocalEngine::authenticate) and the user a system request names in
// rgwx-uid (SysReqApplier). op.UserStore satisfies it.
type CredentialStore interface {
	GetUser(ctx context.Context, id meta.UserID) (*op.UserRecord, error)
	GetUserByAccessKey(ctx context.Context, key string) (*op.UserRecord, error)
}

// Verifier implements s3.Authenticator: radosgw's s3_main strategy with the
// anonymous and local engines (Keystone, LDAP and STS are excluded).
type Verifier struct {
	cfg      Config
	creds    CredentialStore
	accounts op.AccountStore
	now      func() time.Time
}

// New builds a verifier. accounts may be nil: an account user is then denied,
// as radosgw denies one whose account does not load
// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/rgw_rest_s3.cc#L6343-L6345 at v19.2.6,
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_rest_s3.cc#L6914-L6916 at v20.2.4).
func New(cfg Config, creds CredentialStore, accounts op.AccountStore) *Verifier {
	now := cfg.Now
	if now == nil {
		now = time.Now
	}
	return &Verifier{cfg: cfg, creds: creds, accounts: accounts, now: now}
}

// Authenticate resolves req to an identity or an op.Error, in the order of
// RGW_Auth_S3::authorize, the anonymous engine, get_auth_data and the local
// engine, which grants a CORS preflight (isPreflight) whose key resolves
// without comparing its signature. payloads is the dispatched route's forms:
// a signed payload in a form outside them is ErrNotImplemented, answered
// before the access key is looked up, where get_auth_data_v4 throws it. A
// request with an Authorization header whose query holds a presigned URL's
// parameters is ErrInvalidArgument, a refusal radosgw does not make
// (presignedForm). A SigV2 request that has authenticated is then refused if
// a sub-resource value spells a later one (packedSubresourceV2), and a
// presigned one if its Expires holds a line break (expiresLineBreak) or its
// signed meta does not make one set across its headers and its query
// (queryMetaV2), rgw-go refusals radosgw does not make; the query's part of
// that set is the result's QueryMeta. A signed result names its Route, which
// says what of the query the signature covers; a preflight's names the route
// of a signature nothing compared, so nothing of a preflight is signed. Every
// result carries ContentLength; a Body is the payload's verifying reader,
// which reports the payload's verdict on the Read that ends it.
func (v *Verifier) Authenticate(ctx context.Context, req *http.Request, payloads op.PayloadForms) (*op.AuthResult, error) {
	// Without Keystone and LDAP, rgw_s3_auth_use_rados off leaves radosgw no
	// backend, and it denies every request, anonymous ones included
	// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/rgw_rest_s3.cc#L5119-L5125 at v19.2.6,
	// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_rest_s3.cc#L5679-L5685 at v20.2.4).
	if !v.cfg.UseRados {
		return nil, fmt.Errorf("%w: no authentication backend enabled", op.ErrAccessDenied)
	}
	rv := newRequestView(req)
	ver, rt := discoverFlavour(rv)
	// S3AnonymousEngine::is_applicable
	// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/rgw_rest_s3.cc#L6614-L6628 at v19.2.6,
	// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_rest_s3.cc#L7222-L7236 at v20.2.4).
	if ver == versionUnknown && (rt == routeQuery || req.Method == http.MethodOptions) {
		return &op.AuthResult{
			Identity: op.Anonymous(), ContentLength: req.ContentLength, PayloadSHA256: unsignedPayload, Route: op.RouteAnonymous,
		}, nil
	}
	// get_auth_data on ceph main refuses a presigned request before it reads
	// one
	// (https://github.com/ceph/ceph/blob/e5628856b9babe004dff7892bf60f6915fee0174/src/rgw/rgw_rest_s3.cc#L6659-L6665 at e5628856b9b),
	// and Strategy::apply gives the refusal its message
	// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/rgw_auth.cc#L505-L509 at v19.2.6,
	// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_auth.cc#L520-L524 at v20.2.4).
	if v.cfg.DisablePresignedURLs && presignedForm(rv, rt) {
		return nil, op.ErrAccessDenied.WithMessage("Presigned URLs are disabled by admin")
	}
	if rt == routeHeaders && presignedForm(rv, rt) {
		return nil, op.ErrInvalidArgument.WithMessage(oneAuthMechanism)
	}
	d, err := v.parseAuthData(rv, ver, rt, payloads)
	if err != nil {
		return nil, err
	}
	// AWSEngine::authenticate
	// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/rgw_rest_s3.cc#L6179-L6180 at v19.2.6,
	// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_rest_s3.cc#L6750-L6751 at v20.2.4).
	if d.accessKey == "" || d.signature == "" {
		return nil, fmt.Errorf("%w: missing access key or signature", op.ErrInvalidArgument)
	}
	rec, key, account, err := v.lookup(ctx, d.accessKey)
	if err != nil {
		return nil, err
	}
	// LocalEngine::authenticate grants a preflight here without comparing
	// its signature
	// (https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_rest_s3.cc#L6395-L6401 at v19.2.7,
	// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_rest_s3.cc#L6925-L6931 at v20.2.4):
	// it looks the key up for the tenant a tenanted user's bucket is under,
	// and a browser's preflight for a presigned URL cannot carry every header
	// that URL signs (ceph commit fe15b52edb5). The identity is then the key's
	// user on the key's id alone, so it is marked Unverified: nothing the
	// request causes may be charged to that user, a rate limit's charge
	// included (docs/ceph-upstream-bugs.md).
	if !isPreflight(rv) {
		var match bool
		if match, err = d.verify(key.Secret); err != nil {
			return nil, err
		}
		if !match {
			return nil, op.ErrSignatureDoesNotMatch
		}
	}
	// A system user's rgwx-uid is taken only where the signature covers it,
	// in SigV4's canonical query; radosgw takes it on every route
	// (docs/differences.md). A preflight's would have its answer say whether
	// the user or account it names loads, and so that the key is a system
	// user's, to anyone holding the key's id. SigV2 signs no rgwx- parameter
	// (signedSubresourcesV2, qsMetaV2), so a SigV2 one would let whoever
	// holds a system user's presigned URL, or resends its header-signed
	// request, choose the owner.
	idView := rv
	if isPreflight(rv) || ver == versionV2 {
		noSys := *rv
		noSys.sysParams = map[string]string{}
		idView = &noSys
	}
	id, err := v.identity(ctx, idView, rec, d.accessKey, key, account)
	if err != nil {
		return nil, err
	}
	id.Unverified = isPreflight(rv)
	var queryMeta map[string]string
	if ver == versionV2 {
		if refused := packedSubresourceV2(rv); refused != nil {
			return nil, fmt.Errorf("%w: %w", op.ErrAccessDenied, refused)
		}
		if d.presigned {
			if refused := expiresLineBreak(rv); refused != nil {
				return nil, fmt.Errorf("%w: %w", op.ErrAccessDenied, refused)
			}
			// The handlers read the query's part of the set once
			// s3.ApplyAuth has folded it into the headers. An engine that
			// reads a presigned request's session token, an STS engine
			// among them, must take it from the set as well, never from
			// the query or the headers alone (docs/differences.md). Such an
			// engine must also set its result's Route, which an unset one
			// leaves RouteUnknown, reading nothing of the query a signature
			// may leave out.
			qm, refused := queryMetaV2(rv)
			if refused != nil {
				return nil, fmt.Errorf("%w: %w", op.ErrAccessDenied, refused)
			}
			queryMeta = qm
		}
	}
	res := &op.AuthResult{
		Identity: id, ContentLength: req.ContentLength, PayloadSHA256: unsignedPayload, QueryMeta: queryMeta,
		Route: authRoute(ver, d.presigned),
	}
	if d.v4 != nil {
		res.PayloadSHA256 = d.payloadHash
		if rt == routeQuery {
			res.SignedAt = new(d.v4.signedAt)
		}
		// The completer's modify_request_state runs once the strategy has
		// granted
		// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/rgw_auth.cc#L526-L528 at v19.2.6,
		// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_auth.cc#L541-L543 at v20.2.4),
		// so a missing x-amz-decoded-content-length is reported after the
		// signature has verified.
		if res.Body, res.ContentLength, res.Trailers, err = d.completer(rv, key.Secret); err != nil {
			return nil, err
		}
		if d.payload.kind == payloadSingle {
			res.BodySHA256 = &d.payloadHash
		}
	}
	return res, nil
}

// oneAuthMechanism is Amazon S3's message for a request that carries a
// presigned URL's parameters and an Authorization header
// (https://github.com/JetBrains/teamcity-s3-artifact-storage-plugin/blob/ce2547d37ee5698b946285511fbe87463941fa46/README.md?plain=1#L66-L69).
const oneAuthMechanism = "Only one auth mechanism allowed; only the X-Amz-Algorithm query parameter, " +
	"Signature query string parameter or the Authorization header should be specified"

// presignParams are the query parameters that make a SigV4 presigned URL.
var presignParams = [...]string{
	"x-amz-algorithm", "x-amz-credential", "x-amz-date", "x-amz-expires", "x-amz-signedheaders", "x-amz-signature",
}

// presignedForm reports whether the request is a presigned URL's: its
// signature is in the query, or its query holds one of presignParams, in any
// letter case and whatever the value. The second is a SigV4 URL whose
// signature its holder moved to an Authorization header. The string to sign is
// the same there, and nothing on that route reads X-Amz-Expires or says that
// the request was presigned, so Authenticate refuses it (docs/differences.md,
// "A request that carries a presigned URL's parameters is not authenticated by
// its Authorization header"). The names are those the signature covers, so a
// moved signature that verifies has them however the query spells them, and
// beside them those the arguments are read by. SigV2's cannot move: its string to sign holds
// Expires where a header-signed one holds a date, and no number of seconds is
// a date (v2RequestTime).
func presignedForm(rv *requestView, rt route) bool {
	if rt == routeQuery {
		return true
	}
	for p := range signedQueryV4(rv.rawQuery) {
		if isPresignParam(p.key) {
			return true
		}
	}
	for name := range rv.params {
		if isPresignParam(name) {
			return true
		}
	}
	return false
}

func isPresignParam(name string) bool {
	return slices.ContainsFunc(presignParams[:], func(p string) bool { return rgwtext.EqualFold(p, name) })
}

// authRoute is the route a signed request of version ver authenticated on.
func authRoute(ver version, presigned bool) op.AuthRoute {
	switch {
	case ver == versionV2 && presigned:
		return op.RouteSigV2Query
	case ver == versionV2:
		return op.RouteSigV2Header
	case presigned:
		return op.RouteSigV4Query
	default:
		return op.RouteSigV4Header
	}
}

// corsMethods are the methods get_cors_method_flags names, matched as strcmp
// matches them
// (https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_cors.h#L137-L147 at v19.2.7
// and v20.2.4).
var corsMethods = []string{http.MethodGet, http.MethodPost, http.MethodPut, http.MethodDelete, http.MethodHead}

// isPreflight reports whether radosgw types the request as the CORS
// preflight. Its bucket and object handlers' op_options serve every OPTIONS
// request with RGWOptionsCORS_ObjStore_S3
// (https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_rest_s3.cc#L4823-L4826
// and
// https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_rest_s3.cc#L4908-L4911 at v19.2.7,
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_rest_s3.cc#L5348-L5351
// and
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_rest_s3.cc#L5438-L5441 at v20.2.4).
// The signature skip that hangs on it is safe only while every caller of
// Authenticate runs nothing but the preflight on an OPTIONS request, and
// refuses one it has no preflight for before it authenticates, as
// internal/s3 and internal/admin do. The identity it grants is marked
// Unverified, which op.RefuseUnverified refuses everywhere but the
// preflight, so a stray dispatch row fails closed.
func isPreflight(rv *requestView) bool { return rv.req.Method == http.MethodOptions }

// canonicalMethod is get_canonical_method (get_v4_canonical_method at
// v19.2.7,
// https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_auth_s3.cc#L705-L732 at v19.2.7,
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_auth_s3.cc#L1749-L1776 at v20.2.4):
// the method a signature is over, which for a preflight is the method it
// asks for, its Access-Control-Request-Method. A preflight that asks for
// none, or for one that is not a CORS method, is EINVAL.
func canonicalMethod(rv *requestView) (string, error) {
	if !isPreflight(rv) {
		return rv.req.Method, nil
	}
	m, ok := rv.header("access-control-request-method")
	if !ok {
		return "", fmt.Errorf("%w: preflight without access-control-request-method", op.ErrInvalidArgument)
	}
	if !slices.Contains(corsMethods, m) {
		return "", fmt.Errorf("%w: access-control-request-method names no cors method", op.ErrInvalidArgument)
	}
	return m, nil
}

// parseAuthData is get_auth_data's choice of abstractor
// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/rgw_rest_s3.cc#L5612-L5619 at v19.2.6,
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_rest_s3.cc#L6168-L6175 at v20.2.4),
// an Authorization header of another scheme being EINVAL, and
// get_auth_data_v4's last step, the refusal of a payload form the op does not
// take. A SigV2 request has no payload form.
func (v *Verifier) parseAuthData(rv *requestView, ver version, rt route, payloads op.PayloadForms) (*authData, error) {
	var (
		d   *authData
		err error
	)
	switch ver {
	case versionV4:
		d, err = authDataV4(rv, rt == routeQuery, &v.cfg, v.now())
	case versionV2:
		d, err = authDataV2(rv, &v.cfg, v.now())
	default:
		return nil, fmt.Errorf("%w: unknown authorization scheme", op.ErrInvalidArgument)
	}
	if err != nil {
		return nil, err
	}
	if err := d.payload.acceptedBy(payloads); err != nil {
		return nil, err
	}
	return d, nil
}

// lookup is LocalEngine::authenticate up to the signature compare
// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/rgw_rest_s3.cc#L6325-L6352 at v19.2.6,
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_rest_s3.cc#L6896-L6923 at v20.2.4):
// the user the key index names, the key in that user's record, and the
// account of an account user. Any lookup failure is ERR_INVALID_ACCESS_KEY.
// radosgw indexes only active keys, so an inactive one fails the lookup;
// rgw-go checks the flag after it, which keeps the answer whatever a store
// indexes. Stored identity policies are decoded at authorization, not here.
// Neither its errors nor its log name the access key, which is the request's.
// A key holding a NUL fails without a lookup, as go-ceph would hand librados
// the key's index object name as a C string that ends at the NUL; radosgw
// looks the whole key up and finds none (docs/differences.md).
func (v *Verifier) lookup(ctx context.Context, accessKey string) (*op.UserRecord, meta.AccessKey, *meta.AccountInfo, error) {
	if strings.IndexByte(accessKey, 0) >= 0 {
		return nil, meta.AccessKey{}, nil, fmt.Errorf("%w: the request's access key holds a NUL byte", op.ErrInvalidAccessKeyID)
	}
	rec, err := v.creds.GetUserByAccessKey(ctx, accessKey)
	if err != nil {
		if !errors.Is(err, op.ErrNoSuchUser) {
			slog.Log(ctx, lookupLevel(ctx, err), "access key lookup failed", slog.String("code", op.ErrorCode(err)))
		}
		return nil, meta.AccessKey{}, nil, refusal(ctx, err, fmt.Errorf("%w: the request's access key does not load", op.ErrInvalidAccessKeyID))
	}
	key, ok := rec.Info.AccessKeys[accessKey]
	if !ok {
		return nil, meta.AccessKey{}, nil, fmt.Errorf("%w: the request's access key is not in its user's record", op.ErrAccessDenied)
	}
	if !key.Active {
		return nil, meta.AccessKey{}, nil, fmt.Errorf("%w: the request's access key is inactive", op.ErrInvalidAccessKeyID)
	}
	var account *meta.AccountInfo
	if rec.Info.AccountID != "" {
		if account, err = v.loadAccount(ctx, rec.Info.AccountID); err != nil {
			slog.Log(ctx, lookupLevel(ctx, err), "account lookup failed",
				slog.String("account_id", rec.Info.AccountID), slog.Any("error", err))
			return nil, meta.AccessKey{}, nil, refusal(ctx, err,
				fmt.Errorf("%w: the account of user %s does not load", op.ErrAccessDenied, rec.Info.UserID))
		}
	}
	return rec, key, account, nil
}

var errNoAccountStore = errors.New("no account store")

// loadAccount loads account id. A failure, a missing account store
// included, is the caller's to log and to answer with ErrAccessDenied
// (load_account_and_policies,
// https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/rgw_auth.cc#L143-L155 at v19.2.6
// and v20.2.4), as only the caller knows whether id is the request's
// rgwx-uid.
func (v *Verifier) loadAccount(ctx context.Context, id string) (*meta.AccountInfo, error) {
	if v.accounts == nil {
		return nil, errNoAccountStore
	}
	rec, err := v.accounts.GetAccount(ctx, id)
	if err != nil {
		return nil, err
	}
	return &rec.Info, nil
}

// lookupLevel is the level a failed lookup behind a refusal is logged at:
// debug when the client went away (op.ClientGone), as the store did nothing
// wrong, and error otherwise.
func lookupLevel(ctx context.Context, err error) slog.Level {
	if op.ClientGone(ctx, err) {
		return slog.LevelDebug
	}
	return slog.LevelError
}

// refusal is refused, wrapping the cancellation as well when cause ended a
// request whose client went away, so the protocol handler ends that request
// instead of answering it. Nothing of cause is kept.
func refusal(ctx context.Context, cause, refused error) error {
	if op.ClientGone(ctx, cause) {
		return fmt.Errorf("%w: %w", refused, context.Canceled)
	}
	return refused
}
