//go:build integration

package s3_test

import (
	"context"
	"fmt"
	"maps"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strconv"
	"strings"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jhoblitt/rgw-go/internal/driver"
	"github.com/jhoblitt/rgw-go/internal/meta"
	"github.com/jhoblitt/rgw-go/internal/op"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephtap"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephtest"
	"github.com/jhoblitt/rgw-go/internal/testutil/rgwpause"
)

// partGateway sends a request of alice's to one gateway.
type partGateway func(ctx context.Context, method, target, body string, hdr ...string) *httptest.ResponseRecorder

// partVersions is an rgw-go and a radosgw on one site, for the uploads of the
// key k of alice's bucket plain whose parts name a versionId.
type partVersions struct {
	*ownWorld
	rgwgo, radosgw partGateway
	unended        string // what the one index entry that a radosgw leaves behind ends in, if it does
	counted        bool   // whether that entry is a part's, which the bucket's count holds
}

// partOf is a part of 5 MiB of c, two stripes.
func partOf(c string) string { return strings.Repeat(c, 5<<20) }

func newPartVersions(ctx context.Context, versioning string) *partVersions {
	GinkgoHelper()
	w := &partVersions{ownWorld: newOwnWorld(ctx)}
	at := rgwpause.Start(ctx, w.store).URL
	w.rgwgo = func(_ context.Context, method, target, body string, hdr ...string) *httptest.ResponseRecorder {
		return w.send(w.alice, method, target, body, hdr...)
	}
	w.radosgw = func(ctx context.Context, method, target, body string, hdr ...string) *httptest.ResponseRecorder {
		return aliceSends(ctx, at, method, target, body, hdr...)
	}
	if versioning != "" {
		w.version(versioning)
	}
	return w
}

func (w *partVersions) version(status string) {
	GinkgoHelper()
	Expect(w.do(w.alice, http.MethodPut, "/plain?versioning", "<VersioningConfiguration><Status>"+status+"</Status></VersioningConfiguration>")).To(Equal(ownOK))
}

// begins has alice begin an upload of plain's object k.
func (w *ownWorld) begins() string {
	GinkgoHelper()
	rec := w.send(w.alice, http.MethodPost, "/plain/k?uploads", "")
	Expect(ownAnswerOf(rec)).To(Equal(ownOK))
	_, after, _ := strings.Cut(rec.Body.String(), "<UploadId>")
	id, _, _ := strings.Cut(after, "</UploadId>")
	return id
}

// keeps has alice store body as target, an object of her bucket alices, which
// is created with its first.
func (w *ownWorld) keeps(target, body string) {
	GinkgoHelper()
	Expect(w.do(w.alice, http.MethodPut, "/alices", "")).To(Equal(ownOK))
	Expect(w.do(w.alice, http.MethodPut, target, body)).To(Equal(ownOK))
}

// partTarget is the target of part n of upload id, which names version unless that
// is empty.
func partTarget(n int, id, version string) string {
	target := "/plain/k?partNumber=" + strconv.Itoa(n) + "&uploadId=" + id
	if version != "" {
		target += "&versionId=" + url.QueryEscape(version)
	}
	return target
}

// completes completes upload id of parts through gw and returns the version id
// it answers.
func (w *partVersions) completes(ctx context.Context, gw partGateway, id string, parts ...string) string {
	GinkgoHelper()
	etags := make([]string, len(parts))
	for i, p := range parts {
		etags[i] = md5Hex(p)
	}
	rec := gw(ctx, http.MethodPost, "/plain/k?uploadId="+id, completion(etags...))
	Expect(ownAnswerOf(rec)).To(Equal(ownOK))
	for name, v := range rec.Header() { // rgw-go sends it as radosgw spells it
		if strings.EqualFold(name, "x-amz-version-id") {
			return v[0]
		}
	}
	return ""
}

// expectWhole checks that both gateways serve the object of parts, as version
// when it is not empty.
func (w *partVersions) expectWhole(ctx context.Context, version string, parts ...string) {
	GinkgoHelper()
	target := "/plain/k"
	if version != "" {
		target += "?versionId=" + url.QueryEscape(version)
	}
	for name, gw := range map[string]partGateway{"rgw-go": w.rgwgo, "radosgw": w.radosgw} {
		rec := gw(ctx, http.MethodGet, target, "")
		Expect(rec.Code).To(Equal(http.StatusOK), name)
		Expect(md5Hex(rec.Body.String())).To(Equal(md5Hex(strings.Join(parts, ""))), "%s serves %d bytes of the object's", name, rec.Body.Len())
	}
}

