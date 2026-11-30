package driver_test

// V21 adversarial harness, part J, written for re-run 4 against 5f921a7:
// what a reader of the listings sees, and the null version's fallback under
// a null write. The specs that need the cap's test hook are in
// v21adv_i_test.go, behind a build tag, since the older trees have no such
// hook. Copied beside the driver's specs by hack/olhsched/run.sh, which its
// README documents.

import (
	"context"
	"fmt"
	"strings"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jhoblitt/rgw-go/internal/acl"
	rgwcls "github.com/jhoblitt/rgw-go/internal/cls/rgw"
	"github.com/jhoblitt/rgw-go/internal/denc"
	"github.com/jhoblitt/rgw-go/internal/meta"
	"github.com/jhoblitt/rgw-go/internal/op"
	"github.com/jhoblitt/rgw-go/internal/radosclient"
)

// listings is what the two listings show of k: the versions listing in its
// order, a star on each entry it marks latest and (dm) on a delete marker,
// and whether a listing without versions shows the key.
func (e *advEnv) listings(ctx context.Context) string {
	res, err := e.s.ListObjects(ctx, e.rec, op.ListObjectsParams{MaxKeys: 1000, ListVersions: true})
	if err != nil {
		return "versions=ERR(" + err.Error() + ")"
	}
	var vs []string
	for _, en := range res.Entries {
		if en.Key.Name != "k" {
			continue
		}
		x := advInst(en.Key.Instance)
		if en.DeleteMarker {
			x += "(dm)"
		}
		if en.IsLatest {
			x += "*"
		}
		vs = append(vs, x)
	}
	plain, err := e.s.ListObjects(ctx, e.rec, op.ListObjectsParams{MaxKeys: 1000})
	if err != nil {
		return "plain=ERR(" + err.Error() + ")"
	}
	shown := false
	for _, en := range plain.Entries {
		if en.Key.Name == "k" {
			shown = true
		}
	}
	return fmt.Sprintf("versions=[%s],plain-shows-k=%t", strings.Join(vs, " "), shown)
}

// record is version inst's instance record in the index, the null version's
// data record for "": whether it exists, its current flag, its epoch, and
// how many pending-op tags it holds.
func (e *advEnv) record(inst string) string {
	en, ok := e.c.InstanceEntry(rookIndexPool, "", e.shard, rgwcls.ObjKey{Name: "k", Instance: inst})
	if !ok {
		return "record=none"
	}
	return fmt.Sprintf("record[exists=%t,current=%t,epoch=%d,pending-tags=%d]", en.Exists, en.Flags&rgwcls.FlagCurrent != 0, en.VersionedEpoch, len(en.PendingMap))
}

// headPending counts the pending attrs on k's OLH head.
func (e *advEnv) headPending() int {
	n := 0
	if o := e.c.Object(testDataPool, "", e.olhOID); o != nil {
		for name := range o.Xattrs {
			if strings.HasPrefix(name, meta.AttrOLHPendingPrefix) {
				n++
			}
		}
	}
	return n
}

// nullData is the data the null version's head holds, or (none).
func (e *advEnv) nullData() string {
	if o := e.c.Object(testDataPool, "", e.olhOID); o != nil && len(o.Data) > 0 {
		return string(o.Data)
	}
	return "(none)"
}

// statByID is what a read naming version inst finds, the null version as
// "null": its data, a delete marker, nothing, or the read's error.
func (e *advEnv) statByID(ctx context.Context, inst string) string {
	if inst == "" {
		inst = meta.NullInstance
	}
	st, err := e.s.StatObject(ctx, e.rec, e.v(inst))
	switch {
	case err != nil:
		return "ERR(" + advAck(err) + ")"
	case st.DeleteMarker:
		return "a-delete-marker"
	case !st.Exists:
		return "nothing"
	}
	return "data"
}

// gOLHRead takes a read of the name's OLH entry from the index.
func gOLHRead(g *advGate) bool {
	if g == nil || g.kind != "r" {
		return false
	}
	for _, st := range g.steps {
		if x, ok := st.(*radosclient.ExecStep); ok && x.Method == "bi_get" && rgwcls.DecodeBIGetOp(denc.NewDecoder(x.In)).Type == rgwcls.BIIndexOLH {
			return true
		}
	}
	return false
}

// nullPut is a PutObject of the null version on the suspended bucket.
func (e *advEnv) nullPut(ctx context.Context, body, tag string) error {
	attrs := map[string][]byte{meta.AttrACL: encode(acl.DefaultPolicy(alice, "Alice"))}
	_, err := e.s.PutObject(ctx, e.rec, e.v(""), strings.NewReader(body), op.PutParams{Attrs: attrs, Size: int64(len(body)), Tag: tag})
	e.settle()
	return err
}

