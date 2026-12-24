package op

import (
	"context"

	"github.com/jhoblitt/rgw-go/internal/policy"
)

// GetBucketReplication is RGWGetBucketReplication
// (https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_op.cc#L1245-L1266 at v19.2.7,
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_op.cc#L1482-L1503 at v20.2.4)
// for a gateway that replicates nothing (docs/exclusions.md, "Multisite"):
// no bucket has a configuration (docs/differences.md, "GetBucketReplication
// answers that a bucket has no replication").
type GetBucketReplication struct{}

var _ Op = (*GetBucketReplication)(nil)

// Name is RGWGetBucketReplication::name.
func (*GetBucketReplication) Name() string { return "get_bucket_replication" }

// Action is s3:GetReplicationConfiguration.
func (*GetBucketReplication) Action() policy.Action { return policy.S3GetReplicationConfiguration }

// OpMask is RGW_OP_TYPE_READ.
func (*GetBucketReplication) OpMask() uint32 { return OpTypeRead }

// Init loads the bucket, so a missing one is NoSuchBucket before the
// permission check.
func (*GetBucketReplication) Init(ctx context.Context, r *Request) error { return loadBucket(ctx, r) }

// VerifyPermission is RGWGetBucketReplication::verify_permission.
func (o *GetBucketReplication) VerifyPermission(ctx context.Context, r *Request) error {
	return verifyBucketAction(ctx, r, o)
}

// Execute answers ErrNoSuchReplication whatever the bucket's record holds: a
// sync policy a former multisite setup left there replicates nothing here.
func (*GetBucketReplication) Execute(context.Context, *Request) error { return ErrNoSuchReplication }

// Complete does nothing: the handler logs usage once the response is written.
func (*GetBucketReplication) Complete(context.Context, *Request) {}
