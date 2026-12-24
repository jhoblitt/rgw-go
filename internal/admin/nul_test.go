package admin_test

import (
	"net/http"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jhoblitt/rgw-go/internal/admin"
	"github.com/jhoblitt/rgw-go/internal/testutil/storeless"
)

var _ = Describe("a NUL in an admin argument that names a RADOS object", func() {
	It("answers a request no route takes as it answers any other", storeless.Spec, func() {
		fx := newStorelessFixture(admin.Config{})
		res := fx.get("/admin/nosuch?uid=a%00b", "admin")
		Expect(res.StatusCode).To(Equal(http.StatusMethodNotAllowed))
	})
})
