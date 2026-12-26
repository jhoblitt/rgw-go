//go:build integration

package op_test

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"syscall"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jhoblitt/rgw-go/internal/meta"
	"github.com/jhoblitt/rgw-go/internal/op"
	"github.com/jhoblitt/rgw-go/internal/radosclient"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephsite"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephtap"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephtest"
)

// listTimeout bounds a listing spec, so a listing that never ends fails
// it rather than the suite.
const listTimeout = 10 * time.Second

// metadataPages is a store that keeps what each of its listings was asked for
// and calls after once the listing is answered.
type metadataPages struct {
	op.MetadataStore
	after func()
	pages []metadataPage
}

type metadataPage struct {
	section, marker, next string
	maxEntries            int
	more                  bool
}

func (p *metadataPages) List(ctx context.Context, section, marker string, maxEntries int) (keys []string, next string, more bool, err error) {
	keys, next, more, err = p.MetadataStore.List(ctx, section, marker, maxEntries)
	p.pages = append(p.pages, metadataPage{section, marker, next, maxEntries, more})
	if p.after != nil {
		p.after()
	}
	return keys, next, more, err
}

var _ = Describe("admin metadata ops", cephtest.CheckCluster, func() {
	var (
		ctx   context.Context
		store *cephsite.Store
		env   *op.Env
		clock time.Time
		inst  string
	)
	BeforeEach(func() {
		ctx = context.Background()
		clock = time.Date(2026, 10, 11, 12, 0, 0, 0, time.UTC)
		pools := meta.NewZonePlacementInfo()
		store = cephsite.New(ctx, cephsite.Config{
			Now: func() time.Time { return clock },
			Params: meta.ZoneParams{
				Name: "z1", PlacementPools: map[string]meta.ZonePlacementInfo{"default-placement": pools},
			},
		})
		for _, u := range []struct{ id, email, key string }{
			{"admin", "", ""}, {"leseb", "leseb@example.com", "AKIALESEB"}, {"carol", "carol@example.com", "AKIACAROL"},
		} {
			info := meta.NewUserInfo()
			info.UserID = meta.UserID{ID: u.id}
			info.DisplayName = u.id
			info.Email = u.email
			if u.key != "" {
				info.AccessKeys = map[string]meta.AccessKey{u.key: {ID: u.key, Secret: u.key + "-secret", Active: true}}
			}
			store.AddUser(info)
		}
		rec, err := store.CreateBucket(ctx, op.CreateBucketParams{
			Name: "test", Owner: meta.UserOwner(meta.UserID{ID: "leseb"}), Placement: meta.PlacementRule{Name: "default-placement"},
		})
		Expect(err).NotTo(HaveOccurred())
		inst = "test:" + rec.Info.Bucket.ID
		env = &op.Env{
			Zone: store, Users: store, Accounts: store, Buckets: store, Objects: store, Multipart: store,
			Stats: store, BucketAdmin: store, Metadata: store, Usage: store, Metrics: op.NopMetrics{},
		}
	})
	runWith := func(c context.Context, o op.Op, caps meta.Caps) error {
		u := meta.NewUserInfo()
		u.UserID = meta.UserID{ID: "admin"}
		u.Caps = caps
		return op.Run(c, o, &op.Request{Env: env, Identity: op.Identity{
			User: &u, Owner: meta.UserOwner(u.UserID), OpMask: op.OpTypeAll, Caps: caps,
		}})
	}
	runAs := func(o op.Op, caps meta.Caps) error { return runWith(ctx, o, caps) }
	run := func(o op.Op) error { return runAs(o, meta.Caps{"metadata": meta.CapAll}) }
	// runIn is run under c, a listing spec's context.
	runIn := func(c context.Context, o op.Op) error { return runWith(c, o, meta.Caps{"metadata": meta.CapAll}) }
	get := func(section, key string) *op.GetMetadata {
		GinkgoHelper()
		o := &op.GetMetadata{Section: section, Key: key}
		Expect(run(o)).To(Succeed())
		return o
	}
	user := func(id string) *op.UserRecord {
		GinkgoHelper()
		rec, err := store.GetUser(ctx, meta.UserID{ID: id})
		Expect(err).NotTo(HaveOccurred())
		return rec
	}
	// envelope is the document a metadata get renders, as a put reads it.
	envelope := func(ver meta.ObjVersion, mtime time.Time, data any) []byte {
		GinkgoHelper()
		d, err := json.Marshal(data)
		Expect(err).NotTo(HaveOccurred())
		b, err := json.Marshal(map[string]any{
			"key": "ignored", "ver": ver, "mtime": meta.Time{Time: mtime}, "data": json.RawMessage(d),
		})
		Expect(err).NotTo(HaveOccurred())
		return b
	}
	// renamed is user id's document with its display name changed.
	renamed := func(id, name string) meta.UserCompleteInfo {
		GinkgoHelper()
		rec := user(id)
		info := rec.Info
		info.DisplayName = name
		return meta.UserCompleteInfo{Info: info, Attrs: rec.Attrs, HasAttrs: true}
	}
	put := func(section, key string, sync op.SyncType, body []byte) (*op.PutMetadata, error) {
		o := &op.PutMetadata{Section: section, Key: key, Sync: sync, Body: body}
		return o, run(o)
	}

	Describe("GetMetadata", func() {
		It("gets a user with its version, mtime and document", func() {
			o := get("user", "leseb")
			rec := user("leseb")
			Expect(o.Result.Version).To(Equal(rec.Version))
			Expect(o.Result.Version.Tag).NotTo(BeEmpty())
			Expect(o.Result.Mtime).To(BeTemporally("==", clock))
			doc, ok := o.Result.Doc.(meta.UserCompleteInfo)
			Expect(ok).To(BeTrue(), "Doc is %T", o.Result.Doc)
			Expect(doc.Info.UserID).To(Equal(meta.UserID{ID: "leseb"}))
			var data meta.UserCompleteInfo
			Expect(json.Unmarshal(o.Result.Data, &data)).To(Succeed())
			Expect(data.Info.Email).To(Equal("leseb@example.com"))
		})
		It("gets a bucket entry point and a bucket instance", func() {
			ep, ok := get("bucket", "test").Result.Doc.(meta.BucketEntryPoint)
			Expect(ok).To(BeTrue())
			Expect(ep.Bucket.Name).To(Equal("test"))
			o := get("bucket.instance", inst)
			bci, ok := o.Result.Doc.(meta.BucketCompleteInfo)
			Expect(ok).To(BeTrue(), "Doc is %T", o.Result.Doc)
			Expect(bci.Info.Bucket.Name).To(Equal("test"))
			Expect(o.Result.Version.Ver).NotTo(BeZero())
			Expect(o.Result.Mtime).NotTo(BeZero())
		})
		It("answers NoSuchKey for a missing entry or section, and UnknownError for the top level", func() {
			Expect(run(&op.GetMetadata{Section: "user", Key: "nosuch"})).To(MatchError(op.ErrNoSuchKey))
			Expect(run(&op.GetMetadata{Section: "kittens", Key: "x"})).To(MatchError(op.ErrNoSuchKey))
			err := run(&op.GetMetadata{})
			Expect(op.AsError(err).Code).To(Equal("UnknownError"))
			Expect(op.AsError(err).Status).To(Equal(500))
		})
	})

	Describe("ListMetadata", func() {
		It("lists every key without max-entries", func(sctx SpecContext) {
			o := &op.ListMetadata{Section: "user"}
			Expect(runIn(sctx, o)).To(Succeed())
			Expect(o.Keys).To(ConsistOf("admin", "carol", "leseb"))
			Expect(o.Truncated).To(BeFalse())
			Expect(o.Count).To(Equal(uint64(3)))
		}, SpecTimeout(listTimeout))
		It("pages with max-entries, and a marker continues from the base64 marker", func(sctx SpecContext) {
			o := &op.ListMetadata{Section: "user", Extended: true, MaxEntries: 1}
			Expect(runIn(sctx, o)).To(Succeed())
			Expect(o.Keys).To(HaveLen(1))
			Expect(o.Truncated).To(BeTrue())
			Expect(o.Count).To(Equal(uint64(1)))
			Expect(o.NextMarker).NotTo(BeEmpty())
			next := &op.ListMetadata{Section: "user", Extended: true, MaxEntries: 5, Marker: base64.StdEncoding.EncodeToString([]byte(o.NextMarker))}
			Expect(runIn(sctx, next)).To(Succeed())
			Expect(next.Keys).To(HaveLen(2))
			Expect(append(next.Keys, o.Keys...)).To(ConsistOf("admin", "carol", "leseb"))
			Expect(next.Truncated).To(BeFalse())
			Expect(next.NextMarker).To(BeEmpty())
		}, SpecTimeout(listTimeout))
		DescribeTable("asks once for max-entries, then for none to tell whether a key follows",
			func(sctx SpecContext, maxEntries, listed int, truncated bool) {
				// Objects that are no user, so that the pool goes on past the last user.
				pool, ns, _ := store.User(meta.UserID{ID: "u"})
				names := make([]string, 30)
				for i := range names {
					names[i] = fmt.Sprintf("x%02d.buckets", i)
				}
				atOnce(names, func(name string) { store.Site.Put(pool, ns, name, nil) })
				pages := &metadataPages{MetadataStore: store}
				env.Metadata = pages
				o := &op.ListMetadata{Section: "user", Extended: true, MaxEntries: uint64(maxEntries)} //nolint:gosec // an entry's
				Expect(runIn(sctx, o)).To(Succeed())
				Expect(o.Keys).To(HaveLen(listed))
				Expect(o.Count).To(Equal(uint64(listed))) //nolint:gosec // an entry's
				Expect(o.Truncated).To(Equal(truncated))
				if truncated {
					Expect(o.NextMarker).To(Equal(pages.pages[0].next))
				} else {
					Expect(o.NextMarker).To(BeEmpty())
				}
				asked := []int{}
				for _, p := range pages.pages {
					asked = append(asked, p.maxEntries)
				}
				if pages.pages[0].more && maxEntries > 0 {
					Expect(asked).To(Equal([]int{maxEntries, 0}))
				} else {
					Expect(asked).To(Equal([]int{maxEntries}))
				}
			},
			Entry("fewer than there are", 2, 2, true, SpecTimeout(listTimeout)),
			Entry("exactly as many as there are", 3, 3, false, SpecTimeout(listTimeout)),
			Entry("more than there are", 4, 3, false, SpecTimeout(listTimeout)),
			Entry("none", 0, 0, true, SpecTimeout(listTimeout)),
		)
		DescribeTable("lists from the beginning for a marker from_base64 does not decode",
			func(marker string) {
				o := &op.ListMetadata{Section: "user", Marker: marker}
				Expect(run(o)).To(Succeed())
				Expect(o.Keys).To(ConsistOf("admin", "carol", "leseb"))
			},
			Entry("a byte outside the alphabet", "!!!"),
			Entry("one character into a group", "Y"),
			Entry("all '='", "===="),
		)
		It("answers NoSuchKey for an unknown section and passes on a store failure", func(sctx SpecContext) {
			Expect(runIn(sctx, &op.ListMetadata{Section: "kittens"})).To(MatchError(op.ErrNoSuchKey))
			store.Site.On(cephtap.Is(cephtap.KindList)).Refuse(cephtap.EIO)
			refused, ok := errors.AsType[*radosclient.Error](runIn(sctx, &op.ListMetadata{Section: "user"}))
			Expect(ok).To(BeTrue())
			Expect(syscall.Errno(refused.Errno)).To(Equal(syscall.EIO))
		}, SpecTimeout(listTimeout))
		It("lists the sections at the top level, the marker naming the next one", func(sctx SpecContext) {
			o := &op.ListMetadata{}
			Expect(runIn(sctx, o)).To(Succeed())
			Expect(o.Keys).To(Equal([]string{"bucket", "bucket.instance", "otp", "user"}))
			Expect(o.Truncated).To(BeFalse())
			o = &op.ListMetadata{Extended: true, MaxEntries: 1}
			Expect(runIn(sctx, o)).To(Succeed())
			Expect(o.Keys).To(Equal([]string{"bucket"}))
			Expect(o.Truncated).To(BeTrue())
			Expect(o.NextMarker).To(Equal("bucket.instance"))
			o = &op.ListMetadata{Extended: true, MaxEntries: 1, Marker: base64.StdEncoding.EncodeToString([]byte("bucket.instance"))}
			Expect(runIn(sctx, o)).To(Succeed())
			Expect(o.Keys).To(Equal([]string{"bucket.instance"}), "lower_bound: the marker's own section comes first")
			Expect(o.NextMarker).To(Equal("otp"))
		}, SpecTimeout(listTimeout))
		It("asks the store for 1000 at a time until it reports no more, without max-entries", func(sctx SpecContext) {
			names, want := make([]string, 1000), []string{"admin", "carol", "leseb"}
			for i := range names {
				names[i] = fmt.Sprintf("u%03d", i)
			}
			pool, ns, _ := store.User(meta.UserID{ID: "u"})
			atOnce(names, func(name string) { store.Site.Put(pool, ns, name, nil) })
			listed := &metadataPages{MetadataStore: store}
			env.Metadata = listed
			o := &op.ListMetadata{Section: "user"}
			Expect(runIn(sctx, o)).To(Succeed())
			Expect(slices.Sorted(slices.Values(o.Keys))).To(Equal(append(want, names...)))
			Expect(listed.pages).To(HaveLen(2))
			marker := ""
			for i, p := range listed.pages {
				Expect(p.section).To(Equal("user"))
				Expect(p.marker).To(Equal(marker), "call %d", i)
				Expect(p.maxEntries).To(Equal(1000), "call %d", i)
				marker = p.next
			}
		}, SpecTimeout(listTimeout))
		It("stops when the request's context ends", func() {
			canceled, cancel := context.WithCancel(ctx)
			DeferCleanup(cancel)
			listed := &metadataPages{MetadataStore: store, after: cancel}
			env.Metadata = listed
			// Two of the three users, so that the first listing, of one page, has more to tell.
			Expect(runIn(canceled, &op.ListMetadata{Section: "user", Extended: true, MaxEntries: 2})).To(MatchError(context.Canceled))
			Expect(listed.pages).To(HaveLen(1))
		})
	})

	Describe("PutMetadata", func() {
		It("applies a higher version of the same tag, writing it as given", func() {
			old := user("leseb").Version
			incoming := meta.ObjVersion{Ver: old.Ver + 1, Tag: old.Tag}
			o, err := put("user", "leseb", op.SyncByVersion, envelope(incoming, clock, renamed("leseb", "Leseb Two")))
			Expect(err).NotTo(HaveOccurred())
			Expect(o.Applied).To(BeTrue())
			Expect(o.OnDisk).To(Equal(old))
			Expect(o.UpdateStatus()).To(Equal("applied"))
			rec := user("leseb")
			Expect(rec.Info.DisplayName).To(Equal("Leseb Two"))
			Expect(rec.Version).To(Equal(incoming))
		})
		DescribeTable("skips by version, reporting no version read",
			func(ver func(meta.ObjVersion) meta.ObjVersion) {
				old := user("leseb").Version
				o, err := put("user", "leseb", op.SyncByVersion, envelope(ver(old), clock, renamed("leseb", "Changed")))
				Expect(err).NotTo(HaveOccurred())
				Expect(o.Applied).To(BeFalse())
				Expect(o.OnDisk).To(Equal(meta.ObjVersion{}), "put_pre returns before it records the version read")
				Expect(o.UpdateStatus()).To(Equal("skipped"))
				Expect(user("leseb").Info.DisplayName).To(Equal("leseb"))
			},
			Entry("the same version", func(v meta.ObjVersion) meta.ObjVersion { return v }),
			Entry("a lower version", func(v meta.ObjVersion) meta.ObjVersion { return meta.ObjVersion{Ver: v.Ver - 1, Tag: v.Tag} }),
			Entry("a higher version of another tag", func(v meta.ObjVersion) meta.ObjVersion { return meta.ObjVersion{Ver: v.Ver + 5, Tag: "_other"} }),
		)
		DescribeTable("applies by timestamp only a newer mtime",
			func(delta time.Duration, applied bool) {
				o, err := put("user", "leseb", op.SyncByTimestamp, envelope(meta.ObjVersion{}, clock.Add(delta), renamed("leseb", "Changed")))
				Expect(err).NotTo(HaveOccurred())
				Expect(o.Applied).To(Equal(applied))
				want := "leseb"
				if applied {
					want = "Changed"
				}
				Expect(user("leseb").Info.DisplayName).To(Equal(want))
			},
			Entry("newer", time.Second, true),
			Entry("a microsecond newer", time.Microsecond, true),
			Entry("the same", time.Duration(0), false),
			Entry("older", -time.Second, false),
		)
		It("applies always whatever the version and mtime", func() {
			o, err := put("user", "leseb", op.SyncAlways, envelope(meta.ObjVersion{}, clock.Add(-time.Hour), renamed("leseb", "Always")))
			Expect(err).NotTo(HaveOccurred())
			Expect(o.Applied).To(BeTrue())
			Expect(user("leseb").Info.DisplayName).To(Equal("Always"))
		})
		It("writes the entry the request frames, whatever key the body names", func() {
			_, err := put("user", "leseb", op.SyncAlways, func() []byte {
				d, err := json.Marshal(renamed("leseb", "Framed"))
				Expect(err).NotTo(HaveOccurred())
				b, err := json.Marshal(map[string]any{"key": "user:carol", "data": json.RawMessage(d)})
				Expect(err).NotTo(HaveOccurred())
				return b
			}())
			Expect(err).NotTo(HaveOccurred())
			Expect(user("leseb").Info.DisplayName).To(Equal("Framed"))
			Expect(user("carol").Info.DisplayName).To(Equal("carol"))
		})
		It("reads an mtime in either form the get writes, a number included", func() {
			d, err := json.Marshal(renamed("leseb", "Dated"))
			Expect(err).NotTo(HaveOccurred())
			for _, mt := range []string{`"2026-10-11T12:00:01.000000Z"`, strconv.FormatInt(clock.Unix()+1, 10) + `.5`} {
				o, err := put("user", "leseb", op.SyncByTimestamp, []byte(`{"mtime":`+mt+`,"data":`+string(d)+`}`))
				Expect(err).NotTo(HaveOccurred(), "mtime %s", mt)
				Expect(o.Applied).To(BeTrue(), "mtime %s", mt)
			}
		})
		It("puts through the store's claims: a held key or email is refused and nothing is written", func() {
			doc := renamed("leseb", "Thief")
			doc.Info.AccessKeys["AKIACAROL"] = meta.AccessKey{ID: "AKIACAROL", Secret: "s", Active: true}
			o, err := put("user", "leseb", op.SyncAlways, envelope(meta.ObjVersion{}, clock, doc))
			Expect(err).To(MatchError(op.ErrKeyExists))
			Expect(o.OnDisk).To(Equal(user("leseb").Version), "the version read before the write")
			Expect(user("leseb").Info.DisplayName).To(Equal("leseb"))

			doc = renamed("leseb", "Thief")
			doc.Info.Email = "CAROL@example.com"
			_, err = put("user", "leseb", op.SyncAlways, envelope(meta.ObjVersion{}, clock, doc))
			Expect(err).To(MatchError(op.ErrEmailExists))
			Expect(user("leseb").Info.Email).To(Equal("leseb@example.com"))
		})
		It("refuses another user's email in other ASCII capitals before it writes", func() {
			doc := renamed("leseb", "Thief")
			doc.Info.Email = "CAROL@example.com"
			data, err := json.Marshal(doc)
			Expect(err).NotTo(HaveOccurred())
			sent := store.Site.Record(cephtap.Writes)
			reads := store.Site.Record(cephtap.Reads, cephtap.Object("carol@example.com"))
			Expect(op.PutMetadataUser(ctx, store, store, "leseb", op.MetadataEntry{Data: data}, op.PutMetadataOptions{})).
				To(MatchError(op.ErrEmailExists))
			Expect(reads.Ops()).NotTo(BeEmpty(), "the email's index was read")
			Expect(sent.Ops()).To(BeEmpty(), "the stores refuse the email too, in PutUser")
		})
		It("puts under the version it read, with the body's version and mtime", func() {
			ondisk := get("bucket", "test").Result
			linked := func(linked bool) meta.BucketEntryPoint {
				doc, ok := ondisk.Doc.(meta.BucketEntryPoint)
				Expect(ok).To(BeTrue())
				doc.Linked = linked
				return doc
			}
			incoming := meta.ObjVersion{Ver: ondisk.Version.Ver + 1, Tag: ondisk.Version.Tag}
			o, err := put("bucket", "test", op.SyncByVersion, envelope(incoming, clock.Add(time.Second), linked(false)))
			Expect(err).NotTo(HaveOccurred())
			Expect(o.OnDisk).To(Equal(ondisk.Version))
			e := get("bucket", "test").Result
			Expect(e.Version).To(Equal(incoming))
			Expect(e.Mtime).To(BeTemporally("==", clock.Add(time.Second)))
			Expect(e.Doc).To(Equal(linked(false)))

			// Another put between the op's read and the store's own leaves the
			// version the op read behind, and the put is refused.
			raced := meta.ObjVersion{Ver: incoming.Ver + 1, Tag: incoming.Tag}
			at := store.Site.At(store.EntryPoint(linked(true).Bucket))
			store.Site.On(cephtap.Reads, at).Skip(1).Before(func(context.Context, cephtap.Op) {
				_, rerr := put("bucket", "test", op.SyncAlways, envelope(raced, clock, linked(true)))
				Expect(rerr).NotTo(HaveOccurred())
			}).Send()
			_, err = put("bucket", "test", op.SyncAlways, envelope(meta.ObjVersion{Ver: 50, Tag: "_u"}, clock, linked(false)))
			Expect(err).To(MatchError(op.ErrConcurrentModification))
			Expect(get("bucket", "test").Result.Version).To(Equal(raced))
		})
		It("creates under the zero version over a missing entry, and passes on any other read failure", func() {
			created := func(name string) []byte {
				info := meta.NewUserInfo()
				info.UserID, info.DisplayName = meta.UserID{ID: "new"}, name
				return envelope(meta.ObjVersion{}, clock, meta.UserCompleteInfo{Info: info})
			}
			at := store.Site.At(store.User(meta.UserID{ID: "new"}))
			store.Site.On(cephtap.Reads, at).Skip(1).Before(func(context.Context, cephtap.Op) {
				_, rerr := put("user", "new", op.SyncAlways, created("the first"))
				Expect(rerr).NotTo(HaveOccurred())
			}).Send()
			_, err := put("user", "new", op.SyncAlways, created("the second"))
			Expect(err).To(MatchError(op.ErrConcurrentModification))
			Expect(user("new").Info.DisplayName).To(Equal("the first"))

			Expect(run(&op.RemoveMetadata{Section: "user", Key: "new"})).To(Succeed())
			o, err := put("user", "new", op.SyncAlways, created("the third"))
			Expect(err).NotTo(HaveOccurred())
			Expect(o.Applied).To(BeTrue())
			Expect(user("new").Info.DisplayName).To(Equal("the third"))

			store.Site.On(cephtap.Reads, at).Refuse(cephtap.EIO)
			_, err = put("user", "new", op.SyncAlways, created("the fourth"))
			Expect(err).To(MatchError(op.ErrUnknown))
			Expect(user("new").Info.DisplayName).To(Equal("the third"))
		})
		It("applies a bucket entry point without an update status, as its handler answers 0", func() {
			e := get("bucket", "test").Result
			o, err := put("bucket", "test", op.SyncAlways, envelope(e.Version, clock, e.Doc))
			Expect(err).NotTo(HaveOccurred())
			Expect(o.Applied).To(BeTrue())
			Expect(o.UpdateStatus()).To(BeEmpty())
			o, err = put("bucket", "test", op.SyncByVersion, envelope(e.Version, clock, e.Doc))
			Expect(err).NotTo(HaveOccurred())
			Expect(o.UpdateStatus()).To(Equal("skipped"))
			bi := get("bucket.instance", inst).Result
			o, err = put("bucket.instance", inst, op.SyncAlways, envelope(meta.ObjVersion{}, clock, bi.Doc))
			Expect(err).NotTo(HaveOccurred())
			Expect(o.UpdateStatus()).To(Equal("applied"))
		})
		DescribeTable("answers NoSuchKey for a section it does not serve before it reads the body",
			func(body string) {
				asked := store.Site.Record()
				o, err := put("kittens", "x", op.SyncByVersion, []byte(body))
				Expect(err).To(MatchError(op.ErrNoSuchKey))
				Expect(o.Applied).To(BeFalse())
				Expect(o.OnDisk).To(Equal(meta.ObjVersion{}))
				Expect(asked.Ops()).To(BeEmpty())
			},
			Entry("a document update-by-version would skip", `{"data":{}}`),
			Entry("a body that is not JSON", `not json`),
		)
	})

	Describe("RemoveMetadata", func() {
		It("removes an entry, then the get answers NoSuchKey", func() {
			Expect(run(&op.RemoveMetadata{Section: "user", Key: "carol"})).To(Succeed())
			Expect(run(&op.GetMetadata{Section: "user", Key: "carol"})).To(MatchError(op.ErrNoSuchKey))
			Expect(run(&op.RemoveMetadata{Section: "user", Key: "carol"})).To(MatchError(op.ErrNoSuchKey))
			err := run(&op.RemoveMetadata{})
			Expect(op.AsError(err).Code).To(Equal("UnknownError"))
		})
	})

	DescribeTable("checks radosgw's caps",
		func(o func() op.Op, caps meta.Caps, allowed bool) {
			err := runAs(o(), caps)
			if allowed {
				Expect(errors.Is(err, op.ErrAccessDenied)).To(BeFalse(), "err %v", err)
				return
			}
			Expect(err).To(MatchError(op.ErrAccessDenied))
		},
		Entry("get with metadata=read", func() op.Op { return &op.GetMetadata{Section: "user", Key: "admin"} }, meta.Caps{"metadata": meta.CapRead}, true),
		Entry("list with metadata=read", func() op.Op { return &op.ListMetadata{Section: "user"} }, meta.Caps{"metadata": meta.CapRead}, true),
		Entry("remove with metadata=write", func() op.Op { return &op.RemoveMetadata{Section: "user", Key: "x"} }, meta.Caps{"metadata": meta.CapWrite}, true),
	)
})