// stored are the names of plain's RADOS objects that belong to an upload's
// parts, less the bucket's marker.
func (w *partVersions) stored(ctx context.Context) []string {
	GinkgoHelper()
	rec := w.bucket(ctx, "plain")
	pool, ns, _ := w.store.Head(rec, meta.ObjKey{Name: "k"})
	names := []string{}
	for oid := range w.store.Site.Objects(pool, ns) {
		if name, ok := strings.CutPrefix(oid, rec.Info.Bucket.Marker+"__"); ok && (strings.HasPrefix(name, "multipart") || strings.HasPrefix(name, "shadow")) {
			names = append(names, name)
		}
	}
	return names
}

// indexed are the keys of plain's index, every shard's.
func (w *partVersions) indexed(ctx context.Context) []string {
	GinkgoHelper()
	rec, keys := w.bucket(ctx, "plain"), []string{}
	pool, ns, oid := w.store.Shard(rec, "k")
	for i := range rec.Info.Layout.Current.Layout.Normal.NumShards {
		shard := oid[:strings.LastIndexByte(oid, '.')+1] + strconv.Itoa(int(i))
		keys = slices.AppendSeq(keys, maps.Keys(w.store.Site.Object(pool, ns, shard).Omap))
	}
	return keys
}

// indexOf are the entries of plain's index shard that holds k.
func (w *partVersions) indexOf(ctx context.Context) map[string][]byte {
	GinkgoHelper()
	return maps.Clone(w.store.Site.Object(w.store.Shard(w.bucket(ctx, "plain"), "k")).Omap)
}

// uploadMeta is where the record of upload id of k and of its parts is.
func (w *partVersions) uploadMeta(ctx context.Context, id string) (pool, ns, oid string) {
	GinkgoHelper()
	up, err := w.store.GetUpload(ctx, w.bucket(ctx, "plain"), meta.ObjKey{Name: "k"}, id)
	Expect(err).NotTo(HaveOccurred())
	return w.store.UploadMeta(up)
}

// namesOf are the names a part n of two stripes has under the prefix
// "k.<drawn>", as a radosgw names those of a part without a versionId.
func namesOf(n int, drawn string) []string {
	return []string{fmt.Sprintf("multipart_k.%s.%d", drawn, n), fmt.Sprintf("shadow_k.%s.%d_1", drawn, n)}
}

// expectNothingLeft checks that the GC, the radosgw's own, frees every object
// of plain's parts but those that left names, that plain's index holds nothing
// but the unended entry, and that plain can be deleted.
func (w *partVersions) expectNothingLeft(ctx context.Context, left ...string) {
	GinkgoHelper()
	rgwpause.Admin(ctx, w.store, "gc", "process", "--include-all")
	Expect(w.stored(ctx)).To(ConsistOf(left), "the parts' objects once the GC has run")
	unended := 0
	for _, idx := range w.indexed(ctx) {
		Expect(w.unended != "" && strings.HasSuffix(idx, w.unended)).To(BeTrue(), "the index's %q", idx)
		unended++
	}
	if w.unended != "" {
		Expect(unended).To(Equal(1), "the entry a radosgw left")
	}
	if w.counted {
		Expect(w.do(w.alice, http.MethodDelete, "/plain", "")).To(Equal(ownAnswer{http.StatusConflict, "BucketNotEmpty"}))
		Expect(ownAnswerOf(w.radosgw(ctx, http.MethodDelete, "/plain", ""))).To(Equal(ownGone), "a radosgw's")
		return
	}
	Expect(w.do(w.alice, http.MethodDelete, "/plain", "")).To(Equal(ownGone))
}

