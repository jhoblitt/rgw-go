package meta

import (
	"bytes"
	"cmp"
	"errors"
	"maps"
	"slices"
	"strings"

	"github.com/jhoblitt/rgw-go/internal/denc"
)

// ErrExplicitManifest is Append's refusal of an explicit manifest, or of a
// part without rules after the first, both of which RGWObjManifest::append
// hands to append_explicit to convert. radosgw writes neither for a part.
var ErrExplicitManifest = errors.New("meta: cannot append an explicit manifest")

// NewPartManifest is the manifest MultipartObjectProcessor::prepare,
// prepare_head and generator::create_begin leave for part partNum, before
// any data
// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/driver/rados/rgw_putobj_processor.cc#L441-L489 at v19.2.6,
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/driver/rados/rgw_putobj_processor.cc#L475-L523 at v20.2.4;
// https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/driver/rados/rgw_obj_manifest.h#L265-L270
// and
// https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/driver/rados/rgw_obj_manifest.cc#L221-L272 at both):
// prefix names the part's objects; one rule keyed at 0 numbers the part
// partNum with no part size and stripes of stripeSize; no head data, as the
// part head is the rule's first stripe; Obj is target, the upload's object
// rather than the part head; and the tails go in target's bucket under its
// instance, placed by tailRule with what it leaves empty taken from
// headRule.
func NewPartManifest(target Obj, headRule, tailRule PlacementRule, prefix string, partNum uint32, stripeSize uint64) Manifest {
	m := NewManifest()
	m.Obj = target
	m.HeadPlacementRule = headRule
	m.Prefix = prefix
	m.Rules = map[uint64]ManifestRule{0: {StartPartNum: partNum, StripeMaxSize: stripeSize}}
	m.TailPlacement = BucketPlacement{Bucket: target.Bucket, PlacementRule: tailRule.InheritFrom(headRule)}
	m.TailInstance = target.Key.Instance
	return m
}

// StripeObj is get_implicit_location for stripe of part under the rule at
// offset 0, the object generator::create_next names for it: what TailObj
// names when part is 0; "<prefix>.<part>" in the multipart namespace for a
// later part's stripe 0, its head; and "<prefix>.<part>_<stripe>" in the
// shadow namespace after it. The rule's override prefix replaces the
// manifest's. Like radosgw it prints part and stripe as ints.
func (m Manifest) StripeObj(part uint32, stripe uint64) Obj {
	//nolint:gosec // get_implicit_location prints (int)cur_part_id and (int)cur_stripe
	return implicitLocation(&m, int32(part), int32(stripe), m.MaxHeadSize, m.Rules[0].OverridePrefix).obj
}

