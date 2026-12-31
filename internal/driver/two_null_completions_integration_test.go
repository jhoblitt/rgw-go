//go:build integration

package driver_test

import (
	"context"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	awss3 "github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/onsi/gomega/gbytes"

	"github.com/jhoblitt/rgw-go/internal/driver"
	"github.com/jhoblitt/rgw-go/internal/meta"
	"github.com/jhoblitt/rgw-go/internal/op"
	"github.com/jhoblitt/rgw-go/internal/radosclient"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephsite"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephtap"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephtest"
	"github.com/jhoblitt/rgw-go/internal/testutil/rgwpause"
)

// nullStates are the versioning a bucket has while its objects are null versions.
var nullStates = []types.BucketVersioningStatus{"", types.BucketVersioningStatusSuspended}

// ends are what ends the object of an upload that stands, by name. Each queues its
// parts for the GC.
var ends = map[string]func(ctx context.Context, w *mixedSite, g *awss3.Client, key string){
	"deleted":      removeNullVersion,
	"written over": func(ctx context.Context, _ *mixedSite, g *awss3.Client, key string) { put(ctx, g, key, "other", "") },
	"copied over": func(ctx context.Context, w *mixedSite, g *awss3.Client, key string) {
		GinkgoHelper()
		put(ctx, g, "source", "other", "")
		Expect(g.CopyObject(ctx, &awss3.CopyObjectInput{Bucket: aws.String("mixed"), Key: aws.String(key), CopySource: aws.String("mixed/source")})).Error().NotTo(HaveOccurred())
		removeNullVersion(ctx, w, g, "source")
	},
}

// movesHead matches a completion's last write to a head it answers for.
var movesHead = cephtap.Step(func(st *radosclient.SetXattrStep) bool { return st.Name == meta.AttrIDTag })

// removeNullVersion deletes key's null version, where there is one, and leaves no
// delete marker.
func removeNullVersion(ctx context.Context, w *mixedSite, g *awss3.Client, key string) {
	GinkgoHelper()
	for _, id := range listed(ctx, w.rgwGo, key) {
		Expect(g.DeleteObject(ctx, &awss3.DeleteObjectInput{Bucket: aws.String("mixed"), Key: aws.String(key), VersionId: aws.String(id)})).Error().NotTo(HaveOccurred())
	}
}

// misnamed sends a completion of u that names a part it has not, and is refused.
func misnamed(ctx context.Context, w *mixedSite, u *upload) {
	GinkgoHelper()
	wrong := *u
	wrong.parts = []types.CompletedPart{{PartNumber: aws.Int32(9), ETag: u.parts[0].ETag}}
	Expect(completeAs(ctx, &wrong, w.rgwGo).err).To(HaveOccurred())
}

// lacksAPart is that rgw-go answered 400 InvalidPart, for a part that no retry finds.
func (c completed) lacksAPart() {
	GinkgoHelper()
	Expect(statusOf(c.err)).To(Equal(http.StatusBadRequest), "%v", c.err)
	Expect(c.err).To(MatchError(ContainSubstring("InvalidPart")))
}

