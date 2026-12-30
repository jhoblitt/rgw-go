package op

import (
	"context"
	"crypto/md5" //nolint:gosec // a multipart ETag is the MD5 of the parts' MD5s
	"encoding/hex"
	"fmt"
	"io"
	"maps"
	"slices"
	"strconv"
	"time"

	"github.com/jhoblitt/rgw-go/internal/cksum"
	"github.com/jhoblitt/rgw-go/internal/meta"
)

// Upload is an in-progress multipart upload.
type Upload struct {
	ID        string
	Bucket    *BucketRecord
	Key       meta.ObjKey
	Owner     meta.Owner
	OwnerName string
	// Initiated is when the upload began, as CreateUpload and a listing
	// report it. GetUpload sets it to the meta object's own mtime, which every
	// part moves, so only UploadInitiated gives the time of an upload's
	// initiation.
	Initiated time.Time
	Placement meta.PlacementRule
	// Attrs are the head xattrs the completed object receives, HeadACL's
	// aside.
	Attrs map[string][]byte
	// PartStored is that the upload has a record of the part GetUploadForPart
	// was asked for: PutPart and CopyPart then store that part under a name no
	// upload of it had. Only GetUploadForPart sets it.
	PartStored bool
	// WriteTag is the completed head's idtag and tail_tag; radosgw passes the
	// request id
	// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/rgw_op.cc#L6482-L6485 at v19.2.6,
	// s->req_id). Empty selects a random tag.
	WriteTag string
	// IfMatch and IfNoneMatch are CompleteMultipartUpload's conditional
	// headers, which v20.2.4 honors
	// (https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_rest_s3.cc#L4572-L4573 at v20.2.4)
	// and rgw-go honors on both releases (docs/differences.md, "Write
	// conditions are Tentacle's on Squid too"); empty means unset.
	IfMatch, IfNoneMatch string
	// Checksum is the upload's checksum type and flags, zero when it has
	// none, as every Squid upload has.
	Checksum UploadChecksum
	// SuppliedChecksum is the combined checksum CompleteMultipartUpload's
	// request supplies, request-scoped as WriteTag is; nil supplies none.
	// Complete compares the value Expected returns with the combination's
	// armored form, which for a composite of N parts ends in "-N", or with
	// a composite's without the "-N"; it also takes the
	// composite, in either form, of a CRC32 or CRC32C upload created without
	// a checksum type, which is FULL_OBJECT (docs/differences.md, "A CRC32 or
	// CRC32C upload created without a checksum type completes with its
	// composite too"). Any other value, or one whose Type is not the
	// upload's, is ErrBadDigest before anything is written. An upload
	// without a checksum type combines nothing and ignores it, as radosgw
	// compares only a checksum it combined
	// (https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_op.cc#L7295-L7341 at v20.2.4).
	SuppliedChecksum *ChecksumRequest
	// HeadACL is the encoded ACL Complete stores on the object in place of the
	// upload's own, request-scoped as WriteTag is; nil keeps the upload's.
	HeadACL []byte
	// Overwrite is Complete's PutParams.Overwrite, request-scoped as WriteTag
	// is.
	Overwrite OverwriteCheck
	// NoQuota is PutParams.NoQuota for the part PutPart or CopyPart stores,
	// request-scoped as WriteTag is.
	NoQuota bool
}

// UploadParams shapes CreateUpload.
type UploadParams struct {
	Owner     meta.Owner
	OwnerName string
	Placement meta.PlacementRule
	Attrs     map[string][]byte
	// Checksum is the upload's checksum type and flags, which only a
	// Tentacle upload stores (UploadChecksum).
	Checksum UploadChecksum
	// Retention is the retention the completed object takes, nil for none:
	// multipart_upload_info's obj_retention. One that is set replaces the
	// bucket's default retention, so it must carry a mode the request's
	// parser validated and a date after now; a zero one would leave the
	// object unprotected.
	Retention *meta.ObjectRetention
	// LegalHold is the legal hold the completed object takes, nil for none:
	// multipart_upload_info's obj_legal_hold. It must carry a status the
	// request's parser validated, ON or OFF; it leaves the bucket's default
	// retention in place.
	LegalHold *meta.ObjectLegalHold
}

// Part is one uploaded part.
type Part struct {
	Number int
	ETag   string
	Size   uint64
	Mtime  time.Time
	// Checksum is the part's checksum as its RGWUploadPartInfo holds it, nil
	// when it has none. Only Tentacle's record, at version 6, has one
	// (https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_basic_types.h#L270-L322 at v20.2.4;
	// https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_basic_types.h#L253-L300 at v19.2.7),
	// so a Squid part's is nil.
	Checksum *cksum.Cksum
}

// PartResult describes a written part.
type PartResult struct {
	ETag  string
	Size  uint64
	Mtime time.Time
	// Checksum is the checksum PutPart or CopyPart computed for the part, as
	// its head's user.rgw.cksum stores it on either release; nil when it
	// computed none.
	Checksum *cksum.Cksum
}

