package checkcluster_test

import (
	"os"
	"path/filepath"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jhoblitt/rgw-go/hack/checkcluster/internal/checkcluster"
	"github.com/jhoblitt/rgw-go/internal/testutil/checkrun"
)

// fakeGo stands for the go command: it leaves an empty binary for every
// package it is given, and fails where the file broken is.
const fakeGo = `#!/bin/bash
[ -e broken ] && exit 1
dir=
for a; do
	case "$a" in
	*/) dir=$a ;;
	./hack/checkcluster | */ginkgo) echo "$a" >"$dir$(basename "$a")" ;;
	./*) echo "$a" >"$dir$(basename "$a").test" ;;
	esac
done
[ -e edits ] && echo '// more' >>internal/a/a.go
exit 0
`

var _ = Describe("a build for runs to come", func() {
	var root, out string

	write := func(name, content string) {
		GinkgoHelper()
		p := filepath.Join(root, name)
		Expect(os.MkdirAll(filepath.Dir(p), 0o755)).To(Succeed())
		Expect(os.WriteFile(p, []byte(content), 0o700)).To(Succeed()) //nolint:gosec // some are scripts the spec runs
	}

	BeforeEach(func() {
		root, out = GinkgoT().TempDir(), GinkgoT().TempDir()
		write("go.mod", "module m\n")
		write("internal/a/a.go", "package a\n")
		for _, p := range []string{"internal/a", "internal/b"} {
			write(p+"/x_test.go", "package x // "+checkcluster.Marker+"\n")
		}
		write("bin/go", fakeGo)
		GinkgoT().Setenv("PATH", filepath.Join(root, "bin")+":"+os.Getenv("PATH"))
	})

	It("gives a run its packages' binaries, which it removes without harm to the build", func(ctx SpecContext) {
		Expect(checkcluster.Build(ctx, root, "t")).To(Succeed())
		write("broken", "")
		for _, run := range []string{"run1", "run2"} {
			specs, remove, err := checkcluster.Built(ctx, root, "t", out, run, "internal/a", "internal/b")
			Expect(err).NotTo(HaveOccurred())
			Expect(specs).To(Equal([]string{filepath.Join(root, "internal/a", run+".test"), filepath.Join(root, "internal/b", run+".test")}))
			Expect(os.ReadFile(specs[1])).To(BeEquivalentTo("./internal/b\n"))
			Expect(remove()).To(Succeed())
			Expect(specs[0]).NotTo(BeAnExistingFile())
			Expect(os.ReadDir(out)).To(BeEmpty())
		}
	})

	It("leaves a run its binaries when another build follows", func(ctx SpecContext) {
		Expect(checkcluster.Build(ctx, root, "t")).To(Succeed())
		specs, remove, err := checkcluster.Built(ctx, root, "t", out, "run", "internal/a")
		Expect(err).NotTo(HaveOccurred())
		Expect(checkcluster.Build(ctx, root, "t", "internal/b")).To(Succeed())
		Expect(os.ReadFile(specs[0])).To(BeEquivalentTo("./internal/a\n"))
		Expect(remove()).To(Succeed())
	})

	DescribeTable("is refused", func(ctx SpecContext, change func(ctx SpecContext), want string) {
		Expect(checkcluster.Build(ctx, root, "t", "internal/a")).To(Succeed())
		change(ctx)
		specs, _, err := checkcluster.Built(ctx, root, "t", out, "run", "internal/a")
		Expect(err).To(MatchError(And(ContainSubstring("make check-cluster-build first"), ContainSubstring(want))))
		Expect(specs).To(BeEmpty())
	},
		Entry("when a file changed", func(SpecContext) { write("internal/a/a.go", "package a // more\n") }, "are not the build's"),
		Entry("when there is a new file", func(SpecContext) { write("internal/a/b_test.go", "package a\n") }, "are not the build's"),
		Entry("when a file is gone", func(SpecContext) {
			Expect(os.Remove(filepath.Join(root, "internal/b/x_test.go"))).To(Succeed())
		}, "are not the build's"),
		Entry("when a module's version changed", func(SpecContext) { write("go.sum", "x v1\n") }, "are not the build's"),
		Entry("when it was compiled with other tags", func(ctx SpecContext) {
			Expect(checkcluster.Build(ctx, root, "u", "internal/a")).To(Succeed())
		}, "are not the build's"),
		Entry("when it lacks a package of the run's", func(ctx SpecContext) {
			Expect(checkcluster.Build(ctx, root, "t", "internal/b")).To(Succeed())
		}, "internal/a is not in the build"),
		Entry("when the build after it failed", func(ctx SpecContext) {
			write("broken", "")
			Expect(checkcluster.Build(ctx, root, "t", "internal/a")).To(MatchError(ContainSubstring("compiling the specs")))
		}, "no such file"),
	)

	It("clears the packages of the binaries of runs killed over a day ago", func() {
		now := time.Now()
		old, live := checkrun.NewRun(now.Add(-25*time.Hour))+".test", checkrun.NewRun(now.Add(-23*time.Hour))+".test"
		for _, name := range []string{old, live, "a.test"} {
			write("internal/a/"+name, "")
		}
		Expect(checkcluster.RemoveOld(root, []string{"internal/a"}, now)).To(Succeed())
		for name, there := range map[string]bool{old: false, live: true, "a.test": true, "x_test.go": true} {
			_, err := os.Stat(filepath.Join(root, "internal/a", name))
			Expect(err == nil).To(Equal(there), name)
		}
	})

	It("is none when the sources change while they compile", func(ctx SpecContext) {
		write("edits", "")
		Expect(checkcluster.Build(ctx, root, "t")).To(MatchError(ContainSubstring("changed while they compiled")))
		_, _, err := checkcluster.Built(ctx, root, "t", out, "run", "internal/a")
		Expect(err).To(HaveOccurred())
	})
})
