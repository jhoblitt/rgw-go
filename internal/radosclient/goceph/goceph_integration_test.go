//go:build integration

package goceph_test

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math/bits"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/ceph/go-ceph/rados"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"golang.org/x/sync/errgroup"

	"github.com/jhoblitt/rgw-go/internal/denc"
	"github.com/jhoblitt/rgw-go/internal/radosclient"
	"github.com/jhoblitt/rgw-go/internal/radosclient/goceph"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephbuild"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephlink"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephtest"
)

// expectedRelease is the release the cluster under test runs: the
// hack/rooket/out/<release>/ directory its ceph.conf is in, unless
// RGW_GO_TEST_CEPH_RELEASE names it.
func expectedRelease(conf string) string {
	if r := os.Getenv("RGW_GO_TEST_CEPH_RELEASE"); r != "" {
		return r
	}
	return filepath.Base(filepath.Dir(conf))
}

// osThreads reads this process's OS thread count.
func osThreads() int {
	f, err := os.Open("/proc/self/status")
	Expect(err).NotTo(HaveOccurred())
	defer func() { Expect(f.Close()).To(Succeed()) }()
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		if v, ok := strings.CutPrefix(sc.Text(), "Threads:"); ok {
			n, err := strconv.Atoi(strings.TrimSpace(v))
			Expect(err).NotTo(HaveOccurred())
			return n
		}
	}
	Expect(sc.Err()).NotTo(HaveOccurred())
	Fail("no Threads line in /proc/self/status")
	return 0
}

// encodeVersionSet encodes cls_version_set_op{obj_version{ver, tag}}.
func encodeVersionSet(ver uint64, tag string) []byte {
	e := denc.NewEncoder()
	op := e.BeginStruct(1, 1)
	objv := e.BeginStruct(1, 1)
	e.U64(ver)
	e.String(tag)
	e.EndStruct(objv)
	e.EndStruct(op)
	return e.Bytes()
}

// decodeVersionRead decodes cls_version_read_ret{obj_version{ver, tag}}.
func decodeVersionRead(b []byte) (uint64, string) {
	d := denc.NewDecoder(b)
	ret := d.BeginStruct(1)
	objv := d.BeginStruct(1)
	ver := d.U64()
	tag := d.String()
	d.EndStruct(objv)
	d.EndStruct(ret)
	Expect(d.Err()).NotTo(HaveOccurred())
	return ver, tag
}

// encodeGuardResharding encodes cls_rgw_guard_bucket_resharding_op{ret_err}.
func encodeGuardResharding(retErr int32) []byte {
	e := denc.NewEncoder()
	op := e.BeginStruct(1, 1)
	e.I32(retErr)
	e.EndStruct(op)
	return e.Bytes()
}

// removeObject deletes a scratch object a spec wrote.
func removeObject(p radosclient.Pool, oid string) {
	w := radosclient.NewWriteOp()
	w.Remove()
	_, err := p.Write(context.Background(), oid, w, radosclient.OpFlagNone)
	Expect(err).NotTo(HaveOccurred())
}

// isClosed reports whether err is the seam error a closed Pool or Cluster returns.
func isClosed(err error) bool { return errors.Is(err, radosclient.ErrClosed) }

// statsReporter returns c's operation counters.
func statsReporter(c radosclient.Cluster) radosclient.StatsReporter {
	r, ok := c.(radosclient.StatsReporter)
	if !ok {
		Fail(fmt.Sprintf("%T does not report stats", c))
	}
	return r
}

// raise lifts v to n when n is larger.
func raise(v *atomic.Int32, n int32) {
	for p := v.Load(); n > p; p = v.Load() {
		if v.CompareAndSwap(p, n) {
			return
		}
	}
}

// cancelAfterCheck passes the first Err check, so the operation starts, and
// is canceled from then on.
type cancelAfterCheck struct {
	context.Context
	checked atomic.Bool
	done    chan struct{}
}

func newCancelAfterCheck(parent context.Context) *cancelAfterCheck {
	c := &cancelAfterCheck{Context: parent, done: make(chan struct{})}
	close(c.done)
	return c
}

func (c *cancelAfterCheck) Done() <-chan struct{} { return c.done }

func (c *cancelAfterCheck) Err() error {
	if c.checked.Swap(true) {
		return context.Canceled
	}
	return nil
}

// namespace returns a RADOS namespace of the spec's own, which goes with it.
func namespace(cluster radosclient.Cluster) string {
	GinkgoHelper()
	ns := cephtest.Namespace()
	emptied(cluster, ns)
	return ns
}

// emptied has the spec's end empty ns through cluster, or through another
// connection when the spec closed that one. The process's shared connection
// would keep the suite to one completion mode.
func emptied(cluster radosclient.Cluster, ns string) {
	GinkgoHelper()
	DeferCleanup(func(ctx SpecContext) {
		err := cephlink.Empty(ctx, cluster, cephtest.RunPool(), ns)
		if isClosed(err) {
			var again radosclient.Cluster
			again, err = goceph.Connect(ctx, cephlink.Config())
			Expect(err).NotTo(HaveOccurred())
			defer func() { Expect(again.Close()).To(Succeed()) }()
			err = cephlink.Empty(ctx, again, cephtest.RunPool(), ns)
		}
		Expect(err).NotTo(HaveOccurred(), "removing what the spec stored")
	})
}

// The integration run's own copy of the unit spec: make integration runs only
// the integration label, and CI runs each cluster's specs in that release's
// builder, so this is where Squid's specs show they run Squid's librados.
var _ = Describe("the librados the integration specs run", Label("integration"), func() {
	It("is the Ceph version of the release whose builder runs them", expectBuilderLibrados)
})

