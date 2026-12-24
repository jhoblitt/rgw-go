//go:build integration

package integration_test

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/url"
	"strings"

	"github.com/aws/aws-sdk-go-v2/aws"
	awss3 "github.com/aws/aws-sdk-go-v2/service/s3"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jhoblitt/rgw-go/internal/testutil/signtest"
)

// levelUser is the user whose subusers hold each access level. Its name and
// keys are fixed, so a run that stopped partway leaves it for the next run to
// remove first. Its caps let it write its own identity policy.
const levelUser = "subuserlevel-gate"

var levelUserKey = keyPair{access: "LEVELGATEUSERKEY0001", secret: "levelGateExampleSecret" + strings.Repeat("0", 17) + "1"}

// levelSubuser is the key of levelUser's subuser name, made with access as
// radosgw-admin's --access, or without it when access is empty.
func levelSubuser(ctx context.Context, name, access string) keyPair {
	GinkgoHelper()
	id := "LEVELGATE" + strings.ToUpper(name)
	k := keyPair{
		access: id + strings.Repeat("0", 20-len(id)),
		secret: "levelGate" + name + strings.Repeat("0", 31-len(name)),
	}
	args := []string{
		"subuser", "create", "--uid", levelUser, "--subuser", levelUser + ":" + name,
		"--key-type", "s3", "--access-key", k.access, "--secret-key", k.secret,
	}
	if access != "" {
		args = append(args, "--access", access)
	}
	admin(ctx, args...)
	return k
}

// levelIAM sends an IAM action on levelUser's own policy to the radosgw,
// which rgw-go serves none of yet.
func levelIAM(ctx context.Context, action string, params url.Values) {
	GinkgoHelper()
	form := url.Values{"Action": {action}, "Version": {"2010-05-08"}, "UserName": {levelUser}}
	maps.Copy(form, params)
	body := form.Encode()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint+"/", strings.NewReader(body))
	Expect(err).NotTo(HaveOccurred())
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	sum := sha256.Sum256([]byte(body))
	hash := hex.EncodeToString(sum[:])
	req.Header.Set("X-Amz-Content-Sha256", hash)
	Expect(signtest.Sign(ctx, req, levelUserKey.creds(), hash, "us-east-1")).To(Succeed())
	resp, err := rawClient.Do(req)
	Expect(err).NotTo(HaveOccurred(), action)
	defer func() { Expect(resp.Body.Close()).To(Succeed()) }()
	b, err := io.ReadAll(resp.Body)
	Expect(err).NotTo(HaveOccurred(), action)
	Expect(resp.StatusCode).To(Equal(http.StatusOK), "%s: %s", action, b)
}

// The subuser access level gate sends the requests ownership decides with a
// key of each level, through both gateways: radosgw serves every one
// (docs/differences.md, "A subuser's access level limits creating and listing
// its user's buckets").
var _ = Describe("the subuser access level gate", Ordered, ContinueOnFailure,
	Label("integration", "rgw-go", "phase2", "subuserlevel"), func() {
		var rgwgo, owned string

		// create and list are what the gateway at base answers k. A create
		// that is refused must leave no bucket.
		create := func(ctx context.Context, base string, k keyPair, bucket string) blockAnswer {
			GinkgoHelper()
			_, err := s3At(base, k).CreateBucket(ctx, &awss3.CreateBucketInput{Bucket: aws.String(bucket)})
			got := blockSDKAnswer(err)
			_, err = s3At(endpoint, levelUserKey).HeadBucket(ctx, &awss3.HeadBucketInput{Bucket: aws.String(bucket)})
			if got == blockServed {
				Expect(err).NotTo(HaveOccurred(), "%s, which the create through %s left to its user", bucket, base)
			} else {
				Expect(statusOf(err)).To(Equal(http.StatusNotFound), "%s after the refusal of %s", bucket, base)
			}
			return got
		}
		list := func(ctx context.Context, base string, k keyPair) blockAnswer {
			GinkgoHelper()
			out, err := s3At(base, k).ListBuckets(ctx, &awss3.ListBucketsInput{})
			if err != nil {
				return blockSDKAnswer(err)
			}
			var names []string
			for _, b := range out.Buckets {
				names = append(names, aws.ToString(b.Name))
			}
			Expect(names).To(ContainElement(owned), "the buckets %s lists", base)
			return blockServed
		}

		BeforeAll(func(ctx SpecContext) {
			removeUserFixtures(ctx, levelUser)
			DeferCleanup(removeUserFixtures, levelUser)
			createUser(ctx, levelUser, levelUserKey, "--caps", "user-policy=*")
			rgwgo, owned = rgwgoAdminEndpoint(), randName("level")
			Expect(create(ctx, endpoint, levelUserKey, owned)).To(Equal(blockServed))
		})

		DescribeTable("limits a subuser's key to what its level holds",
			func(ctx SpecContext, name, access string, wantList, wantCreate blockAnswer) {
				k := levelSubuser(ctx, name, access)
				Expect(list(ctx, endpoint, k)).To(Equal(blockServed), "radosgw's ListBuckets")
				Expect(create(ctx, endpoint, k, randName("level"))).To(Equal(blockServed), "radosgw's CreateBucket")
				Expect(list(ctx, rgwgo, k)).To(Equal(wantList), "rgw-go's ListBuckets")
				Expect(create(ctx, rgwgo, k, randName("level"))).To(Equal(wantCreate), "rgw-go's CreateBucket")
			},
			Entry("none", "none", "", blockDenied, blockDenied),
			Entry("read", "read", "read", blockServed, blockDenied),
			Entry("write", "write", "write", blockDenied, blockServed),
			Entry("readwrite", "readwrite", "readwrite", blockServed, blockServed),
			Entry("full", "full", "full", blockServed, blockServed),
		)

		It("does not limit the user's own key", func(ctx SpecContext) {
			Expect(list(ctx, rgwgo, levelUserKey)).To(Equal(blockServed))
			Expect(create(ctx, rgwgo, levelUserKey, randName("level"))).To(Equal(blockServed))
		})

		It("serves what a policy of the user's allows, and no more", func(ctx SpecContext) {
			k := levelSubuser(ctx, "policy", "read")
			allowed := randName("level-policy")
			levelIAM(ctx, "PutUserPolicy", url.Values{"PolicyName": {"create"}, "PolicyDocument": {fmt.Sprintf(
				`{"Version":"2012-10-17","Statement":[{"Effect":"Allow","Action":"s3:CreateBucket","Resource":"arn:aws:s3:::%s"}]}`, allowed)}})
			DeferCleanup(func(ctx SpecContext) {
				levelIAM(ctx, "DeleteUserPolicy", url.Values{"PolicyName": {"create"}})
			})
			Expect(create(ctx, rgwgo, k, allowed)).To(Equal(blockServed))
			Expect(create(ctx, rgwgo, k, randName("level"))).To(Equal(blockDenied))
		})
	})
