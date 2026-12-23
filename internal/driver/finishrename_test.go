package driver_test

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"net/http"
	"net/http/httptest"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jhoblitt/rgw-go/internal/acl"
	"github.com/jhoblitt/rgw-go/internal/admin"
	"github.com/jhoblitt/rgw-go/internal/cls/version"
	"github.com/jhoblitt/rgw-go/internal/denc"
	"github.com/jhoblitt/rgw-go/internal/driver"
	"github.com/jhoblitt/rgw-go/internal/meta"
	"github.com/jhoblitt/rgw-go/internal/op"
	"github.com/jhoblitt/rgw-go/internal/testutil/fakerados"
)

func aclNamed(owner meta.Owner, name string) []byte { return encode(acl.DefaultPolicy(owner, name)) }

// bobsACL is an ACL bob sets on the bucket once it is his, told from the
// default a rename writes by its display name.
var bobsACL = aclNamed(bobOwner, "Bob, who set this ACL")

// via changes the bucket through the name, as a client's configuration request
// does: the whole instance written under the version read.
func (f *removalFixture) via(ctx context.Context, name string, change func(rec *op.BucketRecord)) {
	GinkgoHelper()
	rec, err := f.other.GetBucketUncached(ctx, "", name)
	Expect(err).NotTo(HaveOccurred())
	change(rec)
	Expect(f.other.PutBucketInfo(ctx, rec)).To(Succeed(), "the write through %s", name)
}

func versioned(rec *op.BucketRecord) { rec.Info.Flags |= meta.BucketVersioned }

func withPolicy(rec *op.BucketRecord) { rec.Attrs[op.AttrIAMPolicy] = []byte(`{"open":1}`) }

func withACL(rec *op.BucketRecord) { rec.Attrs[meta.AttrACL] = bobsACL }

// resharding is a reshard under way: its target set, its index not built.
func resharding(rec *op.BucketRecord) {
	target := rec.Info.Layout.Current
	target.Gen++
	rec.Info.Layout.Resharding, rec.Info.Layout.Target = meta.ReshardInProgress, &target
}

// stopped runs change as a process that stops after n RADOS writes, and
// reports whether change wanted more of them.
func (f *removalFixture) stopped(n int, change func()) bool {
	f.ops.writesLeft.Store(int64(n))
	f.ops.stops.Store(true)
	change()
	f.ops.stops.Store(false)
	return f.ops.writesLeft.Load() < 0
}

// refusedLink is bob's link of b to c answering ConcurrentModification with
// nothing written, and what the administrator is told.
func (f *removalFixture) refusedLink(ctx context.Context) string {
	GinkgoHelper()
	logged := len(f.logs.String())
	var err error
	Expect(f.stopped(0, func() { err = f.link(ctx, "bob", "b", "c") })).To(BeFalse(), "it wrote something: %v", err)
	return f.told(ctx, err, logged)
}

// told is the message err answers the administrator with, which one warning
// logged past the first logged bytes gives as its reason.
func (f *removalFixture) told(ctx context.Context, err error, logged int) string {
	GinkgoHelper()
	Expect(err).To(MatchError(op.ErrConcurrentModification))
	w := httptest.NewRecorder()
	admin.WriteError(ctx, w, &op.Request{Env: f.other.Env()}, admin.Request{Format: admin.FormatJSON}, err)
	Expect(w.Code).To(Equal(http.StatusConflict))
	var doc struct{ Code, Message string }
	Expect(json.Unmarshal(w.Body.Bytes(), &doc)).To(Succeed())
	Expect(doc.Code).To(Equal("ConcurrentModification"))
	Expect(doc.Message).NotTo(BeEmpty())
	log := f.logs.String()[logged:]
	Expect(strings.Count(log, "refused a link that would finish")).To(Equal(1), log)
	Expect(log).To(ContainSubstring(doc.Message))
	return doc.Message
}

// finished checks that the rename to c is done, with the n objects of the
// bucket listed, and is c's record.
func (f *removalFixture) finished(ctx context.Context, old *op.BucketRecord, n int) *op.BucketRecord {
	GinkgoHelper()
	f.whole(ctx, renamedTo, bobOwner, n)
	Expect(f.c.Object(rookMetaPool, rookRoot, "b")).To(BeNil(), "the old entry point")
	Expect(f.c.Object(rookMetaPool, rookRoot, old.Info.Bucket.InstanceOID())).To(BeNil(), "the old instance")
	Expect(f.lists()).To(BeEmpty(), "the lists that name b")
	pool, oid := driver.OwnerBucketsObj(f.s, bobOwner)
	Expect(f.c.Object(pool.Name, pool.NS, oid).Omap).To(HaveKey("c"))
	rec, err := f.other.GetBucketUncached(ctx, "", "c")
	Expect(err).NotTo(HaveOccurred())
	Expect(rec.EntryPoint.Owner).To(Equal(bobOwner))
	Expect(rec.EntryPoint.Linked).To(BeTrue())
	Expect(rec.Attrs).NotTo(HaveKey(op.RenameIntentAttr))
	return rec
}

// unfinished is a state radosgw's rename, stopped after some of its writes, and
// the clients of both names left the bucket in.
type unfinished struct {
	stop   int // radosgw's writes
	to     meta.Owner
	change func(ctx context.Context, f *removalFixture)
	// kept checks what bob's link leaves.
	kept func(rec *op.BucketRecord)
}

func (u *unfinished) stage(ctx context.Context, rel denc.Release) (*removalFixture, *op.BucketRecord) {
	GinkgoHelper()
	return u.stageOf(ctx, rel, 3)
}

// stageOf is stage of a bucket of n objects.
func (u *unfinished) stageOf(ctx context.Context, rel denc.Release, n int) (*removalFixture, *op.BucketRecord) {
	GinkgoHelper()
	f := newRemovalFixture(ctx, rel)
	rec := f.create(ctx, 0)
	if n > 0 {
		f.fill(ctx, n)
	}
	owner := u.to
	if owner.User == nil {
		owner = bobOwner
	}
	stopAfter(f.radosgwRename(ctx, rec, renamedTo, owner), u.stop)
	if u.change != nil {
		u.change(ctx, f)
	}
	return f, rec
}

func hasACL(want []byte) func(rec *op.BucketRecord) {
	return func(rec *op.BucketRecord) {
		GinkgoHelper()
		Expect(rec.Attrs[meta.AttrACL]).To(Equal(want), "the ACL")
	}
}

// bobsDefaultACL is the ACL rgw-go's link gives bob.
var bobsDefaultACL = aclNamed(bobOwner, "bob")

