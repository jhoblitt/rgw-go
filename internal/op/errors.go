package op

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"syscall"

	"github.com/jhoblitt/rgw-go/internal/radosclient"
)

// Error is radosgw's rgw_err: the S3 error code, its HTTP status and an
// optional message. Sentinels are compared with errors.Is, which matches the
// code and status and ignores the message, so an op may return
// ErrX.WithMessage("...") and callers still match ErrX.
type Error struct {
	Code    string
	Status  int
	Message string
	// Errno is the magnitude of rgw_err::ret radosgw would carry: an errno or
	// an ERR_* number from rgw_common.h. Run's admin override is decided on it.
	Errno int
}

func (e *Error) Error() string {
	if e.Message == "" {
		return e.Code
	}
	return e.Code + ": " + e.Message
}

// Is reports whether target is an *Error with the same code and status. The
// sentinels that reproduce radosgw's duplicate table rows (InvalidRequest/400,
// AccessDenied/403, NoSuchEntity/404, NoSuchCORSConfiguration/404) therefore
// match one another; Errno tells them apart.
func (e *Error) Is(target error) bool {
	t, ok := target.(*Error)
	return ok && t.Code == e.Code && t.Status == e.Status
}

// WithMessage returns a copy of e carrying msg as its message.
func (e *Error) WithMessage(msg string) *Error {
	c := *e
	c.Message = msg
	return &c
}