var _ = Describe("a part whose request names a versionId", cephtest.CheckCluster, func() {
	const absent = "Zr9-nosuchversion.0123456789abc"
	for _, versioning := range []string{"", "Enabled", "Suspended"} {
		bucket := map[string]string{"": "never versioned", "Enabled": "with versioning", "Suspended": "whose versioning is suspended"}[versioning]
		for _, copied := range []bool{false, true} {
			form := map[bool]string{false: "UploadPart", true: "UploadPartCopy"}[copied]

			It(fmt.Sprintf("is stored, read and removed as one that names none: %s on a bucket %s", form, bucket), func(ctx SpecContext) {
				w := newPartVersions(ctx, "")
				bodies := []string{partOf("a"), partOf("b")}
				existing := absent
				if versioning != "" {
					// The source's versions differ, and k has one of its own.
					w.version("Enabled")
					rec := w.send(w.alice, http.MethodPut, "/plain/k", "older")
					Expect(ownAnswerOf(rec)).To(Equal(ownOK))
					existing = exactHeader(rec.Header(), "x-amz-version-id")
					Expect(existing).NotTo(BeEmpty())
					w.version(versioning)
				}
				for i, b := range bodies {
					w.keeps("/alices/src"+strconv.Itoa(i), b)
				}
				sends := func(id string, n int, body, version string) {
					GinkgoHelper()
					if !copied {
						rec := w.send(w.alice, http.MethodPut, partTarget(n, id, version), body)
						Expect(ownAnswerOf(rec)).To(Equal(ownOK))
						Expect(rec.Header()).NotTo(haveHeaderAnyCase("x-amz-version-id"))
						return
					}
					i := 0
					if body == bodies[1] {
						i = 1
					}
					rec := w.send(w.alice, http.MethodPut, partTarget(n, id, version), "", "Content-Length", "0", "X-Amz-Copy-Source", "/alices/src"+strconv.Itoa(i))
					Expect(ownAnswerOf(rec)).To(Equal(ownOK))
					Expect(rec.Body.String()).To(ContainSubstring(md5Hex(body)))
				}
				for _, ids := range [][2]string{{absent, absent}, {absent, ""}, {"", absent}, {existing, absent}, {"null", existing}} {
					id := w.begins()
					sends(id, 1, bodies[0], ids[0])
					sends(id, 2, bodies[1], ids[1])
					Expect(w.stored(ctx)).To(ConsistOf(append(namesOf(1, id), namesOf(2, id)...)), "the parts naming %q", ids)
					version := w.completes(ctx, w.rgwgo, id, bodies...)
					switch versioning {
					case "":
						Expect(version).To(BeEmpty())
					case "Enabled":
						Expect(version).To(MatchRegexp(newInstance))
						Expect(ids).NotTo(ContainElement(version))
					default:
						Expect(version).To(Equal("null"))
					}
					w.expectWhole(ctx, "", bodies...)
					w.expectWhole(ctx, version, bodies...)
					target := "/plain/k"
					if version != "" {
						target += "?versionId=" + version
					}
					Expect(w.do(w.alice, http.MethodDelete, target, "")).To(Equal(ownGone))
					rgwpause.Admin(ctx, w.store, "gc", "process", "--include-all")
				}
				if versioning != "" {
					rec := w.send(w.alice, http.MethodGet, "/plain/k", "")
					Expect(rec.Body.String()).To(Equal("older"), "the version the parts named")
					Expect(w.do(w.alice, http.MethodDelete, "/plain/k?versionId="+existing, "")).To(Equal(ownGone))
				}
				w.expectNothingLeft(ctx)
			})
		}

		It("replaces the part sent before it under another id, and goes with an abort, on a bucket "+bucket, func(ctx SpecContext) {
			w := newPartVersions(ctx, versioning)
			first, second, last := partOf("a"), partOf("c"), partOf("b")
			for _, ids := range [][2]string{{absent, "other"}, {absent, ""}, {"", absent}} {
				for _, aborted := range []bool{false, true} {
					id := w.begins()
					Expect(w.do(w.alice, http.MethodPut, partTarget(1, id, ids[0]), first)).To(Equal(ownOK))
					Expect(w.do(w.alice, http.MethodPut, partTarget(1, id, ids[1]), second)).To(Equal(ownOK), "part 1 again, %q after %q", ids[1], ids[0])
					Expect(w.do(w.alice, http.MethodPut, partTarget(2, id, ids[0]), last)).To(Equal(ownOK))
					Expect(w.stored(ctx)).To(HaveLen(6))
					Expect(w.stored(ctx)).NotTo(ContainElement(ContainSubstring(":")), "no name holds an instance")
					if aborted {
						Expect(w.do(w.alice, http.MethodDelete, "/plain/k?uploadId="+id, "")).To(Equal(ownGone))
						rgwpause.Admin(ctx, w.store, "gc", "process", "--include-all")
						Expect(w.stored(ctx)).To(BeEmpty())
						continue
					}
					version := w.completes(ctx, w.rgwgo, id, second, last)
					w.expectWhole(ctx, version, second, last)
					target := "/plain/k"
					if version != "" {
						target += "?versionId=" + version
					}
					Expect(w.do(w.alice, http.MethodDelete, target, "")).To(Equal(ownGone))
					rgwpause.Admin(ctx, w.store, "gc", "process", "--include-all")
				}
			}
			w.expectNothingLeft(ctx)
		})
	}

	It("is completed by a radosgw as one that names none", func(ctx SpecContext) {
		w := newPartVersions(ctx, "Enabled")
		first, last := partOf("a"), partOf("b")
		id := w.begins()
		Expect(w.do(w.alice, http.MethodPut, partTarget(1, id, absent), first)).To(Equal(ownOK))
		Expect(w.do(w.alice, http.MethodPut, partTarget(2, id, "other"), last)).To(Equal(ownOK))
		version := w.completes(ctx, w.radosgw, id, first, last)
		w.expectWhole(ctx, version, first, last)
		Expect(w.do(w.alice, http.MethodDelete, "/plain/k?versionId="+version, "")).To(Equal(ownGone))
		w.expectNothingLeft(ctx)
	})

	// A radosgw stores the first object of such a part without the id, and
	// names it with the id from then on.
	DescribeTable("that a radosgw stored and completed is read, copied and freed by rgw-go, where a radosgw reads 404",
		func(ctx SpecContext, versioning, firstID, lastID, last string, again bool) {
			w := newPartVersions(ctx, versioning)
			id, first := w.begins(), partOf("a")
			if again {
				Expect(ownAnswerOf(w.radosgw(ctx, http.MethodPut, partTarget(1, id, ""), "sent before"))).To(Equal(ownOK))
			}
			Expect(ownAnswerOf(w.radosgw(ctx, http.MethodPut, partTarget(1, id, firstID), first))).To(Equal(ownOK))
			Expect(ownAnswerOf(w.radosgw(ctx, http.MethodPut, partTarget(2, id, lastID), last))).To(Equal(ownOK))
			version := w.completes(ctx, w.radosgw, id, first, last)

			if !again { // else a radosgw serves the first part and breaks off at the second
				got := w.radosgw(ctx, http.MethodGet, "/plain/k", "")
				Expect(got.Code).To(Equal(http.StatusNotFound), "a radosgw's; one that reads it has no part of this spec to hold")
			}
			got := w.rgwgo(ctx, http.MethodGet, "/plain/k", "")
			Expect(got.Code).To(Equal(http.StatusOK))
			Expect(md5Hex(got.Body.String())).To(Equal(md5Hex(first+last)), "rgw-go serves %d bytes of it", got.Body.Len())
			Expect(ownAnswerOf(w.rgwgo(ctx, http.MethodPut, "/plain/copy", "", "Content-Length", "0", "X-Amz-Copy-Source", "/plain/k"))).To(Equal(ownOK))

			target := "/plain/k"
			if version != "" {
				target += "?versionId=" + version
			}
			Expect(w.do(w.alice, http.MethodDelete, target, "")).To(Equal(ownGone))
			rgwpause.Admin(ctx, w.store, "gc", "process", "--include-all")
			got = w.rgwgo(ctx, http.MethodGet, "/plain/copy", "")
			Expect(md5Hex(got.Body.String())).To(Equal(md5Hex(first+last)), "the copy, once the object is gone")
			copied := "/plain/copy"
			if versioning == "Enabled" {
				copied += "?versionId=" + got.Header().Get("X-Amz-Version-Id") + exactHeader(got.Header(), "x-amz-version-id")
			}
			Expect(w.do(w.alice, http.MethodDelete, copied, "")).To(Equal(ownGone))
			if again { // a radosgw's completion looks for the one under the id, and for the other without it
				w.unended, w.counted = ".1\x00i"+firstID, true
				w.expectNothingLeft(ctx, namesOf(1, id)[0])
			} else {
				w.expectNothingLeft(ctx)
			}
		},
		Entry("both parts under one id", "", absent, absent, partOf("b"), false),
		Entry("both parts under one id, with versioning", "Enabled", absent, absent, partOf("b"), false),
		Entry("both parts under one id, the first sent again", "", absent, absent, partOf("b"), true),
		Entry("a last part of one stripe under none", "", absent, "", "last", false),
		Entry("a last part of one stripe under another", "Enabled", absent, "other", "last", false),
	)

	It("that a radosgw stored is sent again before rgw-go completes the upload, and goes with an abort", func(ctx SpecContext) {
		w := newPartVersions(ctx, "")
		first, last := partOf("a"), partOf("b")
		for _, ids := range [][2]string{{absent, absent}, {absent, ""}, {"", absent}} {
			for _, aborted := range []bool{false, true} {
				before := w.stored(ctx)
				id := w.begins()
				Expect(ownAnswerOf(w.radosgw(ctx, http.MethodPut, partTarget(1, id, ids[0]), first))).To(Equal(ownOK))
				Expect(ownAnswerOf(w.radosgw(ctx, http.MethodPut, partTarget(2, id, ids[1]), last))).To(Equal(ownOK))
				Expect(w.stored(ctx)).To(ContainElements(namesOf(1, id)[0], namesOf(2, id)[0]), "the first objects, without the id")
				if !aborted {
					doc := completion(md5Hex(first), md5Hex(last))
					rec := w.rgwgo(ctx, http.MethodPost, "/plain/k?uploadId="+id, doc)
					Expect(rec.Code).To(Equal(http.StatusBadRequest), "%q", ids)
					Expect(rec.Body.String()).To(ContainSubstring("<Code>InvalidPart</Code>"))
					for i, body := range []string{first, last} {
						if ids[i] != "" {
							// No record names the later stripes of a part's earlier upload.
							before = append(before, strings.Replace(namesOf(i+1, id)[1], "_", ":"+absent+"_", 1))
							Expect(w.do(w.alice, http.MethodPut, partTarget(i+1, id, ""), body)).To(Equal(ownOK))
						}
					}
					w.expectWhole(ctx, w.completes(ctx, w.rgwgo, id, first, last), first, last)
					Expect(w.do(w.alice, http.MethodDelete, "/plain/k", "")).To(Equal(ownGone))
				} else {
					Expect(w.do(w.alice, http.MethodDelete, "/plain/k?uploadId="+id, "")).To(Equal(ownGone))
				}
				rgwpause.Admin(ctx, w.store, "gc", "process", "--include-all")
				Expect(w.stored(ctx)).To(ConsistOf(before), "%q, aborted: %t", ids, aborted)
			}
		}
	})

	It("completes a radosgw's parts sent again under one id, which both gateways read", func(ctx SpecContext) {
		w := newPartVersions(ctx, "")
		id, first, last := w.begins(), partOf("a"), partOf("b")
		for n, body := range []string{first, last} {
			for _, version := range []string{"", absent} {
				Expect(ownAnswerOf(w.radosgw(ctx, http.MethodPut, partTarget(n+1, id, version), body))).To(Equal(ownOK))
			}
		}
		w.completes(ctx, w.rgwgo, id, first, last)
		w.expectWhole(ctx, "", first, last)
		Expect(w.do(w.alice, http.MethodDelete, "/plain/k", "")).To(Equal(ownGone))
		// No record names the later stripes of the parts' earlier uploads.
		w.expectNothingLeft(ctx, namesOf(1, id)[1], namesOf(2, id)[1])
	})

	DescribeTable("sent again by a radosgw under an id that not all of the upload's parts have is sent once more before the completion",
		func(ctx SpecContext, ids ...string) {
			first, last := partOf("a"), partOf("b")
			w := newPartVersions(ctx, "")
			id := w.begins()
			for n, body := range []string{first, last} {
				for _, version := range []string{"", ids[n]} {
					Expect(ownAnswerOf(w.radosgw(ctx, http.MethodPut, partTarget(n+1, id, version), body))).To(Equal(ownOK))
				}
			}
			rec := w.rgwgo(ctx, http.MethodPost, "/plain/k?uploadId="+id, completion(md5Hex(first), md5Hex(last)))
			Expect(ownAnswerOf(rec)).To(Equal(ownAnswer{http.StatusBadRequest, "InvalidPart"}))
			for n, body := range []string{first, last} {
				if ids[n] != "" {
					Expect(w.do(w.alice, http.MethodPut, partTarget(n+1, id, ""), body)).To(Equal(ownOK))
				}
			}
			w.expectWhole(ctx, w.completes(ctx, w.rgwgo, id, first, last), first, last)
		},
		Entry("the first part's", absent, ""),
		Entry("the last part's", "", absent),
		Entry("each part's its own", absent, "other"),
	)

	// A radosgw indexes a part it is sent again under its id, reading the id back
	// from the part's name, and its own abort leaves the entries of earlier uploads.
	DescribeTable("that a radosgw was sent again goes with rgw-go's abort, its index entries included",
		func(ctx SpecContext, ids ...string) {
			w := newPartVersions(ctx, "")
			id, body := w.begins(), partOf("a")
			for _, version := range ids {
				Expect(ownAnswerOf(w.radosgw(ctx, http.MethodPut, partTarget(1, id, version), body))).To(Equal(ownOK))
			}
			Expect(w.do(w.alice, http.MethodDelete, "/plain/k?uploadId="+id, "")).To(Equal(ownGone))
			left := []string{}
			if ids[0] == "" && ids[1] != "null" { // no record names the later stripes of it
				left = append(left, namesOf(1, id)[1])
			}
			w.expectNothingLeft(ctx, left...)
		},
		Entry("under an id", "", absent),
		Entry("twice under one id", absent, absent, absent),
		Entry("under an id with an underscore", "a_b", "a_b", "a_b"),
		Entry("under an id that begins with one", "_ab", "_ab", "_ab"),
		Entry("under null", "", "null", "null"),
	)

	It("that a radosgw was sent again under an id that begins with an underscore outlives a radosgw's abort", func(ctx SpecContext) {
		w := newPartVersions(ctx, "")
		id := w.begins()
		for range 3 {
			Expect(ownAnswerOf(w.radosgw(ctx, http.MethodPut, partTarget(1, id, "_ab"), partOf("a")))).To(Equal(ownOK))
		}
		Expect(ownAnswerOf(w.radosgw(ctx, http.MethodDelete, "/plain/k?uploadId="+id, ""))).To(Equal(ownGone))
		rgwpause.Admin(ctx, w.store, "gc", "process", "--include-all")
		stray := MatchRegexp(`multipart_ab_k\.[0-9A-Za-z_-]{32}\.1`)
		Expect(w.stored(ctx)).To(ContainElements(stray, stray), "a radosgw's; one that leaves none has no part of the registry's entry to hold")
		keys := w.indexed(ctx)
		Expect(keys).To(ContainElement(stray), "of the second sending")
		AddReportEntry("the index after it", fmt.Sprintf("%q", keys))
	})

	for _, version := range []string{absent, "a_b", "_ab"} {
		It("that a radosgw was sent again leaves nothing where rgw-go died in the completion and the upload is aborted, named "+version, func(ctx SpecContext) {
			w := newPartVersions(ctx, "")
			id, first := w.begins(), partOf("a")
			for range 2 {
				Expect(ownAnswerOf(w.radosgw(ctx, http.MethodPut, partTarget(1, id, version), first))).To(Equal(ownOK))
			}
			dies := w.store.Site.Gateway(ctx, nil, driver.Options{})
			rec := w.bucket(ctx, "plain")
			up, err := dies.GetUpload(ctx, rec, meta.ObjKey{Name: "k"}, id)
			Expect(err).NotTo(HaveOccurred())
			_, _, shard := w.store.Shard(rec, "k")
			dies.Tap.On(cephtap.Object(shard), cephtap.Calls("bucket_complete_op")).
				Before(func(context.Context, cephtap.Op) { Expect(dies.Tap.Direct.Close()).To(Succeed()) }).Send()
			_, err = dies.Complete(ctx, up, []op.CompletePart{{Number: 1, ETag: md5Hex(first)}})
			AddReportEntry("the dead gateway's answer", fmt.Sprint(err))
			w.expectWhole(ctx, "", first)
			pool, ns, oid := w.uploadMeta(ctx, id)
			p, err := w.store.Site.Tap.Pool(ctx, pool, ns)
			Expect(err).NotTo(HaveOccurred())
			lockers, err := p.ListLockers(ctx, oid, "RGWCompleteMultipart")
			Expect(err).NotTo(HaveOccurred())
			for _, l := range lockers {
				Expect(p.BreakLock(ctx, oid, "RGWCompleteMultipart", l.Client, l.Cookie)).To(Succeed())
			}
			Expect(w.do(w.alice, http.MethodDelete, "/plain/k?uploadId="+id, "").Status).To(BeElementOf(http.StatusNoContent, http.StatusNotFound))
			w.expectWhole(ctx, "", first)
			Expect(w.do(w.alice, http.MethodDelete, "/plain/k", "")).To(Equal(ownGone))
			w.unended = "k" // the dead gateway's op stays on it
			w.expectNothingLeft(ctx)
		})
	}

	It("that a radosgw stored under null is completed as one that names none", func(ctx SpecContext) {
		w := newPartVersions(ctx, "")
		id, first, last := w.begins(), partOf("a"), partOf("b")
		Expect(ownAnswerOf(w.radosgw(ctx, http.MethodPut, partTarget(1, id, "null"), first))).To(Equal(ownOK))
		Expect(ownAnswerOf(w.radosgw(ctx, http.MethodPut, partTarget(2, id, ""), last))).To(Equal(ownOK))
		w.completes(ctx, w.rgwgo, id, first, last)
		w.expectWhole(ctx, "", first, last)
		Expect(w.do(w.alice, http.MethodDelete, "/plain/k", "")).To(Equal(ownGone))
		w.expectNothingLeft(ctx)
	})

	// librados' C API, which rgw-go calls, ends a name at a NUL byte.
	It("that a radosgw stored under an id with a NUL byte is refused at rgw-go's completion, and is 500 to read where a radosgw completed it", func(ctx SpecContext) {
		w := newPartVersions(ctx, "")
		first := partOf("a")
		for _, byRadosgw := range []bool{false, true} {
			id := w.begins()
			for range 2 {
				Expect(ownAnswerOf(w.radosgw(ctx, http.MethodPut, partTarget(1, id, "a\x00b"), first))).To(Equal(ownOK))
			}
			if byRadosgw {
				w.completes(ctx, w.radosgw, id, first)
				Expect(md5Hex(w.radosgw(ctx, http.MethodGet, "/plain/k", "").Body.String())).To(Equal(md5Hex(first)), "a radosgw reads it")
				Expect(ownAnswerOf(w.rgwgo(ctx, http.MethodGet, "/plain/k", ""))).To(Equal(ownAnswer{http.StatusInternalServerError, "InternalError"}))
				Expect(ownAnswerOf(w.radosgw(ctx, http.MethodDelete, "/plain/k", ""))).To(Equal(ownGone))
			} else {
				rec := w.rgwgo(ctx, http.MethodPost, "/plain/k?uploadId="+id, completion(md5Hex(first)))
				Expect(ownAnswerOf(rec)).To(Equal(ownAnswer{http.StatusBadRequest, "InvalidPart"}))
				Expect(ownAnswerOf(w.radosgw(ctx, http.MethodDelete, "/plain/k?uploadId="+id, ""))).To(Equal(ownGone))
			}
			// No name with a NUL byte may stay for the site's own clean-up, which is a client of the same API.
			rgwpause.Admin(ctx, w.store, "gc", "process", "--include-all")
		}
	})

	It("still copies the version its x-amz-copy-source names", func(ctx SpecContext) {
		w := newPartVersions(ctx, "Enabled")
		var versions []string
		for _, body := range []string{"older", "newer"} {
			rec := w.send(w.alice, http.MethodPut, "/plain/src", body)
			Expect(ownAnswerOf(rec)).To(Equal(ownOK))
			versions = append(versions, exactHeader(rec.Header(), "x-amz-version-id"))
		}
		id := w.begins()
		for source, body := range map[string]string{"/plain/src?versionId=" + versions[0]: "older", "/plain/src": "newer"} {
			rec := w.send(w.alice, http.MethodPut, partTarget(1, id, versions[1]), "", "Content-Length", "0", "X-Amz-Copy-Source", source)
			Expect(ownAnswerOf(rec)).To(Equal(ownOK))
			Expect(rec.Body.String()).To(ContainSubstring(md5Hex(body)), source)
		}
		Expect(ownAnswerOf(w.send(w.alice, http.MethodPut, partTarget(1, id, versions[1]), "", "Content-Length", "0", "X-Amz-Copy-Source", "/plain/src?versionId="+absent)).Status).
			To(Equal(http.StatusNotFound), "a source version there is none of")
	})
})
