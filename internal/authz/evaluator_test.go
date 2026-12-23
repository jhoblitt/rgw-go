package authz_test

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"net/http"
	"net/url"
	"strings"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jhoblitt/rgw-go/internal/acl"
	"github.com/jhoblitt/rgw-go/internal/authz"
	"github.com/jhoblitt/rgw-go/internal/denc"
	"github.com/jhoblitt/rgw-go/internal/memstore"
	"github.com/jhoblitt/rgw-go/internal/meta"
	"github.com/jhoblitt/rgw-go/internal/op"
	"github.com/jhoblitt/rgw-go/internal/op/opfakes"
	"github.com/jhoblitt/rgw-go/internal/policy"
	"github.com/jhoblitt/rgw-go/internal/tags"
)

// The two accounts of the account specs.
const (
	ownAcct   = "RGW00000000000000001"
	otherAcct = "RGW00000000000000002"
)

// doc is a 2012-10-17 policy of the statements given.
func doc(stmts ...string) string {
	return `{"Version": "2012-10-17", "Statement": [` + strings.Join(stmts, ", ") + `]}`
}

// stmt is one statement; principal is the JSON of its Principal, "" for none,
// and cond the JSON of its Condition, "" for none.
func stmt(effect, principal, action, resource, cond string) string {
	s := `{"Effect": "` + effect + `", "Action": "` + action + `", "Resource": "` + resource + `"`
	if principal != "" {
		s += `, "Principal": ` + principal
	}
	if cond != "" {
		s += `, "Condition": ` + cond
	}
	return s + "}"
}

func awsPrincipal(arn string) string { return `{"AWS": "` + arn + `"}` }

func aclAttr(p acl.Policy) []byte {
	return encoded(func(e *denc.Encoder) { p.Encode(e, denc.Squid) })
}

func pabAttr(b acl.PublicAccessBlock) []byte {
	return encoded(func(e *denc.Encoder) { b.Encode(e, denc.Squid) })
}

func userOwner(tenant, id string) meta.Owner {
	return meta.UserOwner(meta.UserID{Tenant: tenant, ID: id})
}

func ownerACL(o meta.Owner) acl.Policy { return acl.DefaultPolicy(o, o.String()) }

func publicRead(o meta.Owner) acl.Policy {
	owner := acl.Owner{ID: o.String(), DisplayName: o.String()}
	p, err := acl.Canned(owner, owner, "public-read")
	Expect(err).NotTo(HaveOccurred())
	return p
}

func withGrant(p acl.Policy, g acl.Grant) acl.Policy {
	p.ACL.AddGrant(g)
	return p
}

// swiftReadACL is the bucket ACL radosgw's Swift API stores for o's
// container when X-Container-Read names one referer spec, such as the
// .r:* that opens it to everyone: the default policy with a referer grant of
// READ_OBJS (rgw::swift::create_container_policy,
// https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_acl_swift.cc#L172-L208 at v19.2.7 and v20.2.4).
// add_grant registers the wildcard's flags for AllUsers too.
func swiftReadACL(o meta.Owner, spec string) acl.Policy {
	return withGrant(ownerACL(o), acl.Grant{Type: acl.GranteeReferer, URLSpec: spec, Permission: acl.PermReadObjs})
}

// The user.rgw.acl and user.rgw.public-access attrs, base64, that radosgw
// stored at v19.2.7 and at v20.2.4 on alice's bucket after a Swift POST of
// X-Container-Read: .r:* and an S3 PutPublicAccessBlock setting all four
// settings; the two releases stored the same bytes.
const (
	swiftPublicACLStored = "AgLPAAAAAwISAAAABQAAAGFsaWNlBQAAAGFsaWNlBAOxAAAAAQEAAAAFAAAAYWxpY2UPAAAA" +
		"AgAAAAAAAAAFAy0AAAACAgQAAAAEAAAAAAAAAAAAAAAAAAAAAgIEAAAAEAAAAAAAAAAAAAAA" +
		"AQAAACoFAAAAYWxpY2UFAzYAAAACAgQAAAAAAAAABQAAAGFsaWNlAAAAAAAAAAACAgQAAAAP" +
		"AAAABQAAAGFsaWNlAAAAAAAAAAABAAAAAQAAABAAAAABAAAAAQEJAAAAAQAAACoQAAAA"
	allBlocksStored = "AQEEAAAAAQEBAQ=="
)

// The public-access blocks the Swift specs store: IgnorePublicAcls alone,
// and all four settings.
var (
	ignoreBlock = acl.PublicAccessBlock{IgnorePublicACLs: true}
	allBlocks   = acl.PublicAccessBlock{
		BlockPublicACLs: true, IgnorePublicACLs: true, BlockPublicPolicy: true, RestrictPublicBuckets: true,
	}
)

func userGrant(id string, perm acl.Permission) acl.Grant {
	return acl.Grant{Type: acl.GranteeCanonUser, ID: id, Name: id, Permission: perm}
}

func userIdentity(tenant, id string) op.Identity {
	u := meta.NewUserInfo()
	u.UserID = meta.UserID{Tenant: tenant, ID: id}
	u.DisplayName = id
	u.Type = meta.IdentityRGW
	return op.Identity{User: &u, Owner: meta.UserOwner(u.UserID), Tenant: tenant, OpMask: op.OpTypeAll, AccessKey: id}
}

func accountIdentity(acct, id string, typ meta.IdentityType) op.Identity {
	i := userIdentity("", id)
	i.User.AccountID = acct
	i.User.Type = typ
	i.Account = &meta.AccountInfo{ID: acct, Name: "acct-" + acct[len(acct)-1:]}
	i.Owner = meta.AccountOwner(acct)
	return i
}

func adminOf(i op.Identity) op.Identity {
	i.Admin = true
	return i
}

func withUserPolicy(i op.Identity, text string) op.Identity {
	i.Attrs = map[string][]byte{attrUserPolicy: encodeUserPolicies(map[string]string{"p": text})}
	return i
}

func evalConfig(r denc.Release) authz.Config {
	return authz.Config{
		Release: r, EnforceSwiftACLs: true, RejectInvalidPrincipals: true,
		RemoteAddrParam: "REMOTE_ADDR", ACLGrantsMaxNum: 100,
	}
}

// fixture is buckets and objects, and an evaluator for their release.
type fixture struct {
	ctx context.Context
	// store holds the buckets and objects; it is nil where loaded does.
	store  *memstore.Store
	loaded map[string]*loadedBucket // by "tenant:name"
	env    *op.Env
	eval   *authz.Evaluator
}

// loadedBucket is a bucket's record and the attrs of its objects, by key:
// what the requests of a fixture without a store carry.
type loadedBucket struct {
	rec     op.BucketRecord
	objects map[string]map[string][]byte
}

// newFixture is the fixture in a store, for a spec whose op or check reads
// one.
func newFixture(r denc.Release) *fixture {
	store := memstore.New(memstore.Config{Release: r})
	f := &fixture{store: store, env: &op.Env{Zone: store, Buckets: store, Objects: store}}
	f.seed(r)
	return f
}

// newLoadedFixture is the fixture without a store: its requests carry the
// records the evaluator judges, and env's stores are nil. The evaluator reads
// only the object store, for an object's tags, and takes a nil one for a
// failed read, which it reports only when the policy needs the tags.
func newLoadedFixture(r denc.Release) *fixture {
	f := &fixture{loaded: map[string]*loadedBucket{}, env: &op.Env{}}
	f.seed(r)
	return f
}

func (f *fixture) seed(r denc.Release) {
	f.ctx = context.Background()
	f.eval = authz.New(evalConfig(r))
	f.env.Authz = f.eval
	alice := userOwner("", "alice")
	f.bucket("pub", alice, aclAttr(publicRead(alice)))
	f.object("pub", "x", aclAttr(publicRead(alice)), nil)
	f.bucket("priv", alice, aclAttr(ownerACL(alice)))
	f.object("priv", "o", aclAttr(ownerACL(alice)), nil)
	f.object("priv", "shared", aclAttr(withGrant(ownerACL(alice), userGrant("bob", acl.PermRead))), nil)
	f.object("priv", "tagged", aclAttr(ownerACL(alice)), encodeTags("env", "prod"))
	f.object("priv", "acctshared", aclAttr(withGrant(ownerACL(alice), userGrant(ownAcct, acl.PermRead))), nil)
	f.bucket("payer", alice, aclAttr(publicRead(alice)))
	f.object("payer", "o", aclAttr(publicRead(alice)), nil)
	f.update("", "payer", func(i *meta.BucketInfo) { i.RequesterPays = true })
	f.bucket("susp", alice, aclAttr(ownerACL(alice)))
	f.object("susp", "o", aclAttr(ownerACL(alice)), nil)
	f.update("", "susp", func(i *meta.BucketInfo) { i.Flags |= meta.BucketSuspended })
	f.bucket("blocked", alice, aclAttr(publicRead(alice)))
	f.setAttr("", "blocked", attrPublicAccess, pabAttr(acl.PublicAccessBlock{IgnorePublicACLs: true}))
	f.bucket("polbkt", alice, aclAttr(ownerACL(alice)))
	f.object("polbkt", "o", aclAttr(ownerACL(alice)), nil)
	f.object("polbkt", "secret1", aclAttr(ownerACL(alice)), nil)
	f.bucket("bobbkt", userOwner("", "bob"), aclAttr(ownerACL(userOwner("", "bob"))))
	acct := meta.AccountOwner(ownAcct)
	f.bucket("acctbkt", acct, aclAttr(ownerACL(acct)))
	f.object("acctbkt", "o", aclAttr(ownerACL(acct)), nil)
	carol := userOwner("t2", "carol")
	f.tenantBucket("t2", "cb", carol, aclAttr(ownerACL(carol)))
	f.tenantObject("t2", "cb", "o", aclAttr(withGrant(ownerACL(carol), userGrant("bob", acl.PermRead))), nil)
}

func (f *fixture) bucket(name string, owner meta.Owner, aclBytes []byte) {
	f.tenantBucket("", name, owner, aclBytes)
}

func (f *fixture) tenantBucket(tenant, name string, owner meta.Owner, aclBytes []byte) {
	GinkgoHelper()
	attrs := map[string][]byte{}
	if aclBytes != nil {
		attrs[meta.AttrACL] = aclBytes
	}
	if f.store == nil {
		b := &loadedBucket{rec: op.BucketRecord{Info: meta.NewBucketInfo(), Attrs: attrs}, objects: map[string]map[string][]byte{}}
		b.rec.Info.Bucket, b.rec.Info.Owner = meta.BucketID{Tenant: tenant, Name: name}, owner
		f.loaded[tenant+":"+name] = b
		return
	}
	_, err := f.store.CreateBucket(f.ctx, op.CreateBucketParams{Tenant: tenant, Name: name, Owner: owner, Attrs: attrs})
	Expect(err).NotTo(HaveOccurred())
}

func (f *fixture) object(bucket, key string, aclBytes, tagBytes []byte) {
	f.tenantObject("", bucket, key, aclBytes, tagBytes)
}

func (f *fixture) tenantObject(tenant, bucket, key string, aclBytes, tagBytes []byte) {
	GinkgoHelper()
	attrs := map[string][]byte{}
	if aclBytes != nil {
		attrs[meta.AttrACL] = aclBytes
	}
	if tagBytes != nil {
		attrs[tags.Attr] = tagBytes
	}
	if f.store == nil {
		f.loaded[tenant+":"+bucket].objects[key] = attrs
		return
	}
	_, err := f.store.PutObject(f.ctx, f.record(tenant, bucket), meta.ObjKey{Name: key}, strings.NewReader("x"), op.PutParams{Attrs: attrs, Size: 1})
	Expect(err).NotTo(HaveOccurred())
}

func (f *fixture) setAttr(tenant, bucket, name string, value []byte) {
	GinkgoHelper()
	if f.store == nil {
		f.loaded[tenant+":"+bucket].rec.Attrs[name] = value
		return
	}
	Expect(f.store.PutBucketAttrs(f.ctx, f.record(tenant, bucket), map[string][]byte{name: value}, nil)).To(Succeed())
}

func (f *fixture) setPolicy(bucket, text string) {
	f.setAttr("", bucket, attrIAMPolicy, []byte(text))
}

func (f *fixture) update(tenant, bucket string, change func(*meta.BucketInfo)) {
	GinkgoHelper()
	if f.store == nil {
		change(&f.loaded[tenant+":"+bucket].rec.Info)
		return
	}
	rec := f.record(tenant, bucket)
	change(&rec.Info)
	Expect(f.store.PutBucketInfo(f.ctx, rec)).To(Succeed())
}

// lookup returns a copy of the bucket's record, or nil when there is none.
func (f *fixture) lookup(tenant, bucket string) *op.BucketRecord {
	if f.store == nil {
		b, ok := f.loaded[tenant+":"+bucket]
		if !ok {
			return nil
		}
		rec := b.rec
		rec.Attrs = maps.Clone(rec.Attrs)
		return &rec
	}
	rec, err := f.store.GetBucket(f.ctx, tenant, bucket)
	if err != nil {
		return nil
	}
	return rec
}

func (f *fixture) record(tenant, bucket string) *op.BucketRecord {
	GinkgoHelper()
	rec := f.lookup(tenant, bucket)
	Expect(rec).NotTo(BeNil(), "bucket %s:%s", tenant, bucket)
	return rec
}

func (f *fixture) state(rec *op.BucketRecord, key string) *op.ObjectState {
	GinkgoHelper()
	if f.store == nil {
		attrs, ok := f.loaded[rec.Info.Bucket.Tenant+":"+rec.Info.Bucket.Name].objects[key]
		return &op.ObjectState{Bucket: rec, Key: meta.ObjKey{Name: key}, Exists: ok, Attrs: maps.Clone(attrs)}
	}
	st, err := f.store.StatObject(f.ctx, rec, meta.ObjKey{Name: key})
	Expect(err).NotTo(HaveOccurred())
	return st
}

// req is a GET from id at 10.9.9.9 for bucket, "tenant:name" naming a tenant,
// and key, loaded as an op's Init loads them: the bucket, when it exists,
// and the object's head, when a key is named. hdr is header name, value
// pairs, added in order.
func (f *fixture) req(id op.Identity, bucket, key string, hdr ...string) *op.Request {
	GinkgoHelper()
	tenant, name, ok := strings.Cut(bucket, ":")
	if !ok {
		tenant, name = id.Tenant, bucket
	}
	h := http.Header{}
	for i := 0; i+1 < len(hdr); i += 2 {
		h.Add(hdr[i], hdr[i+1])
	}
	r := &op.Request{
		Method: http.MethodGet, Header: h, Query: url.Values{},
		RemoteAddr: "10.9.9.9:1", Tenant: tenant, Bucket: name,
		Object: meta.ObjKey{Name: key}, Identity: id, Env: f.env,
	}
	if name == "" {
		return r
	}
	r.BucketRec = f.lookup(tenant, name)
	if r.BucketRec != nil && key != "" {
		r.ObjState = f.state(r.BucketRec, key)
	}
	return r
}

