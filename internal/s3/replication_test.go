//go:build integration

package s3_test

import (
	"context"
	"net/http"
	"net/http/httptest"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jhoblitt/rgw-go/internal/acl"
	"github.com/jhoblitt/rgw-go/internal/authz"
	"github.com/jhoblitt/rgw-go/internal/denc"
	"github.com/jhoblitt/rgw-go/internal/meta"
	"github.com/jhoblitt/rgw-go/internal/op"
	"github.com/jhoblitt/rgw-go/internal/s3"
	"github.com/jhoblitt/rgw-go/internal/tags"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephlink"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephsite"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephtest"
)

var _ = Describe("bucket replication requests", cephtest.CheckCluster, func() {
	const target = "/plain?replication"
	var (
		env        *op.Env
		store      *cephsite.Store
		alice, bob *op.UserRecord
		// addPlain stores alice's bucket plain, with what change makes of it.
		addPlain func(change func(rec *op.BucketRecord)) *op.BucketRecord
	)
	send := func(who *op.UserRecord, method, target string) *httptest.ResponseRecorder {
		return serveReq(s3.NewHandler(env, authAs(who), testConfig(s3.Config{})), method, target, http.NoBody)
	}
	// bucketPolicy gives plain a policy of one statement on
	// s3:GetReplicationConfiguration.
	bucketPolicy := func(effect, principal, condition string) {
		GinkgoHelper()
		rec, err := store.GetBucket(context.Background(), "", "plain")
		Expect(err).NotTo(HaveOccurred())
		text := []byte(`{"Version":"2012-10-17","Statement":[{"Effect":"` + effect +
			`","Principal":` + principal + `,"Action":"s3:GetReplicationConfiguration","Resource":"arn:aws:s3:::plain"` + condition + `}]}`)
		Expect(store.PutBucketAttrs(context.Background(), rec, map[string][]byte{op.AttrIAMPolicy: text}, nil)).To(Succeed())
	}
	expectAnswer := func(rec *httptest.ResponseRecorder, status int, code string) {
		GinkgoHelper()
		Expect(rec.Code).To(Equal(status), rec.Body.String())
		Expect(rec.Body.String()).To(ContainSubstring("<Code>" + code + "</Code>"))
		Expect(rec.Body.String()).NotTo(ContainSubstring("<ReplicationConfiguration"))
	}
	expectNone := func(rec *httptest.ResponseRecorder) {
		GinkgoHelper()
		expectAnswer(rec, http.StatusNotFound, "ReplicationConfigurationNotFoundError")
	}

	BeforeEach(func(ctx SpecContext) {
		// The gateway keeps no copy of a bucket's record, so each look at one shows.
		store = cephsite.New(ctx, cephsite.Config{Options: map[string]string{"rgw_cache_enabled": "false"}})
		alice = store.AddUser(meta.UserInfo{UserID: meta.UserID{ID: "alice"}, OpMask: op.OpTypeAll})
		bob = store.AddUser(meta.UserInfo{UserID: meta.UserID{ID: "bob"}, OpMask: op.OpTypeAll})
		addPlain = func(change func(rec *op.BucketRecord)) *op.BucketRecord {
			GinkgoHelper()
			owner := meta.UserOwner(alice.Info.UserID)
			return store.AddBucket("plain", owner, func(rec *op.BucketRecord) {
				rec.Attrs = map[string][]byte{meta.AttrACL: encodeACL(acl.DefaultPolicy(owner, "Alice"))}
				if change != nil {
					change(rec)
				}
			})
		}
		env = testEnv(store)
		env.Authz = authz.New(authz.DefaultConfig(cephlink.Release()))
	})

	It("answers the owner's GET 404 ReplicationConfigurationNotFoundError", func() {
		addPlain(nil)
		got := send(alice, http.MethodGet, target)
		Expect(got.Code).To(Equal(http.StatusNotFound))
		Expect(got.Header().Get("Content-Type")).To(Equal("application/xml"))
		Expect(got.Body.String()).To(Equal(`<?xml version="1.0" encoding="UTF-8"?><Error><Code>ReplicationConfigurationNotFoundError</Code>` +
			`<Message>The replication configuration was not found</Message><BucketName>plain</BucketName><RequestId>` +
			exactHeader(got.Header(), "x-amz-request-id") + `</RequestId><HostId>4155-z-zg</HostId></Error>`))
	})
	It("answers the same for a bucket whose record holds a sync policy", func() {
		policy := meta.RawStruct{1, 1, 8, 0, 0, 0, 1, 0, 0, 0, 0, 0, 0, 0}
		rec := addPlain(func(rec *op.BucketRecord) { rec.Info.SyncPolicy = policy })
		Expect(rec.Info.SyncPolicy).To(Equal(policy), "as stored")
		expectNone(send(alice, http.MethodGet, target))
	})
	It("refuses a requester the bucket does not admit, and a policy's Deny, with 403", func() {
		addPlain(nil)
		expectAnswer(send(bob, http.MethodGet, target), http.StatusForbidden, "AccessDenied")
		bucketPolicy("Deny", `"*"`, "")
		expectAnswer(send(alice, http.MethodGet, target), http.StatusForbidden, "AccessDenied")
	})
	It("answers a requester a policy allows s3:GetReplicationConfiguration", func() {
		addPlain(nil)
		bucketPolicy("Allow", `{"AWS":["arn:aws:iam:::user/bob"]}`, "")
		expectNone(send(bob, http.MethodGet, target))
	})
	It("gives a policy the bucket's tags", func() {
		var s tags.Set
		Expect(s.Add("team", "a", tags.MaxBucketTags)).To(Succeed())
		e := denc.NewEncoder()
		s.Encode(e, cephlink.Release())
		addPlain(func(rec *op.BucketRecord) { rec.Attrs[tags.Attr] = e.Bytes() })
		bucketPolicy("Deny", `"*"`, `,"Condition":{"StringEquals":{"s3:ResourceTag/team":"a"}}`)
		expectAnswer(send(alice, http.MethodGet, target), http.StatusForbidden, "AccessDenied")
		bucketPolicy("Deny", `"*"`, `,"Condition":{"StringEquals":{"s3:ResourceTag/team":"b"}}`)
		expectNone(send(alice, http.MethodGet, target))
	})
	It("answers a missing bucket 404 NoSuchBucket, whoever asks", func() {
		addPlain(nil)
		expectAnswer(send(bob, http.MethodGet, "/missing?replication"), http.StatusNotFound, "NoSuchBucket")
	})
	It("still answers a PUT and a DELETE 501 NotImplemented, touching no bucket", func() {
		addPlain(nil)
		asked := store.Site.Record()
		for _, method := range []string{http.MethodPut, http.MethodDelete} {
			expectAnswer(send(alice, method, target), http.StatusNotImplemented, "NotImplemented")
		}
		Expect(asked.Ops()).To(BeEmpty())
	})
})
