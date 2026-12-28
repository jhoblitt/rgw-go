package meta

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/jhoblitt/rgw-go/internal/denc"
)

// OLHInfo is RGWOLHInfo
// (https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/driver/rados/rgw_rados.h#L94-L116 at v19.2.7,
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/driver/rados/rgw_rados.h#L96-L118 at v20.2.4),
// which an OLH head holds in AttrOLHInfo: the version its key resolves to,
// and whether that version is a delete marker, which makes the key read as
// absent.
type OLHInfo struct {
	Target  Obj  `json:"target"`
	Removed bool `json:"removed"`
}

// Encode mirrors RGWOLHInfo::encode, ENCODE_START(1, 1).
func (o OLHInfo) Encode(e *denc.Encoder, r denc.Release) {
	f := e.BeginStruct(1, 1)
	o.Target.Encode(e, r)
	e.Bool(o.Removed)
	e.EndStruct(f)
}

// DecodeOLHInfo mirrors RGWOLHInfo::decode, DECODE_START(1).
func DecodeOLHInfo(d *denc.Decoder) OLHInfo {
	h := d.BeginStruct(1)
	o := OLHInfo{Target: DecodeObj(d), Removed: d.Bool()}
	d.EndStruct(h)
	return o
}

// OLHPendingInfo is RGWOLHPendingInfo
// (https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/driver/rados/rgw_rados.h#L118-L138 at v19.2.7,
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/driver/rados/rgw_rados.h#L120-L140 at v20.2.4),
// the value of an attr under AttrOLHPendingPrefix: when its modification
// began.
type OLHPendingInfo struct {
	Time time.Time
}

// Encode mirrors RGWOLHPendingInfo::encode, ENCODE_START(1, 1).
func (p OLHPendingInfo) Encode(e *denc.Encoder, _ denc.Release) {
	f := e.BeginStruct(1, 1)
	e.Time(p.Time)
	e.EndStruct(f)
}

// DecodeOLHPendingInfo mirrors RGWOLHPendingInfo::decode, DECODE_START(1).
func DecodeOLHPendingInfo(d *denc.Decoder) OLHPendingInfo {
	h := d.BeginStruct(1)
	p := OLHPendingInfo{Time: d.Time()}
	d.EndStruct(h)
	return p
}

// MarshalJSON is RGWOLHPendingInfo::dump, the time as utime_t prints it.
func (p OLHPendingInfo) MarshalJSON() ([]byte, error) {
	return json.Marshal(struct {
		Time Time `json:"time"`
	}{Time{p.Time}})
}

const (
	// noUnderscoreAlnum is gen_rand_alphanumeric_no_underscore's table
	// (https://github.com/ceph/ceph/blob/v19.2.7/src/common/random_string.cc#L96-L99 at v19.2.7,
	// https://github.com/ceph/ceph/blob/v20.2.4/src/common/random_string.cc#L96-L99 at v20.2.4).
	noUnderscoreAlnum = "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789-."
	// lowerAlnum is gen_rand_alphanumeric_lower's table
	// (https://github.com/ceph/ceph/blob/v19.2.7/src/common/random_string.cc#L62-L65 at v19.2.7,
	// https://github.com/ceph/ceph/blob/v20.2.4/src/common/random_string.cc#L62-L65 at v20.2.4).
	lowerAlnum = "0123456789abcdefghijklmnopqrstuvwxyz"
)

// instanceLen is OBJ_INSTANCE_LEN less the NUL: radosgw hands
// gen_rand_alphanumeric_no_underscore a buffer of OBJ_INSTANCE_LEN (32)
// bytes, and it draws one character fewer than its size
// (https://github.com/ceph/ceph/blob/v19.2.7/src/common/random_string.cc#L96-L99 at v19.2.7,
// https://github.com/ceph/ceph/blob/v20.2.4/src/common/random_string.cc#L96-L99 at v20.2.4),
// leaving the last byte for the NUL.
const instanceLen = 31

// NewInstance is RGWRados::gen_rand_obj_instance_name
// (https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/driver/rados/rgw_rados.cc#L8868-L8877 at v19.2.7,
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/driver/rados/rgw_rados.cc#L9614-L9623 at v20.2.4),
// a new version's instance. Its table holds nothing a URL escapes, and no
// '_', which would end the instance early in its head's "_:<instance>_<name>".
func NewInstance() string { return ChooseFrom(noUnderscoreAlnum, instanceLen) }

// olhTagLen is the length of every tag olh_init_modification_impl draws.
const olhTagLen = 32

// NewOLHTag is a tag olh_init_modification_impl
// (https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/driver/rados/rgw_rados.cc#L7842-L7887 at v19.2.7,
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/driver/rados/rgw_rados.cc#L8505-L8550 at v20.2.4)
// gives a head it makes an OLH: 32 characters of gen_rand_alphanumeric_lower,
// drawn alike for the AttrOLHIDTag and for the fresh AttrIDTag written with
// it.
func NewOLHTag() string { return ChooseFrom(lowerAlnum, olhTagLen) }

// NewOLHOpTag is the op tag olh_init_modification_impl names a pending
// modification by, at NewOLHTag's lines: the second of now, as utime_t keeps
// it in 32 bits, in 16 hex digits, then gen_rand_alphanumeric_lower to 32
// characters. now must be the Time of the OLHPendingInfo stored under the
// name, as radosgw takes both from one clock read: check_pending_olh_entries
// (https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/driver/rados/rgw_rados.cc#L8904-L8934 at v19.2.7,
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/driver/rados/rgw_rados.cc#L9650-L9680 at v20.2.4)
// sweeps expired pending attrs in name order and stops at the first that has
// not expired, so the names must sort as the times they store do.
func NewOLHOpTag(now time.Time) string {
	prefix := fmt.Sprintf("%016x", uint32(now.Unix())) //nolint:gosec // utime_t truncates seconds to u32
	return prefix + ChooseFrom(lowerAlnum, olhTagLen-len(prefix))
}

