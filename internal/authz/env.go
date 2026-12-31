package authz

import (
	"cmp"
	"crypto/tls"
	"maps"
	"net"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/jhoblitt/rgw-go/internal/acl"
	"github.com/jhoblitt/rgw-go/internal/denc"
	"github.com/jhoblitt/rgw-go/internal/iso8601"
	"github.com/jhoblitt/rgw-go/internal/meta"
	"github.com/jhoblitt/rgw-go/internal/op"
	"github.com/jhoblitt/rgw-go/internal/policy"
	"github.com/jhoblitt/rgw-go/internal/rgwtext"
	"github.com/jhoblitt/rgw-go/internal/tags"
)

// envPair is one key and value radosgw emplaces in a request's environment.
type envPair struct{ key, value string }

// BuildEnv is the IAM environment radosgw evaluates action a with:
// rgw_build_iam_environment's keys
// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/rgw_op.cc#L848-L910 at v19.2.6,
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_op.cc#L884-L946 at v20.2.4),
// then the keys the op for a adds in its verify_permission. Tag keys are not
// among them; the evaluator adds those where the op does. Last come keys
// radosgw does not add: those of the ACL and the tags a CopyObject or a
// CreateMultipartUpload sets (writeKeys), then the object-lock keys of the
// lock the request sets (lockKeys). Beside them, and read by a Deny, it
// holds the values Amazon S3's request context gives the keys radosgw leaves
// out or sets otherwise (amazonKeys); an Allow reads the ones for who asks too,
// on an anonymous request (markAnonymous).
//
// radosgw's environment is an unordered_multimap, and on Tentacle which of a
// key's values a typed condition reads depends on how many pairs the
// environment held when each was added (policy.Env), so the keys are added in
// radosgw's order, and the keys it lacks after all of its own.
func BuildEnv(cfg Config, r *op.Request, a policy.Action) policy.Env {
	return buildEnv(cfg, r, a, envTags{}, requestVersion(r))
}

// envTags are what add a check's tag keys to its environment, nil for none.
type envTags struct {
	add func(*policy.Env)
	// addForDeny adds those of a second environment, on which a Deny is judged
	// beside the first (policy.Env.SetOtherForDeny). It may differ from add in
	// the s3:ResourceTag keys alone.
	addForDeny func(*policy.Env)
}

// buildEnv is BuildEnv for a check on version v, with the tag keys ts adds
// where the op for a adds them: before its own keys for
// CopyObject's destination check and the two multipart ops that check
// s3:PutObject, after them for every other op. The s3:PutObject check of an
// UploadPart or an UploadPartCopy holds no s3:x-amz-acl, which radosgw adds
// to it empty: a part sets no ACL, so it is judged as its upload's completion
// is (docs/differences.md, "UploadPart and UploadPartCopy take no ACL
// header").
func buildEnv(cfg Config, r *op.Request, a policy.Action, ts envTags, v objectVersion) policy.Env {
	env := baseEnvFor(cfg, r, a, v)
	keys, tagsFirst := opKeys(cfg, r, a)
	added := append(writeKeys(r, a), lockKeys(cfg, r, a)...)
	if r.Tags != nil && r.Tags.Unknown && holdsRequestTags(a) {
		env.SetForDenyUnknownUnder(anyRequestTagKey)
	}
	for _, p := range slices.Concat(keys, added) {
		if key, ok := strings.CutPrefix(p.key, requestObjectTagPrefix); ok {
			added = append(added, envPair{policy.RequestObjectTagKeys, key})
		}
	}
	fill := func(env *policy.Env, addTags func(*policy.Env)) {
		if tagsFirst && addTags != nil {
			addTags(env)
		}
		for _, p := range keys {
			env.Add(p.key, p.value)
		}
		if !tagsFirst && addTags != nil {
			addTags(env)
		}
		if a == policy.S3PutObject && isUploadPart(r) {
			// Removed once every pair radosgw adds is in, so that each other
			// key's values keep the order radosgw's environment holds them in.
			env.Remove("s3:x-amz-acl", "")
		}
		for _, p := range added {
			env.Add(p.key, p.value)
		}
		markUnsent(env, r)
	}
	if ts.addForDeny == nil {
		fill(&env, ts.add)
		return env
	}
	other := env.Clone()
	fill(&env, ts.add)
	fill(&other, ts.addForDeny)
	env.SetOtherForDeny(resourceTagPrefix+"/", other)
	return env
}

// markUnsent marks the ACL keys that hold the empty value of a header that
// sets nothing: s3:x-amz-acl, which radosgw adds as s->canned_acl, empty
// whether x-amz-acl is absent or sent empty
// (https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_rest_s3.cc#L5050-L5052 at v19.2.7,
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_rest_s3.cc#L5580-L5582 at v20.2.4),
// and a grant key whose header names no grantee, empty or of commas alone,
// which grants nothing as the write parses it (acl.NamesNoGrantee). A Deny
// written for the header's absence then holds for a request that sends it
// so as for one that does not send it, and an Allow written for its presence
// holds for neither.
func markUnsent(env *policy.Env, r *op.Request) {
	if cannedACL(r) == "" && env.Lookup("s3:x-amz-acl") != nil {
		env.MarkUnsent("s3:x-amz-acl")
	}
	for _, g := range grantHeaders {
		if v, sent := op.HeaderValue(r.Header, g.header); sent && acl.NamesNoGrantee(v) && env.Lookup(g.key) != nil {
			env.MarkUnsent(g.key)
		}
	}
}

// writeKeys are the keys radosgw does not add for what a write sets.
//
// The s3:PutObjectTagging check of a write that sets tags, which radosgw does
// not make, holds the s3:RequestObjectTag keys RGWPutObj adds for them. Nothing
// in the request's shape tells that check from PutObjectTagging's own, whose op
// says in r.Tags what tags it sets: a CreateMultipartUpload may send a tagging
// query key, which the dispatch does not read there. PutObjectTagging's own holds
// the keys of the tags its body sets, of the object or of a version, which
// radosgw leaves out too (docs/differences.md, "PutObjectTagging is judged with
// the tags its body sets").
//
// For the s3:PutObject check of a CopyObject, a
// CreateMultipartUpload or a POST object, they are the keys RGWPutObj adds for the
// ACL and the tags a write sets, in its order (putObjectKeys). radosgw adds them
// for none of the three (docs/ceph-upstream-bugs.md, "radosgw's CopyObject and
// CreateMultipartUpload evaluate s3:PutObject without the request's ACL and
// tag condition keys"), so a policy on s3:PutObject that names one, such as
// one requiring bucket-owner-full-control, would bind a PutObject alone
// (docs/differences.md). A copy sets
// the tags of its x-amz-tagging header only under x-amz-tagging-directive
// REPLACE, whatever its x-amz-metadata-directive says, and keeps the
// source's otherwise. Its op says which tags those are, once it knows them
// (r.Tags), and where it does not, the directive is read as the copy reads it
// (op.CopyTaggingDirective): a Deny conditioned
// on a tag must judge every copy that sets it, and an Allow conditioned on
// one must not grant a copy that does not.
func writeKeys(r *op.Request, a policy.Action) []envPair {
	switch a {
	case policy.S3PutObject:
	case policy.S3PutObjectTagging, policy.S3PutObjectVersionTagging:
		return requestTagKeys(r)
	default:
		return nil
	}
	var withTags bool
	switch {
	case isCopyObject(r):
		withTags, _ = op.CopyTaggingDirective(r.Header)
		withTags = withTags || r.Tags != nil
	case r.PostForm != nil, isCreateMultipartUpload(r):
		withTags = true
	default:
		return nil
	}
	ps := sentACLKeys(r)
	if withTags {
		ps = append(ps, requestTagKeys(r)...)
	}
	return ps
}

