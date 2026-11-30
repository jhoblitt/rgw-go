package admin

import (
	"fmt"
	"net/http"
	"slices"
	"strings"

	"github.com/jhoblitt/rgw-go/internal/denc"
	"github.com/jhoblitt/rgw-go/internal/meta"
	"github.com/jhoblitt/rgw-go/internal/op"
)

// Route is one row of the dispatch table.
type Route struct {
	// Name is the op radosgw runs, by its RGWOp::name(), except
	// get_metadata_myself, which radosgw names get_metadata.
	Name string
	// Payloads are the signed payload forms get_auth_data_v4 accepts for the
	// op's type: RGW_OP_ADMIN_SET_METADATA is the one admin type on its
	// single-chunk list
	// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/rgw_rest_s3.cc#L5916 at v19.2.6,
	// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_rest_s3.cc#L6483 at v20.2.4),
	// and no admin type takes aws-chunked.
	Payloads op.PayloadForms
}

// routeNames are every name Dispatch yields.
var routeNames = []string{
	"get_info", "get_zone_config",
	"get_quota_info", "list_user", "get_user_info",
	"create_subuser", "create_access_key", "add_user_caps", "set_quota_info", "create_user",
	"modify_subuser", "modify_user",
	"remove_subuser", "remove_access_key", "remove_user_caps", "remove_user",
	"get_policy", "check_bucket_index", "get_bucket_info",
	"set_bucket_quota", "link_bucket", "unlink_bucket", "remove_object", "remove_bucket",
	"get_metadata_myself", "get_metadata", "list_metadata", "set_metadata", "remove_metadata",
	"get_usage", "trim_usage",
	"create_account", "set_account_quota_info", "modify_account", "get_account", "delete_account",
	"get_ratelimit_info", "put_ratelimit_info",
	"list_realms", "get_realm", "get_period",
}

// capPair is one RGWUserCaps::check_cap an op's check_caps makes.
type capPair struct {
	typ  string
	perm uint32
}

// routeCaps are each route's check_caps (driver/rados/rgw_rest_user.cc,
// driver/rados/rgw_rest_bucket.cc, rgw_rest_metadata.h, rgw_rest_usage.cc,
// rgw_rest_info.cc, rgw_rest_config.h, rgw_rest_account.cc,
// rgw_rest_ratelimit.cc and driver/rados/rgw_rest_realm.cc at v19.2.6 and
// v20.2.4): the op passes when the identity holds any one pair, which only
// get_user_info offers two of
// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/driver/rados/rgw_rest_user.cc#L77-L83 at v19.2.6).
// get_metadata_myself is an RGWOp_Metadata_Get. Squid's account get and
// delete check a cap named "account", which no caps command can grant
// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/rgw_rest_account.cc#L173-L174
// and
// https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/rgw_rest_account.cc#L195-L196 at v19.2.6);
// accountCaps applies that.
var routeCaps = map[string][]capPair{
	"get_info":        {{"info", meta.CapRead}},
	"get_zone_config": {{"zone", meta.CapRead}},

	"get_quota_info":    {{"users", meta.CapRead}},
	"list_user":         {{"users", meta.CapRead}},
	"get_user_info":     {{"user-info-without-keys", meta.CapRead}, {"users", meta.CapRead}},
	"create_subuser":    {{"users", meta.CapWrite}},
	"create_access_key": {{"users", meta.CapWrite}},
	"add_user_caps":     {{"users", meta.CapWrite}},
	"set_quota_info":    {{"users", meta.CapWrite}},
	"create_user":       {{"users", meta.CapWrite}},
	"modify_subuser":    {{"users", meta.CapWrite}},
	"modify_user":       {{"users", meta.CapWrite}},
	"remove_subuser":    {{"users", meta.CapWrite}},
	"remove_access_key": {{"users", meta.CapWrite}},
	"remove_user_caps":  {{"users", meta.CapWrite}},
	"remove_user":       {{"users", meta.CapWrite}},

	"get_policy":         {{"buckets", meta.CapRead}},
	"check_bucket_index": {{"buckets", meta.CapWrite}},
	"get_bucket_info":    {{"buckets", meta.CapRead}},
	"set_bucket_quota":   {{"buckets", meta.CapWrite}},
	"link_bucket":        {{"buckets", meta.CapWrite}},
	"unlink_bucket":      {{"buckets", meta.CapWrite}},
	"remove_object":      {{"buckets", meta.CapWrite}},
	"remove_bucket":      {{"buckets", meta.CapWrite}},

	"get_metadata_myself": {{"metadata", meta.CapRead}},
	"get_metadata":        {{"metadata", meta.CapRead}},
	"list_metadata":       {{"metadata", meta.CapRead}},
	"set_metadata":        {{"metadata", meta.CapWrite}},
	"remove_metadata":     {{"metadata", meta.CapWrite}},

	"get_usage":  {{"usage", meta.CapRead}},
	"trim_usage": {{"usage", meta.CapWrite}},

	"create_account":         {{"accounts", meta.CapWrite}},
	"set_account_quota_info": {{"accounts", meta.CapWrite}},
	"modify_account":         {{"accounts", meta.CapWrite}},
	"get_account":            {{"accounts", meta.CapRead}},
	"delete_account":         {{"accounts", meta.CapWrite}},

	"get_ratelimit_info": {{"ratelimit", meta.CapRead}},
	"put_ratelimit_info": {{"ratelimit", meta.CapWrite}},

	"list_realms": {{"zone", meta.CapRead}},
	"get_realm":   {{"zone", meta.CapRead}},
	"get_period":  {{"zone", meta.CapRead}},
}