// Append is RGWObjManifest::append for rule-based manifests
// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/driver/rados/rgw_obj_manifest.cc#L44-L132 at v19.2.6
// and v20.2.4), which RadosMultipartUpload::complete calls for each part in
// turn, but for the name of a part after a gap. A manifest without rules adopts
// the part whole, but for the head's placement rule, which stays m's:
// RGWObjManifest's operator= leaves it out
// (https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/driver/rados/rgw_obj_manifest.h#L229-L243 at v19.2.7,
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/driver/rados/rgw_obj_manifest.h#L229-L243 at v20.2.4).
// Otherwise each of the part's rules, in order, is absorbed into m's last rule
// while its part size, stripe size and prefix match and its part number is the
// one m's last rule reaches next. At the first that is not, it and the rest
// are added shifted by m's size, and all take its prefix as their override
// when that is not m's. A rule without a part size is given the rest of its
// manifest when it is compared, and m's last rule keeps it. m's size then
// grows by the part's. Append fails with ErrExplicitManifest, leaving m
// unchanged, where radosgw would convert both manifests to explicit ones.
//
// radosgw leaves the override out where only the part number does not match
// (https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/driver/rados/rgw_obj_manifest.cc#L106-L114 at v19.2.7
// and v20.2.4), so the part is named under m's prefix, where it is not when
// the prefix it shares with the part before it is an override (NameParts;
// docs/differences.md, "A completed object names a part after a gap in the part
// numbers under its own prefix").
func (m *Manifest) Append(part Manifest) error {
	if m.ExplicitObjs || part.ExplicitObjs {
		return ErrExplicitManifest
	}
	if len(m.Rules) == 0 {
		rule := m.HeadPlacementRule
		*m = part
		m.HeadPlacementRule = rule
		m.Objs = maps.Clone(part.Objs)
		m.Rules = maps.Clone(part.Rules)
		return nil
	}
	keys := sortedKeys(part.Rules)
	if len(keys) == 0 {
		return ErrExplicitManifest
	}
	if m.Prefix == "" {
		m.Prefix = part.Prefix
	}
	// The C++ fills a part rule's missing part size in the part's own map,
	// which append_rules then copies from.
	rules := maps.Clone(part.Rules)
	for i, k := range keys {
		lastKey := lastRuleKey(m.Rules)
		last := m.Rules[lastKey]
		if last.PartSize == 0 {
			last.PartSize = m.ObjSize - last.StartOfs
			m.Rules[lastKey] = last
		}
		next := rules[k]
		if next.PartSize == 0 {
			next.PartSize = part.ObjSize - next.StartOfs
			rules[k] = next
		}
		lastPrefix := cmp.Or(last.OverridePrefix, m.Prefix)
		nextPrefix := cmp.Or(next.OverridePrefix, part.Prefix)
		expected := uint64(last.StartPartNum) + 1
		if last.PartSize > 0 {
			expected = uint64(last.StartPartNum) + (m.ObjSize+next.StartOfs-last.StartOfs)/last.PartSize
		}
		if last.PartSize != next.PartSize || last.StripeMaxSize != next.StripeMaxSize || lastPrefix != nextPrefix || expected != uint64(next.StartPartNum) {
			var override *string
			if nextPrefix != m.Prefix {
				override = &nextPrefix
			}
			m.appendRules(rules, keys[i:], override)
			break
		}
	}
	m.ObjSize += part.ObjSize
	return nil
}

// NameParts is m, the manifest stored with an object, with each part under the
// prefix its data has. RGWObjManifest::append, a radosgw's or that of an
// rgw-go before Append differed, starts a rule for the second of two parts
// that share a size and a prefix but not consecutive numbers, and leaves that
// prefix out of it (Append). Before v9.0.1 it left it out without a gap too
// (https://tracker.ceph.com/issues/11622). Where the prefix is an override, the
// rule names the part under the object's prefix, its lowest part's.
//
// Such a rule shows itself when the object's prefix is the random one of a part
// that was sent again: that prefix has one part, the lowest, so no rule after an
// override can mean it. The rule has the sizes of the one before it, whose
// override is the one left out. An object whose prefix is its upload's own may
// have any part under it, and is left as it is, as is every manifest with
// another such rule, which append does not make. So is an empty last part, of
// which there is nothing to read. m's own rules are not changed.
func (m Manifest) NameParts() Manifest {
	if m.ExplicitObjs || len(m.Rules) < 2 || !randomPrefix(m.Prefix) {
		return m
	}
	keys := m.dataRules()
	var named map[uint64]ManifestRule
	var last ManifestRule
	for i := range keys {
		r := m.rule(keys, i)
		if r.OverridePrefix == "" && last.OverridePrefix != "" {
			if r.PartSize != last.PartSize || r.StripeMaxSize != last.StripeMaxSize {
				return m
			}
			if named == nil {
				named = maps.Clone(m.Rules)
			}
			r.OverridePrefix = last.OverridePrefix
			stored := m.Rules[keys[i]]
			stored.OverridePrefix = r.OverridePrefix
			named[keys[i]] = stored
		}
		last = r
	}
	if named != nil {
		m.Rules = named
	}
	return m
}

// dataRules is where m's rules start, in order, but for one past the object's
// last byte, an empty last part's.
func (m *Manifest) dataRules() []uint64 {
	return slices.DeleteFunc(sortedKeys(m.Rules), func(ofs uint64) bool { return ofs >= m.ObjSize })
}