// lockKeys are the object-lock condition keys of r.Lock, the lock the
// request sets, that the Service Authorization Reference lists for a: all
// four for s3:PutObject, the retention's for s3:PutObjectRetention and the
// legal hold's for s3:PutObjectLegalHold
// (https://docs.aws.amazon.com/service-authorization/latest/reference/list_amazons3.html);
// none for any other action or for a request that sets no lock, so a policy
// conditioned on one finds it absent there. radosgw adds none of them
// (docs/ceph-upstream-bugs.md, "radosgw sets none of the object-lock
// condition keys"; docs/differences.md). Each value is one the typed
// operators convert, so that no Deny on a lock the request sets fails open:
// the date as iso8601.Format writes it, which as_date reads, and the
// remaining days a whole number (remainingDays) from the clock that sets
// aws:CurrentTime.
func lockKeys(cfg Config, r *op.Request, a policy.Action) []envPair {
	l := r.Lock
	if l == nil {
		return nil
	}
	var ps []envPair
	if ret := l.Retention; ret != nil && (a == policy.S3PutObject || a == policy.S3PutObjectRetention) {
		ps = append(ps,
			envPair{"s3:object-lock-mode", ret.Mode},
			envPair{"s3:object-lock-retain-until-date", iso8601.Format(ret.RetainUntil)},
			envPair{"s3:object-lock-remaining-retention-days", strconv.FormatInt(remainingDays(ret.RetainUntil, cfg.now()), 10)})
	}
	if h := l.LegalHold; h != nil && (a == policy.S3PutObject || a == policy.S3PutObjectLegalHold) {
		ps = append(ps, envPair{"s3:object-lock-legal-hold", h.Status})
	}
	return ps
}

// remainingDays is the time from now to until in days of 86400 seconds,
// rounded up, as MinIO rounds s3:object-lock-remaining-retention-days
// (https://github.com/minio/minio/blob/7aac2a2c5b7c882e68c1ce017d8256be2feea27f/cmd/bucket-object-lock.go#L176-L178),
// so that a retention past a guardrail's last day by any fraction counts as
// a day more; negative for a date past. It counts seconds, as a
// time.Duration saturates near 292 years and a retention runs to
// meta.MaxRealTime.
func remainingDays(until, now time.Time) int64 {
	const day = 86400
	secs := until.Unix() - now.Unix()
	nanos := until.Nanosecond() - now.Nanosecond()
	if nanos < 0 {
		secs--
		nanos += int(time.Second)
	}
	days, rem := secs/day, secs%day
	if rem < 0 {
		days, rem = days-1, rem+day
	}
	if rem > 0 || nanos > 0 {
		days++
	}
	return days
}

// baseEnv is rgw_build_iam_environment's keys alone, the environment
// read_obj_policy extends with s3:prefix for a missing object's ListBucket
// check
// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/rgw_op.cc#L438 at v19.2.6,
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_op.cc#L468 at v20.2.4),
// with Amazon S3's request context for that check.
func baseEnv(cfg Config, r *op.Request) policy.Env {
	return baseEnvFor(cfg, r, policy.S3ListBucket, objectVersion{})
}

// baseEnvFor is rgw_build_iam_environment's keys, with the values Amazon S3's
// request context gives a check of action a on version v set for a Deny, and
// the second readings of those Amazon's texts leave open, all from one
// reading of the clock.
func baseEnvFor(cfg Config, r *op.Request, a policy.Action, v objectVersion) policy.Env {
	now := cfg.now().UTC()
	var env policy.Env
	for _, p := range baseKeys(cfg, r, now) {
		env.Add(p.key, p.value)
	}
	ps, others := amazonKeys(cfg, r, a, v, now)
	for _, p := range ps {
		env.SetForDeny(p.key, p.value)
	}
	for _, o := range others {
		switch {
		case o.unknown:
			env.SetForDenyUnknown(o.key)
		case o.absent:
			env.SetForDenyOrAbsent(o.key)
		default:
			env.SetForDenyOr(o.key, o.value)
		}
	}
	if s, ok := copySource(r, a); ok {
		env.SetSource(s)
	}
	markAnonymous(&env, r)
	// Two users of one id in two tenants share the bare id, where Amazon S3's
	// aws:userid is unique, so a Deny also reads the id with its tenant: one for
	// everyone but a user, by StringNotEquals, still refuses the other tenant's
	// (forResource, for an Allow).
	if u := r.Identity.User; u != nil && u.UserID.Tenant != "" && u.Type != meta.IdentityRoot {
		env.SetForDenyOr("aws:userid", u.UserID.String())
	}
	markForAllow(cfg, &env, r)
	return env
}

// markForAllow adds Amazon S3's reading, for an Allow, of the keys radosgw holds
// for something the request does not send, or does not hold: a subuser the
// requester is not, a header sent empty, and that a request came without TLS,
// which Amazon S3's aws:SecureTransport always tells (amazonKeys). s3:max-keys of
// a listing that names none is not among them: no Amazon text says whether the
// key is then set (docs/differences.md, "An Allow does not take a key the request
// did not send for one it sent").
func markForAllow(cfg Config, env *policy.Env, r *op.Request) {
	if subuser(r) == "" {
		env.MarkAbsentForAllow("rgw:subuser")
	}
	for _, h := range [...]struct{ header, key string }{{"Referer", "aws:Referer"}, {"User-Agent", "aws:UserAgent"}} {
		if v, ok := op.HeaderValue(r.Header, h.header); ok && v == "" {
			env.MarkAbsentForAllow(h.key)
		}
	}
	if !secureTransport(cfg, r) {
		env.SetForAllow("aws:SecureTransport", "false")
	}
}

// subuser is the subuser r's requester is, "" for none. get_subuser() goes into
// the environment through c_str(), which ends it at a NUL.
func subuser(r *op.Request) string {
	s, _, _ := strings.Cut(r.Identity.SubUser, "\x00")
	return s
}

// markAnonymous adds Amazon S3's reading of the keys radosgw sets from the user
// it gives an anonymous request. Such a request has no aws:username, and its
// aws:PrincipalType is Anonymous
// (https://docs.aws.amazon.com/IAM/latest/UserGuide/reference_policies_variables.html#principaltable,
// read on 2026-12-23), where radosgw's are anonymous and User
// (docs/ceph-upstream-bugs.md, "radosgw gives an anonymous request the
// aws:username anonymous and the aws:PrincipalType User"). A signed request's
// keys stay radosgw's, an account's root user's among them
// (docs/differences.md, "An anonymous request has no aws:username").
func markAnonymous(env *policy.Env, r *op.Request) {
	if !(identity{&r.Identity}).IsAnonymous() {
		return
	}
	env.MarkAbsent("aws:username")
	env.SetAlso("aws:PrincipalType", "Anonymous")
}

