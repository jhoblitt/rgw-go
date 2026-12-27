//go:build integration

package driver_test

import (
	"context"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	v4 "github.com/aws/aws-sdk-go-v2/aws/signer/v4"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jhoblitt/rgw-go/internal/auth"
	"github.com/jhoblitt/rgw-go/internal/authz"
	"github.com/jhoblitt/rgw-go/internal/denc"
	"github.com/jhoblitt/rgw-go/internal/driver"
	"github.com/jhoblitt/rgw-go/internal/meta"
	"github.com/jhoblitt/rgw-go/internal/op"
	"github.com/jhoblitt/rgw-go/internal/s3"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephtap"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephtest"
)

// createN is bob's CreateBucket of n on w.s.
func (w *suspendWorld) createN(ctx context.Context) error {
	_, err := w.s.CreateBucket(ctx, op.CreateBucketParams{
		Name: "n", Owner: bobOwner, Zonegroup: w.rec.Info.Zonegroup, Placement: w.rec.Info.PlacementRule,
		Attrs: attrsWithACL(bobOwner), Exclusive: true,
	})
	return err
}

// ownerList takes the operations on bob's bucket list.
func (w *suspendWorld) ownerList() cephtap.Match {
	pool, oid := driver.OwnerBucketsObj(w.s, bobOwner)
	return w.c.At(pool.Name, pool.NS, oid)
}

// shardsOfN are the index shards that are not of b, which bob had before.
func (w *suspendWorld) shardsOfN() []string {
	GinkgoHelper()
	var oids []string
	for oid := range maps.Keys(w.c.Objects(rookIndexPool, "")) {
		if !strings.Contains(oid, w.rec.Info.Bucket.ID) {
			oids = append(oids, oid)
		}
	}
	return oids
}

// storedOfN are n's objects in the domain root.
func (w *suspendWorld) storedOfN() []string {
	GinkgoHelper()
	var oids []string
	for oid := range w.c.Objects(rookMetaPool, rookRoot) {
		if oid == "n" || strings.HasPrefix(oid, ".bucket.meta.n:") {
			oids = append(oids, oid)
		}
	}
	return oids
}

// instanceOfN takes the operations on n's instance.
func instanceOfN(o cephtap.Op) bool { return strings.HasPrefix(o.OID, ".bucket.meta.n:") }

// landed waits in an After until the caller has gone, or for long enough that
// a caller who has not is waiting for the answer.
func landed(ctx context.Context, _ cephtap.Op) {
	select {
	case <-ctx.Done():
	case <-time.After(300 * time.Millisecond):
	}
}

var (
	initWrites = cephtap.Calls("bucket_init_index")
	removals   = func(o cephtap.Op) bool {
		return strings.HasPrefix(o.OID, ".dir.") && !cephtap.Calls("bucket_init_index")(o)
	}
)

