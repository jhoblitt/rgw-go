package lock_test

import (
	"math"
	"reflect"
	"testing"
	"time"

	"github.com/jhoblitt/rgw-go/internal/cls/lock"
	"github.com/jhoblitt/rgw-go/internal/denc/fuzztest"
)

// decoders are the package's decoders, each under ceph-dencoder's name for
// its type where the type has goldens. FuzzDecoders' corpus names a decoder
// by its index here: append, never reorder.
var decoders = []fuzztest.Target{
	fuzztest.Of("entity_name_t", lock.DecodeEntityName),
	fuzztest.Of("cls_lock_lock_op", lock.DecodeLockOp),
	fuzztest.Of("cls_lock_unlock_op", lock.DecodeUnlockOp),
	fuzztest.Of("cls_lock_break_op", lock.DecodeBreakOp),
	fuzztest.Of("cls_lock_assert_op", lock.DecodeAssertOp),
	fuzztest.Of("cls_lock_get_info_op", lock.DecodeGetInfoOp),
	fuzztest.Of("locker_id_t", lock.DecodeLockerID),
	fuzztest.Of("locker_info_t", lock.DecodeLockerInfo),
	fuzztest.Of("cls_lock_get_info_reply", lock.DecodeInfo),
}

// rules are what the package's types lose between a decode and an encode.
var rules = &fuzztest.Rules{
	Unstable: map[reflect.Type]func(any) bool{
		// A utime_t whose nanoseconds carry its seconds past 32 bits is
		// written with the low 32. The class reads a duration's two fields
		// as they are; rgw-go only ever writes one.
		reflect.TypeFor[lock.LockOp](): func(v any) bool {
			o, ok := v.(lock.LockOp)
			return ok && o.Duration/time.Second > math.MaxUint32
		},
	},
}

// FuzzDecoders decodes arbitrary bytes with one of the package's decoders,
// under fuzztest.Codec.Check's properties: the decode reads no more than it
// was given, allocates in proportion to it, and fails only with denc's errors;
// a value it accepts encodes, on both releases, to bytes that decode whole,
// to that value, and encode to themselves. The goldens seed it. go test runs
// the seeds; go test -fuzz=FuzzDecoders explores from them.
func FuzzDecoders(f *testing.F) {
	fuzztest.Run(f, "testdata", decoders, rules)
}
