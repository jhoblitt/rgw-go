//go:build integration

package s3_test

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jhoblitt/rgw-go/internal/acl"
	"github.com/jhoblitt/rgw-go/internal/denc"
	"github.com/jhoblitt/rgw-go/internal/meta"
	"github.com/jhoblitt/rgw-go/internal/op"
	"github.com/jhoblitt/rgw-go/internal/radosclient"
	"github.com/jhoblitt/rgw-go/internal/s3"
	"github.com/jhoblitt/rgw-go/internal/tags"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephlink"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephtap"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephtest"
)

// taggingDoc is a Tagging document of n tags, k0=v0 onwards.
func taggingDoc(n int) string {
	var b strings.Builder
	b.WriteString("<Tagging><TagSet>")
	for i := range n {
		fmt.Fprintf(&b, "<Tag><Key>k%d</Key><Value>v%d</Value></Tag>", i, i)
	}
	b.WriteString("</TagSet></Tagging>")
	return b.String()
}

// undefinedTaggings are Tagging documents that hold what S3 does not define.
// radosgw drops it, so it reads those under another root, and those whose only
// Tag is misspelled or misplaced, as an empty tag set.
var undefinedTaggings = map[string]string{
	"a misspelled root":         "<Taging><TagSet><Tag><Key>b</Key><Value>2</Value></Tag></TagSet></Taging>",
	"a bare TagSet":             "<TagSet><Tag><Key>b</Key><Value>2</Value></Tag></TagSet>",
	"a prefixed root":           `<s3:Tagging xmlns:s3="http://s3.amazonaws.com/doc/2006-03-01/"><s3:TagSet/></s3:Tagging>`,
	"a Tagging inside the root": "<Foo><Tagging><TagSet/></Tagging></Foo>",
	"another root, empty":       "<Foo/>",

	"a misspelled Tag alone":          "<Tagging><TagSet><Tg><Key>b</Key><Value>2</Value></Tg></TagSet></Tagging>",
	"a misspelled Tag beside a Tag":   "<Tagging><TagSet><Tag><Key>b</Key><Value>2</Value></Tag><Tg><Key>c</Key><Value>3</Value></Tg></TagSet></Tagging>",
	"a Tag beside the TagSet":         "<Tagging><TagSet/><Tag><Key>b</Key><Value>2</Value></Tag></Tagging>",
	"a second TagSet":                 "<Tagging><TagSet/><TagSet><Tag><Key>b</Key><Value>2</Value></Tag></TagSet></Tagging>",
	"a second Value":                  "<Tagging><TagSet><Tag><Key>b</Key><Value>2</Value><Value>3</Value></Tag></TagSet></Tagging>",
	"an unknown element beside a Key": "<Tagging><TagSet><Tag><Key>b</Key><Value>2</Value><Other/></Tag></TagSet></Tagging>",
	"text in the TagSet":              "<Tagging><TagSet>b=2</TagSet></Tagging>",
}

