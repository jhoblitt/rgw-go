//go:build integration

package s3_test

import (
	"context"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jhoblitt/rgw-go/internal/denc"
	"github.com/jhoblitt/rgw-go/internal/meta"
	"github.com/jhoblitt/rgw-go/internal/op"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephlink"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephtap"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephtest"
	"github.com/jhoblitt/rgw-go/internal/testutil/rgwpause"
)

var _ = Describe("DeleteBucket beside other requests", cephtest.CheckCluster, func() {
	var w *ownWorld
	BeforeEach(func(ctx SpecContext) { w = newOwnWorld(ctx) })

	begun := func(rec *op.BucketRecord) *op.Upload {
		GinkgoHelper()
		return w.store.AddUpload(rec, meta.ObjKey{Name: "k"}, op.UploadParams{Owner: w.alice.Owner, Placement: rec.Info.PlacementRule}, "part")
	}
	remove := func(name string) ownAnswer {
		GinkgoHelper()
		return w.do(w.alice, http.MethodDelete, "/"+name, "")
	}

	DescribeTable("tells the client whether the bucket is gone when parts of an upload overtake its tries to abort it",
		func(ctx SpecContext, overtaken int, want ownAnswer, left int) {
			up := begun(w.bucket(ctx, "plain"))
			sent := 1
			w.store.Site.On(cephtap.Calls("obj_remove"), w.store.Site.At(w.store.UploadMeta(up))).Times(overtaken).Before(func(context.Context, cephtap.Op) {
				sent++
				Expect(w.do(w.alice, http.MethodPut, "/plain/k?partNumber="+strconv.Itoa(sent)+"&uploadId="+up.ID, "part")).To(Equal(ownOK))
			}).Send()
			Expect(remove("plain")).To(Equal(want))
			Expect(w.do(w.alice, http.MethodHead, "/plain", "").Status).To(Equal(left))
			if left == http.StatusOK {
				Expect(w.bucket(ctx, "plain").Attrs).NotTo(HaveKey(op.RemovingAttr), "a removal that has ended holds no claim")
				Expect(w.do(w.alice, http.MethodGet, "/plain/k?uploadId="+up.ID, "")).To(Equal(ownOK), "the upload stays")
				Expect(remove("plain")).To(Equal(ownGone), "sent again once the parts have stopped")
			}
			Expect(w.bucket(ctx, "plain")).To(BeNil())
		},
		Entry("all fifteen", 15, ownAnswer{http.StatusConflict, "ConcurrentModification"}, http.StatusOK),
		Entry("fourteen", 14, ownGone, http.StatusNotFound),
	)

	Describe("and a radosgw's DeleteBucket of the same bucket", func() {
		var gw *rgwpause.Gateway
		BeforeEach(func(ctx SpecContext) { gw = rgwpause.Start(ctx, w.store) })
		theirs := func(ctx context.Context, name string) ownAnswer {
			GinkgoHelper()
			return ownAnswerOf(aliceSends(ctx, gw.URL, http.MethodDelete, "/"+name, ""))
		}

		const spread = 2
		for part := range spread {
			It(fmt.Sprintf("answers 204 only for a bucket that is gone, whichever of its requests radosgw's comes before, part %d of %d", part+1, spread), func(ctx SpecContext) {
				answers := map[string]int{}
				for n := part; ; n += spread {
					name := fmt.Sprintf("b%d", n)
					begun(w.store.AddBucket(name, w.alice.Owner, nil))
					var their ownAnswer
					arm := w.store.Site.On().Skip(n).MayTakeNone().Before(func(ctx context.Context, _ cephtap.Op) { their = theirs(ctx, name) }).Send()
					our := remove(name)
					arm.Disarm()
					if arm.Hits() == 0 {
						Expect(our).To(Equal(ownGone))
						break
					}
					answers[fmt.Sprint(our, their)]++
					Expect(w.bucket(ctx, name)).To(BeNil(), "before request %d: rgw-go answered %v, radosgw %v", n, our, their)
				}
				AddReportEntry(fmt.Sprint("rgw-go's answers and radosgw's: ", answers), ReportEntryVisibilityFailureOrVerbose)
			})
			It(fmt.Sprintf("answers 204 only for a bucket that is gone, whichever of radosgw's requests it comes before, part %d of %d", part+1, spread), func(ctx SpecContext) {
				// The first has radosgw cache what it reads of alice.
				var sample []rgwpause.Call
				for _, name := range []string{"first", "sample"} {
					begun(w.store.AddBucket(name, w.alice.Owner, nil))
					from := len(gw.Calls())
					Expect(theirs(ctx, name)).To(Equal(ownGone))
					sample = gw.Calls()[from:]
				}
				nth, answers := map[meta.Pool]int{}, map[string]int{}
				for n, c := range sample {
					if c.Pool == (meta.Pool{}) {
						continue
					}
					nth[c.Pool]++
					// Squid lists and removes the index shards under a lock (rgwpause.ErrLocked).
					locked := cephlink.Release() == denc.Squid && strings.HasPrefix(c.Object, ".dir.") && strings.HasPrefix(c.Form, "aio_operate ")
					if n%spread != part || locked {
						continue
					}
					name := fmt.Sprintf("b%d", n)
					begun(w.store.AddBucket(name, w.alice.Owner, nil))
					hold := gw.Hold(rgwpause.At{Pool: c.Pool, Nth: nth[c.Pool]})
					their := make(chan ownAnswer, 1)
					go func() {
						defer GinkgoRecover()
						their <- theirs(ctx, name)
					}()
					_, err := hold.Reached(ctx)
					Expect(err).NotTo(HaveOccurred(), "radosgw's %v", c)
					our := remove(name)
					left := w.bucket(ctx, name)
					Expect(hold.Release()).To(Succeed())
					var answer ownAnswer
					Eventually(their).WithContext(ctx).WithTimeout(30 * time.Second).Should(Receive(&answer))
					answers[fmt.Sprint(our, answer)]++
					if our == ownGone {
						Expect(left).To(BeNil(), "radosgw held before %v", c)
						Expect(w.bucket(ctx, name)).To(BeNil(), "radosgw held before %v", c)
					}
				}
				Expect(answers).NotTo(BeEmpty())
				AddReportEntry(fmt.Sprint("rgw-go's answers and radosgw's: ", answers), ReportEntryVisibilityFailureOrVerbose)
			})
		}
	})
})