var _ = Describe("V21ADV J: the null version's fallback under a null write, and what a reader sees", func() {
	linkOp := gCalls("bucket_link_olh")
	trimOp := gCalls("bucket_trim_olh_log")

	// The null data is current over v1; a null delete marker's removal is
	// refused; a named v3 links once the refused replay has trimmed, so the
	// relist lists the null data below it, at its own epoch (relistBelow).
	// A null write is acknowledged, so it must end current in the head, in
	// the OLH and in both listings.
	It("J3: a null write stopped at each of its ops, at each op of the null version's fallback", func(ctx SpecContext) {
		counts := map[string]int{}
		var faulty []string
		n := 0
		for i := 0; ; i++ {
			ended := false
			for j := 0; ; j++ {
				e := nullCurrent(ctx, denc.Squid)
				d1 := e.sc.spawn("D1", func(ctx context.Context) error { return e.guardedDelete(ctx, "", 0, false) })
				aw := e.sc.spawn("AW", func(ctx context.Context) error { return e.attrWrite(ctx, "", false) })
				Expect(e.sc.past(d1, linkOp)).To(BeTrue(), "D1's null delete marker links")
				e.sc.finish(aw)
				Expect(aw.err).NotTo(HaveOccurred())
				Expect(e.sc.past(d1, trimOp)).To(BeTrue(), "D1's refused replay trims")
				e.put(ctx, "v3")
				for k := 0; k < i && !d1.done; k++ {
					e.sc.step(d1)
				}
				if d1.done {
					ended = true
					break
				}
				at := d1.gate.String()
				w := e.sc.spawn("W", func(ctx context.Context) error { return e.nullPut(ctx, "NEW-null", "nulltag-2") })
				for k := 0; k < j && !w.done; k++ {
					e.sc.step(w)
				}
				whole := w.done
				wAt := "end"
				if !whole {
					wAt = w.gate.String()
				}
				n++
				e.sc.finish(d1, w)
				get := e.rest(ctx)
				rec, data := e.record(""), e.nullData()
				ls := e.listings(ctx)
				outcome := "ok"
				switch {
				case w.err != nil:
					outcome = "W=" + advAck(w.err)
				case data != "NEW-null":
					outcome = "the-write's-data-not-in-the-head(" + data + ")"
				case get != "GET=null":
					outcome = "the-key-reads-" + strings.TrimPrefix(get, "GET=")
				case strings.Count(ls, "*") != 1 || !strings.Contains(ls, "null*"):
					outcome = "versions-listing-does-not-mark-the-write-latest"
				case !strings.Contains(ls, "plain-shows-k=true"):
					outcome = "a-listing-without-versions-omits-the-key"
				case !strings.Contains(rec, "current=true"):
					outcome = "listings-right,the-record's-current-flag-cleared"
				}
				counts[outcome]++
				if outcome != "ok" {
					faulty = append(faulty, fmt.Sprintf("%d/%d", i, j))
					advOut("J3", strings.Join([]string{
						fmt.Sprintf("pos=%d/%d", i, j), "relist-parked-before=" + at, "W-parked-before=" + wAt, "D1=" + advAck(d1.err) + ",W=" + advAck(w.err),
						"head=" + data, get, ls, rec, e.invariants(), outcome,
					}, "\t"))
				}
				if whole {
					break
				}
			}
			if ended {
				break
			}
		}
		advOut("J", fmt.Sprintf("J3\ttree=%s\tpositions=%d\t%s\tfaulty=%s", advTree(), n, advCounts(counts), strings.Join(faulty, ",")))
	})
	// The position round 4's second read of the null record closes, which
	// J3 does not reach: the null writer has inited, so the relist's round
	// waits its pending attr out, and its link lands in the one read between
	// the fallback's read of the null record and its read of the OLH entry.
	It("J4: a null write's link between the fallback's read of the null record and its read of the OLH entry", func(ctx SpecContext) {
		listOp := gCalls("bucket_list")
		e := nullCurrent(ctx, denc.Squid)
		d1 := e.sc.spawn("D1", func(ctx context.Context) error { return e.guardedDelete(ctx, "", 0, false) })
		aw := e.sc.spawn("AW", func(ctx context.Context) error { return e.attrWrite(ctx, "", false) })
		Expect(e.sc.past(d1, linkOp)).To(BeTrue(), "D1's null delete marker links")
		e.sc.finish(aw)
		Expect(aw.err).NotTo(HaveOccurred())
		Expect(e.sc.past(d1, trimOp)).To(BeTrue(), "D1's refused replay trims")
		e.put(ctx, "v3")
		w := e.sc.spawn("W", func(ctx context.Context) error { return e.nullPut(ctx, "NEW-null", "nulltag-2") })
		Expect(e.sc.until(w, linkOp)).To(BeTrue(), "W parked before its link, its data in the head and its pending attr on it")
		at := "not-reached"
		if e.sc.past(d1, listOp) && e.sc.until(d1, gOLHRead) {
			at = "the-fallback's-read-of-the-OLH-entry"
		}
		e.sc.step(w)
		e.sc.finish(d1, w)
		get := e.rest(ctx)
		advOut("J", fmt.Sprintf("J4\ttree=%s\tpositions=1\trelist-parked-before=%s\tD1=%s,W=%s\thead=%s\t%s\t%s\t%s\t%s",
			advTree(), at, advAck(d1.err), advAck(w.err), e.nullData(), get, e.listings(ctx), e.record(""), e.invariants()))
	})

	// What the state a relist leaves behind when it ends without linking is
	// to a reader, on each kind of key, and what a client that then deletes
	// what it can name finds. The relist is ended here by its gateway
	// stopping once the refused replay has trimmed, which every tree can do;
	// at 5f921a7 the cap passing before the relist's first read leaves the
	// same state (J1, step 0).
	It("J5: the state an ended relist leaves, read and then deleted by id", func(ctx SpecContext) {
		unlinkOp := gCalls("bucket_unlink_instance")
		for _, kind := range []string{"named,an-older-version-below", "named,the-key's-only-version", "null,an-older-version-below", "null,the-key's-only-version"} {
			var e *advEnv
			inst, first := "v2", unlinkOp
			switch kind {
			case "named,an-older-version-below":
				e = newAdvEnv(ctx, denc.Squid)
				e.put(ctx, "v1")
				e.put(ctx, "v2")
			case "named,the-key's-only-version":
				e = newAdvEnv(ctx, denc.Squid)
				e.put(ctx, "v2")
			case "null,an-older-version-below":
				e, inst, first = nullCurrent(ctx, denc.Squid), "", linkOp
			default:
				e, inst, first = newAdvEnv(ctx, denc.Squid), "", linkOp
				e.rec.Info.Flags |= meta.BucketVersionsSuspended
				e.ac.sc.Store(nil)
				Expect(e.nullPut(ctx, "null-body", "nulltag-1")).To(Succeed())
				e.ac.sc.Store(e.sc)
			}
			d1 := e.sc.spawn("D1", func(ctx context.Context) error { return e.guardedDelete(ctx, inst, 0, false) })
			aw := e.sc.spawn("AW", func(ctx context.Context) error { return e.attrWrite(ctx, inst, false) })
			Expect(e.sc.past(d1, first)).To(BeTrue())
			e.sc.finish(aw)
			Expect(aw.err).NotTo(HaveOccurred())
			// The refused replay ends in a trim of the log, or, when the
			// unlink left the key no listed version and its head holds no
			// null data to keep, in a clear of the key's OLH.
			clearOp := gCalls("bucket_clear_olh")
			var ends []string
			e.sc.onStep = func(a *advActor, ran *advGate) {
				if a == d1 && (trimOp(ran) || clearOp(ran)) {
					ends = append(ends, ran.String())
				}
			}
			trimmed := e.sc.past(d1, func(g *advGate) bool { return trimOp(g) || clearOp(g) })
			e.sc.onStep = nil
			// D1 goes no further: its relist never links.
			read := func() string {
				get := e.rest(ctx)
				data := ""
				if inst == "" {
					data = ",head=" + e.nullData()
				}
				return fmt.Sprintf("%s,read-by-id=%s,%s,%s%s,index-counts-%d", get, e.statByID(ctx, inst), e.listings(ctx), e.record(inst), data,
					e.c.Header(rookIndexPool, "", e.shard).Stats[rgwcls.CategoryMain].NumEntries)
			}
			s0 := read()
			id := inst
			if id == "" {
				id = meta.NullInstance
			}
			var steps []string
			for n := 1; n <= 2; n++ {
				err := e.del(ctx, id, op.DeleteParams{})
				e.settle()
				steps = append(steps, fmt.Sprintf("delete-by-id-%d=%s:%s", n, advAck(err), read()))
			}
			advOut("J", fmt.Sprintf("J5/%s\ttree=%s\tpositions=1\trefused-replay-ended=%t(%s)\tleft:%s\t%s", kind, advTree(), trimmed, strings.Join(ends, ";"), s0, strings.Join(steps, "\t")))
		}
	})
})
