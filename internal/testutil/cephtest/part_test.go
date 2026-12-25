package cephtest_test

import (
	"slices"

	. "github.com/onsi/ginkgo/v2"
	"github.com/onsi/ginkgo/v2/types"
	. "github.com/onsi/gomega"

	"github.com/jhoblitt/rgw-go/internal/testutil/cephtest"
	"github.com/jhoblitt/rgw-go/internal/testutil/checkrun"
)

// tree is a Ginkgo tree under construction, which it builds as Ginkgo does:
// each node goes through the transformer, and a container's body runs after.
type tree struct {
	deal   NodeArgsTransformer
	texts  []string
	labels []string
	picked map[string]bool // by the spec's full text, whether it has the part's label
}

func (t *tree) push(node types.NodeType, text string, args ...any) {
	GinkgoHelper()
	text, args, errs := t.deal(node, 0, text, args)
	Expect(errs).To(BeEmpty())
	outer := *t
	defer func() { t.texts, t.labels = outer.texts, outer.labels }()
	t.texts = append(slices.Clone(t.texts), text)
	t.labels = slices.Clone(t.labels)
	for _, a := range args {
		if l, ok := a.(Labels); ok {
			t.labels = append(t.labels, l...)
		}
	}
	if node == types.NodeTypeIt {
		full := types.SpecReport{ContainerHierarchyTexts: t.texts[:len(t.texts)-1], LeafNodeText: text}.FullText()
		t.picked[full] = slices.Contains(t.labels, checkrun.PartLabel)
		Expect(slices.Contains(t.labels, "own")).To(BeTrue(), "the spec's own label")
		return
	}
	for _, a := range args {
		if body, ok := a.(func()); ok {
			body()
		}
	}
}

// letters are the texts of a container's specs.
var letters = []string{"a", "b", "c", "d", "e", "f", "g", "h", "i", "j", "k", "l"}

var _ = Describe("the parts of a suite's specs", func() {
	const of = 3
	// parts builds the same tree in each part.
	parts := func(build func(t *tree)) []map[string]bool {
		var picked []map[string]bool
		for no := range of {
			t := &tree{deal: cephtest.Deal(checkrun.Part{No: no + 1, Of: of}), picked: map[string]bool{}}
			build(t)
			picked = append(picked, t.picked)
		}
		return picked
	}
	in := func(picked []map[string]bool, text string) []int {
		var held []int
		for i, p := range picked {
			if p[text] {
				held = append(held, i)
			}
		}
		return held
	}
	its := func(t *tree, names ...string) {
		for _, name := range names {
			t.push(types.NodeTypeIt, name, Label("own"), func() {})
		}
	}

	It("have each spec once, by its full text, containers without a text and all", func() {
		picked := parts(func(t *tree) {
			t.push(types.NodeTypeContainer, "outer", func() {
				t.push(types.NodeTypeBeforeEach, "", func() {})
				its(t, letters...)
				t.push(types.NodeTypeContainer, "", func() { its(t, "deep") })
			})
			t.push(types.NodeTypeContainer, "second", func() { its(t, letters...) })
		})
		Expect(picked[0]).To(HaveLen(2*len(letters) + 1))
		used := map[int]bool{}
		for text := range picked[0] {
			held := in(picked, text)
			Expect(held).To(HaveLen(1), text)
			Expect(checkrun.Part{No: held[0] + 1, Of: of}.Holds(text)).To(BeTrue(), text)
			used[held[0]] = true
		}
		Expect(used).To(HaveLen(of))
	})

	It("keep an ordered container's specs together, those of containers in it included", func() {
		picked := parts(func(t *tree) {
			t.push(types.NodeTypeContainer, "outer", func() {
				t.push(types.NodeTypeContainer, "steps", Ordered, func() {
					its(t, letters...)
					t.push(types.NodeTypeContainer, "inner", func() { its(t, "x", "y", "z") })
				})
				its(t, letters...)
			})
		})
		first := in(picked, "outer steps a")
		Expect(first).To(HaveLen(1))
		for _, name := range append(slices.Clone(letters), "inner x", "inner y", "inner z") {
			Expect(in(picked, "outer steps "+name)).To(Equal(first), name)
		}
		used := map[int]bool{}
		for _, name := range letters {
			held := in(picked, "outer "+name)
			Expect(held).To(HaveLen(1), name)
			used[held[0]] = true
		}
		Expect(used).To(HaveLen(of), "the specs after the ordered container are dealt out one by one again")
	})
})
