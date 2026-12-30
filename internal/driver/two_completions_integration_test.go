//go:build integration

package driver_test

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	awss3 "github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jhoblitt/rgw-go/internal/cephconf"
	"github.com/jhoblitt/rgw-go/internal/cls/refcount"
	"github.com/jhoblitt/rgw-go/internal/driver"
	"github.com/jhoblitt/rgw-go/internal/meta"
	"github.com/jhoblitt/rgw-go/internal/radosclient"
	"github.com/jhoblitt/rgw-go/internal/radosclient/goceph"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephlink"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephsite"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephtap"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephtest"
	"github.com/jhoblitt/rgw-go/internal/testutil/rgwpause"
)

// later is a client of another rgw-go on the site, whose clock is ahead of the
// host's.
func (w *mixedSite) later(ctx context.Context, ahead time.Duration) *awss3.Client {
	GinkgoHelper()
	cfg := cephlink.Config()
	cfg.Args = w.Args()
	c, err := goceph.Connect(ctx, cfg)
	Expect(err).NotTo(HaveOccurred())
	DeferCleanup(c.Close)
	s, err := driver.Open(ctx, c, cephconf.NewOptions(c), driver.Options{})
	Expect(err).NotTo(HaveOccurred())
	DeferCleanup(s.Close)
	driver.SetClock(s, func() time.Time { return time.Now().Add(ahead) })
	return serve(s)
}

// lapseIfThere is lapse for an upload that may be gone.
func (w *mixedSite) lapseIfThere(ctx context.Context, u *upload) {
	GinkgoHelper()
	if _, err := w.uploads(ctx).ListLockers(ctx, metaOID(w.bucket(ctx), u.key, u.id), "RGWCompleteMultipart"); !errors.Is(err, radosclient.ErrNotFound) {
		w.lapse(ctx, u)
	}
}

// completed is a completion's: the id of its version, or an error.
type completed struct {
	version *string
	err     error
}

func completeAs(ctx context.Context, u *upload, g *awss3.Client) completed {
	out, err := u.complete(ctx, g)
	if err != nil {
		return completed{err: err}
	}
	return completed{version: out.VersionId}
}

// listed is the ids of key's versions and delete markers, as g lists them.
func listed(ctx context.Context, g *awss3.Client, key string) []string {
	GinkgoHelper()
	out, err := g.ListObjectVersions(ctx, &awss3.ListObjectVersionsInput{Bucket: aws.String("mixed"), Prefix: aws.String(key)})
	Expect(err).NotTo(HaveOccurred())
	var ids []string
	for _, v := range out.Versions {
		ids = append(ids, aws.ToString(v.VersionId))
	}
	for _, v := range out.DeleteMarkers {
		ids = append(ids, aws.ToString(v.VersionId))
	}
	return ids
}

// partChanges are the first three of uploadChanges, by name.
var partChanges = map[string]func(ctx context.Context, w *mixedSite, u *upload) *upload{
	"part 2 sent again": func(ctx context.Context, w *mixedSite, u *upload) *upload { return w.resend(ctx, u, 2) },
	"part 3 added":      func(ctx context.Context, w *mixedSite, u *upload) *upload { return w.resend(ctx, u, 3) },
	"the same parts":    func(_ context.Context, _ *mixedSite, u *upload) *upload { return u },
}

// clientChanges are what a client may do to a version it saw listed, by name.
var clientChanges = map[string]func(ctx context.Context, g *awss3.Client, key, id string) error{
	"tagged": func(ctx context.Context, g *awss3.Client, key, id string) error {
		_, err := g.PutObjectTagging(ctx, &awss3.PutObjectTaggingInput{
			Bucket: aws.String("mixed"), Key: aws.String(key), VersionId: aws.String(id),
			Tagging: &types.Tagging{TagSet: []types.Tag{{Key: aws.String("a"), Value: aws.String("b")}}},
		})
		return err
	},
	"gave an ACL to": func(ctx context.Context, g *awss3.Client, key, id string) error {
		_, err := g.PutObjectAcl(ctx, &awss3.PutObjectAclInput{
			Bucket: aws.String("mixed"), Key: aws.String(key), VersionId: aws.String(id), ACL: types.ObjectCannedACLPublicRead,
		})
		return err
	},
	"put a GOVERNANCE retention on": func(ctx context.Context, g *awss3.Client, key, id string) error {
		return retain(ctx, g, key, id, types.ObjectLockRetentionModeGovernance)
	},
	"put a COMPLIANCE retention on": func(ctx context.Context, g *awss3.Client, key, id string) error {
		return retain(ctx, g, key, id, types.ObjectLockRetentionModeCompliance)
	},
	"put a legal hold on": func(ctx context.Context, g *awss3.Client, key, id string) error {
		_, err := g.PutObjectLegalHold(ctx, &awss3.PutObjectLegalHoldInput{
			Bucket: aws.String("mixed"), Key: aws.String(key), VersionId: aws.String(id), LegalHold: &types.ObjectLockLegalHold{Status: types.ObjectLockLegalHoldStatusOn},
		})
		return err
	},
}

func retain(ctx context.Context, g *awss3.Client, key, id string, mode types.ObjectLockRetentionMode) error {
	_, err := g.PutObjectRetention(ctx, &awss3.PutObjectRetentionInput{
		Bucket: aws.String("mixed"), Key: aws.String(key), VersionId: aws.String(id),
		Retention: &types.ObjectLockRetention{Mode: mode, RetainUntilDate: aws.Time(time.Now().Add(24 * time.Hour))},
	})
	return err
}

// uploadLocks are the locks an upload can give its object, by name.
var uploadLocks = map[string]func(in *awss3.CreateMultipartUploadInput){
	"a GOVERNANCE retention": func(in *awss3.CreateMultipartUploadInput) {
		in.ObjectLockMode, in.ObjectLockRetainUntilDate = types.ObjectLockModeGovernance, aws.Time(time.Now().Add(24*time.Hour))
	},
	"a COMPLIANCE retention": func(in *awss3.CreateMultipartUploadInput) {
		in.ObjectLockMode, in.ObjectLockRetainUntilDate = types.ObjectLockModeCompliance, aws.Time(time.Now().Add(24*time.Hour))
	},
	"a legal hold": func(in *awss3.CreateMultipartUploadInput) {
		in.ObjectLockLegalHoldStatus = types.ObjectLockLegalHoldStatusOn
	},
}

// unlearned are what a stalled rgw-go may not learn of its upload, by name: a
// refusal of the request that asks for it, once.
var unlearned = map[string]func(tap *cephtap.Tap, on cephtap.Match){
	"who holds the upload": func(tap *cephtap.Tap, on cephtap.Match) {
		tap.On(cephtap.Reads, on, cephtap.Has[*radosclient.GetXattrsStep]).Refuse(cephtap.EIO)
	},
	"whether its lock stands, at the last ask": func(tap *cephtap.Tap, on cephtap.Match) {
		tap.On(cephtap.Writes, on, cephtap.Calls("lock")).Skip(9).LoseReply()
	},
}

func abort(ctx context.Context, g *awss3.Client, u *upload) error {
	_, err := g.AbortMultipartUpload(ctx, &awss3.AbortMultipartUploadInput{Bucket: aws.String("mixed"), Key: aws.String(u.key), UploadId: aws.String(u.id)})
	return err
}

// stands is the status ListParts answers for u.
func (w *mixedSite) stands(ctx context.Context, u *upload) int {
	if _, err := w.rgwGo.ListParts(ctx, &awss3.ListPartsInput{Bucket: aws.String("mixed"), Key: aws.String(u.key), UploadId: aws.String(u.id)}); err != nil {
		return statusOf(err)
	}
	return http.StatusOK
}

// setsRefs matches the write of an object's references past the refcount class.
var setsRefs = cephtap.Step(func(st *radosclient.SetXattrStep) bool { return st.Name == refcount.XattrName })

// partObject is the name of an object of u's part n as first sent: its first, or
// its i-th tail.
func (w *mixedSite) partObject(ctx context.Context, u *upload, n, i int) string {
	GinkgoHelper()
	ns, stripe := "multipart", ""
	if i > 0 {
		ns, stripe = "shadow", fmt.Sprintf("_%d", i)
	}
	return fmt.Sprintf("%s__%s_%s.%s.%d%s", w.bucket(ctx).Info.Bucket.Marker, ns, u.key, u.id, n, stripe)
}

// lose removes the object oid of the data pool, as the GC does.
func (w *mixedSite) lose(ctx context.Context, oid string) {
	GinkgoHelper()
	rm := radosclient.NewWriteOp()
	rm.AssertExists()
	rm.Remove()
	data := *w.ZoneParams().PlacementPools["default-placement"].StorageClasses["STANDARD"].DataPool
	Expect(w.pool(ctx, data).Write(ctx, oid, rm, radosclient.OpFlagNone)).Error().NotTo(HaveOccurred())
}

// loseTail removes the last object of u's part 1.
func (w *mixedSite) loseTail(ctx context.Context, u *upload) {
	GinkgoHelper()
	w.lose(ctx, w.partObject(ctx, u, 1, 1))
}

// stopped has send, a request through a radosgw of its own, stop for good just
// before its removal of u.
func (w *mixedSite) stopped(ctx context.Context, u *upload, send func(ctx context.Context, g *awss3.Client) error) {
	GinkgoHelper()
	gw := rgwpause.Start(ctx, w)
	h := gw.Hold(rgwpause.At{Object: metaOID(w.bucket(ctx), u.key, u.id), Step: "exec rgw.obj_remove"})
	dying, cancel := context.WithCancel(ctx)
	done := make(chan error, 1)
	go func() { done <- send(dying, cephtest.S3Client(gw.URL, "ALICE", "secret")) }()
	Expect(h.Reached(ctx)).Error().NotTo(HaveOccurred())
	gw.Kill()
	cancel()
	Expect(<-done).To(HaveOccurred())
	w.lapse(ctx, u)
}

// costs completes u through g, a client of tap's gateway, once for each of n, and
// returns what each was answered and how many writes it took.
func costs(ctx context.Context, u *upload, g *awss3.Client, tap *cephtap.Tap, n int) (got []completed, writes []int) {
	GinkgoHelper()
	sent := tap.Record(cephtap.Writes)
	for range n {
		sent.Clear()
		got = append(got, completeAs(ctx, u, g))
		writes = append(writes, len(sent.Ops()))
	}
	return got, writes
}

// putting has a PutObject of key through g stop before the write at matches. next
// has it go on, and answers for it.
func putting(ctx context.Context, g *awss3.Client, tap *cephtap.Tap, key string, at ...cephtap.Match) (next func()) {
	GinkgoHelper()
	gate, done := tap.On(append([]cephtap.Match{cephtap.Writes}, at...)...).Hold(), make(chan error, 1)
	go func() {
		_, err := g.PutObject(ctx, &awss3.PutObjectInput{Bucket: aws.String("mixed"), Key: aws.String(key), Body: strings.NewReader("other")})
		done <- err
	}()
	held := gate.Next(ctx)
	return func() {
		GinkgoHelper()
		held.Send()
		Expect(<-done).NotTo(HaveOccurred())
	}
}

// refused is that a gateway answered 500 for a completion underway elsewhere.
func (c completed) refused(who string) {
	GinkgoHelper()
	Expect(statusOf(c.err)).To(Equal(http.StatusInternalServerError), "%s's answer: %v", who, c.err)
	Expect(c.err).To(MatchError(ContainSubstring("already in progress")), "%s's answer", who)
}

