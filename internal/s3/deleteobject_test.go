//go:build integration

package s3_test

import (
	"cmp"
	"context"
	"net/http"
	"net/http/httptest"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jhoblitt/rgw-go/internal/acl"
	"github.com/jhoblitt/rgw-go/internal/denc"
	"github.com/jhoblitt/rgw-go/internal/meta"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephlink"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephtest"
)

// lockKey gives key in w's bucket a retention of mode to 2030-01-03.
func lockKey(ctx context.Context, w *writeWorld, key, mode string) {
	GinkgoHelper()
	e := denc.NewEncoder()
	meta.ObjectRetention{Mode: mode, RetainUntil: time.Date(2030, 1, 3, 0, 0, 0, 0, time.UTC)}.Encode(e, denc.Squid)
	Expect(w.store.SetObjectAttrs(ctx, w.stat(ctx, key), map[string][]byte{meta.AttrObjectRetention: e.Bytes()}, nil)).To(Succeed())
}

// expectNoContent checks rec is a 204 with no body and no type, as
// end_header sends a DeleteObject's
// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/rgw_rest_s3.cc#L3455-L3470).
func expectNoContent(rec *httptest.ResponseRecorder) {
	GinkgoHelper()
	Expect(rec.Code).To(Equal(204), rec.Body.String())
	Expect(rec.Body.Len()).To(BeZero())
	Expect(rec.Header()).NotTo(HaveKey("Content-Type"))
	Expect(rec.Header()).NotTo(HaveKey("Accept-Ranges"))
}

