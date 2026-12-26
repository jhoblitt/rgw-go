package op

import (
	"net/http"
	"slices"
	"strings"

	"github.com/jhoblitt/rgw-go/internal/rgwtext"
)

// ForwardedHTTPS reports whether the headers of a proxy, which the caller has
// found the gateway to trust (rgw_trust_forwarded_https), say the client's
// request came over https: a proto parameter of https in any element of
// Forwarded, or an X-Forwarded-Proto whose every value is https. Case does not
// count, and the parameter's value may be a quoted string
// (https://www.rfc-editor.org/rfc/rfc7239#section-4). A Forwarded with any pair
// that does not read (parseForwardedPair) says nothing. Of a repeated header
// the last is read, as radosgw reads it, which looks for the text proto=https
// in the one and compares the other whole
// (https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_common.cc#L1071-L1094 at v19.2.7,
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_common.cc#L1084-L1107 at v20.2.4;
// docs/differences.md, "A trusted proxy's scheme is read as RFC 7239 writes it").
func ForwardedHTTPS(h http.Header) bool {
	if v, ok := HeaderValue(h, "Forwarded"); ok {
		if schemes, ok := forwardedSchemes(v); ok && slices.ContainsFunc(schemes, isHTTPS) {
			return true
		}
	}
	v, ok := HeaderValue(h, "X-Forwarded-Proto")
	return ok && !slices.ContainsFunc(splitSchemes(v), func(scheme string) bool { return !isHTTPS(scheme) })
}

// ForwardedMayBeHTTPS reports whether the same headers leave it open that the
// client's request came over https to some proxy on the way. It is what a caller
// asks who must not take a request for plain HTTP in error: once either header
// is there, only headers that name http, name no other scheme and read whole, in
// every line, close the question. It holds wherever ForwardedHTTPS does.
func ForwardedMayBeHTTPS(h http.Header) bool {
	forwarded, protos := h.Values("Forwarded"), h.Values("X-Forwarded-Proto")
	if len(forwarded)+len(protos) == 0 {
		return false
	}
	var schemes []string
	for _, v := range protos {
		schemes = append(schemes, splitSchemes(v)...)
	}
	for _, v := range forwarded {
		named, ok := forwardedSchemes(v)
		if !ok {
			return true
		}
		schemes = append(schemes, named...)
	}
	return len(schemes) == 0 || slices.ContainsFunc(schemes, func(scheme string) bool { return !rgwtext.EqualFold(scheme, "http") })
}

func isHTTPS(scheme string) bool { return rgwtext.EqualFold(scheme, "https") }

// splitSchemes are the values of a line of X-Forwarded-Proto, an empty one
// among them.
func splitSchemes(v string) []string {
	schemes := strings.Split(v, ",")
	for i, scheme := range schemes {
		schemes[i] = strings.Trim(scheme, " \t")
	}
	return schemes
}

// forwardedSchemes are the values of a line of Forwarded's proto parameters,
// false for a line that is blank or holds a pair that does not read. Nothing
// between separators is passed over, as a list's empty elements are
// (https://www.rfc-editor.org/rfc/rfc9110#section-5.6.1.2).
func forwardedSchemes(v string) (schemes []string, ok bool) {
	if strings.Trim(v, " \t") == "" {
		return nil, false
	}
	for v != "" {
		var pair string
		pair, v = cutForwardedPair(v)
		if strings.Trim(pair, " \t") == "" {
			continue
		}
		name, value, ok := parseForwardedPair(pair)
		if !ok {
			return nil, false
		}
		if rgwtext.EqualFold(name, "proto") {
			schemes = append(schemes, value)
		}
	}
	return schemes, true
}

// parseForwardedPair is the name and the value, unquoted, of a pair of
// Forwarded, "token "=" value" with a value that is a token or one whole
// quoted string (https://www.rfc-editor.org/rfc/rfc7239#section-4), false for
// anything else. A pair another separator than ';' or ',' runs together, such
// as "for=192.0.2.60 proto=https", is so told from one that names no scheme.
// White space around the name and the value, which proxies write and RFC 7239
// does not have, is passed over.
func parseForwardedPair(pair string) (name, value string, ok bool) {
	name, value, ok = strings.Cut(pair, "=")
	name, value = strings.Trim(name, " \t"), strings.Trim(value, " \t")
	switch {
	case !ok || !isToken(name):
		return "", "", false
	case isToken(value):
		return name, value, true
	}
	value, ok = unquoteForwarded(value)
	return name, value, ok
}

// isToken is whether s is a token
// (https://www.rfc-editor.org/rfc/rfc9110#section-5.6.2).
func isToken(s string) bool {
	for i := range len(s) {
		c := s[i]
		if (c < 'a' || c > 'z') && (c < 'A' || c > 'Z') && (c < '0' || c > '9') && strings.IndexByte("!#$%&'*+-.^_`|~", c) < 0 {
			return false
		}
	}
	return s != ""
}

// cutForwardedPair is v up to its first ';' or ',' outside a quoted string,
// and what follows that.
func cutForwardedPair(v string) (pair, rest string) {
	quoted := false
	for i := 0; i < len(v); i++ {
		switch c := v[i]; {
		case c == '"':
			quoted = !quoted
		case quoted && c == '\\':
			i++
		case !quoted && (c == ';' || c == ','):
			return v[:i], v[i+1:]
		}
	}
	return v, ""
}

// unquoteForwarded is the text of v, one whole quoted string, false for
// anything else.
func unquoteForwarded(v string) (string, bool) {
	if !strings.HasPrefix(v, `"`) {
		return "", false
	}
	var b strings.Builder
	for i := 1; i < len(v); i++ {
		switch v[i] {
		case '"':
			return b.String(), i == len(v)-1
		case '\\':
			i++
			if i == len(v) {
				return "", false
			}
		}
		b.WriteByte(v[i])
	}
	return "", false
}