var _ = Describe("a completion's 200 for the null version", cephtest.CheckCluster, func() {
	for _, status := range nullStates {
		Context(fmt.Sprintf("versioning %q", status), func() {
			var w *mixedSite
			BeforeEach(func(ctx SpecContext) { w = newMixedSite(ctx, status) })
			client := func(name string) *awss3.Client {
				return map[string]*awss3.Client{"rgw-go": w.rgwGo, "radosgw": w.radosgw}[name]
			}
			metaOf := func(ctx context.Context, u *upload) string { return metaOID(w.bucket(ctx), u.key, u.id) }
			ofMeta := func(ctx context.Context, u *upload) []cephtap.Match {
				return []cephtap.Match{cephtap.Object(metaOf(ctx, u)), cephtap.Calls("obj_remove")}
			}
			headWrite := func() rgwpause.At {
				return rgwpause.At{Pool: *w.ZoneParams().PlacementPools["default-placement"].StorageClasses["STANDARD"].DataPool, Step: "setxattr user.rgw.manifest"}
			}
			metaRemoval := func(ctx context.Context, u *upload) rgwpause.At {
				return rgwpause.At{Object: metaOf(ctx, u), Step: "exec rgw.obj_remove"}
			}
			stallsAt := func(ctx context.Context, gw *rgwpause.Gateway, u *upload, at rgwpause.At) (*rgwpause.Hold, chan completed) {
				GinkgoHelper()
				hold, done, g := gw.Hold(at), make(chan completed, 1), cephtest.S3Client(gw.URL, "ALICE", "secret")
				go func() { done <- completeAs(ctx, u, g) }()
				Expect(hold.Reached(ctx)).Error().NotTo(HaveOccurred())
				return hold, done
			}
			// holds is that the object of u, answered 200 for, reads whole after the GC, and
			// that nothing stays stored once it is deleted and the upload is gone.
			holds := func(ctx context.Context, u *upload, got completed) {
				GinkgoHelper()
				Expect(got.err).NotTo(HaveOccurred())
				w.collect(ctx)
				Expect(w.fault(ctx, u, nil)).To(BeEmpty(), "the object answered 200 for")
				removeNullVersion(ctx, w, w.rgwGo, u.key)
				if w.stands(ctx, u) == http.StatusOK {
					w.lapse(ctx, u)
					Expect(abort(ctx, w.rgwGo, u)).To(Succeed())
				}
				w.collect(ctx)
				Expect(w.stored(ctx)).To(BeEmpty(), "once the object is deleted")
			}
			// standing completes u through the gateway by, and leaves the upload: a part sent
			// again before each of its removals refuses it, until the gateway gives up.
			standing := func(ctx context.Context, u *upload, by string) {
				GinkgoHelper()
				again := func() { u.send(ctx, w.rgwGo, 2, twoParts[1]) }
				var got completed
				if by == "rgw-go" {
					g, tap := w.tapped(ctx)
					arm := tap.On(ofMeta(ctx, u)...).Every().Before(func(context.Context, cephtap.Op) {
						defer GinkgoRecover()
						again()
					}).Send()
					got = completeAs(ctx, u, g)
					arm.Disarm()
				} else {
					gw := rgwpause.Start(ctx, w)
					hold, done := stallsAt(ctx, gw, u, metaRemoval(ctx, u))
					for try := range 15 { // MAX_DELETE_RETRIES
						Expect(hold.Reached(ctx)).Error().NotTo(HaveOccurred())
						again()
						last := hold
						if try < 14 {
							hold = gw.Hold(metaRemoval(ctx, u))
						}
						Expect(last.Release()).To(Succeed())
					}
					got = <-done
				}
				Expect(got.err).NotTo(HaveOccurred())
				Expect(w.stands(ctx, u)).To(Equal(http.StatusOK))
			}

			for _, gone := range []string{"deleted", "written over", "copied over"} {
				for _, by := range []string{"rgw-go", "radosgw"} {
					It(fmt.Sprintf("holds for the upload that a radosgw left standing after its own, its object %s through %s", gone, by), func(ctx SpecContext) {
						u := begin(ctx, w.rgwGo, "k", "", twoParts...)
						standing(ctx, u, "radosgw")
						ends[gone](ctx, w, client(by), "k")
						holds(ctx, u, completeAs(ctx, u, w.rgwGo))
					}, SpecTimeout(2*time.Minute))
				}
			}

			It("holds for the upload that rgw-go left standing after its own, completed again through a radosgw once its object is deleted", func(ctx SpecContext) {
				u := begin(ctx, w.rgwGo, "k", "", twoParts...)
				standing(ctx, u, "rgw-go")
				removeNullVersion(ctx, w, w.rgwGo, "k")
				Expect(statusOf(completeAs(ctx, u, w.rgwGo).err)).To(Equal(http.StatusNotFound), "rgw-go's record of its own")
				holds(ctx, u, completeAs(ctx, u, w.radosgw))
			}, SpecTimeout(2*time.Minute))

			It("holds for rgw-go's object, whose upload stood, once a radosgw completes it again", func(ctx SpecContext) {
				u := begin(ctx, w.rgwGo, "k", "", twoParts...)
				standing(ctx, u, "rgw-go")
				holds(ctx, u, completeAs(ctx, u, w.radosgw))
			}, SpecTimeout(2*time.Minute))

			for name, send := range map[string]func(u *upload) func(ctx context.Context, g *awss3.Client) error{
				"its completion": func(u *upload) func(ctx context.Context, g *awss3.Client) error {
					return func(ctx context.Context, g *awss3.Client) error { return completeAs(ctx, u, g).err }
				},
				"an abort": func(u *upload) func(ctx context.Context, g *awss3.Client) error {
					return func(ctx context.Context, g *awss3.Client) error { return abort(ctx, g, u) }
				},
			} {
				It("holds after a radosgw stopped in "+name+", before it removed the upload", func(ctx SpecContext) {
					u := begin(ctx, w.rgwGo, "k", "", twoParts...)
					w.stopped(ctx, u, send(u))
					removeNullVersion(ctx, w, w.rgwGo, "k")
					holds(ctx, u, completeAs(ctx, u, w.rgwGo))
				}, SpecTimeout(2*time.Minute))

				It("is not given after a radosgw stopped in "+name+", once the GC took a tail of a part", func(ctx SpecContext) {
					u := begin(ctx, w.rgwGo, "k", "", twoParts...)
					w.stopped(ctx, u, send(u))
					removeNullVersion(ctx, w, w.rgwGo, "k")
					w.loseTail(ctx, u)
					for range 2 {
						completeAs(ctx, u, w.rgwGo).lacksAPart()
						Expect(listed(ctx, w.rgwGo, "k")).To(BeEmpty())
					}
				}, SpecTimeout(2*time.Minute))
			}

			It("holds for the object that a radosgw stopped after, deleted once a retry finished it", func(ctx SpecContext) {
				u := begin(ctx, w.rgwGo, "k", "", twoParts...)
				w.stopped(ctx, u, func(ctx context.Context, g *awss3.Client) error { return completeAs(ctx, u, g).err })
				holds(ctx, u, completeAs(ctx, u, w.rgwGo))
			}, SpecTimeout(2*time.Minute))

			// An rgw-go stalls before one of its writes until its lock lapsed.
			for _, at := range []struct {
				name string
				at   func(ctx context.Context, u *upload) []cephtap.Match
			}{
				{"head", func(context.Context, *upload) []cephtap.Match { return []cephtap.Match{cephtap.Writes, setsManifest} }},
				{"removal of the upload", ofMeta},
			} {
				for _, does := range []string{"completes", "completes, and the GC runs", "aborts", "aborts, and the GC runs"} {
					It(fmt.Sprintf("holds, or is not given, where rgw-go stalled before its %s and a radosgw %s", at.name, does), func(ctx SpecContext) {
						g, tap := w.tapped(ctx)
						u := begin(ctx, w.rgwGo, "k", "", twoParts...)
						var second completed
						tap.On(at.at(ctx, u)...).Before(func(context.Context, cephtap.Op) {
							defer GinkgoRecover()
							w.lapse(ctx, u)
							if strings.HasPrefix(does, "aborts") {
								Expect(abort(ctx, w.radosgw, u)).To(Succeed())
							} else {
								second = completeAs(ctx, u, w.radosgw)
								Expect(second.err).NotTo(HaveOccurred())
							}
							if strings.HasSuffix(does, "the GC runs") {
								w.collect(ctx)
							}
						}).Send()
						first := completeAs(ctx, u, g)
						retry := completeAs(ctx, u, w.rgwGo)
						if first.err != nil && retry.err != nil {
							Expect(statusOf(first.err)).To(Equal(http.StatusInternalServerError))
							Expect(statusOf(retry.err)).To(Equal(http.StatusInternalServerError))
							removeNullVersion(ctx, w, w.rgwGo, "k")
							w.collect(ctx)
							Expect(w.stored(ctx)).To(BeEmpty())
							return
						}
						holds(ctx, u, completed{})
					}, SpecTimeout(2*time.Minute))
				}

				for name, step := range map[string]func(ctx context.Context, u *upload) rgwpause.At{
					"head": func(context.Context, *upload) rgwpause.At { return headWrite() }, "removal of the upload": metaRemoval,
				} {
					It(fmt.Sprintf("holds, or is not given, where rgw-go stalled before its %s and a radosgw before its %s, and goes on last", at.name, name), func(ctx SpecContext) {
						g, tap := w.tapped(ctx)
						gw := rgwpause.Start(ctx, w)
						u := begin(ctx, w.rgwGo, "k", "", twoParts...)
						var hold *rgwpause.Hold
						var done chan completed
						tap.On(at.at(ctx, u)...).Before(func(context.Context, cephtap.Op) {
							defer GinkgoRecover()
							w.lapse(ctx, u)
							hold, done = stallsAt(ctx, gw, u, step(ctx, u))
							w.lapse(ctx, u)
						}).Send()
						first := completeAs(ctx, u, g)
						if name == "head" {
							first.refused("rgw-go")
						} else {
							Expect(first.err).NotTo(HaveOccurred())
						}
						Expect(hold.Release()).To(Succeed())
						Expect((<-done).err).NotTo(HaveOccurred())
						holds(ctx, u, completeAs(ctx, u, w.rgwGo))
					}, SpecTimeout(2*time.Minute))
				}
			}

			It("holds beside a write that is left past the tag timeout, and leaves the upload for an abort, after which nothing stays", func(ctx SpecContext) {
				g, tap := w.tapped(ctx)
				u := begin(ctx, w.rgwGo, "k", "", twoParts...)
				w.stopped(ctx, u, func(ctx context.Context, g *awss3.Client) error { return completeAs(ctx, u, g).err })
				removeNullVersion(ctx, w, w.rgwGo, "k")
				lands := putting(ctx, g, tap, "k", setsManifest)
				late := w.later(ctx, 5*time.Minute)
				Expect(completeAs(ctx, u, late).err).NotTo(HaveOccurred())
				w.collect(ctx)
				w.lapse(ctx, u)
				completeAs(ctx, u, late).refused("rgw-go, once the GC took what that write's object would rest on")
				Expect(w.fault(ctx, u, nil)).To(BeEmpty())
				Expect(w.stands(ctx, u)).To(Equal(http.StatusOK))
				w.lapse(ctx, u)
				lands()
				Expect(abort(ctx, w.rgwGo, u)).To(Succeed())
				removeNullVersion(ctx, w, w.rgwGo, "k")
				w.collect(ctx)
				Expect(w.stored(ctx)).To(BeEmpty())
			}, SpecTimeout(2*time.Minute))

			It("is warned of in the log where an abort ends its upload beside a write left past the tag timeout", func(ctx SpecContext) {
				u := begin(ctx, w.rgwGo, "k", "", twoParts...)
				g, tap := w.tapped(ctx)
				tap.On(append(ofMeta(ctx, u), cephtap.Writes)...).Every().Refuse(cephtap.EIO)
				Expect(completeAs(ctx, u, g).err).NotTo(HaveOccurred())
				g, tap = w.tapped(ctx)
				lands := putting(ctx, g, tap, "k", setsManifest)
				late, logs := w.later(ctx, 5*time.Minute), gbytes.NewBuffer()
				w.lapse(ctx, u)
				Expect(completeAs(ctx, u, late).err).NotTo(HaveOccurred(), "which gives the object references of its own")
				Expect(w.stands(ctx, u)).To(Equal(http.StatusOK))
				w.lapse(ctx, u)
				DeferCleanup(driver.CaptureLog(logs))
				Expect(abort(ctx, late, u)).To(Succeed())
				Expect(string(logs.Contents())).To(ContainSubstring(`its parts may stay stored once the object is deleted","bucket":"mixed","key":"k","upload":"` + u.id + `"`))
				lands()
			}, SpecTimeout(2*time.Minute))

			It("is not given while another write that may replace the object is under way", func(ctx SpecContext) {
				g, tap := w.tapped(ctx)
				u := begin(ctx, w.rgwGo, "k", "", twoParts...)
				w.stopped(ctx, u, func(ctx context.Context, g *awss3.Client) error { return completeAs(ctx, u, g).err })
				lands := putting(ctx, g, tap, "k", setsManifest)
				completeAs(ctx, u, w.rgwGo).refused("rgw-go")
				Expect(w.stands(ctx, u)).To(Equal(http.StatusOK))
				lands()
				holds(ctx, u, completeAs(ctx, u, w.rgwGo))
			}, SpecTimeout(2*time.Minute))

			// The key has an object that a client was answered 200 for, and an upload whose
			// parts a radosgw's abort queued before it stopped.
			abortedOver := func(ctx context.Context) *upload {
				GinkgoHelper()
				put(ctx, w.rgwGo, "k", "old", "")
				u := begin(ctx, w.rgwGo, "k", "", twoParts...)
				w.stopped(ctx, u, func(ctx context.Context, g *awss3.Client) error { return abort(ctx, g, u) })
				return u
			}
			// kept is that the key still has that object.
			kept := func(ctx context.Context) {
				GinkgoHelper()
				w.collect(ctx)
				Expect(w.fault(ctx, &upload{key: "k", body: "old"}, nil)).To(BeEmpty(), "the object from before")
				Expect(listed(ctx, w.rgwGo, "k")).To(HaveLen(1))
			}
			// ends is that an abort ends u, and that nothing stays stored with the object
			// deleted.
			ends := func(ctx context.Context, u *upload) {
				GinkgoHelper()
				Expect(abort(ctx, w.rgwGo, u)).To(Succeed())
				removeNullVersion(ctx, w, w.rgwGo, "k")
				w.collect(ctx)
				Expect(w.stored(ctx)).To(BeEmpty())
			}

			It("holds, over an earlier object, where the GC runs between the completion's look at the parts and its head", func(ctx SpecContext) {
				u := abortedOver(ctx)
				g, tap := w.tapped(ctx)
				tap.On(cephtap.Writes, setsManifest).Before(func(context.Context, cephtap.Op) {
					defer GinkgoRecover()
					w.collect(ctx)
				}).Send()
				holds(ctx, u, completeAs(ctx, u, g))
			}, SpecTimeout(2*time.Minute))

			It("is not given, and the earlier object stays, where the GC runs before the completion has the parts", func(ctx SpecContext) {
				u := abortedOver(ctx)
				g, tap := w.tapped(ctx)
				tap.On(cephtap.Writes, cephtap.Calls("get")).Before(func(context.Context, cephtap.Op) {
					defer GinkgoRecover()
					w.collect(ctx)
				}).Send()
				completeAs(ctx, u, g).lacksAPart()
				kept(ctx)
				_, err := w.radosgw.UploadPart(ctx, &awss3.UploadPartInput{Bucket: aws.String("mixed"), Key: aws.String("k"), UploadId: aws.String(u.id), PartNumber: aws.Int32(1), Body: strings.NewReader("a")})
				Expect(statusOf(err)).To(Equal(http.StatusConflict), "a radosgw, sent a part that is wholly gone: %v", err)
				for n := range u.parts {
					u = w.resend(ctx, u, n+1)
				}
				holds(ctx, u, completeAs(ctx, u, w.rgwGo))
			}, SpecTimeout(2*time.Minute))

			It("is not given, and the earlier object stays, where a part lost a tail after a completion that was refused", func(ctx SpecContext) {
				put(ctx, w.rgwGo, "k", "old", "")
				u := begin(ctx, w.rgwGo, "k", "", twoParts...)
				misnamed(ctx, w, u)
				w.loseTail(ctx, u)
				for range 2 {
					completeAs(ctx, u, w.rgwGo).lacksAPart()
				}
				kept(ctx)
				u = w.resend(ctx, u, 1)
				holds(ctx, u, completeAs(ctx, u, w.rgwGo))
			}, SpecTimeout(2*time.Minute))

			It("is not given, and the earlier object stays, where the first completion stalled past its lock before its head, and a radosgw stopped in an abort", func(ctx SpecContext) {
				put(ctx, w.rgwGo, "k", "old", "")
				u := begin(ctx, w.rgwGo, "k", "", twoParts...)
				g, tap := w.tapped(ctx)
				tap.On(cephtap.Writes, setsManifest).Before(func(context.Context, cephtap.Op) {
					defer GinkgoRecover()
					w.lapse(ctx, u)
					w.stopped(ctx, u, func(ctx context.Context, g *awss3.Client) error { return abort(ctx, g, u) })
					w.collect(ctx)
				}).Send()
				completeAs(ctx, u, g).lacksAPart()
				kept(ctx)
				ends(ctx, u)
			}, SpecTimeout(2*time.Minute))

			for _, by := range []string{"rgw-go", "radosgw"} {
				It("is not given, and the earlier object stays, where a "+by+" aborts the upload while a first completion that lost its lock takes the parts", func(ctx SpecContext) {
					put(ctx, w.rgwGo, "k", "old", "")
					u := begin(ctx, w.rgwGo, "k", "", twoParts...)
					g, tap := w.tapped(ctx)
					// The write that takes no object to be there is refused, and the next one,
					// which has read it, finds the lock lapsed.
					tap.On(cephtap.Writes, setsManifest).After(func(context.Context, cephtap.Op) {
						defer GinkgoRecover()
						w.lapse(ctx, u)
					}).Send()
					tap.On(cephtap.Writes, cephtap.Calls("get")).Before(func(context.Context, cephtap.Op) {
						defer GinkgoRecover()
						w.lapse(ctx, u)
						Expect(abort(ctx, client(by), u)).To(Succeed())
					}).Send()
					completeAs(ctx, u, g).refused("rgw-go")
					kept(ctx)
					removeNullVersion(ctx, w, w.rgwGo, "k")
					w.collect(ctx)
					Expect(w.stored(ctx)).To(BeEmpty())
				}, SpecTimeout(2*time.Minute))
			}

			for name, taken := range map[string]func(ctx context.Context, u *upload){
				"ended by an rgw-go": func(ctx context.Context, u *upload) { Expect(abort(ctx, w.rgwGo, u)).To(Succeed()) },
				"ended by a radosgw": func(ctx context.Context, u *upload) { Expect(abort(ctx, w.radosgw, u)).To(Succeed()) },
				"locked by another": func(ctx context.Context, u *upload) {
					Expect(w.uploads(ctx).LockExclusive(ctx, metaOf(ctx, u), "RGWCompleteMultipart", "another", "", 10*time.Minute, 0)).To(Succeed())
				},
			} {
				It("is not given, and no part is called missing, where one is gone of an upload that is "+name+" meanwhile", func(ctx SpecContext) {
					put(ctx, w.rgwGo, "k", "old", "")
					u := begin(ctx, w.rgwGo, "k", "", twoParts...)
					misnamed(ctx, w, u)
					w.loseTail(ctx, u)
					g, tap := w.tapped(ctx)
					tap.On(cephtap.Writes, cephtap.Calls("get")).Before(func(context.Context, cephtap.Op) {
						defer GinkgoRecover()
						w.lapse(ctx, u)
						taken(ctx, u)
					}).Send()
					completeAs(ctx, u, g).refused("rgw-go")
					kept(ctx)
				}, SpecTimeout(2*time.Minute))
			}

			It("leaves the object whole whose head write had no answer, though a radosgw aborts the upload", func(ctx SpecContext) {
				u := begin(ctx, w.rgwGo, "k", "", twoParts...)
				misnamed(ctx, w, u)
				g, tap := w.tapped(ctx)
				tap.On(cephtap.Writes, setsManifest).LoseReply()
				Expect(completeAs(ctx, u, g).err).To(HaveOccurred())
				w.lapse(ctx, u)
				Expect(abort(ctx, w.radosgw, u)).To(Succeed())
				w.collect(ctx)
				Expect(w.fault(ctx, u, nil)).To(BeEmpty())
				removeNullVersion(ctx, w, w.rgwGo, "k")
				w.collect(ctx)
				Expect(w.stored(ctx)).To(BeEmpty())
			}, SpecTimeout(2*time.Minute))

			It("is given for the object that a radosgw stores while the completion waits for it, and writes none of its own", func(ctx SpecContext) {
				u := begin(ctx, w.rgwGo, "k", "", twoParts...)
				gw := rgwpause.Start(ctx, w)
				landing, done := stallsAt(ctx, gw, u, headWrite())
				removing := gw.Hold(metaRemoval(ctx, u))
				w.lapse(ctx, u)
				g, tap := w.tapped(ctx)
				heads := tap.Record(cephtap.Writes, setsManifest)
				given := tap.Record(cephtap.Writes, cephtap.Calls("get"), func(op cephtap.Op) bool { return strings.Contains(op.OID, u.id) })
				// The first list is of the key's versions. The second reads the shard's header, for
				// the tag timeout, once the heads were read, and before the wait.
				tap.On(cephtap.Reads, cephtap.Calls("bucket_list")).Skip(1).After(func(context.Context, cephtap.Op) {
					defer GinkgoRecover()
					Expect(landing.Release()).To(Succeed())
					Expect(removing.Reached(ctx)).Error().NotTo(HaveOccurred())
				}).Send()
				got := completeAs(ctx, u, g)
				Expect(heads.Ops()).To(BeEmpty())
				Expect(given.Ops()).To(HaveLen(4), "two objects of each part, for that object alone")
				Expect(removing.Release()).To(Succeed())
				<-done
				holds(ctx, u, got)
			}, SpecTimeout(2*time.Minute))

			for _, over := range []string{"", "old"} {
				for _, by := range []string{"rgw-go", "radosgw"} {
					It(fmt.Sprintf("is not given, and leaves nothing stored, where a %s aborts the upload before the head of a completion that is not its first, over %q", by, over), func(ctx SpecContext) {
						if over != "" {
							put(ctx, w.rgwGo, "k", over, "")
						}
						u := begin(ctx, w.rgwGo, "k", "", twoParts...)
						misnamed(ctx, w, u)
						g, tap := w.tapped(ctx)
						tap.On(cephtap.Writes, setsManifest).Before(func(context.Context, cephtap.Op) {
							defer GinkgoRecover()
							w.lapse(ctx, u)
							Expect(abort(ctx, client(by), u)).To(Succeed())
						}).Send()
						Expect(statusOf(completeAs(ctx, u, g).err)).To(Equal(http.StatusInternalServerError))
						if over != "" {
							Expect(w.fault(ctx, &upload{key: "k", body: over}, nil)).To(BeEmpty(), "the object from before")
						}
						removeNullVersion(ctx, w, w.rgwGo, "k")
						w.collect(ctx)
						Expect(w.stored(ctx)).To(BeEmpty())
					}, SpecTimeout(2*time.Minute))
				}
			}

			It("leaves nothing stored after an abort, where rgw-go stopped between the parts and its head", func(ctx SpecContext) {
				u := begin(ctx, w.rgwGo, "k", "", twoParts...)
				misnamed(ctx, w, u)
				g, tap := w.tapped(ctx)
				tap.On(cephtap.Writes, setsManifest).Before(func(context.Context, cephtap.Op) {
					defer GinkgoRecover()
					tap.On(cephtap.Writes).Every().Refuse(cephtap.EIO)
				}).Refuse(cephtap.EIO)
				Expect(completeAs(ctx, u, g).err).To(HaveOccurred())
				w.lapse(ctx, u)
				Expect(abort(ctx, w.rgwGo, u)).To(Succeed())
				w.collect(ctx)
				Expect(w.stored(ctx)).To(BeEmpty())
			}, SpecTimeout(2*time.Minute))

			It("is not given by a retry where a part of the object that it finds is gone, and an abort ends the upload", func(ctx SpecContext) {
				u := begin(ctx, w.rgwGo, "k", "", twoParts...)
				w.stopped(ctx, u, func(ctx context.Context, g *awss3.Client) error { return completeAs(ctx, u, g).err })
				w.loseTail(ctx, u)
				for range 2 {
					completeAs(ctx, u, w.rgwGo).lacksAPart()
				}
				Expect(abort(ctx, w.radosgw, u)).To(Succeed())
			}, SpecTimeout(2*time.Minute))

			// atRemoval completes u, the first to, through an rgw-go that stalls past its lock
			// before it removes the upload, while during runs.
			atRemoval := func(ctx context.Context, u *upload, g *awss3.Client, tap *cephtap.Tap, during func()) completed {
				GinkgoHelper()
				tap.On(append(ofMeta(ctx, u), cephtap.Writes)...).Before(func(context.Context, cephtap.Op) {
					defer GinkgoRecover()
					w.lapse(ctx, u)
					during()
				}).Send()
				return completeAs(ctx, u, g)
			}

			It("is not given where a part went from under its object, which goes with its record and from the quota, and is once that is sent again", func(ctx SpecContext) {
				g, tap, s := w.tappedStore(ctx)
				rec := *w.bucket(ctx)
				rec.Info.Quota = meta.Quota{Enabled: true, MaxSize: -1, MaxObjects: -1}
				Expect(s.CheckQuota(ctx, &rec, rec.Info.Owner, 0, 0)).To(Succeed(), "which fills the cache")
				count := func() int64 { return int64(driver.CachedBucketStatsForTest(s, &rec).NumObjects) } //nolint:gosec // a few
				u := begin(ctx, g, "k", "", twoParts...)
				before := count()
				atRemoval(ctx, u, g, tap, func() { w.loseTail(ctx, u) }).lacksAPart()
				Expect(listed(ctx, w.rgwGo, "k")).To(BeEmpty())
				Expect(count()).To(Equal(before))
				u = w.resend(ctx, u, 1)
				holds(ctx, u, completeAs(ctx, u, w.rgwGo))
			}, SpecTimeout(2*time.Minute))

			It("leaves its object where a retry answered 200 for that meanwhile, though a part is gone since", func(ctx SpecContext) {
				g, tap := w.tapped(ctx)
				u := begin(ctx, w.rgwGo, "k", "", twoParts...)
				atRemoval(ctx, u, g, tap, func() {
					Expect(completeAs(ctx, u, w.rgwGo).err).NotTo(HaveOccurred())
					w.lose(ctx, w.partObject(ctx, u, 1, 0))
				}).refused("rgw-go")
				Expect(w.stat(ctx, "k").Size).To(BeEquivalentTo(len(u.body)))
			}, SpecTimeout(2*time.Minute))

			It("leaves nothing stored of the object that an abort kept, a part of which is gone, once that is deleted", func(ctx SpecContext) {
				g, tap := w.tapped(ctx)
				u := begin(ctx, w.rgwGo, "k", "", twoParts...)
				atRemoval(ctx, u, g, tap, func() {
					Expect(abort(ctx, w.rgwGo, u)).To(Succeed())
					w.loseTail(ctx, u)
				}).refused("rgw-go")
				removeNullVersion(ctx, w, w.rgwGo, "k")
				w.collect(ctx)
				Expect(w.stored(ctx)).To(BeEmpty())
			}, SpecTimeout(2*time.Minute))

			for _, by := range []string{"rgw-go", "radosgw"} {
				It("holds for the object that a "+by+" left with its upload, beside a write left past the tag timeout, and leaves the upload for that", func(ctx SpecContext) {
					u := begin(ctx, w.rgwGo, "k", "", twoParts...)
					if by == "rgw-go" {
						g, tap := w.tapped(ctx)
						tap.On(append(ofMeta(ctx, u), cephtap.Writes)...).Every().Refuse(cephtap.EIO)
						Expect(completeAs(ctx, u, g).err).NotTo(HaveOccurred())
					} else {
						w.stopped(ctx, u, func(ctx context.Context, g *awss3.Client) error { return completeAs(ctx, u, g).err })
					}
					g, tap := w.tapped(ctx)
					lands := putting(ctx, g, tap, "k", setsManifest)
					w.lapse(ctx, u)
					Expect(completeAs(ctx, u, w.later(ctx, 5*time.Minute)).err).NotTo(HaveOccurred())
					Expect(w.stands(ctx, u)).To(Equal(http.StatusOK))
					w.collect(ctx)
					Expect(w.fault(ctx, u, nil)).To(BeEmpty())
					lands()
					w.lapse(ctx, u)
					Expect(abort(ctx, w.rgwGo, u)).To(Succeed())
					removeNullVersion(ctx, w, w.rgwGo, "k")
					w.collect(ctx)
					Expect(w.stored(ctx)).To(BeEmpty())
				}, SpecTimeout(2*time.Minute))
			}

			It("leaves the parts' first reference to a radosgw's write left past the tag timeout, once another radosgw ended the upload", func(ctx SpecContext) {
				u := begin(ctx, w.rgwGo, "k", "", twoParts...)
				late, done := stallsAt(ctx, rgwpause.Start(ctx, w), u, headWrite())
				w.lapse(ctx, u)
				Expect(completeAs(ctx, u, w.radosgw).err).NotTo(HaveOccurred())
				Expect(completeAs(ctx, u, w.later(ctx, 5*time.Minute)).err).NotTo(HaveOccurred())
				w.collect(ctx)
				Expect(late.Release()).To(Succeed())
				<-done
				holds(ctx, u, completed{})
			}, SpecTimeout(2*time.Minute))

			It("tells the version of the head that it answers for", func(ctx SpecContext) {
				u := begin(ctx, w.rgwGo, "k", "", twoParts...)
				up := &op.Upload{Bucket: w.bucket(ctx), Key: meta.ObjKey{Name: "k"}, ID: u.id}
				if status != "" {
					up.Key.Instance = meta.NullInstance
				}
				var parts []op.CompletePart
				for _, p := range u.parts {
					parts = append(parts, op.CompletePart{Number: int(*p.PartNumber), ETag: strings.Trim(*p.ETag, `"`)})
				}
				w.stopped(ctx, u, func(ctx context.Context, g *awss3.Client) error { return completeAs(ctx, u, g).err })
				for range 2 { // the second finds the upload gone
					got, err := w.Complete(ctx, up, parts)
					Expect(err).NotTo(HaveOccurred())
					Expect(got.Epoch).To(Equal(w.stat(ctx, "k").Epoch))
				}
			}, SpecTimeout(2*time.Minute))

			It("is given again once a client tagged the object", func(ctx SpecContext) {
				u := begin(ctx, w.rgwGo, "k", "", twoParts...)
				g, tap := w.tapped(ctx)
				Expect(completeAs(ctx, u, w.rgwGo).err).NotTo(HaveOccurred())
				tap.On(cephtap.Writes, movesHead).Before(func(context.Context, cephtap.Op) {
					defer GinkgoRecover()
					Expect(clientChanges["tagged"](ctx, w.rgwGo, "k", "null")).To(Succeed())
				}).Send()
				holds(ctx, u, completeAs(ctx, u, g))
			}, SpecTimeout(2*time.Minute))

			It("leaves nothing stored where the object is deleted while the completion sent again asks for it", func(ctx SpecContext) {
				u := begin(ctx, w.rgwGo, "k", "", twoParts...)
				g, tap := w.tapped(ctx)
				Expect(completeAs(ctx, u, w.rgwGo).err).NotTo(HaveOccurred())
				tap.On(cephtap.Writes, movesHead).Before(func(context.Context, cephtap.Op) {
					defer GinkgoRecover()
					removeNullVersion(ctx, w, w.rgwGo, "k")
				}).Send()
				completeAs(ctx, u, g).refused("rgw-go")
				w.collect(ctx)
				Expect(w.stored(ctx)).To(BeEmpty())
			}, SpecTimeout(2*time.Minute))

			It("is not given where the removal of the upload failed after a first completion that was refused, and is by the next", func(ctx SpecContext) {
				u := begin(ctx, w.rgwGo, "k", "", twoParts...)
				misnamed(ctx, w, u)
				g, tap := w.tapped(ctx)
				failed := tap.On(append(ofMeta(ctx, u), cephtap.Writes)...).Every().Refuse(cephtap.EIO)
				completeAs(ctx, u, g).refused("rgw-go")
				Expect(failed.Hits()).NotTo(BeZero())
				Expect(w.stands(ctx, u)).To(Equal(http.StatusOK))
				holds(ctx, u, completeAs(ctx, u, w.rgwGo))
			}, SpecTimeout(2*time.Minute))

			It("leaves nothing stored of an object whose upload is aborted while it stands, once that is deleted", func(ctx SpecContext) {
				u := begin(ctx, w.rgwGo, "k", "", twoParts...)
				g, tap := w.tapped(ctx)
				tap.On(append(ofMeta(ctx, u), cephtap.Writes)...).Every().Refuse(cephtap.EIO)
				Expect(completeAs(ctx, u, g).err).NotTo(HaveOccurred())
				w.lapse(ctx, u)
				Expect(abort(ctx, w.rgwGo, u)).To(Succeed())
				w.collect(ctx)
				Expect(w.fault(ctx, u, nil)).To(BeEmpty())
				removeNullVersion(ctx, w, w.rgwGo, "k")
				w.collect(ctx)
				Expect(w.stored(ctx)).To(BeEmpty())
			}, SpecTimeout(2*time.Minute))

			It("leaves nothing stored of an object of other parts that a radosgw put in the place of its own, once that is deleted", func(ctx SpecContext) {
				u := begin(ctx, w.rgwGo, "k", "", twoParts...)
				g, tap := w.tapped(ctx)
				var other *upload
				tap.On(append(ofMeta(ctx, u), cephtap.Writes)...).Before(func(context.Context, cephtap.Op) {
					defer GinkgoRecover()
					w.lapse(ctx, u)
					other = w.resend(ctx, u, 2)
					Expect(completeAs(ctx, other, w.radosgw).err).NotTo(HaveOccurred())
				}).Send()
				completeAs(ctx, u, g)
				Expect(other).NotTo(BeNil())
				holds(ctx, other, completed{})
			}, SpecTimeout(2*time.Minute))

			It("leaves nothing stored of the parts that it alone names, where a radosgw that stops put an object of others in its place", func(ctx SpecContext) {
				u := begin(ctx, w.rgwGo, "k", "", twoParts...)
				gw := rgwpause.Start(ctx, w)
				g, tap := w.tapped(ctx)
				var other *upload
				tap.On(append(ofMeta(ctx, u), cephtap.Writes)...).Before(func(context.Context, cephtap.Op) {
					defer GinkgoRecover()
					w.lapse(ctx, u)
					other = w.resend(ctx, u, 2)
					stallsAt(ctx, gw, other, metaRemoval(ctx, u))
					gw.Kill()
					w.lapse(ctx, u)
				}).Send()
				completeAs(ctx, u, g)
				Expect(other).NotTo(BeNil())
				holds(ctx, other, completed{})
			}, SpecTimeout(2*time.Minute))

			It("waits for no more than the writes it met, beside PUTs of the key", func(ctx SpecContext) {
				u := begin(ctx, w.rgwGo, "k", "", twoParts...)
				misnamed(ctx, w, u)
				stop, cancel := context.WithCancel(ctx)
				done := make(chan struct{})
				const writers = 4
				for i := range writers {
					go func() {
						defer func() { done <- struct{}{} }()
						for stop.Err() == nil {
							_, _ = client([]string{"rgw-go", "radosgw"}[i%2]).PutObject(stop, &awss3.PutObjectInput{Bucket: aws.String("mixed"), Key: aws.String("k"), Body: strings.NewReader("x")}) //nolint:errcheck // the end of the spec cancels it
						}
					}()
				}
				got := completeAs(ctx, u, w.rgwGo)
				cancel()
				for range writers {
					<-done
				}
				// The OLH of a suspended bucket's key may keep changing for too long, a 503.
				Expect(statusOf(got.err)).NotTo(Equal(http.StatusInternalServerError), "%v", got.err)
			}, SpecTimeout(2*time.Minute))

			It("costs the first completion nothing, and one sent again a reference to each object of the parts, once", func(ctx SpecContext) {
				g, tap := w.tapped(ctx)
				u := begin(ctx, w.rgwGo, "k", "", twoParts...)
				given := tap.Record(cephtap.Writes, cephtap.Calls("get"), func(op cephtap.Op) bool { return strings.Contains(op.OID, u.id) })
				Expect(completeAs(ctx, u, g).err).NotTo(HaveOccurred())
				Expect(given.Ops()).To(BeEmpty())
				got, writes := costs(ctx, u, g, tap, 3)
				for _, c := range got {
					Expect(c.err).NotTo(HaveOccurred())
				}
				Expect(given.Ops()).To(HaveLen(4), "two objects of each part")
				Expect(writes[1:]).To(HaveEach(2), "the lock's and the head's")
				read := tap.Record(cephtap.Reads, func(op cephtap.Op) bool { return strings.Contains(op.OID, u.id) && op.OID != metaOf(ctx, u) })
				last := completeAs(ctx, u, g)
				Expect(read.Ops()).To(HaveLen(1), "one part's references")
				holds(ctx, u, last)
			}, SpecTimeout(2*time.Minute))
		})
	}

	It("reads each other version of the key once, however long a write is under way", func(ctx SpecContext) {
		const versions = 40
		w := newMixedSite(ctx, types.BucketVersioningStatusEnabled)
		for range versions {
			put(ctx, w.rgwGo, "k", "x", "")
		}
		w.version(ctx, types.BucketVersioningStatusSuspended)
		u := begin(ctx, w.rgwGo, "k", "", twoParts...)
		misnamed(ctx, w, u)
		p, ptap := w.tapped(ctx)
		lands := putting(ctx, p, ptap, "k", setsManifest)
		g, tap := w.tapped(ctx)
		read := tap.Record(cephtap.Reads)
		completeAs(ctx, u, g).refused("rgw-go")
		Expect(len(read.Ops())).To(BeNumerically("<", 3*versions), "ten looks at the write among them")
		lands()
	}, SpecTimeout(2*time.Minute))

	It("holds on an indexless bucket, beside a radosgw's write that nothing shows", func(ctx SpecContext) {
		w := newMixedSite(ctx, "", func(c *cephsite.Config) {
			pools := c.Params.PlacementPools["default-placement"]
			pools.IndexType = uint8(meta.IndexIndexless)
			c.Params.PlacementPools["default-placement"] = pools
		})
		u := begin(ctx, w.rgwGo, "k", "", twoParts...)
		gw := rgwpause.Start(ctx, w)
		late := gw.Hold(rgwpause.At{Object: w.bucket(ctx).Info.Bucket.Marker + "_k", Step: "setxattr user.rgw.manifest"})
		done := make(chan completed, 1)
		go func() { done <- completeAs(ctx, u, cephtest.S3Client(gw.URL, "ALICE", "secret")) }()
		Expect(late.Reached(ctx)).Error().NotTo(HaveOccurred())
		w.lapse(ctx, u)
		for range 2 { // the second finds the upload gone
			Expect(completeAs(ctx, u, w.rgwGo).err).NotTo(HaveOccurred())
		}
		Expect(late.Release()).To(Succeed())
		<-done
		w.collect(ctx)
		Expect(w.fault(ctx, u, nil)).To(BeEmpty())
		remove(ctx, w.rgwGo, "k")
		w.collect(ctx)
		Expect(w.stored(ctx)).To(BeEmpty(), "the radosgw's object took the parts' first reference")

		g, tap := w.tapped(ctx)
		u = begin(ctx, w.rgwGo, "k", "", twoParts...)
		costs(ctx, u, g, tap, 2)
		read := tap.Record(cephtap.Reads, func(op cephtap.Op) bool { return !strings.HasSuffix(op.Pool.Name, ".meta") })
		_, writes := costs(ctx, u, g, tap, 1)
		Expect(writes).To(HaveExactElements(2), "the lock's and the head's")
		Expect(read.Ops()).To(HaveLen(2), "the object and one part's references")
	}, SpecTimeout(2*time.Minute))
})
