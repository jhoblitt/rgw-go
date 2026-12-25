//go:build integration

package driver_test

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	v4 "github.com/aws/aws-sdk-go-v2/aws/signer/v4"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jhoblitt/rgw-go/internal/admin"
	"github.com/jhoblitt/rgw-go/internal/auth"
	"github.com/jhoblitt/rgw-go/internal/denc"
	"github.com/jhoblitt/rgw-go/internal/driver"
	"github.com/jhoblitt/rgw-go/internal/meta"
	"github.com/jhoblitt/rgw-go/internal/op"
	"github.com/jhoblitt/rgw-go/internal/s3"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephstate"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephtap"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephtest"
)

// suspendWorld is bob's bucket b on two gateways, each reached by signed
// requests of bob's and of an administrator's.
type suspendWorld struct {
	*removalSite
	rec *op.BucketRecord
}

func newSuspendWorld(ctx context.Context) *suspendWorld {
	GinkgoHelper()
	w := &suspendWorld{removalSite: newRemovalSite(ctx)}
	for _, id := range []string{"bob", "root"} {
		u := meta.NewUserInfo()
		u.UserID, u.DisplayName = meta.UserID{ID: id}, id
		u.AccessKeys = map[string]meta.AccessKey{"AK" + id: {ID: "AK" + id, Secret: "SK" + id, Active: true}}
		if id == "root" {
			u.Admin = 1
		}
		seedUser(w.c, u, nil, meta.ObjVersion{Ver: 1, Tag: id})
	}
	w.create(ctx, 0)
	Expect(w.link(ctx, "bob", "b", "")).To(Succeed())
	Eventually(func() string { return w.record(ctx, w.s).Info.Owner.String() }).WithTimeout(soon).Should(Equal("bob"))
	w.rec = w.record(ctx, w.other)
	return w
}

// send is a request to st signed with id's key, answered with its status and
// the code of its error, or "aborted" when the client had gone.
func (w *suspendWorld) send(ctx context.Context, st *driver.Store, id, method, target string) string {
	GinkgoHelper()
	env := st.Env()
	env.Authz, env.Metrics = op.OwnerOnly{}, op.NopMetrics{}
	verifier := auth.New(auth.DefaultConfig(), st, st)
	var h http.Handler = s3.NewHandler(env, verifier, s3.Config{})
	if id == "root" {
		h = admin.NewHandler(env, verifier, admin.Config{Prefix: "admin"})
	}
	req := httptest.NewRequestWithContext(ctx, method, "http://127.0.0.1"+target, nil)
	req.Header.Set("X-Amz-Content-Sha256", "UNSIGNED-PAYLOAD")
	creds := aws.Credentials{AccessKeyID: "AK" + id, SecretAccessKey: "SK" + id}
	Expect(v4.NewSigner().SignHTTP(ctx, creds, req, "UNSIGNED-PAYLOAD", "s3", "us-east-1", time.Now())).To(Succeed())
	rec := httptest.NewRecorder()
	aborted := false
	func() {
		defer func() {
			if v := recover(); v != nil {
				Expect(v).To(BeIdenticalTo(http.ErrAbortHandler))
				aborted = true
			}
		}()
		h.ServeHTTP(rec, req)
	}()
	if aborted {
		return "aborted"
	}
	code := ""
	for _, c := range []*op.Error{op.ErrUserSuspended, op.ErrNoSuchBucket, op.ErrNoSuchKey, op.ErrConcurrentModification, op.ErrInvalidArgument, op.ErrBucketAlreadyExists} {
		for _, form := range []string{"<Code>" + c.Code + "<", `"Code":"` + c.Code + `"`} {
			if strings.Contains(rec.Body.String(), form) {
				code = " " + c.Code
			}
		}
	}
	return strconv.Itoa(rec.Code) + code
}

func (w *suspendWorld) suspendBob(ctx context.Context) string {
	GinkgoHelper()
	return w.send(ctx, w.s, "root", http.MethodPost, "/admin/user?suspended=true&uid=bob")
}

func (w *suspendWorld) enableBob(ctx context.Context) string {
	GinkgoHelper()
	return w.send(ctx, w.s, "root", http.MethodPost, "/admin/user?suspended=false&uid=bob")
}

func (w *suspendWorld) unlinkBob(ctx context.Context, name string) string {
	GinkgoHelper()
	return w.send(ctx, w.s, "root", http.MethodPost, "/admin/bucket?bucket="+name+"&uid=bob")
}