var _ = Describe("two completions of an upload on a versioned bucket, the first stalled past its lock", cephtest.CheckCluster, func() {
	var w *mixedSite
	BeforeEach(func(ctx SpecContext) { w = newMixedSite(ctx, types.BucketVersioningStatusEnabled) })
	both := func() map[string]*awss3.Client {
		return map[string]*awss3.Client{"rgw-go": w.rgwGo, "radosgw": w.radosgw}
	}
	metaOf := func(ctx context.Context, u *upload) string { return metaOID(w.bucket(ctx), u.key, u.id) }
	// only checks that got, a version of u's parts, is whole after a GC, and is
	// the only one listed beside others.
	only := func(ctx context.Context, u *upload, got completed, others ...string) {
		GinkgoHelper()
		Expect(got.err).NotTo(HaveOccurred())
		w.collect(ctx)
		Expect(w.fault(ctx, u, got.version)).To(BeEmpty(), "the version answered 200 for")
		for who, g := range both() {
			Expect(listed(ctx, g, u.key)).To(ConsistOf(append(slices.Clone(others), aws.ToString(got.version))), "through %s", who)
		}
	}
	// cleared deletes every version of u's key.
	cleared := func(ctx context.Context, u *upload) {
		GinkgoHelper()
		for _, id := range listed(ctx, w.rgwGo, u.key) {
			Expect(w.rgwGo.DeleteObject(ctx, &awss3.DeleteObjectInput{Bucket: aws.String("mixed"), Key: aws.String(u.key), VersionId: aws.String(id)})).Error().NotTo(HaveOccurred())
		}
		w.collect(ctx)
	}
	// emptied is cleared, and checks that nothing stays stored.
	emptied := func(ctx context.Context, u *upload) {
		GinkgoHelper()
		cleared(ctx, u)
		Expect(w.stored(ctx)).To(BeEmpty(), "with every version deleted")
	}
	// apart deletes the version gone and checks that kept, of u's parts, stays
	// whole after a GC.
	apart := func(ctx context.Context, u *upload, kept, gone string) {
		GinkgoHelper()
		Expect(w.rgwGo.DeleteObject(ctx, &awss3.DeleteObjectInput{Bucket: aws.String("mixed"), Key: aws.String(u.key), VersionId: aws.String(gone)})).Error().NotTo(HaveOccurred())
		w.collect(ctx)
		Expect(w.fault(ctx, u, aws.String(kept))).To(BeEmpty(), "the version left once the other of the same upload is deleted")
	}
	// beside writes a null version and a named one of key, and returns their ids.
	beside := func(ctx context.Context, key string) []string {
		GinkgoHelper()
		w.version(ctx, types.BucketVersioningStatusSuspended)
		put(ctx, w.radosgw, key, "null", "")
		w.version(ctx, types.BucketVersioningStatusEnabled)
		put(ctx, w.rgwGo, key, "named", "")
		return listed(ctx, w.rgwGo, key)
	}
	dataPool := func() meta.Pool {
		return *w.ZoneParams().PlacementPools["default-placement"].StorageClasses["STANDARD"].DataPool
	}
	headWrite := func() rgwpause.At { return rgwpause.At{Pool: dataPool(), Step: "setxattr user.rgw.manifest"} }
	link := func() rgwpause.At {
		return rgwpause.At{Pool: w.ZoneParams().PlacementPools["default-placement"].IndexPool, Step: "exec rgw.bucket_link_olh"}
	}
	metaRemoval := func(ctx context.Context, u *upload) rgwpause.At {
		return rgwpause.At{Object: metaOf(ctx, u), Step: "exec rgw.obj_remove"}
	}
	// stallsAt has a completion of u through a radosgw stop just before the
	// request at names.
	stallsAt := func(ctx context.Context, gw *rgwpause.Gateway, u *upload, at rgwpause.At) (*rgwpause.Hold, chan completed) {
		GinkgoHelper()
		landing := gw.Hold(at)
		done, g := make(chan completed, 1), cephtest.S3Client(gw.URL, "ALICE", "secret")
		go func() { done <- completeAs(ctx, u, g) }()
		Expect(landing.Reached(ctx)).Error().NotTo(HaveOccurred())
		return landing, done
	}
	stalls := func(ctx context.Context, gw *rgwpause.Gateway, u *upload) (*rgwpause.Hold, chan completed) {
		GinkgoHelper()
		return stallsAt(ctx, gw, u, headWrite())
	}
	// atRemoval has during run once, before tap sees the removal of u's meta object.
	atRemoval := func(ctx context.Context, u *upload, tap *cephtap.Tap, during func()) {
		GinkgoHelper()
		tap.On(cephtap.Object(metaOf(ctx, u)), cephtap.Calls("obj_remove")).Before(func(context.Context, cephtap.Op) {
			defer GinkgoRecover()
			during()
		}).Send()
	}
	// beforeRemoval completes u through g with during atRemoval.
	beforeRemoval := func(ctx context.Context, u *upload, g *awss3.Client, tap *cephtap.Tap, during func()) completed {
		GinkgoHelper()
		atRemoval(ctx, u, tap, during)
		return completeAs(ctx, u, g)
	}
	lockable := func(ctx context.Context) {
		GinkgoHelper()
		Expect(w.rgwGo.PutObjectLockConfiguration(ctx, &awss3.PutObjectLockConfigurationInput{
			Bucket: aws.String("mixed"), ObjectLockConfiguration: &types.ObjectLockConfiguration{ObjectLockEnabled: types.ObjectLockEnabledEnabled},
		})).Error().NotTo(HaveOccurred())
		w.rec = nil
	}
	// refuse has a completion of u be refused, so that the next is not the first.
	refuse := func(ctx context.Context, u *upload) {
		GinkgoHelper()
		wrong := *u
		wrong.parts = []types.CompletedPart{{PartNumber: aws.Int32(9), ETag: u.parts[0].ETag}}
		Expect(completeAs(ctx, &wrong, w.rgwGo).err).To(HaveOccurred())
	}

	for _, change := range slices.Sorted(maps.Keys(partChanges)) {
		for _, others := range []bool{false, true} {
			of := fmt.Sprintf("%s, on a key with other versions %t", change, others)
			setUp := func(ctx context.Context) (*upload, []string) {
				GinkgoHelper()
				var ids []string
				if others {
					ids = beside(ctx, "k")
				}
				return begin(ctx, w.rgwGo, "k", "", twoParts...), ids
			}
			It("leave the version of a radosgw that stalled before its head write, while rgw-go is refused, "+of, func(ctx SpecContext) {
				gw := rgwpause.Start(ctx, w)
				u, ids := setUp(ctx)
				landing, first := stalls(ctx, gw, u)
				w.lapse(ctx, u)
				n := partChanges[change](ctx, w, u)
				completeAs(ctx, n, w.rgwGo).refused("rgw-go")
				Expect(landing.Release()).To(Succeed())
				only(ctx, u, <-first, ids...)
			}, SpecTimeout(2*time.Minute))

			It("leave rgw-go's version, of a radosgw that stalled before its head write past the tag timeout, "+of, func(ctx SpecContext) {
				gw := rgwpause.Start(ctx, w)
				u, ids := setUp(ctx)
				landing, first := stalls(ctx, gw, u)
				w.lapse(ctx, u)
				n := partChanges[change](ctx, w, u)
				second := completeAs(ctx, n, w.later(ctx, 5*time.Minute))
				Expect(landing.Release()).To(Succeed())
				Expect(statusOf((<-first).err)).To(Equal(http.StatusNotFound))
				only(ctx, n, second, ids...)
				if others {
					return
				}
				// The head that the radosgw left names the live version's parts, and has
				// no index entry, by which radosgw-admin finds a version to remove.
				gw.Kill()
				stored := w.stored(ctx)
				for _, args := range [][]string{
					{"check", "unlinked", "--min-age-hours", "0"}, {"check", "olh"}, {"check", "--check-objects"},
				} {
					rgwpause.Admin(ctx, w, append(append([]string{"bucket"}, args...), "--bucket", "mixed", "--fix")...)
				}
				only(ctx, n, second)
				Expect(w.stored(ctx)).To(Equal(stored))
			}, SpecTimeout(2*time.Minute))

			It("leave the version of a radosgw that completed behind an rgw-go stalled after its link, "+of, func(ctx SpecContext) {
				g, tap := w.tapped(ctx)
				u, ids := setUp(ctx)
				var n *upload
				var second completed
				beforeRemoval(ctx, u, g, tap, func() {
					w.lapse(ctx, u)
					n = partChanges[change](ctx, w, u)
					second = completeAs(ctx, n, w.radosgw)
				}).refused("rgw-go")
				only(ctx, n, second, ids...)
			}, SpecTimeout(2*time.Minute))

			for _, held := range []bool{true, false} {
				It(fmt.Sprintf("leave the version of a radosgw that holds the lock %t and has yet to write its head behind an rgw-go stalled after its link, %s", held, of), func(ctx SpecContext) {
					g, tap := w.tapped(ctx)
					gw := rgwpause.Start(ctx, w)
					u, ids := setUp(ctx)
					var n *upload
					var landing *rgwpause.Hold
					var done chan completed
					beforeRemoval(ctx, u, g, tap, func() {
						w.lapse(ctx, u)
						n = partChanges[change](ctx, w, u)
						if landing, done = stalls(ctx, gw, n); !held {
							w.lapse(ctx, u)
						}
					}).refused("rgw-go")
					Expect(landing.Release()).To(Succeed())
					second := <-done
					only(ctx, n, second, ids...)
				}, SpecTimeout(2*time.Minute))
			}
		}
	}

	It("free no part of the other's where a radosgw's reader carries out the removal of rgw-go's version", func(ctx SpecContext) {
		g, tap := w.tapped(ctx)
		u := begin(ctx, w.rgwGo, "k", "", twoParts...)
		tap.On(cephtap.Calls("bucket_unlink_instance")).After(func(context.Context, cephtap.Op) {
			defer GinkgoRecover()
			Expect(get(ctx, w.radosgw, awss3.GetObjectInput{Key: aws.String("k")})).Error().NotTo(HaveOccurred())
		}).Send()
		var second completed
		beforeRemoval(ctx, u, g, tap, func() {
			w.lapse(ctx, u)
			second = completeAs(ctx, u, w.radosgw)
		}).refused("rgw-go")
		only(ctx, u, second)
	})

	It("leave nothing of rgw-go's version once the other is deleted", func(ctx SpecContext) {
		g, tap := w.tapped(ctx)
		u := begin(ctx, w.rgwGo, "k", "", twoParts...)
		var second completed
		beforeRemoval(ctx, u, g, tap, func() {
			w.lapse(ctx, u)
			second = completeAs(ctx, u, w.radosgw)
		}).refused("rgw-go")
		only(ctx, u, second)
		Expect(w.rgwGo.DeleteObject(ctx, &awss3.DeleteObjectInput{Bucket: aws.String("mixed"), Key: aws.String("k"), VersionId: second.version})).Error().NotTo(HaveOccurred())
		w.collect(ctx)
		Expect(w.stored(ctx)).To(BeEmpty())
		Expect(strings.TrimSpace(rgwpause.Admin(ctx, w, "bi", "list", "--bucket", "mixed"))).To(Equal("[]"), "the index entries left")
	})

	for _, change := range slices.Sorted(maps.Keys(clientChanges)) {
		for _, by := range []string{"rgw-go", "radosgw"} {
			if change == "gave an ACL to" && by == "rgw-go" {
				continue // it answers 501 to PutObjectAcl
			}
			It(fmt.Sprintf("leave both where a client %s rgw-go's through %s", change, by), func(ctx SpecContext) {
				lockable(ctx)
				g, tap := w.tapped(ctx)
				u := begin(ctx, w.rgwGo, "k", "", twoParts...)
				var changed string
				var second completed
				first := beforeRemoval(ctx, u, g, tap, func() {
					changed = listed(ctx, w.radosgw, "k")[0]
					Expect(clientChanges[change](ctx, both()[by], "k", changed)).To(Succeed())
					w.lapse(ctx, u)
					second = completeAs(ctx, u, w.radosgw)
				})
				only(ctx, u, second, changed)
				Expect(w.fault(ctx, u, aws.String(changed))).To(BeEmpty())
				first.refused("rgw-go")
				apart(ctx, u, changed, aws.ToString(second.version))
				if change == "tagged" || change == "gave an ACL to" { // no lock keeps the version
					emptied(ctx, u)
				}
			})

			It(fmt.Sprintf("leave both where another rgw-go answered 200 for the first's version, and a client %s it through %s since", change, by), func(ctx SpecContext) {
				lockable(ctx)
				g, tap := w.tapped(ctx)
				other, otherTap := w.tapped(ctx)
				u := begin(ctx, w.rgwGo, "k", "", twoParts...)
				var second, third completed
				first := beforeRemoval(ctx, u, g, tap, func() {
					w.lapse(ctx, u)
					otherTap.On(cephtap.Object(metaOf(ctx, u)), cephtap.Calls("obj_remove")).Refuse(cephtap.ETIMEDOUT)
					second = completeAs(ctx, u, other)
					Expect(second.err).NotTo(HaveOccurred())
					Expect(clientChanges[change](ctx, both()[by], "k", aws.ToString(second.version))).To(Succeed())
					w.lapse(ctx, u)
					third = completeAs(ctx, u, w.radosgw)
				})
				only(ctx, u, third, aws.ToString(second.version))
				Expect(w.fault(ctx, u, second.version)).To(BeEmpty(), "the version answered 200 for")
				first.refused("rgw-go")
				apart(ctx, u, aws.ToString(second.version), aws.ToString(third.version))
				if change == "tagged" || change == "gave an ACL to" { // no lock keeps the version
					emptied(ctx, u)
				}
			})
		}
	}

	It("leave both where a client changed rgw-go's just before its removal", func(ctx SpecContext) {
		g, tap := w.tapped(ctx)
		u := begin(ctx, w.rgwGo, "k", "", twoParts...)
		var changed string
		var second completed
		first := beforeRemoval(ctx, u, g, tap, func() {
			changed = listed(ctx, w.radosgw, "k")[0]
			w.lapse(ctx, u)
			second = completeAs(ctx, u, w.radosgw)
			tap.On(cephtap.Calls("obj_remove")).Before(func(context.Context, cephtap.Op) {
				defer GinkgoRecover()
				Expect(clientChanges["tagged"](ctx, w.radosgw, "k", changed)).To(Succeed())
			}).Send()
		})
		only(ctx, u, second, changed)
		Expect(w.fault(ctx, u, aws.String(changed))).To(BeEmpty())
		first.refused("rgw-go")
	})

	for _, lock := range slices.Sorted(maps.Keys(uploadLocks)) {
		It("leave the radosgw's alone where the upload gave both "+lock, func(ctx SpecContext) {
			lockable(ctx)
			g, tap := w.tapped(ctx)
			in := &awss3.CreateMultipartUploadInput{Bucket: aws.String("mixed"), Key: aws.String("k")}
			uploadLocks[lock](in)
			out, err := w.rgwGo.CreateMultipartUpload(ctx, in)
			Expect(err).NotTo(HaveOccurred())
			u := &upload{key: "k", id: aws.ToString(out.UploadId), body: strings.Join(twoParts, "")}
			for i, body := range twoParts {
				u.parts = append(u.parts, u.send(ctx, w.rgwGo, int32(i+1), body)) //nolint:gosec // a part number
			}
			var second completed
			beforeRemoval(ctx, u, g, tap, func() {
				w.lapse(ctx, u)
				second = completeAs(ctx, u, w.radosgw)
			}).refused("rgw-go")
			only(ctx, u, second)
		})
	}

	// held has a radosgw's lock stand on u when the first completion comes to
	// remove it, and then once it has asked who holds it.
	held := func(ctx context.Context, u *upload, g *awss3.Client, tap *cephtap.Tap, then func()) completed {
		GinkgoHelper()
		return beforeRemoval(ctx, u, g, tap, func() {
			w.lapse(ctx, u)
			Expect(w.uploads(ctx).LockExclusive(ctx, metaOf(ctx, u), "RGWCompleteMultipart", "", "", 10*time.Minute, 0)).To(Succeed())
			tap.On(cephtap.Reads, cephtap.Object(metaOf(ctx, u)), cephtap.Has[*radosclient.GetXattrsStep]).Before(func(context.Context, cephtap.Op) {
				defer GinkgoRecover()
				w.lapse(ctx, u)
				then()
			}).Send()
		})
	}
	It("answer 200 where a radosgw's lock is given back while rgw-go asks whose it is", func(ctx SpecContext) {
		g, tap := w.tapped(ctx)
		u := begin(ctx, w.rgwGo, "k", "", twoParts...)
		only(ctx, u, held(ctx, u, g, tap, func() {}))
	})
	It("answer 200 where another rgw-go's abort ends the upload while rgw-go asks who holds it", func(ctx SpecContext) {
		g, tap := w.tapped(ctx)
		u := begin(ctx, w.rgwGo, "k", "", twoParts...)
		only(ctx, u, held(ctx, u, g, tap, func() {
			Expect(w.rgwGo.AbortMultipartUpload(ctx, &awss3.AbortMultipartUploadInput{Bucket: aws.String("mixed"), Key: aws.String("k"), UploadId: aws.String(u.id)})).Error().NotTo(HaveOccurred())
		}))
	})
	It("leave the version of a radosgw that completes while rgw-go asks who holds the upload", func(ctx SpecContext) {
		g, tap := w.tapped(ctx)
		u := begin(ctx, w.rgwGo, "k", "", twoParts...)
		var second completed
		held(ctx, u, g, tap, func() { second = completeAs(ctx, u, w.radosgw) }).refused("rgw-go")
		only(ctx, u, second)
	})

	It("leave the version two rgw-gos completed, the first stalled before its head write", func(ctx SpecContext) {
		g, tap := w.tapped(ctx)
		u := begin(ctx, w.rgwGo, "k", "", twoParts...)
		tap.On(setsManifest).Before(func(context.Context, cephtap.Op) {
			defer GinkgoRecover()
			w.lapse(ctx, u)
			Expect(statusOf(completeAs(ctx, u, w.rgwGo).err)).To(Equal(http.StatusInternalServerError))
		}).Send()
		only(ctx, u, completeAs(ctx, u, g))
	})

	It("answer 200 twice for one version of two rgw-gos, the first stalled after its link", func(ctx SpecContext) {
		g, tap := w.tapped(ctx)
		u := begin(ctx, w.rgwGo, "k", "", twoParts...)
		var second completed
		first := beforeRemoval(ctx, u, g, tap, func() {
			w.lapse(ctx, u)
			second = completeAs(ctx, u, w.rgwGo)
		})
		only(ctx, u, first)
		Expect(second).To(Equal(first))
	})

	It("answer 200 twice for one version of two rgw-gos, the first stalled after its link and the second yet to finish it", func(ctx SpecContext) {
		g, tap := w.tapped(ctx)
		other, otherTap := w.tapped(ctx)
		u := begin(ctx, w.rgwGo, "k", "", twoParts...)
		takesOver := otherTap.On(cephtap.Writes, cephtap.Step(func(st *radosclient.SetXattrStep) bool { return st.Name == meta.AttrIDTag })).Hold()
		done := make(chan completed, 1)
		var halfway *cephtap.Held
		first := beforeRemoval(ctx, u, g, tap, func() {
			w.lapse(ctx, u)
			go func() { done <- completeAs(ctx, u, other) }()
			halfway = takesOver.Next(ctx)
		})
		halfway.Send()
		only(ctx, u, first)
		Expect(<-done).To(Equal(first))
	}, SpecTimeout(2*time.Minute))

	It("keep the version another rgw-go answered 200 for, though a radosgw stored one since", func(ctx SpecContext) {
		g, tap := w.tapped(ctx)
		other, otherTap := w.tapped(ctx)
		u := begin(ctx, w.rgwGo, "k", "", twoParts...)
		var second, third completed
		first := beforeRemoval(ctx, u, g, tap, func() {
			w.lapse(ctx, u)
			otherTap.On(cephtap.Object(metaOf(ctx, u)), cephtap.Calls("obj_remove")).Refuse(cephtap.ETIMEDOUT)
			second = completeAs(ctx, u, other)
			w.lapse(ctx, u)
			third = completeAs(ctx, u, w.radosgw)
		})
		first.refused("rgw-go")
		only(ctx, u, second, aws.ToString(third.version))
		Expect(w.fault(ctx, u, third.version)).To(BeEmpty())
	})

	It("answer 200 where the lock lapsed and nobody else completed the upload", func(ctx SpecContext) {
		g, tap := w.tapped(ctx)
		u := begin(ctx, w.rgwGo, "k", "", twoParts...)
		only(ctx, u, beforeRemoval(ctx, u, g, tap, func() { w.lapse(ctx, u) }))
		_, err := w.rgwGo.ListParts(ctx, &awss3.ListPartsInput{Bucket: aws.String("mixed"), Key: aws.String("k"), UploadId: aws.String(u.id)})
		Expect(statusOf(err)).To(Equal(http.StatusNotFound), "the upload is gone: %v", err)
	})

	It("are told from another client's write underway, which a first completion does not ask for and a retry waits for", func(ctx SpecContext) {
		gw := rgwpause.Start(ctx, w)
		landing := gw.Hold(rgwpause.At{Pool: *w.ZoneParams().PlacementPools["default-placement"].StorageClasses["STANDARD"].DataPool, Step: "setxattr user.rgw.manifest"})
		done := make(chan error, 1)
		go func() {
			_, err := cephtest.S3Client(gw.URL, "ALICE", "secret").PutObject(ctx, &awss3.PutObjectInput{Bucket: aws.String("mixed"), Key: aws.String("k"), Body: strings.NewReader("other")})
			done <- err
		}()
		Expect(landing.Reached(ctx)).Error().NotTo(HaveOccurred())
		first, retried := begin(ctx, w.rgwGo, "k", "", twoParts...), begin(ctx, w.rgwGo, "k", "", "retried")
		one := completeAs(ctx, first, w.rgwGo)
		refuse(ctx, retried)
		completeAs(ctx, retried, w.rgwGo).refused("rgw-go")
		Expect(landing.Release()).To(Succeed())
		Expect(<-done).NotTo(HaveOccurred())
		other := listed(ctx, w.rgwGo, "k")[0]
		two := completeAs(ctx, retried, w.rgwGo)
		only(ctx, retried, two, aws.ToString(one.version), other)
		Expect(w.fault(ctx, first, one.version)).To(BeEmpty())
	})

	It("complete an upload anew whose radosgw stopped before its head write, once rgw-go's version went for it", func(ctx SpecContext) {
		g, tap := w.tapped(ctx)
		gw := rgwpause.Start(ctx, w)
		u := begin(ctx, w.rgwGo, "k", "", twoParts...)
		var done chan completed
		beforeRemoval(ctx, u, g, tap, func() {
			w.lapse(ctx, u)
			_, done = stalls(ctx, gw, u)
		}).refused("rgw-go")
		gw.Kill()
		Expect((<-done).err).To(HaveOccurred())
		w.lapse(ctx, u)
		only(ctx, u, completeAs(ctx, u, w.later(ctx, time.Hour)))
		emptied(ctx, u)
	}, SpecTimeout(2*time.Minute))
	// The parts are queued for the GC by then.
	for _, by := range []string{"rgw-go", "radosgw"} {
		It("complete an upload anew, whole after the GC, whose radosgw stopped before its removal of it, and whose version was deleted through "+by, func(ctx SpecContext) {
			u := begin(ctx, w.rgwGo, "k", "", twoParts...)
			w.stopped(ctx, u, func(ctx context.Context, g *awss3.Client) error { return completeAs(ctx, u, g).err })
			ids := listed(ctx, w.rgwGo, "k")
			Expect(ids).To(HaveLen(1))
			Expect(both()[by].DeleteObject(ctx, &awss3.DeleteObjectInput{Bucket: aws.String("mixed"), Key: aws.String("k"), VersionId: aws.String(ids[0])})).Error().NotTo(HaveOccurred())
			only(ctx, u, completeAs(ctx, u, w.rgwGo))
			emptied(ctx, u)
		}, SpecTimeout(2*time.Minute))
	}
	It("complete an upload anew, whole after the GC, whose radosgw stopped in an abort before its removal of it", func(ctx SpecContext) {
		u := begin(ctx, w.rgwGo, "k", "", twoParts...)
		w.stopped(ctx, u, func(ctx context.Context, g *awss3.Client) error { return abort(ctx, g, u) })
		only(ctx, u, completeAs(ctx, u, w.rgwGo))
		emptied(ctx, u)
	}, SpecTimeout(2*time.Minute))
	It("leave no version of an upload a part of which lost its tail to the GC, though its head stands", func(ctx SpecContext) {
		u := begin(ctx, w.rgwGo, "k", "", twoParts...)
		refuse(ctx, u)
		w.loseTail(ctx, u)
		completeAs(ctx, u, w.rgwGo).lacksAPart()
		Expect(listed(ctx, w.rgwGo, "k")).To(BeEmpty())
		Expect(abort(ctx, w.rgwGo, u)).To(Succeed())
		Expect(get(ctx, w.rgwGo, awss3.GetObjectInput{Key: aws.String("k")})).Error().To(HaveOccurred(), "which takes the key's OLH")
		emptied(ctx, u)
	})
	It("answer 500 for a version that cannot get the references it needs after a refusal, and 200 for it next", func(ctx SpecContext) {
		g, tap := w.tapped(ctx)
		u := begin(ctx, w.rgwGo, "k", "", twoParts...)
		refuse(ctx, u)
		tap.On(cephtap.Writes, cephtap.Calls("get")).Refuse(cephtap.EIO)
		Expect(statusOf(completeAs(ctx, u, g).err)).To(Equal(http.StatusInternalServerError))
		mine := listed(ctx, w.rgwGo, "k")
		retried := completeAs(ctx, u, g)
		only(ctx, u, retried)
		Expect(mine).To(ConsistOf(aws.ToString(retried.version)))
		emptied(ctx, u)
	})

	It("leave nothing stored where rgw-go came while a radosgw's link was still to land, and the radosgw then ended the upload", func(ctx SpecContext) {
		gw := rgwpause.Start(ctx, w)
		u := begin(ctx, w.rgwGo, "k", "", twoParts...)
		landing, done := stallsAt(ctx, gw, u, link())
		w.lapse(ctx, u)
		Expect(statusOf(completeAs(ctx, u, w.rgwGo).err)).To(Equal(http.StatusInternalServerError))
		w.lapse(ctx, u)
		Expect(landing.Release()).To(Succeed())
		only(ctx, u, <-done)
		emptied(ctx, u)
	}, SpecTimeout(2*time.Minute))

	for what, c := range map[string]struct {
		at    func(ctx context.Context, u *upload) rgwpause.At
		stops bool
	}{
		"its link":                  {at: func(context.Context, *upload) rgwpause.At { return link() }},
		"its removal of the upload": {at: metaRemoval},
		"its removal of the upload, where it stopped": {at: metaRemoval, stops: true},
	} {
		It("leave one version, and nothing stored without it, where rgw-go's head landed while a radosgw stood before "+what, func(ctx SpecContext) {
			gw := rgwpause.Start(ctx, w)
			g, tap := w.tapped(ctx)
			u := begin(ctx, w.rgwGo, "k", "", twoParts...)
			var landing *rgwpause.Hold
			var done chan completed
			tap.On(cephtap.Writes, setsManifest).Before(func(context.Context, cephtap.Op) {
				defer GinkgoRecover()
				w.lapse(ctx, u)
				landing, done = stallsAt(ctx, gw, u, c.at(ctx, u))
			}).Send()
			completeAs(ctx, u, g).refused("rgw-go, stalled before its head")
			if c.stops {
				gw.Kill()
				Expect((<-done).err).To(HaveOccurred())
				w.lapse(ctx, u)
				only(ctx, u, completeAs(ctx, u, w.rgwGo))
			} else {
				Expect(landing.Release()).To(Succeed())
				second := <-done
				Expect(completeAs(ctx, u, w.rgwGo)).To(Equal(second))
				only(ctx, u, second)
			}
			emptied(ctx, u)
		}, SpecTimeout(2*time.Minute))
	}

	// unended has rgw-go complete u, and leave the upload.
	unended := func(ctx context.Context, u *upload) completed {
		GinkgoHelper()
		g, tap := w.tapped(ctx)
		tap.On(cephtap.Object(metaOf(ctx, u)), cephtap.Calls("obj_remove")).Refuse(cephtap.EIO)
		first := completeAs(ctx, u, g)
		Expect(first.err).NotTo(HaveOccurred())
		return first
	}
	copies := func(ctx context.Context, g *awss3.Client, u *upload, id string) string {
		GinkgoHelper()
		Expect(g.CopyObject(ctx, &awss3.CopyObjectInput{Bucket: aws.String("mixed"), Key: aws.String(u.key), CopySource: aws.String("mixed/" + u.key + "?versionId=" + id)})).Error().NotTo(HaveOccurred())
		// A radosgw's answer does not name it.
		ids := slices.DeleteFunc(listed(ctx, w.rgwGo, u.key), func(v string) bool { return v == id })
		Expect(ids).To(HaveLen(1))
		return ids[0]
	}
	for _, by := range []string{"rgw-go", "radosgw"} {
		for _, end := range []string{"a retry", "an abort"} {
			It("leave nothing stored once every version is deleted, where a client copied rgw-go's onto its key through "+by+", and "+end+" ends the upload", func(ctx SpecContext) {
				u := begin(ctx, w.rgwGo, "k", "", twoParts...)
				first := unended(ctx, u)
				copied := copies(ctx, both()[by], u, aws.ToString(first.version))
				if end == "a retry" {
					Expect(completeAs(ctx, u, w.rgwGo)).To(Equal(first))
				} else {
					Expect(abort(ctx, w.rgwGo, u)).To(Succeed())
				}
				Expect(w.stands(ctx, u)).To(Equal(http.StatusNotFound))
				only(ctx, u, first, copied)
				apart(ctx, u, copied, aws.ToString(first.version))
				emptied(ctx, u)
			})
		}
		It("answer 200 for a version a client copied onto its key through "+by+" before the lock lapsed", func(ctx SpecContext) {
			g, tap := w.tapped(ctx)
			u := begin(ctx, w.rgwGo, "k", "", twoParts...)
			var copied string
			first := beforeRemoval(ctx, u, g, tap, func() {
				copied = copies(ctx, both()[by], u, listed(ctx, w.rgwGo, "k")[0])
				w.lapse(ctx, u)
			})
			only(ctx, u, first, copied)
			apart(ctx, u, aws.ToString(first.version), copied)
			emptied(ctx, u)
		})
	}

	// The write may be another completion's, whose version would need the reference
	// the parts had before.
	for what, ends := range map[string]struct {
		left   func(ctx context.Context, u *upload)
		end    func(ctx context.Context, u *upload) error
		status int
	}{
		"an abort of rgw-go's": {func(ctx context.Context, u *upload) {
			unended(ctx, u)
		}, func(ctx context.Context, u *upload) error { return abort(ctx, w.rgwGo, u) }, http.StatusServiceUnavailable},
		"a retry of a radosgw's": {func(ctx context.Context, u *upload) {
			w.stopped(ctx, u, func(ctx context.Context, g *awss3.Client) error { return completeAs(ctx, u, g).err })
		}, func(ctx context.Context, u *upload) error { return completeAs(ctx, u, w.rgwGo).err }, http.StatusInternalServerError},
	} {
		It("refuse "+what+" while a client's write of a version is under way, and leave nothing stored after the next", func(ctx SpecContext) {
			u := begin(ctx, w.rgwGo, "k", "", twoParts...)
			ends.left(ctx, u)
			g, tap := w.tapped(ctx)
			lands := putting(ctx, g, tap, "k", setsManifest)
			err := ends.end(ctx, u)
			Expect(statusOf(err)).To(Equal(ends.status), "%v", err)
			Expect(w.stands(ctx, u)).To(Equal(http.StatusOK))
			lands()
			Expect(ends.end(ctx, u)).To(Succeed())
			Expect(w.stands(ctx, u)).To(Equal(http.StatusNotFound))
			emptied(ctx, u)
		}, SpecTimeout(2*time.Minute))
	}
	It("leave no part sent since stored where a retry finishes rgw-go's version beside a client's write that stored its head", func(ctx SpecContext) {
		u := begin(ctx, w.rgwGo, "k", "", twoParts...)
		first := unended(ctx, u)
		w.resend(ctx, u, 2)
		g, tap := w.tapped(ctx)
		lands := putting(ctx, g, tap, "k", cephtap.Calls("bucket_complete_op"))
		Expect(completeAs(ctx, u, w.rgwGo)).To(Equal(first))
		Expect(w.stands(ctx, u)).To(Equal(http.StatusNotFound))
		lands()
		emptied(ctx, u)
	})
	for what, meets := range map[string][]cephtap.Match{
		"cannot get its version references of its own": {cephtap.Writes, cephtap.Calls("get")},
		"cannot read the key's versions":               {cephtap.Reads, cephtap.Calls("bi_list")},
	} {
		It("refuse an abort of rgw-go's that "+what+", and leave nothing stored after the next", func(ctx SpecContext) {
			g, tap := w.tapped(ctx)
			other, otherTap := w.tapped(ctx)
			u := begin(ctx, w.rgwGo, "k", "", twoParts...)
			first := beforeRemoval(ctx, u, g, tap, func() {
				w.lapse(ctx, u)
				otherTap.On(meets...).Refuse(cephtap.EIO)
				err := abort(ctx, other, u)
				Expect(statusOf(err)).To(Equal(http.StatusInternalServerError), "%v", err)
				Expect(w.stands(ctx, u)).To(Equal(http.StatusOK))
				Expect(abort(ctx, other, u)).To(Succeed())
			})
			only(ctx, u, first)
			emptied(ctx, u)
		})
	}
	It("let an abort end an upload whose version lost a part, which no retry answers 200 for", func(ctx SpecContext) {
		g, tap := w.tapped(ctx)
		u := begin(ctx, w.rgwGo, "k", "", twoParts...)
		// The version has no references yet: with them the GC would leave its parts.
		beforeRemoval(ctx, u, g, tap, func() {
			w.lapse(ctx, u)
			w.loseTail(ctx, u)
			for range 2 {
				completeAs(ctx, u, w.rgwGo).lacksAPart()
			}
			Expect(abort(ctx, w.rgwGo, u)).To(Succeed())
			Expect(w.stands(ctx, u)).To(Equal(http.StatusNotFound))
		}).refused("the stalled rgw-go")
		emptied(ctx, u)
	})
	It("leave nothing stored where a client deleted rgw-go's version after a retry gave it references", func(ctx SpecContext) {
		g, tap := w.tapped(ctx)
		u := begin(ctx, w.rgwGo, "k", "", twoParts...)
		first := beforeRemoval(ctx, u, g, tap, func() {
			w.lapse(ctx, u)
			second := unended(ctx, u)
			Expect(w.rgwGo.DeleteObject(ctx, &awss3.DeleteObjectInput{Bucket: aws.String("mixed"), Key: aws.String("k"), VersionId: second.version})).Error().NotTo(HaveOccurred())
			w.collect(ctx)
			w.lapse(ctx, u)
		})
		Expect(first.err).NotTo(HaveOccurred())
		Expect(w.stands(ctx, u)).To(Equal(http.StatusNotFound))
		emptied(ctx, u)
	})
	It("leave nothing stored after a retry whose removal of the upload has no answer", func(ctx SpecContext) {
		g, tap := w.tapped(ctx)
		u := begin(ctx, w.rgwGo, "k", "", twoParts...)
		first := unended(ctx, u)
		tap.On(cephtap.Object(metaOf(ctx, u)), cephtap.Calls("obj_remove")).LoseReply()
		Expect(completeAs(ctx, u, g)).To(Equal(first))
		only(ctx, u, first)
		emptied(ctx, u)
	})
	It("leave a radosgw's version whole that ended the upload past the lock of a retry, whose own removal of it failed", func(ctx SpecContext) {
		g, tap, s := w.tappedStore(ctx)
		u := begin(ctx, w.rgwGo, "k", "", twoParts...)
		first := unended(ctx, u)
		var third completed
		tap.On(cephtap.Object(metaOf(ctx, u)), cephtap.Calls("obj_remove")).Before(func(context.Context, cephtap.Op) {
			defer GinkgoRecover()
			w.lapse(ctx, u)
			third = completeAs(ctx, u, w.radosgw)
			driver.SetClock(s, func() time.Time { return time.Now().Add(time.Hour) })
		}).Refuse(cephtap.EIO)
		Expect(completeAs(ctx, u, g)).To(Equal(first))
		Expect(third.err).NotTo(HaveOccurred())
		only(ctx, u, first, aws.ToString(third.version))
		apart(ctx, u, aws.ToString(third.version), aws.ToString(first.version))
		emptied(ctx, u)
	})

	// The upload is gone, and the ETag alone answers for the key's current version.
	It("answer a completion sent again 200, and leave nothing stored once its version is deleted", func(ctx SpecContext) {
		u := begin(ctx, w.rgwGo, "k", "", twoParts...)
		first := completeAs(ctx, u, w.rgwGo)
		only(ctx, u, first)
		for range 2 {
			Expect(completeAs(ctx, u, w.rgwGo)).To(Equal(first))
		}
		only(ctx, u, first)
		emptied(ctx, u)
	})
	It("take writes to the parts for the first of the completions sent again alone, and refuse none of the next for a client's write under way", func(ctx SpecContext) {
		const parts = 40
		u := begin(ctx, w.rgwGo, "k", "", slices.Repeat([]string{"p"}, parts)...)
		first := completeAs(ctx, u, w.rgwGo)
		Expect(first.err).NotTo(HaveOccurred())
		g, tap := w.tapped(ctx)
		got, writes := costs(ctx, u, g, tap, 3)
		Expect(got).To(HaveEach(first))
		Expect(writes).To(HaveExactElements(BeNumerically(">", parts), BeNumerically("<=", 2), BeNumerically("<=", 2)), "the lock's and the head's")
		other, otherTap := w.tapped(ctx)
		lands := putting(ctx, other, otherTap, "k", setsManifest)
		Expect(completeAs(ctx, u, g)).To(Equal(first))
		lands()
		Expect(w.fault(ctx, u, first.version)).To(BeEmpty())
		emptied(ctx, u)
	})
	It("take one completion's writes to the parts for all that are sent again meanwhile, though the client of the first left", func(ctx SpecContext) {
		const parts, clients = 40, 8
		u := begin(ctx, w.rgwGo, "k", "", slices.Repeat([]string{"p"}, parts)...)
		first := completeAs(ctx, u, w.rgwGo)
		Expect(first.err).NotTo(HaveOccurred())
		g, tap := w.tapped(ctx)
		refs, locks := tap.Record(cephtap.Calls("get")), tap.Record(cephtap.Calls("lock"))
		gate := tap.On(cephtap.Calls("get")).Hold()
		leaving, leave := context.WithCancel(ctx)
		defer leave()
		left, again := make(chan completed, 1), make(chan completed, clients)
		go func() { left <- completeAs(leaving, u, g) }()
		held := gate.Next(ctx)
		leave()
		Expect((<-left).err).To(HaveOccurred())
		for range clients {
			go func() { again <- completeAs(ctx, u, g) }()
		}
		Eventually(func() int { return len(locks.Ops()) }).WithContext(ctx).WithTimeout(time.Minute).Should(Equal(clients + 1))
		Consistently(again).WithContext(ctx).WithTimeout(2*time.Second).ShouldNot(Receive(), "while the first one's writes are held")
		held.Send()
		for range clients {
			Expect(<-again).To(Equal(first))
		}
		Expect(refs.Ops()).To(HaveLen(parts))
		only(ctx, u, first)
		emptied(ctx, u)
	}, SpecTimeout(2*time.Minute))
	It("refuse a completion sent again for a version that lost a part, while one of another key is under way", func(ctx SpecContext) {
		whole, lacking := begin(ctx, w.rgwGo, "whole", "", twoParts...), begin(ctx, w.rgwGo, "lacking", "", twoParts...)
		first := completeAs(ctx, whole, w.rgwGo)
		Expect(first.err).NotTo(HaveOccurred())
		Expect(completeAs(ctx, lacking, w.rgwGo).err).NotTo(HaveOccurred())
		w.lose(ctx, w.partObject(ctx, lacking, 2, 0))
		g, tap := w.tapped(ctx)
		gate := tap.On(cephtap.Calls("get"), cephtap.Object(w.partObject(ctx, whole, 1, 1))).Hold()
		again, other := make(chan completed, 1), make(chan completed, 1)
		go func() { again <- completeAs(ctx, whole, g) }()
		held := gate.Next(ctx)
		go func() { other <- completeAs(ctx, lacking, g) }()
		var got completed
		Eventually(other).WithContext(ctx).WithTimeout(time.Minute).Should(Receive(&got), "while the other key's writes are held")
		got.refused("rgw-go")
		held.Send()
		Expect(<-again).To(Equal(first))
		cleared(ctx, whole)
		emptied(ctx, lacking)
	}, SpecTimeout(2*time.Minute))
	for what, lost := range map[string][2]int{"the first object": {1, 0}, "a tail": {1, 1}, "a later part": {2, 0}} {
		It("answer no completion sent again 200 for a version whose parts lack "+what+", nor write to the parts for more than one", func(ctx SpecContext) {
			u := begin(ctx, w.rgwGo, "k", "", twoParts...)
			Expect(completeAs(ctx, u, w.rgwGo).err).NotTo(HaveOccurred())
			w.lose(ctx, w.partObject(ctx, u, lost[0], lost[1]))
			g, tap := w.tapped(ctx)
			got, writes := costs(ctx, u, g, tap, 3)
			for _, c := range got {
				c.refused("rgw-go")
			}
			Expect(writes[1:]).To(HaveEach(BeNumerically("<=", 1)), "the lock's")
			emptied(ctx, u)
		})
	}
	It("answer no completion sent again 200 for a version whose one object the GC takes meanwhile", func(ctx SpecContext) {
		u := begin(ctx, w.rgwGo, "k", "", "one")
		Expect(completeAs(ctx, u, w.rgwGo).err).NotTo(HaveOccurred())
		g, tap := w.tapped(ctx)
		tap.On(cephtap.Calls("get")).Before(func(context.Context, cephtap.Op) {
			defer GinkgoRecover()
			w.lose(ctx, w.partObject(ctx, u, 1, 0))
		}).Send()
		got, _ := costs(ctx, u, g, tap, 2)
		for _, c := range got {
			c.refused("rgw-go")
		}
		emptied(ctx, u)
	})
	for _, n := range []int{1, 2} {
		It(fmt.Sprintf("keep a radosgw's version whole without another that lost its part %d, which completions sent again named", n), func(ctx SpecContext) {
			gw := rgwpause.Start(ctx, w)
			u := begin(ctx, w.rgwGo, "k", "", twoParts...)
			landing, done := stallsAt(ctx, gw, u, link())
			w.lapse(ctx, u)
			later := w.resend(ctx, u, n)
			other := completeAs(ctx, later, w.radosgw)
			Expect(other.err).NotTo(HaveOccurred())
			Expect(landing.Release()).To(Succeed())
			current := <-done
			Expect(current.err).NotTo(HaveOccurred())
			w.collect(ctx)
			for range 2 {
				completeAs(ctx, u, w.rgwGo).refused("rgw-go")
			}
			apart(ctx, later, aws.ToString(other.version), aws.ToString(current.version))
			emptied(ctx, u)
		}, SpecTimeout(2*time.Minute))
	}
	for _, when := range []string{"before", "while"} {
		It("keep a client's copy whole of a version that shares part 1 with one that lost its part 2, copied "+when+" a completion sent again finds that", func(ctx SpecContext) {
			gw := rgwpause.Start(ctx, w)
			u := begin(ctx, w.rgwGo, "k", "", twoParts...)
			landing, done := stallsAt(ctx, gw, u, link())
			w.lapse(ctx, u)
			later := w.resend(ctx, u, 2)
			other := completeAs(ctx, later, w.radosgw)
			Expect(other.err).NotTo(HaveOccurred())
			Expect(landing.Release()).To(Succeed())
			Expect((<-done).err).NotTo(HaveOccurred())
			w.collect(ctx)
			copied := *later
			copied.key = "copied"
			copying := func() {
				GinkgoHelper()
				Expect(w.rgwGo.CopyObject(ctx, &awss3.CopyObjectInput{
					Bucket: aws.String("mixed"), Key: aws.String(copied.key), CopySource: aws.String("mixed/k?versionId=" + aws.ToString(other.version)),
				})).Error().NotTo(HaveOccurred())
			}
			g, tap := w.tapped(ctx)
			if when == "before" {
				copying()
			} else {
				tap.On(cephtap.Writes, cephtap.Object(w.partObject(ctx, u, 1, 0)), setsRefs).Before(func(context.Context, cephtap.Op) {
					defer GinkgoRecover()
					copying()
				}).Send()
			}
			for range 2 {
				completeAs(ctx, u, g).refused("rgw-go")
			}
			cleared(ctx, u)
			Expect(w.fault(ctx, &copied, nil)).To(BeEmpty(), "the copy, with both versions deleted")
			emptied(ctx, &copied)
		}, SpecTimeout(2*time.Minute))
	}
	It("keep a version whole without another, one of whose references was refused to the first completion sent again", func(ctx SpecContext) {
		gw := rgwpause.Start(ctx, w)
		u := begin(ctx, w.rgwGo, "k", "", twoParts...)
		landing, done := stallsAt(ctx, gw, u, link())
		w.lapse(ctx, u)
		other := completeAs(ctx, u, w.radosgw)
		Expect(other.err).NotTo(HaveOccurred())
		Expect(landing.Release()).To(Succeed())
		current := <-done
		g, tap := w.tapped(ctx)
		tap.On(cephtap.Calls("get"), cephtap.Object(w.partObject(ctx, u, 2, 1))).Refuse(cephtap.EIO)
		completeAs(ctx, u, g).refused("rgw-go")
		Expect(completeAs(ctx, u, g)).To(Equal(current))
		apart(ctx, u, aws.ToString(current.version), aws.ToString(other.version))
		emptied(ctx, u)
	}, SpecTimeout(2*time.Minute))
	It("leave nothing stored once the version is deleted, where the first completion sent again could not drop a reference and the next did", func(ctx SpecContext) {
		u := begin(ctx, w.rgwGo, "k", "", twoParts...)
		first := completeAs(ctx, u, w.rgwGo)
		g, tap := w.tapped(ctx)
		tap.On(cephtap.Calls("put"), cephtap.Object(w.partObject(ctx, u, 2, 1))).Refuse(cephtap.EIO)
		got, _ := costs(ctx, u, g, tap, 2)
		Expect(got).To(HaveEach(first))
		only(ctx, u, first)
		emptied(ctx, u)
	})
	It("leave a radosgw's version whole that locked the upload while rgw-go's lock had lapsed, where the answer to rgw-go's removal of it is lost", func(ctx SpecContext) {
		gw := rgwpause.Start(ctx, w)
		g, tap := w.tapped(ctx)
		u := begin(ctx, w.rgwGo, "k", "", twoParts...)
		unprepared, done := stallsAt(ctx, gw, u, rgwpause.At{Pool: link().Pool, Step: "exec rgw.bucket_prepare_op"})
		w.lapse(ctx, u)
		var landing *rgwpause.Hold
		tap.On(cephtap.Object(metaOf(ctx, u)), cephtap.Calls("obj_remove")).After(func(context.Context, cephtap.Op) {
			defer GinkgoRecover()
			landing = gw.Hold(headWrite())
			Expect(unprepared.Release()).To(Succeed())
			Expect(landing.Reached(ctx)).Error().NotTo(HaveOccurred())
		}).LoseReply()
		first := completeAs(ctx, u, g)
		Expect(first.err).NotTo(HaveOccurred())
		Expect(landing.Release()).To(Succeed())
		<-done
		theirs := slices.DeleteFunc(listed(ctx, w.rgwGo, "k"), func(id string) bool { return id == aws.ToString(first.version) })
		Expect(theirs).To(HaveLen(1))
		apart(ctx, u, theirs[0], aws.ToString(first.version))
		emptied(ctx, u)
	}, SpecTimeout(2*time.Minute))
	for _, collected := range []bool{false, true} {
		It(fmt.Sprintf("answer a completion sent again 200 only for a whole version, where a radosgw's abort ended the upload of rgw-go's, stalled after its link, the parts collected %t", collected), func(ctx SpecContext) {
			g, tap := w.tapped(ctx)
			u := begin(ctx, w.rgwGo, "k", "", twoParts...)
			var again completed
			first := beforeRemoval(ctx, u, g, tap, func() {
				w.lapse(ctx, u)
				Expect(abort(ctx, w.radosgw, u)).To(Succeed())
				if collected {
					w.collect(ctx)
				}
				again = completeAs(ctx, u, w.rgwGo)
				w.collect(ctx)
			})
			if collected {
				again.refused("the second rgw-go")
				first.refused("the first")
				Expect(listed(ctx, w.rgwGo, "k")).To(BeEmpty())
			} else {
				Expect(again).To(Equal(first))
				only(ctx, u, again)
			}
			emptied(ctx, u)
		})
	}
	for _, kept := range []string{"the one answered for", "the other"} {
		It("keep "+kept+" of two radosgws' versions whole without the other, after rgw-go answered a completion sent again 200", func(ctx SpecContext) {
			gw := rgwpause.Start(ctx, w)
			u := begin(ctx, w.rgwGo, "k", "", twoParts...)
			landing, done := stallsAt(ctx, gw, u, link())
			w.lapse(ctx, u)
			other := completeAs(ctx, u, w.radosgw)
			Expect(other.err).NotTo(HaveOccurred())
			Expect(landing.Release()).To(Succeed())
			current := <-done
			Expect(completeAs(ctx, u, w.rgwGo)).To(Equal(current))
			only(ctx, u, current, aws.ToString(other.version))
			if kept == "the other" {
				current, other = other, current
			}
			apart(ctx, u, aws.ToString(current.version), aws.ToString(other.version))
			emptied(ctx, u)
		}, SpecTimeout(2*time.Minute))
	}
	It("keep rgw-go's version that a completion sent again was answered 200 for, though a radosgw stored one before its link", func(ctx SpecContext) {
		g, tap := w.tapped(ctx)
		u := begin(ctx, w.rgwGo, "k", "", twoParts...)
		var second, again completed
		tap.On(cephtap.Writes, cephtap.Calls("bucket_link_olh")).Before(func(context.Context, cephtap.Op) {
			defer GinkgoRecover()
			w.lapse(ctx, u)
			second = completeAs(ctx, u, w.radosgw)
		}).Send()
		beforeRemoval(ctx, u, g, tap, func() { again = completeAs(ctx, u, w.rgwGo) }).refused("the stalled rgw-go")
		Expect(second.err).NotTo(HaveOccurred())
		Expect(again.version).NotTo(Equal(second.version))
		only(ctx, u, again, aws.ToString(second.version))
		apart(ctx, u, aws.ToString(again.version), aws.ToString(second.version))
		emptied(ctx, u)
	})
	It("keep both, each whole without the other, where a completion sent again was answered 200 for a radosgw's before rgw-go linked its own", func(ctx SpecContext) {
		g, tap := w.tapped(ctx)
		u := begin(ctx, w.rgwGo, "k", "", twoParts...)
		var second, again completed
		tap.On(cephtap.Writes, cephtap.Calls("bucket_link_olh")).Before(func(context.Context, cephtap.Op) {
			defer GinkgoRecover()
			w.lapse(ctx, u)
			second = completeAs(ctx, u, w.radosgw)
			again = completeAs(ctx, u, w.rgwGo)
		}).Send()
		first := completeAs(ctx, u, g)
		Expect(second.err).NotTo(HaveOccurred())
		Expect(again).To(Equal(second))
		only(ctx, u, first, aws.ToString(second.version))
		apart(ctx, u, aws.ToString(first.version), aws.ToString(second.version))
		emptied(ctx, u)
	})
	It("refuse a completion sent again while a client's write of a version is under way, and leave nothing stored once every version is deleted", func(ctx SpecContext) {
		u := begin(ctx, w.rgwGo, "k", "", twoParts...)
		only(ctx, u, completeAs(ctx, u, w.rgwGo))
		g, tap := w.tapped(ctx)
		lands := putting(ctx, g, tap, "k", setsManifest)
		completeAs(ctx, u, w.rgwGo).refused("rgw-go")
		lands()
		emptied(ctx, u)
	})
	It("refuse a completion sent again that cannot get references on the parts", func(ctx SpecContext) {
		u := begin(ctx, w.rgwGo, "k", "", twoParts...)
		first := completeAs(ctx, u, w.rgwGo)
		only(ctx, u, first)
		g, tap := w.tapped(ctx)
		tap.On(cephtap.Writes, cephtap.Calls("get")).Refuse(cephtap.EIO)
		completeAs(ctx, u, g).refused("rgw-go")
		Expect(completeAs(ctx, u, g)).To(Equal(first))
		emptied(ctx, u)
	})

	It("leave the null version of a radosgw that stalled before its head write while the bucket was suspended, and refuse rgw-go's", func(ctx SpecContext) {
		gw := rgwpause.Start(ctx, w)
		u := begin(ctx, w.rgwGo, "k", "", twoParts...)
		w.version(ctx, types.BucketVersioningStatusSuspended)
		landing, done := stalls(ctx, gw, u)
		w.version(ctx, types.BucketVersioningStatusEnabled)
		w.lapse(ctx, u)
		completeAs(ctx, u, w.rgwGo).refused("rgw-go")
		Expect(landing.Release()).To(Succeed())
		Expect((<-done).err).NotTo(HaveOccurred())
		only(ctx, u, completed{version: aws.String("null")})
	})

	// Each history has a key of its own. rgw-go is stalled after its link, and the
	// radosgw is before one of its requests, reads among them, when rgw-go goes on.
	for _, older := range []bool{false, true} {
		for _, again := range []bool{false, true} {
			for _, lapsed := range []bool{false, true} {
				It(fmt.Sprintf("leave a radosgw's version whole, whichever of its requests it stands before when rgw-go goes on, on a key with another version %t, part 2 sent again %t, its lock lapsed %t", older, again, lapsed), func(ctx SpecContext) {
					g, tap := w.tapped(ctx)
					gw := rgwpause.Start(ctx, w)
					type history struct {
						what          string
						u, n          *upload
						first, second completed
					}
					run := func(what string, radosgw func(n *upload) func() completed) history {
						GinkgoHelper()
						key := strings.NewReplacer(" ", "-", "/", "-", ":", "-").Replace(what)
						if older {
							put(ctx, w.rgwGo, key, "older", "")
						}
						u := begin(ctx, w.rgwGo, key, "", twoParts...)
						h := history{what: what, u: u, n: u}
						var goOn func() completed
						h.first = beforeRemoval(ctx, u, g, tap, func() {
							w.lapse(ctx, u)
							if again {
								h.n = w.resend(ctx, u, 2)
							}
							if goOn = radosgw(h.n); lapsed {
								w.lapseIfThere(ctx, u)
							}
						})
						h.second = goOn()
						return h
					}
					pools := []meta.Pool{w.ZoneParams().PlacementPools["default-placement"].IndexPool, dataPool(), w.ZoneParams().PlacementPools["default-placement"].DataExtraPool}
					var sent []rgwpause.Call
					run("whole", func(n *upload) func() completed {
						before := len(gw.Calls())
						second := completeAs(ctx, n, cephtest.S3Client(gw.URL, "ALICE", "secret"))
						sent = gw.Calls()[before:]
						return func() completed { return second }
					})
					var all []history
					for _, pool := range pools {
						requests := 0
						for _, c := range sent {
							if c.Pool == pool {
								requests++
							}
						}
						Expect(requests).To(BeNumerically(">", 2), "the radosgw's requests to %v", pool)
						for nth := 1; nth <= requests; nth++ {
							all = append(all, run(fmt.Sprintf("%s %d", pool, nth), func(n *upload) func() completed {
								hold, done := stallsAt(ctx, gw, n, rgwpause.At{Pool: pool, Nth: nth})
								return func() completed {
									Expect(hold.Release()).To(Succeed())
									return <-done
								}
							}))
						}
					}
					// A radosgw that stood before its lock answers 200 without a version id
					// for the version it finds.
					var twice []history
					for range 2 { // the reads carry out what a stopped replay left
						w.collect(ctx)
						for _, h := range all {
							if h.second.err == nil && h.second.version != nil {
								Expect(w.fault(ctx, h.n, h.second.version)).To(BeEmpty(), "the radosgw stood before %s", h.what)
							}
							if h.first.err != nil {
								continue
							}
							if h.second.err == nil && h.second.version != nil {
								twice = append(twice, h)
								continue
							}
							Expect(w.fault(ctx, h.u, h.first.version)).To(BeEmpty(), "rgw-go's, the radosgw stood before %s", h.what)
						}
					}
					// Only a radosgw that lost the lock before it prepared goes unseen, and
					// rgw-go's version then loses what the radosgw frees (docs/differences.md).
					if !lapsed {
						Expect(twice).To(BeEmpty())
					}
				}, SpecTimeout(4*time.Minute))
			}
		}
	}

	for _, at := range []string{"its head write", "its link"} {
		for _, older := range []bool{false, true} {
			It(fmt.Sprintf("leave a radosgw's version whole, whichever write of its withdrawal rgw-go stops before, the radosgw before %s, on a key with another version %t", at, older), func(ctx SpecContext) {
				g, tap := w.tapped(ctx)
				gw := rgwpause.Start(ctx, w)
				var us []*upload
				var second []completed
				for k, stopped := 0, true; stopped; k++ {
					key := fmt.Sprintf("k%d", k)
					if older {
						put(ctx, w.rgwGo, key, "older", "")
					}
					u := begin(ctx, w.rgwGo, key, "", twoParts...)
					var hold *rgwpause.Hold
					var done chan completed
					var dead *cephtap.Arm
					beforeRemoval(ctx, u, g, tap, func() {
						w.lapse(ctx, u)
						hold, done = stallsAt(ctx, gw, u, map[string]rgwpause.At{"its head write": headWrite(), "its link": link()}[at])
						dead = tap.On(cephtap.Writes).Skip(k).Every().MayTakeNone().Refuse(cephtap.EIO)
					})
					stopped = dead.Hits() > 0
					dead.Disarm()
					Expect(hold.Release()).To(Succeed())
					us, second = append(us, u), append(second, <-done)
				}
				Expect(len(us)).To(BeNumerically(">", 6), "the writes of a withdrawal")
				for range 2 {
					w.collect(ctx)
					for i, u := range us {
						if second[i].err == nil {
							Expect(w.fault(ctx, u, second[i].version)).To(BeEmpty(), "rgw-go stopped before write %d", i)
						}
					}
				}
			}, SpecTimeout(4*time.Minute))
		}
	}

	for _, stalled := range []string{"head write", "link"} {
		for _, at := range []string{"its head write", "its link", "its removal of the upload"} {
			for _, again := range []bool{false, true} {
				It(fmt.Sprintf("leave the version of a radosgw halfway where rgw-go, stalled before its %s, takes its lapsed lock back, the radosgw before %s, part 2 sent again %t", stalled, at, again), func(ctx SpecContext) {
					g, tap := w.tapped(ctx)
					gw := rgwpause.Start(ctx, w)
					u := begin(ctx, w.rgwGo, "k", "", twoParts...)
					n := u
					var hold *rgwpause.Hold
					var done chan completed
					tap.On(cephtap.Writes, map[string]cephtap.Match{"head write": setsManifest, "link": cephtap.Calls("bucket_link_olh")}[stalled]).Before(func(context.Context, cephtap.Op) {
						defer GinkgoRecover()
						w.lapse(ctx, u)
						if again {
							n = w.resend(ctx, u, 2)
						}
						hold, done = stallsAt(ctx, gw, n, map[string]rgwpause.At{"its head write": headWrite(), "its link": link(), "its removal of the upload": metaRemoval(ctx, u)}[at])
						w.lapse(ctx, u)
					}).Send()
					first := completeAs(ctx, u, g)
					Expect(hold.Release()).To(Succeed())
					only(ctx, n, <-done)
					first.refused("rgw-go")
					if !again { // else what a lapsed lock keeps from the GC is leaked, and logged
						emptied(ctx, u)
					}
				}, SpecTimeout(2*time.Minute))
			}
		}
	}

	for _, reader := range []string{"radosgw", "rgw-go"} {
		for _, at := range []string{"its head write", "its link"} {
			It("leave one version whole where "+reader+" reads the key between rgw-go's withdrawal and a radosgw's link, the radosgw before "+at+", on a key with no other version", func(ctx SpecContext) {
				g, tap := w.tapped(ctx)
				gw := rgwpause.Start(ctx, w)
				u := begin(ctx, w.rgwGo, "k", "", twoParts...)
				var hold *rgwpause.Hold
				var done chan completed
				beforeRemoval(ctx, u, g, tap, func() {
					w.lapse(ctx, u)
					hold, done = stallsAt(ctx, gw, u, map[string]rgwpause.At{"its head write": headWrite(), "its link": link()}[at])
				}).refused("rgw-go")
				_, err := both()[reader].GetObject(ctx, &awss3.GetObjectInput{Bucket: aws.String("mixed"), Key: aws.String("k")})
				Expect(statusOf(err)).To(Equal(http.StatusNotFound))
				Expect(hold.Release()).To(Succeed())
				second := <-done
				if at == "its head write" {
					Expect(statusOf(second.err)).To(Equal(http.StatusNotFound), "the key's OLH went: %v", second.err)
					w.lapseIfThere(ctx, u)
					second = completeAs(ctx, u, w.rgwGo)
				}
				only(ctx, u, second)
			}, SpecTimeout(2*time.Minute))
		}
	}

	// recorded has rgw-go write and link a version of u and stall, or stop for
	// good, a radosgw complete u up to the request at names, and retry finish
	// rgw-go's.
	recorded := func(ctx context.Context, u *upload, at rgwpause.At, retry *awss3.Client, stops bool) (first, retried, second completed) {
		GinkgoHelper()
		g, tap := w.tapped(ctx)
		gw := rgwpause.Start(ctx, w)
		first = beforeRemoval(ctx, u, g, tap, func() {
			w.lapse(ctx, u)
			hold, done := stallsAt(ctx, gw, u, at)
			w.lapse(ctx, u)
			retried = completeAs(ctx, u, retry)
			Expect(hold.Release()).To(Succeed())
			second = <-done
			if stops {
				tap.On(cephtap.Writes).Every().Refuse(cephtap.EIO)
			}
		})
		return first, retried, second
	}
	It("leave a radosgw's version where a retry comes to finish rgw-go's before its head write", func(ctx SpecContext) {
		u := begin(ctx, w.rgwGo, "k", "", twoParts...)
		first, retried, second := recorded(ctx, u, headWrite(), w.rgwGo, false)
		first.refused("the stopped rgw-go")
		retried.refused("the retry")
		only(ctx, u, second)
	}, SpecTimeout(2*time.Minute))
	It("leave rgw-go's version where a retry finishes it past the tag timeout of a radosgw before its head write", func(ctx SpecContext) {
		u := begin(ctx, w.rgwGo, "k", "", twoParts...)
		first, retried, second := recorded(ctx, u, headWrite(), w.later(ctx, 5*time.Minute), false)
		Expect(statusOf(second.err)).To(Equal(http.StatusNotFound))
		only(ctx, u, retried)
		Expect(first).To(Equal(retried))
	}, SpecTimeout(2*time.Minute))
	for _, at := range []string{"its link", "its removal of the upload"} {
		for _, deleted := range []string{"rgw-go's", "the radosgw's"} {
			for _, stops := range []bool{false, true} {
				It(fmt.Sprintf("leave both, each whole without the other, where a retry finishes rgw-go's, which stopped for good %t, once a radosgw's head is written, before %s, and %s is deleted", stops, at, deleted), func(ctx SpecContext) {
					u := begin(ctx, w.rgwGo, "k", "", twoParts...)
					_, retried, second := recorded(ctx, u, map[string]rgwpause.At{"its link": link(), "its removal of the upload": metaRemoval(ctx, u)}[at], w.rgwGo, stops)
					only(ctx, u, retried, aws.ToString(second.version))
					Expect(second.err).NotTo(HaveOccurred())
					Expect(w.fault(ctx, u, second.version)).To(BeEmpty())
					if deleted == "rgw-go's" {
						apart(ctx, u, aws.ToString(second.version), aws.ToString(retried.version))
					} else {
						apart(ctx, u, aws.ToString(retried.version), aws.ToString(second.version))
					}
					emptied(ctx, u)
				}, SpecTimeout(2*time.Minute))
			}
		}
	}

	// The first rgw-go goes on, and ends, while the second's retry stands before
	// its k-th write, from which on it goes on too, or stops for good with the lock.
	for at, stands := range map[string]func() rgwpause.At{"its head write": headWrite, "its link": link} {
		whole := func(ctx SpecContext, stops bool) {
			gw := rgwpause.Start(ctx, w)
			g, tap := w.tapped(ctx)
			other, otherTap := w.tapped(ctx)
			for k := 0; ; k++ {
				u := begin(ctx, w.rgwGo, fmt.Sprintf("k%d", k), "", twoParts...)
				stalled, goOn, one := make(chan struct{}), make(chan struct{}), make(chan completed, 1)
				go func() {
					one <- beforeRemoval(ctx, u, g, tap, func() {
						close(stalled)
						<-goOn
					})
				}()
				Eventually(stalled).WithContext(ctx).WithTimeout(time.Minute).Should(BeClosed())
				w.lapse(ctx, u)
				landing, done := stallsAt(ctx, gw, u, stands())
				w.lapse(ctx, u)
				var first completed
				goes := sync.OnceFunc(func() {
					close(goOn)
					first = <-one
				})
				between := otherTap.On(cephtap.Writes).Skip(k).MayTakeNone().Before(func(context.Context, cephtap.Op) { goes() })
				var arm *cephtap.Arm
				if stops {
					arm = between.Every().Refuse(cephtap.ETIMEDOUT)
				} else {
					arm = between.Send()
				}
				second := completeAs(ctx, u, other)
				arm.Disarm()
				ended := arm.Hits() == 0
				goes()
				Expect(landing.Release()).To(Succeed())
				acknowledged := map[string]bool{}
				for _, c := range []completed{first, second, <-done} {
					if c.err == nil {
						acknowledged[aws.ToString(c.version)] = true
					}
				}
				if !stops {
					Expect(acknowledged).NotTo(BeEmpty(), "write %d", k)
				}
				w.collect(ctx)
				ids := listed(ctx, w.rgwGo, u.key)
				Expect(ids).To(ContainElements(slices.Collect(maps.Keys(acknowledged))), "write %d", k)
				for _, id := range ids {
					Expect(w.fault(ctx, u, aws.String(id))).To(BeEmpty(), "write %d", k)
				}
				if len(ids) == 2 {
					apart(ctx, u, ids[k%2], ids[1-k%2])
				}
				if ended {
					Expect(k).To(BeNumerically(">", 1))
					break
				}
			}
		}
		It("leave each version answered 200 for whole without the other, where rgw-go goes on while another's retry holds the lock and a radosgw is before "+at, func(ctx SpecContext) {
			whole(ctx, false)
		}, SpecTimeout(5*time.Minute))
		It("leave each version answered 200 for whole without the other, where rgw-go goes on after another's retry stopped with the lock and a radosgw is before "+at, func(ctx SpecContext) {
			whole(ctx, true)
		}, SpecTimeout(5*time.Minute))
	}

	for _, what := range slices.Sorted(maps.Keys(unlearned)) {
		It("leave a radosgw's version that is yet to be stored alone, where rgw-go does not learn "+what, func(ctx SpecContext) {
			g, tap := w.tapped(ctx)
			gw := rgwpause.Start(ctx, w)
			u := begin(ctx, w.rgwGo, "k", "", twoParts...)
			var landing *rgwpause.Hold
			var done chan completed
			beforeRemoval(ctx, u, g, tap, func() {
				w.lapse(ctx, u)
				landing, done = stalls(ctx, gw, u)
				unlearned[what](tap, cephtap.Object(metaOf(ctx, u)))
			}).refused("rgw-go")
			Expect(landing.Release()).To(Succeed())
			second := <-done
			if statusOf(second.err) == http.StatusNotFound { // rgw-go's removal took the key's OLH
				w.lapseIfThere(ctx, u)
				second = completeAs(ctx, u, w.rgwGo)
			}
			only(ctx, u, second)
			emptied(ctx, u)
		}, SpecTimeout(2*time.Minute))
	}
	It("leave both, each whole without the other, where rgw-go cannot read the key's versions once the upload is gone", func(ctx SpecContext) {
		g, tap := w.tapped(ctx)
		u := begin(ctx, w.rgwGo, "k", "", twoParts...)
		var mine string
		var second completed
		var stop *cephtap.Arm
		first := beforeRemoval(ctx, u, g, tap, func() {
			mine = listed(ctx, w.rgwGo, "k")[0]
			w.lapse(ctx, u)
			second = completeAs(ctx, u, w.radosgw)
			stop = tap.On(cephtap.Reads, cephtap.Calls("bi_get")).Every().Refuse(cephtap.EIO)
		})
		stop.Disarm()
		Expect(statusOf(first.err)).To(Equal(http.StatusInternalServerError), "%v", first.err)
		only(ctx, u, second, mine)
		apart(ctx, u, aws.ToString(second.version), mine)
		emptied(ctx, u)
	}, SpecTimeout(2*time.Minute))
	// Where no other completion comes, the parts go with rgw-go's version. ends
	// is what the first rgw-go's removal of the upload meets, and then the upload's
	// end, if it still stands.
	for what, ends := range map[string]struct {
		meets  func(ctx context.Context, u *upload, tap *cephtap.Tap)
		status int
	}{
		"its lock lapsed": {func(ctx context.Context, u *upload, tap *cephtap.Tap) {
			atRemoval(ctx, u, tap, func() { w.lapse(ctx, u) })
		}, http.StatusOK},
		"the answer to its removal of the upload was lost": {func(ctx context.Context, u *upload, tap *cephtap.Tap) {
			tap.On(cephtap.Object(metaOf(ctx, u)), cephtap.Calls("obj_remove")).LoseReply()
		}, http.StatusOK},
		"its removal of the upload failed": {func(ctx context.Context, u *upload, tap *cephtap.Tap) {
			tap.On(cephtap.Object(metaOf(ctx, u)), cephtap.Calls("obj_remove")).Refuse(cephtap.EIO)
		}, http.StatusOK},
		"it did not learn who holds the upload": {func(ctx context.Context, u *upload, tap *cephtap.Tap) {
			atRemoval(ctx, u, tap, func() {
				w.lapse(ctx, u)
				Expect(w.uploads(ctx).LockExclusive(ctx, metaOf(ctx, u), "RGWCompleteMultipart", "", "", 10*time.Minute, 0)).To(Succeed())
				unlearned["who holds the upload"](tap, cephtap.Object(metaOf(ctx, u)))
			})
		}, http.StatusInternalServerError},
	} {
		It("leave each version whole without the other, where "+what+", and a radosgw completes the upload again", func(ctx SpecContext) {
			g, tap := w.tapped(ctx)
			u := begin(ctx, w.rgwGo, "k", "", twoParts...)
			ends.meets(ctx, u, tap)
			first := completeAs(ctx, u, g)
			mine := listed(ctx, w.rgwGo, "k")[0]
			if first.err == nil {
				Expect(aws.ToString(first.version)).To(Equal(mine))
			}
			w.lapseIfThere(ctx, u)
			second := completeAs(ctx, u, w.radosgw)
			// A radosgw names no version where the upload is gone.
			if theirs := aws.ToString(second.version); theirs != "" {
				Expect(theirs).NotTo(Equal(mine))
				only(ctx, u, second, mine)
				apart(ctx, u, mine, theirs)
			}
			w.collect(ctx)
			Expect(w.fault(ctx, u, aws.String(mine))).To(BeEmpty())
			emptied(ctx, u)
		}, SpecTimeout(2*time.Minute))
		for _, by := range []string{"a retry", "an abort"} {
			It("leave nothing stored once rgw-go's version is deleted, where "+what+", nobody else completed the upload, and "+by+" follows", func(ctx SpecContext) {
				g, tap := w.tapped(ctx)
				u := begin(ctx, w.rgwGo, "k", "", twoParts...)
				ends.meets(ctx, u, tap)
				first := completeAs(ctx, u, g)
				if ends.status == http.StatusOK {
					Expect(first.err).NotTo(HaveOccurred())
				} else {
					Expect(statusOf(first.err)).To(Equal(ends.status), "%v", first.err)
				}
				w.lapseIfThere(ctx, u)
				if by == "a retry" {
					retried := completeAs(ctx, u, w.rgwGo)
					Expect(retried.err).NotTo(HaveOccurred())
					only(ctx, u, retried)
				} else if _, err := w.rgwGo.AbortMultipartUpload(ctx, &awss3.AbortMultipartUploadInput{Bucket: aws.String("mixed"), Key: aws.String("k"), UploadId: aws.String(u.id)}); err != nil {
					Expect(statusOf(err)).To(Equal(http.StatusNotFound))
				}
				emptied(ctx, u)
			}, SpecTimeout(2*time.Minute))
		}
	}
	It("leave nothing stored once an abort ends an upload whose retry gave rgw-go's version references and did not link it", func(ctx SpecContext) {
		g, tap := w.tapped(ctx)
		u := begin(ctx, w.rgwGo, "k", "", twoParts...)
		// Refused with ETIMEDOUT, the link may have landed: the version stays.
		stop := tap.On(cephtap.Writes, cephtap.Calls("bucket_link_olh")).Every().Refuse(cephtap.ETIMEDOUT)
		Expect(completeAs(ctx, u, g).err).To(HaveOccurred())
		refs := tap.Record(cephtap.Calls("get"))
		Expect(completeAs(ctx, u, g).err).To(HaveOccurred())
		stop.Disarm()
		Expect(refs.Ops()).NotTo(BeEmpty())
		Expect(w.later(ctx, 2*time.Hour).AbortMultipartUpload(ctx, &awss3.AbortMultipartUploadInput{Bucket: aws.String("mixed"), Key: aws.String("k"), UploadId: aws.String(u.id)})).Error().NotTo(HaveOccurred())
		w.collect(ctx)
		Expect(w.stored(ctx)).To(ConsistOf("_k"), "the key's OLH head, which holds no data")
	}, SpecTimeout(2*time.Minute))
	It("answer no retry 200 for rgw-go's version, a part of which went to the GC since a radosgw stored another", func(ctx SpecContext) {
		g, tap := w.tapped(ctx)
		gw := rgwpause.Start(ctx, w)
		u := begin(ctx, w.rgwGo, "k", "", twoParts...)
		n := *u // the same bodies, so that the retry's ETag is the version's
		var retried, second completed
		beforeRemoval(ctx, u, g, tap, func() {
			w.lapse(ctx, u)
			n.parts = []types.CompletedPart{u.parts[0], u.send(ctx, w.rgwGo, 2, twoParts[1])}
			removing, done := stallsAt(ctx, gw, &n, metaRemoval(ctx, u))
			w.lapse(ctx, u)
			w.collect(ctx)
			retried = completeAs(ctx, &n, w.rgwGo)
			Expect(removing.Release()).To(Succeed())
			second = <-done
		}).refused("rgw-go")
		retried.lacksAPart()
		only(ctx, &n, second)
		emptied(ctx, u)
	}, SpecTimeout(2*time.Minute))

	for _, recorded := range []bool{true, false} {
		It(fmt.Sprintf("leave a version whole that a retry answered 200 for as its lock lapsed, where a radosgw completes with part 2 sent again since, the version recorded %t", recorded), func(ctx SpecContext) {
			g, tap := w.tapped(ctx)
			u := begin(ctx, w.rgwGo, "k", "", twoParts...)
			var n *upload
			var second, third completed
			if recorded {
				tap.On(cephtap.Object(metaOf(ctx, u)), cephtap.Calls("obj_remove")).Refuse(cephtap.EIO)
				Expect(completeAs(ctx, u, g).err).NotTo(HaveOccurred())
			} else {
				gw := rgwpause.Start(ctx, w)
				_, done := stallsAt(ctx, gw, u, metaRemoval(ctx, u))
				gw.Kill()
				Expect((<-done).err).To(HaveOccurred())
				w.lapse(ctx, u)
			}
			second = beforeRemoval(ctx, u, g, tap, func() {
				w.lapse(ctx, u)
				n = w.resend(ctx, u, 2)
			})
			Expect(second.err).NotTo(HaveOccurred())
			w.lapse(ctx, u)
			third = completeAs(ctx, n, w.radosgw)
			only(ctx, u, second, aws.ToString(third.version))
			Expect(third.err).NotTo(HaveOccurred())
			Expect(w.fault(ctx, n, third.version)).To(BeEmpty())
			apart(ctx, u, aws.ToString(second.version), aws.ToString(third.version))
			emptied(ctx, u)
		}, SpecTimeout(2*time.Minute))
	}

	// A radosgw's abort queues the parts before it removes the upload, whatever
	// version names them.
	for _, collected := range []bool{false, true} {
		It(fmt.Sprintf("answer 200 only for a whole version where a radosgw's abort ends the upload of rgw-go's, stalled after its link, the parts collected %t", collected), func(ctx SpecContext) {
			g, tap := w.tapped(ctx)
			u := begin(ctx, w.rgwGo, "k", "", twoParts...)
			first := beforeRemoval(ctx, u, g, tap, func() {
				w.lapse(ctx, u)
				Expect(w.radosgw.AbortMultipartUpload(ctx, &awss3.AbortMultipartUploadInput{Bucket: aws.String("mixed"), Key: aws.String("k"), UploadId: aws.String(u.id)})).Error().NotTo(HaveOccurred())
				if collected {
					w.collect(ctx)
				}
			})
			if collected {
				first.refused("rgw-go")
				Expect(listed(ctx, w.rgwGo, "k")).To(BeEmpty())
			} else {
				only(ctx, u, first)
			}
			emptied(ctx, u)
		})
	}
	It("answer 200 for a version a client deleted before rgw-go looked for another, and leave nothing stored", func(ctx SpecContext) {
		g, tap := w.tapped(ctx)
		u := begin(ctx, w.rgwGo, "k", "", twoParts...)
		first := beforeRemoval(ctx, u, g, tap, func() {
			w.lapse(ctx, u)
			Expect(w.rgwGo.DeleteObject(ctx, &awss3.DeleteObjectInput{Bucket: aws.String("mixed"), Key: aws.String("k"), VersionId: aws.String(listed(ctx, w.rgwGo, "k")[0])})).Error().NotTo(HaveOccurred())
		})
		Expect(first.err).NotTo(HaveOccurred())
		Expect(listed(ctx, w.rgwGo, "k")).To(BeEmpty())
		emptied(ctx, u)
	})
	It("refuse a retry that cannot get references on the parts, and answer the next 200", func(ctx SpecContext) {
		g, tap := w.tapped(ctx)
		other, otherTap := w.tapped(ctx)
		u := begin(ctx, w.rgwGo, "k", "", twoParts...)
		var retried completed
		first := beforeRemoval(ctx, u, g, tap, func() {
			w.lapse(ctx, u)
			otherTap.On(cephtap.Writes, cephtap.Calls("get")).Refuse(cephtap.EIO)
			Expect(statusOf(completeAs(ctx, u, other).err)).To(Equal(http.StatusInternalServerError))
			retried = completeAs(ctx, u, other)
		})
		Expect(retried).To(Equal(first))
		only(ctx, u, first)
		emptied(ctx, u)
	})
	It("leave nothing stored once the version of a radosgw that stopped before its removal of the upload is deleted, after rgw-go's retry", func(ctx SpecContext) {
		gw := rgwpause.Start(ctx, w)
		u := begin(ctx, w.rgwGo, "k", "", twoParts...)
		_, done := stallsAt(ctx, gw, u, metaRemoval(ctx, u))
		gw.Kill()
		Expect((<-done).err).To(HaveOccurred())
		w.lapse(ctx, u)
		only(ctx, u, completeAs(ctx, u, w.rgwGo))
		emptied(ctx, u)
	}, SpecTimeout(2*time.Minute))
	It("finish the version of a radosgw that stopped before its removal of the upload, its index entries lost since", func(ctx SpecContext) {
		gw := rgwpause.Start(ctx, w)
		u := begin(ctx, w.rgwGo, "k", "", twoParts...)
		_, done := stallsAt(ctx, gw, u, metaRemoval(ctx, u))
		gw.Kill()
		Expect((<-done).err).To(HaveOccurred())
		w.lapse(ctx, u)
		id := listed(ctx, w.rgwGo, "k")[0]
		Expect(w.EditIndexForTest(ctx, w.bucket(ctx), meta.ObjKey{Name: "k"}, func(omap map[string][]byte) (map[string][]byte, []string) {
			var its []string
			for name := range omap {
				if strings.Contains(name, id) {
					its = append(its, name)
				}
			}
			return nil, its
		})).To(Succeed())
		Expect(listed(ctx, w.rgwGo, "k")).To(BeEmpty())
		retried := completeAs(ctx, u, w.rgwGo)
		Expect(retried.err).NotTo(HaveOccurred())
		Expect(aws.ToString(retried.version)).To(Equal(id))
		w.collect(ctx)
		Expect(w.fault(ctx, u, retried.version)).To(BeEmpty())
	}, SpecTimeout(2*time.Minute))
	It("count rgw-go's version for no quota once it is removed again", func(ctx SpecContext) {
		g, tap, s := w.tappedStore(ctx)
		put(ctx, g, "other", "x", "")
		rec := *w.bucket(ctx)
		rec.Info.Quota = meta.Quota{Enabled: true, MaxSize: -1, MaxObjects: -1}
		Expect(s.CheckQuota(ctx, &rec, rec.Info.Owner, 0, 0)).To(Succeed(), "which fills the cache")
		u := begin(ctx, w.rgwGo, "k", "", twoParts...)
		var before uint64
		beforeRemoval(ctx, u, g, tap, func() {
			before = driver.CachedBucketStatsForTest(s, &rec).NumObjects
			w.lapse(ctx, u)
			Expect(completeAs(ctx, u, w.radosgw).err).NotTo(HaveOccurred())
		}).refused("rgw-go")
		Expect(driver.CachedBucketStatsForTest(s, &rec).NumObjects).To(Equal(before - 1))
	})

	It("leave both where rgw-go's cannot get references of its own on the parts", func(ctx SpecContext) {
		g, tap := w.tapped(ctx)
		u := begin(ctx, w.rgwGo, "k", "", twoParts...)
		var mine string
		var second completed
		beforeRemoval(ctx, u, g, tap, func() {
			mine = listed(ctx, w.rgwGo, "k")[0]
			w.lapse(ctx, u)
			second = completeAs(ctx, u, w.radosgw)
			tap.On(cephtap.Writes, cephtap.Calls("get")).Refuse(cephtap.EIO)
		}).refused("rgw-go")
		only(ctx, u, second, mine)
		Expect(w.fault(ctx, u, aws.String(mine))).To(BeEmpty())
	})
	It("answer no 200 for the only version of an upload whose lock lapsed until it has references of its own", func(ctx SpecContext) {
		g, tap := w.tapped(ctx)
		u := begin(ctx, w.rgwGo, "k", "", twoParts...)
		var mine string
		first := beforeRemoval(ctx, u, g, tap, func() {
			mine = listed(ctx, w.rgwGo, "k")[0]
			w.lapse(ctx, u)
			tap.On(cephtap.Writes, cephtap.Calls("get")).Refuse(cephtap.EIO)
		})
		Expect(statusOf(first.err)).To(Equal(http.StatusInternalServerError), "%v", first.err)
		w.lapseIfThere(ctx, u)
		retried := completeAs(ctx, u, w.rgwGo)
		Expect(aws.ToString(retried.version)).To(Equal(mine))
		only(ctx, u, retried)
		emptied(ctx, u)
	})
	It("leave nothing of rgw-go's version where the answer to its removal is lost", func(ctx SpecContext) {
		g, tap := w.tapped(ctx)
		u := begin(ctx, w.rgwGo, "k", "", twoParts...)
		var second completed
		beforeRemoval(ctx, u, g, tap, func() {
			w.lapse(ctx, u)
			second = completeAs(ctx, u, w.radosgw)
			tap.On(cephtap.In(dataPool()), cephtap.Calls("obj_remove")).LoseReply()
		}).refused("rgw-go")
		only(ctx, u, second)
		emptied(ctx, u)
	})
	It("leave the other's version whole where a client deleted rgw-go's just before its removal", func(ctx SpecContext) {
		g, tap := w.tapped(ctx)
		u := begin(ctx, w.rgwGo, "k", "", twoParts...)
		var second completed
		beforeRemoval(ctx, u, g, tap, func() {
			mine := listed(ctx, w.rgwGo, "k")[0]
			w.lapse(ctx, u)
			second = completeAs(ctx, u, w.radosgw)
			Expect(w.radosgw.DeleteObject(ctx, &awss3.DeleteObjectInput{Bucket: aws.String("mixed"), Key: aws.String("k"), VersionId: aws.String(mine)})).Error().NotTo(HaveOccurred())
		}).refused("rgw-go")
		only(ctx, u, second)
	})
	It("leave nothing stored for a part of rgw-go's that the GC took before its version goes", func(ctx SpecContext) {
		g, tap := w.tapped(ctx)
		u := begin(ctx, w.rgwGo, "k", "", twoParts...)
		var n *upload
		var second completed
		beforeRemoval(ctx, u, g, tap, func() {
			w.lapse(ctx, u)
			n = w.resend(ctx, u, 2)
			before := len(w.stored(ctx))
			second = completeAs(ctx, n, w.radosgw)
			w.collect(ctx)
			Expect(len(w.stored(ctx))).To(BeNumerically("<=", before), "the radosgw's head came, and part 2's first upload went")
		}).refused("rgw-go")
		only(ctx, n, second)
		emptied(ctx, u)
	})
	It("leave a radosgw's version where the upload is gone once rgw-go reads it again for a part sent since", func(ctx SpecContext) {
		g, tap := w.tapped(ctx)
		u := begin(ctx, w.rgwGo, "k", "", twoParts...)
		var n *upload
		var second completed
		beforeRemoval(ctx, u, g, tap, func() {
			n = w.resend(ctx, u, 2)
			tap.On(cephtap.Reads, cephtap.Object(metaOf(ctx, u)), cephtap.Has[*radosclient.GetXattrsStep]).Before(func(context.Context, cephtap.Op) {
				defer GinkgoRecover()
				w.lapse(ctx, u)
				second = completeAs(ctx, n, w.radosgw)
			}).Send()
		}).refused("rgw-go")
		only(ctx, n, second)
	})

	It("leave the null version rgw-go wrote while the bucket was suspended, though a radosgw completed the upload since", func(ctx SpecContext) {
		g, tap := w.tapped(ctx)
		u := begin(ctx, w.rgwGo, "k", "", twoParts...)
		w.version(ctx, types.BucketVersioningStatusSuspended)
		var second completed
		first := beforeRemoval(ctx, u, g, tap, func() {
			w.version(ctx, types.BucketVersioningStatusEnabled)
			w.lapse(ctx, u)
			second = completeAs(ctx, u, w.radosgw)
		})
		Expect(first.err).NotTo(HaveOccurred())
		only(ctx, u, second, "null")
		Expect(w.fault(ctx, u, aws.String("null"))).To(BeEmpty())
	})
	It("refuse rgw-go's null version while a radosgw's version, begun before the bucket was suspended, may name a part's earlier upload", func(ctx SpecContext) {
		gw := rgwpause.Start(ctx, w)
		u := begin(ctx, w.rgwGo, "k", "", twoParts...)
		landing, done := stalls(ctx, gw, u)
		w.lapse(ctx, u)
		n := resendBoth(ctx, w, u)
		w.version(ctx, types.BucketVersioningStatusSuspended)
		completeAs(ctx, n, w.rgwGo).refused("rgw-go")
		Expect(landing.Release()).To(Succeed())
		only(ctx, u, <-done)
	})
})

