package driver_test

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"maps"
	"math"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	rgwcls "github.com/jhoblitt/rgw-go/internal/cls/rgw"
	"github.com/jhoblitt/rgw-go/internal/denc"
	"github.com/jhoblitt/rgw-go/internal/driver"
	"github.com/jhoblitt/rgw-go/internal/meta"
	"github.com/jhoblitt/rgw-go/internal/op"
	"github.com/jhoblitt/rgw-go/internal/s3"
	"github.com/jhoblitt/rgw-go/internal/testutil/fakerados"
)

// partWorld is alice's bucket "plain" over the PUT fixture, reached through
// the store and through the S3 handler. Every random string the store draws
// is another, so that each upload of a part has a prefix of its own.
type partWorld struct {
	c     *fakerados.Cluster
	s     *driver.Store
	clock *specClock
	rec   *op.BucketRecord
	env   *op.Env
	h     http.Handler
}

func newPartWorld(ctx context.Context, rel denc.Release, kv map[string]string) *partWorld {
	GinkgoHelper()
	w := &partWorld{c: newPutCluster(), clock: &specClock{t: time.Date(2026, 10, 5, 12, 0, 0, 0, time.UTC)}}
	w.c.SetClock(w.clock.Now)
	if rel == denc.Tentacle {
		w.c.SetRequiredOSDRelease("tentacle")
	}
	w.s = openPutStore(ctx, w.c, rel, kv, w.clock.Now())
	driver.SetClock(w.s, w.clock.Now)
	DeferCleanup(func() { settle(w.s) })
	n := 0
	w.s.SetRandForTest(func(size int) string {
		n++
		return fmt.Sprintf("R%0*d", size-1, n)
	})
	rec, err := w.s.CreateBucket(ctx, op.CreateBucketParams{
		Name: "plain", Owner: initiator, Zonegroup: "zg-ceph-objectstore",
		Placement: meta.PlacementRule{Name: "default-placement"}, Attrs: attrsWithACL(initiator), Exclusive: true,
		Quota: meta.Quota{MaxSize: -1, MaxObjects: -1, Enabled: true},
	})
	Expect(err).NotTo(HaveOccurred())
	w.rec = rec
	env := &op.Env{
		Zone: w.s, Users: w.s, Accounts: w.s, Buckets: w.s, Objects: w.s, Multipart: w.s, Stats: w.s, Usage: w.s, Metadata: w.s,
		Authz: op.OwnerOnly{}, Metrics: op.NopMetrics{}, Now: w.clock.Now, HostID: "4155-z-zg", Conf: conf(kv),
	}
	auth := s3.AuthenticatorFunc(func(context.Context, *http.Request, op.PayloadForms) (*op.AuthResult, error) {
		return &op.AuthResult{Identity: op.Identity{
			User: &meta.UserInfo{UserID: meta.UserID{ID: "alice"}, DisplayName: "Alice", OpMask: op.OpTypeAll}, Owner: initiator, OpMask: op.OpTypeAll,
		}}, nil
	})
	w.env = env
	w.h = s3.NewHandler(env, auth, s3.Config{TransIDSuffix: "-4155-z", ServerHeader: "Ceph Object Gateway"})
	return w
}

// send serves one request; hdr alternates header names and values.
func (w *partWorld) send(ctx context.Context, method, target, body string, hdr ...string) *httptest.ResponseRecorder {
	var b io.Reader
	if body != "" {
		b = strings.NewReader(body)
	}
	req := httptest.NewRequestWithContext(ctx, method, target, b)
	for i := 0; i+1 < len(hdr); i += 2 {
		req.Header.Set(hdr[i], hdr[i+1])
	}
	rec := httptest.NewRecorder()
	w.h.ServeHTTP(rec, req)
	return rec
}

func (w *partWorld) create(ctx context.Context) *op.Upload {
	GinkgoHelper()
	up, err := w.s.CreateUpload(ctx, w.rec, meta.ObjKey{Name: "k"}, op.UploadParams{
		Owner: initiator, OwnerName: "Alice", Placement: meta.PlacementRule{Name: "default-placement"}, Attrs: attrsWithACL(initiator),
	})
	Expect(err).NotTo(HaveOccurred())
	return up
}

// put stores part n through the store, which takes any number, as a radosgw
// stores it.
func (w *partWorld) put(ctx context.Context, up *op.Upload, n, size int) string {
	GinkgoHelper()
	res, err := w.s.PutPart(ctx, up, n, bytes.NewReader(bytes.Repeat([]byte("p"), size)), op.PutParams{Attrs: attrsWithACL(initiator), Size: int64(size)})
	Expect(err).NotTo(HaveOccurred())
	return res.ETag
}

// bucketState is what a bucket holds: its data pool's objects, its index's
// keys and the stats its index headers count.
type bucketState struct {
	data, index []string
	stats       map[uint8]rgwcls.CategoryStats
}

func (w *partWorld) state() bucketState {
	settle(w.s)
	st := bucketState{data: slices.Sorted(maps.Keys(w.c.Objects(testDataPool, ""))), stats: map[uint8]rgwcls.CategoryStats{}}
	for oid, o := range w.c.Objects(rookIndexPool, "") {
		st.index = append(st.index, slices.Collect(maps.Keys(o.Omap))...)
		for cat, n := range w.c.Header(rookIndexPool, "", oid).Stats {
			sum := st.stats[cat]
			sum.NumEntries += n.NumEntries
			sum.TotalSize += n.TotalSize
			sum.TotalSizeRounded += n.TotalSizeRounded
			sum.ActualSize += n.ActualSize
			if sum != (rgwcls.CategoryStats{}) {
				st.stats[cat] = sum
			}
		}
	}
	slices.Sort(st.index)
	return st
}

