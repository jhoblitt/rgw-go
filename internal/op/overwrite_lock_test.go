//go:build integration

package op_test

import (
	"bytes"
	"context"
	"fmt"
	"maps"
	"net/http"
	"slices"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jhoblitt/rgw-go/internal/meta"
	"github.com/jhoblitt/rgw-go/internal/op"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephstate"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephtap"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephtest"
)

// A write naming no version replaces the null version in place while its
// bucket's versioning is not enabled, or was not when its record was read.
var _ = Describe("a write over a locked version", cephtest.CheckCluster, func() {
	const enabled, suspended, locks = meta.BucketVersioned, meta.BucketVersioned | meta.BucketVersionsSuspended, meta.BucketObjLockEnabled
	var (
		f        *writeFixture
		uploaded string // the upload the last completion names
	)
	BeforeEach(func(ctx SpecContext) {
		f = newMPSite(ctx)
		f.env.Now = smallMtime
	})
	null := func() meta.ObjKey { return meta.ObjKey{Name: "small", Instance: meta.NullInstance} }
	setFlags := func(ctx context.Context, flags uint32) {
		GinkgoHelper()
		f.rec = editBucket(ctx, f.store, func(rec *op.BucketRecord) { rec.Info.Flags = flags })
	}
	lockAttr := func(lock string) (string, []byte) {
		switch lock {
		case "ON", "OFF":
			return meta.AttrObjectLegalHold, legalHoldBytes(lock)
		case "expired":
			return meta.AttrObjectRetention, retentionBytes("COMPLIANCE", smallMtime().Add(-time.Hour))
		}
		return meta.AttrObjectRetention, retentionBytes(lock, day(3))
	}
	stat := func(ctx context.Context) *op.ObjectState {
		GinkgoHelper()
		st, err := f.store.StatObject(ctx, f.rec, null())
		Expect(err).NotTo(HaveOccurred())
		return st
	}
	lockNull := func(ctx context.Context, lock string) {
		GinkgoHelper()
		name, v := lockAttr(lock)
		Expect(f.store.SetObjectAttrs(ctx, stat(ctx), map[string][]byte{name: v}, nil)).To(Succeed())
	}
	data := func() []string {
		pool, ns, _ := f.site().Head(f.rec, null())
		return slices.Sorted(maps.Keys(f.site().Site.Objects(pool, ns)))
	}

	// A writer prepares a write of small and returns it, to run in an Env. itself
	// is set for one that must find the head that it read. loads is how often it
	// reads a bucket's record at its start, its gateway having no cache.
	type writer struct {
		name    string
		itself  bool
		loads   int
		prepare func(ctx context.Context) func(ctx context.Context, env *op.Env) error
	}
	writers := []writer{ //nolint:ginkgolinter // the specs are generated from it
		{name: "PutObject", loads: 1, prepare: func(context.Context) func(context.Context, *op.Env) error {
			return func(ctx context.Context, env *op.Env) error {
				r := f.req(http.MethodPut, "plain", "small")
				r.Env = env
				return op.Run(ctx, &op.PutObject{ACL: f.copyOf("").ACL, Body: strings.NewReader("other"), Size: 5}, r)
			}
		}},
		{name: "PutObject of a condition the object meets", loads: 1, prepare: func(ctx context.Context) func(context.Context, *op.Env) error {
			etag := stat(ctx).ETag
			return func(ctx context.Context, env *op.Env) error {
				r := f.req(http.MethodPut, "plain", "small")
				r.Env = env
				return op.Run(ctx, &op.PutObject{ACL: f.copyOf("").ACL, Body: strings.NewReader("other"), Size: 5, IfMatch: &etag}, r)
			}
		}},
		{name: "PostObject", loads: 1, prepare: func(context.Context) func(context.Context, *op.Env) error {
			return func(ctx context.Context, env *op.Env) error {
				u := newPostUpload()
				u.fields = []string{"key", "small"}
				u.r.Env, u.r.BucketRec = env, nil
				u.r.Identity = f.alice
				return op.Run(ctx, u.op, u.r)
			}
		}},
		{name: "CopyObject", loads: 2, prepare: func(ctx context.Context) func(context.Context, *op.Env) error {
			f.putObject(ctx, meta.ObjKey{Name: "src"}, []byte("other"), map[string][]byte{meta.AttrACL: f.aliceACL})
			return func(ctx context.Context, env *op.Env) error {
				r := f.req(http.MethodPut, "plain", "small")
				r.Env = env
				return op.Run(ctx, f.copyOf("src"), r)
			}
		}},
		{name: "CopyObject that shares its source's tails", loads: 2, prepare: func(ctx context.Context) func(context.Context, *op.Env) error {
			f.putObject(ctx, meta.ObjKey{Name: "long"}, payload(4<<20+1), map[string][]byte{meta.AttrACL: f.aliceACL})
			return func(ctx context.Context, env *op.Env) error {
				r := f.req(http.MethodPut, "plain", "small")
				r.Env = env
				return op.Run(ctx, f.copyOf("long"), r)
			}
		}},
		{name: "CopyObject onto itself", itself: true, loads: 2, prepare: func(context.Context) func(context.Context, *op.Env) error {
			return func(ctx context.Context, env *op.Env) error {
				r := f.req(http.MethodPut, "plain", "small")
				r.Env = env
				o := f.copyOf("small")
				o.Replace = true
				return op.Run(ctx, o, r)
			}
		}},
		{name: "CompleteMultipartUpload", loads: 1, prepare: func(ctx context.Context) func(context.Context, *op.Env) error {
			uploaded = f.initUpload(ctx, "small")
			doc := completeDoc(xmlPart("1", f.uploadPart(ctx, "small", uploaded, 1, []byte("other"))))
			return func(ctx context.Context, env *op.Env) error {
				r := f.bodyReq(http.MethodPost, "small", doc)
				r.Env = env
				return op.Run(ctx, &op.CompleteMultipart{UploadID: uploaded}, r)
			}
		}},
	}
	// refused checks err, and that the write replaced nothing and left nothing.
	refused := func(ctx context.Context, w writer, err, want error, was *op.ObjectState, objects []string) {
		GinkgoHelper()
		Expect(err).To(MatchError(want))
		if want == op.ErrAccessDenied { //nolint:errorlint // which of the two answers the caller wants
			Expect(op.AsError(err).Message).To(Equal(msgForbiddenByLock))
		}
		now := stat(ctx)
		Expect(now.Attrs).To(Equal(was.Attrs))
		Expect(now.Size).To(Equal(was.Size))
		f.site().Settle(f.rec)
		Expect(data()).To(Equal(objects), "nothing of the write is left, and its upload whole")
		if w.name == "CompleteMultipartUpload" {
			Expect(f.upload(ctx, "small", uploaded)).Error().NotTo(HaveOccurred())
		}
	}
	envOf := func(objects op.ObjectStore, buckets op.BucketStore, mp op.MultipartStore) *op.Env {
		env := *f.env
		env.Objects, env.Buckets, env.Multipart = objects, buckets, mp
		return &env
	}

	for _, w := range writers {
		for _, flags := range []uint32{locks, suspended | locks} {
			for _, lock := range []string{"ON", "COMPLIANCE", "GOVERNANCE", "OFF", "expired"} {
				It(fmt.Sprintf("judges the lock on a current record: %s, flags %#x, %s", w.name, flags, lock), func(ctx SpecContext) {
					setFlags(ctx, flags)
					write := w.prepare(ctx)
					lockNull(ctx, lock)
					was, objects := stat(ctx), data()
					err := write(ctx, f.env)
					if lock != "OFF" && lock != "expired" {
						refused(ctx, w, err, op.ErrAccessDenied, was, objects)
						return
					}
					Expect(err).NotTo(HaveOccurred())
					name, _ := lockAttr(lock)
					Expect(stat(ctx).Attrs).NotTo(HaveKey(name), "the write replaced the version")
				})
			}
		}
		for _, was := range []uint32{0, suspended} {
			It(fmt.Sprintf("leaves the version to a record it reads past the cache behind a lost notify: %s, from flags %#x", w.name, was), func(ctx SpecContext) {
				setFlags(ctx, was)
				write := w.prepare(ctx)
				g := staleGateway(ctx, f.site(), "plain", func(rec *op.BucketRecord) { rec.Info.Flags = enabled | locks })
				var err error
				f.rec, err = f.store.GetBucket(ctx, "", "plain")
				Expect(err).NotTo(HaveOccurred())
				lockNull(ctx, "ON")
				st, objects, env := stat(ctx), data(), envOf(g, g, g)
				refused(ctx, w, write(ctx, env), op.ErrSlowDown, st, objects)
				Expect(write(ctx, env)).To(Succeed(), "the client's next attempt")
				Expect(stat(ctx).Attrs).To(And(HaveKeyWithValue(meta.AttrObjectLegalHold, legalHoldBytes("ON")),
					HaveKeyWithValue(meta.AttrETag, st.Attrs[meta.AttrETag])))
				f.site().Settle(f.rec)
				Expect(versionsIn(ctx, f.site(), "plain")).To(ContainElement(And(HaveField("Name", "small"), HaveField("Instance", Not(BeEmpty())))))
			})
			It(fmt.Sprintf("judges a lock behind a lost notify whose bucket is not versioned: %s, from flags %#x", w.name, was), func(ctx SpecContext) {
				setFlags(ctx, was)
				write := w.prepare(ctx)
				g := staleGateway(ctx, f.site(), "plain", func(rec *op.BucketRecord) { rec.Info.Flags = was | locks })
				var err error
				f.rec, err = f.store.GetBucket(ctx, "", "plain")
				Expect(err).NotTo(HaveOccurred())
				lockNull(ctx, "GOVERNANCE")
				st, objects := stat(ctx), data()
				refused(ctx, w, write(ctx, envOf(g, g, g)), op.ErrAccessDenied, st, objects)
			})
			// The lock lands once the write has its bucket's record: before the
			// head write, or between the read of the head and the write over it.
			for _, at := range []struct {
				name  string
				kind  cephtap.Match
				after bool
			}{{"before its head write", cephtap.Writes, false}, {"after its read of the head", cephtap.Reads, true}} {
				for _, tagged := range []bool{true, false} {
					if w.itself && !tagged {
						continue
					}
					It(fmt.Sprintf("keeps a version locked %s, a write tag %t: %s, from flags %#x", at.name, tagged, w.name, was), func(ctx SpecContext) {
						setFlags(ctx, was)
						write := w.prepare(ctx)
						head := f.headOf(null())
						if !tagged {
							f.site().Site.Edit(head.pool, head.ns, head.oid, func(o *cephstate.Object) { delete(o.Xattrs, meta.AttrIDTag) })
						}
						var st *op.ObjectState
						var stored []string
						lock := func(ctx context.Context, _ cephtap.Op) {
							defer GinkgoRecover()
							setFlags(ctx, enabled|locks)
							lockNull(ctx, "GOVERNANCE")
							st, stored = stat(ctx), data()
						}
						pick := f.site().Site.On(at.kind, f.at(head))
						if at.after {
							pick.After(lock).Send()
						} else {
							pick.Before(lock).Send()
						}
						err := write(ctx, f.env)
						if w.itself {
							Expect(err).To(MatchError(op.ErrConcurrentModification))
							Expect(stat(ctx).Attrs).To(Equal(st.Attrs))
							return
						}
						refused(ctx, w, err, op.ErrSlowDown, st, stored)
					})
				}
			}
			It(fmt.Sprintf("replaces a version whose lock no check of the bucket protects: %s, flags %#x", w.name, was), func(ctx SpecContext) {
				setFlags(ctx, was)
				write := w.prepare(ctx)
				lockNull(ctx, "COMPLIANCE")
				Expect(write(ctx, f.env)).To(Succeed())
				Expect(stat(ctx).Attrs).NotTo(HaveKey(meta.AttrObjectRetention))
			})
		}

		type cost struct{ record, reads, writes int }
		costOf := func(ctx context.Context, flags uint32, prepare func()) cost {
			GinkgoHelper()
			setFlags(ctx, flags)
			write := w.prepare(ctx)
			if prepare != nil {
				prepare()
			}
			f.site().Settle(f.rec)
			Expect(f.store.GetBucket(ctx, "", "plain")).Error().NotTo(HaveOccurred())
			record := f.site().Site.Record(cephtap.Reads, f.at(f.instanceOf()))
			reads, writes := f.site().Site.Record(cephtap.Reads), f.site().Site.Record(cephtap.Writes)
			Expect(write(ctx, f.env)).To(Succeed())
			f.site().Settle(f.rec)
			c := cost{len(record.Ops()), len(reads.Ops()), len(writes.Ops())}
			AddReportEntry("cost of "+w.name, fmt.Sprintf("WCOST %s flags=%#x %+v", w.name, flags, c), ReportEntryVisibilityAlways)
			return c
		}
		for _, flags := range []uint32{0, enabled, suspended, suspended | locks} {
			It(fmt.Sprintf("reads the bucket's record no second time over a version without a lock: %s, flags %#x", w.name, flags), func(ctx SpecContext) {
				Expect(costOf(ctx, flags, nil).record).To(Equal(w.loads))
			})
		}
		It("reads it once over one with a lock: "+w.name, func(ctx SpecContext) {
			Expect(costOf(ctx, 0, func() { lockNull(ctx, "ON") }).record).To(Equal(w.loads + 1))
		})
	}

	It("refuses a write the store is given no check for, writing nothing", func(ctx SpecContext) {
		lockNull(ctx, "expired")
		was, written := stat(ctx), f.written()
		_, err := f.store.PutObject(ctx, f.rec, meta.ObjKey{Name: "small"}, bytes.NewReader([]byte("other")), op.PutParams{Attrs: map[string][]byte{meta.AttrACL: f.aliceACL}, Size: 5})
		Expect(err).To(MatchError(op.ErrSlowDown))
		Expect(stat(ctx).Attrs).To(Equal(was.Attrs))
		Expect(written.Ops()).To(HaveEach(HaveField("Err", HaveOccurred())), "the create of the key's head alone, refused as it exists")
	})
})