// objectVersion is the version of the object a check is on, which
// s3:VersionId names: id, when named is set.
type objectVersion struct {
	id    string
	named bool
}

// requestVersion is the version a request names in its versionId parameter,
// the version its checks of its own object are on: the one
// internal/s3's ParseRequest gives r.Object, from the same parsed query.
func requestVersion(r *op.Request) objectVersion {
	return objectVersion{id: query(r, "versionId"), named: hasQuery(r, "versionId")}
}

// keyVersion is the version of key, an object a request names other than
// its own: a copy's source, or a DeleteObjects key or delete marker version.
func keyVersion(key meta.ObjKey) objectVersion {
	return objectVersion{id: key.Instance, named: key.Instance != ""}
}

// stateVersion is the version of st, a source object's state that a check
// is on once its head is read: the version its read resolved, whose id is
// empty for the null version (op.ObjectState).
func stateVersion(st *op.ObjectState) objectVersion {
	return objectVersion{id: cmp.Or(st.Key.Instance, "null"), named: true}
}

// amazonKeys are the keys Amazon S3's request context holds for a check of
// action a on version v where radosgw's holds none or another value, each
// with the value Amazon's documentation of it gives
// (docs/ceph-upstream-bugs.md, "radosgw sets few of the condition keys
// Amazon S3 sets on S3 requests" and "radosgw never sets aws:SecureTransport to
// false"; docs/differences.md, "A Deny reads the condition keys Amazon S3 sets").
// A Deny reads them in place of radosgw's values, and an Allow never does;
// markForAllow gives it the one it needs.
// Keys whose value no Amazon text cited there gives, and those whose value
// rgw-go does not hold when it authorizes, are left as radosgw leaves them:
// absent. others are the second readings of the keys whose value Amazon's
// texts leave open, which a Deny also reads, and the keys whose value the
// request leaves untold, which meet every condition of a Deny.
func amazonKeys(cfg Config, r *op.Request, a policy.Action, v objectVersion, now time.Time) (ps []envPair, others []otherReading) {
	// The capacity is room for every key below, so appending allocates once.
	ps = append(make([]envPair, 0, 10),
		// "The request context returns true or false", and "This key is
		// always included in the request context"
		// (https://github.com/awsdocs/iam-user-guide/blob/e2b8637a825b9f292bb04af61277d067dfcc5676/doc_source/reference_policies_condition-keys.md?plain=1#L984-L990).
		envPair{"aws:SecureTransport", strconv.FormatBool(secureTransport(cfg, r))},
	)
	if !strings.HasPrefix(a.String(), "s3:") {
		return ps, nil
	}
	if v, ok := signatureVersion(r); ok {
		ps = append(ps, envPair{"s3:signatureversion", v})
	}
	if v, ok := authType(r.AuthRoute); ok {
		ps = append(ps, envPair{"s3:authType", v})
	}
	switch v, state := signatureAge(r, now); state {
	case keyKnown:
		ps = append(ps, envPair{"s3:signatureAge", v})
	case keyUnknown:
		others = append(others, otherReading{key: "s3:signatureAge", unknown: true})
	}
	switch v, state := tlsVersion(cfg, r); state {
	case keyKnown:
		ps = append(ps, envPair{"s3:TlsVersion", v})
	case keyUnknown:
		others = append(others, otherReading{key: "s3:TlsVersion", unknown: true})
	}
	if a == policy.S3CreateBucket {
		switch v, state := locationConstraint(r); state {
		case keyKnown:
			ps = append(ps, envPair{"s3:LocationConstraint", v})
		case keyUnknown:
			others = append(others, otherReading{key: "s3:LocationConstraint", unknown: true})
		}
	}
	if v, ok := payloadHash(r); ok && !unsignedContentUnlisted[a] {
		ps = append(ps, envPair{"s3:x-amz-content-sha256", v})
		others = append(others, payloadHashOthers(r)...)
	}
	if a == policy.S3PutObject {
		if s, ok := copySource(r, a); ok && !isCopyObject(r) {
			ps = append(ps, envPair{copySourceKey, s.Sent})
		}
	}
	if v, ok := storageClass(r); ok && storageClassActions[a] {
		ps = append(ps, envPair{"s3:x-amz-storage-class", v})
	}
	if versionActions[a] && v.named {
		ps = append(ps, envPair{"s3:VersionId", v.id})
	}
	return ps, others
}

// otherReading is a second reading of a key amazonKeys sets, where Amazon's
// texts leave its value open: value alone, or no value when absent is set. With
// unknown set the key is one amazonKeys cannot tell the value of, which a Deny
// takes to meet every condition on it.
type otherReading struct {
	key, value string
	absent     bool
	unknown    bool
}

// keyState is what is known of a key for a request.
type keyState uint8

const (
	// keyAbsent is a key the request does not have.
	keyAbsent keyState = iota
	// keyKnown is a key whose value is known.
	keyKnown
	// keyUnknown is a key the request has with a value that cannot be told. It
	// is never read as absent, which would let the request past a Deny.
	keyUnknown
)

// signatureVersion is s3:signatureversion for r: "AWS" for Signature
// Version 2 and "AWS4-HMAC-SHA256" for Signature Version 4, in the header,
// presigned or in a browser upload's form (r.FormSigV4), the values the S3
// API Reference's page of the Signature Version 4 condition keys gives
// (http://web.archive.org/web/20260520053457/https://docs.aws.amazon.com/AmazonS3/latest/API/bucket-policy-s3-sigv4-conditions.html,
// the page as it stood on 2026-05-20, read 2026-11-21; the live page now
// redirects to the reference's welcome page). An anonymous request has none,
// the key being for "authenticated requests".
func signatureVersion(r *op.Request) (string, bool) {
	switch r.AuthRoute {
	case op.RouteSigV2Header, op.RouteSigV2Query:
		return "AWS", true
	case op.RouteSigV4Header, op.RouteSigV4Query:
		return "AWS4-HMAC-SHA256", true
	case op.RouteBrowserUpload:
		if r.FormSigV4 {
			return "AWS4-HMAC-SHA256", true
		}
		return "AWS", true
	}
	return "", false
}

// authType is s3:authType for a request authenticated on route rt:
// REST-HEADER for the Authorization header, REST-QUERY-STRING for a presigned
// URL's query parameters and POST for a browser upload's form, the values
// the same page gives
// (http://web.archive.org/web/20260520053457/https://docs.aws.amazon.com/AmazonS3/latest/API/bucket-policy-s3-sigv4-conditions.html).
// An anonymous request has none.
func authType(rt op.AuthRoute) (string, bool) {
	switch rt {
	case op.RouteSigV2Header, op.RouteSigV4Header:
		return "REST-HEADER", true
	case op.RouteSigV2Query, op.RouteSigV4Query:
		return "REST-QUERY-STRING", true
	case op.RouteBrowserUpload:
		return "POST", true
	}
	return "", false
}