var _ = Describe("a completion retried after a refusal", cephtest.CheckCluster, func() {
	// refusal is an upload whose part 2 was sent twice, and whose first completion was
	// refused.
	refusal := func(ctx context.Context, w *mixedSite) *upload {
		GinkgoHelper()
		u := begin(ctx, w.rgwGo, "k", "", twoParts...)
		n := w.resend(ctx, u, 2)
		wrong := *n
		wrong.parts = []types.CompletedPart{{PartNumber: aws.Int32(9), ETag: n.parts[0].ETag}}
		Expect(completeAs(ctx, &wrong, w.rgwGo).err).To(HaveOccurred())
		return n
	}
	// again has such an upload completed at the second try, and checks that only the
	// object's parts are stored.
	again := func(ctx context.Context, w *mixedSite) (*upload, completed) {
		GinkgoHelper()
		n := refusal(ctx, w)
		got := completeAs(ctx, n, w.rgwGo)
		Expect(got.err).NotTo(HaveOccurred())
		w.collect(ctx)
		Expect(w.stored(ctx)).NotTo(ContainElement(HaveSuffix(n.id+".2")), "part 2's earlier upload")
		return n, got
	}
	It("leaves no part's earlier upload stored on an indexless bucket, which shows no write under way", func(ctx SpecContext) {
		w := newMixedSite(ctx, "", func(c *cephsite.Config) {
			pools := c.Params.PlacementPools["default-placement"]
			pools.IndexType = uint8(meta.IndexIndexless)
			c.Params.PlacementPools["default-placement"] = pools
		})
		n, _ := again(ctx, w)
		Expect(w.fault(ctx, n, nil)).To(BeEmpty())
	})
	// No version names it, and nothing else would count or free it.
	for status, at := range map[types.BucketVersioningStatus]cephtap.Match{
		"": setsManifest, types.BucketVersioningStatusSuspended: setsManifest, types.BucketVersioningStatusEnabled: cephtap.Calls("bucket_complete_op"),
	} {
		It(fmt.Sprintf("leaves no part's earlier upload stored beside a client's write of the key under way, versioning %q", status), func(ctx SpecContext) {
			w := newMixedSite(ctx, status)
			g, tap := w.tapped(ctx)
			lands := putting(ctx, g, tap, "k", at)
			if status == types.BucketVersioningStatusEnabled {
				n, got := again(ctx, w)
				Expect(w.fault(ctx, n, got.version)).To(BeEmpty())
				lands()
			} else { // the write may be another completion's
				n := refusal(ctx, w)
				completeAs(ctx, n, w.rgwGo).refused("rgw-go")
				lands()
				Expect(completeAs(ctx, n, w.rgwGo).err).NotTo(HaveOccurred())
				w.collect(ctx)
				Expect(w.stored(ctx)).NotTo(ContainElement(HaveSuffix(n.id+".2")), "part 2's earlier upload")
				Expect(w.fault(ctx, n, nil)).To(BeEmpty())
			}
			for _, id := range listed(ctx, w.rgwGo, "k") {
				Expect(w.rgwGo.DeleteObject(ctx, &awss3.DeleteObjectInput{Bucket: aws.String("mixed"), Key: aws.String("k"), VersionId: aws.String(id)})).Error().NotTo(HaveOccurred())
			}
			w.collect(ctx)
			Expect(w.stored(ctx)).To(BeEmpty())
		})
	}
})

