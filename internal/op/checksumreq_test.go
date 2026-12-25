//go:build integration

package op_test

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"slices"
	"strings"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jhoblitt/rgw-go/internal/acl"
	"github.com/jhoblitt/rgw-go/internal/cksum"
	"github.com/jhoblitt/rgw-go/internal/denc"
	"github.com/jhoblitt/rgw-go/internal/meta"
	"github.com/jhoblitt/rgw-go/internal/op"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephtap"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephtest"
)

// recordOf is the checksum record of type t over b with flags.
func recordOf(t cksum.Type, flags uint16, b []byte) cksum.Cksum {
	GinkgoHelper()
	h, err := cksum.NewHash(t)
	Expect(err).NotTo(HaveOccurred())
	h.Write(b)
	return cksum.Finish(t, h, flags)
}

func armorOf(t cksum.Type, b []byte) string {
	GinkgoHelper()
	return recordOf(t, 0, b).Armor()
}

// askedNow is req with its value asked for at once, before the body is
// read, and held to the answer it got then.
func askedNow(req *op.ChecksumRequest) *op.ChecksumRequest {
	if req == nil || req.Expected == nil {
		return req
	}
	v, ok := req.Expected()
	early := *req
	early.Expected = func() (string, bool) { return v, ok }
	return &early
}

// askEarly is an object store that asks for a write's checksum value before
// it reads the body.
type askEarly struct{ op.ObjectStore }

func (s askEarly) PutObject(ctx context.Context, rec *op.BucketRecord, key meta.ObjKey, body io.Reader, p op.PutParams) (*op.PutResult, error) {
	p.Checksum = askedNow(p.Checksum)
	return s.ObjectStore.PutObject(ctx, rec, key, body, p)
}

// askEarlyParts is a multipart store that asks for a part's checksum value
// before it reads the body.
type askEarlyParts struct{ op.MultipartStore }

func (s askEarlyParts) PutPart(ctx context.Context, up *op.Upload, n int, body io.Reader, p op.PutParams) (*op.PartResult, error) {
	p.Checksum = askedNow(p.Checksum)
	return s.MultipartStore.PutPart(ctx, up, n, body, p)
}

// trailerCase is a write whose CRC32C value the trailer x-amz-trailer lists
// supplies, through the request's trailers.
type trailerCase struct {
	// trailers are the request's, for the write's body.
	trailers func(body []byte) op.Trailers
	// list is the request's x-amz-trailer, the trailer's name alone when
	// empty.
	list string
	// early has the store ask for the value before it reads the body.
	early bool
	// want is the write's refusal, nil when the value is verified and stored.
	want error
}

// fields is the field lookup of a write that lists c's trailer.
func (c trailerCase) fields() func(string) (string, bool) {
	list := c.list
	if list == "" {
		list = "x-amz-checksum-crc32c"
	}
	return checksumFields("x-amz-trailer", list)
}

func trailerCases() []TableEntry {
	crc32c := func(of string) func([]byte) op.Trailers {
		return func(body []byte) op.Trailers {
			if of != "" {
				body = []byte(of)
			}
			return trailerSet{"x-amz-checksum-crc32c": armorOf(cksum.CRC32C, body)}
		}
	}
	return []TableEntry{
		Entry("the value the request's trailers hold, verified once the body has ended", trailerCase{trailers: crc32c("")}),
		Entry("a value the request's trailers hold that is not the body's, BadDigest",
			trailerCase{trailers: crc32c("other"), want: op.ErrBadDigest}),
		Entry("a declared trailer the payload never sent, BadDigest",
			trailerCase{trailers: func([]byte) op.Trailers { return trailerSet{} }, want: op.ErrBadDigest}),
		Entry("a declared trailer of a payload that keeps none, BadDigest",
			trailerCase{trailers: func([]byte) op.Trailers { return nil }, want: op.ErrBadDigest}),
		Entry("the right value, asked for by a store before the body has ended, BadDigest",
			trailerCase{trailers: crc32c(""), early: true, want: op.ErrBadDigest}),
		// A list written as HTTP allows: the trailer is declared, so its
		// value is compared and a write that cannot be verified stores
		// nothing, where radosgw finds no value and stores its own checksum
		// unverified (docs/ceph-upstream-bugs.md, "radosgw splits
		// x-amz-trailer on commas alone, so a name listed after white space
		// is never found").
		Entry("the value the trailers hold for a name the list writes after a comma and a space, verified",
			trailerCase{list: "x-amz-meta-note, x-amz-checksum-crc32c", trailers: crc32c("")}),
		Entry("a value the trailers hold for such a name that is not the body's, BadDigest",
			trailerCase{list: "x-amz-meta-note, x-amz-checksum-crc32c", trailers: crc32c("other"), want: op.ErrBadDigest}),
		Entry("such a name the payload never sent a trailer for, BadDigest",
			trailerCase{list: "x-amz-meta-note, x-amz-checksum-crc32c", trailers: func([]byte) op.Trailers { return trailerSet{} }, want: op.ErrBadDigest}),
		Entry("such a name after a tab, whose value is not the body's, BadDigest",
			trailerCase{list: "x-amz-meta-note,\tx-amz-checksum-crc32c", trailers: crc32c("other"), want: op.ErrBadDigest}),
		Entry("such a name before a space and the comma, verified",
			trailerCase{list: "x-amz-checksum-crc32c ,x-amz-meta-note", trailers: crc32c("")}),
	}
}

