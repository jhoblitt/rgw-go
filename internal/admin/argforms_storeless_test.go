package admin_test

import (
	"maps"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jhoblitt/rgw-go/internal/admin"
	"github.com/jhoblitt/rgw-go/internal/denc"
)

// formsAccount is an account formsStore creates, and newAccount one it does
// not.
const (
	formsAccount = "RGW00000000000000063"
	newAccount   = "RGW00000000000000064"
)

// refused is the empty status of an argument whose empty value is refused.
const refused = 0

// argForm is one argument a route reads: its value in the route's own
// request, none when that request does not name it; whether the route reads it
// decoded once, as the metadata API reads its key and as a flag, a number and
// a date are read; and the status the request answers with the argument empty,
// which is radosgw's reading of it, or refused. since is the first release that
// reads it. picksRoute is that its value picks the route, so that no route
// takes a request whose value does not decode.
type argForm struct {
	name, value string
	once        bool
	empty       int
	since       denc.Release
	picksRoute  bool
}

// routeForm is a route's own request, which succeeds, and its arguments.
type routeForm struct {
	method, path string
	// selector is the sub-resource that picks the route, "" when none does.
	selector string
	body     string
	// need is the first release that has the route.
	need denc.Release
	args []argForm
}

// query is the route's request with arg's own text replaced by form.
func (rf routeForm) query(arg, form string) string {
	var q []string
	if rf.selector != "" && rf.selector != arg {
		q = append(q, rf.selector)
	}
	for _, a := range rf.args {
		if a.value != "" && a.name != arg {
			q = append(q, a.name+"="+a.value)
		}
	}
	if form != "" {
		q = append(q, form)
	}
	return rf.path + "?" + strings.Join(q, "&")
}

// userForms are the arguments a user's create and modify share.
var userForms = []argForm{
	{name: "email", value: "n%40example.com", empty: 200},
	{name: "access-key", empty: 200},
	{name: "secret-key", empty: 200},
	{name: "key-type", empty: 200},
	{name: "generate-key", once: true, empty: 200},
	{name: "max-buckets", once: true, empty: refused},
	{name: "suspended", once: true, empty: 200},
	{name: "system", once: true, empty: 400},
	{name: "account-root", once: true, empty: 400},
	{name: "op-mask", empty: 200},
	{name: "default-placement", value: "default-placement", empty: 200},
	{name: "default-storage-class", empty: 200, since: denc.Tentacle},
	{name: "placement-tags", empty: 200},
	{name: "account-id", empty: 200},
	{name: "path", empty: 200},
}

// quotaForms are the arguments a user's quota set and a bucket's share.
var quotaForms = []argForm{
	{name: "max-objects", value: "1", once: true, empty: refused},
	{name: "max-size", once: true, empty: refused},
	{name: "max-size-kb", once: true, empty: refused},
	{name: "enabled", value: "true", once: true, empty: 200},
}

// accountForms are the arguments an account's create and modify share.
var accountForms = []argForm{
	{name: "email", empty: 200},
	{name: "max-users", once: true, empty: refused},
	{name: "max-roles", once: true, empty: refused},
	{name: "max-groups", once: true, empty: refused},
	{name: "max-access-keys", once: true, empty: refused},
	{name: "max-buckets", once: true, empty: refused},
}