var _ = Describe("goceph against a cluster", cephtest.CheckCluster, func() {
	const oid = "obj"
	for _, mode := range []goceph.Mode{goceph.ModeSync, goceph.ModeCallback, goceph.ModePipe} {
		Context(string(mode), func() {
			var (
				cfg     goceph.Config
				cluster radosclient.Cluster
				ns      string
				pool    radosclient.Pool
			)

			BeforeEach(func(ctx SpecContext) {
				cfg = cephlink.Config()
				cfg.Mode = mode
				var err error
				cluster, err = goceph.Connect(ctx, cfg)
				Expect(err).NotTo(HaveOccurred())
				DeferCleanup(func() { Expect(cluster.Close()).To(Succeed()) })
				ns = namespace(cluster)
				pool, err = cluster.Pool(ctx, cephtest.RunPool(), ns)
				Expect(err).NotTo(HaveOccurred())
				DeferCleanup(func() { Expect(pool.Close()).To(Succeed()) })
			})

			It("writes then reads a zero-length object", func(ctx SpecContext) {
				w := radosclient.NewWriteOp()
				w.Create(true)
				_, err := pool.Write(ctx, oid, w, radosclient.OpFlagNone)
				Expect(err).NotTo(HaveOccurred())

				r := radosclient.NewReadOp()
				st := r.Stat()
				Expect(pool.Read(ctx, oid, r, radosclient.OpFlagNone)).Error().To(Succeed())
				Expect(st.Err).NotTo(HaveOccurred())
				Expect(st.Size).To(BeZero())
				Expect(st.ModTime).NotTo(BeZero())

				again := radosclient.NewWriteOp()
				again.Create(true)
				_, err = pool.Write(ctx, oid, again, radosclient.OpFlagNone)
				Expect(err).To(MatchError(radosclient.ErrExists))
			})

			It("sets and reads an empty xattr", func(ctx SpecContext) {
				w := radosclient.NewWriteOp()
				w.Create(false)
				w.SetXattr("user.rgw.etag", nil)
				_, err := pool.Write(ctx, oid, w, radosclient.OpFlagNone)
				Expect(err).NotTo(HaveOccurred())

				r := radosclient.NewReadOp()
				xs := r.GetXattrs()
				Expect(pool.Read(ctx, oid, r, radosclient.OpFlagNone)).Error().To(Succeed())
				Expect(xs.Err).NotTo(HaveOccurred())
				Expect(xs.Xattrs).To(HaveKeyWithValue("user.rgw.etag", BeEmpty()))
			})

			It("composes stat, xattrs and read in one op", func(ctx SpecContext) {
				w := radosclient.NewWriteOp()
				w.WriteFull([]byte("hello"))
				w.SetXattr("user.rgw.etag", []byte("e1"))
				_, err := pool.Write(ctx, oid, w, radosclient.OpFlagNone)
				Expect(err).NotTo(HaveOccurred())

				r := radosclient.NewReadOp()
				// A true comparison makes the OSD return 1, which is success.
				r.CmpXattr("user.rgw.etag", radosclient.CmpEQ, []byte("e1"))
				st := r.Stat()
				xs := r.GetXattrs()
				data := r.Read(0, 16)
				Expect(pool.Read(ctx, oid, r, radosclient.OpFlagNone)).Error().To(Succeed())
				Expect(st.Err).NotTo(HaveOccurred())
				Expect(st.Size).To(BeEquivalentTo(5))
				Expect(xs.Xattrs).To(HaveKeyWithValue("user.rgw.etag", []byte("e1")))
				Expect(data.Err).NotTo(HaveOccurred())
				Expect(data.N).To(Equal(5))
				Expect(string(data.Data)).To(Equal("hello"))
			})

			It("reads into a caller's buffer", func(ctx SpecContext) {
				w := radosclient.NewWriteOp()
				w.WriteFull([]byte("hello, buffer"))
				_, err := pool.Write(ctx, oid, w, radosclient.OpFlagNone)
				Expect(err).NotTo(HaveOccurred())

				buf := make([]byte, 64)
				r := radosclient.NewReadOp()
				data := r.ReadInto(7, buf)
				Expect(pool.Read(ctx, oid, r, radosclient.OpFlagNone)).Error().To(Succeed())
				Expect(data.Err).NotTo(HaveOccurred())
				Expect(data.N).To(Equal(6))
				Expect(string(data.Data)).To(Equal("buffer"))
				Expect(string(buf[:data.N])).To(Equal("buffer"), "the data landed in the caller's buffer")
			})

			It("reports a missing object as ErrNotFound on every result", func(ctx SpecContext) {
				r := radosclient.NewReadOp()
				st := r.Stat()
				data := r.Read(0, 4)
				Expect(pool.Read(ctx, oid, r, radosclient.OpFlagNone)).Error().To(MatchError(radosclient.ErrNotFound))
				Expect(st.Err).To(MatchError(radosclient.ErrNotFound))
				Expect(data.Err).To(MatchError(radosclient.ErrNotFound))
			})

			It("fails a guarded write with ErrCanceled on a tag mismatch", func(ctx SpecContext) {
				w := radosclient.NewWriteOp()
				w.WriteFull([]byte("original"))
				w.SetXattr("user.rgw.idtag", []byte("a"))
				_, err := pool.Write(ctx, oid, w, radosclient.OpFlagNone)
				Expect(err).NotTo(HaveOccurred())

				guarded := radosclient.NewWriteOp()
				guarded.CmpXattr("user.rgw.idtag", radosclient.CmpEQ, []byte("b"))
				guarded.WriteFull([]byte("clobbered"))
				_, err = pool.Write(ctx, oid, guarded, radosclient.OpFlagNone)
				Expect(err).To(MatchError(radosclient.ErrCanceled))

				r := radosclient.NewReadOp()
				data := r.Read(0, 64)
				Expect(pool.Read(ctx, oid, r, radosclient.OpFlagNone)).Error().To(Succeed())
				Expect(string(data.Data)).To(Equal("original"))
			})

			It("overwrites an object with a remove that may fail, then a create, in one op", func(ctx SpecContext) {
				overwrite := func(value string) error {
					w := radosclient.NewWriteOp()
					w.Remove()
					w.SetStepFlags(radosclient.StepFlagFailOK)
					w.Create(false)
					w.SetXattr("user.rgw."+value, []byte(value))
					_, err := pool.Write(ctx, oid, w, radosclient.OpFlagNone)
					return err
				}
				Expect(overwrite("first")).To(Succeed(), "onto a missing object")
				Expect(overwrite("second")).To(Succeed(), "onto an existing object")

				r := radosclient.NewReadOp()
				xs := r.GetXattrs()
				Expect(pool.Read(ctx, oid, r, radosclient.OpFlagNone)).Error().To(Succeed())
				Expect(xs.Xattrs).To(Equal(map[string][]byte{"user.rgw.second": []byte("second")}),
					"the remove cleared the first write's xattr")

				// Without the flag, the remove of a missing object fails the op.
				w := radosclient.NewWriteOp()
				w.Remove()
				w.Create(false)
				_, err := pool.Write(ctx, oid+"-missing", w, radosclient.OpFlagNone)
				Expect(err).To(MatchError(radosclient.ErrNotFound))
			})

			It("returns the version after a write", func(ctx SpecContext) {
				w := radosclient.NewWriteOp()
				w.WriteFull([]byte("v1"))
				v1, err := pool.Write(ctx, oid, w, radosclient.OpFlagNone)
				Expect(err).NotTo(HaveOccurred())
				Expect(v1).To(BeNumerically(">", 0))

				w2 := radosclient.NewWriteOp()
				w2.WriteFull([]byte("v2"))
				v2, err := pool.Write(ctx, oid, w2, radosclient.OpFlagNone)
				Expect(err).NotTo(HaveOccurred())
				Expect(v2).To(BeNumerically(">", v1))

				r := radosclient.NewReadOp()
				r.AssertVersion(v2)
				Expect(pool.Read(ctx, oid, r, radosclient.OpFlagNone)).Error().To(Succeed())
			})

			// The OSD answers a write that fails ENOENT with the placement
			// group's last user version, which radosgw completes the removal of
			// a missing object at, and any other failed write with the
			// object's own version (radosclient.Pool's Write). The group's
			// version only grows, and other specs may write to it too, so the
			// second removal's is at or above the first's, never 0.
			It("returns the reply's version beside an error an OSD's reply carries", func(ctx SpecContext) {
				w := radosclient.NewWriteOp()
				w.WriteFull([]byte("v1"))
				w.SetXattr("user.rgw.idtag", []byte("a"))
				written, err := pool.Write(ctx, oid, w, radosclient.OpFlagNone)
				Expect(err).NotTo(HaveOccurred())

				refused := radosclient.NewWriteOp()
				refused.CmpXattr("user.rgw.idtag", radosclient.CmpEQ, []byte("b"))
				refused.WriteFull([]byte("v2"))
				ver, err := pool.Write(ctx, oid, refused, radosclient.OpFlagNone)
				Expect(err).To(MatchError(radosclient.ErrCanceled))
				Expect(ver).To(Equal(written), "a refused write: the object's own version")

				rm := radosclient.NewWriteOp()
				rm.Remove()
				removed, err := pool.Write(ctx, oid, rm, radosclient.OpFlagNone)
				Expect(err).NotTo(HaveOccurred())
				Expect(removed).To(BeNumerically(">", written))

				again := radosclient.NewWriteOp()
				again.Remove()
				ver, err = pool.Write(ctx, oid, again, radosclient.OpFlagNone)
				Expect(err).To(MatchError(radosclient.ErrNotFound))
				Expect(ver).To(BeNumerically(">=", removed), "a removal of the object gone: the last version, not 0")
			})

			It("returns the object's version from a read, and 0 with an error", func(ctx SpecContext) {
				w := radosclient.NewWriteOp()
				w.WriteFull([]byte("v1"))
				written, err := pool.Write(ctx, oid, w, radosclient.OpFlagNone)
				Expect(err).NotTo(HaveOccurred())

				r := radosclient.NewReadOp()
				r.Stat()
				read, err := pool.Read(ctx, oid, r, radosclient.OpFlagNone)
				Expect(err).NotTo(HaveOccurred())
				Expect(read).To(Equal(written), "a stat's version against the write's")

				missing := radosclient.NewReadOp()
				missing.Stat()
				read, err = pool.Read(ctx, oid+"-missing", missing, radosclient.OpFlagNone)
				Expect(err).To(MatchError(radosclient.ErrNotFound))
				Expect(read).To(BeZero())
			})

			It("reports the pool's id as the OSD map has it", func(ctx SpecContext) {
				out, _, err := cluster.MonCommand(ctx, []byte(`{"prefix":"osd dump","format":"json"}`))
				Expect(err).NotTo(HaveOccurred())
				var dump struct {
					Pools []struct {
						ID   int64  `json:"pool"`
						Name string `json:"pool_name"`
					} `json:"pools"`
				}
				Expect(json.Unmarshal(out, &dump)).To(Succeed())
				Expect(dump.Pools).To(ContainElement(HaveField("Name", cephtest.RunPool())))
				for _, p := range dump.Pools {
					if p.Name == cephtest.RunPool() {
						Expect(pool.ID()).To(Equal(p.ID), "pool %s", cephtest.RunPool())
						Expect(pool.WithLocator("loc").ID()).To(Equal(p.ID), "pool %s with a locator", cephtest.RunPool())
					}
				}
			})

			It("reports no required alignment on the replicated test pool", func(ctx SpecContext) {
				Expect(pool.RequiredAlignment(ctx)).To(BeZero())
			})

			It("runs a remove with OpFlagFullTry", func(ctx SpecContext) {
				w := radosclient.NewWriteOp()
				w.WriteFull([]byte("x"))
				_, err := pool.Write(ctx, oid, w, radosclient.OpFlagNone)
				Expect(err).NotTo(HaveOccurred())

				rm := radosclient.NewWriteOp()
				rm.Remove()
				_, err = pool.Write(ctx, oid, rm, radosclient.OpFlagFullTry)
				Expect(err).NotTo(HaveOccurred())

				r := radosclient.NewReadOp()
				r.Stat()
				Expect(pool.Read(ctx, oid, r, radosclient.OpFlagNone)).Error().To(MatchError(radosclient.ErrNotFound), "the object is gone")
			})

			It("stamps the modification time a write op sets, asynchronously in the async modes", func(ctx SpecContext) {
				mtime := time.Date(2024, 5, 6, 7, 8, 9, 123456789, time.UTC)
				w := radosclient.NewWriteOp()
				w.WriteFull([]byte("m"))
				w.SetMtime(mtime)
				_, err := pool.Write(ctx, oid, w, radosclient.OpFlagNone)
				Expect(err).NotTo(HaveOccurred())

				r := radosclient.NewReadOp()
				st := r.Stat()
				Expect(pool.Read(ctx, oid, r, radosclient.OpFlagNone)).Error().To(Succeed())
				Expect(st.ModTime.Equal(mtime)).To(BeTrue(), "mtime %v", st.ModTime)
			})

			It("documents that a read in the same op sees the object as it was before the op", func(ctx SpecContext) {
				w := radosclient.NewWriteOp()
				w.Create(false)
				w.Exec("version", "set", encodeVersionSet(7, "tag-7"))
				_, err := pool.Write(ctx, oid, w, radosclient.OpFlagNone)
				Expect(err).NotTo(HaveOccurred())

				r := radosclient.NewReadOp()
				set := r.Exec("version", "set", encodeVersionSet(8, "tag-8"))
				read := r.Exec("version", "read", nil)
				Expect(pool.Read(ctx, oid, r, radosclient.OpFlagReturnVec)).Error().To(Succeed())
				_, err = set.Bytes()
				Expect(err).NotTo(HaveOccurred())
				out, err := read.Bytes()
				Expect(err).NotTo(HaveOccurred())
				// A replicated pool's OSD reads xattrs from the object store
				// (PrimaryLogPG::getattr_maybe_cache), so the read in the same
				// op sees the version from before the op, not the one it set.
				ver, tag := decodeVersionRead(out)
				Expect(ver).To(BeEquivalentTo(7))
				Expect(tag).To(Equal("tag-7"))

				// The read op's set persisted.
				again := radosclient.NewReadOp()
				reread := again.Exec("version", "read", nil)
				Expect(pool.Read(ctx, oid, again, radosclient.OpFlagNone)).Error().To(Succeed())
				out, err = reread.Bytes()
				Expect(err).NotTo(HaveOccurred())
				ver, tag = decodeVersionRead(out)
				Expect(ver).To(BeEquivalentTo(8))
				Expect(tag).To(Equal("tag-8"))
			})

			It("returns a modifying class method's output through a ReturnVec read op", func(ctx SpecContext) {
				w := radosclient.NewWriteOp()
				w.Create(false)
				_, err := pool.Write(ctx, oid, w, radosclient.OpFlagNone)
				Expect(err).NotTo(HaveOccurred())

				// cls_hello write_return_data sets xattr foo=bar, returns
				// "you might see this" and a positive rval of 42.
				r := radosclient.NewReadOp()
				res := r.Exec("hello", "write_return_data", nil)
				Expect(pool.Read(ctx, oid, r, radosclient.OpFlagReturnVec)).Error().To(Succeed())
				out, err := res.Bytes()
				Expect(err).NotTo(HaveOccurred())
				Expect(string(out)).To(Equal("you might see this"))

				after := radosclient.NewReadOp()
				xs := after.GetXattrs()
				Expect(pool.Read(ctx, oid, after, radosclient.OpFlagNone)).Error().To(Succeed())
				Expect(xs.Err).NotTo(HaveOccurred())
				Expect(xs.Xattrs).To(HaveKeyWithValue("foo", []byte("bar")))
			})

			It("reports a write op whose class method returns a positive value as a success", func(ctx SpecContext) {
				w := radosclient.NewWriteOp()
				w.Create(false)
				_, err := pool.Write(ctx, oid, w, radosclient.OpFlagNone)
				Expect(err).NotTo(HaveOccurred())

				// cls_hello write_return_data sets xattr foo=bar and returns
				// 42, which librados passes through only with ReturnVec set.
				wr := radosclient.NewWriteOp()
				res := wr.Exec("hello", "write_return_data", nil)
				_, err = pool.Write(ctx, oid, wr, radosclient.OpFlagReturnVec)
				Expect(err).NotTo(HaveOccurred())
				_, err = res.Bytes()
				Expect(err).NotTo(HaveOccurred())

				after := radosclient.NewReadOp()
				xs := after.GetXattrs()
				Expect(pool.Read(ctx, oid, after, radosclient.OpFlagNone)).Error().To(Succeed())
				Expect(xs.Err).NotTo(HaveOccurred())
				Expect(xs.Xattrs).To(HaveKeyWithValue("foo", []byte("bar")))
			})

			It("passes a write guarded by guard_bucket_resharding with a positive ret_err on a shard not resharding", func(ctx SpecContext) {
				ns, err := cluster.Pool(ctx, cephtest.RunPool(), namespace(cluster))
				Expect(err).NotTo(HaveOccurred())
				DeferCleanup(func() { Expect(ns.Close()).To(Succeed()) })

				initOp := radosclient.NewWriteOp()
				initOp.Create(true)
				initRes := initOp.Exec("rgw", "bucket_init_index", nil)
				_, err = ns.Write(ctx, oid, initOp, radosclient.OpFlagNone)
				Expect(err).NotTo(HaveOccurred())
				_, err = initRes.Bytes()
				Expect(err).NotTo(HaveOccurred())

				guarded := radosclient.NewWriteOp()
				guardRes := guarded.Exec("rgw", "guard_bucket_resharding", encodeGuardResharding(2300))
				guarded.SetXattr("user.rgw.guarded", []byte("yes"))
				_, err = ns.Write(ctx, oid, guarded, radosclient.OpFlagNone)
				Expect(err).NotTo(HaveOccurred())
				_, err = guardRes.Bytes()
				Expect(err).NotTo(HaveOccurred())

				after := radosclient.NewReadOp()
				xs := after.GetXattrs()
				Expect(ns.Read(ctx, oid, after, radosclient.OpFlagNone)).Error().To(Succeed())
				Expect(xs.Xattrs).To(HaveKeyWithValue("user.rgw.guarded", []byte("yes")))
			})

			It("reports a class method's errno through its result", func(ctx SpecContext) {
				r := radosclient.NewReadOp()
				res := r.Exec("version", "no_such_method", nil)
				Expect(pool.Read(ctx, oid, r, radosclient.OpFlagNone)).Error().To(HaveOccurred())
				_, err := res.Bytes()
				Expect(err).To(HaveOccurred())
			})

			It("keeps OS thread count flat with 512 reads in flight", func(ctx SpecContext) {
				w := radosclient.NewWriteOp()
				w.WriteFull(make([]byte, 4096))
				_, err := pool.Write(ctx, oid, w, radosclient.OpFlagNone)
				Expect(err).NotTo(HaveOccurred())

				// inflight counts the reads between their call and return;
				// peakInflight is its high-water mark over one burst.
				var inflight, peakInflight atomic.Int32
				burst := func() int {
					var wg sync.WaitGroup
					var failures atomic.Int32
					peakInflight.Store(0)
					stop := make(chan struct{})
					peak := make(chan int, 1)
					go func() {
						hi := osThreads()
						for {
							select {
							case <-stop:
								peak <- hi
								return
							case <-time.After(time.Millisecond):
								hi = max(hi, osThreads())
							}
						}
					}()
					for range 512 {
						wg.Go(func() {
							r := radosclient.NewReadOp()
							data := r.Read(0, 4096)
							raise(&peakInflight, inflight.Add(1))
							_, err := pool.Read(ctx, oid, r, radosclient.OpFlagNone)
							inflight.Add(-1)
							if err != nil || data.N != 4096 {
								failures.Add(1)
							}
						})
					}
					wg.Wait()
					close(stop)
					Expect(failures.Load()).To(BeZero())
					return <-peak
				}

				// The first burst starts the runtime's and librados's lazily
				// created threads, which belong in the baseline.
				burst()
				baseline := osThreads()
				during := burst()
				after := osThreads()
				AddReportEntry("threads", fmt.Sprintf("%s: baseline %d, during %d, after %d, peak reads in flight %d",
					mode, baseline, during, after, peakInflight.Load()))
				// Sync mode is the measured baseline and asserts nothing: its
				// thread rise swings between 0, once the runtime keeps the
				// threads an earlier sync burst parked, and dozens, and its
				// peak in flight is capped by how fast the runtime adds threads.
				if mode != goceph.ModeSync {
					// The positive control: most of the burst was in flight at
					// once, so a flat thread count is not an artifact of reads
					// finishing one by one.
					Expect(peakInflight.Load()).To(BeNumerically(">", 128), "peak reads in flight")
					Expect(during).To(BeNumerically("<=", baseline+16))
					Expect(after).To(BeNumerically("<=", baseline+16))
				}
			})

			// A synchronous op is not abandoned once started.
			if mode != goceph.ModeSync {
				It("returns ctx.Err when the context ends before the op completes", func(ctx SpecContext) {
					w := radosclient.NewWriteOp()
					w.WriteFull(make([]byte, 4096))
					_, err := pool.Write(ctx, oid, w, radosclient.OpFlagNone)
					Expect(err).NotTo(HaveOccurred())

					canceled := 0
					for range 64 {
						r := radosclient.NewReadOp()
						r.Read(0, 4096)
						_, err := pool.Read(newCancelAfterCheck(ctx), oid, r, radosclient.OpFlagNone)
						if err != nil {
							Expect(err).To(MatchError(context.Canceled))
							canceled++
						}
					}
					Expect(canceled).To(BeNumerically(">", 0))
					// Close waits for the reaped completions; the cleanup would hang otherwise.
				})
			}

			It("sends nothing of an op whose OnSubmit refuses it, and holds nothing for it", func(ctx SpecContext) {
				errRefused := errors.New("refused")
				before := statsReporter(cluster).Stats()
				w := radosclient.NewWriteOp()
				w.WriteFull([]byte("refused"))
				w.OnSubmit(func(func()) error { return errRefused })
				_, err := pool.Write(ctx, oid, w, radosclient.OpFlagNone)
				Expect(err).To(BeIdenticalTo(errRefused))
				after := statsReporter(cluster).Stats()
				Expect(after.InflightOps).To(Equal(before.InflightOps))
				Expect(after.InflightBytes).To(Equal(before.InflightBytes))
				r := radosclient.NewReadOp()
				r.Stat()
				_, err = pool.Read(ctx, oid, r, radosclient.OpFlagNone)
				Expect(err).To(MatchError(radosclient.ErrNotFound))
			})

			// The blocking Operate cannot say when librados has its op.
			if mode != goceph.ModeSync {
				It("carries out the ops of an object in the order OnSubmit has them sent", func(ctx SpecContext) {
					const ops = 256
					versions := make([]uint64, ops)
					sent := make([]chan struct{}, ops+1)
					for i := range sent {
						sent[i] = make(chan struct{})
					}
					close(sent[0])
					var g errgroup.Group
					// The last starts first, so that an op that did not wait its
					// turn would land out of it.
					for i := ops - 1; i >= 0; i-- {
						g.Go(func() (err error) {
							w := radosclient.NewWriteOp()
							w.WriteFull([]byte(strconv.Itoa(i)))
							w.OnSubmit(func(send func()) error {
								defer close(sent[i+1])
								select {
								case <-sent[i]:
								case <-ctx.Done():
									return ctx.Err()
								}
								send()
								return nil
							})
							versions[i], err = pool.Write(ctx, oid, w, radosclient.OpFlagNone)
							return err
						})
					}
					Expect(g.Wait()).To(Succeed())
					Expect(slices.IsSorted(versions)).To(BeTrue(), "%v", versions)
					Expect(slices.Compact(slices.Clone(versions))).To(HaveLen(ops))
				})
			}

			It("never lets more than the op limit into librados", func(ctx SpecContext) {
				small := cfg
				small.MaxInflightOps, small.MaxInflightBytes = 8, 1<<20
				cl, err := goceph.Connect(ctx, small)
				Expect(err).NotTo(HaveOccurred())
				DeferCleanup(func() { Expect(cl.Close()).To(Succeed()) })
				limited, err := cl.Pool(ctx, cephtest.RunPool(), ns)
				Expect(err).NotTo(HaveOccurred())
				DeferCleanup(func() { Expect(limited.Close()).To(Succeed()) })
				stats := statsReporter(cl)

				// Four 64 KiB objects, then 256 concurrent reads of them.
				names := make([]string, 4)
				for i := range names {
					names[i] = oid + "-" + strconv.Itoa(i)
					w := radosclient.NewWriteOp()
					w.WriteFull(make([]byte, 64<<10))
					_, err := limited.Write(ctx, names[i], w, radosclient.OpFlagNone)
					Expect(err).NotTo(HaveOccurred())
				}
				// The spec holds the whole op limit while the reads start, so
				// that each of them parks: a sync read holds its slot on an OS
				// thread inside librados, and whether a free-running burst ever
				// fills the limit depends on how fast the runtime starts those
				// threads. The holds are bounded: a limit below 8 would park
				// them for good.
				held := goceph.ClusterLimiter(cl)
				hold, cancel := context.WithTimeout(ctx, 5*time.Second)
				defer cancel()
				for i := range 8 {
					Expect(held.Acquire(hold, 0)).To(Succeed(), "holding op slot %d of the client's 8", i+1)
				}
				var peak atomic.Int32
				var g errgroup.Group
				for i := range 256 {
					g.Go(func() error {
						op := radosclient.NewReadOp()
						op.Read(0, 64<<10)
						_, err := limited.Read(ctx, names[i%len(names)], op, radosclient.OpFlagNone)
						raise(&peak, int32(stats.Stats().InflightOps))
						return err
					})
				}
				Eventually(func() uint64 { return stats.Stats().ThrottleWaits }).WithContext(ctx).
					WithTimeout(time.Minute).WithPolling(10*time.Millisecond).Should(BeEquivalentTo(256), "reads parked on the held limit")
				for range 8 {
					held.Release(0)
				}
				Expect(g.Wait()).To(Succeed())
				AddReportEntry("limiter", fmt.Sprintf("%s: peak in-flight ops %d, throttle waits %d",
					mode, peak.Load(), stats.Stats().ThrottleWaits))
				Expect(peak.Load()).To(BeNumerically("<=", 8), "in-flight ops observed")
				Expect(peak.Load()).To(BeNumerically(">", 1), "the reads overlapped")
				Expect(stats.Stats().ThrottleWaits).To(BeEquivalentTo(256), "every read parked once")
			})

			It("counts the operations and payload bytes it submits, and gives back every budget", func(ctx SpecContext) {
				cl, err := goceph.Connect(ctx, cfg)
				Expect(err).NotTo(HaveOccurred())
				DeferCleanup(func() { Expect(cl.Close()).To(Succeed()) })
				counted, err := cl.Pool(ctx, cephtest.RunPool(), ns)
				Expect(err).NotTo(HaveOccurred())
				stats := statsReporter(cl)

				w := radosclient.NewWriteOp()
				w.WriteFull(make([]byte, 1000))
				// The limiter weighs the xattr, but it is not payload.
				w.SetXattr("user.rgw.counted", []byte("no"))
				_, err = counted.Write(ctx, oid, w, radosclient.OpFlagNone)
				Expect(err).NotTo(HaveOccurred())
				r := radosclient.NewReadOp()
				r.Stat()
				r.Read(0, 300)
				_, err = counted.Read(ctx, oid, r, radosclient.OpFlagNone)
				Expect(err).NotTo(HaveOccurred())
				missing := radosclient.NewReadOp()
				missing.Read(0, 20)
				_, err = counted.Read(ctx, oid+"-missing", missing, radosclient.OpFlagNone)
				Expect(err).To(MatchError(radosclient.ErrNotFound), "a failed op was still submitted")
				Expect(stats.Stats()).To(Equal(radosclient.Stats{ReadOps: 2, WriteOps: 1, ReadBytes: 320, WriteBytes: 1000}))

				if mode != goceph.ModeSync {
					// An abandoned read keeps its budget until librados is
					// done with its buffer, then the reaper gives it back.
					for range 16 {
						r := radosclient.NewReadOp()
						r.Read(0, 1000)
						if _, readErr := counted.Read(newCancelAfterCheck(ctx), oid, r, radosclient.OpFlagNone); readErr != nil {
							Expect(readErr).To(MatchError(context.Canceled))
						}
					}
					Eventually(stats.Stats).WithTimeout(30 * time.Second).WithPolling(10 * time.Millisecond).
						Should(And(HaveField("InflightOps", BeZero()), HaveField("InflightBytes", BeZero())))
				}

				Expect(counted.Close()).To(Succeed())
				before := stats.Stats()
				closed := radosclient.NewReadOp()
				closed.Read(0, 1000)
				_, err = counted.Read(ctx, oid, closed, radosclient.OpFlagNone)
				Expect(err).To(MatchError(radosclient.ErrClosed))
				Expect(stats.Stats()).To(Equal(before), "a refused op is not counted and gives its budget back")
			})

			It("reports a non-zero instance id of its own, and keeps it after Close", func(ctx SpecContext) {
				Expect(cluster.InstanceID()).NotTo(BeZero())
				c2, err := goceph.Connect(ctx, cfg)
				Expect(err).NotTo(HaveOccurred())
				id := c2.InstanceID()
				Expect(id).NotTo(BeZero())
				Expect(id).NotTo(Equal(cluster.InstanceID()), "each connection is its own client")
				Expect(c2.Close()).To(Succeed())
				Expect(c2.InstanceID()).To(Equal(id))
			})

			It("reports the required OSD release", func(ctx SpecContext) {
				name, err := cluster.RequiredOSDRelease(ctx)
				Expect(err).NotTo(HaveOccurred())
				Expect(name).To(Equal(expectedRelease(cfg.ConfigFile)))

				rel, err := goceph.Release(ctx, cluster)
				Expect(err).NotTo(HaveOccurred())
				want, ok := denc.ParseRelease(name)
				Expect(ok).To(BeTrue())
				Expect(rel).To(Equal(want))
			})

			It("sets the object locator on a WithLocator pool", func(ctx SpecContext) {
				loc := pool.WithLocator("locator-" + oid)
				w := radosclient.NewWriteOp()
				w.WriteFull([]byte("located"))
				_, err := loc.Write(ctx, oid, w, radosclient.OpFlagNone)
				Expect(err).NotTo(HaveOccurred())

				r := radosclient.NewReadOp()
				data := r.Read(0, 16)
				Expect(loc.Read(ctx, oid, r, radosclient.OpFlagNone)).Error().To(Succeed())
				Expect(string(data.Data)).To(Equal("located"))

				plain := radosclient.NewReadOp()
				plain.Stat()
				Expect(pool.Read(ctx, oid, plain, radosclient.OpFlagNone)).Error().To(MatchError(radosclient.ErrNotFound))
			})

			It("takes and releases an exclusive lock", func(ctx SpecContext) {
				Expect(pool.LockExclusive(ctx, oid, "lk", "c1", "d", time.Minute, 0)).To(Succeed())
				lockers, err := pool.ListLockers(ctx, oid, "lk")
				Expect(err).NotTo(HaveOccurred())
				Expect(lockers).To(HaveLen(1))
				Expect(lockers[0].Cookie).To(Equal("c1"))
				Expect(pool.LockExclusive(ctx, oid, "lk", "c1", "d", time.Minute, 0)).
					To(MatchError(radosclient.ErrExists))
				Expect(pool.LockExclusive(ctx, oid, "lk", "c1", "d", time.Minute, radosclient.LockRenew)).To(Succeed())
				Expect(pool.Unlock(ctx, oid, "lk", "c1")).To(Succeed())
				Expect(pool.Unlock(ctx, oid, "lk", "c1")).To(MatchError(radosclient.ErrNotFound))
			})

			It("delivers a notify to a watcher and returns its ack", func(ctx SpecContext) {
				w := radosclient.NewWriteOp()
				w.Create(false)
				_, err := pool.Write(ctx, oid, w, radosclient.OpFlagNone)
				Expect(err).NotTo(HaveOccurred())

				got := make(chan []byte, 1)
				watch, err := pool.Watch(ctx, oid, func(_, _ uint64, payload []byte) { got <- payload })
				Expect(err).NotTo(HaveOccurred())
				DeferCleanup(func() { Expect(watch.Close()).To(Succeed()) })

				acks, err := pool.Notify(ctx, oid, []byte("ping"), 10*time.Second)
				Expect(err).NotTo(HaveOccurred())
				Expect(acks).To(HaveLen(1))
				Eventually(got).Should(Receive(Equal([]byte("ping"))))
			})

			It("reads a zero-length range as the whole object, which fits only when empty", func(ctx SpecContext) {
				empty := radosclient.NewWriteOp()
				empty.Create(false)
				_, err := pool.Write(ctx, oid, empty, radosclient.OpFlagNone)
				Expect(err).NotTo(HaveOccurred())
				r := radosclient.NewReadOp()
				data := r.Read(0, 0)
				Expect(pool.Read(ctx, oid, r, radosclient.OpFlagNone)).Error().To(Succeed())
				Expect(data.Err).NotTo(HaveOccurred())
				Expect(data.N).To(BeZero())

				full := radosclient.NewWriteOp()
				full.WriteFull([]byte("hello"))
				_, err = pool.Write(ctx, oid, full, radosclient.OpFlagNone)
				Expect(err).NotTo(HaveOccurred())
				r = radosclient.NewReadOp()
				data = r.Read(0, 0)
				Expect(pool.Read(ctx, oid, r, radosclient.OpFlagNone)).Error().To(Succeed())
				Expect(data.Err).To(MatchError(radosclient.ErrRange))
				Expect(data.N).To(BeZero())
			})

			It("keeps locators apart when operations share pooled I/O contexts", func(ctx SpecContext) {
				locs := []radosclient.Pool{pool.WithLocator("loc-a-" + oid), pool.WithLocator("loc-b-" + oid), pool}
				var wg sync.WaitGroup
				var failures atomic.Int32
				for i := range 96 {
					wg.Go(func() {
						p := locs[i%len(locs)]
						name := fmt.Sprintf("%s-%d", oid, i)
						body := []byte(name)
						w := radosclient.NewWriteOp()
						w.WriteFull(body)
						if _, err := p.Write(ctx, name, w, radosclient.OpFlagNone); err != nil {
							failures.Add(1)
							return
						}
						for j, other := range locs {
							r := radosclient.NewReadOp()
							data := r.Read(0, 64)
							_, err := other.Read(ctx, name, r, radosclient.OpFlagNone)
							if j == i%len(locs) {
								if err != nil || string(data.Data) != name {
									failures.Add(1)
								}
							} else if !errors.Is(err, radosclient.ErrNotFound) {
								failures.Add(1)
							}
						}
					})
				}
				wg.Wait()
				Expect(failures.Load()).To(BeZero())
			})

			It("closes the cluster with an open pool and operations in flight", func(ctx SpecContext) {
				w := radosclient.NewWriteOp()
				w.WriteFull(make([]byte, 4096))
				_, err := pool.Write(ctx, oid, w, radosclient.OpFlagNone)
				Expect(err).NotTo(HaveOccurred())

				if mode != goceph.ModeSync {
					// Abandoned reads leave completions in flight for Close.
					for range 16 {
						r := radosclient.NewReadOp()
						r.Read(0, 4096)
						if _, readErr := pool.Read(newCancelAfterCheck(ctx), oid, r, radosclient.OpFlagNone); readErr != nil {
							Expect(readErr).To(MatchError(context.Canceled))
						}
					}
				}
				var wg sync.WaitGroup
				var closedErrs atomic.Int32
				stop := make(chan struct{})
				for range 32 {
					wg.Go(func() {
						for {
							select {
							case <-stop:
								return
							default:
							}
							r := radosclient.NewReadOp()
							r.Read(0, 4096)
							if _, readErr := pool.Read(ctx, oid, r, radosclient.OpFlagNone); readErr != nil {
								if isClosed(readErr) {
									closedErrs.Add(1)
								}
								return
							}
						}
					})
				}
				time.Sleep(20 * time.Millisecond)
				Expect(cluster.Close()).To(Succeed())
				close(stop)
				wg.Wait()
				Expect(closedErrs.Load()).To(BeNumerically(">", 0))

				r := radosclient.NewReadOp()
				r.Stat()
				_, err = pool.Read(ctx, oid, r, radosclient.OpFlagNone)
				Expect(err).To(MatchError(radosclient.ErrClosed))
				_, err = cluster.Pool(ctx, cephtest.RunPool(), ns)
				Expect(err).To(HaveOccurred())
				Expect(pool.Close()).To(Succeed())
			})

			It("races Pool.Close and Cluster.Close with operations and pool opens in flight", func(ctx SpecContext) {
				for range 8 {
					c2, err := goceph.Connect(ctx, cfg)
					Expect(err).NotTo(HaveOccurred())
					p2, err := c2.Pool(ctx, cephtest.RunPool(), ns)
					Expect(err).NotTo(HaveOccurred())
					w := radosclient.NewWriteOp()
					w.WriteFull(make([]byte, 4096))
					_, err = p2.Write(ctx, oid, w, radosclient.OpFlagNone)
					Expect(err).NotTo(HaveOccurred())

					if mode != goceph.ModeSync {
						for range 8 {
							r := radosclient.NewReadOp()
							r.Read(0, 4096)
							if _, readErr := p2.Read(newCancelAfterCheck(ctx), oid, r, radosclient.OpFlagNone); readErr != nil {
								Expect(readErr).To(MatchError(context.Canceled))
							}
						}
					}

					var unexpected atomic.Int32
					var wg sync.WaitGroup
					for range 16 {
						wg.Go(func() {
							for {
								r := radosclient.NewReadOp()
								r.Read(0, 4096)
								if _, readErr := p2.Read(ctx, oid, r, radosclient.OpFlagNone); readErr != nil {
									if !isClosed(readErr) {
										unexpected.Add(1)
									}
									return
								}
							}
						})
					}
					wg.Go(func() {
						for {
							p3, openErr := c2.Pool(ctx, cephtest.RunPool(), ns)
							if openErr != nil {
								if !isClosed(openErr) {
									unexpected.Add(1)
								}
								return
							}
							if closeErr := p3.Close(); closeErr != nil {
								unexpected.Add(1)
							}
						}
					})

					time.Sleep(5 * time.Millisecond)
					closes := make(chan error, 2)
					go func() { closes <- p2.Close() }()
					go func() { closes <- c2.Close() }()
					Eventually(closes).WithTimeout(30 * time.Second).Should(Receive(Succeed()))
					Eventually(closes).WithTimeout(30 * time.Second).Should(Receive(Succeed()))
					wg.Wait()
					Expect(unexpected.Load()).To(BeZero())
					Expect(p2.Close()).To(Succeed())
					Expect(c2.Close()).To(Succeed())
				}
			})

			It("refuses cluster calls after Close", func(ctx SpecContext) {
				c2, err := goceph.Connect(ctx, cfg)
				Expect(err).NotTo(HaveOccurred())
				Expect(c2.Close()).To(Succeed())

				_, _, err = c2.MonCommand(ctx, []byte(`{"prefix":"osd dump","format":"json"}`))
				Expect(isClosed(err)).To(BeTrue(), "%v", err)
				_, err = c2.ConfigGet("fsid")
				Expect(isClosed(err)).To(BeTrue(), "%v", err)
				_, err = c2.RequiredOSDRelease(ctx)
				Expect(isClosed(err)).To(BeTrue(), "%v", err)
				_, err = c2.Pool(ctx, cephtest.RunPool(), ns)
				Expect(isClosed(err)).To(BeTrue(), "%v", err)
			})

			It("leaves the parent open when a WithLocator pool closes, even for the empty locator", func(ctx SpecContext) {
				w := radosclient.NewWriteOp()
				w.WriteFull([]byte("still here"))
				_, err := pool.Write(ctx, oid, w, radosclient.OpFlagNone)
				Expect(err).NotTo(HaveOccurred())

				Expect(pool.WithLocator("").Close()).To(Succeed())
				Expect(pool.WithLocator("some-key").Close()).To(Succeed())

				r := radosclient.NewReadOp()
				data := r.Read(0, 16)
				Expect(pool.WithLocator("").Read(ctx, oid, r, radosclient.OpFlagNone)).Error().To(Succeed())
				Expect(string(data.Data)).To(Equal("still here"))
			})

			It("stops a watch whose unwatch fails", func(ctx SpecContext) {
				w := radosclient.NewWriteOp()
				w.Create(false)
				_, err := pool.Write(ctx, oid, w, radosclient.OpFlagNone)
				Expect(err).NotTo(HaveOccurred())
				watch, err := pool.Watch(ctx, oid, func(_, _ uint64, _ []byte) {})
				Expect(err).NotTo(HaveOccurred())

				rm := radosclient.NewWriteOp()
				rm.Remove()
				_, err = pool.Write(ctx, oid, rm, radosclient.OpFlagNone)
				Expect(err).NotTo(HaveOccurred())

				closed := make(chan error, 1)
				go func() { closed <- watch.Close() }()
				Eventually(closed).WithTimeout(30 * time.Second).Should(Receive(MatchError(radosclient.ErrNotFound)))
				Eventually(goceph.WatchStopped(watch)).Should(BeClosed())
				Expect(watch.Close()).To(MatchError(radosclient.ErrNotFound))

				poolClosed := make(chan error, 1)
				go func() { poolClosed <- pool.Close() }()
				Eventually(poolClosed).WithTimeout(30 * time.Second).Should(Receive(Succeed()))
			})

			It("reports a watch the OSD disconnects when its object is removed", func(ctx SpecContext) {
				w := radosclient.NewWriteOp()
				w.Create(false)
				_, err := pool.Write(ctx, oid, w, radosclient.OpFlagNone)
				Expect(err).NotTo(HaveOccurred())
				watch, err := pool.Watch(ctx, oid, func(_, _ uint64, _ []byte) {})
				Expect(err).NotTo(HaveOccurred())
				Consistently(watch.Err()).WithTimeout(time.Second).ShouldNot(Receive(), "a healthy watch")

				rm := radosclient.NewWriteOp()
				rm.Remove()
				_, err = pool.Write(ctx, oid, rm, radosclient.OpFlagNone)
				Expect(err).NotTo(HaveOccurred())

				var broken error
				Eventually(watch.Err()).WithTimeout(30 * time.Second).Should(Receive(&broken))
				var seamErr *radosclient.Error
				Expect(errors.As(broken, &seamErr)).To(BeTrue(), "%v", broken)
				Expect(seamErr.Errno).To(BeEquivalentTo(syscall.ENOTCONN), "%v", broken)

				Expect(watch.Close()).To(MatchError(radosclient.ErrNotFound))
				Expect(watch.Err()).To(BeClosed())
			})

			It("closes an outstanding watch when the pool closes", func(ctx SpecContext) {
				w := radosclient.NewWriteOp()
				w.Create(false)
				_, err := pool.Write(ctx, oid, w, radosclient.OpFlagNone)
				Expect(err).NotTo(HaveOccurred())
				watch, err := pool.Watch(ctx, oid, func(_, _ uint64, _ []byte) {})
				Expect(err).NotTo(HaveOccurred())

				poolClosed := make(chan error, 1)
				go func() { poolClosed <- pool.Close() }()
				Eventually(poolClosed).WithTimeout(30 * time.Second).Should(Receive(Succeed()))
				Expect(goceph.WatchStopped(watch)).To(BeClosed())
				Expect(watch.Close()).To(Succeed())
			})

			It("lists an object with its locator, which then reads it back", func(ctx SpecContext) {
				ns, err := cluster.Pool(ctx, cephtest.RunPool(), namespace(cluster))
				Expect(err).NotTo(HaveOccurred())
				DeferCleanup(func() { Expect(ns.Close()).To(Succeed()) })

				w := radosclient.NewWriteOp()
				w.WriteFull([]byte("located"))
				_, err = ns.WithLocator("key-"+oid).Write(ctx, "obj", w, radosclient.OpFlagNone)
				Expect(err).NotTo(HaveOccurred())
				plain := radosclient.NewWriteOp()
				plain.Create(false)
				_, err = ns.Write(ctx, "plain", plain, radosclient.OpFlagNone)
				Expect(err).NotTo(HaveOccurred())

				listed := map[string]string{}
				Expect(ns.ListObjects(ctx, func(oid, locator string) error {
					listed[oid] = locator
					return nil
				})).To(Succeed())
				Expect(listed).To(Equal(map[string]string{"obj": "key-" + oid, "plain": ""}))

				r := radosclient.NewReadOp()
				data := r.Read(0, 16)
				Expect(ns.WithLocator(listed["obj"]).Read(ctx, "obj", r, radosclient.OpFlagNone)).Error().To(Succeed())
				Expect(string(data.Data)).To(Equal("located"))
			})

			It("lists the objects in the namespace", func(ctx SpecContext) {
				ns, err := cluster.Pool(ctx, cephtest.RunPool(), namespace(cluster))
				Expect(err).NotTo(HaveOccurred())
				DeferCleanup(func() { Expect(ns.Close()).To(Succeed()) })
				for _, name := range []string{"a", "b"} {
					w := radosclient.NewWriteOp()
					w.Create(false)
					_, err := ns.Write(ctx, name, w, radosclient.OpFlagNone)
					Expect(err).NotTo(HaveOccurred())
				}
				var names []string
				Expect(ns.ListObjects(ctx, func(oid, _ string) error {
					names = append(names, oid)
					return nil
				})).To(Succeed())
				Expect(names).To(ConsistOf("a", "b"))
			})
		})
	}
})