// clearBob is the unlink that takes only a name without a bucket off bob's list.
func (w *suspendWorld) clearBob(ctx context.Context, name string) string {
	GinkgoHelper()
	return w.send(ctx, w.s, "root", http.MethodPost, "/admin/bucket?gone-only=true&bucket="+name+"&uid=bob")
}

// bobAnswered is what bob's own key gets for his bucket listing.
func (w *suspendWorld) bobAnswered(ctx context.Context) string {
	GinkgoHelper()
	return w.send(ctx, w.s, "bob", http.MethodGet, "/")
}

const (
	refused = "403 UserSuspended"
	served  = "200"
)

func (w *suspendWorld) bucketSuspended(ctx context.Context, name string) bool {
	GinkgoHelper()
	rec, err := w.other.GetBucketUncached(ctx, "", name)
	Expect(err).NotTo(HaveOccurred())
	return rec.Info.Flags&meta.BucketSuspended != 0
}

// listsGone puts buckets that are not there in bob's list.
func (w *suspendWorld) listsGone(ctx context.Context, names ...string) {
	GinkgoHelper()
	atOnce(ctx, len(names), func(ctx context.Context, i int) error {
		return w.other.LinkBucketForTest(ctx, bobOwner, meta.BucketID{Name: names[i], ID: "gone-" + names[i], Marker: "gone-" + names[i]})
	})
}

// numbered are n names, each of the letter and its number.
func numbered(letter string, n int) []string {
	names := make([]string, n)
	for i := range names {
		names[i] = fmt.Sprintf("%s%04d", letter, i)
	}
	return names
}

func (w *suspendWorld) deleteB(ctx context.Context) error {
	return w.other.DeleteBucket(ctx, w.record(ctx, w.other))
}

// garble leaves what a bucket metadata object holds undecodable.
func (w *suspendWorld) garble(ctx context.Context, oid string) {
	if string(w.c.Object(rookMetaPool, rookRoot, oid).Data) != "x" {
		w.c.Edit(rookMetaPool, rookRoot, oid, func(o *cephstate.Object) { o.Data = []byte("x") })
	}
	driver.DropCachedInstance(w.s, w.rec.Info.Bucket)
	driver.DropCachedEntryPoint(w.s, w.rec.Info.Bucket)
	driver.DropCachedInstance(w.other, w.rec.Info.Bucket)
	driver.DropCachedEntryPoint(w.other, w.rec.Info.Bucket)
}

// bobsWrite is a change of b's configuration that lands between the suspension's
// read of the bucket and its write.
func (w *suspendWorld) bobsWrite(ctx context.Context) {
	w.before(w.rec.Info.Bucket.InstanceOID(), func() {
		o := w.c.Object(rookMetaPool, rookRoot, w.rec.Info.Bucket.InstanceOID())
		Expect(o).NotTo(BeNil())
		w.via(ctx, "b", versioned)
	})
}

