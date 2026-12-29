package radosclient

import (
	"bytes"
	"cmp"
	"encoding/base64"
	"encoding/binary"
	"fmt"
	"math/bits"
	"strings"
)

// RJenkins is ceph_str_hash_rjenkins, Bob Jenkins' lookup2 hash, which a
// pool of the default object_hash places objects by
// (https://github.com/ceph/ceph/blob/v19.2.6/src/common/ceph_hash.cc#L22-L78 at v19.2.6
// and v20.2.4).
func RJenkins(k []byte) uint32 {
	a, b, c := uint32(0x9e3779b9), uint32(0x9e3779b9), uint32(0)
	length := uint32(len(k)) //nolint:gosec // the C takes the length as an unsigned int
	for len(k) >= 12 {
		a += binary.LittleEndian.Uint32(k[0:4])
		b += binary.LittleEndian.Uint32(k[4:8])
		c += binary.LittleEndian.Uint32(k[8:12])
		a, b, c = mix(a, b, c)
		k = k[12:]
	}
	// The length goes into c's low byte, so the tail's bytes for c start at
	// its second.
	c += length
	switch len(k) {
	case 11:
		c += uint32(k[10]) << 24
		fallthrough
	case 10:
		c += uint32(k[9]) << 16
		fallthrough
	case 9:
		c += uint32(k[8]) << 8
		fallthrough
	case 8:
		b += uint32(k[7]) << 24
		fallthrough
	case 7:
		b += uint32(k[6]) << 16
		fallthrough
	case 6:
		b += uint32(k[5]) << 8
		fallthrough
	case 5:
		b += uint32(k[4])
		fallthrough
	case 4:
		a += uint32(k[3]) << 24
		fallthrough
	case 3:
		a += uint32(k[2]) << 16
		fallthrough
	case 2:
		a += uint32(k[1]) << 8
		fallthrough
	case 1:
		a += uint32(k[0])
	}
	_, _, c = mix(a, b, c)
	return c
}

// mix is lookup2's mix macro, returning the state it leaves.
func mix(a0, b0, c0 uint32) (a, b, c uint32) {
	a, b, c = a0, b0, c0
	a -= b
	a -= c
	a ^= c >> 13
	b -= c
	b -= a
	b ^= a << 8
	c -= a
	c -= b
	c ^= b >> 13
	a -= b
	a -= c
	a ^= c >> 12
	b -= c
	b -= a
	b ^= a << 16
	c -= a
	c -= b
	c ^= b >> 5
	a -= b
	a -= c
	a ^= c >> 3
	b -= c
	b -= a
	b ^= a << 10
	c -= a
	c -= b
	c ^= b >> 15
	return a, b, c
}

// PlacementHash is the hash RADOS places an object without a locator by:
// pg_pool_t::hash_key under the default object_hash, rjenkins of ns, a 0x1f
// and oid, or of oid alone in the default namespace
// (https://github.com/ceph/ceph/blob/v19.2.6/src/osd/osd_types.cc#L1785-L1796 at v19.2.6,
// https://github.com/ceph/ceph/blob/v20.2.4/src/osd/osd_types.cc#L1794-L1805 at v20.2.4).
// An object with a locator is placed by the locator's hash in the name's place
// (https://github.com/ceph/ceph/blob/v19.2.7/src/osd/OSDMap.cc#L2685-L2695,
// https://github.com/ceph/ceph/blob/v20.2.4/src/osd/OSDMap.cc#L2711-L2721).
func PlacementHash(ns, oid string) uint32 {
	if ns == "" {
		return RJenkins([]byte(oid))
	}
	return RJenkins([]byte(ns + "\x1f" + oid))
}

// The versions of the token form: the name of an object without a locator, and
// an object with one.
const (
	listTokenName    = "1:"
	listTokenLocated = "2:"
)

// EncodeListToken is the token that resumes a listing after the object oid
// under locator, "" for none: unpadded base64url of "1:" and the name, or of
// "2:", the locator's length as a uvarint, the locator and the name.
func EncodeListToken(oid, locator string) string {
	raw := []byte(listTokenName)
	if locator != "" {
		raw = binary.AppendUvarint([]byte(listTokenLocated), uint64(len(locator)))
		raw = append(raw, locator...)
	}
	return base64.RawURLEncoding.EncodeToString(append(raw, oid...))
}

// DecodeListToken returns the name and the locator EncodeListToken put in
// token. Any other token, one naming no object among them, is ErrBadOp: no
// listing delivers an object without a name.
func DecodeListToken(token string) (oid, locator string, err error) {
	raw, err := base64.RawURLEncoding.DecodeString(token)
	if err == nil {
		var ok bool
		if oid, ok = strings.CutPrefix(string(raw), listTokenName); !ok {
			oid, locator, ok = cutLocated(raw)
		}
		if ok && oid != "" {
			return oid, locator, nil
		}
	}
	return "", "", fmt.Errorf("radosclient: list token %q: %w", token, ErrBadOp)
}

// cutLocated splits a decoded token of an object with a locator. ok is false
// for one whose length EncodeListToken does not write: none, 0, more than what
// follows it, or one in more bytes than it takes.
func cutLocated(raw []byte) (oid, locator string, ok bool) {
	raw, ok = bytes.CutPrefix(raw, []byte(listTokenLocated))
	if !ok {
		return "", "", false
	}
	n, size := binary.Uvarint(raw)
	if size <= 0 || n == 0 || size != len(binary.AppendUvarint(nil, n)) {
		return "", "", false
	}
	rest := string(raw[size:])
	if n > uint64(len(rest)) {
		return "", "", false
	}
	return rest[n:], rest[:n], true
}

// ListPos is an object's place in a listing of one namespace, which is in
// hobject order: by the bit-reversed hash, then by the locator, the name
// standing in for one that is not set, then by name (cmp,
// https://github.com/ceph/ceph/blob/v19.2.6/src/common/hobject.cc#L335-L370 at v19.2.6,
// https://github.com/ceph/ceph/blob/v20.2.4/src/common/hobject.cc#L331-L366 at v20.2.4).
type ListPos struct {
	Hash uint32
	Key  string // hobject_t::get_effective_key
	OID  string
}

// NewListPos is the place in namespace ns of the object oid under locator, ""
// for none.
func NewListPos(ns, oid, locator string) ListPos {
	key := cmp.Or(locator, oid)
	return ListPos{Hash: PlacementHash(ns, key), Key: key, OID: oid}
}

// After reports whether p comes after q.
func (p ListPos) After(q ListPos) bool {
	return cmp.Or(
		cmp.Compare(bits.Reverse32(p.Hash), bits.Reverse32(q.Hash)),
		cmp.Compare(p.Key, q.Key),
		cmp.Compare(p.OID, q.OID),
	) > 0
}
