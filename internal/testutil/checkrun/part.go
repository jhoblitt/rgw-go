package checkrun

import (
	"fmt"
	"hash/fnv"
	"strconv"
	"strings"
)

// PartEnv tells the specs of a run which part of them it is, as Part.String
// writes it. Without it the run is of them all.
const PartEnv = "RGW_GO_TEST_PART"

// PartLabel marks a spec that the run's part has.
const PartLabel = "in-this-part"

// Part is one of the parts that a release's specs run in, each a run of its
// own. The zero Part is all of the specs.
type Part struct {
	No int // from 1
	Of int
}

// ParsePart reads what Part.String writes, as 2/3 for the second of three.
func ParsePart(s string) (Part, error) {
	if s == "" {
		return Part{}, nil
	}
	no, of, _ := strings.Cut(s, "/")
	var p Part
	var err error
	if p.No, err = strconv.Atoi(no); err == nil {
		p.Of, err = strconv.Atoi(of)
	}
	if err != nil || p.No < 1 || p.No > p.Of {
		return Part{}, fmt.Errorf("the part of the specs is %q, not like 2/3, the second of three", s)
	}
	return p, nil
}

func (p Part) String() string {
	if p.Of == 0 {
		return ""
	}
	return fmt.Sprintf("%d/%d", p.No, p.Of)
}

// Holds reports whether the spec, or the ordered container, of this full text
// is in the part. It goes by nothing but the text, so that runs that know
// nothing of each other, on any host and release, agree on it: each text is in
// one of the parts, and the parts' shares are even as a coin's throws are.
func (p Part) Holds(text string) bool {
	if p.Of == 0 {
		return true
	}
	h := fnv.New64a()
	_, _ = h.Write([]byte(text))                    //nolint:errcheck // a hash's Write never fails
	return h.Sum64()%uint64(p.Of) == uint64(p.No-1) //nolint:gosec // ParsePart lets neither be negative
}

// Filter is the Ginkgo label filter that picks the part's specs of release's.
func (p Part) Filter(release string) string {
	if p.Of == 0 {
		return Filter(release)
	}
	return Filter(release) + " && " + PartLabel
}
