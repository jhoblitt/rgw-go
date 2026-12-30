package meta_test

import (
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jhoblitt/rgw-go/internal/meta"
)

var _ = Describe("Owner", func() {
	It("equals the same user or account alone, whatever the string forms", func() {
		owners := []meta.Owner{
			{},
			meta.UserOwner(meta.UserID{ID: "a$b"}),
			meta.UserOwner(meta.UserID{Tenant: "a", ID: "b"}),
			meta.UserOwner(meta.UserID{NS: "a", ID: "b"}),
			meta.UserOwner(meta.UserID{ID: "RGW12345678901234567"}),
			meta.AccountOwner("RGW12345678901234567"),
		}
		for i, a := range owners {
			for j, b := range owners {
				Expect(a.Equal(b)).To(Equal(i == j), "%+v and %+v", a, b)
			}
		}
		Expect(meta.UserOwner(meta.UserID{ID: "a"}).Equal(meta.UserOwner(meta.UserID{ID: "a"}))).To(BeTrue(), "two pointers")
		Expect(meta.Owner{}.Equal(meta.UserOwner(meta.UserID{}))).To(BeTrue(), "the zero owner and the empty user")
		Expect(meta.UserOwner(meta.UserID{}).Equal(meta.Owner{})).To(BeTrue(), "the empty user and the zero owner")
	})

	It("is empty without an id, whatever its tenant", func() {
		for owner, want := range map[string]bool{"": true, "t$": true, "a": false, "RGW12345678901234567": false} {
			Expect(meta.ParseOwner(owner).Empty()).To(Equal(want), "%q", owner)
		}
		Expect(meta.Owner{}.Empty()).To(BeTrue())
	})
})
