package fakerados

import (
	"maps"
	"slices"
	"strings"
	"syscall"

	rgwcls "github.com/jhoblitt/rgw-go/internal/cls/rgw"
	"github.com/jhoblitt/rgw-go/internal/denc"
)

// The methods RGWClass emulates of those that read and write index entries by
// their keys, bi_get and bi_list, which the class registers CLS_METHOD_RD
// (https://github.com/ceph/ceph/blob/v19.2.7/src/cls/rgw/cls_rgw.cc#L4710-L4712 at v19.2.7,
// https://github.com/ceph/ceph/blob/v20.2.4/src/cls/rgw/cls_rgw.cc#L5127-L5130 at v20.2.4).
var _ = rgwTable(methodTable{
	"bi_get":  {fn: rgwBIGet},
	"bi_list": {fn: rgwBIList},
})

// rgwBIGet is rgw_bi_get_op
// (https://github.com/ceph/ceph/blob/v19.2.7/src/cls/rgw/cls_rgw.cc#L2617-L2664 at v19.2.7,
// https://github.com/ceph/ceph/blob/v20.2.4/src/cls/rgw/cls_rgw.cc#L2785-L2832 at v20.2.4,
// the same code): the stored value of the key the type names, as stored.
// Plain names the name verbatim, so any key can be read through it; Instance
// is encode_obj_index_key, which keeps an empty instance on the plain key,
// the version marker once the name is versioned, and maps no "null"; OLH is
// the name's OLH data key, whatever the instance. Any other type is EINVAL
// and a key with no entry ENOENT.
func rgwBIGet(call *ClassCall) (out []byte, rval int32) {
	op, rval := decodeRequest(call.In, rgwcls.DecodeBIGetOp)
	if rval < 0 {
		return nil, rval
	}
	var idx string
	switch op.Type {
	case rgwcls.BIIndexPlain:
		idx = op.Key.Name
	case rgwcls.BIIndexInstance:
		idx = rgwObjIndexKey(op.Key)
	case rgwcls.BIIndexOLH:
		idx = rgwcls.OLHDataKey(op.Key.Name)
	default:
		return nil, -int32(syscall.EINVAL)
	}
	if call.Stored == nil {
		return nil, -int32(syscall.ENOENT)
	}
	b, ok := call.Stored.Omap[idx]
	if !ok {
		return nil, -int32(syscall.ENOENT)
	}
	return encodeSquid(rgwcls.BIGetRet{Entry: rgwcls.BIEntry{Type: op.Type, Idx: idx, Data: b}}), 0
}

// biListEnd is BI_PREFIX_END, past every special entry and below every plain
// one that does not begin with an ASCII character.
const biListEnd = "\x809999_"

// rgwBIList is rgw_bi_list_op for a request without reshardlog
// (https://github.com/ceph/ceph/blob/v19.2.7/src/cls/rgw/cls_rgw.cc#L3165-L3248 at v19.2.7,
// https://github.com/ceph/ceph/blob/v20.2.4/src/cls/rgw/cls_rgw.cc#L3503-L3595 at v20.2.4):
// the entries after the marker, of name_filter's name alone when it is set,
// from the plain keys below the class's prefix, the instance entries, the OLH
// entries and the plain keys past the prefix, in that order, until max of
// them, 1000 at most. A value that does not decode is EIO.
//
// Each range runs only while the one before it reports no more keys, and is
// given what is left of the page, 0 included, in the class's own uint32
// arithmetic, so that the answers at a page's exact end are the class's.
func rgwBIList(call *ClassCall) (out []byte, rval int32) {
	req, rval := decodeRequest(call.In, rgwcls.DecodeBIListOp)
	if rval < 0 {
		return nil, rval
	}
	if req.ReshardLog {
		return nil, -int32(syscall.EOPNOTSUPP)
	}
	if call.Stored == nil {
		return nil, -int32(syscall.ENOENT)
	}
	l := biLister{omap: call.Stored.Omap, keys: slices.Sorted(maps.Keys(call.Stored.Omap)), name: req.NameFilter, marker: req.Marker}
	instances, olhs := "\x801000_", "\x801001_"
	if l.name != "" {
		instances, olhs = rgwcls.InstanceIndexKey(rgwcls.ObjKey{Name: l.name}, false), rgwcls.OLHDataKey(l.name)
	}
	limit := min(req.Max, 1000)
	for _, list := range []func(uint32) bool{
		func(n uint32) bool { return req.Marker >= "\x80" || l.plain(req.Marker, "\x80", n) },
		func(n uint32) bool {
			return l.special(rgwcls.BIIndexInstance, instances, n, func(d *denc.Decoder) string { return rgwcls.DecodeDirEntry(d).Key.Name })
		},
		func(n uint32) bool {
			return l.special(rgwcls.BIIndexOLH, olhs, n, func(d *denc.Decoder) string { return rgwcls.DecodeOLHEntry(d).Key.Name })
		},
		func(n uint32) bool { return l.plain(max(req.Marker, biListEnd), "", n) },
	} {
		if l.more {
			break
		}
		if !list(limit - uint32(len(l.entries))) { //nolint:gosec // at most two reads' keys
			return nil, -int32(syscall.EIO)
		}
	}
	ret := rgwcls.BIListRet{Entries: l.entries, IsTruncated: l.more}
	if len(ret.Entries) > int(limit) {
		ret.Entries, ret.IsTruncated = ret.Entries[:limit], true
	}
	return encodeSquid(ret), 0
}

