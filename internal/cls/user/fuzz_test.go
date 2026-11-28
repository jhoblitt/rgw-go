package user_test

import (
	"testing"

	"github.com/jhoblitt/rgw-go/internal/cls/user"
	"github.com/jhoblitt/rgw-go/internal/denc/fuzztest"
)

// decoders are the package's decoders, each under ceph-dencoder's name for
// its type where the type has goldens. FuzzDecoders' corpus names a decoder
// by its index here: append, never reorder.
var decoders = []fuzztest.Target{
	fuzztest.Of("cls_user_account_resource", user.DecodeAccountResource),
	fuzztest.Of("cls_user_account_header", user.DecodeAccountHeader),
	fuzztest.Of("ResourceMetadata", user.DecodeResourceMetadata),
	fuzztest.Of("cls_user_account_resource_add_op", user.DecodeAccountResourceAddOp),
	fuzztest.Of("cls_user_account_resource_get_op", user.DecodeAccountResourceGetOp),
	fuzztest.Of("cls_user_account_resource_get_ret", user.DecodeAccountResourceGetRet),
	fuzztest.Of("cls_user_account_resource_rm_op", user.DecodeAccountResourceRmOp),
	fuzztest.Of("cls_user_account_resource_list_op", user.DecodeAccountResourceListOp),
	fuzztest.Of("cls_user_account_resource_list_ret", user.DecodeAccountResourceListRet),
	fuzztest.Of("cls_user_bucket", user.DecodeBucket),
	fuzztest.Of("cls_user_bucket_entry", user.DecodeBucketEntry),
	fuzztest.Of("cls_user_stats", user.DecodeStats),
	fuzztest.Of("cls_user_header", user.DecodeHeader),
	fuzztest.Of("cls_user_set_buckets_op", user.DecodeSetBucketsOp),
	fuzztest.Of("cls_user_remove_bucket_op", user.DecodeRemoveBucketOp),
	fuzztest.Of("cls_user_list_buckets_op", user.DecodeListBucketsOp),
	fuzztest.Of("cls_user_list_buckets_ret", user.DecodeListBucketsRet),
	fuzztest.Of("cls_user_get_header_op", user.DecodeGetHeaderOp),
	fuzztest.Of("cls_user_get_header_ret", user.DecodeGetHeaderRet),
	fuzztest.Of("cls_user_complete_stats_sync_op", user.DecodeCompleteStatsSyncOp),
	fuzztest.Of("ResetStats2Op", user.DecodeResetStats2Op),
	fuzztest.Of("ResetStats2Ret", user.DecodeResetStats2Ret),
}

// FuzzDecoders decodes arbitrary bytes with one of the package's decoders,
// under fuzztest.Codec.Check's properties: the decode reads no more than it
// was given, allocates in proportion to it, and fails only with denc's errors;
// a value it accepts encodes, on both releases, to bytes that decode whole,
// to that value, and encode to themselves. The goldens seed it. go test runs
// the seeds; go test -fuzz=FuzzDecoders explores from them.
func FuzzDecoders(f *testing.F) {
	fuzztest.Run(f, "testdata", decoders, nil)
}
