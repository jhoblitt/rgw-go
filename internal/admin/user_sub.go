package admin

import (
	"context"
	"net/http"

	"github.com/jhoblitt/rgw-go/internal/denc"
	"github.com/jhoblitt/rgw-go/internal/formatter"
	"github.com/jhoblitt/rgw-go/internal/meta"
	"github.com/jhoblitt/rgw-go/internal/op"
)

// newUserSubHandlers are the user routes for keys, subusers, caps and
// quotas.
func newUserSubHandlers() map[string]HandlerFunc {
	return map[string]HandlerFunc{
		"create_access_key": createKey,
		"remove_access_key": removeKey,
		"create_subuser":    createSubuser,
		"modify_subuser":    modifySubuser,
		"remove_subuser":    removeSubuser,
		"add_user_caps":     addCaps,
		"remove_user_caps":  removeCaps,
		"get_quota_info":    getQuotaInfo,
		"set_quota_info":    setQuotaInfo,
	}
}

// uidArg is the uid argument as rgw_user's string constructor parses it.
func uidArg(a Args) meta.UserID {
	uid, _ := a.String("uid", "")
	return meta.ParseUserID(uid)
}

// createKey is RGWOp_Key_Create::execute
// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/driver/rados/rgw_rest_user.cc#L680-L726 at v19.2.6,
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/driver/rados/rgw_rest_user.cc#L690-L736 at v20.2.4):
// generate-key and active default to true, active applies when named, and a
// non-empty key-type other than swift or s3 is undefined. The body is the
// user's Swift keys or S3 keys by the type check_op settled on, secrets
// included, as RGWUserAdminOp_Key::create dumps them whatever the caller's caps
// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/driver/rados/rgw_user.cc#L2608-L2622 at v19.2.6).
func createKey(ctx context.Context, w http.ResponseWriter, r *op.Request, q Request) error {
	a := q.Args
	o := op.NewCreateKey()
	o.UID = uidArg(a)
	o.Key.Subuser, _ = a.String("subuser", "")
	o.Key.AccessKey, _ = a.String("access-key", "")
	o.Key.SecretKey, _ = a.String("secret-key", "")
	if t, _ := a.String("key-type", ""); t != "" {
		o.Key.Type = op.ParseKeyType(t)
	}
	fl := &flags{a: a}
	o.Key.GenerateKey = fl.get("generate-key", true)
	if active, ok := fl.present("active", true); ok {
		o.Key.Active = &active
	}
	// get_bool reads an empty value as true, which would make "active=" a
	// reactivation; rgw-go refuses it with the unparsable values.
	if v, ok := a.Get("active"); ok && v == "" && fl.err == nil {
		fl.err = op.ErrInvalidArgument
	}
	if err := runChecked(ctx, o, r, q.Args, fl.err); err != nil {
		return err
	}
	return WriteBody(w, r, q, func(f formatter.Formatter) {
		switch o.Type {
		case op.KeyTypeSwift:
			dumpSwiftKeys(f, o.Result)
		case op.KeyTypeS3:
			dumpAccessKeys(f, o.Result)
		}
	})
}

// removeKey is RGWOp_Key_Remove::execute
// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/driver/rados/rgw_rest_user.cc#L742-L773 at v19.2.6,
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/driver/rados/rgw_rest_user.cc#L752-L783 at v20.2.4),
// which sends no body.
func removeKey(ctx context.Context, w http.ResponseWriter, r *op.Request, q Request) error {
	a := q.Args
	o := op.NewRemoveKey()
	o.UID = uidArg(a)
	o.Key.Subuser, _ = a.String("subuser", "")
	o.Key.AccessKey, _ = a.String("access-key", "")
	if t, _ := a.String("key-type", ""); t != "" {
		o.Key.Type = op.ParseKeyType(t)
	}
	if err := runChecked(ctx, o, r, q.Args, nil); err != nil {
		return err
	}
	WriteEmpty(w, r, http.StatusOK)
	return nil
}

// subuserKeyType is the key-type argument as the subuser bodies read it:
// Swift unless it is exactly "s3".
func subuserKeyType(a Args) op.KeyType {
	if t, _ := a.String("key-type", ""); t == "s3" {
		return op.KeyTypeS3
	}
	return op.KeyTypeSwift
}

