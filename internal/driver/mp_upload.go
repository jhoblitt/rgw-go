package driver

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jhoblitt/rgw-go/internal/acl"
	"github.com/jhoblitt/rgw-go/internal/cksum"
	"github.com/jhoblitt/rgw-go/internal/cls/rgw"
	"github.com/jhoblitt/rgw-go/internal/denc"
	"github.com/jhoblitt/rgw-go/internal/meta"
	"github.com/jhoblitt/rgw-go/internal/op"
	"github.com/jhoblitt/rgw-go/internal/radosclient"
)

// uploadIDLen is the random part of an upload id: gen_rand_alphanumeric
// given 32 bytes of buffer writes 31 characters and the NUL
// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/driver/rados/rgw_sal_rados.cc#L3278-L3283;
// v20.2.4
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/driver/rados/rgw_sal_rados.cc#L4122-L4127;
// common/random_string.cc).
const uploadIDLen = 31

// CreateUpload implements op.MultipartStore as RadosMultipartUpload::init
// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/driver/rados/rgw_sal_rados.cc#L3270-L3327;
// v20.2.4
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/driver/rados/rgw_sal_rados.cc#L4114-L4173):
// a v2 upload id, and the meta object written as write_meta writes a head,
// but never set atomic and with log_op false: in the data-extra pool,
// holding the encoded multipart_upload_info naming p.Placement and p's
// attrs, its MultiMeta index entry of size the info's length and accounted
// size 0 on the shard of the upload's key, and one object and no bytes
// added to the quota cache. The entry names p's owner, the requester, as
// init's meta.owner does
// (https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/driver/rados/rgw_sal_rados.cc#L3305 at v19.2.7,
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/driver/rados/rgw_sal_rados.cc#L4145 at v20.2.4):
// ListMultipartUploads knows an upload's initiator from nowhere else, and
// the ACL can name the bucket's owner (acl.CannedFor). The info carries
// p's retention and legal hold, each existing when it is set, as init sets
// them in the upload_info it writes
// (https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/driver/rados/rgw_sal_rados.cc#L3314-L3321 at v19.2.7,
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/driver/rados/rgw_sal_rados.cc#L4156-L4163 at v20.2.4),
// for the completion to write as the object's attrs. On
// Tentacle it carries p.Checksum's type and flags, as RGWInitMultipart::execute
// hands them to init
// (https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_op.cc#L7003-L7010 at v20.2.4),
// which sets them in the upload_info it writes
// (https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/driver/rados/rgw_sal_rados.cc#L4150-L4154 at v20.2.4),
// and a type rgw-go does not compute is InvalidArgument before anything is
// written, so that no caller that skipped the op's parsing stores a type a
// v20.2.4 radosgw would look up past the end of its table. Squid's info has
// no field for either, so a Squid upload has none. init retries a new id on
// EEXIST, which its create(false) never meets, so one attempt is the loop
// (docs/ceph-upstream-bugs.md, "radosgw creates a multipart upload's meta
// object without the exclusive create its flags ask for").
func (s *Store) CreateUpload(ctx context.Context, rec *op.BucketRecord, key meta.ObjKey, p op.UploadParams) (*op.Upload, error) {
	var uc op.UploadChecksum
	if s.release >= denc.Tentacle {
		uc = p.Checksum
		if uc.Type != cksum.None && !uc.Type.Writable() {
			return nil, fmt.Errorf("%w: creating an upload of %s/%s: rgw-go computes no checksum of type %d",
				op.ErrInvalidArgument, rec.Info.Bucket.Name, key.Name, uc.Type)
		}
	}
	id := meta.MultipartUploadIDPrefix + s.w.rand(uploadIDLen)
	ref, err := s.metaRef(ctx, rec, key, id)
	if err != nil {
		return nil, err
	}
	data := encodeAt(meta.MultipartUploadInfo{
		DestPlacement: p.Placement, Retention: p.Retention, LegalHold: p.LegalHold, CksumType: uint16(uc.Type), CksumFlags: uc.Flags,
	}, s.release)
	now := s.now()
	hw := &headWrite{
		rec: rec, key: ref.key, data: data, attrs: p.Attrs, mtime: now, create: true,
		nonAtomic: true, pool: ref.pool, oid: ref.oid, loc: ref.loc,
		category: rgw.CategoryMultiMeta, size: uint64(len(data)),
		owner: &acl.Owner{ID: p.Owner.String(), DisplayName: p.OwnerName},
	}
	x := s.newIndexOp(rec, ref.key, "")
	x.hashName = key.Name
	x.noLog = true
	if _, err := s.writeMeta(ctx, hw, x); err != nil {
		return nil, err
	}
	return &op.Upload{
		ID: id, Bucket: rec, Key: key, Owner: p.Owner, OwnerName: p.OwnerName,
		Initiated: now, Placement: p.Placement, Attrs: p.Attrs, Checksum: uc,
	}, nil
}

// GetUpload implements op.MultipartStore: one read of the meta object, as
// get_info with the attrs makes it (readMeta), with the checksum type and
// flags the info stores (uploadChecksum).
func (s *Store) GetUpload(ctx context.Context, rec *op.BucketRecord, key meta.ObjKey, uploadID string) (*op.Upload, error) {
	up, _, err := s.getUpload(ctx, rec, key, uploadID)
	return up, err
}

// GetUploadForPart implements op.MultipartStore: GetUpload, whose one read of
// the meta object reads part n's record too.
func (s *Store) GetUploadForPart(ctx context.Context, rec *op.BucketRecord, key meta.ObjKey, uploadID string, n int) (*op.Upload, error) {
	k := partKey(uploadID, uint32(n)) //nolint:gosec // the low 32 bits, as putPart keeps them
	up, records, err := s.getUpload(ctx, rec, key, uploadID, k)
	if err != nil {
		return nil, err
	}
	_, up.PartStored = records[k]
	return up, nil
}

// getUpload is GetUpload with the part records of keys that the upload has.
func (s *Store) getUpload(ctx context.Context, rec *op.BucketRecord, key meta.ObjKey, uploadID string, keys ...string) (*op.Upload, map[string][]byte, error) {
	ref, err := s.metaRef(ctx, rec, key, uploadID)
	if err != nil {
		return nil, nil, err
	}
	st, err := s.readMeta(ctx, rec, ref, keys...)
	if err != nil {
		return nil, nil, err
	}
	up := uploadFromMeta(rec, key, uploadID, st)
	up.Checksum = s.uploadChecksum(st.info)
	return up, st.records, nil
}

// UploadInitiated implements op.MultipartStore: the mtime of the upload's
// index entry (entryMtime), which CreateUpload writes and no part moves, the
// zero time when the shard lists no entry for it, when the bucket is
// indexless, and when the shard is gone (ENOENT), as a concurrent abort or
// completion leaves it. Any other failure to read it is returned: the abort
// headers it serves are information radosgw's ListParts does not send, but a
// read that fails here for another reason says the cluster is failing the
// listing too.
func (s *Store) UploadInitiated(ctx context.Context, up *op.Upload) (time.Time, error) {
	ref, err := s.metaRef(ctx, up.Bucket, up.Key, up.ID)
	if err != nil {
		return time.Time{}, err
	}
	t, _, err := s.entryMtime(ctx, up, ref)
	if errors.Is(err, radosclient.ErrNotFound) {
		return time.Time{}, nil
	}
	return t, err
}
