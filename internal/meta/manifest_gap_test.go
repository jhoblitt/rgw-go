package meta_test

import (
	"cmp"
	"fmt"
	"maps"
	"slices"
	"strings"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jhoblitt/rgw-go/internal/denc"
	"github.com/jhoblitt/rgw-go/internal/meta"
)

const (
	uploadPrefix = "k.a.2~MgZ1pY8vX0TqEXAMPLEupload-id_00"
	gapStripe    = 4
)

// gapPart is a part of size bytes, whose current upload is its first unless
// again.
type gapPart struct {
	n     uint32
	again bool
	size  uint64
}

// prefix is that of the part's current upload.
func (p gapPart) prefix() string {
	if p.again {
		return fmt.Sprintf("k.a.2RandomRandom-Random_Random%04d", p.n)
	}
	return uploadPrefix
}

func (p gapPart) manifest() meta.Manifest {
	m := meta.NewPartManifest(partTarget, partRule, meta.PlacementRule{}, p.prefix(), p.n, gapStripe)
	m.SetObjSize(p.size)
	return m
}

func rgwGoCompletes(parts []gapPart) meta.Manifest {
	m := meta.NewManifest()
	for _, p := range parts {
		if err := m.Append(p.manifest()); err != nil {
			panic(err)
		}
	}
	return m
}

// radosgwCompletes is the manifest RGWObjManifest::append makes of parts, which
// leaves the override out of a rule that starts for the part number alone
// (https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/driver/rados/rgw_obj_manifest.cc#L106-L114 at v19.2.7
// and v20.2.4). The specs of internal/driver show a radosgw losing the same parts.
func radosgwCompletes(parts []gapPart) meta.Manifest {
	m := meta.NewManifest()
	for i, p := range parts {
		start, rules := m.ObjSize, maps.Clone(m.Rules)
		if err := m.Append(p.manifest()); err != nil {
			panic(err)
		}
		if i == 0 {
			continue
		}
		last := rules[slices.Max(slices.Collect(maps.Keys(rules)))]
		size := last.PartSize
		if size == 0 {
			size = start - last.StartOfs
		}
		r, ok := m.Rules[start]
		if ok && r.StartPartNum == p.n && size == p.size && cmp.Or(last.OverridePrefix, m.Prefix) == p.prefix() {
			r.OverridePrefix = ""
			m.Rules[start] = r
		}
	}
	return m
}

// misnamed are the parts of m that are not under the prefix of their data, and
// what else of m's stripes is not theirs, in order.
func misnamed(m meta.Manifest, parts []gapPart) []uint32 {
	stripes, err := m.Stripes()
	if err != nil {
		panic(err)
	}
	var wrong []uint32
	for _, p := range parts {
		if p.size == 0 {
			continue
		}
		own, err := p.manifest().Stripes()
		if err != nil {
			panic(err)
		}
		if len(stripes) < len(own) {
			return append(wrong, 0)
		}
		if !slices.EqualFunc(own, stripes[:len(own)], func(a, b meta.Stripe) bool { return a.Obj == b.Obj && a.Size == b.Size }) {
			wrong = append(wrong, p.n)
		}
		stripes = stripes[len(own):]
	}
	if len(stripes) > 0 {
		wrong = append(wrong, 0)
	}
	return wrong
}

func manifestBytes(m meta.Manifest) string {
	e := denc.NewEncoder()
	m.Encode(e, denc.Tentacle)
	return string(e.Bytes())
}

// uploadOf reads "1R 2 4:6": parts by number, R for one sent again, and the
// size of one that is not 5.
func uploadOf(s string) []gapPart {
	GinkgoHelper()
	var parts []gapPart
	for f := range strings.FieldsSeq(s) {
		p := gapPart{size: 5}
		num, size, sized := strings.Cut(f, ":")
		num, p.again = strings.CutSuffix(num, "R")
		Expect(fmt.Sscan(num, &p.n)).Error().NotTo(HaveOccurred())
		if sized {
			Expect(fmt.Sscan(size, &p.size)).Error().NotTo(HaveOccurred())
		}
		parts = append(parts, p)
	}
	return parts
}

