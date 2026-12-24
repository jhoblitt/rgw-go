//go:build integration

package integration_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"time"

	s3types "github.com/aws/aws-sdk-go-v2/service/s3/types"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jhoblitt/rgw-go/internal/meta"
	"github.com/jhoblitt/rgw-go/internal/op"
	"github.com/jhoblitt/rgw-go/internal/testutil/signtest"
)

// putAtVersion is a PutObject of body through g naming versionId version,
// which radosgw stores at that instance on a bucket whose versioning is not
// enabled
// (https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_op.cc#L4278-L4285 at v19.2.7,
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_op.cc#L4491-L4498 at v20.2.4),
// or one naming none for "".
func putAtVersion(ctx context.Context, g vGateway, bucket, key, version string, body []byte) {
	GinkgoHelper()
	req, err := http.NewRequestWithContext(ctx, http.MethodPut, g.url+versionPath(bucket, key, version), bytes.NewReader(body))
	Expect(err).NotTo(HaveOccurred())
	req.Header.Set("X-Amz-Content-Sha256", unsignedPayloadHash)
	Expect(signtest.Sign(ctx, req, g.key.creds(), unsignedPayloadHash, "us-east-1")).To(Succeed())
	resp, err := rawClient.Do(req)
	Expect(err).NotTo(HaveOccurred())
	b, err := io.ReadAll(resp.Body)
	Expect(errors.Join(err, resp.Body.Close())).NotTo(HaveOccurred())
	Expect(resp.StatusCode).To(Equal(http.StatusOK), "PutObject %s?versionId=%s through %s: %s", key, version, g.name, b)
}