var _ = Describe("object put_acls", cephtest.CheckCluster, func() {
	var w *writeWorld
	BeforeEach(func(ctx SpecContext) { w = newWriteWorld(ctx, cephlink.Release()) })

	aclDoc := func(owner string, grants ...string) string {
		return `<AccessControlPolicy xmlns="http://s3.amazonaws.com/doc/2006-03-01/"><Owner><ID>` + owner +
			`</ID></Owner><AccessControlList>` + strings.Join(grants, "") + `</AccessControlList></AccessControlPolicy>`
	}
	userGrant := func(id, perm string) string {
		return `<Grant><Grantee xmlns:xsi="http://www.w3.org/2001/XMLSchema-instance" xsi:type="CanonicalUser"><ID>` + id +
			`</ID></Grantee><Permission>` + perm + `</Permission></Grant>`
	}
	private := func() acl.Policy { return acl.DefaultPolicy(meta.UserOwner(w.alice.Info.UserID), "Alice") }
	storedACL := func(ctx context.Context) acl.Policy {
		GinkgoHelper()
		p, err := op.ObjectACLFor(ctx, w.stat(ctx, "src"), w.bucket(ctx))
		Expect(err).NotTo(HaveOccurred())
		return p
	}

	It("applies a canned ACL and answers 200 with no body", func(ctx SpecContext) {
		expectEmptyXML(w.send(w.alice, http.MethodPut, "/plain/src?acl", "", "x-amz-acl", "public-read", "Content-Length", "0"), 200)
		Expect(w.send(w.alice, http.MethodGet, "/plain/src?acl", "").Body.String()).To(ContainSubstring(allUsersRead))
	})
	It("applies a bucket-owner canned ACL at object scope, which a bucket's ACL ignores", func(ctx SpecContext) {
		w.grantBob(ctx, acl.PermWrite)
		Expect(w.send(w.bob, http.MethodPut, "/plain/bobs", "x").Code).To(Equal(200))
		expectEmptyXML(w.send(w.bob, http.MethodPut, "/plain/bobs?acl", "", "x-amz-acl", "bucket-owner-read", "Content-Length", "0"), 200)
		p, err := op.ObjectACLFor(ctx, w.stat(ctx, "bobs"), w.bucket(ctx))
		Expect(err).NotTo(HaveOccurred())
		Expect(p.ACL.Grants).To(ContainElement(SatisfyAll(HaveField("Grant.ID.String()", "alice"), HaveField("Grant.Permission", acl.PermRead))),
			"the bucket owner's READ, rgw_rest_s3.cc:3640-3644 at v19.2.6 clears it only for a bucket")
	})
	It("applies an AccessControlPolicy document, keeping the object's other attrs", func(ctx SpecContext) {
		before := w.stat(ctx, "src")
		expectEmptyXML(w.send(w.alice, http.MethodPut, "/plain/src?acl", aclDoc("alice", userGrant("alice", "FULL_CONTROL"), userGrant("bob", "READ"))), 200)
		Expect(storedACL(ctx).ACL.Grants).To(ContainElement(HaveField("Grant.ID.String()", "bob")))
		Expect(w.stat(ctx, "src").ETag).To(Equal(before.ETag))
		Expect(w.send(w.bob, http.MethodGet, "/plain/src", "").Code).To(Equal(200), "bob may now read the object")
	})
	It("reads a chunked document whole", func(ctx SpecContext) {
		doc := aclDoc("alice", userGrant("alice", "FULL_CONTROL"), userGrant("bob", "READ"))
		expectEmptyXML(serveReq(w.handler(w.alice), http.MethodPut, "/plain/src?acl", io.MultiReader(strings.NewReader(doc))), 200)
		Expect(storedACL(ctx).ACL.Grants).To(ContainElement(HaveField("Grant.ID.String()", "bob")))
	})
	It("refuses a body past rgw_max_put_param_size as MalformedXML with radosgw's message", func(ctx SpecContext) {
		rec := w.send(w.alice, http.MethodPut, "/plain/src?acl", strings.Repeat("x", 2<<20))
		expectError(rec, 400, "MalformedXML")
		Expect(rec.Body.String()).To(ContainSubstring("<Message>The XML you provided was larger than the maximum 1048576 bytes allowed.</Message>"),
			"rgw_op.cc:5830-5837 at v19.2.6")
		w.conf["rgw_max_put_param_size"] = "16"
		rec = w.send(w.alice, http.MethodPut, "/plain/src?acl", aclDoc("alice"))
		Expect(rec.Body.String()).To(ContainSubstring("<Message>The XML you provided was larger than the maximum 16 bytes allowed.</Message>"))
		Expect(storedACL(ctx)).To(Equal(private()))
	})
	It("refuses a canned ACL beside a body with InvalidArgument", func(ctx SpecContext) {
		expectError(w.send(w.alice, http.MethodPut, "/plain/src?acl", aclDoc("alice"), "x-amz-acl", "public-read"), 400, "InvalidArgument")
		Expect(storedACL(ctx)).To(Equal(private()))
	})
	It("refuses to change the owner", func(ctx SpecContext) {
		rec := w.send(w.alice, http.MethodPut, "/plain/src?acl", aclDoc("bob", userGrant("bob", "FULL_CONTROL")))
		expectError(rec, 403, "AccessDenied")
		Expect(rec.Body.String()).To(ContainSubstring("<Message>Cannot modify ACL Owner</Message>"))
		Expect(storedACL(ctx)).To(Equal(private()))
	})
	It("refuses a public ACL under a block of public ACLs", func(ctx SpecContext) {
		w.setBucketAttrs(ctx, map[string][]byte{op.AttrPublicAccess: encodePublicAccess(acl.PublicAccessBlock{BlockPublicACLs: true})})
		expectError(w.send(w.alice, http.MethodPut, "/plain/src?acl", "", "x-amz-acl", "public-read", "Content-Length", "0"), 403, "AccessDenied")
		Expect(storedACL(ctx)).To(Equal(private()))
	})
	It("answers a missing object 404 NoSuchKey", func() {
		expectError(w.send(w.alice, http.MethodPut, "/plain/missing?acl", "", "x-amz-acl", "public-read", "Content-Length", "0"), 404, "NoSuchKey")
	})
	It("refuses a requester the object refuses before it reads the body, 403 and not the body's 400", func(ctx SpecContext) {
		expectError(w.send(w.bob, http.MethodPut, "/plain/src?acl", strings.Repeat("x", 2<<20)), 403, "AccessDenied")
		expectError(w.send(w.bob, http.MethodPut, "/plain/src?acl", "<AccessControlPolicy"), 403, "AccessDenied")
		Expect(storedACL(ctx)).To(Equal(private()))
	})
	It("refuses a body whose payload hash does not match, changing nothing", func(ctx SpecContext) {
		rec := w.sendTampered(http.MethodPut, "/plain/src?acl", aclDoc("alice", userGrant("alice", "FULL_CONTROL"), userGrant("bob", "FULL_CONTROL")))
		expectError(rec, 400, "XAmzContentSHA256Mismatch")
		Expect(storedACL(ctx)).To(Equal(private()))
	})
	It("refuses a request without a Content-Length with MissingContentLength, as radosgw's tolerance never holds", func() {
		expectError(w.send(w.alice, http.MethodPut, "/plain/src?acl", "", "x-amz-acl", "public-read"), 411, "MissingContentLength")
	})
	It("answers 409 ConcurrentModification once every try loses a race, where radosgw answers 200", func(ctx SpecContext) {
		site := w.store.Site
		pool, ns, oid := w.store.Head(w.bucket(ctx), meta.ObjKey{Name: "src"})
		var others int
		races := site.On(cephtap.Writes, site.At(pool, ns, oid)).Every().Before(func(context.Context, cephtap.Op) {
			others++
			site.Apply(pool, ns, oid, func(o *radosclient.WriteOp, _ denc.Release) {
				o.SetXattr(meta.AttrIDTag, []byte("another writer's "+strconv.Itoa(others)))
			})
		}).Send()
		expectError(w.send(w.alice, http.MethodPut, "/plain/src?acl", "", "x-amz-acl", "public-read", "Content-Length", "0"), 409, "ConcurrentModification")
		Expect(races.Hits()).To(Equal(16), "rgw_op.cc:5925-5927 at v19.2.6")
		Expect(storedACL(ctx)).To(Equal(private()))
	})
})