// The S3 error set, one sentinel per row of radosgw's rgw_http_s3_errors at
// v19.2.6
// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/rgw_common.cc#L51-L144)
// and v20.2.4
// (https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_common.cc#L52-L146,
// which adds only RestoreAlreadyInProgress), with the ret values of
// rgw_common.h. Four rows share a sentinel with the row of the same code and
// status: EPERM (ErrAccessDenied), EBUSY (ErrServiceUnavailable),
// ERR_ZERO_IN_URL (ErrInvalidRequest) and EDQUOT (ErrInsufficientCapacity).
// Of the rows ceph main added later, v21.1.2's three for ownership controls
// are here, AccessControlListNotSupported 2227,
// InvalidBucketAclWithObjectOwnership 2228 and OwnershipControlsNotFoundError
// 2229
// (https://github.com/ceph/ceph/blob/v21.1.2/src/rgw/rgw_common.cc#L142-L144 at v21.1.2),
// since rgw-go serves ownership controls on both releases; ExpiredToken 2501
// and BucketSuspended 2101 are absent, as no floor release can emit them.
// ErrUnknown is no row but set_req_state_err's fallback for a ret the table
// lacks.
var (
	ErrPermanentRedirect            = &Error{Code: "PermanentRedirect", Status: 301, Errno: 2024}
	ErrWebsiteRedirect              = &Error{Code: "WebsiteRedirect", Status: 301, Errno: 2038}
	ErrNotModified                  = &Error{Code: "NotModified", Status: 304, Errno: 2016}
	ErrInvalidArgument              = &Error{Code: "InvalidArgument", Status: 400, Errno: 22}
	ErrInvalidRequest               = &Error{Code: "InvalidRequest", Status: 400, Errno: 2021}
	ErrInvalidDigest                = &Error{Code: "InvalidDigest", Status: 400, Errno: 2004}
	ErrBadDigest                    = &Error{Code: "BadDigest", Status: 400, Errno: 2005}
	ErrInvalidLocationConstraint    = &Error{Code: "InvalidLocationConstraint", Status: 400, Errno: 2208}
	ErrIllegalLocationConstraint    = &Error{Code: "IllegalLocationConstraintException", Status: 400, Errno: 2226}
	ErrZonegroupPlacementMisconfig  = &Error{Code: "ZonegroupDefaultPlacementMisconfiguration", Status: 400, Errno: 2213}
	ErrInvalidBucketName            = &Error{Code: "InvalidBucketName", Status: 400, Errno: 2000}
	ErrInvalidObjectName            = &Error{Code: "InvalidObjectName", Status: 400, Errno: 2001}
	ErrUnresolvableGrantByEmail     = &Error{Code: "UnresolvableGrantByEmailAddress", Status: 400, Errno: 2006}
	ErrInvalidPart                  = &Error{Code: "InvalidPart", Status: 400, Errno: 2007}
	ErrInvalidPartOrder             = &Error{Code: "InvalidPartOrder", Status: 400, Errno: 2008}
	ErrRequestTimeout               = &Error{Code: "RequestTimeout", Status: 400, Errno: 2010}
	ErrEntityTooLarge               = &Error{Code: "EntityTooLarge", Status: 400, Errno: 2019}
	ErrEntityTooSmall               = &Error{Code: "EntityTooSmall", Status: 400, Errno: 2022}
	ErrTooManyBuckets               = &Error{Code: "TooManyBuckets", Status: 400, Errno: 2020}
	ErrMalformedXML                 = &Error{Code: "MalformedXML", Status: 400, Errno: 2029}
	ErrContentSHA256Mismatch        = &Error{Code: "XAmzContentSHA256Mismatch", Status: 400, Errno: 2040}
	ErrMalformedPolicy              = &Error{Code: "MalformedPolicyDocument", Status: 400, Errno: 2204}
	ErrInvalidTag                   = &Error{Code: "InvalidTag", Status: 400, Errno: 2210}
	ErrMalformedACL                 = &Error{Code: "MalformedACLError", Status: 400, Errno: 2212}
	ErrInvalidCORSRules             = &Error{Code: "InvalidRequest", Status: 400, Errno: 2215}
	ErrInvalidWebsiteRoutingRules   = &Error{Code: "InvalidRequest", Status: 400, Errno: 2217}
	ErrInvalidEncryptionAlgorithm   = &Error{Code: "InvalidEncryptionAlgorithmError", Status: 400, Errno: 2214}
	ErrInvalidRetentionPeriod       = &Error{Code: "InvalidRetentionPeriod", Status: 400, Errno: 2047}
	ErrInvalidSecretKey             = &Error{Code: "InvalidSecretKey", Status: 400, Errno: 2034}
	ErrInvalidKeyType               = &Error{Code: "InvalidKeyType", Status: 400, Errno: 2035}
	ErrInvalidCapability            = &Error{Code: "InvalidCapability", Status: 400, Errno: 2036}
	ErrInvalidTenantName            = &Error{Code: "InvalidTenantName", Status: 400, Errno: 2037}
	ErrACLsNotSupported             = &Error{Code: "AccessControlListNotSupported", Status: 400, Errno: 2227}
	ErrInvalidBucketACL             = &Error{Code: "InvalidBucketAclWithObjectOwnership", Status: 400, Errno: 2228}
	ErrAccessDenied                 = &Error{Code: "AccessDenied", Status: 403, Errno: 13}
	ErrMFARequired                  = &Error{Code: "AccessDenied", Status: 403, Errno: 2044}
	ErrAuthorization                = &Error{Code: "AuthorizationError", Status: 403, Errno: 2225}
	ErrSignatureDoesNotMatch        = &Error{Code: "SignatureDoesNotMatch", Status: 403, Errno: 2027}
	ErrInvalidAccessKeyID           = &Error{Code: "InvalidAccessKeyId", Status: 403, Errno: 2028}
	ErrUserSuspended                = &Error{Code: "UserSuspended", Status: 403, Errno: 2100}
	ErrRequestTimeTooSkewed         = &Error{Code: "RequestTimeTooSkewed", Status: 403, Errno: 2012}
	ErrQuotaExceeded                = &Error{Code: "QuotaExceeded", Status: 403, Errno: 2026}
	ErrInvalidObjectState           = &Error{Code: "InvalidObjectState", Status: 403, Errno: 2222}
	ErrNoSuchKey                    = &Error{Code: "NoSuchKey", Status: 404, Errno: 2}
	ErrNoSuchBucket                 = &Error{Code: "NoSuchBucket", Status: 404, Errno: 2002}
	ErrNoSuchWebsiteConfiguration   = &Error{Code: "NoSuchWebsiteConfiguration", Status: 404, Errno: 2039}
	ErrNoSuchUpload                 = &Error{Code: "NoSuchUpload", Status: 404, Errno: 2009}
	ErrNotFound                     = &Error{Code: "NotFound", Status: 404, Errno: 2023}
	ErrNoSuchLifecycleConfiguration = &Error{Code: "NoSuchLifecycleConfiguration", Status: 404, Errno: 2041}
	ErrNoSuchBucketPolicy           = &Error{Code: "NoSuchBucketPolicy", Status: 404, Errno: 2207}
	ErrNoSuchUser                   = &Error{Code: "NoSuchUser", Status: 404, Errno: 2042}
	ErrNoRoleFound                  = &Error{Code: "NoSuchEntity", Status: 404, Errno: 2205}
	ErrNoCORSFound                  = &Error{Code: "NoSuchCORSConfiguration", Status: 404, Errno: 2216}
	ErrNoSuchSubUser                = &Error{Code: "NoSuchSubUser", Status: 404, Errno: 2043}
	ErrNoSuchEntity                 = &Error{Code: "NoSuchEntity", Status: 404, Errno: 2301}
	ErrNoSuchCORSConfiguration      = &Error{Code: "NoSuchCORSConfiguration", Status: 404, Errno: 2045}
	ErrNoSuchObjectLockConfig       = &Error{Code: "ObjectLockConfigurationNotFoundError", Status: 404, Errno: 2046}
	ErrNoSuchTagSet                 = &Error{Code: "NoSuchTagSet", Status: 404, Errno: 2402}
	ErrNoSuchBucketEncryption       = &Error{Code: "ServerSideEncryptionConfigurationNotFoundError", Status: 404, Errno: 2048}
	ErrNoSuchPublicAccessBlock      = &Error{Code: "NoSuchPublicAccessBlockConfiguration", Status: 404, Errno: 2049}
	ErrNoSuchOwnershipControls      = &Error{Code: "OwnershipControlsNotFoundError", Status: 404, Errno: 2229}
	ErrMethodNotAllowed             = &Error{Code: "MethodNotAllowed", Status: 405, Errno: 2003}
	ErrRequestTimedOut              = &Error{Code: "RequestTimeout", Status: 408, Errno: 110}
	ErrBucketAlreadyExists          = &Error{Code: "BucketAlreadyExists", Status: 409, Errno: 17}
	ErrUserAlreadyExists            = &Error{Code: "UserAlreadyExists", Status: 409, Errno: 2030}
	ErrEmailExists                  = &Error{Code: "EmailExists", Status: 409, Errno: 2032}
	ErrKeyExists                    = &Error{Code: "KeyExists", Status: 409, Errno: 2033}
	ErrTagConflict                  = &Error{Code: "OperationAborted", Status: 409, Errno: 2209}
	ErrPositionNotEqualToLength     = &Error{Code: "PositionNotEqualToLength", Status: 409, Errno: 2219}
	ErrObjectNotAppendable          = &Error{Code: "ObjectNotAppendable", Status: 409, Errno: 2220}
	ErrInvalidBucketState           = &Error{Code: "InvalidBucketState", Status: 409, Errno: 2221}
	ErrBucketNotEmpty               = &Error{Code: "BucketNotEmpty", Status: 409, Errno: 39}
	ErrLimitExceeded                = &Error{Code: "LimitExceeded", Status: 409, Errno: 2302}
	ErrAccountAlreadyExists         = &Error{Code: "AccountAlreadyExists", Status: 409, Errno: 2403}
	ErrRestoreAlreadyInProgress     = &Error{Code: "RestoreAlreadyInProgress", Status: 409, Errno: 2500} // v20.2.4 only (https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_common.h#L364, table row https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_common.cc#L142); no Squid row
	ErrConcurrentModification       = &Error{Code: "ConcurrentModification", Status: 409, Errno: 125}
	ErrMissingContentLength         = &Error{Code: "MissingContentLength", Status: 411, Errno: 2011}
	ErrPreconditionFailed           = &Error{Code: "PreconditionFailed", Status: 412, Errno: 2015}
	ErrInvalidRange                 = &Error{Code: "InvalidRange", Status: 416, Errno: 34}
	ErrUnprocessableEntity          = &Error{Code: "UnprocessableEntity", Status: 422, Errno: 2018}
	ErrLocked                       = &Error{Code: "Locked", Status: 423, Errno: 2025}
	ErrInternalError                = &Error{Code: "InternalError", Status: 500, Errno: 2200}
	ErrUnknown                      = &Error{Code: "UnknownError", Status: 500, Errno: 0}
	ErrNotImplemented               = &Error{Code: "NotImplemented", Status: 501, Errno: 2201}
	ErrServiceUnavailable           = &Error{Code: "ServiceUnavailable", Status: 503, Errno: 2202}
	ErrSlowDown                     = &Error{Code: "SlowDown", Status: 503, Errno: 2218}
	ErrInsufficientCapacity         = &Error{Code: "InsufficientCapacity", Status: 507, Errno: 28}
)

