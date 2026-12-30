//go:build integration

package driver_test

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	awshttp "github.com/aws/aws-sdk-go-v2/aws/transport/http"
	awss3 "github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jhoblitt/rgw-go/internal/lifecycle"
	"github.com/jhoblitt/rgw-go/internal/meta"
	"github.com/jhoblitt/rgw-go/internal/op"
	"github.com/jhoblitt/rgw-go/internal/radosclient"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephtap"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephtest"
	"github.com/jhoblitt/rgw-go/internal/testutil/rgwpause"
)

// sentPart is a part of len bytes, sent once or again.
type sentPart struct {
	n     int32
	again bool
	len   int
}

func (p sentPart) String() string {
	return fmt.Sprintf("%d%s", p.n, map[bool]string{true: "R"}[p.again])
}

// gapped is an upload whose parts skip numbers.
type gapped struct {
	*upload
	sent []sentPart
}

// skip sends an upload of key, with gateways in turn, each its part of parts, all
// of them for one that is sent again.
func (w *mixedSite) skip(ctx context.Context, key string, gateways []*awss3.Client, parts ...sentPart) *gapped {
	GinkgoHelper()
	u := &gapped{upload: begin(ctx, w.rgwGo, key, ""), sent: parts}
	for i, p := range parts {
		if p.again {
			for _, g := range gateways {
				u.send(ctx, g, p.n, strings.Repeat("-", p.len))
			}
		}
		body := strings.Repeat(string(rune('a'+i)), p.len)
		u.parts = append(u.parts, u.send(ctx, gateways[i%len(gateways)], p.n, body))
		u.body += body
	}
	return u
}

// get is the body g answers for key, and its error, before or within the body.
func get(ctx context.Context, g *awss3.Client, in awss3.GetObjectInput) (string, error) {
	in.Bucket = aws.String("mixed")
	out, err := g.GetObject(ctx, &in)
	if err != nil {
		return "", err
	}
	b, err := io.ReadAll(out.Body)
	return string(b), errors.Join(err, out.Body.Close())
}

// faults is what g does not serve of u's object at key: the whole, a part by its
// number, and a range across the start of a part.
func (u *gapped) faults(ctx context.Context, g *awss3.Client, key string) []string {
	var faults []string
	read := func(what, want string, in awss3.GetObjectInput) {
		in.Key = aws.String(key)
		if got, err := get(ctx, g, in); err != nil {
			faults = append(faults, fmt.Sprintf("%s: %v", what, err))
		} else if got != want {
			faults = append(faults, fmt.Sprintf("%s: %d other bytes", what, len(got)))
		}
	}
	read("whole", u.body, awss3.GetObjectInput{})
	at := 0
	for _, p := range u.sent {
		read(fmt.Sprintf("part %d", p.n), u.body[at:at+p.len], awss3.GetObjectInput{PartNumber: aws.Int32(p.n)})
		if at > 0 {
			read(fmt.Sprintf("across to %d", p.n), u.body[at-10:at+10], awss3.GetObjectInput{Range: aws.String(fmt.Sprintf("bytes=%d-%d", at-10, at+9))})
		}
		at += p.len
	}
	return faults
}

// stored is the objects of the site's data pools, the bucket's marker left out.
func (w *mixedSite) stored(ctx context.Context) []string {
	GinkgoHelper()
	var oids []string
	seen := map[string]bool{}
	for _, class := range w.ZoneParams().PlacementPools["default-placement"].StorageClasses {
		if class.DataPool == nil || seen[class.DataPool.Name+class.DataPool.NS] {
			continue
		}
		seen[class.DataPool.Name+class.DataPool.NS] = true
		Expect(w.pool(ctx, *class.DataPool).ListObjects(ctx, func(oid, _ string) error {
			oids = append(oids, strings.TrimPrefix(oid, w.bucket(ctx).Info.Bucket.Marker))
			return nil
		})).To(Succeed())
	}
	slices.Sort(oids)
	return oids
}

func remove(ctx context.Context, g *awss3.Client, key string) {
	GinkgoHelper()
	Expect(g.DeleteObject(ctx, &awss3.DeleteObjectInput{Bucket: aws.String("mixed"), Key: aws.String(key)})).Error().NotTo(HaveOccurred())
}

func copyTo(ctx context.Context, g *awss3.Client, key, class string) {
	GinkgoHelper()
	Expect(g.CopyObject(ctx, &awss3.CopyObjectInput{
		Bucket: aws.String("mixed"), Key: aws.String(key), CopySource: aws.String("mixed/k"), StorageClass: types.StorageClass(class),
		MetadataDirective: types.MetadataDirectiveReplace, Metadata: map[string]string{"a": "b"},
	})).Error().NotTo(HaveOccurred())
}

