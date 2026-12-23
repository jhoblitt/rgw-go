package op

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"iter"
	"maps"
	"slices"
	"strings"

	"github.com/jhoblitt/rgw-go/internal/denc"
	"github.com/jhoblitt/rgw-go/internal/sse"
)

// The names a write asks for encryption by, as crypt_attribute_map files
// them. EncryptionName is the algorithm's whole name and the prefix of the
// rest.
const (
	EncryptionName          = "x-amz-server-side-encryption"
	EncryptionKeyIDName     = EncryptionName + "-aws-kms-key-id"
	EncryptionBucketKeyName = EncryptionName + "-bucket-key-enabled"
	EncryptionContextName   = EncryptionName + "-context"
	// EncryptionCustomerPrefix starts SSE-C's names, and
	// CopySourceEncryptionPrefix those of the key a copy's source is
	// encrypted with.
	EncryptionCustomerPrefix   = EncryptionName + "-customer-"
	CopySourceEncryptionPrefix = "x-amz-copy-source-server-side-encryption"
)

// kmsNames are the names that say how to use KMS, in the order
// get_encryption_defaults refuses them in.
var kmsNames = [...]string{EncryptionKeyIDName, EncryptionBucketKeyName, EncryptionContextName}

const (
	algorithmAES256 = "AES256"
	algorithmKMS    = "aws:kms"
)

// The messages rgw_s3_prepare_encrypt sets for an algorithm that is neither
// aws:kms nor AES256 and for aws:kms without a key id
// (https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_crypt.cc#L1207-L1213
// and
// https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_crypt.cc#L1166-L1171 at v19.2.7,
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_crypt.cc#L1222-L1228
// and
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_crypt.cc#L1181-L1186 at v20.2.4),
// and rgw-go's own for an SSE-C name sent with no value.
const (
	EncryptionAlgorithmMessage     = "Server Side Encryption with KMS managed key requires HTTP header x-amz-server-side-encryption : aws:kms or AES256"
	EncryptionKeyIDMessage         = "Server Side Encryption with KMS managed key requires HTTP header x-amz-server-side-encryption-aws-kms-key-id"
	EncryptionEmptyCustomerMessage = "Requests specifying Server Side Encryption with Customer provided keys must not send a server-side-encryption-customer header with no value."
)

// Encryption is what a write is to be encrypted with, by its own names or
// its bucket's default, as EncryptionDefaults reads them. rgw-go has no key
// server and encrypts nothing, so every one that names an algorithm or a
// customer's key ends in a refusal, and a write goes on only for the zero
// Algorithm. The refusals come at three places, since radosgw makes them at
// three: RequestRefusal is what the request alone shows, DefaultRefusal what
// the bucket's default does, and Refusal both of those and then what
// rgw_s3_prepare_encrypt answers the rest.
type Encryption struct {
	// Algorithm is the request's x-amz-server-side-encryption, or the
	// default's when the request sends none, "" for no encryption. A default
	// that holds a KMS key id and no algorithm is one of aws:kms, where
	// radosgw stores the write in the clear (docs/differences.md, "A default
	// with a KMS key id and no algorithm is taken for aws:kms").
	Algorithm string
	// KeyID, BucketKeyEnabled and Context are the KMS settings from the place
	// the algorithm came from: a request that names one takes none of the
	// default's.
	KeyID            string
	BucketKeyEnabled bool
	Context          string

	request   error
	byDefault error
	// filled is the default that filled what the request left out.
	filled *sse.ServerSideEncryptionConfiguration
}

// customerPairRefusal is InvalidArgument for an SSE-C name beside another that
// starts x-amz-server-side-encryption
// (https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_rest_s3.cc#L165-L174 at v19.2.7,
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_rest_s3.cc#L162-L171 at v20.2.4).
func customerPairRefusal(names iter.Seq[string]) error {
	var customer, other bool
	for name := range names {
		if strings.HasPrefix(name, EncryptionCustomerPrefix) {
			customer = true
		} else if strings.HasPrefix(name, EncryptionName) {
			other = true
		}
	}
	if customer && other {
		return ErrInvalidArgument.WithMessage("Server side error - can't do sse-c & sse-kms|sse-s3")
	}
	return nil
}

