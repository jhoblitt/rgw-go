package driver_test

// V21 adversarial harness, part A: applyOLHLog over generated single-page
// logs, against four models of the replay's removals. Copied beside the
// driver's specs by hack/olhsched/run.sh, which its README documents.

import (
	"context"
	"fmt"
	"maps"
	"math/rand/v2"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	rgwcls "github.com/jhoblitt/rgw-go/internal/cls/rgw"
	"github.com/jhoblitt/rgw-go/internal/denc"
	"github.com/jhoblitt/rgw-go/internal/driver"
	"github.com/jhoblitt/rgw-go/internal/meta"
	"github.com/jhoblitt/rgw-go/internal/op"
	"github.com/jhoblitt/rgw-go/internal/testutil/fakerados"
)

// advTree is the tree under test, "head" or "main".
func advTree() string {
	t := os.Getenv("V21ADV_TREE")
	if t == "" {
		t = "head"
	}
	return t
}

// advOut appends a line to out/<tree>-<section>.tsv.
func advOut(section, line string) {
	dir := os.Getenv("V21ADV_OUT")
	if dir == "" {
		return
	}
	f, err := os.OpenFile(filepath.Join(dir, advTree()+"-"+section+".tsv"), os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
	if err != nil {
		panic(err)
	}
	defer f.Close()
	fmt.Fprintln(f, line)
}

// advReset truncates out/<tree>-<section>.tsv.
func advReset(section string) {
	dir := os.Getenv("V21ADV_OUT")
	if dir == "" {
		return
	}
	_ = os.Remove(filepath.Join(dir, advTree()+"-"+section+".tsv"))
}

func advLogString(log map[uint64][]rgwcls.OLHLogEntry) string {
	var b strings.Builder
	for _, epoch := range slices.Sorted(maps.Keys(log)) {
		fmt.Fprintf(&b, "%d:[", epoch)
		for i, e := range log[epoch] {
			if i > 0 {
				b.WriteByte(' ')
			}
			inst := e.Key.Instance
			if inst == "" {
				inst = "null"
			}
			switch {
			case e.Op == rgwcls.OLHOpRemoveInstance:
				b.WriteString("RM(" + inst + ")")
			case e.Op == rgwcls.OLHOpUnlinkOLH:
				b.WriteString("UNLINK")
			case e.DeleteMarker:
				b.WriteString("LINKDM(" + inst + ")")
			default:
				b.WriteString("LINK(" + inst + ")")
			}
		}
		b.WriteString("] ")
	}
	return strings.TrimSpace(b.String())
}

type advFlat struct {
	epoch uint64
	e     rgwcls.OLHLogEntry
}

func advFlatten(log map[uint64][]rgwcls.OLHLogEntry) []advFlat {
	var out []advFlat
	for _, epoch := range slices.Sorted(maps.Keys(log)) {
		for _, e := range log[epoch] {
			out = append(out, advFlat{epoch, e})
		}
	}
	return out
}

func advInst(s string) string {
	if s == "" {
		return "null"
	}
	return s
}

// modelRadosgw is apply_olh_log's removals at v19.2.7 and v20.2.4: every
// REMOVE_INSTANCE, whatever follows (rgw_rados.cc 8479-8481, 9225-9227).
func modelRadosgw(log map[uint64][]rgwcls.OLHLogEntry) []string {
	var out []string
	for _, f := range advFlatten(log) {
		if f.e.Op == rgwcls.OLHOpRemoveInstance {
			out = append(out, advInst(f.e.Key.Instance))
		}
	}
	return out
}

// modelUpstream is apply_olh_log's removals at 75c7b8ece79: a set, with the
// key of a link taken after an UNLINK_OLH erased from it. linkEpoch and cur
// are olh.ver and olh.info's instance as the replay read them.
func modelUpstream(log map[uint64][]rgwcls.OLHLogEntry, linkEpoch uint64, cur string) []string {
	set := map[string]bool{}
	needRemove := false
	for _, f := range advFlatten(log) {
		switch f.e.Op {
		case rgwcls.OLHOpRemoveInstance:
			set[advInst(f.e.Key.Instance)] = true
		case rgwcls.OLHOpLinkOLH:
			if needRemove || linkEpoch < f.epoch || cur == "" || cur > f.e.Key.Instance {
				if needRemove {
					delete(set, advInst(f.e.Key.Instance))
				}
				needRemove = false
				cur = f.e.Key.Instance
			}
		case rgwcls.OLHOpUnlinkOLH:
			needRemove = true
		}
	}
	return slices.Sorted(maps.Keys(set))
}

// specDrop is the removals left when a removal is dropped by any later data
// link of its instance: of every instance (named true), or of the null one
// alone, the replay at 76546e9.
func specDrop(log map[uint64][]rgwcls.OLHLogEntry, named bool) []string {
	var out []string
	for _, f := range advFlatten(log) {
		switch {
		case f.e.Op == rgwcls.OLHOpRemoveInstance:
			out = append(out, advInst(f.e.Key.Instance))
		case f.e.Op == rgwcls.OLHOpLinkOLH && !f.e.DeleteMarker && (named || f.e.Key.Instance == ""):
			inst := advInst(f.e.Key.Instance)
			out = slices.DeleteFunc(out, func(s string) bool { return s == inst })
		}
	}
	return out
}

func advGenLog(r *rand.Rand) map[uint64][]rgwcls.OLHLogEntry {
	insts := []string{"", "v1", "v2", "v3"}
	log := map[uint64][]rgwcls.OLHLogEntry{}
	nEpochs := 1 + r.IntN(4)
	epoch := uint64(3 + r.IntN(3)) // around olh.ver 5: at, below and above it
	tag := 0
	for range nEpochs {
		n := 1 + r.IntN(3)
		for range n {
			tag++
			e := rgwcls.OLHLogEntry{Epoch: epoch, OpTag: fmt.Sprintf("0000000068ef9b50tag%013d", tag), Key: rgwcls.ObjKey{Name: "k"}}
			switch x := r.IntN(10); {
			case x < 4:
				e.Op, e.Key.Instance = rgwcls.OLHOpRemoveInstance, insts[r.IntN(len(insts))]
			case x < 8:
				e.Op, e.Key.Instance = rgwcls.OLHOpLinkOLH, insts[r.IntN(len(insts))]
			case x < 9:
				e.Op, e.Key.Instance, e.DeleteMarker = rgwcls.OLHOpLinkOLH, insts[r.IntN(len(insts))], true
			default:
				e.Op = rgwcls.OLHOpUnlinkOLH
			}
			log[epoch] = append(log[epoch], e)
		}
		epoch += uint64(1 + r.IntN(2))
	}
	return log
}

var _ = Describe("V21ADV A: applyOLHLog against the models", func() {
	var (
		c   *fakerados.Cluster
		s   *driver.Store
		rec *op.BucketRecord
		now time.Time
	)
	const oid = putBucketID + "_k"
	BeforeEach(func(ctx SpecContext) {
		now = time.Date(2026, 10, 15, 12, 0, 0, 0, time.UTC)
		c = newPutCluster()
		osd := now.Add(time.Minute)
		c.SetClock(func() time.Time { return osd })
		s = openPutStore(ctx, c, denc.Squid, nil, now)
		driver.SetClock(s, func() time.Time { return now })
		rec = testBucket(putBucketID, 11)
	})
	state := func() *op.ObjectState {
		st := &op.ObjectState{Bucket: rec, Key: meta.ObjKey{Name: "k"}}
		o := c.Object(testDataPool, "", oid)
		st.Exists, st.Mtime, st.Size = true, o.Mtime, uint64(len(o.Data))
		st.Attrs = map[string][]byte{}
		for name, v := range o.Xattrs {
			if strings.HasPrefix(name, meta.AttrPrefix) {
				st.Attrs[name] = slices.Clone(v)
			}
		}
		st.WriteTag = string(st.Attrs[meta.AttrIDTag])
		return st
	}
	seed := func() {
		c.Put(testDataPool, "", oid, nil)
		o := c.Object(testDataPool, "", oid)
		o.Xattrs[meta.AttrIDTag] = []byte("headtagheadtagheadtagheadtaghead")
		o.Xattrs[meta.AttrOLHIDTag] = []byte(olhTag)
		o.Xattrs[meta.AttrOLHVer] = []byte("5")
		o.Xattrs[meta.AttrOLHInfo] = encode(meta.OLHInfo{Target: meta.Obj{Bucket: rec.Info.Bucket, Key: meta.ObjKey{Name: "k", Instance: "v2"}}})
	}

	It("applies generated logs and records what each model removes", func(ctx SpecContext) {
		advReset("A")
		r := rand.New(rand.NewPCG(21, 2026))
		const n = 20000
		var differ, shape, headNotSubset, mismatch int
		for i := range n {
			log := advGenLog(r)
			seed()
			idx := &driver.FakeOLHIndex{}
			// Every third log is replayed as a writer's own, guarded: its
			// first entry's op tag is the writer's.
			opTag, expect := "", []byte(nil)
			if i%3 == 0 {
				opTag, expect = advFlatten(log)[0].e.OpTag, []byte("tx-own\x00")
			}
			_, err := s.ApplyOLHLogForTest(ctx, idx, state(), log, opTag, expect)
			Expect(err).NotTo(HaveOccurred())
			var got, guards []string
			var tail string
			for _, call := range idx.Calls {
				switch call.Method {
				case "removeInstance":
					got = append(got, advInst(call.Key.Instance))
					guards = append(guards, fmt.Sprintf("%s:%q:%v", advInst(call.Key.Instance), call.ExpectTag, call.KeepLocked))
				case "trimLog", "clear":
					tail = call.Method
				}
			}
			target := "-"
			if o := c.Object(testDataPool, "", oid); o != nil {
				d := denc.NewDecoder(o.Xattrs[meta.AttrOLHInfo])
				info := meta.DecodeOLHInfo(d)
				target = fmt.Sprintf("%s/%v/ver=%s", advInst(info.Target.Key.Instance), info.Removed, o.Xattrs[meta.AttrOLHVer])
			} else {
				target = "head-removed"
			}
			sHead, sMain := specDrop(log, true), specDrop(log, false)
			rgw := modelRadosgw(log)
			up := modelUpstream(log, 5, "v2")
			want := sHead
			if advTree() == "main" {
				want = sMain
			}
			if !slices.Equal(got, want) {
				mismatch++
				AddReportEntry("mismatch", fmt.Sprintf("%s: got %v want %v", advLogString(log), got, want))
			}
			if !slices.Equal(sHead, sMain) {
				differ++
			}
			// The shape: a named REMOVE_INSTANCE with a later data LINK_OLH
			// of the same instance.
			flat := advFlatten(log)
			isShape := false
			for a := range flat {
				if flat[a].e.Op != rgwcls.OLHOpRemoveInstance || flat[a].e.Key.Instance == "" {
					continue
				}
				for b := a + 1; b < len(flat); b++ {
					if flat[b].e.Op == rgwcls.OLHOpLinkOLH && !flat[b].e.DeleteMarker && flat[b].e.Key.Instance == flat[a].e.Key.Instance {
						isShape = true
					}
				}
			}
			if isShape {
				shape++
			}
			// What the replay removes must be a sub-multiset of radosgw's.
			left := slices.Clone(rgw)
			for _, g := range got {
				j := slices.Index(left, g)
				if j < 0 {
					headNotSubset++
					break
				}
				left = slices.Delete(left, j, j+1)
			}
			advOut("A", strings.Join([]string{
				fmt.Sprint(i), advLogString(log), "own=" + fmt.Sprint(opTag != ""),
				"got=" + strings.Join(got, ","), "guards=" + strings.Join(guards, ","), "target=" + target, "tail=" + tail,
				"specHead=" + strings.Join(sHead, ","), "specMain=" + strings.Join(sMain, ","),
				"radosgw=" + strings.Join(rgw, ","), "upstream75c7=" + strings.Join(up, ","),
			}, "\t"))
		}
		advOut("A-summary", fmt.Sprintf("tree=%s logs=%d mismatch_vs_own_spec=%d spec_head_differs_from_spec_main=%d shape_logs=%d removes_more_than_radosgw=%d",
			advTree(), n, mismatch, differ, shape, headNotSubset))
		Expect(mismatch).To(BeZero(), "the replay's removals are the tree's spec's")
		Expect(headNotSubset).To(BeZero(), "the replay removes nothing radosgw's does not")
		Expect(differ).To(Equal(shape), "the two specs differ exactly on the shape")
	})
})

var _ context.Context
