package driver_test

import (
	"fmt"
	"path/filepath"
	"strings"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jhoblitt/rgw-go/internal/denc"
)

// layoutGoldenReleases are the releases testdata/layout holds captures of,
// each by its directory.
var layoutGoldenReleases = []struct {
	dir string
	rel denc.Release
}{{"squid", denc.Squid}, {"tentacle", denc.Tentacle}}

func layoutGoldenPath(dir, shape, ext string) string {
	return filepath.Join("testdata", "layout", dir, shape+ext)
}

func layoutShapes(dir string) []string {
	names, err := filepath.Glob(layoutGoldenPath(dir, "*", ".bin"))
	if err != nil || len(names) == 0 {
		panic(fmt.Sprintf("no layout goldens in testdata/layout/%s: %v", dir, err))
	}
	for i, n := range names {
		names[i] = strings.TrimSuffix(filepath.Base(n), ".bin")
	}
	return names
}

var _ = Describe("ObjectLayout", func() {
	Describe("the layouts of the integration gate's objects", func() {
		It("holds a golden for every shape the gate prints, on each release", func() {
			for _, r := range layoutGoldenReleases {
				Expect(layoutShapes(r.dir)).To(HaveLen(24), r.dir)
			}
		})
	})
})
