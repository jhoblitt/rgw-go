//go:build integration

package s3_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jhoblitt/rgw-go/internal/auth"
	"github.com/jhoblitt/rgw-go/internal/authz"
	"github.com/jhoblitt/rgw-go/internal/driver"
	"github.com/jhoblitt/rgw-go/internal/meta"
	"github.com/jhoblitt/rgw-go/internal/op"
	"github.com/jhoblitt/rgw-go/internal/s3"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephlink"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephsite"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephtap"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephtest"
	"github.com/jhoblitt/rgw-go/internal/testutil/signtest"
)

// What an administrator changes through one gateway holds on another as soon
// as the change is announced, whatever that one was reading at the time. Each
// spec holds the answer to the first gateway's read of a record while the
// second changes the record.
var _ = Describe("a request after a change that another gateway announced", cephtest.CheckCluster, func() {
	const soon = 10 * time.Second
	var (
		site          *cephsite.Site
		first, second *cephsite.Gateway
		get           func(ctx context.Context) ownAnswer
	)
	BeforeEach(func(ctx SpecContext) {
		site = cephsite.Stage(ctx, cephsite.Config{})
		// Its quota workers read the bucket's and the user's records when they like.
		first = site.Gateway(ctx, map[string]string{"rgw_enable_quota_threads": "false"}, driver.Options{})
		second = site.Gateway(ctx, nil, driver.Options{})
		alice := ownUser(second.Store, "alice")
		second.AddBucket("plain", alice.Owner, nil)

		runCtx, cancel := context.WithCancel(context.WithoutCancel(ctx))
		done := make(chan error, 1)
		go func() { done <- first.Run(runCtx) }()
		DeferCleanup(func() {
			cancel()
			Eventually(done).WithTimeout(soon).Should(Receive())
		})

		env := first.Env()
		env.Authz, env.Metrics = authz.New(authz.DefaultConfig(cephlink.Release())), op.NopMetrics{}
		env.Now, env.HostID = time.Now, "4155-default-default"
		h := s3.NewHandler(env, auth.New(auth.DefaultConfig(), first, first), s3.Config{TransIDSuffix: "-4155-default"})
		get = func(ctx context.Context) ownAnswer {
			GinkgoHelper()
			const unsigned = "UNSIGNED-PAYLOAD"
			req := httptest.NewRequestWithContext(ctx, http.MethodGet, "http://s3.example.com/plain", http.NoBody)
			req.Header.Set("X-Amz-Content-Sha256", unsigned)
			Expect(signtest.Sign(ctx, req, aws.Credentials{AccessKeyID: "alice", SecretAccessKey: ownSecret}, unsigned, "us-east-1")).To(Succeed())
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, req)
			GinkgoWriter.Printf("%d %s\n", rec.Code, rec.Body.String())
			return ownAnswerOf(rec)
		}
		root := site.Record(cephtap.Reads, cephtap.In(first.ZoneParams().DomainRoot))
		Eventually(func(g Gomega) {
			g.Expect(get(ctx)).To(Equal(ownOK))
			root.Clear()
			g.Expect(get(ctx)).To(Equal(ownOK))
			g.Expect(root.Ops()).To(BeEmpty())
		}).WithTimeout(soon).WithPolling(10*time.Millisecond).Should(Succeed(), "the gateway's cache is on")
	})
	// changeUser has the second gateway store alice's record changed.
	changeUser := func(ctx context.Context, change func(u *meta.UserInfo)) {
		GinkgoHelper()
		rec, err := second.GetUser(ctx, meta.UserID{ID: "alice"})
		Expect(err).NotTo(HaveOccurred())
		change(&rec.Info)
		Expect(second.PutUser(ctx, rec, op.PutUserOptions{})).To(Succeed())
	}
	// answered runs meanwhile once the first gateway's next read of the record
	// has landed, before the gateway has the answer.
	answered := func(meanwhile func(ctx context.Context), pool, ns, oid string) {
		first.Tap.On(cephtap.Reads, site.At(pool, ns, oid)).After(func(ctx context.Context, _ cephtap.Op) { meanwhile(ctx) }).Send()
	}

	for what, change := range map[string]struct {
		change func(u *meta.UserInfo)
		then   ownAnswer
	}{
		"suspended": {func(u *meta.UserInfo) { u.Suspended = 1 }, ownAnswer{http.StatusForbidden, "UserSuspended"}},
		"given another secret key": {func(u *meta.UserInfo) {
			k := u.AccessKeys["alice"]
			k.Secret = "another"
			u.AccessKeys["alice"] = k
		}, ownAnswer{http.StatusForbidden, "SignatureDoesNotMatch"}},
	} {
		It("is refused when the user was "+what, func(ctx SpecContext) {
			changeUser(ctx, func(u *meta.UserInfo) { u.DisplayName = "Alice again" })
			pool, ns, oid := first.User(meta.UserID{ID: "alice"})
			answered(func(ctx context.Context) { changeUser(ctx, change.change) }, pool, ns, oid)
			Expect(get(ctx)).To(Equal(ownOK), "the request that sent the read before the change")
			Expect(get(ctx)).To(Equal(change.then))
		})
	}

	const deny = `{"Version":"2012-10-17","Statement":[{"Effect":"Deny","Principal":"*","Action":"s3:ListBucket","Resource":"arn:aws:s3:::plain"}]}`

	It("is refused once a Deny in the bucket's policy lands, when the request that put it had ended before", func(ctx SpecContext) {
		rec, err := second.GetBucketUncached(ctx, "", "plain")
		Expect(err).NotTo(HaveOccurred())
		pool, ns, oid := first.Instance(rec.Info.Bucket)
		gate := second.Tap.On(cephtap.Writes, site.At(pool, ns, oid)).Hold()
		request, end := context.WithCancel(ctx)
		answered := make(chan error, 1)
		go func() {
			answered <- second.PutBucketAttrs(request, rec, map[string][]byte{op.AttrIAMPolicy: []byte(deny)}, nil)
		}()
		held := gate.Next(ctx)
		end()
		Expect(get(ctx)).To(Equal(ownOK), "the policy has not landed")
		held.Send()
		Eventually(ctx, answered).Should(Receive(Succeed()))
		Expect(get(ctx)).To(Equal(ownDenied))
	}, NodeTimeout(time.Minute), GracePeriod(time.Second))

	// Repeating such a removal mends nothing: the user has no such key to remove.
	for step, code := range map[string]string{
		"change of the user's record": "AccessDenied", // the index stays, and finds a user without the key
		"removal of the key's index":  "InvalidAccessKeyId",
	} {
		It("is refused once its access key was removed, when the answer to the "+step+" is lost", func(ctx SpecContext) {
			rec, err := second.GetUser(ctx, meta.UserID{ID: "alice"})
			Expect(err).NotTo(HaveOccurred())
			at := site.At(second.User(rec.Info.UserID))
			if step != "change of the user's record" {
				at = site.At(second.AccessKey("alice"))
			}
			second.Tap.On(cephtap.Writes, at).LoseReply()
			delete(rec.Info.AccessKeys, "alice")
			Expect(second.PutUser(ctx, rec, op.PutUserOptions{})).To(MatchError(op.ErrRequestTimedOut))
			Expect(get(ctx)).To(Equal(ownAnswer{http.StatusForbidden, code}))
			left, err := second.GetUser(ctx, meta.UserID{ID: "alice"})
			Expect(err).NotTo(HaveOccurred())
			Expect(left.Info.AccessKeys).To(BeEmpty())
		}, NodeTimeout(time.Minute), GracePeriod(time.Second))
	}

	It("is refused when the bucket's policy came to deny it", func(ctx SpecContext) {
		set := func(ctx context.Context, name string, value []byte) {
			GinkgoHelper()
			rec, err := second.GetBucketUncached(ctx, "", "plain")
			Expect(err).NotTo(HaveOccurred())
			Expect(second.PutBucketAttrs(ctx, rec, map[string][]byte{name: value}, nil)).To(Succeed())
		}
		set(ctx, "user.rgw.x-amz-meta-was", []byte("read before"))
		rec, err := second.GetBucketUncached(ctx, "", "plain")
		Expect(err).NotTo(HaveOccurred())
		pool, ns, oid := first.Instance(rec.Info.Bucket)
		answered(func(ctx context.Context) {
			set(ctx, op.AttrIAMPolicy, []byte(deny))
		}, pool, ns, oid)
		Expect(get(ctx)).To(Equal(ownOK))
		Expect(get(ctx)).To(Equal(ownDenied))
	})

	It("is refused when the access key was removed under a read of its index and one of its user", func(ctx SpecContext) {
		active := func(is bool) func(u *meta.UserInfo) {
			return func(u *meta.UserInfo) {
				k := u.AccessKeys["alice"]
				k.Active = is
				u.AccessKeys["alice"] = k
			}
		}
		changeUser(ctx, active(false))
		changeUser(ctx, active(true)) // the gateway is to read both again
		pool, ns, oid := first.AccessKey("alice")
		answered(func(ctx context.Context) {
			userPool, userNS, userOID := first.User(meta.UserID{ID: "alice"})
			answered(func(ctx context.Context) {
				changeUser(ctx, func(u *meta.UserInfo) { delete(u.AccessKeys, "alice") })
			}, userPool, userNS, userOID)
			Expect(get(ctx)).To(Equal(ownOK), "another request, which reads both before the removal")
		}, pool, ns, oid)
		get(ctx)
		Expect(get(ctx)).To(Equal(ownAnswer{http.StatusForbidden, "InvalidAccessKeyId"}))
	})
})