// countingUploads counts its GetUpload calls.
type countingUploads struct {
	op.MultipartStore
	gets int
}

func (c *countingUploads) GetUpload(ctx context.Context, rec *op.BucketRecord, key meta.ObjKey, id string) (*op.Upload, error) {
	c.gets++
	return c.MultipartStore.GetUpload(ctx, rec, key, id)
}

var _ = Describe("a checksum algorithm a v20.2.4 radosgw cannot read is refused at write", cephtest.CheckCluster, func() {
	It("lets CreateMultipartUpload on Squid ignore the algorithm, creating an upload without a type", cephtest.On(denc.Squid), func(ctx SpecContext) {
		f := newMPSite(ctx)
		names := slices.Concat(foreignAlgorithms, uncomputedAlgorithms, []string{"CRC32"})
		for _, name := range names {
			o := &op.InitMultipart{ACL: acl.DefaultPolicy(f.alice.Owner, "Alice"), ChecksumField: checksumFields("x-amz-checksum-algorithm", name)}
			Expect(op.Run(ctx, o, f.req(http.MethodPost, "plain", "k"))).To(Succeed(), "algorithm %s", name)
			up, err := f.upload(ctx, "k", o.UploadID)
			Expect(err).NotTo(HaveOccurred(), "algorithm %s", name)
			Expect(up.Checksum).To(BeZero(), "algorithm %s", name)
		}
	})

	DescribeTable("a part, and a completion, of an upload whose stored type rgw-go does not compute answer NotImplemented on Tentacle, calling neither PutPart nor Complete", cephtest.On(denc.Tentacle),
		func(ctx SpecContext, t cksum.Type) {
			f := newMPSite(ctx)
			begun, err := f.store.CreateUpload(ctx, f.rec, meta.ObjKey{Name: "k"}, op.UploadParams{
				Owner: f.alice.Owner, OwnerName: "Alice", Placement: meta.PlacementRule{Name: "default-placement"},
				Attrs: map[string][]byte{meta.AttrACL: f.aliceACL},
			})
			Expect(err).NotTo(HaveOccurred())
			f.storeChecksumType("k", begun.ID, t)
			sent := f.written()
			for _, fs := range [][]string{nil, {"x-amz-checksum-algorithm", "CRC32"}} {
				c := &readCounter{r: strings.NewReader("hello")}
				o := f.partOf(begun.ID, 1, "")
				o.Body, o.Size, o.ChecksumField = c, 5, checksumFields(fs...)
				Expect(op.Run(ctx, o, f.req(http.MethodPut, "plain", "k"))).To(MatchError(op.ErrNotImplemented), "the part, fields %q", fs)
				Expect(c.reads).To(BeZero(), "the part's body, fields %q", fs)
			}
			cm := &op.CompleteMultipart{UploadID: begun.ID}
			Expect(op.Run(ctx, cm, f.bodyReq(http.MethodPost, "k", completeDoc(xmlPart("1", "x"))))).To(MatchError(op.ErrNotImplemented), "the completion")
			Expect(sent.Ops()).To(BeEmpty())
		},
		Entry("xxh3, 3", cksum.XXH3),
		Entry("blake3, 7", cksum.BLAKE3),
		Entry("main's md5, 9", cksum.Type(9)),
		Entry("main's xxhash64, 10", cksum.Type(10)),
		Entry("main's xxhash128, 11", cksum.Type(11)),
	)
})

