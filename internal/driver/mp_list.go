package driver

import (
	"cmp"
	"context"
	"fmt"
	"maps"
	"slices"

	"github.com/jhoblitt/rgw-go/internal/denc"
	"github.com/jhoblitt/rgw-go/internal/meta"
	"github.com/jhoblitt/rgw-go/internal/op"
	"github.com/jhoblitt/rgw-go/internal/radosclient"
)

// The multipart listings are RadosMultipartUpload::list_parts and
// RadosBucket::list_multiparts
// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/driver/rados/rgw_sal_rados.cc#L3329-L3431
// and
// https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/driver/rados/rgw_sal_rados.cc#L915-L956 at v19.2.6,
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/driver/rados/rgw_sal_rados.cc#L4175-L4277
// and
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/driver/rados/rgw_sal_rados.cc#L935-L976 at v20.2.4,
// the same code).

// omapGetAllPage is MAX_OMAP_GET_ENTRIES, the page RGWSI_SysObj_Core::
// omap_get_all reads an omap by (services/svc_sys_obj_core.cc at v19.2.6 and
// v20.2.4).
const omapGetAllPage = 1024

// metaOmap reads the meta object's omap after startAfter as the sysobj omap
// calls do: omap_get_vals for count entries, asking again while the OSD has
// more and count is not met, or, with all, omap_get_all, by omapGetAllPage
// until the OSD has no more. A missing meta object is NoSuchUpload.
func (s *Store) metaOmap(ctx context.Context, ref mpRef, startAfter string, count uint64, all bool) (map[string][]byte, error) {
	if all {
		count = omapGetAllPage
	}
	out := map[string][]byte{}
	for count > 0 {
		rop := radosclient.NewReadOp()
		res := rop.OmapGetVals(startAfter, "", count)
		if _, err := ref.pool.Read(ctx, ref.oid, rop, radosclient.OpFlagNone); err != nil {
			return nil, op.FromRADOS(err, op.ScopeUpload)
		}
		if res.Err != nil {
			return nil, op.FromRADOS(res.Err, op.ScopeUpload)
		}
		if len(res.Values) == 0 {
			break
		}
		maps.Copy(out, res.Values)
		startAfter = slices.Max(slices.Collect(maps.Keys(res.Values)))
		if !all {
			count -= uint64(len(res.Values))
		}
		if !res.More {
			break
		}
	}
	return out, nil
}

// decodePartInfo decodes the part info stored under omap key k; one that
// does not decode is list_parts' -EIO
// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/driver/rados/rgw_sal_rados.cc#L3378-L3384),
// which radosgw's error table lacks, so UnknownError.
func decodePartInfo(k string, b []byte) (meta.UploadPartInfo, error) {
	d := denc.NewDecoder(b)
	info := meta.DecodeUploadPartInfo(d)
	if err := d.Err(); err != nil {
		return meta.UploadPartInfo{}, fmt.Errorf("%w: decoding the part info under %q: %w", op.ErrUnknown, k, err)
	}
	return info, nil
}

// lastPartNumber is the NextPartNumberMarker ListParts renders: cur_max, the
// highest number of the page as an int, 0 for an empty page
// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/rgw_rest_s3.cc#L4135-L4149 at v19.2.6,
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_rest_s3.cc#L4671-L4685 at v20.2.4).
// execute passes list_parts no next_marker
// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/rgw_op.cc#L6693 at v19.2.6,
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_op.cc#L7632 at v20.2.4),
// whose last_num is not always the page's.
func lastPartNumber(parts []meta.UploadPartInfo) int {
	if len(parts) == 0 {
		return 0
	}
	return int(int32(parts[len(parts)-1].Num)) //nolint:gosec // cur_max is an int
}

// partsPage is one page of an upload's parts by number, and whether parts
// remain past it. The first page of a listing that asks for them also holds
// rest, the other parts the meta object registers (registeredParts).
type partsPage struct {
	parts     []meta.UploadPartInfo
	truncated bool
	rest      []meta.UploadPartInfo
}

// listPartsPage is list_parts for the meta object ref of upload uploadID.
// marker is an int, as get_params' strict_strtol leaves it. For a v2 upload
// id the omap is read after "part.%08d" of marker for limit+1 values, and
// the first limit, decoded, must be numbered from marker+1 on; the extra
// one only marks the page truncated. A number out of that sequence, a part
// missing or a key a gateway without sorted keys wrote, sends it to the
// unsorted path, as for any other id: every value is read and decoded, those
// whose number as an int is above marker kept by number, a later key's
// replacing an earlier one's of the same number as the parts map does, and
// the first limit of them returned.
//
// rest, for a page from marker 0 alone, asks for the parts list_parts leaves
// out too, which costs no read unless the upload has one.
func (s *Store) listPartsPage(ctx context.Context, ref mpRef, uploadID string, marker, limit int, rest bool) (partsPage, error) {
	if meta.IsV2UploadID(uploadID) {
		page, inOrder, err := s.sortedPartsPage(ctx, ref, marker, limit, rest)
		if err != nil || inOrder {
			return page, err
		}
	}
	vals, err := s.metaOmap(ctx, ref, "", 0, true)
	if err != nil {
		return partsPage{}, err
	}
	var page partsPage
	byNum := map[uint32]meta.UploadPartInfo{}
	for _, k := range slices.Sorted(maps.Keys(vals)) {
		info, derr := decodePartInfo(k, vals[k])
		if derr != nil {
			return partsPage{}, derr
		}
		if int(int32(info.Num)) <= marker { //nolint:gosec // radosgw compares (int)num
			if rest {
				page.rest = append(page.rest, info)
			}
			continue
		}
		if old, ok := byNum[info.Num]; ok && rest {
			page.rest = append(page.rest, old)
		}
		byNum[info.Num] = info
	}
	parts := slices.SortedFunc(maps.Values(byNum), func(a, b meta.UploadPartInfo) int { return cmp.Compare(a.Num, b.Num) })
	page.parts, page.truncated = parts[:min(limit, len(parts))], len(parts) > limit
	return page, nil
}