// ListPartsResult is one page of ListParts.
type ListPartsResult struct {
	Parts      []Part
	NextMarker int
	Truncated  bool
}

// ListUploadsParams is one page of ListUploads.
type ListUploadsParams struct {
	Prefix, Delimiter         string
	KeyMarker, UploadIDMarker string
	MaxUploads                int
}

// ListUploadsResult is one page of in-progress uploads.
type ListUploadsResult struct {
	Uploads            []Upload
	CommonPrefixes     []string
	NextKeyMarker      string
	NextUploadIDMarker string
	Truncated          bool
}

// UploadListing is the bucket listing RadosBucket::list_multiparts makes for
// p
// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/driver/rados/rgw_sal_rados.cc#L915-L956 at v19.2.6,
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/driver/rados/rgw_sal_rados.cc#L935-L976 at v20.2.4):
// the multipart namespace with MultipartMetaFilter, meta.IsMultipartMeta, so
// part heads neither appear nor count, p's prefix and delimiter, which apply
// to the meta names "<key>.<id>.meta" (docs/ceph-upstream-bugs.md, "radosgw's
// ListMultipartUploads applies the prefix and the delimiter to the meta
// object's name"), and the marker RGWMPObj(key_marker, upload_id_marker)
// names, "<key>..meta" for an empty upload id marker
// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/rgw_rest.cc#L1646-L1655 at v19.2.6,
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_rest.cc#L1651-L1660 at v20.2.4).
func UploadListing(p ListUploadsParams) ListObjectsParams {
	lp := ListObjectsParams{
		Prefix: p.Prefix, Delimiter: p.Delimiter, MaxKeys: p.MaxUploads, NS: meta.NSMultipart, NameFilter: meta.IsMultipartMeta,
	}
	if p.KeyMarker != "" {
		lp.Marker = meta.MultipartMetaName(p.KeyMarker, p.UploadIDMarker)
	}
	return lp
}

// UploadsFromListing is the page of uploads UploadListing's listing lr
// gives: each entry's upload, the key and id its name holds, with its owner
// and mtime, and lr's common prefixes. The next markers name the last upload
// listed whether or not the page is truncated, as
// RGWListBucketMultiparts::execute sets them
// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/rgw_op.cc#L6741-L6744 at v19.2.6,
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_op.cc#L7680-L7683 at v20.2.4).
// A truncated page whose last counted item is a common prefix names that
// prefix as the key marker with no upload id marker: "<prefix>..meta" falls
// inside the prefix, which the next page's listing skips past. radosgw lists
// a common prefix only when its name passes MultipartMetaFilter, as a whole
// meta name does under a delimiter that is a suffix of ".meta", and ends
// such a page with the last upload's markers or none (docs/differences.md,
// "ListMultipartUploads keeps the common prefixes radosgw drops").
// lr.NextMarker plays no part: a listing round that stops half full leaves
// it on whatever name it read last, a refused part head as well.
func UploadsFromListing(rec *BucketRecord, lr ListObjectsResult) ListUploadsResult {
	res := ListUploadsResult{CommonPrefixes: lr.CommonPrefixes, Truncated: lr.Truncated}
	for i := range lr.Entries {
		e := &lr.Entries[i]
		key, id, _ := meta.ParseMultipartMeta(e.Key.Name)
		res.Uploads = append(res.Uploads, Upload{
			ID: id, Bucket: rec, Key: meta.ObjKey{Name: key}, Owner: e.Owner, OwnerName: e.OwnerDisplayName, Initiated: e.Mtime,
		})
	}
	if n := len(res.Uploads); n > 0 {
		res.NextKeyMarker, res.NextUploadIDMarker = res.Uploads[n-1].Key.Name, res.Uploads[n-1].ID
	}
	// Entries and prefixes each come in listing order, and a prefix sorts
	// after every name listed before the names it covers, so the later of
	// the last of each is the last item counted.
	if n := len(lr.CommonPrefixes); lr.Truncated && n > 0 {
		cp := lr.CommonPrefixes[n-1]
		if len(lr.Entries) == 0 || cp > lr.Entries[len(lr.Entries)-1].Key.Name {
			res.NextKeyMarker, res.NextUploadIDMarker = cp, ""
		}
	}
	return res
}

// CompletePart names one part of a completion, in the client's order.
type CompletePart struct {
	Number int
	ETag   string
}

// SortCompleteParts is the std::map<int, string> RGWMultiCompleteUpload::xml_end
// fills from a completion's parts
// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/rgw_multi.cc#L44-L53 at v19.2.6
// and v20.2.4): sorted by number, the last ETag of a repeated number kept.
func SortCompleteParts(parts []CompletePart) []CompletePart {
	byNum := map[int]string{}
	for _, p := range parts {
		byNum[p.Number] = p.ETag
	}
	out := make([]CompletePart, 0, len(byNum))
	for _, n := range slices.Sorted(maps.Keys(byNum)) {
		out = append(out, CompletePart{Number: n, ETag: byNum[n]})
	}
	return out
}