var _ = Describe("delete_obj", cephtest.CheckCluster, func() {
	var w *writeWorld
	BeforeEach(func(ctx SpecContext) { w = newWriteWorld(ctx, cephlink.Release()) })

	It("answers 204 with no body for an existing key, and removes it", func(ctx SpecContext) {
		rec := w.send(w.alice, http.MethodDelete, "/plain/src", "")
		expectNoContent(rec)
		Expect(rec.Header()).NotTo(haveHeaderAnyCase("x-amz-version-id"))
		Expect(rec.Header()).NotTo(haveHeaderAnyCase("x-amz-delete-marker"))
		Expect(w.stat(ctx, "src").Exists).To(BeFalse())
	})
	It("answers 204 for a missing key, as send_response turns -ENOENT into success", func() {
		expectNoContent(w.send(w.alice, http.MethodDelete, "/plain/missing", ""))
	})
	It("answers a missing bucket 404 and a requester the bucket refuses 403", func(ctx SpecContext) {
		expectError(w.send(w.alice, http.MethodDelete, "/nope/k", ""), 404, "NoSuchBucket")
		expectError(w.send(w.bob, http.MethodDelete, "/plain/src", ""), 403, "AccessDenied")
		Expect(w.stat(ctx, "src").Exists).To(BeTrue())
	})
	It("marks a requester-pays delete by a non-owner", func(ctx SpecContext) {
		w.grantBob(ctx, acl.PermWrite)
		w.setBucketInfo(ctx, func(i *meta.BucketInfo) { i.RequesterPays = true })
		rec := w.send(w.bob, http.MethodDelete, "/plain/src", "", "X-Amz-Request-Payer", "requester")
		expectNoContent(rec)
		Expect(exactHeader(rec.Header(), "x-amz-request-charged")).To(Equal("requester"))
	})
	DescribeTable("refuses a condition that does not parse with InvalidArgument and keeps the object",
		func(ctx SpecContext, hdr ...string) {
			expectError(w.send(w.alice, http.MethodDelete, "/plain/src", "", hdr...), 400, "InvalidArgument")
			Expect(w.stat(ctx, "src").Exists).To(BeTrue())
		},
		Entry("x-amz-delete-if-unmodified-since that parse_date refuses", "X-Amz-Delete-If-Unmodified-Since", "garbage"),
		Entry("x-amz-delete-if-unmodified-since sent empty", "X-Amz-Delete-If-Unmodified-Since", ""),
		Entry("x-amz-if-match-size that is no number", "X-Amz-If-Match-Size", "1x"),
		Entry("x-amz-if-match-last-modified-time that is no date", "X-Amz-If-Match-Last-Modified-Time", "yesterday"),
	)
	It("url-decodes the date conditions as get_params does", func(ctx SpecContext) {
		expectNoContent(w.send(w.alice, http.MethodDelete, "/plain/src", "", "X-Amz-Delete-If-Unmodified-Since", "2026-09-28T12%3A00%3A00Z"))
		Expect(w.stat(ctx, "src").Exists).To(BeFalse())
	})
	It("keeps an object changed after x-amz-delete-if-unmodified-since, with 412", func(ctx SpecContext) {
		expectError(w.send(w.alice, http.MethodDelete, "/plain/src", "", "X-Amz-Delete-If-Unmodified-Since", "2026-09-28T11:00:00Z"),
			412, "PreconditionFailed")
		Expect(w.stat(ctx, "src").Exists).To(BeTrue())
	})
	// What each delete of src below names, once it is there: no version, a
	// version, the marker of a delete before it, a version that src has not.
	theCurrent := func(context.Context) string { return "" }
	theVersion := func(ctx context.Context) string {
		w.putVersion(ctx, "src", "v1", "one")
		return "v1"
	}
	theMarker := func(ctx context.Context) string {
		expectNoContent(w.send(w.alice, http.MethodDelete, "/plain/src", ""))
		return w.markerOf(ctx, "src")
	}
	theMissing := func(context.Context) string { return "v9" }
	DescribeTable("names the version and the delete marker the delete reports, as send_response sends del_op->result",
		func(ctx SpecContext, flags uint32, arrange func(ctx context.Context) (versionID string), named string, marker bool) {
			w.setBucketInfo(ctx, func(i *meta.BucketInfo) { i.Flags |= flags })
			id := arrange(ctx)
			before := w.entriesOf(ctx, "src")
			target := "/plain/src"
			if id != "" {
				target += "?versionId=" + id
			}
			rec := w.send(w.alice, http.MethodDelete, target, "")
			expectNoContent(rec)
			after := w.entriesOf(ctx, "src")
			switch named {
			case "":
				Expect(rec.Header()).NotTo(haveHeaderAnyCase("x-amz-version-id"))
				Expect(after).To(Equal(before))
			case "the new marker":
				Expect(rec.Header()).To(HaveKeyWithValue("x-amz-version-id", []string{w.markerOf(ctx, "src")}))
				Expect(before[0].DeleteMarker).To(BeFalse())
			default:
				Expect(named).To(Equal("the version removed"))
				Expect(rec.Header()).To(HaveKeyWithValue("x-amz-version-id", []string{id}))
				Expect(after).To(HaveLen(len(before) - 1))
				Expect(cmp.Or(before[0].Key.Instance, meta.NullInstance)).To(Equal(id))
			}
			if marker {
				Expect(rec.Header()).To(HaveKeyWithValue("x-amz-delete-marker", []string{"true"}))
			} else {
				Expect(rec.Header()).NotTo(haveHeaderAnyCase("x-amz-delete-marker"), "dump_header only when delete_marker")
			}
		},
		Entry("a delete marker on an enabled bucket", uint32(meta.BucketVersioned), theCurrent, "the new marker", true),
		Entry("the null delete marker on a suspended bucket", uint32(meta.BucketVersioned|meta.BucketVersionsSuspended), theCurrent, "the new marker", true),
		Entry("a version removed", uint32(meta.BucketVersioned), theVersion, "the version removed", false),
		Entry("a delete marker removed by its version", uint32(meta.BucketVersioned), theMarker, "the version removed", true),
		Entry("the null delete marker removed by versionId=null", uint32(meta.BucketVersioned|meta.BucketVersionsSuspended), theMarker, "the version removed", true),
		Entry("a missing version, whose -ENOENT is the 204", uint32(meta.BucketVersioned), theMissing, "", false),
	)
	It("hands the store the version the query names", func(ctx SpecContext) {
		w.setBucketInfo(ctx, func(i *meta.BucketInfo) { i.Flags |= meta.BucketVersioned })
		w.putVersion(ctx, "src", "v1", "one")
		w.putVersion(ctx, "src", "v2", "two")
		expectNoContent(w.send(w.alice, http.MethodDelete, "/plain/src?versionId=v1", ""))
		Expect(w.versionsOf(ctx, "src")).To(Equal([]meta.ObjKey{{Name: "src", Instance: "v2"}, {Name: "src"}}))
	})
	// The bucket's flags carry object lock without BUCKET_VERSIONED;
	// versionId=null names src.
	Describe("on a bucket with object lock", func() {
		BeforeEach(func(ctx SpecContext) {
			w.setBucketInfo(ctx, func(i *meta.BucketInfo) { i.Flags |= meta.BucketObjLockEnabled })
			lockKey(ctx, w, "src", "GOVERNANCE")
		})
		It("answers a locked version 403 AccessDenied with radosgw's message, and keeps it", func(ctx SpecContext) {
			rec := w.send(w.alice, http.MethodDelete, "/plain/src?versionId=null", "")
			expectError(rec, 403, "AccessDenied")
			Expect(rec.Body.String()).To(ContainSubstring("<Message>forbidden by object lock</Message>"))
			Expect(w.stat(ctx, "src").Exists).To(BeTrue())
		})
		DescribeTable("reads x-amz-bypass-governance-retention url-decoded and \"true\" in any case, as get_params does",
			func(ctx SpecContext, removed bool, hdr ...string) {
				rec := w.send(w.alice, http.MethodDelete, "/plain/src?versionId=null", "", hdr...)
				if removed {
					expectNoContent(rec)
				} else {
					expectError(rec, 403, "AccessDenied")
				}
				Expect(w.stat(ctx, "src").Exists).To(Equal(!removed))
			},
			Entry("true, which the owner's bypass passes", true, "X-Amz-Bypass-Governance-Retention", "true"),
			Entry("TRUE", true, "X-Amz-Bypass-Governance-Retention", "TRUE"),
			Entry("%74rue, url-decoded first", true, "X-Amz-Bypass-Governance-Retention", "%74rue"),
			Entry("yes, which is not true", false, "X-Amz-Bypass-Governance-Retention", "yes"),
			Entry("absent", false),
		)
		It("bypasses no COMPLIANCE retention", func(ctx SpecContext) {
			lockKey(ctx, w, "src", "COMPLIANCE")
			expectError(w.send(w.alice, http.MethodDelete, "/plain/src?versionId=null", "", "X-Amz-Bypass-Governance-Retention", "true"), 403, "AccessDenied")
			Expect(w.stat(ctx, "src").Exists).To(BeTrue())
		})
	})
	// A version's lock attrs are read only on a bucket with object lock; on
	// any other they are not looked at, whatever they hold.
	DescribeTable("deletes an object carrying a retention on a bucket without object lock, checking no lock",
		func(ctx SpecContext, target string) {
			lockKey(ctx, w, "src", "COMPLIANCE")
			expectNoContent(w.send(w.alice, http.MethodDelete, target, ""))
			Expect(w.stat(ctx, "src").Exists).To(BeFalse())
		},
		Entry("naming no version", "/plain/src"),
		Entry("naming versionId=null", "/plain/src?versionId=null"),
	)
	Describe("on a bucket with MFA delete", func() {
		var (
			before []meta.ObjKey
			device mfaDevice
		)
		BeforeEach(func(ctx SpecContext) {
			w.setBucketInfo(ctx, func(i *meta.BucketInfo) { i.Flags |= meta.BucketVersioned | meta.BucketMFAEnabled })
			w.putVersion(ctx, "src", "v1", "one")
			before = w.versionsOf(ctx, "src")
			device = addDevice(w.store, &w.alice.Info)
			w.env.MFA = w.store
		})
		DescribeTable("deletes a version only under the owner's verified x-amz-mfa, and a delete marker needs none",
			func(ctx SpecContext, target string, deleted bool, hdr ...string) {
				if len(hdr) > 0 {
					hdr = []string{hdr[0], device.fill(hdr[1])}
				}
				rec := w.send(w.alice, http.MethodDelete, target, "", hdr...)
				if deleted {
					expectNoContent(rec)
					Expect(w.versionsOf(ctx, "src")).NotTo(Equal(before))
					return
				}
				expectError(rec, 403, "AccessDenied")
				Expect(w.versionsOf(ctx, "src")).To(Equal(before))
			},
			Entry("a version without x-amz-mfa", "/plain/src?versionId=v1", false),
			Entry("a version under a code that does not verify", "/plain/src?versionId=v1", false, "x-amz-mfa", "SERIAL WRONG"),
			Entry("a version under the owner's verified code", "/plain/src?versionId=v1", true, "x-amz-mfa", "SERIAL CODE"),
			Entry("the null version without x-amz-mfa", "/plain/src?versionId=null", false),
			Entry("no version without x-amz-mfa", "/plain/src", true),
		)
		It("refuses a version to another requester's own verified code", func(ctx SpecContext) {
			w.grantBob(ctx, acl.PermWrite)
			bobs := addDevice(w.store, &w.bob.Info)
			expectError(w.send(w.bob, http.MethodDelete, "/plain/src?versionId=v1", "", "x-amz-mfa", bobs.fill("SERIAL CODE")), 403, "AccessDenied")
			Expect(w.versionsOf(ctx, "src")).To(Equal(before))
		})
	})
	for _, rel := range []denc.Release{denc.Squid, denc.Tentacle} {
		Describe("on "+rel.String(), Label(rel.String()), func() {
			BeforeEach(func(ctx SpecContext) { w = newWriteWorld(ctx, rel) })
			DescribeTable("checks the match conditions as v19.2.7 and v20.2.4 do",
				func(ctx SpecContext, deleted bool, hdr ...string) {
					rec := w.send(w.alice, http.MethodDelete, "/plain/src", "", hdr...)
					if deleted {
						expectNoContent(rec)
					} else {
						expectError(rec, 412, "PreconditionFailed")
					}
					Expect(w.stat(ctx, "src").Exists).To(Equal(!deleted))
				},
				Entry("If-Match naming another ETag", false, "If-Match", `"wrong"`),
				Entry("If-Match sent empty, a condition no ETag meets", false, "If-Match", ""),
				Entry("If-Match naming the ETag", true, "If-Match", `"`+md5Hex("hello")+`"`),
				Entry("x-amz-if-match-size of another size", false, "X-Amz-If-Match-Size", "4"),
				Entry("x-amz-if-match-size of the size", true, "X-Amz-If-Match-Size", "5"),
				Entry("x-amz-if-match-last-modified-time of another time", false, "X-Amz-If-Match-Last-Modified-Time", "Mon, 28 Sep 2026 11:00:00 GMT"),
				Entry("x-amz-if-match-last-modified-time of the mtime", true, "X-Amz-If-Match-Last-Modified-Time", "Mon, 28 Sep 2026 12:00:00 GMT"),
			)
		})
	}
})
