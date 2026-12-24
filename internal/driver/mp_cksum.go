package driver

import (
	"context"
	"fmt"
	"log/slog"
	"slices"
	"strconv"
	"strings"

	"github.com/jhoblitt/rgw-go/internal/cksum"
	"github.com/jhoblitt/rgw-go/internal/denc"
	"github.com/jhoblitt/rgw-go/internal/meta"
	"github.com/jhoblitt/rgw-go/internal/op"
)

// uploadChecksum is the checksum type and flags of the upload whose info is
// info, as get_info reads them into the upload
// (https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/driver/rados/rgw_sal_rados.cc#L4573-L4574 at v20.2.4).
// On Squid it is zero: Squid's multipart_upload_info has neither field, and
// its radosgw decodes none from an info that carries them
// (https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_common.h#L1508-L1552 at v19.2.7).
func (s *Store) uploadChecksum(info meta.MultipartUploadInfo) op.UploadChecksum {
	if s.release < denc.Tentacle {
		return op.UploadChecksum{}
	}
	return op.UploadChecksum{Type: cksum.Type(info.CksumType), Flags: info.CksumFlags}
}

// storedPartChecksum is the checksum part's record holds, nil for none, as
// Tentacle's RGWUploadPartInfo carries it: the optional's presence byte, then
// the record. A record cksum.DecodeCksum refuses is an error.
func storedPartChecksum(part meta.UploadPartInfo) (*cksum.Cksum, error) {
	if len(part.Cksum) == 0 {
		return nil, nil
	}
	c, err := decodeAttr(part.Cksum[1:], cksum.DecodeCksum)
	if err != nil {
		return nil, fmt.Errorf("decoding part %d's checksum: %w", part.Num, err)
	}
	return &c, nil
}

// listedPartChecksum is storedPartChecksum for ListParts, which shows a
// record it cannot read as no checksum, logged at debug level, as
// storedChecksum shows an object's. On Squid it is nil, as uploadChecksum is
// zero: Squid's RGWUploadPartInfo decodes no checksum from a version 6 record
// a Tentacle radosgw wrote
// (https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_basic_types.h#L279-L296 at v19.2.7).
func (s *Store) listedPartChecksum(ctx context.Context, part meta.UploadPartInfo) *cksum.Cksum {
	if s.release < denc.Tentacle {
		return nil
	}
	c, err := storedPartChecksum(part)
	if err != nil {
		slog.DebugContext(ctx, "the part's stored checksum does not decode; the part shows none", slog.Any("error", err))
		return nil
	}
	return c
}

// combineChecksums is try_sum_part_cksums
// (https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_op.cc#L7043-L7161 at v20.2.4)
// and the comparison with the value find_hdr_cksum finds that follows it
// (https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_op.cc#L7295-L7341 at v20.2.4)
// for an upload of type uc, once its completion's parts are matched: the
// checksum of named, the stored records the request's parts matched in
// number order, through cksum.NewCombiner, each part counting its
// accounted size, as radosgw's get_size gives it; nil for an upload
// without a type. radosgw instead combines the last page list_parts
// returns for the request's part count, before the parts are matched
// (docs/ceph-upstream-bugs.md, "radosgw's CompleteMultipartUpload combines
// the checksums of the parts it lists, not of those it completes").
//
// A type rgw-go does not compute is ErrNotImplemented; a named part without
// a checksum, or with one of another type or one that does not decode,
// ErrInvalidRequest. A value supplied must be the combination's armor, with
// "-<parts>" when it is composite, or a composite's armor alone, which
// radosgw accepts for minio's clients, and of the upload's type. Where attrs,
// the meta object's, let the upload take its composite (takesComposite), the
// value may be that instead, in either form, and the checksum returned is
// still the full-object CRC. Any other value, the empty one included, is
// ErrBadDigest. radosgw compares only a non-empty value, of any type but
// crc64nvme, and accepts one that starts with the armor (docs/differences.md,
// "CompleteMultipartUpload combines the parts it completes and compares the
// whole supplied checksum").
func combineChecksums(uc op.UploadChecksum, attrs map[string][]byte, named []meta.UploadPartInfo, supplied *op.ChecksumRequest) (*cksum.Cksum, error) {
	if uc.Type == cksum.None {
		return nil, nil
	}
	if err := writableUpload(uc); err != nil {
		return nil, err
	}
	combiners := []cksum.Combiner{cksum.NewCombiner(uc.Type, uc.Flags)}
	if takesComposite(uc, attrs) {
		combiners = append(combiners, cksum.NewCombiner(uc.Type, cksum.FlagComposite))
	}
	for i := range named {
		p := &named[i]
		part, err := storedPartChecksum(*p)
		switch {
		case err != nil:
			return nil, fmt.Errorf("%w: %w", op.ErrInvalidRequest, err)
		case part == nil:
			return nil, fmt.Errorf("%w: part %d of a %s upload has no checksum", op.ErrInvalidRequest, p.Num, uc.Type.Info().Name)
		}
		for _, c := range combiners {
			if err := c.Append(*part, p.AccountedSize); err != nil {
				return nil, fmt.Errorf("%w: part %d: %w", op.ErrInvalidRequest, p.Num, err)
			}
		}
	}
	sums := make([]cksum.Cksum, len(combiners))
	for i, c := range combiners {
		sums[i] = c.Final()
	}
	if err := compareSupplied(sums, len(named), supplied); err != nil {
		return nil, err
	}
	return &sums[0], nil
}

