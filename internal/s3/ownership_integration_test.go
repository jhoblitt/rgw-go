//go:build integration

package s3_test

import (
	"context"
	"crypto/md5" //nolint:gosec // S3's ETag
	"encoding/hex"
	"errors"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jhoblitt/rgw-go/internal/acl"
	"github.com/jhoblitt/rgw-go/internal/authz"
	"github.com/jhoblitt/rgw-go/internal/denc"
	"github.com/jhoblitt/rgw-go/internal/driver"
	"github.com/jhoblitt/rgw-go/internal/meta"
	"github.com/jhoblitt/rgw-go/internal/op"
	"github.com/jhoblitt/rgw-go/internal/s3"
	"github.com/jhoblitt/rgw-go/internal/tags"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephlink"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephsite"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephtest"
	"github.com/jhoblitt/rgw-go/internal/testutil/rgwpause"
	"github.com/jhoblitt/rgw-go/internal/testutil/signtest"
)

// ownWorld is a gateway on a site of the spec's own, alice's bucket plain,
// whose ACL is her private default, and bob's bucket bobs, which holds his
// object o. Its requests are authorized by the policy evaluator.
type ownWorld struct {
	store      *cephsite.Store
	h          func(who op.Identity, body io.Reader, bodyErr error) *s3.Handler
	alice, bob op.Identity
}

// ownControls is where a bucket's ownership controls are.
const ownControls = "/plain?ownershipControls"

func newOwnWorld(ctx context.Context) *ownWorld {
	GinkgoHelper()
	store := cephsite.New(ctx, cephsite.Config{})
	w := &ownWorld{store: store, h: ownGateway(store), alice: ownUser(store, "alice"), bob: ownUser(store, "bob")}
	Expect(w.do(w.alice, http.MethodPut, "/plain", "")).To(Equal(ownOK))
	Expect(w.do(w.bob, http.MethodPut, "/bobs", "")).To(Equal(ownOK))
	Expect(w.do(w.bob, http.MethodPut, "/bobs/o", "x")).To(Equal(ownOK))
	return w
}

// ownGateway serves store's requests as who, whom it takes for authenticated.
// A body that is not nil is served in place of the request's, and ends in
// bodyErr, as the authenticator's verifying reader ends one that is not what
// was signed.
func ownGateway(store *cephsite.Store) func(who op.Identity, body io.Reader, bodyErr error) *s3.Handler {
	env := store.Env()
	env.Authz, env.Metrics = authz.New(authz.DefaultConfig(cephlink.Release())), op.NopMetrics{}
	env.Now, env.HostID = time.Now, "4155-default-default"
	return func(who op.Identity, body io.Reader, bodyErr error) *s3.Handler {
		return s3.NewHandler(env, s3.AuthenticatorFunc(func(_ context.Context, r *http.Request, _ op.PayloadForms) (*op.AuthResult, error) {
			res := &op.AuthResult{Identity: who}
			if body != nil {
				res.Body, res.ContentLength = io.MultiReader(body, ownErrReader{bodyErr}), r.ContentLength
			}
			return res, nil
		}), s3.Config{TransIDSuffix: "-4155-default", ServerHeader: "Ceph Object Gateway"})
	}
}

// ownErrReader fails every read with err, io.EOF when it is nil.
type ownErrReader struct{ err error }

func (e ownErrReader) Read([]byte) (int, error) {
	if e.err == nil {
		return 0, io.EOF
	}
	return 0, e.err
}

// ownSecret is the secret of each user's access key, whose id is the user's.
const ownSecret = "secret"

func ownUser(store *cephsite.Store, id string) op.Identity {
	GinkgoHelper()
	info := meta.NewUserInfo()
	info.UserID, info.DisplayName = meta.UserID{ID: id}, strings.ToUpper(id)
	info.AccessKeys = map[string]meta.AccessKey{id: {ID: id, Secret: ownSecret, Active: true}}
	rec := store.AddUser(info)
	return op.Identity{User: &rec.Info, Owner: meta.UserOwner(rec.Info.UserID), OpMask: op.OpTypeAll}
}

// send serves a request of who's; hdr alternates header names and values.
func (w *ownWorld) send(who op.Identity, method, target, body string, hdr ...string) *httptest.ResponseRecorder {
	var b io.Reader
	if body != "" {
		b = strings.NewReader(body)
	}
	rec := serveReq(w.h(who, nil, nil), method, target, b, hdr...)
	GinkgoWriter.Printf("%s %s %v as %s: %d %s\n", method, target, hdr, who.Owner, rec.Code, rec.Body.String())
	return rec
}

// ownAnswer is a response's status and its error's code, "" for none.
type ownAnswer struct {
	Status int
	Code   string
}

