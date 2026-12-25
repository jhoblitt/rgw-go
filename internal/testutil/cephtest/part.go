package cephtest

import (
	"os"
	"slices"
	"strings"

	. "github.com/onsi/ginkgo/v2" //nolint:revive // Ginkgo's DSL is meant to be dot-imported
	"github.com/onsi/ginkgo/v2/types"

	"github.com/jhoblitt/rgw-go/internal/testutil/checkrun"
)

// Every suite with a spec of CheckCluster's imports this package, whose init
// runs before the suite declares its first container.
func init() {
	part, err := checkrun.ParsePart(os.Getenv(checkrun.PartEnv))
	if err != nil {
		panic(checkrun.PartEnv + ": " + err.Error())
	}
	if part.Of > 0 {
		AddTreeConstructionNodeArgsTransformer((&dealer{part: part}).deal)
	}
}

// dealer labels the specs of its part with checkrun.PartLabel as Ginkgo builds
// the tree. The specs of an ordered container rest on each other, so they go
// to one part together, by the container's text.
type dealer struct {
	part  checkrun.Part
	texts []string // of the containers whose bodies run now
	dealt bool     // by an ordered one of them
}

// deal is a Ginkgo NodeArgsTransformer.
func (d *dealer) deal(node types.NodeType, _ Offset, text string, args []any) (_ string, dealt []any, errs []error) {
	if node != types.NodeTypeContainer && node != types.NodeTypeIt {
		return text, args, nil
	}
	texts := slices.Clone(d.texts)
	if text != "" {
		texts = append(texts, text)
	}
	whole := node == types.NodeTypeIt || slices.Contains(args, any(Ordered))
	if whole && !d.dealt && d.part.Holds(strings.Join(texts, " ")) {
		args = append(slices.Clone(args), Label(checkrun.PartLabel))
	}
	if node == types.NodeTypeIt {
		return text, args, nil
	}
	args = slices.Clone(args)
	for i, arg := range args {
		body, ok := arg.(func())
		if !ok {
			continue
		}
		dealt := d.dealt || whole
		args[i] = func() {
			outer := *d
			defer func() { *d = outer }()
			d.texts, d.dealt = texts, dealt
			body()
		}
	}
	return text, args, nil
}
