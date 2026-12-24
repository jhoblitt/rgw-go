package checkrun_test

import (
	"os"
	"path/filepath"
	"strconv"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jhoblitt/rgw-go/internal/testutil/checkrun"
)

var _ = Describe("a host's locks", func() {
	It("are where XDG_RUNTIME_DIR says", func() {
		GinkgoT().Setenv("XDG_RUNTIME_DIR", "/named")
		Expect(checkrun.LockDir()).To(Equal("/named"))
	})

	It("are in the user's own directory of /run/user without it", func() {
		users, uid := GinkgoT().TempDir(), os.Getuid()
		own := filepath.Join(users, strconv.Itoa(uid))
		Expect(os.Mkdir(own, 0o700)).To(Succeed())
		Expect(checkrun.RuntimeDir("", users, uid)).To(Equal(own))

		GinkgoT().Setenv("XDG_RUNTIME_DIR", "")
		dir, err := checkrun.LockDir()
		want, wantErr := checkrun.RuntimeDir("", "/run/user", uid)
		Expect(dir).To(Equal(want))
		Expect(err == nil).To(Equal(wantErr == nil))
	})

	DescribeTable("are nowhere when XDG_RUNTIME_DIR is relative, though it is there", func(named string) {
		dir, err := checkrun.RuntimeDir(named, GinkgoT().TempDir(), os.Getuid())
		Expect(err).To(MatchError(And(ContainSubstring("set XDG_RUNTIME_DIR to an absolute path"), ContainSubstring(strconv.Quote(named)))))
		Expect(dir).To(BeEmpty())
	},
		Entry("this directory", "."), Entry("one beside it", "../checkrun"),
	)

	DescribeTable("are nowhere, and say what to set, when the user's own directory", func(uid int, plant func(dir string) error) {
		users := GinkgoT().TempDir()
		Expect(plant(filepath.Join(users, strconv.Itoa(uid)))).To(Succeed())
		dir, err := checkrun.RuntimeDir("", users, uid)
		Expect(err).To(MatchError(ContainSubstring("set XDG_RUNTIME_DIR")))
		Expect(dir).To(BeEmpty())
	},
		Entry("is not there", os.Getuid(), func(string) error { return nil }),
		Entry("is another's", os.Getuid()+1, func(dir string) error { return os.Mkdir(dir, 0o700) }),
		Entry("is a link", os.Getuid(), func(dir string) error { return os.Symlink(GinkgoT().TempDir(), dir) }),
		Entry("is a file", os.Getuid(), func(dir string) error { return os.WriteFile(dir, nil, 0o600) }),
	)
})
