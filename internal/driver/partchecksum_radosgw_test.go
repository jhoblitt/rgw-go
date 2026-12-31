//go:build integration

package driver_test

import (
	"crypto/sha256"
	"encoding/base64"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	awss3 "github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"golang.org/x/sync/errgroup"

	"github.com/jhoblitt/rgw-go/internal/denc"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephlink"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephtest"
)

var _ = Describe("a completion's part checksums, beside radosgw", cephtest.CheckCluster, func() {
	It("are compared with those of the parts whichever gateway stored them, where radosgw completes whatever they say", func(ctx SpecContext) {
		w := newMixedSite(ctx, "")
		for from, g := range map[string]*awss3.Client{"rgw-go": w.rgwGo, "radosgw": w.radosgw} {
			create, err := g.CreateMultipartUpload(ctx, &awss3.CreateMultipartUploadInput{
				Bucket: aws.String("mixed"), Key: aws.String(from), ChecksumAlgorithm: types.ChecksumAlgorithmSha256,
			})
			Expect(err).NotTo(HaveOccurred())
			u := &upload{key: from, id: aws.ToString(create.UploadId), body: smallBody}
			part := u.send(ctx, g, 1, smallBody)
			if cephlink.Release() >= denc.Tentacle {
				listed, listErr := w.rgwGo.ListParts(ctx, &awss3.ListPartsInput{Bucket: aws.String("mixed"), Key: aws.String(from), UploadId: aws.String(u.id)})
				Expect(listErr).NotTo(HaveOccurred())
				Expect(listed.Parts).To(HaveLen(1))
				part.ChecksumSHA256 = listed.Parts[0].ChecksumSHA256
				Expect(part.ChecksumSHA256).NotTo(BeNil())
			}
			wrong := part
			wrong.ChecksumSHA256 = aws.String("AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA=")

			if cephlink.Release() >= denc.Tentacle { // a Squid upload has no type to compare with
				u.parts = []types.CompletedPart{wrong}
				_, err = u.complete(ctx, w.rgwGo)
				Expect(statusOf(err)).To(Equal(http.StatusBadRequest), "%v", err)
				Expect(err).To(MatchError(ContainSubstring("InvalidPart")))
				u.parts = []types.CompletedPart{part}
				Expect(u.complete(ctx, w.rgwGo)).Error().NotTo(HaveOccurred())
				Expect(w.fault(ctx, u, nil)).To(BeEmpty())
				continue
			}
			u.parts = []types.CompletedPart{wrong}
			Expect(u.complete(ctx, w.rgwGo)).Error().NotTo(HaveOccurred())
			Expect(w.fault(ctx, u, nil)).To(BeEmpty())
		}

		// docs/ceph-upstream-bugs.md, "radosgw's CompleteMultipartUpload reads no part checksum from its document"
		create, err := w.radosgw.CreateMultipartUpload(ctx, &awss3.CreateMultipartUploadInput{
			Bucket: aws.String("mixed"), Key: aws.String("k"), ChecksumAlgorithm: types.ChecksumAlgorithmSha256,
		})
		Expect(err).NotTo(HaveOccurred())
		u := &upload{key: "k", id: aws.ToString(create.UploadId), body: smallBody}
		part := u.send(ctx, w.radosgw, 1, smallBody)
		part.ChecksumSHA256 = aws.String("AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA=")
		u.parts = []types.CompletedPart{part}
		Expect(u.complete(ctx, w.radosgw)).Error().NotTo(HaveOccurred())
		Expect(w.fault(ctx, u, nil)).To(BeEmpty())
	})

	// What the clients name: Go v2's transfer manager, Java v2 and minio-go every
	// checksum field an UploadPart answered, boto's the upload's algorithm's
	// alone, and one that resumes what ListParts shows.
	It("take whatever a gateway answered for each part of an upload without a type, or lists of it", func(ctx SpecContext) {
		w := newMixedSite(ctx, "")
		put(ctx, w.rgwGo, "source", smallBody, "")
		sum := sha256.Sum256([]byte(smallBody))
		for from, g := range map[string]*awss3.Client{"rgw-go": w.rgwGo, "radosgw": w.radosgw} {
			for _, resumed := range []bool{false, true} {
				u := begin(ctx, g, fmt.Sprint(from, resumed), "", "")
				u.parts, u.body = nil, ""
				for i, in := range []awss3.UploadPartInput{
					{},
					{ChecksumAlgorithm: types.ChecksumAlgorithmCrc32},
					{ChecksumAlgorithm: types.ChecksumAlgorithmSha1},
					{ChecksumSHA256: aws.String(base64.StdEncoding.EncodeToString(sum[:]))},
				} {
					in.Bucket, in.Key, in.UploadId = aws.String("mixed"), aws.String(u.key), aws.String(u.id)
					in.PartNumber, in.Body = aws.Int32(int32(i+1)), strings.NewReader(smallBody) //nolint:gosec // a part number
					out, err := g.UploadPart(ctx, &in)
					Expect(err).NotTo(HaveOccurred(), "part %d to %s", i+1, from)
					u.parts = append(u.parts, types.CompletedPart{
						PartNumber: in.PartNumber, ETag: out.ETag, ChecksumCRC32: out.ChecksumCRC32, ChecksumCRC32C: out.ChecksumCRC32C,
						ChecksumCRC64NVME: out.ChecksumCRC64NVME, ChecksumSHA1: out.ChecksumSHA1, ChecksumSHA256: out.ChecksumSHA256,
					})
					u.body += smallBody
				}
				copied, err := g.UploadPartCopy(ctx, &awss3.UploadPartCopyInput{
					Bucket: aws.String("mixed"), Key: aws.String(u.key), UploadId: aws.String(u.id), PartNumber: aws.Int32(5), CopySource: aws.String("mixed/source"),
				})
				Expect(err).NotTo(HaveOccurred())
				r := copied.CopyPartResult
				u.parts = append(u.parts, types.CompletedPart{
					PartNumber: aws.Int32(5), ETag: r.ETag, ChecksumCRC32: r.ChecksumCRC32, ChecksumCRC32C: r.ChecksumCRC32C,
					ChecksumCRC64NVME: r.ChecksumCRC64NVME, ChecksumSHA1: r.ChecksumSHA1, ChecksumSHA256: r.ChecksumSHA256,
				})
				u.body += smallBody
				if resumed {
					listed, listErr := g.ListParts(ctx, &awss3.ListPartsInput{Bucket: aws.String("mixed"), Key: aws.String(u.key), UploadId: aws.String(u.id)})
					Expect(listErr).NotTo(HaveOccurred())
					u.parts = nil
					for _, p := range listed.Parts {
						u.parts = append(u.parts, types.CompletedPart{
							PartNumber: p.PartNumber, ETag: p.ETag, ChecksumCRC32: p.ChecksumCRC32, ChecksumCRC32C: p.ChecksumCRC32C,
							ChecksumCRC64NVME: p.ChecksumCRC64NVME, ChecksumSHA1: p.ChecksumSHA1, ChecksumSHA256: p.ChecksumSHA256,
						})
					}
				}
				Expect(u.complete(ctx, w.rgwGo)).Error().NotTo(HaveOccurred(), "parts of %s, resumed %t", from, resumed)
				Expect(w.fault(ctx, u, nil)).To(BeEmpty())
			}
		}
	})

	// docs/ceph-upstream-bugs.md, "radosgw verifies no checksum value sent without an algorithm header"
	It("are refused where the client names one of its own that radosgw dropped", cephtest.On(denc.Tentacle), func(ctx SpecContext) {
		w := newMixedSite(ctx, "")
		sum := sha256.Sum256([]byte(smallBody))
		for from, g := range map[string]*awss3.Client{"rgw-go": w.rgwGo, "radosgw": w.radosgw} {
			u := begin(ctx, g, from, "", "")
			u.body = smallBody
			in := &awss3.UploadPartInput{
				Bucket: aws.String("mixed"), Key: aws.String(from), UploadId: aws.String(u.id), PartNumber: aws.Int32(1),
				Body: strings.NewReader(smallBody), ChecksumSHA256: aws.String(base64.StdEncoding.EncodeToString(sum[:])),
			}
			out, err := g.UploadPart(ctx, in)
			Expect(err).NotTo(HaveOccurred())
			u.parts = []types.CompletedPart{{PartNumber: in.PartNumber, ETag: out.ETag, ChecksumSHA256: in.ChecksumSHA256}}
			_, err = u.complete(ctx, w.rgwGo)
			if from == "rgw-go" {
				Expect(err).NotTo(HaveOccurred())
				Expect(aws.ToString(out.ChecksumSHA256)).To(Equal(*in.ChecksumSHA256))
				continue
			}
			Expect(err).To(MatchError(ContainSubstring("InvalidPart")))
			Expect(out.ChecksumSHA256).To(BeNil(), "radosgw answers no checksum, so an SDK that names what it answered names none")
		}
	})

	It("are read of 10,000 parts, which radosgw's rgw_max_put_param_size refuses by default", func(ctx SpecContext) {
		w := newMixedSite(ctx, "")
		create, err := w.rgwGo.CreateMultipartUpload(ctx, &awss3.CreateMultipartUploadInput{
			Bucket: aws.String("mixed"), Key: aws.String("k"), ChecksumAlgorithm: types.ChecksumAlgorithmSha256,
		})
		Expect(err).NotTo(HaveOccurred())
		const parts = 10_000
		u := &upload{key: "k", id: aws.ToString(create.UploadId), parts: make([]types.CompletedPart, parts), body: strings.Repeat("x", parts)}
		sum := sha256.Sum256([]byte("x"))
		armor := aws.String(base64.StdEncoding.EncodeToString(sum[:]))
		sends, sctx := errgroup.WithContext(ctx)
		sends.SetLimit(32)
		for i := range u.parts {
			sends.Go(func() error {
				n := aws.Int32(int32(i + 1)) //nolint:gosec // a part number
				out, sendErr := w.rgwGo.UploadPart(sctx, &awss3.UploadPartInput{
					Bucket: aws.String("mixed"), Key: aws.String("k"), UploadId: aws.String(u.id), PartNumber: n, Body: strings.NewReader("x"), ChecksumSHA256: armor,
				})
				if sendErr != nil {
					return sendErr
				}
				u.parts[i] = types.CompletedPart{PartNumber: n, ETag: out.ETag, ChecksumSHA256: armor}
				return nil
			})
		}
		Expect(sends.Wait()).To(Succeed())
		_, err = u.complete(ctx, w.radosgw)
		Expect(statusOf(err)).To(Equal(http.StatusRequestedRangeNotSatisfiable), "%v", err)
		if cephlink.Release() >= denc.Tentacle {
			last := &u.parts[parts-1]
			last.ChecksumSHA256 = aws.String("AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA=")
			_, err = u.complete(ctx, w.rgwGo)
			Expect(err).To(MatchError(ContainSubstring("InvalidPart")), "the last part's is compared")
			last.ChecksumSHA256 = armor
		}
		Expect(u.complete(ctx, w.rgwGo)).Error().NotTo(HaveOccurred())
		Expect(w.fault(ctx, u, nil)).To(BeEmpty())
	}, NodeTimeout(5*time.Minute))
})