// signatureAge is s3:signatureAge for r at now, "the length of time, in
// milliseconds, that a signature is valid", which the same page gives for
// "Presigned URLs" and "Presigned POST" and, "In Signature Version 2," as
// "always set to 0"
// (http://web.archive.org/web/20260520053457/https://docs.aws.amazon.com/AmazonS3/latest/API/bucket-policy-s3-sigv4-conditions.html).
// A signature made ahead of now, which authentication lets a presigned URL and
// a form carry, counts by its distance from now, so that a bound on the age
// also bounds how far ahead a URL can be dated. A header-signed request has
// none, and nor has an anonymous one. A presigned URL's holder cannot shed the
// age by sending its signature in the header, which authentication refuses. A
// SigV4 presigned URL or form with no signing
// time, as a form whose x-amz-date does not parse or whose policy leaves it to
// the uploader, and a request on no known route have an age that cannot be told
// (docs/differences.md, "A Deny reads the condition keys Amazon S3 sets").
func signatureAge(r *op.Request, now time.Time) (string, keyState) {
	switch {
	case r.AuthRoute == op.RouteSigV2Query, r.AuthRoute == op.RouteBrowserUpload && !r.FormSigV4:
		return "0", keyKnown
	case r.SignedAt != nil:
		return strconv.FormatInt(now.Sub(*r.SignedAt).Abs().Milliseconds(), 10), keyKnown
	case r.AuthRoute == op.RouteAnonymous, r.AuthRoute == op.RouteSigV2Header, r.AuthRoute == op.RouteSigV4Header:
		return "", keyAbsent
	}
	return "", keyUnknown
}

// tlsVersion is s3:TlsVersion, "the TLS version used by the client" as a number
// such as 1.2
// (https://github.com/awsdocs/amazon-s3-userguide/blob/1b918e0a0da664a139aad2ceb5d2ef10187c272f/doc_source/amazon-s3-policy-keys.md?plain=1#L288-L316),
// the version the connection negotiated. A request that a proxy the gateway
// trusts says, or may say, came over https has a version that cannot be told:
// the proxy passes none on, and its own connection's is not the client's. Nor
// can one the frontend does not negotiate. A request without TLS that no such
// proxy speaks for has none (docs/differences.md, "A Deny reads the condition
// keys Amazon S3 sets").
func tlsVersion(cfg Config, r *op.Request) (string, keyState) {
	switch {
	case cfg.TrustForwardedHTTPS && op.ForwardedMayBeHTTPS(r.Header):
		return "", keyUnknown
	case !r.TLS:
		return "", keyAbsent
	case r.TLSVersion == tls.VersionTLS12:
		return "1.2", keyKnown
	case r.TLSVersion == tls.VersionTLS13:
		return "1.3", keyKnown
	}
	return "", keyUnknown
}

// locationConstraint is s3:LocationConstraint for a CreateBucket, "a specific
// Region"
// (https://github.com/awsdocs/amazon-s3-developer-guide/blob/e5e6bbd2771d39e8ce3736849548a94b98d5094b/doc_source/list_amazons3.md?plain=1#L61):
// the zonegroup its document names, without the placement after a colon. A
// create that names none, which makes the bucket in the gateway's own
// zonegroup, has no key, and one whose document does not read or parse has one
// that cannot be told.
func locationConstraint(r *op.Request) (string, keyState) {
	switch {
	case r.Create == nil:
		return "", keyUnknown
	case r.Create.LocationConstraint == "":
		return "", keyAbsent
	}
	return r.Create.LocationConstraint, keyKnown
}

// payloadHash is s3:x-amz-content-sha256 for a request signed by Signature
// Version 4, in its Authorization header or presigned. A header-signed
// request's client sets x-amz-content-sha256 "to the hash payload", and the
// key's value for a payload no signature covers is UNSIGNED-PAYLOAD
// (http://web.archive.org/web/20260520053457/https://docs.aws.amazon.com/AmazonS3/latest/API/bucket-policy-s3-sigv4-conditions.html).
// That page says the key "doesn't support the x-amz-content-sha256 header as
// a query string parameter" and gives no presigned value; the S3 user
// guide's Deny of S3 on Outposts' s3-outposts:x-amz-content-sha256
// UNSIGNED-PAYLOAD refuses "uploads that are using presigned URLs"
// (https://github.com/awsdocs/amazon-s3-userguide/blob/1b918e0a0da664a139aad2ceb5d2ef10187c272f/doc_source/s3-outposts-bucket-policy-s3-sigv4-conditions.md?plain=1#L64),
// so a Deny reads a presigned request so, and without the key too
// (payloadHashOthers). The value is the payload hash the signature covers,
// x-amz-content-sha256 or UNSIGNED-PAYLOAD for a request that sends none
// (internal/auth/sigv4.go, expectedPayloadHash), but UNSIGNED-PAYLOAD for
// every form whose payload the verifier reads with no signature: one it
// leaves unverified (op.PayloadUnsigned) and aws-chunked with unsigned chunks
// (op.PayloadUnsignedChunked), so that no spelling of an unsigned payload
// escapes a Deny on that value. A signed aws-chunked form, whose chunk
// signatures the verifier checks, is reported as sent. A request on any other
// route has none.
func payloadHash(r *op.Request) (string, bool) {
	if r.AuthRoute != op.RouteSigV4Header && r.AuthRoute != op.RouteSigV4Query {
		return "", false
	}
	h, ok := op.HeaderValue(r.Header, "X-Amz-Content-Sha256")
	if !ok || op.PayloadUnsigned(h) || op.PayloadUnsignedChunked(h) {
		return "UNSIGNED-PAYLOAD", true
	}
	return h, true
}

// payloadHashOthers are the readings of s3:x-amz-content-sha256 beside
// payloadHash's that Amazon's texts leave open, for a request payloadHash
// gives a value. For a form whose payload no signature covers other than
// UNSIGNED-PAYLOAD itself, the page gives the value as the header holds it
// ("set its value to the hash payload") and its purpose as denying "any
// uploads where payloads are not signed"
// (http://web.archive.org/web/20260520053457/https://docs.aws.amazon.com/AmazonS3/latest/API/bucket-policy-s3-sigv4-conditions.html),
// so it is read both as UNSIGNED-PAYLOAD and as sent. For a presigned request
// the page gives no value, the key not supporting the header "as a query
// string parameter", where the S3 on Outposts page refuses presigned uploads
// under a Deny of UNSIGNED-PAYLOAD
// (https://github.com/awsdocs/amazon-s3-userguide/blob/1b918e0a0da664a139aad2ceb5d2ef10187c272f/doc_source/s3-outposts-bucket-policy-s3-sigv4-conditions.md?plain=1#L64),
// so it is read both with payloadHash's value and without the key. A Deny's
// condition on the key holds where it holds on any reading
// (docs/differences.md, "A Deny reads the condition keys Amazon S3 sets").
func payloadHashOthers(r *op.Request) []otherReading {
	const key = "s3:x-amz-content-sha256"
	var others []otherReading
	h, ok := op.HeaderValue(r.Header, "X-Amz-Content-Sha256")
	if ok && h != "UNSIGNED-PAYLOAD" && (op.PayloadUnsigned(h) || op.PayloadUnsignedChunked(h)) {
		others = append(others, otherReading{key: key, value: h})
	}
	if r.AuthRoute == op.RouteSigV4Query {
		others = append(others, otherReading{key: key, absent: true})
	}
	return others
}