// ErrMetadataNameTooLong is the S3 answer to rgw_get_request_metadata's
// -ENAMETOOLONG, a metadata header whose attr name passes
// rgw_max_attr_name_len
// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/rgw_op.h#L2203-L2206 at v19.2.6,
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_op.h#L2377-L2381 at v20.2.4).
// Only radosgw's Swift table names it, "Metadata name too long"
// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/rgw_common.cc#L149 at v19.2.6,
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_common.cc#L151 at v20.2.4);
// for S3, set_req_state_err finds no row and answers UnknownError
// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/rgw_common.cc#L322-L354 at v19.2.6,
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_common.cc#L332-L367 at v20.2.4).
// It is no row of the S3 table, so Errors leaves it out.
var ErrMetadataNameTooLong = &Error{Code: "UnknownError", Status: 500, Errno: int(syscall.ENAMETOOLONG)}

// ErrNoSuchReplication is Amazon S3's answer to GetBucketReplication for a
// bucket without a replication configuration
// (https://docs.aws.amazon.com/AmazonS3/latest/API/ErrorResponses.html#ReplicationErrorCodeList).
// The message is the one moto's S3 sends
// (https://github.com/getmoto/moto/blob/master/moto/s3/exceptions.py). No
// radosgw has the error, so Errors leaves it out, and its errno is the
// -ENOENT radosgw's ops return for a configuration a bucket lacks.
var ErrNoSuchReplication = &Error{
	Code: "ReplicationConfigurationNotFoundError", Status: 404,
	Message: "The replication configuration was not found", Errno: int(syscall.ENOENT),
}

