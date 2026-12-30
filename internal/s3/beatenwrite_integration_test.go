//go:build integration

package s3_test

import (
	"context"
	"fmt"
	"maps"
	"net/http"
	"net/http/httptest"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jhoblitt/rgw-go/internal/meta"
	"github.com/jhoblitt/rgw-go/internal/radosclient"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephtap"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephtest"
	"github.com/jhoblitt/rgw-go/internal/testutil/rgwpause"
)

// pending names the entry of each op under way on plain's index.
func (w *partVersions) pending(ctx context.Context) []string {
	GinkgoHelper()
	names := []string{}
	for _, en := range w.store.Site.PendingEntries(w.store.Shard(w.bucket(ctx, "plain"), "k")) {
		for range en.PendingMap {
			names = append(names, en.Key.Name)
		}
	}
	return names
}

const beatenOld = "old"

var (
	beatenMissed  = ownAnswer{http.StatusNotFound, "NoSuchKey"}
	beatenIfMatch = []string{"If-Match", md5Hex(beatenOld)}
)

type beatenWrite struct {
	make   func(w *partVersions)
	hdr    []string
	answer ownAnswer
}

// beaten are what k is when the write finds its condition true.
var beaten = map[string]beatenWrite{
	"no object": {func(*partVersions) {}, []string{"If-None-Match", "*"}, ownAnswer{http.StatusPreconditionFailed, "PreconditionFailed"}},
	"an object older than the bucket's versioning": {func(w *partVersions) {
		Expect(w.do(w.alice, http.MethodPut, "/plain/k", beatenOld)).To(Equal(ownOK))
		w.version("Enabled")
	}, beatenIfMatch, beatenMissed},
	"a null version": {func(w *partVersions) {
		w.version("Suspended")
		Expect(w.do(w.alice, http.MethodPut, "/plain/k", beatenOld)).To(Equal(ownOK))
	}, beatenIfMatch, beatenMissed},
	"a named version": {func(w *partVersions) {
		w.version("Enabled")
		Expect(w.do(w.alice, http.MethodPut, "/plain/k", beatenOld)).To(Equal(ownOK))
	}, beatenIfMatch, beatenMissed},
}

// beatenStored are what k is when a write stores it before the DELETE lands.
var beatenStored = map[string]func(w *partVersions){
	"no object": func(*partVersions) {}, "an object older than the bucket's versioning": beaten["an object older than the bucket's versioning"].make,
	"a null version": beaten["a null version"].make, "a named version": beaten["a named version"].make,
	"a delete marker": func(w *partVersions) {
		beaten["a null version"].make(w)
		Expect(w.do(w.alice, http.MethodDelete, "/plain/k", "")).To(Equal(ownGone))
	},
}

// beatenByWrite are beaten, and a key that another write alone can beat a write to.
func beatenByWrite() map[string]beatenWrite {
	all := maps.Clone(beaten)
	all["a delete marker"] = beatenWrite{beatenStored["a delete marker"], []string{"If-None-Match", "*"}, beaten["no object"].answer}
	return all
}

