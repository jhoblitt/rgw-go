//go:build integration

package driver_test

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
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

var _ = Describe("a bucket's creation that fails or loses its client", cephtest.CheckCluster, func() {
	for _, rel := range []denc.Release{denc.Squid, denc.Tentacle} {
		Context(fmt.Sprintf("on %v", rel), cephtest.On(rel), func() {
			Describe("from its entry point on", func() {
				ownerList := func(w *suspendWorld) cephtap.Match {
					pool, oid := driver.OwnerBucketsObj(w.s, bobOwner)
					return w.c.At(pool.Name, pool.NS, oid)
				}
				for what, stage := range map[string]func(w *suspendWorld, leave cephtap.Hook){
					"as the entry point's write is sent": func(w *suspendWorld, leave cephtap.Hook) {
						w.c.On(cephtap.Writes, w.c.At(rookMetaPool, rookRoot, "n")).Before(leave).Send()
					},
					"once the entry point is written": func(w *suspendWorld, leave cephtap.Hook) {
						w.c.On(cephtap.Writes, w.c.At(rookMetaPool, rookRoot, "n")).After(leave).Send()
					},
					"as the owner's list is written": func(w *suspendWorld, leave cephtap.Hook) {
						w.c.On(cephtap.Writes, ownerList(w)).Before(leave).Send()
					},
					"once the owner's list is written": func(w *suspendWorld, leave cephtap.Hook) {
						w.c.On(cephtap.Writes, ownerList(w)).After(leave).Send()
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

				It("takes back a link whose answer was lost, for a client that left at it", func(ctx SpecContext) {
					w := newSuspendWorld(ctx)
					client, leave := context.WithCancel(ctx)
					defer leave()
					w.c.On(cephtap.Writes, ownerList(w)).Before(func(context.Context, cephtap.Op) { leave() }).LoseReply()
					Expect(w.createN(client)).To(MatchError(op.ErrRequestTimedOut))
					Expect(w.listing("n")).To(BeEmpty())
				})

				It("takes back the link of a bucket deleted before it, for a client that left once it was written", func(ctx SpecContext) {
					w := newSuspendWorld(ctx)
					client, leave := context.WithCancel(ctx)
					defer leave()
					w.c.On(cephtap.Writes, ownerList(w)).Before(func(ctx context.Context, _ cephtap.Op) {
						rec, err := w.other.GetBucketUncached(ctx, "", "n")
						Expect(err).NotTo(HaveOccurred())
						Expect(w.other.DeleteBucket(ctx, rec)).To(Succeed())
					}).After(func(context.Context, cephtap.Op) { leave() }).Send()
					Expect(w.createN(client)).To(Succeed(), "as radosgw answers")
					Expect(w.listing("n")).To(BeEmpty())
				})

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
