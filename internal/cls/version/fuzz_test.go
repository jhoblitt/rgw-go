package version_test

import (
	"testing"

	"github.com/jhoblitt/rgw-go/internal/cls/version"
	"github.com/jhoblitt/rgw-go/internal/denc/fuzztest"
)

// decoders are the package's decoders, each under ceph-dencoder's name for
// its type where the type has goldens. FuzzDecoders' corpus names a decoder
// by its index here: append, never reorder.
var decoders = []fuzztest.Target{
	fuzztest.Of("obj_version", version.DecodeObjVersion),
	fuzztest.Of("Condition", version.DecodeCondition),
	fuzztest.Of("cls_version_set_op", version.DecodeSetOp),
	fuzztest.Of("cls_version_inc_op", version.DecodeIncOp),
	fuzztest.Of("cls_version_check_op", version.DecodeCheckOp),
	fuzztest.Of("cls_version_read_ret", version.DecodeReadRet),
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