var _ = Describe("a checksum value from a trailer", cephtest.CheckCluster, func() {
	DescribeTable("is the request's trailer, on PutObject, and a write it cannot verify stores nothing",
		func(ctx SpecContext, c trailerCase) {
			body := []byte(checksummedBody)
			f := newWriteSite(ctx)
			if c.early {
				f.env.Objects = askEarly{f.store}
			}
			o := &op.PutObject{
				Body: bytes.NewReader(body), Size: int64(len(body)), ACL: acl.DefaultPolicy(f.alice.Owner, "Alice"),
				ChecksumField: c.fields(),
			}
			r := f.req(http.MethodPut, "plain", "k")
			r.Trailers = c.trailers(body)
			err := op.Run(ctx, o, r)
			st := f.stat(ctx, "k")
			if c.want != nil {
				Expect(err).To(MatchError(c.want))
				Expect(st.Exists).To(BeFalse(), "nothing is stored")
				return
			}
			Expect(err).NotTo(HaveOccurred())
			want := recordOf(cksum.CRC32C, 0, body)
			Expect([]*cksum.Cksum{o.Checksum, st.Checksum}).To(Equal([]*cksum.Cksum{&want, &want}))
		},
		trailerCases(),
	)

	DescribeTable("is the request's trailer, on UploadPart, and a part it cannot verify stores nothing", cephtest.On(denc.Tentacle),
		func(ctx SpecContext, c trailerCase) {
			body := []byte(partBody)
			f := newMPSite(ctx)
			id := f.initChecksumUpload(ctx, "x-amz-checksum-algorithm", "CRC32C")
			if c.early {
				f.env.Multipart = askEarlyParts{f.store}
			}
			o := f.partOf(id, 1, "")
			o.Body, o.Size, o.ChecksumField = bytes.NewReader(body), int64(len(body)), c.fields()
			r := f.req(http.MethodPut, "plain", "k")
			r.Trailers = c.trailers(body)
			err := op.Run(ctx, o, r)
			parts := f.parts(ctx, "k", id)
			if c.want != nil {
				Expect(err).To(MatchError(c.want))
				Expect(parts).To(BeEmpty(), "nothing is stored")
				return
			}
			Expect(err).NotTo(HaveOccurred())
			want := recordOf(cksum.CRC32C, cksum.FlagFullObject, body)
			Expect(o.Checksum).To(Equal(&want))
			Expect(parts).To(HaveExactElements(HaveField("Checksum", Equal(&want))))
		},
		trailerCases(),
	)
})

var _ = Describe("PutObject's checksum", cephtest.CheckCluster, func() {
	put := func(ctx context.Context, f *writeFixture, kv ...string) (*op.PutObject, error) {
		o := &op.PutObject{
			Body: strings.NewReader(checksummedBody), Size: int64(len(checksummedBody)), ACL: acl.DefaultPolicy(f.alice.Owner, "Alice"),
			ChecksumField: checksumFields(kv...),
		}
		return o, op.Run(ctx, o, f.req(http.MethodPut, "plain", "k"))
	}

	It("is verified and stored on both releases, the stored record reported", func(ctx SpecContext) {
		body := []byte(checksummedBody)
		f := newWriteSite(ctx)
		o, err := put(ctx, f, "x-amz-checksum-crc32", armorOf(cksum.CRC32, body))
		Expect(err).NotTo(HaveOccurred())
		want := recordOf(cksum.CRC32, 0, body)
		Expect([]*cksum.Cksum{o.Checksum, f.stat(ctx, "k").Checksum}).To(Equal([]*cksum.Cksum{&want, &want}))
	})

	It("refuses a body whose checksum is not the value supplied with BadDigest, storing nothing", func(ctx SpecContext) {
		f := newWriteSite(ctx)
		_, err := put(ctx, f, "x-amz-checksum-algorithm", "SHA256", "x-amz-checksum-sha256", armorOf(cksum.SHA256, []byte("other")))
		Expect(err).To(MatchError(op.ErrBadDigest))
		Expect(f.stat(ctx, "k").Exists).To(BeFalse())
	})

	It("is read after authorization: a refused requester learns nothing of the fields", func(ctx SpecContext) {
		f := newWriteSite(ctx)
		o := &op.PutObject{Body: strings.NewReader("x"), Size: 1, ChecksumField: checksumFields("x-amz-checksum-algorithm", "MD5")}
		r := f.req(http.MethodPut, "plain", "k")
		r.Identity = f.bob
		Expect(op.Run(ctx, o, r)).To(MatchError(op.ErrAccessDenied))
	})
})

