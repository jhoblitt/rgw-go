package s3

import (
	"context"
	"encoding/xml"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jhoblitt/rgw-go/internal/acl"
	"github.com/jhoblitt/rgw-go/internal/denc"
	"github.com/jhoblitt/rgw-go/internal/meta"
	"github.com/jhoblitt/rgw-go/internal/op"
)

// The specs of this file need no store: what a PutBucketOwnershipControls
// body and a CreateBucket's x-amz-object-ownership are read as, how a refusal
// of either is answered, and the document a GetBucketOwnershipControls sends.

// v21.1.2's messages for a setting it refuses
// (https://github.com/ceph/ceph/blob/v21.1.2/src/rgw/rgw_rest_s3.cc#L4570-L4574,
// https://github.com/ceph/ceph/blob/v21.1.2/src/rgw/rgw_object_ownership.cc#L36-L69).
const (
	wantNoOwnershipControls = "Missing required element OwnershipControls"
	wantNoRule              = "Missing required element Rule"
	wantNoObjectOwnership   = "Missing required element ObjectOwnership"
	wantBadOwnership        = "ObjectOwnership must be one of BucketOwnerEnforced | BucketOwnerPreferred | ObjectWriter"
)

// refusal is what an error document says.
type refusal struct {
	Status        int
	Code, Message string
}

func malformedXML(msg string) refusal { return refusal{http.StatusBadRequest, "MalformedXML", msg} }

// refusalOf reads rec's error document.
func refusalOf(rec *httptest.ResponseRecorder) refusal {
	GinkgoHelper()
	var doc struct{ Code, Message string }
	Expect(xml.Unmarshal(rec.Body.Bytes(), &doc)).To(Succeed(), rec.Body.String())
	return refusal{rec.Code, doc.Code, doc.Message}
}

// ownershipDocument is the document an SDK sends for a setting of name.
func ownershipDocument(name string) string {
	return `<OwnershipControls xmlns="http://s3.amazonaws.com/doc/2006-03-01/"><Rule><ObjectOwnership>` +
		name + `</ObjectOwnership></Rule></OwnershipControls>`
}

// padded is the document of ObjectWriter in n bytes, the rest white space.
func padded(n int) string {
	doc := ownershipDocument("ObjectWriter")
	return doc + strings.Repeat(" ", n-len(doc))
}