// atGeneration checks that the bucket has the index of the generation gen.
func atGeneration(gen uint64) func(rec *op.BucketRecord) {
	return func(rec *op.BucketRecord) {
		GinkgoHelper()
		Expect(rec.Info.Layout.Current.Gen).To(Equal(gen), "the index generation")
	}
}

// keepingLogs reshards by the name as a zone that logs its data for others does,
// which leaves the older index's shards; trim removes them.
func (f *removalFixture) keepingLogs(ctx context.Context, name string) (trim func()) {
	GinkgoHelper()
	old, err := f.other.GetBucketUncached(ctx, "", name)
	Expect(err).NotTo(HaveOccurred())
	f.reshard(ctx, meta.BucketID{Name: name})
	var oids []string
	for shard := range old.Info.Layout.Current.Layout.Normal.NumShards {
		oids = append(oids, old.Info.IndexShardOID(old.Info.Layout.Current, shard))
		f.c.Put(rookIndexPool, "", oids[shard], nil)
	}
	return func() {
		for _, oid := range oids {
			f.c.Remove(rookIndexPool, "", oid)
		}
	}
}

// unlinkNew is the unlink of c from bob, by an administrator or a client.
func (f *removalFixture) unlinkNew(ctx context.Context) error {
	c, err := f.other.GetBucketUncached(ctx, "", "c")
	if err != nil {
		return err
	}
	return f.other.UnlinkBucketOwner(ctx, c, bobOwner)
}

// radosgwRetry is radosgw's rename of b to c run again for owner, whose the
// entry point of c is: its exclusive write of the new instance finds the one
// there and leaves it.
func (f *removalFixture) radosgwRetry(ctx context.Context, owner meta.Owner) {
	GinkgoHelper()
	b, err := f.other.GetBucketUncached(ctx, "", "b")
	Expect(err).NotTo(HaveOccurred())
	writes := f.radosgwRename(ctx, b, renamedTo, owner)
	for i, w := range writes {
		if n := i + 1; n != newInstanceWritten && n != newNameWritten {
			w()
		}
	}
	driver.DropCachedInstance(f.other, b.Info.Bucket)
}

// radosgwLinkNew is radosgw's link of c to owner, which heeds no record of
// rgw-go's.
func (f *removalFixture) radosgwLinkNew(ctx context.Context, owner meta.Owner) {
	GinkgoHelper()
	pool, oid := driver.OwnerBucketsObj(f.s, bobOwner)
	delete(f.c.Object(pool.Name, pool.NS, oid).Omap, "c")
	f.via(ctx, "c", func(rec *op.BucketRecord) {
		rec.Info.Owner, rec.Attrs[meta.AttrACL] = owner, attrsWithACL(owner)[meta.AttrACL]
	})
	c, err := f.other.GetBucketUncached(ctx, "", "c")
	Expect(err).NotTo(HaveOccurred())
	Expect(f.other.LinkBucketForTest(ctx, owner, c.Info.Bucket)).To(Succeed())
	f.giveName(ctx, owner)
}

// unlinked is radosgw's unlink of c from bob, which heeds no record of rgw-go's.
func (f *removalFixture) unlinked(ctx context.Context) {
	GinkgoHelper()
	pool, oid := driver.OwnerBucketsObj(f.s, bobOwner)
	delete(f.c.Object(pool.Name, pool.NS, oid).Omap, "c")
	ep, _, v, err := driver.ReadEntryPoint(f.other, ctx, "", "c")
	Expect(err).NotTo(HaveOccurred())
	ep.Linked = false
	_, err = driver.WriteEntryPoint(f.other, ctx, ep, false, v, meta.ObjVersion{})
	Expect(err).NotTo(HaveOccurred())
}