// ErrConditionalRequestConflict is Amazon S3's answer to a conditional write
// that another request's change of the key came between
// (https://github.com/aws/aws-sdk-go-v2/blob/service/s3/v1.99.0/service/s3/api_op_CopyObject.go#L523-L549),
// here a CopyObject's (DestConditions). No radosgw has the error, so Errors
// leaves it out, and its errno is that of ErrConcurrentModification.
var ErrConditionalRequestConflict = &Error{
	Code: "ConditionalRequestConflict", Status: 409,
	Message: "The conditional request cannot succeed due to a conflicting operation against this resource.",
	Errno:   int(syscall.ECANCELED),
}

// ErrCompletionInProgress is the answer to a CompleteMultipartUpload whose
// RGWCompleteMultipart lock cannot be taken, because another completion holds
// it or because the upload's meta object is gone and no earlier completion
// explains that
// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/rgw_op.cc#L6435-L6446 at v19.2.6,
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_op.cc#L7249-L7260 at v20.2.4).
// It is an InternalError by message only, so it matches ErrInternalError.
var ErrCompletionInProgress = ErrInternalError.WithMessage("This multipart completion is already in progress")

// ErrVersioningSet is a delete's answer, with nothing removed, when the
// bucket's stored record, read again because the key's head is an OLH head or a
// removal was refused, has versioning, MFA delete or object lock set otherwise
// than the record the delete was given. It is an
// ErrConcurrentModification to a caller that goes no further, and
// deleteUnderLock makes the delete again under the stored record.
var ErrVersioningSet = fmt.Errorf("%w: the bucket's versioning or object lock was set since its record was read", ErrConcurrentModification)

