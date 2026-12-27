//go:build integration

package main

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"hash/crc32"
	"io"
	"maps"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"time"

	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jhoblitt/rgw-go/hack/internal/harness/harnesstest"
	"github.com/jhoblitt/rgw-go/internal/denc"
	"github.com/jhoblitt/rgw-go/internal/meta"
	"github.com/jhoblitt/rgw-go/internal/op"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephlink"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephsite"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephtest"
	"github.com/jhoblitt/rgw-go/internal/testutil/rgwpause"
)

const (
	bucket = "bench-small"
	// compressed is a storage class of the site's that compresses.
	compressed = "COMP_ZLIB"
	// minPart is the smallest part but the last that the site's gateways take.
	minPart = 8
)

// world is a site of the spec's own, with a gateway on it and a bucket of the
// user that s3send signs as.
type world struct {
	site           *cephsite.Store
	rec            *op.BucketRecord
	url            string
	client         *s3.Client // another client of the bucket's owner's
	wire           *harnesstest.Wire
	stdout, stderr *bytes.Buffer
	out            string
}

func newWorld(ctx context.Context, options map[string]string, start func(context.Context, *cephsite.Store) string) *world {
	GinkgoHelper()
	pools := meta.NewZonePlacementInfo()
	pools.StorageClasses = meta.ZoneStorageClasses{
		meta.StorageClassStandard: {DataPool: &meta.Pool{}},
		compressed:                {DataPool: &meta.Pool{}, CompressionType: new("zlib")},
	}
	all := map[string]string{"rgw_multipart_min_part_size": strconv.Itoa(minPart)}
	maps.Copy(all, options)
	w := &world{
		site: cephsite.New(ctx, cephsite.Config{
			ZoneGroup: meta.ZoneGroup{IsMaster: true, PlacementTargets: map[string]meta.ZoneGroupPlacementTarget{
				"default-placement": {Name: "default-placement", StorageClasses: []string{meta.StorageClassStandard, compressed}},
			}},
			Params:  meta.ZoneParams{PlacementPools: map[string]meta.ZonePlacementInfo{"default-placement": pools}},
			Options: all,
		}),
		wire: &harnesstest.Wire{}, stdout: &bytes.Buffer{}, stderr: &bytes.Buffer{},
		out: filepath.Join(GinkgoT().TempDir(), "result.json"),
	}
	owner := w.addUser("bench", benchKey, benchSecret)
	w.rec = w.site.AddBucket(bucket, owner, nil)
	w.url = start(ctx, w.site)
	w.client = cephtest.S3Client(w.url, benchKey, benchSecret)
	GinkgoT().Setenv("AWS_SECRET_ACCESS_KEY", benchSecret)
	return w
}

func (w *world) addUser(id, key, secret string) meta.Owner {
	GinkgoHelper()
	user := meta.NewUserInfo()
	user.UserID, user.DisplayName = meta.UserID{ID: id}, id
	user.AccessKeys = map[string]meta.AccessKey{key: {Secret: secret, Active: true}}
	w.site.AddUser(user)
	return meta.UserOwner(user.UserID)
}

// send runs s3send with the flags every run takes, then more.
func (w *world) send(ctx context.Context, more ...string) int {
	return run(w.wire.Trace(ctx), append([]string{
		"-endpoint", w.url, "-region", "ceph-objectstore", "-key", benchKey, "-bucket", bucket, "-out", w.out,
	}, more...), w.stdout, w.stderr)
}

// sending is a run of s3send in flight, and its status once it ends.
func (w *world) sending(ctx context.Context, more ...string) <-chan int {
	status := make(chan int, 1)
	go func() {
		defer GinkgoRecover()
		status <- w.send(ctx, more...)
	}()
	return status
}

func (w *world) result() Result {
	GinkgoHelper()
	data, err := os.ReadFile(w.out)
	Expect(err).NotTo(HaveOccurred())
	var r Result
	Expect(json.Unmarshal(data, &r)).To(Succeed())
	return r
}

