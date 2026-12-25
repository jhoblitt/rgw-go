package op_test

import (
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jhoblitt/rgw-go/internal/op"
	"github.com/jhoblitt/rgw-go/internal/policy"
	"github.com/jhoblitt/rgw-go/internal/testutil/storeless"
)

var _ = Describe("GetObjectLayout", func() {
	It("is get_obj_layout, needs READ in the op mask and names no action", storeless.Spec, func() {
		o := &op.GetObjectLayout{}
		Expect(o.Name()).To(Equal("get_obj_layout"))
		Expect(o.OpMask()).To(Equal(op.OpTypeRead))
		Expect(o.Action()).To(Equal(policy.ActionNone))
	})
})
