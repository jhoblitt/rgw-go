package rgwtext_test

import (
	"strings"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jhoblitt/rgw-go/internal/rgwtext"
)

var _ = DescribeTable("CString reads s as a C string",
	func(in, want string) { Expect(rgwtext.CString(in)).To(Equal(want), "%q", in) },
	Entry("no NUL", "abc", "abc"),
	Entry("a NUL ends it", "ab\x00c\x00d", "ab"),
	Entry("a NUL first leaves it empty", "\x00abc", ""),
	Entry("empty", "", ""),
)

var _ = DescribeTable("Clip bounds a text without cutting a character",
	func(in string, n int, want string) { Expect(rgwtext.Clip(in, n)).To(Equal(want), "%q", in) },
	Entry("shorter than the bound", "abc", 8, "abc"),
	Entry("as long as the bound", "abcdefgh", 8, "abcdefgh"),
	Entry("longer", "abcdefghi", 8, "abcdefgh"),
	Entry("a character that ends at the bound", "abcd\U0001F600i", 8, "abcd\U0001F600"),
	Entry("a character of four bytes, one past the bound", "abcde\U0001F600", 8, "abcde"),
	Entry("a character of four bytes, three past the bound", "abcdefg\U0001F600", 8, "abcdefg"),
	Entry("a character of two bytes, one past the bound", "abcdefgé", 8, "abcdefg"),
	Entry("continuation bytes alone, which start no character", strings.Repeat("\x80", 12), 8, strings.Repeat("\x80", 8)),
	Entry("more continuation bytes than a character has, after a letter", "abcde"+strings.Repeat("\x80", 7), 8, "abcde\x80\x80\x80"),
	Entry("a bound shorter than a character", "\U0001F600", 2, "\U0001F600"[:2]),
	Entry("no bytes", "abc", 0, ""),
)
