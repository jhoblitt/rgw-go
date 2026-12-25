package driver_test

import (
	"fmt"
	"math"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jhoblitt/rgw-go/internal/driver"
	"github.com/jhoblitt/rgw-go/internal/meta"
)

// Every upload of up to five parts, each empty or of one of two sizes, sent once
// or more than once.
var _ = It("names every part an object was completed from, and no earlier upload of one", func() {
	const parts, own = 5, "k.2~id"
	sizes := []uint64{0, 5 << 20, 6 << 20}
	choices := 1 + 2*len(sizes) // not in the object, or a size and whether it was sent again
	for c := range int(math.Pow(float64(choices), parts)) {
		object := meta.NewManifest()
		var sent [parts + 1]int
		for n := 1; n <= parts; n++ {
			sent[n], c = c%choices, c/choices
			if sent[n] == 0 {
				continue
			}
			prefix := own
			if sent[n] > len(sizes) {
				prefix = fmt.Sprintf("k.again%d", n)
			}
			m := meta.NewPartManifest(meta.Obj{Key: meta.ObjKey{Name: "k"}}, meta.PlacementRule{}, meta.PlacementRule{}, prefix, uint32(n), 4<<20)
			m.SetObjSize(sizes[(sent[n]-1)%len(sizes)])
			Expect(object.Append(m)).To(Succeed())
		}
		for n := 1; n <= parts; n++ {
			if sent[n] == 0 || (sent[n]-1)%len(sizes) == 0 {
				continue
			}
			again := sent[n] > len(sizes)
			if driver.NamesPartForTest(&object, own, uint32(n)) == again || driver.NamesPartForTest(&object, fmt.Sprintf("k.again%d", n), uint32(n)) != again {
				Fail(fmt.Sprintf("part %d of %v: %+v", n, sent[1:], object.Rules))
			}
		}
	}
})
