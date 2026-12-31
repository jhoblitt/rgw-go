//go:build integration

package integration_test

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	awss3 "github.com/aws/aws-sdk-go-v2/service/s3"
	s3types "github.com/aws/aws-sdk-go-v2/service/s3/types"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jhoblitt/rgw-go/internal/op"
	"github.com/jhoblitt/rgw-go/internal/radosclient"
	"github.com/jhoblitt/rgw-go/internal/testutil/signtest"
)

// A radosgw's completion queues the earlier uploads of each part it has read,
// each by the stripes the part's last upload has, before it refuses a later
// part, and leaves the upload (docs/ceph-upstream-bugs.md, "radosgw retires a
// part's earlier uploads by the stripes of its last one"). These specs make
// such an upload with a radosgw's completion and its GC, on real OSDs, and end
// it with rgw-go.
var _ = Describe("an upload with a part sent again that both gateways serve", Ordered, ContinueOnFailure, Label("integration"), func() {
	const (
		key    = "k"
		stripe = 4 * mib
		// refused stands among a part's sizes for a radosgw's completion.
		refused = 0
	)
	var gateways map[string]*awss3.Client
	BeforeAll(func(ctx SpecContext) {
		clearOLHInjections(ctx)
		gateways = map[string]*awss3.Client{"radosgw": mpClient(endpoint), "rgw-go": mpClient(serveRGWGo(ctx).url)}
	})

	// refuse sends a radosgw's completion of upload id of part 1, last, and part
	// 2 under a wrong ETag, which it refuses once it is past part 1.
	refuse := func(ctx context.Context, bucket, id string, last s3types.CompletedPart) {
		GinkgoHelper()
		wrong := s3types.CompletedPart{PartNumber: aws.Int32(2), ETag: aws.String(`"` + strings.Repeat("0", 32) + `"`)}
		_, err := completeUpload(ctx, gateways["radosgw"], bucket, key, id, []s3types.CompletedPart{last, wrong})
		expectS3Error(err, http.StatusBadRequest, "InvalidPart", "radosgw's completion with a wrong ETag for part 2")
	}
	abort := func(ctx context.Context, bucket, id string) {
		GinkgoHelper()
		_, err := gateways["rgw-go"].AbortMultipartUpload(ctx, &awss3.AbortMultipartUploadInput{Bucket: aws.String(bucket), Key: aws.String(key), UploadId: aws.String(id)})
		Expect(err).NotTo(HaveOccurred(), "AbortMultipartUpload through rgw-go")
	}
	remove := func(ctx context.Context, bucket string, keys ...string) {
		GinkgoHelper()
		for _, k := range keys {
			_, err := gateways["rgw-go"].DeleteObject(ctx, &awss3.DeleteObjectInput{Bucket: aws.String(bucket), Key: aws.String(k)})
			Expect(err).NotTo(HaveOccurred(), "DeleteObject %s through rgw-go", k)
		}
	}
	expectNothingLeft := func(ctx context.Context, rec *op.BucketRecord) {
		GinkgoHelper()
		gcProcess(ctx)
		Expect(dataOIDs(ctx, rec)).To(BeEmpty(), "the bucket's objects in the data pool")
		Expect(metaObjects(ctx, rec)).To(BeEmpty(), "its meta objects")
	}
	without := func(oids, gone []string) []string {
		return slices.DeleteFunc(slices.Clone(oids), func(oid string) bool { return slices.Contains(gone, oid) })
	}

	// The GC runs after the last upload, since a radosgw cannot send part 1 once
	// it has removed the head under the upload's own prefix, as a spec below shows.
	// Its earlier uploads are then left with their last stripes alone, behind a
	// gap that begins where the part's last upload ends.
	DescribeTable("leaves nothing in the pool of part 1's earlier uploads, which the radosgw's refused completions queued in part,",
		func(ctx SpecContext, end string, sizes, left []int) {
			rec := writeBucket(ctx)
			bucket, rgwgo := rec.Info.Bucket.Name, gateways["rgw-go"]
			id := createUpload(ctx, rgwgo, bucket, key, "")
			second := randBytes(64 * kib)
			part2 := uploadPart(ctx, rgwgo, bucket, key, id, 2, second)
			others := dataOIDs(ctx, rec)

			var (
				uploads [][]string // part 1's, each its head and then its other stripes
				queued  []string
				part1   s3types.CompletedPart
				body    []byte
			)
			for _, size := range sizes {
				if size == refused {
					refuse(ctx, bucket, id, part1)
					last := len(uploads) - 1
					for _, earlier := range uploads[:last] {
						queued = append(queued, earlier[:len(uploads[last])]...)
					}
					slices.Sort(queued)
					Expect(gcOIDs(gcList(ctx), id)).To(Equal(queued), "the GC list of a radosgw that goes by the last upload's stripes")
					continue
				}
				before := dataOIDs(ctx, rec)
				body = randBytes(size)
				part1 = uploadPart(ctx, gateways[[]string{"radosgw", "rgw-go"}[len(uploads)%2]], bucket, key, id, 1, body)
				stored := without(dataOIDs(ctx, rec), before)
				Expect(stored).To(HaveLen((size+stripe-1)/stripe), "the stripes of %d bytes", size)
				uploads = append(uploads, stored)
			}
			gcProcess(ctx)
			last := uploads[len(uploads)-1]
			standing := slices.Clone(others)
			for i, oids := range uploads {
				standing = append(standing, oids[len(oids)-left[i]:]...)
			}
			Expect(dataOIDs(ctx, rec)).To(ConsistOf(standing), "what the GC leaves of the part's uploads")
			listed, err := gateways["radosgw"].ListMultipartUploads(ctx, &awss3.ListMultipartUploadsInput{Bucket: aws.String(bucket)})
			Expect(err).NotTo(HaveOccurred(), "ListMultipartUploads through radosgw")
			Expect(listed.Uploads).To(ConsistOf(HaveField("UploadId", HaveValue(Equal(id)))))

			switch end {
			case "a completion":
				etag := mustComplete(ctx, rgwgo, bucket, key, id, []s3types.CompletedPart{part1, part2}, body, second)
				gcProcess(ctx)
				Expect(dataOIDs(ctx, rec)).To(ConsistOf(slices.Concat([]string{keyHead(rec, key)}, last, others)), "the object's head and parts")
				for who, c := range gateways {
					expectReads(ctx, c, who, bucket, key, etag, slices.Concat(body, second))
				}
				remove(ctx, bucket, key)
			case "an abort":
				abort(ctx, bucket, id)
			case "a bucket delete":
				_, err := rgwgo.DeleteBucket(ctx, &awss3.DeleteBucketInput{Bucket: aws.String(bucket)})
				Expect(err).NotTo(HaveOccurred(), "DeleteBucket through rgw-go")
			}
			expectNothingLeft(ctx, rec)
		},
		func() []TableEntry {
			var entries []TableEntry
			for _, sent := range []struct {
				what  string
				sizes []int
				left  []int // the stripes of each upload the GC leaves, its last ones
				ends  []string
			}{
				{"once, over two earlier uploads", []int{21 * mib, 13 * mib, refused, 5 * mib}, []int{2, 4, 2}, []string{"a completion", "an abort"}},
				{"once, after one of as many stripes", []int{17 * mib, 5 * mib, refused, 7 * mib}, []int{3, 2, 2}, []string{"a completion", "a bucket delete"}},
				{"twice, in fewer each time", []int{29 * mib, 17 * mib, refused, 9 * mib, refused, 5 * mib}, []int{3, 2, 3, 2}, []string{"a completion", "an abort"}},
			} {
				for _, end := range sent.ends {
					entries = append(entries, Entry(fmt.Sprintf("refused %s, with %s", sent.what, end), end, sent.sizes, sent.left, NodeTimeout(5*time.Minute)))
				}
			}
			return entries
		}(),
	)

	// The registry's "radosgw's refused completion leaves a part that can never
	// be sent again", in which rgw-go sends it again all the same. That no part registers under a prefix it had before is
	// what lets rgw-go free whatever stands under one.
	It("has the class refuse a radosgw's part under a prefix it had before, and stores rgw-go's under another", func(ctx SpecContext) {
		rec := writeBucket(ctx)
		bucket, rgwgo := rec.Info.Bucket.Name, gateways["rgw-go"]
		id := createUpload(ctx, rgwgo, bucket, key, "")
		uploadPart(ctx, rgwgo, bucket, key, id, 1, randBytes(9*mib))
		body, second := randBytes(5*mib), randBytes(64*kib)
		part1, part2 := uploadPart(ctx, rgwgo, bucket, key, id, 1, body), uploadPart(ctx, rgwgo, bucket, key, id, 2, second)
		refuse(ctx, bucket, id, part1)
		gcProcess(ctx)
		stored, records := dataOIDs(ctx, rec), omapOf(ctx, metaOID(rec, key, id))
		Expect(stored).To(HaveLen(4), "part 1's last upload, the third stripe of its first, and part 2")
		_, err := gateways["radosgw"].UploadPart(ctx, &awss3.UploadPartInput{
			Bucket: aws.String(bucket), Key: aws.String(key), UploadId: aws.String(id), PartNumber: aws.Int32(1), Body: strings.NewReader(strings.Repeat("x", 5*mib)),
		})
		expectS3Error(err, http.StatusConflict, "BucketAlreadyExists", "radosgw's UploadPart")
		Expect(omapOf(ctx, metaOID(rec, key, id))).To(Equal(records), "the part records")
		Expect(dataOIDs(ctx, rec)).To(Equal(stored), "the stripes")

		body = randBytes(6 * mib)
		part1 = uploadPart(ctx, rgwgo, bucket, key, id, 1, body)
		etag := mustComplete(ctx, rgwgo, bucket, key, id, []s3types.CompletedPart{part1, part2}, body, second)
		for who, c := range gateways {
			expectReads(ctx, c, who, bucket, key, etag, slices.Concat(body, second))
		}
		remove(ctx, bucket, key)
		expectNothingLeft(ctx, rec)
	}, NodeTimeout(5*time.Minute))

	// A radosgw's completion fails in its link, once the version's head is
	// written, and leaves the upload beside the version.
	It("keeps every copy of the object whose earlier upload of part 1 it shares, once the object is gone", func(ctx SpecContext) {
		rec, other := writeBucket(ctx), writeBucket(ctx)
		bucket, rgwgo := rec.Info.Bucket.Name, gateways["rgw-go"]
		_, err := gateways["radosgw"].PutBucketVersioning(ctx, &awss3.PutBucketVersioningInput{
			Bucket: aws.String(bucket), VersioningConfiguration: &s3types.VersioningConfiguration{Status: s3types.BucketVersioningStatusEnabled},
		})
		Expect(err).NotTo(HaveOccurred(), "PutBucketVersioning")
		id := createUpload(ctx, rgwgo, bucket, key, "")
		uploadPart(ctx, rgwgo, bucket, key, id, 1, randBytes(17*mib))
		body, second := randBytes(13*mib), randBytes(64*kib)
		parts := []s3types.CompletedPart{uploadPart(ctx, rgwgo, bucket, key, id, 1, body), uploadPart(ctx, rgwgo, bucket, key, id, 2, second)}

		_, entity := radosgwDeployment(ctx)
		setRadosgwOptions(ctx, entity, olhInjections[0])
		_, err = completeUpload(ctx, gateways["radosgw"], bucket, key, id, parts)
		Expect(statusOf(err)).To(Equal(http.StatusNotFound), "radosgw's completion whose link fails with the injected ENOENT: %v", err)
		removeRadosgwOptions(ctx, entity, olhInjections[0])
		var version string
		for _, d := range bucketIndexOf(ctx, bucket).Instance {
			if d.Name == key && d.Instance != "" {
				version = d.Instance
			}
		}
		Expect(version).NotTo(BeEmpty(), "the version only an instance entry names")

		copies := []string{"by-radosgw", "by-rgw-go"} // in each of the two buckets
		var etag string
		for who, c := range gateways {
			for _, to := range []string{bucket, other.Info.Bucket.Name} {
				out, err := c.CopyObject(ctx, &awss3.CopyObjectInput{
					Bucket: aws.String(to), Key: aws.String("by-" + who), CopySource: aws.String(bucket + "/" + key + "?versionId=" + url.QueryEscape(version)),
				})
				Expect(err).NotTo(HaveOccurred(), "%s's CopyObject to %s", who, to)
				etag = strings.Trim(aws.ToString(out.CopyObjectResult.ETag), `"`)
			}
		}
		expectCopies := func(when string) {
			GinkgoHelper()
			for _, k := range copies {
				for who, c := range gateways {
					expectReads(ctx, c, who+" "+when, bucket, k, etag, slices.Concat(body, second))
					expectReads(ctx, c, who+" "+when, other.Info.Bucket.Name, k, etag, slices.Concat(body, second))
				}
			}
		}
		uploadPart(ctx, rgwgo, bucket, key, id, 1, randBytes(5*mib))
		tryAdmin(ctx, "bucket", "check", "unlinked", "--bucket", bucket, "--fix", "--min-age-hours", "0",
			"--rgw-olh-pending-timeout-sec", "0", "--hide-progress")
		for _, d := range bucketIndexOf(ctx, bucket).Instance {
			Expect(d.Name).NotTo(Equal(key), "the version, removed as one no link made listable")
		}
		gcProcess(ctx)
		expectCopies("once the version is gone")
		abort(ctx, bucket, id)
		Expect(metaObjects(ctx, rec)).To(BeEmpty(), "the upload once aborted")
		gcProcess(ctx)
		expectCopies("once the upload is aborted")

		u := alice()
		radosgw := vGateway{name: "radosgw", url: endpoint, key: keyPair{access: u.AccessKey, secret: u.SecretKey}, s3: s3Client(u)}
		for _, v := range listVersions(ctx, radosgw, bucket, 1000) {
			deleteVersion(ctx, radosgw, bucket, v.Key, v.VersionID)
		}
		remove(ctx, other.Info.Bucket.Name, copies...)
		expectNothingLeft(ctx, other)
		expectNothingLeft(ctx, rec)
	}, NodeTimeout(10*time.Minute))

	It("frees the head of an empty last part it completes, and a radosgw serves the object as before", func(ctx SpecContext) {
		rec := writeBucket(ctx)
		bucket, rgwgo, radosgw := rec.Info.Bucket.Name, gateways["rgw-go"], gateways["radosgw"]
		id := createUpload(ctx, rgwgo, bucket, key, "")
		bodies := [][]byte{randBytes(5 * mib), randBytes(5 * mib), {}}
		parts := uploadParts(ctx, rgwgo, bucket, key, id, bodies)
		etag := mustComplete(ctx, rgwgo, bucket, key, id, parts, bodies...)
		served := func() (answers []string) {
			GinkgoHelper()
			expectReads(ctx, radosgw, "radosgw", bucket, key, etag, slices.Concat(bodies...))
			for _, n := range []*int32{nil, aws.Int32(1), aws.Int32(2), aws.Int32(3)} {
				h, err := radosgw.HeadObject(ctx, &awss3.HeadObjectInput{Bucket: aws.String(bucket), Key: aws.String(key), PartNumber: n})
				if err != nil {
					answers = append(answers, fmt.Sprintf("HEAD of part %d: %d", aws.ToInt32(n), statusOf(err)))
				} else {
					answers = append(answers, fmt.Sprintf("HEAD of part %d: %d bytes of %d parts, %s", aws.ToInt32(n), aws.ToInt64(h.ContentLength), aws.ToInt32(h.PartsCount), aws.ToString(h.ETag)))
				}
				g, err := radosgw.GetObject(ctx, &awss3.GetObjectInput{Bucket: aws.String(bucket), Key: aws.String(key), PartNumber: n})
				if err != nil {
					answers = append(answers, fmt.Sprintf("GET of part %d: %d", aws.ToInt32(n), statusOf(err)))
					continue
				}
				b, err := io.ReadAll(g.Body)
				Expect(errors.Join(err, g.Body.Close())).NotTo(HaveOccurred())
				answers = append(answers, fmt.Sprintf("GET of part %d: %d bytes, %s", aws.ToInt32(n), len(b), md5Hex(b)))
			}
			return answers
		}
		stored, before := dataOIDs(ctx, rec), served()
		Expect(stored).To(HaveLen(1+2+2+1), "the object's head, two parts of two stripes, and the empty part's head")
		gcProcess(ctx)
		Expect(without(stored, dataOIDs(ctx, rec))).To(ConsistOf(HaveSuffix("."+id+".3")), "what the GC freed")
		Expect(served()).To(Equal(before))
		_, err := radosgw.CopyObject(ctx, &awss3.CopyObjectInput{Bucket: aws.String(bucket), Key: aws.String("copy"), CopySource: aws.String(bucket + "/" + key)})
		Expect(err).NotTo(HaveOccurred(), "radosgw's CopyObject")
		_, err = radosgw.DeleteObject(ctx, &awss3.DeleteObjectInput{Bucket: aws.String(bucket), Key: aws.String(key)})
		Expect(err).NotTo(HaveOccurred(), "radosgw's DeleteObject")
		gcProcess(ctx)
		for who, c := range gateways {
			expectReads(ctx, c, who, bucket, "copy", etag, slices.Concat(bodies...))
		}
		remove(ctx, bucket, "copy")
		expectNothingLeft(ctx, rec)
	}, NodeTimeout(5*time.Minute))

	// The part under way takes a prefix of its own while the head of part 1's
	// first upload stands. Once a radosgw's refused completion and the GC have
	// removed that head it takes the upload's, which the part had before.
	DescribeTable("leaves nothing of a radosgw's UploadPart that is under way when rgw-go ends the upload",
		func(ctx SpecContext, end string, own bool) {
			rec := writeBucket(ctx)
			bucket, rgwgo := rec.Info.Bucket.Name, gateways["rgw-go"]
			id := createUpload(ctx, rgwgo, bucket, key, "")
			uploadPart(ctx, rgwgo, bucket, key, id, 1, randBytes(17*mib))
			body, second := randBytes(5*mib), randBytes(64*kib)
			parts := []s3types.CompletedPart{uploadPart(ctx, rgwgo, bucket, key, id, 1, body), uploadPart(ctx, rgwgo, bucket, key, id, 2, second)}
			if own {
				refuse(ctx, bucket, id, parts[0])
				gcProcess(ctx)
			}

			const size = 21 * mib
			before := dataOIDs(ctx, rec)
			r, w := io.Pipe()
			req, err := http.NewRequestWithContext(ctx, http.MethodPut, endpoint+"/"+bucket+"/"+key+"?partNumber=1&uploadId="+url.QueryEscape(id), r)
			Expect(err).NotTo(HaveOccurred())
			req.ContentLength = size
			req.Header.Set("X-Amz-Content-Sha256", unsignedPayloadHash)
			u := alice()
			Expect(signtest.Sign(ctx, req, aws.Credentials{AccessKeyID: u.AccessKey, SecretAccessKey: u.SecretKey}, unsignedPayloadHash, "us-east-1")).To(Succeed())
			type answer struct {
				status int
				body   string
				err    error
			}
			answered := make(chan answer, 1)
			go func() {
				resp, doErr := http.DefaultClient.Do(req)
				if doErr != nil {
					answered <- answer{err: doErr}
					return
				}
				b, readErr := io.ReadAll(resp.Body)
				answered <- answer{status: resp.StatusCode, body: string(b), err: errors.Join(readErr, resp.Body.Close())}
			}()
			DeferCleanup(w.Close)
			_, err = w.Write(randBytes(size - 5*mib))
			Expect(err).NotTo(HaveOccurred(), "sending most of the part")
			var underWay []string
			Eventually(func() []string {
				underWay = without(dataOIDs(ctx, rec), before)
				return underWay
			}).WithContext(ctx).WithTimeout(time.Minute).WithPolling(200*time.Millisecond).ShouldNot(BeEmpty(), "the stripes radosgw has stored of the part under way")
			Expect(strings.Contains(underWay[0], key+"."+id+".")).To(Equal(own), "%s is under the upload's own prefix", underWay[0])

			var etag string
			if end == "an abort" {
				abort(ctx, bucket, id)
			} else {
				etag = mustComplete(ctx, rgwgo, bucket, key, id, parts, body, second)
			}
			gcProcess(ctx)
			_, err = w.Write(randBytes(5 * mib))
			Expect(errors.Join(err, w.Close())).NotTo(HaveOccurred(), "sending the rest of the part")
			var got answer
			Eventually(answered).WithContext(ctx).WithTimeout(time.Minute).Should(Receive(&got))
			Expect(got.err).NotTo(HaveOccurred())
			Expect(got.status).To(Equal(http.StatusNotFound), "radosgw's UploadPart to an upload that ended: %s", got.body)
			Expect(got.body).To(ContainSubstring("NoSuchUpload"))
			gcProcess(ctx)
			if end == "a completion" {
				Expect(dataOIDs(ctx, rec)).To(HaveLen(1+2+1), "the object's head and parts")
				for who, c := range gateways {
					expectReads(ctx, c, who, bucket, key, etag, slices.Concat(body, second))
				}
				remove(ctx, bucket, key)
			}
			expectNothingLeft(ctx, rec)
		},
		Entry("with an abort, under a prefix of its own", "an abort", false, NodeTimeout(5*time.Minute)),
		Entry("with an abort, under the upload's", "an abort", true, NodeTimeout(5*time.Minute)),
		Entry("with a completion, under a prefix of its own", "a completion", false, NodeTimeout(5*time.Minute)),
		Entry("with a completion, under the upload's", "a completion", true, NodeTimeout(5*time.Minute)),
	)
})

// expectS3Error requires err to be an S3 error of status and code, what naming
// the request it answers.
func expectS3Error(err error, status int, code, what string) {
	GinkgoHelper()
	Expect(statusOf(err)).To(Equal(status), "%s: %v", what, err)
	ae, ok := errors.AsType[apiError](err)
	Expect(ok).To(BeTrue(), "%s: %v carries no error document", what, err)
	Expect(ae.ErrorCode()).To(Equal(code), what)
}

// omapOf is the omap of oid in the data-extra pool.
func omapOf(ctx context.Context, oid string) map[string][]byte {
	GinkgoHelper()
	rop := radosclient.NewReadOp()
	res := rop.OmapGetValsByKeys(omapKeys(ctx, oid))
	_, err := nonECPool(ctx).Read(ctx, oid, rop, radosclient.OpFlagNone)
	Expect(errors.Join(err, res.Err)).NotTo(HaveOccurred(), "reading %s's omap", oid)
	return res.Values
}