var (
	ownOK           = ownAnswer{http.StatusOK, ""}
	ownGone         = ownAnswer{http.StatusNoContent, ""}
	ownDenied       = ownAnswer{http.StatusForbidden, "AccessDenied"}
	ownNoACLs       = ownAnswer{http.StatusBadRequest, "AccessControlListNotSupported"}
	ownACLNotOwners = ownAnswer{http.StatusBadRequest, "InvalidBucketAclWithObjectOwnership"}
	ownNoSetting    = ownAnswer{http.StatusNotFound, "OwnershipControlsNotFoundError"}
	ownNoBucket     = ownAnswer{http.StatusNotFound, "NoSuchBucket"}
)

func ownAnswerOf(rec *httptest.ResponseRecorder) ownAnswer {
	_, after, _ := strings.Cut(rec.Body.String(), "<Error><Code>")
	code, _, _ := strings.Cut(after, "</Code>")
	return ownAnswer{rec.Code, code}
}

func (w *ownWorld) do(who op.Identity, method, target, body string, hdr ...string) ownAnswer {
	return ownAnswerOf(w.send(who, method, target, body, hdr...))
}

// bucket is the record stored for name, nil when there is no such bucket.
func (w *ownWorld) bucket(ctx context.Context, name string) *op.BucketRecord {
	GinkgoHelper()
	rec, err := w.store.GetBucketUncached(ctx, "", name)
	if errors.Is(err, op.ErrNoSuchBucket) {
		return nil
	}
	Expect(err).NotTo(HaveOccurred())
	return rec
}

// setting is the setting stored on plain, nil without one.
func (w *ownWorld) setting(ctx context.Context) []byte {
	GinkgoHelper()
	return w.bucket(ctx, "plain").Attrs[acl.AttrOwnershipControls]
}

// objectACL is the ACL stored with plain's object key.
func (w *ownWorld) objectACL(ctx context.Context, key string) acl.Policy {
	GinkgoHelper()
	st, err := w.store.StatObject(ctx, w.bucket(ctx, "plain"), meta.ObjKey{Name: key})
	Expect(err).NotTo(HaveOccurred())
	d := denc.NewDecoder(st.Attrs[meta.AttrACL])
	p := acl.DecodePolicy(d)
	Expect(d.Err()).NotTo(HaveOccurred())
	return p
}

// allow has plain's policy allow bob actions on the bucket and its objects.
func (w *ownWorld) allow(actions ...string) {
	GinkgoHelper()
	Expect(w.do(w.alice, http.MethodPut, "/plain?policy", `{"Version":"2012-10-17","Statement":[{"Effect":"Allow",`+
		`"Principal":{"AWS":"arn:aws:iam:::user/bob"},"Action":["`+strings.Join(actions, `","`)+`"],`+
		`"Resource":["arn:aws:s3:::plain","arn:aws:s3:::plain/*"]}]}`)).To(Equal(ownGone))
}

// begin has bob begin an upload of plain's object key and put its one part, x.
func (w *ownWorld) begin(key string, hdr ...string) (id string, answer ownAnswer) {
	GinkgoHelper()
	rec := w.send(w.bob, http.MethodPost, "/plain/"+key+"?uploads", "", hdr...)
	_, after, _ := strings.Cut(rec.Body.String(), "<UploadId>")
	id, _, _ = strings.Cut(after, "</UploadId>")
	if id != "" {
		Expect(w.do(w.bob, http.MethodPut, "/plain/"+key+"?partNumber=1&uploadId="+id, "x")).To(Equal(ownOK))
	}
	return id, ownAnswerOf(rec)
}

// complete has bob complete the upload id of plain's object key.
func (w *ownWorld) complete(key, id string) {
	GinkgoHelper()
	sum := md5.Sum([]byte("x")) //nolint:gosec // the ETag S3 gives a part
	Expect(w.do(w.bob, http.MethodPost, "/plain/"+key+"?uploadId="+id, "<CompleteMultipartUpload><Part><PartNumber>1</PartNumber><ETag>"+
		hex.EncodeToString(sum[:])+"</ETag></Part></CompleteMultipartUpload>")).To(Equal(ownOK))
}

// ownDoc is the document that names the setting name, as an SDK sends it and
// v21.1.2 writes it.
func ownDoc(name string) string {
	return `<OwnershipControls xmlns="http://s3.amazonaws.com/doc/2006-03-01/"><Rule><ObjectOwnership>` +
		name + `</ObjectOwnership></Rule></OwnershipControls>`
}

// ownStored is own's attr, v21.1.2's byte inside ENCODE_START(1, 1)
// (https://github.com/ceph/ceph/blob/v21.1.2/src/rgw/rgw_object_ownership.cc#L77-L82 at v21.1.2).
func ownStored(own acl.Ownership) []byte { return []byte{1, 1, 1, 0, 0, 0, byte(own)} }

// ownEach has an entry for each setting.
var ownEach = []TableEntry{
	Entry("BucketOwnerEnforced", acl.BucketOwnerEnforced),
	Entry("BucketOwnerPreferred", acl.BucketOwnerPreferred),
	Entry("ObjectWriter", acl.ObjectWriter),
}