// listAll returns every object ListObjects reports, in its order.
func listAll(ctx context.Context, p radosclient.Pool) []string {
	GinkgoHelper()
	var oids []string
	Expect(p.ListObjects(ctx, func(oid, _ string) error {
		oids = append(oids, oid)
		return nil
	})).To(Succeed())
	return oids
}

// pageFrom pages p from token in pages of limit until the listing ends and
// returns what the pages delivered, failing once they deliver more than
// bound objects.
func pageFrom(ctx context.Context, p radosclient.Pool, token string, limit, bound int) []string {
	GinkgoHelper()
	var paged []string
	for {
		page := 0
		next, more, err := p.ListObjectsFrom(ctx, token, limit, func(oid, _ string) error {
			paged = append(paged, oid)
			page++
			return nil
		})
		Expect(err).NotTo(HaveOccurred())
		Expect(len(paged)).To(BeNumerically("<=", bound), "the pages deliver no object twice")
		if !more {
			Expect(next).To(BeEmpty())
			return paged
		}
		Expect(page).To(Equal(limit), "a page that is not the last is full")
		token = next
	}
}

// hobjectOrder compares two names of one namespace without locators as
// RADOS lists them.
func hobjectOrder(ns string) func(a, b string) int {
	return func(a, b string) int {
		pa, pb := radosclient.NewListPos(ns, a, ""), radosclient.NewListPos(ns, b, "")
		switch {
		case pa.After(pb):
			return 1
		case pb.After(pa):
			return -1
		}
		return 0
	}
}

