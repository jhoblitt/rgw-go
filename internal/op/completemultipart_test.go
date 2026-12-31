//go:build integration

package op_test

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jhoblitt/rgw-go/internal/acl"
	"github.com/jhoblitt/rgw-go/internal/meta"
	"github.com/jhoblitt/rgw-go/internal/op"
	"github.com/jhoblitt/rgw-go/internal/op/opfakes"
	"github.com/jhoblitt/rgw-go/internal/policy"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephtap"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephtest"
)

var _ = Describe("the multipart ops", cephtest.CheckCluster, func() {
	It("run a whole upload, a copied part included, and log no usage", func(ctx SpecContext) {
		f := newMPSite(ctx)
		init := &op.InitMultipart{Attrs: map[string][]byte{meta.AttrContentType: []byte("text/plain\x00")}, ACL: acl.DefaultPolicy(f.alice.Owner, "Alice")}
		Expect(op.Run(ctx, init, f.req(http.MethodPost, "plain", "k"))).To(Succeed())

		p1 := bytes.Repeat([]byte("a"), 5<<20)
		etag1 := f.uploadPart(ctx, "k", init.UploadID, 1, p1)
		Expect(etag1).To(Equal(md5Hex(p1)))

		f.put(ctx, "src", bytes.Repeat([]byte("s"), 8<<20))
		up2 := f.copyPartOf(init.UploadID, 2, "src", "bytes=1048576-3145727")
		Expect(op.Run(ctx, up2, f.req(http.MethodPut, "plain", "k"))).To(Succeed())
		Expect(up2.ETag).To(Equal(md5Hex(bytes.Repeat([]byte("s"), 2<<20))))

		lp := &op.ListParts{UploadID: init.UploadID, MaxParts: 1000}
		Expect(op.Run(ctx, lp, f.req(http.MethodGet, "plain", "k"))).To(Succeed())
		Expect(lp.Result.Parts).To(HaveLen(2))
		Expect(lp.Result.NextMarker).To(Equal(2))
		Expect(lp.Owner.ID).To(Equal("alice"))
		Expect(lp.StorageClass).To(Equal(meta.StorageClassStandard))

		lu := &op.ListMultipartUploads{MaxUploads: 1000}
		Expect(op.Run(ctx, lu, f.req(http.MethodGet, "plain", ""))).To(Succeed())
		Expect(lu.Result.Uploads).To(HaveLen(1))
		Expect(lu.Result.Uploads[0].ID).To(Equal(init.UploadID))

		doc := fmt.Sprintf(`<CompleteMultipartUpload><Part><PartNumber>2</PartNumber><ETag>"%s"</ETag></Part><Part><PartNumber>1</PartNumber><ETag>%s</ETag></Part></CompleteMultipartUpload>`, up2.ETag, etag1)
		cm := &op.CompleteMultipart{UploadID: init.UploadID}
		Expect(op.Run(ctx, cm, f.bodyReq(http.MethodPost, "k", doc))).To(Succeed())
		Expect(cm.Parts).To(Equal([]op.CompletePart{{Number: 1, ETag: etag1}, {Number: 2, ETag: `"` + up2.ETag + `"`}}))
		Expect(cm.ETag).To(HaveSuffix("-2"))
		Expect(cm.Size).To(BeEquivalentTo(7 << 20))
		st := f.stat(ctx, "k")
		Expect(st.Exists).To(BeTrue())
		Expect(st.ETag).To(Equal(cm.ETag))
		Expect(strings.TrimSuffix(st.WriteTag, "\x00")).To(Equal(writeReqID), "the request id is the completed head's tag")
		Expect(st.Attrs).To(HaveKeyWithValue(meta.AttrContentType, []byte("text/plain\x00")), "the upload's attrs")

		lu = &op.ListMultipartUploads{MaxUploads: 1000}
		Expect(op.Run(ctx, lu, f.req(http.MethodGet, "plain", ""))).To(Succeed())
		Expect(lu.Result.Uploads).To(BeEmpty())

		init2 := &op.InitMultipart{ACL: acl.DefaultPolicy(f.alice.Owner, "Alice")}
		Expect(op.Run(ctx, init2, f.req(http.MethodPost, "plain", "k2"))).To(Succeed())
		Expect(op.Run(ctx, &op.AbortMultipart{UploadID: init2.UploadID}, f.req(http.MethodDelete, "plain", "k2"))).To(Succeed())
		Expect(f.store.Usage()).To(BeEmpty(), "the handler logs usage, not the ops")
	})
})

