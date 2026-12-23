package rgwtext

import "strings"

// EqualFold is boost::iequals in the C locale radosgw runs in: equal lengths,
// and bytes equal once ASCII letters are folded. strings.EqualFold folds
// U+017F to s and U+212A to k as well, and so takes values radosgw refuses.
// A NUL is a byte like any other: a comparison radosgw makes with strcasecmp
// takes each operand that can hold one through CString first.
func EqualFold(a, b string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range len(a) {
		if lower(a[i]) != lower(b[i]) {
			return false
		}
	}
	return true
}

// ToUpper is s with its ASCII letters in capitals and every other byte as it
// is. strings.ToUpper maps U+017F to S and U+0131 to I as well.
func ToUpper(s string) string {
	i := strings.IndexFunc(s, func(r rune) bool { return 'a' <= r && r <= 'z' })
	if i < 0 {
		return s
	}
	b := []byte(s)
	for ; i < len(b); i++ {
		if 'a' <= b[i] && b[i] <= 'z' {
			b[i] -= 'a' - 'A'
		}
	}
	return string(b)
}

func lower(c byte) byte {
	if 'A' <= c && c <= 'Z' {
		return c + 'a' - 'A'
	}
	return c
}