// finishable are the states bob's link finishes, and what it keeps.
var finishable = map[string]unfinished{
	"nothing changed": {stop: newNameWritten, kept: hasACL(attrsWithACL(bobOwner)[meta.AttrACL])},
	"the ACL changed through the new name": {
		stop:   newNameWritten,
		change: func(ctx context.Context, f *removalFixture) { f.via(ctx, "c", withACL) },
		kept:   hasACL(bobsACL),
	},
	"the ACL changed through the old name": {
		stop: newNameWritten,
		change: func(ctx context.Context, f *removalFixture) {
			f.via(ctx, "b", func(rec *op.BucketRecord) { rec.Attrs[meta.AttrACL] = aclNamed(aliceOwner, "Alice, again") })
		},
		kept: hasACL(attrsWithACL(bobOwner)[meta.AttrACL]),
	},
	"the same policy set through both names": {
		stop: newNameWritten,
		change: func(ctx context.Context, f *removalFixture) {
			f.via(ctx, "c", func(rec *op.BucketRecord) { withPolicy(rec); withACL(rec) })
			f.via(ctx, "b", withPolicy)
		},
		kept: func(rec *op.BucketRecord) {
			GinkgoHelper()
			Expect(rec.Attrs).To(HaveKey(op.AttrIAMPolicy))
			hasACL(bobsACL)(rec)
		},
	},
	"a reshard through the new name": {
		stop: newNameWritten,
		change: func(ctx context.Context, f *removalFixture) {
			f.via(ctx, "c", withACL)
			f.reshard(ctx, renamedTo)
		},
		kept: func(rec *op.BucketRecord) {
			GinkgoHelper()
			Expect(rec.Info.Layout.Current.Gen).To(BeEquivalentTo(1))
			hasACL(bobsACL)(rec)
		},
	},
	"two reshards through the new name, and versioning through both": {
		stop: newNameWritten,
		change: func(ctx context.Context, f *removalFixture) {
			f.reshard(ctx, renamedTo)
			f.reshard(ctx, renamedTo)
			f.via(ctx, "c", versioned)
			f.via(ctx, "b", versioned)
		},
		kept: func(rec *op.BucketRecord) {
			GinkgoHelper()
			Expect(rec.Info.Layout.Current.Gen).To(BeEquivalentTo(2))
			Expect(rec.Info.VersioningEnabled()).To(BeTrue())
		},
	},
	"a reshard begun through the new name": {
		stop:   newNameWritten,
		change: func(ctx context.Context, f *removalFixture) { f.via(ctx, "c", resharding) },
		kept: func(rec *op.BucketRecord) {
			GinkgoHelper()
			Expect(rec.Info.Layout.Target).NotTo(BeNil())
		},
	},
	"a reshard through the old name": {
		stop: newNameWritten,
		change: func(ctx context.Context, f *removalFixture) {
			f.via(ctx, "c", withACL)
			f.reshard(ctx, meta.BucketID{Name: "b"})
		},
		kept: func(rec *op.BucketRecord) {
			GinkgoHelper()
			Expect(rec.Info.Layout.Current.Gen).To(BeEquivalentTo(1))
			hasACL(bobsACL)(rec)
		},
	},
	"another user's rename, nothing changed": {
		stop: newNameWritten, to: carolOwner,
		change: func(ctx context.Context, f *removalFixture) {
			f.via(ctx, "c", func(rec *op.BucketRecord) { rec.Attrs[meta.AttrACL] = aclNamed(carolOwner, "Carol, who set this ACL") })
		},
		kept: hasACL(bobsDefaultACL),
	},
	"a chown of the new name that stopped before its entry point": {
		stop:   newNameWritten,
		change: func(ctx context.Context, f *removalFixture) { f.giveName(ctx, carolOwner) },
		kept:   hasACL(bobsDefaultACL),
	},
	"radosgw's chown of the new name that stopped before its instance": {
		stop: newNameWritten, to: carolOwner,
		change: func(ctx context.Context, f *removalFixture) { f.giveName(ctx, bobOwner) },
		kept:   hasACL(bobsDefaultACL),
	},
	"the old owner's list named it again": {
		stop: newNameWritten,
		change: func(ctx context.Context, f *removalFixture) {
			b, err := f.other.GetBucketUncached(ctx, "", "b")
			Expect(err).NotTo(HaveOccurred())
			Expect(f.other.LinkBucketForTest(ctx, aliceOwner, b.Info.Bucket)).To(Succeed())
		},
		kept: hasACL(attrsWithACL(bobOwner)[meta.AttrACL]),
	},
	"the new owner's list losing the new name": {
		stop: newNameWritten,
		change: func(_ context.Context, f *removalFixture) {
			pool, oid := driver.OwnerBucketsObj(f.s, bobOwner)
			delete(f.c.Object(pool.Name, pool.NS, oid).Omap, "c")
		},
		kept: hasACL(attrsWithACL(bobOwner)[meta.AttrACL]),
	},
	"the new name unlinked from its owner": {
		stop: newNameWritten,
		change: func(ctx context.Context, f *removalFixture) {
			c, err := f.other.GetBucketUncached(ctx, "", "c")
			Expect(err).NotTo(HaveOccurred())
			Expect(f.other.UnlinkBucketOwner(ctx, c, bobOwner)).To(Succeed())
		},
		kept: hasACL(bobsDefaultACL),
	},
	"no new entry point, and versioning through the old name": {
		stop:   newNameWritten - 1,
		change: func(ctx context.Context, f *removalFixture) { f.via(ctx, "b", versioned) },
		kept: func(rec *op.BucketRecord) {
			GinkgoHelper()
			Expect(rec.Info.VersioningEnabled()).To(BeTrue())
			hasACL(bobsDefaultACL)(rec)
		},
	},
	"no new entry point, and a reshard through the old name": {
		stop:   newInstanceWritten,
		change: func(ctx context.Context, f *removalFixture) { f.reshard(ctx, meta.BucketID{Name: "b"}) },
		kept: func(rec *op.BucketRecord) {
			GinkgoHelper()
			Expect(rec.Info.Layout.Current.Gen).To(BeEquivalentTo(1))
		},
	},
	"no new instance": {stop: newInstanceWritten - 1, kept: hasACL(bobsDefaultACL)},
}

// refusable are the states bob's link refuses.
var refusable = map[string]unfinished{
	"versioning changed through the new name": {stop: newNameWritten, change: func(ctx context.Context, f *removalFixture) { f.via(ctx, "c", versioned) }},
	"a policy set through the new name":       {stop: newNameWritten, change: func(ctx context.Context, f *removalFixture) { f.via(ctx, "c", withPolicy) }},
	"versioning changed through the old name": {stop: newNameWritten, change: func(ctx context.Context, f *removalFixture) { f.via(ctx, "b", versioned) }},
	"a reshard and a policy through the new name": {stop: newNameWritten, change: func(ctx context.Context, f *removalFixture) {
		f.reshard(ctx, renamedTo)
		f.via(ctx, "c", withPolicy)
	}},
	"a reshard through the new name, a policy through the old": {stop: newNameWritten, change: func(ctx context.Context, f *removalFixture) {
		f.reshard(ctx, renamedTo)
		f.via(ctx, "b", withPolicy)
	}},
	"a reshard through the new name that left a shard of the old index": {stop: newNameWritten, change: func(ctx context.Context, f *removalFixture) {
		old, err := f.other.GetBucketUncached(ctx, "", "b")
		Expect(err).NotTo(HaveOccurred())
		f.reshard(ctx, renamedTo)
		f.c.Put(rookIndexPool, "", old.Info.IndexShardOID(old.Info.Layout.Current, 1), nil)
	}},
	"a reshard through the new name whose index lost a shard": {stop: newNameWritten, change: func(ctx context.Context, f *removalFixture) {
		f.reshard(ctx, renamedTo)
		rec, err := f.other.GetBucketUncached(ctx, "", "c")
		Expect(err).NotTo(HaveOccurred())
		f.c.Remove(rookIndexPool, "", rec.Info.IndexShardOID(rec.Info.Layout.Current, 1))
	}},
	"a reshard through the new name, one begun through the old": {stop: newNameWritten, change: func(ctx context.Context, f *removalFixture) {
		f.reshard(ctx, renamedTo)
		f.via(ctx, "b", resharding)
	}},
	"a reshard begun through the old name": {stop: newNameWritten, change: func(ctx context.Context, f *removalFixture) { f.via(ctx, "b", resharding) }},
	"a reshard through the old name, and one begun there": {stop: newNameWritten, change: func(ctx context.Context, f *removalFixture) {
		f.reshard(ctx, meta.BucketID{Name: "b"})
		f.via(ctx, "b", resharding)
	}},
	"a layout of an earlier generation under the new name": {stop: newNameWritten, change: func(ctx context.Context, f *removalFixture) {
		f.reshard(ctx, renamedTo)
		f.via(ctx, "b", func(rec *op.BucketRecord) { rec.Info.Layout.Current.Gen = 7 })
	}},
	"the log generations of one index differing": {stop: newNameWritten, change: func(ctx context.Context, f *removalFixture) {
		f.via(ctx, "c", func(rec *op.BucketRecord) {
			rec.Info.Layout.Logs = append(rec.Info.Layout.Logs, meta.LogLayoutFromIndex(5, rec.Info.Layout.Current))
		})
	}},
	"another user's rename, and a reshard through the new name": {stop: newNameWritten, to: carolOwner, change: func(ctx context.Context, f *removalFixture) {
		f.reshard(ctx, renamedTo)
	}},
	"no new entry point, and the old name's index gone": {stop: newNameWritten - 1, change: func(ctx context.Context, f *removalFixture) {
		f.reshard(ctx, meta.BucketID{Name: "b"})
		rec, err := f.other.GetBucketUncached(ctx, "", "b")
		Expect(err).NotTo(HaveOccurred())
		f.c.Remove(rookIndexPool, "", rec.Info.IndexShardOID(rec.Info.Layout.Current, 0))
	}},
	"a reshard through the new name to another hash": {stop: newNameWritten, change: func(ctx context.Context, f *removalFixture) {
		f.reshard(ctx, renamedTo)
		f.via(ctx, "c", func(rec *op.BucketRecord) { rec.Info.Layout.Current.Layout.Normal.HashType++ })
	}},
	"an old instance without a version": {stop: newNameWritten, change: func(ctx context.Context, f *removalFixture) {
		b, err := f.other.GetBucketUncached(ctx, "", "b")
		Expect(err).NotTo(HaveOccurred())
		f.unversion(b.Info.Bucket)
	}},
	"a new instance without a version": {stop: newNameWritten, change: func(ctx context.Context, f *removalFixture) {
		c, err := f.other.GetBucketUncached(ctx, "", "c")
		Expect(err).NotTo(HaveOccurred())
		f.unversion(c.Info.Bucket)
	}},
	"a removal by the new name under way": {stop: newNameWritten, change: func(ctx context.Context, f *removalFixture) {
		f.claimNew(ctx, time.Now())
	}},
}

