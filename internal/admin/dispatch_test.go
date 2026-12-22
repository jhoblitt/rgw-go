package admin_test

import (
	"slices"
	"strings"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jhoblitt/rgw-go/internal/admin"
	"github.com/jhoblitt/rgw-go/internal/denc"
	"github.com/jhoblitt/rgw-go/internal/op"
)

// The rows are the op_get, op_put, op_post and op_delete of each admin
// handler at v19.2.6 and v20.2.4:
// https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/driver/rados/rgw_rest_user.cc#L1129-L1177
// and
// https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/driver/rados/rgw_rest_bucket.cc#L393-L427,
// https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/rgw_rest_metadata.cc#L302-L317,
// https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/rgw_rest_usage.cc#L123-L131,
// https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/rgw_rest_info.cc#L46-L49,
// https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/rgw_rest_config.cc#L49-L57,
// https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/driver/rados/rgw_rest_realm.cc#L246-L247
// and
// https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/driver/rados/rgw_rest_realm.cc#L355-L358,
// https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/rgw_rest_ratelimit.cc#L344-L351
// and
// https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/rgw_rest_account.cc#L223-L241
// (v20.2.4
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_rest_account.cc#L301-L321).
var _ = Describe("Dispatch", func() {
	dispatch := func(method, path, query string, rel denc.Release) (admin.Route, error) {
		GinkgoHelper()
		q, err := admin.ParseRequest(path, "admin", query)
		Expect(err).NotTo(HaveOccurred())
		return admin.Dispatch(method, q, rel)
	}

	DescribeTable("routes each method and sub-resource to radosgw's op",
		func(method, path, query, want string) {
			for _, rel := range []denc.Release{denc.Squid, denc.Tentacle} {
				r, err := dispatch(method, path, query, rel)
				Expect(err).NotTo(HaveOccurred(), "%s %s?%s at %s", method, path, query, rel)
				Expect(r.Name).To(Equal(want), "%s %s?%s at %s", method, path, query, rel)
				if r.Name != "set_metadata" {
					Expect(r.Payloads).To(Equal(op.PayloadForms(0)), "only RGW_OP_ADMIN_SET_METADATA is on get_auth_data_v4's single-chunk list")
				}
			}
		},
		Entry(nil, "GET", "/admin/info", "", "get_info"),
		Entry(nil, "GET", "/admin/config", "type=zone", "get_zone_config"),
		Entry(nil, "GET", "/admin/user", "quota&uid=u", "get_quota_info"),
		Entry(nil, "GET", "/admin/user", "list", "list_user"),
		Entry(nil, "GET", "/admin/user", "uid=u", "get_user_info"),
		Entry(nil, "PUT", "/admin/user", "subuser", "create_subuser"),
		Entry(nil, "PUT", "/admin/user", "key", "create_access_key"),
		Entry(nil, "PUT", "/admin/user", "caps", "add_user_caps"),
		Entry(nil, "PUT", "/admin/user", "quota", "set_quota_info"),
		Entry(nil, "PUT", "/admin/user", "uid=u", "create_user"),
		Entry(nil, "POST", "/admin/user", "subuser", "modify_subuser"),
		Entry(nil, "POST", "/admin/user", "key", "modify_user"),
		Entry(nil, "DELETE", "/admin/user", "subuser", "remove_subuser"),
		Entry(nil, "DELETE", "/admin/user", "key", "remove_access_key"),
		Entry(nil, "DELETE", "/admin/user", "caps", "remove_user_caps"),
		Entry(nil, "DELETE", "/admin/user", "uid=u", "remove_user"),
		Entry(nil, "GET", "/admin/bucket", "policy", "get_policy"),
		Entry(nil, "GET", "/admin/bucket", "index", "check_bucket_index"),
		Entry(nil, "GET", "/admin/bucket", "bucket=b", "get_bucket_info"),
		Entry(nil, "PUT", "/admin/bucket", "quota", "set_bucket_quota"),
		Entry(nil, "PUT", "/admin/bucket", "bucket=b", "link_bucket"),
		Entry(nil, "POST", "/admin/bucket", "bucket=b", "unlink_bucket"),
		Entry(nil, "DELETE", "/admin/bucket", "object", "remove_object"),
		Entry(nil, "DELETE", "/admin/bucket", "bucket=b", "remove_bucket"),
		Entry(nil, "GET", "/admin/metadata/user", "myself&key=u", "get_metadata_myself"),
		Entry(nil, "GET", "/admin/metadata/user", "key=u", "get_metadata"),
		Entry(nil, "GET", "/admin/metadata/user", "", "list_metadata"),
		Entry(nil, "GET", "/admin/metadata", "", "list_metadata"),
		Entry(nil, "DELETE", "/admin/metadata/user", "key=u", "remove_metadata"),
		Entry(nil, "GET", "/admin/usage", "", "get_usage"),
		Entry(nil, "DELETE", "/admin/usage", "", "trim_usage"),
		Entry(nil, "POST", "/admin/account", "", "create_account"),
		Entry(nil, "PUT", "/admin/account", "id=a", "modify_account"),
		Entry(nil, "GET", "/admin/account", "id=a", "get_account"),
		Entry(nil, "DELETE", "/admin/account", "id=a", "delete_account"),
		Entry(nil, "GET", "/admin/ratelimit", "", "get_ratelimit_info"),
		Entry(nil, "POST", "/admin/ratelimit", "", "put_ratelimit_info"),
		Entry(nil, "GET", "/admin/realm", "list", "list_realms"),
		Entry(nil, "GET", "/admin/realm", "id=r", "get_realm"),
		Entry(nil, "GET", "/admin/realm/periodx", "", "get_realm"),
		Entry(nil, "GET", "/admin/realm/period", "", "get_period"),
	)

	It("routes PUT account?quota by release: Squid's op_put has no quota branch", func() {
		r, err := dispatch("PUT", "/admin/account", "quota&id=a", denc.Tentacle)
		Expect(err).NotTo(HaveOccurred())
		Expect(r.Name).To(Equal("set_account_quota_info"))
		r, err = dispatch("PUT", "/admin/account", "quota&id=a", denc.Squid)
		Expect(err).NotTo(HaveOccurred())
		Expect(r.Name).To(Equal("modify_account"))
	})

	It("hands set_metadata the signed single-chunk payload form", func() {
		r, err := dispatch("PUT", "/admin/metadata/user", "key=u", denc.Squid)
		Expect(err).NotTo(HaveOccurred())
		Expect(r).To(Equal(admin.Route{Name: "set_metadata", Payloads: op.PayloadSigned}))
	})

	DescribeTable("answers 405 where radosgw's handler has no op, or rgw-go excludes the op",
		func(method, path, query string) {
			_, err := dispatch(method, path, query, denc.Tentacle)
			Expect(err).To(MatchError(op.ErrMethodNotAllowed))
		},
		Entry("POST info", "POST", "/admin/info", ""),
		Entry("HEAD info", "HEAD", "/admin/info", ""),
		Entry("an unknown method", "PATCH", "/admin/user", ""),
		Entry("config without a type", "GET", "/admin/config", ""),
		Entry("config of another type", "GET", "/admin/config", "type=zonegroup"),
		Entry("config's type compared exactly", "GET", "/admin/config", "type=Zone"),
		Entry("PUT config", "PUT", "/admin/config", "type=zone"),
		Entry("Sync_Bucket, excluded", "PUT", "/admin/bucket", "sync&bucket=b"),
		Entry("POST metadata", "POST", "/admin/metadata/user", ""),
		Entry("PUT usage", "PUT", "/admin/usage", ""),
		Entry("the log API, excluded", "GET", "/admin/log", "type=metadata"),
		Entry("the period POST, excluded", "POST", "/admin/realm/period", ""),
		Entry("PUT period", "PUT", "/admin/realm/period", ""),
		Entry("POST realm", "POST", "/admin/realm", ""),
		Entry("PUT ratelimit", "PUT", "/admin/ratelimit", ""),
		Entry("DELETE ratelimit", "DELETE", "/admin/ratelimit", ""),
		Entry("DELETE info", "DELETE", "/admin/info", ""),
	)

	// The queries are the documented requests of the Admin Ops API: each
	// operation's Syntax line with every request parameter it documents
	// that RGWHTTPArgs::append files as an admin sub-resource
	// (https://github.com/ceph/ceph/blob/v19.2.7/doc/radosgw/adminops.rst at v19.2.7,
	// https://github.com/ceph/ceph/blob/v20.2.4/doc/radosgw/adminops.rst at v20.2.4).
	// Three name two of the nine, and so depend on their order in radosgw:
	// the key create and remove, which take a subuser, and the policy get,
	// which takes an object.
	DescribeTable("serves each documented Admin Ops API request whatever the order of its query",
		func(method, path, query, want string) {
			for _, rel := range []denc.Release{denc.Squid, denc.Tentacle} {
				for _, order := range queryOrders(query) {
					r, err := dispatch(method, path, order, rel)
					Expect(err).NotTo(HaveOccurred(), "%s %s?%s at %s", method, path, order, rel)
					Expect(r.Name).To(Equal(want), "%s %s?%s at %s", method, path, order, rel)
				}
			}
		},
		Entry("get info", "GET", "/admin/info", "format=json", "get_info"),
		Entry("get user info", "GET", "/admin/user", "uid=u&stats=true", "get_user_info"),
		Entry("create user", "PUT", "/admin/user", "uid=u&display-name=d&user-caps=usage=read", "create_user"),
		Entry("modify user", "POST", "/admin/user", "uid=u&display-name=d", "modify_user"),
		Entry("remove user", "DELETE", "/admin/user", "uid=u&purge-data=true", "remove_user"),
		Entry("create subuser", "PUT", "/admin/user", "subuser&uid=u&subuser=s", "create_subuser"),
		Entry("modify subuser", "POST", "/admin/user", "subuser&uid=u&subuser=s", "modify_subuser"),
		Entry("remove subuser", "DELETE", "/admin/user", "subuser&uid=u&subuser=s&purge-keys=true", "remove_subuser"),
		Entry("create key for a subuser", "PUT", "/admin/user", "key&uid=u&subuser=s&key-type=swift", "create_access_key"),
		Entry("remove a subuser's key", "DELETE", "/admin/user", "key&access-key=AK&uid=u&subuser=s", "remove_access_key"),
		Entry("add caps", "PUT", "/admin/user", "caps&uid=u&user-caps=usage=read,write;user=write", "add_user_caps"),
		Entry("remove caps", "DELETE", "/admin/user", "caps&uid=u&user-caps=usage=read", "remove_user_caps"),
		Entry("get user quota", "GET", "/admin/user", "quota&uid=u&quota-type=user", "get_quota_info"),
		Entry("set user quota", "PUT", "/admin/user", "quota&uid=u&quota-type=user", "set_quota_info"),
		Entry("get bucket info", "GET", "/admin/bucket", "bucket=b&uid=u&stats=true", "get_bucket_info"),
		Entry("check bucket index", "GET", "/admin/bucket", "index&bucket=b&fix=true", "check_bucket_index"),
		Entry("get an object's policy", "GET", "/admin/bucket", "policy&bucket=b&object=o", "get_policy"),
		Entry("link bucket", "PUT", "/admin/bucket", "bucket=b&bucket-id=i&uid=u", "link_bucket"),
		Entry("set bucket quota", "PUT", "/admin/bucket", "quota&uid=u&bucket=b", "set_bucket_quota"),
		Entry("unlink bucket", "POST", "/admin/bucket", "bucket=b&uid=u", "unlink_bucket"),
		Entry("remove bucket", "DELETE", "/admin/bucket", "bucket=b&purge-objects=true", "remove_bucket"),
		Entry("remove object", "DELETE", "/admin/bucket", "object&bucket=b&object=o", "remove_object"),
		Entry("get usage", "GET", "/admin/usage", "uid=u&show-entries=true", "get_usage"),
		Entry("trim usage", "DELETE", "/admin/usage", "uid=u&remove-all=true", "trim_usage"),
		Entry("get metadata", "GET", "/admin/metadata/user", "key=u", "get_metadata"),
		Entry("list metadata", "GET", "/admin/metadata/user", "max-entries=10", "list_metadata"),
		Entry("set metadata", "PUT", "/admin/metadata/user", "key=u", "set_metadata"),
		Entry("remove metadata", "DELETE", "/admin/metadata/user", "key=u", "remove_metadata"),
		Entry("create account", "POST", "/admin/account", "name=a", "create_account"),
		Entry("modify account", "PUT", "/admin/account", "id=a&name=b", "modify_account"),
		Entry("get account", "GET", "/admin/account", "id=a", "get_account"),
		Entry("delete account", "DELETE", "/admin/account", "id=a", "delete_account"),
	)

	DescribeTable("chooses the op from the names a query holds, never from their order",
		func(method, path, query, want string) {
			for _, rel := range []denc.Release{denc.Squid, denc.Tentacle} {
				for _, order := range queryOrders(query) {
					r, err := dispatch(method, path, order, rel)
					Expect(err).NotTo(HaveOccurred(), "%s %s?%s at %s", method, path, order, rel)
					Expect(r.Name).To(Equal(want), "%s %s?%s at %s", method, path, order, rel)
				}
			}
		},
		// key beside subuser: the one pair of selecting names the Admin Ops
		// API documents in one request, served as the key op either way.
		Entry("key with subuser on a user PUT", "PUT", "/admin/user", "key&subuser=s", "create_access_key"),
		Entry("key with subuser on a user DELETE", "DELETE", "/admin/user", "key&subuser=s", "remove_access_key"),
		// A name that selects nothing for the method no longer hides one
		// that does: radosgw files whichever comes first and serves the
		// default op.
		Entry("key, which a user GET does not test, with quota", "GET", "/admin/user", "key&quota", "get_quota_info"),
		Entry("sync, which a user GET does not test, with list", "GET", "/admin/user", "sync&list", "list_user"),
		Entry("object, which a bucket GET does not test, with policy", "GET", "/admin/bucket", "object=o&policy", "get_policy"),
		Entry("object, which a bucket PUT does not test, with quota", "PUT", "/admin/bucket", "object=o&quota", "set_bucket_quota"),
		Entry("policy, which a bucket DELETE does not test, with object", "DELETE", "/admin/bucket", "policy&object=o", "remove_object"),
		Entry("key, which a user POST does not test, with subuser", "POST", "/admin/user", "key&subuser=s", "modify_subuser"),
		Entry("index, which a realm GET does not test, with list", "GET", "/admin/realm", "index&list", "list_realms"),
		// metadataOp tests the arguments themselves, so no name of the nine
		// selects for it and no pair of them is refused.
		Entry("quota beside key on a metadata GET", "GET", "/admin/metadata/user", "quota&key=u", "get_metadata"),
		Entry("subuser beside key on a metadata PUT", "PUT", "/admin/metadata/user", "subuser&key=u", "set_metadata"),
		Entry("myself wins over key whatever the order", "GET", "/admin/metadata/user", "key=u&myself", "get_metadata_myself"),
	)

	It("takes PUT account?quota by release from the set, beside a name the method does not test", func() {
		for _, query := range []string{"list&quota&id=a", "quota&list&id=a"} {
			r, err := dispatch("PUT", "/admin/account", query, denc.Tentacle)
			Expect(err).NotTo(HaveOccurred(), query)
			Expect(r.Name).To(Equal("set_account_quota_info"), query)
			r, err = dispatch("PUT", "/admin/account", query, denc.Squid)
			Expect(err).NotTo(HaveOccurred(), query)
			Expect(r.Name).To(Equal("modify_account"), "%s: Squid's op_put tests no sub-resource, so none selects", query)
		}
		r, err := dispatch("GET", "/admin/realm/period", "list&period_id=p", denc.Tentacle)
		Expect(err).NotTo(HaveOccurred())
		Expect(r.Name).To(Equal("get_period"), "the period manager's op_get tests no sub-resource")
	})

	DescribeTable("refuses 400 a query naming more than one of a method's selecting names",
		func(method, path, query string) {
			for _, rel := range []denc.Release{denc.Squid, denc.Tentacle} {
				for _, order := range queryOrders(query) {
					_, err := dispatch(method, path, order, rel)
					Expect(err).To(MatchError(op.ErrInvalidArgument), "%s %s?%s at %s", method, path, order, rel)
				}
			}
		},
		Entry("user GET quota and list", "GET", "/admin/user", "quota&list"),
		Entry("user PUT key and caps", "PUT", "/admin/user", "key&caps"),
		Entry("user PUT subuser and quota", "PUT", "/admin/user", "subuser&quota"),
		Entry("user PUT key and quota", "PUT", "/admin/user", "key&quota"),
		Entry("user PUT caps and quota", "PUT", "/admin/user", "caps&quota"),
		Entry("user PUT subuser and caps", "PUT", "/admin/user", "subuser&caps"),
		Entry("user PUT all four", "PUT", "/admin/user", "subuser&key&caps&quota"),
		Entry("user DELETE key and caps", "DELETE", "/admin/user", "key&caps"),
		Entry("user DELETE subuser and caps", "DELETE", "/admin/user", "subuser&caps"),
		Entry("user DELETE the documented pair with caps", "DELETE", "/admin/user", "key&subuser=s&caps"),
		Entry("bucket GET policy and index", "GET", "/admin/bucket", "policy&index"),
		Entry("bucket PUT quota and the excluded sync", "PUT", "/admin/bucket", "quota&sync"),
	)

	It("names only the sub-resources it refused, and runs no op", func() {
		_, err := dispatch("PUT", "/admin/user", "caps&uid=u&key&secret-key=s", denc.Squid)
		Expect(err).To(MatchError(op.ErrInvalidArgument))
		Expect(err.Error()).To(Equal("InvalidArgument: a query naming key and caps selects more than one admin op"),
			"the message names the two selecting names, in append's order, and no argument value")
	})

	// For every manager ParseRequest knows, every method and every subset
	// of the nine names, every order of the query answers the one op, or
	// the one refusal, the routes table below gives that subset. The nine
	// are RGWHTTPArgs::append's
	// (https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_common.cc#L962-L975 at v19.2.7,
	// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_common.cc#L975-L988 at v20.2.4).
	It("answers one op or a refusal for every subset of the nine, in every order", func() {
		const notAllowed, invalid = "!MethodNotAllowed", "!InvalidArgument"
		answer := func(method, path, query string, rel denc.Release) string {
			r, err := dispatch(method, path, query, rel)
			if err != nil {
				return "!" + op.ErrorCode(err)
			}
			return r.Name
		}
		// Every manager ParseRequest knows, metadata and realm under a
		// second segment, and config with the type its op_get tests.
		paths := []string{
			"/admin/info", "/admin/usage", "/admin/account", "/admin/user", "/admin/bucket",
			"/admin/metadata/user", "/admin/log", "/admin/config", "/admin/realm", "/admin/realm/period",
			"/admin/ratelimit",
		}
		// extra is the argument a path's own branch tests beyond the nine:
		// config's type, compared exactly, without which no method of
		// /admin/config has an op at all.
		extra := map[string]string{"/admin/config": "type=zone"}
		query := func(path string, order []string) string {
			if e := extra[path]; e != "" {
				return strings.Join(append(slices.Clone(order), e), "&")
			}
			return strings.Join(order, "&")
		}
		// route is what a method and path serve: base for a subset holding
		// none of the names selects lists, and a listed name's answer for a
		// subset holding that one alone of them. A method and path routes
		// lacks have no op, 405 whatever the subset.
		type route struct {
			base    string
			selects map[string]string
		}
		routes := map[string]route{
			"GET /admin/info":       {base: "get_info"},
			"GET /admin/usage":      {base: "get_usage"},
			"DELETE /admin/usage":   {base: "trim_usage"},
			"POST /admin/account":   {base: "create_account"},
			"PUT /admin/account":    {base: "modify_account", selects: map[string]string{"quota": "set_account_quota_info"}},
			"GET /admin/account":    {base: "get_account"},
			"DELETE /admin/account": {base: "delete_account"},
			"GET /admin/user": {base: "get_user_info", selects: map[string]string{
				"quota": "get_quota_info", "list": "list_user",
			}},
			"PUT /admin/user": {base: "create_user", selects: map[string]string{
				"subuser": "create_subuser", "key": "create_access_key", "caps": "add_user_caps", "quota": "set_quota_info",
			}},
			"POST /admin/user": {base: "modify_user", selects: map[string]string{"subuser": "modify_subuser"}},
			"DELETE /admin/user": {base: "remove_user", selects: map[string]string{
				"subuser": "remove_subuser", "key": "remove_access_key", "caps": "remove_user_caps",
			}},
			"GET /admin/bucket": {base: "get_bucket_info", selects: map[string]string{
				"policy": "get_policy", "index": "check_bucket_index",
			}},
			// sync selects the bucket sync, which docs/exclusions.md excludes.
			"PUT /admin/bucket": {base: "link_bucket", selects: map[string]string{
				"quota": "set_bucket_quota", "sync": notAllowed,
			}},
			"POST /admin/bucket":          {base: "unlink_bucket"},
			"DELETE /admin/bucket":        {base: "remove_bucket", selects: map[string]string{"object": "remove_object"}},
			"GET /admin/metadata/user":    {base: "list_metadata", selects: map[string]string{"key": "get_metadata"}},
			"PUT /admin/metadata/user":    {base: "set_metadata"},
			"DELETE /admin/metadata/user": {base: "remove_metadata"},
			"GET /admin/config":           {base: "get_zone_config"},
			"GET /admin/realm":            {base: "get_realm", selects: map[string]string{"list": "list_realms"}},
			"GET /admin/realm/period":     {base: "get_period"},
			"GET /admin/ratelimit":        {base: "get_ratelimit_info"},
			"POST /admin/ratelimit":       {base: "put_ratelimit_info"},
		}
		expected := func(method, path string, subset []string, rel denc.Release) string {
			r, ok := routes[method+" "+path]
			if !ok {
				return notAllowed
			}
			if rel == denc.Squid && path == "/admin/account" {
				// Squid's account op_put tests no sub-resource.
				r.selects = nil
			}
			var held []string
			for _, name := range subset {
				if _, ok := r.selects[name]; ok {
					held = append(held, name)
				}
			}
			switch {
			case len(held) == 0:
				return r.base
			case len(held) == 1:
				return r.selects[held[0]]
			case slices.Equal(held, []string{"subuser", "key"}):
				return r.selects["key"]
			}
			return invalid
		}
		for _, rel := range []denc.Release{denc.Squid, denc.Tentacle} {
			for _, path := range paths {
				for _, method := range []string{"GET", "PUT", "POST", "DELETE"} {
					for mask := range 1 << len(nineSubResources) {
						subset := subsetOf(nineSubResources, mask)
						want := expected(method, path, subset, rel)
						for _, order := range queryOrderings(subset) {
							Expect(answer(method, path, query(path, order), rel)).To(Equal(want),
								"%s %s?%s at %s", method, path, query(path, order), rel)
						}
					}
				}
			}
		}
	})
})