const gapPartSize = 5 << 20

// gappedUploads are uploads of which a radosgw's manifest misnames the parts
// lost.
var gappedUploads = []struct {
	parts []sentPart
	lost  []int32
}{
	{parts: []sentPart{{1, true, gapPartSize}, {2, false, gapPartSize}, {4, false, gapPartSize}}, lost: []int32{4}},
	{parts: []sentPart{{1, true, gapPartSize}, {2, false, gapPartSize}, {4, false, gapPartSize}, {5, false, gapPartSize}, {7, false, gapPartSize}}, lost: []int32{4, 7}},
}

var _ = Describe("an upload whose first part was sent again and whose part numbers skip some", cephtest.CheckCluster, func() {
	var w *mixedSite
	BeforeEach(func(ctx SpecContext) { w = newMixedSite(ctx, "") })
	senders := func(who string) []*awss3.Client {
		if who == "both" {
			return []*awss3.Client{w.radosgw, w.rgwGo}
		}
		return []*awss3.Client{w.rgwGo}
	}
	both := func() map[string]*awss3.Client {
		return map[string]*awss3.Client{"rgw-go": w.rgwGo, "radosgw": w.radosgw}
	}

	It("is stored as a radosgw stores it where that names every part", func(ctx SpecContext) {
		for _, parts := range [][]sentPart{
			{{1, false, gapPartSize}, {2, false, gapPartSize}, {4, false, gapPartSize}},
			{{1, false, gapPartSize}, {2, true, gapPartSize}, {4, false, gapPartSize}},
			{{1, true, gapPartSize}, {3, false, gapPartSize}},
			{{1, true, gapPartSize}, {2, true, gapPartSize}, {4, false, gapPartSize}},
			{{1, true, gapPartSize}, {2, false, gapPartSize}, {4, false, gapPartSize + 1}, {5, false, 10}},
		} {
			By(fmt.Sprint(parts))
			w.likeRadosgws(ctx, "k", func(ctx context.Context, g *awss3.Client) {
				Expect(w.skip(ctx, "k", []*awss3.Client{g}, parts...).complete(ctx, g)).Error().NotTo(HaveOccurred())
			}, func(ctx context.Context) []byte { return w.stat(ctx, "k").Attrs[meta.AttrManifest] })
		}
	})

	It("is read and freed whole where a radosgw names every part, one under the upload's prefix after one that is not", func(ctx SpecContext) {
		for completer, by := range both() {
			u := w.skip(ctx, "k", senders("both"), sentPart{1, false, gapPartSize}, sentPart{2, true, gapPartSize}, sentPart{4, false, gapPartSize})
			Expect(u.complete(ctx, by)).Error().NotTo(HaveOccurred())
			w.collect(ctx)
			for who, g := range both() {
				Expect(u.faults(ctx, g, "k")).To(BeEmpty(), "completed by %s, through %s", completer, who)
			}
			remove(ctx, w.rgwGo, "k")
			w.collect(ctx)
			Expect(w.stored(ctx)).To(BeEmpty(), "completed by %s", completer)
		}
	})

	for _, of := range gappedUploads {
		Describe(fmt.Sprintf("in parts %v", of.parts), func() {
			for _, sender := range []string{"rgw-go", "both"} {
				It("is read whole through both gateways, completed by rgw-go and sent through "+sender, func(ctx SpecContext) {
					u := w.skip(ctx, "k", senders(sender), of.parts...)
					Expect(u.complete(ctx, w.rgwGo)).Error().NotTo(HaveOccurred())
					w.collect(ctx)
					for who, g := range both() {
						Expect(u.faults(ctx, g, "k")).To(BeEmpty(), "through %s", who)
					}
					named := strings.Fields(rgwpause.Admin(ctx, w, "bucket", "radoslist", "--bucket", "mixed"))
					for i := range named {
						named[i] = strings.TrimPrefix(named[i], w.bucket(ctx).Info.Bucket.Marker)
					}
					Expect(w.stored(ctx)).To(ConsistOf(named), "what radosgw's bucket radoslist names")

					remove(ctx, w.radosgw, "k")
					w.collect(ctx)
					Expect(w.stored(ctx)).To(BeEmpty(), "after a radosgw's delete and the GC")
				})
			}

			Describe("completed by a radosgw", func() {
				var u *gapped
				BeforeEach(func(ctx SpecContext) {
					u = w.skip(ctx, "k", senders("both"), of.parts...)
					Expect(u.complete(ctx, w.radosgw)).Error().NotTo(HaveOccurred())
					w.collect(ctx)
				})
				It("is one that radosgw does not serve, and rgw-go reads whole", func(ctx SpecContext) {
					Expect(u.faults(ctx, w.rgwGo, "k")).To(BeEmpty())
					faults := u.faults(ctx, w.radosgw, "k")
					Expect(faults).To(ContainElement(HavePrefix("whole: ")))
					for _, p := range of.parts {
						missing := ContainElement(HavePrefix(fmt.Sprintf("part %d: ", p.n)))
						if !slices.Contains(of.lost, p.n) {
							missing = Not(missing)
						}
						Expect(faults).To(missing, "part %d", p.n)
					}
				})
				It("is copied whole by rgw-go, onto itself too, which mends it for a radosgw", func(ctx SpecContext) {
					copyTo(ctx, w.rgwGo, "shared", "")
					copyTo(ctx, w.rgwGo, "cold", cold)
					copyTo(ctx, w.rgwGo, "k", "")
					settle(w.Store.Store)
					w.collect(ctx)
					for who, g := range both() {
						for _, key := range []string{"shared", "k"} {
							Expect(u.faults(ctx, g, key)).To(BeEmpty(), "%s through %s", key, who)
						}
						// Stored anew, so in no parts.
						got, err := get(ctx, g, awss3.GetObjectInput{Key: aws.String("cold")})
						Expect(err).NotTo(HaveOccurred(), "cold through %s", who)
						Expect(got).To(BeIdenticalTo(u.body), "the body of cold through %s", who)
					}
					for i, key := range []string{"k", "shared", "cold"} {
						remove(ctx, []*awss3.Client{w.radosgw, w.rgwGo}[i%2], key)
						w.collect(ctx)
					}
					Expect(w.stored(ctx)).To(BeEmpty())
				})
				It("is moved to another storage class whole by rgw-go's lifecycle", func(ctx SpecContext) {
					rule := lifecycle.Rule{ID: "cold", Status: "Enabled", Transitions: map[string]lifecycle.Transition{cold: {Days: "1", StorageClass: cold}}}
					Expect(w.PutBucketAttrs(ctx, w.bucket(ctx), map[string][]byte{op.AttrLC: lcAttr(rule)}, nil)).To(Succeed())
					w.rec = nil
					isCold := func() bool { return w.stat(ctx, "k").Manifest.TailPlacement.PlacementRule.StorageClass == cold }
					for range 10 {
						time.Sleep(2 * time.Second) // two of the site's days
						run, err := w.LCHarnessForTest(time.Now).ClaimForTest(ctx, w.bucket(ctx))
						Expect(err).NotTo(HaveOccurred())
						Expect(run(ctx)).To(Succeed())
						if isCold() {
							break
						}
					}
					Expect(isCold()).To(BeTrue())
					w.collect(ctx)
					for who, g := range both() {
						got, err := get(ctx, g, awss3.GetObjectInput{Key: aws.String("k")})
						Expect(err).NotTo(HaveOccurred(), "through %s", who)
						Expect(got).To(BeIdenticalTo(u.body), "the body through %s", who)
					}
					remove(ctx, w.rgwGo, "k")
					w.collect(ctx)
					Expect(w.stored(ctx)).To(BeEmpty())
				}, SpecTimeout(3*time.Minute))
				It("leaves nothing in the pool once rgw-go deletes it or writes over it", func(ctx SpecContext) {
					remove(ctx, w.rgwGo, "k")
					w.collect(ctx)
					Expect(w.stored(ctx)).To(BeEmpty())

					u = w.skip(ctx, "k", senders("both"), of.parts...)
					Expect(u.complete(ctx, w.radosgw)).Error().NotTo(HaveOccurred())
					put(ctx, w.rgwGo, "k", smallBody, "")
					w.collect(ctx)
					Expect(w.stored(ctx)).To(Equal([]string{"_k"}))
				})
				It("fails where the lost part's data is gone, which an orphan clean-up takes", func(ctx SpecContext) {
					oid := fmt.Sprintf("%s__multipart_k.%s.%d", w.bucket(ctx).Info.Bucket.Marker, u.id, of.lost[0])
					standard := w.ZoneParams().PlacementPools["default-placement"].StorageClasses[meta.StorageClassStandard].DataPool
					gone := radosclient.NewWriteOp()
					gone.Remove()
					Expect(w.pool(ctx, *standard).Write(ctx, oid, gone, radosclient.OpFlagNone)).Error().NotTo(HaveOccurred())
					_, err := get(ctx, w.rgwGo, awss3.GetObjectInput{Key: aws.String("k"), PartNumber: aws.Int32(of.lost[0])})
					var answer *awshttp.ResponseError
					Expect(errors.As(err, &answer)).To(BeTrue(), "%v", err)
					Expect(answer.HTTPStatusCode()).To(Equal(http.StatusBadRequest))
					_, err = get(ctx, w.rgwGo, awss3.GetObjectInput{Key: aws.String("k")})
					Expect(err).To(HaveOccurred())
				})
			})

			for _, completer := range []string{"rgw-go", "radosgw"} {
				for _, end := range []string{"a retry", "an abort"} {
					It(fmt.Sprintf("is kept whole by %s of rgw-go's, after a completion of %s that died before it removed the upload", end, completer), func(ctx SpecContext) {
						u := w.skip(ctx, "k", senders("both"), of.parts...)
						oid := metaOID(w.bucket(ctx), "k", u.id)
						if completer == "radosgw" {
							gw := rgwpause.Start(ctx, w)
							g := cephtest.S3Client(gw.URL, "ALICE", "secret")
							h := gw.Hold(rgwpause.At{Object: oid, Step: "exec rgw.obj_remove"})
							dying, cancel := context.WithCancel(ctx)
							done := make(chan error, 1)
							go func() { _, err := u.complete(dying, g); done <- err }()
							Expect(h.Reached(ctx)).Error().NotTo(HaveOccurred())
							gw.Kill()
							cancel()
							Expect(<-done).To(HaveOccurred())
						} else {
							g, tap := w.tapped(ctx)
							death := tap.On(cephtap.Object(oid), cephtap.Calls("obj_remove")).
								Before(func(context.Context, cephtap.Op) {
									defer GinkgoRecover()
									Expect(tap.Direct.Close()).To(Succeed())
								}).Send()
							// The head stands, but so does the upload, and rgw-go cannot give the head
							// references of its own. The upload's next completion may cost it its parts.
							_, err := u.complete(ctx, g)
							completed{err: err}.refused("rgw-go")
							Expect(death.Hits()).To(Equal(1))
						}
						Expect(w.stat(ctx, "k").Size).To(BeEquivalentTo(len(u.body)))
						w.lapse(ctx, u.upload)
						abort := func() error {
							_, err := w.rgwGo.AbortMultipartUpload(ctx, &awss3.AbortMultipartUploadInput{Bucket: aws.String("mixed"), Key: aws.String("k"), UploadId: aws.String(u.id)})
							return err
						}
						switch {
						case end == "a retry":
							Expect(u.complete(ctx, w.rgwGo)).Error().NotTo(HaveOccurred())
						case completer == "radosgw": // which left no record of its completion
							Expect(statusOf(abort())).To(Equal(http.StatusNotFound))
							w.collect(ctx)
							Expect(u.faults(ctx, w.rgwGo, "k")).To(BeEmpty())
							Expect(u.complete(ctx, w.rgwGo)).Error().NotTo(HaveOccurred())
						default:
							Expect(abort()).To(Succeed())
						}
						w.collect(ctx)
						stat := radosclient.NewReadOp()
						stat.Stat()
						Expect(w.uploads(ctx).Read(ctx, oid, stat, radosclient.OpFlagNone)).Error().To(MatchError(radosclient.ErrNotFound), "the upload is over")
						Expect(u.faults(ctx, w.rgwGo, "k")).To(BeEmpty())
						remove(ctx, w.rgwGo, "k")
						w.collect(ctx)
						Expect(w.stored(ctx)).To(BeEmpty())
					})
				}
			}

			It("is left whole that a radosgw completed while rgw-go's completion stalled past its lock", func(ctx SpecContext) {
				g, tap := w.tapped(ctx)
				u := w.skip(ctx, "k", senders("both"), of.parts...)
				tap.On(setsManifest).Before(func(context.Context, cephtap.Op) {
					defer GinkgoRecover()
					w.lapse(ctx, u.upload)
					Expect(u.complete(ctx, w.radosgw)).Error().NotTo(HaveOccurred())
				}).Send()
				Expect(u.complete(ctx, g)).Error().NotTo(HaveOccurred())
				w.collect(ctx)
				Expect(u.faults(ctx, w.rgwGo, "k")).To(BeEmpty())
			})
		})
	}
})