// unsignedContentUnlisted are the S3 actions rgw-go checks whose condition
// keys AWS's Service Authorization Reference for Amazon S3 lists without
// s3:x-amz-content-sha256, which it lists for every other S3 action
// (https://servicereference.us-east-1.amazonaws.com/v1/s3/s3.json, Version
// v1.5, as docs/ceph-upstream-bugs.md's "radosgw sets few of the condition
// keys Amazon S3 sets on S3 requests" read it on 2026-11-15; mirrored at
// https://github.com/iann0036/iam-dataset/blob/78b22a950d5e7ec10d7174e22e9e1f4412a8e8f3/aws/iam_definition.json).
var unsignedContentUnlisted = map[policy.Action]bool{
	policy.S3GetBucketObjectLockConfiguration: true,
	policy.S3PutBucketObjectLockConfiguration: true,
}

// storageClassActions are the actions the Service Authorization Reference
// (unsignedContentUnlisted's) lists s3:x-amz-storage-class for, the storage
// class an upload asks for in x-amz-storage-class
// (https://github.com/awsdocs/amazon-s3-userguide/blob/1b918e0a0da664a139aad2ceb5d2ef10187c272f/doc_source/amazon-s3-policy-keys.md?plain=1#L244,
// https://github.com/awsdocs/amazon-s3-userguide/blob/1b918e0a0da664a139aad2ceb5d2ef10187c272f/doc_source/amazon-s3-policy-keys.md?plain=1#L260).
var storageClassActions = map[policy.Action]bool{
	policy.S3PutObject:                 true,
	policy.S3PutObjectAcl:              true,
	policy.S3PutObjectVersionAcl:       true,
	policy.S3BypassGovernanceRetention: true,
}

// versionActions are the actions rgw-go checks that the Service
// Authorization Reference (unsignedContentUnlisted's) lists s3:versionid
// for. The key holds the version of the object the check is on, "a specific
// object version" a request asks for by its version ID
// (https://github.com/awsdocs/amazon-s3-userguide/blob/1b918e0a0da664a139aad2ceb5d2ef10187c272f/doc_source/amazon-s3-policy-keys.md?plain=1#L200,
// https://github.com/awsdocs/amazon-s3-userguide/blob/1b918e0a0da664a139aad2ceb5d2ef10187c272f/doc_source/amazon-s3-policy-keys.md?plain=1#L227).
var versionActions = map[policy.Action]bool{
	policy.S3GetObjectVersion:           true,
	policy.S3GetObjectVersionAcl:        true,
	policy.S3PutObjectVersionAcl:        true,
	policy.S3DeleteObjectVersion:        true,
	policy.S3GetObjectVersionTagging:    true,
	policy.S3PutObjectVersionTagging:    true,
	policy.S3DeleteObjectVersionTagging: true,
	policy.S3GetObjectVersionAttributes: true,
	policy.S3GetObjectVersionTorrent:    true,
}

// baseKeys are rgw_build_iam_environment's keys in its order, at now.
// aws:CurrentTime is the ISO 8601 date and time and aws:EpochTime the whole
// seconds since the epoch, as Ceph's main sets them
// (https://github.com/ceph/ceph/blob/40ae264f6cd91bbee4cbaaaf28178bd610635f58/src/rgw/rgw_op.cc#L994-L996)
// and AWS defines them: "Use this key to compare the date and time of the
// request" with "date operators"
// (https://github.com/awsdocs/iam-user-guide/blob/e2b8637a825b9f292bb04af61277d067dfcc5676/doc_source/reference_policies_condition-keys.md?plain=1#L128-L134),
// which take "one of the W3C implementations of the ISO 8601 date formats"
// (https://github.com/awsdocs/iam-user-guide/blob/e2b8637a825b9f292bb04af61277d067dfcc5676/doc_source/reference_policies_elements_condition_operators.md?plain=1#L131),
// and "the number of seconds since January 1, 1970"
// (https://github.com/awsdocs/iam-user-guide/blob/e2b8637a825b9f292bb04af61277d067dfcc5676/doc_source/reference_policies_condition-keys.md?plain=1#L232-L238).
// Both releases' radosgw sets the two the other way round
// (docs/ceph-upstream-bugs.md, "radosgw swaps aws:CurrentTime and
// aws:EpochTime").
func baseKeys(cfg Config, r *op.Request, now time.Time) []envPair {
	ps := []envPair{
		{"aws:CurrentTime", now.Format(time.RFC3339)},
		{"aws:EpochTime", strconv.FormatInt(now.Unix(), 10)},
		{"aws:PrincipalType", "User"},
	}
	if v, ok := op.HeaderValue(r.Header, "Referer"); ok {
		ps = append(ps, envPair{"aws:Referer", v})
	}
	if secureTransport(cfg, r) {
		ps = append(ps, envPair{"aws:SecureTransport", "true"})
	}
	if ip, ok := sourceIP(cfg, r); ok {
		ps = append(ps, envPair{"aws:SourceIp", ip})
	}
	if v, ok := op.HeaderValue(r.Header, "User-Agent"); ok {
		ps = append(ps, envPair{"aws:UserAgent", v})
	}
	if u := r.Identity.User; u != nil {
		ps = append(ps, envPair{"aws:userid", principalID(u)}, envPair{"aws:username", u.UserID.ID})
	}
	ps = append(ps, envPair{"rgw:subuser", subuser(r)})
	sts := "false"
	if _, ok := op.HeaderValue(r.Header, "X-Amz-Security-Token"); ok {
		sts = "true"
	}
	return append(ps, envPair{"sts:authentication", sts})
}

// forResource is env as the policy of a resource of tenant reads it. Amazon S3's
// aws:userid is unique to a principal, and an Allow that names one relies on it.
// The bare id radosgw sets from v21.2.0 is not: every tenant may have a bob. So
// there an Allow reads one of these, and no two of them are equal
// (docs/differences.md, "A request holds the aws:userid of its user"):
//
//   - The bare id, for a user of the resource's own tenant.
//   - The id behind its tenant, t2$bob, for a user of another one, and $bob for
//     one of the default tenant: rgw_user::from_str reads that as the default
//     tenant's bob, where bob alone would be the resource's own tenant's.
//     A policy cannot list that value, which the parser refuses as an
//     interpolation, so only an operator that excludes others holds for it.
//   - The account's id for its root user, and anonymous for a request without
//     credentials, on a resource of any tenant. The default tenant's user
//     anonymous is the one radosgw gives such a request, so a request signed as
//     that user reads the same: whoever holds its key may leave the signature out.
//   - Nothing, so that no condition on the key holds, for a user whom one of
//     those texts does not tell from another: one whose id or tenant holds the
//     tenant delimiter, or that has a namespace, as t$a$b is three users; one whose
//     id is an account's id; and another tenant's user anonymous.
//
// A Deny reads the bare id and the id behind the tenant beside whichever an Allow
// reads. The requester's own policies are its user's or its account's, which hold
// one user of an id, and read env as it is.
func forResource(env policy.Env, id identity, tenant string) policy.Env {
	const key = "aws:userid"
	u := id.id.User
	if u == nil || id.IsAnonymous() {
		return env
	}
	root := u.Type == meta.IdentityRoot
	uid := u.UserID
	if !root && uid.Tenant != tenant {
		env = env.ForResource(key, uid.Tenant+tenantDelimiter+uid.ID)
	}
	ambiguous := root && u.AccountID == "" ||
		!root && (uid.ID == "" || uid.NS != "" || strings.Contains(uid.ID, tenantDelimiter) || strings.Contains(uid.Tenant, tenantDelimiter) ||
			meta.ValidAccountID(uid.ID) || uid.ID == op.AnonymousUserID)
	if ambiguous {
		env.MarkUnknownForAllow(key)
	}
	return env
}

