package driver_test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"math"
	"net/http"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/onsi/gomega/gbytes"

	"github.com/jhoblitt/rgw-go/internal/compression"
	"github.com/jhoblitt/rgw-go/internal/denc"
	"github.com/jhoblitt/rgw-go/internal/driver"
	"github.com/jhoblitt/rgw-go/internal/meta"
	"github.com/jhoblitt/rgw-go/internal/op"
	"github.com/jhoblitt/rgw-go/internal/radosclient"
	"github.com/jhoblitt/rgw-go/internal/testutil/fakerados"
)

// resend stores part n in each of sizes in turn and answers its last upload.
func (w *partWorld) resend(ctx context.Context, up *op.Upload, n int, sizes ...int) op.CompletePart {
	GinkgoHelper()
	last := op.CompletePart{Number: n}
	for _, size := range sizes {
		last.ETag = w.put(ctx, up, n, size)
	}
	settle(w.s)
	return last
}

// drop deletes the bucket's objects of the names given.
func (w *partWorld) drop(ctx context.Context, names ...string) {
	GinkgoHelper()
	for _, name := range names {
		rec := w.send(ctx, http.MethodDelete, "/plain/"+name, "")
		Expect(rec.Code).To(Equal(http.StatusNoContent), rec.Body.String())
	}
	w.collect(ctx)
}

// killed runs fn on a gateway of its own that dies at its k-th write: that one
// and every later one, whatever it writes to, is lost. It returns how many fn
// tried. fn must succeed when none was lost. Two hours then pass, so that its
// lock and the refcounts' grace lapse.
func (w *partWorld) killed(ctx context.Context, rel denc.Release, k int, fn func(*driver.Store) error) int {
	GinkgoHelper()
	var writes atomic.Int64 // the index completions write on goroutines of their own
	ac := &aroundCluster{Cluster: w.c}
	s, err := driver.Open(ctx, ac, conf(nil), driver.Options{Release: &rel})
	Expect(err).NotTo(HaveOccurred())
	defer func() { Expect(s.Close()).To(Succeed()) }()
	driver.SetClock(s, w.clock.Now)
	ac.set(func(_ *radosclient.WriteOp, send sendFunc) (uint64, error) {
		if writes.Add(1) >= int64(k) {
			return 0, &radosclient.Error{Errno: int32(syscall.EIO), Op: "a write of a gateway that died"}
		}
		return send()
	})
	err = fn(s)
	settle(s)
	if writes.Load() < int64(k) {
		Expect(err).NotTo(HaveOccurred())
	}
	driver.WaitQuotaRefreshesForTest(s)
	w.later(2 * time.Hour)
	return int(writes.Load())
}

// Every upload of up to five parts, each empty or of one of two sizes, sent once
// or more than once.
var _ = It("names every part an object was completed from, and no earlier upload of one", func() {
	const parts, own = 5, "k.2~id"
	sizes := []uint64{0, 5 << 20, 6 << 20}
	choices := 1 + 2*len(sizes) // not in the object, or a size and whether it was sent again
	for c := range int(math.Pow(float64(choices), parts)) {
		object := meta.NewManifest()
		var sent [parts + 1]int
		for n := 1; n <= parts; n++ {
			sent[n], c = c%choices, c/choices
			if sent[n] == 0 {
				continue
			}
			prefix := own
			if sent[n] > len(sizes) {
				prefix = fmt.Sprintf("k.again%d", n)
			}
			m := meta.NewPartManifest(meta.Obj{Key: meta.ObjKey{Name: "k"}}, meta.PlacementRule{}, meta.PlacementRule{}, prefix, uint32(n), 4<<20)
			m.SetObjSize(sizes[(sent[n]-1)%len(sizes)])
			Expect(object.Append(m)).To(Succeed())
		}
		for n := 1; n <= parts; n++ {
			if sent[n] == 0 || (sent[n]-1)%len(sizes) == 0 {
				continue
			}
			again := sent[n] > len(sizes)
			if driver.NamesPartForTest(&object, own, uint32(n)) == again || driver.NamesPartForTest(&object, fmt.Sprintf("k.again%d", n), uint32(n)) != again {
				Fail(fmt.Sprintf("part %d of %v: %+v", n, sent[1:], object.Rules))
			}
		}
	}
})