// incompleteRefusal is InvalidArgument for the first of kmsNames in names that
// hold neither x-amz-server-side-encryption nor an SSE-C name
// (https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_rest_s3.cc#L217-L256 at v19.2.7,
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_rest_s3.cc#L214-L253 at v20.2.4).
func incompleteRefusal(names iter.Seq[string]) error {
	first := len(kmsNames)
	for name := range names {
		if name == EncryptionName || strings.HasPrefix(name, EncryptionCustomerPrefix) {
			return nil
		}
		if i := slices.Index(kmsNames[:], name); i >= 0 {
			first = min(first, i)
		}
	}
	if first == len(kmsNames) {
		return nil
	}
	return ErrInvalidArgument.WithMessage("incomplete rest sse parms: " + kmsNames[first] + " not valid without kms")
}

// EncryptionDefaults is get_encryption_defaults
// (https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_rest_s3.cc#L154-L272 at v19.2.7,
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_rest_s3.cc#L151-L269 at v20.2.4)
// for a write into r's bucket whose encryption names hold asked: SSE-C's
// names and x-amz-server-side-encryption leave the bucket's default unused, and
// otherwise it fills what the write is encrypted with.
// The error is the refusal of the request's names alone: customerPairRefusal's,
// incompleteRefusal's and that of one of kmsNames beside an algorithm other than
// aws:kms. The refusals that read the stored default, its bytes that do not
// decode among them, are DefaultRefusal's, which the caller answers once the
// requester is authorized, where radosgw's PutObject answers them before
// (docs/differences.md, "PutObject and CopyObject authorize a request before
// they read what the store holds for it"). radosgw decodes the default after it
// refuses an SSE-C name beside another and before it judges the names further,
// so with any other error the Encryption still holds a DefaultRefusal, for a
// caller that authorized the requester already to answer first.
func EncryptionDefaults(r *Request, asked map[string]string) (Encryption, error) {
	var e Encryption
	rule, err := storedEncryptionRule(r.BucketRec)
	if err != nil {
		e.byDefault = err
	}
	if len(asked) > 0 {
		if pair := customerPairRefusal(maps.Keys(asked)); pair != nil {
			return Encryption{}, pair
		}
		if incomplete := incompleteRefusal(maps.Keys(asked)); incomplete != nil {
			return e, incomplete
		}
		customer := false
		if customer, e.request = CustomerKeyRefusal(asked); customer {
			return e, nil
		}
	}
	if algorithm, named := asked[EncryptionName]; named {
		if algorithm == "" {
			e.request = ErrInvalidArgument.WithMessage(EncryptionAlgorithmMessage)
			return e, nil
		}
		if algorithm != algorithmKMS && slices.ContainsFunc(kmsNames[:], func(name string) bool { _, ok := asked[name]; return ok }) {
			return e, kmsSettingsRefusal(algorithm)
		}
		e.Algorithm, e.KeyID, e.Context = algorithm, asked[EncryptionKeyIDName], asked[EncryptionContextName]
		e.BucketKeyEnabled = strings.EqualFold(asked[EncryptionBucketKeyName], "true")
		return e, nil
	}
	if rule == nil || rule.Apply.SSEAlgorithm == "" && rule.Apply.KMSMasterKeyID == "" {
		return e, nil
	}
	e.filled = rule
	e.Algorithm, e.KeyID, e.BucketKeyEnabled = rule.Apply.SSEAlgorithm, rule.Apply.KMSMasterKeyID, rule.BucketKeyEnabled
	switch {
	case e.Algorithm == "":
		e.Algorithm = algorithmKMS
	case e.Algorithm != algorithmKMS && (e.KeyID != "" || e.BucketKeyEnabled):
		e.byDefault = kmsSettingsRefusal(e.Algorithm)
	}
	return e, nil
}

// CustomerKeyRefusal reports whether asked holds an SSE-C name, and refuses a
// value of one, or of a name of a copy source's key: rgw-go implements no
// SSE-C yet, so NotImplemented. SSE-C names all sent empty are
// InvalidArgument, where radosgw stores the write in the clear
// (docs/differences.md), so every write that names one is refused.
func CustomerKeyRefusal(asked map[string]string) (customer bool, refusal error) {
	for name, value := range asked {
		isCustomer := strings.HasPrefix(name, EncryptionCustomerPrefix)
		customer = customer || isCustomer
		if value != "" && (isCustomer || strings.HasPrefix(name, CopySourceEncryptionPrefix)) {
			refusal = fmt.Errorf("%w: server-side encryption with customer keys is not served yet", ErrNotImplemented)
		}
	}
	if customer && refusal == nil {
		refusal = ErrInvalidArgument.WithMessage(EncryptionEmptyCustomerMessage)
	}
	return customer, refusal
}