var _ = Describe("the bucket ownership controls routes", cephtest.CheckCluster, func() {
	var w *ownWorld
	BeforeEach(func(ctx SpecContext) { w = newOwnWorld(ctx) })

	// expectEmpty checks rec is status with no body and no type. A 204's
	// length is net/http's to drop.
	expectEmpty := func(rec *httptest.ResponseRecorder, status int) {
		GinkgoHelper()
		Expect(rec.Code).To(Equal(status), rec.Body.String())
		Expect(rec.Body.String()).To(BeEmpty())
		Expect(rec.Header()).NotTo(HaveKey("Content-Type"))
	}

	DescribeTable("store a setting in v21.1.2's form, answer it, and remove it, the bucket's other attrs untouched",
		func(ctx SpecContext, own acl.Ownership) {
			w.allow("s3:GetObject")
			before := w.bucket(ctx, "plain").Attrs
			for range 2 { // over none, and over itself
				expectEmpty(w.send(w.alice, http.MethodPut, ownControls, ownDoc(own.String())), http.StatusOK)
			}
			after := w.bucket(ctx, "plain").Attrs
			Expect(after).To(HaveKeyWithValue(acl.AttrOwnershipControls, ownStored(own)))
			delete(after, acl.AttrOwnershipControls)
			Expect(after).To(Equal(before))

			rec := w.send(w.alice, http.MethodGet, ownControls, "")
			Expect(rec.Code).To(Equal(http.StatusOK))
			Expect(rec.Header().Get("Content-Type")).To(Equal("application/xml"))
			Expect(rec.Body.String()).To(Equal(`<?xml version="1.0" encoding="UTF-8"?>` + ownDoc(own.String())))

			for range 2 { // the setting, and none
				expectEmpty(w.send(w.alice, http.MethodDelete, ownControls, ""), http.StatusNoContent)
				Expect(w.bucket(ctx, "plain").Attrs).To(Equal(before), "the bucket itself among them")
			}
			rec = w.send(w.alice, http.MethodGet, ownControls, "")
			Expect(ownAnswerOf(rec)).To(Equal(ownNoSetting))
			Expect(rec.Body.String()).To(ContainSubstring("<Message>The bucket ownership controls were not found</Message>"))
		}, ownEach)

	It("replace one setting with another, and one that does not decode", func(ctx SpecContext) {
		for _, own := range []acl.Ownership{acl.ObjectWriter, acl.BucketOwnerEnforced, acl.BucketOwnerPreferred} {
			Expect(w.do(w.alice, http.MethodPut, ownControls, ownDoc(own.String()))).To(Equal(ownOK))
			Expect(w.setting(ctx)).To(Equal(ownStored(own)))
		}
		Expect(w.store.PutBucketAttrs(ctx, w.bucket(ctx, "plain"), map[string][]byte{acl.AttrOwnershipControls: {0xff}}, nil)).To(Succeed())
		Expect(w.do(w.alice, http.MethodGet, ownControls, "")).To(Equal(ownAnswer{http.StatusInternalServerError, "UnknownError"}))
		Expect(w.do(w.alice, http.MethodPut, ownControls, ownDoc("ObjectWriter"))).To(Equal(ownOK))
		Expect(w.setting(ctx)).To(Equal(ownStored(acl.ObjectWriter)))
	})

	It("answer a missing bucket 404 NoSuchBucket, and create none", func(ctx SpecContext) {
		for _, method := range []string{http.MethodGet, http.MethodPut, http.MethodDelete} {
			body := &ownCounter{r: strings.NewReader(ownDoc("ObjectWriter"))}
			Expect(ownAnswerOf(serveReq(w.h(w.alice, nil, nil), method, "/missing?ownershipControls", body))).To(Equal(ownNoBucket), method)
			Expect(body.n).To(BeZero(), "%s read the body", method)
		}
		Expect(w.bucket(ctx, "missing")).To(BeNil())
	})

	Describe("refuse a requester that is not the bucket's owner", func() {
		// refused checks each of the three is refused to who, its body
		// unread, and leaves the setting.
		refused := func(ctx context.Context, who op.Identity) {
			GinkgoHelper()
			before := w.setting(ctx)
			for _, method := range []string{http.MethodGet, http.MethodPut, http.MethodDelete} {
				body := &ownCounter{r: strings.NewReader(ownDoc("ObjectWriter"))}
				Expect(ownAnswerOf(serveReq(w.h(who, nil, nil), method, ownControls, body))).To(Equal(ownDenied), "%s as %s", method, who.Owner)
				Expect(body.n).To(BeZero(), "%s read the body", method)
			}
			Expect(w.setting(ctx)).To(Equal(before))
		}

		It("another user's and the anonymous user's", func(ctx SpecContext) {
			Expect(w.do(w.alice, http.MethodPut, ownControls, ownDoc("BucketOwnerPreferred"))).To(Equal(ownOK))
			refused(ctx, w.bob)
			refused(ctx, op.Anonymous())
		})
		It("whatever the bucket's ACL grants it, as v21.1.2 does not", func(ctx SpecContext) {
			Expect(w.do(w.alice, http.MethodPut, "/plain?acl", "", "Content-Length", "0", "X-Amz-Grant-Full-Control", `id="alice", id="bob"`)).To(Equal(ownOK))
			Expect(w.do(w.bob, http.MethodGet, "/plain?acl", "")).To(Equal(ownOK), "what the grant does give")
			refused(ctx, w.bob)
		})
		It("unless a policy allows it, each action alone", func(ctx SpecContext) {
			w.allow("s3:PutBucketOwnershipControls")
			Expect(w.do(w.bob, http.MethodPut, ownControls, ownDoc("BucketOwnerPreferred"))).To(Equal(ownOK))
			Expect(w.setting(ctx)).To(Equal(ownStored(acl.BucketOwnerPreferred)))
			Expect(w.do(w.bob, http.MethodGet, ownControls, "")).To(Equal(ownDenied))
			Expect(w.do(w.bob, http.MethodDelete, ownControls, "")).To(Equal(ownGone))
			Expect(w.setting(ctx)).To(BeNil())
			w.allow("s3:GetBucketOwnershipControls")
			Expect(w.do(w.bob, http.MethodGet, ownControls, "")).To(Equal(ownNoSetting))
			Expect(w.do(w.bob, http.MethodPut, ownControls, ownDoc("BucketOwnerPreferred"))).To(Equal(ownDenied))
			Expect(w.do(w.bob, http.MethodDelete, ownControls, "")).To(Equal(ownDenied))
		})
	})

	It("store nothing for a body they refuse", func(ctx SpecContext) {
		Expect(w.do(w.alice, http.MethodPut, ownControls, ownDoc("BucketOwnerEnforced"))).To(Equal(ownOK))
		for _, body := range []string{"<", "<OwnershipControls/>", ownDoc("ObjectWriters")} {
			Expect(w.do(w.alice, http.MethodPut, ownControls, body)).To(Equal(ownAnswer{http.StatusBadRequest, "MalformedXML"}), body)
		}
		Expect(w.do(w.alice, http.MethodPut, ownControls, "")).To(Equal(ownAnswer{http.StatusLengthRequired, "MissingContentLength"}))
		body := ownDoc("ObjectWriter")
		tampered := w.h(w.alice, strings.NewReader(body), op.ErrContentSHA256Mismatch)
		Expect(ownAnswerOf(serveReq(tampered, http.MethodPut, ownControls, strings.NewReader(body)))).
			To(Equal(ownAnswer{http.StatusBadRequest, "XAmzContentSHA256Mismatch"}), "a document whole, and not the one that was signed")
		Expect(w.setting(ctx)).To(Equal(ownStored(acl.BucketOwnerEnforced)))
	})

	It("take BucketOwnerEnforced over a private bucket ACL alone", func(ctx SpecContext) {
		for _, canned := range []string{"public-read", "authenticated-read"} {
			Expect(w.do(w.alice, http.MethodPut, "/plain?acl", "", "Content-Length", "0", "X-Amz-Acl", canned)).To(Equal(ownOK))
			Expect(w.do(w.alice, http.MethodPut, ownControls, ownDoc("BucketOwnerEnforced"))).To(Equal(ownACLNotOwners), canned)
			Expect(w.setting(ctx)).To(BeNil())
			Expect(w.do(w.alice, http.MethodPut, ownControls, ownDoc("BucketOwnerPreferred"))).To(Equal(ownOK), canned)
			Expect(w.do(w.alice, http.MethodDelete, ownControls, "")).To(Equal(ownGone))
		}
		Expect(w.do(w.alice, http.MethodPut, "/plain?acl", "", "Content-Length", "0", "X-Amz-Acl", "private")).To(Equal(ownOK))
		Expect(w.do(w.alice, http.MethodPut, ownControls, ownDoc("BucketOwnerEnforced"))).To(Equal(ownOK))
	})
})

