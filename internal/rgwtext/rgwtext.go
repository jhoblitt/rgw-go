// Package rgwtext transcribes the helpers radosgw reads request text
// through, which several rgw-go packages need to read text exactly as
// radosgw does, and holds Clip for the lines rgw-go logs. It imports nothing
// from rgw-go, so any package may use it.
package rgwtext

import (
	"strings"
	"unicode/utf8"
)

// CString is s as C reads it through a char pointer, c_str() included: up to
// its first NUL.
func CString(s string) string {
	s, _, _ = strings.Cut(s, "\x00")
	return s
}

// Clip is s when it is no longer than n bytes, and otherwise its first n bytes
// less a character they would cut, for a log line that quotes text a client
// may make as long as it likes.
func Clip(s string, n int) string {
	if len(s) <= n {
		return s
	}
	for cut := n; cut > max(n-utf8.UTFMax, 0); cut-- {
		if utf8.RuneStart(s[cut]) {
			return s[:cut]
		}
	}
	return s[:n]
}