var _ = Describe("the body of a PutBucketOwnershipControls", func() {
	// put is the request a PUT of body is, whose length is unknown, as a
	// chunked one's is, when it is no reader httptest knows the length of.
	put := func(ctx context.Context, body io.Reader) *op.Request {
		req := httptest.NewRequestWithContext(ctx, http.MethodPut, "/plain?ownershipControls", body)
		return &op.Request{Method: req.Method, Header: req.Header, Body: req.Body, ContentLength: req.ContentLength, Env: &op.Env{}}
	}
	// answer is what the handler answers r, whose body is refused, with.
	answer := func(ctx context.Context, r *op.Request) refusal {
		GinkgoHelper()
		own, err := readOwnershipControls(r)
		Expect(err).To(HaveOccurred())
		Expect(own).To(Equal(acl.ObjectWriter), "the setting beside a refusal, never BucketOwnerEnforced, the zero value")
		rec := httptest.NewRecorder()
		WriteError(ctx, rec, r, err)
		return refusalOf(rec)
	}

	DescribeTable("is read as the setting it names",
		func(ctx SpecContext, own acl.Ownership) {
			r := put(ctx, strings.NewReader(ownershipDocument(own.String())))
			Expect(readOwnershipControls(r)).To(Equal(own))
		},
		Entry("BucketOwnerEnforced", acl.BucketOwnerEnforced),
		Entry("BucketOwnerPreferred", acl.BucketOwnerPreferred),
		Entry("ObjectWriter", acl.ObjectWriter),
	)

	// acl's own specs list every document ParseOwnershipXML refuses.
	DescribeTable("is refused with 400 MalformedXML and v21.1.2's message, or none",
		func(ctx SpecContext, body, message string) {
			r := put(ctx, strings.NewReader(body))
			r.Header.Set("Content-Length", strconv.Itoa(len(body)))
			Expect(answer(ctx, r)).To(Equal(malformedXML(message)))
		},
		Entry("empty", "", ""),
		Entry("no XML", "BucketOwnerEnforced", ""),
		Entry("cut short", strings.TrimSuffix(ownershipDocument("BucketOwnerEnforced"), "</OwnershipControls>"), ""),
		Entry("a CreateBucketConfiguration", "<CreateBucketConfiguration/>", wantNoOwnershipControls),
		Entry("no Rule", "<OwnershipControls/>", wantNoRule),
		Entry("no ObjectOwnership", "<OwnershipControls><Rule/></OwnershipControls>", wantNoObjectOwnership),
		Entry("an empty ObjectOwnership", ownershipDocument(""), wantBadOwnership),
		Entry("a name in another case, which the answer does not repeat", ownershipDocument("bucketownerenforced"), wantBadOwnership),
		Entry("a name in white space", ownershipDocument(" ObjectWriter\n"), wantBadOwnership),
		Entry("markup for a name", ownershipDocument("&lt;Error&gt;"), wantBadOwnership),
		Entry("two rules, of which v21.1.2 reads the first",
			"<OwnershipControls><Rule><ObjectOwnership>ObjectWriter</ObjectOwnership></Rule>"+
				"<Rule><ObjectOwnership>BucketOwnerEnforced</ObjectOwnership></Rule></OwnershipControls>", ""),
		Entry("a repeated ObjectOwnership, of which v21.1.2 reads the first",
			"<OwnershipControls><Rule><ObjectOwnership>ObjectWriter</ObjectOwnership>"+
				"<ObjectOwnership>BucketOwnerEnforced</ObjectOwnership></Rule></OwnershipControls>", ""),
		Entry("an element of no meaning, which v21.1.2 passes over",
			"<OwnershipControls><Rule><ID>a</ID><ObjectOwnership>ObjectWriter</ObjectOwnership></Rule></OwnershipControls>", ""),
		Entry("an entity it declares, which v21.1.2 expands",
			`<!DOCTYPE a [<!ENTITY o "ObjectWriter">]>`+ownershipDocument("&o;"), ""),
	)

	Describe("against rgw_max_put_param_size, 1 MiB by default", func() {
		const limit = 1 << 20
		// chunkedLimit is the first size the buffers of
		// read_all_chunked_input, each full, pass the limit at: 4 KiB doubled
		// up to 128 KiB, then as many of 128 KiB.
		const chunkedLimit = 1175552

		It("is read at the limit and refused past it, unread, with 416 InvalidRange", func(ctx SpecContext) {
			Expect(readOwnershipControls(put(ctx, strings.NewReader(padded(limit))))).To(Equal(acl.ObjectWriter))
			body := strings.NewReader(padded(limit + 1))
			Expect(answer(ctx, put(ctx, body))).To(Equal(refusal{http.StatusRequestedRangeNotSatisfiable, "InvalidRange", ""}))
			Expect(body.Len()).To(Equal(limit+1), "nothing read")
		})
		It("is held to the same document length when chunked, and read no further than radosgw reads one", func(ctx SpecContext) {
			chunked := func(n int) *op.Request { return put(ctx, io.MultiReader(strings.NewReader(padded(n)))) }
			Expect(readOwnershipControls(chunked(limit))).To(Equal(acl.ObjectWriter))
			Expect(answer(ctx, chunked(limit+1))).To(Equal(malformedXML("")), "read, and past what the parser takes")
			Expect(answer(ctx, chunked(chunkedLimit-1))).To(Equal(malformedXML("")))
			Expect(answer(ctx, chunked(chunkedLimit))).To(Equal(refusal{http.StatusRequestedRangeNotSatisfiable, "InvalidRange", ""}))
		})
	})

	It("is refused with 411 MissingContentLength when there is none, and with 400 RequestTimeout when it ends early", func(ctx SpecContext) {
		Expect(answer(ctx, put(ctx, nil))).To(Equal(refusal{http.StatusLengthRequired, "MissingContentLength", ""}))
		cut := put(ctx, io.MultiReader(strings.NewReader("<OwnershipControls>"), errReader{io.ErrUnexpectedEOF}))
		cut.ContentLength = 200
		Expect(answer(ctx, cut)).To(HaveField("Code", "RequestTimeout"))
	})
})

// errReader fails every read with err, as a body whose client has gone does.
type errReader struct{ err error }

func (e errReader) Read([]byte) (int, error) { return 0, e.err }

