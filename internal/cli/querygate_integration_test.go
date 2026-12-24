//go:build integration

package cli_test

import (
	"net/http"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jhoblitt/rgw-go/internal/meta"
	"github.com/jhoblitt/rgw-go/internal/op"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephtest"
)

// What the gate lets through reaches the handlers and the verifier, which
// finds the requester in the store.
var _ = Describe("the router's query gate", cephtest.CheckCluster, func() {
	var env *op.Env
	BeforeEach(func(ctx SpecContext) {
		info := meta.NewUserInfo()
		info.UserID, info.System = meta.UserID{ID: "root"}, 1
		info.AccessKeys = map[string]meta.AccessKey{gateKey: {ID: gateKey, Secret: gateSecret, Active: true}}
		env = gateEnv()
		addSite(ctx, env, info)
	})

	DescribeTable("serves, on every signing route and from both handlers,",
		func(ctx SpecContext, query, name, value string) {
			for path, op := range map[string]string{"/bucket/key": "get_obj", "/admin/info": "get_info"} {
				for _, route := range gateRoutes {
					what := path + " " + route
					g := newQueryGate(env)
					sent, hdr := signGate(ctx, route, http.MethodGet, path, query)
					rec := sendGate(g.h, http.MethodGet, "127.0.0.1", path+"?"+sent, hdr)
					Expect(g.auth.requests).To(Equal(1), what)
					Expect(g.ran).To(Equal([]string{op}), "%s: %d %s", what, rec.Code, rec.Body)
					Expect(g.query).To(HaveKeyWithValue(name, []string{value}), what)
				}
			}
		},
		Entry("a well-formed escape", "x=a%2Fb", "x", "a/b"),
		Entry("an escaped = after a token's first raw one", "x=a%3Db", "x", "a=b"),
		Entry("an escaped &", "x=a%26b", "x", "a&b"),
		Entry("a +", "x=a+b", "x", "a b"),
		Entry("an empty token", "x=1&&y=2", "y", "2"),
		Entry("a name with no =", "y&x", "x", ""),
		Entry("a first name that begins with an escaped ?", "%3Fx=1", "?x", "1"),
		Entry("an X-Amz- name twice in one spelling, for its last value", "X-Amz-Z=1&X-Amz-Z=2", "x-amz-z", "2"),
	)

	// Each request is signed over signed and sent with sent, which has the
	// same canonical query. The admin handler alone grants both and runs two
	// ops, so the signature is good and only the router refuses the second.
	DescribeTable("refuses the second admin op one SigV4 signature reaches",
		func(ctx SpecContext, method, path, signed, sent, op, other string) {
			_, hdr := signGate(ctx, "SigV4 header", method, path, signed)
			g := newQueryGate(env)
			Expect(sendGate(g.h, method, "127.0.0.1", path+"?"+signed, hdr).Code).To(Equal(http.StatusNoContent))
			Expect(g.ran).To(Equal([]string{op}), "the router serves the request as signed")

			bare := newQueryGate(env)
			Expect(sendGate(bare.admin, method, "127.0.0.1", path+"?"+sent, hdr).Code).To(Equal(http.StatusNoContent))
			Expect(bare.ran).To(Equal([]string{other}), "the handler behind the router runs another")

			g = newQueryGate(env)
			g.expectRefused(sendGate(g.h, method, "127.0.0.1", path+"?"+sent, hdr), sent)
		},
		Entry("a user DELETE of a key", http.MethodDelete, "/admin/user", "key&uid=u", "key=%zz&uid=u", "remove_access_key", "remove_user"),
		Entry("a user DELETE of a subuser", http.MethodDelete, "/admin/user", "subuser&uid=u", "subuser=%zz&uid=u", "remove_subuser", "remove_user"),
		Entry("a user PUT of caps", http.MethodPut, "/admin/user", "caps&uid=u", "caps=%zz&uid=u", "add_user_caps", "create_user"),
		Entry("a bucket GET of its policy", http.MethodGet, "/admin/bucket", "policy&bucket=b", "policy=%zz&bucket=b", "get_policy", "get_bucket_info"),
		Entry("a bucket DELETE of an object", http.MethodDelete, "/admin/bucket", "object&bucket=b", "object=%zz&bucket=b", "remove_object", "remove_bucket"),
	)
})