// nineSubResources are the names RGWHTTPArgs::append files as admin
// sub-resources, in its order.
var nineSubResources = []string{"subuser", "key", "caps", "index", "policy", "quota", "list", "object", "sync"}

// subsetOf are the elements of names whose bit mask holds.
func subsetOf(names []string, mask int) []string {
	var out []string
	for i, name := range names {
		if mask&(1<<i) != 0 {
			out = append(out, name)
		}
	}
	return out
}

// queryOrderings are the orders of names a property spec tries: every
// permutation up to three names, where the orders are few, and the names as
// given, reversed, and rotated once beyond that. One SigV4 signature covers
// all of them, as the canonical query is sorted by name
// (internal/auth/sigv4.go:294).
func queryOrderings(names []string) [][]string {
	if len(names) <= 3 {
		return permutations(names)
	}
	rev := slices.Clone(names)
	slices.Reverse(rev)
	return [][]string{names, rev, slices.Concat(names[len(names)-1:], names[:len(names)-1])}
}

// permutations are every ordering of names.
func permutations(names []string) [][]string {
	if len(names) <= 1 {
		return [][]string{slices.Clone(names)}
	}
	var out [][]string
	for i := range names {
		for _, rest := range permutations(slices.Concat(names[:i], names[i+1:])) {
			out = append(out, slices.Concat([]string{names[i]}, rest))
		}
	}
	return out
}

// queryOrders are query's pairs as written, reversed, and rotated once.
func queryOrders(query string) []string {
	pairs := strings.Split(query, "&")
	if len(pairs) < 2 {
		return []string{query}
	}
	out := make([]string, 0, 3)
	for _, order := range queryOrderings(pairs) {
		out = append(out, strings.Join(order, "&"))
	}
	return out
}
