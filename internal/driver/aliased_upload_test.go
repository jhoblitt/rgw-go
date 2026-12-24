package driver_test

import (
	"bytes"
	"context"
	"maps"
	"slices"
	"strings"
	"syscall"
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

// writableInstance stands for aliasedKey's instance while a spec writes the
// version, since the driver writes none at the aliased one.
const writableInstance = "xzy"

// plainKey names aliasedKey's key and no version of it.
var plainKey = meta.ObjKey{Name: aliasedKey.Name}

// aliasVersions turns every version of c at writableInstance into one at
// aliasedKey's instance, of the same length, in each object's name, data,
// xattrs and omap: what a radosgw's write naming that versionId leaves on a
// bucket whose versioning is not enabled
// (https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_op.cc#L4278-L4285 at v19.2.7,
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_op.cc#L4491-L4498 at v20.2.4),
// its version marker, list entry, instance entry, OLH entry and OLH head
// included.
func aliasVersions(c cluster) {
	GinkgoHelper()
	from, to := writableInstance, aliasedKey.Instance
	alias := func(b []byte) []byte { return bytes.ReplaceAll(b, []byte(from), []byte(to)) }
	aliasMap := func(m map[string][]byte) map[string][]byte {
		out := make(map[string][]byte, len(m))
		for k, v := range m {
			out[strings.ReplaceAll(k, from, to)] = alias(v)
		}
		return out
	}
	m, ok := inMemory(c)
	if !ok {
		aliasObjects(realOne(c), func(name string) string { return strings.ReplaceAll(name, from, to) }, func(o *stored) {
			o.Data, o.Xattrs, o.Omap = alias(o.Data), aliasMap(o.Xattrs), aliasMap(o.Omap)
		})
		return
	}
	for _, pool := range []string{rookIndexPool, testDataPool, extraPoolName} {
		for oid, o := range m.Objects(pool, "") {
			renamed := strings.ReplaceAll(oid, from, to)
			c.Put(pool, "", renamed, alias(o.Data))
			n := m.Object(pool, "", renamed)
			n.Xattrs, n.Omap, n.OmapHdr, n.Version, n.Mtime = aliasMap(o.Xattrs), aliasMap(o.Omap), alias(o.OmapHdr), o.Version, o.Mtime
			if renamed != oid {
				c.Remove(pool, "", oid)
			}
		}
	}
}

// aliasObjects is aliasVersions on a real cluster, where a renamed object has
// a version of its own, and a shard, whose name says no instance, keeps its
// header.
func aliasObjects(c realCluster, rename func(string) string, alias func(o *stored)) {
	GinkgoHelper()
	for _, pool := range []string{rookIndexPool, testDataPool, extraPoolName} {
		for oid, o := range c.storedAll(pool, "") {
			renamed, moved := rename(oid), *o
			alias(&moved)
			if renamed == oid {
				if !bytes.Equal(moved.Data, o.Data) || !maps.EqualFunc(moved.Xattrs, o.Xattrs, bytes.Equal) || !maps.EqualFunc(moved.Omap, o.Omap, bytes.Equal) {
					c.edit(pool, "", oid, alias)
				}
				continue
			}
			c.store(pool, "", renamed, &moved)
			c.Remove(pool, "", oid)
		}
	}
}

// keptVersion is what a spec holds of a version to check later that no
// operation took any of it: its data pool objects and its key's shard.
type keptVersion struct {
	oids     []string
	written  []string // oids as they were written, at writableInstance
	shard    string
	instance string
}

// ordinary is v as it is without aliasVersions, at writableInstance.
func (v keptVersion) ordinary() keptVersion {
	v.oids, v.instance = v.written, writableInstance
	return v
}

// keep reads the version at writableInstance of key k in rec, before
// aliasVersions.
func keep(ctx context.Context, s *driver.Store, rec *op.BucketRecord) keptVersion {
	GinkgoHelper()
	st, err := s.StatObject(ctx, rec, meta.ObjKey{Name: "k", Instance: writableInstance})
	Expect(err).NotTo(HaveOccurred())
	Expect(st.Exists).To(BeTrue(), "the version is written")
	Expect(st.Manifest).NotTo(BeNil())
	stripes, err := st.Manifest.Stripes()
	Expect(err).NotTo(HaveOccurred())
	written := []string{rec.Info.Bucket.Marker + "_" + meta.ObjKey{Name: "k", Instance: writableInstance}.OID()}
	for i := range stripes {
		written = append(written, stripes[i].OID())
	}
	slices.Sort(written)
	written = slices.Compact(written)
	oids := make([]string, len(written))
	for i, oid := range written {
		oids[i] = strings.ReplaceAll(oid, writableInstance, aliasedKey.Instance)
	}
	return keptVersion{oids: oids, written: written, shard: indexShardOID(rec, "k"), instance: aliasedKey.Instance}
}

// expectWhole checks that v is stored and indexed, and that no GC entry names
// an object of it.
func (v keptVersion) expectWhole(c cluster) {
	GinkgoHelper()
	for _, oid := range v.oids {
		Expect(storedOn(c, testDataPool, "", oid)).NotTo(BeNil(), "the version keeps %s", oid)
	}
	Expect(chainOIDs(allGCEntries(c))).NotTo(ContainElement(BeElementOf(v.oids)), "no GC entry names its data")
	en, ok := c.InstanceEntry(rookIndexPool, "", v.shard, rgwcls.ObjKey{Name: "k", Instance: v.instance})
	Expect(ok).To(BeTrue(), "its instance entry stays")
	Expect(en.Exists).To(BeTrue())
}

// A key's version at an instance holding an underscore is served to no
// request, and is no reason to refuse one that does not name it
// (docs/differences.md, "A version id holding an underscore names no
// version").
var _ = Describe("a key with a version whose id holds an underscore", func() {
	const (
		suspended = uint32(meta.BucketVersioned | meta.BucketVersionsSuspended)
		partSize  = 5 << 20
	)
	var (
		c     *fakerados.Cluster
		s     *driver.Store
		rec   *op.BucketRecord
		mtime time.Time
		// dst is where a write of k goes: k, or a version of it on an enabled
		// bucket.
		dst meta.ObjKey
	)
	put := func(ctx context.Context, key meta.ObjKey, body []byte, p op.PutParams) error {
		p.Attrs, p.Size = attrsWithACL(initiator), int64(len(body))
		_, err := s.PutObject(ctx, rec, key, bytes.NewReader(body), p)
		settle(s)
		return err
	}
	upload := func(ctx context.Context, fill byte) (*op.Upload, []op.CompletePart) {
		GinkgoHelper()
		up, err := s.CreateUpload(ctx, rec, plainKey, op.UploadParams{Owner: initiator, OwnerName: "Alice", Placement: meta.PlacementRule{Name: "default-placement"}, Attrs: attrsWithACL(initiator)})
		Expect(err).NotTo(HaveOccurred())
		r, err := s.PutPart(ctx, up, 1, bytes.NewReader(bytes.Repeat([]byte{fill}, partSize)), op.PutParams{Attrs: attrsWithACL(initiator), Size: partSize})
		Expect(err).NotTo(HaveOccurred())
		settle(s)
		return up, []op.CompletePart{{Number: 1, ETag: `"` + r.ETag + `"`}}
	}
	// completeAliased completes up into k at writableInstance as a radosgw
	// whose removal of the meta object failed leaves it, the meta object
	// standing with no completion record; gone removes the meta object too.
	completeAliased := func(ctx context.Context, up *op.Upload, parts []op.CompletePart, gone bool) {
		GinkgoHelper()
		oid := metaOID(rec, "k", up.ID)
		o := *c.Object(extraPoolName, "", oid)
		o.Xattrs, o.Omap = maps.Clone(o.Xattrs), maps.Clone(o.Omap)
		index := maps.Clone(c.Object(rookIndexPool, "", indexShardOID(rec, "k")).Omap)
		at := *up
		at.Key.Instance = writableInstance
		_, err := s.Complete(ctx, &at, parts)
		Expect(err).NotTo(HaveOccurred())
		settle(s)
		if gone {
			return
		}
		c.Put(extraPoolName, "", oid, o.Data)
		n := c.Object(extraPoolName, "", oid)
		n.Xattrs, n.Omap, n.Mtime = o.Xattrs, o.Omap, o.Mtime
		lockedOnce(c, oid)
		shard := c.Object(rookIndexPool, "", indexShardOID(rec, "k"))
		for key, v := range index {
			if _, ok := shard.Omap[key]; !ok && strings.HasPrefix(key, "_multipart_") {
				shard.Omap[key] = v
			}
		}
	}
	metaObject := func(up *op.Upload) *fakerados.Object {
		return c.Object(extraPoolName, "", metaOID(rec, "k", up.ID))
	}
	listed := func(ctx context.Context) []string {
		GinkgoHelper()
		res, err := s.ListObjects(ctx, rec, op.ListObjectsParams{ListVersions: true, MaxKeys: 100})
		Expect(err).NotTo(HaveOccurred())
		var out []string
		for i := range res.Entries {
			out = append(out, res.Entries[i].Key.Instance)
		}
		return out
	}

	for _, rel := range []denc.Release{denc.Squid, denc.Tentacle} {
		for _, kind := range []struct {
			name        string
			seed, flags uint32
			generated   string
		}{
			{"a bucket never versioned", 0, 0, ""},
			{"a suspended bucket", suspended, suspended, ""},
			{"a bucket enabled again", suspended, uint32(meta.BucketVersioned), "generated"},
		} {
			Describe("on "+rel.String()+", "+kind.name, func() {
				BeforeEach(func(ctx SpecContext) {
					mtime = time.Date(2026, 12, 21, 12, 0, 0, 0, time.UTC)
					DeferCleanup(driver.CaptureLog(GinkgoWriter))
					c = newPutCluster()
					c.SetClock(func() time.Time { return mtime })
					s = openPutStore(ctx, c, rel, map[string]string{"rgw_cache_enabled": "false"}, mtime)
					DeferCleanup(s.Close)
					rec = testBucket(putBucketID, 11)
					rec.Info.Flags |= kind.seed
					seedShards(c, rec)
					seedRecordInstance(c, rec)
					dst = meta.ObjKey{Name: "k", Instance: kind.generated}
				})
				AfterEach(func() { settle(s) })
				// settleID gives the version written at writableInstance its id
				// and switches the bucket's versioning to the kind's.
				settleID := func(v keptVersion, aliased bool) keptVersion {
					rec.Info.Flags = rec.Info.Flags&^suspended | kind.flags
					if !aliased {
						return v.ordinary()
					}
					aliasVersions(c)
					return v
				}
				// seedCurrent makes the aliased version k's current one, with
				// tails, and switches the bucket's versioning to the kind's.
				seedCurrent := func(ctx context.Context) keptVersion {
					GinkgoHelper()
					s.SetRandForTest(fixedRand(secondPrefix))
					Expect(put(ctx, meta.ObjKey{Name: "k", Instance: writableInstance}, bytes.Repeat([]byte("d"), 6<<20), op.PutParams{})).To(Succeed())
					v := keep(ctx, s, rec)
					Expect(len(v.oids)).To(BeNumerically(">", 1), "it has tails")
					aliasVersions(c)
					s.SetRandForTest(fixedRand(putPrefix))
					rec.Info.Flags = rec.Info.Flags&^suspended | kind.flags
					return v
				}
				// seedNoncurrent makes it a noncurrent version completed from
				// another upload, below a null version.
				seedNoncurrent := func(ctx context.Context) keptVersion {
					GinkgoHelper()
					s.SetRandForTest(fixedRand(secondPrefix))
					other, parts := upload(ctx, 'o')
					completeAliased(ctx, other, parts, true)
					v := keep(ctx, s, rec)
					Expect(put(ctx, plainKey, []byte("null"), op.PutParams{})).To(Succeed())
					aliasVersions(c)
					s.SetRandForTest(fixedRand(putPrefix))
					rec.Info.Flags = rec.Info.Flags&^suspended | kind.flags
					return v
				}

				DescribeTable("aborts another upload of the key",
					func(ctx SpecContext, current bool) {
						up, _ := upload(ctx, 'a')
						seed := seedNoncurrent
						if current {
							seed = seedCurrent
						}
						v := seed(ctx)
						Expect(s.Abort(ctx, up)).To(Succeed())
						settle(s)
						Expect(metaObject(up)).To(BeNil(), "the upload is gone")
						Expect(chainOIDs(allGCEntries(c))).NotTo(BeEmpty(), "its part is queued")
						v.expectWhole(c)
						Expect(listed(ctx)).To(ContainElement(aliasedKey.Instance))
					},
					Entry("the version current", true),
					Entry("the version noncurrent, completed from an upload of its own", false),
				)

				DescribeTable("completes another upload of the key",
					func(ctx SpecContext, current bool) {
						up, parts := upload(ctx, 'a')
						seed := seedNoncurrent
						if current {
							seed = seedCurrent
						}
						v := seed(ctx)
						up.Key = dst
						res, err := s.Complete(ctx, up, parts)
						Expect(err).NotTo(HaveOccurred())
						settle(s)
						Expect(res.Version).To(Equal(kind.generated))
						Expect(metaObject(up)).To(BeNil(), "the upload is gone")
						st, err := s.StatObject(ctx, rec, plainKey)
						Expect(err).NotTo(HaveOccurred())
						Expect(st.Exists).To(BeTrue(), "the completed object is the key's current version")
						Expect(st.ETag).To(Equal(res.ETag))
						v.expectWhole(c)
						Expect(listed(ctx)).To(ContainElement(aliasedKey.Instance))
					},
					Entry("the version current", true),
					Entry("the version noncurrent, completed from an upload of its own", false),
				)

				DescribeTable("keeps the parts of an upload the version was completed from",
					func(ctx SpecContext, current, aliased bool) {
						up, parts := upload(ctx, 'a')
						completeAliased(ctx, up, parts, false)
						v := keep(ctx, s, rec)
						if !current {
							Expect(put(ctx, plainKey, []byte("null"), op.PutParams{})).To(Succeed())
						}
						v = settleID(v, aliased)

						Expect(s.Abort(ctx, up)).To(MatchError(op.ErrNoSuchUpload), "the version's parts are not the abort's to retire")
						settle(s)
						Expect(allGCEntries(c)).To(BeEmpty())
						v.expectWhole(c)

						up.Key = dst
						res, err := s.Complete(ctx, up, parts)
						Expect(err).NotTo(HaveOccurred(), "a retry finishes the completion that wrote the version")
						settle(s)
						Expect(res.Version).To(Equal(v.instance), "answering for that version, and writing no other")
						Expect(listed(ctx)).NotTo(ContainElement("generated"))
						Expect(metaObject(up)).To(BeNil())
						Expect(allGCEntries(c)).To(BeEmpty())
						v.expectWhole(c)
					},
					Entry("the version current", true, true),
					Entry("the version noncurrent", false, true),
					Entry("a version whose id holds no underscore, current", true, false),
					Entry("a version whose id holds no underscore, noncurrent", false, false),
				)

				// A completion naming a versionId again rewrites that version in
				// place, and one that stops between its head write and its link
				// leaves the list entry the first write's, with that write's ETag
				// and mtime
				// (https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/driver/rados/rgw_rados.cc#L3352-L3375 at v19.2.7,
				// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/driver/rados/rgw_rados.cc#L3473-L3496 at v20.2.4).
				DescribeTable("keeps the parts of a version rewritten in place whose completion stopped before its link",
					func(ctx SpecContext, aliased, indexed bool) {
						Expect(put(ctx, meta.ObjKey{Name: "k", Instance: writableInstance}, []byte("first"), op.PutParams{})).To(Succeed())
						Expect(put(ctx, plainKey, []byte("null"), op.PutParams{})).To(Succeed())
						mtime = mtime.Add(time.Hour)
						up, parts := upload(ctx, 'a')
						shard := c.Object(rookIndexPool, "", indexShardOID(rec, "k"))
						index, olh := maps.Clone(shard.Omap), *c.Object(testDataPool, "", olhHeadOID(plainKey))
						olh.Xattrs = maps.Clone(olh.Xattrs)
						completeAliased(ctx, up, parts, false)
						instKey := rgwcls.InstanceIndexKey(rgwcls.ObjKey{Name: "k", Instance: writableInstance}, false)
						if indexed {
							index[instKey] = c.Object(rookIndexPool, "", indexShardOID(rec, "k")).Omap[instKey]
						}
						c.Object(rookIndexPool, "", indexShardOID(rec, "k")).Omap = index
						c.Object(testDataPool, "", olhHeadOID(plainKey)).Xattrs = olh.Xattrs
						v := settleID(keep(ctx, s, rec), aliased)
						res, err := s.ListObjects(ctx, rec, op.ListObjectsParams{ListVersions: true, MaxKeys: 100})
						Expect(err).NotTo(HaveOccurred())
						Expect(res.Entries).To(HaveLen(2))
						Expect(res.Entries[1].Key.Instance).To(Equal(v.instance))
						Expect(res.Entries[1].ETag).To(Equal(md5hex("first")), "the list entry is the first write's")

						Expect(s.Abort(ctx, up)).To(MatchError(op.ErrNoSuchUpload), "the version's head names the parts")
						settle(s)
						Expect(allGCEntries(c)).To(BeEmpty())
						v.expectWhole(c)

						up.Key = dst
						done, err := s.Complete(ctx, up, parts)
						Expect(err).NotTo(HaveOccurred())
						settle(s)
						Expect(done.Version).To(Equal(v.instance), "a retry writes no second version over the parts")
						Expect(allGCEntries(c)).To(BeEmpty())
						v.expectWhole(c)
					},
					Entry("an id holding an underscore, before its index completion", true, false),
					Entry("an id holding an underscore, after it", true, true),
					Entry("an ordinary id, before its index completion", false, false),
					Entry("an ordinary id, after it", false, true),
				)

				DescribeTable("keeps the parts of a version its completion never linked, which no listing shows",
					func(ctx SpecContext, aliased bool) {
						up, parts := upload(ctx, 'a')
						index := maps.Clone(c.Object(rookIndexPool, "", indexShardOID(rec, "k")).Omap)
						completeAliased(ctx, up, parts, false)
						v := keep(ctx, s, rec)
						shard := c.Object(rookIndexPool, "", indexShardOID(rec, "k"))
						instKey := rgwcls.InstanceIndexKey(rgwcls.ObjKey{Name: "k", Instance: writableInstance}, false)
						d := denc.NewDecoder(shard.Omap[instKey])
						en := rgwcls.DecodeDirEntry(d)
						Expect(d.Err()).NotTo(HaveOccurred())
						en.VersionedEpoch, en.Flags = 0, rgwcls.FlagVer
						index[instKey] = encode(en)
						shard.Omap = index
						c.Remove(testDataPool, "", olhHeadOID(plainKey))
						v = settleID(v, aliased)
						Expect(listed(ctx)).To(BeEmpty())

						Expect(s.Abort(ctx, up)).To(MatchError(op.ErrNoSuchUpload))
						settle(s)
						Expect(allGCEntries(c)).To(BeEmpty())
						v.expectWhole(c)

						up.Key = dst
						res, err := s.Complete(ctx, up, parts)
						Expect(err).NotTo(HaveOccurred())
						settle(s)
						Expect(res.Version).To(Equal(v.instance))
						Expect(listed(ctx)).To(Equal([]string{v.instance}), "the retry lists it")
						Expect(allGCEntries(c)).To(BeEmpty())
						v.expectWhole(c)
					},
					Entry("an id holding an underscore", true),
					Entry("an ordinary id", false),
				)

				DescribeTable("queues nothing when a version's head cannot be judged",
					func(ctx SpecContext, fault func(oid string)) {
						up, parts := upload(ctx, 'a')
						completeAliased(ctx, up, parts, false)
						v := keep(ctx, s, rec)
						Expect(put(ctx, plainKey, []byte("null"), op.PutParams{})).To(Succeed())
						v = settleID(v, false)
						oid := instanceHeadOID(meta.ObjKey{Name: "k", Instance: writableInstance})
						fault(oid)
						err := s.Abort(ctx, up)
						Expect(err).To(HaveOccurred())
						Expect(err).NotTo(MatchError(op.ErrNoSuchUpload))
						settle(s)
						Expect(metaObject(up)).NotTo(BeNil(), "the upload stays")
						Expect(allGCEntries(c)).To(BeEmpty())
						v.expectWhole(c)
					},
					Entry("its read fails", func(oid string) { c.FailNextRead(testDataPool, "", oid, syscall.EIO) }),
					Entry("its manifest does not decode", func(oid string) { c.Object(testDataPool, "", oid).Xattrs[meta.AttrManifest] = []byte{1} }),
				)

				It("reads no version for an upload no completion locked, and each version's head once for one that was", func(ctx SpecContext) {
					var heads []string
					for _, id := range []string{"v1", "v2", "v3", "v4"} {
						Expect(put(ctx, meta.ObjKey{Name: "k", Instance: id}, []byte(id), op.PutParams{})).To(Succeed())
						heads = append(heads, instanceHeadOID(meta.ObjKey{Name: "k", Instance: id}))
					}
					rec.Info.Flags = rec.Info.Flags&^suspended | kind.flags
					fresh, _ := upload(ctx, 'a')
					c.ResetCounters()
					Expect(s.Abort(ctx, fresh)).To(Succeed())
					settle(s)
					for _, oid := range append(heads, olhHeadOID(plainKey)) {
						Expect(c.Reads(testDataPool, "", oid)).To(BeZero(), oid)
					}
					Expect(chainOIDs(allGCEntries(c))).To(ContainElement(partHeadOID("k."+fresh.ID, 1)))

					s.SetRandForTest(fixedRand(secondPrefix))
					tried, _ := upload(ctx, 'b')
					lockedOnce(c, metaOID(rec, "k", tried.ID))
					c.ResetCounters()
					Expect(s.Abort(ctx, tried)).To(Succeed())
					settle(s)
					for i, oid := range heads {
						want := 1
						if i == len(heads)-1 {
							want = 2 // the current version, followed to as well
						}
						Expect(c.Reads(testDataPool, "", oid)).To(Equal(want), oid)
					}
					Expect(chainOIDs(allGCEntries(c))).To(ContainElement(partHeadOID("k."+tried.ID, 1)))
				})

				It("reads the versions when a completion comes and goes just before the abort's lock", func(ctx SpecContext) {
					up, parts := upload(ctx, 'a')
					completeAliased(ctx, up, parts, false)
					v := settleID(keep(ctx, s, rec), false)
					oid := metaOID(rec, "k", up.ID)
					releaseLock(c, oid)
					c.BeforeWrite(extraPoolName, "", oid, func(*fakerados.Object) {
						c.BeforeWrite(extraPoolName, "", oid, nil)
						lockedOnce(c, oid)
					})
					Expect(s.Abort(ctx, up)).To(MatchError(op.ErrNoSuchUpload))
					settle(s)
					Expect(allGCEntries(c)).To(BeEmpty())
					v.expectWhole(c)
				})

				DescribeTable("checks a CompleteMultipartUpload's conditions on the version current",
					func(ctx SpecContext, ifMatch, ifNoneMatch string, want error) {
						up, parts := upload(ctx, 'a')
						v := seedCurrent(ctx)
						up.Key, up.IfMatch, up.IfNoneMatch = dst, ifMatch, ifNoneMatch
						_, err := s.Complete(ctx, up, parts)
						settle(s)
						v.expectWhole(c)
						if want != nil {
							Expect(err).To(MatchError(want))
							Expect(metaObject(up)).NotTo(BeNil(), "the upload stays")
							return
						}
						Expect(err).NotTo(HaveOccurred())
					},
					Entry("If-Match: *", "*", "", nil),
					Entry("If-Match with another ETag", md5hex("other"), "", op.ErrPreconditionFailed),
					Entry("If-None-Match: *", "", "*", op.ErrPreconditionFailed),
					Entry("If-None-Match with another ETag", "", md5hex("other"), nil),
				)

				It("takes a version its index entry marks a delete marker for none", func(ctx SpecContext) {
					seedCurrent(ctx)
					shard := c.Object(rookIndexPool, "", indexShardOID(rec, "k"))
					instKey := rgwcls.InstanceIndexKey(rgwcls.ObjKey{Name: "k", Instance: aliasedKey.Instance}, false)
					d := denc.NewDecoder(shard.Omap[instKey])
					en := rgwcls.DecodeDirEntry(d)
					Expect(d.Err()).NotTo(HaveOccurred())
					en.Flags |= rgwcls.FlagDeleteMarker
					shard.Omap[instKey] = encode(en)
					Expect(put(ctx, dst, []byte("new"), op.PutParams{IfMatch: "*"})).To(MatchError(op.ErrNoSuchKey))
				})

				It("answers a completion sent again once its upload is gone", func(ctx SpecContext) {
					up, parts := upload(ctx, 'a')
					completeAliased(ctx, up, parts, true)
					v := keep(ctx, s, rec)
					aliasVersions(c)
					rec.Info.Flags = rec.Info.Flags&^suspended | kind.flags
					want, err := op.CompleteETag(parts)
					Expect(err).NotTo(HaveOccurred())

					res, err := s.Complete(ctx, up, parts)
					Expect(err).NotTo(HaveOccurred())
					Expect(res.ETag).To(Equal(want))

					By("one whose parts were all uploaded again, so that the head names no prefix of the upload's id")
					again := *up
					again.ID = "2~another"
					c.Object(testDataPool, "", instanceHeadOID(aliasedKey)).Xattrs[meta.AttrETag] = []byte("another key's")
					res, err = s.Complete(ctx, &again, parts)
					Expect(err).NotTo(HaveOccurred(), "judged by the ETag of the version's index entry, not of the head")
					Expect(res.ETag).To(Equal(want))
					_, err = s.Complete(ctx, &again, []op.CompletePart{{Number: 1, ETag: `"` + md5hex("other") + `"`}})
					Expect(err).To(MatchError(op.ErrCompletionInProgress))
					v.expectWhole(c)
				})

				DescribeTable("checks a PutObject's conditions on the version current, from its index entry",
					func(ctx SpecContext, p op.PutParams, want error) {
						v := seedCurrent(ctx)
						c.ResetCounters()
						err := put(ctx, dst, []byte("new"), p)
						Expect(c.Reads(testDataPool, "", instanceHeadOID(aliasedKey))).To(BeZero(), "the head its name spells is not read")
						v.expectWhole(c)
						if want != nil {
							Expect(err).To(MatchError(want))
							Expect(listed(ctx)).To(Equal([]string{aliasedKey.Instance}), "nothing is written")
							return
						}
						Expect(err).NotTo(HaveOccurred())
						Expect(listed(ctx)).To(ConsistOf(kind.generated, aliasedKey.Instance))
					},
					Entry("If-Match: *", op.PutParams{IfMatch: "*"}, nil),
					Entry("If-Match with its ETag", op.PutParams{IfMatch: md5hex(strings.Repeat("d", 6<<20))}, nil),
					Entry("If-Match with another", op.PutParams{IfMatch: md5hex("other")}, op.ErrPreconditionFailed),
					Entry("If-None-Match: *", op.PutParams{IfNoneMatch: "*"}, op.ErrPreconditionFailed),
					Entry("If-None-Match with its ETag", op.PutParams{IfNoneMatch: md5hex(strings.Repeat("d", 6<<20))}, op.ErrPreconditionFailed),
					Entry("If-None-Match with another", op.PutParams{IfNoneMatch: md5hex("other")}, nil),
				)

				if kind.flags == 0 {
					return
				}
				DescribeTable("checks a delete marker's conditions on the version current, from its index entry",
					func(ctx SpecContext, p op.DeleteParams, want error) {
						v := seedCurrent(ctx)
						c.ResetCounters()
						res, err := s.DeleteObject(ctx, rec, plainKey, p)
						settle(s)
						Expect(c.Reads(testDataPool, "", instanceHeadOID(aliasedKey))).To(BeZero(), "the head its name spells is not read")
						v.expectWhole(c)
						if want != nil {
							Expect(err).To(MatchError(want))
							Expect(listed(ctx)).To(Equal([]string{aliasedKey.Instance}))
							return
						}
						Expect(err).NotTo(HaveOccurred())
						Expect(res.DeleteMarker).To(BeTrue())
						Expect(listed(ctx)).To(HaveLen(2))
					},
					Entry("none", op.DeleteParams{}, nil),
					Entry("If-Match: *", op.DeleteParams{IfMatch: "*"}, nil),
					Entry("If-Match with its ETag", op.DeleteParams{IfMatch: md5hex(strings.Repeat("d", 6<<20))}, nil),
					Entry("If-Match with another", op.DeleteParams{IfMatch: md5hex("other")}, op.ErrPreconditionFailed),
					Entry("x-amz-if-match-size with its size", op.DeleteParams{IfMatchSize: new(uint64(6 << 20))}, nil),
					Entry("x-amz-if-match-size with another", op.DeleteParams{IfMatchSize: new(uint64(7))}, op.ErrPreconditionFailed),
					Entry("x-amz-if-match-last-modified-time with its time",
						op.DeleteParams{IfMatchLastModified: time.Date(2026, 12, 21, 12, 0, 0, 0, time.UTC)}, nil),
				)

				It("lists again another version while the log holds its removal, and a replay of that keeps its head", func(ctx SpecContext) {
					// A radosgw's delete of the aliased version logs its removal,
					// which a replay by rgw-go meets before that delete's own.
					rec.Info.Flags = uint32(meta.BucketVersioned)
					body := bytes.Repeat([]byte("d"), 6<<20)
					Expect(put(ctx, meta.ObjKey{Name: "k", Instance: "v1"}, []byte("v1"), op.PutParams{})).To(Succeed())
					s.SetRandForTest(fixedRand(secondPrefix))
					Expect(put(ctx, meta.ObjKey{Name: "k", Instance: writableInstance}, body, op.PutParams{})).To(Succeed())
					v := keep(ctx, s, rec)
					Expect(s.DeleteObject(ctx, rec, meta.ObjKey{Name: "k", Instance: writableInstance}, op.DeleteParams{SkipOLHUpdate: true})).Error().To(Succeed())
					settle(s)
					aliasVersions(c)

					v1 := meta.ObjKey{Name: "k", Instance: "v1"}
					olh, err := s.ReadOLHHeadForTest(ctx, rec, plainKey)
					Expect(err).NotTo(HaveOccurred())
					Expect(s.RelistHeldForTest(ctx, rec, v1)).To(Succeed(), "its removal logged fails no relist of another version")

					Expect(s.UpdateOLHForTest(ctx, rec, olh)).To(Succeed())
					settle(s)
					e, ok := c.OLHEntry(rookIndexPool, "", indexShardOID(rec, "k"), "k")
					Expect(ok).To(BeTrue())
					Expect(e.PendingLog).To(BeEmpty(), "the replay passes the removal over and trims it")
					v.expectWhole(c)
				})
			})
		}
	}
})
