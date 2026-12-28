//go:build integration

package driver_test

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	rgwcls "github.com/jhoblitt/rgw-go/internal/cls/rgw"
	"github.com/jhoblitt/rgw-go/internal/driver"
	"github.com/jhoblitt/rgw-go/internal/meta"
	"github.com/jhoblitt/rgw-go/internal/objectlock"
	"github.com/jhoblitt/rgw-go/internal/op"
	"github.com/jhoblitt/rgw-go/internal/radosclient"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephlink"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephsched"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephtap"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephtest"
)

// lateRemoval is a schedule of a removal of the null version that is still in
// the key's OLH log, or in the hand of a replay, once it is over.
type lateRemoval struct{ *schedEnv }

func (e lateRemoval) past(r *request, what string, match ...cephtap.Match) {
	schedReached(e.Past(r.Actor, cephsched.Sends(match...)), r.Name+"'s "+what)
}

func (e lateRemoval) until(r *request, what string, match ...cephtap.Match) {
	schedReached(e.Until(r.Actor, cephsched.Sends(match...)), r.Name+"'s "+what)
}

// whole runs r until it has answered.
func (e lateRemoval) whole(r *request) { e.Until(r.Actor, never) }

func (e lateRemoval) onHead(match cephtap.Match) cephtap.Match {
	return func(o cephtap.Op) bool {
		return cephtap.Writes(o) && e.on(schedData, e.headOID(""))(o) && match(o)
	}
}

// headOp is a replay's write of olh.ver on the key's head, after its removals.
func (e lateRemoval) headOp() cephtap.Match {
	return e.onHead(cephtap.Step(func(x *radosclient.SetXattrStep) bool { return x.Name == meta.AttrOLHVer }))
}

// tail is what a replay ends with after its head op: the trim of the log, or
// the removal of a head that is left without a version.
func (e lateRemoval) tail() cephtap.Match {
	if e.keeps {
		return cephtap.Calls("bucket_trim_olh_log")
	}
	return e.onHead(cephtap.Has[*radosclient.RemoveStep])
}

// prepares sends the prepare of an op of the null version's entry, as a gateway
// does, and gives what completes it as another op.
func (e lateRemoval) prepares(op rgwcls.ModifyOp, tag string) (complete func(as rgwcls.ModifyOp)) {
	key := rgwcls.ObjKey{Name: "k"}
	w := radosclient.NewWriteOp()
	rgwcls.BucketPrepareOp(w, rgwcls.PrepareOp{Op: op, Key: key, Tag: tag}, cephlink.Release())
	schedMust("preparing "+tag, e.write(schedIndex, schedShard(e.rec), w))
	return func(as rgwcls.ModifyOp) {
		c := radosclient.NewWriteOp()
		rgwcls.BucketCompleteOp(c, rgwcls.CompleteOp{Op: as, Key: key, Tag: tag, Ver: rgwcls.EntryVer{Pool: -1}}, cephlink.Release())
		schedMust("completing "+tag, e.write(schedIndex, schedShard(e.rec), c))
	}
}

// logged has a DELETE of the null version stop once its removal is in the log.
func (e lateRemoval) logged() *request {
	d := e.deletes(0, "D", meta.NullInstance)
	e.past(d, "unlink", cephtap.Calls("bucket_unlink_instance"))
	d.Dies = new(0)
	return d
}

// deletesIfMatch is a DELETE of the null version that is to have the ETag.
func (e lateRemoval) deletesIfMatch(name, etag string) *request {
	return e.joins(&request{removes: true, may: []error{op.ErrConcurrentModification}}, name, func(ctx context.Context) error {
		_, err := e.gateways[0].DeleteObject(ctx, e.rec, schedKey(meta.NullInstance), op.DeleteParams{IfMatch: etag, Again: permitted})
		return err
	})
}

// unlocked permits another round of a DELETE where no lock holds the version, as
// op.DeleteObject does on a bucket with object lock. permitted would have the
// round take a version whose lock the DELETE never saw.
func unlocked(_ context.Context, _ *op.BucketRecord, st *op.ObjectState) error {
	if err := objectlock.VerifyDelete(st.Attrs, time.Now(), false, false); err != nil {
		return fmt.Errorf("%w: %w", op.ErrAccessDenied, err)
	}
	return nil
}