// accountCaps is routeCaps for name at rel, with Squid's "account" type for
// the account get and delete.
func accountCaps(name string, rel denc.Release) []capPair {
	caps := routeCaps[name]
	if rel < denc.Tentacle && (name == "get_account" || name == "delete_account") {
		return []capPair{{"account", caps[0].perm}}
	}
	return caps
}

// Dispatch is the op_get, op_put, op_post and op_delete of the admin
// handlers at v19.2.6 and v20.2.4
// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/driver/rados/rgw_rest_user.cc#L1129-L1177,
// https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/driver/rados/rgw_rest_bucket.cc#L393-L427,
// https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/rgw_rest_metadata.cc#L302-L317,
// https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/rgw_rest_usage.cc#L123-L131,
// https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/rgw_rest_info.cc#L46-L49,
// https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/rgw_rest_config.cc#L49-L57,
// https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/driver/rados/rgw_rest_realm.cc#L246-L247
// and
// https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/driver/rados/rgw_rest_realm.cc#L355-L358,
// https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/rgw_rest_ratelimit.cc#L344-L351,
// https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/rgw_rest_account.cc#L223-L241, at v19.2.6's
// lines). A method or sub-resource radosgw has no op for is
// ErrMethodNotAllowed, get_op's null
// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/rgw_process.cc#L325-L329 at v19.2.6).
// So are the ops docs/exclusions.md excludes with multisite: Sync_Bucket
// (PUT bucket?sync), the log API and the period POST. rel gates the one row
// that differs by release: PUT account?quota, which Squid's op_put has no
// branch for and so runs as modify_account (v20.2.4
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_rest_account.cc#L306-L311).
// The op comes from the set of admin sub-resource names the query holds and
// never from their order, which no signature covers: a query naming more
// than one of the names a method's handler tests is ErrInvalidArgument
// here, before authentication, but for the one pair the Admin Ops API
// documents (pick, docs/differences.md).
func Dispatch(method string, q Request, rel denc.Release) (Route, error) {
	name, err := opName(method, q, rel)
	if err != nil {
		return Route{}, err
	}
	if name == "" {
		return Route{}, op.ErrMethodNotAllowed
	}
	r := Route{Name: name}
	if name == "set_metadata" {
		r.Payloads = op.PayloadSigned
	}
	return r, nil
}

// opName is the route method and q select at rel, "" for none, and
// ErrInvalidArgument for a query whose admin sub-resource names select
// more than one op.
func opName(method string, q Request, rel denc.Release) (string, error) {
	subs := q.Args.SubResources()
	switch q.Resource {
	case "info":
		if method == http.MethodGet {
			return "get_info", nil
		}
	case "config":
		if t, _ := q.Args.Get("type"); method == http.MethodGet && t == "zone" {
			return "get_zone_config", nil
		}
	case "user":
		return userOp(method, subs)
	case "bucket":
		return bucketOp(method, subs)
	case "metadata":
		return metadataOp(method, q.Args), nil
	case "usage":
		switch method {
		case http.MethodGet:
			return "get_usage", nil
		case http.MethodDelete:
			return "trim_usage", nil
		}
	case "account":
		return accountOp(method, subs, rel)
	case "ratelimit":
		switch method {
		case http.MethodGet:
			return "get_ratelimit_info", nil
		case http.MethodPost:
			return "put_ratelimit_info", nil
		}
	case "realm":
		return realmOp(method, q.Sub, subs)
	}
	return "", nil
}