var _ = Describe("a bucket's creation that fails or loses its client", cephtest.CheckCluster, func() {
	for _, rel := range []denc.Release{denc.Squid, denc.Tentacle} {
		Context(fmt.Sprintf("on %v", rel), cephtest.On(rel), func() {
			Describe("in its index", func() {
				for what, stage := range map[string]func(w *suspendWorld, leave func()){
					"one shard refused while others wait for their answers": func(w *suspendWorld, _ func()) {
						w.c.On(cephtap.Writes, initWrites).Times(4).After(landed).LoseReply()
						w.c.On(cephtap.Writes, initWrites).Skip(3).Refuse(cephtap.EIO)
					},
					"one shard refused, with the client gone": func(w *suspendWorld, leave func()) {
						w.c.On(cephtap.Writes, initWrites).Times(4).After(landed).LoseReply()
						w.c.On(cephtap.Writes, initWrites).Skip(3).Before(func(context.Context, cephtap.Op) { leave() }).Refuse(cephtap.EIO)
					},
					"the client gone while the shards wait for their answers": func(w *suspendWorld, leave func()) {
						w.c.On(cephtap.Writes, initWrites).Skip(3).Before(func(context.Context, cephtap.Op) { leave() }).After(landed).LoseReply()
					},
					"one shard refused, and the client gone during the removals": func(w *suspendWorld, leave func()) {
						w.c.On(cephtap.Writes, initWrites).Skip(5).Before(landed).Refuse(cephtap.EIO)
						w.c.On(cephtap.Writes, removals).Before(func(context.Context, cephtap.Op) { leave() }).Send()
					},
					"one shard timed out, having landed": func(w *suspendWorld, _ func()) {
						w.c.On(cephtap.Writes, initWrites).Skip(5).LoseReply()
					},
					"one shard timed out, never having landed": func(w *suspendWorld, _ func()) {
						w.c.On(cephtap.Writes, initWrites).Skip(5).Refuse(cephtap.ETIMEDOUT)
					},
					"the instance refused": func(w *suspendWorld, _ func()) {
						w.c.On(cephtap.Writes, instanceOfN).Refuse(cephtap.EIO)
					},
					"the client gone at the instance": func(w *suspendWorld, leave func()) {
						w.c.On(cephtap.Writes, instanceOfN).Before(func(context.Context, cephtap.Op) { leave() }).After(landed).Send()
					},
					"the entry point refused": func(w *suspendWorld, _ func()) {
						w.c.On(cephtap.Writes, w.c.At(rookMetaPool, rookRoot, "n")).Refuse(cephtap.EIO)
					},
					"the owner's list refused": func(w *suspendWorld, _ func()) {
						w.c.On(cephtap.Writes, w.ownerList()).Refuse(cephtap.EIO)
					},
					"the answer of the owner's list lost": func(w *suspendWorld, _ func()) {
						w.c.On(cephtap.Writes, w.ownerList()).LoseReply()
					},
					"the answer of the owner's list lost, with the client gone at it": func(w *suspendWorld, leave func()) {
						w.c.On(cephtap.Writes, w.ownerList()).Before(func(context.Context, cephtap.Op) { leave() }).LoseReply()
					},
				} {
					It("leaves no shard and no instance after "+what, func(ctx SpecContext) {
						w := newSuspendWorld(ctx)
						before := w.c.Objects(rookIndexPool, "")
						client, leave := context.WithCancel(ctx)
						defer leave()
						stage(w, leave)
						Expect(w.createN(client)).NotTo(Succeed())
						Expect(w.shardsOfN()).To(BeEmpty())
						Expect(w.storedOfN()).To(BeEmpty())
						Expect(w.c.Objects(rookIndexPool, "")).To(HaveLen(len(before)), "b's own")
						Expect(w.listing("n")).To(BeEmpty())
						Expect(w.createN(ctx)).To(Succeed(), "sent again")
					})
				}

				It("answers only once the shards it sent have answered and are removed", func(ctx SpecContext) {
					w := newSuspendWorld(ctx)
					release := make(chan struct{})
					w.c.On(cephtap.Writes, initWrites).After(func(context.Context, cephtap.Op) { <-release }).Send()
					w.c.On(cephtap.Writes, initWrites).Refuse(cephtap.EIO)
					done := make(chan error, 1)
					go func() { done <- w.createN(ctx) }()
					Consistently(done).WithTimeout(300 * time.Millisecond).ShouldNot(Receive())
					close(release)
					Eventually(done).WithTimeout(soon).Should(Receive(MatchError(op.ErrUnknown)), "the refused shard's error")
					Expect(w.shardsOfN()).To(BeEmpty())
				})

				It("stops waiting for a shard that never answers", func(ctx SpecContext) {
					w := newSuspendWorld(ctx)
					driver.SetSettleForTest(w.s, 200*time.Millisecond)
					g := w.c.On(cephtap.Writes, initWrites).MayNotLand().Hold()
					w.c.On(cephtap.Writes, initWrites).Refuse(cephtap.EIO)
					Expect(w.createN(ctx)).To(MatchError(op.ErrUnknown))
					Expect(g.Hits()).To(Equal(1))
					Expect(w.shardsOfN()).To(BeEmpty())
				})

				It("keeps the index, and logs the bucket's id, when the instance's write does not answer", func(ctx SpecContext) {
					w := newSuspendWorld(ctx)
					w.c.On(cephtap.Writes, instanceOfN).LoseReply()
					Expect(w.createN(ctx)).To(MatchError(op.ErrRequestTimedOut))
					stored := w.storedOfN()
					Expect(stored).To(HaveLen(1), "the instance had landed")
					id := strings.TrimPrefix(stored[0], ".bucket.meta.n:")
					Expect(w.shardsOfN()).To(HaveLen(11))
					Expect(w.logs.String()).To(ContainSubstring(`"id":"` + id + `"`))
				})
			})

			Describe("in the index of a put over a stored instance", func() {
				// put sends b's own document again.
				put := func(ctx context.Context, w *suspendWorld) error {
					GinkgoHelper()
					key := "b:" + w.rec.Info.Bucket.ID
					e, err := w.s.Get(ctx, "bucket.instance", key)
					Expect(err).NotTo(HaveOccurred())
					return w.s.Put(ctx, "bucket.instance", key, op.MetadataEntry{Data: e.Data}, op.PutMetadataOptions{})
				}
				shards := func(w *suspendWorld) []string {
					return slices.Sorted(maps.Keys(w.c.Objects(rookIndexPool, "")))
				}
				held := func(w *suspendWorld) map[string]map[string][]byte {
					all := map[string]map[string][]byte{}
					for oid, o := range w.c.Objects(rookIndexPool, "") {
						all[oid] = o.Omap
					}
					return all
				}

				It("keeps every shard that was there, with its entries, and removes the one it made, when a shard is refused", func(ctx SpecContext) {
					w := newSuspendWorld(ctx)
					all := shards(w)
					w.c.Remove(rookIndexPool, "", all[2])
					w.c.Remove(rookIndexPool, "", all[7])
					for i, oid := range shards(w) {
						seedIndexEntry(w.c, rookIndexPool, oid, entry(fmt.Sprintf("k%d", i), 1))
					}
					had := held(w)
					Expect(had).To(HaveLen(len(all) - 2))
					w.c.On(cephtap.Writes, initWrites, cephtap.Object(all[7])).Before(landed).Refuse(cephtap.EIO)
					Expect(put(ctx, w)).To(MatchError(op.ErrUnknown))
					Expect(held(w)).To(Equal(had), "neither the one made nor the refused one")
				})

				It("waits for a shard it makes while another is refused, and removes it", func(ctx SpecContext) {
					w := newSuspendWorld(ctx)
					all := shards(w)
					w.c.Remove(rookIndexPool, "", all[2])
					had := held(w)
					sent, refused := make(chan struct{}), make(chan struct{})
					w.c.On(cephtap.Writes, initWrites, cephtap.Object(all[2])).Before(func(context.Context, cephtap.Op) {
						close(sent)
						<-refused
						time.Sleep(50 * time.Millisecond)
					}).Send()
					w.c.On(cephtap.Writes, initWrites, cephtap.Object(all[7])).Before(func(context.Context, cephtap.Op) {
						<-sent
						close(refused)
					}).Refuse(cephtap.EIO)
					Expect(put(ctx, w)).To(MatchError(op.ErrUnknown))
					Expect(held(w)).To(Equal(had))
					Expect(w.logs.String()).NotTo(ContainSubstring("leaving index shards"))
				})

				DescribeTable("leaves and names a shard whose write timed out",
					func(ctx SpecContext, arm func(p cephtap.Pick), was bool) {
						w := newSuspendWorld(ctx)
						all := shards(w)
						if !was {
							w.c.Remove(rookIndexPool, "", all[2])
						}
						arm(w.c.On(cephtap.Writes, initWrites, cephtap.Object(all[2])))
						Expect(put(ctx, w)).To(MatchError(op.ErrRequestTimedOut))
						Expect(shards(w)).To(ContainElement(all[3]))
						Expect(w.logs.String()).To(MatchRegexp(`leaving index shards.*"` + all[2] + `"`))
						if was {
							Expect(shards(w)).To(Equal(all))
						}
						Expect(put(ctx, w)).To(Succeed(), "sent again")
						Expect(shards(w)).To(Equal(all))
					},
					Entry("that was there", func(p cephtap.Pick) { p.Refuse(cephtap.ETIMEDOUT) }, true),
					Entry("that landed", func(p cephtap.Pick) { p.LoseReply() }, false),
					Entry("that did not land", func(p cephtap.Pick) { p.Refuse(cephtap.ETIMEDOUT) }, false),
				)

				It("leaves a shard it made that an object's entry has reached since", func(ctx SpecContext) {
					w := newSuspendWorld(ctx)
					all := shards(w)
					w.c.Remove(rookIndexPool, "", all[2])
					w.c.On(cephtap.Writes, initWrites, cephtap.Object(all[2])).After(func(context.Context, cephtap.Op) {
						seedIndexEntry(w.c, rookIndexPool, all[2], entry("k", 1))
					}).Send()
					w.c.On(cephtap.Writes, initWrites, cephtap.Object(all[7])).Before(landed).Refuse(cephtap.EIO)
					Expect(put(ctx, w)).To(MatchError(op.ErrUnknown))
					Expect(shards(w)).To(Equal(all))
				})
			})

			It("is in its owner's list, and suspended with its owner, from its first moment, wherever its gateway stops", func(ctx SpecContext) {
				live := 0
				for n, more := 11, true; more; n++ {
					w := newSuspendWorld(ctx)
					more = w.stopped(n, func() { GinkgoWriter.Println(w.createN(ctx)) })
					if _, err := w.other.GetBucketUncached(ctx, "", "n"); err != nil {
						Expect(err).To(MatchError(op.ErrNoSuchBucket))
						Expect(w.createN(ctx)).To(Succeed(), "sent again after %d writes", n)
						Expect(w.listing("n")).To(Equal([]string{"bob"}))
						continue
					}
					live++
					Expect(w.listing("n")).To(Equal([]string{"bob"}), "after %d writes", n)
					Expect(w.suspendBob(ctx)).To(Equal("200"))
					Expect(w.bucketSuspended(ctx, "n")).To(BeTrue(), "after %d writes", n)
				}
				Expect(live).To(BeNumerically(">", 0))
			})

			It("leaves its bucket with the user an operator linked it to by its id meanwhile", func(ctx SpecContext) {
				w := newSuspendWorld(ctx)
				w.c.On(cephtap.Writes, w.c.At(rookMetaPool, rookRoot, "n")).Before(func(context.Context, cephtap.Op) {
					ents, _, _, err := w.other.ListUserBuckets(ctx, bobOwner, "n", 1)
					Expect(err).NotTo(HaveOccurred())
					if len(ents) == 0 {
						ents, _, _, err = w.other.ListUserBuckets(ctx, bobOwner, "", 10)
						Expect(err).NotTo(HaveOccurred())
					}
					b := ents[len(ents)-1].Bucket
					Expect(b.Name).To(Equal("n"))
					rec, err := w.other.GetBucketInstanceUncached(ctx, b)
					Expect(err).NotTo(HaveOccurred())
					l := op.NewLinkBucket()
					l.UID, l.Bucket, l.BucketID = meta.UserID{ID: "carol"}, "n", rec.Info.Bucket.ID
					Expect(w.run(ctx, w.other.Env(), l)).To(Succeed())
				}).Send()
				Expect(w.createN(ctx)).To(Succeed(), "the bucket of the name is the one it made")
				w.whole(ctx, meta.BucketID{Name: "n"}, carolOwner, 0)
				Expect(w.listing("n")).To(Equal([]string{"carol"}))
			})

			It("keeps the owner's own bucket listed when another creation of the name loses to it", func(ctx SpecContext) {
				w := newSuspendWorld(ctx)
				w.c.On(cephtap.Writes, w.c.At(rookMetaPool, rookRoot, "n")).Before(func(context.Context, cephtap.Op) {
					Expect(w.createN(ctx)).To(Succeed())
				}).Send()
				Expect(w.createN(ctx)).To(MatchError(op.ErrBucketAlreadyExists))
				rec, err := w.other.GetBucketUncached(ctx, "", "n")
				Expect(err).NotTo(HaveOccurred())
				ents, _, _, err := w.other.ListUserBuckets(ctx, bobOwner, "", 10)
				Expect(err).NotTo(HaveOccurred())
				ids := map[string]string{}
				for i := range ents {
					ids[ents[i].Bucket.Name] = ents[i].Bucket.ID
				}
				Expect(ids).To(HaveKeyWithValue("n", rec.Info.Bucket.ID))
				Expect(w.shardsOfN()).To(HaveLen(11), "one of the two has an index")
			})

			Describe("from its owner's list on", func() {
				for what, stage := range map[string]func(w *suspendWorld, leave cephtap.Hook){
					"as the entry point's write is sent": func(w *suspendWorld, leave cephtap.Hook) {
						w.c.On(cephtap.Writes, w.c.At(rookMetaPool, rookRoot, "n")).Before(leave).Send()
					},
					"once the entry point is written": func(w *suspendWorld, leave cephtap.Hook) {
						w.c.On(cephtap.Writes, w.c.At(rookMetaPool, rookRoot, "n")).After(leave).Send()
					},
					"as the owner's list is written": func(w *suspendWorld, leave cephtap.Hook) {
						w.c.On(cephtap.Writes, w.ownerList()).Before(leave).Send()
					},
					"once the owner's list is written": func(w *suspendWorld, leave cephtap.Hook) {
						w.c.On(cephtap.Writes, w.ownerList()).After(leave).Send()
					},
				} {
					It("lists the bucket, which a suspension then reaches, for a client that left "+what, func(ctx SpecContext) {
						w := newSuspendWorld(ctx)
						client, leave := context.WithCancel(ctx)
						defer leave()
						stage(w, func(context.Context, cephtap.Op) { leave() })
						Expect(w.createN(client)).To(Succeed())
						Expect(client.Err()).To(HaveOccurred())
						Expect(w.listing("n")).To(Equal([]string{"bob"}))
						Expect(w.suspendBob(ctx)).To(Equal("200"))
						Expect(w.bucketSuspended(ctx, "n")).To(BeTrue())
					})
				}

				It("closes a public bucket to anonymous writes with its owner's suspension, though the client hung up between the entry point and the list", func(ctx SpecContext) {
					w := newSuspendWorld(ctx)
					gone := make(chan struct{})
					env := w.s.Env()
					env.Authz, env.Metrics = authz.New(authz.DefaultConfig(rel)), op.NopMetrics{}
					handler := s3.NewHandler(env, auth.New(auth.DefaultConfig(), w.s, w.s), s3.Config{})
					var served http.Handler = http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
						if r.URL.Path == "/pub" {
							context.AfterFunc(r.Context(), func() { close(gone) })
						}
						handler.ServeHTTP(rw, r)
					})
					ended := make(chan struct{}, 9)
					srv := httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
						defer func() { ended <- struct{}{} }()
						served.ServeHTTP(rw, r)
					}))
					DeferCleanup(srv.Close)
					client, leave := context.WithCancel(ctx)
					defer leave()
					w.c.On(cephtap.Writes, w.c.At(rookMetaPool, rookRoot, "pub")).After(func(context.Context, cephtap.Op) {
						leave()
						Eventually(gone).WithTimeout(soon).Should(BeClosed(), "the server sees the client gone")
					}).Send()
					req, err := http.NewRequestWithContext(client, http.MethodPut, srv.URL+"/pub", nil)
					Expect(err).NotTo(HaveOccurred())
					req.Header.Set("X-Amz-Acl", "public-read-write")
					req.Header.Set("X-Amz-Content-Sha256", "UNSIGNED-PAYLOAD")
					Expect(v4.NewSigner().SignHTTP(ctx, aws.Credentials{AccessKeyID: "AKbob", SecretAccessKey: "SKbob"}, req, "UNSIGNED-PAYLOAD", "s3", "us-east-1", time.Now())).To(Succeed())
					resp, err := srv.Client().Do(req)
					if err == nil {
						Expect(resp.Body.Close()).To(Succeed())
						Fail("answered: " + resp.Status)
					}
					Expect(err).To(MatchError(context.Canceled))
					Eventually(ended).WithTimeout(soon).Should(Receive())

					anonymous := func() int {
						GinkgoHelper()
						req, err := http.NewRequestWithContext(ctx, http.MethodPut, srv.URL+"/pub/k", strings.NewReader("v"))
						Expect(err).NotTo(HaveOccurred())
						resp, err := srv.Client().Do(req)
						Expect(err).NotTo(HaveOccurred())
						defer resp.Body.Close() //nolint:errcheck // read to its end below
						_, err = io.Copy(io.Discard, resp.Body)
						Expect(err).NotTo(HaveOccurred())
						return resp.StatusCode
					}
					Expect(anonymous()).To(Equal(200), "the bucket is there, and public")
					Expect(w.listing("pub")).To(Equal([]string{"bob"}))
					Expect(w.suspendBob(ctx)).To(Equal("200"))
					Expect(anonymous()).To(Equal(403))
				})
			})
		})
	}
})