// ownCounter counts what is read of r.
type ownCounter struct {
	r io.Reader
	n int
}

func (c *ownCounter) Read(p []byte) (int, error) {
	n, err := c.r.Read(p)
	c.n += n
	return n, err
}

var _ = Describe("CreateBucket with x-amz-object-ownership", cephtest.CheckCluster, func() {
	const header = "X-Amz-Object-Ownership"
	var w *ownWorld
	BeforeEach(func(ctx SpecContext) { w = newOwnWorld(ctx) })

	DescribeTable("creates the bucket with the setting it names, beside a private ACL",
		func(ctx SpecContext, own acl.Ownership) {
			for name, hdr := range map[string][]string{"plainly": nil, "privately": {"X-Amz-Acl", "private"}} {
				Expect(w.do(w.alice, http.MethodPut, "/"+name, "", append(hdr, header, own.String())...)).To(Equal(ownOK))
				Expect(w.bucket(ctx, name).Attrs).To(HaveKeyWithValue(acl.AttrOwnershipControls, ownStored(own)), name)
				Expect(w.send(w.alice, http.MethodGet, "/"+name+"?ownershipControls", "").Body.String()).To(HaveSuffix(ownDoc(own.String())))
			}
		}, ownEach)

	It("creates none for a value it refuses, or for BucketOwnerEnforced beside a public ACL", func(ctx SpecContext) {
		Expect(w.bucket(ctx, "plain").Attrs).NotTo(HaveKey(acl.AttrOwnershipControls), "a bucket created without the header")
		for _, v := range []string{"", "objectwriter", "BucketOwnerEnforced,ObjectWriter"} {
			Expect(w.do(w.alice, http.MethodPut, "/fresh", "", header, v)).To(Equal(ownAnswer{http.StatusBadRequest, "InvalidArgument"}), strconv.Quote(v))
		}
		Expect(w.do(w.alice, http.MethodPut, "/fresh", "", header, "BucketOwnerEnforced", "X-Amz-Acl", "public-read")).To(Equal(ownACLNotOwners))
		Expect(w.bucket(ctx, "fresh")).To(BeNil())
		Expect(w.do(w.alice, http.MethodPut, "/fresh", "", header, "BucketOwnerPreferred", "X-Amz-Acl", "public-read")).To(Equal(ownOK))
	})

	It("needs s3:PutBucketOwnershipControls from a requester's own policy", func(ctx SpecContext) {
		allowed := func(action string) op.Identity {
			who, e := w.alice, denc.NewEncoder()
			denc.EncodeMap(e, map[string]string{"p": `{"Version":"2012-10-17","Statement":[` +
				`{"Effect":"Allow","Action":"s3:CreateBucket","Resource":"*"},{"Effect":"Deny","NotAction":` + action + `,"Resource":"*"}]}`},
				(*denc.Encoder).String, (*denc.Encoder).String)
			who.Attrs = map[string][]byte{meta.AttrPrefix + "user-policy": e.Bytes()}
			return who
		}
		create := allowed(`"s3:CreateBucket"`)
		Expect(w.do(create, http.MethodPut, "/fresh", "", header, "ObjectWriter")).To(Equal(ownDenied))
		Expect(w.bucket(ctx, "fresh")).To(BeNil())
		Expect(w.do(create, http.MethodPut, "/without", "")).To(Equal(ownOK))
		Expect(w.do(allowed(`["s3:CreateBucket","s3:PutBucketOwnershipControls"]`), http.MethodPut, "/fresh", "", header, "ObjectWriter")).To(Equal(ownOK))
	})

	It("leaves the setting of a bucket that exists", func(ctx SpecContext) {
		Expect(w.do(w.alice, http.MethodPut, ownControls, ownDoc("BucketOwnerEnforced"))).To(Equal(ownOK))
		w.send(w.alice, http.MethodPut, "/plain", "", header, "ObjectWriter")
		w.send(w.alice, http.MethodPut, "/plain", "")
		Expect(w.do(w.bob, http.MethodPut, "/plain", "", header, "ObjectWriter")).To(Equal(ownAnswer{http.StatusConflict, "BucketAlreadyExists"}))
		Expect(w.setting(ctx)).To(Equal(ownStored(acl.BucketOwnerEnforced)))
	})
})

