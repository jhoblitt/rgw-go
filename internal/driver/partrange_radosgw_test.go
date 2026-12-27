//go:build integration

package driver_test

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	awsmiddleware "github.com/aws/aws-sdk-go-v2/aws/middleware"
	awss3 "github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/aws/smithy-go/middleware"
	smithyhttp "github.com/aws/smithy-go/transport/http"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jhoblitt/rgw-go/internal/denc"
	"github.com/jhoblitt/rgw-go/internal/driver"
	"github.com/jhoblitt/rgw-go/internal/meta"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephlink"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephsite"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephtap"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephtest"
)

// partAnswer is what a gateway answers a GET by partNumber with.
type partAnswer struct {
	status   int
	rng      string // its Content-Range
	length   int64
	parts    int32
	bodyIsIt bool
}

// Objects that both gateways store, by the bodies of their parts: one of
// several stripes and compression blocks, then parts of fewer bytes.
var partedObjects = []struct {
	key   string
	parts []string
}{
	{"three", []string{strings.Repeat("a1 ", 3<<19) + strings.Repeat("a2 ", 1<<18) + "end", strings.Repeat("b1 ", 1<<17), "c1"}},
	{"one", []string{strings.Repeat("d1 ", 3<<19)}},
}

// answerStatus is the HTTP status of the answer m came with.
func answerStatus(m middleware.Metadata) int {
	GinkgoHelper()
	resp, ok := awsmiddleware.GetRawResponse(m).(*smithyhttp.Response)
	Expect(ok).To(BeTrue(), "an HTTP answer")
	return resp.StatusCode
}

// getPart is g's answer to a GET of part n of key, whose bytes body is to be.
// A refusal has no more than its status.
func getPart(ctx context.Context, g *awss3.Client, key string, n int32, body string) partAnswer {
	GinkgoHelper()
	out, err := g.GetObject(ctx, &awss3.GetObjectInput{Bucket: aws.String("mixed"), Key: aws.String(key), PartNumber: aws.Int32(n)})
	if err != nil {
		Expect(statusOf(err)).NotTo(BeZero(), "%v", err)
		return partAnswer{status: statusOf(err)}
	}
	b, err := io.ReadAll(out.Body)
	Expect(err).NotTo(HaveOccurred())
	Expect(out.Body.Close()).To(Succeed())
	head, err := g.HeadObject(ctx, &awss3.HeadObjectInput{Bucket: aws.String("mixed"), Key: aws.String(key), PartNumber: aws.Int32(n)})
	Expect(err).NotTo(HaveOccurred())
	a := partAnswer{
		status: answerStatus(out.ResultMetadata), rng: aws.ToString(out.ContentRange),
		length: aws.ToInt64(out.ContentLength), parts: aws.ToInt32(out.PartsCount), bodyIsIt: string(b) == body,
	}
	Expect(partAnswer{
		status: answerStatus(head.ResultMetadata), rng: aws.ToString(head.ContentRange),
		length: aws.ToInt64(head.ContentLength), parts: aws.ToInt32(head.PartsCount), bodyIsIt: a.bodyIsIt,
	}).To(Equal(a), "HEAD answers as GET")
	return a
}

// partSizes are the sizes g's GetObjectAttributes lists for key's parts.
func partSizes(ctx context.Context, g *awss3.Client, key string) []int64 {
	GinkgoHelper()
	out, err := g.GetObjectAttributes(ctx, &awss3.GetObjectAttributesInput{
		Bucket: aws.String("mixed"), Key: aws.String(key), ObjectAttributes: []types.ObjectAttributes{types.ObjectAttributesObjectParts},
	})
	Expect(err).NotTo(HaveOccurred())
	Expect(out.ObjectParts).NotTo(BeNil())
	sizes := make([]int64, len(out.ObjectParts.Parts))
	for i, p := range out.ObjectParts.Parts {
		sizes[i] = aws.ToInt64(p.Size)
	}
	return sizes
}