var _ = Describe("a part sent again", func() {
	const (
		mib    = 1 << 20
		stripe = 4 * mib
	)
	stripes := func(size int) int { return max(1, (size+stripe-1)/stripe) }

	for _, rel := range []denc.Release{denc.Squid, denc.Tentacle} {
		Describe(fmt.Sprintf("on %v", rel), func() {
			var w *partWorld
			BeforeEach(func(ctx SpecContext) { w = newPartWorld(ctx, rel, nil) })

			for _, sent := range []struct {
				what  string
				sizes []int
			}{
				{"in fewer stripes", []int{13 * mib, 1}},
				{"in fewer stripes but more than one", []int{17 * mib, 9 * mib}},
				{"empty", []int{13 * mib, 0}},
				{"empty after one stripe", []int{1, 0}},
				{"twice, in fewer stripes each time", []int{13 * mib, 9 * mib, 1}},
				{"twice, in more stripes and then fewer", []int{1, 17 * mib, 5 * mib}},
				{"in more stripes", []int{1, 13 * mib}},
				{"in more stripes after an empty one", []int{0, 13 * mib}},
				{"in as many stripes of fewer bytes", []int{7 * mib, 5 * mib}},
			} {
				last := sent.sizes[len(sent.sizes)-1]
				Describe(sent.what, func() {
					It("leaves the completed object's stripes alone, and none once it is deleted", func(ctx SpecContext) {
						empty := w.state()
						up := w.create(ctx)
						part := w.resend(ctx, up, 1, sent.sizes...)
						Expect(w.complete(ctx, up, part)).To(Succeed())
						w.collect(ctx)
						Expect(w.size(ctx, "k")).To(Equal(last))
						want := 1
						if last > 0 {
							want += stripes(last)
						}
						Expect(w.state().data).To(HaveLen(want), "the head and the part's stripes")
						Expect(w.state().index).To(Equal([]string{"k"}))
						w.drop(ctx, "k")
						Expect(w.state()).To(Equal(empty))
					})
					It("leaves nothing of an aborted upload", func(ctx SpecContext) {
						empty := w.state()
						up := w.create(ctx)
						w.resend(ctx, up, 1, sent.sizes...)
						Expect(w.s.Abort(ctx, up)).To(Succeed())
						w.collect(ctx)
						Expect(w.state()).To(Equal(empty))
					})
					It("leaves nothing of a deleted bucket", func(ctx SpecContext) {
						up := w.create(ctx)
						w.resend(ctx, up, 1, sent.sizes...)
						Expect(w.send(ctx, http.MethodDelete, "/plain", "").Code).To(Equal(http.StatusNoContent))
						w.collect(ctx)
						Expect(w.state().data).To(BeEmpty())
					})
				})
			}

			It("leaves nothing when numbered below 1, where a stripe's name has no part number", func(ctx SpecContext) {
				empty := w.state()
				up := w.create(ctx)
				for _, n := range []int{0, -1} {
					w.resend(ctx, up, n, 13*mib, 1)
				}
				part := w.resend(ctx, up, 1, 5*mib)
				Expect(w.complete(ctx, up, part)).To(Succeed())
				w.collect(ctx)
				Expect(w.state().data).To(HaveLen(3))
				w.drop(ctx, "k")
				Expect(w.state()).To(Equal(empty))
			})

			// Part 1 is sent three times and part 2 once, so the object names
			// the upload's own prefix, part 1's first upload's, for part 2.
			for _, second := range []struct {
				what string
				size int
			}{{"", 100}, {", whose last part is empty,", 0}} {
				for _, retried := range []bool{true, false} {
					end := map[bool]string{true: "the retry", false: "the abort"}[retried]
					It("leaves nothing after "+end+" of a completion"+second.what+" whose gateway died at whatever write", func(ctx SpecContext) {
						stood := 0
						for k := 1; ; k++ {
							w = newPartWorld(ctx, rel, nil)
							up := w.create(ctx)
							parts := []op.CompletePart{w.resend(ctx, up, 1, 13*mib, 9*mib, 5*mib), w.resend(ctx, up, 2, second.size)}
							if w.killed(ctx, rel, k, func(s *driver.Store) error {
								_, err := s.Complete(ctx, up, parts)
								return err
							}) < k {
								break
							}
							stands := w.size(ctx, "k") >= 0
							if stands {
								stood++
							}
							if w.c.Object(extraPoolName, "", metaOID(w.rec, "k", up.ID)) != nil {
								err := error(op.ErrNoSuchUpload)
								if retried {
									err = w.complete(ctx, up, parts...)
								}
								if err != nil { // to a retry, that its head never landed
									Expect(err).To(MatchError(op.ErrNoSuchUpload), "write %d", k)
									err = w.s.Abort(ctx, up)
								} else {
									stands = true
								}
								Expect(err).NotTo(HaveOccurred(), "write %d", k)
							}
							w.collect(ctx)
							if stands {
								Expect(w.size(ctx, "k")).To(Equal(5*mib+second.size), "write %d", k)
								w.drop(ctx, "k")
							}
							Expect(w.state().data).To(BeEmpty(), "write %d", k)
						}
						Expect(stood).To(BeNumerically(">=", 2), "stops past the head write")
					})
				}
			}
			// One that died between the meta object's removal and its GC write
			// leaves every part (docs/differences.md, "AbortMultipartUpload
			// removes the upload before it frees the parts").
			It("leaves nothing after the retry of an abort whose gateway died before it removed the upload", func(ctx SpecContext) {
				retried := 0
				for k := 1; ; k++ {
					w = newPartWorld(ctx, rel, nil)
					up := w.create(ctx)
					w.resend(ctx, up, 1, 13*mib, 9*mib, 1)
					w.killed(ctx, rel, k, func(s *driver.Store) error { return s.Abort(ctx, up) })
					if w.c.Object(extraPoolName, "", metaOID(w.rec, "k", up.ID)) == nil {
						break
					}
					retried++
					Expect(w.s.Abort(ctx, up)).To(Succeed(), "write %d", k)
					w.collect(ctx)
					Expect(w.state().data).To(BeEmpty(), "write %d", k)
				}
				Expect(retried).To(BeNumerically(">=", 3), "the lock, the index op and the removal")
			})

			It("leaves nothing of compressed parts, by the stripes their stored bytes fill", func(ctx SpecContext) {
				c := newPutCluster()
				withCompressionClasses(c, compression.Zlib)
				for _, abort := range []bool{false, true} {
					w = newPartWorldOver(ctx, c, rel, nil)
					empty := w.state()
					up, err := w.s.CreateUpload(ctx, w.rec, meta.ObjKey{Name: "k"}, op.UploadParams{
						Owner: initiator, OwnerName: "Alice", Attrs: attrsWithACL(initiator),
						Placement: meta.PlacementRule{Name: "default-placement", StorageClass: compClass(compression.Zlib)},
					})
					Expect(err).NotTo(HaveOccurred())
					noise := hexNoise(20 * mib)
					_, err = w.s.PutPart(ctx, up, 1, bytes.NewReader(noise), op.PutParams{Attrs: attrsWithACL(initiator), Size: int64(len(noise))})
					Expect(err).NotTo(HaveOccurred())
					Expect(w.state().data).To(HaveLen(3), "20 MiB in three stripes")
					part := w.resend(ctx, up, 1, 20*mib)
					Expect(w.state().data).To(HaveLen(4), "and in one")
					if abort {
						Expect(w.s.Abort(ctx, up)).To(Succeed())
						w.collect(ctx)
					} else {
						Expect(w.complete(ctx, up, part)).To(Succeed())
						w.collect(ctx)
						Expect(w.size(ctx, "k")).To(Equal(20 * mib))
						Expect(w.state().data).To(HaveLen(2))
						w.drop(ctx, "k")
					}
					Expect(w.state()).To(Equal(empty))
					Expect(w.send(ctx, http.MethodDelete, "/plain", "").Code).To(Equal(http.StatusNoContent))
				}
			})
			// Only a radosgw writes one, whose AES-256-CBC keeps a part's size.
			It("leaves nothing of the parts of an encrypted upload", func(ctx SpecContext) {
				empty := w.state()
				for _, abort := range []bool{false, true} {
					attrs := attrsWithACL(initiator)
					attrs[meta.AttrCryptMode] = []byte("SSE-C-AES256")
					up, err := w.s.CreateUpload(ctx, w.rec, meta.ObjKey{Name: "k"}, op.UploadParams{
						Owner: initiator, OwnerName: "Alice", Placement: meta.PlacementRule{Name: "default-placement"}, Attrs: attrs,
					})
					Expect(err).NotTo(HaveOccurred())
					part := w.resend(ctx, up, 1, 13*mib, 5*mib)
					if abort {
						Expect(w.s.Abort(ctx, up)).To(Succeed())
						w.collect(ctx)
					} else {
						Expect(w.complete(ctx, up, part)).To(Succeed())
						w.collect(ctx)
						Expect(w.state().data).To(HaveLen(3))
						w.drop(ctx, "k")
					}
					Expect(w.state()).To(Equal(empty))
				}
			})

			// record is part n's record, and stripe the name of stripe i of
			// part n under prefix.
			record := func(up *op.Upload, n int) meta.UploadPartInfo {
				GinkgoHelper()
				return storedPart(w.c, metaOID(w.rec, "k", up.ID), fmt.Sprintf("part.%08d", n))
			}
			stripeOID := func(prefix string, n, i int) string {
				if i == 0 {
					return fmt.Sprintf("%s__multipart_%s.%d", w.rec.Info.Bucket.Marker, prefix, n)
				}
				return fmt.Sprintf("%s__shadow_%s.%d_%d", w.rec.Info.Bucket.Marker, prefix, n, i)
			}
			Describe("whose earlier upload a completed object names", func() {
				for _, last := range []int{1, 21 * mib} {
					for _, retried := range []bool{true, false} {
						It(fmt.Sprintf("keeps the object, sent again in %d bytes, retried %t", last, retried), func(ctx SpecContext) {
							up := w.create(ctx)
							part := w.resend(ctx, up, 1, 17*mib, 13*mib)
							w.dying(up, func() { Expect(w.complete(ctx, up, part)).To(Succeed()) })
							w.resend(ctx, up, 1, last)
							if retried {
								Expect(w.complete(ctx, up, part)).To(Succeed())
							} else {
								w.later(2 * time.Hour)
								Expect(w.s.Abort(ctx, up)).To(Succeed())
							}
							w.collect(ctx)
							Expect(w.size(ctx, "k")).To(Equal(13 * mib))
							Expect(w.state().data).To(HaveLen(5), "the head and the part's stripes")
						})
					}
				}
				// The object's manifest gives part 4 the prefix of part 1's last
				// upload, under which there is no part 4 (plan task WP-54).
				for _, retried := range []bool{true, false} {
					It(fmt.Sprintf("keeps the part after a skipped number, which it names wrongly, retried %t", retried), func(ctx SpecContext) {
						up := w.create(ctx)
						parts := []op.CompletePart{w.resend(ctx, up, 1, 5*mib, 5*mib), w.resend(ctx, up, 2, 5*mib), w.resend(ctx, up, 4, 5*mib)}
						w.dying(up, func() { Expect(w.complete(ctx, up, parts...)).To(Succeed()) })
						if retried {
							Expect(w.complete(ctx, up, parts...)).To(Succeed())
						} else {
							w.later(2 * time.Hour)
							Expect(w.s.Abort(ctx, up)).To(Succeed())
						}
						Expect(w.c.Object(extraPoolName, "", metaOID(w.rec, "k", up.ID))).To(BeNil())
						w.collect(ctx)
						Expect(w.state().data).To(HaveLen(1+3*2), "the head, and each part's two stripes")
						Expect(w.state().data).To(ContainElements(stripeOID("k."+up.ID, 4, 0), stripeOID("k."+up.ID, 4, 1)))
					})
				}
				It("keeps a copy that shares its stripes once the object is gone", func(ctx SpecContext) {
					up := w.create(ctx)
					part := w.resend(ctx, up, 1, 13*mib)
					w.dying(up, func() { Expect(w.complete(ctx, up, part)).To(Succeed()) })
					rec := w.send(ctx, http.MethodPut, "/plain/copy", "", "Content-Length", "0", "X-Amz-Copy-Source", "/plain/k")
					Expect(rec.Code).To(Equal(http.StatusOK), rec.Body.String())
					w.drop(ctx, "k")
					w.resend(ctx, up, 1, 1)
					w.later(2 * time.Hour)
					Expect(w.s.Abort(ctx, up)).To(Succeed())
					w.collect(ctx)
					Expect(w.size(ctx, "copy")).To(Equal(13 * mib))
					w.drop(ctx, "copy")
					Expect(w.state().data).To(BeEmpty())
				})
			})

			// sentDuring sends part 1 in 13 MiB and runs fn once half of it is
			// stored. fn must leave the stripes stored by then.
			sentDuring := func(ctx context.Context, up *op.Upload, fn func()) error {
				GinkgoHelper()
				before := w.state().data
				ran := false
				_, err := w.s.PutPart(ctx, up, 1, &whileReading{left: 13 * mib, at: 5 * mib, fn: func() {
					ran = true
					var written []string
					Eventually(func() []string {
						written = slices.DeleteFunc(w.state().data, func(oid string) bool { return slices.Contains(before, oid) })
						return written
					}).ShouldNot(BeEmpty())
					fn()
					Expect(w.state().data).To(ContainElements(written), "the part under way keeps its stripes")
				}}, op.PutParams{Attrs: attrsWithACL(initiator), Size: 13 * mib})
				Expect(ran).To(BeTrue())
				settle(w.s)
				return err
			}
			It("is not touched while it is under way, by an abort", func(ctx SpecContext) {
				empty := w.state()
				up := w.create(ctx)
				w.resend(ctx, up, 1, 13*mib, 9*mib, 1)
				Expect(sentDuring(ctx, up, func() {
					Expect(w.s.Abort(ctx, up)).To(Succeed())
					w.collect(ctx)
				})).To(MatchError(op.ErrNoSuchUpload))
				Expect(w.state()).To(Equal(empty), "an UploadPart whose upload is gone removes its own")
			})
			It("is not touched while it is under way, by a completion and by the abort that follows it", func(ctx SpecContext) {
				empty := w.state()
				up := w.create(ctx)
				part := w.resend(ctx, up, 1, 13*mib, 9*mib, 1)
				Expect(sentDuring(ctx, up, func() {
					w.dying(up, func() { Expect(w.complete(ctx, up, part)).To(Succeed()) })
					w.collect(ctx)
				})).To(Succeed(), "its upload stands, the completion having stopped")
				Expect(w.size(ctx, "k")).To(Equal(1))
				w.later(2 * time.Hour)
				Expect(w.s.Abort(ctx, up)).To(Succeed())
				w.collect(ctx)
				Expect(w.size(ctx, "k")).To(Equal(1))
				w.drop(ctx, "k")
				Expect(w.state()).To(Equal(empty))
			})
			It("leaves nothing when it is sent again, twice, while a completion removes the upload", func(ctx SpecContext) {
				empty := w.state()
				up := w.create(ctx)
				part := w.resend(ctx, up, 1, 13*mib, 5*mib)
				oid, raced := metaOID(w.rec, "k", up.ID), false
				w.c.BeforeWrite(extraPoolName, "", oid, func(*fakerados.Object) {
					if !raced && w.c.Object(testDataPool, "", w.rec.Info.Bucket.Marker+"_k") != nil {
						raced = true
						w.resend(ctx, up, 1, 13*mib, 1)
					}
				})
				Expect(w.complete(ctx, up, part)).To(Succeed())
				Expect(raced).To(BeTrue())
				Expect(w.c.Object(extraPoolName, "", oid)).To(BeNil())
				w.collect(ctx)
				Expect(w.size(ctx, "k")).To(Equal(5 * mib))
				w.drop(ctx, "k")
				Expect(w.state()).To(Equal(empty))
			})
			// What a radosgw's abort leaves that stopped once it had queued the
			// parts, by the stripes of part 1's last upload then.
			It("leaves nothing in more stripes than an earlier upload whose first ones are gone and whose end nothing tells", func(ctx SpecContext) {
				empty := w.state()
				up := w.create(ctx)
				w.resend(ctx, up, 1, 17*mib, 5*mib, 21*mib)
				prefixes := record(up, 1).PastPrefixes
				Expect(prefixes).To(HaveLen(2))
				for _, prefix := range prefixes {
					w.c.Remove(testDataPool, "", stripeOID(prefix, 1, 0))
					w.c.Remove(testDataPool, "", stripeOID(prefix, 1, 1))
				}
				Expect(w.s.Abort(ctx, up)).To(Succeed())
				w.collect(ctx)
				Expect(w.state()).To(Equal(empty))
			})

			for _, end := range []string{"an abort", "a bucket delete", "a completion", "the retry of a completion"} {
				It("ends its upload by "+end+" though a stat of an earlier upload fails, whose stripes past the last one's alone are left", func(ctx SpecContext) {
					up := w.create(ctx)
					parts := []op.CompletePart{w.resend(ctx, up, 1, 17*mib, 5*mib), w.resend(ctx, up, 2, 13*mib, 100)}
					failing := "k." + up.ID
					if end == "the retry of a completion" {
						w.dying(up, func() { Expect(w.complete(ctx, up, parts...)).To(Succeed()) })
						w.resend(ctx, up, 1, 17*mib)
						failing = record(up, 1).Manifest.Prefix
						w.resend(ctx, up, 1, 5*mib)
					}
					w.c.FailNextRead(testDataPool, "", stripeOID(failing, 1, 2), syscall.EIO)
					log := gbytes.NewBuffer()
					defer driver.CaptureLog(log)()
					switch end {
					case "an abort":
						Expect(w.s.Abort(ctx, up)).To(Succeed())
					case "a bucket delete":
						Expect(w.send(ctx, http.MethodDelete, "/plain", "").Code).To(Equal(http.StatusNoContent))
					default:
						Expect(w.complete(ctx, up, parts...)).To(Succeed())
					}
					Expect(log).To(gbytes.Say("gave up looking for the stripes of parts sent again"))
					Expect(w.c.Object(extraPoolName, "", metaOID(w.rec, "k", up.ID))).To(BeNil(), "a radosgw's abort of it would take the object's parts")
					w.collect(ctx)
					if strings.HasSuffix(end, "completion") {
						Expect(w.size(ctx, "k")).To(Equal(5*mib + 100))
						w.drop(ctx, "k")
					}
					Expect(w.state().data).To(ConsistOf(stripeOID(failing, 1, 2), stripeOID(failing, 1, 3), stripeOID(failing, 1, 4)))
				})
			}
			// The object names part 1's second upload, and part 2 under the
			// prefix of part 1's first.
			DescribeTable("costs the object nothing when the record of its last upload holds a manifest no gateway writes,",
				func(ctx SpecContext, last int, edit func(m *meta.Manifest, named meta.Manifest)) {
					up := w.create(ctx)
					parts := []op.CompletePart{w.resend(ctx, up, 1, 5*mib, 5*mib), w.resend(ctx, up, 2, 100)}
					named := record(up, 1).Manifest
					w.dying(up, func() { Expect(w.complete(ctx, up, parts...)).To(Succeed()) })
					w.resend(ctx, up, 1, last)
					info := record(up, 1)
					edit(&info.Manifest, named)
					w.c.Object(extraPoolName, "", metaOID(w.rec, "k", up.ID)).Omap["part.00000001"] = encode(info)
					w.later(2 * time.Hour)
					Expect(w.s.Abort(ctx, up)).To(Succeed())
					w.collect(ctx)
					Expect(w.size(ctx, "k")).To(Equal(5*mib + 100))
				},
				Entry("whose stripes run into the next part's", 1, func(m *meta.Manifest, _ meta.Manifest) {
					m.Rules = map[uint64]meta.ManifestRule{0: {StartPartNum: 1, PartSize: 4 * mib, StripeMaxSize: 4 * mib}}
				}),
				Entry("of explicit pieces, the object's", 5*mib, func(m *meta.Manifest, named meta.Manifest) {
					stripes, err := named.Stripes()
					Expect(err).NotTo(HaveOccurred())
					m.ExplicitObjs, m.Rules, m.Objs, m.Prefix = true, nil, map[uint64]meta.ManifestPart{}, named.Prefix
					for i := range stripes {
						m.Objs[uint64(i)*4*mib] = meta.ManifestPart{Loc: stripes[i].Obj, Size: 1} //nolint:gosec // a spec's index
					}
				}),
			)
			It("costs the object nothing when its own manifest cannot be walked", func(ctx SpecContext) {
				up := w.create(ctx)
				parts := []op.CompletePart{w.resend(ctx, up, 1, 5*mib, 5*mib), w.resend(ctx, up, 2, 100)}
				w.dying(up, func() { Expect(w.complete(ctx, up, parts...)).To(Succeed()) })
				named, err := w.s.StatObject(ctx, w.rec, meta.ObjKey{Name: "k"})
				Expect(err).NotTo(HaveOccurred())
				stripes, err := named.Manifest.Stripes()
				Expect(err).NotTo(HaveOccurred())
				m := *named.Manifest
				m.Rules = maps.Clone(m.Rules)
				r := m.Rules[0]
				r.StripeMaxSize = 0
				m.Rules[0] = r
				Expect(m.Stripes()).Error().To(HaveOccurred())
				w.c.Object(testDataPool, "", w.rec.Info.Bucket.Marker+"_k").Xattrs[meta.AttrManifest] = encode(m)
				w.later(2 * time.Hour)
				Expect(w.s.Abort(ctx, up)).To(Succeed())
				w.collect(ctx)
				for i := range stripes {
					Expect(w.state().data).To(ContainElement(stripes[i].OID()))
				}
			})

			// cost is the RADOS ops, reads and writes, of a request the store
			// it is given serves.
			cost := func(ctx context.Context, fn func(*driver.Store) error) [2]int {
				GinkgoHelper()
				var reads, writes atomic.Int64
				ac := &aroundCluster{Cluster: w.c}
				s, err := driver.Open(ctx, ac, conf(nil), driver.Options{Release: &rel})
				Expect(err).NotTo(HaveOccurred())
				DeferCleanup(s.Close)
				driver.SetClock(s, w.clock.Now)
				ac.setBeforeRead(func(*radosclient.ReadOp) { reads.Add(1) })
				ac.set(func(_ *radosclient.WriteOp, send sendFunc) (uint64, error) {
					writes.Add(1)
					return send()
				})
				Expect(fn(s)).To(Succeed())
				settle(s)
				return [2]int{int(reads.Load()), int(writes.Load())}
			}
			// landing runs fn on a gateway of its own while part 2 is sent
			// again, in a byte, before each of the first races writes to up's
			// meta object after the lock, and returns the reads fn cost.
			landing := func(ctx context.Context, up *op.Upload, races int, fn func(*driver.Store) error) int {
				GinkgoHelper()
				oid, sending, writes, sent := metaOID(w.rec, "k", up.ID), false, 0, 0
				w.c.BeforeWrite(extraPoolName, "", oid, func(*fakerados.Object) {
					if sending {
						return
					}
					if writes++; writes > 1 && sent < races {
						sent, sending = sent+1, true
						w.resend(ctx, up, 2, 1)
						sending = false
					}
				})
				defer w.c.BeforeWrite(extraPoolName, "", oid, nil)
				reads := cost(ctx, fn)[0]
				Expect(sent).To(Equal(races), "the rounds a part landed in")
				Expect(w.c.Object(extraPoolName, "", oid)).To(BeNil())
				return reads
			}
			// Each round reads the meta object and its parts, and a part that
			// landed adds an earlier upload, but for the first.
			It("costs an abort its search once, whatever parts land in its rounds", func(ctx SpecContext) {
				for races, reads := range map[int]int{0: 2 + 2*50, 1: 2*2 + 2*50, 14: 15*2 + 2*50 + 2*13} {
					w = newPartWorld(ctx, rel, nil)
					up := w.create(ctx)
					w.resend(ctx, up, 1, slices.Repeat([]int{1}, 51)...)
					Expect(landing(ctx, up, races, func(s *driver.Store) error { return s.Abort(ctx, up) })).To(Equal(reads), "%d rounds with a part", races)
					w.collect(ctx)
					Expect(w.state().data).To(BeEmpty())
				}
			})
			It("costs the retry of a completion its search once, whatever parts land in its rounds", func(ctx SpecContext) {
				var reads [2]int
				for i, sent := range []int{2, 51} {
					w = newPartWorld(ctx, rel, nil)
					up := w.create(ctx)
					part := w.resend(ctx, up, 1, slices.Repeat([]int{1}, sent)...)
					w.dying(up, func() { Expect(w.complete(ctx, up, part)).To(Succeed()) })
					reads[i] = landing(ctx, up, 14, func(s *driver.Store) error {
						_, err := s.Complete(ctx, up, []op.CompletePart{part})
						return err
					})
					w.collect(ctx)
					Expect(w.size(ctx, "k")).To(Equal(1))
				}
				Expect(reads[1]-reads[0]).To(Equal(2*49), "two stats for each earlier upload more, in 15 rounds")
			})

			// slow is a gateway whose lock's term is 8 seconds and whose every
			// read takes 10 ms of it.
			slow := func(ctx context.Context) *driver.Store {
				GinkgoHelper()
				ac := &aroundCluster{Cluster: w.c}
				s, err := driver.Open(ctx, ac, conf(map[string]string{"rgw_mp_lock_max_time": "8"}), driver.Options{Release: &rel})
				Expect(err).NotTo(HaveOccurred())
				DeferCleanup(s.Close)
				driver.SetClock(s, w.clock.Now)
				ac.setBeforeRead(func(*radosclient.ReadOp) { w.clock.Advance(10 * time.Millisecond) })
				return s
			}
			It("is aborted within the lock's term however many earlier uploads it has, those not looked for retired by the last one's stripes", func(ctx SpecContext) {
				empty := w.state()
				up := w.create(ctx)
				w.resend(ctx, up, 1, slices.Repeat([]int{1}, 301)...)
				Expect(slow(ctx).Abort(ctx, up)).To(Succeed())
				w.collect(ctx)
				Expect(w.state()).To(Equal(empty))

				up = w.create(ctx)
				w.resend(ctx, up, 1, append(slices.Repeat([]int{4*mib + 1}, 200), 1)...)
				log := gbytes.NewBuffer()
				defer driver.CaptureLog(log)()
				Expect(slow(ctx).Abort(ctx, up)).To(Succeed())
				w.collect(ctx)
				Expect(len(w.state().data)).To(And(BeNumerically(">", 0), BeNumerically("<", 200)), "the second stripes of those not looked for")
				Expect(log).To(gbytes.Say("gave up looking for the stripes of parts sent again"))
			})
			It("is freed while a completion's lock holds though its head write took most of the term, however many earlier uploads it has", func(ctx SpecContext) {
				up := w.create(ctx)
				part := w.resend(ctx, up, 1, slices.Repeat([]int{1}, 101)...)
				written := false
				w.c.BeforeWrite(testDataPool, "", w.rec.Info.Bucket.Marker+"_k", func(*fakerados.Object) {
					if !written {
						written = true
						w.clock.Advance(5500 * time.Millisecond)
					}
				})
				s := slow(ctx)
				Expect(s.Complete(ctx, up, []op.CompletePart{part})).Error().NotTo(HaveOccurred())
				settle(s)
				w.collect(ctx)
				Expect(w.state().data).To(HaveLen(2), "the head and the part")
			})
			It("is deleted with its bucket within the lock's term however many earlier uploads it has", func(ctx SpecContext) {
				up := w.create(ctx)
				w.resend(ctx, up, 1, slices.Repeat([]int{1}, 301)...)
				Expect(slow(ctx).DeleteBucket(ctx, w.rec)).To(Succeed())
				w.collect(ctx)
				Expect(w.state().data).To(BeEmpty())
			})
			It("is aborted though no stat is ever answered", func(ctx SpecContext) {
				up := w.create(ctx)
				w.resend(ctx, up, 1, 9*mib, 1)
				ac := &aroundCluster{Cluster: w.c}
				s, err := driver.Open(ctx, ac, conf(map[string]string{"rgw_mp_lock_max_time": "1"}), driver.Options{Release: &rel})
				Expect(err).NotTo(HaveOccurred())
				DeferCleanup(s.Close)
				driver.SetClock(s, w.clock.Now)
				ac.setReadCtx(func(ctx context.Context, op *radosclient.ReadOp) error {
					if _, ok := op.Steps()[0].(*radosclient.StatStep); !ok || len(op.Steps()) > 1 {
						return nil
					}
					<-ctx.Done()
					return ctx.Err()
				})
				Expect(s.Abort(ctx, up)).To(Succeed())
				settle(s)
				w.collect(ctx)
				Expect(w.state().data).To(ConsistOf(stripeOID("k."+up.ID, 1, 1), stripeOID("k."+up.ID, 1, 2)))
			}, SpecTimeout(time.Minute))

			ofAPart := func(oid string) bool {
				return !strings.HasSuffix(oid, ".meta") && (strings.Contains(oid, "__multipart_") || strings.Contains(oid, "__shadow_"))
			}
			// lapsing completes, on a gateway of its own whose lock has a term of 8
			// seconds, or none, an upload of a versioned bucket whose part 1 was sent four
			// times, and sends part 2 again once that completion begins to clean
			// up. wait is how long op n of the cleanup takes, the head write being
			// op 0, and refused has the GC take nothing of it. As soon as the lock lapsed a radosgw,
			// played by an rgw-go that finds neither the record nor that the lock
			// was ever held, completes the upload again, with the new part 2.
			//
			// late is how many ops that free an object of the upload the first
			// completion sent after the lapse without having removed the upload
			// itself, and ops how many its cleanup has.
			lapsing := func(ctx context.Context, begun, term string, refused bool, wait func(n int) time.Duration) (late, ops int, radosgw bool) {
				GinkgoHelper()
				w = newPartWorld(ctx, rel, nil)
				w.rec.Info.Flags |= meta.BucketVersioned
				Expect(w.s.PutBucketInfo(ctx, w.rec)).To(Succeed())
				up := w.create(ctx)
				one, two := w.resend(ctx, up, 1, 1*mib, 1*mib, 1*mib, 5*mib), w.resend(ctx, up, 2, 9000)
				first, second := *up, *up
				first.Key.Instance, second.Key.Instance = "v1", "v2"
				if begun != "" {
					w.dying(up, func() { Expect(w.complete(ctx, &first, one, two)).To(Succeed()) })
					if begun == "by a radosgw" {
						w.dropRecord(up)
					}
				}
				ac := &aroundCluster{Cluster: w.c}
				s, err := driver.Open(ctx, ac, conf(map[string]string{"rgw_mp_lock_max_time": term, "rgw_multi_obj_del_max_aio": "1"}), driver.Options{Release: &rel})
				Expect(err).NotTo(HaveOccurred())
				DeferCleanup(s.Close)
				driver.SetClock(s, w.clock.Now)

				var (
					mu      sync.Mutex
					head    = w.rec.Info.Bucket.Marker + "__:v1_k"
					locked  = w.clock.Now()
					cleanup bool
					removed bool
					again   op.CompletePart
				)
				lapsed := func() bool {
					return term != "0" && w.clock.Now().Sub(locked) >= 8*time.Second
				}
				before := func(cleans, frees bool) {
					mu.Lock()
					defer mu.Unlock()
					if cleans && !cleanup && w.c.Object(testDataPool, "", head) != nil {
						cleanup = true
						again = w.resend(ctx, up, 2, 9000)
					}
					if !cleanup {
						return
					}
					if frees && !removed && lapsed() {
						late++
					}
					ops++
					w.clock.Advance(wait(ops))
					if metaObj := w.c.Object(extraPoolName, "", metaOID(w.rec, "k", up.ID)); metaObj != nil && !radosgw && lapsed() {
						radosgw = true
						w.dropRecord(up)
						delete(metaObj.Xattrs, "lock.RGWCompleteMultipart")
						Expect(w.complete(ctx, &second, one, again)).To(Succeed())
					}
				}
				ac.setReadOID(func(oid string) error {
					before(ofAPart(oid), false)
					return nil
				})
				ac.set(func(op *radosclient.WriteOp, send sendFunc) (uint64, error) {
					queues, removes := callsMethod(op.Steps(), "rgw_gc_queue_enqueue"), callsMethod(op.Steps(), "obj_remove")
					frees := queues || callsMethod(op.Steps(), "put")
					before(frees || removes, frees)
					if queues && refused {
						return 0, &radosclient.Error{Errno: int32(syscall.ENOSPC), Op: "an enqueue on a full queue"}
					}
					ver, serr := send()
					mu.Lock()
					defer mu.Unlock()
					removed = removed || removes && serr == nil
					return ver, serr
				})
				written := false
				w.c.BeforeWrite(testDataPool, "", head, func(*fakerados.Object) {
					if begun == "" && !written {
						written = true
						w.clock.Advance(wait(0))
					}
				})
				_, err = s.Complete(ctx, &first, []op.CompletePart{one, two})
				settle(s)
				Expect(cleanup).To(BeTrue())
				w.collect(ctx)
				if !radosgw {
					Expect(err).NotTo(HaveOccurred())
				} else {
					rec := w.send(ctx, http.MethodGet, "/plain/k?versionId=v2", "")
					Expect(rec.Code).To(Equal(http.StatusOK))
					Expect(rec.Body.Len()).To(Equal(5*mib+9000), "what a radosgw completed and answered 200 for")
				}
				return late, ops, radosgw
			}
			const whole = 2 + 2 + 1 // the version's head and the key's own, part 1's two stripes and part 2
			for _, begun := range []string{"", "by an rgw-go", "by a radosgw"} {
				what := "a completion"
				if begun != "" {
					what = "one that finishes a completion begun " + begun
				}
				for _, head := range []time.Duration{0, 5 * time.Second, 6500 * time.Millisecond} {
					if begun != "" && head > 0 {
						continue // it writes no head
					}
					for _, each := range []time.Duration{0, 700 * time.Millisecond} {
						It(fmt.Sprintf("costs nothing that another gateway completes once the lock of %s lapsed, its head write taking %v and each op after it %v", what, head, each), func(ctx SpecContext) {
							late, _, radosgw := lapsing(ctx, begun, "8", false, func(n int) time.Duration {
								if n == 0 {
									return head
								}
								return each
							})
							if each == 0 {
								Expect(radosgw).To(BeFalse())
								Expect(w.state().data).To(HaveLen(whole), "all freed, as the lock was held")
							}
							Expect(late).To(BeZero())
						})
					}
				}
				for _, refused := range []bool{false, true} {
					It(fmt.Sprintf("costs nothing that another gateway completes when the lock of %s lapses at whatever op of its cleanup, the GC refusing it %t", what, refused), func(ctx SpecContext) {
						came := 0
						for k, ops := 1, 1; k <= ops; k++ {
							var (
								late    int
								radosgw bool
							)
							late, ops, radosgw = lapsing(ctx, begun, "8", refused, func(n int) time.Duration {
								if n != k {
									return 0
								}
								return 9 * time.Second
							})
							if radosgw {
								came++
							}
							Expect(late).To(BeZero(), "op %d", k)
						}
						Expect(came).To(BeNumerically(">=", 3), "the ops it lapsed at with the upload standing")
					})
				}
			}
			// named is the uploads of parts, as "part prefix", that lines of msg in
			// logs name with the bucket and the key, and how many they count.
			named := func(logs *gbytes.Buffer, msg string) (uploads []string, count int) {
				GinkgoHelper()
				for line := range bytes.Lines(logs.Contents()) {
					if !bytes.Contains(line, []byte(msg)) {
						continue
					}
					var l struct {
						Bucket, Key, Upload string
						Count               int
						Parts               []struct {
							Part   int
							Prefix string
						}
					}
					Expect(json.Unmarshal(line, &l)).To(Succeed())
					Expect([]string{l.Bucket, l.Key}).To(Equal([]string{w.rec.Info.Bucket.Name, "k"}))
					Expect(l.Upload).NotTo(BeEmpty())
					for _, p := range l.Parts {
						uploads = append(uploads, fmt.Sprintf("%d %s", p.Part, p.Prefix))
					}
					count += l.Count
				}
				return uploads, count
			}
			captured := func() *gbytes.Buffer {
				logs := gbytes.NewBuffer()
				DeferCleanup(driver.CaptureDebugLog(io.MultiWriter(logs, GinkgoWriter)))
				return logs
			}
			// racing completes the upload of parts 1 and 2 on a gateway of its own and
			// sends part 2 again before the first removal of the upload, by which it
			// returns that part's prefix. at has the second removal sent.
			racing := func(ctx context.Context, at func(send sendFunc) (uint64, error)) (prefix string, err error) {
				GinkgoHelper()
				up := w.create(ctx)
				parts := []op.CompletePart{w.resend(ctx, up, 1, 5*mib), w.resend(ctx, up, 2, 100)}
				ac := &aroundCluster{Cluster: w.c}
				s, err := driver.Open(ctx, ac, conf(nil), driver.Options{Release: &rel})
				Expect(err).NotTo(HaveOccurred())
				DeferCleanup(s.Close)
				driver.SetClock(s, w.clock.Now)
				removals := 0
				ac.set(func(op *radosclient.WriteOp, send sendFunc) (uint64, error) {
					if !callsMethod(op.Steps(), "obj_remove") {
						return send()
					}
					switch removals++; removals {
					case 1:
						w.resend(ctx, up, 2, 100)
						prefix = record(up, 2).Manifest.Prefix
					case 2:
						return at(send)
					}
					return send()
				})
				_, err = s.Complete(ctx, up, parts)
				settle(s)
				Expect(w.c.Object(extraPoolName, "", metaOID(w.rec, "k", up.ID))).To(BeNil(), "a radosgw's abort of it would take the object's parts")
				w.collect(ctx)
				Expect(w.size(ctx, "k")).To(Equal(5*mib + 100))
				return prefix, err
			}
			It("is left stored by a completion whose lock lapsed before it removed the upload, which it removes all the same", func(ctx SpecContext) {
				logs := captured()
				prefix, err := racing(ctx, func(send sendFunc) (uint64, error) {
					w.clock.Advance(time.Hour)
					return send()
				})
				Expect(err).NotTo(HaveOccurred())
				Expect(w.state().data).To(HaveLen(1+2+1+1), "the head, both parts, and the one sent since, which another completion may name")
				Expect(w.state().index).To(Equal([]string{"k"}), "an entry of the part would keep the bucket from its delete")
				uploads, count := named(logs, "the parts sent since are leaked")
				Expect(uploads).To(Equal([]string{"2 " + prefix}))
				Expect(count).To(Equal(1))
			})
			It("is left stored by a completion that gets no answer to the removal of its upload, which may stand", func(ctx SpecContext) {
				logs := captured()
				prefix, err := racing(ctx, func(send sendFunc) (uint64, error) {
					_, _ = send() //nolint:errcheck // the answer is lost
					return 0, &radosclient.Error{Errno: int32(syscall.ETIMEDOUT), Op: "a removal whose answer was lost"}
				})
				Expect(err).NotTo(HaveOccurred(), "the object is written")
				Expect(w.state().data).To(HaveLen(1 + 2 + 1 + 1))
				uploads, _ := named(logs, "if it was removed, the parts sent since are leaked")
				Expect(uploads).To(Equal([]string{"2 " + prefix}))
			})
			for _, refused := range []bool{false, true} {
				It(fmt.Sprintf("is named in the log when a completion has no time to free it, but what it freed is not, the GC refusing it %t", refused), func(ctx SpecContext) {
					logs := captured()
					up := w.create(ctx)
					w.resend(ctx, up, 1, slices.Repeat([]int{1}, 30)...)
					part := w.resend(ctx, up, 1, 13*mib) // four stripes, where each before has one
					past := record(up, 1).PastPrefixes
					ac := &aroundCluster{Cluster: w.c}
					s, err := driver.Open(ctx, ac, conf(map[string]string{"rgw_max_chunk_size": "1024", "rgw_multi_obj_del_max_aio": "1"}), driver.Options{Release: &rel})
					Expect(err).NotTo(HaveOccurred())
					DeferCleanup(s.Close)
					driver.SetClock(s, w.clock.Now)
					entries, deletes := 0, 0
					ac.set(func(op *radosclient.WriteOp, send sendFunc) (uint64, error) {
						switch {
						case callsMethod(op.Steps(), "rgw_gc_queue_enqueue"):
							if refused {
								return 0, &radosclient.Error{Errno: int32(syscall.ENOSPC), Op: "an enqueue on a full queue"}
							}
							entries++
						case callsMethod(op.Steps(), "put"):
							deletes++
						default:
							return send()
						}
						if entries == 3 || deletes == 8 {
							w.clock.Advance(590 * time.Second)
						}
						return send()
					})
					Expect(s.Complete(ctx, up, []op.CompletePart{part})).Error().NotTo(HaveOccurred())
					settle(s)
					freed := len(chainOIDs(allGCEntries(w.c)))
					if refused {
						freed = 30 - (len(w.state().data) - 1 - 4) // the head and the part
						Expect(freed).To(Equal(7), "a refused entry's last object is deleted twice")
					}
					Expect(freed).To(BeNumerically(">", 3))
					uploads, count := named(logs, "what it had yet to free is leaked")
					Expect(count).To(Equal(30 - freed))
					Expect(uploads).To(HaveLen(10), "a line holds no more")
					for i, name := range uploads {
						Expect(name).To(Equal("1 " + past[freed+i]))
					}
				})
			}
			It("is named in the log when it is empty and a completion has no time to free its head", func(ctx SpecContext) {
				logs := captured()
				up := w.create(ctx)
				parts := []op.CompletePart{w.resend(ctx, up, 1, 5*mib), w.resend(ctx, up, 2, 0)}
				written := false
				w.c.BeforeWrite(testDataPool, "", w.rec.Info.Bucket.Marker+"_k", func(*fakerados.Object) {
					if !written {
						written = true
						w.clock.Advance(590 * time.Second)
					}
				})
				Expect(w.complete(ctx, up, parts...)).To(Succeed())
				w.collect(ctx)
				Expect(w.state().data).To(ContainElement(stripeOID("k."+up.ID, 2, 0)))
				uploads, count := named(logs, "what it had yet to free is leaked")
				Expect(uploads).To(Equal([]string{"2 k." + up.ID}))
				Expect(count).To(Equal(1))
			})
			for _, end := range []string{"the retry of a completion", "an abort"} {
				It("is left stored, and named in the log, by "+end+" that gets no answer to the removal of its upload", func(ctx SpecContext) {
					up := w.create(ctx)
					parts := []op.CompletePart{w.resend(ctx, up, 1, 5*mib), w.resend(ctx, up, 2, 100)}
					if end != "an abort" {
						w.dying(up, func() { Expect(w.complete(ctx, up, parts...)).To(Succeed()) })
					}
					w.resend(ctx, up, 2, 100)
					want := []string{"2 " + record(up, 2).Manifest.Prefix}
					if end == "an abort" {
						want = append(want, "1 k."+up.ID, "2 k."+up.ID)
					}
					ac := &aroundCluster{Cluster: w.c}
					s, err := driver.Open(ctx, ac, conf(nil), driver.Options{Release: &rel})
					Expect(err).NotTo(HaveOccurred())
					DeferCleanup(s.Close)
					driver.SetClock(s, w.clock.Now)
					ac.set(func(op *radosclient.WriteOp, send sendFunc) (uint64, error) {
						ver, err := send()
						if callsMethod(op.Steps(), "obj_remove") {
							return 0, &radosclient.Error{Errno: int32(syscall.ETIMEDOUT), Op: "a removal whose answer was lost"}
						}
						return ver, err
					})
					logs := captured()
					before := w.state().data
					if end == "an abort" {
						Expect(s.Abort(ctx, up)).To(MatchError(op.ErrRequestTimedOut))
					} else {
						Expect(s.Complete(ctx, up, parts)).Error().NotTo(HaveOccurred())
					}
					settle(s)
					Expect(w.c.Object(extraPoolName, "", metaOID(w.rec, "k", up.ID))).To(BeNil())
					w.collect(ctx)
					Expect(w.state().data).To(Equal(before))
					uploads, count := named(logs, "if it took effect, they are leaked")
					Expect(uploads).To(ConsistOf(want))
					Expect(count).To(Equal(len(want)))
				})
			}
			// The first completion's head write outlasts its lock. Part 2 is sent again
			// meanwhile, and a radosgw completes the upload with it, answers 200, fails to
			// remove the upload, which it only logs, and gives the lock back.
			It("costs nothing that another gateway completed before a completion took its lapsed lock again", func(ctx SpecContext) {
				logs := captured()
				w = newPartWorld(ctx, rel, nil)
				w.rec.Info.Flags |= meta.BucketVersioned
				Expect(w.s.PutBucketInfo(ctx, w.rec)).To(Succeed())
				up := w.create(ctx)
				one, two := w.resend(ctx, up, 1, 5*mib), w.resend(ctx, up, 2, 9000)
				first, second := *up, *up
				first.Key.Instance, second.Key.Instance = "v1", "v2"
				s, err := driver.Open(ctx, w.c, conf(map[string]string{"rgw_mp_lock_max_time": "8"}), driver.Options{Release: &rel})
				Expect(err).NotTo(HaveOccurred())
				DeferCleanup(s.Close)
				driver.SetClock(s, w.clock.Now)
				s.SetHoldWaitForTest(time.Microsecond)
				marker, oid := w.rec.Info.Bucket.Marker, metaOID(w.rec, "k", up.ID)
				var came, completing, failed bool
				var prefix string
				w.c.BeforeWrite(extraPoolName, "", oid, func(*fakerados.Object) {
					if completing && !failed && w.c.Object(testDataPool, "", marker+"__:v2_k") != nil {
						failed = true
						w.c.FailNextWrite(extraPoolName, "", oid, syscall.EIO)
					}
				})
				w.c.BeforeWrite(testDataPool, "", marker+"__:v1_k", func(*fakerados.Object) {
					if came {
						return
					}
					came = true
					again := w.resend(ctx, up, 2, 9000)
					prefix = record(up, 2).Manifest.Prefix
					w.clock.Advance(9 * time.Second)
					attrs := maps.Clone(w.c.Object(extraPoolName, "", oid).Xattrs)
					w.dropRecord(up)
					delete(w.c.Object(extraPoolName, "", oid).Xattrs, "lock.RGWCompleteMultipart")
					completing = true
					Expect(w.complete(ctx, &second, one, again)).To(Succeed())
					completing = false
					for _, name := range []string{"user.rgw.mp_completion_tag", "user.rgw.mp_completion_instance"} {
						w.c.Object(extraPoolName, "", oid).Xattrs[name] = attrs[name] // which a radosgw leaves as it is
					}
				})
				Expect(s.Complete(ctx, &first, []op.CompletePart{one, two})).Error().NotTo(HaveOccurred())
				settle(s)
				Expect(failed).To(BeTrue())
				Expect(w.c.Object(extraPoolName, "", oid)).To(BeNil())
				w.collect(ctx)
				get := w.send(ctx, http.MethodGet, "/plain/k?versionId=v2", "")
				Expect(get.Code).To(Equal(http.StatusOK))
				Expect(get.Body.Len()).To(Equal(5*mib+9000), "what a radosgw completed and answered 200 for")
				uploads, _ := named(logs, "the parts sent since are leaked")
				Expect(uploads).To(Equal([]string{"2 " + prefix}))
			})
			// The first completion's lock lapses before its first removal. A radosgw takes
			// it, reads part 2's second upload and writes its head. Part 2 is then sent a
			// third time, so that the first completion finds the second one in the part's
			// history.
			It("costs nothing that another gateway is completing, sent again since", func(ctx SpecContext) {
				w = newPartWorld(ctx, rel, nil)
				w.rec.Info.Flags |= meta.BucketVersioned
				Expect(w.s.PutBucketInfo(ctx, w.rec)).To(Succeed())
				up := w.create(ctx)
				one, two := w.resend(ctx, up, 1, 5*mib), w.resend(ctx, up, 2, 9000)
				first, second := *up, *up
				first.Key.Instance, second.Key.Instance = "v1", "v2"
				gateway := func(on func(op *radosclient.WriteOp, send sendFunc) (uint64, error)) *driver.Store {
					ac := &aroundCluster{Cluster: w.c}
					s, err := driver.Open(ctx, ac, conf(map[string]string{"rgw_mp_lock_max_time": "8"}), driver.Options{Release: &rel})
					Expect(err).NotTo(HaveOccurred())
					DeferCleanup(s.Close)
					driver.SetClock(s, w.clock.Now)
					ac.set(func(op *radosclient.WriteOp, send sendFunc) (uint64, error) {
						if !callsMethod(op.Steps(), "obj_remove") {
							return send()
						}
						return on(op, send)
					})
					return s
				}
				written, goOn, done := make(chan struct{}), make(chan struct{}), make(chan error, 1)
				var stopped atomic.Bool
				radosgw := gateway(func(_ *radosclient.WriteOp, send sendFunc) (uint64, error) {
					if stopped.CompareAndSwap(false, true) {
						close(written)
						<-goOn
					}
					return send()
				})
				removals := 0
				s := gateway(func(_ *radosclient.WriteOp, send sendFunc) (uint64, error) {
					if removals++; removals == 1 {
						again := w.resend(ctx, up, 2, 9000)
						w.clock.Advance(9 * time.Second)
						w.dropRecord(up)
						delete(w.c.Object(extraPoolName, "", metaOID(w.rec, "k", up.ID)).Xattrs, "lock.RGWCompleteMultipart")
						go func() {
							_, err := radosgw.Complete(ctx, &second, []op.CompletePart{one, again})
							done <- err
						}()
						Eventually(ctx, written).Should(BeClosed())
						w.resend(ctx, up, 2, 9000)
					}
					return send()
				})
				_, err := s.Complete(ctx, &first, []op.CompletePart{one, two})
				close(goOn)
				Expect(err).NotTo(HaveOccurred())
				Expect(<-done).To(Succeed())
				settle(s)
				settle(radosgw)
				w.collect(ctx)
				get := w.send(ctx, http.MethodGet, "/plain/k?versionId=v2", "")
				Expect(get.Code).To(Equal(http.StatusOK))
				Expect(get.Body.Len()).To(Equal(5*mib + 9000))
			})
			It("is freed however long a completion takes when its lock has no term", func(ctx SpecContext) {
				_, _, radosgw := lapsing(ctx, "", "0", false, func(int) time.Duration { return time.Second })
				Expect(radosgw).To(BeFalse())
				Expect(w.state().data).To(HaveLen(whole))
			})

			// 500 uploads of a byte before one of 1280 stripes, as 5 GiB has, are
			// 640,000 stripes by the count of the last, which a request that has
			// no time to look for them queues.
			for _, end := range []string{"a completion", "the retry of a completion", "an abort"} {
				It("takes no memory for its stripes when "+end+" queues them by the last one's, whatever a client sent", func(ctx SpecContext) {
					w = newPartWorld(ctx, rel, map[string]string{"rgw_max_chunk_size": "4096", "rgw_obj_stripe_size": "4096"})
					up := w.create(ctx)
					sent := append(slices.Repeat([]int{1}, 500), 5*mib)
					part := w.resend(ctx, up, 1, sent...)
					if end == "the retry of a completion" {
						w.dying(up, func() { Expect(w.complete(ctx, up, part)).To(Succeed()) })
						w.resend(ctx, up, 1, sent...)
					}
					ac := &aroundCluster{Cluster: w.c}
					s, err := driver.Open(ctx, ac, conf(nil), driver.Options{Release: &rel})
					Expect(err).NotTo(HaveOccurred())
					DeferCleanup(s.Close)
					driver.SetClock(s, w.clock.Now)
					ac.setReadOID(func(oid string) error {
						if ofAPart(oid) {
							w.clock.Advance(time.Minute)
						}
						return nil
					})
					live := func() uint64 {
						runtime.GC()
						var m runtime.MemStats
						runtime.ReadMemStats(&m)
						return m.HeapAlloc
					}
					var most uint64
					queued, start := 0, live()
					ac.set(func(op *radosclient.WriteOp, send sendFunc) (uint64, error) {
						if !callsMethod(op.Steps(), "rgw_gc_queue_enqueue") {
							return send()
						}
						queued++
						most = max(most, live())
						return 0, nil
					})
					if end == "an abort" {
						Expect(s.Abort(ctx, up)).To(Succeed())
					} else {
						_, err := s.Complete(ctx, up, []op.CompletePart{part})
						Expect(err).NotTo(HaveOccurred())
					}
					settle(s)
					Expect(queued).To(BeNumerically(">=", 20), "the entries the stripes were queued in")
					Expect(most-min(most, start)).To(BeNumerically("<", 32*mib), "an entry holds about 4 MiB")
				})
			}

			DescribeTable("costs a completion and an abort, over those of a part sent once,",
				func(ctx SpecContext, stats int, sizes []int) {
					once := sizes[len(sizes)-1]
					for name, end := range map[string]func(*driver.Store, *op.Upload, op.CompletePart) error{
						"complete": func(s *driver.Store, up *op.Upload, part op.CompletePart) error {
							_, err := s.Complete(ctx, up, []op.CompletePart{part})
							return err
						},
						"abort": func(s *driver.Store, up *op.Upload, _ op.CompletePart) error { return s.Abort(ctx, up) },
					} {
						var costs [2][2]int
						for i, sent := range [][]int{{once}, sizes} {
							w = newPartWorld(ctx, rel, nil)
							up := w.create(ctx)
							part := w.resend(ctx, up, 1, sent...)
							costs[i] = cost(ctx, func(s *driver.Store) error { return end(s, up, part) })
						}
						Expect(costs[1][0]-costs[0][0]).To(Equal(stats), "%s's reads", name)
						queues := 0
						if name == "complete" && once > 0 {
							queues = 1 // an abort, and a completion of an empty part, queue a chain anyway
						}
						Expect(costs[1][1]-costs[0][1]).To(Equal(queues), "%s's writes", name)
					}
				},
				Entry("two stats for an upload of as many stripes", 2, []int{5 * mib, 5 * mib}),
				Entry("two for one of one stripe", 2, []int{1, 1}),
				Entry("two for each", 2*20, slices.Repeat([]int{1}, 21)),
				Entry("three for one of one stripe when the last has more", 3, []int{1, 13 * mib}),
				Entry("six for one of four stripes when the last has one", 6, []int{13 * mib, 1}),
				Entry("and by its logarithm for more", 10, []int{63 * mib, 1}),
			)
			It("costs a completion 5 reads and 8 writes, and an abort 2 and 6, when it was sent once", func(ctx SpecContext) {
				up := w.create(ctx)
				part := w.resend(ctx, up, 1, 13*mib)
				Expect(cost(ctx, func(s *driver.Store) error {
					_, err := s.Complete(ctx, up, []op.CompletePart{part})
					return err
				})).To(Equal([2]int{5, 8}), "as without a search")
				up = w.create(ctx)
				w.resend(ctx, up, 1, 13*mib)
				Expect(cost(ctx, func(s *driver.Store) error { return s.Abort(ctx, up) })).To(Equal([2]int{2, 6}))
			})
			It("costs 22 stats for an upload of 5 GiB before one of a byte", func(ctx SpecContext) {
				var costs [2][2]int
				for i, sent := range [][]int{{1}, {1, 1}} {
					w = newPartWorld(ctx, rel, nil)
					up := w.create(ctx)
					w.resend(ctx, up, 1, sent...)
					if len(sent) > 1 {
						for n := 1; n < 1280; n++ {
							w.c.Put(testDataPool, "", stripeOID("k."+up.ID, 1, n), nil)
						}
					}
					costs[i] = cost(ctx, func(s *driver.Store) error { return s.Abort(ctx, up) })
					w.collect(ctx)
					Expect(w.state().data).To(BeEmpty())
				}
				Expect(costs[1][0] - costs[0][0]).To(Equal(22))
			})
			It("queues what is stored and no more, however often it was sent", func(ctx SpecContext) {
				up := w.create(ctx)
				w.resend(ctx, up, 1, slices.Repeat([]int{1}, 300)...)
				part := w.resend(ctx, up, 1, 21*mib)
				Expect(w.complete(ctx, up, part)).To(Succeed())
				Expect(chainOIDs(allGCEntries(w.c))).To(HaveLen(300), "one stripe of each, where the last has six")
			})
		})
	}
})

// whileReading is a body of n bytes that runs fn once half of it is read.
type whileReading struct {
	left, at int
	fn       func()
}

func (r *whileReading) Read(p []byte) (int, error) {
	if r.left <= r.at && r.fn != nil {
		fn := r.fn
		r.fn = nil
		fn()
	}
	if r.left == 0 {
		return 0, io.EOF
	}
	n := min(len(p), r.left)
	r.left -= n
	return n, nil
}