// reasons are what the administrator is told of each state in refusable.
var reasons = map[string]string{
	"versioning changed through the new name":                           "b and c hold different settings (versioning): set them alike by both names, then link again",
	"a policy set through the new name":                                 "(iam-policy)",
	"versioning changed through the old name":                           "(versioning)",
	"a reshard and a policy through the new name":                       "(iam-policy)",
	"a reshard through the new name, a policy through the old":          "(iam-policy)",
	"a reshard through the new name that left a shard of the old index": "1 index shards of b's older layout are left",
	"a reshard through the new name whose index lost a shard":           "it cannot be told which index is the bucket's",
	"a reshard through the new name, one begun through the old":         "a reshard is under way by the name b",
	"a reshard begun through the old name":                              "a reshard is under way by the name b",
	"a reshard through the old name, and one begun there":               "a reshard is under way by the name b",
	"a layout of an earlier generation under the new name":              "it cannot be told which index is the bucket's",
	"the log generations of one index differing":                        "it cannot be told which index is the bucket's",
	"another user's rename, and a reshard through the new name":         "rename c to b for alice, which drops the ACL of c, then link again",
	"no new entry point, and the old name's index gone":                 "1 of the 11 index shards of b are missing",
	"a reshard through the new name to another hash":                    "it cannot be told which index is the bucket's",
	"an old instance without a version":                                 "the bucket instance of b has no version",
	"a new instance without a version":                                  "the bucket instance of c has no version",
	"a removal by the new name under way":                               "the bucket is being removed by the name c",
}

// wayOut is a refused state and what an administrator told of it does.
type wayOut struct {
	to     meta.Owner
	change func(ctx context.Context, f *removalFixture)
	told   string
	out    func(ctx context.Context, f *removalFixture)
	kept   func(rec *op.BucketRecord)
}

// thereAndBack is the link the other way round, and then bob's again.
func thereAndBack(ctx context.Context, f *removalFixture) {
	GinkgoHelper()
	Expect(f.link(ctx, "alice", "c", "b")).To(Succeed())
	Expect(f.link(ctx, "bob", "b", "c")).To(Succeed())
}

func linkAgain(ctx context.Context, f *removalFixture) {
	GinkgoHelper()
	Expect(f.link(ctx, "bob", "b", "c")).To(Succeed())
}

func bobsReshard(rec *op.BucketRecord) {
	GinkgoHelper()
	atGeneration(1)(rec)
	hasACL(bobsDefaultACL)(rec)
}

func reshardedByNew(more func(ctx context.Context, f *removalFixture)) func(ctx context.Context, f *removalFixture) {
	return func(ctx context.Context, f *removalFixture) {
		GinkgoHelper()
		f.via(ctx, "c", withACL)
		f.reshard(ctx, renamedTo)
		if more != nil {
			more(ctx, f)
		}
	}
}

const toldOtherWay = "rename c to b for alice, which drops the ACL of c, then link again"

// waysOut are refusals carried on to a finished rename. The settings' are run
// beside them.
var waysOut = map[string]wayOut{
	"a reshard through the new name, unlinked since": {
		change: reshardedByNew(func(ctx context.Context, f *removalFixture) { Expect(f.unlinkNew(ctx)).To(Succeed()) }),
		told:   toldOtherWay, out: thereAndBack, kept: bobsReshard,
	},
	"a reshard through the new name, whose entry point another user then got": {
		change: reshardedByNew(func(ctx context.Context, f *removalFixture) { f.giveName(ctx, carolOwner) }),
		told:   toldOtherWay, out: thereAndBack, kept: bobsReshard,
	},
	"a reshard through the new name, another user's": {
		to: carolOwner, change: reshardedByNew(nil), told: toldOtherWay, out: thereAndBack, kept: bobsReshard,
	},
	"a reshard through the new name, another user's, linked to that user first": {
		to: carolOwner, change: reshardedByNew(nil), told: toldOtherWay,
		out: func(ctx context.Context, f *removalFixture) {
			GinkgoHelper()
			Expect(f.link(ctx, "carol", "b", "c")).To(Succeed())
			Expect(f.link(ctx, "bob", "c", "")).To(Succeed())
		},
		kept: bobsReshard,
	},
	"a reshard through the new name in a zone that keeps its logs, by radosgw's retry": {
		change: func(ctx context.Context, f *removalFixture) {
			f.via(ctx, "c", withACL)
			f.keepingLogs(ctx, "c")
		},
		told: "index shards of b's older layout are left", out: func(ctx context.Context, f *removalFixture) { f.radosgwRetry(ctx, bobOwner) },
		kept: func(rec *op.BucketRecord) {
			GinkgoHelper()
			atGeneration(1)(rec)
			hasACL(bobsACL)(rec)
		},
	},
	"a reshard begun through the old name, once it is canceled": {
		change: func(ctx context.Context, f *removalFixture) { f.via(ctx, "b", resharding) },
		told:   "a reshard is under way by the name b",
		out: func(ctx context.Context, f *removalFixture) {
			GinkgoHelper()
			f.via(ctx, "b", reshardOver)
			linkAgain(ctx, f)
		},
		kept: atGeneration(0),
	},
	"a reshard begun through the old name, once it has ended": {
		change: func(ctx context.Context, f *removalFixture) { f.via(ctx, "b", resharding) },
		told:   "a reshard is under way by the name b",
		out: func(ctx context.Context, f *removalFixture) {
			GinkgoHelper()
			f.via(ctx, "b", reshardOver)
			f.reshard(ctx, meta.BucketID{Name: "b"})
			linkAgain(ctx, f)
		},
		kept: atGeneration(1),
	},
	"an old instance without a version": {
		change: refusable["an old instance without a version"].change, told: "the bucket instance of b has no version",
		out: func(ctx context.Context, f *removalFixture) {
			GinkgoHelper()
			f.via(ctx, "b", func(*op.BucketRecord) {})
			linkAgain(ctx, f)
		},
		kept: atGeneration(0),
	},
	"a new instance without a version": {
		change: refusable["a new instance without a version"].change, told: "the bucket instance of c has no version",
		out: func(ctx context.Context, f *removalFixture) {
			GinkgoHelper()
			f.via(ctx, "c", func(*op.BucketRecord) {})
			linkAgain(ctx, f)
		},
		kept: atGeneration(0),
	},
}