// The upload has no record of the null version, which gets references of its own first.
var _ = Describe("a completion that finds the null version of a radosgw that stopped before its removal of the upload", cephtest.CheckCluster, func() {
	for _, status := range []types.BucketVersioningStatus{"", types.BucketVersioningStatusSuspended} {
		for _, by := range []string{"rgw-go", "radosgw"} {
			It(fmt.Sprintf("is refused where its lock lapses, and the next ends the upload, so that %s refuses the completion once the object is deleted, versioning %q", by, status), func(ctx SpecContext) {
				w := newMixedSite(ctx, status)
				u := begin(ctx, w.rgwGo, "k", "", twoParts...)
				w.stopped(ctx, u, func(ctx context.Context, g *awss3.Client) error { return completeAs(ctx, u, g).err })
				g, tap := w.tapped(ctx)
				tap.On(cephtap.Object(metaOID(w.bucket(ctx), "k", u.id)), cephtap.Calls("obj_remove")).Before(func(context.Context, cephtap.Op) {
					defer GinkgoRecover()
					w.lapse(ctx, u)
				}).Send()
				completeAs(ctx, u, g).refused("rgw-go")
				Expect(w.stands(ctx, u)).To(Equal(http.StatusOK))
				Expect(completeAs(ctx, u, g).err).NotTo(HaveOccurred())
				Expect(w.fault(ctx, u, nil)).To(BeEmpty())
				Expect(w.stands(ctx, u)).To(Equal(http.StatusNotFound))
				remove(ctx, w.rgwGo, "k")
				Expect(completeAs(ctx, u, map[string]*awss3.Client{"rgw-go": w.rgwGo, "radosgw": w.radosgw}[by]).err).To(HaveOccurred())
				w.collect(ctx)
				Expect(w.stored(ctx)).NotTo(ContainElement(ContainSubstring(u.id)))
			}, SpecTimeout(2*time.Minute))
		}
	}
})