var _ = Describe("put_obj_tags and delete_obj_tags", cephtest.CheckCluster, func() {
	var w *writeWorld
	BeforeEach(func(ctx SpecContext) { w = newWriteWorld(ctx, cephlink.Release()) })

	It("stores a tag set, answers 200 with no body, and GET ?tagging returns it", func(ctx SpecContext) {
		expectEmptyXML(w.send(w.alice, http.MethodPut, "/plain/src?tagging", taggingDoc(2)), 200)
		Expect(w.send(w.alice, http.MethodGet, "/plain/src?tagging", "").Body.String()).To(ContainSubstring(
			"<TagSet><Tag><Key>k0</Key><Value>v0</Value></Tag><Tag><Key>k1</Key><Value>v1</Value></Tag></TagSet>"))
		Expect(w.stat(ctx, "src").ETag).To(Equal(md5Hex("hello")))
	})
	It("refuses eleven tags with InvalidTag", func(ctx SpecContext) {
		expectError(w.send(w.alice, http.MethodPut, "/plain/src?tagging", taggingDoc(11)), 400, "InvalidTag")
		Expect(w.stat(ctx, "src").Attrs).NotTo(HaveKey(tags.Attr))
	})
	It("refuses a set that names a key twice with InvalidTag, as Amazon S3 does", func(ctx SpecContext) {
		doc := "<Tagging><TagSet><Tag><Key>a</Key><Value>1</Value></Tag><Tag><Key>a</Key><Value>2</Value></Tag></TagSet></Tagging>"
		expectError(w.send(w.alice, http.MethodPut, "/plain/src?tagging", doc), 400, "InvalidTag")
		Expect(w.stat(ctx, "src").Attrs).NotTo(HaveKey(tags.Attr))
	})
	It("refuses a document that does not parse with MalformedXML", func() {
		expectError(w.send(w.alice, http.MethodPut, "/plain/src?tagging", "<Tagging><TagSet>"), 400, "MalformedXML")
	})
	It("refuses a document with anything S3 does not define with MalformedXML and leaves the object as it was, where radosgw drops it", func(ctx SpecContext) {
		expectEmptyXML(w.send(w.alice, http.MethodPut, "/plain/src?tagging", taggingDoc(2)), 200)
		pool, ns, oid := w.store.Head(w.bucket(ctx), meta.ObjKey{Name: "src"})
		before := w.store.Site.Object(pool, ns, oid)
		Expect(before.Xattrs).To(HaveKey(tags.Attr))
		for name, doc := range undefinedTaggings {
			By(name)
			expectError(w.send(w.alice, http.MethodPut, "/plain/src?tagging", doc), 400, "MalformedXML")
			Expect(w.store.Site.Object(pool, ns, oid)).To(Equal(before))
		}
	})
	It("refuses a document with anything S3 does not define for a version, named or current, and leaves the versions and the index as they were", func(ctx SpecContext) {
		w.setVersioning(ctx, meta.BucketVersioned)
		var versions []string
		for i := range 2 {
			rec := w.send(w.alice, http.MethodPut, "/plain/v", fmt.Sprintf("data %d", i))
			Expect(rec.Code).To(Equal(200), rec.Body.String())
			versions = append(versions, exactHeader(rec.Header(), "x-amz-version-id"))
			expectEmptyXML(w.send(w.alice, http.MethodPut, "/plain/v?tagging&versionId="+versions[i], taggingDoc(i+1)), 200)
		}
		b := w.bucket(ctx)
		w.store.Settle(b)
		dataPool, dataNS, _ := w.store.Head(b, meta.ObjKey{Name: "v"})
		indexPool, indexNS, shard := w.store.Shard(b, "v")
		data, index := w.store.Site.Objects(dataPool, dataNS), w.store.Site.Objects(indexPool, indexNS)
		for _, id := range versions {
			_, _, oid := w.store.Head(b, meta.ObjKey{Name: "v", Instance: id})
			Expect(data).To(HaveKeyWithValue(oid, HaveField("Xattrs", HaveKey(tags.Attr))))
		}
		Expect(index).To(HaveKeyWithValue(shard, HaveField("Omap", Not(BeEmpty()))))
		for name, doc := range undefinedTaggings {
			for _, version := range []string{"", "&versionId=" + versions[0], "&versionId=" + versions[1]} {
				By(name + ", with the query ?tagging" + version)
				expectError(w.send(w.alice, http.MethodPut, "/plain/v?tagging"+version, doc), 400, "MalformedXML")
				Expect(w.store.Site.Objects(dataPool, dataNS)).To(Equal(data))
				Expect(w.store.Site.Objects(indexPool, indexNS)).To(Equal(index))
			}
		}
	})
	It("clears the tags for an empty tag set under Tagging", func(ctx SpecContext) {
		expectEmptyXML(w.send(w.alice, http.MethodPut, "/plain/src?tagging", taggingDoc(2)), 200)
		expectEmptyXML(w.send(w.alice, http.MethodPut, "/plain/src?tagging", taggingDoc(0)), 200)
		Expect(w.send(w.alice, http.MethodGet, "/plain/src?tagging", "").Body.String()).To(ContainSubstring("<TagSet></TagSet>"))
	})
	It("refuses a body past rgw_max_put_param_size with InvalidRange", func() {
		w.conf["rgw_max_put_param_size"] = "16"
		expectError(w.send(w.alice, http.MethodPut, "/plain/src?tagging", taggingDoc(1)), 416, "InvalidRange")
	})
	It("refuses a request with neither a length nor chunking with MissingContentLength", func() {
		expectError(w.send(w.alice, http.MethodPut, "/plain/src?tagging", ""), 411, "MissingContentLength")
	})
	It("answers a missing object 404 NoSuchKey", func() {
		expectError(w.send(w.alice, http.MethodPut, "/plain/missing?tagging", taggingDoc(1)), 404, "NoSuchKey")
		expectError(w.send(w.alice, http.MethodDelete, "/plain/missing?tagging", ""), 404, "NoSuchKey")
	})
	It("refuses a requester the object refuses before it reads the body, 403 and not the body's 400", func(ctx SpecContext) {
		expectError(w.send(w.bob, http.MethodPut, "/plain/src?tagging", "<Tagging><TagSet>"), 403, "AccessDenied")
		expectError(w.send(w.bob, http.MethodPut, "/plain/src?tagging", strings.Repeat("x", 2<<20)), 403, "AccessDenied")
		Expect(w.stat(ctx, "src").Attrs).NotTo(HaveKey(tags.Attr))
	})
	It("refuses the anonymous user and bob the WRITE an object's public-read-write grants them, where radosgw serves it", func(ctx SpecContext) {
		owner := meta.UserOwner(w.alice.Info.UserID)
		p := acl.DefaultPolicy(owner, "Alice")
		for _, g := range []acl.Grant{
			{Type: acl.GranteeGroup, Group: acl.GroupAllUsers, Permission: acl.PermRead},
			{Type: acl.GranteeGroup, Group: acl.GroupAllUsers, Permission: acl.PermWrite},
			{Type: acl.GranteeCanonUser, ID: meta.ParseOwner("bob"), Name: "Bob", Permission: acl.PermWrite},
		} {
			p.ACL.AddGrant(g)
		}
		w.put(ctx, "rw", "data", map[string][]byte{meta.AttrACL: encodeACL(p)})
		anonymous := s3.NewHandler(w.env, s3.AnonymousOnly{}, testConfig(s3.Config{}))
		for _, method := range []string{http.MethodPut, http.MethodDelete} {
			body := taggingDoc(1)
			if method == http.MethodDelete {
				body = ""
			}
			var b io.Reader
			if body != "" {
				b = strings.NewReader(body)
			}
			expectError(serveReq(anonymous, method, "/plain/rw?tagging", b), 403, "AccessDenied")
			expectError(w.send(w.bob, method, "/plain/rw?tagging", body), 403, "AccessDenied")
		}
		Expect(w.stat(ctx, "rw").Attrs).NotTo(HaveKey(tags.Attr))
		expectEmptyXML(w.send(w.alice, http.MethodPut, "/plain/rw?tagging", taggingDoc(1)), 200)
	})
	It("refuses a body whose payload hash does not match, changing nothing", func(ctx SpecContext) {
		expectError(w.sendTampered(http.MethodPut, "/plain/src?tagging", taggingDoc(1)), 400, "XAmzContentSHA256Mismatch")
		Expect(w.stat(ctx, "src").Attrs).NotTo(HaveKey(tags.Attr))
	})
	It("removes the tags with 204 and no body", func(ctx SpecContext) {
		expectEmptyXML(w.send(w.alice, http.MethodPut, "/plain/src?tagging", taggingDoc(1)), 200)
		expectEmptyXML(w.send(w.alice, http.MethodDelete, "/plain/src?tagging", ""), 204)
		Expect(w.stat(ctx, "src").Attrs).NotTo(HaveKey(tags.Attr))
	})
})