var _ = Describe("a write that a DELETE beats on a bucket whose versioning is suspended", cephtest.CheckCluster, func() {
	suspended := func(ctx context.Context, before func(w *partVersions)) (w *partVersions, head string) {
		GinkgoHelper()
		w = newPartVersions(ctx, "")
		before(w)
		w.version("Suspended")
		_, _, head = w.store.Head(w.bucket(ctx, "plain"), meta.ObjKey{Name: "k"})
		return w, head
	}
	deletes := func(ctx context.Context, gw partGateway) {
		GinkgoHelper()
		Expect(ownAnswerOf(gw(ctx, http.MethodDelete, "/plain/k", ""))).To(Equal(ownGone))
	}
	// expectClean checks that no op is left on the index, that a radosgw's
	// listing finds nothing in it to repair, and that k can be written again.
	expectClean := func(ctx context.Context, w *partVersions) {
		GinkgoHelper()
		Eventually(func() []string { return w.pending(ctx) }).Should(BeEmpty())
		before := w.indexOf(ctx)
		listings := []string{}
		for _, gw := range []partGateway{w.radosgw, w.rgwgo} {
			rec := gw(ctx, http.MethodGet, "/plain?versions", "")
			Expect(ownAnswerOf(rec)).To(Equal(ownOK))
			listings = append(listings, rec.Body.String())
			Expect(rec.Body.String()).To(ContainSubstring("<DeleteMarker>"))
		}
		Expect(strings.Count(listings[0], "<VersionId>")).To(Equal(strings.Count(listings[1], "<VersionId>")))
		Expect(w.indexOf(ctx)).To(Equal(before), "the index once a radosgw listed it")
		Expect(w.do(w.alice, http.MethodPut, "/plain/k", "again")).To(Equal(ownOK))
		Expect(w.rgwgo(ctx, http.MethodGet, "/plain/k", "").Body.String()).To(Equal("again"))
		Expect(w.pending(ctx)).To(BeEmpty())
	}

	// expectStored checks the same of a k that holds body, which no listing by
	// either gateway names twice.
	expectStored := func(ctx context.Context, w *partVersions, body string) {
		GinkgoHelper()
		Eventually(func() []string { return w.pending(ctx) }).Should(BeEmpty())
		before := w.indexOf(ctx)
		for _, target := range []string{"/plain", "/plain?versions"} {
			answers := []int{}
			for _, gw := range []partGateway{w.radosgw, w.rgwgo, w.radosgw} {
				rec := gw(ctx, http.MethodGet, target, "")
				Expect(ownAnswerOf(rec)).To(Equal(ownOK))
				answers = append(answers, strings.Count(rec.Body.String(), "<Key>k</Key>"))
				if target == "/plain" {
					Expect(answers).To(HaveEach(1), "k in the listing")
				}
			}
			Expect(answers).To(HaveEach(answers[0]), "k's versions in each listing")
		}
		Expect(w.indexOf(ctx)).To(Equal(before), "the index once a radosgw listed it")
		for _, gw := range []partGateway{w.radosgw, w.rgwgo} {
			Expect(gw(ctx, http.MethodGet, "/plain/k", "").Body.String()).To(Equal(body))
		}
	}

	for name, before := range beaten {
		for _, byRadosgw := range []bool{false, true} {
			It(fmt.Sprintf("leaves no index entry pending when refused over %s, the DELETE a radosgw's: %t", name, byRadosgw), func(ctx SpecContext) {
				w, head := suspended(ctx, before.make)
				gw := w.rgwgo
				if byRadosgw {
					gw = w.radosgw
				}
				w.store.Site.Tap.On(cephtap.Writes, cephtap.Object(head)).Before(func(hctx context.Context, _ cephtap.Op) { deletes(hctx, gw) }).Send()
				Expect(w.do(w.alice, http.MethodPut, "/plain/k", "new", before.hdr...)).To(Equal(before.answer))
				expectClean(ctx, w)
			})
		}
	}

	for name, before := range beatenStored {
		for source, hdr := range map[string][]string{"PutObject": nil, "CopyObject": {"Content-Length", "0", "X-Amz-Copy-Source", "/alices/src"}} {
			It("leaves no index entry pending when a "+source+" is stored over "+name+" before the DELETE and indexed after it", func(ctx SpecContext) {
				w, _ := suspended(ctx, before)
				w.keeps("/alices/src", "new")
				_, _, shard := w.store.Shard(w.bucket(ctx, "plain"), "k")
				w.store.Site.Tap.On(cephtap.Object(shard), cephtap.Calls("bucket_complete_op")).Before(func(hctx context.Context, _ cephtap.Op) { deletes(hctx, w.radosgw) }).Send()
				body := "new"
				if hdr != nil {
					body = ""
				}
				Expect(ownAnswerOf(w.send(w.alice, http.MethodPut, "/plain/k", body, hdr...))).To(Equal(ownOK))
				expectClean(ctx, w)
			})
		}
	}

	// Each of the others that lands between a write's head write and its index
	// completion is acknowledged, and the last of them is what k is.
	for name, before := range beatenStored {
		for _, others := range [][]string{{"PUT"}, {"PUT", "PUT"}, {"DELETE", "PUT"}, {"DELETE", "PUT", "PUT"}, {"DELETE", "PUT", "DELETE", "PUT"}} {
			for source, hdr := range map[string][]string{"PutObject": nil, "CopyObject": {"Content-Length", "0", "X-Amz-Copy-Source", "/alices/src"}} {
				It(fmt.Sprintf("leaves no index entry pending, nor k listed twice, when a %s is stored over %s before %v and indexed after them", source, name, others), func(ctx SpecContext) {
					w, _ := suspended(ctx, before)
					w.keeps("/alices/src", "new")
					_, _, shard := w.store.Shard(w.bucket(ctx, "plain"), "k")
					last := ""
					w.store.Site.Tap.On(cephtap.Object(shard), cephtap.Calls("bucket_complete_op")).Before(func(hctx context.Context, _ cephtap.Op) {
						for i, method := range others {
							gw := []partGateway{w.rgwgo, w.radosgw}[i%2]
							if method == http.MethodDelete {
								deletes(hctx, gw)
								continue
							}
							last = fmt.Sprint("another's ", i)
							Expect(ownAnswerOf(gw(hctx, method, "/plain/k", last))).To(Equal(ownOK))
						}
					}).Send()
					body := "new"
					if hdr != nil {
						body = ""
					}
					Expect(ownAnswerOf(w.send(w.alice, http.MethodPut, "/plain/k", body, hdr...))).To(Equal(ownOK))
					expectStored(ctx, w, last)
				})
			}
		}
	}

	for name, before := range beatenByWrite() {
		for _, others := range [][]string{{"PUT"}, {"DELETE", "PUT"}} {
			for _, copied := range []bool{false, true} {
				form := map[bool]string{false: "PutObject", true: "CopyObject"}[copied]
				It(fmt.Sprintf("leaves no index entry pending, nor k listed twice, when a %s is refused over %s for %v before its head write", form, name, others), func(ctx SpecContext) {
					w, head := suspended(ctx, before.make)
					w.keeps("/alices/src", "new")
					w.store.Site.Tap.On(cephtap.Writes, cephtap.Object(head)).Before(func(hctx context.Context, _ cephtap.Op) {
						for i, method := range others {
							answer := ownAnswerOf([]partGateway{w.rgwgo, w.radosgw}[i%2](hctx, method, "/plain/k", map[string]string{"PUT": "another's"}[method]))
							Expect(answer).To(Equal(map[string]ownAnswer{"PUT": ownOK, "DELETE": ownGone}[method]))
						}
					}).Send()
					if copied {
						hdr := append([]string{"Content-Length", "0", "X-Amz-Copy-Source", "/alices/src"}, before.hdr...)
						Expect(w.do(w.alice, http.MethodPut, "/plain/k", "", hdr...).Status).To(BeElementOf(http.StatusConflict, http.StatusPreconditionFailed))
					} else {
						want := ownAnswer{http.StatusPreconditionFailed, "PreconditionFailed"}
						if before.hdr[0] == "If-Match" {
							want = ownAnswer{http.StatusConflict, "ConcurrentModification"}
						}
						Expect(w.do(w.alice, http.MethodPut, "/plain/k", "new", before.hdr...)).To(Equal(want))
					}
					expectStored(ctx, w, "another's")
				})
			}
		}
	}

	It("leaves none of another such write's either, nor where the marker is replaced meanwhile", func(ctx SpecContext) {
		w, head := suspended(ctx, beaten["a null version"].make)
		tap := w.store.Site.Tap
		_, _, shard := w.store.Shard(w.bucket(ctx, "plain"), "k")
		put := func() {
			defer GinkgoRecover()
			Expect(w.do(w.alice, http.MethodPut, "/plain/k", "new", beatenIfMatch...)).To(Equal(beatenMissed))
		}
		// The second write is sent before the first's head write, and the
		// DELETE before its own.
		sent := 0
		tap.On(cephtap.Writes, cephtap.Object(head)).Times(2).Before(func(hctx context.Context, _ cephtap.Op) {
			if sent++; sent == 1 {
				put()
				Eventually(func() []string { return w.pending(ctx) }).Should(Equal([]string{"k", "k", "k"}), "the first write's op stays")
				return
			}
			deletes(hctx, w.radosgw)
		}).Send()
		clears := tap.On(cephtap.Object(shard), cephtap.Has[*radosclient.OmapSetStep], func(op cephtap.Op) bool {
			return !cephtap.Calls("bucket_complete_op")(op)
		}).Before(func(hctx context.Context, _ cephtap.Op) { deletes(hctx, w.radosgw) }).Send()
		put()
		Eventually(clears.Hits).Should(Equal(1))
		expectClean(ctx, w)
	})

	It("leaves none where the DELETE's removal of the null version is under way as the write would link it", func(ctx SpecContext) {
		w, _ := suspended(ctx, beaten["a named version"].make)
		Expect(w.do(w.alice, http.MethodPut, "/plain/k", beatenOld)).To(Equal(ownOK), "a null version beside it, which makes the write link its own")
		gw := rgwpause.Start(ctx, w.store)
		_, _, shard := w.store.Shard(w.bucket(ctx, "plain"), "k")
		removal := gw.Hold(rgwpause.At{Object: shard, Step: "exec rgw.bucket_complete_op"})
		done := make(chan *httptest.ResponseRecorder, 1)
		w.store.Site.Tap.On(cephtap.Object(shard), cephtap.Calls("bucket_complete_op")).Before(func(hctx context.Context, _ cephtap.Op) {
			go func() {
				defer GinkgoRecover()
				done <- aliceSends(ctx, gw.URL, http.MethodDelete, "/plain/k", "")
			}()
			Expect(removal.Reached(hctx)).Error().NotTo(HaveOccurred())
			Expect(w.pending(hctx)).To(HaveLen(4), "the write's op on the null version's entry, on the marker's and in the list, and the removal's")
		}).Send()
		Expect(w.do(w.alice, http.MethodPut, "/plain/k", "new").Status).To(BeElementOf(http.StatusOK, http.StatusServiceUnavailable))
		Eventually(func() []string { return w.pending(ctx) }).Should(Equal([]string{"k"}), "the removal's alone")
		Expect(removal.Release()).To(Succeed())
		var rec *httptest.ResponseRecorder
		Eventually(done).WithContext(ctx).Should(Receive(&rec))
		Expect(ownAnswerOf(rec)).To(Equal(ownGone))
		expectClean(ctx, w)
	})

	It("leaves none of a tagging's that lands between the marker's link and the null version's removal", func(ctx SpecContext) {
		w, _ := suspended(ctx, beaten["a named version"].make)
		Expect(w.do(w.alice, http.MethodPut, "/plain/k", "new")).To(Equal(ownOK))
		_, _, shard := w.store.Shard(w.bucket(ctx, "plain"), "k")
		tap := w.store.Site.Tap
		linked, tagged, deleted := make(chan struct{}), make(chan struct{}), make(chan struct{})
		tap.On(cephtap.Object(shard), cephtap.Calls("bucket_prepare_op")).Skip(1).Before(func(hctx context.Context, _ cephtap.Op) {
			close(linked)
			select {
			case <-tagged:
			case <-hctx.Done():
			}
		}).Send()
		tap.On(cephtap.Object(shard), cephtap.Calls("bucket_complete_op")).Before(func(hctx context.Context, _ cephtap.Op) {
			go func() {
				defer GinkgoRecover()
				defer close(deleted)
				deletes(ctx, w.rgwgo)
			}()
			Eventually(linked).WithContext(hctx).Should(BeClosed(), "the removal of the null version, after the marker's link")
		}).Send()
		Expect(w.do(w.alice, http.MethodPut, "/plain/k?tagging", "<Tagging><TagSet><Tag><Key>a</Key><Value>b</Value></Tag></TagSet></Tagging>")).To(Equal(ownOK))
		close(tagged)
		Eventually(deleted).WithContext(ctx).Should(BeClosed())
		expectClean(ctx, w)
	})

	It("leaves two pending when a radosgw made it, which a DELETE then keeps", func(ctx SpecContext) {
		w, head := suspended(ctx, beaten["a null version"].make)
		gw := rgwpause.Start(ctx, w.store)
		hold := gw.Hold(rgwpause.At{Object: head, Step: "setxattr user.rgw.idtag"})
		answer := make(chan *httptest.ResponseRecorder, 1)
		go func() {
			defer GinkgoRecover()
			answer <- aliceSends(ctx, gw.URL, http.MethodPut, "/plain/k", "new", beatenIfMatch...)
		}()
		Expect(hold.Reached(ctx)).Error().NotTo(HaveOccurred())
		deletes(ctx, w.rgwgo)
		Expect(hold.Release()).To(Succeed())
		var rec *httptest.ResponseRecorder
		Eventually(answer).WithContext(ctx).Should(Receive(&rec))
		Expect(rec.Code).To(BeNumerically(">=", http.StatusBadRequest))
		Consistently(func() []string { return w.pending(ctx) }, 2*time.Second).Should(Equal([]string{"k", "k"}),
			"a radosgw's; one that leaves none has no part of the registry's entry to hold")
	})
})
