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

// rgwBIList is rgw_bi_list_op for a request without reshardlog
// (https://github.com/ceph/ceph/blob/v19.2.7/src/cls/rgw/cls_rgw.cc#L3165-L3248 at v19.2.7,
// https://github.com/ceph/ceph/blob/v20.2.4/src/cls/rgw/cls_rgw.cc#L3503-L3595 at v20.2.4):
// the entries after the marker, of name_filter's name alone when it is set,
// from the plain keys below the class's prefix, the instance entries, the OLH
// entries and the plain keys past the prefix, in that order, until max of
// them, 1000 at most. A value that does not decode is EIO. As in the class,
// each range reads on only while the one before it reports no more keys, and
// the filtered plain range reports that by its own prefix, so a page those
// entries fill exactly ends the listing.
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
	const prefix = "\x80"
	limit := int(min(req.Max, 1000))
	keys := slices.Sorted(maps.Keys(call.Stored.Omap))
	var ret rgwcls.BIListRet
	more := false
	// scan lists the keys in takes past the marker, until one stop reports.
	scan := func(typ rgwcls.BIIndexType, in func(k string) bool, name func(*denc.Decoder) string) bool {
		for _, k := range keys {
			if k <= req.Marker || !in(k) {
				continue
			}
			if len(ret.Entries) == limit {
				more = true
				return true
			}
			d := denc.NewDecoder(call.Stored.Omap[k])
			n := name(d)
			switch {
			case d.Err() != nil:
				return false
			case req.NameFilter != "" && n != req.NameFilter:
				if n > req.NameFilter {
					return true
				}
				continue
			}
			ret.Entries = append(ret.Entries, rgwcls.BIEntry{Type: typ, Idx: k, Data: call.Stored.Omap[k]})
		}
		return true
	}
	dirName := func(d *denc.Decoder) string { return rgwcls.DecodeDirEntry(d).Key.Name }
	olhName := func(d *denc.Decoder) string { return rgwcls.DecodeOLHEntry(d).Key.Name }
	plain := func(k string) bool { return strings.HasPrefix(k, req.NameFilter) }
	low := func(k string) bool { return k < prefix && plain(k) }
	high := func(k string) bool { return k > prefix+"9999_" && plain(k) }
	instance := func(k string) bool {
		return strings.HasPrefix(k, rgwcls.InstanceIndexKey(rgwcls.ObjKey{Name: req.NameFilter}, false))
	}
	olh := func(k string) bool { return strings.HasPrefix(k, rgwcls.OLHDataKey(req.NameFilter)) }
	if req.NameFilter == "" {
		instance = func(k string) bool { return strings.HasPrefix(k, "\x801000_") }
	}
	full := func() bool { return more || req.NameFilter != "" && len(ret.Entries) == limit }
	for _, r := range []struct {
		typ  rgwcls.BIIndexType
		in   func(string) bool
		name func(*denc.Decoder) string
	}{
		{rgwcls.BIIndexPlain, low, dirName},
		{rgwcls.BIIndexInstance, instance, dirName},
		{rgwcls.BIIndexOLH, olh, olhName},
		{rgwcls.BIIndexPlain, high, dirName},
	} {
		if full() {
			break
		}
		if !scan(r.typ, r.in, r.name) {
			return nil, -int32(syscall.EIO)
		}
	}
	ret.IsTruncated = more
	return encodeSquid(ret), 0
}
