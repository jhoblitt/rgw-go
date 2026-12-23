//go:build integration

package driver_test

import (
	"cmp"
	"context"
	"crypto/rand"
	"fmt"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jhoblitt/rgw-go/internal/acl"
	"github.com/jhoblitt/rgw-go/internal/cephconf"
	rgwcls "github.com/jhoblitt/rgw-go/internal/cls/rgw"
	"github.com/jhoblitt/rgw-go/internal/denc"
	"github.com/jhoblitt/rgw-go/internal/driver"
	"github.com/jhoblitt/rgw-go/internal/meta"
	"github.com/jhoblitt/rgw-go/internal/op"
	"github.com/jhoblitt/rgw-go/internal/radosclient"
	"github.com/jhoblitt/rgw-go/internal/radosclient/goceph"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephtap"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephtest"
)

var _ = Describe("a DELETE over a late listing repair, on a cluster", Label("integration"), func() {
	var (
		key   meta.ObjKey
		s     *driver.Store
		rec   *op.BucketRecord
		attrs map[string][]byte
		index radosclient.Pool
		// cluster is the client s runs on.
		cluster radosclient.Cluster
	)
	openOn := func(ctx context.Context, wrap func(radosclient.Cluster) radosclient.Cluster) *driver.Store {
		GinkgoHelper()
		conf := cephtest.Conf()
		var site struct{ Realm, ZoneGroup, Zone string }
		cephtest.ReadManifest(conf, &site)
		raw, err := goceph.Connect(ctx, goceph.Config{ConfigFile: conf, Args: []string{
			"--rgw-realm=" + site.Realm, "--rgw-zonegroup=" + site.ZoneGroup, "--rgw-zone=" + site.Zone,
		}})
		Expect(err).NotTo(HaveOccurred())
		DeferCleanup(func() { Expect(raw.Close()).To(Succeed()) })
		st, err := driver.Open(ctx, wrap(raw), cephconf.NewOptions(raw), driver.Options{})
		Expect(err).NotTo(HaveOccurred())
		DeferCleanup(func() { Expect(st.Close()).To(Succeed()) })
		return st
	}
	open := func(ctx context.Context, around func(*radosclient.WriteOp, sendFunc) (uint64, error)) *driver.Store {
		GinkgoHelper()
		return openOn(ctx, func(raw radosclient.Cluster) radosclient.Cluster { return &aroundOps{Cluster: raw, around: around} })
	}
	plain := func(_ *radosclient.WriteOp, send sendFunc) (uint64, error) { return send() }
	put := func(ctx context.Context, st *driver.Store, instance, body string) error {
		_, err := st.PutObject(ctx, rec, meta.ObjKey{Name: key.Name, Instance: instance}, strings.NewReader(body), op.PutParams{Attrs: attrs, Size: int64(len(body))})
		settle(st)
		return err
	}
	del := func(ctx context.Context, st *driver.Store) error {
		_, err := st.DeleteObject(ctx, rec, key, op.DeleteParams{})
		settle(st)
		return err
	}
	stored := func(ctx context.Context) []byte {
		GinkgoHelper()
		rop := radosclient.NewReadOp()
		res := rop.OmapGetValsByKeys([]string{key.Name})
		_, err := index.Read(ctx, indexShardOID(rec, key.Name), rop, radosclient.OpFlagNone)
		Expect(err).NotTo(HaveOccurred())
		return res.Values[key.Name]
	}
	write := func(ctx context.Context, w *radosclient.WriteOp) {
		GinkgoHelper()
		_, err := index.Write(ctx, indexShardOID(rec, key.Name), w, radosclient.OpFlagNone)
		Expect(err).NotTo(HaveOccurred())
	}
	// land has a radosgw's late update of en land over the key's version marker.
	land := func(ctx context.Context, en rgwcls.DirEntry) {
		GinkgoHelper()
		Expect(rgwcls.DecodeDirEntry(denc.NewDecoder(stored(ctx))).Flags).To(Equal(rgwcls.FlagVerMarker))
		w := radosclient.NewWriteOp()
		rgwcls.SuggestChanges(w, []rgwcls.Suggestion{{Op: rgwcls.SuggestUpdate, Entry: en}}, s.Release())
		write(ctx, w)
		Expect(rgwcls.DecodeDirEntry(denc.NewDecoder(stored(ctx))).Flags).To(BeZero(), "the late update is over the marker")
	}
	// listed is what each entry of the key lists: its version, and its size or
	// that it is a delete marker.
	listed := func(ctx context.Context) []string {
		GinkgoHelper()
		res, err := s.ListObjects(ctx, rec, op.ListObjectsParams{MaxKeys: 100, ListVersions: true})
		Expect(err).NotTo(HaveOccurred())
		var out []string
		for _, e := range res.Entries {
			what := strconv.FormatUint(e.Size, 10)
			if e.DeleteMarker {
				what = "marker"
			}
			out = append(out, cmp.Or(e.Key.Instance, meta.NullInstance)+" "+what)
		}
		return out
	}
	// wipe empties the bucket past the driver: after a failure its index can hold
	// what no listing shows, which a DELETE does not find and DeleteBucket refuses.
	wipe := func(ctx context.Context) {
		GinkgoHelper()
		at, ok := s.DataPoolForTest(rec.Info.PlacementRule, rec.Info.Bucket)
		Expect(ok).To(BeTrue())
		data, err := cluster.Pool(ctx, at.Name, at.NS)
		Expect(err).NotTo(HaveOccurred())
		var left []string
		Expect(data.ListObjects(ctx, func(oid, _ string) error {
			if strings.HasPrefix(oid, rec.Info.Bucket.Marker+"_") {
				left = append(left, oid)
			}
			return nil
		})).To(Succeed())
		for _, oid := range left {
			w := radosclient.NewWriteOp()
			w.Remove()
			Expect(data.Write(ctx, oid, w, radosclient.OpFlagNone)).Error().NotTo(HaveOccurred())
		}
		gen := rec.Info.Layout.Current
		for sh := range max(gen.Layout.Normal.NumShards, 1) {
			w := radosclient.NewWriteOp()
			w.OmapClear()
			rgwcls.BucketInitIndex(w)
			Expect(index.Write(ctx, rec.Info.IndexShardOID(gen, sh), w, radosclient.OpFlagNone)).Error().NotTo(HaveOccurred())
		}
	}

	BeforeEach(func(ctx SpecContext) {
		name := "rgw-go-late-repair-" + strings.ToLower(rand.Text())
		key = meta.ObjKey{Name: "k"}
		s = openOn(ctx, func(raw radosclient.Cluster) radosclient.Cluster {
			cluster = raw
			return raw
		})
		user := &op.UserRecord{Info: meta.NewUserInfo()}
		user.Info.UserID, user.Info.DisplayName = meta.UserID{ID: name}, name
		Expect(s.PutUser(ctx, user, op.PutUserOptions{})).To(Succeed())
		DeferCleanup(func(ctx SpecContext) {
			u, err := s.GetUser(ctx, user.Info.UserID)
			Expect(err).NotTo(HaveOccurred())
			Expect(s.RemoveUser(ctx, u)).To(Succeed())
		})
		owner := meta.UserOwner(user.Info.UserID)
		zg := s.ZoneGroup()
		attrs = map[string][]byte{meta.AttrACL: encode(acl.DefaultPolicy(owner, name))}
		var err error
		rec, err = s.CreateBucket(ctx, op.CreateBucketParams{
			Name: name, Owner: owner, Zonegroup: zg.ID, Placement: zg.DefaultPlacement, Attrs: attrs, Exclusive: true,
		})
		Expect(err).NotTo(HaveOccurred())
		index, err = s.IndexPoolForTest(ctx, rec)
		Expect(err).NotTo(HaveOccurred())
		DeferCleanup(func(ctx SpecContext) {
			settle(s)
			wipe(ctx)
			Expect(s.DeleteBucket(ctx, rec)).To(Succeed())
		})
	})

	// The OSD's clock decides whether a pending op is dead, and only a real one
	// has a clock of its own.
	Context("on a bucket never versioned", func() {
		var (
			late   rgwcls.DirEntry
			marker []byte
		)

		BeforeEach(func(ctx SpecContext) {
			// A listing's repair of the plain object lands once a write that names a
			// versionId has given the key its version marker.
			Expect(put(ctx, s, "", "old")).To(Succeed())
			late = rgwcls.DecodeDirEntry(denc.NewDecoder(stored(ctx)))
			Expect(put(ctx, s, "v1", "version one")).To(Succeed())
			marker = stored(ctx)
			land(ctx, late)
		})

		It("keeps the write whose op is pending on the entry, from a gateway whose clock is ahead", func(ctx SpecContext) {
			ahead := open(ctx, plain)
			driver.SetClock(ahead, func() time.Time { return time.Now().Add(5 * time.Minute) })
			var met atomic.Bool
			var deleted error
			writer := open(ctx, func(o *radosclient.WriteOp, send sendFunc) (uint64, error) {
				ver, err := send()
				if err == nil && callsMethod(o.Steps(), "bucket_prepare_op") && met.CompareAndSwap(false, true) {
					deleted = del(ctx, ahead)
				}
				return ver, err
			})
			Expect(put(ctx, writer, "", "newer")).To(Succeed())
			Expect(met.Load()).To(BeTrue())
			Expect(deleted).To(MatchError(op.ErrSlowDown))
			Expect(listed(ctx)).To(ConsistOf("null 5", "v1 11", "null marker"),
				"the write that answered success is listed, beside what the refused delete left")
			st, err := s.StatObject(ctx, rec, key)
			Expect(err).NotTo(HaveOccurred())
			Expect(st.Size).To(BeEquivalentTo(len("newer")))

			Expect(del(ctx, s)).To(Succeed())
			Expect(listed(ctx)).To(ConsistOf("v1 11"))
			Expect(stored(ctx)).To(Equal(marker))
		})

		It("puts the version marker back over an entry whose op died", func(ctx SpecContext) {
			dead := late
			dead.PendingMap = []rgwcls.PendingEntry{{Tag: "dead", Info: rgwcls.PendingInfo{
				Timestamp: time.Now().Add(-time.Hour), Op: uint8(rgwcls.OpAdd),
			}}}
			e := denc.NewEncoder()
			dead.Encode(e, s.Release())
			w := radosclient.NewWriteOp()
			w.OmapSet(map[string][]byte{key.Name: e.Bytes()})
			write(ctx, w)
			Expect(del(ctx, s)).To(Succeed())
			Expect(listed(ctx)).To(ConsistOf("v1 11"))
			Expect(stored(ctx)).To(Equal(marker))
		})
	})

	// The DELETE takes the entry with the OLH entry an earlier DELETE left to
	// clear. A version marker put back instead would hide the PUT, which found
	// none before it prepared.
	It("on a suspended bucket lists a PUT that read the key before the DELETE, wherever in the DELETE the PUT ends", func(ctx SpecContext) {
		var err error
		name := rec.Info.Bucket.Name
		rec.Info.Flags |= meta.BucketVersioned | meta.BucketVersionsSuspended
		Expect(s.PutBucketInfo(ctx, rec)).To(Succeed())
		rec, err = s.GetBucket(ctx, "", name)
		Expect(err).NotTo(HaveOccurred())
		openTap := func() (tap *cephtap.Tap, st *driver.Store) {
			GinkgoHelper()
			st = openOn(ctx, func(raw radosclient.Cluster) radosclient.Cluster {
				tap = cephtap.New(raw)
				return tap
			})
			return tap, st
		}
		writes, writer := openTap()
		deletes, deleter := openTap()

		// overtaken has the PUT end before read at of the DELETE after its removal
		// of the entry, or after the DELETE for 0, and returns how many it has.
		overtaken := func(at int) int {
			key = meta.ObjKey{Name: fmt.Sprintf("k%d", at)}
			null := meta.ObjKey{Name: key.Name, Instance: meta.NullInstance}
			Expect(put(ctx, s, "", "old")).To(Succeed())
			late := rgwcls.DecodeDirEntry(denc.NewDecoder(stored(ctx)))
			clears := deletes.On(cephtap.Calls("bucket_clear_olh")).Every().Refuse(cephtap.EIO)
			Expect(deleter.DeleteObject(ctx, rec, null, op.DeleteParams{})).Error().To(HaveOccurred(), "its clear was refused")
			clears.Disarm()
			land(ctx, late)

			gate := writes.On(cephtap.Calls("bucket_prepare_op")).Hold()
			answered := make(chan error, 1)
			go func() {
				defer GinkgoRecover()
				_, perr := writer.PutObject(ctx, rec, key, strings.NewReader("newer"), op.PutParams{Attrs: attrs, Size: 5})
				answered <- perr
			}()
			held := gate.Next(ctx)
			var wrote error
			end := sync.OnceFunc(func() {
				held.Send()
				wrote = <-answered
				settle(writer)
			})
			defer end()

			var removed atomic.Bool
			removal := deletes.On(cephtap.Calls("dir_suggest_changes")).After(func(context.Context, cephtap.Op) { removed.Store(true) }).Send()
			var reads atomic.Int64
			after := deletes.On(cephtap.Reads, func(cephtap.Op) bool { return removed.Load() }).Every().Before(func(context.Context, cephtap.Op) {
				if reads.Add(1) == int64(at) {
					end()
				}
			}).Send()
			_, derr := deleter.DeleteObject(ctx, rec, null, op.DeleteParams{})
			settle(deleter)
			after.Disarm()
			end()
			By(fmt.Sprintf("read %d of %d: the PUT answered %v, the DELETE %v", at, reads.Load(), wrote, derr))
			Expect(removal.Hits()).To(Equal(1), "the DELETE removed the entry")
			Expect(wrote).NotTo(HaveOccurred())

			var want []string
			if st, serr := s.StatObject(ctx, rec, null); serr == nil && st.Exists {
				want = []string{"null 5"}
			}
			Expect(listed(ctx)).To(Equal(want),
				"what is listed once the PUT ended before read %d of the DELETE", at)
			Expect(deleter.DeleteObject(ctx, rec, null, op.DeleteParams{})).Error().To(Or(Not(HaveOccurred()), MatchError(op.ErrNoSuchKey)))
			settle(deleter)
			Expect(listed(ctx)).To(BeEmpty())
			return int(reads.Load())
		}
		reads := overtaken(0)
		Expect(reads).To(BeNumerically(">", 1))
		for at := range reads {
			overtaken(at + 1)
		}
	})
})
