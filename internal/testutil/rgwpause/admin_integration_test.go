//go:build integration

package rgwpause_test

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jhoblitt/rgw-go/internal/meta"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephsite"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephtest"
	"github.com/jhoblitt/rgw-go/internal/testutil/rgwpause"
)

// adminsRun reports whether a radosgw-admin runs on site.
func adminsRun(site *cephsite.Store) bool {
	files, err := filepath.Glob("/proc/[0-9]*/cmdline")
	return err == nil && slices.ContainsFunc(files, func(f string) bool {
		b, err := os.ReadFile(f) //nolint:gosec // a process's, which may be gone
		return err == nil && bytes.HasPrefix(b, []byte("radosgw-admin\x00")) && bytes.Contains(b, []byte(strings.Join(site.Args(), "\x00")))
	})
}

var _ = Describe("radosgw-admin on a spec's own site", cephtest.CheckCluster, func() {
	It("runs radosgw's lifecycle pass, an entry a call", func(ctx SpecContext) {
		// With a debug interval, that is how many seconds a day has.
		site := cephsite.New(ctx, cephsite.Config{Options: map[string]string{"rgw_lc_debug_interval": "1", "rgw_lc_max_objs": "1"}})
		user := meta.NewUserInfo()
		user.UserID, user.DisplayName = meta.UserID{ID: "alice"}, "Alice"
		user.AccessKeys = map[string]meta.AccessKey{"ALICE": {Secret: "secret", Active: true}}
		site.AddUser(ctx, user)
		client := cephtest.S3Client(rgwpause.Start(ctx, site).URL, "ALICE", "secret")
		buckets := []string{"bucket-a", "bucket-b"}
		for _, b := range buckets {
			_, err := client.CreateBucket(ctx, &s3.CreateBucketInput{Bucket: aws.String(b)})
			Expect(err).NotTo(HaveOccurred())
			_, err = client.PutObject(ctx, &s3.PutObjectInput{Bucket: aws.String(b), Key: aws.String("k"), Body: strings.NewReader("a body")})
			Expect(err).NotTo(HaveOccurred())
			_, err = client.PutBucketLifecycleConfiguration(ctx, &s3.PutBucketLifecycleConfigurationInput{
				Bucket: aws.String(b), LifecycleConfiguration: &types.BucketLifecycleConfiguration{Rules: []types.LifecycleRule{{
					ID: aws.String("expire"), Status: types.ExpirationStatusEnabled, Filter: &types.LifecycleRuleFilter{Prefix: aws.String("")},
					Expiration: &types.LifecycleExpiration{Days: aws.Int32(1)},
				}}},
			})
			Expect(err).NotTo(HaveOccurred())
		}
		// state is the status of each bucket's entry and how many objects the
		// bucket has, in the buckets' order.
		state := func(ctx context.Context) (statuses []string, objects []int) {
			GinkgoHelper()
			var entries []struct{ Bucket, Status string }
			Expect(json.Unmarshal([]byte(rgwpause.Admin(ctx, site, "lc", "list")), &entries)).To(Succeed())
			for i, b := range buckets {
				Expect(entries).To(HaveLen(len(buckets)))
				Expect(entries[i].Bucket).To(HavePrefix(":" + b + ":"))
				statuses = append(statuses, entries[i].Status)
				listed, err := client.ListObjectsV2(ctx, &s3.ListObjectsV2Input{Bucket: aws.String(b)})
				Expect(err).NotTo(HaveOccurred())
				objects = append(objects, len(listed.Contents))
			}
			return statuses, objects
		}
		time.Sleep(2 * time.Second) // a day by radosgw's clock, and the second it rounds to

		statuses, objects := state(ctx)
		Expect(statuses).To(Equal([]string{"UNINITIAL", "UNINITIAL"}))
		Expect(objects).To(Equal([]int{1, 1}))
		rgwpause.Admin(ctx, site, "lc", "process")
		statuses, objects = state(ctx)
		Expect(statuses).To(Equal([]string{"COMPLETE", "UNINITIAL"}))
		Expect(objects).To(Equal([]int{0, 1}))
		rgwpause.Admin(ctx, site, "lc", "process")
		statuses, objects = state(ctx)
		Expect(statuses).To(Equal([]string{"COMPLETE", "COMPLETE"}))
		Expect(objects).To(Equal([]int{0, 0}))
	})

	It("fails the spec when radosgw-admin fails, with what it said", func(ctx SpecContext) {
		site := cephsite.New(ctx, cephsite.Config{})
		Expect(InterceptGomegaFailure(func() { rgwpause.Admin(ctx, site, "user", "info", "--uid=nobody") })).To(MatchError(And(
			ContainSubstring("radosgw-admin user info --uid=nobody:"), ContainSubstring("no user info saved"),
		)))
	})

	It("ends with the context, and is one of the process's two radosgw until then", func(ctx SpecContext) {
		site := cephsite.New(ctx, cephsite.Config{})
		short, cancel := context.WithCancel(ctx)
		defer cancel()
		go func() {
			for !adminsRun(site) && short.Err() == nil {
				time.Sleep(20 * time.Millisecond)
			}
			time.Sleep(2 * time.Second) // longer than Admin takes to learn the pid
			cancel()
		}()
		// A new terminal has nothing to read and no end.
		Expect(InterceptGomegaFailure(func() { rgwpause.Admin(short, site, "zone", "set", "--infile=/dev/ptmx") })).To(MatchError(And(
			ContainSubstring("radosgw-admin zone set"), ContainSubstring("Context was"),
		)))
		Expect(adminsRun(site)).To(BeFalse())
		rgwpause.Start(ctx, site)
		rgwpause.Start(ctx, site)
		Expect(InterceptGomegaFailure(func() { rgwpause.Admin(ctx, site, "lc", "list") })).To(MatchError(ContainSubstring(rgwpause.ErrTooMany.Error())))
	})
})
