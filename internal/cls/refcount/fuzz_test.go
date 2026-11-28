package refcount_test

import (
	"testing"

	"github.com/jhoblitt/rgw-go/internal/cls/refcount"
	"github.com/jhoblitt/rgw-go/internal/denc/fuzztest"
)

// decoders are the package's decoders, each under ceph-dencoder's name for
// its type where the type has goldens. FuzzDecoders' corpus names a decoder
// by its index here: append, never reorder.
var decoders = []fuzztest.Target{
	fuzztest.Of("obj_refcount", refcount.DecodeRefcount),
	fuzztest.Of("cls_refcount_get_op", refcount.DecodeGetOp),
	fuzztest.Of("cls_refcount_put_op", refcount.DecodePutOp),
	fuzztest.Of("cls_refcount_set_op", refcount.DecodeSetOp),
	fuzztest.Of("cls_refcount_read_op", refcount.DecodeReadOp),
	fuzztest.Of("cls_refcount_read_ret", refcount.DecodeReadRet),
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