// holds puts a legal hold on the null version.
func (e lateRemoval) holds() {
	h := e.joins(rewrite(), "H", func(ctx context.Context) error {
		st, err := existing(e.gateways[0].PrefetchObject(ctx, e.rec, schedKey(meta.NullInstance)))
		if err != nil {
			return err
		}
		return e.gateways[0].SetObjectAttrs(ctx, st, map[string][]byte{
			meta.AttrObjectLegalHold: objectlock.EncodeLegalHold(meta.ObjectLegalHold{Status: "ON"}),
		}, nil)
	})
	e.whole(h)
	schedMust("holding the null version", h.Err)
}

// deletesWith is a DELETE of the null version with p, and where held is set, held
// to the version it reads first, as op.DeleteObject's is on a bucket with object
// lock.
func (e lateRemoval) deletesWith(held bool, p op.DeleteParams, may ...error) *request {
	return e.joins(&request{removes: true, may: may}, "D", func(ctx context.Context) error {
		g, key := e.gateways[0], schedKey(meta.NullInstance)
		if held {
			st, err := g.StatForRemoval(ctx, e.rec, key)
			if err != nil {
				return err
			}
			p.Expect = st
		}
		_, err := g.DeleteObject(ctx, e.rec, key, p)
		return err
	})
}

// A lateWrite stores what a write of the null version needs, and gives what
// begins it.
type lateWrite func(e lateRemoval) (begin func() *request)

func latePut(e lateRemoval) func() *request {
	return func() *request { return e.writes(0, "W", op.PutParams{}) }
}

func (e lateRemoval) storesW(do func(ctx context.Context) error) *request {
	return e.joins(&request{stores: e.body("W"), may: []error{op.ErrSlowDown}}, "W", do)
}

func lateCopy(e lateRemoval) func() *request {
	ctx, g, data := context.Background(), e.gateways[0], e.body("W")
	from := meta.ObjKey{Name: "source"}
	_, err := g.PutObject(ctx, schedSources(), from, strings.NewReader(data), op.PutParams{Attrs: e.attrs, Size: int64(len(data)), Tag: "tag-source"})
	schedMust("putting a copy's source", err)
	src, err := g.PrefetchObject(ctx, schedSources(), from)
	schedMust("reading a copy's source", err)
	return func() *request {
		return e.storesW(func(ctx context.Context) error {
			_, err := g.CopyObject(ctx, src, e.rec, schedKey(""), op.CopyParams{Attrs: e.attrs, ReplaceAttrs: true, Tag: "tag-copy"})
			return err
		})
	}
}

func lateComplete(e lateRemoval) func() *request {
	ctx, g, data := context.Background(), e.gateways[0], e.body("W")
	up, err := g.CreateUpload(ctx, e.rec, schedKey(""), op.UploadParams{
		Owner: initiator, OwnerName: "Alice", Placement: meta.PlacementRule{Name: "default-placement"}, Attrs: attrsWithACL(initiator),
	})
	schedMust("starting an upload", err)
	part, err := g.PutPart(ctx, up, 1, strings.NewReader(data), op.PutParams{Attrs: e.attrs, Size: int64(len(data))})
	schedMust("putting a part", err)
	return func() *request {
		return e.storesW(func(ctx context.Context) error {
			_, err := g.Complete(ctx, up, []op.CompletePart{{Number: 1, ETag: `"` + part.ETag + `"`}})
			return err
		})
	}
}

// lateStops each leave the log behind a head op that has recorded the removal.
var lateStops = []struct {
	name string
	stop func(e lateRemoval)
}{
	{"a DELETE that stopped at the end of its replay", func(e lateRemoval) {
		d := e.deletes(0, "D", meta.NullInstance)
		e.until(d, "tail", e.tail())
		d.Dies = new(0)
	}},
	{"a DELETE whose replay's end failed at every try", func(e lateRemoval) {
		refused := e.lane.site.On(e.tail()).Every().MayTakeNone().Refuse(cephtap.EIO)
		d := e.deletes(0, "D", meta.NullInstance)
		e.whole(d)
		refused.Disarm()
		d.may = append(d.may, d.Err) // the refusal's, or none after a refused clear
		if refused.Hits() == 0 {
			panic(errors.New("no trim was refused"))
		}
	}},
	{"a GET's replay that stopped at its end", func(e lateRemoval) {
		e.logged()
		g := e.gets(0, "G0")
		e.until(g, "tail", e.tail())
		g.Dies = new(0)
	}},
}