var _ = Describe("the multipart writes for a requester refused permission", cephtest.CheckCluster, func() {
	DescribeTable("answer AccessDenied whether or not the upload exists, so its existence does not leak",
		func(ctx SpecContext, build func(id string) (op.Op, string)) {
			f := newMPSite(ctx)
			id := f.initUpload(ctx, "k")
			for _, uploadID := range []string{id, "2~nope"} {
				o, method := build(uploadID)
				r := f.bodyReq(method, "k", completeDoc(xmlPart("1", "x")))
				r.Identity = f.bob
				Expect(op.Run(ctx, o, r)).To(MatchError(op.ErrAccessDenied), "upload %q", uploadID)
			}
		},
		Entry("UploadPart", func(id string) (op.Op, string) {
			return &op.UploadPart{UploadID: id, PartNumber: 1, Body: failingReader{}, Size: 1}, http.MethodPut
		}),
		Entry("CompleteMultipartUpload", func(id string) (op.Op, string) { return &op.CompleteMultipart{UploadID: id}, http.MethodPost }),
		Entry("AbortMultipartUpload", func(id string) (op.Op, string) { return &op.AbortMultipart{UploadID: id}, http.MethodDelete }),
	)
})

// radosgw's RGWMPObj names an upload's meta object "<key>.<id>.meta", as rgw-go
// does, so an id holding a dot reaches another key's upload: key "a" with id
// "b.2~X" is key "a.b"'s upload "2~X".
var _ = Describe("an upload id holding a dot", cephtest.CheckCluster, func() {
	var (
		f        *writeFixture
		id, etag string
	)
	BeforeEach(func(ctx SpecContext) {
		f = newMPSite(ctx)
		id = f.initUpload(ctx, "a.b")
		etag = f.uploadPart(ctx, "a.b", id, 1, []byte("secret"))
	})
	// untouched checks that key a.b's upload still holds its one part.
	untouched := func(ctx context.Context) {
		GinkgoHelper()
		Expect(f.parts(ctx, "a.b", id)).To(ConsistOf(HaveField("ETag", etag)))
		Expect(f.stat(ctx, "a").Exists).To(BeFalse())
	}

	It("cannot replace another key's part through UploadPart", func(ctx SpecContext) {
		o := f.partOf("b."+id, 1, "")
		o.Body, o.Size = strings.NewReader("x"), 1
		Expect(op.Run(ctx, o, f.req(http.MethodPut, "plain", "a"))).To(MatchError(op.ErrNoSuchUpload))
		untouched(ctx)
	})
	It("cannot replace another key's part through UploadPartCopy", func(ctx SpecContext) {
		f.put(ctx, "src", []byte("other"))
		Expect(op.Run(ctx, f.copyPartOf("b."+id, 1, "src", ""), f.req(http.MethodPut, "plain", "a"))).To(MatchError(op.ErrNoSuchUpload))
		untouched(ctx)
	})
	It("cannot complete another key's upload into the request's key", func(ctx SpecContext) {
		Expect(op.Run(ctx, &op.CompleteMultipart{UploadID: "b." + id}, f.bodyReq(http.MethodPost, "a", completeDoc(xmlPart("1", etag))))).To(MatchError(op.ErrNoSuchUpload))
		untouched(ctx)
	})
	It("cannot abort another key's upload", func(ctx SpecContext) {
		Expect(op.Run(ctx, &op.AbortMultipart{UploadID: "b." + id}, f.req(http.MethodDelete, "plain", "a"))).To(MatchError(op.ErrNoSuchUpload))
		untouched(ctx)
	})
	It("cannot list another key's parts, and answers as for a missing upload", func(ctx SpecContext) {
		o := &op.ListParts{UploadID: "b." + id, MaxParts: 10}
		Expect(op.Run(ctx, o, f.req(http.MethodGet, "plain", "a"))).To(MatchError(op.ErrNoSuchUpload))
		Expect(o.Result.Parts).To(BeEmpty())
		Expect(o.Upload).To(BeNil())
		missing := op.Run(ctx, &op.ListParts{UploadID: "2~nope", MaxParts: 10}, f.req(http.MethodGet, "plain", "a"))
		Expect(missing).To(MatchError(op.ErrNoSuchUpload))
	})
	It("reaches no store for any op", func(ctx SpecContext) {
		f.put(ctx, "src", []byte("other"))
		named := f.uploadOf("a", "b."+id)
		Expect(named).To(Equal(f.uploadOf("a.b", id)), "the other key's upload")
		asked, sent := f.site().Site.Record(cephtap.In(f.site().Site.Place(named.pool, named.ns))), f.written()
		Expect(op.Run(ctx, f.partOf("b."+id, 1, "x"), f.req(http.MethodPut, "plain", "a"))).To(MatchError(op.ErrNoSuchUpload))
		Expect(op.Run(ctx, f.copyPartOf("b."+id, 1, "src", ""), f.req(http.MethodPut, "plain", "a"))).To(MatchError(op.ErrNoSuchUpload))
		Expect(op.Run(ctx, &op.CompleteMultipart{UploadID: "b." + id}, f.bodyReq(http.MethodPost, "a", completeDoc(xmlPart("1", etag))))).To(MatchError(op.ErrNoSuchUpload))
		Expect(op.Run(ctx, &op.AbortMultipart{UploadID: "b." + id}, f.req(http.MethodDelete, "plain", "a"))).To(MatchError(op.ErrNoSuchUpload))
		Expect(op.Run(ctx, &op.ListParts{UploadID: "b." + id, MaxParts: 10}, f.req(http.MethodGet, "plain", "a"))).To(MatchError(op.ErrNoSuchUpload))
		Expect(append(asked.Ops(), sent.Ops()...)).To(BeEmpty())
	})
})