// A setting written through the route decides each request that follows, as
// docs/differences.md, "rgw-go stores and enforces ownership controls a floor
// radosgw ignores", says.
var _ = Describe("a bucket's object ownership, set through its route", cephtest.CheckCluster, func() {
	const full = "bucket-owner-full-control"
	var w *ownWorld
	BeforeEach(func(ctx SpecContext) {
		w = newOwnWorld(ctx)
		w.allow("s3:PutObject", "s3:PutObjectAcl")
	})
	set := func(own acl.Ownership) {
		GinkgoHelper()
		Expect(w.do(w.alice, http.MethodPut, ownControls, ownDoc(own.String()))).To(Equal(ownOK))
	}

	DescribeTable("decides whose the objects are that were there, and what their ACLs grant",
		func(ctx SpecContext, own acl.Ownership) {
			enforced := own == acl.BucketOwnerEnforced
			Expect(w.do(w.bob, http.MethodPut, "/plain/bobs", "x")).To(Equal(ownOK))
			Expect(w.do(w.alice, http.MethodPut, "/plain/gift", "x", "X-Amz-Grant-Full-Control", `id="alice", id="bob"`)).To(Equal(ownOK))
			Expect(w.do(w.alice, http.MethodPut, "/plain/public", "x", "X-Amz-Acl", "public-read")).To(Equal(ownOK))
			upload, answer := w.begin("up")
			Expect(answer).To(Equal(ownOK))

			// byACLs is the answer where the ACLs decide, and enforced the one
			// under BucketOwnerEnforced.
			type request struct {
				who              op.Identity
				method, target   string
				hdr              []string
				byACLs, enforced ownAnswer
			}
			requests := []request{
				{w.bob, http.MethodGet, "/plain/bobs", nil, ownOK, ownDenied},
				{w.alice, http.MethodGet, "/plain/bobs", nil, ownDenied, ownOK},
				{w.bob, http.MethodGet, "/plain/gift", nil, ownOK, ownDenied},
				{w.alice, http.MethodGet, "/plain/gift", nil, ownOK, ownOK},
				{op.Anonymous(), http.MethodGet, "/plain/public", nil, ownOK, ownDenied},
				{op.Anonymous(), http.MethodHead, "/plain/public", nil, ownOK, ownDenied},
				{w.bob, http.MethodGet, "/plain/bobs?acl", nil, ownOK, ownDenied},
				{w.alice, http.MethodGet, "/plain/bobs?acl", nil, ownDenied, ownOK},
				{w.bob, http.MethodGet, "/plain/bobs?tagging", nil, ownOK, ownDenied},
				{w.alice, http.MethodPut, "/plain/copy", []string{"X-Amz-Copy-Source", "/plain/bobs"}, ownDenied, ownOK},
				{w.bob, http.MethodGet, "/plain/up?uploadId=" + upload, nil, ownOK, ownDenied},
				{w.alice, http.MethodGet, "/plain/up?uploadId=" + upload, nil, ownDenied, ownOK},
				{w.bob, http.MethodGet, "/plain", nil, ownDenied, ownDenied},
				{w.alice, http.MethodPut, "/plain?acl", []string{"Content-Length", "0", "X-Amz-Acl", "private"}, ownOK, ownNoACLs},
				{w.alice, http.MethodPut, "/plain/gift?acl", []string{"Content-Length", "0", "X-Amz-Acl", full}, ownOK, ownNoACLs},
			}
			check := func(when string, enforced bool) {
				GinkgoHelper()
				for _, r := range requests {
					want := r.byACLs
					if enforced {
						want = r.enforced
					}
					Expect(w.do(r.who, r.method, r.target, "", r.hdr...)).To(Equal(want), "%s: %s %s as %s", when, r.method, r.target, r.who.Owner)
				}
			}
			// The last request replaces the gift's ACL, so the others go first,
			// with the setting and once it is gone.
			requests, last := requests[:len(requests)-1], requests[len(requests)-1]
			check("before", false)
			set(own)
			check("with the setting", enforced)
			if enforced {
				acls := w.send(w.alice, http.MethodGet, "/plain/gift?acl", "").Body.String()
				Expect(acls).To(ContainSubstring("<ID>alice</ID>"))
				Expect(acls).NotTo(ContainSubstring("bob"), "the ACL shown is the one that decides")
			}
			Expect(w.do(w.alice, http.MethodDelete, ownControls, "")).To(Equal(ownGone))
			check("without it again", false)
			set(own)
			requests = []request{last}
			check("the object's ACL", enforced)
		}, ownEach)

	DescribeTable("decides the ACL a write may ask for, and whose the new object is",
		func(ctx SpecContext, own acl.Ownership) {
			alices, bobs := acl.DefaultPolicy(w.alice.Owner, "ALICE"), acl.DefaultPolicy(w.bob.Owner, "BOB")
			set(own)
			writes := map[string]func(hdr ...string) ownAnswer{
				"put": func(hdr ...string) ownAnswer { return w.do(w.bob, http.MethodPut, "/plain/put", "x", hdr...) },
				"copy": func(hdr ...string) ownAnswer {
					return w.do(w.bob, http.MethodPut, "/plain/copy", "", append([]string{"X-Amz-Copy-Source", "/bobs/o"}, hdr...)...)
				},
				"upload": func(hdr ...string) ownAnswer {
					id, answer := w.begin("upload", hdr...)
					if id != "" {
						w.complete("upload", id)
					}
					return answer
				},
			}
			for key, write := range writes {
				Expect(write()).To(Equal(ownOK), key)
				switch own {
				case acl.BucketOwnerEnforced:
					Expect(w.objectACL(ctx, key)).To(Equal(alices), key)
				default:
					Expect(w.objectACL(ctx, key)).To(Equal(bobs), key)
				}

				Expect(write("X-Amz-Acl", full)).To(Equal(ownOK), key)
				switch own {
				case acl.ObjectWriter:
					Expect(w.objectACL(ctx, key).Owner.ID.String()).To(Equal("bob"), key)
				default:
					Expect(w.objectACL(ctx, key)).To(Equal(alices), "%s: the writer keeps no grant", key)
				}

				before := w.objectACL(ctx, key)
				for _, hdr := range [][]string{{"X-Amz-Acl", "public-read"}, {"X-Amz-Grant-Read", `id="alice"`}, {"X-Amz-Acl", "private"}} {
					switch own {
					case acl.BucketOwnerEnforced:
						Expect(write(hdr...)).To(Equal(ownNoACLs), "%s %v", key, hdr)
						Expect(w.objectACL(ctx, key)).To(Equal(before), "%s %v: nothing written", key, hdr)
					default:
						Expect(write(hdr...)).To(Equal(ownOK), "%s %v", key, hdr)
						Expect(w.objectACL(ctx, key).Owner.ID.String()).To(Equal("bob"), "%s %v", key, hdr)
					}
				}
			}
		}, ownEach)

	It("keeps what was written under BucketOwnerEnforced its owner's once the setting is gone, an upload begun before it included", func(ctx SpecContext) {
		id, answer := w.begin("up", "X-Amz-Acl", "public-read")
		Expect(answer).To(Equal(ownOK))
		set(acl.BucketOwnerEnforced)
		w.complete("up", id)
		Expect(w.do(w.bob, http.MethodPut, "/plain/new", "x")).To(Equal(ownOK))
		Expect(w.do(w.alice, http.MethodDelete, ownControls, "")).To(Equal(ownGone))
		for _, key := range []string{"up", "new"} {
			Expect(w.do(w.alice, http.MethodGet, "/plain/"+key, "")).To(Equal(ownOK), key)
			Expect(w.do(w.bob, http.MethodGet, "/plain/"+key, "")).To(Equal(ownDenied), key)
			Expect(w.do(op.Anonymous(), http.MethodGet, "/plain/"+key, "")).To(Equal(ownDenied), key)
		}
	})

	It("takes nothing from a bucket ACL stored beside BucketOwnerEnforced, as a floor radosgw's PutBucketAcl leaves one", func(ctx SpecContext) {
		set(acl.BucketOwnerEnforced)
		open := acl.DefaultPolicy(w.alice.Owner, "ALICE")
		open.ACL.AddGrant(acl.Grant{Type: acl.GranteeCanonUser, ID: meta.ParseOwner("bob"), Name: "BOB", Permission: acl.PermFullControl})
		open.ACL.AddGrant(acl.Grant{Type: acl.GranteeGroup, Group: acl.GroupAllUsers, Permission: acl.PermRead | acl.PermWrite})
		Expect(w.store.PutBucketAttrs(ctx, w.bucket(ctx, "plain"), map[string][]byte{meta.AttrACL: encodeACL(open)}, nil)).To(Succeed())
		asked := func(want ownAnswer) {
			GinkgoHelper()
			for _, who := range []op.Identity{w.bob, op.Anonymous()} {
				Expect(w.do(who, http.MethodGet, "/plain", "")).To(Equal(want), "%s lists", who.Owner)
			}
			Expect(w.do(w.bob, http.MethodGet, "/plain?acl", "")).To(Equal(want))
			Expect(w.do(op.Anonymous(), http.MethodPut, "/plain/new", "x")).To(Equal(want))
		}
		asked(ownDenied)
		Expect(w.do(w.alice, http.MethodGet, "/plain", "")).To(Equal(ownOK))
		Expect(w.do(w.alice, http.MethodDelete, ownControls, "")).To(Equal(ownGone))
		asked(ownOK)
	})

	It("holds on another gateway that has read the bucket before", func(ctx SpecContext) {
		store, err := w.store.Site.Open(ctx, nil, driver.Options{})
		Expect(err).NotTo(HaveOccurred())
		other := &ownWorld{store: store, h: ownGateway(store)}
		Expect(w.do(w.alice, http.MethodPut, "/plain/public", "x", "X-Amz-Acl", "public-read")).To(Equal(ownOK))
		read := func() ownAnswer { return other.do(op.Anonymous(), http.MethodGet, "/plain/public", "") }
		Expect(read()).To(Equal(ownOK))
		set(acl.BucketOwnerEnforced)
		Eventually(read).WithTimeout(10 * time.Second).WithPolling(10 * time.Millisecond).Should(Equal(ownDenied))
		Expect(other.do(w.bob, http.MethodPut, "/plain/new", "x", "X-Amz-Acl", "private")).To(Equal(ownNoACLs))
		Expect(w.do(w.alice, http.MethodDelete, ownControls, "")).To(Equal(ownGone))
		Eventually(read).WithTimeout(10 * time.Second).WithPolling(10 * time.Millisecond).Should(Equal(ownOK))
	})
})

