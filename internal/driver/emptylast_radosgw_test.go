//go:build integration

package driver_test

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"strings"

	"github.com/aws/aws-sdk-go-v2/aws"
	awss3 "github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jhoblitt/rgw-go/internal/denc"
	"github.com/jhoblitt/rgw-go/internal/driver"
	"github.com/jhoblitt/rgw-go/internal/meta"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephlink"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephtap"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephtest"
)

// listedParts is what g's GetObjectAttributes lists of key, page parts a time:
// the number and size of each part, and the count.
func listedParts(ctx context.Context, g *awss3.Client, key string, page int32) (parts []string, total int32) {
	GinkgoHelper()
	in := &awss3.GetObjectAttributesInput{
		Bucket: aws.String("mixed"), Key: aws.String(key), MaxParts: aws.Int32(page),
		ObjectAttributes: []types.ObjectAttributes{types.ObjectAttributesObjectParts},
	}
	for range 10 {
		out, err := g.GetObjectAttributes(ctx, in)
		Expect(err).NotTo(HaveOccurred())
		Expect(out.ObjectParts).NotTo(BeNil())
		for _, p := range out.ObjectParts.Parts {
			parts = append(parts, fmt.Sprintf("%d: %d", aws.ToInt32(p.PartNumber), aws.ToInt64(p.Size)))
		}
		total = aws.ToInt32(out.ObjectParts.TotalPartsCount)
		if !aws.ToBool(out.ObjectParts.IsTruncated) {
			return parts, total
		}
		in.PartNumberMarker = out.ObjectParts.NextPartNumberMarker
	}
	Fail("the listing of the parts of " + key + " does not end")
	return nil, 0
}