// biLister is one bi_list: the shard it reads, and the entries and the
// "more keys" its ranges have reported so far.
type biLister struct {
	omap         map[string][]byte
	keys         []string
	name, marker string
	entries      []rgwcls.BIEntry
	more         bool
}

// vals is cls_cxx_map_get_vals, and l.more what it reports: up to n keys past
// after that begin with prefix, osd_max_omap_entries_per_request's default of
// 1024 at most, and whether the next key begins with it too, which it
// answers for an n of 0 as well
// (https://github.com/ceph/ceph/blob/v19.2.7/src/osd/PrimaryLogPG.cc#L7718-L7752 at v19.2.7).
func (l *biLister) vals(after, prefix string, n uint32) []string {
	var out []string
	l.more = false
	for _, k := range l.keys {
		if k <= after || !strings.HasPrefix(k, prefix) {
			continue
		}
		if len(out) == int(min(n, 1024)) {
			l.more = true
			break
		}
		out = append(out, k)
	}
	return out
}

func (l *biLister) add(typ rgwcls.BIIndexType, k string) {
	l.entries = append(l.entries, rgwcls.BIEntry{Type: typ, Idx: k, Data: l.omap[k]})
}

// plain is list_plain_entries_help, the plain entries past after and below
// end, none for "". It reports whether each decoded.
func (l *biLister) plain(after, end string, n uint32) bool {
	for _, k := range l.vals(after, l.name, n) {
		if end != "" && k >= end {
			l.more = false
			break
		}
		d := denc.NewDecoder(l.omap[k])
		name := rgwcls.DecodeDirEntry(d).Key.Name
		if d.Err() != nil {
			return false
		}
		if l.name != "" && name > l.name {
			l.more = false
			break
		}
		l.add(rgwcls.BIIndexPlain, k)
	}
	return true
}

// special is list_instance_entries and list_olh_entries, which differ in
// what they decode: the entries whose keys begin with first, first itself
// among them until the marker is past it. It takes that one from n unchecked,
// so an n of 0 wraps and reads a page the caller then drops, which makes the
// reply truncated. It reports whether each decoded.
func (l *biLister) special(typ rgwcls.BIIndexType, first string, n uint32, nameOf func(*denc.Decoder) string) bool {
	start := first
	if biEntryAfter(l.marker, start) {
		start = l.marker
	}
	var keys []string
	if _, ok := l.omap[start]; ok && start != l.marker {
		keys = append(keys, start)
		n--
	}
	if n > 0 {
		keys = append(keys, l.vals(start, "", n)...)
	}
	for _, k := range keys {
		if !strings.HasPrefix(k, first) {
			l.more = false
			break
		}
		d := denc.NewDecoder(l.omap[k])
		name := nameOf(d)
		if d.Err() != nil {
			return false
		}
		if l.name != "" && name != l.name {
			l.more = false
			break
		}
		l.add(typ, k)
	}
	return true
}

// biEntryAfter is bi_entry_gt with first a special key: a plain marker is
// after none, one past every special key included, so a listing resumed from
// such a marker lists the instance and OLH entries again
// (https://github.com/ceph/ceph/blob/v19.2.7/src/cls/rgw/cls_rgw.cc#L86-L117 at v19.2.7,
// https://github.com/ceph/ceph/blob/v20.2.4/src/cls/rgw/cls_rgw.cc#L88-L119 at v20.2.4).
func biEntryAfter(marker, first string) bool {
	return strings.HasPrefix(marker, "\x80") && marker > first
}