var _ = Describe("a completed upload whose part numbers skip some", func() {
	DescribeTable("names every part, and is told from what radosgw stores of it",
		func(upload string, lost ...uint32) {
			parts := uploadOf(upload)
			ours, theirs := rgwGoCompletes(parts), radosgwCompletes(parts)
			Expect(misnamed(ours, parts)).To(BeEmpty())
			Expect(misnamed(theirs, parts)).To(HaveExactElements(lost), "radosgw's")
			before := manifestBytes(theirs)
			Expect(misnamed(theirs.NameParts(), parts)).To(BeEmpty(), "radosgw's, its parts named")
			Expect(manifestBytes(theirs)).To(Equal(before), "the stored manifest is not changed")
			Expect(ours.SameParts(theirs)).To(BeTrue())
			Expect(theirs.SameParts(ours)).To(BeTrue())
			if len(lost) == 0 {
				Expect(manifestBytes(theirs.NameParts())).To(Equal(before))
			}
		},
		func(upload string, lost ...uint32) string {
			return fmt.Sprintf("%s, of which radosgw loses %v", upload, lost)
		},
		Entry(nil, "1R 2 4", uint32(4)),
		Entry(nil, "1R 2 3 5", uint32(5)),
		Entry(nil, "3R 5 9", uint32(9)),
		Entry(nil, "1R 2 4 5", uint32(4)),
		Entry(nil, "1R 2 4 6 8", uint32(4), uint32(8)),
		Entry(nil, "1R 2 3"),
		Entry(nil, "1R 3"),
		Entry(nil, "1R 2R 4"),
		Entry(nil, "1R 2 4R"),
		Entry(nil, "1 2 4"),
		Entry(nil, "1 2R 4"),
		Entry(nil, "1R 2 4:6"),
		Entry(nil, "1R 2 4:3"),
		Entry(nil, "1R 2 4:0"),
		Entry(nil, "1R:0 2 4", uint32(4)),
		Entry(nil, "1R 2 3:0 5"),
		Entry(nil, "1R 2:4 4:4", uint32(4)),
	)

	It("names every part of every upload of up to four, stored by either gateway", func() {
		uploads, losing := 0, 0
		var bad []string
		check := func(parts []gapPart) {
			uploads++
			ours, theirs := rgwGoCompletes(parts), radosgwCompletes(parts)
			lost := misnamed(theirs, parts)
			empty := slices.ContainsFunc(parts, func(p gapPart) bool { return p.size == 0 })
			switch {
			case misnamed(ours, parts) != nil, misnamed(theirs.NameParts(), parts) != nil, !ours.SameParts(theirs):
				bad = append(bad, fmt.Sprintf("%v", parts))
			case lost != nil:
				losing++
			case manifestBytes(theirs.NameParts()) != manifestBytes(theirs), !empty && manifestBytes(ours) != manifestBytes(theirs):
				bad = append(bad, fmt.Sprintf("%v, right as radosgw stores it", parts))
			}
		}
		var grow func(parts []gapPart)
		grow = func(parts []gapPart) {
			if len(parts) > 0 {
				check(parts)
			}
			if len(parts) == 4 {
				return
			}
			steps := []uint32{1, 2, 3}
			if len(parts) == 0 {
				steps = steps[:2]
			}
			for _, step := range steps {
				n := step
				if len(parts) > 0 {
					n += parts[len(parts)-1].n
				}
				for _, again := range []bool{false, true} {
					for _, size := range []uint64{0, 5, 6, 8} {
						grow(append(slices.Clone(parts), gapPart{n: n, again: again, size: size}))
					}
				}
			}
		}
		grow(nil)
		Expect(bad).To(BeEmpty(), "%d, the first %v", len(bad), bad[:min(len(bad), 5)])
		Expect(uploads).To(Equal(230800))
		Expect(losing).To(Equal(6768))
	})

	DescribeTable("leaves a manifest as it is stored whose misnamed parts, if any, it cannot tell",
		func(change func(m *meta.Manifest)) {
			m := radosgwCompletes(uploadOf("1R 2 4"))
			change(&m)
			Expect(m.NameParts()).To(Equal(m))
		},
		Entry("under the upload's own prefix, which holds any part", func(m *meta.Manifest) { m.Prefix = uploadPrefix }),
		Entry("under the prefix of an upload begun with the oldest ids", func(m *meta.Manifest) { m.Prefix = "k.2/abcdefgh" }),
		Entry("under a prefix without a key", func(m *meta.Manifest) { m.Prefix = "abcdefgh" }),
		Entry("under an empty prefix", func(m *meta.Manifest) { m.Prefix = "" }),
		Entry("under a prefix that ends in a dot", func(m *meta.Manifest) { m.Prefix = "k." }),
		Entry("in the explicit form", func(m *meta.Manifest) { m.ExplicitObjs = true }),
		Entry("whose rule has another part size", func(m *meta.Manifest) {
			r := m.Rules[10]
			r.PartSize++
			m.Rules[10] = r
		}),
		Entry("whose rule has another stripe size", func(m *meta.Manifest) {
			r := m.Rules[10]
			r.StripeMaxSize++
			m.Rules[10] = r
		}),
		Entry("without an override", func(m *meta.Manifest) {
			r := m.Rules[5]
			r.OverridePrefix = ""
			m.Rules[5] = r
		}),
	)

	It("leaves an appended object, whose parts share its prefix, and one that is no upload's", func() {
		appended := meta.NewManifest()
		for n := range uint32(4) {
			p := meta.NewPartManifest(partTarget, partRule, meta.PlacementRule{}, "k.RandomRandomRandomRandomRandom12_", 2*n+1, gapStripe)
			p.SetObjSize(5)
			Expect(appended.Append(p)).To(Succeed())
		}
		Expect(appended.Rules).To(HaveLen(4))
		Expect(appended.NameParts()).To(Equal(appended))

		plain := meta.NewTrivialManifest(partTarget, partRule, meta.PlacementRule{}, ".RandomRandomRandomRandomRandom1_", gapStripe, gapStripe)
		plain.SetObjSize(9)
		Expect(plain.NameParts()).To(Equal(plain))
	})

	It("names the parts of a manifest from before v9.0.1, which has none of the gaps either", func() {
		parts := uploadOf("1R 2 3 4")
		m := rgwGoCompletes(parts)
		Expect(m.Rules).To(HaveLen(2))
		r := m.Rules[5]
		r.StartPartNum, r.StartOfs, r.OverridePrefix = 3, 10, ""
		m.Rules[10] = r
		Expect(misnamed(m, parts)).To(Equal([]uint32{3, 4}))
		Expect(misnamed(m.NameParts(), parts)).To(BeEmpty())
	})
})