// reshardOver takes the reshard under way off the instance, as its end and its
// cancellation do.
func reshardOver(rec *op.BucketRecord) {
	rec.Info.Layout.Resharding, rec.Info.Layout.Target = meta.ReshardNone, nil
}

var _ = Describe("a link that finishes a rename radosgw left half done", func() {
	for _, rel := range []denc.Release{denc.Squid, denc.Tentacle} {
		Context(fmt.Sprintf("on %v", rel), func() {
			for state, u := range finishable {
				It("keeps the new name's configuration after "+state, func(ctx SpecContext) {
					f, rec := u.stage(ctx, rel)
					Expect(f.link(ctx, "bob", "b", "c")).To(Succeed())
					u.kept(f.finished(ctx, rec, 3))
				})

				It("ends in the same place when it stops after any of its writes and runs again, after "+state, func(ctx SpecContext) {
					for n, more := 0, true; more; n++ {
						f, rec := u.stage(ctx, rel)
						var err error
						more = f.stopped(n, func() { err = f.link(ctx, "bob", "b", "c") })
						by := fmt.Sprintf("after write %d", n)
						if err != nil {
							err = f.link(ctx, "bob", "b", "c")
						}
						if err != nil && f.c.Object(rookMetaPool, rookRoot, rec.Info.Bucket.InstanceOID()) == nil {
							// The old name loads nothing any more: the retry is
							// by the new one.
							err = f.link(ctx, "bob", "c", "")
						}
						Expect(err).NotTo(HaveOccurred(), by)
						By(by)
						u.kept(f.finished(ctx, rec, 3))
						Expect(n).To(BeNumerically("<", 20))
					}
				})
			}

			for state, u := range refusable {
				It("refuses, writing nothing and saying why, after "+state, func(ctx SpecContext) {
					f, _ := u.stage(ctx, rel)
					Expect(reasons).To(HaveKey(state))
					Expect(f.refusedLink(ctx)).To(ContainSubstring(reasons[state]))
				})
			}

			for state, w := range waysOut {
				It("goes on by the way out the refusal names, after "+state, func(ctx SpecContext) {
					f, rec := (&unfinished{stop: newNameWritten, to: w.to, change: w.change}).stage(ctx, rel)
					Expect(f.refusedLink(ctx)).To(ContainSubstring(w.told))
					w.out(ctx, f)
					w.kept(f.finished(ctx, rec, 3))
				})
			}

			It("goes on once the older index of a zone that keeps its logs is trimmed", func(ctx SpecContext) {
				for _, name := range []string{"b", "c"} {
					f, rec := (&unfinished{stop: newNameWritten}).stage(ctx, rel)
					f.via(ctx, "c", withACL)
					trim := f.keepingLogs(ctx, name)
					told := f.refusedLink(ctx)
					Expect(told).To(ContainSubstring("link again once they are trimmed"))
					if name == "b" {
						Expect(told).To(ContainSubstring("do not finish the rename with radosgw"))
					} else {
						Expect(told).NotTo(ContainSubstring("do not finish"))
					}
					trim()
					Expect(f.link(ctx, "bob", "b", "c")).To(Succeed())
					got := f.finished(ctx, rec, 3)
					atGeneration(1)(got)
					hasACL(bobsACL)(got)
				}
			})

			It("names every setting that differs and none of their values", func(ctx SpecContext) {
				f, _ := (&unfinished{stop: newNameWritten, change: func(ctx context.Context, f *removalFixture) {
					f.via(ctx, "c", func(rec *op.BucketRecord) {
						withPolicy(rec)
						versioned(rec)
						withACL(rec)
						rec.Attrs["user.rgw.x-amz-meta-secret-plan"] = []byte("whale")
						rec.Info.RequesterPays = true
						rec.Info.Quota.MaxObjects = 4711
					})
				}}).stage(ctx, rel)
				told := f.refusedLink(ctx)
				Expect(told).To(ContainSubstring("(bucket metadata, iam-policy, quota, request-payment, versioning)"))
				for _, value := range []string{"open", "secret-plan", "whale", "4711"} {
					Expect(f.logs.String()).NotTo(ContainSubstring(value))
				}
			})

			if rel >= denc.Tentacle {
				It("goes on once min_num_shards, refused for one name, is set through both", func(ctx SpecContext) {
					set := func(rec *op.BucketRecord) { rec.Info.Layout.Current.Layout.Normal.MinNumShards = 5 }
					for _, moved := range []bool{false, true} {
						f, rec := (&unfinished{stop: newNameWritten}).stage(ctx, rel)
						f.via(ctx, "c", set)
						if moved {
							f.reshard(ctx, renamedTo)
						}
						Expect(f.refusedLink(ctx)).To(ContainSubstring("(min_num_shards)"))
						f.via(ctx, "b", set)
						Expect(f.link(ctx, "bob", "b", "c")).To(Succeed())
						Expect(f.finished(ctx, rec, 3).Info.Layout.Current.Layout.Normal.MinNumShards).To(BeEquivalentTo(5))
					}
				})
			}

			for what, change := range map[string]func(ctx context.Context, f *removalFixture) error{
				"an unlink":                   func(ctx context.Context, f *removalFixture) error { return f.unlinkNew(ctx) },
				"another owner's entry point": func(ctx context.Context, f *removalFixture) error { f.giveName(ctx, carolOwner); return nil },
				"a chown":                     func(ctx context.Context, f *removalFixture) error { return f.chownNew(ctx) },
			} {
				It("does not undo "+what+" of the new name acknowledged between the comparison and its write", func(ctx SpecContext) {
					f, _ := finishableStage(ctx, "a reshard through the new name", rel)
					var cerr error
					var ep meta.BucketEntryPoint
					f.before(newInstance(f.record(ctx, f.s)), func() {
						cerr = change(ctx, f)
						ep = f.newName(ctx)
					})
					logged := len(f.logs.String())
					err := f.link(ctx, "bob", "b", "c")
					Expect(cerr).NotTo(HaveOccurred())
					Expect(f.told(ctx, err, logged)).To(ContainSubstring("while the link ran"))
					Expect(f.newName(ctx)).To(Equal(ep))
				})
			}

			It("finishes by the new name what an unlink stopped, when only that name has the index", func(ctx SpecContext) {
				f, rec := finishableStage(ctx, "a reshard through the new name", rel)
				f.before(newInstance(rec), func() { Expect(f.unlinkNew(ctx)).To(Succeed()) })
				Expect(f.link(ctx, "bob", "b", "c")).To(MatchError(op.ErrConcurrentModification))
				Expect(f.refusedLink(ctx)).To(ContainSubstring("link bucket c to the same user, without a new name"))
				Expect(f.link(ctx, "bob", "c", "")).To(Succeed())
				finishable["a reshard through the new name"].kept(f.finished(ctx, rec, 3))
			})

			It("finishes by radosgw's retry and the new name once radosgw gave that name, which alone has the index, to another user", func(ctx SpecContext) {
				f, rec := finishableStage(ctx, "a reshard through the new name", rel)
				f.stopAt(newInstance(rec))
				Expect(f.link(ctx, "bob", "b", "c")).NotTo(Succeed())
				f.ops.stops.Store(false)
				f.radosgwLinkNew(ctx, carolOwner)
				Expect(f.refusedLink(ctx)).To(HaveSuffix("finish the rename of b to c with radosgw for carol, who has c now, then link bucket c to bob, without a new name" +
					", twice: the first link keeps the ACL of carol and the second replaces it"))
				Expect(f.link(ctx, "bob", "c", "")).To(MatchError(op.ErrConcurrentModification), "the way out of an unlink")
				f.radosgwRetry(ctx, carolOwner)
				Expect(f.link(ctx, "bob", "c", "")).To(Succeed())
				hasACL(attrsWithACL(carolOwner)[meta.AttrACL])(f.finished(ctx, rec, 3))
				Expect(f.link(ctx, "bob", "c", "")).To(Succeed())
				bobsReshard(f.finished(ctx, rec, 3))
			})

			It("finishes by radosgw's retry and one link of the new name, which alone has the index, once it was changed and unlinked", func(ctx SpecContext) {
				f, rec := finishableStage(ctx, "a reshard through the new name", rel)
				f.stopAt(newInstance(rec))
				Expect(f.link(ctx, "bob", "b", "c")).NotTo(Succeed())
				f.ops.stops.Store(false)
				f.via(ctx, "c", withACL)
				f.unlinked(ctx)
				Expect(f.refusedLink(ctx)).To(HaveSuffix("with radosgw for bob, who has c now, then link bucket c to bob, without a new name"))
				f.radosgwRetry(ctx, bobOwner)
				Expect(f.link(ctx, "bob", "c", "")).To(Succeed())
				finishable["a reshard through the new name"].kept(f.finished(ctx, rec, 3))
			})

			It("answers the old instance gone since the comparison as a change, leaving the new name alone", func(ctx SpecContext) {
				f, rec := finishableStage(ctx, "the old owner's list named it again", rel)
				was, err := f.other.GetBucketUncached(ctx, "", "c")
				Expect(err).NotTo(HaveOccurred())
				pool, oid := driver.OwnerBucketsObj(f.s, aliceOwner)
				f.c.BeforeWrite(pool.Name, pool.NS, oid, func(*fakerados.Object) {
					f.c.BeforeWrite(pool.Name, pool.NS, oid, nil)
					f.c.Remove(rookMetaPool, rookRoot, rec.Info.Bucket.InstanceOID())
				})
				logged := len(f.logs.String())
				Expect(f.told(ctx, f.link(ctx, "bob", "b", "c"), logged)).To(ContainSubstring("while the link ran"))
				now, err := f.other.GetBucketUncached(ctx, "", "c")
				Expect(err).NotTo(HaveOccurred())
				Expect(now.Version).To(Equal(was.Version))
			})

			It("keeps the attrs of the new name's entry point, and answers the record at the version it wrote", func(ctx SpecContext) {
				f, rec := (&unfinished{stop: newNameWritten}).stage(ctx, rel)
				f.c.Object(rookMetaPool, rookRoot, "c").Xattrs["user.rgw.kept"] = []byte("1")
				got, err := f.other.GetBucketUncached(ctx, "", "b")
				Expect(err).NotTo(HaveOccurred())
				Expect(f.other.ChangeBucketOwner(ctx, got, bobOwner, "bob", &renamedTo)).To(Succeed())
				ep, attrs, v, err := driver.ReadEntryPoint(f.other, ctx, "", "c")
				Expect(err).NotTo(HaveOccurred())
				Expect(attrs).To(HaveKeyWithValue("user.rgw.kept", []byte("1")))
				Expect(got.EntryPoint).To(Equal(ep))
				Expect(got.EPVersion).To(Equal(v))
				f.finished(ctx, rec, 3)
			})

			It("does not call a rename of rgw-go's own, or its retry, the finish of another when a client's change stops it", func(ctx SpecContext) {
				f := newRemovalFixture(ctx, rel)
				rec := f.create(ctx, 0)
				for _, run := range []string{"the rename", "its retry"} {
					if run == "its retry" {
						f.stopAt(newInstance(rec))
						Expect(f.link(ctx, "bob", "b", "c")).NotTo(Succeed())
						f.ops.stops.Store(false)
					}
					f.before(rec.Info.Bucket.InstanceOID(), func() { f.via(ctx, "b", withPolicy) })
					err := f.link(ctx, "bob", "b", "c")
					Expect(err).To(MatchError(op.ErrConcurrentModification), run)
					Expect(op.AsError(err).Message).To(BeEmpty(), run)
					Expect(f.logs.String()).NotTo(ContainSubstring("refused a link that would finish"), run)
				}
			})

			It("fails the entry point write of an unlink that read the new name before the link's record", func(ctx SpecContext) {
				f, rec := (&unfinished{stop: newNameWritten}).stage(ctx, rel)
				ep, _, v, err := driver.ReadEntryPoint(f.other, ctx, "", "c")
				Expect(err).NotTo(HaveOccurred())
				var werr error
				f.before(rec.Info.Bucket.InstanceOID(), func() {
					ep.Linked = false
					_, werr = driver.WriteEntryPoint(f.other, ctx, ep, false, v, meta.ObjVersion{})
				})
				Expect(f.link(ctx, "bob", "b", "c")).To(Succeed())
				Expect(werr).To(MatchError(op.ErrConcurrentModification))
				f.finished(ctx, rec, 3)
			})

			for _, at := range []string{"the new instance", "the new entry point", "the old instance"} {
				It("refuses the old owner's DELETE of the old name, which their list named again, just before the link's write of "+at, func(ctx SpecContext) {
					f, rec := (&unfinished{stop: newNameWritten}).stageOf(ctx, rel, 0)
					Expect(f.other.LinkBucketForTest(ctx, aliceOwner, rec.Info.Bucket)).To(Succeed())
					oid := map[string]string{"the new instance": newInstance(rec), "the new entry point": "c", "the old instance": rec.Info.Bucket.InstanceOID()}[at]
					var derr error
					f.before(oid, func() { derr = f.deleteBucket(ctx) })
					err := f.link(ctx, "bob", "b", "c")
					Expect(derr).To(MatchError(op.ErrConcurrentModification))
					if err != nil {
						// The DELETE's claim, taken back, changed the instance.
						Expect(f.link(ctx, "bob", "b", "c")).To(Succeed())
					}
					f.finished(ctx, rec, 0)
				})
			}

			It("leaves the new name alone when the old one is changed as its owner's list lets it go", func(ctx SpecContext) {
				f, rec := finishableStage(ctx, "the old owner's list named it again", rel)
				was, err := f.other.GetBucketUncached(ctx, "", "c")
				Expect(err).NotTo(HaveOccurred())
				pool, oid := driver.OwnerBucketsObj(f.s, aliceOwner)
				f.c.BeforeWrite(pool.Name, pool.NS, oid, func(*fakerados.Object) {
					f.c.BeforeWrite(pool.Name, pool.NS, oid, nil)
					f.via(ctx, "b", withACL)
				})
				Expect(f.link(ctx, "bob", "b", "c")).To(MatchError(op.ErrConcurrentModification))
				now, err := f.other.GetBucketUncached(ctx, "", "c")
				Expect(err).NotTo(HaveOccurred())
				Expect(now.Version).To(Equal(was.Version))
				Expect(f.link(ctx, "bob", "b", "c")).To(Succeed())
				f.finished(ctx, rec, 3)
			})

			It("refuses a DELETE of the old name while a link moves the bucket to a tenant of the same owner, whose list names both alike", func(ctx SpecContext) {
				f := newRemovalFixture(ctx, rel)
				rec := f.create(ctx, 0)
				to := meta.BucketID{Tenant: "t", Name: "b"}
				stopAfter(f.radosgwRename(ctx, rec, to, aliceOwner), newNameWritten)
				u := meta.NewUserInfo()
				u.UserID, u.DisplayName = *aliceOwner.User, "alice"
				seedUser(f.c, u, nil, meta.ObjVersion{Ver: 1, Tag: "alice"})
				var derr error
				f.before(rec.Info.Bucket.InstanceOID(), func() { derr = f.deleteBucket(ctx) })
				err := f.link(ctx, "alice", "b", "t/b")
				Expect(derr).To(MatchError(op.ErrConcurrentModification))
				if err != nil {
					Expect(f.link(ctx, "alice", "b", "t/b")).To(Succeed())
				}
				f.whole(ctx, to, aliceOwner, 0)
				Expect(f.lists()).To(Equal([]string{"alice"}))
			})

			for setting, set := range map[string]func(*op.BucketRecord){"versioning": versioned, "a policy": withPolicy} {
				It("goes on once "+setting+", refused for one name, is set through both", func(ctx SpecContext) {
					u := unfinished{stop: newNameWritten, change: func(ctx context.Context, f *removalFixture) {
						f.via(ctx, "c", func(rec *op.BucketRecord) { set(rec); withACL(rec) })
						f.reshard(ctx, renamedTo)
					}}
					f, rec := u.stage(ctx, rel)
					f.refusedLink(ctx)
					f.via(ctx, "b", set)
					Expect(f.link(ctx, "bob", "b", "c")).To(Succeed())
					got := f.finished(ctx, rec, 3)
					hasACL(bobsACL)(got)
					want := *got
					want.Attrs = maps.Clone(got.Attrs)
					set(&want)
					Expect(got.Info).To(Equal(want.Info))
					Expect(got.Attrs).To(Equal(want.Attrs))
				})
			}

			for _, by := range []string{"the comparison and the link's write of it", "the link's write of it and its last"} {
				It("keeps a policy a client sets through the new name between "+by, func(ctx SpecContext) {
					f, rec := (&unfinished{stop: newNameWritten}).stage(ctx, rel)
					set := func() { f.via(ctx, "c", withPolicy) }
					if by == "the comparison and the link's write of it" {
						f.before(newInstance(rec), set)
					} else {
						f.before(rec.Info.Bucket.InstanceOID(), set)
					}
					Expect(f.link(ctx, "bob", "b", "c")).To(MatchError(op.ErrConcurrentModification))
					c, err := f.other.GetBucketUncached(ctx, "", "c")
					Expect(err).NotTo(HaveOccurred())
					Expect(c.Attrs).To(HaveKey(op.AttrIAMPolicy))
					if _, err := f.other.GetBucketUncached(ctx, "", "b"); err == nil {
						f.refusedLink(ctx)
						f.via(ctx, "b", withPolicy)
						Expect(f.link(ctx, "bob", "b", "c")).To(Succeed())
					} else {
						Expect(f.link(ctx, "bob", "c", "")).To(Succeed())
					}
					Expect(f.finished(ctx, rec, 3).Attrs).To(HaveKey(op.AttrIAMPolicy))
				})
			}

			It("keeps a policy a client sets through the old name before that name goes, and never copies the old instance over the new", func(ctx SpecContext) {
				f, rec := finishableStage(ctx, "a reshard through the new name", rel)
				f.before(rec.Info.Bucket.InstanceOID(), func() { f.via(ctx, "b", withPolicy) })
				Expect(f.link(ctx, "bob", "b", "c")).To(MatchError(op.ErrConcurrentModification))
				f.whole(ctx, renamedTo, bobOwner, 3)
				b, err := f.other.GetBucketUncached(ctx, "", "b")
				Expect(err).NotTo(HaveOccurred())
				Expect(b.Attrs).To(HaveKey(op.AttrIAMPolicy))
				f.refusedLink(ctx)
				f.via(ctx, "c", withPolicy)
				Expect(f.link(ctx, "bob", "b", "c")).To(Succeed())
				Expect(f.finished(ctx, rec, 3).Attrs).To(HaveKey(op.AttrIAMPolicy))
			})

			It("goes on after it stopped and the new name was then resharded", func(ctx SpecContext) {
				f, rec := (&unfinished{stop: newNameWritten}).stage(ctx, rel)
				f.stopAt(newInstance(rec))
				Expect(f.link(ctx, "bob", "b", "c")).NotTo(Succeed())
				f.ops.stops.Store(false)
				f.reshard(ctx, renamedTo)
				Expect(f.link(ctx, "bob", "b", "c")).To(Succeed())
				Expect(f.finished(ctx, rec, 3).Info.Layout.Current.Gen).To(BeEquivalentTo(1))
			})

			It("completes by the new name what stopped with both instances there, keeping the new one's index", func(ctx SpecContext) {
				f, rec := finishableStage(ctx, "a reshard through the new name", rel)
				f.stopAt(newInstance(rec))
				Expect(f.link(ctx, "bob", "b", "c")).NotTo(Succeed())
				f.ops.stops.Store(false)
				Expect(f.c.Object(rookMetaPool, rookRoot, rec.Info.Bucket.InstanceOID())).NotTo(BeNil())
				Expect(f.link(ctx, "bob", "c", "")).To(Succeed())
				finishable["a reshard through the new name"].kept(f.finished(ctx, rec, 3))
			})

			It("refuses another owner's link of the old name once it has begun", func(ctx SpecContext) {
				f, rec := (&unfinished{stop: newNameWritten}).stage(ctx, rel)
				f.stopAt(newInstance(rec))
				Expect(f.link(ctx, "bob", "b", "c")).NotTo(Succeed())
				f.ops.stops.Store(false)
				Expect(f.link(ctx, "carol", "b", "c")).To(MatchError(op.ErrConcurrentModification))
				Expect(f.link(ctx, "bob", "b", "c")).To(Succeed())
				f.finished(ctx, rec, 3)
			})

			It("takes over a dead removal's claim on the new name", func(ctx SpecContext) {
				f, rec := (&unfinished{stop: newNameWritten, change: func(ctx context.Context, f *removalFixture) {
					f.claimNew(ctx, time.Now().Add(-2*op.RemovalClaimLife))
				}}).stage(ctx, rel)
				Expect(f.link(ctx, "bob", "b", "c")).To(Succeed())
				Expect(f.finished(ctx, rec, 3).Attrs).NotTo(HaveKey(op.RemovingAttr))
			})

			It("refuses a policy a client set through the new name once a stopped link gave it an entry point", func(ctx SpecContext) {
				f, _ := finishableStage(ctx, "no new entry point, and versioning through the old name", rel)
				f.stopAt("c")
				Expect(f.link(ctx, "bob", "b", "c")).NotTo(Succeed())
				f.ops.stops.Store(false)
				f.via(ctx, "c", withPolicy)
				f.refusedLink(ctx)
			})

			It("answers a shard it cannot read with that error, writing nothing", func(ctx SpecContext) {
				f, rec := finishableStage(ctx, "a reshard through the new name", rel)
				f.c.FailNextRead(rookIndexPool, "", rec.Info.IndexShardOID(rec.Info.Layout.Current, 0), 5)
				var err error
				Expect(f.stopped(0, func() { err = f.link(ctx, "bob", "b", "c") })).To(BeFalse())
				Expect(err).To(HaveOccurred())
				Expect(err).NotTo(MatchError(op.ErrConcurrentModification))
			})
		})
	}
})