var _ = Describe("goceph listing pages and the fsid", cephtest.CheckCluster, func() {
	var cluster radosclient.Cluster

	// Not cephlink's connection, which would keep the process in one completion
	// mode.
	BeforeEach(func(ctx SpecContext) {
		var err error
		cluster, err = goceph.Connect(ctx, cephlink.Config())
		Expect(err).NotTo(HaveOccurred())
		DeferCleanup(func() { Expect(cluster.Close()).To(Succeed()) })
	})

	// fill opens the run's pool's namespace ns and writes names there.
	fill := func(ctx context.Context, ns string, names []string) radosclient.Pool {
		GinkgoHelper()
		pool, err := cluster.Pool(ctx, cephtest.RunPool(), ns)
		Expect(err).NotTo(HaveOccurred())
		DeferCleanup(func() { Expect(pool.Close()).To(Succeed()) })
		for _, oid := range names {
			w := radosclient.NewWriteOp()
			w.Create(false)
			_, err = pool.Write(ctx, oid, w, radosclient.OpFlagNone)
			Expect(err).NotTo(HaveOccurred())
		}
		return pool
	}

	It("reports the fsid the monitors answer ceph fsid with", func(ctx SpecContext) {
		out, status, err := cluster.MonCommand(ctx, []byte(`{"prefix": "fsid", "format": "json"}`))
		Expect(err).NotTo(HaveOccurred(), "mon command fsid: %s", status)
		var mon struct {
			FSID string `json:"fsid"`
		}
		Expect(json.Unmarshal(out, &mon)).To(Succeed())
		Expect(mon.FSID).To(MatchRegexp(`^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`))
		Expect(cluster.FSID()).To(Equal(mon.FSID))
	})

	DescribeTable("pages a namespace into its full listing",
		func(ctx SpecContext, limit int) {
			var names []string
			for i := range 20 {
				names = append(names, fmt.Sprintf("page-%02d", i))
			}
			pool := fill(ctx, namespace(cluster), names)
			all := listAll(ctx, pool)
			Expect(all).To(ConsistOf(names))
			Expect(pageFrom(ctx, pool, "", limit, len(all))).To(Equal(all))
		},
		Entry("one at a time", 1),
		Entry("two at a time", 2),
		Entry("seven at a time", 7),
	)

	It("lists a namespace in hobject order and resumes inside placement groups and same-hash pairs", func(ctx SpecContext) {
		// The pairs share a placement hash only in this namespace, whose name
		// no other spec takes in the run's pool.
		const ns = "users.uid"
		pairs := [][2]string{{"user-155108", "user-327421"}, {"user-318489", "user-326802"}}
		var names []string
		for _, pair := range pairs {
			Expect(radosclient.PlacementHash(ns, pair[0])).To(Equal(radosclient.PlacementHash(ns, pair[1])))
			names = append(names, pair[0], pair[1])
		}
		for i := range 50 {
			names = append(names, fmt.Sprintf("nlist-%02d", i))
		}

		emptied(cluster, ns)
		pool := fill(ctx, ns, names)
		all := listAll(ctx, pool)
		Expect(all).To(ConsistOf(names))
		Expect(slices.IsSortedFunc(all, hobjectOrder(ns))).To(BeTrue(), "RADOS lists by bit-reversed placement hash, then by name")

		// Pages end at cuts, indexes into all: the first object whose
		// placement group lists an object of another hash before it, so
		// that resuming after it replays that object, and the first name of
		// each pair.
		pgNum := poolPGNum(ctx, cluster, cephtest.RunPool())
		group := func(oid string) uint32 { return stableMod(radosclient.PlacementHash(ns, oid), pgNum) }
		replay := -1
		for i := 1; i < len(all) && replay < 0; i++ {
			prev := all[i-1]
			if group(prev) == group(all[i]) && radosclient.PlacementHash(ns, prev) != radosclient.PlacementHash(ns, all[i]) {
				replay = i
			}
		}
		Expect(replay).To(BeNumerically(">", 0), "a placement group of the %d holds two hashes", pgNum)
		cuts := []int{replay}
		for _, pair := range pairs {
			i := slices.Index(all, pair[0])
			Expect(all[i+1]).To(Equal(pair[1]), "a same-hash pair lists together, by name")
			cuts = append(cuts, i)
		}
		slices.Sort(cuts)
		cuts = slices.Compact(cuts)
		Expect(cuts[len(cuts)-1]).To(BeNumerically("<", len(all)-1), "every cut leaves objects to resume to")

		// The replay cut's last object is removed before the resume after it.
		token, start := "", 0
		for _, cut := range cuts {
			var page []string
			next, more, err := pool.ListObjectsFrom(ctx, token, cut+1-start, func(oid, _ string) error {
				page = append(page, oid)
				return nil
			})
			Expect(err).NotTo(HaveOccurred())
			Expect(more).To(BeTrue())
			Expect(page).To(Equal(all[start : cut+1]))
			if cut == replay {
				removeObject(pool, all[cut])
			}
			token, start = next, cut+1
		}
		Expect(pageFrom(ctx, pool, token, 3, len(all))).To(Equal(all[start:]))
	})
})