var _ = Describe("UploadPart's checksum", cephtest.CheckCluster, func() {
	part := func(ctx context.Context, f *writeFixture, id string, c io.Reader, kv ...string) (*op.UploadPart, error) {
		o := f.partOf(id, 1, "")
		o.Body, o.Size, o.ChecksumField = c, int64(len(partBody)), checksumFields(kv...)
		return o, op.Run(ctx, o, f.req(http.MethodPut, "plain", "k"))
	}

	It("takes its upload's type and flags on Tentacle, as its record keeps them", cephtest.On(denc.Tentacle), func(ctx SpecContext) {
		body := []byte(partBody)
		f := newMPSite(ctx)
		id := f.initChecksumUpload(ctx, "x-amz-checksum-algorithm", "CRC32C")
		o, err := part(ctx, f, id, bytes.NewReader(body))
		Expect(err).NotTo(HaveOccurred())
		want := recordOf(cksum.CRC32C, cksum.FlagFullObject, body)
		Expect(o.Checksum).To(Equal(&want))
		Expect(f.parts(ctx, "k", id)).To(HaveExactElements(HaveField("Checksum", Equal(&want))))
	})

	It("refuses a part of another type than its upload's with InvalidRequest on Tentacle, reading no body and storing nothing", cephtest.On(denc.Tentacle), func(ctx SpecContext) {
		body := []byte(partBody)
		f := newMPSite(ctx)
		id := f.initChecksumUpload(ctx, "x-amz-checksum-algorithm", "CRC32C")
		c := &readCounter{r: bytes.NewReader(body)}
		_, err := part(ctx, f, id, c, "x-amz-checksum-sha256", armorOf(cksum.SHA256, body))
		Expect(err).To(MatchError(op.ErrInvalidRequest))
		Expect(c.reads).To(BeZero())
		Expect(f.parts(ctx, "k", id)).To(BeEmpty())
	})

	It("takes no upload type on Squid, but verifies the part's own value", cephtest.On(denc.Squid), func(ctx SpecContext) {
		body := []byte(partBody)
		f := newMPSite(ctx)
		id := f.initChecksumUpload(ctx, "x-amz-checksum-algorithm", "CRC32C")
		o, err := part(ctx, f, id, bytes.NewReader(body))
		Expect(err).NotTo(HaveOccurred())
		Expect(o.Checksum).To(BeNil(), "a part naming no algorithm")
		o, err = part(ctx, f, id, bytes.NewReader(body), "x-amz-checksum-sha256", armorOf(cksum.SHA256, body))
		Expect(err).NotTo(HaveOccurred())
		Expect(o.Checksum).To(Equal(new(recordOf(cksum.SHA256, 0, body))), "a part naming its own")
		_, err = part(ctx, f, id, bytes.NewReader(body), "x-amz-checksum-sha256", armorOf(cksum.SHA256, []byte("other")))
		Expect(err).To(MatchError(op.ErrBadDigest), "a part whose value is wrong")
	})

	It("answers NoSuchUpload for a missing upload before it reads a checksum field", func(ctx SpecContext) {
		body := []byte(partBody)
		f := newMPSite(ctx)
		_, err := part(ctx, f, "2~nope", bytes.NewReader(body), "x-amz-checksum-algorithm", "MD5")
		Expect(err).To(MatchError(op.ErrNoSuchUpload))
	})

	DescribeTable("UploadPartCopy reads no checksum field, its part taking its upload's type", cephtest.On(denc.Tentacle),
		func(ctx SpecContext, kv ...string) {
			body := []byte(partBody)
			f := newMPSite(ctx)
			id := f.initChecksumUpload(ctx, "x-amz-checksum-algorithm", "CRC32C")
			f.put(ctx, "src", body)
			o := f.copyPartOf(id, 1, "src", "")
			o.ChecksumField = checksumFields(kv...)
			Expect(op.Run(ctx, o, f.req(http.MethodPut, "plain", "k"))).To(Succeed())
			want := recordOf(cksum.CRC32C, cksum.FlagFullObject, body)
			Expect(o.Checksum).To(Equal(&want))
			Expect(f.parts(ctx, "k", id)).To(HaveExactElements(HaveField("Checksum", Equal(&want))))
		},
		Entry("an algorithm of another type and a wrong value", "x-amz-checksum-algorithm", "SHA256", "x-amz-checksum-sha256", "AAAAAA=="),
		Entry("an algorithm UploadPart refuses, MD5", "x-amz-checksum-algorithm", "MD5"),
		Entry("an algorithm UploadPart refuses, BLAKE3", "x-amz-checksum-algorithm", "BLAKE3"),
	)
})