var _ = Describe("the document of a GetBucketOwnershipControls", func() {
	DescribeTable("is v21.1.2's, in the S3 namespace after the XML declaration",
		func(own acl.Ownership, name string) {
			rec := httptest.NewRecorder()
			writeDocument(rec, &op.Request{Method: http.MethodGet}, own.MarshalS3XML())
			want := `<?xml version="1.0" encoding="UTF-8"?>` + ownershipDocument(name)
			Expect(rec.Body.String()).To(Equal(want))
			Expect(rec.Code).To(Equal(http.StatusOK))
			Expect(rec.Header().Get("Content-Type")).To(Equal("application/xml"))
			Expect(rec.Header().Get("Content-Length")).To(Equal(strconv.Itoa(len(want))))
		},
		Entry("BucketOwnerEnforced", acl.BucketOwnerEnforced, "BucketOwnerEnforced"),
		Entry("BucketOwnerPreferred", acl.BucketOwnerPreferred, "BucketOwnerPreferred"),
		Entry("ObjectWriter", acl.ObjectWriter, "ObjectWriter"),
		Entry("a stored byte outside the three", acl.Ownership(3), "invalid"),
	)
})

// ownZone is a zone that takes writes, and no store.
type ownZone struct{ fuzzZone }

func (ownZone) Zone() meta.Zone { return meta.Zone{} }

// ownCreator is a user that may create a bucket.
var ownCreator = op.Identity{
	User: &meta.UserInfo{UserID: meta.UserID{ID: "alice"}}, Owner: meta.UserOwner(meta.UserID{ID: "alice"}), OpMask: op.OpTypeAll,
}

var _ = Describe("x-amz-object-ownership on a CreateBucket", func() {
	DescribeTable("is the setting the op stores, the last of a repeated header's",
		func(ctx SpecContext, values []string, want *acl.Ownership) {
			r := &op.Request{
				Method: http.MethodPut, Bucket: "fresh", Identity: ownCreator, Env: &op.Env{},
				Header: http.Header{"X-Amz-Object-Ownership": values},
			}
			o := &op.CreateBucket{}
			Expect(createBucketParams(ctx, r, func() createBucketDocument { return readCreateBucketDocument(r) }, o)).To(Succeed())
			Expect(o.ObjectOwnership).To(Equal(want))
		},
		Entry("not sent, no setting", nil, nil),
		Entry("BucketOwnerEnforced", []string{"BucketOwnerEnforced"}, new(acl.BucketOwnerEnforced)),
		Entry("BucketOwnerPreferred", []string{"BucketOwnerPreferred"}, new(acl.BucketOwnerPreferred)),
		Entry("ObjectWriter", []string{"ObjectWriter"}, new(acl.ObjectWriter)),
		Entry("sent twice", []string{"ObjectWriter", "BucketOwnerEnforced"}, new(acl.BucketOwnerEnforced)),
		Entry("sent twice, the first unknown", []string{"nope", "BucketOwnerPreferred"}, new(acl.BucketOwnerPreferred)),
	)

	// The environment holds no store, so a request that reached one would be
	// answered 500 for the panic.
	DescribeTable("is refused with 400 InvalidArgument and v21.1.2's message before any store is asked",
		func(ctx SpecContext, values ...string) {
			auth := AuthenticatorFunc(func(context.Context, *http.Request, op.PayloadForms) (*op.AuthResult, error) {
				return &op.AuthResult{Identity: ownCreator}, nil
			})
			for _, rel := range []denc.Release{denc.Squid, denc.Tentacle} {
				h := NewHandler(&op.Env{Zone: ownZone{fuzzZone{release: rel}}, Authz: op.OwnerOnly{}}, auth, Config{})
				req := httptest.NewRequestWithContext(ctx, http.MethodPut, "/fresh", nil)
				req.Header["X-Amz-Object-Ownership"] = values
				rec := httptest.NewRecorder()
				h.ServeHTTP(rec, req)
				Expect(refusalOf(rec)).To(Equal(refusal{http.StatusBadRequest, "InvalidArgument", wantBadOwnership}), rel.String())
			}
		},
		Entry("an empty value", ""),
		Entry("another case", "bucketownerenforced"),
		Entry("white space around a name", " ObjectWriter"),
		Entry("a list of names", "ObjectWriter, BucketOwnerEnforced"),
		Entry("bytes that are no text", "\xff\xfe<Error>"),
		Entry("sent twice, the last unknown", "BucketOwnerEnforced", "nope"),
	)
})
