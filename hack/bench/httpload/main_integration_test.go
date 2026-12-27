//go:build integration

package main

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jhoblitt/rgw-go/hack/internal/harness/harnesstest"
	"github.com/jhoblitt/rgw-go/internal/meta"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephsite"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephtest"
	"github.com/jhoblitt/rgw-go/internal/testutil/rgwpause"
)

var _ = DescribeTableSubtree("httpload on a real", cephtest.CheckCluster, func(start func(context.Context, *cephsite.Store) string) {
	var (
		url            string
		wire           *harnesstest.Wire
		stdout, stderr *bytes.Buffer
		out            string
	)

	BeforeEach(func(ctx SpecContext) {
		site := cephsite.New(ctx, cephsite.Config{})
		user := meta.NewUserInfo()
		user.UserID, user.DisplayName = meta.UserID{ID: "bench"}, "bench"
		user.AccessKeys = map[string]meta.AccessKey{"BENCH": {Secret: "secret", Active: true}}
		site.AddUser(user)
		site.AddBucket("bucket", meta.UserOwner(user.UserID), nil)
		url = start(ctx, site)
		_, err := cephtest.S3Client(url, "BENCH", "secret").PutObject(ctx, &s3.PutObjectInput{
			Bucket: new("bucket"), Key: new("public"), Body: strings.NewReader("no listing"), ACL: types.ObjectCannedACLPublicRead,
		})
		Expect(err).NotTo(HaveOccurred())
		wire, stdout, stderr = &harnesstest.Wire{}, &bytes.Buffer{}, &bytes.Buffer{}
		out = filepath.Join(GinkgoT().TempDir(), "noop-4.json")
	})

	load := func(ctx context.Context, url, threads string) int {
		return run(wire.Trace(ctx), []string{"-url", url, "-threads", threads, "-duration", "1s", "-out", out}, stdout, stderr)
	}

	result := func() Result {
		GinkgoHelper()
		data, err := os.ReadFile(out)
		Expect(err).NotTo(HaveOccurred())
		var r Result
		Expect(json.Unmarshal(data, &r)).To(Succeed())
		return r
	}

	It("counts the empty listing that answers an anonymous GET /, for its duration, and writes consistent counts and percentiles", func(ctx SpecContext) {
		Expect(load(ctx, url+"/", "4")).To(Equal(0), stderr.String())
		r := result()
		Expect(r.Threads).To(Equal(4))
		Expect(r.Errors).To(BeZero())
		Expect(r.Requests).To(And(BeNumerically(">", 10), BeNumerically("<=", len(wire.Requests()))), "a request it never sent counted")
		// The window ends no sooner than the time given; how much later is the host's.
		Expect(r.DurationS).To(And(BeNumerically(">=", 1), BeNumerically("<", 10)))
		Expect(r.OpsPerS).To(BeNumerically("~", float64(r.Requests)/r.DurationS, 0.01))
		Expect(r.LatUs.P50).To(BeNumerically(">", 0))
		Expect(r.LatUs.P50).To(BeNumerically("<=", r.LatUs.P99))
		Expect(r.LatUs.P99).To(BeNumerically("<=", r.LatUs.P999))
		Expect(r.Start).To(BeTemporally("~", time.Now(), 30*time.Second))
		Expect(r.Command).To(Equal("httpload -url " + url + "/ -threads 4 -duration 1s -out " + out))
		Expect(wire.Requests()).To(HaveEach(Not(HaveKey("Authorization"))))
	})

	DescribeTable("counts any other answer as an error and exits 1", func(ctx SpecContext, path, want string) {
		Expect(load(ctx, url+path, "2")).To(Equal(1))
		r := result()
		Expect(r.Requests).To(BeNumerically(">", 0))
		Expect(r.Errors).To(Equal(r.Requests))
		Expect(stderr.String()).To(ContainSubstring(want))
	},
		Entry("one that is no 200", "/bucket", "403 Forbidden"),
		Entry("a 200 without a bucket listing", "/bucket/public", "200 without a ListAllMyBucketsResult"),
	)
},
	Entry("radosgw", func(ctx context.Context, site *cephsite.Store) string { return rgwpause.Start(ctx, site).URL }),
	Entry("rgw-go", func(ctx context.Context, site *cephsite.Store) string { return harnesstest.StartRgwGo(ctx, site).URL }),
)