// createSubuser is RGWOp_Subuser_Create::execute
// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/driver/rados/rgw_rest_user.cc#L495-L554 at v19.2.6,
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/driver/rados/rgw_rest_user.cc#L505-L564 at v20.2.4).
// The body is dump_subusers_info's
// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/driver/rados/rgw_user.cc#L2519-L2525).
func createSubuser(ctx context.Context, w http.ResponseWriter, r *op.Request, q Request) error {
	a := q.Args
	o := op.NewCreateSubuser()
	o.UID = uidArg(a)
	o.Subuser, _ = a.String("subuser", "")
	o.Perm, _ = a.String("access", "")
	o.Key.AccessKey, _ = a.String("access-key", "")
	o.Key.SecretKey, _ = a.String("secret-key", "")
	o.Key.Type = subuserKeyType(a)
	fl := &flags{a: a}
	o.Key.GenSecret = fl.get("generate-secret", false)
	o.Key.GenAccess = fl.get("gen-access-key", false)
	if err := runChecked(ctx, o, r, q.Args, fl.err); err != nil {
		return err
	}
	return WriteBody(w, r, q, func(f formatter.Formatter) { dumpSubusers(f, o.Result) })
}

// modifySubuser is RGWOp_Subuser_Modify::execute
// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/driver/rados/rgw_rest_user.cc#L570-L621 at v19.2.6,
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/driver/rados/rgw_rest_user.cc#L580-L631 at v20.2.4),
// which sets the permission it reads whether or not access is named. The
// body is dump_subusers_info's
// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/driver/rados/rgw_user.cc#L2552-L2558).
func modifySubuser(ctx context.Context, w http.ResponseWriter, r *op.Request, q Request) error {
	a := q.Args
	o := op.NewModifySubuser()
	o.UID = uidArg(a)
	o.Subuser, _ = a.String("subuser", "")
	perm, _ := a.String("access", "")
	o.Perm = &perm
	o.Key.SecretKey, _ = a.String("secret-key", "")
	o.Key.Type = subuserKeyType(a)
	fl := &flags{a: a}
	o.Key.GenSecret = fl.get("generate-secret", false)
	if err := runChecked(ctx, o, r, q.Args, fl.err); err != nil {
		return err
	}
	return WriteBody(w, r, q, func(f formatter.Formatter) { dumpSubusers(f, o.Result) })
}

// removeSubuser is RGWOp_Subuser_Remove::execute
// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/driver/rados/rgw_rest_user.cc#L637-L664 at v19.2.6,
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/driver/rados/rgw_rest_user.cc#L647-L674 at v20.2.4),
// which sends no body.
func removeSubuser(ctx context.Context, w http.ResponseWriter, r *op.Request, q Request) error {
	a := q.Args
	o := op.NewRemoveSubuser()
	o.UID = uidArg(a)
	o.Subuser, _ = a.String("subuser", "")
	fl := &flags{a: a}
	o.PurgeKeys = fl.get("purge-keys", true)
	if err := runChecked(ctx, o, r, q.Args, fl.err); err != nil {
		return err
	}
	WriteEmpty(w, r, http.StatusOK)
	return nil
}

// addCaps is RGWOp_Caps_Add::execute
// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/driver/rados/rgw_rest_user.cc#L789-L811 at v19.2.6,
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/driver/rados/rgw_rest_user.cc#L799-L821 at v20.2.4).
// The body is the user's caps, RGWUserCaps::dump
// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/driver/rados/rgw_user.cc#L2675-L2678).
func addCaps(ctx context.Context, w http.ResponseWriter, r *op.Request, q Request) error {
	o := op.NewAddCaps()
	o.UID = uidArg(q.Args)
	o.Caps, _ = q.Args.String("user-caps", "")
	if err := runChecked(ctx, o, r, q.Args, nil); err != nil {
		return err
	}
	return WriteBody(w, r, q, func(f formatter.Formatter) { o.Result.DumpAs(f, "caps") })
}

// removeCaps is RGWOp_Caps_Remove::execute
// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/driver/rados/rgw_rest_user.cc#L827-L849 at v19.2.6,
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/driver/rados/rgw_rest_user.cc#L837-L859 at v20.2.4).
// The body is the user's caps
// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/driver/rados/rgw_user.cc#L2710-L2713).
func removeCaps(ctx context.Context, w http.ResponseWriter, r *op.Request, q Request) error {
	o := op.NewRemoveCaps()
	o.UID = uidArg(q.Args)
	o.Caps, _ = q.Args.String("user-caps", "")
	if err := runChecked(ctx, o, r, q.Args, nil); err != nil {
		return err
	}
	return WriteBody(w, r, q, func(f formatter.Formatter) { o.Result.DumpAs(f, "caps") })
}

