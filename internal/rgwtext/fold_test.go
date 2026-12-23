package rgwtext_test

import (
	"strings"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jhoblitt/rgw-go/internal/rgwtext"
)

var _ = Describe("EqualFold", func() {
	DescribeTable("folds ASCII letters alone",
		func(a, b string, want bool) {
			Expect(rgwtext.EqualFold(a, b)).To(Equal(want), "%q %q", a, b)
			Expect(rgwtext.EqualFold(b, a)).To(Equal(want), "%q %q", b, a)
		},
		Entry("the same text", "false", "false", true),
		Entry("other capitals", "FaLsE", "fAlSe", true),
		Entry("both empty", "", "", true),
		Entry("another letter", "false", "falze", false),
		Entry("a prefix", "false", "fals", false),
		Entry("U+017F, which Unicode folds to s", "fal\u017fe", "false", false),
		Entry("U+212A, which Unicode folds to k", "\u212aey", "key", false),
		Entry("the two cases of a letter outside ASCII", "\u00e9", "\u00c9", false),
		Entry("a letter outside ASCII and itself", "\u00e9A", "\u00e9a", true),
		Entry("bytes that are not UTF-8", "\xffA", "\xfea", false),
		Entry("a NUL compares as a byte", "a\x00b", "A\x00B", true),
		Entry("a NUL ends nothing", "a\x00b", "a\x00c", false),
		Entry("a NUL is not the end", "a\x00", "a", false),
	)

	It("folds each byte as tolower does in the C locale", func() {
		const upper, folded = "ABCDEFGHIJKLMNOPQRSTUVWXYZ", "abcdefghijklmnopqrstuvwxyz"
		tolower := func(c byte) byte {
			if i := strings.IndexByte(upper, c); i >= 0 {
				return folded[i]
			}
			return c
		}
		for a := range 256 {
			for b := range 256 {
				x, y := byte(a), byte(b)
				if got, want := rgwtext.EqualFold(string([]byte{x}), string([]byte{y})), tolower(x) == tolower(y); got != want {
					Fail(strings.Join([]string{"EqualFold differs on", string([]byte{x}), string([]byte{y})}, " "))
				}
			}
		}
	})
})