var _ = Describe("CreateMultipartUpload's checksum", cephtest.CheckCluster, func() {
	It("gives the upload its type and flags on Tentacle and nothing on Squid", func(ctx SpecContext) {
		f := newMPSite(ctx)
		want := map[denc.Release]op.UploadChecksum{
			denc.Tentacle: {Type: cksum.CRC32, Flags: cksum.FlagComposite},
		}[f.store.Release()]
		o := &op.InitMultipart{
			ACL:           acl.DefaultPolicy(f.alice.Owner, "Alice"),
			ChecksumField: checksumFields("x-amz-checksum-algorithm", "CRC32", "x-amz-checksum-type", "COMPOSITE"),
		}
		Expect(op.Run(ctx, o, f.req(http.MethodPost, "plain", "k"))).To(Succeed())
		up, err := f.upload(ctx, "k", o.UploadID)
		Expect(err).NotTo(HaveOccurred())
		Expect([]op.UploadChecksum{o.Upload.Checksum, up.Checksum}).To(Equal([]op.UploadChecksum{want, want}))
	})

	It("refuses a type its algorithm does not permit with InvalidRequest, creating nothing", cephtest.On(denc.Tentacle), func(ctx SpecContext) {
		f := newMPSite(ctx)
		sent := f.written()
		o := &op.InitMultipart{
			ACL:           acl.DefaultPolicy(f.alice.Owner, "Alice"),
			ChecksumField: checksumFields("x-amz-checksum-algorithm", "SHA256", "x-amz-checksum-type", "FULL_OBJECT"),
		}
		Expect(op.Run(ctx, o, f.req(http.MethodPost, "plain", "k"))).To(MatchError(op.ErrInvalidRequest))
		Expect(sent.Ops()).To(BeEmpty())
	})
})

