package meta

import (
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/jhoblitt/rgw-go/internal/denc"
)

// Multipart object names, RGWMPObj (services/svc_tier_rados.h) and
// MP_META_SUFFIX
// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/services/svc_tier_rados.cc#L8),
// identical at v19.2.6 and v20.2.4.
const (
	MultipartMetaSuffix = ".meta"
	// MultipartUploadIDPrefix starts every upload id radosgw makes,
	// MULTIPART_UPLOAD_ID_PREFIX
	// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/rgw_multi.h#L16).
	MultipartUploadIDPrefix = "2~"
	// MultipartUploadIDPrefixLegacy is MULTIPART_UPLOAD_ID_PREFIX_LEGACY
	// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/rgw_multi.h#L15).
	MultipartUploadIDPrefixLegacy = "2/"
)

// MultipartMetaName is RGWMPObj::get_meta: "<key>.<uploadID>.meta", the name
// of the upload's meta object in the multipart namespace. RGWMPObj::init
// clears every name of an object without a key, so an empty key yields "".
func MultipartMetaName(key, uploadID string) string {
	if key == "" {
		return ""
	}
	return key + "." + uploadID + MultipartMetaSuffix
}

// MultipartPrefix is the manifest prefix MultipartObjectProcessor::prepare
// sets: "<key>.<unique>", where unique is the upload id, or the 32-character
// random string process_first_chunk falls back to when the part head already
// exists, as it does for a part uploaded again
// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/driver/rados/rgw_putobj_processor.cc#L414-L439
// and
// https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/driver/rados/rgw_putobj_processor.cc#L484-L489 at v19.2.6,
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/driver/rados/rgw_putobj_processor.cc#L448-L473
// and
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/driver/rados/rgw_putobj_processor.cc#L518-L523 at v20.2.4).
func MultipartPrefix(key, unique string) string { return key + "." + unique }

// MultipartPartName is RGWMPObj::get_part: "<prefix>.<n>", the part head's
// name in the multipart namespace, with n printed as the int get_part takes.
func MultipartPartName(prefix string, n uint32) string {
	return prefix + "." + strconv.Itoa(int(int32(n))) //nolint:gosec // get_part's num is an int
}

// MultipartPartKey is the meta object's omap key for part n of an upload
// whose id IsV2UploadID: "part." and n as %08d
// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/driver/rados/rgw_putobj_processor.cc#L534-L543
// and
// https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/driver/rados/rgw_sal_rados.cc#L3352-L3356 at v19.2.6,
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/driver/rados/rgw_putobj_processor.cc#L572-L581
// and
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/driver/rados/rgw_sal_rados.cc#L4198-L4202 at v20.2.4).
// An older upload keys its parts by the part number as the request spelled
// it.
func MultipartPartKey(n uint32) string {
	return fmt.Sprintf("part.%08d", int32(n)) //nolint:gosec // MultipartObjectProcessor's part_num is an int
}

// ParseMultipartMeta is RGWMPObj::from_meta
// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/services/svc_tier_rados.h#L76-L87 at v19.2.6
// and v20.2.4): the key and upload id of a meta object's name, split at
// its last two dots, and false when the name has no dot, or none before
// its last one. A name whose only dot leads it, as ".meta"'s does, is the
// exception: from_meta's second rfind starts from npos and finds that dot
// again. A split that leaves the key empty succeeds with both parts empty,
// as RGWMPObj::init clears an object without a key.
func ParseMultipartMeta(name string) (key, uploadID string, ok bool) {
	end := strings.LastIndexByte(name, '.')
	if end < 0 {
		return "", "", false
	}
	mid := 0
	if end > 0 {
		if mid = strings.LastIndexByte(name[:end], '.'); mid < 0 {
			return "", "", false
		}
	}
	if mid == 0 {
		return "", "", true
	}
	return name[:mid], name[mid+1 : end], true
}

// IsMultipartMeta is MultipartMetaFilter
// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/services/svc_tier_rados.cc#L10-L32):
// the name is longer than ".meta", ends in it, and has a dot before it.
func IsMultipartMeta(name string) bool {
	rest, ok := strings.CutSuffix(name, MultipartMetaSuffix)
	return ok && rest != "" && strings.IndexByte(rest, '.') >= 0
}

