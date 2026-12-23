package frontend

import (
	"net/http"
	"strings"
)

// withTrimmedHeader gives h every header value without the spaces and tabs at
// its ends, as beast gives them to radosgw (trim_front and trim_back,
// https://github.com/boostorg/beast/blob/boost-1.82.0/include/boost/beast/http/detail/basic_parser.ipp#L21-L47 at
// v19.2.7's Boost,
// https://github.com/boostorg/beast/blob/boost-1.87.0/include/boost/beast/http/detail/basic_parser.ipp#L21-L47 at
// v20.2.4's). net/http trims each line of a value but joins a continuation
// line to the one before with a space, a blank line too
// (https://github.com/golang/go/blob/go1.27.4/src/net/textproto/reader.go#L175-L186),
// so a value that a blank one follows ends in a space, and "*" is then no
// wildcard to a condition.
//
// It runs before any handler, the signature's verifier included, so what the
// verifier checks and what an op acts on are one value: a trim between the
// two would have an op act on a value no signature was checked for. No other
// white space is trimmed: net/http answers 400 to a value that holds another
// control character, and a byte past ASCII is text to beast as it is here.
func withTrimmedHeader(h http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		trimHeader(r.Header)
		h.ServeHTTP(w, r)
	})
}

// trimHeader trims the values of h in place, which allocates nothing.
func trimHeader(h http.Header) {
	for _, values := range h {
		for i, v := range values {
			// Few values need it, and strings.Trim costs more than this test.
			if v != "" && (isBlank(v[0]) || isBlank(v[len(v)-1])) {
				values[i] = strings.Trim(v, " \t")
			}
		}
	}
}

func isBlank(c byte) bool { return c == ' ' || c == '\t' }