var _ = Describe("an upload whose last part is empty", cephtest.CheckCluster, func() {
	for _, compression := range []string{"", "zlib"} {
		for _, class := range []string{"", cold} {
			It(fmt.Sprintf("completes and is read by both gateways, whichever took its parts, compression %q, storage class %q", compression, class), func(ctx SpecContext) {
				// shapes are the parts before the empty one.
				shapes := map[string][]string{
					"one":   {strings.Repeat("a1 ", 2<<20)},
					"three": {strings.Repeat("a1 ", 2<<20), strings.Repeat("b1 ", 2<<20), strings.Repeat("c1 ", 1<<10)},
				}
				w := newMixedSiteOf(ctx, "", compression)
				for from, g := range map[string]*awss3.Client{"rgw-go": w.rgwGo, "radosgw": w.radosgw} {
					for shape, full := range shapes {
						key := from + shape
						parts := append(append([]string{}, full...), "")
						last := int32(len(parts)) //nolint:gosec // a part number
						u := begin(ctx, g, key, class, parts...)
						by := g
						if compression != "" {
							by = w.rgwGo
							// docs/ceph-upstream-bugs.md, "radosgw refuses to complete a compressed upload whose last part is empty"
							_, err := u.complete(ctx, w.radosgw)
							Expect(statusOf(err)).To(Equal(http.StatusBadRequest), "radosgw's completion of %s: %v", key, err)
						}
						done, err := u.complete(ctx, by)
						Expect(err).NotTo(HaveOccurred(), key)
						Expect(aws.ToString(done.ETag)).To(HaveSuffix(fmt.Sprintf(`-%d"`, last)))

						// What is stored is what the same parts without the empty one give.
						without := begin(ctx, g, key+"without", class, full...)
						Expect(without.complete(ctx, w.rgwGo)).Error().NotTo(HaveOccurred())
						st, plain := w.stat(ctx, key), w.stat(ctx, key+"without")
						Expect(st.Compression).To(Equal(plain.Compression), "%s's compression", key)
						Expect(st.Compression != nil).To(Equal(compression != ""), "%s is compressed as its class says", key)
						Expect(st.Size).To(Equal(plain.Size))
						rule := st.Manifest.Rules[st.Manifest.ObjSize]
						Expect(rule.StartPartNum).To(BeEquivalentTo(last), "the manifest's last rule is the empty part's")

						for _, collected := range []bool{false, true} {
							if collected {
								w.collect(ctx) // the empty part's own object, which nothing reads, goes
							}
							Expect(w.fault(ctx, u, nil)).To(BeEmpty(), "%s, collected %t", key, collected)
							ofs, total := 0, len(u.body)
							for i, body := range full {
								Expect(getPart(ctx, w.rgwGo, key, int32(i+1), body)).To(Equal(partAnswer{ //nolint:gosec // a part number
									status: http.StatusPartialContent, rng: fmt.Sprintf("bytes %d-%d/%d", ofs, ofs+len(body)-1, total),
									length: int64(len(body)), parts: last, bodyIsIt: true,
								}), "part %d of %s, collected %t", i+1, key, collected)
								ofs += len(body)
							}
							Expect(getPart(ctx, w.rgwGo, key, last, "")).To(Equal(partAnswer{status: http.StatusOK, parts: last, bodyIsIt: true}), "the empty part of %s, collected %t", key, collected)
							Expect(partETag(ctx, w.rgwGo, key, last)).To(Equal(aws.ToString(done.ETag)), "the object's ETag")
							Expect(getPart(ctx, w.rgwGo, key, last+1, "")).To(Equal(partAnswer{status: http.StatusBadRequest}), "past the last part of %s", key)
							// docs/ceph-upstream-bugs.md, "radosgw forgets an empty last part of a completed upload"
							Expect(getPart(ctx, w.radosgw, key, last, "")).To(Equal(partAnswer{status: http.StatusBadRequest}))
						}

						want := make([]string, 0, last)
						for i, body := range parts {
							want = append(want, fmt.Sprintf("%d: %d", i+1, len(body)))
						}
						for _, page := range []int32{1, last - 1, last} {
							got, total := listedParts(ctx, w.rgwGo, key, page)
							Expect(got).To(Equal(want), "%s, %d a page", key, page)
							Expect(total).To(Equal(last), "%s's count", key)
						}
						if cephlink.Release() >= denc.Tentacle { // Squid's radosgw has no GetObjectAttributes
							_, total := listedParts(ctx, w.radosgw, key, 1000)
							Expect(total).To(Equal(last-1), "radosgw's count")
						}

						for name, g := range map[string]*awss3.Client{"rgw-go": w.rgwGo, "radosgw": w.radosgw} {
							out, err := g.GetObject(ctx, &awss3.GetObjectInput{Bucket: aws.String("mixed"), Key: aws.String(key), Range: aws.String("bytes=-10")})
							Expect(err).NotTo(HaveOccurred())
							Expect(io.ReadAll(out.Body)).To(BeEquivalentTo(u.body[len(u.body)-10:]), "%s, the last bytes from %s", key, name)
							Expect(out.Body.Close()).To(Succeed())
							copied := *u
							copied.key = key + "copy" + name
							Expect(g.CopyObject(ctx, &awss3.CopyObjectInput{
								Bucket: aws.String("mixed"), Key: aws.String(copied.key), CopySource: aws.String("mixed/" + key), StorageClass: types.StorageClass(class),
							})).Error().NotTo(HaveOccurred())
							Expect(w.fault(ctx, &copied, nil)).To(BeEmpty(), "%s's copy of %s", name, key)
						}
					}
				}
			})
		}
	}

	It("keeps an empty part alone as it was, not compressed", func(ctx SpecContext) {
		w := newMixedSiteOf(ctx, "", "zlib")
		for from, g := range map[string]*awss3.Client{"rgw-go": w.rgwGo, "radosgw": w.radosgw} {
			for to, by := range map[string]*awss3.Client{"rgw-go": w.rgwGo, "radosgw": w.radosgw} {
				key := from + to
				u := begin(ctx, g, key, "", "")
				done, err := u.complete(ctx, by)
				Expect(err).NotTo(HaveOccurred())
				Expect(aws.ToString(done.ETag)).To(HaveSuffix(`-1"`))
				st := w.stat(ctx, key)
				Expect(st.Compression).To(BeNil(), key)
				_, ok := st.Manifest.EmptyLastPart()
				Expect(ok).To(BeFalse(), "it follows no part")
				Expect(w.fault(ctx, u, nil)).To(BeEmpty(), key)
			}
		}
	})

	It("completes where the empty part is a copy of an object without bytes", func(ctx SpecContext) {
		w := newMixedSiteOf(ctx, "", "zlib")
		put(ctx, w.radosgw, "nothing", "", "")
		for from, g := range map[string]*awss3.Client{"rgw-go": w.rgwGo, "radosgw": w.radosgw} {
			u := begin(ctx, g, from, "", partBody)
			out, err := g.UploadPartCopy(ctx, &awss3.UploadPartCopyInput{
				Bucket: aws.String("mixed"), Key: aws.String(u.key), UploadId: aws.String(u.id), PartNumber: aws.Int32(2), CopySource: aws.String("mixed/nothing"),
			})
			Expect(err).NotTo(HaveOccurred())
			u.parts = append(u.parts, types.CompletedPart{PartNumber: aws.Int32(2), ETag: out.CopyPartResult.ETag})
			Expect(u.complete(ctx, w.rgwGo)).Error().NotTo(HaveOccurred())
			Expect(w.fault(ctx, u, nil)).To(BeEmpty(), "parts copied through %s", from)
			Expect(getPart(ctx, w.rgwGo, u.key, 2, "")).To(Equal(partAnswer{status: http.StatusOK, parts: 2, bodyIsIt: true}))
		}
	})

	DescribeTable("is refused where the compression of its parts with bytes differs, as one without it is",
		func(ctx SpecContext, parts ...string) {
			w := newMixedSiteOf(ctx, "", "zlib")
			u := begin(ctx, w.rgwGo, "k", "", partBody)
			w.Site.EditZone("", func(p *meta.ZoneParams) {
				class := p.PlacementPools["default-placement"].StorageClasses[meta.StorageClassStandard]
				class.CompressionType = nil
				p.PlacementPools["default-placement"].StorageClasses[meta.StorageClassStandard] = class
			})
			plain := serve(w.Site.Gateway(ctx, nil, driver.Options{}).Store.Store)
			for i, body := range parts {
				u.parts = append(u.parts, u.send(ctx, plain, int32(i+2), body)) //nolint:gosec // a part number
			}
			_, err := u.complete(ctx, w.rgwGo)
			Expect(err).To(MatchError(ContainSubstring("InvalidPart")))
		},
		Entry("two parts", partBody),
		Entry("two parts and an empty one", partBody, ""),
	)

	It("counts the empty part behind a composite checksum, as the completion did", cephtest.On(denc.Tentacle), func(ctx SpecContext) {
		w := newMixedSite(ctx, "")
		create, err := w.rgwGo.CreateMultipartUpload(ctx, &awss3.CreateMultipartUploadInput{
			Bucket: aws.String("mixed"), Key: aws.String("k"), ChecksumAlgorithm: types.ChecksumAlgorithmSha256,
		})
		Expect(err).NotTo(HaveOccurred())
		u := &upload{key: "k", id: aws.ToString(create.UploadId), body: partBody}
		for i, body := range []string{partBody, ""} {
			n := int32(i + 1) //nolint:gosec // a part number
			out, partErr := w.rgwGo.UploadPart(ctx, &awss3.UploadPartInput{
				Bucket: aws.String("mixed"), Key: aws.String("k"), UploadId: aws.String(u.id), PartNumber: aws.Int32(n),
				Body: strings.NewReader(body), ChecksumAlgorithm: types.ChecksumAlgorithmSha256,
			})
			Expect(partErr).NotTo(HaveOccurred())
			u.parts = append(u.parts, types.CompletedPart{PartNumber: aws.Int32(n), ETag: out.ETag, ChecksumSHA256: out.ChecksumSHA256})
		}
		done, err := u.complete(ctx, w.rgwGo)
		Expect(err).NotTo(HaveOccurred())
		Expect(aws.ToString(done.ChecksumSHA256)).To(HaveSuffix("-2"))
		head, err := w.rgwGo.HeadObject(ctx, &awss3.HeadObjectInput{Bucket: aws.String("mixed"), Key: aws.String("k"), ChecksumMode: types.ChecksumModeEnabled})
		Expect(err).NotTo(HaveOccurred())
		Expect(head.ChecksumSHA256).To(Equal(done.ChecksumSHA256))
		part, err := w.rgwGo.HeadObject(ctx, &awss3.HeadObjectInput{
			Bucket: aws.String("mixed"), Key: aws.String("k"), PartNumber: aws.Int32(2), ChecksumMode: types.ChecksumModeEnabled,
		})
		Expect(err).NotTo(HaveOccurred())
		Expect(part.ChecksumSHA256).To(BeNil(), "the empty part's own is gone with its head, and the object's is not its")
	})

	It("costs the object's head alone to read its empty part, and no part's head more to list", func(ctx SpecContext) {
		w := newMixedSite(ctx, "")
		Expect(begin(ctx, w.rgwGo, "k", "", partBody, "").complete(ctx, w.rgwGo)).Error().NotTo(HaveOccurred())
		gw, tap := w.tapped(ctx)
		Expect(getPart(ctx, gw, "k", 1, partBody).status).To(Equal(http.StatusPartialContent))
		marker := w.bucket(ctx).Info.Bucket.Marker + "_"
		log := tap.Record(func(o cephtap.Op) bool { return strings.HasPrefix(o.OID, marker) })
		out, err := gw.GetObject(ctx, &awss3.GetObjectInput{Bucket: aws.String("mixed"), Key: aws.String("k"), PartNumber: aws.Int32(2)})
		Expect(err).NotTo(HaveOccurred())
		Expect(out.Body.Close()).To(Succeed())
		Expect(log.Ops()).To(HaveLen(1))
		log.Clear()
		parts, _ := listedParts(ctx, gw, "k", 1000)
		Expect(parts).To(HaveLen(2))
		Expect(log.Ops()).To(HaveLen(2), "the object's head and part 1's")
	})
})