// failures is how many of the objects s3send says failed, each with an answer
// of the status, and with the code or without: a gateway that refuses a request
// may answer it before it has the body. The SDK then closes the body
// (https://github.com/aws/smithy-go/blob/v1.31.2/transport/http/client.go#L112-L117),
// and net/http, when it was still to send it, the connection, with what was left
// to read of the answer.
func (w *world) failures(objects int, status, code string) int64 {
	GinkgoHelper()
	GinkgoWriter.Print(w.stderr.String())
	kinds := "(?:" + status + ` ×(\d+))?(?:, )?(?:` + status + " " + code + ` ×(\d+))?`
	said := regexp.MustCompile(fmt.Sprintf(`(?m)^s3send: (\d+) of %d objects failed: %s$`, objects, kinds)).FindStringSubmatch(w.stderr.String())
	Expect(said).To(HaveLen(4), w.stderr.String())
	n := make([]int64, 3)
	for i, s := range said[1:] {
		if s == "" {
			continue
		}
		var err error
		n[i], err = strconv.ParseInt(s, 10, 64)
		Expect(err).NotTo(HaveOccurred())
	}
	Expect(n[1]+n[2]).To(Equal(n[0]), "the failures by kind: %s", w.stderr.String())
	return n[0]
}

// stored are the objects of the bucket by key.
func (w *world) stored(ctx context.Context) map[string]types.Object {
	GinkgoHelper()
	objects := map[string]types.Object{}
	for pages := s3.NewListObjectsV2Paginator(w.client, &s3.ListObjectsV2Input{Bucket: new(bucket)}); pages.HasMorePages(); {
		page, err := pages.NextPage(ctx)
		Expect(err).NotTo(HaveOccurred())
		for _, o := range page.Contents {
			objects[*o.Key] = o
		}
	}
	return objects
}

// uploads are the keys of the uploads that are neither completed nor aborted.
func (w *world) uploads(ctx context.Context) []string {
	GinkgoHelper()
	out, err := w.client.ListMultipartUploads(ctx, &s3.ListMultipartUploadsInput{Bucket: new(bucket)})
	Expect(err).NotTo(HaveOccurred())
	var keys []string
	for _, u := range out.Uploads {
		keys = append(keys, *u.Key)
	}
	return keys
}

func (w *world) body(ctx context.Context, key string) []byte {
	GinkgoHelper()
	out, err := w.client.GetObject(ctx, &s3.GetObjectInput{Bucket: new(bucket), Key: &key})
	Expect(err).NotTo(HaveOccurred())
	defer out.Body.Close() //nolint:errcheck // read to its end below
	body, err := io.ReadAll(out.Body)
	Expect(err).NotTo(HaveOccurred())
	return body
}

func (w *world) versioning(ctx context.Context) types.BucketVersioningStatus {
	GinkgoHelper()
	out, err := w.client.GetBucketVersioning(ctx, &s3.GetBucketVersioningInput{Bucket: new(bucket)})
	Expect(err).NotTo(HaveOccurred())
	return out.Status
}