func finishableStage(ctx context.Context, state string, rel denc.Release) (*removalFixture, *op.BucketRecord) {
	GinkgoHelper()
	u, ok := finishable[state]
	Expect(ok).To(BeTrue(), state)
	return u.stage(ctx, rel)
}

// before runs change once, at the next write of a bucket metadata object.
func (f *removalFixture) before(oid string, change func()) {
	f.c.BeforeWrite(rookMetaPool, rookRoot, oid, func(*fakerados.Object) {
		f.c.BeforeWrite(rookMetaPool, rookRoot, oid, nil)
		change()
	})
}

// stopAt stops the link in hand once its next write of a bucket metadata object
// has landed, until the spec clears f.ops.stops.
func (f *removalFixture) stopAt(oid string) {
	f.before(oid, func() {
		f.ops.writesLeft.Store(0)
		f.ops.stops.Store(true)
	})
}

// newInstance is the object of the instance a rename of rec to c writes.
func newInstance(rec *op.BucketRecord) string {
	b := renamedTo
	b.ID = rec.Info.Bucket.ID
	return b.InstanceOID()
}

// giveName makes c's entry point name owner, and nothing else of the bucket.
func (f *removalFixture) giveName(ctx context.Context, owner meta.Owner) {
	GinkgoHelper()
	ep, _, v, err := driver.ReadEntryPoint(f.other, ctx, "", "c")
	Expect(err).NotTo(HaveOccurred())
	ep.Owner = owner
	_, err = driver.WriteEntryPoint(f.other, ctx, ep, false, v, meta.ObjVersion{})
	Expect(err).NotTo(HaveOccurred())
}

