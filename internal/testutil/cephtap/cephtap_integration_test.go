//go:build integration

package cephtap_test

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"sync"
	"syscall"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jhoblitt/rgw-go/internal/cls/lock"
	"github.com/jhoblitt/rgw-go/internal/cls/version"
	"github.com/jhoblitt/rgw-go/internal/denc"
	"github.com/jhoblitt/rgw-go/internal/meta"
	"github.com/jhoblitt/rgw-go/internal/radosclient"
	"github.com/jhoblitt/rgw-go/internal/radosclient/goceph"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephlink"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephtap"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephtest"
)

const none = radosclient.OpFlagNone

// errOf is the error an errno and a client's name for the operation make.
func errOf(errno syscall.Errno, name string) *radosclient.Error {
	return &radosclient.Error{Errno: int32(errno), Op: name}
}

// connect is a connection of the spec's own.
func connect(ctx context.Context) radosclient.Cluster {
	GinkgoHelper()
	c, err := goceph.Connect(ctx, cephlink.Config())
	Expect(err).NotTo(HaveOccurred())
	DeferCleanup(c.Close)
	return c
}

var _ = Describe("a tap on a real cluster", cephtest.CheckCluster, func() {
	var (
		at      meta.Pool
		cluster radosclient.Cluster
		tap     *cephtap.Tap
		direct  radosclient.Pool // the real client's
		pool    radosclient.Pool // the tap's, on the same namespace
	)
	BeforeEach(func(ctx SpecContext) {
		cluster = cephlink.Cluster()
		at = meta.Pool{Name: cephtest.RunPool(), NS: cephlink.Namespace()}
		var err error
		direct, err = cluster.Pool(ctx, at.Name, at.NS)
		Expect(err).NotTo(HaveOccurred())
		DeferCleanup(direct.Close)
		tap = cephtap.New(cluster)
		pool, err = tap.Pool(ctx, at.Name, at.NS)
		Expect(err).NotTo(HaveOccurred())
		DeferCleanup(pool.Close)
	})

	appending := func(data string) *radosclient.WriteOp {
		op := radosclient.NewWriteOp()
		op.Append([]byte(data))
		return op
	}
	// stored is oid's data as the cluster has it, read past the tap, and "-"
	// for no object.
	stored := func(ctx context.Context, oid string) string {
		GinkgoHelper()
		op := radosclient.NewReadOp()
		r := op.Read(0, 64)
		_, err := direct.Read(ctx, oid, op, none)
		if errors.Is(err, radosclient.ErrNotFound) {
			return "-"
		}
		Expect(err).NotTo(HaveOccurred())
		return string(r.Data)
	}
	put := func(ctx context.Context, oid, data string) uint64 {
		GinkgoHelper()
		op := radosclient.NewWriteOp()
		op.WriteFull([]byte(data))
		op.SetXattr("x", []byte("attr"))
		op.OmapSet(map[string][]byte{"k": []byte("v")})
		ver, err := direct.Write(ctx, oid, op, none)
		Expect(err).NotTo(HaveOccurred())
		return ver
	}

	Describe("that nothing has picked", func() {
		It("gives each operation's answer as the client gave it", func(ctx SpecContext) {
			ver := put(ctx, "o", "data")
			type answer struct {
				Ver                          uint64
				Err                          error
				Read                         radosclient.ReadResult
				Stat                         radosclient.StatResult
				Xattrs                       radosclient.XattrsResult
				Omap, ByKeys                 radosclient.OmapResult
				Keys                         radosclient.OmapKeysResult
				Out                          []byte
				Rval                         int32
				ExecErr                      error
				WriteVer, FailedVer, GoneVer uint64
				WriteErr, FailedErr, GoneErr error
			}
			ask := func(p radosclient.Pool, name string) (a answer) {
				op := radosclient.NewReadOp()
				st, r, x, om, bk, ks, ex := op.Stat(), op.Read(1, 2), op.GetXattrs(), op.OmapGetVals("", "", 10),
					op.OmapGetValsByKeys([]string{"k"}), op.OmapGetKeys("", 10), op.Exec("version", "read", nil)
				a.Ver, a.Err = p.Read(ctx, "o", op, none)
				a.Read, a.Stat, a.Xattrs, a.Omap, a.ByKeys, a.Keys = *r, *st, *x, *om, *bk, *ks
				a.Out, a.Rval, a.ExecErr = ex.Reply()
				w := appending("w")
				w.SetMtime(time.Unix(1000, 0))
				a.WriteVer, a.WriteErr = p.Write(ctx, name, w, none)
				excl := radosclient.NewWriteOp()
				excl.Create(true)
				a.FailedVer, a.FailedErr = p.Write(ctx, "o", excl, none)
				rm := radosclient.NewWriteOp()
				rm.Remove()
				a.GoneVer, a.GoneErr = p.Write(ctx, "gone", rm, none)
				return a
			}
			tap.Record() // the copies it keeps are apart from the answers
			want, got := ask(direct, "d"), ask(pool, "t")
			Expect(want.Err).NotTo(HaveOccurred())
			Expect(string(want.Read.Data)).To(Equal("at"))
			Expect(want.Ver).To(Equal(ver))
			Expect(want.FailedErr).To(MatchError(radosclient.ErrExists))
			Expect(want.FailedVer).To(Equal(ver), "a failed write's answer carries the object's version")
			Expect(want.GoneErr).To(MatchError(radosclient.ErrNotFound))
			// These two come from placement groups that other writes move on.
			Expect(got.WriteVer).NotTo(BeZero())
			got.WriteVer, got.GoneVer = want.WriteVer, want.GoneVer
			Expect(got).To(Equal(want))
			Expect(stored(ctx, "t")).To(Equal("w"))
		})

		It("passes on each operation's steps and flags", func(ctx SpecContext) {
			put(ctx, "o", "data")
			under := cephtap.New(cluster)
			sent := under.Record()
			p := must(cephtap.New(under).Pool(ctx, at.Name, at.NS))
			DeferCleanup(p.Close)
			op := radosclient.NewReadOp()
			op.Read(1, 2)
			Expect(p.Read(ctx, "o", op, radosclient.OpFlagReturnVec|radosclient.OpFlagBalanceReads)).Error().NotTo(HaveOccurred())
			Expect(p.Write(ctx, "o", appending("w"), radosclient.OpFlagReturnVec)).Error().NotTo(HaveOccurred())
			ops := sent.Ops()
			Expect(ops).To(HaveLen(2))
			Expect(ops[0].Flags).To(Equal(radosclient.OpFlagReturnVec | radosclient.OpFlagBalanceReads))
			Expect(ops[0].Steps()).To(HaveExactElements(And(HaveField("Offset", uint64(1)), HaveField("Length", uint64(2)))))
			Expect(ops[1].Flags).To(Equal(radosclient.OpFlagReturnVec))
			Expect(ops[1].Steps()).To(Equal([]radosclient.Step{&radosclient.AppendStep{Data: []byte("w")}}))
		})

		It("passes on a lock's every argument", func(ctx SpecContext) {
			put(ctx, "o", "")
			info := func(name string) (i lock.Info, held lock.LockerInfo) {
				GinkgoHelper()
				op := radosclient.NewReadOp()
				res := lock.GetInfo(op, name, denc.Squid)
				Expect(direct.Read(ctx, "o", op, none)).Error().NotTo(HaveOccurred())
				i, err := res.Info()
				Expect(err).NotTo(HaveOccurred())
				Expect(i.Lockers).To(HaveLen(1))
				for _, held = range i.Lockers {
				}
				return i, held
			}
			Expect(pool.LockExclusive(ctx, "o", "ex", "c", "why", time.Hour, 0)).To(Succeed())
			_, held := info("ex")
			Expect(held.Description).To(Equal("why"))
			Expect(held.Expiration).NotTo(BeZero(), "a lock without a duration never ends")
			Expect(pool.LockExclusive(ctx, "o", "ex", "c", "why", time.Hour, 0)).To(MatchError(radosclient.ErrExists))
			Expect(pool.LockExclusive(ctx, "o", "ex", "c", "why", time.Hour, radosclient.LockRenew)).To(Succeed())
			Expect(pool.LockShared(ctx, "o", "sh", "c", "tag", "desc", time.Hour, 0)).To(Succeed())
			shared, held := info("sh")
			Expect([]any{shared.Tag, held.Description, held.Expiration.IsZero()}).To(Equal([]any{"tag", "desc", false}))
			Expect(pool.LockShared(ctx, "o", "sh", "c", "tag", "desc", time.Hour, radosclient.LockRenew)).To(Succeed())
		})

		It("passes on a listing's token and limit", func(ctx SpecContext) {
			for _, oid := range []string{"a", "b", "c"} {
				put(ctx, oid, "")
			}
			pages := func(p radosclient.Pool) (all [][]string) {
				for token, more := "", true; more; {
					var page []string
					var err error
					token, more, err = p.ListObjectsFrom(ctx, token, 1, func(oid, _ string) error {
						page = append(page, oid)
						return nil
					})
					Expect(err).NotTo(HaveOccurred())
					all = append(all, page)
					Expect(len(all)).To(BeNumerically("<", 10), "a listing that does not end")
				}
				return all
			}
			got := pages(pool)
			Expect(got).To(Equal(pages(direct)))
			Expect(slices.Concat(got...)).To(ConsistOf("a", "b", "c"))
		})

		It("passes on a notify's timeout", func(ctx SpecContext) {
			put(ctx, "o", "")
			release := make(chan struct{})
			w, err := direct.Watch(ctx, "o", func(uint64, uint64, []byte) { <-release })
			Expect(err).NotTo(HaveOccurred())
			DeferCleanup(w.Close)
			defer close(release)
			start := time.Now()
			_, err = pool.Notify(ctx, "o", nil, time.Second)
			Expect(err).To(MatchError(radosclient.ErrTimedOut))
			Expect(time.Since(start)).To(BeNumerically("<", 5*time.Second), "the client's own timeout is 10 s")
		})

		It("is the client's pool and connection in everything else", func(ctx SpecContext) {
			Expect([]any{pool.ID(), pool.Name(), pool.Namespace()}).To(Equal([]any{direct.ID(), at.Name, at.NS}))
			ended, cancel := context.WithCancel(ctx)
			cancel()
			Expect(pool.RequiredAlignment(ended)).Error().To(MatchError(context.Canceled))
			Expect(must(pool.RequiredAlignment(ctx))).To(Equal(must(direct.RequiredAlignment(ctx))))

			Expect(must(tap.FSID())).To(Equal(must(cluster.FSID())))
			Expect(tap.InstanceID()).To(Equal(cluster.InstanceID()))
			Expect(must(tap.ConfigGet("mon_host"))).To(Equal(must(cluster.ConfigGet("mon_host"))))
			Expect(must(tap.RequiredOSDRelease(ctx))).To(Equal(must(cluster.RequiredOSDRelease(ctx))))
			cmd := []byte(`{"prefix":"osd pool ls","format":"json"}`)
			out, _, err := tap.MonCommand(ctx, cmd)
			Expect(err).NotTo(HaveOccurred())
			Expect(out).To(ContainSubstring(at.Name))

			Expect(pool.Close()).To(Succeed())
			Expect(pool.Write(ctx, "o", appending("a"), none)).Error().To(MatchError(radosclient.ErrClosed))
			own := connect(ctx)
			Expect(cephtap.New(own).Close()).To(Succeed())
			Expect(own.Pool(ctx, at.Name, at.NS)).Error().To(MatchError(radosclient.ErrClosed))
		})

		It("sends nothing once the caller's context has ended, and says so to no pick", func(ctx SpecContext) {
			arm := tap.On(cephtap.Writes).LoseReply()
			log := tap.Record()
			ended, cancel := context.WithCancel(ctx)
			cancel()
			Expect(pool.Write(ended, "o", appending("a"), none)).Error().To(MatchError(context.Canceled))
			Expect(stored(ctx, "o")).To(Equal("-"))
			Expect(arm.Hits()).To(BeZero())
			Expect(log.Ops()).To(BeEmpty())
			Expect(pool.Write(ctx, "o", appending("a"), none)).Error().To(MatchError(radosclient.ErrTimedOut))
		})

		It("keeps a locator, watches, notifies, locks and lists", func(ctx SpecContext) {
			log := tap.Record()
			at7 := pool.WithLocator("loc")
			Expect(at7.Write(ctx, "o", appending("located"), none)).Error().NotTo(HaveOccurred())
			Expect(stored(ctx, "o")).To(Equal("-"), "the object is where its locator places it")
			var listed []string
			Expect(pool.ListObjects(ctx, func(oid, loc string) error {
				listed = append(listed, oid+"@"+loc)
				return nil
			})).To(Succeed())
			Expect(listed).To(Equal([]string{"o@loc"}))
			next, more, err := pool.ListObjectsFrom(ctx, "", 1, func(string, string) error { return nil })
			Expect(err).NotTo(HaveOccurred())
			wantNext, wantMore, err := direct.ListObjectsFrom(ctx, "", 1, func(string, string) error { return nil })
			Expect(err).NotTo(HaveOccurred())
			Expect([]any{next, more}).To(Equal([]any{wantNext, wantMore}))

			put(ctx, "w", "")
			heard := make(chan string, 1)
			w, err := pool.Watch(ctx, "w", func(_, _ uint64, payload []byte) { heard <- string(payload) })
			Expect(err).NotTo(HaveOccurred())
			acks, err := pool.Notify(ctx, "w", []byte("hello"), 5*time.Second)
			Expect(err).NotTo(HaveOccurred())
			Expect(acks).To(HaveLen(1))
			Expect(heard).To(Receive(Equal("hello")))
			Expect(w.Close()).To(Succeed())

			Expect(pool.LockExclusive(ctx, "w", "l", "c", "", time.Minute, 0)).To(Succeed())
			lockers, err := pool.ListLockers(ctx, "w", "l")
			Expect(err).NotTo(HaveOccurred())
			Expect(lockers).To(Equal(must(direct.ListLockers(ctx, "w", "l"))))
			Expect(pool.LockExclusive(ctx, "w", "l", "other", "", time.Minute, 0)).To(HaveOccurred())
			Expect(pool.Unlock(ctx, "w", "l", "c")).To(Succeed())
			Expect(pool.LockShared(ctx, "w", "l", "c", "tag", "", time.Minute, 0)).To(Succeed())
			Expect(pool.BreakLock(ctx, "w", "l", lockers[0].Client, "c")).To(Succeed())

			Expect(tap.Pool(ctx, "no-such-pool", "")).Error().To(MatchError(radosclient.ErrNotFound))
			var kinds []cephtap.Kind
			for _, o := range log.Ops() {
				kinds = append(kinds, o.Kind)
				Expect(o.Pool).To(Equal(at))
				Expect(o.Sent).To(Equal(1), "%s", o.Kind)
			}
			Expect(kinds).To(Equal([]cephtap.Kind{
				cephtap.KindWrite, cephtap.KindList, cephtap.KindList, cephtap.KindWatch, cephtap.KindNotify, cephtap.KindLockExclusive,
				cephtap.KindListLockers, cephtap.KindLockExclusive, cephtap.KindUnlock, cephtap.KindLockShared, cephtap.KindBreakLock,
			}))
			Expect(log.Ops()[0].Locator).To(Equal("loc"))
			Expect(string(log.Ops()[4].Payload)).To(Equal("hello"))
		})
	})

	Describe("told to refuse", func() {
		It("keeps a write from the cluster, and gives the error and nothing else", func(ctx SpecContext) {
			arm := tap.On(cephtap.Writes, cephtap.Object("o")).Refuse(cephtap.EPERM)
			Expect(pool.Write(ctx, "other", appending("a"), none)).Error().NotTo(HaveOccurred(), "an operation it did not pick")
			op := appending("a")
			ex := op.Exec("version", "set", nil)
			ver, err := pool.Write(ctx, "o", op, none)
			Expect(err).To(Equal(errOf(syscall.EPERM, `write "o"`)))
			Expect(ver).To(BeZero())
			out, rval, xerr := ex.Reply()
			Expect([]any{out, rval, xerr}).To(Equal([]any{[]byte(nil), -int32(syscall.EPERM), nil}), "a class's output is data")
			Expect(ex.Bytes()).Error().To(MatchError(radosclient.ErrPermission))
			Expect(stored(ctx, "o")).To(Equal("-"), "the refused write did not land")
			Expect(arm.Ops()).To(ConsistOf(HaveField("Sent", 0)))

			Expect(pool.Write(ctx, "o", appending("b"), none)).Error().NotTo(HaveOccurred(), "a pick takes one operation")
			Expect(stored(ctx, "o")).To(Equal("b"))
		})

		It("gives a read no data", func(ctx SpecContext) {
			put(ctx, "o", "data")
			tap.On(cephtap.Reads).Refuse(cephtap.EIO)
			op := radosclient.NewReadOp()
			st, r, x, om, bk, ks := op.Stat(), op.Read(0, 4), op.GetXattrs(), op.OmapGetVals("", "", 1), op.OmapGetValsByKeys([]string{"k"}), op.OmapGetKeys("", 1)
			want := errOf(syscall.EIO, `read "o"`)
			_, err := pool.Read(ctx, "o", op, none)
			Expect(err).To(Equal(want))
			Expect(*st).To(Equal(radosclient.StatResult{Err: want}))
			Expect(*r).To(Equal(radosclient.ReadResult{Err: want}))
			Expect(*x).To(Equal(radosclient.XattrsResult{Err: want}))
			Expect(*om).To(Equal(radosclient.OmapResult{Err: want}))
			Expect(*bk).To(Equal(radosclient.OmapResult{Err: want}))
			Expect(*ks).To(Equal(radosclient.OmapKeysResult{Err: want}))
		})

		It("keeps every other call from the cluster too", func(ctx SpecContext) {
			put(ctx, "o", "")
			tap.On().Every().Refuse(cephtap.EIO)
			eio := func(name string) OmegaMatcher { return Equal(errOf(syscall.EIO, name)) }
			Expect(pool.LockExclusive(ctx, "o", "l", "c", "", time.Minute, 0)).To(eio(`lock exclusive "o"`))
			Expect(must(direct.ListLockers(ctx, "o", "l"))).To(BeEmpty())
			Expect(pool.ListLockers(ctx, "o", "l")).Error().To(eio(`list lockers "o"`))
			Expect(pool.ListObjects(ctx, func(string, string) error {
				Fail("a refused listing named an object")
				return nil
			})).To(eio("list objects"))
			w, err := pool.Watch(ctx, "o", func(uint64, uint64, []byte) {})
			Expect(err).To(eio(`watch "o"`))
			Expect(w).To(BeNil())
			acks, err := pool.Notify(ctx, "o", nil, time.Second)
			Expect(err).To(eio(`notify "o"`))
			Expect(acks).To(BeNil())
		})

		It("takes the operations its count and its skip leave it, and passes the rest on", func(ctx SpecContext) {
			late := tap.On(cephtap.Writes).Skip(1).Times(2).Refuse(cephtap.EIO)
			later := tap.On(cephtap.Writes).Refuse(cephtap.EPERM)
			var got []string
			for i := range 5 {
				_, err := pool.Write(ctx, "o", appending(strconv.Itoa(i)), none)
				got = append(got, fmt.Sprint(errors.Is(err, radosclient.ErrPermission), err != nil))
			}
			Expect(got).To(Equal([]string{"true true", "false true", "false true", "false false", "false false"}),
				"the first goes to the later pick, the next two to the earlier one")
			Expect([]int{late.Hits(), later.Hits()}).To(Equal([]int{2, 1}))
			Expect(stored(ctx, "o")).To(Equal("34"))
		})

		It("gives no write a full pool's error but one that adds data", func(ctx SpecContext) {
			put(ctx, "o", "a")
			tap.On(cephtap.Is(cephtap.KindRead, cephtap.KindWrite)).Every().Refuse(cephtap.ENOSPC)
			adding := map[string]func(op *radosclient.WriteOp){
				"an append":     func(op *radosclient.WriteOp) { op.Append([]byte("b")) },
				"a write":       func(op *radosclient.WriteOp) { op.Write([]byte("b"), 1) },
				"a full write":  func(op *radosclient.WriteOp) { op.WriteFull([]byte("b")) },
				"a new object":  func(op *radosclient.WriteOp) { op.Create(false) },
				"one with more": func(op *radosclient.WriteOp) { op.SetXattr("x", nil); op.Append([]byte("b")) },
			}
			for name, build := range adding {
				op := radosclient.NewWriteOp()
				build(op)
				Expect(pool.Write(ctx, "o", op, none)).Error().To(MatchError(radosclient.ErrNoSpace), name)
			}
			Expect(stored(ctx, "o")).To(Equal("a"))

			failures := InterceptGomegaFailures(func() {
				stat := radosclient.NewReadOp()
				stat.Stat()
				Expect(pool.Read(ctx, "o", stat, none)).Error().NotTo(HaveOccurred())
				for _, build := range []func(op *radosclient.WriteOp){
					func(op *radosclient.WriteOp) { op.SetXattr("x", []byte("b")) },
					func(op *radosclient.WriteOp) { op.Append(nil) },
					func(op *radosclient.WriteOp) { op.WriteFull(nil) },
					func(op *radosclient.WriteOp) { op.Remove() },
				} {
					op := radosclient.NewWriteOp()
					build(op)
					Expect(pool.Write(ctx, "o", op, none)).Error().NotTo(HaveOccurred())
				}
			})
			Expect(failures).To(HaveLen(5))
			Expect(failures).To(HaveEach(ContainSubstring("which Ceph gives to a write that adds data")))
			Expect(stored(ctx, "o")).To(Equal("-"), "what Ceph would not have refused went to it")
		})

		It("counts out only what the pick matches", func(ctx SpecContext) {
			tap.On(cephtap.Writes, cephtap.Object("o")).Skip(1).Refuse(cephtap.EIO)
			Expect(pool.Write(ctx, "other", appending("a"), none)).Error().NotTo(HaveOccurred())
			Expect(pool.Write(ctx, "o", appending("a"), none)).Error().NotTo(HaveOccurred(), "the one it skips")
			_, err := pool.Write(ctx, "o", appending("b"), none)
			Expect(err).To(Equal(errOf(syscall.EIO, `write "o"`)))
		})

		It("closes a gateway's own connection at each of its writes in turn, until it has none left", func(ctx SpecContext) {
			const writes = 3
			var left []string
			k := 1
			for ; ; k++ {
				Expect(k).To(BeNumerically("<=", writes+1), "a sweep that does not end")
				t := cephtap.New(connect(ctx))
				p := must(t.Pool(ctx, at.Name, at.NS))
				death := t.On(cephtap.Writes).Skip(k - 1).MayTakeNone().
					Before(func(context.Context, cephtap.Op) { Expect(t.Direct.Close()).To(Succeed()) }).Send()
				oid := "g" + strconv.Itoa(k)
				var err error
				for i := range writes {
					if _, err = p.Write(ctx, oid, appending(strconv.Itoa(i)), none); err != nil {
						break
					}
				}
				left = append(left, stored(ctx, oid))
				if death.Hits() == 0 {
					Expect(err).NotTo(HaveOccurred(), "a gateway that lived")
					break
				}
				Expect(err).To(MatchError(radosclient.ErrClosed))
				Expect(p.Read(ctx, oid, radosclient.NewReadOp(), none)).Error().To(MatchError(radosclient.ErrClosed), "it is dead")
				Expect(p.Write(ctx, oid, appending("late"), none)).Error().To(MatchError(radosclient.ErrClosed))
				Expect(stored(ctx, oid)).To(Equal(left[len(left)-1]))
			}
			Expect(k).To(Equal(writes + 1))
			Expect(left).To(Equal([]string{"-", "0", "01", "012"}))
		})

		It("stops once disarmed", func(ctx SpecContext) {
			arm := tap.On(cephtap.In(at)).Every().Refuse(cephtap.EIO)
			for range 2 {
				Expect(pool.Write(ctx, "o", appending("a"), none)).Error().To(HaveOccurred())
			}
			arm.Disarm()
			Expect(pool.Write(ctx, "o", appending("b"), none)).Error().NotTo(HaveOccurred())
			Expect(stored(ctx, "o")).To(Equal("b"))
		})
	})

	Describe("told to lose the reply", func() {
		It("lands the write and gives the client's timeout", func(ctx SpecContext) {
			arm := tap.On(cephtap.Has[*radosclient.AppendStep]).LoseReply()
			op := appending("a")
			version.Inc(op, denc.Squid)
			ex := stepOf[*radosclient.ExecStep](op.Steps(), 1).Result
			ver, err := pool.Write(ctx, "o", op, none)
			Expect(err).To(Equal(errOf(syscall.ETIMEDOUT, `write "o"`)))
			Expect(ver).To(BeZero(), "a write without a reply has no version")
			Expect(ex.Bytes()).Error().To(MatchError(radosclient.ErrTimedOut))
			Expect(stored(ctx, "o")).To(Equal("a"), "the write landed")
			Expect(arm.Ops()).To(ConsistOf(And(HaveField("Sent", 1), HaveField("Version", Not(BeZero())), HaveField("Err", BeNil()))))
		})

		It("gives a read no data, though the cluster answered it", func(ctx SpecContext) {
			ver := put(ctx, "o", "data")
			arm := tap.On(cephtap.Reads).LoseReply()
			op := radosclient.NewReadOp()
			buf := []byte("mine")
			r := op.ReadInto(0, buf)
			Expect(pool.Read(ctx, "o", op, none)).Error().To(MatchError(radosclient.ErrTimedOut))
			Expect(*r).To(Equal(radosclient.ReadResult{Err: errOf(syscall.ETIMEDOUT, `read "o"`)}))
			Expect(string(buf)).To(Equal("mine"))
			Expect(arm.Ops()[0].Version).To(Equal(ver))
		})

		It("gives the context's error when that ends first, the write landed all the same", func(ctx SpecContext) {
			ending, cancel := context.WithCancel(ctx)
			tap.On(cephtap.Writes).After(func(context.Context, cephtap.Op) {
				Expect(stored(ctx, "o")).To(Equal("a"))
				cancel()
			}).LoseReply()
			Expect(pool.Write(ending, "o", appending("a"), none)).Error().To(MatchError(context.Canceled))
			Expect(stored(ctx, "o")).To(Equal("a"))
		})

		It("gives a read the context's error too, and no data", func(ctx SpecContext) {
			put(ctx, "o", "data")
			ending, cancel := context.WithCancel(ctx)
			tap.On(cephtap.Reads).After(just(cancel)).LoseReply()
			op := radosclient.NewReadOp()
			r := op.Read(0, 64)
			Expect(pool.Read(ending, "o", op, none)).Error().To(MatchError(context.Canceled))
			Expect(r.Data).To(BeEmpty())
		})

		It("lands the write though the context ends before it is sent", func(ctx SpecContext) {
			ending, cancel := context.WithCancel(ctx)
			tap.On(cephtap.Writes).Before(just(cancel)).LoseReply()
			Expect(pool.Write(ending, "o", appending("a"), none)).Error().To(MatchError(context.Canceled))
			Expect(stored(ctx, "o")).To(Equal("a"))
		})

		It("gives what the client itself refused to send as the client gave it", func(ctx SpecContext) {
			arm := tap.On(cephtap.Writes).LoseReply()
			Expect(pool.Write(ctx, "a\x00b", appending("a"), none)).Error().To(MatchError(radosclient.ErrNULName))
			Expect(arm.Ops()).To(ConsistOf(HaveField("Sent", 0)))
		})

		It("runs no After for what the client itself refused to send", func(ctx SpecContext) {
			ran := false
			note := just(func() { ran = true })
			tap.On(cephtap.Writes).After(note).MayNotLand().LoseReply()
			tap.On(cephtap.Writes).After(note).MayNotLand().Send()
			for range 2 {
				Expect(pool.Write(ctx, "a\x00b", appending("a"), none)).Error().To(MatchError(radosclient.ErrNULName))
			}
			Expect(ran).To(BeFalse())
		})

		It("gives a lock or a notify whose context ended the timeout, since the client does not look at it again", func(ctx SpecContext) {
			put(ctx, "o", "")
			ending, cancel := context.WithCancel(ctx)
			tap.On(cephtap.Is(cephtap.KindLockExclusive)).After(just(cancel)).LoseReply()
			Expect(pool.LockExclusive(ending, "o", "l", "c", "", time.Minute, 0)).To(Equal(errOf(syscall.ETIMEDOUT, `lock exclusive "o"`)))
			ending, cancel = context.WithCancel(ctx)
			tap.On(cephtap.Is(cephtap.KindNotify)).After(just(cancel)).LoseReply()
			_, err := pool.Notify(ending, "o", nil, time.Second)
			Expect(err).To(Equal(errOf(syscall.ETIMEDOUT, `notify "o"`)))
		})

		It("takes and frees a lock, and notifies", func(ctx SpecContext) {
			put(ctx, "o", "")
			tap.On(cephtap.Is(cephtap.KindLockExclusive, cephtap.KindUnlock, cephtap.KindNotify)).Every().LoseReply()
			Expect(pool.LockExclusive(ctx, "o", "l", "c", "", time.Minute, 0)).To(Equal(errOf(syscall.ETIMEDOUT, `lock exclusive "o"`)))
			Expect(must(direct.ListLockers(ctx, "o", "l"))).To(HaveLen(1))
			Expect(pool.Unlock(ctx, "o", "l", "c")).To(MatchError(radosclient.ErrTimedOut))
			Expect(must(direct.ListLockers(ctx, "o", "l"))).To(BeEmpty())
			heard := make(chan string, 1)
			w, err := direct.Watch(ctx, "o", func(_, _ uint64, payload []byte) { heard <- string(payload) })
			Expect(err).NotTo(HaveOccurred())
			DeferCleanup(w.Close)
			acks, err := pool.Notify(ctx, "o", []byte("hello"), 5*time.Second)
			Expect(err).To(MatchError(radosclient.ErrTimedOut))
			Expect(acks).To(BeNil())
			Expect(heard).To(Receive(Equal("hello")))
		})

		It("fails the spec for a call that answers its caller as it runs, and lets it through", func(ctx SpecContext) {
			put(ctx, "o", "")
			tap.On(cephtap.Is(cephtap.KindList)).LoseReply()
			var listed []string
			failures := InterceptGomegaFailures(func() {
				Expect(pool.ListObjects(ctx, func(oid, _ string) error {
					listed = append(listed, oid)
					return nil
				})).To(Succeed())
			})
			Expect(failures).To(ConsistOf(ContainSubstring("answers its caller as it runs")))
			Expect(listed).To(Equal([]string{"o"}))
		})
	})

	It("sends an operation twice, one after the other, and gives the second's reply", func(ctx SpecContext) {
		var between string
		arm := tap.On(cephtap.Writes).After(just(func() { between = stored(ctx, "o") })).SendTwice()
		ver, err := pool.Write(ctx, "o", appending("a"), none)
		Expect(err).NotTo(HaveOccurred())
		Expect(between).To(Equal("a"))
		Expect(stored(ctx, "o")).To(Equal("aa"))
		op := radosclient.NewReadOp()
		op.AssertExists()
		Expect(must(direct.Read(ctx, "o", op, none))).To(Equal(ver))
		Expect(arm.Ops()).To(ConsistOf(And(HaveField("Sent", 2), HaveField("Version", ver))))

		ending, cancel := context.WithCancel(ctx)
		tap.On(cephtap.Writes).After(just(cancel)).SendTwice()
		Expect(pool.Write(ending, "o", appending("b"), none)).Error().NotTo(HaveOccurred(), "the client sends again whatever its caller waits for")
		Expect(stored(ctx, "o")).To(Equal("aabb"))

		tap.On(cephtap.Writes).SendTwice()
		excl := radosclient.NewWriteOp()
		excl.Create(true)
		_, err = pool.Write(ctx, "once", excl, none)
		Expect(err).To(MatchError(radosclient.ErrExists), "the second meets what the first made")
	})

	Describe("told to send late", func() {
		It("gives the timeout at once, and lands the write when the spec sends it, as it was asked for", func(ctx SpecContext) {
			landed := false
			late := tap.On(cephtap.Writes).After(just(func() { landed = true })).SendLate()
			data := []byte("late")
			op := radosclient.NewWriteOp()
			op.Append(data)
			_, err := pool.Write(ctx, "o", op, none)
			Expect(err).To(Equal(errOf(syscall.ETIMEDOUT, `write "o"`)))
			copy(data, "used") // the gateway may use its buffer again
			Expect(pool.Write(ctx, "o", appending("first "), none)).Error().NotTo(HaveOccurred())
			Expect(stored(ctx, "o")).To(Equal("first "))
			Expect(landed).To(BeFalse())
			ver, err := late.Send(ctx)
			Expect(err).NotTo(HaveOccurred())
			Expect(ver).NotTo(BeZero())
			Expect(stored(ctx, "o")).To(Equal("first late"))
			Expect(landed).To(BeTrue())
			Expect(late.Ops()).To(ConsistOf(And(HaveField("Sent", 1), HaveField("Version", ver))))
		})

		It("gives the spec what the cluster answers", func(ctx SpecContext) {
			late := tap.On(cephtap.Writes).SendLate()
			excl := radosclient.NewWriteOp()
			excl.Create(true)
			Expect(pool.Write(ctx, "o", excl, none)).Error().To(HaveOccurred())
			put(ctx, "o", "")
			_, err := late.Send(ctx)
			Expect(err).To(MatchError(radosclient.ErrExists))
		})

		It("fails the spec that never sends it", func(ctx SpecContext) {
			own := cephtap.New(cluster)
			end := own.SpecEnd()
			p := must(own.Pool(ctx, at.Name, at.NS))
			DeferCleanup(p.Close)
			own.On(cephtap.Writes).SendLate()
			Expect(p.Write(ctx, "o", appending("a"), none)).Error().To(HaveOccurred())
			gate := own.On(cephtap.Writes).Hold()
			done := make(chan error, 1)
			go func() {
				_, err := p.Write(ctx, "o", appending("b"), none)
				done <- err
			}()
			gate.Next(ctx).SendLate()
			Eventually(done).WithTimeout(5 * time.Second).WithPolling(time.Millisecond).Should(Receive(MatchError(radosclient.ErrTimedOut)))
			Expect(InterceptGomegaFailures(end)).To(ConsistOf(And(ContainSubstring("len:2,"), ContainSubstring("never sent"))))
			Expect(stored(ctx, "o")).To(Equal("-"))
		})

		It("fails the spec for each one left unsent, whether or not its pick might have taken none", func(ctx SpecContext) {
			own := cephtap.New(cluster)
			end := own.SpecEnd()
			p := must(own.Pool(ctx, at.Name, at.NS))
			DeferCleanup(p.Close)
			late := own.On(cephtap.Writes).Times(2).SendLate()
			unsent := own.On(cephtap.Writes).MayTakeNone().SendLate()
			for _, data := range []string{"a", "b", "c"} {
				Expect(p.Write(ctx, "o", appending(data), none)).Error().To(MatchError(radosclient.ErrTimedOut))
			}
			Expect(late.Send(ctx)).Error().NotTo(HaveOccurred())
			Expect(unsent.Hits()).To(Equal(1))
			Expect(InterceptGomegaFailures(end)).To(ConsistOf(And(ContainSubstring("len:2,"), ContainSubstring("was to send 1 operations late"))))
			Expect(stored(ctx, "o")).To(Equal("a"))
		})

		It("fails the spec that let it go late and ends before the gateway heard", func(ctx SpecContext) {
			for range 50 {
				own := cephtap.New(cluster)
				end := own.SpecEnd()
				p := must(own.Pool(ctx, at.Name, at.NS))
				gate := own.On(cephtap.Writes).Hold()
				done := make(chan error, 1)
				go func() {
					_, err := p.Write(ctx, "o", appending("a"), none)
					done <- err
				}()
				gate.Next(ctx).SendLate()
				Expect(InterceptGomegaFailures(end)).To(ConsistOf(ContainSubstring("never sent")))
				Eventually(done).WithTimeout(5 * time.Second).WithPolling(time.Millisecond).Should(Receive(MatchError(radosclient.ErrTimedOut)))
				Expect(p.Close()).To(Succeed())
			}
		})

		It("sends several in the order they were asked for", func(ctx SpecContext) {
			late := tap.On(cephtap.Writes).Times(2).SendLate()
			for _, data := range []string{"a", "b"} {
				Expect(pool.Write(ctx, "o", appending(data), none)).Error().To(MatchError(radosclient.ErrTimedOut))
			}
			Expect(late.Send(ctx)).Error().NotTo(HaveOccurred())
			Expect(stored(ctx, "o")).To(Equal("a"))
			Expect(late.Send(ctx)).Error().NotTo(HaveOccurred())
			Expect(stored(ctx, "o")).To(Equal("ab"))
		})

		It("gives the context's error when that has ended, and is sent under the spec's own", func(ctx SpecContext) {
			ending, cancel := context.WithCancel(ctx)
			late := tap.On(cephtap.Writes).Times(2).Before(just(cancel)).SendLate()
			Expect(pool.Write(ending, "o", appending("a"), none)).Error().To(MatchError(context.Canceled))
			Expect(pool.Write(ctx, "o", appending("b"), none)).Error().To(MatchError(radosclient.ErrTimedOut))
			Expect(late.Send(ending)).Error().To(MatchError(context.Canceled), "the spec's own context has ended here")
			Expect(stored(ctx, "o")).To(Equal("-"))
			Expect(late.Send(ctx)).Error().NotTo(HaveOccurred())
			Expect(stored(ctx, "o")).To(Equal("a"), "what was not sent was kept back still")
			Expect(late.Send(ctx)).Error().NotTo(HaveOccurred())
			Expect(stored(ctx, "o")).To(Equal("ab"))
		})

		It("fails the spec whose sending sent nothing, unless it need not land", func(ctx SpecContext) {
			ended, cancel := context.WithCancel(ctx)
			cancel()
			for _, may := range []bool{false, true} {
				own := cephtap.New(cluster)
				end := own.SpecEnd()
				p := must(own.Pool(ctx, at.Name, at.NS))
				DeferCleanup(p.Close)
				pick := own.On(cephtap.Writes).Times(2)
				if may {
					pick = pick.MayNotLand()
				}
				late := pick.SendLate()
				for range 2 {
					Expect(p.Write(ctx, "o", appending("a"), none)).Error().To(MatchError(radosclient.ErrTimedOut))
				}
				Expect(late.Send(ctx)).Error().NotTo(HaveOccurred())
				for range 2 {
					Expect(late.Send(ended)).Error().To(MatchError(context.Canceled))
				}
				if may {
					Expect(InterceptGomegaFailures(end)).To(BeEmpty())
				} else {
					Expect(InterceptGomegaFailures(end)).To(ConsistOf(ContainSubstring("was to send 1 operations late")))
				}
			}
			Expect(stored(ctx, "o")).To(Equal("aa"))
		})

		It("fails the spec for one never tried, however often another that need not land was", func(ctx SpecContext) {
			ended, cancel := context.WithCancel(ctx)
			cancel()
			own := cephtap.New(cluster)
			end := own.SpecEnd()
			p := must(own.Pool(ctx, at.Name, at.NS))
			DeferCleanup(p.Close)
			late := own.On(cephtap.Writes).Times(2).MayNotLand().SendLate()
			for range 2 {
				Expect(p.Write(ctx, "o", appending("a"), none)).Error().To(MatchError(radosclient.ErrTimedOut))
			}
			for range 2 {
				Expect(late.Send(ended)).Error().To(MatchError(context.Canceled))
			}
			Expect(InterceptGomegaFailures(end)).To(ConsistOf(ContainSubstring("was to send 1 operations late")))
			Expect(stored(ctx, "o")).To(Equal("-"))
		})

		It("fails the spec that ends before its sending is over", func(ctx SpecContext) {
			own := cephtap.New(cluster)
			end := own.SpecEnd()
			own.EndLimit(20 * time.Millisecond)
			p := must(own.Pool(ctx, at.Name, at.NS))
			DeferCleanup(p.Close)
			landed, goOn := make(chan struct{}), make(chan struct{})
			late := own.On(cephtap.Writes).After(just(func() { close(landed); <-goOn })).SendLate()
			Expect(p.Write(ctx, "o", appending("a"), none)).Error().To(MatchError(radosclient.ErrTimedOut))
			done := make(chan error, 1)
			go func() {
				defer GinkgoRecover()
				_, err := late.Send(ctx)
				done <- err
			}()
			Eventually(landed).WithTimeout(5 * time.Second).WithPolling(time.Millisecond).Should(BeClosed())
			Expect(InterceptGomegaFailures(end)).To(ConsistOf(ContainSubstring("was to send 1 operations late")))
			close(goOn)
			Eventually(done).WithTimeout(5 * time.Second).WithPolling(time.Millisecond).Should(Receive(BeNil()))
		})

		It("notifies with the payload as it was", func(ctx SpecContext) {
			put(ctx, "o", "")
			log := tap.Record()
			late := tap.On(cephtap.Is(cephtap.KindNotify)).SendLate()
			payload := []byte("hello")
			Expect(pool.Notify(ctx, "o", payload, time.Second)).Error().To(MatchError(radosclient.ErrTimedOut))
			copy(payload, "used!")
			heard := make(chan string, 1)
			w, err := direct.Watch(ctx, "o", func(_, _ uint64, payload []byte) { heard <- string(payload) })
			Expect(err).NotTo(HaveOccurred())
			DeferCleanup(w.Close)
			Expect(late.Send(ctx)).Error().NotTo(HaveOccurred())
			Expect(heard).To(Receive(Equal("hello")))
			Expect(string(log.Ops()[0].Payload)).To(Equal("hello"))
		})
	})

	Describe("told to hold", func() {
		type answer struct {
			ver uint64
			err error
		}
		// write appends data to o through the tap on a goroutine of its own.
		write := func(ctx context.Context, data string) <-chan answer {
			done := make(chan answer, 1)
			go func() {
				ver, err := pool.Write(ctx, "o", appending(data), none)
				done <- answer{ver, err}
			}()
			return done
		}
		receive := func(done <-chan answer) (a answer) {
			GinkgoHelper()
			Eventually(done).WithTimeout(10 * time.Second).WithPolling(time.Millisecond).Should(Receive(&a))
			return a
		}

		It("sends nothing until it is let go, in the order the spec chooses", func(ctx SpecContext) {
			gate := tap.On(cephtap.Writes).Times(3).Hold()
			done := map[string]<-chan answer{}
			held := map[string]*cephtap.Held{}
			for _, data := range []string{"a", "b", "c"} {
				done[data] = write(ctx, data)
				h := gate.Next(ctx)
				Expect(string(stepOf[*radosclient.AppendStep](h.Op().Steps(), 0).Data)).To(Equal(data))
				held[data] = h
			}
			Expect(gate.Held()).To(Equal([]*cephtap.Held{held["a"], held["b"], held["c"]}))
			Expect(stored(ctx, "o")).To(Equal("-"))
			for i, data := range []string{"c", "a", "b"} {
				Expect(done[data]).NotTo(Receive())
				held[data].Send()
				Expect(receive(done[data]).err).NotTo(HaveOccurred())
				Expect(gate.Held()).To(HaveLen(2 - i))
			}
			Expect(stored(ctx, "o")).To(Equal("cab"))
			Expect(InterceptGomegaFailures(held["a"].Send)).To(ConsistOf(ContainSubstring("let go already")))
		})

		It("gives each held operation the fate the spec chooses", func(ctx SpecContext) {
			gate := tap.On(cephtap.Writes).Every().Hold()
			step := func(data string, let func(h *cephtap.Held)) answer {
				GinkgoHelper()
				done := write(ctx, data)
				let(gate.Next(ctx))
				return receive(done)
			}
			Expect(step("a", func(h *cephtap.Held) { h.Refuse(cephtap.EIO) }).err).To(Equal(errOf(syscall.EIO, `write "o"`)))
			Expect(stored(ctx, "o")).To(Equal("-"))
			Expect(step("b", (*cephtap.Held).LoseReply).err).To(MatchError(radosclient.ErrTimedOut))
			Expect(stored(ctx, "o")).To(Equal("b"))
			Expect(step("c", (*cephtap.Held).SendTwice).err).NotTo(HaveOccurred())
			Expect(stored(ctx, "o")).To(Equal("bcc"))
			var late *cephtap.Late
			Expect(step("d", func(h *cephtap.Held) { late = h.SendLate() }).err).To(MatchError(radosclient.ErrTimedOut))
			Expect(stored(ctx, "o")).To(Equal("bcc"))
			Expect(late.Send(ctx)).Error().NotTo(HaveOccurred())
			Expect(stored(ctx, "o")).To(Equal("bccd"))
		})

		It("never sends one whose caller's context ends first", func(ctx SpecContext) {
			gate := tap.On(cephtap.Writes).MayNotLand().Hold()
			ending, cancel := context.WithCancel(ctx)
			done := write(ending, "a")
			h := gate.Next(ctx)
			cancel()
			Expect(receive(done).err).To(MatchError(context.Canceled))
			Expect(gate.Held()).To(BeEmpty())
			Expect(InterceptGomegaFailures(h.Send)).To(ConsistOf(ContainSubstring("will not be sent")))
			Expect(stored(ctx, "o")).To(Equal("-"))
		})

		It("holds a lock on though its caller's context ends", func(ctx SpecContext) {
			put(ctx, "o", "")
			gate := tap.On(cephtap.Is(cephtap.KindLockExclusive)).Hold()
			ending, cancel := context.WithCancel(ctx)
			done := make(chan error, 1)
			go func() { done <- pool.LockExclusive(ending, "o", "l", "c", "", time.Minute, 0) }()
			h := gate.Next(ctx)
			cancel()
			Expect(gate.Held()).To(HaveLen(1))
			h.Send()
			Eventually(done).WithTimeout(5 * time.Second).WithPolling(time.Millisecond).Should(Receive(BeNil()))
			Expect(must(direct.ListLockers(ctx, "o", "l"))).To(HaveLen(1), "the client looks at the context only as the call starts")
		})

		It("runs a Before as the operation arrives and an After once it has landed", func(ctx SpecContext) {
			var seen []string
			note := just(func() { seen = append(seen, stored(ctx, "o")) })
			gate := tap.On(cephtap.Writes).Before(note).After(note).Hold()
			done := write(ctx, "a")
			h := gate.Next(ctx)
			Expect(seen).To(Equal([]string{"-"}))
			Expect(InterceptGomegaFailure(func() { h.Refuse(cephtap.EIO) })).To(MatchError(ContainSubstring("never lands")))
			h.Send()
			Expect(receive(done).err).NotTo(HaveOccurred())
			Expect(seen).To(Equal([]string{"-", "a"}))
		})

		It("keeps one the spec refuses with nothing", func(ctx SpecContext) {
			gate := tap.On(cephtap.Writes).Hold()
			done := write(ctx, "a")
			h := gate.Next(ctx)
			Expect(InterceptGomegaFailure(func() { h.Refuse(cephtap.Refusal{}) })).To(MatchError(ContainSubstring("take one of this package's")))
			Expect(done).NotTo(Receive())
			h.Refuse(cephtap.ENOSPC)
			Expect(receive(done).err).To(MatchError(radosclient.ErrNoSpace))
		})

		It("lets everything go when it opens, and at the spec's end", func(ctx SpecContext) {
			gate := tap.On(cephtap.Writes).Every().Hold()
			first := write(ctx, "a")
			gate.Next(ctx)
			gate.Open()
			Expect(receive(first).err).NotTo(HaveOccurred())
			Expect(receive(write(ctx, "b")).err).NotTo(HaveOccurred())

			own := cephtap.New(cluster)
			end := own.SpecEnd()
			p := must(own.Pool(ctx, at.Name, at.NS))
			DeferCleanup(p.Close)
			held := own.On(cephtap.Writes).Hold()
			done := make(chan error, 1)
			go func() {
				_, err := p.Write(ctx, "o", appending("c"), none)
				done <- err
			}()
			held.Next(ctx)
			Expect(InterceptGomegaFailures(end)).To(ConsistOf(ContainSubstring("still held 1 operations")))
			Eventually(done).WithTimeout(10 * time.Second).WithPolling(time.Millisecond).Should(Receive(BeNil()))
			Expect(stored(ctx, "o")).To(Equal("abc"))
		})

		It("fails the spec that let go before anything had come", func(ctx SpecContext) {
			own := cephtap.New(cluster)
			end := own.SpecEnd()
			p := must(own.Pool(ctx, at.Name, at.NS))
			DeferCleanup(p.Close)
			arriving, goOn := make(chan struct{}), make(chan struct{})
			gate := own.On(cephtap.Writes).Before(just(func() { close(arriving); <-goOn })).Hold()
			done := make(chan error, 1)
			go func() {
				_, err := p.Write(ctx, "o", appending("a"), none)
				done <- err
			}()
			Eventually(arriving).WithTimeout(5 * time.Second).WithPolling(time.Millisecond).Should(BeClosed())
			for _, h := range gate.Held() {
				h.Refuse(cephtap.EIO)
			}
			Expect(gate.Hits()).To(BeZero(), "it is not at the gate yet")
			time.AfterFunc(20*time.Millisecond, func() { close(goOn) })
			Expect(InterceptGomegaFailures(end)).To(ConsistOf(ContainSubstring("still held 1 operations")))
			Expect(done).To(Receive(BeNil()), "the end waited for it")
			Expect(stored(ctx, "o")).To(Equal("a"), "nothing refused it")
		})

		It("counts an operation as it comes to the gate, and forgives one whose caller gave up", func(ctx SpecContext) {
			ran := false
			gate := tap.On(cephtap.Writes).After(just(func() { ran = true })).MayNotLand().Hold()
			ending, cancel := context.WithCancel(ctx)
			done := write(ending, "a")
			gate.Next(ctx)
			Expect(gate.Hits()).To(Equal(1))
			cancel()
			Expect(receive(done).err).To(MatchError(context.Canceled))
			Expect(ran).To(BeFalse())
		})

		It("fails the spec whose held operation gave up, as Ginkgo makes one on the spec's context do before the clean-ups", func(ctx SpecContext) {
			for _, come := range []func(*cephtap.Gate){
				func(g *cephtap.Gate) { g.Next(ctx) },
				func(g *cephtap.Gate) {
					Eventually(g.Hits).WithTimeout(5 * time.Second).WithPolling(time.Millisecond).Should(Equal(1))
				},
			} {
				own := cephtap.New(cluster)
				end := own.SpecEnd()
				p := must(own.Pool(ctx, at.Name, at.NS))
				DeferCleanup(p.Close)
				gate := own.On(cephtap.Writes).Hold()
				ending, cancel := context.WithCancel(ctx)
				done := make(chan error, 1)
				go func() {
					_, err := p.Write(ending, "o", appending("a"), none)
					done <- err
				}()
				come(gate)
				cancel()
				Eventually(done).WithTimeout(5 * time.Second).WithPolling(time.Millisecond).Should(Receive(MatchError(context.Canceled)))
				Expect(InterceptGomegaFailures(end)).To(ConsistOf(ContainSubstring("held 1 operations until their caller gave up")))
			}
			Expect(stored(ctx, "o")).To(Equal("-"))
		})

		It("lets an operation go when it cannot do what the spec chooses, and fails the spec", func(ctx SpecContext) {
			put(ctx, "o", "a")
			gate := tap.On(cephtap.Writes).Hold()
			done := make(chan error, 1)
			go func() {
				op := radosclient.NewWriteOp()
				op.Remove()
				_, err := pool.Write(ctx, "o", op, none)
				done <- err
			}()
			h := gate.Next(ctx)
			Expect(InterceptGomegaFailures(func() {
				h.Refuse(cephtap.ENOSPC)
				Eventually(done).WithTimeout(5 * time.Second).WithPolling(time.Millisecond).Should(Receive(BeNil()))
			})).To(ConsistOf(ContainSubstring("which Ceph gives to a write that adds data")))
			Expect(stored(ctx, "o")).To(Equal("-"), "it went to Ceph")
		})
	})

	Describe("at the spec's end", func() {
		It("fails the spec whose pick took fewer than it was armed for", func(ctx SpecContext) {
			own := cephtap.New(cluster)
			end := own.SpecEnd()
			p := must(own.Pool(ctx, at.Name, at.NS))
			DeferCleanup(p.Close)
			own.On(cephtap.Writes).Times(2).Refuse(cephtap.EIO)
			Expect(p.Write(ctx, "o", appending("a"), none)).Error().To(HaveOccurred())
			Expect(InterceptGomegaFailures(end)).To(ConsistOf(ContainSubstring("was armed to refuse 2 operations and took 1")))
		})

		It("takes nothing more, not even from a gateway it lets go", func(ctx SpecContext) {
			own := cephtap.New(cluster)
			end := own.SpecEnd()
			p := must(own.Pool(ctx, at.Name, at.NS))
			DeferCleanup(p.Close)
			met := own.On(cephtap.Object("met")).Every().Refuse(cephtap.EIO)
			Expect(p.Write(ctx, "met", appending("a"), none)).Error().To(HaveOccurred())
			refusal := own.On(cephtap.Writes, cephtap.Object("second")).Refuse(cephtap.EIO)
			gate := own.On(cephtap.Writes, cephtap.Object("first")).Hold()
			done := make(chan error, 1)
			go func() {
				_, first := p.Write(ctx, "first", appending("a"), none)
				_, second := p.Write(ctx, "second", appending("b"), none)
				_, third := p.Write(ctx, "met", appending("c"), none)
				done <- errors.Join(first, second, third)
			}()
			gate.Next(ctx)
			Expect(InterceptGomegaFailures(end)).To(ConsistOf(And(
				ContainSubstring("len:2,"), ContainSubstring("was armed to refuse 1 operations and took 0"), ContainSubstring("still held 1 operations"))))
			Eventually(done).WithTimeout(10 * time.Second).WithPolling(time.Millisecond).Should(Receive(BeNil()))
			Expect([]int{met.Hits(), refusal.Hits()}).To(Equal([]int{1, 0}))
			Expect(stored(ctx, "second") + stored(ctx, "met")).To(Equal("bc"))
		})

		It("waits for what a pick is at work on, whose hit counts once that is done", func(ctx SpecContext) {
			own := cephtap.New(cluster)
			end := own.SpecEnd()
			p := must(own.Pool(ctx, at.Name, at.NS))
			DeferCleanup(p.Close)
			landed, goOn, ran := make(chan struct{}), make(chan struct{}), false
			arm := own.On(cephtap.Writes).After(just(func() {
				close(landed)
				<-goOn
				ran = true
			})).Send()
			done := make(chan error, 1)
			go func() {
				_, err := p.Write(ctx, "o", appending("a"), none)
				done <- err
			}()
			Eventually(landed).WithTimeout(5 * time.Second).WithPolling(time.Millisecond).Should(BeClosed())
			Expect([]int{arm.Hits(), own.Acting()}).To(Equal([]int{0, 1}))
			time.AfterFunc(20*time.Millisecond, func() { close(goOn) })
			Expect(InterceptGomegaFailures(end)).To(BeEmpty())
			Expect(ran).To(BeTrue())
			Expect([]int{arm.Hits(), own.Acting()}).To(Equal([]int{1, 0}))
			Eventually(done).WithTimeout(5 * time.Second).WithPolling(time.Millisecond).Should(Receive(BeNil()))
		})

		It("waits no longer than its limit, for a pick or a standing function", func(ctx SpecContext) {
			for _, standing := range []bool{false, true} {
				own := cephtap.New(cluster)
				end := own.SpecEnd()
				own.EndLimit(20 * time.Millisecond)
				p := must(own.Pool(ctx, at.Name, at.NS))
				DeferCleanup(p.Close)
				begun, goOn := make(chan struct{}), make(chan struct{})
				stay, want := just(func() { close(begun); <-goOn }), "still at work on 1 operations"
				if standing {
					own.Before(stay)
					want = "was still running"
				} else {
					own.On().Before(stay).Send()
				}
				done := make(chan error, 1)
				go func() {
					_, err := p.Write(ctx, "o", appending("a"), none)
					done <- err
				}()
				Eventually(begun).WithTimeout(5 * time.Second).WithPolling(time.Millisecond).Should(BeClosed())
				Expect(InterceptGomegaFailures(end)).To(ConsistOf(ContainSubstring(want)))
				close(goOn)
				Eventually(done).WithTimeout(5 * time.Second).WithPolling(time.Millisecond).Should(Receive(BeNil()))
			}
		})

		It("waits for a standing function that is running", func(ctx SpecContext) {
			own := cephtap.New(cluster)
			end := own.SpecEnd()
			p := must(own.Pool(ctx, at.Name, at.NS))
			DeferCleanup(p.Close)
			begun, ran := make(chan struct{}), false
			own.After(just(func() {
				close(begun)
				time.Sleep(20 * time.Millisecond)
				ran = true
			}))
			done := make(chan error, 1)
			go func() {
				_, err := p.Write(ctx, "o", appending("a"), none)
				done <- err
			}()
			Eventually(begun).WithTimeout(5 * time.Second).WithPolling(time.Millisecond).Should(BeClosed())
			end()
			Expect(ran).To(BeTrue())
			Eventually(done).WithTimeout(5 * time.Second).WithPolling(time.Millisecond).Should(Receive(BeNil()))
		})

		It("fails the spec whose After never ran", func(ctx SpecContext) {
			own := cephtap.New(cluster)
			end := own.SpecEnd()
			p := must(own.Pool(ctx, at.Name, at.NS))
			DeferCleanup(p.Close)
			own.On(cephtap.Writes).After(just(func() {})).Send()
			Expect(p.Write(ctx, "a\x00b", appending("a"), none)).Error().To(MatchError(radosclient.ErrNULName))
			Expect(InterceptGomegaFailures(end)).To(ConsistOf(ContainSubstring("did not run for 1 operations")))
		})
	})

	It("joins another's records and standing functions, and leaves it its picks", func(ctx SpecContext) {
		var seen []string
		note := func(what string) cephtap.Hook {
			return func(_ context.Context, op cephtap.Op) { seen = append(seen, what+" "+op.OID) }
		}
		site := cephtap.New(cluster)
		site.SpecEnd()
		tap.Join(site)
		Expect(pool.Write(ctx, "early", appending("a"), none)).Error().NotTo(HaveOccurred())
		both := site.Record()
		Expect(pool.Write(ctx, "idle", appending("a"), none)).Error().NotTo(HaveOccurred(), "the Tap has nothing of its own yet")
		own := tap.Record(cephtap.Writes)
		site.Before(note("before"))
		site.After(note("after"))
		site.On().Refuse(cephtap.EIO)
		Expect(pool.Write(ctx, "o", appending("a"), none)).Error().NotTo(HaveOccurred())
		p := must(site.Pool(ctx, at.Name, at.NS))
		DeferCleanup(p.Close)
		Expect(p.Write(ctx, "p", appending("a"), none)).Error().To(HaveOccurred(), "the site's own")
		Expect(seen).To(Equal([]string{"before o", "after o", "before p"}))
		Expect(both.Ops()).To(HaveExactElements(HaveField("OID", "idle"), HaveField("OID", "o"), HaveField("OID", "p")))
		Expect(own.Ops()).To(HaveExactElements(HaveField("OID", "o")))
	})

	It("gives a hook the gateway's context, and the operation as it stands", func(ctx SpecContext) {
		put(ctx, "o", "")
		bound, cancel := context.WithTimeout(ctx, time.Minute)
		defer cancel()
		want, _ := bound.Deadline()
		var before, after cephtap.Op
		var ends []time.Time
		look := func(into *cephtap.Op) cephtap.Hook {
			return func(ctx context.Context, o cephtap.Op) {
				at, _ := ctx.Deadline()
				ends = append(ends, at)
				*into = o
			}
		}
		tap.On(cephtap.Writes).Before(look(&before)).After(look(&after)).Send()
		excl := radosclient.NewWriteOp()
		excl.Create(true)
		ver, err := pool.Write(bound, "o", excl, none)
		Expect(err).To(MatchError(radosclient.ErrExists))
		Expect(ends).To(HaveExactElements(BeTemporally("==", want), BeTemporally("==", want)))
		Expect([]any{before.OID, before.Sent, before.Err}).To(Equal([]any{"o", 0, nil}))
		Expect([]any{after.OID, after.Sent, after.Version, after.Err}).To(Equal([]any{"o", 1, ver, err}))
		Expect(after.Steps()).To(HaveExactElements(BeAssignableToTypeOf(&radosclient.CreateStep{})))
	})

	It("does not take a write that the gateway withdrew for one that Ceph answered", func(ctx SpecContext) {
		log, landed := tap.Record(cephtap.Writes), 0
		tap.After(func(context.Context, cephtap.Op) { landed++ }, cephtap.Writes)
		write := func(submit func(send func()) error) error {
			op := radosclient.NewWriteOp()
			op.WriteFull([]byte("data"))
			op.OnSubmit(submit)
			_, err := pool.Write(ctx, "o", op, none)
			return err
		}
		withdrawn := errors.New("withdrawn")
		Expect(write(func(func()) error { return withdrawn })).To(MatchError(withdrawn))
		Expect(write(func(send func()) error { send(); return nil })).To(Succeed())
		Expect(log.Ops()).To(HaveExactElements(HaveField("Sent", 0), HaveField("Sent", 1)))
		Expect(landed).To(Equal(1))
	})

	It("lets no function of the spec's change what the gateway asks, or what it is told", func(ctx SpecContext) {
		op := radosclient.NewWriteOp()
		op.WriteFull([]byte("data"))
		op.OmapSet(map[string][]byte{"a": nil, "b": nil, "c": nil})
		Expect(direct.Write(ctx, "o", op, none)).Error().NotTo(HaveOccurred())

		var matched []cephtap.Op
		meddle := func(o cephtap.Op) {
			for _, st := range o.Steps() {
				switch st := st.(type) {
				case *radosclient.OmapGetKeysStep:
					st.Max = 1
				case *radosclient.ReadStep:
					st.Length, st.Result.Data = 1, []byte("made up")
				}
			}
		}
		keep := func(o cephtap.Op) bool {
			matched = append(matched, o)
			meddle(o)
			return true
		}
		tap.Record(keep)
		tap.On(cephtap.Reads, keep).
			Before(func(_ context.Context, o cephtap.Op) { meddle(o) }).
			After(func(_ context.Context, o cephtap.Op) {
				for _, m := range append(matched, o) {
					meddle(m)
				}
			}).Send()
		rop := radosclient.NewReadOp()
		data, keys := rop.Read(0, 64), rop.OmapGetKeys("", 10)
		Expect(pool.Read(ctx, "o", rop, none)).Error().NotTo(HaveOccurred())
		Expect(matched).To(HaveLen(2))
		Expect(string(data.Data)).To(Equal("data"))
		Expect(keys.Keys).To(Equal([]string{"a", "b", "c"}))

		tap.On(cephtap.Writes).After(func(_ context.Context, o cephtap.Op) {
			var e *radosclient.Error
			Expect(errors.As(o.Err, &e)).To(BeTrue())
			e.Errno = int32(syscall.EIO)
		}).Send()
		excl := radosclient.NewWriteOp()
		excl.Create(true)
		_, err := pool.Write(ctx, "o", excl, none)
		Expect(err).To(Equal(errOf(syscall.EEXIST, `write "o"`)))
	})

	It("lands a write the gateway's bound ran out on", func(ctx SpecContext) {
		bound, cancel := context.WithTimeout(ctx, 20*time.Millisecond)
		defer cancel()
		tap.On(cephtap.Writes).Before(func(ctx context.Context, _ cephtap.Op) { <-ctx.Done() }).LoseReply()
		Expect(pool.Write(bound, "o", appending("a"), none)).Error().To(MatchError(context.DeadlineExceeded))
		Expect(stored(ctx, "o")).To(Equal("a"))
	})

	It("fails the spec, and lets the operation go on, when the spec's own function fails on the gateway's goroutine", func(ctx SpecContext) {
		own := cephtap.New(cluster)
		own.SpecEnd()
		var failed []any
		own.Rescue(func(p any) { failed = append(failed, p) })
		p := must(own.Pool(ctx, at.Name, at.NS))
		DeferCleanup(p.Close)
		own.On(func(cephtap.Op) bool { panic("match") }).Refuse(cephtap.EIO)
		own.On(cephtap.Writes).Before(just(func() { panic("before") })).After(just(func() { panic("after") })).Send()
		Expect(p.Write(ctx, "o", appending("a"), none)).Error().NotTo(HaveOccurred())
		Expect(failed).To(Equal([]any{"match", "before", "after"}))
		Expect(stored(ctx, "o")).To(Equal("a"))
	})

	It("runs the spec's function before the operation is sent, and after it has landed", func(ctx SpecContext) {
		var seen []string
		note := just(func() { seen = append(seen, stored(ctx, "o")) })
		tap.On(cephtap.Writes).Before(note).After(note).Send()
		Expect(pool.Write(ctx, "o", appending("a"), none)).Error().NotTo(HaveOccurred())
		Expect(seen).To(Equal([]string{"-", "a"}))

		ending, cancel := context.WithCancel(ctx)
		tap.On(cephtap.Writes).After(just(cancel)).Send()
		Expect(pool.Write(ending, "o", appending("b"), none)).Error().NotTo(HaveOccurred(), "the answer was in before the context ended")
		Expect(stored(ctx, "o")).To(Equal("ab"))

		ending, cancel = context.WithCancel(ctx)
		tap.On(cephtap.Writes).Before(just(cancel)).After(note).Send()
		Expect(pool.Write(ending, "o", appending("c"), none)).Error().NotTo(HaveOccurred(), "an After waits for the landing")
		Expect(seen).To(HaveExactElements("-", "a", "abc"))
	})

	It("runs standing functions around every operation, whatever a pick does with it, and fails nothing when they never run", func(ctx SpecContext) {
		var seen []string
		note := func(what string) cephtap.Hook {
			return func(_ context.Context, op cephtap.Op) {
				seen = append(seen, fmt.Sprintf("%s %s %d %v", what, stored(ctx, "o"), op.Sent, op.Err))
			}
		}
		stop := tap.Before(note("before"), cephtap.Writes, cephtap.Object("o"))
		tap.After(note("after"), cephtap.Writes, cephtap.Object("o"))
		tap.Before(note("never"), cephtap.Object("p"))
		Expect(pool.Write(ctx, "o", appending("a"), none)).Error().NotTo(HaveOccurred())
		excl := radosclient.NewWriteOp()
		excl.Create(true)
		_, err := pool.Write(ctx, "o", excl, none)
		Expect(err).To(MatchError(radosclient.ErrExists))
		tap.On(cephtap.Writes).LoseReply()
		Expect(pool.Write(ctx, "o", appending("b"), none)).Error().To(MatchError(radosclient.ErrTimedOut))
		tap.On(cephtap.Writes).Refuse(cephtap.EIO)
		Expect(pool.Write(ctx, "o", appending("c"), none)).Error().To(HaveOccurred())
		Expect(seen).To(HaveExactElements(
			"before - 0 <nil>", "after a 1 <nil>",
			"before a 0 <nil>", fmt.Sprintf("after a 1 %v", err),
			"before a 0 <nil>", "after ab 1 <nil>",
			"before ab 0 <nil>",
		), "what was refused never landed")

		stop()
		ending, cancel := context.WithCancel(ctx)
		tap.On(cephtap.Writes).Before(just(cancel)).Send()
		Expect(pool.Write(ending, "o", appending("d"), none)).Error().NotTo(HaveOccurred(), "an After waits for the landing")
		Expect(seen).To(HaveLen(8))
		Expect(seen[7]).To(Equal("after abd 1 <nil>"))
	})

	It("gives a standing function the gateway's context", func(ctx SpecContext) {
		bound, cancel := context.WithTimeout(ctx, time.Minute)
		defer cancel()
		want, _ := bound.Deadline()
		var ends []time.Time
		look := func(ctx context.Context, _ cephtap.Op) {
			at, _ := ctx.Deadline()
			ends = append(ends, at)
		}
		tap.Before(look)
		tap.After(look)
		Expect(pool.Write(bound, "o", appending("a"), none)).Error().NotTo(HaveOccurred())
		Expect(ends).To(HaveExactElements(BeTemporally("==", want), BeTemporally("==", want)))
	})

	It("lets a standing function pick the operation it runs at", func(ctx SpecContext) {
		log := tap.Record(cephtap.Writes)
		tap.Before(just(func() {
			log.Clear()
			tap.On(cephtap.Writes).Refuse(cephtap.EIO)
		}), cephtap.Writes)
		_, err := pool.Write(ctx, "o", appending("a"), none)
		Expect(err).To(Equal(errOf(syscall.EIO, `write "o"`)))
		Expect(stored(ctx, "o")).To(Equal("-"))
		Expect(log.Ops()).To(HaveLen(1), "it runs before the operation is written down")
	})

	It("records what was asked for: its steps, its order and how many", func(ctx SpecContext) {
		all, creates := tap.Record(), tap.Record(cephtap.Writes, cephtap.Has[*radosclient.CreateStep])
		tap.On(cephtap.Calls("inc")).Refuse(cephtap.EIO)
		create := radosclient.NewWriteOp()
		create.Create(true)
		Expect(pool.Write(ctx, "o", create, none)).Error().NotTo(HaveOccurred())
		data := []byte("a")
		op := radosclient.NewWriteOp()
		op.Append(data)
		op.SetMtime(time.Unix(7, 0))
		Expect(pool.Write(ctx, "o", op, radosclient.OpFlagReturnVec)).Error().NotTo(HaveOccurred())
		copy(data, "z")
		inc := radosclient.NewWriteOp()
		inc.Exec("version", "inc", nil)
		Expect(pool.Write(ctx, "o", inc, none)).Error().To(HaveOccurred())
		read := radosclient.NewReadOp()
		read.Stat()
		Expect(pool.Read(ctx, "o", read, none)).Error().NotTo(HaveOccurred())

		Expect(creates.Ops()).To(HaveLen(1))
		ops := all.Ops()
		Expect(ops).To(HaveLen(4))
		Expect(ops[1].Steps()).To(Equal([]radosclient.Step{&radosclient.AppendStep{Data: []byte("a")}}))
		Expect(ops[1].Flags).To(Equal(radosclient.OpFlagReturnVec))
		mtime, _ := ops[1].Write.Mtime()
		Expect(mtime).To(Equal(time.Unix(7, 0)))
		sent := func(o cephtap.Op) int { return o.Sent }
		Expect([]int{sent(ops[0]), sent(ops[1]), sent(ops[2]), sent(ops[3])}).To(Equal([]int{1, 1, 0, 1}))
		Expect(ops[3].Kind).To(Equal(cephtap.KindRead))
		all.Clear()
		Expect(all.Ops()).To(BeEmpty())
	})

	It("takes exactly what a pick asks for from many goroutines at once", func(ctx SpecContext) {
		const writers = 64
		arm := tap.On(cephtap.Writes).Skip(8).Times(16).Refuse(cephtap.EIO)
		log := tap.Record(cephtap.Writes)
		errs := make([]error, writers)
		var wg sync.WaitGroup
		for i := range writers {
			wg.Go(func() { _, errs[i] = pool.Write(ctx, "o"+strconv.Itoa(i), appending("a"), none) })
		}
		wg.Wait()
		refused := 0
		for i, err := range errs {
			want := "a"
			if err != nil {
				Expect(err).To(MatchError(errOf(syscall.EIO, fmt.Sprintf("write %q", "o"+strconv.Itoa(i))).Error()))
				refused++
				want = "-"
			}
			Expect(stored(ctx, "o"+strconv.Itoa(i))).To(Equal(want), "o%d", i)
		}
		Expect([]int{refused, arm.Hits(), len(log.Ops())}).To(Equal([]int{16, 16, writers}))
		Expect(slices.DeleteFunc(log.Ops(), func(o cephtap.Op) bool { return o.Sent == 1 })).To(HaveLen(16))
	})
})

func must[T any](v T, err error) T {
	GinkgoHelper()
	Expect(err).NotTo(HaveOccurred())
	return v
}