var _ = Describe("CompleteMultipartUpload's checksum", cephtest.CheckCluster, func() {
	var (
		f            *writeFixture
		id           string
		whole, doc   string
		first, other []byte
	)
	// startOf is an upload of two parts, created with the checksum
	// fields kv.
	startOf := func(ctx context.Context, kv ...string) {
		GinkgoHelper()
		f = newMPSite(ctx)
		id = f.initChecksumUpload(ctx, kv...)
		first, other = bytes.Repeat([]byte("one "), 5<<20/4), []byte("two")
		e1, e2 := f.uploadPart(ctx, "k", id, 1, first), f.uploadPart(ctx, "k", id, 2, other)
		whole = string(append(append([]byte{}, first...), other...))
		doc = completeDoc(xmlPart("1", e1), xmlPart("2", e2))
	}
	// start is a CRC64NVME upload of two parts.
	start := func(ctx context.Context) {
		GinkgoHelper()
		startOf(ctx, "x-amz-checksum-algorithm", "CRC64NVME")
	}
	complete := func(ctx context.Context, kv ...string) (*op.CompleteMultipart, error) {
		o := &op.CompleteMultipart{UploadID: id, ChecksumField: checksumFields(kv...)}
		return o, op.Run(ctx, o, f.bodyReq(http.MethodPost, "k", doc))
	}

	It("compares a CRC64NVME value and stores the combined checksum on Tentacle", cephtest.On(denc.Tentacle), func(ctx SpecContext) {
		start(ctx)
		o, err := complete(ctx, "x-amz-checksum-crc64nvme", armorOf(cksum.CRC64NVME, []byte(whole)))
		Expect(err).NotTo(HaveOccurred())
		want := recordOf(cksum.CRC64NVME, cksum.FlagV2|cksum.FlagCombined|cksum.FlagFullObject, []byte(whole))
		Expect([]*cksum.Cksum{o.Checksum, f.stat(ctx, "k").Checksum}).To(Equal([]*cksum.Cksum{&want, &want}))
	})

	DescribeTable("refuses on Tentacle, writing nothing", cephtest.On(denc.Tentacle),
		func(ctx SpecContext, want error, value func() []string) {
			start(ctx)
			_, err := complete(ctx, value()...)
			Expect(err).To(MatchError(want))
			Expect(f.stat(ctx, "k").Exists).To(BeFalse())
			_, err = f.upload(ctx, "k", id)
			Expect(err).NotTo(HaveOccurred(), "the upload is still in progress")
		},
		Entry("a wrong CRC64NVME value, with BadDigest", op.ErrBadDigest, func() []string {
			return []string{"x-amz-checksum-crc64nvme", armorOf(cksum.CRC64NVME, first)}
		}),
		Entry("a value of another type, with BadDigest", op.ErrBadDigest, func() []string {
			return []string{"x-amz-checksum-crc32", armorOf(cksum.CRC32, []byte(whole))}
		}),
		Entry("a value of a type with no Tentacle id, with BadDigest", op.ErrBadDigest, func() []string {
			return []string{"x-amz-checksum-md5", "AAAAAAAAAAAAAAAAAAAAAA=="}
		}),
		Entry("two values, with InvalidRequest", op.ErrInvalidRequest, func() []string {
			return []string{"x-amz-checksum-crc64nvme", armorOf(cksum.CRC64NVME, []byte(whole)), "x-amz-checksum-crc32", "AAAAAA=="}
		}),
	)

	It("answers a completion retried after it succeeded", cephtest.On(denc.Tentacle), func(ctx SpecContext) {
		start(ctx)
		value := armorOf(cksum.CRC64NVME, []byte(whole))
		first, err := complete(ctx, "x-amz-checksum-crc64nvme", value)
		Expect(err).NotTo(HaveOccurred())
		again, err := complete(ctx, "x-amz-checksum-crc64nvme", value)
		Expect(err).NotTo(HaveOccurred())
		Expect(again.ETag).To(Equal(first.ETag))
	})

	It("ignores the supplied values of an upload without a checksum type on Tentacle, which combines nothing", cephtest.On(denc.Tentacle), func(ctx SpecContext) {
		startOf(ctx)
		o, err := complete(ctx, "x-amz-checksum-crc64nvme", "AAAAAAAAAAA=", "x-amz-checksum-crc32", "AAAAAA==")
		Expect(err).NotTo(HaveOccurred(), "two values, neither compared")
		Expect(o.Checksum).To(BeNil())
	})

	It("answers an upload read's failure on Tentacle, completing nothing", cephtest.On(denc.Tentacle), func(ctx SpecContext) {
		start(ctx)
		f.site().Site.On(cephtap.Reads, f.at(f.uploadOf("k", id))).Refuse(cephtap.EIO)
		sent := f.written()
		_, err := complete(ctx, "x-amz-checksum-crc64nvme", armorOf(cksum.CRC64NVME, []byte(whole)))
		Expect(err).To(MatchError(op.ErrUnknown))
		Expect(sent.Ops()).To(BeEmpty())
	})

	It("ignores the supplied value on Squid, whose uploads combine nothing", cephtest.On(denc.Squid), func(ctx SpecContext) {
		start(ctx)
		stub := &countingUploads{MultipartStore: f.store}
		f.env.Multipart = stub
		o, err := complete(ctx, "x-amz-checksum-crc64nvme", "AAAAAAAAAAA=", "x-amz-checksum-crc32", "AAAAAA==")
		Expect(err).NotTo(HaveOccurred())
		Expect(o.Checksum).To(BeNil())
		Expect(stub.gets).To(Equal(1), "the upload's info is read once, for its crypt mode, not its type")
	})
})