// chownNew gives c to carol.
func (f *removalFixture) chownNew(ctx context.Context) error {
	c, err := f.other.GetBucketUncached(ctx, "", "c")
	if err != nil {
		return err
	}
	return f.other.ChownBucket(ctx, c, carolOwner, "carol")
}

// newName is c's entry point.
func (f *removalFixture) newName(ctx context.Context) meta.BucketEntryPoint {
	GinkgoHelper()
	ep, _, _, err := driver.ReadEntryPoint(f.other, ctx, "", "c")
	Expect(err).NotTo(HaveOccurred())
	return ep
}

// claimNew writes a removal's claim, made at the time at, onto c's instance.
func (f *removalFixture) claimNew(ctx context.Context, at time.Time) {
	GinkgoHelper()
	c, err := f.other.GetBucketUncached(ctx, "", "c")
	Expect(err).NotTo(HaveOccurred())
	f.c.Object(rookMetaPool, rookRoot, c.Info.Bucket.InstanceOID()).Xattrs[op.RemovingAttr] = op.NewRemovalClaim("t", at)
}

// unversion takes the version off b's instance, as one last written before
// radosgw kept versions has none.
func (f *removalFixture) unversion(b meta.BucketID) {
	GinkgoHelper()
	attrs := f.c.Object(rookMetaPool, rookRoot, b.InstanceOID()).Xattrs
	Expect(attrs).To(HaveKey(version.XattrName))
	delete(attrs, version.XattrName)
	driver.DropCachedInstance(f.other, b)
}
