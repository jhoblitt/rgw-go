//go:build integration

package integration_test

import (
	"context"
	"net/http"
	"strings"

	"github.com/aws/aws-sdk-go-v2/aws"
	awss3 "github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

// The users of the replication gate: replicationUser owns its bucket, and
// replicationStranger is let read nothing of it. Their names and keys are
// fixed, so a run that stopped partway leaves them for the next run to
// remove first.
const (
	replicationUser     = "replication-gate"
	replicationStranger = "replication-gate-stranger"
)

var (
	replicationKey         = keyPair{access: "REPLGATEEXAMPLEKEY01", secret: "replGateExampleSecret" + strings.Repeat("0", 18) + "1"}
	replicationStrangerKey = keyPair{access: "REPLGATEEXAMPLEKEY02", secret: "replGateExampleSecret" + strings.Repeat("0", 18) + "2"}

	replicationNone      = blockAnswer{Status: http.StatusNotFound, Code: "ReplicationConfigurationNotFoundError"}
	replicationNotServed = blockAnswer{Status: http.StatusNotImplemented, Code: "NotImplemented"}
)

// The replication gate reads one bucket's replication configuration through
// both gateways (docs/differences.md, "GetBucketReplication answers that a
// bucket has no replication").
var _ = Describe("the bucket replication gate", Ordered, Label("integration", "rgw-go", "phase2", "replication"), func() {
	var rgwgo, bucket string
	get := func(ctx context.Context, base string, k keyPair, bucket string) (*awss3.GetBucketReplicationOutput, blockAnswer) {
		out, err := s3At(base, k).GetBucketReplication(ctx, &awss3.GetBucketReplicationInput{Bucket: aws.String(bucket)})
		return out, blockSDKAnswer(err)
	}
	// rules is how many replication rules radosgw's answer holds.
	rules := func(ctx context.Context) int {
		GinkgoHelper()
		out, answer := get(ctx, endpoint, replicationKey, bucket)
		Expect(answer).To(Equal(blockServed), "radosgw")
		if out.ReplicationConfiguration == nil {
			return 0
		}
		return len(out.ReplicationConfiguration.Rules)
	}
	expectNotFound := func(ctx context.Context) {
		GinkgoHelper()
		_, answer := get(ctx, rgwgo, replicationKey, bucket)
		Expect(answer).To(Equal(replicationNone), "rgw-go")
	}

	BeforeAll(func(ctx SpecContext) {
		for uid, k := range map[string]keyPair{replicationUser: replicationKey, replicationStranger: replicationStrangerKey} {
			removeUserFixtures(ctx, uid)
			DeferCleanup(removeUserFixtures, uid)
			createUser(ctx, uid, k)
		}
		rgwgo, bucket = rgwgoAdminEndpoint(), randName("replication")
		_, err := s3At(endpoint, replicationKey).CreateBucket(ctx, &awss3.CreateBucketInput{Bucket: aws.String(bucket)})
		Expect(err).NotTo(HaveOccurred())
	})

	It("finds no configuration where radosgw answers one without a rule", func(ctx SpecContext) {
		Expect(rules(ctx)).To(BeZero())
		expectNotFound(ctx)
	})
	It("refuses another user, and finds no missing bucket, as radosgw does", func(ctx SpecContext) {
		for _, base := range []string{endpoint, rgwgo} {
			_, answer := get(ctx, base, replicationStrangerKey, bucket)
			Expect(answer).To(Equal(blockDenied), base)
			_, answer = get(ctx, base, replicationKey, bucket+"-missing")
			Expect(answer).To(Equal(blockAnswer{Status: http.StatusNotFound, Code: "NoSuchBucket"}), base)
		}
	})
	It("finds no configuration on a bucket whose record holds a sync policy, and serves no write of one", func(ctx SpecContext) {
		// The group is the one PutBucketReplication keeps its enabled rules
		// in, which radosgw refuses to write without a zonegroup sync policy.
		const group = "s3-bucket-replication:enabled"
		admin(ctx, "sync", "group", "create", "--bucket", bucket, "--group-id", group, "--status", "enabled")
		admin(ctx, "sync", "group", "pipe", "create", "--bucket", bucket, "--group-id", group, "--pipe-id", "rule",
			"--source-zones", "*", "--dest-zones", "*", "--dest-bucket", bucket)
		Eventually(rules).WithContext(ctx).WithTimeout(blockClient.Timeout).Should(Equal(1), "radosgw's rules of the sync policy")
		expectNotFound(ctx)

		c := s3At(rgwgo, replicationKey)
		_, err := c.PutBucketReplication(ctx, &awss3.PutBucketReplicationInput{
			Bucket: aws.String(bucket),
			ReplicationConfiguration: &types.ReplicationConfiguration{
				Role: aws.String(""),
				Rules: []types.ReplicationRule{{
					Status: types.ReplicationRuleStatusEnabled, Destination: &types.Destination{Bucket: aws.String(bucket)},
				}},
			},
		})
		Expect(blockSDKAnswer(err)).To(Equal(replicationNotServed), "PutBucketReplication")
		_, err = c.DeleteBucketReplication(ctx, &awss3.DeleteBucketReplicationInput{Bucket: aws.String(bucket)})
		Expect(blockSDKAnswer(err)).To(Equal(replicationNotServed), "DeleteBucketReplication")
		Expect(rules(ctx)).To(Equal(1), "radosgw's rules after both")
	})
})