// aliceSends sends the gateway at url a request that alice signs, over HTTP;
// hdr alternates header names and values.
func aliceSends(ctx context.Context, url, method, target, body string, hdr ...string) *httptest.ResponseRecorder {
	GinkgoHelper()
	req, err := http.NewRequestWithContext(ctx, method, url+target, strings.NewReader(body))
	Expect(err).NotTo(HaveOccurred())
	const unsigned = "UNSIGNED-PAYLOAD"
	req.Header.Set("X-Amz-Content-Sha256", unsigned)
	for i := 0; i < len(hdr); i += 2 {
		req.Header.Set(hdr[i], hdr[i+1])
	}
	Expect(signtest.Sign(ctx, req, aws.Credentials{AccessKeyID: "alice", SecretAccessKey: ownSecret}, unsigned, "us-east-1")).To(Succeed())
	resp, err := http.DefaultClient.Do(req)
	Expect(err).NotTo(HaveOccurred())
	defer resp.Body.Close() //nolint:errcheck // read to its end below
	rec := httptest.NewRecorder()
	maps.Copy(rec.Header(), resp.Header)
	rec.WriteHeader(resp.StatusCode)
	_, err = io.Copy(rec, resp.Body)
	Expect(err).NotTo(HaveOccurred())
	GinkgoWriter.Printf("%s: %s %s %v: %d %s\n", url, method, target, hdr, rec.Code, rec.Body.String())
	return rec
}