// ErrCopySourceChanged marks the answer of a copy onto itself whose head write,
// or whose read of the source's data, was refused because the head is not the
// one its source was read from:
// ErrConcurrentModification for one replaced, ErrNoSuchKey for one gone.
// Nothing of the copy is left. CopyObject.Execute copies again from the source
// as it is by then.
var ErrCopySourceChanged = errors.New("the copy's source, which it writes over, changed since it was read")

// ErrLockUnchecked is the answer of a write given no OverwriteCheck, with
// nothing written, when the version it would replace carries a retention or a
// legal hold, and a delete's answer, with nothing removed, when the version
// it would remove for good carries a retention or a legal hold and the bucket's
// record it was given has no object lock, so that its caller checked none: the
// record may be older than the lock. deleteUnderLock decides the delete again on
// the stored record. Unlike ErrVersioningSet it is no ErrConcurrentModification,
// which DeleteObject answers as a success.
var ErrLockUnchecked = fmt.Errorf("%w: the version carries an object lock that the request has not checked", ErrSlowDown)

// Errors returns every sentinel above, for tests and for the ops log's table.
func Errors() []*Error { return slices.Clone(errorSet) }

var errorSet = []*Error{
	ErrPermanentRedirect, ErrWebsiteRedirect, ErrNotModified,
	ErrInvalidArgument, ErrInvalidRequest, ErrInvalidDigest, ErrBadDigest,
	ErrInvalidLocationConstraint, ErrIllegalLocationConstraint, ErrZonegroupPlacementMisconfig,
	ErrInvalidBucketName, ErrInvalidObjectName, ErrUnresolvableGrantByEmail,
	ErrInvalidPart, ErrInvalidPartOrder, ErrRequestTimeout, ErrEntityTooLarge, ErrEntityTooSmall,
	ErrTooManyBuckets, ErrMalformedXML, ErrContentSHA256Mismatch, ErrMalformedPolicy, ErrInvalidTag,
	ErrMalformedACL, ErrInvalidCORSRules, ErrInvalidWebsiteRoutingRules, ErrInvalidEncryptionAlgorithm,
	ErrInvalidRetentionPeriod, ErrInvalidSecretKey, ErrInvalidKeyType, ErrInvalidCapability,
	ErrInvalidTenantName, ErrACLsNotSupported, ErrInvalidBucketACL,
	ErrAccessDenied, ErrMFARequired, ErrAuthorization, ErrSignatureDoesNotMatch, ErrInvalidAccessKeyID,
	ErrUserSuspended, ErrRequestTimeTooSkewed, ErrQuotaExceeded, ErrInvalidObjectState,
	ErrNoSuchKey, ErrNoSuchBucket, ErrNoSuchWebsiteConfiguration, ErrNoSuchUpload, ErrNotFound,
	ErrNoSuchLifecycleConfiguration, ErrNoSuchBucketPolicy, ErrNoSuchUser, ErrNoRoleFound, ErrNoCORSFound,
	ErrNoSuchSubUser, ErrNoSuchEntity, ErrNoSuchCORSConfiguration, ErrNoSuchObjectLockConfig,
	ErrNoSuchTagSet, ErrNoSuchBucketEncryption, ErrNoSuchPublicAccessBlock, ErrNoSuchOwnershipControls,
	ErrMethodNotAllowed, ErrRequestTimedOut,
	ErrBucketAlreadyExists, ErrUserAlreadyExists, ErrEmailExists, ErrKeyExists, ErrTagConflict,
	ErrPositionNotEqualToLength, ErrObjectNotAppendable, ErrInvalidBucketState, ErrBucketNotEmpty,
	ErrLimitExceeded, ErrAccountAlreadyExists, ErrRestoreAlreadyInProgress, ErrConcurrentModification,
	ErrMissingContentLength, ErrPreconditionFailed, ErrInvalidRange, ErrUnprocessableEntity, ErrLocked,
	ErrInternalError, ErrUnknown, ErrNotImplemented, ErrServiceUnavailable, ErrSlowDown,
	ErrInsufficientCapacity,
}