// poolPGNum reads a pool's pg_num through the osd pool get mon command.
func poolPGNum(ctx context.Context, c radosclient.Cluster, pool string) uint32 {
	GinkgoHelper()
	cmd, err := json.Marshal(map[string]string{"prefix": "osd pool get", "pool": pool, "var": "pg_num", "format": "json"})
	Expect(err).NotTo(HaveOccurred())
	out, status, err := c.MonCommand(ctx, cmd)
	Expect(err).NotTo(HaveOccurred(), "osd pool get: %s", status)
	var got struct {
		PGNum uint32 `json:"pg_num"`
	}
	Expect(json.Unmarshal(out, &got)).To(Succeed())
	Expect(got.PGNum).To(BeNumerically(">", 0))
	return got.PGNum
}

// stableMod is the placement group of hash h in a pool of pgNum groups:
// pg_pool_t::raw_hash_to_pg, ceph_stable_mod over pg_num_mask
// (https://github.com/ceph/ceph/blob/v19.2.6/src/include/rados.h#L96-L102;
// https://github.com/ceph/ceph/blob/v19.2.6/src/osd/osd_types.cc#L1662-L1665
// and
// https://github.com/ceph/ceph/blob/v19.2.6/src/osd/osd_types.cc#L1798-L1801 at v19.2.6,
// https://github.com/ceph/ceph/blob/v20.2.4/src/osd/osd_types.cc#L1671-L1673
// and
// https://github.com/ceph/ceph/blob/v20.2.4/src/osd/osd_types.cc#L1807-L1810 at v20.2.4).
func stableMod(h, pgNum uint32) uint32 {
	mask := uint32(1)<<bits.Len32(pgNum-1) - 1
	if h&mask < pgNum {
		return h & mask
	}
	return h & (mask >> 1)
}