// tenantDelimiter is what parts a tenant from a user's id in rgw_user's string
// form.
const tenantDelimiter = "$"

// principalID is u's aws:userid, as radosgw sets it from v21.2.0
// (https://github.com/ceph/ceph/blob/v21.2.0/src/rgw/rgw_auth.cc#L1189-L1193)
// and for a role session alone before: an account's id for its root user, and
// the user's own without its tenant for any other, "anonymous" for an
// anonymous request.
func principalID(u *meta.UserInfo) string {
	if u.Type == meta.IdentityRoot {
		return u.AccountID
	}
	return u.UserID.ID
}

// secureTransport is rgw_transport_is_secure
// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/rgw_common.cc#L1071-L1094 at v19.2.6,
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_common.cc#L1084-L1107 at v20.2.4).
func secureTransport(cfg Config, r *op.Request) bool {
	return r.TLS || cfg.TrustForwardedHTTPS && op.ForwardedHTTPS(r.Header)
}

// sourceIP is aws:SourceIp: the CGI variable rgw_remote_addr_param names,
// REMOTE_ADDR when it is empty, cut at its first comma only when the
// parameter is exactly HTTP_X_FORWARDED_FOR
// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/rgw_op.cc#L869-L886 at v19.2.6,
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_op.cc#L905-L922 at v20.2.4).
// A parameter in other capitals finds the header but keeps the whole proxy
// chain, as radosgw's does (docs/ceph-upstream-bugs.md, "radosgw cuts
// X-Forwarded-For only for an rgw_remote_addr_param written in capitals").
func sourceIP(cfg Config, r *op.Request) (string, bool) {
	name := cfg.RemoteAddrParam
	if name == "" {
		name = "REMOTE_ADDR"
	}
	ip, ok := cgiVar(r, name)
	if ok && cfg.RemoteAddrParam == "HTTP_X_FORWARDED_FOR" {
		ip, _, _ = strings.Cut(ip, ",")
	}
	return ip, ok
}

// cgiVar is the CGI variable name in radosgw's RGWEnv, whose names compare
// without regard to case: REMOTE_ADDR, the client's address alone
// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/rgw_asio_client.cc#L92 at v19.2.6
// and v20.2.4), CONTENT_LENGTH and CONTENT_TYPE, and HTTP_ followed by any
// other header's name in capitals with '-' and '_' swapped
// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/rgw_asio_client.cc#L40-L65).
// rgw-go holds neither the other variables beast sets, the request line's
// among them, nor the headers net/http takes out of a server request: Host
// and Transfer-Encoding always, and Trailer and Content-Length from a chunked
// one (net/http/server.go:1087, net/http/transfer.go:644, :727, :790 in Go
// 1.27). For those it reports none.
func cgiVar(r *op.Request, name string) (string, bool) {
	switch upper := rgwtext.ToUpper(name); upper {
	case "REMOTE_ADDR":
		if r.RemoteAddr == "" {
			return "", false
		}
		host, _, err := net.SplitHostPort(r.RemoteAddr)
		if err != nil {
			return r.RemoteAddr, true
		}
		return host, true
	case "CONTENT_LENGTH":
		return op.HeaderValue(r.Header, "Content-Length")
	case "CONTENT_TYPE":
		return op.HeaderValue(r.Header, "Content-Type")
	case "HTTP_VERSION", "HTTP_HOST", "HTTP_CONTENT_LENGTH", "HTTP_CONTENT_TYPE":
		return "", false
	default:
		field, ok := strings.CutPrefix(upper, "HTTP_")
		if !ok {
			return "", false
		}
		return op.HeaderValue(r.Header, swapDashes(field))
	}
}

// swapDashes swaps '-' and '_', the mapping between a header's name and its
// CGI variable's.
func swapDashes(s string) string {
	return strings.Map(func(c rune) rune {
		switch c {
		case '-':
			return '_'
		case '_':
			return '-'
		}
		return c
	}, s)
}

// opKeys are the keys the op for a adds to the environment before it
// authorizes, in its order, and whether it adds its tag keys before them.
// Most ops add none. Each case is one verify_permission; citations are
// rgw_op.cc at v19.2.6, then v20.2.4.
func opKeys(cfg Config, r *op.Request, a policy.Action) (keys []envPair, tagsFirst bool) {
	switch a {
	case policy.S3ListBucket, policy.S3ListBucketVersions:
		// RGWListBucket
		// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/rgw_op.cc#L3033-L3060,
		// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_op.cc#L3267-L3294).
		// HEAD bucket is RGWStatBucket, which also checks s3:ListBucket
		// and adds nothing.
		if r.Method == http.MethodGet && r.Object.Name == "" {
			return listKeys(cfg, r), false
		}
	case policy.S3PutObject:
		switch r.Method {
		case http.MethodPut:
			if isCopyObject(r) {
				// RGWCopyObj's destination check
				// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/rgw_op.cc#L5477-L5485,
				// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_op.cc#L6043-L6051),
				// and the encryption its headers ask for, as main adds it. The
				// destination's default is not among it: radosgw fills it in
				// for no copy.
				return append(cryptKeys(cfg, r, false), copyKeys(r)...), true
			}
			// RGWPutObj, which serves UploadPart and UploadPartCopy too
			// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/rgw_op.cc#L3966-L3980,
			// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_op.cc#L4175-L4189).
			if isUploadPart(r) {
				return partKeys(cfg, r), false
			}
			return putObjectKeys(cfg, r), false
		case http.MethodPost:
			// RGWInitMultipart and RGWCompleteMultipart
			// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/rgw_op.cc#L6273-L6278,
			// https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/rgw_op.cc#L6347-L6352;
			// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_op.cc#L6943-L6948,
			// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_op.cc#L7023-L7028),
			// which read their parameters only once authorized, and
			// RGWPostObj, which adds no tags, where rgw-go adds the bucket's
			// (tagRule)
			// (https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_op.cc#L4592-L4605,
			// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_op.cc#L4885-L4898).
			if r.PostForm != nil || hasQuery(r, "uploads") || hasQuery(r, "uploadId") {
				return cryptKeys(cfg, r, false), true
			}
		}
	case policy.S3GetObject, policy.S3GetObjectVersion:
		// RGWCopyObj's source check, to which main adds what the copy asks for
		// (https://github.com/ceph/ceph/blob/dcb688afe01d61a7119b5d17ee03aa1585ef4227/src/rgw/rgw_op.cc#L6469-L6475),
		// and neither release does.
		if isCopyObject(r) {
			return cryptKeys(cfg, r, false), false
		}
	case policy.S3PutBucketAcl, policy.S3PutObjectAcl, policy.S3PutObjectVersionAcl:
		// RGWPutACLs
		// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/rgw_op.cc#L5742-L5744,
		// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_op.cc#L6320-L6322).
		// An object write that sets an ACL checks s3:PutObjectAcl with the
		// same keys, from the headers or the form field it sets the ACL with.
		return append([]envPair{{"s3:x-amz-acl", cannedACL(r)}}, grantKeys(r)...), false
	}
	return nil, false
}