// suspendStates are what a user's list or buckets can hold, and what suspending
// the user over it answers.
var suspendStates = map[string]struct {
	stage   func(ctx context.Context, w *suspendWorld)
	answers string
}{
	"a listed bucket that is gone": {func(ctx context.Context, w *suspendWorld) { w.listsGone(ctx, "a") }, "200"},
	"a rename of radosgw's that stopped before the new entry point": {func(ctx context.Context, w *suspendWorld) {
		stopAfter(w.radosgwRename(ctx, w.rec, renamedTo, bobOwner), newNameWritten-1)
		Expect(w.link(ctx, "alice", "b", "")).To(Succeed())
		Expect(w.listing("c")).To(Equal([]string{"bob"}))
	}, "200"},
	"a bucket another gateway deleted before its create had listed it, the notifies lost": {func(ctx context.Context, w *suspendWorld) {
		w.loseNotifies()
		pool, oid := driver.OwnerBucketsObj(w.s, bobOwner)
		w.c.BeforeWrite(pool.Name, pool.NS, oid, func(*cephstate.Object) {
			w.c.BeforeWrite(pool.Name, pool.NS, oid, nil)
			rec, err := w.other.GetBucketUncached(ctx, "", "n")
			Expect(err).NotTo(HaveOccurred())
			Expect(w.other.DeleteBucket(ctx, rec)).To(Succeed())
		})
		_, err := w.s.CreateBucket(ctx, op.CreateBucketParams{Name: "n", Owner: bobOwner, Zonegroup: w.rec.Info.Zonegroup, Placement: w.rec.Info.PlacementRule, Attrs: attrsWithACL(bobOwner), Exclusive: true})
		Expect(err).NotTo(HaveOccurred())
		_, err = w.other.GetBucketUncached(ctx, "", "n")
		Expect(err).To(MatchError(op.ErrNoSuchBucket))
		Expect(w.listing("n")).To(Equal([]string{"bob"}))
	}, "409 ConcurrentModification"},
	"an entry point whose instance is gone": {func(ctx context.Context, w *suspendWorld) {
		Expect(driver.RemoveInstance(w.other, ctx, w.rec.Info.Bucket)).To(Succeed())
	}, "200"},
	"a bucket whose instance does not decode": {func(ctx context.Context, w *suspendWorld) {
		w.garble(ctx, w.rec.Info.Bucket.InstanceOID())
	}, "500"},
	"a bucket whose entry point does not decode": {func(ctx context.Context, w *suspendWorld) { w.garble(ctx, "b") }, "500"},
	"a bucket a removal has claimed":             {func(ctx context.Context, w *suspendWorld) { w.claimBy(ctx, "b", time.Now()) }, "200"},
	"another user's bucket": {func(ctx context.Context, w *suspendWorld) {
		w.keepListed(bobOwner, func() { Expect(w.link(ctx, "carol", "b", "")).To(Succeed()) })
	}, "200"},
	"a bucket changed at the same moment": {func(ctx context.Context, w *suspendWorld) { w.bobsWrite(ctx) }, "409 ConcurrentModification"},
	"a bucket removed at the same moment": {func(ctx context.Context, w *suspendWorld) {
		w.before(w.rec.Info.Bucket.InstanceOID(), func() {
			w.c.Remove(rookMetaPool, rookRoot, w.rec.Info.Bucket.InstanceOID())
			w.c.Remove(rookMetaPool, rookRoot, "b")
		})
	}, "409 ConcurrentModification"},
}

