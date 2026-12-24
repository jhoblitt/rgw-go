//go:build integration

package s3_test

import (
	"context"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jhoblitt/rgw-go/internal/driver"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephlink"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephtap"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephtest"
)

var _ = Describe("a request the memory budget refuses", cephtest.CheckCluster, func() {
	// piece is what a read draws at once, rgw_get_obj_max_req_size, and a write
	// at most, rgw_max_chunk_size.
	const piece = 4 << 20
	var w *writeWorld
	// The world's gateway has the least memory budget that its options let a
	// request run in. The reads of big, held on their way to the OSD, take it
	// whole, so that another request finds no room before it moves any byte of
	// its data, and waits out its deadline of 5 s.
	BeforeEach(func(ctx SpecContext) {
		w = newWriteWorld(ctx, cephlink.Release())
		w.put(ctx, "k", strings.Repeat("x", piece), nil)
		stripes, err := addMultipart(w.store, w.bucket(ctx), "big").Manifest.Stripes()
		Expect(err).NotTo(HaveOccurred())
		var data []string
		for _, st := range stripes {
			_, _, oid := ceph(w.store).Head(w.bucket(ctx), st.Obj.Key)
			data = append(data, oid)
		}
		site := ceph(w.store).Site
		small, err := site.Open(ctx, nil, driver.Options{MemoryLimit: 1})
		Expect(err).NotTo(HaveOccurred())
		w.env.Objects = small
		gate := site.On(cephtap.Reads, inData(w.store, w.bucket(ctx)), func(o cephtap.Op) bool { return slices.Contains(data, o.OID) }).Every().Hold()

		srv := serveWorld(w)
		// ctx ends with this node, and the reads must last as long as the spec.
		getting, stop := context.WithCancel(context.WithoutCancel(ctx))
		var gets sync.WaitGroup
		DeferCleanup(func() {
			gate.Open()
			stop()
			gets.Wait()
		})
		for range 8 {
			gets.Go(func() { // stops once the spec's end cancels getting
				req, err := http.NewRequestWithContext(getting, http.MethodGet, srv.URL+"/plain/big", nil)
				if err != nil {
					return
				}
				if resp, err := srv.Client().Do(req); err == nil {
					_ = resp.Body.Close() //nolint:errcheck // nothing of it is read
				}
			})
		}
		Eventually(func() int64 {
			st := small.MemoryBudgetStats()
			return st.Size - st.PieceHeld - st.HoldHeld - st.PrefetchHeld
		}).WithContext(ctx).WithTimeout(10 * time.Second).WithPolling(time.Millisecond).Should(BeNumerically("<", piece))
	})

	It("answers a GET 503 SlowDown with radosgw's error document", func() {
		expectError(w.send(w.alice, http.MethodGet, "/plain/k", ""), http.StatusServiceUnavailable, "SlowDown")
	})

	It("answers a PUT 503 SlowDown with radosgw's error document", func() {
		expectError(w.send(w.alice, http.MethodPut, "/plain/new", strings.Repeat("x", piece)), http.StatusServiceUnavailable, "SlowDown")
	})
})