var _ = Describe("object ownership beside a radosgw on the same site", cephtest.CheckCluster, func() {
	var (
		w   *ownWorld
		url string
	)
	BeforeEach(func(ctx SpecContext) {
		w = newOwnWorld(ctx)
		url = rgwpause.Start(ctx, w.store).URL
	})

	// radosgw is the radosgw's answer to a request of alice's, and its body.
	radosgw := func(ctx context.Context, method, target, body string, hdr ...string) (ownAnswer, string) {
		GinkgoHelper()
		rec := aliceSends(ctx, url, method, target, body, hdr...)
		return ownAnswerOf(rec), rec.Body.String()
	}

	// answers is the answer alone.
	answers := func(ctx context.Context, method, target, body string, hdr ...string) ownAnswer {
		GinkgoHelper()
		answer, _ := radosgw(ctx, method, target, body, hdr...)
		return answer
	}

	It("keeps a setting through radosgw's PutBucketAcl and PutBucketTagging, and answers it", func(ctx SpecContext) {
		Expect(answers(ctx, http.MethodGet, "/plain?acl", "")).To(Equal(ownOK), "radosgw has the bucket in its cache")
		for _, c := range []struct {
			own    acl.Ownership
			canned string
		}{{acl.BucketOwnerEnforced, "public-read"}, {acl.BucketOwnerPreferred, "authenticated-read"}, {acl.ObjectWriter, "public-read"}} {
			own := c.own
			Expect(w.do(w.alice, http.MethodPut, ownControls, ownDoc(own.String()))).To(Equal(ownOK))
			before := w.bucket(ctx, "plain").Attrs

			Expect(answers(ctx, http.MethodPut, "/plain?acl", "", "X-Amz-Acl", c.canned)).To(Equal(ownOK))
			Expect(w.setting(ctx)).To(Equal(ownStored(own)), "after PutBucketAcl")
			Expect(answers(ctx, http.MethodPut, "/plain?tagging", "<Tagging><TagSet><Tag><Key>own</Key><Value>"+own.String()+
				"</Value></Tag></TagSet></Tagging>")).To(Equal(ownOK))
			after := w.bucket(ctx, "plain").Attrs
			Expect(after).To(HaveKeyWithValue(acl.AttrOwnershipControls, ownStored(own)), "after PutBucketTagging")
			for _, attr := range []string{meta.AttrACL, tags.Attr} {
				Expect(after[attr]).NotTo(Equal(before[attr]), "radosgw wrote %s", attr)
			}

			// A gateway that has read nothing before answers from what is stored.
			store, err := w.store.Site.Open(ctx, nil, driver.Options{})
			Expect(err).NotTo(HaveOccurred())
			rec := (&ownWorld{store: store, h: ownGateway(store)}).send(w.alice, http.MethodGet, ownControls, "")
			Expect(rec.Code).To(Equal(http.StatusOK))
			Expect(rec.Body.String()).To(HaveSuffix(ownDoc(own.String())))
		}
	})

	// docs/ceph-upstream-bugs.md, "radosgw serves bucket configuration requests
	// it has no op for as ListObjects, CreateBucket and DeleteBucket, deleting
	// an empty bucket".
	It("keeps an empty bucket whose controls are removed, which radosgw deletes", func(ctx SpecContext) {
		Expect(w.do(w.alice, http.MethodPut, ownControls, ownDoc("ObjectWriter"))).To(Equal(ownOK))
		Expect(w.do(w.alice, http.MethodDelete, ownControls, "")).To(Equal(ownGone))
		Expect(w.bucket(ctx, "plain")).NotTo(BeNil(), "after rgw-go's DELETE")

		answer, body := radosgw(ctx, http.MethodGet, ownControls, "")
		Expect(answer).To(Equal(ownOK))
		Expect(body).To(ContainSubstring("<ListBucketResult"))
		Expect(answers(ctx, http.MethodPut, ownControls, ownDoc("ObjectWriter"))).To(Equal(ownAnswer{http.StatusBadRequest, "InvalidArgument"}))
		Expect(w.setting(ctx)).To(BeNil())
		Expect(answers(ctx, http.MethodPut, "/free?ownershipControls", "")).To(Equal(ownOK))
		Expect(w.bucket(ctx, "free")).NotTo(BeNil(), "after radosgw's PUT with no body")

		Expect(answers(ctx, http.MethodDelete, ownControls, "")).To(Equal(ownGone))
		Expect(w.bucket(ctx, "plain")).To(BeNil(), "after radosgw's DELETE")
	})
})