// errZeroInURL is ERR_ZERO_IN_URL, the one folded row whose ret no sentinel
// carries and syscall does not name.
const errZeroInURL = 2211

// byErrno is rgw_http_s3_errors keyed as search_err looks it up: by the
// magnitude of the ret value, the folded rows included.
var byErrno = func() map[int]*Error {
	m := make(map[int]*Error, len(errorSet)+4)
	for _, e := range errorSet {
		m[e.Errno] = e
	}
	m[int(syscall.EPERM)] = ErrAccessDenied
	m[int(syscall.EBUSY)] = ErrServiceUnavailable
	m[int(syscall.EDQUOT)] = ErrInsufficientCapacity
	m[errZeroInURL] = ErrInvalidRequest
	return m
}()

// AsError returns the *Error in err's chain. An error that carries none is a
// bug in an op and renders as InternalError; a context error renders as the
// 408 RequestTimeout, which is what a client that is still connected sees.
// A context deadline is a store call timing out, which radosgw meets as
// librados's -ETIMEDOUT
// (https://github.com/ceph/ceph/blob/v19.2.6/src/osdc/Objecter.cc#L2323 at v19.2.6,
// https://github.com/ceph/ceph/blob/v20.2.4/src/osdc/Objecter.cc#L2391 at v20.2.4,
// with rados_osd_op_timeout set), that row
// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/rgw_common.cc#L112 at v19.2.6,
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_common.cc#L113 at v20.2.4);
// ERR_REQUEST_TIMEOUT's RequestTimeout is a 400
// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/rgw_common.cc#L73,
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_common.cc#L74)
// radosgw answers a PutObject body shorter than its Content-Length with
// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/rgw_op.cc#L4430-L4431 at v19.2.6,
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_op.cc#L4662-L4663 at v20.2.4).
func AsError(err error) *Error {
	if e, ok := errors.AsType[*Error](err); ok {
		return e
	}
	if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) {
		return ErrRequestTimedOut
	}
	return ErrInternalError
}

// ClientGone reports whether err ends a request whose client went away: a
// canceled context, while ctx, the request's own, is canceled too. net/http
// cancels a request's context once a read on its connection fails, which it
// takes for a dead connection (net/http/server.go:803-821 at go1.27.1), or
// once the drain closes the connection, so a response would reach no one.
// radosgw notices such a client only when a read or write on its socket
// fails; it logs a failed write and goes on (dump_status,
// https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/rgw_rest.cc#L289-L301 at v19.2.6
// and v20.2.4), then ends the connection
// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/rgw_asio_frontend.cc#L350-L355 at v19.2.6,
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_asio_frontend.cc#L360-L365 at v20.2.4).
func ClientGone(ctx context.Context, err error) bool {
	return errors.Is(err, context.Canceled) && errors.Is(ctx.Err(), context.Canceled)
}

// ErrorCode is the code of the S3 error AsError maps err to, a context error
// included, for a log that must not carry err's text: a store's error names
// the object it read, and the object a lookup by a request's access key reads
// is named by that key. The code is the sentinel's that the error matches,
// so nothing of err flows into the log; an error matching no sentinel is
// InternalError.
func ErrorCode(err error) string {
	e := AsError(err)
	for _, s := range errorSet {
		if e.Is(s) {
			return s.Code
		}
	}
	return ErrInternalError.Code
}