func (f *fixture) getObject(id op.Identity, bucket, key string, hdr ...string) error {
	return f.eval.VerifyObject(f.ctx, f.req(id, bucket, key, hdr...), policy.S3GetObject, acl.PermRead)
}

func (f *fixture) list(id op.Identity, bucket string, hdr ...string) error {
	return f.eval.VerifyBucket(f.ctx, f.req(id, bucket, "", hdr...), policy.S3ListBucket, acl.PermRead)
}

func (f *fixture) putObject(id op.Identity, bucket, key string, hdr ...string) error {
	r := f.req(id, bucket, key, hdr...)
	r.Method = http.MethodPut
	return f.eval.VerifyBucket(f.ctx, r, policy.S3PutObject, acl.PermWrite)
}

var (
	alice = func() op.Identity { return userIdentity("", "alice") }
	bob   = func() op.Identity { return userIdentity("", "bob") }
	carol = func() op.Identity { return userIdentity("t2", "carol") }
	anon  = op.Anonymous
)

// The policies several specs give.
var (
	allowBob = stmt("Allow", awsPrincipal("arn:aws:iam:::user/bob"), "s3:GetObject", "arn:aws:s3:::polbkt/*", "")
	denyPriv = doc(stmt("Deny", "", "s3:GetObject", "arn:aws:s3:::priv/*", ""))
	allowGet = doc(stmt("Allow", "", "s3:GetObject", "*", ""))
)

// blockCheckOp is one of the public access block's checks: Put and Delete
// as s3:PutBucketPublicAccessBlock with WRITE_ACP, Get as
// s3:GetBucketPublicAccessBlock with READ_ACP, the permissions op_to_perm
// gives them
// (https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_iam_policy.h#L288-L311 at v19.2.7,
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_iam_policy.h#L304-L328 at v20.2.4).
type blockCheckOp struct {
	name string
	a    policy.Action
	perm acl.Permission
}

var blockCheckOps = []blockCheckOp{
	{"put", policy.S3PutBucketPublicAccessBlock, acl.PermWriteACP},
	{"get", policy.S3GetBucketPublicAccessBlock, acl.PermReadACP},
}

func groupGrant(g uint32, perm acl.Permission) acl.Grant {
	return acl.Grant{Type: acl.GranteeGroup, Group: g, Permission: perm}
}

// blockGrantees are the buckets alice owns, each granting both block
// permissions to one grantee kind, which VerifyBucket's ACL fallback honors.
var blockGrantees = []struct {
	name   string
	bucket string
	id     func() op.Identity
	grants []acl.Grant
}{
	{
		"a named user's WRITE_ACP and READ_ACP", "gacp", bob,
		[]acl.Grant{userGrant("bob", acl.PermWriteACP), userGrant("bob", acl.PermReadACP)},
	},
	{"a named user's FULL_CONTROL", "gfull", bob, []acl.Grant{userGrant("bob", acl.PermFullControl)}},
	{
		"AllUsers' WRITE_ACP and READ_ACP, to the anonymous user", "gall", anon,
		[]acl.Grant{groupGrant(acl.GroupAllUsers, acl.PermWriteACP), groupGrant(acl.GroupAllUsers, acl.PermReadACP)},
	},
	{
		"AllUsers' WRITE_ACP and READ_ACP, to an authenticated stranger", "gall", bob,
		[]acl.Grant{groupGrant(acl.GroupAllUsers, acl.PermWriteACP), groupGrant(acl.GroupAllUsers, acl.PermReadACP)},
	},
	{
		"AuthenticatedUsers' WRITE_ACP and READ_ACP", "gauth", bob,
		[]acl.Grant{groupGrant(acl.GroupAuthenticatedUsers, acl.PermWriteACP), groupGrant(acl.GroupAuthenticatedUsers, acl.PermReadACP)},
	},
	// Swift's X-Container-Write and X-Container-Read naming anonymous store
	// a grant of WRITE_OBJS and READ_OBJS to that user
	// (https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_acl_swift.cc#L183-L206 at v19.2.7 and v20.2.4),
	// which verify_permission counts as WRITE and WRITE_ACP, and READ and
	// READ_ACP
	// (https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_acl.cc#L216-L221 at v19.2.7 and v20.2.4).
	{
		"a Swift container's write and read lists naming anonymous", "gswift", anon,
		[]acl.Grant{userGrant("anonymous", acl.PermWriteObjs), userGrant("anonymous", acl.PermReadObjs)},
	},
	{
		"a Swift container's write and read lists naming bob", "gswiftbob", bob,
		[]acl.Grant{userGrant("bob", acl.PermWriteObjs), userGrant("bob", acl.PermReadObjs)},
	},
}