var lateWrites = []struct {
	name  string
	write lateWrite
}{{"a PutObject", latePut}, {"a CopyObject", lateCopy}, {"a CompleteMultipartUpload", lateComplete}}

// The replay of a removal that is over, and what it leaves behind, are held at
// single operations of the gateway's (cephsched).
var _ = Describe("a null write beside a removal of the null version that is over", cephtest.CheckCluster, func() {
	// ends runs order over the null version "old", with v1 below it unless only,
	// and gives who has the null version in the end. Nothing is wrong with the
	// key then, and its log is empty.
	ends := func(only bool, order func(e lateRemoval), instances ...string) string {
		GinkgoHelper()
		var holds *request
		report := runSchedules("late removal", 0, 1, func(l *schedLane, s *cephsched.Sched) cephsched.Outcome {
			e := lateRemoval{l.open(s, 1)}
			e.suspended()
			if only {
				e.onlyNull()
			}
			order(e)
			s.Rest()
			e.settled()
			st := e.state(append(instances, "v1")...)
			if st.olh != nil && len(st.olh.PendingLog) > 0 {
				panic(errors.New("the key's OLH log is not empty"))
			}
			holds = e.holder(st)
			return e.judge(st, nil)
		})
		Expect(report.Found).To(BeEmpty(), "%v", report)
		AddReportEntry("schedule", report.Last.String(), ReportEntryVisibilityFailureOrVerbose)
		return holds.name()
	}

	// keepsWrite expects the data of the write that order gives, answered 200,
	// to be the null version, served and listed.
	keepsWrite := func(only bool, order func(e lateRemoval) *request) {
		GinkgoHelper()
		var w *request
		holds := ends(only, func(e lateRemoval) { w = order(e) })
		Expect(w.Err).NotTo(HaveOccurred())
		Expect(holds).To(Equal(w.Name), "who has the null version")
	}

	alone := func(only bool) string {
		if only {
			return ", the null version the key's only one"
		}
		return ", over an older version"
	}

	for _, only := range []bool{false, true} {
		for _, w := range lateWrites {
			for _, s := range lateStops {
				It("keeps "+w.name+" that a GET overtakes before its link, the log left behind by "+s.name+alone(only), func() {
					keepsWrite(only, func(e lateRemoval) *request {
						begin := w.write(e)
						e.settled()
						s.stop(e)
						r := begin()
						e.until(r, "link", cephtap.Calls("bucket_link_olh"))
						e.whole(e.gets(0, "G"))
						// The write's own replay would trim it too.
						if st := e.state("v1"); st.olh != nil && len(st.olh.PendingLog) > 0 {
							panic(errors.New("the GET left the removal it passed over in the log"))
						}
						e.whole(r)
						return r
					})
				})
			}
		}

		for _, late := range []string{"a GET", "the DELETE", "the DELETE, with If-Match"} {
			It("keeps a PutObject from a replay that read the log before the removal was over, of "+late+alone(only), func() {
				var d *request
				keepsWrite(only, func(e lateRemoval) *request {
					if late == "the DELETE, with If-Match" {
						d = e.deletesIfMatch("D", string(e.state("v1").versions[""].attrs[meta.AttrETag]))
					} else {
						d = e.deletes(0, "D", meta.NullInstance)
					}
					readLog := cephtap.Calls("bucket_read_olh_log")
					e.past(d, "unlink", cephtap.Calls("bucket_unlink_instance"))
					slow, g := e.gets(0, "G0"), e.gets(0, "G1")
					answers, last := d, g
					if late != "a GET" {
						answers, last = g, d
						e.past(last, "read of the log", readLog)
					}
					e.past(slow, "removal of the data", e.onHead(cephtap.Calls("obj_remove")))
					if late == "a GET" {
						e.past(last, "read of the log", readLog)
					}
					e.whole(answers)
					w := e.writes(0, "W", op.PutParams{})
					e.past(w, "completion", cephtap.Calls("bucket_complete_op"))
					e.whole(slow)
					e.whole(last)
					e.whole(w)
					return w
				})
				// Its removal was carried out, on the older data. With the null
				// version alone the PUT's head is a new one, which says so by
				// having another OLH or none.
				Expect(d.Err).NotTo(HaveOccurred())
			})
		}
	}

	DescribeTable("keeps a PutObject whose data landed before the removal was recorded, the null version the key's only one,",
		func(logReadFirst bool) {
			keepsWrite(true, func(e lateRemoval) *request {
				e.logged()
				records := e.gets(0, "G1")
				e.until(records, "head op", e.headOp())
				w := e.writes(0, "W", op.PutParams{})
				e.until(w, "link", cephtap.Calls("bucket_link_olh"))
				late := e.gets(0, "G0")
				if logReadFirst {
					e.past(late, "read of the log", cephtap.Calls("bucket_read_olh_log"))
				}
				e.whole(records)
				if len(e.state("v1").olh.PendingLog) == 0 {
					panic(errors.New("G1 left no removal in the log"))
				}
				e.whole(late)
				e.whole(w)
				return w
			})
		},
		Entry("from a replay that reads the log after the record", false),
		Entry("from a replay that reads the log before the record, which lands before it reads the head", true),
	)

	// The DELETE's removal is logged for the older data, and its own replay counts
	// it as later than what was listed when it was logged.
	It("goes with a DELETE held to no state that logs its removal after the write's link", func() {
		var d, w *request
		holds := ends(false, func(e lateRemoval) {
			d = e.deletesWith(false, op.DeleteParams{Unjudged: true, LockDecided: true})
			e.until(d, "unlink", cephtap.Calls("bucket_unlink_instance"))
			w = e.writes(0, "W", op.PutParams{})
			e.whole(w)
			e.whole(d)
		})
		Expect(w.Err).NotTo(HaveOccurred())
		Expect(d.Err).NotTo(HaveOccurred())
		Expect(holds).To(Equal("nobody"))
	})

	// The first removal of the log is recorded and the second is not. The data
	// that the replay meets at the first was there once it had read the second.
	It("keeps a PutObject that takes the place of data a replay met when it passed over a recorded removal", func() {
		keepsWrite(false, func(e lateRemoval) *request {
			lateStops[0].stop(e)
			x := e.writes(0, "X", op.PutParams{})
			e.until(x, "link", cephtap.Calls("bucket_link_olh"))
			d := e.deletes(0, "D2", meta.NullInstance)
			e.past(d, "unlink", cephtap.Calls("bucket_unlink_instance"))
			d.Dies = new(0)
			g := e.gets(0, "G")
			e.past(g, "read of the log", cephtap.Calls("bucket_read_olh_log"))
			e.past(g, "read of the head for the first removal", cephtap.Reads, e.on(schedData, e.headOID("")))
			w := e.writes(0, "W", op.PutParams{})
			e.until(w, "link", cephtap.Calls("bucket_link_olh"))
			e.whole(g)
			e.whole(x)
			e.whole(w)
			return w
		})
	})

	// The clear expires the pending attributes itself, and nothing else would
	// refuse it.
	It("does not clear the key's OLH from under a slow PutObject whose pending attribute expires", func() {
		keepsWrite(true, func(e lateRemoval) *request {
			lateStops[0].stop(e)
			w := e.writes(0, "W", op.PutParams{})
			e.until(w, "link", cephtap.Calls("bucket_link_olh"))
			g := e.gets(0, "G")
			e.until(g, "read of the log", cephtap.Calls("bucket_read_olh_log"))
			time.Sleep(2 * time.Hour)
			e.whole(g)
			if len(e.state().versions) == 0 {
				panic(errors.New("the write's data is gone before its link"))
			}
			e.whole(w)
			return w
		})
	})

	for _, only := range []bool{false, true} {
		It("answers success for a DELETE with If-Match whose removal another replay recorded and nothing was written since"+alone(only), func() {
			var d *request
			cleared := false
			holds := ends(only, func(e lateRemoval) {
				d = e.deletesIfMatch("D", string(e.state("v1").versions[""].attrs[meta.AttrETag]))
				e.past(d, "read of the log", cephtap.Calls("bucket_read_olh_log"))
				g := e.gets(0, "G")
				e.until(g, "tail", e.tail())
				g.Dies = new(0)
				e.whole(d)
				st := e.state()
				cleared = st.olhAttrs == nil && st.olh == nil
			})
			Expect(d.Err).NotTo(HaveOccurred())
			Expect(holds).To(Equal("nobody"), "who has the null version")
			Expect(cleared).To(Equal(only), "whether the key's OLH was cleared")
		})
	}

	DescribeTable("carries out a removal that is not recorded,", func(order func(e lateRemoval)) {
		Expect(ends(false, func(e lateRemoval) {
			order(e)
			e.whole(e.gets(0, "G"))
		}, "v2")).To(Equal("nobody"), "who has the null version")
	},
		Entry("of a DELETE that stopped before it removed the data", func(e lateRemoval) { e.logged() }),
		Entry("of a DELETE that stopped before its head op", func(e lateRemoval) {
			d := e.deletes(0, "D", meta.NullInstance)
			e.until(d, "head op", e.headOp())
			d.Dies = new(0)
		}),
		// Its epoch is below the head's olh.ver, and its pending attr alone says
		// that it is owed.
		Entry("logged at an old epoch", func(e lateRemoval) {
			ctx := context.Background()
			schedMust("putting v2", e.put(ctx, 0, "v2", e.body("two"), op.PutParams{}))
			schedMust("logging the removal", e.gateways[0].UnlinkObjInstanceForTest(ctx, e.rec, schedKey(""),
				driver.OLHUnlink{Epoch: 1, NullVersion: true, SkipUpdate: true}))
			e.requests = append(e.requests, &request{Actor: &cephsched.Actor{Name: "removal"}, removes: true})
		}),
		// Its pending attr is gone, and its epoch above the head's olh.ver alone
		// says that it is owed.
		Entry("whose pending attribute expired before anybody replayed it", func(e lateRemoval) {
			e.logged()
			time.Sleep(2 * time.Hour)
			e.whole(e.gets(0, "G0"))
			if e.holder(e.state("v1")) == nil {
				panic(errors.New("a GET carried the removal out"))
			}
			e.whole(e.joins(&request{}, "V", func(ctx context.Context) error { return e.put(ctx, 0, "v2", e.body("two"), op.PutParams{}) }))
		}),
	)

	// Its own replay finds the removal in the log yet, and the lock's holder has
	// the version stored: the client is not told that it is gone. A DELETE held to
	// the version it read has one round, and any other begins again.
	DescribeTable("does not answer success for a DELETE whose removal another replay recorded as kept for a legal hold,", func(held bool, want error) {
		var d *request
		holds := ""
		report := runSchedules("late removal", 0, 1, func(l *schedLane, s *cephsched.Sched) cephsched.Outcome {
			e := lateRemoval{l.open(s, 1)}
			e.suspended()
			d = e.deletesWith(held, op.DeleteParams{Again: unlocked}, want)
			e.past(d, "unlink", cephtap.Calls("bucket_unlink_instance"))
			e.holds()
			g := e.gets(0, "G")
			e.until(g, "trim", e.tail())
			e.whole(d)
			s.Rest()
			e.settled()
			holds = e.holder(e.state("v1")).name()
			return cephsched.Outcome{Line: e.answers()}
		})
		Expect(report.Found).To(BeEmpty(), "%v", report)
		Expect(holds).To(Equal("old"), "who has the null version")
		Expect(d.Err).To(MatchError(want))
	},
		Entry("held to the version it read", true, op.ErrConcurrentModification),
		Entry("judged on the hold when it begins again", false, op.ErrAccessDenied),
	)

	// A purge's DELETE takes a version under a hold too. Another replay cannot know
	// whose the removal is, and keeps the version. The DELETE's own check then
	// removes it, whatever the head records, and no second round is needed.
	It("carries out a purge's DELETE of a version under a legal hold, whose removal another replay recorded as kept", func() {
		var d *request
		unlinks := 0
		Expect(ends(false, func(e lateRemoval) {
			e.holds()
			d = e.deletesWith(false, op.DeleteParams{Unjudged: true, LockDecided: true})
			e.past(d, "unlink", cephtap.Calls("bucket_unlink_instance"))
			g := e.gets(0, "G")
			e.until(g, "trim", e.tail())
			if e.holder(e.state("v1")) == nil {
				panic(errors.New("a GET removed a version under a legal hold"))
			}
			e.whole(d)
			unlinks = len(e.calls("bucket_unlink_instance"))
		})).To(Equal("nobody"), "who has the null version")
		Expect(d.Err).NotTo(HaveOccurred())
		Expect(unlinks).To(Equal(1), "the rounds of the DELETE")
	})
})
