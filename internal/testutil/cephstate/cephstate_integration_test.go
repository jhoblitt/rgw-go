//go:build integration

package cephstate_test

import (
	"bytes"
	"context"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	gomegatypes "github.com/onsi/gomega/types"

	"github.com/jhoblitt/rgw-go/internal/cls/gc"
	rgwcls "github.com/jhoblitt/rgw-go/internal/cls/rgw"
	"github.com/jhoblitt/rgw-go/internal/denc"
	"github.com/jhoblitt/rgw-go/internal/meta"
	"github.com/jhoblitt/rgw-go/internal/radosclient"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephlink"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephstate"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephtap"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephtest"
)

const (
	pool = "zone.rgw.pool"
	ns   = "ns"
	none = radosclient.OpFlagNone
)

var _ = Describe("a spec's view of the cluster", cephtest.CheckCluster, func() {
	var (
		c       *cephstate.Cluster
		gateway radosclient.Pool // a gateway's handle on pool, past which c sees
	)
	BeforeEach(func(ctx SpecContext) {
		c = cephstate.New(ctx, cephstate.Config{})
		var err error
		gateway, err = c.Pool(ctx, pool, ns)
		Expect(err).NotTo(HaveOccurred())
	})
	appending := func(data string) *radosclient.WriteOp {
		w := radosclient.NewWriteOp()
		w.Append([]byte(data))
		return w
	}
	// fails runs what must fail the spec, and returns what it says.
	fails := func(what func()) string {
		GinkgoHelper()
		err := InterceptGomegaFailure(what)
		Expect(err).To(HaveOccurred(), "the spec would have passed")
		return err.Error()
	}

	It("empties nothing outside the run's pools, wherever a spec places a pool", func(ctx SpecContext) {
		var ends []func()
		other := cephstate.New(ctx, cephstate.Config{
			Place:   func(p meta.Pool) meta.Pool { return meta.Pool{Name: cephtest.TestPool, NS: p.Name} },
			Cleanup: func(fn func()) { ends = append(ends, fn) },
		})
		Expect(other.Place(pool, ns)).To(Equal(meta.Pool{Name: cephtest.TestPool, NS: pool}))
		Expect(other.Empties()).To(BeEmpty())
		Expect(c.Empties()).To(ConsistOf(c.Place(pool, ns)))
		for _, end := range slices.Backward(ends) {
			end()
		}
	})

	It("gives each pool a spec names a namespace of the spec's own, and a gateway's handle on it", func(ctx SpecContext) {
		at := c.Place(pool, ns)
		Expect(at.Name).To(Equal(cephtest.RunPool()))
		Expect(at).NotTo(Equal(c.Place(pool, "")))
		Expect(c.Place(at.Name, at.NS)).To(Equal(at), "where a name of the zone's is may be said too")
		for _, of := range []string{cephtest.RunPool(), cephtest.RunDataPool()} {
			for _, elsewhere := range []string{"", ns, strings.TrimSuffix(at.NS, "."+pool+"/"+ns)} {
				Expect(fails(func() { c.Object(of, elsewhere, "o") })).To(ContainSubstring("this spec has no such namespace"), "%s:%s", of, elsewhere)
			}
		}
		Expect([]string{gateway.Name(), gateway.Namespace()}).To(Equal([]string{at.Name, at.NS}))
		Expect(c.PoolID(pool)).To(Equal(gateway.ID()))
		Expect(gateway.Write(ctx, "o", appending("a"), none)).Error().NotTo(HaveOccurred())
		Expect(c.Object(pool, ns, "o").Data).To(BeEquivalentTo("a"))
		Expect(c.Object(pool, "", "o")).To(BeNil())
	})

	Describe("of an object", func() {
		var mtime time.Time
		BeforeEach(func() { mtime = time.Date(2026, 12, 23, 1, 2, 3, 456_000_000, time.UTC) })

		It("reads back what it stored, more than one read of data and omap", func() {
			o := &cephstate.Object{
				Data: bytes.Repeat([]byte("0123456789"), 20_000), Mtime: mtime,
				Xattrs: map[string][]byte{"user.rgw.x": []byte("v"), "empty": {}}, Omap: map[string][]byte{"\x801000_k": []byte("i")},
			}
			for i := range 2500 {
				o.Omap[fmt.Sprintf("k%04d", i)] = []byte(strconv.Itoa(i))
			}
			c.Store(pool, ns, "o", o)
			got := c.Object(pool, ns, "o")
			Expect(got.Version).NotTo(BeZero())
			Expect(got.Mtime).To(BeTemporally("==", mtime))
			Expect(bytes.Equal(got.Data, o.Data)).To(BeTrue(), "%d bytes", len(got.Data))
			Expect(got.Omap).To(Equal(o.Omap))
			Expect(got.Xattrs).To(HaveLen(2))
			Expect(got.Xattrs).To(HaveKeyWithValue("user.rgw.x", []byte("v")))
			Expect(got.Xattrs["empty"]).To(BeEmpty())
			Expect(c.Writes(pool, ns, "o")+c.Reads(pool, ns, "o")).To(BeZero(), "no gateway sent any of that")
		})

		It("puts data in place of all there was, and removes what is there", func() {
			c.Store(pool, ns, "o", &cephstate.Object{Data: []byte("long"), Xattrs: map[string][]byte{"x": []byte("v")}, Omap: map[string][]byte{"k": []byte("v")}})
			c.Put(pool, ns, "o", []byte("d"))
			c.Put(pool, ns, "p", nil)
			o := c.Object(pool, ns, "o")
			Expect(string(o.Data)).To(Equal("d"))
			Expect(o.Xattrs).To(BeEmpty())
			Expect(o.Omap).To(BeEmpty())
			Expect(c.Objects(pool, ns)).To(And(HaveLen(2), HaveKeyWithValue("p", HaveField("Data", BeEmpty()))))
			c.Remove(pool, ns, "o")
			Expect(fails(func() { c.Remove(pool, ns, "o") })).To(ContainSubstring("there is no object o to remove"))
			Expect(c.Object(pool, ns, "o")).To(BeNil())
			Expect(c.Objects(pool, "other")).To(BeEmpty())
		})

		It("changes what an edit changes and nothing else, the mtime included", func() {
			c.Store(pool, ns, "o", &cephstate.Object{
				Data: []byte("data"), Mtime: mtime,
				Xattrs: map[string][]byte{"same": []byte("s"), "gone": []byte("g"), "new": []byte("old")},
				Omap:   map[string][]byte{"same": []byte("s"), "gone": []byte("g"), "new": []byte("old")},
			})
			was := c.Object(pool, ns, "o")
			c.Edit(pool, ns, "o", func(o *cephstate.Object) {
				o.Data = []byte("d")
				for _, m := range []map[string][]byte{o.Xattrs, o.Omap} {
					delete(m, "gone")
					m["new"], m["added"] = []byte("n"), []byte("a")
				}
			})
			o := c.Object(pool, ns, "o")
			want := map[string][]byte{"same": []byte("s"), "new": []byte("n"), "added": []byte("a")}
			Expect(string(o.Data)).To(Equal("d"))
			Expect(o.Xattrs).To(Equal(want))
			Expect(o.Omap).To(Equal(want))
			Expect(o.Mtime).To(BeTemporally("==", mtime))
			Expect(o.Version).To(BeNumerically(">", was.Version))
			c.Edit(pool, ns, "o", func(o *cephstate.Object) { o.Data, o.Mtime = nil, mtime.Add(time.Hour) })
			o = c.Object(pool, ns, "o")
			Expect(o.Data).To(BeEmpty())
			Expect(o.Mtime).To(BeTemporally("==", mtime.Add(time.Hour)))
			c.Edit(pool, ns, "o", func(o *cephstate.Object) { o.Mtime = mtime })
			Expect(c.Object(pool, ns, "o").Mtime).To(BeTemporally("==", mtime), "the mtime alone")
			Expect(fails(func() { c.Edit(pool, ns, "none", func(*cephstate.Object) {}) })).To(ContainSubstring("there is no object none to edit"))
			Expect(fails(func() { c.Edit(pool, ns, "o", func(o *cephstate.Object) { delete(o.Xattrs, "wrong") }) })).
				To(ContainSubstring("the edit of o changes nothing"))
		})

		It("edits again when another writer comes between, and loses neither change", func(ctx SpecContext) {
			c.Put(pool, ns, "o", []byte("a"))
			runs := 0
			c.Edit(pool, ns, "o", func(o *cephstate.Object) {
				if runs++; runs == 1 {
					Expect(gateway.Write(ctx, "o", appending("b"), none)).Error().NotTo(HaveOccurred())
				}
				o.Data = append(o.Data, 'c')
			})
			Expect(string(c.Object(pool, ns, "o").Data)).To(Equal("abc"))
			Expect(runs).To(Equal(2))
		})

		It("fails a spec that changes an object it was given, and not one that changes a clone", func() {
			c.Store(pool, ns, "o", &cephstate.Object{Data: []byte("d"), Omap: map[string][]byte{"k": []byte("v")}})
			o := c.Object(pool, ns, "o")
			o.Clone().Omap["k"][0] = 'w'
			c.CheckGiven()
			for what, change := range map[string]func(){
				"an entry more": func() { o.Omap["l"] = nil },
				"a byte":        func() { o.Data[0] = 'e' },
				"an xattr more": func() { o.Xattrs["x"] = nil },
				"a value":       func() { o.Omap["k"][0] = 'w' },
				"the mtime":     func() { o.Mtime = o.Mtime.Add(1) },
			} {
				was := o.Clone()
				change()
				Expect(fails(c.CheckGiven)).To(ContainSubstring("use Edit"), what)
				*o = *was
				c.CheckGiven()
			}
			for _, o := range c.Objects(pool, ns) {
				o.Omap["l"] = nil
				Expect(fails(c.CheckGiven)).To(ContainSubstring("use Edit"), "one of a listing")
				delete(o.Omap, "l")
			}
		})

		It("finds, changes and removes the head of a key that starts with an underscore, by its locator", func(ctx SpecContext) {
			key := meta.ObjKey{Name: "_k"}
			oid, locator := "marker_"+key.OID(), "marker_"+key.Locator()
			head := gateway.WithLocator(locator)
			Expect(head.Write(ctx, oid, appending("a"), none)).Error().NotTo(HaveOccurred())
			Expect(c.Object(pool, ns, oid)).To(And(HaveField("Locator", locator), HaveField("Data", BeEquivalentTo("a"))))
			Expect(c.Objects(pool, ns)).To(HaveKeyWithValue(oid, HaveField("Locator", locator)))
			c.Edit(pool, ns, oid, func(o *cephstate.Object) { o.Xattrs["x"] = []byte("v") })
			stored := func() (string, error) {
				op := radosclient.NewReadOp()
				r := op.Read(0, 64)
				_, err := head.Read(ctx, oid, op, none)
				return string(r.Data), err
			}
			c.Put(pool, ns, oid, []byte("b"))
			Expect(stored()).To(Equal("b"))
			c.Remove(pool, ns, oid)
			Expect(stored()).Error().To(MatchError(radosclient.ErrNotFound))
			c.Store(pool, ns, oid, &cephstate.Object{Data: []byte("c"), Locator: locator})
			Expect(stored()).To(Equal("c"))
		})
	})

	Describe("of what a gateway sends", func() {
		It("runs a function before each write, on the object as it is, and stores what that changes first", func(ctx SpecContext) {
			var seen []string
			c.BeforeWrite(pool, ns, "o", func(o *cephstate.Object) {
				if o == nil {
					seen = append(seen, "none")
					return
				}
				seen = append(seen, string(o.Data))
				o.Data = append(o.Data, '-')
			})
			for _, data := range []string{"a", "b"} {
				Expect(gateway.Write(ctx, "o", appending(data), none)).Error().NotTo(HaveOccurred())
			}
			Expect(gateway.Write(ctx, "p", appending("p"), none)).Error().NotTo(HaveOccurred())
			Expect(seen).To(Equal([]string{"none", "a"}))
			Expect(string(c.Object(pool, ns, "o").Data)).To(Equal("a-b"))
			c.BeforeWrite(pool, ns, "o", func(*cephstate.Object) {
				c.BeforeWrite(pool, ns, "o", nil)
				c.Remove(pool, ns, "o")
			})
			for _, data := range []string{"c", "d"} {
				Expect(gateway.Write(ctx, "o", appending(data), none)).Error().NotTo(HaveOccurred())
			}
			Expect(string(c.Object(pool, ns, "o").Data)).To(Equal("cd"), "the function took itself away")
		})

		It("runs a function after each write that succeeded, and before each read", func(ctx SpecContext) {
			var seen []string
			c.AfterWrite(pool, ns, "o", func() { seen = append(seen, "after "+string(c.Object(pool, ns, "o").Data)) })
			c.BeforeRead(pool, ns, "o", func() {
				seen = append(seen, "read")
				c.Put(pool, ns, "o", []byte("r"))
			})
			Expect(gateway.Write(ctx, "o", appending("a"), none)).Error().NotTo(HaveOccurred())
			excl := radosclient.NewWriteOp()
			excl.Create(true)
			_, err := gateway.Write(ctx, "o", excl, none)
			Expect(err).To(MatchError(radosclient.ErrExists))
			op := radosclient.NewReadOp()
			r := op.Read(0, 64)
			Expect(gateway.Read(ctx, "o", op, none)).Error().NotTo(HaveOccurred())
			Expect(string(r.Data)).To(Equal("r"))
			Expect(seen).To(Equal([]string{"after a", "read"}))
			c.AfterWrite(pool, ns, "o", nil)
			c.BeforeRead(pool, ns, "o", nil)
			Expect(gateway.Write(ctx, "o", appending("b"), none)).Error().NotTo(HaveOccurred())
			op = radosclient.NewReadOp()
			op.Stat()
			Expect(gateway.Read(ctx, "o", op, none)).Error().NotTo(HaveOccurred())
			Expect(seen).To(HaveLen(2))
		})

		It("fails the spec one of whose functions never ran, unless it may not", func(ctx SpecContext) {
			idle := func(*cephstate.Object) {}
			c.BeforeWrite(pool, ns, "o", idle)
			Expect(gateway.Write(ctx, "o", appending("a"), none)).Error().NotTo(HaveOccurred())
			c.CheckHung()

			for name, hang := range map[string]func(oid string){
				"before write": func(oid string) { c.BeforeWrite(pool, ns, oid, idle) },
				"after write":  func(oid string) { c.AfterWrite(pool, ns, oid, func() {}) },
				"before read":  func(oid string) { c.BeforeRead(pool, ns, oid, func() {}) },
			} {
				hang(name)
				Expect(fails(c.CheckHung)).To(And(ContainSubstring("the one "+name+" of "+name), ContainSubstring("cephstate_integration_test.go:")))
				c.MayNotRun(pool, ns, name)
				c.CheckHung()
			}

			c.BeforeWrite(pool, ns, "two", idle)
			c.BeforeRead(pool, ns, "two", func() {})
			c.MayNotRun(pool, ns, "two")
			Expect(fails(c.CheckHung)).To(And(ContainSubstring("before write of two"), Not(ContainSubstring("before read of two"))), "it is said of one")
			Expect(gateway.Write(ctx, "two", appending("a"), none)).Error().NotTo(HaveOccurred())
			c.CheckHung()

			Expect(fails(func() { c.MayNotRun(pool, ns, "wrong") })).To(ContainSubstring("no function hangs on wrong"))
			excl := radosclient.NewWriteOp()
			excl.Create(true)
			c.AfterWrite(pool, ns, "o", func() {})
			_, err := gateway.Write(ctx, "o", excl, none)
			Expect(err).To(MatchError(radosclient.ErrExists))
			c.AfterWrite(pool, ns, "o", nil)
			Expect(fails(c.CheckHung)).To(ContainSubstring("after write of o"), "a write that failed is none, and ending it does not hide that")
			c.MayNotRun(pool, ns, "o")
		})

		It("counts the operations of an object, those that failed included, and orders the writes that did not", func(ctx SpecContext) {
			w := appending("a")
			w.SetMtime(time.Unix(7, 0))
			Expect(gateway.Write(ctx, "o", w, radosclient.OpFlagReturnVec)).Error().NotTo(HaveOccurred())
			excl := radosclient.NewWriteOp()
			excl.Create(true)
			_, err := gateway.Write(ctx, "o", excl, none)
			Expect(err).To(MatchError(radosclient.ErrExists))
			Expect(gateway.Write(ctx, "p", appending("p"), none)).Error().NotTo(HaveOccurred())
			Expect(gateway.Write(ctx, "o", appending("b"), none)).Error().NotTo(HaveOccurred())
			op := radosclient.NewReadOp()
			op.Stat()
			Expect(gateway.Read(ctx, "o", op, none)).Error().NotTo(HaveOccurred())
			Expect(gateway.Notify(ctx, "o", []byte("hello"), time.Second)).Error().NotTo(HaveOccurred())

			Expect([]int{c.Writes(pool, ns, "o"), c.Writes(pool, ns, "p"), c.Writes(pool, "", "o"), c.Reads(pool, ns, "o")}).To(Equal([]int{3, 1, 0, 1}))
			Expect(c.WriteOrder(pool, ns)).To(Equal([]string{"o", "p", "o"}))
			first := c.WritesTo(pool, ns, "o")[0]
			Expect(first.Steps()).To(Equal([]radosclient.Step{&radosclient.AppendStep{Data: []byte("a")}}))
			Expect(first.Flags()).To(Equal(radosclient.OpFlagReturnVec))
			mtime, ok := first.Mtime()
			Expect(ok).To(BeTrue())
			Expect(mtime).To(Equal(time.Unix(7, 0)))
			Expect(c.LastWrite(pool, ns, "o").Steps()).To(Equal([]radosclient.Step{&radosclient.AppendStep{Data: []byte("b")}}))
			Expect(c.LastRead(pool, ns, "o").Steps()).To(HaveLen(1))
			Expect(c.LastWrite(pool, ns, "none").Steps()).To(BeEmpty())
			Expect(c.Notifies(pool, ns, "o")).To(Equal([][]byte{[]byte("hello")}))
			c.ResetCounters()
			Expect(c.Writes(pool, ns, "o")).To(BeZero())
		})

		It("refuses the next write or read with an error Ceph gives any operation, and with no other", func(ctx SpecContext) {
			c.FailNextWrite(pool, ns, "o", syscall.EIO)
			c.FailNextRead(pool, ns, "o", syscall.ETIMEDOUT)
			Expect(gateway.Write(ctx, "p", appending("a"), none)).Error().NotTo(HaveOccurred())
			Expect(gateway.Write(ctx, "o", appending("a"), none)).Error().To(MatchError(ContainSubstring(syscall.EIO.Error())))
			Expect(c.Object(pool, ns, "o")).To(BeNil(), "it was not sent")
			Expect(gateway.Read(ctx, "o", radosclient.NewReadOp(), none)).Error().To(MatchError(radosclient.ErrTimedOut))
			Expect(gateway.Write(ctx, "o", appending("b"), none)).Error().NotTo(HaveOccurred())
			Expect(fails(func() { c.FailNextWrite(pool, ns, "o", syscall.ENOENT) })).To(ContainSubstring("let Ceph give it"))
		})

		It("lets a function refuse the very write it runs before", func(ctx SpecContext) {
			c.BeforeWrite(pool, ns, "o", func(*cephstate.Object) { c.FailNextWrite(pool, ns, "o", syscall.EIO) })
			Expect(gateway.Write(ctx, "o", appending("a"), none)).Error().To(HaveOccurred())
			Expect(c.WriteOrder(pool, ns)).To(BeEmpty())
		})

		It("gives a pick of the tap an object by the zone's name for its pool", func(ctx SpecContext) {
			c.On(cephtap.Writes, c.At(pool, ns, "o")).LoseReply()
			Expect(gateway.Write(ctx, "p", appending("a"), none)).Error().NotTo(HaveOccurred())
			Expect(gateway.Write(ctx, "o", appending("a"), none)).Error().To(MatchError(radosclient.ErrTimedOut))
			Expect(string(c.Object(pool, ns, "o").Data)).To(Equal("a"))
		})
	})

	Describe("of a bucket index shard", func() {
		const shard = ".dir.id.0"
		main := func(n uint64) map[uint8]rgwcls.CategoryStats {
			return map[uint8]rgwcls.CategoryStats{rgwcls.CategoryMain: {TotalSize: n, TotalSizeRounded: 4096, NumEntries: n, ActualSize: n}}
		}
		entry := func(name, instance string) rgwcls.DirEntry {
			e := rgwcls.NewDirEntry()
			e.Key, e.Exists = rgwcls.ObjKey{Name: name, Instance: instance}, true
			e.Meta = rgwcls.DirEntryMeta{Category: rgwcls.CategoryMain, Size: 1, AccountedSize: 1, ETag: "e", Mtime: time.Unix(7, 0).UTC(), Owner: "alice"}
			return e
		}

		It("writes a header through the class and reads it back, its version as far as the class can count", func() {
			h := rgwcls.DirHeader{Ver: 9, Stats: main(3), TagTimeout: 5, NewInstance: rgwcls.InstanceEntry{ReshardStatus: 1}}
			c.PutShard(pool, ns, shard, h)
			Expect(c.Header(pool, ns, shard)).To(Equal(h))
			c.PutEntry(pool, ns, shard, "k", entry("k", ""))
			c.PutHeader(pool, ns, shard, rgwcls.DirHeader{Stats: main(1)})
			Expect(c.Header(pool, ns, shard)).To(And(HaveField("Stats", main(1)), HaveField("TagTimeout", BeZero()), HaveField("NewInstance", BeZero())))
			Expect(c.Object(pool, ns, shard).Omap).To(HaveLen(1), "PutHeader keeps the entries")
			c.PutShard(pool, ns, shard, rgwcls.DirHeader{})
			Expect(c.Header(pool, ns, shard).Stats).To(BeEmpty())
			Expect(c.Object(pool, ns, shard).Omap).To(BeEmpty(), "PutShard does not")
			Expect(fails(func() { c.PutHeader(pool, ns, "wrong", rgwcls.DirHeader{}) })).To(ContainSubstring("no index shard wrong"))
			Expect(c.Object(pool, ns, "wrong")).To(BeNil())
			Expect(fails(func() { c.PutShard(pool, ns, shard, rgwcls.DirHeader{MaxMarker: "m"}) })).To(ContainSubstring("the class sets the rest"))
			Expect(fails(func() { c.PutShard(pool, ns, shard, rgwcls.DirHeader{Ver: 1}) })).To(ContainSubstring("the class has counted more"))
		})

		It("reads the entries the class wrote for a version, and writes the same ones", func(ctx SpecContext) {
			r := c.Release()
			exec := func(oid string, build func(w *radosclient.WriteOp)) {
				GinkgoHelper()
				w := radosclient.NewWriteOp()
				build(w)
				Expect(gateway.Write(ctx, oid, w, none)).Error().NotTo(HaveOccurred())
			}
			c.PutShard(pool, ns, shard, rgwcls.DirHeader{})
			for i, instance := range []string{"v1", "v2"} {
				key := rgwcls.ObjKey{Name: "k", Instance: instance}
				exec(shard, func(w *radosclient.WriteOp) {
					rgwcls.BucketPrepareOp(w, rgwcls.PrepareOp{Op: rgwcls.OpAdd, Key: key, Tag: "t"}, r)
				})
				exec(shard, func(w *radosclient.WriteOp) {
					rgwcls.BucketCompleteOp(w, rgwcls.CompleteOp{
						Op: rgwcls.OpAdd, Key: key, Tag: "t", Ver: rgwcls.EntryVer{Pool: c.PoolID(pool), Epoch: 1}, Meta: entry("k", instance).Meta,
						BILogFlags: rgwcls.BILogFlagVersionedOp,
					}, r)
				})
				exec(shard, func(w *radosclient.WriteOp) {
					rgwcls.LinkOLH(w, rgwcls.LinkOLHOp{Key: key, OLHTag: "olh", OpTag: "op", OLHEpoch: uint64(i) + 2}, r)
				})
			}

			for _, instance := range []string{"v1", "v2"} {
				en, ok := c.InstanceEntry(pool, ns, shard, rgwcls.ObjKey{Name: "k", Instance: instance})
				Expect(ok).To(BeTrue())
				Expect(en).To(And(HaveField("Key.Instance", instance), HaveField("Meta.ETag", "e"), HaveField("Ver.Pool", c.PoolID(pool))))
			}
			list := c.ListEntries(pool, ns, shard, "k")
			Expect(list).To(HaveExactElements(HaveField("Key.Instance", "v2"), HaveField("Key.Instance", "v1")))
			olh, ok := c.OLHEntry(pool, ns, shard, "k")
			Expect(ok).To(BeTrue())
			Expect(olh).To(And(HaveField("Key.Instance", "v2"), HaveField("Tag", "olh"), HaveField("PendingLog", HaveLen(2))))
			stats := c.Header(pool, ns, shard)
			Expect(stats.Stats[rgwcls.CategoryMain].NumEntries).To(BeEquivalentTo(2))
			Expect(c.InstanceEntry(pool, ns, shard, rgwcls.ObjKey{Name: "k", Instance: "v3"})).Error().To(BeFalse())
			Expect(c.OLHEntry(pool, ns, shard, "none")).Error().To(BeFalse())
			Expect(c.ListEntries(pool, ns, shard, "none")).To(BeEmpty())

			c.Edit(pool, ns, shard, func(o *cephstate.Object) { o.Xattrs["x"] = []byte("v") })
			c.CopyShard(pool, ns, shard, "copy")
			was, copied := c.Object(pool, ns, shard), c.Object(pool, ns, "copy")
			Expect(copied.Omap).To(Equal(was.Omap))
			Expect(copied.Xattrs).To(Equal(was.Xattrs))
			Expect(c.Header(pool, ns, "copy").Stats).To(Equal(stats.Stats))

			c.PutShard(pool, ns, "written", rgwcls.DirHeader{})
			for key, en := range map[string]cephstate.Encoder{
				rgwcls.InstanceIndexKey(list[0].Key, false):              must(c.InstanceEntry(pool, ns, shard, list[0].Key)),
				rgwcls.OLHDataKey("k"):                                   olh,
				rgwcls.ListIndexKey(list[0].Key, list[0].VersionedEpoch): list[0],
			} {
				c.PutEntry(pool, ns, "written", key, en)
				Expect(c.Object(pool, ns, "written").Omap).To(HaveKeyWithValue(key, was.Omap[key]))
			}
			Expect(c.ListEntries(pool, ns, "written", "k")).To(Equal(list[:1]))
			exec("written", func(w *radosclient.WriteOp) {
				rgwcls.UnlinkInstance(w, rgwcls.UnlinkInstanceOp{Key: list[0].Key, OLHTag: "", OpTag: "op3"}, r)
			})
			Expect(c.ListEntries(pool, ns, "written", "k")).To(BeEmpty(), "the class takes an entry it did not write for its own")
			c.RemoveEntry(pool, ns, "written", rgwcls.OLHDataKey("k"))
			Expect(c.OLHEntry(pool, ns, "written", "k")).Error().To(BeFalse())
			Expect(fails(func() { c.PutEntry(pool, ns, "none", "k", olh) })).To(ContainSubstring("writing none"))
			Expect(fails(func() { c.RemoveEntry(pool, ns, "written", "wrong") })).To(ContainSubstring("there is no such entry to remove"))
			for what, read := range map[string]func(){
				"an entry":             func() { c.Entry(pool, ns, "none", "k") },
				"an instance entry":    func() { c.InstanceEntry(pool, ns, "none", rgwcls.ObjKey{Name: "k"}) },
				"an OLH entry":         func() { c.OLHEntry(pool, ns, "none", "k") },
				"the list entries":     func() { c.ListEntries(pool, ns, "none", "k") },
				"the pending entries":  func() { c.PendingEntries(pool, ns, "none") },
				"the header":           func() { c.Header(pool, ns, "none") },
				"an entry to take out": func() { c.RemoveEntry(pool, ns, "none", "k") },
			} {
				Expect(fails(read)).To(ContainSubstring("there is no index shard none"), what)
			}
		})
	})

	It("reads a garbage collection queue, oldest first, past one reply", func(ctx SpecContext) {
		const queued = 1500
		r := c.Release()
		Expect(c.GCEntries(pool, ns, "gc.0")).To(BeEmpty())
		c.Put(pool, ns, "gc.0", nil)
		Expect(c.GCEntries(pool, ns, "gc.0")).To(BeEmpty())
		init := radosclient.NewWriteOp()
		init.Create(false)
		gc.QueueInit(init, 1<<20, 50, r)
		Expect(gateway.Write(ctx, "gc.0", init, none)).Error().NotTo(HaveOccurred())
		w := radosclient.NewWriteOp()
		info := func(i int) rgwcls.GCObjInfo {
			return rgwcls.GCObjInfo{Tag: "tag" + strconv.Itoa(i), Chain: []rgwcls.GCObj{{Pool: "p", Key: rgwcls.ObjKey{Name: "o"}}}}
		}
		gc.QueueEnqueue(w, 3600, info(0), r)
		Expect(gateway.Write(ctx, "gc.0", w, none)).Error().NotTo(HaveOccurred())
		for i := 1; i < queued; i++ {
			c.Apply(pool, ns, "gc.0", func(w *radosclient.WriteOp, r denc.Release) { gc.QueueEnqueue(w, 3600, info(i), r) })
		}
		got := c.GCEntries(pool, ns, "gc.0")
		Expect(got).To(HaveLen(queued))
		for i, en := range got {
			Expect(en).To(And(HaveField("Tag", info(i).Tag), HaveField("Chain", info(i).Chain)))
		}
	})

	It("reads who holds a lock, until it expires", func(ctx SpecContext) {
		Expect(c.Locks(pool, ns, "o", "l")).To(BeEmpty())
		Expect(gateway.LockShared(ctx, "o", "l", "short", "tag", "", time.Second, 0)).To(Succeed())
		Expect(gateway.LockShared(ctx, "o", "l", "long", "tag", "", time.Minute, 0)).To(Succeed())
		client := fmt.Sprintf("client.%d", cephlink.Cluster().InstanceID())
		cookies := func() []string {
			var out []string
			for _, l := range c.Locks(pool, ns, "o", "l") {
				Expect(l.Client).To(Equal(client))
				out = append(out, l.Cookie)
			}
			return out
		}
		Expect(cookies()).To(ContainElement("long"))
		Eventually(ctx, cookies).WithTimeout(10 * time.Second).WithPolling(100 * time.Millisecond).Should(Equal([]string{"long"}))
	})

	It("reads each usage record once, by hour, user and bucket", func(ctx SpecContext) {
		usage := func(owner, payer, bucket string, epoch uint64) rgwcls.UsageLogEntry {
			data := rgwcls.UsageData{Ops: 1, SuccessfulOps: 1}
			return rgwcls.UsageLogEntry{Owner: owner, Payer: payer, Bucket: bucket, Epoch: epoch, TotalUsage: data, UsageMap: map[string]rgwcls.UsageData{"put_obj": data}}
		}
		w := radosclient.NewWriteOp()
		rgwcls.UsageLogAdd(w, rgwcls.UsageLogInfo{Entries: []rgwcls.UsageLogEntry{
			usage("bob", "", "b", 7200), usage("alice", "zoe", "b", 3600), usage("alice", "", "c", 3600), usage("alice", "", "b", 3600),
		}}, c.Release())
		Expect(gateway.Write(ctx, "usage.0", w, none)).Error().NotTo(HaveOccurred())
		record := func(owner, payer, bucket string, epoch int) gomegatypes.GomegaMatcher {
			return And(HaveField("Owner", owner), HaveField("Payer", payer), HaveField("Bucket", bucket), HaveField("Epoch", BeEquivalentTo(epoch)))
		}
		Expect(c.UsageEntries(pool, ns, "usage.0")).To(HaveExactElements(
			record("alice", "", "b", 3600), record("alice", "", "c", 3600), record("alice", "zoe", "b", 3600), record("bob", "", "b", 7200),
		))
		Expect(c.UsageEntries(pool, ns, "usage.1")).To(BeEmpty())
	})

	It("reads an object as one version of it while a gateway writes it", func(ctx SpecContext) {
		const keys = 3000
		full := func(v string) *radosclient.WriteOp {
			kv := make(map[string][]byte, keys)
			for i := range keys {
				kv[fmt.Sprintf("k%04d", i)] = []byte(v)
			}
			w := radosclient.NewWriteOp()
			w.OmapSet(kv)
			return w
		}
		Expect(gateway.Write(ctx, "o", full("0"), none)).Error().NotTo(HaveOccurred())
		start := time.Now()
		c.Object(pool, ns, "o")
		oneRead := time.Since(start)
		writing, stop := context.WithCancel(ctx)
		done := make(chan struct{})
		go func() {
			defer GinkgoRecover()
			defer close(done)
			for i := 1; writing.Err() == nil; i++ {
				Expect(gateway.Write(ctx, "o", full(strconv.Itoa(i)), none)).Error().NotTo(HaveOccurred())
				time.Sleep(max(5*time.Millisecond, 2*oneRead)) //nolint:forbidigo // leaves room for a whole read, on a busy cluster too
			}
		}()
		for range 20 {
			o := c.Object(pool, ns, "o")
			Expect(o.Omap).To(HaveLen(keys))
			for k, v := range o.Omap {
				if !bytes.Equal(v, o.Omap["k0000"]) {
					Fail(fmt.Sprintf("%s is of write %s and k0000 of write %s", k, v, o.Omap["k0000"]))
				}
			}
		}
		stop()
		<-done
	})
})

func must[T any](v T, ok bool) T {
	GinkgoHelper()
	Expect(ok).To(BeTrue())
	return v
}
