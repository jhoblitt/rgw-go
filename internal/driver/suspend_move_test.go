//go:build integration

package driver_test

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	v4 "github.com/aws/aws-sdk-go-v2/aws/signer/v4"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jhoblitt/rgw-go/internal/admin"
	"github.com/jhoblitt/rgw-go/internal/auth"
	"github.com/jhoblitt/rgw-go/internal/denc"
	"github.com/jhoblitt/rgw-go/internal/meta"
	"github.com/jhoblitt/rgw-go/internal/op"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephtest"
)

// moves are the ways bob's bucket b becomes carol's, and its name then.
var moves = map[string]struct {
	name string
	move func(ctx context.Context, w *suspendWorld) error
}{
	"a link":   {"b", func(ctx context.Context, w *suspendWorld) error { return w.link(ctx, "carol", "b", "") }},
	"a rename": {"c", func(ctx context.Context, w *suspendWorld) error { return w.link(ctx, "carol", "b", "c") }},
	"a chown": {"b", func(ctx context.Context, w *suspendWorld) error {
		return w.other.ChownBucket(ctx, w.record(ctx, w.other), carolOwner, "carol")
	}},
}

func (w *suspendWorld) switchCarol(ctx context.Context, suspended bool) {
	GinkgoHelper()
	Expect(w.send(ctx, w.s, "root", http.MethodPost, fmt.Sprintf("/admin/user?suspended=%t&uid=carol", suspended))).To(Equal("200"))
}

var _ = Describe("a bucket whose owner changes while a user is suspended", cephtest.CheckCluster, func() {
	for _, rel := range []denc.Release{denc.Squid, denc.Tentacle} {
		Context(fmt.Sprintf("on %v", rel), cephtest.On(rel), func() {
			for what, m := range moves {
				It("is suspended by "+what+" to a suspended user, and opened by enabling them", func(ctx SpecContext) {
					w := newSuspendWorld(ctx)
					w.switchCarol(ctx, true)
					Expect(w.bucketSuspended(ctx, "b")).To(BeFalse())
					Expect(m.move(ctx, w)).To(Succeed())
					Expect(w.bucketSuspended(ctx, m.name)).To(BeTrue())
					w.switchCarol(ctx, false)
					Expect(w.bucketSuspended(ctx, m.name)).To(BeFalse())
				})

				It("stays suspended after "+what+" away from a suspended user, until the new owner is enabled", func(ctx SpecContext) {
					w := newSuspendWorld(ctx)
					Expect(w.suspendBob(ctx)).To(Equal("200"))
					Expect(m.move(ctx, w)).To(Succeed())
					Expect(w.bucketSuspended(ctx, m.name)).To(BeTrue())
					Expect(w.enableBob(ctx)).To(Equal("200"))
					Expect(w.bucketSuspended(ctx, m.name)).To(BeTrue(), "another owner's by now")
					w.switchCarol(ctx, false)
					Expect(w.bucketSuspended(ctx, m.name)).To(BeFalse())
				})
			}

			It("keeps the suspension an administrator gave the bucket itself", func(ctx SpecContext) {
				w := newSuspendWorld(ctx)
				rec := w.record(ctx, w.other)
				rec.Info.Flags |= meta.BucketSuspended
				Expect(w.other.PutBucketInfo(ctx, rec)).To(Succeed())
				Expect(w.link(ctx, "carol", "b", "")).To(Succeed())
				Expect(w.bucketSuspended(ctx, "b")).To(BeTrue())
			})
		})
	}
})

var _ = Describe("a metadata put whose user is suspended before its body has come", cephtest.CheckCluster, func() {
	for _, rel := range []denc.Release{denc.Squid, denc.Tentacle} {
		for what, key := range map[string]func(w *suspendWorld) (section, key string){
			"the user's own record":        func(*suspendWorld) (string, string) { return "user", "bob" },
			"the user's bucket":            func(*suspendWorld) (string, string) { return "bucket", "b" },
			"the user's bucket's instance": func(w *suspendWorld) (string, string) { return "bucket.instance", "b:" + w.rec.Info.Bucket.ID },
		} {
			It(fmt.Sprintf("is refused, for %s, on %v", what, rel), cephtest.On(rel), func(ctx SpecContext) {
				w := newSuspendWorld(ctx)
				bob, err := w.s.GetUser(ctx, *bobOwner.User)
				Expect(err).NotTo(HaveOccurred())
				bob.Info.Caps = meta.Caps{"metadata": meta.CapAll}
				Expect(w.s.PutUser(ctx, bob, op.PutUserOptions{})).To(Succeed())

				env := w.s.Env()
				env.Authz, env.Metrics = op.OwnerOnly{}, op.NopMetrics{}
				h := admin.NewHandler(env, auth.New(auth.DefaultConfig(), w.s, w.s), admin.Config{Prefix: "admin"})
				section, k := key(w)
				ask := func(method, body string, during func()) *httptest.ResponseRecorder {
					GinkgoHelper()
					req := httptest.NewRequestWithContext(ctx, method, "http://127.0.0.1/admin/metadata/"+section+"?key="+k, &heldBody{strings.NewReader(body), during})
					req.ContentLength = int64(len(body))
					req.Header.Set("X-Amz-Content-Sha256", "UNSIGNED-PAYLOAD")
					creds := aws.Credentials{AccessKeyID: "AKbob", SecretAccessKey: "SKbob"}
					Expect(v4.NewSigner().SignHTTP(ctx, creds, req, "UNSIGNED-PAYLOAD", "s3", "us-east-1", time.Now())).To(Succeed())
					req.Header.Set("Content-Length", strconv.Itoa(len(body)))
					got := httptest.NewRecorder()
					h.ServeHTTP(got, req)
					return got
				}
				doc := ask(http.MethodGet, "", nil)
				Expect(doc.Code).To(Equal(http.StatusOK), doc.Body.String())
				held := false
				got := ask(http.MethodPut, doc.Body.String(), func() {
					held = true
					Expect(w.suspendBob(ctx)).To(Equal("200"))
				})
				Expect(held).To(BeTrue())
				Expect(got.Code).To(Equal(http.StatusForbidden), got.Body.String())
				var e struct{ Code string }
				Expect(json.Unmarshal(got.Body.Bytes(), &e)).To(Succeed())
				Expect(e.Code).To(Equal("UserSuspended"))
				bob, err = w.c.gateway(ctx, nil).GetUser(ctx, *bobOwner.User)
				Expect(err).NotTo(HaveOccurred())
				Expect(bob.Info.Suspended).NotTo(BeZero())
				Expect(w.bucketSuspended(ctx, "b")).To(BeTrue())
			})
		}
	}
})
