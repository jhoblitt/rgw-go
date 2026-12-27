//go:build integration

package driver_test

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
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
	"github.com/jhoblitt/rgw-go/internal/tags"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephtap"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephtest"
)

// nState is whether there is a bucket n, and whether it is suspended.
func (w *suspendWorld) nState(ctx context.Context) (there, suspended bool) {
	if _, err := w.other.GetBucketUncached(ctx, "", "n"); err != nil {
		return false, false
	}
	return true, w.bucketSuspended(ctx, "n")
}

// bobsRecord takes the operations on bob's user object.
func (w *suspendWorld) bobsRecord() cephtap.Match { return w.c.At(rookMetaPool, "users.uid", "bob") }

var _ = Describe("a bucket's creation beside its user's suspension", cephtest.CheckCluster, func() {
	for _, rel := range []denc.Release{denc.Squid, denc.Tentacle} {
		Context(fmt.Sprintf("on %v", rel), cephtest.On(rel), func() {
			It("never leaves an open bucket to a suspended user, suspended at any op of the creation", func(ctx SpecContext) {
				closed := 0
				for n, more := 1, true; more; n++ {
					w := newSuspendWorld(ctx)
					var made error
					more = w.atOp(n, func() { made = w.createN(ctx) }, func() { Expect(w.suspendBob(ctx)).To(Equal("200"), "op %d", n) })
					if !more {
						Expect(made).NotTo(HaveOccurred())
						break
					}
					there, suspended := w.nState(ctx)
					Expect(suspended).To(Equal(there), "op %d: %v", n, made)
					if made != nil {
						Expect(made).To(MatchError(op.ErrUserSuspended), "op %d", n)
						closed++
					}
				}
				Expect(closed).To(BeNumerically(">", 0))
			})

			It("ends an enable beside it with the bucket as the user is, or suspended until the enable is sent again", func(ctx SpecContext) {
				for n, more := 1, true; more; n++ {
					w := newSuspendWorld(ctx)
					Expect(w.suspendBob(ctx)).To(Equal("200"))
					more = w.atOp(n, func() { GinkgoWriter.Println(w.createN(ctx)) }, func() { Expect(w.enableBob(ctx)).To(Equal("200"), "op %d", n) })
					if !more {
						break
					}
					Expect(w.enableBob(ctx)).To(Equal("200"))
					there, suspended := w.nState(ctx)
					Expect(there).To(BeTrue())
					Expect(suspended).To(BeFalse(), "op %d", n)
				}
			})

			It("closes the bucket though the client leaves at the read of the user, or at the write that suspends it", func(ctx SpecContext) {
				for _, at := range []func(w *suspendWorld, leave func()){
					func(w *suspendWorld, leave func()) {
						w.c.On(cephtap.Reads, w.bobsRecord()).Before(func(context.Context, cephtap.Op) { leave() }).Send()
					},
					func(w *suspendWorld, leave func()) {
						w.c.On(cephtap.Writes, instanceOfN).Skip(1).Before(func(context.Context, cephtap.Op) { leave() }).Send()
					},
				} {
					w := newSuspendWorld(ctx)
					Expect(w.suspendBob(ctx)).To(Equal("200"))
					client, leave := context.WithCancel(ctx)
					at(w, leave)
					Expect(w.createN(client)).To(MatchError(op.ErrUserSuspended))
					Expect(client.Err()).To(HaveOccurred())
					Expect(w.bucketSuspended(ctx, "n")).To(BeTrue())
				}
			})

			It("closes the bucket of a user whose suspension its gateway's cache has missed", func(ctx SpecContext) {
				w := newSuspendWorld(ctx)
				_, err := w.s.GetUser(ctx, *bobOwner.User)
				Expect(err).NotTo(HaveOccurred())
				w.loseNotifies()
				Expect(w.send(ctx, w.other, "root", http.MethodPost, "/admin/user?suspended=true&uid=bob")).To(Equal("200"))
				u, err := w.s.GetUser(ctx, *bobOwner.User)
				Expect(err).NotTo(HaveOccurred())
				Expect(u.Info.Suspended).To(BeZero(), "the cache has missed it")
				Expect(w.createN(ctx)).To(MatchError(op.ErrUserSuspended))
				Expect(w.bucketSuspended(ctx, "n")).To(BeTrue())
			})

			It("closes the bucket when its write loses to another of the bucket", func(ctx SpecContext) {
				w := newSuspendWorld(ctx)
				Expect(w.suspendBob(ctx)).To(Equal("200"))
				w.c.On(cephtap.Writes, instanceOfN).Skip(1).Before(func(context.Context, cephtap.Op) {
					rec, err := w.other.GetBucketUncached(ctx, "", "n")
					Expect(err).NotTo(HaveOccurred())
					Expect(w.other.PutBucketAttrs(ctx, rec, map[string][]byte{"user.rgw.x-amz-meta-other": []byte("v")}, nil)).To(Succeed())
				}).Send()
				Expect(w.createN(ctx)).To(MatchError(op.ErrUserSuspended))
				Expect(w.bucketSuspended(ctx, "n")).To(BeTrue())
			})

			It("closes the bucket, and fails, when the user cannot be read", func(ctx SpecContext) {
				w := newSuspendWorld(ctx)
				w.c.On(cephtap.Reads, w.bobsRecord()).Refuse(cephtap.EIO)
				Expect(w.createN(ctx)).NotTo(Succeed())
				Expect(w.bucketSuspended(ctx, "n")).To(BeTrue())
			})

			It("closes a bucket of the user's own that it lists again, and does not judge one that is listed", func(ctx SpecContext) {
				w := newSuspendWorld(ctx)
				Expect(w.createN(ctx)).To(Succeed())
				w.unlist(bobOwner, "n")
				Expect(w.suspendBob(ctx)).To(Equal("200"))
				Expect(w.bucketSuspended(ctx, "n")).To(BeFalse())
				Expect(w.createN(ctx)).To(MatchError(op.ErrUserSuspended))
				Expect(w.bucketSuspended(ctx, "n")).To(BeTrue())
				reads := w.c.Record(cephtap.Reads, w.bobsRecord())
				Expect(w.createN(ctx)).To(MatchError(op.ErrBucketAlreadyExists))
				Expect(reads.Ops()).To(BeEmpty())
			})

			It("leaves the bucket of a suspended user's account open", func(ctx SpecContext) {
				w := newSuspendWorld(ctx)
				w.createAccount(ctx)
				acct := meta.AccountOwner(movedTo)
				reads := w.c.Record(cephtap.Reads, w.bobsRecord())
				_, err := w.s.CreateBucket(ctx, op.CreateBucketParams{
					Name: "n", Owner: acct, Zonegroup: w.rec.Info.Zonegroup, Placement: w.rec.Info.PlacementRule,
					Attrs: attrsWithACL(acct), Exclusive: true,
				})
				Expect(err).NotTo(HaveOccurred())
				Expect(reads.Ops()).To(BeEmpty())
				Expect(w.bucketSuspended(ctx, "n")).To(BeFalse())
			})

			It("reads the user once for a creation", func(ctx SpecContext) {
				w := newSuspendWorld(ctx)
				reads := w.c.Record(cephtap.Reads, w.bobsRecord())
				Expect(w.createN(ctx)).To(Succeed())
				Expect(reads.Ops()).To(HaveLen(1))
			})

			for what, during := range map[string]func(ctx context.Context, w *suspendWorld){
				"a creation": func(ctx context.Context, w *suspendWorld) { w.otherCreates(ctx, "a", bobOwner) },
				"a rename": func(ctx context.Context, w *suspendWorld) {
					Expect(w.link(ctx, "bob", "b", "a")).To(Succeed())
				},
			} {
				It("keeps "+what+"'s bucket listed that a gone-only unlink of its name met", func(ctx SpecContext) {
					w := newSuspendWorld(ctx)
					w.listsGone(ctx, "a")
					pool, oid := driver.OwnerBucketsObj(w.s, bobOwner)
					w.c.On(cephtap.Writes, w.c.At(pool.Name, pool.NS, oid)).After(func(context.Context, cephtap.Op) {
						during(ctx, w)
						w.unlist(bobOwner, "a")
					}).Send()
					Expect(w.clearBob(ctx, "a")).To(Equal("409 BucketAlreadyExists"))
					Expect(w.listing("a")).To(Equal([]string{"bob"}))
				})
			}

			It("suspends with its owner a bucket that a gone-only unlink lists again, though its client has left", func(ctx SpecContext) {
				w := newSuspendWorld(ctx)
				w.listsGone(ctx, "a")
				client, leave := context.WithCancel(ctx)
				w.c.On(cephtap.Writes, w.ownerList()).After(func(context.Context, cephtap.Op) {
					Expect(w.link(ctx, "bob", "b", "a")).To(Succeed())
					w.unlist(bobOwner, "a")
					Expect(w.suspendBob(ctx)).To(Equal("200"))
					leave()
				}).Send()
				_ = w.clearBob(client, "a")
				Expect(client.Err()).To(HaveOccurred())
				Expect(w.listing("a")).To(Equal([]string{"bob"}))
				Expect(w.bucketSuspended(ctx, "a")).To(BeTrue())
			})

			It("puts back the entry of a gone-only unlink that cannot read the name again, and fails", func(ctx SpecContext) {
				w := newSuspendWorld(ctx)
				w.listsGone(ctx, "a")
				w.c.On(cephtap.Reads, w.c.At(rookMetaPool, "root", "a")).Skip(1).Refuse(cephtap.EIO)
				Expect(w.clearBob(ctx, "a")).To(HavePrefix("5"))
				Expect(w.listing("a")).To(Equal([]string{"bob"}))
				Expect(w.clearBob(ctx, "a")).To(Equal("200"))
				Expect(w.listing("a")).To(BeEmpty())
			})
		})
	}
})