// attrChecksumType is the attr of an upload's meta object in which both
// gateways keep the x-amz-checksum-type its creation sent, an empty one too:
// radosgw keeps every x-amz- header its blocklist does not name
// (https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_op.h#L2344-L2357 at v20.2.4).
const attrChecksumType = meta.AttrPrefix + "x-amz-checksum-type"

// takesComposite reports whether the upload of checksum uc, whose meta object
// holds attrs, completes with the composite of its parts as well as with their
// full-object CRC: a CRC32 or CRC32C upload whose creation named no checksum
// type, which Amazon S3 makes COMPOSITE and both gateways FULL_OBJECT. A
// creation that names FULL_OBJECT stores the same uc, so only the attr tells
// the two apart (docs/differences.md, "A CRC32 or CRC32C upload created without
// a checksum type completes with its composite too").
func takesComposite(uc op.UploadChecksum, attrs map[string][]byte) bool {
	if uc.Type != cksum.CRC32 && uc.Type != cksum.CRC32C || uc.Flags != cksum.FlagFullObject {
		return false
	}
	_, named := attrs[attrChecksumType]
	return !named
}

// writableUpload refuses with ErrNotImplemented an upload whose checksum type
// rgw-go does not compute, xxh3 or blake3 from a Tentacle radosgw or a type a
// newer radosgw added, as the op layer refuses its parts.
func writableUpload(uc op.UploadChecksum) error {
	if uc.Type != cksum.None && !uc.Type.Writable() {
		return fmt.Errorf("%w: the upload's checksum type %d is not one rgw-go computes", op.ErrNotImplemented, uc.Type)
	}
	return nil
}

// compareSupplied holds the value req supplies to sums, the combinations of n
// parts it may be, all of the upload's type, as combineChecksums says. Nothing
// is compared when req supplies no value.
func compareSupplied(sums []cksum.Cksum, n int, req *op.ChecksumRequest) error {
	if req == nil || req.Expected == nil {
		return nil
	}
	got, ok := req.Expected()
	if !ok {
		return nil
	}
	var want []string
	for _, sum := range sums {
		if sum.Composite() {
			want = append(want, sum.Armor()+"-"+strconv.Itoa(n))
		}
		want = append(want, sum.Armor())
	}
	if req.Type == sums[0].Type && slices.Contains(want, got) {
		return nil
	}
	return fmt.Errorf("%w: the supplied %s checksum %q is not the combined %s checksum, %s",
		op.ErrBadDigest, req.Type.Info().Name, got, sums[0].Type.Info().Name, strings.Join(want, " or "))
}