// serviceMapTimeout bounds a wait for the manager, which publishes its
// service map on its tick and hears a status with the client's next report.
const serviceMapTimeout = time.Minute

// forcedUnregisterWait replaces mgr_client_service_daemon_unregister_timeout,
// 1 s, the wait a registered connection's shutdown makes on the manager's
// answer to its close
// (https://github.com/ceph/ceph/blob/v19.2.7/src/common/options/global.yaml.in#L6422-L6426 at v19.2.7,
// https://github.com/ceph/ceph/blob/v20.2.4/src/common/options/global.yaml.in#L6588-L6592 at v20.2.4;
// https://github.com/ceph/ceph/blob/v19.2.7/src/mgr/MgrClient.cc#L82-L94 at v19.2.7,
// https://github.com/ceph/ceph/blob/v20.2.4/src/mgr/MgrClient.cc#L83-L95 at v20.2.4).
// The manager answers a registration with the report period
// (https://github.com/ceph/ceph/blob/v19.2.7/src/mgr/DaemonServer.cc#L564 at v19.2.7,
// https://github.com/ceph/ceph/blob/v20.2.4/src/mgr/DaemonServer.cc#L568 at v20.2.4),
// and the client sends a stats report at once and then every
// mgr_stats_period, 5 s
// (https://github.com/ceph/ceph/blob/v19.2.7/src/mgr/MgrClient.cc#L484-L488 at v19.2.7,
// https://github.com/ceph/ceph/blob/v20.2.4/src/mgr/MgrClient.cc#L478-L482 at v20.2.4;
// https://github.com/ceph/ceph/blob/v19.2.7/src/mgr/MgrClient.cc#L312-L323 at v19.2.7,
// https://github.com/ceph/ceph/blob/v20.2.4/src/mgr/MgrClient.cc#L313-L324 at v20.2.4;
// https://github.com/ceph/ceph/blob/v19.2.7/src/common/options/mgr.yaml.in#L25-L35 at v19.2.7,
// https://github.com/ceph/ceph/blob/v20.2.4/src/common/options/mgr.yaml.in#L25-L35 at v20.2.4).
// A wait longer than the period therefore holds a due report whenever Close
// comes, and the 2 s past the period leave the manager's rejection of it,
// the reconnect and the new registration time to land within the wait. It
// assumes the manager's period: one whose dispatch queue backs up past
// mgr_stats_period_autotune_queue_threshold, 100, raises it
// (https://github.com/ceph/ceph/blob/v19.2.7/src/common/options/mgr.yaml.in#L36-L64 at v19.2.7,
// https://github.com/ceph/ceph/blob/v20.2.4/src/common/options/mgr.yaml.in#L36-L64 at v20.2.4).
const forcedUnregisterWait = 7 * time.Second