// partETag is the ETag g names for part n of key.
func partETag(ctx context.Context, g *awss3.Client, key string, n int32) string {
	GinkgoHelper()
	out, err := g.HeadObject(ctx, &awss3.HeadObjectInput{Bucket: aws.String("mixed"), Key: aws.String(key), PartNumber: aws.Int32(n)})
	Expect(err).NotTo(HaveOccurred())
	return aws.ToString(out.ETag)
}

var _ = Describe("a read by partNumber of what rgw-go and radosgw store", cephtest.CheckCluster, func() {
	for _, compression := range []string{"", "zlib"} {
		for _, class := range []string{"", cold} {
			It(fmt.Sprintf("answers 206 and the part's place, for each part of each gateway's objects, compression %q, storage class %q", compression, class), func(ctx SpecContext) {
				w := newMixedSiteOf(ctx, "", compression)
				for _, from := range []struct {
					name string
					g    *awss3.Client
				}{{"rgw-go", w.rgwGo}, {"radosgw", w.radosgw}} {
					for _, c := range partedObjects {
						key := from.name + c.key
						u := begin(ctx, from.g, key, class, c.parts...)
						done, err := u.complete(ctx, from.g)
						Expect(err).NotTo(HaveOccurred())
						Expect(w.stat(ctx, key).Compression != nil).To(Equal(compression != ""), "%s is compressed as its class says", key)
						total, ofs := len(strings.Join(c.parts, "")), 0
						for i, body := range c.parts {
							n, count := int32(i+1), int32(len(c.parts)) //nolint:gosec // a part number
							Expect(getPart(ctx, w.rgwGo, key, n, body)).To(Equal(partAnswer{
								status: http.StatusPartialContent, rng: fmt.Sprintf("bytes %d-%d/%d", ofs, ofs+len(body)-1, total),
								length: int64(len(body)), parts: count, bodyIsIt: true,
							}), "part %d of %s", n, key)
							// docs/differences.md, "A read by partNumber answers 206 and where its part lies"
							want := partAnswer{status: http.StatusOK, length: int64(len(body)), parts: count, bodyIsIt: true}
							if class != "" {
								want = partAnswer{status: http.StatusBadRequest}
							}
							Expect(getPart(ctx, w.radosgw, key, n, body)).To(Equal(want), "part %d of %s, from the release's radosgw", n, key)
							Expect(partETag(ctx, w.rgwGo, key, n)).To(Equal(aws.ToString(done.ETag)), "part %d of %s names the object's ETag", n, key)
							if class == "" {
								Expect(partETag(ctx, w.radosgw, key, n)).To(Equal(aws.ToString(u.parts[i].ETag)), "a release's radosgw names the part's")
							}
							ofs += len(body)
						}
						sizes, stored := make([]int64, len(c.parts)), make([]int64, len(c.parts))
						for i, body := range c.parts {
							_, size, _, _, err := w.stat(ctx, key).Manifest.PartBounds(i + 1)
							Expect(err).NotTo(HaveOccurred())
							sizes[i], stored[i] = int64(len(body)), int64(size) //nolint:gosec // a part's size
						}
						Expect(partSizes(ctx, w.rgwGo, key)).To(Equal(sizes), "the sizes of the parts of %s", key)
						if cephlink.Release() >= denc.Tentacle { // Squid's radosgw has no GetObjectAttributes
							if class != "" {
								sizes = stored // docs/ceph-upstream-bugs.md, "radosgw gives the stored size for a compressed part ..."
							}
							Expect(partSizes(ctx, w.radosgw, key)).To(Equal(sizes), "the sizes of the parts of %s, from the release's radosgw", key)
						}
						Expect(getPart(ctx, w.rgwGo, key, int32(len(c.parts)+1), "")).To(Equal(partAnswer{status: http.StatusBadRequest})) //nolint:gosec // a part number
					}
					key := from.name + "plain"
					put(ctx, from.g, key, largeBody, class)
					Expect(getPart(ctx, w.rgwGo, key, 1, largeBody)).To(Equal(partAnswer{
						status: http.StatusPartialContent, rng: fmt.Sprintf("bytes 0-%d/%d", len(largeBody)-1, len(largeBody)),
						length: int64(len(largeBody)), bodyIsIt: true,
					}), key)
				}
			})
		}
	}

	It("costs a GET without it its object's head and stripes, and a GET of a part the part's head and stripes beside the object's head", func(ctx SpecContext) {
		w := newMixedSite(ctx, "")
		parts := partedObjects[0].parts
		for _, class := range []string{"", cold} {
			key := "k" + class
			Expect(begin(ctx, w.rgwGo, key, class, parts...).complete(ctx, w.rgwGo)).Error().NotTo(HaveOccurred())
			gw, tap := w.tapped(ctx)
			Expect(getPart(ctx, gw, key, 2, parts[1]).status).To(Equal(http.StatusPartialContent))
			marker := w.bucket(ctx).Info.Bucket.Marker + "_"
			log := tap.Record(func(o cephtap.Op) bool { return strings.HasPrefix(o.OID, marker) })
			out, err := gw.GetObject(ctx, &awss3.GetObjectInput{Bucket: aws.String("mixed"), Key: aws.String(key)})
			Expect(err).NotTo(HaveOccurred())
			Expect(io.Copy(io.Discard, out.Body)).To(BeEquivalentTo(len(strings.Join(parts, ""))))
			Expect(out.Body.Close()).To(Succeed())
			Expect(log.Ops()).To(HaveLen(1+2+1+1), "%q: the object's head, and the two stripes, the one and the one of its parts", class)
			log.Clear()
			out, err = gw.GetObject(ctx, &awss3.GetObjectInput{Bucket: aws.String("mixed"), Key: aws.String(key), PartNumber: aws.Int32(1)})
			Expect(err).NotTo(HaveOccurred())
			Expect(io.Copy(io.Discard, out.Body)).To(BeEquivalentTo(len(parts[0])))
			Expect(out.Body.Close()).To(Succeed())
			Expect(log.Ops()).To(HaveLen(1+1+1), "%q: the object's head, the part's with its first stripe, and its second stripe", class)
		}
	})
	It("takes * for any object that exists, whoever wrote it, where the release's radosgw compares it with the ETag", func(ctx SpecContext) {
		w := newMixedSite(ctx, "")
		up := begin(ctx, w.rgwGo, "part", "", "src")
		read := func(g *awss3.Client, match, noneMatch *string) (get, head, copied, part int) {
			GinkgoHelper()
			out, err := g.GetObject(ctx, &awss3.GetObjectInput{Bucket: aws.String("mixed"), Key: aws.String("k"), IfMatch: match, IfNoneMatch: noneMatch})
			if get = statusOf(err); err == nil {
				get = http.StatusOK
				Expect(out.Body.Close()).To(Succeed())
			}
			_, err = g.HeadObject(ctx, &awss3.HeadObjectInput{Bucket: aws.String("mixed"), Key: aws.String("k"), IfMatch: match, IfNoneMatch: noneMatch})
			if head = statusOf(err); err == nil {
				head = http.StatusOK
			}
			_, err = g.CopyObject(ctx, &awss3.CopyObjectInput{
				Bucket: aws.String("mixed"), Key: aws.String("copy"), CopySource: aws.String("mixed/k"),
				CopySourceIfMatch: match, CopySourceIfNoneMatch: noneMatch,
			})
			if copied = statusOf(err); err == nil {
				copied = http.StatusOK
			}
			_, err = g.UploadPartCopy(ctx, &awss3.UploadPartCopyInput{
				Bucket: aws.String("mixed"), Key: aws.String(up.key), UploadId: aws.String(up.id), PartNumber: aws.Int32(2),
				CopySource: aws.String("mixed/k"), CopySourceIfMatch: match, CopySourceIfNoneMatch: noneMatch,
			})
			if part = statusOf(err); err == nil {
				part = http.StatusOK
			}
			return get, head, copied, part
		}
		star := aws.String("*")
		for _, from := range []*awss3.Client{w.rgwGo, w.radosgw} {
			put(ctx, from, "k", "body", "")
			for _, c := range []struct {
				match, noneMatch *string
				// of a GET, a HEAD, a CopyObject and an UploadPartCopy, whose
				// conditions no radosgw reads
				rgwGo, radosgw []int
			}{
				{star, nil, []int{200, 200, 200, 200}, []int{412, 412, 412, 200}},
				{nil, star, []int{304, 304, 412, 412}, []int{200, 200, 200, 200}},
				{star, star, []int{304, 304, 412, 412}, []int{412, 412, 412, 200}},
			} {
				for g, want := range map[*awss3.Client][]int{w.rgwGo: c.rgwGo, w.radosgw: c.radosgw} {
					get, head, copied, part := read(g, c.match, c.noneMatch)
					Expect([]int{get, head, copied, part}).To(Equal(want), "rgw-go %t, If-Match %v, If-None-Match %v", g == w.rgwGo, c.match, c.noneMatch)
				}
			}
		}
	})
	It("answers a copy's other failed source conditions as radosgw's CopyObject, and a part's too, which no radosgw checks", func(ctx SpecContext) {
		w := newMixedSite(ctx, "")
		// radosgw sends its 304 to a copy a body, which the next request on the
		// connection would read as its answer.
		oneRequest := &http.Transport{DisableKeepAlives: true}
		w.radosgw = awss3.New(w.radosgw.Options(), func(o *awss3.Options) { o.HTTPClient = &http.Client{Transport: oneRequest} })
		up := begin(ctx, w.rgwGo, "part", "", "src")
		put(ctx, w.rgwGo, "k", "body", "")
		src, err := w.rgwGo.HeadObject(ctx, &awss3.HeadObjectInput{Bucket: aws.String("mixed"), Key: aws.String("k")})
		Expect(err).NotTo(HaveOccurred())
		type conds struct {
			match, noneMatch               *string
			modifiedSince, unmodifiedSince *time.Time
		}
		for name, c := range map[string]struct {
			conds
			want int
		}{
			"If-Match with another ETag":                   {conds{match: aws.String(`"other"`)}, 412},
			"If-None-Match with the source's ETag":         {conds{noneMatch: src.ETag}, 304},
			"If-Modified-Since the source's own date":      {conds{modifiedSince: src.LastModified}, 304},
			"If-Modified-Since a date in the future":       {conds{modifiedSince: aws.Time(time.Date(2100, 1, 1, 0, 0, 0, 0, time.UTC))}, 304},
			"If-Unmodified-Since a date before the source": {conds{unmodifiedSince: aws.Time(time.Date(2020, 1, 1, 0, 0, 0, 0, time.UTC))}, 412},
		} {
			for g, part := range map[*awss3.Client]int{w.rgwGo: c.want, w.radosgw: 200} {
				_, err := g.CopyObject(ctx, &awss3.CopyObjectInput{
					Bucket: aws.String("mixed"), Key: aws.String("copy"), CopySource: aws.String("mixed/k"),
					CopySourceIfMatch: c.match, CopySourceIfNoneMatch: c.noneMatch,
					CopySourceIfModifiedSince: c.modifiedSince, CopySourceIfUnmodifiedSince: c.unmodifiedSince,
				})
				Expect(statusOf(err)).To(Equal(c.want), "CopyObject, rgw-go %t, %s", g == w.rgwGo, name)
				_, err = g.UploadPartCopy(ctx, &awss3.UploadPartCopyInput{
					Bucket: aws.String("mixed"), Key: aws.String(up.key), UploadId: aws.String(up.id), PartNumber: aws.Int32(2),
					CopySource: aws.String("mixed/k"), CopySourceIfMatch: c.match, CopySourceIfNoneMatch: c.noneMatch,
					CopySourceIfModifiedSince: c.modifiedSince, CopySourceIfUnmodifiedSince: c.unmodifiedSince,
				})
				if part == http.StatusOK {
					Expect(err).NotTo(HaveOccurred(), "UploadPartCopy through radosgw, %s", name)
					continue
				}
				Expect(statusOf(err)).To(Equal(part), "UploadPartCopy through rgw-go, %s", name)
			}
		}
	})
	It("answers 200 without a place for an empty part 1, and has no empty last part, as radosgw", func(ctx SpecContext) {
		w := newMixedSite(ctx, "")
		big := strings.Repeat("e1 ", 2<<20)
		empty := partAnswer{status: http.StatusOK, bodyIsIt: true}
		if cephlink.Release() >= denc.Tentacle {
			empty.parts = 1 // it counts the parts of every object uploaded in parts
		}
		for name, from := range map[string]*awss3.Client{"rgw-go": w.rgwGo, "radosgw": w.radosgw} {
			Expect(begin(ctx, from, name+"empty", "", "").complete(ctx, from)).Error().NotTo(HaveOccurred())
			Expect(begin(ctx, from, name+"last", "", big, "").complete(ctx, from)).Error().NotTo(HaveOccurred())
			for _, g := range []*awss3.Client{w.rgwGo, w.radosgw} {
				Expect(getPart(ctx, g, name+"empty", 1, "")).To(Equal(empty))
				Expect(getPart(ctx, g, name+"last", 2, "")).To(Equal(partAnswer{status: http.StatusBadRequest}))
			}
			Expect(getPart(ctx, w.rgwGo, name+"last", 1, big)).To(Equal(partAnswer{
				status: http.StatusPartialContent, rng: "bytes 0-6291455/6291456", length: 6291456, parts: 1, bodyIsIt: true,
			}))
		}
	})
	It("answers a part of the version a request names, and none of a delete marker", func(ctx SpecContext) {
		w := newMixedSite(ctx, types.BucketVersioningStatusEnabled)
		parts := partedObjects[0].parts
		done, err := begin(ctx, w.radosgw, "k", cold, parts...).complete(ctx, w.radosgw)
		Expect(err).NotTo(HaveOccurred())
		put(ctx, w.rgwGo, "k", "newer", "")
		in := &awss3.GetObjectInput{Bucket: aws.String("mixed"), Key: aws.String("k"), VersionId: done.VersionId, PartNumber: aws.Int32(3)}
		out, err := w.rgwGo.GetObject(ctx, in)
		Expect(err).NotTo(HaveOccurred())
		Expect(out.Body.Close()).To(Succeed())
		total := len(strings.Join(parts, ""))
		Expect(aws.ToString(out.ContentRange)).To(Equal(fmt.Sprintf("bytes %d-%d/%d", total-len(parts[2]), total-1, total)))
		Expect(out.VersionId).To(Equal(done.VersionId))
		marker, err := w.rgwGo.DeleteObject(ctx, &awss3.DeleteObjectInput{Bucket: in.Bucket, Key: in.Key})
		Expect(err).NotTo(HaveOccurred())
		Expect(getPart(ctx, w.rgwGo, "k", 1, "")).To(Equal(partAnswer{status: http.StatusNotFound}))
		in.VersionId = marker.VersionId
		for _, g := range []*awss3.Client{w.rgwGo, w.radosgw} {
			_, err = g.GetObject(ctx, in)
			Expect(statusOf(err)).To(Equal(http.StatusNotFound))
		}
	})
	DescribeTable("refuses a part of a class whose pool is gone, as one whose head is gone",
		func(ctx SpecContext, lose func(classes meta.ZoneStorageClasses)) {
			w := newMixedSite(ctx, "")
			Expect(begin(ctx, w.radosgw, "k", cold, "abc").complete(ctx, w.radosgw)).Error().NotTo(HaveOccurred())
			w.Site.EditZone("", func(p *meta.ZoneParams) { lose(p.PlacementPools["default-placement"].StorageClasses) })
			g := w.Site.Gateway(ctx, nil, driver.Options{})
			Expect(getPart(ctx, serve(g.Store.Store), "k", 1, "abc")).To(Equal(partAnswer{status: http.StatusBadRequest}))
		},
		Entry("the zone no longer has the class", func(classes meta.ZoneStorageClasses) { delete(classes, cold) }),
		Entry("Ceph no longer has the pool", func(classes meta.ZoneStorageClasses) {
			classes[cold] = meta.ZoneStorageClass{DataPool: &cephsite.NoPool}
		}),
	)
})