var _ = Describe("Evaluator", func() {
	var f *fixture

	BeforeEach(func() {
		f = newLoadedFixture(denc.Squid)
	})

	Describe("ACLs alone", func() {
		It("decides by the object and bucket ACLs", func() {
			Expect(f.getObject(alice(), "priv", "o")).To(Succeed(), "the owner reads her object")
			Expect(f.getObject(bob(), "priv", "o")).To(MatchError(op.ErrAccessDenied), "bob reads alice's private object")
			Expect(f.list(anon(), "pub")).To(Succeed(), "AllUsers READ lists the bucket")
			Expect(f.putObject(anon(), "pub", "x")).To(MatchError(op.ErrAccessDenied), "AllUsers has no WRITE")
			Expect(f.getObject(bob(), "priv", "shared")).To(Succeed(), "the object ACL grants bob READ")

			r := f.req(bob(), "priv", "shared")
			r.Method = http.MethodPut
			Expect(f.eval.VerifyObject(f.ctx, r, policy.S3PutObjectAcl, acl.PermWriteACP)).
				To(MatchError(op.ErrAccessDenied), "bob holds no WRITE_ACP")
			Expect(f.eval.VerifyObject(f.ctx, f.req(alice(), "priv", "o"), policy.S3GetObjectAcl, acl.PermReadACP)).
				To(Succeed(), "the owner holds READ_ACP")
		})

		It("ignores public grants under a stored IgnorePublicAcls", func() {
			Expect(f.list(anon(), "blocked")).To(MatchError(op.ErrAccessDenied), "anonymous")
			Expect(f.list(alice(), "blocked")).To(Succeed(), "the owner")
		})

		It("matches a referer grant against the last Referer header, as beast keeps it", func() {
			p := withGrant(ownerACL(userOwner("", "alice")),
				acl.Grant{Type: acl.GranteeReferer, URLSpec: ".example.com", Permission: acl.PermRead})
			f.bucket("ref", userOwner("", "alice"), aclAttr(p))
			Expect(f.list(anon(), "ref", "Referer", "http://www.example.com/")).To(Succeed(), "one matching referer")
			Expect(f.list(anon(), "ref", "Referer", "http://www.example.com/", "Referer", "http://evil.org/")).
				To(MatchError(op.ErrAccessDenied), "the first matches, the last does not")
			Expect(f.list(anon(), "ref", "Referer", "http://evil.org/", "Referer", "http://www.example.com/")).
				To(Succeed(), "the last matches")
		})
	})

	Describe("a subuser", func() {
		var ro op.Identity

		BeforeEach(func() {
			ro = alice()
			ro.SubUser = "ro"
			ro.User.SubUsers = map[string]meta.SubUser{"ro": {Name: "ro", Perm: uint32(acl.PermRead)}}
		})

		It("is held to its permission mask in the ACL fallback", func() {
			Expect(f.getObject(ro, "priv", "o")).To(Succeed(), "READ within the mask")
			Expect(f.putObject(ro, "priv", "x")).To(MatchError(op.ErrAccessDenied),
				"WRITE outside the mask, though the ACL grants alice FULL_CONTROL")
		})

		It("lists its buckets: S3 has no user ACL, so the mask is never checked", func() {
			Expect(f.eval.VerifyUser(f.ctx, f.req(ro, "", ""), policy.S3ListAllMyBuckets)).To(Succeed())
		})
	})

	Describe("a bucket policy", func() {
		It("grants what the ACL does not", func() {
			f.setPolicy("polbkt", doc(allowBob))
			Expect(f.getObject(bob(), "polbkt", "o")).To(Succeed(), "bob reads")
			Expect(f.list(bob(), "polbkt")).To(MatchError(op.ErrAccessDenied), "bob lists: neither grants")
			Expect(f.getObject(carol(), "polbkt", "o")).To(MatchError(op.ErrAccessDenied), "carol is not bob")
		})

		It("denies over the owner's FULL_CONTROL", func() {
			f.setPolicy("polbkt", doc(allowBob,
				stmt("Deny", `"*"`, "s3:GetObject", "arn:aws:s3:::polbkt/secret*", "")))
			Expect(f.getObject(alice(), "polbkt", "secret1")).To(MatchError(op.ErrAccessDenied), "alice reads")
			Expect(f.putObject(alice(), "polbkt", "secret1")).To(Succeed(), "alice writes")
			Expect(f.getObject(bob(), "polbkt", "secret1")).To(MatchError(op.ErrAccessDenied), "bob reads")
		})

		It("evaluates conditions on the request", func() {
			f.setPolicy("polbkt", doc(stmt("Allow", `"*"`, "s3:GetObject", "arn:aws:s3:::polbkt/*",
				`{"IpAddress": {"aws:SourceIp": "10.0.0.0/8"}}`)))
			r := f.req(anon(), "polbkt", "o")
			r.RemoteAddr = "10.1.1.1:1"
			Expect(f.eval.VerifyObject(f.ctx, r, policy.S3GetObject, acl.PermRead)).To(Succeed(), "from 10.1.1.1")
			r.RemoteAddr = "192.168.1.1:1"
			Expect(f.eval.VerifyObject(f.ctx, r, policy.S3GetObject, acl.PermRead)).
				To(MatchError(op.ErrAccessDenied), "from 192.168.1.1")
		})
	})

	Describe("stored identity policies", func() {
		It("deny over the object ACL and a bucket policy", func() {
			f.setPolicy("priv", doc(stmt("Allow", awsPrincipal("arn:aws:iam:::user/bob"), "s3:GetObject", "arn:aws:s3:::priv/*", "")))
			Expect(f.getObject(withUserPolicy(bob(), denyPriv), "priv", "shared")).To(MatchError(op.ErrAccessDenied))
			Expect(f.getObject(withUserPolicy(alice(), denyPriv), "priv", "o")).
				To(MatchError(op.ErrAccessDenied), "the owner, under her own Deny")
		})

		It("allow a user outside any account without the ACL", func() {
			allowList := doc(stmt("Allow", "", "s3:ListBucket", "arn:aws:s3:::priv", ""))
			Expect(f.list(withUserPolicy(bob(), allowList), "priv")).To(Succeed())
		})

		It("include the managed policies the user attaches", func() {
			ro := bob()
			ro.Attrs = map[string][]byte{attrManagedPolicy: encodeManagedPolicies(s3ReadOnlyARN)}
			Expect(f.getObject(ro, "priv", "o")).To(Succeed(), "read-only access reads")
			Expect(f.putObject(ro, "priv", "x")).To(MatchError(op.ErrAccessDenied), "and falls back to the ACL to write")
		})

		It("refuse every request, before the op mask, when they do not decode", func() {
			bad := bob()
			bad.Attrs = map[string][]byte{attrUserPolicy: []byte("garbage")}
			for _, err := range []error{
				f.eval.VerifyUser(f.ctx, f.req(bad, "", ""), policy.S3ListAllMyBuckets),
				f.list(bad, "pub"),
				f.getObject(bad, "pub", "x"),
				f.eval.VerifyBucketIn(f.ctx, f.req(bad, "bobbkt", "c"), policy.S3GetObject, acl.PermRead,
					f.record("", "pub"), meta.ObjKey{Name: "x"}),
				f.eval.VerifyObjectIn(f.ctx, f.req(bad, "bobbkt", "c"), policy.S3GetObject, acl.PermRead,
					f.record("", "pub"), f.state(f.record("", "pub"), "x")),
			} {
				Expect(err).To(MatchError(op.ErrAccessDenied))
				Expect(op.IsBeforeVerify(err)).To(BeTrue(), "marked: %v", err)
			}
		})
	})

	Describe("account users", func() {
		It("need an identity-policy Allow and the resource's grant across accounts", func() {
			acct := accountIdentity(ownAcct, "acct", meta.IdentityRGW)
			Expect(f.getObject(acct, "priv", "acctshared")).To(MatchError(op.ErrAccessDenied), "no identity policy")
			Expect(f.getObject(withUserPolicy(acct, allowGet), "priv", "acctshared")).
				To(Succeed(), "identity Allow and an ACL grant to the account")
			Expect(f.getObject(withUserPolicy(acct, allowGet), "priv", "o")).
				To(MatchError(op.ErrAccessDenied), "identity Allow, no grant from the resource")
		})

		It("are allowed within their account only by a policy, or as the account root", func() {
			Expect(f.getObject(accountIdentity(ownAcct, "root", meta.IdentityRoot), "acctbkt", "o")).To(Succeed(), "the root")
			Expect(f.getObject(accountIdentity(ownAcct, "acct", meta.IdentityRGW), "acctbkt", "o")).
				To(MatchError(op.ErrAccessDenied), "a user: the ACL is not consulted")
		})

		It("are refused, before the op mask, when their account is not loaded", func() {
			acct := withUserPolicy(accountIdentity(ownAcct, "acct", meta.IdentityRGW), allowGet)
			acct.Account = nil
			for _, err := range []error{
				f.getObject(acct, "priv", "acctshared"),
				f.eval.VerifyUser(f.ctx, f.req(acct, "", ""), policy.S3ListAllMyBuckets),
			} {
				Expect(err).To(MatchError(op.ErrAccessDenied))
				Expect(op.IsBeforeVerify(err)).To(BeTrue(), "marked: %v", err)
			}
		})

		It("must be allowed ListAllMyBuckets by a policy", func() {
			acct := accountIdentity(ownAcct, "acct", meta.IdentityRGW)
			Expect(f.eval.VerifyUser(f.ctx, f.req(acct, "", ""), policy.S3ListAllMyBuckets)).
				To(MatchError(op.ErrAccessDenied), "no policy")
			acct = withUserPolicy(acct, doc(stmt("Allow", "", "s3:ListAllMyBuckets", "*", "")))
			Expect(f.eval.VerifyUser(f.ctx, f.req(acct, "", ""), policy.S3ListAllMyBuckets)).To(Succeed(), "allowed")
		})

		// Amazon S3's CreateBucket reference, retrieved 2026-10-21: "if you set
		// x-amz-bucket-object-lock-enabled to true, the
		// s3:PutBucketObjectLockConfiguration and s3:PutBucketVersioning
		// permissions are required".
		DescribeTable("must be allowed each action S3 authorizes beside s3:CreateBucket on the new bucket's ARN",
			func(a policy.Action) {
				create := func(id op.Identity) *op.Request {
					r := f.req(id, "newbkt", "")
					r.Method = http.MethodPut
					return r
				}
				acct := accountIdentity(ownAcct, "acct", meta.IdentityRGW)
				Expect(f.eval.VerifyUser(f.ctx, create(acct), a)).To(MatchError(op.ErrAccessDenied), "no policy")
				other := withUserPolicy(acct, doc(stmt("Allow", "", a.String(), "arn:aws:s3:::otherbkt", "")))
				Expect(f.eval.VerifyUser(f.ctx, create(other), a)).To(MatchError(op.ErrAccessDenied), "allowed on another bucket")
				mine := withUserPolicy(acct, doc(stmt("Allow", "", a.String(), "arn:aws:s3:::newbkt", "")))
				Expect(f.eval.VerifyUser(f.ctx, create(mine), a)).To(Succeed(), "allowed on the new bucket")
			},
			Entry("s3:PutBucketObjectLockConfiguration", policy.S3PutBucketObjectLockConfiguration),
			Entry("s3:PutBucketVersioning", policy.S3PutBucketVersioning),
			Entry("s3:PutBucketAcl, for an ACL other than private", policy.S3PutBucketAcl),
			// "If your CreateBucket request includes the
			// x-amz-object-ownership header, then the
			// s3:PutBucketOwnershipControls permission is required."
			Entry("s3:PutBucketOwnershipControls, for x-amz-object-ownership", policy.S3PutBucketOwnershipControls),
		)
	})

	Describe("tenants", func() {
		It("create buckets in the identity's own tenant only", func() {
			r := f.req(carol(), "t2:cb2", "")
			r.Method = http.MethodPut
			Expect(f.eval.VerifyUser(f.ctx, r, policy.S3CreateBucket)).To(Succeed(), "carol in t2")
			r = f.req(alice(), "t2:ab", "")
			r.Method = http.MethodPut
			Expect(f.eval.VerifyUser(f.ctx, r, policy.S3CreateBucket)).To(MatchError(op.ErrAccessDenied), "alice in t2")
		})

		It("bind a bucket policy's resources and principals as radosgw parses them", func() {
			f.setAttr("t2", "cb", attrIAMPolicy, []byte(doc(stmt("Allow", awsPrincipal("arn:aws:iam:::user/bob"),
				"s3:ListBucket", "arn:aws:s3:::cb", ""))))
			Expect(f.list(bob(), "t2:cb")).To(Succeed(), "bob of the default tenant, the resource bound to t2")
			f.setAttr("t2", "cb", attrIAMPolicy, []byte(doc(stmt("Allow", awsPrincipal("arn:aws:iam::t2:user/bob"),
				"s3:ListBucket", "arn:aws:s3:::cb", ""))))
			Expect(f.list(bob(), "t2:cb")).To(MatchError(op.ErrAccessDenied), "t2's bob is another user")
		})
	})

	Describe("a missing object", func() {
		It("is NoSuchKey only to a requester who may list the bucket, before the op mask", func() {
			for _, c := range []struct {
				name string
				id   op.Identity
				b    string
				want error
			}{
				{"bob, who may not list", bob(), "priv", op.ErrAccessDenied},
				{"the owner", alice(), "priv", op.ErrNoSuchKey},
				{"anonymous on a public bucket", anon(), "pub", op.ErrNoSuchKey},
				{"an admin", adminOf(bob()), "priv", op.ErrNoSuchKey},
			} {
				err := f.getObject(c.id, c.b, "nope")
				Expect(err).To(MatchError(c.want), c.name)
				Expect(op.IsBeforeVerify(err)).To(BeTrue(), "%s: marked", c.name)
			}
		})

		It("evaluates ListBucket with the key as s3:prefix", func() {
			f.setPolicy("priv", doc(stmt("Allow", awsPrincipal("arn:aws:iam:::user/bob"), "s3:ListBucket",
				"arn:aws:s3:::priv", `{"StringLike": {"s3:prefix": "public/*"}}`)))
			Expect(f.getObject(bob(), "priv", "public/x")).To(MatchError(op.ErrNoSuchKey), "under public/")
			Expect(f.getObject(bob(), "priv", "private/x")).To(MatchError(op.ErrAccessDenied), "under private/")
		})

		It("evaluates without the listing's keys", func() {
			f.setPolicy("priv", doc(stmt("Allow", awsPrincipal("arn:aws:iam:::user/bob"), "s3:ListBucket",
				"arn:aws:s3:::priv", `{"NumericLessThanEquals": {"s3:max-keys": "1000"}}`)))
			Expect(f.list(bob(), "priv")).To(Succeed(), "a listing carries s3:max-keys")
			Expect(f.getObject(bob(), "priv", "nope")).To(MatchError(op.ErrAccessDenied), "the missing-object check does not")
		})
	})

	Describe("a delete marker's version", func() {
		// marker is VerifyMarkerIn of s3:GetObjectVersion on bucket's k at
		// version m1, which has no head.
		marker := func(id op.Identity, bucket string) error {
			GinkgoHelper()
			r := f.req(id, bucket, "")
			r.Object = meta.ObjKey{Name: "k", Instance: "m1"}
			return f.eval.VerifyMarkerIn(f.ctx, r, policy.S3GetObjectVersion, acl.PermRead, r.BucketRec, r.Object)
		}
		It("passes the bucket's owner and an admin where no policy decides, and no one else", func() {
			Expect(marker(alice(), "priv")).To(Succeed())
			Expect(marker(adminOf(bob()), "priv")).To(Succeed())
			Expect(marker(bob(), "priv")).To(MatchError(op.ErrAccessDenied))
			Expect(marker(anon(), "priv")).To(MatchError(op.ErrAccessDenied))
		})
		It("consults no ACL, the bucket's public-read grant included, as a marker has none", func() {
			Expect(marker(anon(), "pub")).To(MatchError(op.ErrAccessDenied))
			Expect(marker(bob(), "pub")).To(MatchError(op.ErrAccessDenied))
		})
		It("decides by the bucket's policy on the version's object ARN", func() {
			f.setPolicy("priv", doc(stmt("Allow", awsPrincipal("arn:aws:iam:::user/bob"), "s3:GetObjectVersion", "arn:aws:s3:::priv/k", "")))
			Expect(marker(bob(), "priv")).To(Succeed())
			f.setPolicy("priv", doc(stmt("Allow", awsPrincipal("arn:aws:iam:::user/bob"), "s3:GetObjectVersion", "arn:aws:s3:::priv/other", "")))
			Expect(marker(bob(), "priv")).To(MatchError(op.ErrAccessDenied))
			f.setPolicy("priv", doc(stmt("Deny", awsPrincipal("arn:aws:iam:::user/alice"), "s3:GetObjectVersion", "arn:aws:s3:::priv/*", "")))
			Expect(marker(alice(), "priv")).To(MatchError(op.ErrAccessDenied), "a Deny refuses the owner")
			Expect(marker(adminOf(alice()), "priv")).To(Succeed(), "and not an admin, as op.Run overrides a policy's refusal for one")
		})
		It("decides by the identity's policies", func() {
			Expect(marker(withUserPolicy(bob(), doc(stmt("Allow", "", "s3:GetObjectVersion", "*", ""))), "priv")).To(Succeed())
			Expect(marker(withUserPolicy(alice(), doc(stmt("Deny", "", "s3:GetObjectVersion", "*", ""))), "priv")).To(MatchError(op.ErrAccessDenied))
		})
		It("refuses all but the owner a public policy's Allow under RestrictPublicBuckets", func() {
			f.setPolicy("polbkt", doc(stmt("Allow", `"*"`, "s3:GetObjectVersion", "arn:aws:s3:::polbkt/*", "")))
			Expect(marker(bob(), "polbkt")).To(Succeed(), "bob, without the block")
			f.setAttr("", "polbkt", attrPublicAccess, pabAttr(acl.PublicAccessBlock{RestrictPublicBuckets: true}))
			Expect(marker(bob(), "polbkt")).To(MatchError(op.ErrAccessDenied), "bob")
			Expect(marker(anon(), "polbkt")).To(MatchError(op.ErrAccessDenied), "anonymous")
			Expect(marker(alice(), "polbkt")).To(Succeed(), "the owner")
		})
		It("makes the prelude's refusals: a suspended bucket's to all but an admin", func() {
			Expect(marker(alice(), "susp")).To(MatchError(op.ErrUserSuspended))
			Expect(marker(adminOf(alice()), "susp")).To(Succeed())
		})
	})

	Describe("the object prelude", func() {
		var logs *bytes.Buffer
		BeforeEach(func() {
			logs = &bytes.Buffer{}
			prev := slog.Default()
			slog.SetDefault(slog.New(slog.NewJSONHandler(logs, nil)))
			DeferCleanup(func() { slog.SetDefault(prev) })
			f.object("pub", "badacl", []byte{0xff}, nil)
		})
		member := func() op.Identity {
			i := bob()
			i.User.GroupIDs = []string{"g1"}
			return i
		}
		prelude := func(id op.Identity, bucket, key string, hdr ...string) error {
			return f.eval.VerifyObjectPrelude(f.ctx, f.req(id, bucket, key, hdr...))
		}

		DescribeTable("makes VerifyObject's refusals before the object's permission, each marked as VerifyObject marks it",
			func(change func(), id func() op.Identity, bucket, key string, want error) {
				change()
				err := prelude(id(), bucket, key)
				Expect(err).To(MatchError(want))
				Expect(op.IsBeforeVerify(err)).To(BeTrue(), "marked: %v", err)
				full := f.getObject(id(), bucket, key)
				Expect(full).To(MatchError(want), "VerifyObject's refusal")
				Expect(op.IsBeforeVerify(full)).To(BeTrue(), "VerifyObject's mark")
			},
			Entry("an identity policy that does not decode", func() {}, func() op.Identity {
				i := bob()
				i.Attrs = map[string][]byte{attrUserPolicy: []byte("garbage")}
				return i
			}, "pub", "x", op.ErrAccessDenied),
			Entry("an account that is not loaded", func() {}, func() op.Identity {
				i := accountIdentity(ownAcct, "acct", meta.IdentityRGW)
				i.Account = nil
				return i
			}, "pub", "x", op.ErrAccessDenied),
			Entry("a suspended bucket", func() {}, bob, "susp", "o", op.ErrUserSuspended),
			Entry("a bucket policy that does not parse", func() { f.setPolicy("pub", "{not json") }, bob, "pub", "x", op.ErrAccessDenied),
			Entry("a public-access block that does not decode", func() { f.setAttr("", "pub", attrPublicAccess, []byte{0xff}) },
				bob, "pub", "x", op.ErrAccessDenied),
			Entry("a bucket ACL that does not decode", func() { f.setAttr("", "pub", meta.AttrACL, []byte{0xff}) },
				bob, "pub", "x", op.ErrUnknown),
			Entry("an object ACL that does not decode", func() {}, bob, "pub", "badacl", op.ErrUnknown),
			Entry("a missing object, NoSuchKey to a requester who may list the bucket", func() {}, bob, "pub", "nope", op.ErrNoSuchKey),
			Entry("a missing object, AccessDenied to one who may not", func() {}, bob, "priv", "nope", op.ErrAccessDenied),
			Entry("a missing object, NoSuchKey to an admin who may not list", func() {},
				func() op.Identity { return adminOf(bob()) }, "priv", "nope", op.ErrNoSuchKey),
			Entry("a missing object, AccessDenied to an IAM group member", func() {}, member, "pub", "nope", op.ErrAccessDenied),
		)

		It("refuses a missing object through ListBucket's permit, x-amz-expected-bucket-owner included", func() {
			err := prelude(bob(), "pub", "nope", "X-Amz-Expected-Bucket-Owner", "carol")
			Expect(err).To(MatchError(op.ErrAccessDenied))
			Expect(op.IsBeforeVerify(err)).To(BeTrue())
		})

		DescribeTable("refuses nothing verify_object_permission alone would refuse",
			func(change func(), id func() op.Identity, bucket, key string, hdr ...string) {
				change()
				Expect(f.getObject(id(), bucket, key, hdr...)).To(MatchError(op.ErrAccessDenied), "VerifyObject refuses")
				Expect(prelude(id(), bucket, key, hdr...)).To(Succeed())
			},
			Entry("an object ACL with no grant to the requester", func() {}, bob, "priv", "o"),
			Entry("a bucket policy's Deny", func() { f.setPolicy("pub", doc(stmt("Deny", `"*"`, "s3:*", "arn:aws:s3:::pub/*", ""))) }, bob, "pub", "x"),
			Entry("another expected bucket owner", func() {}, alice, "priv", "o", "X-Amz-Expected-Bucket-Owner", "bob"),
			Entry("requester pays without x-amz-request-payer", func() {
				f.setPolicy("payer", doc(stmt("Allow", awsPrincipal("arn:aws:iam:::user/bob"), "s3:GetObject", "arn:aws:s3:::payer/*", "")))
			}, bob, "payer", "o"),
		)

		It("refuses no IAM group member an existing object, and logs no group refusal for it", func() {
			Expect(prelude(member(), "pub", "x")).To(Succeed())
			Expect(logs.String()).NotTo(ContainSubstring("refusing an iam group member"))
			Expect(f.getObject(member(), "pub", "x")).To(MatchError(op.ErrAccessDenied), "VerifyObject refuses it")
			Expect(logs.String()).To(ContainSubstring("refusing an iam group member"), "and logs it")
		})

		It("marks the refusal of a request that names no bucket, which VerifyObject leaves unmarked", func() {
			r := f.req(bob(), "", "x")
			err := f.eval.VerifyObjectPrelude(f.ctx, r)
			Expect(err).To(MatchError(op.ErrAccessDenied))
			Expect(op.IsBeforeVerify(err)).To(BeTrue())
			full := f.eval.VerifyObject(f.ctx, r, policy.S3GetObject, acl.PermRead)
			Expect(full).To(MatchError(op.ErrAccessDenied))
			Expect(op.IsBeforeVerify(full)).To(BeFalse())
		})
	})

	Describe("requester pays", func() {
		BeforeEach(func() {
			f.setPolicy("payer", doc(stmt("Allow", awsPrincipal("arn:aws:iam:::user/bob"), "s3:GetObject", "arn:aws:s3:::payer/*", "")))
		})

		It("needs the requester to agree to pay", func() {
			Expect(f.getObject(bob(), "payer", "o")).To(MatchError(op.ErrAccessDenied), "no header")
			Expect(f.getObject(bob(), "payer", "o", "X-Amz-Request-Payer", "Requester")).To(Succeed(), "the header")
			Expect(f.getObject(bob(), "payer", "o", "X-Amz-Request-Payer", "other")).To(MatchError(op.ErrAccessDenied), "another value")
			Expect(f.getObject(bob(), "payer", "o", "X-Amz-Request-Payer", "requester", "X-Amz-Request-Payer", "other")).
				To(MatchError(op.ErrAccessDenied), "the last header decides")
			r := f.req(bob(), "payer", "o")
			r.Query.Set("x-amz-request-payer", "requester")
			Expect(f.eval.VerifyObject(f.ctx, r, policy.S3GetObject, acl.PermRead)).To(Succeed(), "the query parameter")
		})

		It("lets the owner pay and never an anonymous requester", func() {
			Expect(f.getObject(alice(), "payer", "o")).To(Succeed(), "the owner")
			Expect(f.getObject(anon(), "payer", "o", "X-Amz-Request-Payer", "requester")).
				To(MatchError(op.ErrAccessDenied), "anonymous, despite AllUsers READ")
		})
	})

	for _, rel := range []denc.Release{denc.Squid, denc.Tentacle} {
		Describe("on "+rel.String(), func() {
			BeforeEach(func() {
				f = newLoadedFixture(rel)
			})

			Describe("a suspended bucket", func() {
				It("refuses everyone but an admin, before the op mask", func() {
					err := f.getObject(alice(), "susp", "o")
					Expect(err).To(MatchError(op.ErrUserSuspended), "the owner")
					Expect(op.IsBeforeVerify(err)).To(BeTrue(), "marked")
					Expect(f.list(alice(), "susp")).To(MatchError(op.ErrUserSuspended), "listing")

					system := adminOf(alice())
					system.System = true
					Expect(f.getObject(system, "susp", "o")).To(Succeed(), "a system user")
					Expect(f.getObject(adminOf(alice()), "susp", "o")).To(Succeed(), "an admin user")
				})

				It("is refused unmarked as a copy source", func() {
					err := f.eval.VerifyBucketIn(f.ctx, f.req(alice(), "priv", "c"), policy.S3GetObject, acl.PermRead,
						f.record("", "susp"), meta.ObjKey{Name: "o"})
					Expect(err).To(MatchError(op.ErrUserSuspended))
					Expect(op.IsBeforeVerify(err)).To(BeFalse())
					src := f.record("", "susp")
					err = f.eval.VerifyObjectIn(f.ctx, f.req(alice(), "priv", "c"), policy.S3GetObject, acl.PermRead,
						src, f.state(src, "o"))
					Expect(err).To(MatchError(op.ErrUserSuspended), "object form")
					Expect(op.IsBeforeVerify(err)).To(BeFalse(), "object form")
				})
			})

			Describe("a stored bucket policy that does not parse", func() {
				BeforeEach(func() {
					f.setPolicy("priv", "{not json")
				})

				It("refuses everyone but an admin on the bucket, before the op mask", func() {
					for _, err := range []error{f.list(alice(), "priv"), f.getObject(alice(), "priv", "o")} {
						Expect(err).To(MatchError(op.ErrAccessDenied))
						Expect(op.IsBeforeVerify(err)).To(BeTrue(), "marked: %v", err)
					}
					Expect(f.list(adminOf(alice()), "priv")).To(Succeed(), "an admin lists")
					Expect(f.getObject(adminOf(alice()), "priv", "o")).To(Succeed(), "and reads")
				})

				It("refuses ahead of the suspended check", func() {
					f.setPolicy("susp", "{not json")
					Expect(f.getObject(alice(), "susp", "o")).To(MatchError(op.ErrAccessDenied))
				})

				It("refuses every requester of a copy from it, an admin included", func() {
					src := f.record("", "priv")
					for _, err := range []error{
						f.eval.VerifyBucketIn(f.ctx, f.req(adminOf(alice()), "bobbkt", "c"), policy.S3GetObject, acl.PermRead,
							src, meta.ObjKey{Name: "o"}),
						f.eval.VerifyObjectIn(f.ctx, f.req(adminOf(alice()), "bobbkt", "c"), policy.S3GetObject, acl.PermRead,
							src, f.state(src, "o")),
					} {
						Expect(err).To(MatchError(op.ErrAccessDenied))
						Expect(op.IsBeforeVerify(err)).To(BeTrue(), "marked: %v", err)
					}
				})
			})

			Describe("a stored public-access block that does not decode", func() {
				BeforeEach(func() {
					f.setAttr("", "pub", attrPublicAccess, []byte{0xff})
				})

				It("refuses everyone but an admin on the bucket, before the op mask", func() {
					err := f.list(alice(), "pub")
					Expect(err).To(MatchError(op.ErrAccessDenied))
					Expect(op.IsBeforeVerify(err)).To(BeTrue(), "marked")
					Expect(f.list(adminOf(alice()), "pub")).To(Succeed(), "an admin")
				})

				It("refuses a copy from it unmarked, an admin included", func() {
					err := f.eval.VerifyBucketIn(f.ctx, f.req(adminOf(alice()), "bobbkt", "c"), policy.S3GetObject, acl.PermRead,
						f.record("", "pub"), meta.ObjKey{Name: "x"})
					Expect(err).To(MatchError(op.ErrAccessDenied))
					Expect(op.IsBeforeVerify(err)).To(BeFalse())
				})
			})

			Describe("a stored bucket ACL that does not decode", func() {
				BeforeEach(func() {
					f.setAttr("", "priv", meta.AttrACL, []byte{0xff})
				})

				It("refuses every requester of the bucket, an admin included, before the op mask", func() {
					for _, id := range []op.Identity{alice(), adminOf(alice()), bob()} {
						err := f.list(id, "priv")
						Expect(err).To(MatchError(op.ErrUnknown), "%s", id.User.UserID)
						Expect(op.IsBeforeVerify(err)).To(BeTrue(), "%s: marked, so op.Run never overrides it", id.User.UserID)
					}
				})
			})

			Describe("x-amz-expected-bucket-owner", func() {
				It("refuses a request whose bucket another owner holds", func() {
					Expect(f.getObject(alice(), "priv", "o", "X-Amz-Expected-Bucket-Owner", "bob")).
						To(MatchError(op.ErrAccessDenied), "naming bob")
					Expect(f.getObject(alice(), "priv", "o", "X-Amz-Expected-Bucket-Owner", "alice")).To(Succeed(), "naming alice")
					Expect(f.list(alice(), "priv", "X-Amz-Expected-Bucket-Owner", "bob")).To(MatchError(op.ErrAccessDenied), "listing")
					Expect(f.getObject(alice(), "priv", "o", "X-Amz-Expected-Bucket-Owner", "alice", "X-Amz-Expected-Bucket-Owner", "bob")).
						To(MatchError(op.ErrAccessDenied), "the last header names bob")
					Expect(f.getObject(alice(), "priv", "o", "X-Amz-Expected-Bucket-Owner", "bob", "X-Amz-Expected-Bucket-Owner", "alice")).
						To(Succeed(), "the last header names alice")
					root := accountIdentity(ownAcct, "root", meta.IdentityRoot)
					Expect(f.getObject(root, "acctbkt", "o", "X-Amz-Expected-Bucket-Owner", ownAcct)).To(Succeed(), "an account id")
				})
			})

			Describe("RestrictPublicBuckets", func() {
				BeforeEach(func() {
					f.setAttr("", "polbkt", attrPublicAccess, pabAttr(acl.PublicAccessBlock{RestrictPublicBuckets: true}))
				})

				It("refuses all but the owner when the policy is public", func() {
					f.setPolicy("polbkt", doc(stmt("Allow", `"*"`, "s3:GetObject", "arn:aws:s3:::polbkt/*", "")))
					Expect(f.getObject(bob(), "polbkt", "o")).To(MatchError(op.ErrAccessDenied), "bob")
					Expect(f.getObject(alice(), "polbkt", "o")).To(Succeed(), "the owner")
				})

				It("judges the policy public as Amazon S3 does", func() {
					f.setPolicy("polbkt", doc(stmt("Allow", awsPrincipal("arn:aws:iam:::user/bob"), "s3:GetObject", "arn:aws:s3:::polbkt/*", "")))
					Expect(f.getObject(bob(), "polbkt", "o")).To(Succeed(), "a grant to bob alone is not public")
				})

				// docs/ceph-upstream-bugs.md, "radosgw's is_public judges a
				// wildcard-principal statement against a fixed three-key
				// environment".
				It("refuses all but the owner when the policy grants everyone under a key Amazon S3 does not list", func() {
					f.setPolicy("polbkt", doc(stmt("Allow", `"*"`, "s3:GetObject", "arn:aws:s3:::polbkt/*",
						`{"StringEquals": {"aws:PrincipalType": "User"}}`)))
					Expect(f.getObject(bob(), "polbkt", "o")).To(MatchError(op.ErrAccessDenied), "bob")
					Expect(f.getObject(alice(), "polbkt", "o")).To(Succeed(), "the owner")
				})

				// docs/ceph-upstream-bugs.md, "Tentacle's is_public misses a
				// fixed principal that admits the anonymous requester".
				It("refuses the anonymous requester a grant to the default tenant's account", func() {
					f.setPolicy("polbkt", doc(stmt("Allow", awsPrincipal("arn:aws:iam:::root"), "s3:GetObject", "arn:aws:s3:::polbkt/*", "")))
					Expect(f.getObject(anon(), "polbkt", "o")).To(MatchError(op.ErrAccessDenied), "anonymous")
					Expect(f.getObject(bob(), "polbkt", "o")).To(MatchError(op.ErrAccessDenied), "bob, of the default tenant")
					Expect(f.getObject(alice(), "polbkt", "o")).To(Succeed(), "the owner")
				})

				// IsPublic decides by principal kind and name what the
				// evaluator's IsIdentity decides by matching: every principal
				// through which the evaluator grants the anonymous requester
				// must be public, so the block refuses it.
				It("refuses the anonymous requester through every principal that admits it", func() {
					forms := []string{
						`"*"`, `{"AWS": "*"}`, `{"AWS": ""}`, `{"AWS": "arn:aws:iam:::root"}`,
						`{"AWS": "arn:aws:iam:::user/anonymous"}`, `{"AWS": "arn:aws:iam:::user/anonymous:*"}`,
						`{"AWS": "arn:aws:iam:::user/anonymous:x"}`, `{"AWS": "arn:aws:iam:::user/anonymous:"}`,
						`{"AWS": "arn:aws:iam:::user//anonymous"}`, `{"AWS": "arn:aws:iam:::user/x/anonymous"}`,
						`{"AWS": "anonymous"}`, `{"AWS": "arn:aws:iam::anonymous:root"}`,
						`{"AWS": "arn:aws:iam::t1:user/anonymous"}`, `{"AWS": "arn:aws:iam:::user/alice"}`,
						`{"AWS": "arn:aws:iam:::role/anonymous"}`, `{"AWS": "arn:aws:sts:::assumed-role/anonymous/s"}`,
						`{"Federated": "arn:aws:iam:::oidc-provider/anonymous"}`, `{"Federated": "arn:aws:iam:::root"}`,
						// Squid's parse drops a Service principal; Tentacle's
						// keeps it.
						`{"Service": "anonymous"}`,
					}
					var admitted []string
					for _, principal := range forms {
						f.setPolicy("polbkt", doc(stmt("Allow", principal, "s3:GetObject", "arn:aws:s3:::polbkt/*", "")))
						f.setAttr("", "polbkt", attrPublicAccess, pabAttr(acl.PublicAccessBlock{}))
						if f.getObject(anon(), "polbkt", "o") != nil {
							continue
						}
						admitted = append(admitted, principal)
						f.setAttr("", "polbkt", attrPublicAccess, pabAttr(acl.PublicAccessBlock{RestrictPublicBuckets: true}))
						Expect(f.getObject(anon(), "polbkt", "o")).To(MatchError(op.ErrAccessDenied), "anonymous through %s", principal)
					}
					Expect(admitted).To(ConsistOf(`"*"`, `{"AWS": "*"}`, `{"AWS": ""}`, `{"AWS": "arn:aws:iam:::root"}`,
						`{"AWS": "arn:aws:iam:::user/anonymous"}`, `{"AWS": "arn:aws:iam:::user/anonymous:*"}`,
						`{"Federated": "arn:aws:iam:::root"}`),
						"the principals that admit the anonymous requester without the block")
				})
			})

			Describe("a Swift container's grants to everyone under IgnorePublicAcls", func() {
				const referer = "http://example.com/"

				BeforeEach(func() {
					alice := userOwner("", "alice")
					f.bucket("swiftpub", alice, aclAttr(swiftReadACL(alice, "*")))
					f.object("swiftpub", "o", aclAttr(ownerACL(alice)), nil)
					f.bucket("swiftdom", alice, aclAttr(swiftReadACL(alice, ".example.com")))
					f.object("swiftdom", "o", aclAttr(ownerACL(alice)), nil)
				})

				It("serve the anonymous user without a block, as radosgw does", func() {
					Expect(f.getObject(anon(), "swiftpub", "o")).To(Succeed(), ".r:*, GetObject")
					Expect(f.getObject(anon(), "swiftpub", "o", "Referer", referer)).To(Succeed(), ".r:*, GetObject with a Referer")
					Expect(f.list(anon(), "swiftpub")).To(Succeed(), ".r:*, ListBucket")
					Expect(f.list(anon(), "swiftpub", "Referer", referer)).To(Succeed(), ".r:*, ListBucket with a Referer")
					Expect(f.getObject(anon(), "swiftdom", "o", "Referer", "http://a.example.com/")).
						To(Succeed(), ".r:.example.com, GetObject with a matching Referer")
					Expect(f.list(anon(), "swiftdom", "Referer", "http://a.example.com/")).
						To(Succeed(), ".r:.example.com, ListBucket with a matching Referer")
				})

				DescribeTable("refuse the anonymous user under the block",
					func(block acl.PublicAccessBlock) {
						for _, b := range []string{"swiftpub", "swiftdom"} {
							f.setAttr("", b, attrPublicAccess, pabAttr(block))
						}
						for _, c := range []struct {
							name string
							err  error
						}{
							{".r:*, GetObject", f.getObject(anon(), "swiftpub", "o")},
							{".r:*, GetObject with a Referer", f.getObject(anon(), "swiftpub", "o", "Referer", referer)},
							{".r:*, ListBucket", f.list(anon(), "swiftpub")},
							{".r:*, ListBucket with a Referer", f.list(anon(), "swiftpub", "Referer", referer)},
							{".r:*, a missing key with a Referer", f.getObject(anon(), "swiftpub", "nope", "Referer", referer)},
							{
								".r:.example.com, GetObject with a matching Referer",
								f.getObject(anon(), "swiftdom", "o", "Referer", "http://a.example.com/"),
							},
							{
								".r:.example.com, ListBucket with a matching Referer",
								f.list(anon(), "swiftdom", "Referer", "http://a.example.com/"),
							},
						} {
							Expect(c.err).To(MatchError(op.ErrAccessDenied), c.name)
						}
						Expect(f.getObject(alice(), "swiftpub", "o")).To(Succeed(), "the owner reads")
						Expect(f.list(alice(), "swiftpub")).To(Succeed(), "the owner lists")
					},
					Entry("IgnorePublicAcls alone", ignoreBlock),
					Entry("all four settings", allBlocks),
				)

				It("are the bytes radosgw stores, whose stored block refuses the anonymous user", func() {
					acl64, err := base64.StdEncoding.DecodeString(swiftPublicACLStored)
					Expect(err).NotTo(HaveOccurred())
					block64, err := base64.StdEncoding.DecodeString(allBlocksStored)
					Expect(err).NotTo(HaveOccurred())
					alice := userOwner("", "alice")
					Expect(aclAttr(swiftReadACL(alice, "*"))).To(Equal(acl64), "Swift's .r:* ACL")
					Expect(pabAttr(allBlocks)).To(Equal(block64), "the four settings")

					f.bucket("stored", alice, acl64)
					f.object("stored", "o", aclAttr(ownerACL(alice)), nil)
					Expect(f.getObject(anon(), "stored", "o")).To(Succeed(), "GetObject before the block")
					f.setAttr("", "stored", attrPublicAccess, block64)
					Expect(f.getObject(anon(), "stored", "o")).To(MatchError(op.ErrAccessDenied), "GetObject")
					Expect(f.getObject(anon(), "stored", "o", "Referer", referer)).
						To(MatchError(op.ErrAccessDenied), "GetObject with a Referer")
					Expect(f.list(anon(), "stored", "Referer", referer)).
						To(MatchError(op.ErrAccessDenied), "ListBucket with a Referer")
				})

				It("refuse an authenticated stranger a copy from the container under either bucket's IgnorePublicAcls", func() {
					copyFrom := func() error {
						src := f.record("", "swiftpub")
						return f.eval.VerifyObjectIn(f.ctx, f.req(bob(), "bobbkt", "c", "Referer", referer),
							policy.S3GetObject, acl.PermRead, src, f.state(src, "o"))
					}
					Expect(copyFrom()).To(Succeed(), "no block")
					f.setAttr("", "swiftpub", attrPublicAccess, pabAttr(ignoreBlock))
					Expect(copyFrom()).To(MatchError(op.ErrAccessDenied), "the source's block")
					f.setAttr("", "swiftpub", attrPublicAccess, pabAttr(acl.PublicAccessBlock{}))
					f.setAttr("", "bobbkt", attrPublicAccess, pabAttr(ignoreBlock))
					Expect(copyFrom()).To(MatchError(op.ErrAccessDenied), "the destination's block")
				})
			})

			Describe("grants to the user anonymous and its ownership under IgnorePublicAcls", func() {
				BeforeEach(func() {
					alice := userOwner("", "alice")
					// Swift's X-Container-Read: anonymous and X-Container-Write:
					// anonymous store a grant to that user, existing or not
					// (user_to_grant,
					// https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_acl_swift.cc#L98-L114 at v19.2.7 and v20.2.4).
					f.bucket("anonr", alice, aclAttr(withGrant(ownerACL(alice), userGrant("anonymous", acl.PermReadObjs))))
					f.object("anonr", "o", aclAttr(ownerACL(alice)), nil)
					f.bucket("anonw", alice, aclAttr(withGrant(ownerACL(alice), userGrant("anonymous", acl.PermWriteObjs))))
					f.object("anonw", "o", aclAttr(ownerACL(alice)), nil)
					f.bucket("anonobj", alice, aclAttr(ownerACL(alice)))
					canned, err := acl.Canned(acl.Owner{ID: "anonymous"}, acl.Owner{ID: "alice", DisplayName: "alice"}, "")
					Expect(err).NotTo(HaveOccurred())
					f.object("anonobj", "canned", aclAttr(canned), nil)
					owned := acl.Policy{Owner: acl.Owner{ID: "anonymous"}}
					owned.ACL.AddGrant(userGrant("bob", acl.PermRead))
					f.object("anonobj", "owned", aclAttr(owned), nil)
					f.bucket("anonown", alice, aclAttr(acl.Policy{Owner: acl.Owner{ID: "anonymous"}}))
					f.object("anonown", "o", aclAttr(ownerACL(alice)), nil)
				})

				objectAs := func(bucket, key string, a policy.Action, perm acl.Permission) error {
					return f.eval.VerifyObject(f.ctx, f.req(anon(), bucket, key), a, perm)
				}
				bucketAs := func(bucket string, a policy.Action, perm acl.Permission) error {
					return f.eval.VerifyBucket(f.ctx, f.req(anon(), bucket, ""), a, perm)
				}
				cases := func() []struct {
					name string
					err  error
				} {
					return []struct {
						name string
						err  error
					}{
						{"Swift read item, GetObject through the fallback", objectAs("anonr", "o", policy.S3GetObject, acl.PermRead)},
						{"Swift read item, GetObjectAcl through the fallback", objectAs("anonr", "o", policy.S3GetObjectAcl, acl.PermReadACP)},
						{"Swift read item, ListBucket", f.list(anon(), "anonr")},
						{"Swift write item, PutObject", f.putObject(anon(), "anonw", "new")},
						{"an anonymous canned write, GetObject", objectAs("anonobj", "canned", policy.S3GetObject, acl.PermRead)},
						{"an anonymous canned write, GetObjectAcl", objectAs("anonobj", "canned", policy.S3GetObjectAcl, acl.PermReadACP)},
						{"an anonymous canned write, PutObjectAcl", objectAs("anonobj", "canned", policy.S3PutObjectAcl, acl.PermWriteACP)},
						{"an anonymous owner, GetObjectAcl", objectAs("anonobj", "owned", policy.S3GetObjectAcl, acl.PermReadACP)},
						{"an anonymous owner, PutObjectAcl", objectAs("anonobj", "owned", policy.S3PutObjectAcl, acl.PermWriteACP)},
						{"an anonymous bucket owner, GetBucketAcl", bucketAs("anonown", policy.S3GetBucketAcl, acl.PermReadACP)},
					}
				}

				It("serve the anonymous user without a block, as radosgw does", func() {
					for _, c := range cases() {
						Expect(c.err).To(Succeed(), c.name)
					}
				})
				It("give the anonymous user no object WRITE through a Swift write item, where radosgw's fallback does", func() {
					for _, a := range []policy.Action{policy.S3PutObjectTagging, policy.S3DeleteObjectTagging} {
						Expect(objectAs("anonw", "o", a, acl.PermWrite)).To(MatchError(op.ErrAccessDenied),
							"%s: docs/differences.md, \"An object ACL's WRITE grant authorizes nothing but its owner's own requests\"", a)
					}
				})

				DescribeTable("refuse the anonymous user under the block",
					func(block acl.PublicAccessBlock) {
						for _, b := range []string{"anonr", "anonw", "anonobj", "anonown"} {
							f.setAttr("", b, attrPublicAccess, pabAttr(block))
						}
						for _, c := range cases() {
							Expect(c.err).To(MatchError(op.ErrAccessDenied), c.name)
						}
						Expect(objectAs("anonobj", "owned", policy.S3GetObject, acl.PermRead)).
							To(MatchError(op.ErrAccessDenied), "an anonymous owner's object, which grants it no read")
						Expect(f.getObject(bob(), "anonobj", "owned")).To(Succeed(), "bob's grant on it")
					},
					Entry("IgnorePublicAcls alone", ignoreBlock),
					Entry("all four settings", allBlocks),
				)

				// verify_object_permission_no_policy's fallback asks the bucket's
				// ACL for swift_perm, Swift's flags alone
				// (https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_common.cc#L1587-L1599 at v19.2.7,
				// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_common.cc#L1644-L1656 at v20.2.4),
				// which the owner's READ_ACP and WRITE_ACP never cover.
				It("give a bucket's anonymous owner nothing through the object read's fallback, with or without the block", func() {
					Expect(objectAs("anonown", "o", policy.S3GetObjectAcl, acl.PermReadACP)).To(MatchError(op.ErrAccessDenied), "no block")
					f.setAttr("", "anonown", attrPublicAccess, pabAttr(ignoreBlock))
					Expect(objectAs("anonown", "o", policy.S3GetObjectAcl, acl.PermReadACP)).To(MatchError(op.ErrAccessDenied), "IgnorePublicAcls")
				})
			})

			Describe("a bucket check that no ACL grant authorizes", func() {
				request := func(id op.Identity, bucket string, hdr ...string) *op.Request {
					r := f.req(id, bucket, "", hdr...)
					r.Method = http.MethodPut
					return r
				}
				ownerOrPolicy := func(id op.Identity, bucket string, o blockCheckOp, hdr ...string) error {
					return f.eval.VerifyBucketOwnerOrPolicy(f.ctx, request(id, bucket, hdr...), o.a, o.perm)
				}
				aliceOwns := func(name string, grants ...acl.Grant) {
					GinkgoHelper()
					alice := userOwner("", "alice")
					p := ownerACL(alice)
					for _, g := range grants {
						p.ACL.AddGrant(g)
					}
					f.bucket(name, alice, aclAttr(p))
				}
				allowOn := func(effect, principal string) string {
					return doc(stmt(effect, principal, "s3:*PublicAccessBlock", "arn:aws:s3:::*", ""))
				}
				BeforeEach(func() {
					made := map[string]bool{}
					for _, g := range blockGrantees {
						if !made[g.bucket] {
							aliceOwns(g.bucket, g.grants...)
							made[g.bucket] = true
						}
					}
					alice := userOwner("", "alice")
					f.bucket("gref", alice, aclAttr(swiftReadACL(alice, "*")))
				})

				It("refuses every ACL grantee that VerifyBucket's ACL fallback lets through", func() {
					for _, g := range blockGrantees {
						for _, o := range blockCheckOps {
							Expect(f.eval.VerifyBucket(f.ctx, request(g.id(), g.bucket), o.a, o.perm)).
								To(Succeed(), "%s, %s, through the ACL", g.name, o.name)
							Expect(ownerOrPolicy(g.id(), g.bucket, o)).To(MatchError(op.ErrAccessDenied), "%s, %s", g.name, o.name)
						}
					}
				})

				It("refuses a Swift container's .r:* the read, which VerifyBucket's ACL fallback grants everyone", func() {
					get := blockCheckOps[1]
					for _, id := range []op.Identity{anon(), bob()} {
						Expect(f.eval.VerifyBucket(f.ctx, request(id, "gref"), get.a, get.perm)).To(Succeed(), "%s, through the ACL", id.User.UserID)
						Expect(ownerOrPolicy(id, "gref", get)).To(MatchError(op.ErrAccessDenied), "%s", id.User.UserID)
					}
				})

				DescribeTable("refuses the anonymous user through a Swift write list naming it under every block setting",
					func(block acl.PublicAccessBlock) {
						f.setAttr("", "gswift", attrPublicAccess, pabAttr(block))
						for _, o := range blockCheckOps {
							Expect(ownerOrPolicy(anon(), "gswift", o)).To(MatchError(op.ErrAccessDenied), "%s under %+v", o.name, block)
							Expect(ownerOrPolicy(alice(), "gswift", o)).To(Succeed(), "the owner, %s under %+v", o.name, block)
						}
					},
					Entry("BlockPublicAcls", acl.PublicAccessBlock{BlockPublicACLs: true}),
					Entry("IgnorePublicAcls", ignoreBlock),
					Entry("BlockPublicPolicy", acl.PublicAccessBlock{BlockPublicPolicy: true}),
					Entry("RestrictPublicBuckets", acl.PublicAccessBlock{RestrictPublicBuckets: true}),
					Entry("all four settings", allBlocks),
				)

				It("lets the bucket's owner through with no grant and no policy", func() {
					f.bucket("bare", userOwner("", "alice"), aclAttr(acl.Policy{Owner: acl.Owner{ID: "alice", DisplayName: "alice"}}))
					for _, o := range blockCheckOps {
						Expect(ownerOrPolicy(alice(), "bare", o)).To(Succeed(), "an ACL of no grants, %s", o.name)
						Expect(ownerOrPolicy(alice(), "priv", o)).To(Succeed(), "the default ACL, %s", o.name)
						Expect(ownerOrPolicy(bob(), "bare", o)).To(MatchError(op.ErrAccessDenied), "bob, %s", o.name)
					}
				})

				It("takes the owner from the bucket's ACL, as radosgw's s->bucket_owner is", func() {
					f.bucket("aclowner", userOwner("", "alice"), aclAttr(ownerACL(userOwner("", "bob"))))
					for _, o := range blockCheckOps {
						Expect(ownerOrPolicy(bob(), "aclowner", o)).To(Succeed(), "the ACL's owner, %s", o.name)
						Expect(ownerOrPolicy(alice(), "aclowner", o)).To(MatchError(op.ErrAccessDenied), "the instance's owner, %s", o.name)
					}
				})

				// docs/ceph-upstream-bugs.md, "radosgw lets a matching referer
				// grant replace the requester's own ACL grants".
				It("lets the owner through a referer grant that VerifyBucket lets replace the owner's own", func() {
					owner := userOwner("", "alice")
					f.bucket("gdom", owner, aclAttr(swiftReadACL(owner, ".example.com")))
					for _, o := range blockCheckOps {
						if o.perm == acl.PermWriteACP {
							Expect(f.eval.VerifyBucket(f.ctx, request(alice(), "gdom", "Referer", "http://a.example.com/"), o.a, o.perm)).
								To(MatchError(op.ErrAccessDenied), "%s through the ACL, READ_OBJS in place of WRITE_ACP", o.name)
						}
						Expect(ownerOrPolicy(alice(), "gdom", o, "Referer", "http://a.example.com/")).To(Succeed(), "%s", o.name)
					}
				})

				It("holds the owner to its permission mask", func() {
					ro, full := alice(), alice()
					ro.SubUser, full.SubUser = "ro", "full"
					subs := map[string]meta.SubUser{
						"ro": {Name: "ro", Perm: uint32(acl.PermRead)}, "full": {Name: "full", Perm: uint32(acl.PermFullControl)},
					}
					ro.User.SubUsers, full.User.SubUsers = subs, subs
					for _, o := range blockCheckOps {
						Expect(ownerOrPolicy(ro, "priv", o)).To(MatchError(op.ErrAccessDenied), "a read-only subuser, %s", o.name)
						Expect(ownerOrPolicy(full, "priv", o)).To(Succeed(), "a full-control subuser, %s", o.name)
					}
				})

				It("passes an anonymous owner unless IgnorePublicAcls sets its ownership aside", func() {
					f.bucket("anonowned", userOwner("", "alice"), aclAttr(acl.Policy{Owner: acl.Owner{ID: "anonymous"}}))
					for _, o := range blockCheckOps {
						Expect(ownerOrPolicy(anon(), "anonowned", o)).To(Succeed(), "no block, %s", o.name)
					}
					f.setAttr("", "anonowned", attrPublicAccess, pabAttr(ignoreBlock))
					for _, o := range blockCheckOps {
						Expect(ownerOrPolicy(anon(), "anonowned", o)).To(MatchError(op.ErrAccessDenied), "IgnorePublicAcls, %s", o.name)
					}
				})

				DescribeTable("lets a bucket or identity policy decide before the owner's pass",
					func(id func() op.Identity, bucketPolicy, identityPolicy string, want error) {
						if bucketPolicy != "" {
							f.setPolicy("gacp", bucketPolicy)
						}
						who := id()
						if identityPolicy != "" {
							who = withUserPolicy(who, identityPolicy)
						}
						for _, o := range blockCheckOps {
							err := ownerOrPolicy(who, "gacp", o)
							if want == nil {
								Expect(err).NotTo(HaveOccurred(), o.name)
							} else {
								Expect(err).To(MatchError(want), o.name)
							}
						}
					},
					Entry("a bucket policy's Allow for bob", bob, allowOn("Allow", awsPrincipal("arn:aws:iam:::user/bob")), "", nil),
					Entry("bob's identity policy's Allow", bob, "", allowOn("Allow", ""), nil),
					Entry("a bucket policy's Allow for everyone, to the anonymous user", anon, allowOn("Allow", `"*"`), "", nil),
					Entry("a bucket policy's Deny over the owner", alice, allowOn("Deny", awsPrincipal("arn:aws:iam:::user/alice")), "",
						op.ErrAccessDenied),
					Entry("the owner's identity policy's Deny", alice, "", allowOn("Deny", ""), op.ErrAccessDenied),
					Entry("a bucket policy's Allow for bob, to carol", carol, allowOn("Allow", awsPrincipal("arn:aws:iam:::user/bob")), "",
						op.ErrAccessDenied),
				)

				It("refuses all but the owner a public policy's Allow under RestrictPublicBuckets", func() {
					f.setPolicy("gacp", allowOn("Allow", `"*"`))
					f.setAttr("", "gacp", attrPublicAccess, pabAttr(acl.PublicAccessBlock{RestrictPublicBuckets: true}))
					for _, o := range blockCheckOps {
						Expect(ownerOrPolicy(bob(), "gacp", o)).To(MatchError(op.ErrAccessDenied), "bob, %s", o.name)
						Expect(ownerOrPolicy(alice(), "gacp", o)).To(Succeed(), "the owner, %s", o.name)
					}
				})

				It("decides an account's identities by policy alone, the account root passing its own bucket", func() {
					acct := meta.AccountOwner(ownAcct)
					f.bucket("acctacp", acct, aclAttr(withGrant(ownerACL(acct), userGrant(otherAcct, acl.PermFullControl))))
					root := accountIdentity(ownAcct, "root", meta.IdentityRoot)
					user := accountIdentity(ownAcct, "acct", meta.IdentityRGW)
					other := withUserPolicy(accountIdentity(otherAcct, "other", meta.IdentityRGW), allowOn("Allow", ""))
					for _, o := range blockCheckOps {
						Expect(ownerOrPolicy(root, "acctacp", o)).To(Succeed(), "the owning account's root, %s", o.name)
						Expect(ownerOrPolicy(user, "acctacp", o)).To(MatchError(op.ErrAccessDenied), "its user without a policy, %s", o.name)
						Expect(ownerOrPolicy(withUserPolicy(user, allowOn("Allow", "")), "acctacp", o)).
							To(Succeed(), "its user under an identity Allow, %s", o.name)
						Expect(f.eval.VerifyBucket(f.ctx, request(other, "acctacp"), o.a, o.perm)).
							To(Succeed(), "another account's user granted FULL_CONTROL, %s, through the ACL", o.name)
						Expect(ownerOrPolicy(other, "acctacp", o)).
							To(MatchError(op.ErrAccessDenied), "another account's user granted FULL_CONTROL, %s", o.name)
					}
					f.setAttr("", "acctacp", attrIAMPolicy, []byte(allowOn("Allow", awsPrincipal("arn:aws:iam::"+otherAcct+":root"))))
					for _, o := range blockCheckOps {
						Expect(ownerOrPolicy(other, "acctacp", o)).To(Succeed(), "another account's user under both Allows, %s", o.name)
					}
				})

				// radosgw lets another account's root through a cross-account
				// check's identity side with no identity policy
				// (https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_common.cc#L1241-L1243 at v19.2.7,
				// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_common.cc#L1254-L1256 at v20.2.4),
				// and an ACL grant to the account satisfies the resource side.
				It("refuses another account's root that the ACL grants WRITE_ACP and READ_ACP, which needs no identity policy", func() {
					acct := meta.AccountOwner(ownAcct)
					f.bucket("acctgrant", acct, aclAttr(withGrant(withGrant(ownerACL(acct),
						userGrant(otherAcct, acl.PermWriteACP)), userGrant(otherAcct, acl.PermReadACP))))
					otherRoot := accountIdentity(otherAcct, "oroot", meta.IdentityRoot)
					for _, o := range blockCheckOps {
						Expect(f.eval.VerifyBucket(f.ctx, request(otherRoot, "acctgrant"), o.a, o.perm)).
							To(Succeed(), "%s, through the ACL", o.name)
						Expect(ownerOrPolicy(otherRoot, "acctgrant", o)).To(MatchError(op.ErrAccessDenied), "%s", o.name)
					}
				})

				It("keeps the checks that come before the policies", func() {
					for _, o := range blockCheckOps {
						Expect(ownerOrPolicy(alice(), "priv", o, "X-Amz-Expected-Bucket-Owner", "bob")).
							To(MatchError(op.ErrAccessDenied), "another expected owner, %s", o.name)
						err := ownerOrPolicy(alice(), "susp", o)
						Expect(err).To(MatchError(op.ErrUserSuspended), "a suspended bucket, %s", o.name)
						Expect(op.IsBeforeVerify(err)).To(BeTrue(), "a suspended bucket, %s, marked", o.name)
						member := alice()
						member.User.GroupIDs = []string{"g1"}
						Expect(ownerOrPolicy(member, "priv", o)).To(MatchError(op.ErrAccessDenied), "the owner as an iam group member, %s", o.name)
					}
					f.setAttr("", "gacp", attrPublicAccess, []byte{0xff})
					for _, o := range blockCheckOps {
						err := ownerOrPolicy(alice(), "gacp", o)
						Expect(err).To(MatchError(op.ErrAccessDenied), "a block that does not decode, %s", o.name)
						Expect(op.IsBeforeVerify(err)).To(BeTrue(), "a block that does not decode, %s, marked", o.name)
						err = ownerOrPolicy(adminOf(bob()), "gacp", o)
						Expect(err).To(MatchError(op.ErrAccessDenied), "an admin, %s", o.name)
						Expect(op.IsBeforeVerify(err)).To(BeFalse(), "an admin, %s: unmarked, which op.Run lets through", o.name)
					}
				})

				It("holds requester pays", func() {
					f.setPolicy("payer", allowOn("Allow", awsPrincipal("arn:aws:iam:::user/bob")))
					for _, o := range blockCheckOps {
						Expect(ownerOrPolicy(bob(), "payer", o)).To(MatchError(op.ErrAccessDenied), "bob without the header, %s", o.name)
						Expect(ownerOrPolicy(bob(), "payer", o, "X-Amz-Request-Payer", "requester")).To(Succeed(), "bob with it, %s", o.name)
						Expect(ownerOrPolicy(alice(), "payer", o)).To(Succeed(), "the owner, %s", o.name)
					}
				})

				It("refuses every requester of a bucket whose ACL does not decode, an admin included, before the op mask", func() {
					f.setAttr("", "gacp", meta.AttrACL, []byte{0xff})
					for _, id := range []op.Identity{alice(), adminOf(alice()), bob()} {
						for _, o := range blockCheckOps {
							err := ownerOrPolicy(id, "gacp", o)
							Expect(err).To(MatchError(op.ErrUnknown), "%s, %s", id.User.UserID, o.name)
							Expect(op.IsBeforeVerify(err)).To(BeTrue(), "%s, %s: marked, so op.Run never overrides it", id.User.UserID, o.name)
						}
					}
				})
			})

			Describe("members of IAM groups", func() {
				var gina, hugo op.Identity
				var logs *bytes.Buffer

				BeforeEach(func() {
					gina, hugo = userIdentity("", "gina"), userIdentity("", "hugo")
					gina.User.GroupIDs = []string{"g1"}
					hugo.User.GroupIDs = []string{"g1"}
					f.bucket("gb", userOwner("", "gina"), aclAttr(ownerACL(userOwner("", "gina"))))
					f.object("gb", "o", aclAttr(ownerACL(userOwner("", "gina"))), nil)

					logs = &bytes.Buffer{}
					prev := slog.Default()
					slog.SetDefault(slog.New(slog.NewJSONHandler(logs, nil)))
					DeferCleanup(func() { slog.SetDefault(prev) })
				})

				It("are refused whatever the ACLs and their own policies allow", func() {
					gb := f.record("", "gb")
					errs := []error{
						f.eval.VerifyUser(f.ctx, f.req(gina, "", ""), policy.S3ListAllMyBuckets),
						f.list(gina, "gb"),
						f.getObject(gina, "gb", "o"),
						f.getObject(gina, "pub", "x"),
						f.eval.VerifyBucketIn(f.ctx, f.req(gina, "gb", "c"), policy.S3GetObject, acl.PermRead, gb, meta.ObjKey{Name: "o"}),
						f.eval.VerifyObjectIn(f.ctx, f.req(gina, "gb", "c"), policy.S3GetObject, acl.PermRead, gb, f.state(gb, "o")),
						f.getObject(withUserPolicy(gina, doc(stmt("Allow", "", "s3:*", "*", ""))), "gb", "o"),
					}
					for i, err := range errs {
						Expect(err).To(MatchError(op.ErrAccessDenied), "check %d", i)
						Expect(op.IsBeforeVerify(err)).To(BeFalse(), "check %d: an admin's override applies", i)
					}
				})

				It("are refused a missing key's NoSuchKey, before the op mask", func() {
					err := f.getObject(gina, "gb", "nope")
					Expect(err).To(MatchError(op.ErrAccessDenied))
					Expect(op.IsBeforeVerify(err)).To(BeTrue())
					Expect(f.getObject(adminOf(gina), "gb", "nope")).To(MatchError(op.ErrNoSuchKey), "an admin")
				})

				It("meet a suspended bucket's refusal first", func() {
					f.update("", "gb", func(i *meta.BucketInfo) { i.Flags |= meta.BucketSuspended })
					Expect(f.getObject(gina, "gb", "o")).To(MatchError(op.ErrUserSuspended))
				})

				It("are logged once per user", func() {
					for range 5 {
						Expect(f.list(gina, "gb")).To(MatchError(op.ErrAccessDenied))
					}
					Expect(strings.Count(logs.String(), `"user":"gina"`)).To(Equal(1), "gina, in %s", logs)
					Expect(f.list(hugo, "gb")).To(MatchError(op.ErrAccessDenied))
					Expect(strings.Count(logs.String(), "refusing an iam group member")).To(Equal(2), "hugo too, in %s", logs)
				})

				It("leave other users alone", func() {
					Expect(f.list(alice(), "pub")).To(Succeed())
				})
			})

			Describe("explicit resources", func() {
				It("take the owner from the explicit bucket across accounts", func() {
					f.bucket("srcb", meta.AccountOwner(otherAcct), aclAttr(ownerACL(meta.AccountOwner(otherAcct))))
					src := f.record("", "srcb")
					acct := withUserPolicy(accountIdentity(ownAcct, "acct", meta.IdentityRGW),
						doc(stmt("Allow", "", "s3:GetObject", "*", "")))
					copyAs := func(id op.Identity) error {
						return f.eval.VerifyBucketIn(f.ctx, f.req(id, "acctbkt", "c"), policy.S3GetObject, acl.PermRead,
							f.record("", "srcb"), meta.ObjKey{Name: "o"})
					}
					Expect(copyAs(acct)).To(MatchError(op.ErrAccessDenied), "A's user, without B's grant")
					Expect(copyAs(accountIdentity(ownAcct, "root", meta.IdentityRoot))).
						To(MatchError(op.ErrAccessDenied), "A's root, without B's grant")
					f.setPolicy("srcb", doc(stmt("Allow", awsPrincipal("arn:aws:iam::"+ownAcct+":user/acct"),
						"s3:GetObject", "arn:aws:s3:::srcb/*", "")))
					Expect(copyAs(acct)).To(Succeed(), "with B's grant")
					Expect(src.Info.Owner.String()).To(Equal(otherAcct))
				})

				It("parse the explicit bucket's policy with its own tenant", func() {
					f.tenantBucket("t1", "src", userOwner("t1", "dave"), aclAttr(publicRead(userOwner("t1", "dave"))))
					f.setAttr("t1", "src", attrIAMPolicy, []byte(doc(stmt("Deny", `"*"`, "s3:GetObject", "arn:aws:s3:::src/private/*", ""))))
					copyKey := func(key string) error {
						return f.eval.VerifyBucketIn(f.ctx, f.req(carol(), "t2:cb", "c"), policy.S3GetObject, acl.PermRead,
							f.record("t1", "src"), meta.ObjKey{Name: key})
					}
					Expect(copyKey("private/x")).To(MatchError(op.ErrAccessDenied), "the owner's Deny")
					Expect(copyKey("public/x")).To(Succeed(), "the public grant")
				})

				It("apply either bucket's IgnorePublicAcls", func() {
					f.setAttr("", "pub", attrPublicAccess, pabAttr(acl.PublicAccessBlock{IgnorePublicACLs: true}))
					Expect(f.eval.VerifyBucketIn(f.ctx, f.req(bob(), "bobbkt", "c"), policy.S3GetObject, acl.PermRead,
						f.record("", "pub"), meta.ObjKey{Name: "x"})).To(MatchError(op.ErrAccessDenied), "the source's block")

					f.bucket("pub2", userOwner("", "alice"), aclAttr(publicRead(userOwner("", "alice"))))
					f.setAttr("", "bobbkt", attrPublicAccess, pabAttr(acl.PublicAccessBlock{IgnorePublicACLs: true}))
					Expect(f.eval.VerifyBucketIn(f.ctx, f.req(bob(), "bobbkt", "c"), policy.S3GetObject, acl.PermRead,
						f.record("", "pub2"), meta.ObjKey{Name: "x"})).To(MatchError(op.ErrAccessDenied), "the destination's block")
				})

				It("apply each RestrictPublicBuckets against its own bucket's owner", func() {
					f.setPolicy("polbkt", doc(stmt("Allow", `"*"`, "s3:GetObject", "arn:aws:s3:::polbkt/*", "")))
					copyAs := func(id op.Identity, dst string) error {
						return f.eval.VerifyBucketIn(f.ctx, f.req(id, dst, "c"), policy.S3GetObject, acl.PermRead,
							f.record("", "polbkt"), meta.ObjKey{Name: "o"})
					}
					Expect(copyAs(bob(), "bobbkt")).To(Succeed(), "no block")
					f.setAttr("", "polbkt", attrPublicAccess, pabAttr(acl.PublicAccessBlock{RestrictPublicBuckets: true}))
					Expect(copyAs(bob(), "bobbkt")).To(MatchError(op.ErrAccessDenied), "the source's block, bob not its owner")
					Expect(copyAs(alice(), "bobbkt")).To(Succeed(), "the source's owner")
				})

				It("give an object without an ACL the explicit bucket owner's default", func() {
					f.object("priv", "noacl", nil, nil)
					src := f.record("", "priv")
					Expect(f.eval.VerifyObjectIn(f.ctx, f.req(bob(), "bobbkt", "c"), policy.S3GetObject, acl.PermRead,
						src, f.state(src, "noacl"))).To(MatchError(op.ErrAccessDenied), "bob")
					Expect(f.eval.VerifyObjectIn(f.ctx, f.req(alice(), "bobbkt", "c"), policy.S3GetObject, acl.PermRead,
						src, f.state(src, "noacl"))).To(Succeed(), "alice, the source's owner")
				})

				It("compare x-amz-expected-bucket-owner with the request's bucket", func() {
					copyWith := func(owner string) error {
						return f.eval.VerifyBucketIn(f.ctx, f.req(bob(), "bobbkt", "c", "X-Amz-Expected-Bucket-Owner", owner),
							policy.S3GetObject, acl.PermRead, f.record("", "pub"), meta.ObjKey{Name: "x"})
					}
					Expect(copyWith("bob")).To(Succeed(), "naming the destination's owner")
					Expect(copyWith("alice")).To(MatchError(op.ErrAccessDenied), "naming the source's owner")
				})

				It("refuse unmarked when the request's bucket's block does not decode", func() {
					f.setAttr("", "bobbkt", attrPublicAccess, []byte{0xff})
					pub := f.record("", "pub")
					for _, err := range []error{
						f.eval.VerifyBucketIn(f.ctx, f.req(adminOf(bob()), "bobbkt", "c"), policy.S3GetObject, acl.PermRead,
							pub, meta.ObjKey{Name: "x"}),
						f.eval.VerifyObjectIn(f.ctx, f.req(adminOf(bob()), "bobbkt", "c"), policy.S3GetObject, acl.PermRead,
							pub, f.state(pub, "x")),
					} {
						Expect(err).To(MatchError(op.ErrAccessDenied))
						Expect(op.IsBeforeVerify(err)).To(BeFalse(), "unmarked: %v", err)
					}
				})

				It("let an admin copy from a suspended bucket", func() {
					src := f.record("", "susp")
					Expect(f.eval.VerifyBucketIn(f.ctx, f.req(adminOf(alice()), "bobbkt", "c"), policy.S3GetObject, acl.PermRead,
						src, meta.ObjKey{Name: "o"})).To(Succeed(), "bucket form")
					Expect(f.eval.VerifyObjectIn(f.ctx, f.req(adminOf(alice()), "bobbkt", "c"), policy.S3GetObject, acl.PermRead,
						src, f.state(src, "o"))).To(Succeed(), "object form")
				})

				It("allow a copy of a source object whose ACL grants the requester READ", func() {
					src := f.record("", "priv")
					Expect(f.eval.VerifyObjectIn(f.ctx, f.req(bob(), "bobbkt", "c"), policy.S3GetObject, acl.PermRead,
						src, f.state(src, "shared"))).To(Succeed(), "shared grants bob READ")
					Expect(f.eval.VerifyObjectIn(f.ctx, f.req(bob(), "bobbkt", "c"), policy.S3GetObject, acl.PermRead,
						src, f.state(src, "o"))).To(MatchError(op.ErrAccessDenied), "o does not")
				})

				It("take requester pays from the request's bucket", func() {
					Expect(f.eval.VerifyBucketIn(f.ctx, f.req(bob(), "payer", "c"), policy.S3GetObject, acl.PermRead,
						f.record("", "pub"), meta.ObjKey{Name: "x"})).To(MatchError(op.ErrAccessDenied), "into a bucket bob must pay for")
					Expect(f.eval.VerifyBucketIn(f.ctx, f.req(bob(), "bobbkt", "c"), policy.S3GetObject, acl.PermRead,
						f.record("", "payer"), meta.ObjKey{Name: "o"})).To(Succeed(), "from one")
				})

				It("check DeleteObjects' keys against the bucket's ACL", func() {
					priv := f.record("", "priv")
					Expect(f.eval.VerifyBucketIn(f.ctx, f.req(alice(), "priv", ""), policy.S3DeleteObject, acl.PermWrite,
						priv, meta.ObjKey{Name: "a"})).To(Succeed(), "alice")
					Expect(f.eval.VerifyBucketIn(f.ctx, f.req(bob(), "priv", ""), policy.S3DeleteObject, acl.PermWrite,
						priv, meta.ObjKey{Name: "a"})).To(MatchError(op.ErrAccessDenied), "bob")
				})

				It("use the bucket ARN for an empty key", func() {
					listIn := func() error {
						return f.eval.VerifyBucketIn(f.ctx, f.req(bob(), "bobbkt", ""), policy.S3ListBucket, acl.PermRead,
							f.record("", "priv"), meta.ObjKey{})
					}
					f.setPolicy("priv", doc(stmt("Allow", awsPrincipal("arn:aws:iam:::user/bob"), "s3:ListBucket", "arn:aws:s3:::priv/*", "")))
					Expect(listIn()).To(MatchError(op.ErrAccessDenied), "a policy on the objects")
					f.setPolicy("priv", doc(stmt("Allow", awsPrincipal("arn:aws:iam:::user/bob"), "s3:ListBucket", "arn:aws:s3:::priv", "")))
					Expect(listIn()).To(Succeed(), "a policy on the bucket")
				})

				Describe("a missing source object", func() {
					var src *op.BucketRecord

					BeforeEach(func() {
						src = f.record("", "priv")
					})

					copyMissing := func(id op.Identity) error {
						return f.eval.VerifyObjectIn(f.ctx, f.req(id, "bobbkt", "c"), policy.S3GetObject, acl.PermRead,
							src, f.state(src, "public/nope"))
					}

					It("is NoSuchKey only to a requester who may list the source, unmarked", func() {
						f.setPolicy("priv", doc(stmt("Allow", awsPrincipal("arn:aws:iam:::user/bob"), "s3:GetObject", "arn:aws:s3:::priv/*", "")))
						src = f.record("", "priv")
						err := copyMissing(bob())
						Expect(err).To(MatchError(op.ErrAccessDenied), "GetObject without ListBucket")
						Expect(op.IsBeforeVerify(err)).To(BeFalse())

						f.setPolicy("priv", doc(stmt("Allow", awsPrincipal("arn:aws:iam:::user/bob"), "s3:ListBucket",
							"arn:aws:s3:::priv", `{"StringLike": {"s3:prefix": "public/*"}}`)))
						src = f.record("", "priv")
						Expect(copyMissing(bob())).To(MatchError(op.ErrNoSuchKey), "ListBucket on the prefix")
					})

					It("is NoSuchKey to an admin, unmarked", func() {
						err := copyMissing(adminOf(bob()))
						Expect(err).To(MatchError(op.ErrNoSuchKey))
						Expect(op.IsBeforeVerify(err)).To(BeFalse())
					})

					It("is UserSuspended first in a suspended bucket", func() {
						src = f.record("", "susp")
						Expect(copyMissing(alice())).To(MatchError(op.ErrUserSuspended))
					})
				})
			})
		})
	}

	Describe("tag conditions", func() {
		bobOn := func(action, resource, cond string) string {
			return doc(stmt("Allow", awsPrincipal("arn:aws:iam:::user/bob"), action, resource, cond))
		}

		BeforeEach(func() {
			alice := userOwner("", "alice")
			f.bucket("tagbkt", alice, aclAttr(ownerACL(alice)))
			f.setAttr("", "tagbkt", tags.Attr, encodeTags("team", "a"))
			f.object("tagbkt", "o", aclAttr(ownerACL(alice)), encodeTags("team", "b", "env", "prod"))
			f.bucket("plain", alice, aclAttr(ownerACL(alice)))
		})

		It("read an object's tags as s3:ExistingObjectTag", func() {
			f.setPolicy("priv", bobOn("s3:GetObject", "arn:aws:s3:::priv/*", `{"StringEquals": {"s3:ExistingObjectTag/env": "prod"}}`))
			Expect(f.getObject(bob(), "priv", "tagged")).To(Succeed(), "tagged")
			Expect(f.getObject(bob(), "priv", "o")).To(MatchError(op.ErrAccessDenied), "untagged")
		})

		It("read a bucket's tags as s3:ResourceTag", func() {
			cond := `{"StringEquals": {"s3:ResourceTag/team": "a"}}`
			f.setPolicy("tagbkt", bobOn("s3:ListBucket", "arn:aws:s3:::tagbkt", cond))
			f.setPolicy("plain", bobOn("s3:ListBucket", "arn:aws:s3:::plain", cond))
			Expect(f.list(bob(), "tagbkt")).To(Succeed(), "tagged bucket")
			Expect(f.list(bob(), "plain")).To(MatchError(op.ErrAccessDenied), "untagged bucket")
		})

		It("read a PUT's tags as s3:RequestObjectTag", func() {
			f.setPolicy("priv", bobOn("s3:PutObject", "arn:aws:s3:::priv/*", `{"StringEquals": {"s3:RequestObjectTag/env": "prod"}}`))
			Expect(f.putObject(bob(), "priv", "x", "X-Amz-Tagging", "env=prod")).To(Succeed(), "with the tag")
			Expect(f.putObject(bob(), "priv", "x")).To(MatchError(op.ErrAccessDenied), "without")
		})

		It("decide PutObjectTagging's s3:ResourceTag by the bucket and s3:ExistingObjectTag by the object", func() {
			put := func() error {
				r := f.req(bob(), "tagbkt", "o")
				r.Method = http.MethodPut
				return f.eval.VerifyObject(f.ctx, r, policy.S3PutObjectTagging, acl.PermWrite)
			}
			f.setPolicy("tagbkt", bobOn("s3:PutObjectTagging", "arn:aws:s3:::tagbkt/*", `{"StringEquals": {"s3:ResourceTag/team": "a"}}`))
			Expect(put()).To(Succeed(), "the bucket's team")
			f.setPolicy("tagbkt", bobOn("s3:PutObjectTagging", "arn:aws:s3:::tagbkt/*", `{"StringEquals": {"s3:ResourceTag/team": "b"}}`))
			Expect(put()).To(MatchError(op.ErrAccessDenied), "the object's team")
			f.setPolicy("tagbkt", bobOn("s3:PutObjectTagging", "arn:aws:s3:::tagbkt/*", `{"StringEquals": {"s3:ExistingObjectTag/env": "prod"}}`))
			Expect(put()).To(Succeed(), "the object's env")
		})

		Describe("DeleteObject", func() {
			var objects *opfakes.FakeObjectStore

			// use has f's store, which panics where f has none, answer the
			// evaluator's stats.
			use := func(fx *fixture) {
				f = fx
				objects = &opfakes.FakeObjectStore{}
				objects.StatObjectStub = f.store.StatObject
				f.env.Objects = objects
				f.object("priv", "prot", aclAttr(ownerACL(userOwner("", "alice"))), encodeTags("protected", "true"))
			}
			BeforeEach(func() { use(f) })

			del := func(key string) error {
				r := f.req(alice(), "priv", key)
				r.Method, r.ObjState = http.MethodDelete, nil
				return f.eval.VerifyBucket(f.ctx, r, policy.S3DeleteObject, acl.PermWrite)
			}

			It("reads the tags of the object it deletes", func() {
				use(newFixture(denc.Squid))
				f.setPolicy("priv", doc(stmt("Deny", `"*"`, "s3:DeleteObject", "arn:aws:s3:::priv/*",
					`{"StringEquals": {"s3:ExistingObjectTag/protected": "true"}}`)))
				Expect(del("prot")).To(MatchError(op.ErrAccessDenied), "a protected object")
				Expect(del("o")).To(Succeed(), "an untagged one")
				Expect(objects.StatObjectCallCount()).To(Equal(2))
			})

			It("reads no object when no policy names a tag", func() {
				Expect(del("prot")).To(Succeed())
				Expect(objects.StatObjectCallCount()).To(BeZero())
			})

			It("reuses the state its op loaded for the key when a follow resolved it to a version, but not another name's", func() {
				use(newFixture(denc.Squid))
				f.setPolicy("priv", doc(stmt("Deny", `"*"`, "s3:DeleteObject", "arn:aws:s3:::priv/*",
					`{"StringEquals": {"s3:ExistingObjectTag/protected": "true"}}`)))
				loaded := func(key meta.ObjKey) error {
					r := f.req(alice(), "priv", "prot")
					r.Method = http.MethodDelete
					r.ObjState.Key = key
					return f.eval.VerifyBucket(f.ctx, r, policy.S3DeleteObject, acl.PermWrite)
				}
				Expect(loaded(meta.ObjKey{Name: "prot", Instance: "v1"})).To(MatchError(op.ErrAccessDenied))
				Expect(objects.StatObjectCallCount()).To(BeZero(), "StatObject's state of a key named without an instance carries its current version's key")
				Expect(loaded(meta.ObjKey{Name: "other", Instance: "v1"})).To(MatchError(op.ErrAccessDenied))
				Expect(objects.StatObjectCallCount()).To(Equal(1), "a state of another name is not the key's")
			})
		})

		It("give PutObject the bucket's tags and never the object's", func() {
			f.setPolicy("tagbkt", bobOn("s3:PutObject", "arn:aws:s3:::tagbkt/*", `{"StringEquals": {"s3:ExistingObjectTag/env": "prod"}}`))
			Expect(f.putObject(bob(), "tagbkt", "o")).To(MatchError(op.ErrAccessDenied), "s3:ExistingObjectTag")
			f.setPolicy("tagbkt", bobOn("s3:PutObject", "arn:aws:s3:::tagbkt/*", `{"StringEquals": {"s3:ResourceTag/team": "a"}}`))
			Expect(f.putObject(bob(), "tagbkt", "o")).To(Succeed(), "s3:ResourceTag")
		})

		It("give an object write's checks of the ACL and tags it sets the bucket's tags and never the object's", func() {
			for _, a := range []policy.Action{policy.S3PutObjectAcl, policy.S3PutObjectTagging} {
				check := func() error {
					r := f.req(alice(), "tagbkt", "o")
					r.Method = http.MethodPut
					return f.eval.VerifyBucket(f.ctx, r, a, acl.PermNone)
				}
				deny := func(cond string) {
					f.setPolicy("tagbkt", doc(stmt("Deny", `"*"`, a.String(), "arn:aws:s3:::tagbkt/*", cond)))
				}
				deny(`{"StringEquals": {"s3:ResourceTag/team": "a"}}`)
				Expect(check()).To(MatchError(op.ErrAccessDenied), a.String()+" under the bucket's team")
				deny(`{"StringEquals": {"s3:ResourceTag/team": "b"}}`)
				Expect(check()).To(Succeed(), a.String()+" under another team")
				deny(`{"StringEquals": {"s3:ExistingObjectTag/env": "prod"}}`)
				Expect(check()).To(Succeed(), a.String()+" under the object's env, which a write does not read")
			}
		})

		It("decide a copy source by the source object's tags", func() {
			f = newFixture(denc.Squid)
			f.setPolicy("priv", bobOn("s3:GetObject", "arn:aws:s3:::priv/*", `{"StringEquals": {"s3:ExistingObjectTag/env": "prod"}}`))
			copyKey := func(key string) error {
				r := f.req(bob(), "bobbkt", "c", "X-Amz-Copy-Source", "priv/"+key)
				r.Method = http.MethodPut
				return f.eval.VerifyBucketIn(f.ctx, r, policy.S3GetObject, acl.PermRead, f.record("", "priv"), meta.ObjKey{Name: key})
			}
			Expect(copyKey("tagged")).To(Succeed(), "tagged")
			Expect(copyKey("o")).To(MatchError(op.ErrAccessDenied), "untagged")
			copyPart := func(key string) error {
				src := f.record("", "priv")
				return f.eval.VerifyObjectIn(f.ctx, f.req(bob(), "bobbkt", "c"), policy.S3GetObject, acl.PermRead, src, f.state(src, key))
			}
			Expect(copyPart("tagged")).To(Succeed(), "UploadPartCopy, tagged")
			Expect(copyPart("o")).To(MatchError(op.ErrAccessDenied), "UploadPartCopy, untagged")
		})

		It("decide ListParts by the tags of the object under the upload's key, not by the upload's head it loaded", func() {
			f = newFixture(denc.Squid)
			f.setPolicy("priv", doc(stmt("Deny", `"*"`, "s3:ListMultipartUploadParts", "arn:aws:s3:::priv/*",
				`{"StringEquals": {"s3:ExistingObjectTag/env": "prod"}}`)))
			listParts := func(key string, uploadTags []byte) error {
				r := f.req(alice(), "priv", key)
				r.ObjState = &op.ObjectState{Bucket: r.BucketRec, Key: r.Object, Exists: true, Attrs: map[string][]byte{
					meta.AttrACL: aclAttr(ownerACL(userOwner("", "alice"))), tags.Attr: uploadTags,
				}}
				return f.eval.VerifyObject(f.ctx, r, policy.S3ListMultipartUploadParts, acl.PermRead)
			}
			Expect(listParts("tagged", encodeTags("env", "dev"))).To(MatchError(op.ErrAccessDenied), "a tagged object")
			Expect(listParts("o", encodeTags("env", "prod"))).To(Succeed(), "an untagged one, whatever the upload carries")
		})

		Describe("that cannot be read", func() {
			var objects *opfakes.FakeObjectStore

			// use is DeleteObject's.
			use := func(fx *fixture) {
				f = fx
				objects = &opfakes.FakeObjectStore{}
				objects.StatObjectStub = f.store.StatObject
				f.env.Objects = objects
				f.object("priv", "badtags", aclAttr(ownerACL(userOwner("", "alice"))), []byte{0xff, '&'})
				f.setPolicy("priv", doc(stmt("Deny", `"*"`, "s3:DeleteObject", "arn:aws:s3:::priv/*",
					`{"StringEquals": {"s3:ExistingObjectTag/protected": "true"}}`)))
			}
			BeforeEach(func() { use(f) })

			del := func(key string) error {
				r := f.req(alice(), "priv", key)
				r.Method, r.ObjState = http.MethodDelete, nil
				return f.eval.VerifyBucket(f.ctx, r, policy.S3DeleteObject, acl.PermWrite)
			}

			It("refuse the request when a policy names a tag and the read fails", func() {
				objects.StatObjectReturns(nil, errors.New("rados: input/output error"))
				err := del("o")
				Expect(err).To(MatchError(op.ErrInternalError))
				Expect(op.IsBeforeVerify(err)).To(BeFalse())
			})

			It("refuse the request when a policy names a tag and the tag set does not decode", func() {
				use(newFixture(denc.Squid))
				Expect(del("badtags")).To(MatchError(op.ErrInternalError), "a delete")
				Expect(f.getObject(alice(), "priv", "badtags")).To(MatchError(op.ErrInternalError),
					"a GET: rgw_check_policy_condition judges the need over every statement")
				f.setPolicy("priv", doc(stmt("Allow", `"*"`, "s3:ListBucket", "arn:aws:s3:::priv", "")))
				Expect(f.getObject(alice(), "priv", "badtags")).To(Succeed(), "no policy names a tag")
			})

			It("never match the stat's own error", func() {
				objects.StatObjectReturns(nil, fmt.Errorf("head: %w", op.ErrAccessDenied))
				err := del("o")
				Expect(err).To(MatchError(op.ErrInternalError))
				Expect(errors.Is(err, op.ErrAccessDenied)).To(BeFalse(), "got %v", err)
			})

			It("leave the ACL ops alone when no policy names a tag", func() {
				alice := userOwner("", "alice")
				f.setAttr("", "plain", tags.Attr, []byte{0xff, '&'})
				f.object("plain", "badtags", aclAttr(ownerACL(alice)), []byte{0xff, '&'})
				r := f.req(userIdentity("", "alice"), "plain", "badtags")
				r.Method = http.MethodPut
				Expect(f.eval.VerifyObject(f.ctx, r, policy.S3PutObjectAcl, acl.PermWriteACP)).To(Succeed(), "PutObjectAcl")
				r = f.req(userIdentity("", "alice"), "plain", "")
				r.Method = http.MethodPut
				Expect(f.eval.VerifyBucket(f.ctx, r, policy.S3PutBucketAcl, acl.PermWriteACP)).To(Succeed(), "PutBucketAcl")
			})

			It("refuse the request when the bucket's tag set does not decode", func() {
				f.setAttr("", "plain", tags.Attr, []byte{0xff, '&'})
				f.setPolicy("plain", bobOn("s3:ListBucket", "arn:aws:s3:::plain", `{"StringEquals": {"s3:ResourceTag/team": "a"}}`))
				Expect(f.list(bob(), "plain")).To(MatchError(op.ErrInternalError))
			})

			It("add no keys for a missing object, whether the stat reports it or fails with NoSuchKey", func() {
				use(newFixture(denc.Squid))
				Expect(del("nope")).To(Succeed(), "a state that does not exist")
				objects.StatObjectReturns(nil, fmt.Errorf("head: %w", op.ErrNoSuchKey))
				Expect(del("nope")).To(Succeed(), "NoSuchKey")
			})

			It("read nothing when no policy names a tag", func() {
				f.setPolicy("priv", doc(stmt("Allow", `"*"`, "s3:GetObject", "arn:aws:s3:::priv/*", "")))
				objects.StatObjectReturns(nil, errors.New("rados: input/output error"))
				Expect(del("o")).To(Succeed())
				Expect(objects.StatObjectCallCount()).To(BeZero())
			})
		})

		DescribeTable("give the retention and legal-hold ops' checks, made with no ACL grant, the tags of the version they loaded",
			func(a policy.Action) {
				f.object("priv", "held", aclAttr(ownerACL(userOwner("", "alice"))), encodeTags("legal", "hold"))
				f.setPolicy("priv", doc(stmt("Deny", `"*"`, a.String(), "arn:aws:s3:::priv/*",
					`{"StringEquals": {"s3:ExistingObjectTag/legal": "hold"}}`)))
				check := func(key string, loaded bool) error {
					r := f.req(alice(), "priv", key)
					r.Method = http.MethodPut
					if !loaded {
						r.ObjState = nil
					}
					return f.eval.VerifyBucketOwnerOrPolicy(f.ctx, r, a, acl.PermFor(a))
				}
				Expect(check("held", true)).To(MatchError(op.ErrAccessDenied), "a held object")
				Expect(check("o", true)).To(Succeed(), "another")
				if a != policy.S3BypassGovernanceRetention {
					Expect(check("held", false)).To(Succeed(), "a write's lock headers, whose op loads no version, add no tags")
				}
			},
			Entry("s3:PutObjectRetention", policy.S3PutObjectRetention),
			Entry("s3:BypassGovernanceRetention", policy.S3BypassGovernanceRetention),
			Entry("s3:PutObjectLegalHold", policy.S3PutObjectLegalHold),
		)
	})

	Describe("tag conditions on Tentacle", func() {
		BeforeEach(func() {
			f = newLoadedFixture(denc.Tentacle)
			alice := userOwner("", "alice")
			f.bucket("tagbkt", alice, aclAttr(ownerACL(alice)))
			f.setAttr("", "tagbkt", tags.Attr, encodeTags("team", "a"))
			f.bucket("plain", alice, aclAttr(ownerACL(alice)))
		})

		DescribeTable("give the bucket logging ops the bucket's tags",
			func(action policy.Action, name string) {
				for _, b := range []string{"tagbkt", "plain"} {
					f.setPolicy(b, doc(stmt("Deny", `"*"`, name, "arn:aws:s3:::"+b, `{"StringEquals": {"s3:ResourceTag/team": "a"}}`)))
				}
				check := func(b string) error {
					r := f.req(alice(), b, "")
					r.Method = http.MethodPut
					return f.eval.VerifyBucket(f.ctx, r, action, acl.PermFor(action))
				}
				Expect(check("tagbkt")).To(MatchError(op.ErrAccessDenied), "a tagged bucket")
				Expect(check("plain")).To(Succeed(), "an untagged one")
			},
			Entry("PutBucketLogging, rgw_rest_bucket_logging.cc:197-208", policy.S3PutBucketLogging, "s3:PutBucketLogging"),
			Entry("PostBucketLogging, rgw_rest_bucket_logging.cc:401-406", policy.S3PostBucketLogging, "s3:PostBucketLogging"),
		)

		It("give a replication GET's GetObjectVersionForReplication check the object's tags", func() {
			f.object("priv", "held", aclAttr(ownerACL(userOwner("", "alice"))), encodeTags("legal", "hold"))
			f.setPolicy("priv", doc(stmt("Deny", `"*"`, "s3:GetObjectVersionForReplication", "arn:aws:s3:::priv/*",
				`{"StringEquals": {"s3:ExistingObjectTag/legal": "hold"}}`)))
			get := func(key string) error {
				return f.eval.VerifyObject(f.ctx, f.req(alice(), "priv", key), policy.S3GetObjectVersionForReplication, acl.PermRead)
			}
			Expect(get("held")).To(MatchError(op.ErrAccessDenied), "a held object")
			Expect(get("o")).To(Succeed(), "another")
		})
	})

	Describe("ListAllMyBuckets and CreateBucket", func() {
		It("let an anonymous requester list but not create", func() {
			Expect(f.eval.VerifyUser(f.ctx, f.req(anon(), "", ""), policy.S3ListAllMyBuckets)).To(Succeed(), "list")
			r := f.req(anon(), "nb", "")
			r.Method = http.MethodPut
			Expect(f.eval.VerifyUser(f.ctx, r, policy.S3CreateBucket)).To(MatchError(op.ErrAccessDenied), "create")
		})
	})

	It("refuses a bucket check on a request that names no bucket", func() {
		Expect(f.eval.VerifyBucket(f.ctx, f.req(alice(), "", ""), policy.S3ListBucket, acl.PermRead)).
			To(MatchError(op.ErrAccessDenied))
	})

	Describe("under op.Run", func() {
		var executed bool

		run := func(r *op.Request, mask uint32) error {
			executed = false
			return op.Run(f.ctx, &writeOp{mask: mask, executed: &executed}, r)
		}

		It("answers a suspended bucket ahead of the op mask", func() {
			ro := alice()
			ro.OpMask = op.OpTypeRead
			r := f.req(ro, "susp", "x")
			r.Method = http.MethodPut
			Expect(run(r, op.OpTypeWrite)).To(MatchError(op.ErrUserSuspended))
		})

		It("refuses an admin whose stored user policy does not decode", func() {
			bad := adminOf(alice())
			bad.Attrs = map[string][]byte{attrUserPolicy: []byte("garbage")}
			r := f.req(bad, "priv", "x")
			r.Method = http.MethodPut
			Expect(run(r, op.OpTypeWrite)).To(MatchError(op.ErrAccessDenied))
			Expect(executed).To(BeFalse())
		})

		It("lets an admin past an ACL's denial", func() {
			f = newFixture(denc.Squid)
			r := f.req(adminOf(bob()), "priv", "x")
			r.Method = http.MethodPut
			Expect(run(r, op.OpTypeWrite)).To(Succeed())
			Expect(executed).To(BeTrue())
		})
	})

	Describe("GetObjectAttributes", func() {
		var r *op.Request

		attrs := func(id op.Identity, key string) error {
			r = f.req(id, "priv", key)
			return (&op.GetObjectAttributes{}).VerifyPermission(f.ctx, r)
		}

		Context("on Tentacle", func() {
			BeforeEach(func() {
				f = newFixture(denc.Tentacle)
			})

			It("refuses under an explicit Deny of s3:GetObject, though s3:GetObjectAttributes is allowed", func() {
				f.setPolicy("priv", doc(
					stmt("Deny", awsPrincipal("arn:aws:iam:::user/bob"), "s3:GetObject", "arn:aws:s3:::priv/*", ""),
					stmt("Allow", awsPrincipal("arn:aws:iam:::user/bob"), "s3:GetObjectAttributes", "arn:aws:s3:::priv/*", "")))
				err := attrs(bob(), "shared")
				Expect(err).To(MatchError(op.ErrAccessDenied))
				Expect(op.IsBeforeVerify(err)).To(BeFalse(), "unmarked")
			})

			It("serves an ACL READ grantee, whose READ satisfies both actions, until a Deny of s3:GetObjectAttributes", func() {
				Expect(attrs(bob(), "shared")).To(Succeed())
				f.setPolicy("priv", doc(stmt("Deny", awsPrincipal("arn:aws:iam:::user/bob"), "s3:GetObjectAttributes", "arn:aws:s3:::priv/*", "")))
				Expect(f.getObject(bob(), "priv", "shared")).To(Succeed(), "s3:GetObject is still allowed")
				err := attrs(bob(), "shared")
				Expect(err).To(MatchError(op.ErrAccessDenied))
				Expect(op.IsBeforeVerify(err)).To(BeFalse(), "unmarked")
			})

			It("refuses under a Deny of s3:* or s3:Get*", func() {
				for _, action := range []string{"s3:*", "s3:Get*"} {
					f.setPolicy("priv", doc(stmt("Deny", `"*"`, action, "arn:aws:s3:::priv/*", "")))
					Expect(attrs(bob(), "shared")).To(MatchError(op.ErrAccessDenied), action)
				}
			})

			It("answers a missing object from the first arm, marked", func() {
				err := attrs(bob(), "nope")
				Expect(err).To(MatchError(op.ErrAccessDenied))
				Expect(op.IsBeforeVerify(err)).To(BeTrue())
			})

			It("evaluates existing-object-tag conditions on the second action", func() {
				f.setPolicy("priv", doc(
					stmt("Allow", awsPrincipal("arn:aws:iam:::user/bob"), "s3:GetObject", "arn:aws:s3:::priv/*", ""),
					stmt("Allow", awsPrincipal("arn:aws:iam:::user/bob"), "s3:GetObjectAttributes",
						"arn:aws:s3:::priv/*", `{"StringEquals": {"s3:ExistingObjectTag/env": "prod"}}`)))
				Expect(attrs(bob(), "tagged")).To(Succeed(), "tagged")
				Expect(attrs(bob(), "o")).To(MatchError(op.ErrAccessDenied), "untagged")
			})
		})

		It("refuses on Squid under a Deny of s3:*, whatever the object ACL grants", func() {
			f = newFixture(denc.Squid)
			f.setPolicy("priv", doc(stmt("Deny", `"*"`, "s3:*", "arn:aws:s3:::priv/*", "")))
			Expect(attrs(bob(), "shared")).To(MatchError(op.ErrAccessDenied))
		})
	})
})

// writeOp is an op that checks s3:PutObject on its bucket, as RGWPutObj does.
type writeOp struct {
	mask     uint32
	executed *bool
}

func (*writeOp) Name() string                                 { return "put_obj" }
func (*writeOp) Action() policy.Action                        { return policy.S3PutObject }
func (o *writeOp) OpMask() uint32                             { return o.mask }
func (*writeOp) Init(context.Context, *op.Request) error      { return nil }
func (o *writeOp) Execute(context.Context, *op.Request) error { *o.executed = true; return nil }
func (*writeOp) Complete(context.Context, *op.Request)        {}

func (*writeOp) VerifyPermission(ctx context.Context, r *op.Request) error {
	return op.VerifyBucketPermission(ctx, r, policy.S3PutObject, acl.PermWrite)
}