// serviceMapDaemon is a daemon's entry in the manager's service dump.
type serviceMapDaemon struct {
	GID      uint64            `json:"gid"`
	Metadata map[string]string `json:"metadata"`
	// ServiceRegistration's Raw is the entry compacted.
	cephtest.ServiceRegistration
}

// serviceMapReader reads the manager's service map over a bare librados
// connection of its own, since the seam carries no manager command.
type serviceMapReader struct{ conn *rados.Conn }

// newServiceMapReader connects as goceph.Connect connects for cfg, so that the
// two connections of a spec name the same cluster and entity, and shuts the
// connection down when the spec ends.
func newServiceMapReader(cfg goceph.Config) *serviceMapReader {
	GinkgoHelper()
	cfg = goceph.WithDefaults(cfg)
	conn, err := rados.NewConnWithClusterAndUser(cfg.Cluster, cfg.Name)
	Expect(err).NotTo(HaveOccurred())
	DeferCleanup(conn.Shutdown)
	Expect(conn.ReadConfigFile(cfg.ConfigFile)).To(Succeed())
	// librados waits for a manager command forever unless this is set, which
	// it applies to manager commands as to monitor ones
	// (https://github.com/ceph/ceph/blob/v19.2.7/src/librados/RadosClient.cc#L861-L880 at v19.2.7,
	// https://github.com/ceph/ceph/blob/v20.2.4/src/librados/RadosClient.cc#L863-L883 at v20.2.4).
	Expect(conn.SetConfigOption("rados_mon_op_timeout", "30")).To(Succeed())
	Expect(conn.Connect()).To(Succeed())
	return &serviceMapReader{conn}
}

// get runs the manager command prefix with JSON output and decodes the answer into v.
func (r *serviceMapReader) get(prefix string, v any) error {
	cmd, err := json.Marshal(map[string]string{"prefix": prefix, "format": "json"})
	if err != nil {
		return err
	}
	out, _, err := r.conn.MgrCommand([][]byte{cmd})
	if err != nil {
		return err
	}
	return json.Unmarshal(out, v)
}

// daemons returns the daemons service dump lists under service, by name.
func (r *serviceMapReader) daemons(service string) (map[string]serviceMapDaemon, error) {
	var dump struct {
		Services map[string]struct {
			Daemons map[string]json.RawMessage `json:"daemons"`
		} `json:"services"`
	}
	if err := r.get("service dump", &dump); err != nil {
		return nil, err
	}
	daemons := map[string]serviceMapDaemon{}
	for name, raw := range dump.Services[service].Daemons {
		// the service's summary string sits beside its daemons
		if name == "summary" {
			continue
		}
		var compact bytes.Buffer
		if err := json.Compact(&compact, raw); err != nil {
			return nil, err
		}
		d := serviceMapDaemon{Raw: compact.String()}
		if err := json.Unmarshal(compact.Bytes(), &d); err != nil {
			return nil, err
		}
		daemons[name] = d
	}
	return daemons, nil
}

