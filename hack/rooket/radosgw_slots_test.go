package rooket_test

import (
	"os"
	"path/filepath"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

var _ = Describe("in-builder.sh, for the specs that start a radosgw", func() {
	It("gives the builder the locks by which the host's specs share out its radosgw, for the user alone", func(ctx SpecContext) {
		dir := GinkgoT().TempDir()
		run, _, _, _ := inBuilder(ctx, "XDG_RUNTIME_DIR="+dir)
		locks := filepath.Join(dir, "rgw-go-radosgw")
		Expect(run).To(ContainElement(locks + ":/tmp/rgw-go-radosgw"))
		info, err := os.Stat(locks)
		Expect(err).NotTo(HaveOccurred())
		Expect(info.Mode()).To(Equal(os.ModeDir | 0o700))
	})
})