var _ = Describe("two completions of an upload on a bucket resharded meanwhile, in a zone that logs data and so keeps the index it had", cephtest.CheckCluster, func() {
	It("leave a radosgw's version", func(ctx SpecContext) {
		// v20.2.4 writes the parts of its data log outside the zone's namespace.
		DeferCleanup(func(ctx SpecContext) {
			p, err := cephlink.Cluster().Pool(ctx, cephtest.RunPool(), "")
			Expect(err).NotTo(HaveOccurred())
			defer func() { Expect(p.Close()).To(Succeed()) }()
			var parts []string
			Expect(p.ListObjects(ctx, func(oid, _ string) error {
				if strings.HasPrefix(oid, "data_log.") {
					parts = append(parts, oid)
				}
				return nil
			})).To(Succeed())
			for _, oid := range parts {
				rm := radosclient.NewWriteOp()
				rm.Remove()
				Expect(p.Write(ctx, oid, rm, radosclient.OpFlagNone)).Error().NotTo(HaveOccurred())
			}
		}, NodeTimeout(30*time.Second))
		w := newMixedSite(ctx, types.BucketVersioningStatusEnabled, func(c *cephsite.Config) {
			c.Zone = meta.NewZone()
			c.Zone.Name, c.Zone.LogData = "default", true
		})
		Expect(w.Zone().LogData).To(BeTrue())
		// Its worker sends again what the index the bucket had refuses.
		g := w.Site.Gateway(ctx, nil, driver.Options{})
		runCtx, stop := context.WithCancel(context.WithoutCancel(ctx))
		done := make(chan error, 1)
		go func() { done <- g.Run(runCtx) }()
		DeferCleanup(func(ctx SpecContext) {
			stop()
			Eventually(done).WithContext(ctx).Should(Receive(Succeed()))
		}, NodeTimeout(30*time.Second))
		u := begin(ctx, w.rgwGo, "k", "", twoParts...)
		var second completed
		g.Tap.On(cephtap.Object(metaOID(w.bucket(ctx), u.key, u.id)), cephtap.Calls("obj_remove")).Before(func(context.Context, cephtap.Op) {
			defer GinkgoRecover()
			w.lapse(ctx, u)
			rgwpause.Admin(ctx, w, "bucket", "reshard", "--bucket", "mixed", "--num-shards", "13", "--yes-i-really-mean-it")
			second = completeAs(ctx, u, w.radosgw)
			put(ctx, w.radosgw, "k", "later", "")
		}).Send()
		completeAs(ctx, u, serve(g.Store.Store)).refused("rgw-go")
		Expect(second.err).NotTo(HaveOccurred())
		w.collect(ctx)
		w.rec = nil
		versions := listed(ctx, w.radosgw, "k")
		Expect(versions).To(HaveLen(2))
		Expect(versions).To(ContainElement(aws.ToString(second.version)))
		Expect(w.fault(ctx, u, second.version)).To(BeEmpty())
	}, SpecTimeout(2*time.Minute))
})