var _ = Describe("a user's suspension, whatever the user's bucket list holds", cephtest.CheckCluster, func() {
	for _, rel := range []denc.Release{denc.Squid, denc.Tentacle} {
		Context(fmt.Sprintf("on %v", rel), cephtest.On(rel), func() {
			for what, state := range suspendStates {
				It("stops the user's requests over "+what, func(ctx SpecContext) {
					w := newSuspendWorld(ctx)
					Expect(w.bobAnswered(ctx)).To(Equal(served))
					state.stage(ctx, w)
					answer := w.suspendBob(ctx)
					GinkgoWriter.Printf("P %v, %s: %s, then bob: %s\n", rel, what, answer, w.bobAnswered(ctx))
					Expect(w.bobAnswered(ctx)).To(Equal(refused))
					Expect(answer).To(Equal(state.answers))
					if strings.HasPrefix(answer, "409") {
						Expect(w.suspendBob(ctx)).To(Equal("200"), "sent again")
					}
				})
			}

			for what, change := range map[string]func(ctx context.Context, w *suspendWorld) error{
				"a delete of the bucket": func(ctx context.Context, w *suspendWorld) error { return w.deleteB(ctx) },
				"a purge of the bucket": func(ctx context.Context, w *suspendWorld) error {
					o := op.NewRemoveBucketAdmin()
					o.Bucket, o.PurgeObjects = "b", true
					return w.run(ctx, w.other.Env(), o)
				},
				"a rename of the bucket":         func(ctx context.Context, w *suspendWorld) error { return w.link(ctx, "bob", "b", "c") },
				"a rename of it to another user": func(ctx context.Context, w *suspendWorld) error { return w.link(ctx, "carol", "b", "c") },
			} {
				It("stops the user's requests wherever "+what+" stopped", func(ctx SpecContext) {
					n := 0
					for more := true; more; n++ {
						w := newSuspendWorld(ctx)
						more = w.stopped(n, func() { GinkgoWriter.Println(change(ctx, w)) })
						Expect(w.suspendBob(ctx)).To(Equal("200"), "after %d writes", n)
						Expect(w.bobAnswered(ctx)).To(Equal(refused), "after %d writes", n)
					}
					Expect(n).To(BeNumerically(">", 3))
				})
			}

			It("stops the user's requests though the walk of a long list is cut off", func(ctx SpecContext) {
				w := newSuspendWorld(ctx)
				cut, cancel := context.WithCancel(ctx)
				defer cancel()
				pool, oid := driver.OwnerBucketsObj(w.s, bobOwner)
				w.c.BeforeRead(pool.Name, pool.NS, oid, cancel)
				Expect(w.suspendBob(cut)).NotTo(Equal("200"))
				Expect(cut.Err()).To(HaveOccurred())
				w.c.BeforeRead(pool.Name, pool.NS, oid, nil)
				Expect(w.bobAnswered(ctx)).To(Equal(refused))
				Expect(w.suspendBob(ctx)).To(Equal("200"), "the request again finishes it")
				Expect(w.bucketSuspended(ctx, "b")).To(BeTrue())
			})

			It("suspends a bucket of the list's second page when the first names buckets that are gone", func(ctx SpecContext) {
				w := newSuspendWorld(ctx)
				w.listsGone(ctx, numbered("a", 1005)...)
				Expect(w.suspendBob(ctx)).To(Equal("200"))
				Expect(w.bobAnswered(ctx)).To(Equal(refused))
				Expect(w.bucketSuspended(ctx, "b")).To(BeTrue())
				Expect(w.logs.String()).To(ContainSubstring(`"bucket":"a0000"`))
			})

			for what, state := range map[string]struct {
				spoil   func(ctx context.Context, w *suspendWorld)
				answers string
			}{
				"does not decode": {func(ctx context.Context, w *suspendWorld) { w.garble(ctx, w.rec.Info.Bucket.InstanceOID()) }, "500"},
				"changes each time it is written": {func(ctx context.Context, w *suspendWorld) {
					w.c.BeforeWrite(rookMetaPool, rookRoot, w.rec.Info.Bucket.InstanceOID(), func(o *cephstate.Object) {
						w.c.BeforeWrite(rookMetaPool, rookRoot, w.rec.Info.Bucket.InstanceOID(), nil)
						w.via(ctx, "b", versioned)
					})
				}, "409 ConcurrentModification"},
			} {
				It("reaches the buckets of the list's later pages past one that "+what, func(ctx SpecContext) {
					w := newSuspendWorld(ctx)
					w.listsGone(ctx, numbered("m", 1005)...)
					w.otherCreates(ctx, "z", bobOwner)
					state.spoil(ctx, w)
					Expect(w.suspendBob(ctx)).To(Equal(state.answers))
					Expect(w.bobAnswered(ctx)).To(Equal(refused))
					Expect(w.bucketSuspended(ctx, "z")).To(BeTrue())
					state.spoil(ctx, w)
					Expect(w.enableBob(ctx)).To(Equal(state.answers))
					Expect(w.bobAnswered(ctx)).To(Equal(refused), "enabled only once every bucket is")
					Expect(w.bucketSuspended(ctx, "z")).To(BeFalse())
				})
			}

			It("answers 500 over a bucket whose record does not decode until the object is removed and the cache has let go of it", func(ctx SpecContext) {
				w := newSuspendWorld(ctx)
				w.garble(ctx, w.rec.Info.Bucket.InstanceOID())
				Expect(w.suspendBob(ctx)).To(Equal("500"))
				Expect(w.suspendBob(ctx)).To(Equal("500"))
				Expect(w.unlinkBob(ctx, "b")).To(Equal("500"))
				w.c.Remove(rookMetaPool, rookRoot, w.rec.Info.Bucket.InstanceOID())
				Expect(w.suspendBob(ctx)).To(Equal("500"))
				driver.DropCachedInstance(w.s, w.rec.Info.Bucket)
				Expect(w.suspendBob(ctx)).To(Equal("200"))
				Expect(w.enableBob(ctx)).To(Equal("200"))
				Expect(w.bobAnswered(ctx)).To(Equal(served))
			})

			It("suspends a bucket the gateway's cache holds as missing", func(ctx SpecContext) {
				w := newSuspendWorld(ctx)
				_, err := w.s.GetBucket(ctx, "", "n")
				Expect(err).To(MatchError(op.ErrNoSuchBucket))
				w.loseNotifies()
				w.otherCreates(ctx, "n", bobOwner)
				_, err = w.s.GetBucket(ctx, "", "n")
				Expect(err).To(MatchError(op.ErrNoSuchBucket), "the cache still holds the miss")
				Expect(w.suspendBob(ctx)).To(Equal("200"))
				Expect(w.bucketSuspended(ctx, "n")).To(BeTrue())
			})

			It("answers the failure of a read past the cache, and finishes when it is sent again", func(ctx SpecContext) {
				w := newSuspendWorld(ctx)
				_, err := w.s.GetBucket(ctx, "", "n")
				Expect(err).To(MatchError(op.ErrNoSuchBucket))
				w.loseNotifies()
				w.otherCreates(ctx, "n", bobOwner)
				w.c.FailNextRead(rookMetaPool, rookRoot, "n", syscall.EIO)
				Expect(w.suspendBob(ctx)).To(HavePrefix("500"))
				Expect(w.bobAnswered(ctx)).To(Equal(refused))
				Expect(w.bucketSuspended(ctx, "n")).To(BeFalse())
				Expect(w.suspendBob(ctx)).To(Equal("200"))
				Expect(w.bucketSuspended(ctx, "n")).To(BeTrue())
			})

			It("reads no bucket more when the cache is current", func(ctx SpecContext) {
				w := newSuspendWorld(ctx)
				ep, instance := w.readsOf(w.rec, func() { Expect(w.suspendBob(ctx)).To(Equal("200")) })
				Expect([]int{ep, instance}).To(Equal([]int{0, 0}))
			})

			It("enables a user over a listed bucket that is gone, and not one whose bucket cannot be read", func(ctx SpecContext) {
				w := newSuspendWorld(ctx)
				Expect(w.suspendBob(ctx)).To(Equal("200"))
				w.listsGone(ctx, "a")
				driver.DropCachedInstance(w.s, w.rec.Info.Bucket)
				w.c.FailNextRead(rookMetaPool, rookRoot, w.rec.Info.Bucket.InstanceOID(), syscall.EIO)
				Expect(w.enableBob(ctx)).To(HavePrefix("500"))
				Expect(w.bobAnswered(ctx)).To(Equal(refused))
				Expect(w.enableBob(ctx)).To(Equal("200"))
				Expect(w.bobAnswered(ctx)).To(Equal(served))
				Expect(w.bucketSuspended(ctx, "b")).To(BeFalse())
			})
		})
	}
})