// MultipartETag is the ETag complete computes: the hex MD5 of the parts'
// 16-byte MD5s, "-" and the part count
// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/driver/rados/rgw_sal_rados.cc#L3503-L3505
// and
// https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/driver/rados/rgw_sal_rados.cc#L3579-L3585 at v19.2.6).
// An ETag that is not 32 hex digits is ErrInvalidPart, where radosgw's
// hex_to_buf hashes whatever it decodes.
func MultipartETag(etags []string) (string, error) {
	h := md5.New() //nolint:gosec // a multipart ETag is the MD5 of the parts' MD5s
	for _, e := range etags {
		b, err := hex.DecodeString(e)
		if err != nil || len(b) != md5.Size {
			return "", fmt.Errorf("%w: the part ETag %q is not an MD5", ErrInvalidPart, e)
		}
		h.Write(b)
	}
	return hex.EncodeToString(h.Sum(nil)) + "-" + strconv.Itoa(len(etags)), nil
}

// CompleteETag is the ETag the object of a completion's parts carries, as
// check_previously_completed recomputes it
// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/rgw_op.cc#L6557-L6571 at v19.2.6):
// MultipartETag of the parts' unquoted ETags.
func CompleteETag(parts []CompletePart) (string, error) {
	etags := make([]string, len(parts))
	for i, p := range parts {
		etags[i] = Unquote(p.ETag)
	}
	return MultipartETag(etags)
}

// MultipartStore implements the seven multipart operations over radosgw's layout.
type MultipartStore interface {
	CreateUpload(ctx context.Context, rec *BucketRecord, key meta.ObjKey, p UploadParams) (*Upload, error)
	GetUpload(ctx context.Context, rec *BucketRecord, key meta.ObjKey, uploadID string) (*Upload, error)
	// GetUploadForPart is GetUpload for a request that stores part n of the
	// upload, with PartStored, at the cost of GetUpload alone.
	GetUploadForPart(ctx context.Context, rec *BucketRecord, key meta.ObjKey, uploadID string, n int) (*Upload, error)
	// UploadInitiated is when up began: the mtime of its meta object's index
	// entry, which CreateUpload writes, ListUploads reports as Initiated and
	// the lifecycle worker's abort counts from. It is one read of the entry's
	// index shard, which GetUpload spares every part and completion. An upload
	// without an entry answers the zero time, which no abort counts from.
	UploadInitiated(ctx context.Context, up *Upload) (time.Time, error)
	// PutPart writes part n of up with the head attrs p.Attrs. up carries the
	// destination placement GetUpload or CreateUpload gave the upload, and
	// the part goes there, as radosgw's goes to the placement get_info read
	// before the body, so a store need not read the upload again. An upload
	// gone since is ErrNoSuchUpload.
	PutPart(ctx context.Context, up *Upload, n int, body io.Reader, p PutParams) (*PartResult, error)
	// CopyPart computes the upload's checksum type over the copied bytes,
	// with the upload's flags, as radosgw's part override has it
	// (https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_op.cc#L4471-L4472 at v20.2.4);
	// an upload type that is not cksum.Type.Writable is ErrNotImplemented
	// before anything is written.
	CopyPart(ctx context.Context, up *Upload, n int, src *ObjectState, rng ByteRange) (*PartResult, error)
	ListParts(ctx context.Context, up *Upload, marker, maxParts int) (ListPartsResult, error)
	ListUploads(ctx context.Context, rec *BucketRecord, p ListUploadsParams) (ListUploadsResult, error)
	// Complete assembles parts into the object under the RGWCompleteMultipart
	// lock and returns it; a part that does not match is ErrInvalidPart.
	// Parts are sorted by number before validation, the last of a repeated
	// number kept, as radosgw's std::map<int, string> keeps them
	// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/rgw_multi.cc#L44-L53 at v19.2.6
	// and v20.2.4), so no order error exists.
	//
	// An upload with a checksum type combines the checksums of exactly the
	// parts named, in number order (cksum.NewCombiner), into the head's
	// user.rgw.cksum and the result's Checksum, once the named parts are
	// matched to the uploaded ones. A named part without a checksum, or with
	// one of another type, is ErrInvalidRequest, as try_sum_part_cksums
	// answers it
	// (https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_op.cc#L7104-L7131 at v20.2.4),
	// and an upload type that is not cksum.Type.Writable is
	// ErrNotImplemented; both before anything is written. up.SuppliedChecksum
	// is compared as its doc says.
	Complete(ctx context.Context, up *Upload, parts []CompletePart) (*PutResult, error)
	Abort(ctx context.Context, up *Upload) error
}