func userOp(method string, subs []string) (string, error) {
	switch method {
	case http.MethodGet:
		return pick(subs, map[string]string{"quota": "get_quota_info", "list": "list_user"}, "get_user_info")
	case http.MethodPut:
		return pick(subs, map[string]string{
			"subuser": "create_subuser", "key": "create_access_key", "caps": "add_user_caps", "quota": "set_quota_info",
		}, "create_user")
	case http.MethodPost:
		return pick(subs, map[string]string{"subuser": "modify_subuser"}, "modify_user")
	case http.MethodDelete:
		return pick(subs, map[string]string{
			"subuser": "remove_subuser", "key": "remove_access_key", "caps": "remove_user_caps",
		}, "remove_user")
	}
	return "", nil
}

func bucketOp(method string, subs []string) (string, error) {
	switch method {
	case http.MethodGet:
		return pick(subs, map[string]string{"policy": "get_policy", "index": "check_bucket_index"}, "get_bucket_info")
	case http.MethodPut:
		// RGWOp_Sync_Bucket is excluded with multisite: no route. It still
		// selects, so sync beside quota is a refused pair, not a quota set.
		return pick(subs, map[string]string{"quota": "set_bucket_quota", "sync": ""}, "link_bucket")
	case http.MethodPost:
		return "unlink_bucket", nil
	case http.MethodDelete:
		return pick(subs, map[string]string{"object": "remove_object"}, "remove_bucket")
	}
	return "", nil
}

// metadataOp tests the arguments themselves, args.exists, not the
// sub-resource
// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/rgw_rest_metadata.cc#L302-L309).
func metadataOp(method string, a Args) string {
	switch method {
	case http.MethodGet:
		switch {
		case a.Has("myself"):
			return "get_metadata_myself"
		case a.Has("key"):
			return "get_metadata"
		}
		return "list_metadata"
	case http.MethodPut:
		return "set_metadata"
	case http.MethodDelete:
		return "remove_metadata"
	}
	return ""
}

func accountOp(method string, subs []string, rel denc.Release) (string, error) {
	switch method {
	case http.MethodPost:
		return "create_account", nil
	case http.MethodPut:
		if rel < denc.Tentacle {
			// Squid's op_put tests no sub-resource, so none selects there.
			return "modify_account", nil
		}
		return pick(subs, map[string]string{"quota": "set_account_quota_info"}, "modify_account")
	case http.MethodGet:
		return "get_account", nil
	case http.MethodDelete:
		return "delete_account", nil
	}
	return "", nil
}

// realmOp is RGWHandler_Realm's op_get for the resource's second segment
// sub and, under the period manager RGWRESTMgr_Realm registers,
// RGWHandler_Period's; its POST is excluded with multisite.
func realmOp(method, sub string, subs []string) (string, error) {
	if method != http.MethodGet {
		return "", nil
	}
	if sub == "period" {
		return "get_period", nil
	}
	return pick(subs, map[string]string{"list": "list_realms"}, "get_realm")
}

// keyPair is the one pair of selecting names one documented Admin Ops API
// request carries, in SubResources' order: the key create and remove take a
// subuser argument
// (https://github.com/ceph/ceph/blob/v19.2.7/doc/radosgw/adminops.rst#L1118-L1137
// and
// https://github.com/ceph/ceph/blob/v19.2.7/doc/radosgw/adminops.rst#L1242-L1268 at v19.2.7,
// https://github.com/ceph/ceph/blob/v20.2.4/doc/radosgw/adminops.rst#L1839-L1858
// and
// https://github.com/ceph/ceph/blob/v20.2.4/doc/radosgw/adminops.rst#L1963-L1989 at v20.2.4).
// Only the user PUT and DELETE tables test both names, so only they can
// select both.
var keyPair = []string{"subuser", "key"}

// pick is the op the admin sub-resource names subs select for a method
// whose handler tests the names of ops: def when subs holds none of them,
// and the name's op when it holds exactly one, wherever that name stands in
// the query. keyPair is the key op. Any other pair, or more, is
// ErrInvalidArgument, because radosgw serves whichever of them its query
// names first and SigV4's canonical query does not hold that order
// (docs/differences.md).
func pick(subs []string, ops map[string]string, def string) (string, error) {
	sel := make([]string, 0, len(subs))
	for _, name := range subs {
		if _, ok := ops[name]; ok {
			sel = append(sel, name)
		}
	}
	switch {
	case len(sel) == 0:
		return def, nil
	case len(sel) == 1:
		return ops[sel[0]], nil
	case slices.Equal(sel, keyPair):
		return ops["key"], nil
	}
	return "", fmt.Errorf("%w: a query naming %s selects more than one admin op",
		op.ErrInvalidArgument, strings.Join(sel, " and "))
}