// listKeys are RGWListBucket's: the prefix and the delimiter when not empty,
// and always the max-keys it lists with, which parse_value_and_bound bounds
// by rgw_max_listing_results with 1000 when absent
// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/rgw_rest_s3.h#L160 at v19.2.6,
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_rest_s3.h#L161 at v20.2.4).
// They are the listing's own r.List once it has set them, and otherwise read
// from the query as get_params reads it. A max-keys that does not parse
// fails the request before radosgw adds a key; the op refuses it first in
// rgw-go too.
func listKeys(cfg Config, r *op.Request) []envPair {
	var (
		prefix, delimiter string
		maxKeys           int
		err               error
	)
	if l := r.List; l != nil {
		prefix, delimiter, maxKeys = l.Prefix, l.Delimiter, l.MaxKeys
	} else {
		prefix, delimiter = query(r, "prefix"), query(r, "delimiter")
		maxKeys, err = op.ParseValueAndBound(query(r, "max-keys"), 0, cfg.maxListing(), 1000)
	}
	var ps []envPair
	if prefix != "" {
		ps = append(ps, envPair{"s3:prefix", prefix})
	}
	if delimiter != "" {
		ps = append(ps, envPair{"s3:delimiter", delimiter})
	}
	if err == nil {
		ps = append(ps, envPair{"s3:max-keys", strconv.Itoa(maxKeys)})
	}
	return ps
}

// isCopyObject reports whether a request is routed to RGWCopyObj: a PUT that
// names a copy source, and neither a source range nor an upload id
// (RGWHandler_REST_S3::init,
// https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/rgw_rest_s3.cc#L5026-L5029 at v19.2.6,
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_rest_s3.cc#L5586-L5589 at v20.2.4),
// and the source's bucket part (op.CopySourceBucket) is not empty, as the
// dispatch decides (internal/s3/dispatch.go, copiesObject): op_put returns
// RGWPutObj for a source such as //k, whose parse sets no source bucket. Any
// other PUT that checks s3:PutObject is RGWPutObj.
func isCopyObject(r *op.Request) bool {
	if r.Method != http.MethodPut {
		return false
	}
	v, src := op.HeaderValue(r.Header, "X-Amz-Copy-Source")
	_, ranged := op.HeaderValue(r.Header, "X-Amz-Copy-Source-Range")
	if !src || ranged || hasQuery(r, "uploadId") {
		return false
	}
	bucket, parsed := op.CopySourceBucket(v)
	return !parsed || bucket != ""
}

// isUploadPart reports whether a PUT that checks s3:PutObject is an
// UploadPart or an UploadPartCopy, as the handler routes it
// (internal/s3/putobject.go, putObject): its uploadId is not empty. One sent
// empty is a PutObject, whose ACL headers its check carries.
func isUploadPart(r *op.Request) bool {
	return r.Method == http.MethodPut && r.Query.Get("uploadId") != ""
}

// isCreateMultipartUpload reports whether a request is routed to
// RGWInitMultipart: a POST with uploads and no uploadId, whose presence
// op_post routes to RGWCompleteMultipart first
// (https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_rest_s3.cc#L4894-L4900 at v19.2.7,
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_rest_s3.cc#L5421-L5427 at v20.2.4).
func isCreateMultipartUpload(r *op.Request) bool {
	return r.Method == http.MethodPost && hasQuery(r, "uploads") && !hasQuery(r, "uploadId")
}

// copySourceKey is the condition key of a copy's source.
const copySourceKey = "s3:x-amz-copy-source"

// copySource is the source the check of a judges s3:x-amz-copy-source on, for the
// s3:PutObject check of a CopyObject or an UploadPartCopy, whose
// x-amz-copy-source has many spellings for one source (docs/differences.md, "A
// Deny reads a copy's source however the request spells it"). Its names are
// tenant:bucket/key, and bucket/key where the bucket is of the requester's tenant
// or of the request's bucket's. They are of the source the op decoded
// (op.Request.CopySource), so what a policy judges is what the copy reads.
func copySource(r *op.Request, a policy.Action) (policy.Source, bool) {
	src := r.CopySource
	if src == nil || a != policy.S3PutObject {
		return policy.Source{}, false
	}
	sent, _ := op.HeaderValue(r.Header, "X-Amz-Copy-Source")
	named := src.Bucket + "/" + src.Key.Name
	names := []string{src.Tenant + ":" + named}
	if src.Tenant == r.Identity.Tenant || r.BucketRec != nil && src.Tenant == r.BucketRec.Info.Bucket.Tenant {
		names = append(names, named)
	}
	return policy.Source{Key: copySourceKey, Sent: sent, Names: names, Version: src.ReadVersion()}, true
}

// copyKeys are RGWCopyObj's: the copy source header as sent, and the
// metadata directive when present.
func copyKeys(r *op.Request) []envPair {
	src, _ := op.HeaderValue(r.Header, "X-Amz-Copy-Source")
	ps := []envPair{{copySourceKey, src}}
	if v, ok := op.HeaderValue(r.Header, "X-Amz-Metadata-Directive"); ok {
		ps = append(ps, envPair{"s3:x-amz-metadata-directive", v})
	}
	return ps
}

// putObjectKeys are RGWPutObj's: the grant headers, the canned ACL, the
// request's tags and the encryption parameters. The tags are x-amz-tagging
// as get_params parsed it; a header it refuses fails the request before
// verify_permission, so it adds none here.
func putObjectKeys(cfg Config, r *op.Request) []envPair {
	ps := append(grantKeys(r), envPair{"s3:x-amz-acl", cannedACL(r)})
	ps = append(ps, requestTagKeys(r)...)
	return append(ps, cryptKeys(cfg, r, true)...)
}

// partKeys are RGWPutObj's for a part, putObjectKeys without what an ACL
// header adds: the handler refuses a part that sends one, before it is
// authorized. The empty s3:x-amz-acl radosgw adds all the same is here to
// hold its place in the order, and buildEnv removes it.
func partKeys(cfg Config, r *op.Request) []envPair {
	ps := append([]envPair{{"s3:x-amz-acl", ""}}, requestTagKeys(r)...)
	return append(ps, cryptKeys(cfg, r, true)...)
}

// requestObjectTagPrefix is what the condition keys of a request's own tags
// begin with.
const requestObjectTagPrefix = "s3:RequestObjectTag/"

// anyRequestTagKey is what policy.RequestObjectTagKeys and each key under
// requestObjectTagPrefix begin with.
const anyRequestTagKey = "s3:RequestObjectTag"

// holdsRequestTags is whether a check of a may hold the tags its request sets.
func holdsRequestTags(a policy.Action) bool {
	switch a {
	case policy.S3PutObject, policy.S3PutObjectTagging, policy.S3PutObjectVersionTagging:
		return true
	}
	return false
}

// requestTagKeys are the s3:RequestObjectTag/<key> keys of the tags the
// request sets (requestTags).
func requestTagKeys(r *op.Request) []envPair {
	set := requestTags(r)
	if set == nil {
		return nil
	}
	ps := make([]envPair, 0, len(set.Tags))
	for _, t := range set.Tags {
		ps = append(ps, envPair{requestObjectTagPrefix + t.Key, t.Value})
	}
	return ps
}