// status returns the status service status shows for each daemon of service,
// by name. Only service status carries a status: the service map does not.
func (r *serviceMapReader) status(service string) (map[string]map[string]string, error) {
	var all map[string]map[string]struct {
		Status map[string]string `json:"status"`
	}
	if err := r.get("service status", &all); err != nil {
		return nil, err
	}
	status := map[string]map[string]string{}
	for name, d := range all[service] {
		status[name] = d.Status
	}
	return status, nil
}

var _ = Describe("goceph registering in the manager's service map", Label("integration"), func() {
	var (
		cfg       goceph.Config
		reader    *serviceMapReader
		service   string
		daemon    string
		cluster   radosclient.Cluster
		registrar radosclient.ServiceRegistrar
	)

	BeforeEach(func() {
		cfg = goceph.Config{ConfigFile: cephtest.Conf()}
		reader = newServiceMapReader(cfg)
		// Not rgw, which the cluster's gateway registers under: no reader
		// of the radosgw entries or dashboard sees the spec's.
		service = fmt.Sprintf("goceph-spec-%d", time.Now().UnixNano())
	})

	// Connected after every BeforeEach, so that a nested one can change cfg.
	JustBeforeEach(func(ctx SpecContext) {
		var err error
		cluster, err = goceph.Connect(ctx, cfg)
		Expect(err).NotTo(HaveOccurred())
		// While a registered connection is open, librados puts the host's
		// build in ceph versions, so a spec that fails still closes it.
		DeferCleanup(func() { Expect(cluster.Close()).To(Succeed()) })
		cephbuild.MayRegister(ctx, cluster)
		daemon = strconv.FormatUint(cluster.InstanceID(), 10)
		var ok bool
		registrar, ok = cluster.(radosclient.ServiceRegistrar)
		if !ok {
			Fail(fmt.Sprintf("%T does not register in the service map", cluster))
		}
	})

	// listed waits for the daemons service dump lists under service to satisfy match.
	listed := func(ctx SpecContext, timeout time.Duration, match func(Gomega, map[string]serviceMapDaemon)) {
		GinkgoHelper()
		Eventually(func(g Gomega) {
			daemons, err := reader.daemons(service)
			g.Expect(err).NotTo(HaveOccurred())
			match(g, daemons)
		}).WithContext(ctx).WithTimeout(timeout).WithPolling(500 * time.Millisecond).Should(Succeed())
	}

	// closesAfterRegistering registers the connection, waits for service dump
	// to list it, closes it, and returns its departure from the map.
	closesAfterRegistering := func(ctx SpecContext) cephtest.ServiceDeparture {
		GinkgoHelper()
		Expect(registrar.ServiceRegister(service, daemon, nil)).To(Succeed())
		var ours cephtest.ServiceRegistration
		listed(ctx, serviceMapTimeout, func(g Gomega, daemons map[string]serviceMapDaemon) {
			g.Expect(daemons).To(HaveKey(daemon))
			ours = daemons[daemon].ServiceRegistration
		})
		Expect(cluster.Close()).To(Succeed())
		return cephtest.ServiceDeparture{
			Who: "the connection's", Key: daemon, Registered: ours, Exit: "Close returned", Exited: time.Now(),
		}
	}

	// entry is the entry service dump lists under the connection's name, nil
	// when it lists none.
	entry := func(g Gomega) *cephtest.ServiceRegistration {
		daemons, err := reader.daemons(service)
		g.Expect(err).NotTo(HaveOccurred())
		if d, ok := daemons[daemon]; ok {
			return &d.ServiceRegistration
		}
		return nil
	}

	It("lists the connection under its instance id, with its metadata and librados's own", func(ctx SpecContext) {
		metadata := map[string]string{"goceph_spec": "register", "empty_value": ""}
		Expect(registrar.ServiceRegister(service, daemon, metadata)).To(Succeed())

		listed(ctx, serviceMapTimeout, func(g Gomega, daemons map[string]serviceMapDaemon) {
			g.Expect(daemons).To(HaveLen(1), "service %s", service)
			g.Expect(daemons).To(HaveKey(daemon))
			listing := daemons[daemon]
			g.Expect(listing.GID).To(Equal(cluster.InstanceID()))
			for k, v := range metadata {
				g.Expect(listing.Metadata).To(HaveKeyWithValue(k, v))
			}
			g.Expect(listing.Metadata).To(HaveKeyWithValue("ceph_version", Not(BeEmpty())))
			g.Expect(listing.Metadata).To(HaveKeyWithValue("hostname", Not(BeEmpty())))
		})
	})

	It("shows a status update under service status, and the next one replaces it", func(ctx SpecContext) {
		Expect(registrar.ServiceRegister(service, daemon, nil)).To(Succeed())
		shows := func(want map[string]string) {
			GinkgoHelper()
			Eventually(func(g Gomega) {
				status, err := reader.status(service)
				g.Expect(err).NotTo(HaveOccurred())
				g.Expect(status).To(HaveKeyWithValue(daemon, Equal(want)))
			}).WithContext(ctx).WithTimeout(serviceMapTimeout).WithPolling(500 * time.Millisecond).Should(Succeed())
		}

		first := map[string]string{"goceph_spec": "status", "empty_value": ""}
		Expect(registrar.ServiceUpdateStatus(first)).To(Succeed())
		shows(first)
		second := map[string]string{"goceph_spec": "replaced"}
		Expect(registrar.ServiceUpdateStatus(second)).To(Succeed())
		shows(second)
	})

	It("maps librados's refusals to the seam's errors, and a refused call registers nothing", func() {
		const nul = "x\x00y"
		Expect(registrar.ServiceRegister("osd", daemon, nil)).To(MatchError(radosclient.ErrInvalid), "a Ceph daemon type is no service")
		Expect(registrar.ServiceRegister("", daemon, nil)).To(MatchError(radosclient.ErrInvalid), "an empty service name")
		Expect(registrar.ServiceRegister(service, "", nil)).To(MatchError(radosclient.ErrInvalid), "an empty daemon name")
		Expect(registrar.ServiceRegister(service, daemon, map[string]string{"": "v"})).
			To(MatchError(ContainSubstring("key must not be empty")), "an empty metadata key, go-ceph's refusal")
		Expect(registrar.ServiceRegister(service+nul, daemon, nil)).To(MatchError(radosclient.ErrNULName), "a NUL in the service name")
		Expect(registrar.ServiceRegister(service, daemon+nul, nil)).To(MatchError(radosclient.ErrNULName), "a NUL in the daemon name")
		Expect(registrar.ServiceRegister(service, daemon, map[string]string{"k" + nul: "v"})).
			To(MatchError(radosclient.ErrNULName), "a NUL in a metadata key")
		Expect(registrar.ServiceRegister(service, daemon, map[string]string{"k": "v" + nul})).
			To(MatchError(radosclient.ErrNULName), "a NUL in a metadata value")
		Expect(registrar.ServiceUpdateStatus(map[string]string{"": "v"})).
			To(MatchError(ContainSubstring("key must not be empty")), "an empty status key")
		Expect(registrar.ServiceUpdateStatus(map[string]string{"k" + nul: "v"})).
			To(MatchError(radosclient.ErrNULName), "a NUL in a status key")
		Expect(registrar.ServiceUpdateStatus(map[string]string{"k": "v" + nul})).
			To(MatchError(radosclient.ErrNULName), "a NUL in a status value")

		Expect(registrar.ServiceRegister(service, daemon, nil)).To(Succeed(), "no refused call kept a registration")
		Expect(registrar.ServiceRegister(service, daemon+"-again", nil)).To(MatchError(radosclient.ErrExists), "a connection registers once")
	})

	It("registers once when two first calls overlap, the other being ErrExists", func() {
		start := make(chan struct{})
		errs := make([]error, 2)
		var wg sync.WaitGroup
		for i := range errs {
			wg.Go(func() {
				<-start
				errs[i] = registrar.ServiceRegister(service, fmt.Sprintf("%s-%d", daemon, i), nil)
			})
		}
		close(start)
		wg.Wait()
		Expect(errs).To(ConsistOf(BeNil(), MatchError(radosclient.ErrExists)))
	})

	It("refuses a call after Close", func() {
		Expect(cluster.Close()).To(Succeed())

		Expect(registrar.ServiceRegister(service, daemon, nil)).To(MatchError(radosclient.ErrClosed))
		Expect(registrar.ServiceUpdateStatus(map[string]string{"goceph_spec": "closed"})).To(MatchError(radosclient.ErrClosed))
	})

	It("leaves service dump after Close returns", func(ctx SpecContext) {
		closesAfterRegistering(ctx).Await(ctx, entry)
	})

	// While Close waits on the manager's answer to its close, a stats report
	// that falls due makes librados register the connection again
	// (docs/ceph-upstream-bugs.md, "librados registers a service daemon again
	// while it shuts down"). A connection that closes a few seconds after it
	// registers seldom meets one in the 1 s wait; a wait longer than the
	// report period does while the manager keeps its default period.
	Context("when a stats report falls due while Close waits", func() {
		BeforeEach(func() {
			cfg.Args = []string{fmt.Sprintf("--mgr_client_service_daemon_unregister_timeout=%g", forcedUnregisterWait.Seconds())}
		})

		It("waits out the entry librados registers again until the manager's beacon grace drops it", func(ctx SpecContext) {
			again := closesAfterRegistering(ctx).Await(ctx, entry)
			Expect(again).NotTo(BeNil(),
				"the connection's registration left service dump by its close alone, although its shutdown waited %s, "+
					"longer than a stats report period: librados no longer registers a closing daemon again, "+
					"or no report fell due in the wait", forcedUnregisterWait)
		})
	})
})