// kmsSettingsRefusal is get_encryption_defaults' refusal of a KMS setting
// beside an algorithm other than aws:kms.
func kmsSettingsRefusal(algorithm string) error {
	return ErrInvalidArgument.WithMessage("algorithm <" + algorithm + "> but got sse-kms attributes")
}

// storedEncryptionRule is the rule of rec's default encryption, nil for none,
// and InvalidArgument for one that does not decode
// (https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_rest_s3.cc#L176-L193 at v19.2.7,
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_rest_s3.cc#L173-L190 at v20.2.4).
func storedEncryptionRule(rec *BucketRecord) (*sse.ServerSideEncryptionConfiguration, error) {
	b, ok := rec.Attrs[AttrBucketEncryption]
	if !ok {
		return nil, nil //nolint:nilnil // no default is no rule, and no error
	}
	d := denc.NewDecoder(b)
	c := sse.DecodeBucketEncryptionConfig(d)
	if d.Err() != nil {
		return nil, ErrInvalidArgument.WithMessage("Server side error - can't decode bucket_encryption_conf")
	}
	return c.Rule, nil
}

// CryptAttrs is crypt_attribute_map as get_encryption_defaults leaves it,
// for Request.CryptAttrs: sent, the settings the write takes from its request,
// with those the bucket's default filled. It is sent itself when none were.
// A default without an algorithm adds none, though Algorithm is then aws:kms,
// so that a policy that requires one refuses the write, as radosgw's does.
func (e Encryption) CryptAttrs(sent map[string]string) map[string]string {
	if e.filled == nil {
		return sent
	}
	attrs := make(map[string]string, len(sent)+len(kmsNames))
	maps.Copy(attrs, sent)
	if v := e.filled.Apply.SSEAlgorithm; v != "" {
		attrs[EncryptionName] = v
	}
	if v := e.filled.Apply.KMSMasterKeyID; v != "" {
		attrs[EncryptionKeyIDName] = v
	}
	if e.filled.BucketKeyEnabled {
		attrs[EncryptionBucketKeyName] = "true"
	}
	return attrs
}

// RequestRefusal is the refusal the request's values alone show: a customer's
// key, and an SSE-C name or x-amz-server-side-encryption sent with no value.
func (e Encryption) RequestRefusal() error { return e.request }

// DefaultRefusal is get_encryption_defaults' refusal of the bucket's default:
// one that does not decode, whatever the request names, and one that holds a
// KMS key id or a bucket key beside an algorithm other than aws:kms, which a
// request that names an algorithm does not meet.
func (e Encryption) DefaultRefusal() error { return e.byDefault }

// Refusal is every refusal of e, nil when the write is to be stored in the
// clear: RequestRefusal, DefaultRefusal, and what rgw_s3_prepare_encrypt
// answers an algorithm without a key server
// (https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_crypt.cc#L1147-L1254 at v19.2.7,
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_crypt.cc#L1162-L1269 at v20.2.4),
// each recorded from a radosgw of the release (docs/exclusions.md, "What
// radosgw answers without a key server"). rgw_crypt_require_ssl refuses a
// request that is not secure first, for every algorithm on Squid and for
// aws:kms alone on Tentacle. secure is rgw_transport_is_secure, nil for never,
// and is called only for those, since it reads options.
func (e Encryption) Refusal(r *Request, secure func(*Request) bool) error {
	switch {
	case e.request != nil:
		return e.request
	case e.byDefault != nil:
		return e.byDefault
	case e.Algorithm == "":
		return nil
	}
	if e.Algorithm == algorithmKMS || r.Env.Zone.Release() < denc.Tentacle {
		if err := requireSSL(r, secure != nil && secure(r)); err != nil {
			return err
		}
	}
	switch e.Algorithm {
	case algorithmKMS:
		if err := contextRefusal(e.Context); err != nil {
			return err
		}
		if e.KeyID == "" {
			return ErrInvalidArgument.WithMessage(EncryptionKeyIDMessage)
		}
		return ErrInvalidArgument.WithMessage("Failed to retrieve the actual key, kms-keyid: " + e.KeyID)
	case algorithmAES256:
		return fmt.Errorf("%w: no key server for SSE-S3", ErrInvalidArgument)
	default:
		return ErrInvalidArgument.WithMessage(EncryptionAlgorithmMessage)
	}
}