// The null version of a key that a radosgw's write naming a versionId gave an
// OLH, on a bucket never versioned (docs/differences.md, "A DELETE of a key
// with versions on a bucket never versioned removes the null version").
var _ = Describe("a delete of the null version of a key with versions on a bucket never versioned", Label("integration"), func() {
	var (
		radosgw vGateway
		rec     *op.BucketRecord
		bucket  string
		v1      []byte
	)
	BeforeEach(func(ctx SpecContext) {
		radosgw = vGateway{name: "radosgw", url: endpoint, key: keyPair{alice().AccessKey, alice().SecretKey}, s3: s3Client(alice())}
		rec = writeBucket(ctx)
		bucket = rec.Info.Bucket.Name
		v1 = randBytes(5 << 20)
		// A delete naming a version leaves it listed on such a bucket (plan
		// task V37), which radosgw-admin bucket rm does not get past, so the
		// versions go once the bucket is versioned.
		DeferCleanup(func(ctx context.Context) {
			setVersioning(ctx, radosgw, bucket, s3types.BucketVersioningStatusEnabled)
			// A key deleted with no version left keeps its OLH, whose head
			// outlives the bucket: a version removed again takes it.
			putAtVersion(ctx, radosgw, bucket, "k", "", v1)
			for _, v := range listVersions(ctx, radosgw, bucket, 1000) {
				deleteVersion(ctx, radosgw, bucket, v.Key, v.VersionID)
			}
			Expect(listVersions(ctx, radosgw, bucket, 1000)).To(BeEmpty())
		})
	})
	remove := func(ctx context.Context) {
		GinkgoHelper()
		_, err := store.DeleteObject(ctx, rec, meta.ObjKey{Name: "k"}, op.DeleteParams{})
		Expect(err).NotTo(HaveOccurred())
	}
	get := func(ctx context.Context) (int, []byte) {
		GinkgoHelper()
		return vCall(ctx, radosgw, http.MethodGet, versionPath(bucket, "k", ""))
	}
	// expectVersions checks what radosgw lists, and that k's OLH log is empty.
	expectVersions := func(ctx context.Context, want ...listedVersion) {
		GinkgoHelper()
		Eventually(func(g Gomega) {
			ls, err := tryListVersions(ctx, radosgw, bucket, 1000)
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(ls).To(ConsistOf(want))
			ix, err := tryBucketIndex(ctx, bucket)
			g.Expect(err).NotTo(HaveOccurred())
			for _, e := range ix.OLH {
				g.Expect(e.PendingLog).To(BeEmpty())
			}
			if len(want) == 0 {
				g.Expect(ix.Instance).To(BeEmpty(), "no version of the key stays")
				g.Expect(len(ix.Plain)).To(BeNumerically("<=", 1), "its version marker may")
				for _, e := range ix.OLH {
					g.Expect(e.Exists).To(BeFalse())
				}
			}
		}).WithContext(ctx).WithTimeout(time.Minute).WithPolling(time.Second).Should(Succeed())
	}

	for _, versions := range [][]string{{"null"}, {"null", "null", "null"}, {"v1", ""}, {"null", "v1", "null"}, {"v1", "", "null"}, {"", "v1"}} {
		It(fmt.Sprintf("leaves radosgw the version below, and a write since its data, over %q", versions), func(ctx SpecContext) {
			var below []listedVersion
			for _, version := range versions {
				body := randBytes(5 << 20)
				if version == "v1" {
					body, below = v1, []listedVersion{listedData("k", "v1", true, v1)}
				}
				putAtVersion(ctx, radosgw, bucket, "k", version, body)
			}
			expectBelow := func() {
				GinkgoHelper()
				expectVersions(ctx, below...)
				status, body := get(ctx)
				if below == nil {
					Expect(status).To(Equal(http.StatusNotFound))
					return
				}
				Expect(status).To(Equal(http.StatusOK))
				Expect(md5Hex(body)).To(Equal(md5Hex(v1)))
			}
			remove(ctx)
			expectBelow()

			since := randBytes(5 << 20)
			putAtVersion(ctx, radosgw, bucket, "k", "", since)
			gcProcess(ctx)
			status, body := get(ctx)
			Expect(status).To(Equal(http.StatusOK))
			Expect(md5Hex(body)).To(Equal(md5Hex(since)))
			remove(ctx)
			expectBelow()
		})
	}

	It("refuses, held to no null version, one written since, and removes nothing where there is none", func(ctx SpecContext) {
		held := func() error {
			_, err := store.DeleteObject(ctx, rec, meta.ObjKey{Name: "k"}, op.DeleteParams{Expect: &op.ObjectState{}})
			return err
		}
		null := randBytes(5 << 20)
		expectNull := func() {
			GinkgoHelper()
			status, body := vCall(ctx, radosgw, http.MethodGet, versionPath(bucket, "k", meta.NullInstance))
			Expect(status).To(Equal(http.StatusOK))
			Expect(md5Hex(body)).To(Equal(md5Hex(null)))
		}
		Expect(held()).To(MatchError(op.ErrNoSuchKey))
		putAtVersion(ctx, radosgw, bucket, "k", "", null)
		Expect(held()).To(MatchError(op.ErrConcurrentModification), "a plain object")
		expectNull()
		putAtVersion(ctx, radosgw, bucket, "k", "v1", v1)
		Expect(held()).To(MatchError(op.ErrConcurrentModification), "the null version below v1")
		expectNull()
		remove(ctx)
		Expect(held()).To(Succeed())
		expectVersions(ctx, listedData("k", "v1", true, v1))
	})

	// docs/ceph-upstream-bugs.md, "radosgw answers 404 to a write naming
	// versionId=null over a key with no null version".
	It("has no null version to remove where radosgw answers its write at null 404, over a named version alone", func(ctx SpecContext) {
		putAtVersion(ctx, radosgw, bucket, "k", "v1", v1)
		status, body := vCall(ctx, radosgw, http.MethodPut, versionPath(bucket, "k", "null"))
		Expect(status).To(Equal(http.StatusNotFound), "%s", body)
		Expect(string(body)).To(ContainSubstring("<Code>NoSuchKey</Code>"))
		expectVersions(ctx, listedData("k", "v1", true, v1))
	})

	It("clears what radosgw's own deletes leave listed", func(ctx SpecContext) {
		first, second := randBytes(5<<20), randBytes(5<<20)
		putAtVersion(ctx, radosgw, bucket, "k", "v1", v1)
		putAtVersion(ctx, radosgw, bucket, "k", "", first)
		removeByRadosgw := func() {
			GinkgoHelper()
			status, body := vCall(ctx, radosgw, http.MethodDelete, versionPath(bucket, "k", ""))
			Expect(status).To(Equal(http.StatusNoContent), "%s", body)
			status, body = get(ctx)
			Expect(status).To(Equal(http.StatusOK), "radosgw serves the deleted key")
			Expect(body).To(BeEmpty())
		}
		below := listedData("k", "v1", false, v1)
		removeByRadosgw()
		expectVersions(ctx, listedData("k", "null", true, first), below)
		putAtVersion(ctx, radosgw, bucket, "k", "", second)
		removeByRadosgw()
		Expect(listVersions(ctx, radosgw, bucket, 1000)).To(HaveLen(3), "the null version twice, and v1")

		remove(ctx)
		expectVersions(ctx, listedData("k", "v1", true, v1))
		status, body := get(ctx)
		Expect(status).To(Equal(http.StatusOK))
		Expect(md5Hex(body)).To(Equal(md5Hex(v1)))
	})
})