var _ = Describe("CompleteMultipart", cephtest.CheckCluster, func() {
	var (
		f  *writeFixture
		id string
	)
	BeforeEach(func(ctx SpecContext) {
		f = newMPSite(ctx)
		id = f.initUpload(ctx, "k")
	})
	// onePart uploads part 1 and returns the document completing it.
	onePart := func(ctx context.Context) string {
		etag := f.uploadPart(ctx, "k", id, 1, []byte("hello"))
		return completeDoc(xmlPart("1", `"`+etag+`"`))
	}
	stillThere := func(ctx context.Context) {
		GinkgoHelper()
		_, err := f.upload(ctx, "k", id)
		Expect(err).NotTo(HaveOccurred(), "the upload is still in place")
		Expect(f.stat(ctx, "k").Exists).To(BeFalse(), "nothing was completed")
	}

	It("authorizes s3:PutObject on the bucket with its ACL permission", func(ctx SpecContext) {
		doc := onePart(ctx)
		authz := &opfakes.FakeAuthorizer{}
		f.env.Authz = authz
		Expect(op.Run(ctx, &op.CompleteMultipart{UploadID: id}, f.bodyReq(http.MethodPost, "k", doc))).To(Succeed())
		Expect(authz.VerifyBucketCallCount()).To(Equal(1))
		_, _, a, perm := authz.VerifyBucketArgsForCall(0)
		Expect([]any{a, perm}).To(Equal([]any{policy.S3PutObject, acl.PermFor(policy.S3PutObject)}))
	})
	DescribeTable("stores the ACL that the bucket's ownership setting asks for as the completion runs, not as the upload began",
		func(ctx SpecContext, setting []byte, public bool) {
			asked := acl.DefaultPolicy(f.alice.Owner, "Alice")
			asked.ACL.AddGrant(acl.Grant{Type: acl.GranteeGroup, Group: acl.GroupAllUsers, Permission: acl.PermRead})
			begun := &op.InitMultipart{ACL: asked}
			Expect(op.Run(ctx, begun, f.req(http.MethodPost, "plain", "k"))).To(Succeed())
			id = begun.UploadID
			f.setBucketAttrs(ctx, map[string][]byte{acl.AttrOwnershipControls: setting})
			Expect(op.Run(ctx, &op.CompleteMultipart{UploadID: id}, f.bodyReq(http.MethodPost, "k", onePart(ctx)))).To(Succeed())
			want := f.aliceACL
			if public {
				want = encodedPolicy(asked)
			}
			Expect(f.stat(ctx, "k").Attrs[meta.AttrACL]).To(Equal(want))
		},
		Entry("the bucket owner's under BucketOwnerEnforced, though the upload asked for a public one", ownershipAttr(acl.BucketOwnerEnforced), false),
		Entry("the upload's under BucketOwnerPreferred", ownershipAttr(acl.BucketOwnerPreferred), true),
	)

	It("answers an empty upload id with 500 UnknownError, radosgw's ENOTSUP, once permitted and before the body", func(ctx SpecContext) {
		authz := &opfakes.FakeAuthorizer{}
		f.env.Authz = authz
		r := f.req(http.MethodPost, "plain", "k")
		r.Body, r.ContentLength = failingReader{}, 1
		Expect(op.Run(ctx, &op.CompleteMultipart{}, r)).To(MatchError(op.ErrUnknown))
		Expect(authz.VerifyBucketCallCount()).To(Equal(1), "get_params runs in execute")
	})
	It("reads the body only once permitted", func(ctx SpecContext) {
		r := f.req(http.MethodPost, "plain", "k")
		r.Identity = f.bob
		r.Body, r.ContentLength = failingReader{}, 1
		r.Header.Set("Content-Length", "1")
		Expect(op.Run(ctx, &op.CompleteMultipart{UploadID: id}, r)).To(MatchError(op.ErrAccessDenied))
		stillThere(ctx)
	})
	DescribeTable("refuses",
		func(ctx SpecContext, body string, want error) {
			Expect(op.Run(ctx, &op.CompleteMultipart{UploadID: id}, f.bodyReq(http.MethodPost, "k", body))).To(MatchError(want))
			stillThere(ctx)
		},
		Entry("an empty body", "", op.ErrMalformedXML),
		Entry("no parts", "<CompleteMultipartUpload/>", op.ErrMalformedXML),
		Entry("a MultipartUpload root", "<MultipartUpload>"+xmlPart("1", "x")+"</MultipartUpload>", op.ErrMalformedXML),
		Entry("more parts than rgw_multipart_part_upload_limit", tooManyParts(10001), op.ErrInvalidRange),
		Entry("a part that was not uploaded", completeDoc(xmlPart("1", `"x"`)), op.ErrInvalidPart),
	)
	It("counts the parts once their repeats collapse, as the limit counts std::map's entries", func(ctx SpecContext) {
		f.conf["rgw_multipart_part_upload_limit"] = "1"
		doc := onePart(ctx)
		repeated := completeDoc(xmlPart("1", "x"), strings.TrimSuffix(strings.TrimPrefix(doc, "<CompleteMultipartUpload>"), "</CompleteMultipartUpload>"))
		Expect(op.Run(ctx, &op.CompleteMultipart{UploadID: id}, f.bodyReq(http.MethodPost, "k", repeated))).To(Succeed())
	})
	It("answers a completion in progress for an upload that does not exist, as radosgw's lock does", func(ctx SpecContext) {
		Expect(op.Run(ctx, &op.CompleteMultipart{UploadID: "2~nope"}, f.bodyReq(http.MethodPost, "k", completeDoc(xmlPart("1", "x"))))).To(MatchError(op.ErrCompletionInProgress))
	})

	DescribeTable("completes an upload on a bucket with object lock, its document read as on any other bucket",
		func(ctx SpecContext, flags uint32) {
			f.setBucketFlags(ctx, flags)
			Expect(op.Run(ctx, &op.CompleteMultipart{UploadID: id}, f.bodyReq(http.MethodPost, "k", "<CompleteMultipartUpload/>"))).
				To(MatchError(op.ErrMalformedXML))
			o := &op.CompleteMultipart{UploadID: id}
			Expect(op.Run(ctx, o, f.bodyReq(http.MethodPost, "k", onePart(ctx)))).To(Succeed())
			Expect(o.ETag).To(HaveSuffix("-1"))
			_, err := f.upload(ctx, "k", id)
			Expect(err).To(MatchError(op.ErrNoSuchUpload), "the completion took the upload")
		},
		Entry("a versioned bucket with object lock", uint32(meta.BucketVersioned|meta.BucketObjLockEnabled)),
		Entry("the object-lock flag alone", uint32(meta.BucketObjLockEnabled)),
	)

	Describe("on a bucket whose versioning was never enabled", func() {
		// naming is alice's completion of k's upload with doc, naming instance.
		naming := func(instance, doc string) *op.Request {
			r := f.bodyReq(http.MethodPost, "k", doc)
			r.Object.Instance = instance
			return r
		}
		DescribeTable("ignores a versionId and completes the upload into the plain object, as one naming no version",
			func(ctx SpecContext, instance string) {
				Expect(op.Run(ctx, &op.CompleteMultipart{UploadID: id}, naming(instance, onePart(ctx)))).To(Succeed())
				Expect(f.stat(ctx, "k").Exists).To(BeTrue(), "under the plain key")
				lu := &op.ListMultipartUploads{MaxUploads: 1000}
				Expect(op.Run(ctx, lu, f.req(http.MethodGet, "plain", ""))).To(Succeed())
				Expect(lu.Result.Uploads).To(BeEmpty())
			},
			Entry("the null version, which radosgw files in the index under the instance null", "null"),
			Entry("another version, which radosgw writes as that instance", "v1"),
		)
	})

	Describe("the body", func() {
		// padded is doc with spaces after it, size bytes long.
		padded := func(doc string, size int) string { return doc + strings.Repeat(" ", size-len(doc)) }
		const own = 8 << 20
		DescribeTable("is read as long as its bound, and refused a byte longer as EntityTooLarge, unread and unparsed",
			func(ctx SpecContext, conf string, bound int) {
				if conf != "" {
					f.conf["rgw_max_put_param_size"] = conf
				}
				doc := onePart(ctx)
				r := f.req(http.MethodPost, "plain", "k")
				r.Body, r.ContentLength = failingReader{}, int64(bound)+1
				r.Header.Set("Content-Length", strconv.Itoa(bound+1))
				Expect(op.Run(ctx, &op.CompleteMultipart{UploadID: id}, r)).To(MatchError(op.ErrEntityTooLarge))
				r = f.req(http.MethodPost, "plain", "k")
				r.Body, r.ContentLength = strings.NewReader(padded("no document", bound+1)), -1
				Expect(op.Run(ctx, &op.CompleteMultipart{UploadID: id}, r)).To(MatchError(op.ErrEntityTooLarge), "chunked")
				stillThere(ctx)
				Expect(op.Run(ctx, &op.CompleteMultipart{UploadID: id}, f.bodyReq(http.MethodPost, "k", padded(doc, bound)))).To(Succeed())
			},
			Entry("its own, by default", "", own),
			Entry("its own, where rgw_max_put_param_size is smaller", "4", own),
			Entry("rgw_max_put_param_size, where that is larger", strconv.Itoa(own+1000), own+1000),
		)
		It("is MissingContentLength without a Content-Length or a chunked encoding", func(ctx SpecContext) {
			r := f.req(http.MethodPost, "plain", "k")
			r.Body, r.ContentLength = failingReader{}, 0
			Expect(op.Run(ctx, &op.CompleteMultipart{UploadID: id}, r)).To(MatchError(op.ErrMissingContentLength))
		})
		Describe("chunked", func() {
			chunked := func(body string) *op.Request {
				r := f.req(http.MethodPost, "plain", "k")
				r.Body, r.ContentLength = strings.NewReader(body), -1
				return r
			}
			It("is read to its end, however long the reads read_all_chunked_input makes", func(ctx SpecContext) {
				Expect(op.Run(ctx, &op.CompleteMultipart{UploadID: id}, chunked(padded(onePart(ctx), own)))).To(Succeed())
			})
			It("surfaces the verdict the body ends with", func(ctx SpecContext) {
				doc := onePart(ctx)
				r := f.req(http.MethodPost, "plain", "k")
				r.Body, r.ContentLength = &verdictAfter{data: []byte(doc), err: op.ErrContentSHA256Mismatch}, -1
				Expect(op.Run(ctx, &op.CompleteMultipart{UploadID: id}, r)).To(MatchError(op.ErrContentSHA256Mismatch))
				stillThere(ctx)
			})
		})
		Describe("its verification verdict", func() {
			It("is returned for a body that fails as it ends, and nothing is completed", func(ctx SpecContext) {
				doc := onePart(ctx)
				r := f.bodyReq(http.MethodPost, "k", doc)
				r.Body = io.MultiReader(strings.NewReader(doc), errReader{op.ErrContentSHA256Mismatch})
				Expect(op.Run(ctx, &op.CompleteMultipart{UploadID: id}, r)).To(MatchError(op.ErrContentSHA256Mismatch))
				stillThere(ctx)
			})
			It("is returned by the Read after the Content-Length bytes, for a single chunk", func(ctx SpecContext) {
				doc := onePart(ctx)
				r := f.bodyReq(http.MethodPost, "k", doc)
				r.Body = &verdictAfter{data: []byte(doc), err: op.ErrContentSHA256Mismatch}
				Expect(op.Run(ctx, &op.CompleteMultipart{UploadID: id}, r)).To(MatchError(op.ErrContentSHA256Mismatch))
				stillThere(ctx)
			})
			It("is returned for an empty body too, read to its final Read though it holds nothing", func(ctx SpecContext) {
				r := f.bodyReq(http.MethodPost, "k", "")
				r.Body = &verdictAfter{err: op.ErrContentSHA256Mismatch}
				Expect(op.Run(ctx, &op.CompleteMultipart{UploadID: id}, r)).To(MatchError(op.ErrContentSHA256Mismatch))
				stillThere(ctx)
			})
		})
		It("is RequestTimeout when it ends short of its length", func(ctx SpecContext) {
			r := f.bodyReq(http.MethodPost, "k", "<CompleteMultipartUpload>")
			r.Body = io.MultiReader(strings.NewReader("<Comp"), errReader{io.ErrUnexpectedEOF})
			Expect(op.Run(ctx, &op.CompleteMultipart{UploadID: id}, r)).To(MatchError(op.ErrRequestTimeout))
			stillThere(ctx)
		})
	})
})

