//go:build integration

package admin_test

import (
	"encoding/json"
	"net/http"
	"net/url"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jhoblitt/rgw-go/internal/admin"
	"github.com/jhoblitt/rgw-go/internal/meta"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephtest"
)

// twiceDecoded are user IDs that a second decoding changes or cannot read.
var twiceDecoded = []string{"a+b", "a b", "a%2Bb", "h%zz", "a%2525b"}

var _ = Describe("users whose names a second decoding makes one", cephtest.CheckCluster, func() {
	var fx *siteFixture
	BeforeEach(func(ctx SpecContext) {
		fx = newSiteFixture(ctx, admin.Config{})
		for _, n := range twiceDecoded {
			info := meta.NewUserInfo()
			info.UserID, info.DisplayName = meta.UserID{ID: n}, "is "+n
			fx.store.AddUser(info)
		}
	})
	shown := func(name string) string {
		GinkgoHelper()
		res := fx.request(http.MethodGet, "/admin/user?uid="+url.QueryEscape(name), "admin")
		if res.StatusCode == http.StatusNotFound {
			return ""
		}
		Expect(res.StatusCode).To(Equal(http.StatusOK))
		var doc struct {
			UserID      string `json:"user_id"`
			DisplayName string `json:"display_name"`
		}
		Expect(json.Unmarshal([]byte(body(res)), &doc)).To(Succeed())
		Expect(doc.UserID).To(Equal(name))
		return doc.DisplayName
	}

	It("are each read, changed and removed by the name a client encodes once", func() {
		want := map[string]string{}
		for _, n := range twiceDecoded {
			want[n] = "is " + n
		}
		same := func() {
			GinkgoHelper()
			got := map[string]string{}
			for _, n := range twiceDecoded {
				got[n] = shown(n)
			}
			Expect(got).To(Equal(want))
		}
		same()
		for _, n := range twiceDecoded {
			want[n] = "was+" + n
			Expect(fx.request(http.MethodPost, "/admin/user?uid="+url.QueryEscape(n)+"&display-name="+url.QueryEscape(want[n]), "admin").StatusCode).To(Equal(http.StatusOK), n)
			same()
		}
		for _, n := range twiceDecoded {
			want[n] = ""
			Expect(fx.request(http.MethodDelete, "/admin/user?uid="+url.QueryEscape(n), "admin").StatusCode).To(Equal(http.StatusOK), n)
			same()
		}
	})
})