var _ = Describe("s3send", cephtest.CheckCluster, func() {
	DescribeTableSubtree("to a real", func(start func(context.Context, *cephsite.Store) string) {
		var w *world

		BeforeEach(func(ctx SpecContext) { w = newWorld(ctx, nil, start) })

		It("writes -objects objects for each of -threads ranks, named as elbencho names the objects of its ranks", func(ctx SpecContext) {
			Expect(w.send(ctx, "-op", "put", "-threads", "3", "-objects", "2", "-size", "100")).To(Equal(0), w.stderr.String())
			ofSize := HaveField("Size", HaveValue(BeEquivalentTo(100)))
			Expect(w.stored(ctx)).To(And(HaveLen(6), HaveEach(ofSize),
				HaveKey("r0-f0"), HaveKey("r0-f1"), HaveKey("r1-f0"), HaveKey("r1-f1"), HaveKey("r2-f0"), HaveKey("r2-f1")))
			r := w.result()
			Expect([]any{r.Op, r.Threads, r.Objects, r.Errors, r.InFlight, r.Bytes}).
				To(Equal([]any{"put", 3, int64(6), int64(0), int64(0), int64(600)}))
			Expect([]any{r.Size, r.Block, r.StorageClass, r.Checksum}).To(Equal([]any{int64(100), int64(0), "", ""}))
			Expect(r.OpsPerS).To(BeNumerically("~", float64(r.Objects)/r.DurationS, 0.01))
			Expect(r.MiBPerS).To(BeNumerically("~", float64(r.Bytes)/(1<<20)/r.DurationS, 0.01))
			Expect(r.LatUs.P50).To(BeNumerically(">", 0))
			Expect(r.LatUs.P50).To(BeNumerically("<=", r.LatUs.P99))
			Expect(r.LatUs.P99).To(BeNumerically("<=", r.LatUs.P999))
			Expect(r.Start).To(BeTemporally("~", time.Now(), 30*time.Second))
		})

		It("signs as the key in the region, keeps the secret out of the command it records, and sends no class and no checksum unasked", func(ctx SpecContext) {
			Expect(w.send(ctx, "-objects", "2", "-size", "64")).To(Equal(0), w.stderr.String())
			Expect(w.result().Command).To(And(HavePrefix("s3send -endpoint "), Not(ContainSubstring("bench-secret"))))
			Expect(w.wire.Requests()).To(HaveLen(2))
			for _, h := range w.wire.Requests() {
				Expect(h.Get("Authorization")).To(And(
					HavePrefix("AWS4-HMAC-SHA256 Credential="+benchKey+"/"), ContainSubstring("/ceph-objectstore/s3/aws4_request")))
				for name := range h {
					Expect(name).NotTo(Or(HavePrefix("X-Amz-Checksum"), Equal("X-Amz-Sdk-Checksum-Algorithm"), Equal("X-Amz-Storage-Class")))
				}
			}
		})

		It("stops at -duration with objects left", func(ctx SpecContext) {
			Expect(w.send(ctx, "-threads", "2", "-objects", "100000000", "-size", "10", "-duration", "500ms")).To(Equal(0), w.stderr.String())
			r := w.result()
			Expect(r.Objects).To(BeNumerically(">", 0))
			Expect(r.InFlight).To(BeNumerically("<=", 2), "a request a thread at most")
			// The gateway has every object it counts, and of the others only those
			// whose request it cut.
			Expect(len(w.stored(ctx))).To(And(BeNumerically(">=", int(r.Objects)), BeNumerically("<=", int(r.Objects+r.InFlight))))
			// The window ends no sooner than the time given; how much later is the
			// host's.
			Expect(r.DurationS).To(And(BeNumerically(">=", 0.5), BeNumerically("<", 10)))
		})

		It("reuses one connection for each thread's every object", func(ctx SpecContext) {
			Expect(w.send(ctx, "-threads", "8", "-objects", "25", "-size", "10")).To(Equal(0), w.stderr.String())
			Expect(w.wire.Requests()).To(HaveLen(200))
			// The transport hands a connection back as a response is read, a moment
			// after the next request may ask for one, and a loaded host stretches
			// that moment, so the connections are not counted to the thread: what
			// separates a pool that holds a connection for each thread from the
			// transport's default of two idle a host, which has 8 threads dial for
			// most of their requests, is how many requests a connection carries.
			Expect(200/float64(w.wire.Conns())).To(BeNumerically(">=", 4), "requests for each of the %d connections of 8 threads", w.wire.Conns())
		})

		It("puts a whole object into the storage class named", func(ctx SpecContext) {
			Expect(w.send(ctx, "-threads", "2", "-size", "64", "-storage-class", compressed)).To(Equal(0), w.stderr.String())
			Expect(w.stored(ctx)).To(And(HaveLen(2), HaveEach(HaveField("StorageClass", BeEquivalentTo(compressed)))))
			Expect(w.result().StorageClass).To(Equal(compressed), "the result names the class a report names its row by")
		})

		It("puts an object larger than -block as a multipart upload of -block parts in the storage class", func(ctx SpecContext) {
			Expect(w.send(ctx, "-objects", "2", "-size", "20", "-block", "8", "-storage-class", compressed)).To(Equal(0), w.stderr.String())
			Expect(w.stored(ctx)).To(And(HaveLen(2), HaveEach(And(
				HaveField("StorageClass", BeEquivalentTo(compressed)), HaveField("Size", HaveValue(BeEquivalentTo(20))),
				HaveField("ETag", HaveValue(HaveSuffix(`-3"`))),
			))))
			for _, key := range []string{"r0-f0", "r0-f1"} {
				for part, size := range []int64{8, 8, 4} {
					out, err := w.client.HeadObject(ctx, &s3.HeadObjectInput{Bucket: new(bucket), Key: &key, PartNumber: new(int32(part + 1))})
					Expect(err).NotTo(HaveOccurred())
					Expect(out.ContentLength).To(HaveValue(Equal(size)), "part %d of %s", part+1, key)
				}
			}
			Expect(w.uploads(ctx)).To(BeEmpty())
			var classes []string
			for _, h := range w.wire.Requests() {
				classes = append(classes, h.Get("X-Amz-Storage-Class"))
			}
			Expect(classes).To(Equal([]string{compressed, "", "", "", "", compressed, "", "", "", ""}),
				"the class goes on the create, which is where S3 takes it")
			r := w.result()
			Expect([]any{r.Bytes, r.Size, r.Block}).To(Equal([]any{int64(40), int64(20), int64(8)}))
		})

		It("sends a CRC32 as botocore sends it by default over plain HTTP, in headers and a body that is the object", func(ctx SpecContext) {
			Expect(w.send(ctx, "-size", "4096", "-checksum", "crc32")).To(Equal(0), w.stderr.String())
			body := w.body(ctx, "r0-f0")
			Expect(body).To(HaveLen(4096))
			var sum [4]byte
			binary.BigEndian.PutUint32(sum[:], crc32.ChecksumIEEE(body))
			want := base64.StdEncoding.EncodeToString(sum[:])
			Expect(w.wire.Requests()).To(HaveLen(1))
			h := w.wire.Requests()[0]
			Expect(h.Get("Content-Length")).To(Equal("4096"), "a body framed as aws-chunked would be longer")
			Expect(h.Get("X-Amz-Sdk-Checksum-Algorithm")).To(Equal("CRC32"), "radosgw finds the checksum through this header")
			Expect(h.Get("X-Amz-Checksum-Crc32")).To(Equal(want))
			Expect(h).NotTo(Or(HaveKey("X-Amz-Trailer"), HaveKey("Content-Encoding")))
			Expect(h.Get("X-Amz-Content-Sha256")).To(HaveLen(64), "a signed payload, as over plain HTTP S3 requires")
			Expect(w.result().Checksum).To(Equal("crc32"))
			if cephlink.Release() == denc.Squid {
				return // It checksums nothing, and so keeps no checksum.
			}
			out, err := w.client.HeadObject(ctx, &s3.HeadObjectInput{Bucket: new(bucket), Key: new("r0-f0"), ChecksumMode: types.ChecksumModeEnabled})
			Expect(err).NotTo(HaveOccurred())
			Expect(out.ChecksumCRC32).To(HaveValue(Equal(want)), "the gateway checked it and kept it")
		})

		It("counts a PUT the gateway refuses as an error, and exits 1 with the result written", func(ctx SpecContext) {
			_, err := w.client.PutBucketPolicy(ctx, &s3.PutBucketPolicyInput{Bucket: new(bucket), Policy: new(
				`{"Version":"2012-10-17","Statement":[{"Effect":"Deny","Principal":"*","Action":"s3:PutObject","Resource":"arn:aws:s3:::` + bucket + `/r1-f1"}]}`)})
			Expect(err).NotTo(HaveOccurred())
			Expect(w.send(ctx, "-threads", "2", "-objects", "3", "-size", "10")).To(Equal(1))
			r := w.result()
			Expect([]any{r.Objects, r.Errors}).To(Equal([]any{int64(5), int64(1)}))
			Expect(w.wire.Requests()).To(HaveLen(6), "one request for each object")
			Expect(w.stored(ctx)).To(And(HaveLen(5), Not(HaveKey("r1-f1"))))
			Expect(w.failures(6, "403", "AccessDenied")).To(Equal(int64(1)))
		})

		It("aborts a multipart upload the gateway does not complete, and counts the object as an error", func(ctx SpecContext) {
			Expect(w.send(ctx, "-size", "20", "-block", strconv.Itoa(minPart-1))).To(Equal(1))
			Expect(w.stderr.String()).To(ContainSubstring("1 of 1 objects failed: 400 EntityTooSmall ×1"))
			Expect(w.result().Errors).To(Equal(int64(1)))
			Expect(w.wire.Requests()).To(HaveLen(6), "the create, three parts, the completion and the abort")
			Expect(w.uploads(ctx)).To(BeEmpty())
			Expect(w.stored(ctx)).To(BeEmpty())
		})

		It("exits 1 and says the result is partial when it is interrupted after storing objects", func(ctx SpecContext) {
			running, interrupt := context.WithCancel(ctx)
			defer interrupt()
			status := w.sending(running, "-objects", "1000000", "-size", "10")
			Eventually(w.wire.Answers).WithContext(ctx).WithTimeout(30 * time.Second).WithPolling(5 * time.Millisecond).Should(BeNumerically(">=", 5))
			interrupt()
			Eventually(status).WithContext(ctx).WithTimeout(10 * time.Second).Should(Receive(Equal(1)))
			r := w.result()
			// The interrupt may have cut the fifth before its answer was read.
			Expect(r.Objects).To(And(BeNumerically(">=", 4), BeNumerically("<", 1000000)))
			Expect(w.stderr.String()).To(And(ContainSubstring("interrupted after "), ContainSubstring("the result is partial")))
		})

		Describe("-op versioning", func() {
			It("enables versioning on the bucket and writes no result", func(ctx SpecContext) {
				Expect(w.versioning(ctx)).To(BeEmpty())
				Expect(w.send(ctx, "-op", "versioning")).To(Equal(0), w.stderr.String())
				Expect(w.versioning(ctx)).To(Equal(types.BucketVersioningStatusEnabled))
				Expect(w.stored(ctx)).To(BeEmpty())
				Expect(w.out).NotTo(BeAnExistingFile())
			})

			It("fails when the bucket does not report versioning enabled afterwards", func(ctx SpecContext) {
				// Another client suspends it before s3send has the answer to its own
				// request, and so before it asks.
				w.wire.Answering = func(n int) {
					if n != 1 {
						return
					}
					defer GinkgoRecover()
					_, err := w.client.PutBucketVersioning(ctx, &s3.PutBucketVersioningInput{
						Bucket: new(bucket), VersioningConfiguration: &types.VersioningConfiguration{Status: types.BucketVersioningStatusSuspended},
					})
					Expect(err).NotTo(HaveOccurred())
				}
				Expect(w.send(ctx, "-op", "versioning")).To(Equal(1))
				Expect(w.stderr.String()).To(ContainSubstring(bucket + ` reports versioning "Suspended" after it was enabled`))
			})

			It("fails when the bucket refuses the configuration", func(ctx SpecContext) {
				w.addUser("other", "OTHER", benchSecret)
				Expect(w.send(ctx, "-op", "versioning", "-key", "OTHER")).To(Equal(1))
				Expect(w.stderr.String()).To(And(ContainSubstring("enabling versioning on "+bucket), ContainSubstring("403")))
				Expect(w.versioning(ctx)).To(BeEmpty())
			})
		})
	},
		Entry("radosgw", func(ctx context.Context, site *cephsite.Store) string { return rgwpause.Start(ctx, site).URL }),
		Entry("rgw-go", func(ctx context.Context, site *cephsite.Store) string { return harnesstest.StartRgwGo(ctx, site).URL }),
	)

	Describe("to a real radosgw that is held at its requests to RADOS", func() {
		const stalled = "no byte sent or received within -request-timeout"
		var (
			w           *world
			gw          *rgwpause.Gateway
			data, extra meta.Pool // of the objects, and of the uploads' records
			options     map[string]string
		)

		BeforeEach(func() { options = nil })

		JustBeforeEach(func(ctx SpecContext) {
			w = newWorld(ctx, options, func(ctx context.Context, site *cephsite.Store) string {
				gw = rgwpause.Start(ctx, site)
				return gw.URL
			})
			placement := w.site.ZoneParams().PlacementPools["default-placement"]
			data, extra = *placement.StorageClasses[meta.StorageClassStandard].DataPool, placement.DataExtraPool
		})

		// holdPuts holds the PUT of each key, for as long as the spec lasts unless
		// it lets go.
		holdPuts := func(keys ...string) []*rgwpause.Hold {
			GinkgoHelper()
			holds := make([]*rgwpause.Hold, len(keys))
			for i, key := range keys {
				pool, ns, oid := w.site.Head(w.rec, meta.ObjKey{Name: key})
				holds[i] = gw.Hold(rgwpause.At{Pool: meta.Pool{Name: pool, NS: ns}, Object: oid})
			}
			return holds
		}
		reached := func(ctx context.Context, holds []*rgwpause.Hold) {
			GinkgoHelper()
			for _, h := range holds {
				Expect(h.Reached(ctx)).Error().NotTo(HaveOccurred())
			}
		}
		// paced holds radosgw at the data pool's next n requests, one after
		// another, each for gap, and gives what became of that.
		paced := func(ctx context.Context, n int, gap time.Duration) <-chan error {
			GinkgoHelper()
			holds := make([]*rgwpause.Hold, n)
			for i := range holds {
				holds[i] = gw.Hold(rgwpause.At{Pool: data, Nth: i + 1})
			}
			done := make(chan error, 1)
			go func() {
				for _, h := range holds {
					if _, err := h.Reached(ctx); err != nil {
						done <- err
						return
					}
					time.Sleep(gap)
					if err := h.Release(); err != nil {
						done <- err
						return
					}
				}
				done <- nil
			}()
			return done
		}

		It("runs its threads side by side, and exits 1, counting the requests it cut, when none is answered until the time is up", func(ctx SpecContext) {
			holds := holdPuts("r0-f0", "r1-f0", "r2-f0")
			status := w.sending(ctx, "-threads", "3", "-objects", "5", "-size", "10", "-duration", "3s")
			reached(ctx, holds) // All three at once: one thread after another would never have the second sent.
			Eventually(status).WithContext(ctx).WithTimeout(30 * time.Second).Should(Receive(Equal(1)))
			r := w.result()
			Expect([]any{r.Objects, r.Errors, r.InFlight}).To(Equal([]any{int64(0), int64(0), int64(3)}))
			Expect(w.stderr.String()).To(And(ContainSubstring("stored no object in "), ContainSubstring("3 requests were in flight when it ended")))
		}, SpecTimeout(2*time.Minute))

		It("exits 1 when it is interrupted with every request held", func(ctx SpecContext) {
			holds := holdPuts("r0-f0", "r1-f0")
			running, interrupt := context.WithCancel(ctx)
			defer interrupt()
			status := w.sending(running, "-threads", "2", "-objects", "5", "-size", "10")
			reached(ctx, holds)
			interrupt()
			Eventually(status).WithContext(ctx).WithTimeout(10 * time.Second).Should(Receive(Equal(1)))
			Expect(w.result().InFlight).To(Equal(int64(2)))
			Expect(w.stderr.String()).To(ContainSubstring("interrupted after "))
		}, SpecTimeout(2*time.Minute))

		It("counts a request held past -request-timeout as an error, and exits 1 though the other threads stored theirs", func(ctx SpecContext) {
			holdPuts("r0-f0", "r0-f1")
			Expect(w.send(ctx, "-threads", "3", "-objects", "2", "-size", "10", "-request-timeout", "2s")).To(Equal(1))
			r := w.result()
			Expect([]any{r.Objects, r.Errors, r.InFlight}).To(Equal([]any{int64(4), int64(2), int64(0)}), "rank 0's two, none left in flight")
			Expect(w.wire.Requests()).To(HaveLen(6))
			Expect(w.stored(ctx)).To(And(HaveLen(4), Not(HaveKey(HavePrefix("r0-")))))
			Expect(w.stderr.String()).To(ContainSubstring("2 of 6 objects failed: " + stalled + " ×2"))
		}, SpecTimeout(2*time.Minute))

		It("puts no bound on a request with -request-timeout 0, where a shorter one fails it", func(ctx SpecContext) {
			for _, of := range []struct {
				bound  string
				status int
			}{{"500ms", 1}, {"0", 0}} {
				hold := holdPuts("r0-f0")
				status := w.sending(ctx, "-size", "10", "-request-timeout", of.bound)
				reached(ctx, hold)
				time.Sleep(1500 * time.Millisecond)
				Expect(hold[0].Release()).To(Succeed())
				Eventually(status).WithContext(ctx).WithTimeout(30*time.Second).Should(Receive(Equal(of.status)), of.bound)
			}
			Expect(w.result().Objects).To(Equal(int64(1)))
		}, SpecTimeout(2*time.Minute))

		DescribeTable("bounds each request of a multipart upload by -request-timeout, and aborts the upload it gave up on",
			func(ctx SpecContext, at func() rgwpause.At, sent int) {
				hold := gw.Hold(at())
				Expect(w.send(ctx, "-size", "20", "-block", "8", "-request-timeout", "2s")).To(Equal(1))
				reached(ctx, []*rgwpause.Hold{hold})
				Expect([]any{w.result().Objects, w.result().Errors}).To(Equal([]any{int64(0), int64(1)}))
				Expect(w.stderr.String()).To(ContainSubstring("1 of 1 objects failed: " + stalled + " ×1"))
				Expect(w.wire.Requests()).To(HaveLen(sent))
				Expect(w.uploads(ctx)).To(BeEmpty())
				Expect(w.stored(ctx)).To(BeEmpty())
			},
			Entry("the CreateMultipartUpload, so that there is no upload to abort", SpecTimeout(2*time.Minute),
				func() rgwpause.At { return rgwpause.At{Pool: extra, Step: "write_full"} }, 1),
			Entry("the second part", SpecTimeout(2*time.Minute),
				func() rgwpause.At { return rgwpause.At{Pool: data, Step: "write_full", Nth: 2} }, 4),
			Entry("the CompleteMultipartUpload", SpecTimeout(2*time.Minute),
				func() rgwpause.At { return rgwpause.At{Pool: extra, Step: "exec lock.lock"} }, 6),
		)

		It("names an upload's failure, then its abort's", func(ctx SpecContext) {
			// The completion locks the upload's record first, and the abort second.
			hold := gw.Hold(rgwpause.At{Pool: extra, Step: "exec lock.lock", Nth: 2})
			Expect(w.send(ctx, "-size", "20", "-block", strconv.Itoa(minPart-1), "-request-timeout", "2s")).To(Equal(1))
			reached(ctx, []*rgwpause.Hold{hold})
			Expect(w.stderr.String()).To(ContainSubstring("1 of 1 objects failed: 400 EntityTooSmall, and its abort: " + stalled + " ×1"))
		}, SpecTimeout(2*time.Minute))

		It("fails a request whose answer is held, naming the bound, -op versioning's", func(ctx SpecContext) {
			pool, ns, oid := w.site.Instance(w.rec.Info.Bucket)
			hold := gw.Hold(rgwpause.At{Pool: meta.Pool{Name: pool, NS: ns}, Object: oid, Step: "remove"})
			Expect(w.send(ctx, "-op", "versioning", "-request-timeout", "2s")).To(Equal(1))
			reached(ctx, []*rgwpause.Hold{hold})
			Expect(w.stderr.String()).To(And(ContainSubstring("enabling versioning on "+bucket), ContainSubstring(stalled+" (2s)")))
		}, SpecTimeout(2*time.Minute))

		Context("that takes one request at a time", func() {
			BeforeEach(func() { options = map[string]string{"rgw_max_concurrent_requests": "1"} })

			It("counts a request it answers 503 as an error, and does not send it again", func(ctx SpecContext) {
				hold := gw.Hold(rgwpause.At{Pool: data})
				status := w.sending(ctx, "-threads", "2", "-objects", "20", "-size", "10")
				reached(ctx, []*rgwpause.Hold{hold})
				// The other thread goes on to its last request while this one is held.
				// Before and after, some may be: radosgw answers a request a moment
				// before another may take its place.
				Eventually(w.wire.Answers).WithContext(ctx).WithTimeout(30 * time.Second).WithPolling(5 * time.Millisecond).
					Should(BeNumerically(">=", 20))
				Expect(hold.Release()).To(Succeed())
				Eventually(status).WithContext(ctx).WithTimeout(30 * time.Second).Should(Receive(Equal(1)))
				r := w.result()
				Expect(r.Objects).To(BeNumerically(">=", 1))
				Expect(r.Errors).To(Equal(40 - r.Objects))
				Expect(w.wire.Requests()).To(HaveLen(40), "the SDK retries a 503, and s3send lets it not")
				Expect(w.failures(40, "503", "SlowDown")).To(Equal(r.Errors))
			}, SpecTimeout(2*time.Minute))
		})

		// The large object goes to RADOS in pieces of 4 MiB. While radosgw is held
		// at one it reads no more of the body and, with a window of one piece, sends
		// no more of an answer.
		Describe("with a large object, whose -request-timeout is for a time in which no byte moves", func() {
			const size, bound = 64 << 20, 2500 * time.Millisecond

			BeforeEach(func() { options = map[string]string{"rgw_get_obj_window_size": strconv.Itoa(4 << 20)} })

			It("lets an upload that is read slowly but steadily run past it", func(ctx SpecContext) {
				held := paced(ctx, 4, time.Second)
				Expect(w.send(ctx, "-size", strconv.Itoa(size), "-request-timeout", bound.String())).To(Equal(0), w.stderr.String())
				Expect(<-held).To(Succeed())
				Expect(w.result().DurationS).To(BeNumerically(">=", 4), "past the bound")
			}, SpecTimeout(2*time.Minute))

			It("fails an upload that is no longer read, naming the bound", func(ctx SpecContext) {
				hold := gw.Hold(rgwpause.At{Pool: data})
				Expect(w.send(ctx, "-size", strconv.Itoa(size), "-request-timeout", bound.String())).To(Equal(1))
				reached(ctx, []*rgwpause.Hold{hold})
				Expect(w.wire.Sent()).To(BeZero(), "the body was still being sent")
				Expect(w.result().DurationS).To(BeNumerically("<", 30))
				Expect(w.stderr.String()).To(ContainSubstring("1 of 1 objects failed: " + stalled + " ×1"))
			}, SpecTimeout(2*time.Minute))

			// s3send asks for no large answer, so its client gets the object.
			get := func(ctx context.Context) (int64, error) {
				GinkgoHelper()
				c := config{endpoint: w.url, key: benchKey, secret: benchSecret, requestTimeout: bound}
				transport := &http.Transport{DisableCompression: true}
				defer transport.CloseIdleConnections()
				out, err := c.client(transport).GetObject(ctx, &s3.GetObjectInput{Bucket: new(bucket), Key: new("r0-f0")})
				Expect(err).NotTo(HaveOccurred(), "the answer has begun")
				defer out.Body.Close() //nolint:errcheck // what the body gave is what counts
				return io.Copy(io.Discard, out.Body)
			}

			It("lets an answer that is sent slowly but steadily run past it", func(ctx SpecContext) {
				Expect(w.send(ctx, "-size", strconv.Itoa(size))).To(Equal(0), w.stderr.String())
				held := paced(ctx, 4, time.Second)
				start := time.Now()
				Expect(get(ctx)).To(BeEquivalentTo(size))
				Expect(<-held).To(Succeed())
				Expect(time.Since(start)).To(BeNumerically(">=", 4*time.Second), "past the bound")
			}, SpecTimeout(2*time.Minute))

			It("fails an answer that is no longer sent, naming the bound", func(ctx SpecContext) {
				Expect(w.send(ctx, "-size", strconv.Itoa(size))).To(Equal(0), w.stderr.String())
				hold := gw.Hold(rgwpause.At{Pool: data, Nth: 8})
				n, err := get(ctx)
				Expect(err).To(And(MatchError(errStalled), MatchError(ContainSubstring(stalled+" (2.5s)"))))
				Expect(n).To(And(BeNumerically(">", 0), BeNumerically("<", size)))
				reached(ctx, []*rgwpause.Hold{hold})
			}, SpecTimeout(2*time.Minute))
		})
	})
})
