//go:build integration

package op_test

import (
	"context"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jhoblitt/rgw-go/internal/authz"
	"github.com/jhoblitt/rgw-go/internal/denc"
	"github.com/jhoblitt/rgw-go/internal/meta"
	"github.com/jhoblitt/rgw-go/internal/op"
	"github.com/jhoblitt/rgw-go/internal/radosclient"
	"github.com/jhoblitt/rgw-go/internal/tags"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephsite"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephstate"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephtap"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephtest"
)

// writesHead takes the write of an object's head, whichever version's it is.
var writesHead = cephtap.Step(func(st *radosclient.SetXattrStep) bool { return st.Name == meta.AttrManifest })

// The If-Match and If-None-Match of a copy are on its destination, and answer
// as Amazon S3's do.
var _ = Describe("a CopyObject with a condition on its destination", cephtest.CheckCluster, func() {
	const (
		small, big = 5, 4<<20 + 1 // more than a head holds
		old, their = "what was there", "another client's"
	)
	var (
		f     *writeFixture
		other *cephsite.Gateway
		src   meta.ObjKey
		tails []place // the source's
		dst   meta.ObjKey
	)
	BeforeEach(func(ctx SpecContext) {
		dst = meta.ObjKey{Name: "dst"}
		f = newWriteSite(ctx)
		other = f.rival(ctx)
	})
	// puts stores data at key through s as a PUT on the bucket now does.
	puts := func(ctx context.Context, s op.ObjectStore, key meta.ObjKey, data string) meta.ObjKey {
		GinkgoHelper()
		if f.rec.Info.VersioningEnabled() {
			key.Instance = meta.NewInstance()
		}
		Expect(s.PutObject(ctx, f.rec, key, strings.NewReader(data), op.PutParams{
			Size: int64(len(data)), Attrs: map[string][]byte{meta.AttrACL: f.aliceACL}, Mtime: time.Now(),
		})).Error().NotTo(HaveOccurred())
		return key
	}
	deletes := func(ctx context.Context, s op.ObjectStore, key meta.ObjKey) {
		GinkgoHelper()
		Expect(s.DeleteObject(ctx, f.rec, key, op.DeleteParams{})).Error().NotTo(HaveOccurred())
	}
	// setUp has the source hold size bytes and the bucket flags.
	setUp := func(ctx context.Context, flags uint32, size int) {
		GinkgoHelper()
		if flags != 0 {
			f.setBucketFlags(ctx, flags)
		}
		src = puts(ctx, f.store, meta.ObjKey{Name: "src"}, string(payload(size)))
		f.store.Settle(f.rec, src)
		p := f.headOf(src)
		d := denc.NewDecoder(f.site().Site.Object(p.pool, p.ns, p.oid).Xattrs[meta.AttrManifest])
		m := meta.DecodeManifest(d)
		Expect(d.Err()).NotTo(HaveOccurred())
		stripes, err := m.Stripes()
		Expect(err).NotTo(HaveOccurred())
		tails = nil
		for _, st := range stripes {
			if oid := st.OID(); oid != p.oid {
				tails = append(tails, place{p.pool, p.ns, oid})
			}
		}
		Expect(tails).To(HaveLen(size / (4 << 20)))
	}
	// hide has a delete marker over dst's null version, in a bucket that is
	// suspended before and after.
	hide := func(ctx context.Context) {
		GinkgoHelper()
		flags := f.rec.Info.Flags
		f.rec = editBucket(ctx, f.store, func(rec *op.BucketRecord) { rec.Info.Flags &^= meta.BucketVersionsSuspended })
		deletes(ctx, f.store, dst)
		f.rec = editBucket(ctx, f.store, func(rec *op.BucketRecord) { rec.Info.Flags = flags })
	}
	copyOf := func(ifMatch, ifNoneMatch string) *op.CopyObject {
		o := f.copyOf("src")
		if ifMatch != "" {
			o.DestIfMatch = &ifMatch
		}
		if ifNoneMatch != "" {
			o.DestIfNoneMatch = &ifNoneMatch
		}
		return o
	}
	run := func(ctx context.Context, o *op.CopyObject, key string) error {
		return op.Run(ctx, o, f.req(http.MethodPut, "plain", key))
	}
	// current is dst's data, "" for none.
	current := func(ctx context.Context) string {
		GinkgoHelper()
		st := f.stat(ctx, dst.Name)
		if !st.Exists {
			return ""
		}
		sink := &captureSink{}
		Expect(f.store.ReadObject(ctx, st, op.ByteRange{Length: st.Size}, sink)).To(Succeed())
		return sink.body.String()
	}
	// listed is dst's versions, delete markers among them, and versions is what
	// they are once no write of them is under way.
	listed := func(ctx context.Context, s *cephsite.Store) (keys []meta.ObjKey) {
		GinkgoHelper()
		for _, k := range versionsIn(ctx, s, "plain") {
			if k.Name == dst.Name {
				keys = append(keys, k)
			}
		}
		return keys
	}
	versions := func(ctx context.Context) []meta.ObjKey {
		GinkgoHelper()
		f.store.Settle(f.rec, dst)
		return listed(ctx, f.site())
	}
	// leftNothing expects the source's data to go with the source: a copy that
	// kept a reference to it would keep it.
	leftNothing := func(ctx context.Context) {
		GinkgoHelper()
		collect := func() { GinkgoHelper(); Expect(f.site().GCProcessForTest(ctx, false)).To(Succeed()) }
		collect()
		for _, p := range tails {
			Expect(f.site().Site.Object(p.pool, p.ns, p.oid)).NotTo(BeNil(), "the source's %s", p.oid)
		}
		deletes(ctx, f.store, src)
		collect()
		for _, p := range tails {
			Expect(f.site().Site.Object(p.pool, p.ns, p.oid)).To(BeNil(), "%s is held by nothing", p.oid)
		}
	}

	quoted := func(s string) string { return `"` + md5Hex([]byte(s)) + `"` }
	const versioned, suspended = meta.BucketVersioned, meta.BucketVersioned | meta.BucketVersionsSuspended
	for _, bucket := range []struct {
		name  string
		flags uint32
	}{{"plain", 0}, {"versioned", versioned}, {"suspended", suspended}} {
		for _, size := range []int{small, big} {
			Describe(fmt.Sprintf("into a %s bucket, a source of %d bytes", bucket.name, size), func() {
				BeforeEach(func(ctx SpecContext) { setUp(ctx, bucket.flags, size) })
				copied := func(ctx context.Context, err error) {
					GinkgoHelper()
					Expect(err).NotTo(HaveOccurred())
					Expect(md5Hex([]byte(current(ctx)))).To(Equal(md5Hex(payload(size))))
				}

				cases := func() []TableEntry {
					all := []TableEntry{
						Entry("If-Match with its ETag", true, false, md5Hex([]byte(old)), "", nil),
						Entry("If-Match with its ETag in quotes", true, false, quoted(old), "", nil),
						Entry("If-Match with another", true, false, quoted(their), "", op.ErrPreconditionFailed),
						Entry("If-Match that only begins with its ETag", true, false, md5Hex([]byte(old))+"-2", "", nil),
						Entry("If-Match with a list whose first is its ETag", true, false, quoted(old)+", "+quoted(their), "", nil),
						Entry("If-Match with a list whose last is its ETag", true, false, quoted(their)+", "+quoted(old), "", op.ErrPreconditionFailed),
						Entry("If-Match with a list of others", true, false, quoted(their)+", "+quoted("other"), "", op.ErrPreconditionFailed),
						Entry("If-Match with its ETag as a weak one", true, false, "W/"+quoted(old), "", op.ErrPreconditionFailed),
						Entry("If-Match with no value", true, false, op.EmptyCondition, "", op.ErrPreconditionFailed),
						Entry("If-Match: *", true, false, "*", "", nil),
						Entry("If-Match with an ETag, over no object", false, false, quoted(old), "", op.ErrNoSuchKey),
						Entry("If-Match: *, over no object", false, false, "*", "", op.ErrNoSuchKey),
						Entry("If-None-Match: *", true, false, "", "*", op.ErrPreconditionFailed),
						Entry("If-None-Match: *, over no object", false, false, "", "*", nil),
						Entry("If-None-Match with its ETag", true, false, "", quoted(old), op.ErrNotImplemented),
						Entry("If-None-Match with another", true, false, "", quoted(their), op.ErrNotImplemented),
						Entry("If-None-Match with a list whose last is its ETag", true, false, "", quoted(their)+", "+quoted(old), op.ErrNotImplemented),
						Entry("If-None-Match with a list whose first is *", true, false, "", "*, "+quoted(old), op.ErrNotImplemented),
						Entry("If-None-Match with * in quotes", true, false, "", `"*"`, op.ErrNotImplemented),
						Entry("If-None-Match with an ETag, over no object", false, false, "", quoted(old), op.ErrNotImplemented),
						Entry("If-None-Match with an ETag, beside an If-Match that holds", true, false, quoted(old), quoted(their), op.ErrNotImplemented),
						Entry("both, which nothing meets", true, false, "*", "*", op.ErrPreconditionFailed),
					}
					if bucket.flags != 0 {
						all = append(all,
							Entry("If-Match with the ETag under a delete marker", true, true, quoted(old), "", op.ErrNoSuchKey),
							Entry("If-Match: *, over a delete marker", true, true, "*", "", op.ErrNoSuchKey),
							Entry("If-None-Match: *, over a delete marker", true, true, "", "*", nil),
							Entry("If-None-Match with an ETag, over a delete marker", true, true, "", quoted(old), op.ErrNotImplemented),
						)
					}
					return all
				}
				DescribeTable("is judged on what is there",
					func(ctx SpecContext, there, marker bool, ifMatch, ifNoneMatch string, want error) {
						if there {
							puts(ctx, f.store, dst, old)
						}
						if marker {
							deletes(ctx, f.store, dst)
						}
						f.store.Settle(f.rec, dst)
						was, before := current(ctx), versions(ctx)
						heads := f.watch(cephtap.Writes, writesHead)
						refs := f.watch(cephtap.Writes, cephtap.Step(func(st *radosclient.ExecStep) bool { return st.Class == "refcount" && st.Method == "get" }))
						err := run(ctx, copyOf(ifMatch, ifNoneMatch), dst.Name)
						data, refsTaken := heads.Hits(), refs.Hits()
						if want == nil {
							copied(ctx, err)
							Expect([]int{data, refsTaken}).To(Equal([]int{1, len(tails)}))
							return
						}
						Expect(op.AsError(err)).To(Equal(want))
						Expect(current(ctx)).To(Equal(was))
						Expect(versions(ctx)).To(Equal(before))
						Expect(data+refsTaken).To(BeZero(), "nothing is copied")
						leftNothing(ctx)
					},
					cases(),
				)

				replaced := func(ctx context.Context) { puts(ctx, other, dst, their) }
				removed := func(ctx context.Context) { deletes(ctx, other, dst) }
				tagged := func(ctx context.Context) {
					f.setHeadAttrs(ctx, other, dst.Name, map[string][]byte{meta.AttrMetaPrefix + "theirs": []byte("1\x00")})
				}
				DescribeTable("is judged again by its head's write, before which another request comes",
					func(ctx SpecContext, there bool, ifMatch, ifNoneMatch string, win func(ctx context.Context), want error) {
						if there {
							puts(ctx, f.store, dst, old)
						}
						f.store.Settle(f.rec, dst)
						var won []meta.ObjKey
						var data string
						race := f.site().Site.On(cephtap.Writes, writesHead).Before(func(ctx context.Context, _ cephtap.Op) {
							win(ctx)
							won, data = listed(ctx, other.Store), current(ctx)
						}).Send()
						err := run(ctx, copyOf(ifMatch, ifNoneMatch), dst.Name)
						Expect(race.Hits()).To(Equal(1))
						if want == nil {
							copied(ctx, err)
							return
						}
						Expect(op.AsError(err)).To(Equal(want))
						Expect(current(ctx)).To(Equal(data), "what the other request answered")
						now := versions
						if bucket.flags == suspended && want == op.ErrNoSuchKey { //nolint:errorlint // the table's own value
							// The null delete marker took what was pending on the null
							// version's entry, which nothing ends.
							now = func(ctx context.Context) []meta.ObjKey { return listed(ctx, f.site()) }
						}
						Expect(now(ctx)).To(Equal(won), "no version of the copy's")
						leftNothing(ctx)
					},
					Entry("If-Match with an ETag: a PUT", true, quoted(old), "", replaced, op.ErrConditionalRequestConflict),
					Entry("If-Match with an ETag: a DELETE", true, quoted(old), "", removed, op.ErrNoSuchKey),
					Entry("If-Match with an ETag: a change of its metadata", true, quoted(old), "", tagged, nil),
					Entry("If-Match: *: a PUT", true, "*", "", replaced, op.ErrConditionalRequestConflict),
					Entry("If-Match: *: a DELETE", true, "*", "", removed, op.ErrNoSuchKey),
					Entry("If-None-Match: *: a PUT", false, "", "*", replaced, op.ErrPreconditionFailed),
				)

				if bucket.flags != versioned {
					It("answers a conflict for an If-None-Match: * beaten by an object that is gone again", func(ctx SpecContext) {
						head := f.at(f.headOf(dst))
						var gone *cephtap.Arm
						race := f.site().Site.On(cephtap.Writes, writesHead).Before(func(ctx context.Context, _ cephtap.Op) {
							replaced(ctx)
							gone = f.site().Site.On(cephtap.Reads, head).Before(func(ctx context.Context, _ cephtap.Op) { removed(ctx) }).Send()
						}).Send()
						Expect(op.AsError(run(ctx, copyOf("", "*"), dst.Name))).To(Equal(op.ErrConditionalRequestConflict))
						Expect([]int{race.Hits(), gone.Hits()}).To(Equal([]int{1, 1}))
						Expect(current(ctx)).To(BeEmpty())
						leftNothing(ctx)
					})
				}

				if bucket.flags == versioned {
					// Its head is an object of its own, so the condition is held by the
					// link that makes it current.
					DescribeTable("is judged again by its version's link, before which another request comes",
						func(ctx SpecContext, there bool, ifMatch, ifNoneMatch string, win func(ctx context.Context), want error) {
							if there {
								puts(ctx, f.store, dst, old)
							}
							f.store.Settle(f.rec, dst)
							var won []meta.ObjKey
							var data string
							race := f.site().Site.On(cephtap.Writes, cephtap.Calls("bucket_link_olh")).Before(func(ctx context.Context, _ cephtap.Op) {
								win(ctx)
								won, data = listed(ctx, other.Store), current(ctx)
							}).Send()
							err := run(ctx, copyOf(ifMatch, ifNoneMatch), dst.Name)
							Expect(race.Hits()).To(Equal(1))
							Expect(op.AsError(err)).To(Equal(want))
							Expect(current(ctx)).To(Equal(data), "what the other request answered")
							Expect(versions(ctx)).To(ConsistOf(won), "no version of the copy's")
							leftNothing(ctx)
						},
						Entry("If-Match with an ETag: a PUT", true, quoted(old), "", replaced, op.ErrConditionalRequestConflict),
						Entry("If-Match: *: a PUT", true, "*", "", replaced, op.ErrConditionalRequestConflict),
						Entry("If-Match: *: a DELETE", true, "*", "", removed, op.ErrNoSuchKey),
						Entry("If-None-Match: *: a PUT", false, "", "*", replaced, op.ErrPreconditionFailed),
					)
				}

				It("lets one of two with If-None-Match: * in", func(ctx SpecContext) {
					errs := make([]error, 2)
					var wg sync.WaitGroup
					for i := range errs {
						wg.Go(func() {
							defer GinkgoRecover()
							r := f.req(http.MethodPut, "plain", dst.Name)
							r.ID = fmt.Sprint(writeReqID, i)
							errs[i] = op.Run(ctx, copyOf("", "*"), r)
						})
					}
					wg.Wait()
					lost := errs[0]
					if lost == nil {
						lost = errs[1]
					} else {
						Expect(errs[1]).NotTo(HaveOccurred())
					}
					Expect(op.AsError(lost)).To(Equal(op.ErrPreconditionFailed))
					copied(ctx, nil)
					Expect(versions(ctx)).To(HaveLen(1))
				})
			})
		}
	}

	// The null version is written over in place, whose lock would go with it.
	for _, flags := range []uint32{meta.BucketObjLockEnabled, suspended | meta.BucketObjLockEnabled} {
		for _, size := range []int{small, big} {
			cases := func() []TableEntry {
				all := []TableEntry{
					Entry("If-Match with its ETag", false, false, quoted(old), "", "ON", op.ErrAccessDenied),
					Entry("If-Match: *", false, false, "*", "", "ON", op.ErrAccessDenied),
					Entry("If-Match with its ETag, locked before the copy's head is written", false, true, quoted(old), "", "ON", op.ErrAccessDenied),
					Entry("If-Match with another ETag, which is answered first", false, false, quoted(their), "", "ON", op.ErrPreconditionFailed),
					Entry("If-Match with its ETag, the hold off", false, false, quoted(old), "", "OFF", nil),
				}
				if flags&meta.BucketVersioned != 0 {
					all = append(all, Entry("If-None-Match: *, over a delete marker", true, false, "", "*", "ON", op.ErrAccessDenied))
				}
				return all
			}
			DescribeTable(fmt.Sprintf("leaves a locked version where it holds: flags %#x, a source of %d bytes", flags, size),
				func(ctx SpecContext, hidden, late bool, ifMatch, ifNoneMatch, hold string, want error) {
					setUp(ctx, flags, size)
					f.putObject(ctx, dst, []byte(old), map[string][]byte{meta.AttrACL: f.aliceACL})
					if hidden {
						hide(ctx)
					}
					f.store.Settle(f.rec, dst)
					null := meta.ObjKey{Name: dst.Name, Instance: meta.NullInstance}
					lock := func(ctx context.Context) {
						GinkgoHelper()
						st, err := other.StatObject(ctx, f.rec, null)
						Expect(err).NotTo(HaveOccurred())
						Expect(other.SetObjectAttrs(ctx, st, map[string][]byte{meta.AttrObjectLegalHold: legalHoldBytes(hold)}, nil)).To(Succeed())
					}
					if late {
						f.site().Site.On(cephtap.Writes, writesHead).Before(func(ctx context.Context, _ cephtap.Op) { lock(ctx) }).Send()
					} else {
						lock(ctx)
					}
					err := run(ctx, copyOf(ifMatch, ifNoneMatch), dst.Name)
					if want == nil {
						Expect(err).NotTo(HaveOccurred())
						Expect(md5Hex([]byte(current(ctx)))).To(Equal(md5Hex(payload(size))))
						return
					}
					Expect(op.AsError(err).Code).To(Equal(op.AsError(want).Code))
					st, err := f.store.StatObject(ctx, f.rec, null)
					Expect(err).NotTo(HaveOccurred())
					Expect(st.Attrs).To(And(HaveKeyWithValue(meta.AttrObjectLegalHold, legalHoldBytes(hold)), HaveKeyWithValue(meta.AttrETag, []byte(md5Hex([]byte(old))))))
					leftNothing(ctx)
				},
				cases(),
			)
		}
	}

	It("answers a failing condition on the source first", func(ctx SpecContext) {
		setUp(ctx, 0, small)
		puts(ctx, f.store, dst, old)
		o := copyOf("", "*")
		o.IfNoneMatch = new(md5Hex(payload(small)))
		Expect(op.AsError(run(ctx, o, dst.Name))).To(Equal(op.ErrNotModified))
		o = copyOf(quoted(their), "")
		o.IfMatch = new(md5Hex(payload(small)))
		Expect(op.AsError(run(ctx, o, dst.Name))).To(Equal(op.ErrPreconditionFailed), "the source's holds, the destination's does not")
	})
	It("refuses an If-None-Match that is not * before it judges the source", func(ctx SpecContext) {
		setUp(ctx, 0, small)
		o := copyOf("", quoted(their))
		o.IfMatch = new(md5Hex([]byte(their)))
		Expect(op.AsError(run(ctx, o, dst.Name))).To(Equal(op.ErrNotImplemented))
		o = copyOf("", "")
		o.DestIfNoneMatch = new("")
		Expect(op.AsError(run(ctx, o, dst.Name))).To(Equal(op.ErrNotImplemented), "with no value")
	})
	It("reads the destination for no copy without one", func(ctx SpecContext) {
		setUp(ctx, 0, small)
		reads := f.watch(cephtap.Reads, f.at(f.headOf(dst)))
		Expect(run(ctx, copyOf("", ""), dst.Name)).To(Succeed())
		Expect(reads.Hits()).To(BeZero())
	})

	Describe("onto itself", func() {
		const newMeta = meta.AttrMetaPrefix + "new"
		itself := func(instance, ifMatch, ifNoneMatch string) *op.CopyObject {
			o := copyOf(ifMatch, ifNoneMatch)
			o.SrcKey = meta.ObjKey{Name: dst.Name, Instance: instance}
			o.Replace, o.Attrs = true, map[string][]byte{newMeta: []byte("1\x00")}
			return o
		}
		for _, size := range []int{small, big} {
			data := string(payload(size))
			DescribeTable(fmt.Sprintf("an object of %d bytes, before whose head's write another request comes", size),
				func(ctx SpecContext, ifMatch, ifNoneMatch string, win func(ctx context.Context), want error) {
					f.putAttrs(ctx, dst.Name, data, nil)
					if win != nil {
						f.loseRaces(1, f.headOf(dst), win)
					}
					if ifMatch == "its" {
						ifMatch = quoted(data)
					}
					err := run(ctx, itself("", ifMatch, ifNoneMatch), dst.Name)
					st := f.stat(ctx, dst.Name)
					if want == nil {
						Expect(err).NotTo(HaveOccurred())
						Expect(st.Attrs).To(HaveKey(newMeta))
						if win != nil {
							Expect(f.answers(f.headOf(dst))).To(HaveLen(2), "its head's writes")
						}
						return
					}
					Expect(op.AsError(err)).To(Equal(want))
					Expect(st.Attrs).NotTo(HaveKey(newMeta))
					if win != nil {
						Expect(f.answers(f.headOf(dst))).To(HaveLen(1), "its head's writes")
					}
				},
				Entry("none, If-Match with its ETag", "its", "", nil, nil),
				Entry("none, If-Match with another", quoted(their), "", nil, op.ErrPreconditionFailed),
				Entry("none, If-None-Match: *", "", "*", nil, op.ErrPreconditionFailed),
				Entry("a change of its metadata", "its", "", func(ctx context.Context) {
					f.setHeadAttrs(ctx, other, dst.Name, map[string][]byte{meta.AttrMetaPrefix + "theirs": []byte("1\x00")})
				}, nil),
				Entry("a PUT, If-Match with its ETag", "its", "", func(ctx context.Context) { puts(ctx, other, dst, their) }, op.ErrConditionalRequestConflict),
				Entry("a PUT, If-Match: *", "*", "", func(ctx context.Context) { puts(ctx, other, dst, their) }, op.ErrConditionalRequestConflict),
				Entry("a DELETE", "*", "", func(ctx context.Context) { deletes(ctx, other, dst) }, op.ErrNoSuchKey),
			)
			DescribeTable(fmt.Sprintf("answers a conflict, not a fault, when every round of it is lost: %d bytes", size),
				func(ctx SpecContext, hidden bool, ifMatch, ifNoneMatch string) {
					f.setBucketFlags(ctx, suspended)
					f.putObject(ctx, dst, []byte(data), map[string][]byte{meta.AttrACL: f.aliceACL})
					if hidden {
						hide(ctx)
					}
					f.store.Settle(f.rec, dst)
					round := 0
					f.site().Site.On(cephtap.Writes, writesHead).Times(3).Before(func(ctx context.Context, _ cephtap.Op) {
						round++
						st, err := other.StatObject(ctx, f.rec, meta.ObjKey{Name: dst.Name, Instance: meta.NullInstance})
						Expect(err).NotTo(HaveOccurred())
						Expect(other.SetObjectAttrs(ctx, st, map[string][]byte{meta.AttrMetaPrefix + "theirs": fmt.Appendf(nil, "%d\x00", round)}, nil)).To(Succeed())
					}).Send()
					heads := f.watch(cephtap.Writes, writesHead)
					if ifMatch == "its" {
						ifMatch = quoted(data)
					}
					Expect(op.AsError(run(ctx, itself(meta.NullInstance, ifMatch, ifNoneMatch), dst.Name))).To(Equal(op.ErrConditionalRequestConflict))
					Expect([]int{round, heads.Hits()}).To(Equal([]int{3, 0}), "its rounds, and the head's writes beside theirs")
				},
				Entry("If-Match with its ETag", false, "its", ""),
				Entry("If-Match: *", false, "*", ""),
				Entry("If-None-Match: *, over a delete marker", true, "", "*"),
			)

			// The null version is written in place, but the condition is on the
			// version current over it.
			DescribeTable(fmt.Sprintf("the null version of %d bytes, another version or a delete marker being current", size),
				func(ctx SpecContext, marker bool, ifMatch, ifNoneMatch string, win func(ctx context.Context), want error) {
					f.setBucketFlags(ctx, versioned)
					f.putObject(ctx, dst, []byte(data), map[string][]byte{meta.AttrACL: f.aliceACL})
					if marker {
						deletes(ctx, f.store, dst)
					} else {
						puts(ctx, f.store, dst, old)
					}
					f.setBucketFlags(ctx, suspended)
					f.store.Settle(f.rec, dst)
					before := versions(ctx)
					if win != nil {
						f.site().Site.On(cephtap.Writes, writesHead).Before(func(ctx context.Context, _ cephtap.Op) { win(ctx) }).Send()
					}
					err := run(ctx, itself(meta.NullInstance, ifMatch, ifNoneMatch), dst.Name)
					st := f.stat(ctx, dst.Name)
					if want == nil {
						Expect(err).NotTo(HaveOccurred())
						Expect(st.Attrs).To(HaveKey(newMeta))
						Expect(md5Hex([]byte(current(ctx)))).To(Equal(md5Hex([]byte(data))))
						return
					}
					Expect(op.AsError(err)).To(Equal(want))
					Expect(st.Attrs).NotTo(HaveKey(newMeta))
					if win == nil {
						Expect(versions(ctx)).To(Equal(before))
					}
				},
				Entry("If-Match with the version's ETag", false, quoted(old), "", nil, nil),
				Entry("If-Match with the null version's", false, quoted(data), "", nil, op.ErrPreconditionFailed),
				Entry("If-None-Match: *", false, "", "*", nil, op.ErrPreconditionFailed),
				Entry("If-None-Match: * over a delete marker", true, "", "*", nil, nil),
				Entry("If-Match: * over a delete marker", true, "*", "", nil, op.ErrNoSuchKey),
				Entry("If-None-Match: * over a delete marker, and the null version is replaced", true, "", "*",
					func(ctx context.Context) { puts(ctx, other, dst, their) }, op.ErrPreconditionFailed),
				Entry("If-Match with the version's ETag, and the null version is replaced", false, quoted(old), "",
					func(ctx context.Context) { puts(ctx, other, dst, their) }, op.ErrConditionalRequestConflict),
			)
		}

		// The condition holds again, on a new version of the same data, and the
		// null version under it is another client's.
		for _, tagged := range []bool{true, false} {
			for _, size := range []int{small, big} {
				It(fmt.Sprintf("keeps the null version that replaced its source of %d bytes, heads with a write tag %t", size, tagged), func(ctx SpecContext) {
					untag := func() {
						if tagged {
							return
						}
						p := f.headOf(dst)
						f.site().Site.Edit(p.pool, p.ns, p.oid, func(o *cephstate.Object) {
							delete(o.Xattrs, meta.AttrIDTag)
							delete(o.Xattrs, meta.AttrTailTag)
						})
					}
					version := func(ctx context.Context, s op.ObjectStore) {
						GinkgoHelper()
						Expect(s.PutObject(ctx, f.rec, meta.ObjKey{Name: dst.Name, Instance: meta.NewInstance()}, strings.NewReader(old), op.PutParams{
							Size: int64(len(old)), Attrs: map[string][]byte{meta.AttrACL: f.aliceACL}, Mtime: time.Now(),
						})).Error().NotTo(HaveOccurred())
					}
					f.setBucketFlags(ctx, suspended)
					f.putObject(ctx, dst, payload(size), map[string][]byte{meta.AttrACL: f.aliceACL})
					version(ctx, f.store)
					f.store.Settle(f.rec, dst)
					untag()
					f.site().Site.On(cephtap.Writes, writesHead).Before(func(ctx context.Context, _ cephtap.Op) {
						puts(ctx, other, dst, their)
						version(ctx, other)
						untag()
					}).Send()
					Expect(run(ctx, itself(meta.NullInstance, quoted(old), ""), dst.Name)).To(Succeed(), "a copy of what is there since")
					Expect(current(ctx)).To(Equal(their))
				})
			}
		}
	})

	Describe("by a requester who may write the destination", func() {
		const (
			allow   = `{"Effect":"Allow","Principal":{"AWS":"arn:aws:iam:::user/bob"},"Action":%s,"Resource":"arn:aws:s3:::plain/%s"}`
			reads   = `["s3:GetObject"]`
			writes  = `["s3:PutObject"]`
			version = `{"Version":"2012-10-17","Statement":[%s]}`
		)
		DescribeTable("needs s3:GetObject on it for a condition on its ETag",
			func(ctx SpecContext, there, mayRead bool, ifMatch, ifNoneMatch string, want error) {
				f.env.Authz = authz.New(authz.DefaultConfig(f.store.Release()))
				statements := []string{fmt.Sprintf(allow, reads, "src"), fmt.Sprintf(allow, writes, "dst")}
				if mayRead {
					statements = append(statements, fmt.Sprintf(allow, reads, "dst"))
				}
				f.setBucketAttrs(ctx, map[string][]byte{op.AttrIAMPolicy: fmt.Appendf(nil, version, strings.Join(statements, ","))})
				setUp(ctx, 0, small)
				if there {
					puts(ctx, f.store, dst, old)
				}
				r := f.req(http.MethodPut, "plain", dst.Name)
				r.Identity = f.bob
				err := op.Run(ctx, copyOf(ifMatch, ifNoneMatch), r)
				if want == nil {
					Expect(err).NotTo(HaveOccurred())
					return
				}
				Expect(op.AsError(err)).To(Equal(want))
			},
			Entry("which holds", true, false, quoted(old), "", op.ErrAccessDenied),
			Entry("which does not", true, false, quoted(their), "", op.ErrAccessDenied),
			Entry("over no object", false, false, "*", "", op.ErrAccessDenied),
			Entry("which holds, once allowed", true, true, quoted(old), "", nil),
			Entry("which does not, once allowed", true, true, quoted(their), "", op.ErrPreconditionFailed),
			Entry("but none for If-None-Match: *", true, false, "", "*", op.ErrPreconditionFailed),
			Entry("but none for If-None-Match: * over no object", false, false, "", "*", nil),
			Entry("nor for an If-None-Match a copy does not take", true, false, "", quoted(old), op.ErrNotImplemented),
			Entry("nor for one with no value", true, false, "", op.EmptyCondition, op.ErrNotImplemented),
			Entry("nor for one over no object", false, false, "", quoted(old), op.ErrNotImplemented),
		)

		team := func(name string) []byte {
			GinkgoHelper()
			var set tags.Set
			Expect(set.Add("team", name, 1)).To(Succeed())
			return encodeTags(set)
		}
		// The null version is copied onto itself under another version, whose tags
		// decide who may read it.
		DescribeTable("needs it again in a round that begins again",
			func(ctx SpecContext, retag bool, want error) {
				f.env.Authz = authz.New(authz.DefaultConfig(f.store.Release()))
				teamA := strings.TrimSuffix(fmt.Sprintf(allow, reads, "dst"), "}") + `,"Condition":{"StringEquals":{"s3:ExistingObjectTag/team":"a"}}}`
				f.setBucketAttrs(ctx, map[string][]byte{op.AttrIAMPolicy: fmt.Appendf(nil, version, strings.Join([]string{
					fmt.Sprintf(allow, `["s3:GetObjectVersion","s3:PutObject"]`, "dst"), teamA,
				}, ","))})
				f.setBucketFlags(ctx, versioned)
				f.putObject(ctx, dst, payload(small), map[string][]byte{meta.AttrACL: f.aliceACL})
				f.putObject(ctx, meta.ObjKey{Name: dst.Name, Instance: meta.NewInstance()}, []byte(old), map[string][]byte{
					meta.AttrACL: f.aliceACL, tags.Attr: team("a"),
				})
				f.setBucketFlags(ctx, suspended)
				f.site().Site.On(cephtap.Writes, writesHead).Before(func(ctx context.Context, _ cephtap.Op) {
					st, err := other.StatObject(ctx, f.rec, meta.ObjKey{Name: dst.Name, Instance: meta.NullInstance})
					Expect(err).NotTo(HaveOccurred())
					Expect(other.SetObjectAttrs(ctx, st, map[string][]byte{meta.AttrMetaPrefix + "theirs": []byte("1\x00")}, nil)).To(Succeed())
					if retag {
						f.setHeadAttrs(ctx, other, dst.Name, map[string][]byte{tags.Attr: team("b")})
					}
				}).Send()
				o := copyOf(quoted(old), "")
				o.SrcKey = meta.ObjKey{Name: dst.Name, Instance: meta.NullInstance}
				o.Replace, o.Attrs = true, map[string][]byte{meta.AttrMetaPrefix + "new": []byte("1\x00")}
				r := f.req(http.MethodPut, "plain", dst.Name)
				r.Identity = f.bob
				err := op.Run(ctx, o, r)
				if want == nil {
					Expect(err).NotTo(HaveOccurred())
					return
				}
				Expect(op.AsError(err)).To(Equal(want))
			},
			Entry("which finds it as it was", false, nil),
			Entry("which finds its tags changed", true, op.ErrAccessDenied),
		)
	})
})