func (w *partWorld) complete(ctx context.Context, up *op.Upload, parts ...op.CompletePart) error {
	_, err := w.s.Complete(ctx, up, parts)
	settle(w.s)
	return err
}

var _ = Describe("a part's number", func() {
	const limit = 10000

	for _, rel := range []denc.Release{denc.Squid, denc.Tentacle} {
		Describe(fmt.Sprintf("on %v", rel), func() {
			var w *partWorld
			BeforeEach(func(ctx SpecContext) { w = newPartWorld(ctx, rel, nil) })

			target := func(up *op.Upload, n string) string { return "/plain/k?uploadId=" + up.ID + "&partNumber=" + n }

			DescribeTable("is refused with InvalidArgument and nothing stored when it is not from 1 to the limit",
				func(ctx SpecContext, n string) {
					Expect(w.send(ctx, http.MethodPut, "/plain/src", "hello").Code).To(Equal(http.StatusOK))
					up := w.create(ctx)
					before := w.state()
					for name, rec := range map[string]*httptest.ResponseRecorder{
						"UploadPart":     w.send(ctx, http.MethodPut, target(up, n), "hello"),
						"UploadPartCopy": w.send(ctx, http.MethodPut, target(up, n), "", "Content-Length", "0", "X-Amz-Copy-Source", "/plain/src"),
					} {
						Expect(rec.Code).To(Equal(http.StatusBadRequest), "%s: %s", name, rec.Body)
						Expect(rec.Body.String()).To(ContainSubstring("<Code>InvalidArgument</Code>"), name)
					}
					Expect(w.state()).To(Equal(before))
					Expect(w.c.Object(extraPoolName, "", metaOID(w.rec, "k", up.ID)).Omap).To(BeEmpty(), "nothing is registered")
				},
				Entry("0", "0"),
				Entry("-1", "-1"),
				Entry("0 with a sign", "-0"),
				Entry("0 with a plus sign", "%2B0"),
				Entry("0 padded", "0000"),
				Entry("a padded negative number", "-01"),
				Entry("int's smallest", strconv.Itoa(math.MinInt32)),
				Entry("the limit plus one", strconv.Itoa(limit+1)),
				Entry("the limit plus one, padded", "00010001"),
				Entry("int's largest", strconv.Itoa(math.MaxInt32)),
				Entry("2^32, whose low 32 bits are 0", "4294967296"),
				Entry("2^32 + 1, whose low 32 bits are 1", "4294967297"),
				Entry("2^64 + 1", "18446744073709551617"),
				Entry("a hexadecimal number", "0x1"),
				Entry("none, the value ending at a NUL", "%001"),
			)
			DescribeTable("names the part whatever its spelling, from 1 to the limit",
				func(ctx SpecContext, spelled string, n int) {
					Expect(w.send(ctx, http.MethodPut, "/plain/src", "hello").Code).To(Equal(http.StatusOK))
					up := w.create(ctx)
					for _, hdr := range [][]string{nil, {"Content-Length", "0", "X-Amz-Copy-Source", "/plain/src"}} {
						body := "hello"
						if hdr != nil {
							body = ""
						}
						rec := w.send(ctx, http.MethodPut, target(up, spelled), body, hdr...)
						Expect(rec.Code).To(Equal(http.StatusOK), rec.Body.String())
					}
					settle(w.s)
					Expect(w.c.Object(extraPoolName, "", metaOID(w.rec, "k", up.ID)).Omap).To(HaveLen(1))
					Expect(w.c.Object(extraPoolName, "", metaOID(w.rec, "k", up.ID)).Omap).To(HaveKey(fmt.Sprintf("part.%08d", n)))
				},
				Entry("1", "1", 1),
				Entry("the limit", strconv.Itoa(limit), limit),
				Entry("white space, a sign and padding", "%20%2B007", 7),
			)
			It("is bounded by rgw_multipart_part_upload_limit as configured", func(ctx SpecContext) {
				w = newPartWorld(ctx, rel, map[string]string{"rgw_multipart_part_upload_limit": "3"})
				up := w.create(ctx)
				Expect(w.send(ctx, http.MethodPut, target(up, "3"), "hello").Code).To(Equal(http.StatusOK))
				Expect(w.send(ctx, http.MethodPut, target(up, "4"), "hello").Code).To(Equal(http.StatusBadRequest))
			})
			It("is InvalidPart below 1 on a GET and a HEAD, of a multipart object and of another", func(ctx SpecContext) {
				Expect(w.send(ctx, http.MethodPut, "/plain/src", "hello").Code).To(Equal(http.StatusOK))
				up := w.create(ctx)
				Expect(w.complete(ctx, up, op.CompletePart{Number: 1, ETag: w.put(ctx, up, 1, 10)})).To(Succeed())
				for _, key := range []string{"src", "k"} {
					for _, n := range []string{"0", "-1", "-0", strconv.Itoa(math.MinInt32), "4294967297"} {
						for _, method := range []string{http.MethodGet, http.MethodHead} {
							Expect(w.send(ctx, method, "/plain/"+key+"?partNumber="+n, "").Code).To(Equal(http.StatusBadRequest), "%s %s %s", method, key, n)
						}
					}
				}
			})
		})
	}
})