// olhWriterLen is how many of an op tag's last characters NewOLHOpTagOf takes
// from the writer.
const olhWriterLen = 8

// NewOLHOpTagOf is NewOLHOpTag with its last characters taken from writer, a
// write tag, instead of drawn, so that OLHOpTagIsOf finds the writer's own
// entries in an OLH log later. radosgw compares op tags whole and reads nothing
// from them.
func NewOLHOpTagOf(now time.Time, writer string) string {
	tag := NewOLHOpTag(now)
	return tag[:olhTagLen-olhWriterLen] + olhWriter(writer)
}

// OLHOpTagIsOf reports whether NewOLHOpTagOf made opTag for writer.
func OLHOpTagIsOf(opTag, writer string) bool {
	return len(opTag) == olhTagLen && opTag[olhTagLen-olhWriterLen:] == olhWriter(writer)
}

// The lengths of an op tag NewOLHOpTagFor made: the second and sixteen drawn
// characters, as in every op tag, a digest of olhNameLen characters of each of
// two names, and one of olhMarkLen characters of all that.
//
// radosgw makes its op tags 32 characters long
// (https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/driver/rados/rgw_rados.cc#L7873-L7882 at v19.2.7,
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/driver/rados/rgw_rados.cc#L8536-L8545 at v20.2.4)
// but takes any: the index holds them as strings
// (https://github.com/ceph/ceph/blob/v19.2.7/src/cls/rgw/cls_rgw_types.h#L523 at v19.2.7,
// https://github.com/ceph/ceph/blob/v20.2.4/src/cls/rgw/cls_rgw_types.h#L522 at v20.2.4),
// and nothing parses one. What bounds them is the name of the pending attr, which
// an OSD refuses above osd_max_attr_name_len, 100 by default
// (https://github.com/ceph/ceph/blob/v19.2.7/src/common/options/global.yaml.in#L3746-L3749 at v19.2.7,
// https://github.com/ceph/ceph/blob/v20.2.4/src/common/options/global.yaml.in#L3803-L3806 at v20.2.4).
// These make it 85.
const (
	olhNameLen    = 14
	olhMarkLen    = 4
	olhDataTagLen = olhTagLen + 2*olhNameLen + olhMarkLen
)

// OLHData is what NewOLHOpTagFor tells the data of a null version by: two names
// of it, either of which is enough, as some writes that keep the data change one
// of them. An empty name matches nothing.
type OLHData struct{ Tail, Written string }

// NewOLHOpTagFor is NewOLHOpTag followed by digests of data, the null data on
// the head the modification begins on, so that OLHOpTagData tells later whether a
// removal logged under the tag was logged for the data a head holds. The OLH log
// names a version and not its data.
//
// Other data has a digest of data's by chance once in 36^14, 6e21. A removal
// would then take a write that came after it.
func NewOLHOpTagFor(now time.Time, data OLHData) string {
	tag := NewOLHOpTag(now) + olhDigest("tail "+data.Tail, olhNameLen) + olhDigest("written "+data.Written, olhNameLen)
	return tag + olhDigest(tag, olhMarkLen)
}

// OLHOpTagData reports whether the modification of opTag began on data, and
// whether opTag says so, which only one of NewOLHOpTagFor's does.
func OLHOpTagData(opTag string, data OLHData) (same, told bool) {
	const written, mark = olhTagLen + olhNameLen, olhTagLen + 2*olhNameLen
	if len(opTag) != olhDataTagLen || opTag[mark:] != olhDigest(opTag[:mark], olhMarkLen) {
		return false, false
	}
	return data.Tail != "" && opTag[olhTagLen:written] == olhDigest("tail "+data.Tail, olhNameLen) ||
		data.Written != "" && opTag[written:mark] == olhDigest("written "+data.Written, olhNameLen), true
}

// rewriteMark comes before the root in a tag RewriteTag made.
const rewriteMark = ".rewrites."

const rewriteRootLen = 24

// RewriteTag is tag, the write tag of a write that stores the data of the head it
// read again, over that head alone, with the name of that data added: tail is the
// tail tag of the head. TailRoot answers the same for the two. radosgw takes any
// string for a tag.
func RewriteTag(tag, tail string) string { return tag + rewriteMark + TailRoot(tail) }

// TailRoot names the write that brought the data of a head with the tail tag
// tail into its key: every rewrite of that data, and every rewrite of a rewrite, has
// the root of the first. It is empty for an empty tail.
func TailRoot(tail string) string {
	if tail == "" {
		return ""
	}
	if i := strings.LastIndex(tail, rewriteMark); i >= 0 && len(tail) == i+len(rewriteMark)+rewriteRootLen {
		return tail[i+len(rewriteMark):]
	}
	return olhDigest("root "+tail, rewriteRootLen)
}

func olhWriter(writer string) string { return olhDigest(writer, olhWriterLen) }

// olhDigest is n characters of an op tag's alphabet made from v.
func olhDigest(v string, n int) string {
	sum := sha256.Sum256([]byte(v))
	b := make([]byte, n)
	for i := range b {
		b[i] = lowerAlnum[int(sum[i])%len(lowerAlnum)]
	}
	return string(b)
}
