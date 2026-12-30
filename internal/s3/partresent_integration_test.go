//go:build integration

package s3_test

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"

	"github.com/aws/aws-sdk-go-v2/aws"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jhoblitt/rgw-go/internal/driver"
	"github.com/jhoblitt/rgw-go/internal/meta"
	"github.com/jhoblitt/rgw-go/internal/op"
	"github.com/jhoblitt/rgw-go/internal/radosclient"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephstate"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephtap"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephtest"
	"github.com/jhoblitt/rgw-go/internal/testutil/rgwpause"
	"github.com/jhoblitt/rgw-go/internal/testutil/signtest"
)

// partForms name the request that stores a part, by whether it is copied, and
// partCopy is what a copied one sends.
var (
	partForms = map[bool]string{false: "UploadPart", true: "UploadPartCopy"}
	partCopy  = []string{"Content-Length", "0", "X-Amz-Copy-Source", "/alices/src"}
)

var _ = Describe("a part sent again", cephtest.CheckCluster, func() {
	var (
		w           *partVersions
		first, last string
		again       string // the body of every part sent again, src's
		id          string
	)
	// sends sends n through gw as the request a copied part is, or as an UploadPart.
	sends := func(ctx context.Context, gw partGateway, n int, body string, copied bool) *httptest.ResponseRecorder {
		if copied {
			Expect(body).To(Equal(again), "src's body")
			return gw(ctx, http.MethodPut, partTarget(n, id, ""), "", partCopy...)
		}
		return gw(ctx, http.MethodPut, partTarget(n, id, ""), body)
	}
	stores := func(ctx context.Context, gw partGateway, n int, body string) {
		GinkgoHelper()
		Expect(ownAnswerOf(sends(ctx, gw, n, body, false))).To(Equal(ownOK))
	}
	gc := func(ctx context.Context) { rgwpause.Admin(ctx, w.store, "gc", "process", "--include-all") }
	// refused has the radosgw refuse a completion for its part 2, once it has
	// queued what it takes for part 1's earlier uploads, and runs the GC.
	refused := func(ctx context.Context, part1 string) {
		GinkgoHelper()
		rec := w.radosgw(ctx, http.MethodPost, "/plain/k?uploadId="+id, completion(md5Hex(part1), strings.Repeat("0", 32)))
		Expect(rec.Code).To(Equal(http.StatusBadRequest))
		Expect(rec.Body.String()).To(ContainSubstring("<Code>InvalidPart</Code>"))
		gc(ctx)
	}
	ends := func(ctx context.Context, end string, parts ...string) {
		GinkgoHelper()
		gw := w.rgwgo
		if strings.HasSuffix(end, "a radosgw") {
			gw = w.radosgw
		}
		if strings.HasPrefix(end, "aborted") {
			Expect(ownAnswerOf(gw(ctx, http.MethodDelete, "/plain/k?uploadId="+id, ""))).To(Equal(ownGone))
		} else {
			w.completes(ctx, gw, id, parts...)
			w.expectWhole(ctx, "", parts...)
			gc(ctx)
			w.expectWhole(ctx, "", parts...)
			Expect(w.do(w.alice, http.MethodDelete, "/plain/k", "")).To(Equal(ownGone))
		}
		w.expectNothingLeft(ctx)
	}
	BeforeEach(func(ctx SpecContext) {
		w = newPartVersions(ctx, "")
		first, last, again = partOf("a"), "last", partOf("c")
		w.keeps("/alices/src", again)
		id = w.begins()
	})

	for _, copied := range []bool{false, true} {
		for i, end := range []string{"completed by rgw-go", "completed by a radosgw", "aborted by rgw-go", "aborted by a radosgw"} {
			// Each gateway sends the earlier uploads in two of the four.
			byRadosgw := (i%2 == 0) == copied
			It(fmt.Sprintf("by %s is stored after a radosgw's refused completion and its GC, the upload then %s, its earlier uploads a radosgw's: %t", partForms[copied], end, byRadosgw), func(ctx SpecContext) {
				earlier := w.rgwgo
				if byRadosgw {
					earlier = w.radosgw
				}
				stores(ctx, earlier, 1, first)
				stores(ctx, earlier, 1, partOf("b"))
				stores(ctx, earlier, 2, last)
				Expect(w.stored(ctx)).To(ContainElements(namesOf(1, id)))
				refused(ctx, partOf("b"))
				Expect(w.stored(ctx)).NotTo(ContainElements(namesOf(1, id)), "the part's first upload, which the GC removed")

				before := w.stored(ctx)
				rec := sends(ctx, w.radosgw, 1, again, copied)
				Expect(rec.Code).To(Equal(http.StatusConflict), "a radosgw's; one that stores the part has ceph/ceph#72116, and the registry's entry is to say so")
				Expect(rec.Body.String()).To(ContainSubstring("<Code>BucketAlreadyExists</Code>"))
				gc(ctx)
				Expect(w.stored(ctx)).To(ConsistOf(before))

				Expect(ownAnswerOf(sends(ctx, w.rgwgo, 1, again, copied))).To(Equal(ownOK))
				Expect(w.stored(ctx)).NotTo(ContainElements(namesOf(1, id)), "the prefix the part had before")
				Expect(ownAnswerOf(sends(ctx, w.rgwgo, 1, again, copied))).To(Equal(ownOK), "and once more")
				ends(ctx, end, again, last)
			})
		}

		It("by "+partForms[copied]+" is stored once every upload of it is gone, as a radosgw's stopped abort leaves it", func(ctx SpecContext) {
			stores(ctx, w.radosgw, 1, first)
			stores(ctx, w.rgwgo, 1, first) // under the first prefix that rgw-go draws
			stores(ctx, w.rgwgo, 2, last)
			pool, ns, oid := w.uploadMeta(ctx, id)
			if copied { // the names of a placement and a storage class can make it so long
				w.store.Site.Edit(pool, ns, oid, func(o *cephstate.Object) { o.Data = append(o.Data, make([]byte, 5000)...) })
			}
			gw := rgwpause.Start(ctx, w.store)
			hold := gw.Hold(rgwpause.At{Object: oid, Step: "exec rgw.obj_remove"})
			dying, cancel := context.WithCancel(ctx)
			defer cancel()
			done := make(chan struct{})
			go func() {
				defer close(done)
				req, err := http.NewRequestWithContext(dying, http.MethodDelete, gw.URL+"/plain/k?uploadId="+id, http.NoBody)
				if err != nil {
					return
				}
				const unsigned = "UNSIGNED-PAYLOAD"
				req.Header.Set("X-Amz-Content-Sha256", unsigned)
				if signtest.Sign(dying, req, aws.Credentials{AccessKeyID: "alice", SecretAccessKey: ownSecret}, unsigned, "us-east-1") != nil {
					return
				}
				if resp, err := http.DefaultClient.Do(req); err == nil {
					_ = resp.Body.Close() //nolint:errcheck // nothing of it is read
				}
			}()
			Expect(hold.Reached(ctx)).Error().NotTo(HaveOccurred())
			gw.Kill()
			cancel()
			Eventually(done).WithContext(ctx).Should(BeClosed())
			gc(ctx)
			Expect(w.stored(ctx)).To(BeEmpty(), "the parts the abort queued")

			Expect(sends(ctx, w.radosgw, 1, again, copied).Code).To(Equal(http.StatusConflict), "a radosgw's")
			Expect(ownAnswerOf(sends(ctx, w.rgwgo, 1, again, copied))).To(Equal(ownOK))
			stores(ctx, w.rgwgo, 2, last)
			// The dead gateway's lock, which would lapse by itself in 10 minutes.
			p, err := w.store.Site.Tap.Pool(ctx, pool, ns)
			Expect(err).NotTo(HaveOccurred())
			lockers, err := p.ListLockers(ctx, oid, "RGWCompleteMultipart")
			Expect(err).NotTo(HaveOccurred())
			Expect(lockers).To(HaveLen(1))
			Expect(p.BreakLock(ctx, oid, "RGWCompleteMultipart", lockers[0].Client, lockers[0].Cookie)).To(Succeed())
			w.unended = id + ".meta" // the dead gateway's op stays on it
			ends(ctx, "completed by rgw-go", again, last)
		})

		It("by "+partForms[copied]+" replaces the one before it where no GC ran", func(ctx SpecContext) {
			stores(ctx, w.rgwgo, 1, first)
			Expect(w.stored(ctx)).To(ConsistOf(namesOf(1, id)), "a part first sent takes the upload's own prefix")
			for range 2 {
				Expect(ownAnswerOf(sends(ctx, w.rgwgo, 1, again, copied))).To(Equal(ownOK))
			}
			Expect(w.stored(ctx)).To(HaveLen(6))
			Expect(w.stored(ctx)).To(ContainElements(MatchRegexp(`^multipart_k\.[0-9A-Za-z_-]{32}\.1$`), MatchRegexp(`^shadow_k\.[0-9A-Za-z_-]{32}\.1_1$`)), "a prefix as a radosgw draws one")
			stores(ctx, w.rgwgo, 2, last)
			ends(ctx, "completed by a radosgw", again, last)
		})
	}

	It("is stored where a first UploadPart of it stopped before it registered", func(ctx SpecContext) {
		_, _, oid := w.uploadMeta(ctx, id)
		dies := w.store.Site.Gateway(ctx, nil, driver.Options{})
		up, err := dies.GetUpload(ctx, w.bucket(ctx, "plain"), meta.ObjKey{Name: "k"}, id)
		Expect(err).NotTo(HaveOccurred())
		dies.Tap.On(cephtap.Object(oid), cephtap.Calls("mp_upload_part_info_update")).
			Before(func(context.Context, cephtap.Op) { Expect(dies.Tap.Direct.Close()).To(Succeed()) }).Send()
		_, err = dies.PutPart(ctx, up, 1, strings.NewReader(first), op.PutParams{Size: int64(len(first))})
		Expect(err).To(HaveOccurred())
		Expect(w.stored(ctx)).To(ContainElements(namesOf(1, id)))

		stores(ctx, w.rgwgo, 1, again)
		stores(ctx, w.rgwgo, 2, last)
		w.completes(ctx, w.rgwgo, id, again, last)
		w.expectWhole(ctx, "", again, last)
	})

	It("costs as many requests as one first sent", func(ctx SpecContext) {
		_, _, oid := w.uploadMeta(ctx, id)
		log := w.store.Site.Record()
		count := func(body string) (metaReads, heads, all int) {
			GinkgoHelper()
			log.Clear()
			stores(ctx, w.rgwgo, 1, body)
			w.store.Settle(w.bucket(ctx, "plain"), meta.ObjKey{Name: "k"})
			creates := map[string]int{}
			for _, o := range log.Ops() {
				all++
				if o.Kind == cephtap.KindRead && o.OID == oid {
					metaReads++
				}
				if o.Kind == cephtap.KindWrite && strings.Contains(o.OID, "__multipart_k.") && cephtap.Has[*radosclient.CreateStep](o) {
					creates[o.OID]++
				}
			}
			for _, n := range creates {
				heads += n
			}
			AddReportEntry("requests of an UploadPart", strconv.Itoa(all))
			return metaReads, heads, all
		}
		stores(ctx, w.rgwgo, 2, last) // so the bucket is known
		reads, heads, sent := count(first)
		Expect([]int{reads, heads}).To(Equal([]int{1, 1}))
		reads, heads, resent := count(first)
		Expect([]int{reads, heads}).To(Equal([]int{1, 1}), "no create that finds the first upload's head")
		Expect(resent).To(Equal(sent))
	})
})
