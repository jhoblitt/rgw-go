package op_test

import (
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jhoblitt/rgw-go/internal/meta"
	"github.com/jhoblitt/rgw-go/internal/op"
	"github.com/jhoblitt/rgw-go/internal/testutil/storeless"
)

var _ = DescribeTable("a removal's lock is decided only where the removal is held to the version checked", storeless.Spec,
	func(flags uint32, st op.ObjectState, held bool) {
		rec := &op.BucketRecord{Info: meta.BucketInfo{Flags: flags}}
		p, guarded := op.GuardRemovalForTest(rec, op.DeleteParams{}, &st, true)
		Expect(guarded).To(Equal(held))
		Expect(p.LockDecided).To(Equal(held))
		Expect(p.Expect != nil || p.AssertEpoch != 0).To(Equal(held))
		p, _ = op.GuardRemovalForTest(rec, op.DeleteParams{}, &st, false)
		Expect(p.LockDecided).To(BeFalse(), "no lock was checked on the bucket's stored record")
	},
	Entry("a version", uint32(meta.BucketVersioned), op.ObjectState{Exists: true}, true),
	Entry("a version that is gone", uint32(meta.BucketVersioned), op.ObjectState{}, true),
	Entry("a plain object at its RADOS version", uint32(0), op.ObjectState{Exists: true, Epoch: 7}, true),
	Entry("a plain object whose RADOS version the read did not give", uint32(0), op.ObjectState{Exists: true}, false),
)