// sortedPartsPage is list_parts' sorted attempt
// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/driver/rados/rgw_sal_rados.cc#L3350-L3359,
// https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/driver/rados/rgw_sal_rados.cc#L3372-L3407):
// inOrder is false when a value of the page is not the number expected.
//
// The keys of the parts numbered below 1 sort up to part 0's, a negative
// number's "-" before any digit. With rest the read starts before them, at
// the omap's first key, so an upload with none is read as list_parts reads
// it, in one page; the page is read again after the ones it finds.
func (s *Store) sortedPartsPage(ctx context.Context, ref mpRef, marker, limit int, rest bool) (page partsPage, inOrder bool, err error) {
	after, zero := meta.MultipartPartKey(uint32(marker)), meta.MultipartPartKey(0) //nolint:gosec // marker is an int
	if rest {
		after = ""
	}
	var (
		vals map[string][]byte
		keys []string
	)
	for {
		if vals, err = s.metaOmap(ctx, ref, after, uint64(limit)+1, false); err != nil { //nolint:gosec // limit is not negative
			return partsPage{}, false, err
		}
		keys = slices.Sorted(maps.Keys(vals))
		below := 0
		if rest {
			for below < len(keys) && keys[below] <= zero {
				below++
			}
		}
		if below == 0 {
			break
		}
		for _, k := range keys[:below] {
			info, derr := decodePartInfo(k, vals[k])
			if derr != nil {
				return partsPage{}, false, derr
			}
			if int32(info.Num) > 0 { //nolint:gosec // part_num is an int
				return partsPage{}, false, nil
			}
			page.rest = append(page.rest, info)
		}
		after = keys[below-1]
	}
	expected := uint32(int32(marker) + 1) //nolint:gosec // expected_next is a uint32 of marker + 1
	for _, k := range keys[:min(limit, len(keys))] {
		info, derr := decodePartInfo(k, vals[k])
		if derr != nil {
			return partsPage{}, false, derr
		}
		if info.Num != expected {
			return partsPage{}, false, nil
		}
		expected++
		page.parts = append(page.parts, info)
	}
	page.truncated = len(keys) > limit
	return page, true, nil
}

// ListParts implements op.MultipartStore as RGWListMultipart::execute lists
// a page of parts
// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/rgw_op.cc#L6669-L6694 at v19.2.6,
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_op.cc#L7593-L7633 at v20.2.4),
// without its get_info: the op read the meta object already for the policy
// and the placement, so only the omap is read here (listPartsPage), and a
// meta object gone since is NoSuchUpload. A part's Size is its accounted
// size, RadosMultipartPart::get_size, its Mtime the time the part info
// records, and its Checksum the one the info holds, which only Tentacle's
// RGWUploadPartInfo, at version 6, has
// (https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_basic_types.h#L270-L322 at v20.2.4),
// none on Squid or when it does not decode (listedPartChecksum).
func (s *Store) ListParts(ctx context.Context, up *op.Upload, marker, maxParts int) (op.ListPartsResult, error) {
	ref, err := s.metaRef(ctx, up.Bucket, up.Key, up.ID)
	if err != nil {
		return op.ListPartsResult{}, err
	}
	page, err := s.listPartsPage(ctx, ref, up.ID, marker, max(maxParts, 0), false)
	if err != nil {
		return op.ListPartsResult{}, err
	}
	res := op.ListPartsResult{Parts: make([]op.Part, 0, len(page.parts)), NextMarker: lastPartNumber(page.parts), Truncated: page.truncated}
	for i := range page.parts {
		p := &page.parts[i]
		res.Parts = append(res.Parts, op.Part{
			Number: int(p.Num), ETag: p.ETag, Size: p.AccountedSize, Mtime: p.Modified, Checksum: s.listedPartChecksum(ctx, *p),
		})
	}
	return res, nil
}

// ListUploads implements op.MultipartStore as list_multiparts lists uploads:
// the bucket listing op.UploadListing names, as op.UploadsFromListing pages
// it.
func (s *Store) ListUploads(ctx context.Context, rec *op.BucketRecord, p op.ListUploadsParams) (op.ListUploadsResult, error) {
	lr, err := s.ListObjects(ctx, rec, op.UploadListing(p))
	if err != nil {
		return op.ListUploadsResult{}, err
	}
	return op.UploadsFromListing(rec, lr), nil
}
