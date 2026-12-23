package s3

import (
	"maps"
	"slices"
	"strings"

	"github.com/jhoblitt/rgw-go/internal/op"
)

// askedEncryption is what r's encryption names ask of a write: asked is each
// name with the value that counts, for op.EncryptionDefaults to judge, and
// sent the settings the write takes and its policy environment sees, for
// Request.CryptAttrs. Both are nil when r names nothing.
//
// The headers are those init_meta_info files in crypt_attribute_map, and a
// copy source's SSE-C names, which say the client holds a key. Of several
// instances of a name the last with a value counts, so that an empty one
// never hides it, where radosgw keeps the last of any
// (https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_env.cc#L22-L25 at v19.2.7
// and v20.2.4).
//
// readsQuery is whether the write runs map_qs_metadata, which sets the query's
// names over the headers'. Where it does not, radosgw ignores a query that
// names an encryption and stores the write in the clear, so asked holds the
// query's names all the same when one of them asks (queryEncryption;
// docs/differences.md, "Encryption named in the query of a write whose query
// radosgw ignores is refused"), and sent does not. On a route whose signature
// leaves those names out (op.AuthRoute.ReadsQueryEncryption) the query only
// refuses: a header's value stands before it, asked takes no KMS setting from
// it, and sent nothing.
func askedEncryption(r *op.Request, readsQuery bool) (asked, sent map[string]string) {
	for k, vs := range r.Header {
		if len(vs) == 0 || !hasPrefixFold(k, cryptPrefix) && !hasPrefixFold(k, copySourceCryptPrefix) {
			continue
		}
		if sent == nil {
			sent = map[string]string{}
		}
		if name, v := lowerASCIIString(k), lastValue(vs); v != "" || sent[name] == "" {
			sent[name] = v
		}
	}
	query := queryEncryption(r.RawQuery, readsQuery)
	if len(query) == 0 {
		return sent, sent
	}
	signed := r.AuthRoute.ReadsQueryEncryption()
	asked = map[string]string{}
	maps.Copy(asked, sent)
	for name, v := range query {
		switch {
		case asked[name] != "" && (v == "" || !signed):
		case !signed && isKMSSetting(name):
			asked[name] = ""
		default:
			asked[name] = v
		}
	}
	if readsQuery && signed {
		sent = asked
	}
	return asked, sent
}

// lastValue is the last of vs that is not empty, "" when all are.
func lastValue(vs []string) string {
	for _, v := range slices.Backward(vs) {
		if v != "" {
			return v
		}
	}
	return ""
}

// queryEncryption is the encryption names of the query string raw, which
// map_qs_metadata matches in any case, each with its last value that is not
// empty. The last is by the byte order of the spellings, the lower case one
// over any other, and among pairs spelled alike by their place: map_qs_metadata
// walks a std::map of the parameters
// (https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_rest_s3.cc#L2589-L2603 at v19.2.7,
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_rest_s3.cc#L2742-L2756 at v20.2.4).
// A write that reads its query, all, takes every name. Any other takes
// none unless the query asks for encryption, by an algorithm, a KMS key id or
// an SSE-C name with a value, and then those with a value.
func queryEncryption(raw string, all bool) map[string]string {
	var names, spelled map[string]string
	asks := all
	for k, v := range argPairs(raw) {
		if !hasPrefixFold(k, cryptQueryPrefix) || v == "" && !all {
			continue
		}
		name := lowerASCIIString(k)
		if names == nil {
			names, spelled = map[string]string{}, map[string]string{}
		}
		if held, ok := names[name]; !ok || v != "" && (held == "" || k >= spelled[name]) {
			names[name], spelled[name] = v, k
		}
		asks = asks || name == sseName || name == sseKMSKeyIDName || strings.HasPrefix(name, sseCNamePrefix)
	}
	if !asks {
		return nil
	}
	return names
}

// isKMSSetting reports whether name says how to use KMS: the key id, the
// bucket key or the context.
func isKMSSetting(name string) bool {
	switch name {
	case sseKMSKeyIDName, sseBucketKeyName, sseContextName:
		return true
	}
	return false
}

// hasPrefixFold reports whether s starts with prefix, an ASCII string, in any
// case.
func hasPrefixFold(s, prefix string) bool {
	return len(s) >= len(prefix) && strings.EqualFold(s[:len(prefix)], prefix)
}