// PartRefusal is Refusal for a part of an upload without a crypt mode.
//
// A part that names nothing is stored in the clear under any default
// DefaultRefusal passes, as radosgw stores it: a bucket's default applies when
// an upload is created, not to one already under way. rgw-go creates no upload
// under a default that names an encryption, so this one began before its
// bucket had that default, or on a radosgw that takes a default of a KMS key
// id alone for none. The policies see that such a part names nothing, and one
// that requires encryption refuses it (Request.CryptAttrs).
//
// One that names an algorithm is refused as a PutObject is, where radosgw
// ignores the name and stores the part in the clear
// (https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_rest_s3.cc#L2859-L2876 at v19.2.7,
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_rest_s3.cc#L2984-L3002 at v20.2.4;
// docs/differences.md, "A part that names an algorithm is refused when its
// upload is not encrypted").
func (e Encryption) PartRefusal(r *Request, secure func(*Request) bool) error {
	if e.request == nil && e.filled != nil {
		return e.byDefault
	}
	return e.Refusal(r, secure)
}

// encryptionOf is what a write is to be encrypted with: named, what its
// request asks for, and without one what the bucket's default does.
func encryptionOf(r *Request, named *Encryption) (Encryption, error) {
	if named != nil {
		return *named, nil
	}
	return EncryptionDefaults(r, nil)
}

// contextRefusal is make_canonical_context's refusal, InvalidRequest, of an
// encryption context
// (https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_crypt.cc#L220-L291 at v19.2.7,
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_crypt.cc#L220-L291 at v20.2.4):
// one that is not base64, holds no single JSON value, is not an object or
// holds a number. An empty one passes. The JSON is read by encoding/json, not
// by rapidjson, so which refusal a malformed one gets, and its offset and
// reason, can differ (docs/differences.md, "An encryption context that cannot
// be read is refused with rgw-go's own reason"). It is read a token at a time,
// since json.Unmarshal, like radosgw, calls itself for each level the client
// nests (docs/ceph-upstream-bugs.md, "A deeply nested encryption context
// overflows radosgw's stack").
func contextRefusal(context string) error {
	raw, ok := fromBase64(context)
	switch {
	case !ok:
		return ErrInvalidRequest.WithMessage("bad context: attempt to decode a value not in base64 char set")
	case len(raw) == 0:
		return nil
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var object, number bool
	for depth, first := 0, true; first || depth > 0; first = false {
		tok, err := dec.Token()
		if err != nil {
			return ErrInvalidRequest.WithMessage("bad context: " + parseReason(len(raw), err))
		}
		switch tok := tok.(type) {
		case json.Delim:
			switch tok {
			case '{', '[':
				depth++
			default:
				depth--
			}
			object = object || first && tok == '{'
		case json.Number:
			number = true
		}
	}
	if rest := bytes.TrimLeft(raw[dec.InputOffset():], " \t\r\n"); len(rest) > 0 {
		return ErrInvalidRequest.WithMessage("bad context: " + unreadReason(len(raw)-len(rest)))
	}
	switch {
	case !object:
		return ErrInvalidRequest.WithMessage("context: internal error adding defaults")
	case number:
		return ErrInvalidRequest.WithMessage("context: can't make canonical")
	}
	return nil
}

// parseReason words err, the refusal of size bytes as JSON, as
// make_canonical_context does: how far the parser read when bytes are left, and
// otherwise its error where the input ends.
func parseReason(size int, err error) string {
	if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
		return fmt.Sprintf("parse error: @ %d Invalid value.", size)
	}
	read := 0
	if bad, ok := errors.AsType[*json.SyntaxError](err); ok {
		read = max(int(bad.Offset)-1, 0)
	}
	return unreadReason(read)
}

func unreadReason(read int) string {
	return fmt.Sprintf("did not consume all of input: @ %d", read)
}
