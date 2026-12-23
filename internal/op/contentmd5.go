package op

import (
	"bytes"
	"crypto/md5" //nolint:gosec // Content-MD5 is an MD5

	"github.com/jhoblitt/rgw-go/internal/rgwtext"
)

// ContentMD5 is the request's Content-MD5 decoded as RGWPutObj::execute
// decodes it
// (https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_op.cc#L4184-L4198 at v19.2.7,
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_op.cc#L4393-L4407 at v20.2.4),
// nil when the request carries none. One that ceph_unarmor does not decode to
// 16 bytes, an empty one included, is ErrInvalidDigest. Of a repeated header
// it is the last value, the one a signature covers.
func ContentMD5(r *Request) ([]byte, error) {
	v, ok := HeaderValue(r.Header, "Content-MD5")
	if !ok {
		return nil, nil
	}
	sum, ok := cephUnarmor(rgwtext.CString(v))
	if !ok || len(sum) != md5.Size {
		return nil, ErrInvalidDigest
	}
	return sum, nil
}

// CheckContentMD5 holds body, a request's body read to its end, to the
// request's Content-MD5: ErrInvalidDigest for one ContentMD5 refuses and
// ErrBadDigest for one that is not body's MD5. A SigV2 signature, and a SigV4
// one over UNSIGNED-PAYLOAD, covers the body through this header alone.
// radosgw makes the comparison for an object's data and a lifecycle
// configuration only (docs/differences.md, "A body read whole is held to its
// Content-MD5"). An op that acts without reading a body the request may have
// had calls it with none, so that a digest of a body that is gone is refused.
func CheckContentMD5(r *Request, body []byte) error {
	want, err := ContentMD5(r)
	if err != nil || want == nil {
		return err
	}
	if sum := md5.Sum(body); !bytes.Equal(sum[:], want) { //nolint:gosec // Content-MD5 is an MD5
		return ErrBadDigest
	}
	return nil
}

// cephUnarmor is ceph_unarmor
// (https://github.com/ceph/ceph/blob/v19.2.6/src/common/armor.c#L99-L131 at v19.2.6
// and v20.2.4) into the 17-byte buffer RGWPutObj::execute passes: groups of
// four base64 digits, "-" and "_" read as "+" and "/" and "=" as a zero
// digit, line feeds between groups skipped; an "=" in a group's third or
// fourth place ends the decode there, whatever follows. A group cut short, a
// byte that is no digit and output past the buffer fail.
func cephUnarmor(src string) ([]byte, bool) {
	const capacity = md5.Size + 1
	dst := make([]byte, 0, capacity)
	put := func(c int) bool {
		if len(dst) == capacity {
			return false
		}
		dst = append(dst, byte(c)) //nolint:gosec // the low byte, as SET_DST stores a char
		return true
	}
	for i := 0; i < len(src); {
		if src[i] == '\n' {
			i++
			continue
		}
		if i+4 > len(src) {
			return nil, false
		}
		a, b, c, d := armorBits(src[i]), armorBits(src[i+1]), armorBits(src[i+2]), armorBits(src[i+3])
		if a < 0 || b < 0 || c < 0 || d < 0 {
			return nil, false
		}
		if !put(a<<2 | b>>4) {
			return nil, false
		}
		if src[i+2] == '=' {
			return dst, true
		}
		if !put((b&15)<<4 | c>>2) {
			return nil, false
		}
		if src[i+3] == '=' {
			return dst, true
		}
		if !put((c&3)<<6 | d) {
			return nil, false
		}
		i += 4
	}
	return dst, true
}

// armorBits is armor.c's decode_bits: a base64 digit's value, -1 for a byte
// that is none.
func armorBits(c byte) int {
	switch {
	case 'A' <= c && c <= 'Z':
		return int(c - 'A')
	case 'a' <= c && c <= 'z':
		return int(c-'a') + 26
	case '0' <= c && c <= '9':
		return int(c-'0') + 52
	case c == '+' || c == '-':
		return 62
	case c == '/' || c == '_':
		return 63
	case c == '=':
		return 0
	}
	return -1
}
