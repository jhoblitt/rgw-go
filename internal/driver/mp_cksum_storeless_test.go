package driver_test

import (
	"bytes"
	"crypto/sha1" //nolint:gosec // SHA1 is a checksum type S3 defines
	"crypto/sha256"
	"crypto/sha512"
	"encoding/base64"
	"hash/crc32"
	"hash/crc64"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jhoblitt/rgw-go/internal/cksum"
	"github.com/jhoblitt/rgw-go/internal/op"
	"github.com/jhoblitt/rgw-go/internal/testutil/storeless"
)

// crc64NVMETable is CRC-64/NVME's reflected polynomial, which hash/crc64 runs
// with the catalog's all-ones init and xorout.
var crc64NVMETable = crc64.MakeTable(0x9a6c9329ac4bc9b5)

// digestOf is t's digest of b as a record stores it, a CRC big-endian,
// computed without rgw-go's cksum package.
func digestOf(t cksum.Type, b []byte) []byte {
	GinkgoHelper()
	switch t {
	case cksum.CRC32:
		return be32(crc32.ChecksumIEEE(b))
	case cksum.CRC32C:
		return be32(crc32.Checksum(b, crc32.MakeTable(crc32.Castagnoli)))
	case cksum.CRC64NVME:
		return be64(crc64.Checksum(b, crc64NVMETable))
	case cksum.SHA1:
		s := sha1.Sum(b) //nolint:gosec // SHA1 is a checksum type S3 defines
		return s[:]
	case cksum.SHA256:
		s := sha256.Sum256(b)
		return s[:]
	case cksum.SHA512:
		s := sha512.Sum512(b)
		return s[:]
	}
	Fail("no digest of type " + t.Info().Name)
	return nil
}

var _ = Describe("a multipart upload's checksum", func() {
	It("computes the specs' digests as the CRC catalog and the SHA standards do", storeless.Spec, func() {
		for t, want := range check9Digests() {
			Expect(digestOf(t, check9)).To(Equal(want), t.Info().Name)
		}
	})
})

// combinedOf is the record a completion of parts stores for an upload of
// type t created with flags: a CRC's full-object CRC unless the flags say
// COMPOSITE, else the type's digest over the parts' digests in order.
func combinedOf(t cksum.Type, flags uint16, parts ...[]byte) cksum.Cksum {
	GinkgoHelper()
	if t == cksum.CRC32 || t == cksum.CRC32C || t == cksum.CRC64NVME {
		if flags&cksum.FlagComposite == 0 {
			return cksum.Cksum{Type: t, Digest: digestOf(t, bytes.Join(parts, nil)), Flags: cksum.FlagV2 | cksum.FlagCombined | cksum.FlagFullObject}
		}
	}
	var digests []byte
	for _, p := range parts {
		digests = append(digests, digestOf(t, p)...)
	}
	return cksum.Cksum{Type: t, Digest: digestOf(t, digests), Flags: cksum.FlagV2 | cksum.FlagCombined | cksum.FlagComposite}
}

func armorOf(c cksum.Cksum) string { return base64.StdEncoding.EncodeToString(c.Digest) }

// supplying is a completion's supplied checksum of type t and value v.
func supplying(t cksum.Type, v string) *op.ChecksumRequest {
	return &op.ChecksumRequest{Type: t, Expected: func() (string, bool) { return v, true }}
}