// heldBody is a request body that runs during before its first byte is read.
type heldBody struct {
	io.Reader
	during func()
}

func (b *heldBody) Read(p []byte) (int, error) {
	if b.during != nil {
		b.during()
		b.during = nil
	}
	return b.Reader.Read(p)
}

var _ = Describe("a request whose user is suspended before its body has come", cephtest.CheckCluster, func() {
	const tagging = `<Tagging><TagSet><Tag><Key>k</Key><Value>v</Value></Tag></TagSet></Tagging>`
	for _, rel := range []denc.Release{denc.Squid, denc.Tentacle} {
		for what, request := range map[string]struct {
			target, body string
			after        func(ctx context.Context, w *suspendWorld)
		}{
			"a change of the settings of another owner's bucket": {"/b?tagging", tagging, func(ctx context.Context, w *suspendWorld) {
				rec, err := w.other.GetBucketUncached(ctx, "", "b")
				Expect(err).NotTo(HaveOccurred())
				Expect(rec.Attrs).NotTo(HaveKey(tags.Attr))
			}},
			"a CreateBucket": {"/nnn", "<CreateBucketConfiguration></CreateBucketConfiguration>", func(ctx context.Context, w *suspendWorld) {
				Expect(w.bucketSuspended(ctx, "nnn")).To(BeTrue())
			}},
		} {
			It(fmt.Sprintf("is refused, for %s, on %v", what, rel), cephtest.On(rel), func(ctx SpecContext) {
				w := newSuspendWorld(ctx)
				Expect(w.link(ctx, "carol", "b", "")).To(Succeed())
				rec, err := w.other.GetBucketUncached(ctx, "", "b")
				Expect(err).NotTo(HaveOccurred())
				Expect(w.other.PutBucketAttrs(ctx, rec, map[string][]byte{op.AttrIAMPolicy: []byte(
					`{"Version":"2012-10-17","Statement":[{"Effect":"Allow","Principal":{"AWS":"arn:aws:iam:::user/bob"},"Action":"s3:*","Resource":"arn:aws:s3:::b"}]}`,
				)}, nil)).To(Succeed())
				Eventually(func() []byte { return w.record(ctx, w.s).Attrs[op.AttrIAMPolicy] }).WithTimeout(soon).ShouldNot(BeEmpty())

				env := w.s.Env()
				env.Authz, env.Metrics = authz.New(authz.DefaultConfig(rel)), op.NopMetrics{}
				h := s3.NewHandler(env, auth.New(auth.DefaultConfig(), w.s, w.s), s3.Config{})
				put := func(during func()) (int, string) {
					GinkgoHelper()
					req := httptest.NewRequestWithContext(ctx, http.MethodPut, "http://127.0.0.1"+request.target, &heldBody{strings.NewReader(request.body), during})
					req.ContentLength = int64(len(request.body))
					req.Header.Set("X-Amz-Content-Sha256", "UNSIGNED-PAYLOAD")
					creds := aws.Credentials{AccessKeyID: "AKbob", SecretAccessKey: "SKbob"}
					Expect(v4.NewSigner().SignHTTP(ctx, creds, req, "UNSIGNED-PAYLOAD", "s3", "us-east-1", time.Now())).To(Succeed())
					req.Header.Set("Content-Length", strconv.Itoa(len(request.body))) // as a server has it
					got := httptest.NewRecorder()
					h.ServeHTTP(got, req)
					return got.Code, got.Body.String()
				}
				held := false
				code, body := put(func() {
					held = true
					Expect(w.suspendBob(ctx)).To(Equal("200"))
				})
				Expect(held).To(BeTrue())
				Expect(code).To(Equal(http.StatusForbidden), body)
				Expect(body).To(ContainSubstring("<Code>UserSuspended<"))
				request.after(ctx, w)
				Expect(w.enableBob(ctx)).To(Equal("200"))
				code, body = put(nil)
				Expect(code).To(BeNumerically("<", 300), body)
			})
		}
	}
})