// rule is m's rule at keys[i], its part size filled in where it is left to the
// size of the object, as RGWObjManifest::append fills the last rule's.
func (m *Manifest) rule(keys []uint64, i int) ManifestRule {
	r := m.Rules[keys[i]]
	if r.PartSize == 0 && i == len(keys)-1 {
		r.PartSize = m.ObjSize - r.StartOfs
	}
	return r
}

// randomPrefix reports whether prefix is that of a part sent again,
// "<key>.<random>", and not an upload's, "<key>.<upload id>": the random
// characters are gen_rand_alphanumeric's
// (https://github.com/ceph/ceph/blob/v19.2.7/src/common/random_string.cc#L45-L51 at v19.2.7,
// https://github.com/ceph/ceph/blob/v20.2.4/src/common/random_string.cc#L45-L51 at v20.2.4),
// and an upload id has another as its second
// (https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_multi.h#L15-L16 at v19.2.7,
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_multi.h#L15-L16 at v20.2.4).
func randomPrefix(prefix string) bool {
	dot := strings.LastIndexByte(prefix, '.')
	drawn := prefix[dot+1:]
	return dot >= 0 && drawn != "" && strings.IndexFunc(drawn, func(c rune) bool {
		return (c < '0' || c > '9') && (c < 'A' || c > 'Z') && (c < 'a' || c > 'z') && c != '-' && c != '_'
	}) < 0
}

// SameParts reports whether m and o, manifests of completed uploads, are of one
// object: every field is the same but the head's placement rule, and the rules
// name the same parts (SameStripes). The head's rule places the head's data, of
// which such an object has none, and it is empty in what Append makes and set
// in what rgw-go stored before Append left it out.
func (m Manifest) SameParts(o Manifest) bool {
	if !m.SameStripes(o) {
		return false
	}
	bare := func(m Manifest) []byte {
		m.HeadPlacementRule, m.Rules = PlacementRule{}, nil
		e := denc.NewEncoder()
		m.Encode(e, denc.Tentacle)
		return e.Bytes()
	}
	return bytes.Equal(bare(m), bare(o))
}

// SameStripes reports whether the rules of m and o lay out the same parts under
// the same names, whichever of a radosgw's Append and rgw-go's stored them
// (NameParts): the two split a run of parts after a gap into rules differently.
func (m Manifest) SameStripes(o Manifest) bool {
	return m.ObjSize == o.ObjSize && m.Prefix == o.Prefix && slices.Equal(m.runs(), o.runs())
}

// runs is the fewest rules that lay out m's parts, in order, each with the
// prefix its parts are under.
func (m Manifest) runs() []ManifestRule {
	m = m.NameParts()
	keys := m.dataRules()
	runs := make([]ManifestRule, 0, len(keys))
	for i := range keys {
		r := m.rule(keys, i)
		r.OverridePrefix = cmp.Or(r.OverridePrefix, m.Prefix)
		if len(runs) > 0 {
			last := runs[len(runs)-1]
			next := last
			next.StartOfs = r.StartOfs
			if last.PartSize > 0 {
				size := r.StartOfs - last.StartOfs
				next.StartPartNum += uint32(size / last.PartSize) //nolint:gosec // a rule's part numbers are 32 bits
				if size%last.PartSize == 0 && r == next {
					continue
				}
			}
		}
		runs = append(runs, r)
	}
	return runs
}

// appendRules is RGWObjManifest::append_rules: the rules at keys, shifted by
// m's size, each with the override prefix when one is given.
func (m *Manifest) appendRules(rules map[uint64]ManifestRule, keys []uint64, override *string) {
	for _, k := range keys {
		r := rules[k]
		r.StartOfs += m.ObjSize
		if override != nil {
			r.OverridePrefix = *override
		}
		m.Rules[r.StartOfs] = r
	}
}

// lastRuleKey is the key of rules.rbegin(), the rule at the highest offset.
func lastRuleKey(rules map[uint64]ManifestRule) uint64 {
	var last uint64
	for k := range rules {
		last = max(last, k)
	}
	return last
}