// IsV2UploadID is is_v2_upload_id
// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/rgw_multi.cc#L76-L82):
// an upload id with either prefix keys its parts as MultipartPartKey does.
func IsV2UploadID(id string) bool {
	return strings.HasPrefix(id, MultipartUploadIDPrefix) || strings.HasPrefix(id, MultipartUploadIDPrefixLegacy)
}

// UploadPartInfo is RGWUploadPartInfo
// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/rgw_basic_types.h#L253 at v19.2.6,
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_basic_types.h#L270 at v20.2.4):
// one registered part, stored under MultipartPartKey in the meta object's
// omap. The zero value lacks the C++ member defaults;
// DecodeUploadPartInfo fills them for the fields an older version lacks.
type UploadPartInfo struct {
	Num           uint32
	Size          uint64
	ETag          string
	Modified      time.Time
	Manifest      Manifest
	Compression   CompressionInfo
	AccountedSize uint64
	// PastPrefixes is the std::set of the prefixes the part was uploaded
	// under before, whose objects completion or abort removes; it encodes
	// sorted, each once.
	PastPrefixes []string
	// Cksum is Tentacle's std::optional<rgw::cksum::Cksum>, carried as
	// encoded: nil when absent, else the presence byte 1 and the checksum's
	// own ENCODE_START frame, version 2, as cksum.Cksum encodes it.
	Cksum []byte
}

// Encode mirrors RGWUploadPartInfo::encode, ENCODE_START(5, 2) on Squid and
// ENCODE_START(6, 2) with the checksum on Tentacle
// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/rgw_basic_types.h#L268 at v19.2.6,
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_basic_types.h#L286 at v20.2.4).
func (p UploadPartInfo) Encode(e *denc.Encoder, r denc.Release) {
	v := uint8(5)
	if r >= denc.Tentacle {
		v = 6
	}
	f := e.BeginStruct(v, 2)
	e.U32(p.Num)
	e.U64(p.Size)
	e.String(p.ETag)
	e.Time(p.Modified)
	p.Manifest.Encode(e, r)
	p.Compression.Encode(e, r)
	e.U64(p.AccountedSize)
	denc.EncodeSlice(e, stringSet(p.PastPrefixes), (*denc.Encoder).String)
	if v >= 6 {
		if p.Cksum == nil {
			e.Bool(false)
		} else {
			e.Raw(p.Cksum)
		}
	}
	e.EndStruct(f)
}

// DecodeUploadPartInfo mirrors RGWUploadPartInfo::decode,
// DECODE_START_LEGACY_COMPAT_LEN(6, 2, 2): the manifest from version 3, the
// compression info and accounted size from 4, with the accounted size the
// size before that, the past prefixes from 5 and the checksum from 6.
func DecodeUploadPartInfo(d *denc.Decoder) UploadPartInfo {
	h := d.BeginStructLegacy(6, 2, 2, 0)
	p := UploadPartInfo{Manifest: NewManifest(), Compression: NewCompressionInfo()}
	p.Num = d.U32()
	p.Size = d.U64()
	p.ETag = d.String()
	p.Modified = d.Time()
	if h.Version >= 3 {
		p.Manifest = DecodeManifest(d)
	}
	if h.Version >= 4 {
		p.Compression = DecodeCompressionInfo(d)
		p.AccountedSize = d.U64()
	} else {
		p.AccountedSize = p.Size
	}
	if h.Version >= 5 {
		p.PastPrefixes = stringSet(denc.DecodeSlice(d, (*denc.Decoder).String))
	}
	if h.Version >= 6 && d.Bool() {
		p.Cksum = decodeCksum(d)
	}
	d.EndStruct(h)
	return p
}