var _ = Describe("CompleteMultipart, to the store", cephtest.CheckCluster, func() {
	var (
		f *writeFixture
		w *completeWatch
	)
	BeforeEach(func(ctx SpecContext) {
		f = newMPSite(ctx)
		w = &completeWatch{MultipartStore: f.store}
		f.env.Multipart = w
	})

	It("hands the store the sorted parts with the request id and the conditions, and reports the object", func(ctx SpecContext) {
		id := f.initUpload(ctx, "k")
		a, b := f.uploadPart(ctx, "k", id, 1, payload(5<<20)), f.uploadPart(ctx, "k", id, 2, []byte("tail"))
		body := func() *op.Request {
			return f.bodyReq(http.MethodPost, "k", completeDoc(xmlPart("2", b), xmlPart("1", a)))
		}
		Expect(op.Run(ctx, &op.CompleteMultipart{UploadID: id, IfMatch: new(""), IfNoneMatch: new("*")}, body())).NotTo(Succeed(), "there is no k to match")
		Expect([]any{w.up.ID, w.up.Bucket.Info.Bucket.Name, w.up.Key, w.up.WriteTag}).To(Equal([]any{id, "plain", meta.ObjKey{Name: "k"}, writeReqID}))
		Expect([]string{w.up.IfMatch, w.up.IfNoneMatch}).To(Equal([]string{"\x00", "*"}), "an empty If-Match is a condition")
		Expect(w.parts).To(Equal([]op.CompletePart{{Number: 1, ETag: a}, {Number: 2, ETag: b}}))

		o := &op.CompleteMultipart{UploadID: id, IfNoneMatch: new("*")}
		Expect(op.Run(ctx, o, body())).To(Succeed())
		st := f.stat(ctx, "k")
		Expect(o.ETag).To(HaveSuffix("-2"))
		Expect([]any{o.ETag, o.Size, o.Mtime.Unix()}).To(Equal([]any{st.ETag, uint64(5<<20 + 4), st.Mtime.Unix()}))
	})
	It("passes no conditions when the headers are absent", func(ctx SpecContext) {
		id := f.initUpload(ctx, "k")
		etag := f.uploadPart(ctx, "k", id, 1, []byte("x"))
		Expect(op.Run(ctx, &op.CompleteMultipart{UploadID: id}, f.bodyReq(http.MethodPost, "k", completeDoc(xmlPart("1", etag))))).To(Succeed())
		Expect([]string{w.up.IfMatch, w.up.IfNoneMatch}).To(Equal([]string{"", ""}))
	})
})