var _ = Describe("an unlink of a listed bucket that is gone", cephtest.CheckCluster, func() {
	for _, rel := range []denc.Release{denc.Squid, denc.Tentacle} {
		Context(fmt.Sprintf("on %v", rel), cephtest.On(rel), func() {
			var w *suspendWorld
			BeforeEach(func(ctx SpecContext) { w = newSuspendWorld(ctx) })

			It("takes the entry off the list and writes nothing else", func(ctx SpecContext) {
				w.listsGone(ctx, "a")
				Expect(w.listing("a")).To(Equal([]string{"bob"}))
				Expect(w.unlinkBob(ctx, "a")).To(Equal("200"))
				Expect(w.listing("a")).To(BeEmpty())
				Expect(w.listing("b")).To(Equal([]string{"bob"}))
				Expect(w.unlinkBob(ctx, "a")).To(Equal("404 NoSuchKey"), "no entry is left")
			})

			It("takes the entry a delete that stopped left, wherever it stopped after the name went", func(ctx SpecContext) {
				w = newSuspendWorld(ctx)
				writes := w.c.Record(cephtap.Writes)
				Expect(w.deleteB(ctx)).To(Succeed())
				named := slices.IndexFunc(writes.Ops(), func(o cephtap.Op) bool { return w.c.At(rookMetaPool, rookRoot, "b")(o) })
				Expect(named).To(BeNumerically(">", 0), "the write that took the name away")
				seen := 0
				for n, more := named, true; more; n++ {
					w = newSuspendWorld(ctx)
					more = w.stopped(n, func() { GinkgoWriter.Println(w.deleteB(ctx)) })
					if w.c.Object(rookMetaPool, rookRoot, "b") != nil || len(w.listing("b")) == 0 {
						continue
					}
					seen++
					left := w.c.Object(rookMetaPool, rookRoot, w.rec.Info.Bucket.InstanceOID()) != nil
					Expect(w.unlinkBob(ctx, "b")).To(Equal("200"), "after %d writes", n)
					Expect(w.listing("b")).To(BeEmpty())
					Expect(w.c.Object(rookMetaPool, rookRoot, w.rec.Info.Bucket.InstanceOID()) != nil).To(Equal(left))
				}
				Expect(seen).To(BeNumerically(">", 0))
			})

			It("clears only a name without a bucket when it is told so", func(ctx SpecContext) {
				w.listsGone(ctx, "a")
				Expect(w.clearBob(ctx, "a")).To(Equal("200"))
				Expect(w.listing("a")).To(BeEmpty())
				Expect(w.clearBob(ctx, "a")).To(Equal("404 NoSuchKey"))

				Expect(w.clearBob(ctx, "b")).To(Equal("409 BucketAlreadyExists"))
				_, err := w.s.GetBucket(ctx, "", "n")
				Expect(err).To(MatchError(op.ErrNoSuchBucket))
				w.loseNotifies()
				w.otherCreates(ctx, "n", bobOwner)
				Expect(w.clearBob(ctx, "n")).To(Equal("409 BucketAlreadyExists"), "a bucket the cache holds as missing")
				for _, value := range []string{"ture", ""} {
					Expect(w.send(ctx, w.s, "root", http.MethodPost, "/admin/bucket?bucket=b&uid=bob&gone-only="+value)).To(Equal("400 InvalidArgument"))
				}
				for _, name := range []string{"b", "n"} {
					Expect(w.listing(name)).To(Equal([]string{"bob"}))
					rec, err := w.other.GetBucketUncached(ctx, "", name)
					Expect(err).NotTo(HaveOccurred())
					Expect(rec.EntryPoint.Linked).To(BeTrue())
				}
				w.garble(ctx, w.rec.Info.Bucket.InstanceOID())
				Expect(w.clearBob(ctx, "b")).To(Equal("500"))
				Expect(w.listing("b")).To(Equal([]string{"bob"}))
			})

			It("leaves an instance the entry names, and logs it", func(ctx SpecContext) {
				stopAfter(w.radosgwRename(ctx, w.rec, renamedTo, bobOwner), newNameWritten-1)
				Expect(w.unlinkBob(ctx, "c")).To(Equal("200"))
				Expect(w.listing("c")).To(BeEmpty())
				Expect(w.c.Object(rookMetaPool, rookRoot, newInstance(w.rec))).NotTo(BeNil())
				Expect(w.logs.String()).To(And(ContainSubstring("instance is left"), ContainSubstring(`"instance":"`+w.rec.Info.Bucket.ID+`"`)))
			})

			It("leaves an entry point whose instance is gone", func(ctx SpecContext) {
				Expect(driver.RemoveInstance(w.other, ctx, w.rec.Info.Bucket)).To(Succeed())
				Expect(w.unlinkBob(ctx, "b")).To(Equal("200"))
				Expect(w.listing("b")).To(BeEmpty())
				Expect(w.entryPoint(ctx)).To(And(HaveField("Owner", bobOwner), HaveField("Linked", true)))
			})

			It("keeps the entry of a bucket created under the name since", func(ctx SpecContext) {
				w.listsGone(ctx, "a")
				pool, oid := driver.OwnerBucketsObj(w.s, bobOwner)
				w.c.BeforeWrite(pool.Name, pool.NS, oid, func(*cephstate.Object) {
					w.c.BeforeWrite(pool.Name, pool.NS, oid, nil)
					w.otherCreates(ctx, "a", bobOwner)
				})
				Expect(w.unlinkBob(ctx, "a")).To(Equal("409 ConcurrentModification"))
				Expect(w.listing("a")).To(Equal([]string{"bob"}))
				Expect(w.bucketSuspended(ctx, "a")).To(BeFalse())
			})

			It("leaves the user's bucket when the name given is another tenant's", func(ctx SpecContext) {
				Expect(w.unlinkBob(ctx, "t%2Fb")).To(Equal("404 NoSuchKey"))
				Expect(w.listing("b")).To(Equal([]string{"bob"}))
			})

			It("fails, with nothing written, when the entry point or the list cannot be read", func(ctx SpecContext) {
				w.listsGone(ctx, "a")
				pool, oid := driver.OwnerBucketsObj(w.s, bobOwner)
				w.c.FailNextRead(pool.Name, pool.NS, oid, syscall.EIO)
				Expect(w.unlinkBob(ctx, "a")).To(HavePrefix("500"))
				w.c.FailNextRead(rookMetaPool, rookRoot, "a", syscall.EIO)
				Expect(w.unlinkBob(ctx, "a")).To(HavePrefix("500"))
				Expect(w.listing("a")).To(Equal([]string{"bob"}))
			})
		})
	}
})