// decodeCksum reads a present rgw::cksum::Cksum as Cksum::decode does,
// DECODE_START(2) with the flags 0 before version 2, and returns it as
// UploadPartInfo.Cksum carries it: the version 2 record Cksum::encode writes
// whatever version it read
// (https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_cksum.h#L258-L281 at v20.2.4).
// The type and the digest's size are kept unchecked, for cksum.DecodeCksum to
// refuse where the checksum is used.
func decodeCksum(d *denc.Decoder) []byte {
	h := d.BeginStruct(2)
	typ := d.U16()
	size := d.U16()
	digest := d.Raw(int(size))
	var flags uint16
	if h.Version >= 2 {
		flags = d.U16()
	}
	d.EndStruct(h)
	if d.Err() != nil {
		return nil
	}
	e := denc.NewEncoder()
	e.Bool(true)
	f := e.BeginStruct(2, 1)
	e.U16(typ)
	e.U16(size)
	e.Raw(digest)
	e.U16(flags)
	e.EndStruct(f)
	return e.Bytes()
}

// MultipartUploadInfo is multipart_upload_info
// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/rgw_common.h#L1508 at v19.2.6,
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_common.h#L1552 at v20.2.4),
// the meta object's data: the upload's destination placement and the
// object lock settings its initiation gave.
type MultipartUploadInfo struct {
	DestPlacement PlacementRule
	// Retention is nil when obj_retention_exist is false.
	Retention *ObjectRetention
	// LegalHold is nil when obj_legal_hold_exist is false.
	LegalHold *ObjectLegalHold
	// CksumType is Tentacle's rgw::cksum::Type, 0 for none.
	CksumType uint16
	// CksumFlags is Tentacle's cksum_flags, 0 for FLAG_CKSUM_NONE.
	CksumFlags uint16
}

// Encode mirrors multipart_upload_info::encode, ENCODE_START(2, 1) on Squid
// and ENCODE_START(4, 1) with the checksum type and flags on Tentacle. The
// retention and legal hold are written whether they exist or not, a default
// one in their place when they do not.
func (u MultipartUploadInfo) Encode(e *denc.Encoder, r denc.Release) {
	v := uint8(2)
	if r >= denc.Tentacle {
		v = 4
	}
	f := e.BeginStruct(v, 1)
	u.DestPlacement.Encode(e, r)
	e.Bool(u.Retention != nil)
	e.Bool(u.LegalHold != nil)
	var ret ObjectRetention
	if u.Retention != nil {
		ret = *u.Retention
	}
	ret.Encode(e, r)
	var hold ObjectLegalHold
	if u.LegalHold != nil {
		hold = *u.LegalHold
	}
	hold.Encode(e, r)
	if v >= 4 {
		e.U16(u.CksumType)
		e.U16(u.CksumFlags)
	}
	e.EndStruct(f)
}

// DecodeMultipartUploadInfo mirrors multipart_upload_info::decode as
// Tentacle has it, DECODE_START_LEGACY_COMPAT_LEN(4, 1, 1): the object lock
// settings from version 2, the checksum type from 3 and its flags from 4.
// Squid's DECODE_START(2) reads the same fields of what either writes.
func DecodeMultipartUploadInfo(d *denc.Decoder) MultipartUploadInfo {
	h := d.BeginStructLegacy(4, 1, 1, 0)
	var u MultipartUploadInfo
	u.DestPlacement = DecodePlacementRule(d)
	if h.Version >= 2 {
		hasRet, hasHold := d.Bool(), d.Bool()
		ret := DecodeObjectRetention(d)
		hold := DecodeObjectLegalHold(d)
		if hasRet {
			u.Retention = &ret
		}
		if hasHold {
			u.LegalHold = &hold
		}
		if h.Version >= 3 {
			u.CksumType = d.U16()
		}
		if h.Version >= 4 {
			u.CksumFlags = d.U16()
		}
	}
	d.EndStruct(h)
	return u
}

// IsUploadPrefix reports whether prefix is an upload's own, MultipartPrefix of
// its key and id, rather than the random one a part sent again takes. An upload
// id holds no ".".
func IsUploadPrefix(prefix string) bool {
	return IsV2UploadID(prefix[strings.LastIndexByte(prefix, '.')+1:])
}