// requestTags is the tag set a request sets: the one its op says it sets, a
// POST object's in its form's tagging field, and any other's in x-amz-tagging,
// nil for none or for one that does not parse.
func requestTags(r *op.Request) *tags.Set {
	if r.Tags != nil {
		return r.Tags.Set
	}
	if r.PostForm != nil {
		return r.PostForm.Tags
	}
	h, ok := op.HeaderValue(r.Header, "X-Amz-Tagging")
	if !ok {
		return nil
	}
	set, err := tags.ParseHeader(h, tags.MaxObjectTags)
	if err != nil {
		return nil
	}
	return &set
}

// storageClass is the storage class a request names and whether it names one:
// a POST object's form's, and any other request's x-amz-storage-class.
func storageClass(r *op.Request) (string, bool) {
	if f := r.PostForm; f != nil {
		return f.StorageClass, f.StorageClass != ""
	}
	return op.HeaderValue(r.Header, "X-Amz-Storage-Class")
}

// sentACLKeys are the keys a copy and an upload carry for the ACL they set,
// where radosgw carries none: each grant header's key and the canned ACL's,
// only for a header that sets something. A grant header that names no
// grantee grants nothing and an empty x-amz-acl names no canned ACL, as
// absent ones do.
func sentACLKeys(r *op.Request) []envPair {
	ps := slices.DeleteFunc(grantKeys(r), func(p envPair) bool { return acl.NamesNoGrantee(p.value) })
	if v := cannedACL(r); v != "" {
		ps = append(ps, envPair{"s3:x-amz-acl", v})
	}
	return ps
}

// cannedACL is s->canned_acl, x-amz-acl or empty, which RGWPutObj and
// RGWPutACLs add even when empty (docs/ceph-upstream-bugs.md, "radosgw adds
// an empty s3:x-amz-acl key to a PutObject that sends no x-amz-acl").
// buildEnv marks it unsent when empty, so that a statement is judged with and
// without it (docs/differences.md). A POST object's is its form's acl field.
func cannedACL(r *op.Request) string {
	if r.PostForm != nil {
		return r.PostForm.CannedACL
	}
	v, _ := op.HeaderValue(r.Header, "X-Amz-Acl")
	return v
}

// grantHeaders are rgw_add_grant_to_iam_environment's headers and keys, in
// its order
// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/rgw_op.cc#L827-L846 at v19.2.6,
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_op.cc#L863-L882 at v20.2.4).
var grantHeaders = []struct{ header, key string }{
	{"X-Amz-Grant-Read", "s3:x-amz-grant-read"},
	{"X-Amz-Grant-Write", "s3:x-amz-grant-write"},
	{"X-Amz-Grant-Read-Acp", "s3:x-amz-grant-read-acp"},
	{"X-Amz-Grant-Write-Acp", "s3:x-amz-grant-write-acp"},
	{"X-Amz-Grant-Full-Control", "s3:x-amz-grant-full-control"},
}

// grantKeys are the grant headers present, when the request has any header
// starting with x-amz-grant (has_acl_header,
// https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_rest_s3.cc#L5054 at v19.2.7,
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_rest_s3.cc#L5584 at v20.2.4),
// and none for a POST object, whose ACL a grant header does not set.
func grantKeys(r *op.Request) []envPair {
	if r.PostForm != nil || !op.HasGrantHeader(r.Header) {
		return nil
	}
	var ps []envPair
	for _, g := range grantHeaders {
		if v, ok := op.HeaderValue(r.Header, g.header); ok {
			ps = append(ps, envPair{g.key, v})
		}
	}
	return ps
}

// cryptKeys are rgw_iam_add_crypt_attrs' keys
// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/rgw_op.cc#L760-L774 at v19.2.6,
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_op.cc#L790-L810 at v20.2.4,
// which adds the SSE-C algorithm), from the request's crypt attributes as
// they stand at verify_permission: the headers, and for RGWPutObj, whose
// get_params has run, the query string after them (map_qs_metadata,
// https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/rgw_rest_s3.cc#L2581-L2595
// and
// https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/rgw_rest_s3.cc#L2611 at v19.2.6,
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_rest_s3.cc#L2742-L2756
// and
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_rest_s3.cc#L2772 at v20.2.4).
// A write that set r.CryptAttrs has them there, the bucket's default that a
// PutObject's get_params fills in included, and its headers and query are not
// read.
func cryptKeys(cfg Config, r *op.Request, withQuery bool) []envPair {
	names := []string{"server-side-encryption"}
	if cfg.Release >= denc.Tentacle {
		names = append(names, "server-side-encryption-customer-algorithm")
	}
	names = append(names, "server-side-encryption-aws-kms-key-id")
	var ps []envPair
	for _, n := range names {
		v, ok := r.CryptAttrs["x-amz-"+n]
		if r.CryptAttrs == nil {
			v, ok = cryptAttr(r, n, withQuery)
		}
		if ok {
			ps = append(ps, envPair{"s3:x-amz-" + n, v})
		}
	}
	return ps
}

// cryptAttr is the crypt attribute "x-amz-"+name: the X-Amz- header, then,
// when withQuery, a query parameter of that name in any case, the last in
// name order winning. radosgw's crypt attributes also take the header under
// six other meta prefixes
// (https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_common.cc#L413-L464 at v19.2.7,
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_common.cc#L426-L477 at v20.2.4),
// which rgw-go's S3 API does not read (docs/differences.md). The query's
// overwrites the header's on every route in radosgw
// (https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_rest_s3.cc#L2599-L2601 at v19.2.7,
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_rest_s3.cc#L2752-L2754 at v20.2.4);
// rgw-go takes no query encryption parameter on either SigV2 route, neither
// of which signs it, nor on a route a result does not name
// (op.AuthRoute.ReadsQueryEncryption, docs/differences.md).
func cryptAttr(r *op.Request, name string, withQuery bool) (string, bool) {
	val, found := op.HeaderValue(r.Header, "X-Amz-"+name)
	if !withQuery || !r.AuthRoute.ReadsQueryEncryption() {
		return val, found
	}
	for _, k := range slices.Sorted(maps.Keys(r.Query)) {
		if vs := r.Query[k]; lowerASCII(k) == "x-amz-"+name && len(vs) > 0 {
			val, found = vs[len(vs)-1], true
		}
	}
	return val, found
}

// lowerASCII is boost::to_lower_copy in the C locale radosgw runs in, which
// changes only ASCII letters.
func lowerASCII(s string) string {
	return strings.Map(func(c rune) rune {
		if 'A' <= c && c <= 'Z' {
			return c + 'a' - 'A'
		}
		return c
	}, s)
}

// query is RGWHTTPArgs::get: the last value of a repeated parameter, empty
// when absent.
func query(r *op.Request, name string) string {
	vs := r.Query[name]
	if len(vs) == 0 {
		return ""
	}
	return vs[len(vs)-1]
}

// hasQuery is RGWHTTPArgs::exists.
func hasQuery(r *op.Request, name string) bool {
	_, ok := r.Query[name]
	return ok
}