// getQuotaInfo is RGWOp_Quota_Info::execute
// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/driver/rados/rgw_rest_user.cc#L886-L941 at v19.2.6,
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/driver/rados/rgw_rest_user.cc#L896-L951 at v20.2.4).
func getQuotaInfo(ctx context.Context, w http.ResponseWriter, r *op.Request, q Request) error {
	o := op.NewGetUserQuota()
	o.UID = uidArg(q.Args)
	o.QuotaType, _ = q.Args.String("quota-type", "")
	if err := runChecked(ctx, o, r, q.Args, nil); err != nil {
		return err
	}
	rel := r.Env.Zone.Release()
	return WriteBody(w, r, q, func(f formatter.Formatter) { dumpQuotaInfo(f, o.Result, o.QuotaType, rel) })
}

// dumpQuotaInfo is RGWOp_Quota_Info::execute's body
// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/driver/rados/rgw_rest_user.cc#L930-L938 at v19.2.6):
// for no quota type, UserQuotas::dump's bucket_quota then user_quota in
// a "quota" section
// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/driver/rados/rgw_rest_user.cc#L861-L864),
// otherwise the one quota under its own name.
func dumpQuotaInfo(f formatter.Formatter, info meta.UserInfo, quotaType string, rel denc.Release) {
	switch quotaType {
	case "":
		f.OpenObjectSection("quota")
		dumpQuota(f, "bucket_quota", info.BucketQuota, rel)
		dumpQuota(f, "user_quota", info.UserQuota, rel)
		f.CloseSection()
	case "user":
		dumpQuota(f, "user_quota", info.UserQuota, rel)
	default:
		dumpQuota(f, "bucket_quota", info.BucketQuota, rel)
	}
}

// dumpQuota is encode_json(name, RGWQuotaInfo).
func dumpQuota(f formatter.Formatter, name string, q meta.Quota, rel denc.Release) {
	f.OpenObjectSection(name)
	q.Dump(f, rel)
	f.CloseSection()
}

// setQuotaInfo is RGWOp_Quota_Set::execute
// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/driver/rados/rgw_rest_user.cc#L1005-L1127 at v19.2.6,
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/driver/rados/rgw_rest_user.cc#L1015-L1137 at v20.2.4),
// which sends no body. radosgw's argument readers are unchecked: stringtoll writes
// nothing for a value it refuses, leaving max-objects and max-size at
// RGWQuotaInfo's -1, no limit, and max-size-kb uninitialized; get_bool leaves
// enabled at the current value (docs/ceph-upstream-bugs.md, "radosgw's quota set
// stores garbage for an unparsable max-size-kb"). rgw-go answers any of them it
// cannot parse with ErrInvalidArgument after the permission check, and stores
// nothing.
func setQuotaInfo(ctx context.Context, w http.ResponseWriter, r *op.Request, q Request) error {
	a := q.Args
	o := op.NewSetUserQuota()
	o.UID = uidArg(a)
	o.QuotaType, _ = a.String("quota-type", "")
	fl := &flags{a: a}
	o.Params.MaxObjects = quotaInt(a, fl, "max-objects")
	o.Params.MaxSize = quotaInt(a, fl, "max-size")
	o.Params.MaxSizeKB = quotaInt(a, fl, "max-size-kb")
	o.Params.Enabled = fl.ptr("enabled")
	if err := runChecked(ctx, o, r, q.Args, fl.err); err != nil {
		return err
	}
	WriteEmpty(w, r, http.StatusOK)
	return nil
}

// quotaInt is RESTArgs::get_int64 as RGWOp_Quota_Set calls it: nil when
// absent; a value stringtoll refuses is recorded in fl, and an empty one,
// which it reads as 0, is refused.
func quotaInt(a Args, fl *flags, name string) *int64 {
	a.refuseEmpty(name)
	v, ok, err := a.Int64(name, 0)
	switch {
	case !ok:
		return nil
	case err != nil:
		if fl.err == nil {
			fl.err = err
		}
		return nil
	}
	return &v
}
