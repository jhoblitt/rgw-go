package op_test

import (
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jhoblitt/rgw-go/internal/op"
)

var _ = Describe("a removal's claim", func() {
	var (
		taken time.Time
		claim []byte
	)
	BeforeEach(func() {
		taken = time.Date(2026, 12, 22, 9, 0, 0, 0, time.UTC)
		claim = op.NewRemovalClaim("tag", taken)
	})

	DescribeTable("is dead once it is not renewed for 10 minutes, or its time is that far ahead",
		func(age time.Duration, dead bool) {
			Expect(op.RemovalClaimDead(claim, taken.Add(age))).To(Equal(dead))
		},
		Entry(nil, time.Duration(0), false),
		Entry(nil, 10*time.Minute-time.Second, false),
		Entry(nil, 10*time.Minute, true),
		Entry(nil, -10*time.Minute+time.Second, false),
		Entry(nil, -10*time.Minute, true),
	)
	It("without a time is never dead, whoever took it removing the bucket without looking at it again", func() {
		Expect(op.RemovalClaimDead([]byte("tag"), taken.Add(time.Hour))).To(BeFalse())
		Expect(op.RemovalClaimDead([]byte("tag not a time"), taken.Add(time.Hour))).To(BeFalse())
	})
	It("is renewed once it is a minute old, and is the same removal's", func() {
		same, due := op.RenewedRemovalClaim(claim, taken.Add(59*time.Second))
		Expect(due).To(BeFalse())
		Expect(same).To(Equal(claim))
		later, due := op.RenewedRemovalClaim(claim, taken.Add(time.Minute))
		Expect(due).To(BeTrue())
		Expect(later).To(Equal(op.NewRemovalClaim("tag", taken.Add(time.Minute))))
		Expect(op.SameRemovalClaim(claim, later)).To(BeTrue())
		Expect(op.SameRemovalClaim(claim, op.NewRemovalClaim("gat", taken))).To(BeFalse())
		Expect(op.SameRemovalClaim(claim, nil)).To(BeFalse())
	})
})