// EndForGoneClient reports whether err ends a request whose client went away
// (ClientGone), and then records the status err maps to on r unless the
// response has started, and logs the end at debug under the route's name and
// err's code alone: a store's error names the object it read, which for a
// lookup by access key or email is that key or email. After it reports true
// the protocol handler writes nothing more and ends the connection.
func EndForGoneClient(ctx context.Context, r *Request, started bool, route string, err error) bool {
	if !ClientGone(ctx, err) {
		return false
	}
	if !started {
		r.Status = AsError(err).Status
	}
	slog.DebugContext(ctx, "client went away", slog.String("op", route), slog.String("code", ErrorCode(err)))
	return true
}

// FromRADOS maps a seam error to the S3 error radosgw's rgw_http_s3_errors
// table implies for scope: ENOENT is NoSuchBucket in a bucket op, NoSuchKey in
// an object op, NoSuchUser and NoSuchUpload likewise, and radosgw's own ENOENT
// row (NoSuchKey) otherwise; EEXIST is UserAlreadyExists for a user and the
// table's BucketAlreadyExists row otherwise. Every other errno is the table's
// row for it, ECANCELED the 409 ConcurrentModification row
// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/rgw_common.cc#L141 at v19.2.6,
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_common.cc#L143 at v20.2.4).
// An errno the table does not list, ERR_BUSY_RESHARDING among them, is
// UnknownError, as set_req_state_err resorts to
// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/rgw_common.cc#L322-L354 at v19.2.6);
// a failure that carries no errno, the seam's local errors among them, is
// InternalError. The result wraps both the S3 error and err, so errors.Is
// matches either and the RADOS cause reaches the log; an err that already
// carries an *Error is returned unchanged.
func FromRADOS(err error, scope Scope) error {
	if err == nil {
		return nil
	}
	if errors.As(err, new(*Error)) {
		return err
	}
	var mapped *Error
	switch {
	case errors.Is(err, radosclient.ErrNotFound):
		mapped = notFound(scope)
	case errors.Is(err, radosclient.ErrExists):
		mapped = ErrBucketAlreadyExists
		if scope == ScopeUser {
			mapped = ErrUserAlreadyExists
		}
	case errors.Is(err, radosclient.ErrPermission):
		mapped = ErrAccessDenied
	case errors.Is(err, radosclient.ErrInvalid):
		mapped = ErrInvalidArgument
	case errors.Is(err, radosclient.ErrRange):
		mapped = ErrInvalidRange
	case errors.Is(err, radosclient.ErrTimedOut):
		mapped = ErrRequestTimedOut
	case errors.Is(err, radosclient.ErrNoSpace):
		mapped = ErrInsufficientCapacity
	case errors.Is(err, radosclient.ErrCanceled):
		mapped = ErrConcurrentModification
	case errors.Is(err, radosclient.ErrBusyResharding), errors.Is(err, radosclient.ErrNoData),
		errors.Is(err, radosclient.ErrTooBig), errors.Is(err, radosclient.ErrNotSupported):
		mapped = ErrUnknown
	case errors.Is(err, context.DeadlineExceeded), errors.Is(err, context.Canceled):
		mapped = ErrRequestTimedOut
	default:
		mapped = ErrInternalError
		if re, ok := errors.AsType[*radosclient.Error](err); ok {
			mapped = fromErrno(re.Errno)
		}
	}
	return fmt.Errorf("%w: %w", mapped, err)
}

func notFound(scope Scope) *Error {
	switch scope {
	case ScopeBucket:
		return ErrNoSuchBucket
	case ScopeUser:
		return ErrNoSuchUser
	case ScopeUpload:
		return ErrNoSuchUpload
	default:
		return ErrNoSuchKey
	}
}

// fromErrno is search_err over rgw_http_s3_errors for a librados return code,
// UnknownError when the table lacks it.
func fromErrno(errno int32) *Error {
	n := int(errno)
	if n < 0 {
		n = -n
	}
	if e, ok := byErrno[n]; ok {
		return e
	}
	return ErrUnknown
}
