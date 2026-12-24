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
	"github.com/jhoblitt/rgw-go/internal/op/opfakes"
	"github.com/jhoblitt/rgw-go/internal/s3"
	"github.com/jhoblitt/rgw-go/internal/tags"
	"github.com/jhoblitt/rgw-go/internal/testutil/storeless"
)

var _ = Describe("bucket replication requests", storeless.Spec, func() {
	const target = "/plain?replication"
	for _, rel := range both {
		Describe("on "+rel.String(), func() {
			var (
				env     *op.Env
				buckets *opfakes.FakeBucketStore
				rec     *op.BucketRecord
				alice   *op.UserRecord
				bob     *op.UserRecord
			)
			user := func(id string) *op.UserRecord {
				return &op.UserRecord{Info: meta.UserInfo{UserID: meta.UserID{ID: id}, OpMask: op.OpTypeAll}}
			}
			send := func(who *op.UserRecord, method, target string) *httptest.ResponseRecorder {
				return serveReq(s3.NewHandler(env, authAs(who), testConfig(s3.Config{})), method, target, http.NoBody)
			}
			// bucketPolicy gives plain a policy of one statement on
			// s3:GetReplicationConfiguration.
			bucketPolicy := func(effect, principal, condition string) {
				rec.Attrs[op.AttrIAMPolicy] = []byte(`{"Version":"2012-10-17","Statement":[{"Effect":"` + effect +
					`","Principal":` + principal + `,"Action":"s3:GetReplicationConfiguration","Resource":"arn:aws:s3:::plain"` + condition + `}]}`)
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

			BeforeEach(func() {
				alice, bob = user("alice"), user("bob")
				owner := meta.UserOwner(alice.Info.UserID)
				rec = &op.BucketRecord{
					Info:  meta.BucketInfo{Bucket: meta.BucketID{Name: "plain", Marker: "m", ID: "m"}, Owner: owner},
					Attrs: map[string][]byte{meta.AttrACL: encodeACL(acl.DefaultPolicy(owner, "Alice"))},
				}
				buckets = &opfakes.FakeBucketStore{}
				buckets.GetBucketStub = func(_ context.Context, _, name string) (*op.BucketRecord, error) {
					if name != "plain" {
						return nil, op.ErrNoSuchBucket
					}
					return rec, nil
				}
				zone := &opfakes.FakeZoneInfo{}
				zone.ReleaseReturns(rel)
				env = testEnv(nil)
				env.Buckets, env.Zone, env.Authz = buckets, zone, authz.New(authz.DefaultConfig(rel))
			})

			It("answers the owner's GET 404 ReplicationConfigurationNotFoundError", func() {
				got := send(alice, http.MethodGet, target)
				Expect(got.Code).To(Equal(http.StatusNotFound))
				Expect(got.Header().Get("Content-Type")).To(Equal("application/xml"))
				Expect(got.Body.String()).To(Equal(`<?xml version="1.0" encoding="UTF-8"?><Error><Code>ReplicationConfigurationNotFoundError</Code>` +
					`<Message>The replication configuration was not found</Message><BucketName>plain</BucketName><RequestId>` +
					exactHeader(got.Header(), "x-amz-request-id") + `</RequestId><HostId>4155-z-zg</HostId></Error>`))
			})
			It("answers the same for a bucket whose record holds a sync policy", func() {
				rec.Info.SyncPolicy = meta.RawStruct{1, 1, 8, 0, 0, 0, 1, 0, 0, 0, 0, 0, 0, 0}
				expectNone(send(alice, http.MethodGet, target))
			})
			It("refuses a requester the bucket does not admit, and a policy's Deny, with 403", func() {
				expectAnswer(send(bob, http.MethodGet, target), http.StatusForbidden, "AccessDenied")
				bucketPolicy("Deny", `"*"`, "")
				expectAnswer(send(alice, http.MethodGet, target), http.StatusForbidden, "AccessDenied")
			})
			It("answers a requester a policy allows s3:GetReplicationConfiguration", func() {
				bucketPolicy("Allow", `{"AWS":["arn:aws:iam:::user/bob"]}`, "")
				expectNone(send(bob, http.MethodGet, target))
			})
			It("gives a policy the bucket's tags", func() {
				var s tags.Set
				Expect(s.Add("team", "a", tags.MaxBucketTags)).To(Succeed())
				e := denc.NewEncoder()
				s.Encode(e, denc.Squid)
				rec.Attrs[tags.Attr] = e.Bytes()
				bucketPolicy("Deny", `"*"`, `,"Condition":{"StringEquals":{"s3:ResourceTag/team":"a"}}`)
				expectAnswer(send(alice, http.MethodGet, target), http.StatusForbidden, "AccessDenied")
				bucketPolicy("Deny", `"*"`, `,"Condition":{"StringEquals":{"s3:ResourceTag/team":"b"}}`)
				expectNone(send(alice, http.MethodGet, target))
			})
			It("answers a missing bucket 404 NoSuchBucket, whoever asks", func() {
				expectAnswer(send(bob, http.MethodGet, "/missing?replication"), http.StatusNotFound, "NoSuchBucket")
			})
			It("still answers a PUT and a DELETE 501 NotImplemented, touching no bucket", func() {
				for _, method := range []string{http.MethodPut, http.MethodDelete} {
					expectAnswer(send(alice, method, target), http.StatusNotImplemented, "NotImplemented")
				}
				Expect(buckets.Invocations()).To(BeEmpty())
			})
		})
	}
})