var routeForms = map[string]routeForm{
	"get_info":        {method: http.MethodGet, path: "/admin/info"},
	"get_zone_config": {method: http.MethodGet, path: "/admin/config", args: []argForm{{name: "type", value: "zone", once: true, empty: 405, picksRoute: true}}},

	"trim_usage": {method: http.MethodDelete, path: "/admin/usage", args: []argForm{
		{name: "uid", value: "alice", empty: refused},
		{name: "bucket", empty: refused},
		{name: "tenant", empty: refused},
		{name: "start", value: "2026-09-01", once: true, empty: refused},
		{name: "end", once: true, empty: refused},
		{name: "remove-all", once: true, empty: refused},
	}},
	"get_usage": {method: http.MethodGet, path: "/admin/usage", args: []argForm{
		{name: "uid", value: "alice", empty: refused},
		{name: "bucket", empty: refused},
		{name: "tenant", empty: refused},
		{name: "categories", empty: refused},
		{name: "start", value: "2026-09-01", once: true, empty: refused},
		{name: "end", once: true, empty: refused},
		{name: "show-entries", once: true, empty: 200},
		{name: "show-summary", once: true, empty: 200},
	}},

	"get_user_info": {method: http.MethodGet, path: "/admin/user", args: []argForm{
		{name: "uid", value: "target", empty: 200},
		{name: "access-key", value: "AKT", empty: 200},
		{name: "stats", once: true, empty: 200},
		{name: "sync", once: true, empty: 200},
	}},
	"list_user": {method: http.MethodGet, path: "/admin/user", selector: "list", args: []argForm{
		{name: "marker", empty: 200},
		{name: "max-entries", once: true, empty: 200},
	}},
	"create_user": {method: http.MethodPut, path: "/admin/user", args: append([]argForm{
		{name: "uid", value: "new", empty: 400},
		{name: "tenant", empty: 200},
		{name: "display-name", value: "N", empty: 400},
		{name: "user-caps", empty: 200},
		{name: "exclusive", once: true, empty: 200},
	}, userForms...)},
	"modify_user": {method: http.MethodPost, path: "/admin/user", args: append([]argForm{
		{name: "uid", value: "target", empty: 400},
		{name: "display-name", value: "N", empty: 200},
	}, userForms...)},
	"remove_user": {method: http.MethodDelete, path: "/admin/user", args: []argForm{
		{name: "uid", value: "target", empty: 400},
		{name: "purge-data", value: "true", once: true, empty: refused},
	}},
	"create_subuser": {method: http.MethodPut, path: "/admin/user", selector: "subuser", args: []argForm{
		{name: "uid", value: "target", empty: 200},
		{name: "subuser", value: "target:new", empty: 400},
		{name: "access", value: "read", empty: 200},
		{name: "access-key", empty: 200},
		{name: "secret-key", empty: 200},
		{name: "key-type", empty: 200},
		{name: "generate-secret", once: true, empty: 200},
		{name: "gen-access-key", once: true, empty: 200},
	}},
	"modify_subuser": {method: http.MethodPost, path: "/admin/user", selector: "subuser", args: []argForm{
		{name: "uid", value: "target", empty: 200},
		{name: "subuser", value: "target:sub", empty: 400},
		{name: "access", value: "read", empty: 200},
		{name: "secret-key", empty: 200},
		{name: "key-type", empty: 200},
		{name: "generate-secret", once: true, empty: 200},
	}},
	"remove_subuser": {method: http.MethodDelete, path: "/admin/user", selector: "subuser", args: []argForm{
		{name: "uid", value: "target", empty: 200},
		{name: "subuser", value: "target:sub", empty: 400},
		{name: "purge-keys", once: true, empty: 200},
	}},
	"create_access_key": {method: http.MethodPut, path: "/admin/user", selector: "key", args: []argForm{
		{name: "uid", value: "target", empty: 400},
		{name: "subuser", empty: 200},
		{name: "access-key", value: "AKN", empty: 200},
		{name: "secret-key", value: "S", empty: 200},
		{name: "key-type", empty: 200},
		{name: "generate-key", once: true, empty: 200},
		{name: "active", once: true, empty: 400},
	}},
	"remove_access_key": {method: http.MethodDelete, path: "/admin/user", selector: "key", args: []argForm{
		{name: "uid", value: "target", empty: 200},
		{name: "subuser", empty: 200},
		{name: "access-key", value: "AKT", empty: 403},
		{name: "key-type", empty: 200},
	}},
	"add_user_caps": {method: http.MethodPut, path: "/admin/user", selector: "caps", args: []argForm{
		{name: "uid", value: "target", empty: 400},
		{name: "user-caps", value: "users%3Dread", empty: 400},
	}},
	"remove_user_caps": {method: http.MethodDelete, path: "/admin/user", selector: "caps", args: []argForm{
		{name: "uid", value: "root", empty: 400},
		{name: "user-caps", value: "zone%3Dread", empty: 400},
	}},
	"get_quota_info": {method: http.MethodGet, path: "/admin/user", selector: "quota", args: []argForm{
		{name: "uid", value: "target", empty: 400},
		{name: "quota-type", value: "user", empty: 200},
	}},
	"set_quota_info": {method: http.MethodPut, path: "/admin/user", selector: "quota", args: append([]argForm{
		{name: "uid", value: "target", empty: 400},
		{name: "quota-type", value: "user", empty: 400},
	}, quotaForms...)},

	"get_bucket_info": {method: http.MethodGet, path: "/admin/bucket", args: []argForm{
		{name: "uid", value: "target", empty: refused},
		{name: "bucket", empty: refused},
		{name: "marker", empty: 200},
		{name: "max-entries", once: true, empty: 200},
		{name: "stats", once: true, empty: 200},
	}},
	"check_bucket_index": {method: http.MethodGet, path: "/admin/bucket", selector: "index", args: []argForm{
		{name: "bucket", value: "b", empty: 400},
		{name: "fix", value: "true", once: true, empty: refused},
		{name: "check-objects", value: "true", once: true, empty: 200},
	}},
	"get_policy": {method: http.MethodGet, path: "/admin/bucket", selector: "policy", args: []argForm{
		{name: "bucket", value: "b", empty: 400},
		{name: "object", empty: 200},
	}},
	"link_bucket": {method: http.MethodPut, path: "/admin/bucket", args: []argForm{
		{name: "uid", value: "alice", empty: 400},
		{name: "account-id", empty: 200},
		{name: "bucket", value: "b", empty: 400},
		{name: "bucket-id", empty: refused},
		{name: "new-bucket-name", empty: 200},
	}},
	"unlink_bucket": {method: http.MethodPost, path: "/admin/bucket", args: []argForm{
		{name: "uid", value: "target", empty: 400},
		{name: "account-id", empty: 200},
		{name: "bucket", value: "b", empty: 400},
	}},
	"set_bucket_quota": {method: http.MethodPut, path: "/admin/bucket", selector: "quota", args: append([]argForm{
		{name: "uid", value: "target", empty: refused},
		{name: "bucket", value: "b", empty: 400},
	}, quotaForms...)},
	"remove_object": {method: http.MethodDelete, path: "/admin/bucket", selector: "object", args: []argForm{
		{name: "bucket", value: "b", empty: 400},
		{name: "object", value: "o", empty: 404},
	}},
	"remove_bucket": {method: http.MethodDelete, path: "/admin/bucket", args: []argForm{
		{name: "bucket", value: "b", empty: 400},
		{name: "tenant", empty: refused},
		{name: "purge-objects", value: "true", once: true, empty: refused},
		{name: "bypass-gc", once: true, empty: refused},
	}},

	"get_metadata": {method: http.MethodGet, path: "/admin/metadata/user", args: []argForm{
		{name: "key", value: "target", once: true, empty: 400},
	}},
	"get_metadata_myself": {method: http.MethodGet, path: "/admin/metadata/user", args: []argForm{
		{name: "myself", value: "1", once: true, empty: 200},
	}},
	"list_metadata": {method: http.MethodGet, path: "/admin/metadata/user", args: []argForm{
		{name: "marker", once: true, empty: 200},
		{name: "max-entries", once: true, empty: 400},
	}},
	"set_metadata": {
		method: http.MethodPut, path: "/admin/metadata/user",
		body: `{"key":"user:target","ver":{"tag":"t","ver":9},"mtime":"2030-01-01T00:00:00.000000Z","data":{"user_id":"target","display_name":"M"}}`,
		args: []argForm{
			{name: "key", value: "target", once: true, empty: 400},
			{name: "update-type", value: "always", once: true, empty: 400},
		},
	},
	"remove_metadata": {method: http.MethodDelete, path: "/admin/metadata/user", args: []argForm{
		{name: "key", value: "alice", once: true, empty: 400},
	}},

	"create_account": {method: http.MethodPost, path: "/admin/account", args: append([]argForm{
		{name: "id", value: newAccount, empty: 200},
		{name: "name", value: "acct2", empty: 200},
		{name: "tenant", empty: 200},
	}, accountForms...)},
	"modify_account": {method: http.MethodPut, path: "/admin/account", args: append([]argForm{
		{name: "id", value: formsAccount, empty: 404},
		{name: "name", value: "acct2", empty: 200},
		{name: "tenant", empty: 200},
	}, accountForms...)},
	"set_account_quota_info": {method: http.MethodPut, path: "/admin/account", selector: "quota", need: denc.Tentacle, args: []argForm{
		{name: "id", value: formsAccount, empty: 400},
		{name: "quota-type", value: "account", empty: 400},
		{name: "max-size", value: "1", once: true, empty: refused},
		{name: "max-objects", value: "1", once: true, empty: refused},
		{name: "enabled", value: "true", once: true, empty: 200},
	}},
	"get_account": {method: http.MethodGet, path: "/admin/account", args: []argForm{
		{name: "id", value: formsAccount, empty: 400},
		{name: "name", empty: 200},
		{name: "tenant", empty: 200},
	}},
	"delete_account": {method: http.MethodDelete, path: "/admin/account", args: []argForm{
		{name: "id", value: formsAccount, empty: 400},
		{name: "name", empty: 200},
		{name: "tenant", empty: 200},
	}},

	"get_ratelimit_info": {method: http.MethodGet, path: "/admin/ratelimit", args: []argForm{
		{name: "uid", value: "target", empty: 400},
		{name: "ratelimit-scope", value: "user", empty: 400},
		{name: "bucket", empty: 200},
		{name: "tenant", empty: 200},
		{name: "global", once: true, empty: 400},
	}},
	"put_ratelimit_info": {method: http.MethodPost, path: "/admin/ratelimit", args: []argForm{
		{name: "uid", value: "target", empty: 400},
		{name: "ratelimit-scope", value: "user", empty: 400},
		{name: "bucket", empty: 200},
		{name: "tenant", empty: 200},
		{name: "max-read-ops", value: "1", once: true, empty: refused},
		{name: "max-write-ops", once: true, empty: refused},
		{name: "max-read-bytes", once: true, empty: refused},
		{name: "max-write-bytes", once: true, empty: refused},
		{name: "enabled", once: true, empty: 400},
		{name: "global", once: true, empty: 400},
	}},

	"list_realms": {method: http.MethodGet, path: "/admin/realm", selector: "list"},
	"get_realm": {method: http.MethodGet, path: "/admin/realm", args: []argForm{
		{name: "id", value: "R", empty: 200},
		{name: "name", empty: 200},
	}},
	"get_period": {method: http.MethodGet, path: "/admin/realm/period", args: []argForm{
		{name: "realm_id", value: "R", empty: 200},
		{name: "period_id", value: "P", empty: 200},
		{name: "epoch", value: "1", once: true, empty: 200},
	}},
}

var _ = Describe("the forms of an admin argument", func() {
	It("are listed for every route", func() {
		Expect(slices.Sorted(maps.Keys(routeForms))).To(Equal(slices.Sorted(slices.Values(admin.RouteNamesForTest))))
	})

	It("are answered by runChecked alone, so that no route drops a refusal", func() {
		files, err := filepath.Glob("*.go")
		Expect(err).NotTo(HaveOccurred())
		var calls []string
		for _, name := range files {
			if strings.HasSuffix(name, "_test.go") {
				continue
			}
			src, err := os.ReadFile(name)
			Expect(err).NotTo(HaveOccurred())
			for range strings.Count(string(src), "op.Run(") {
				calls = append(calls, name)
			}
		}
		Expect(calls).To(Equal([]string{"user.go"}))
	})
})
