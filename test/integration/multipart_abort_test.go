//go:build integration

package integration_test

import (
	"context"
	"encoding/xml"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	awss3 "github.com/aws/aws-sdk-go-v2/service/s3"
	s3types "github.com/aws/aws-sdk-go-v2/service/s3/types"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jhoblitt/rgw-go/internal/cls/rgw"
	"github.com/jhoblitt/rgw-go/internal/meta"
	"github.com/jhoblitt/rgw-go/internal/op"
	"github.com/jhoblitt/rgw-go/internal/radosclient"
)

// storedVersion is a version of a key a spec stored, "" the current one, and
// the body it must still answer.
type storedVersion struct {
	id   string
	body []byte
}

// An abort of an upload some completion has locked looks for a version that
// names its parts: it lists the key's versions with bucket_list and bi_list
// and reads each one's head. These specs make the lock, the versions and the
// index entries with a completion a gateway refused or failed, on real OSDs.
var _ = Describe("AbortMultipartUpload of an upload a completion has locked", Ordered, ContinueOnFailure, Label("integration"), func() {
	const (
		key       = "k"
		never     = "never versioned"
		versioned = "versioned"
		indexless = "indexless"
	)
	var gateways map[string]string

	BeforeAll(func(ctx SpecContext) {
		gateways = map[string]string{"radosgw": endpoint, "rgw-go": serveRGWGo(ctx).url}
	})

	// send sends method on key's path with query and body to gateway who as
	// alice. radosgw stores a write under the versionId its query names,
	// whatever the bucket's versioning, and the SDK has no field for one.
	send := func(ctx context.Context, who, method, bucket string, query url.Values, body []byte) adminResponse {
		GinkgoHelper()
		u := alice()
		return adminSend(ctx, adminGateway{name: who, url: gateways[who]}, keyPair{access: u.AccessKey, secret: u.SecretKey},
			method, "/"+bucket+"/"+key+"?"+query.Encode(), body)
	}
	// complete completes upload id through radosgw as version, one of its own
	// choosing for "", and returns its answer.
	complete := func(ctx context.Context, bucket, id, version string, parts []s3types.CompletedPart) adminResponse {
		GinkgoHelper()
		type part struct {
			PartNumber int32
			ETag       string
		}
		doc := struct {
			XMLName xml.Name `xml:"CompleteMultipartUpload"`
			Part    []part
		}{}
		for _, p := range parts {
			doc.Part = append(doc.Part, part{PartNumber: aws.ToInt32(p.PartNumber), ETag: aws.ToString(p.ETag)})
		}
		body, err := xml.Marshal(doc)
		Expect(err).NotTo(HaveOccurred())
		q := url.Values{"uploadId": {id}}
		if version != "" {
			q.Set("versionId", version)
		}
		return send(ctx, "radosgw", http.MethodPost, bucket, q, body)
	}
	expectWhole := func(ctx context.Context, bucket string, versions []storedVersion) {
		GinkgoHelper()
		for who := range gateways {
			for _, v := range versions {
				q := url.Values{}
				if v.id != "" {
					q.Set("versionId", v.id)
				}
				got := send(ctx, who, http.MethodGet, bucket, q, nil)
				Expect(got.status).To(Equal(http.StatusOK), "%s's GET of version %q", who, v.id)
				Expect(got.body).To(HaveLen(len(v.body)), "%s's GET of version %q", who, v.id)
				Expect(md5Hex(got.body)).To(Equal(md5Hex(v.body)), "%s's GET of version %q", who, v.id)
			}
		}
	}
	// everLocked is whether upload id's meta object holds the xattr of the
	// completion lock.
	everLocked := func(ctx context.Context, rec *op.BucketRecord, id string) bool {
		GinkgoHelper()
		rop := radosclient.NewReadOp()
		x := rop.GetXattrs()
		_, err := nonECPool(ctx).Read(ctx, metaOID(rec, key, id), rop, radosclient.OpFlagNone)
		Expect(err).NotTo(HaveOccurred(), "the meta object of %s", id)
		_, ok := x.Xattrs["lock."+completeLockName]
		return ok
	}
	abort := func(ctx context.Context, bucket, id string) error {
		_, err := mpClient(gateways["rgw-go"]).AbortMultipartUpload(ctx,
			&awss3.AbortMultipartUploadInput{Bucket: aws.String(bucket), Key: aws.String(key), UploadId: aws.String(id)})
		return err
	}
	// expectAborted aborts upload id through rgw-go, which must queue every
	// object of its parts and leave none once they are collected.
	expectAborted := func(ctx context.Context, rec *op.BucketRecord, id string) {
		GinkgoHelper()
		objs := partObjects(ctx, rec, key+"."+id)
		Expect(objs).To(HaveLen(3), "two part heads and a stripe")
		Expect(abort(ctx, rec.Info.Bucket.Name, id)).To(Succeed(), "AbortMultipartUpload through rgw-go")
		Expect(gcOIDs(gcList(ctx), id)).To(Equal(objs), "the gc chain under the upload id")
		Expect(metaObjects(ctx, rec)).NotTo(ContainElement(metaOID(rec, key, id)), "the meta object once aborted")
		gcProcess(ctx)
		Expect(partObjects(ctx, rec, key+"."+id)).To(BeEmpty(), "the parts once collected")
	}
	upload := func(ctx context.Context, bucket string) (id string, parts []s3types.CompletedPart, bodies [][]byte) {
		GinkgoHelper()
		c := mpClient(gateways["rgw-go"])
		id = createUpload(ctx, c, bucket, key, "")
		bodies = [][]byte{randBytes(5 * mib), randBytes(64 * kib)}
		return id, uploadParts(ctx, c, bucket, key, id, bodies), bodies
	}

	// makeIndexless gives rec's bucket the indexless type and removes its
	// shard objects, as Tentacle's radosgw creates such a bucket without
	// them, and undoes both, with an empty index, when the spec ends.
	makeIndexless := func(ctx context.Context, rec *op.BucketRecord) {
		GinkgoHelper()
		index := pool(ctx, meta.Pool{Name: manifest.Pools.Index})
		var shards []string
		for _, oid := range listOIDs(ctx, meta.Pool{Name: manifest.Pools.Index}) {
			if strings.HasPrefix(oid, ".dir."+rec.Info.Bucket.ID+".") {
				shards = append(shards, oid)
			}
		}
		Expect(shards).NotTo(BeEmpty(), "the index shards")
		setType := func(ctx context.Context, t meta.IndexType) {
			GinkgoHelper()
			cur := freshBucket(ctx, rec)
			cur.Info.Layout.Current.Layout.Type = t
			Expect(store.PutBucketInfo(ctx, cur)).To(Succeed(), "the index type %s", t)
		}
		setType(ctx, meta.IndexIndexless)
		DeferCleanup(func(ctx context.Context) {
			Expect(send(ctx, "radosgw", http.MethodDelete, rec.Info.Bucket.Name, nil, nil).status).To(Equal(http.StatusNoContent), "deleting the object")
			for _, oid := range shards {
				w := radosclient.NewWriteOp()
				w.Create(true)
				rgw.BucketInitIndex(w)
				_, err := index.Write(ctx, oid, w, radosclient.OpFlagNone)
				Expect(err).NotTo(HaveOccurred(), "creating the shard %s", oid)
			}
			setType(ctx, meta.IndexNormal)
		})
		for _, oid := range shards {
			w := radosclient.NewWriteOp()
			w.Remove()
			_, err := index.Write(ctx, oid, w, radosclient.OpFlagNone)
			Expect(err).NotTo(HaveOccurred(), "removing the shard %s", oid)
		}
	}

	// removeVersions deletes every version of rec's bucket through radosgw, one
	// no link made listable among them. On a bucket never versioned bucket rm
	// leaves the key's head, so its versioning is enabled first.
	removeVersions := func(ctx context.Context, rec *op.BucketRecord) {
		GinkgoHelper()
		bucket, u := rec.Info.Bucket.Name, alice()
		g := vGateway{name: "radosgw", url: gateways["radosgw"], key: keyPair{access: u.AccessKey, secret: u.SecretKey}, s3: s3Client(u)}
		setVersioning(ctx, g, bucket, s3types.BucketVersioningStatusEnabled)
		tryAdmin(ctx, "bucket", "check", "unlinked", "--bucket", bucket, "--fix", "--min-age-hours", "0",
			"--rgw-olh-pending-timeout-sec", "0", "--hide-progress")
		for _, v := range listVersions(ctx, g, bucket, 1000) {
			deleteVersion(ctx, g, bucket, v.Key, v.VersionID)
		}
		tryAdmin(ctx, "bucket", "check", "olh", "--bucket", bucket, "--fix", "--rgw-olh-pending-timeout-sec", "0", "--hide-progress")
	}

	// stored creates a bucket of kind and stores versions of key in it: the
	// null version, and on a bucket with an index three more and one
	// completed from an upload of its own, the current one.
	stored := func(ctx context.Context, kind string) (*op.BucketRecord, []storedVersion) {
		GinkgoHelper()
		rec := writeBucket(ctx)
		bucket := rec.Info.Bucket.Name
		put := func(who, version string) storedVersion {
			GinkgoHelper()
			q := url.Values{}
			if version != "" {
				q.Set("versionId", version)
			}
			v := storedVersion{id: version, body: randBytes(5 * mib)}
			got := send(ctx, who, http.MethodPut, bucket, q, v.body)
			Expect(got.status).To(Equal(http.StatusOK), "%s's PUT of version %q: %s", who, version, got.body)
			if v.id == "" {
				v.id = got.header.Get("X-Amz-Version-Id")
			}
			return v
		}
		null := put("rgw-go", "")
		if kind == indexless {
			makeIndexless(ctx, rec)
			return rec, []storedVersion{null}
		}
		DeferCleanup(removeVersions, rec)
		null.id = "null"
		versions := []storedVersion{null}
		names := []string{"v1", "v2", "v3", "v4"}
		if kind == versioned {
			_, err := s3Client(alice()).PutBucketVersioning(ctx, &awss3.PutBucketVersioningInput{
				Bucket: aws.String(bucket), VersioningConfiguration: &s3types.VersioningConfiguration{Status: s3types.BucketVersioningStatusEnabled},
			})
			Expect(err).NotTo(HaveOccurred(), "PutBucketVersioning")
			names = make([]string, len(names))
		}
		last := len(names) - 1
		for i, name := range names[:last] {
			who := "radosgw"
			if kind == versioned && i == 1 {
				who = "rgw-go"
			}
			versions = append(versions, put(who, name))
		}
		id, parts, bodies := upload(ctx, bucket)
		got := complete(ctx, bucket, id, names[last], parts)
		Expect(got.status).To(Equal(http.StatusOK), "completing version %q: %s", names[last], got.body)
		v := storedVersion{id: names[last], body: append(bodies[0], bodies[1]...)}
		if v.id == "" {
			v.id = got.header.Get("X-Amz-Version-Id")
		}
		for _, have := range append(versions, v) {
			Expect(have.id).NotTo(BeEmpty(), "each stored version's id")
		}
		return rec, append(versions, v, storedVersion{body: v.body})
	}

	DescribeTable("retires the parts and leaves every stored version whole",
		func(ctx SpecContext, kind, rejects string) {
			rec, versions := stored(ctx, kind)
			bucket := rec.Info.Bucket.Name
			expectWhole(ctx, bucket, versions)
			head := rawXattrs(ctx, keyHead(rec, key))

			locked, parts, _ := upload(ctx, bucket)
			parts[0].ETag = aws.String(`"` + strings.Repeat("0", 32) + `"`)
			_, err := completeUpload(ctx, mpClient(gateways[rejects]), bucket, key, locked, parts)
			Expect(statusOf(err)).To(Equal(http.StatusBadRequest), "%s's completion with a wrong ETag: %v", rejects, err)
			Expect(everLocked(ctx, rec, locked)).To(BeTrue(), "the xattr %s's completion left", rejects)

			fresh, _, _ := upload(ctx, bucket)
			Expect(everLocked(ctx, rec, fresh)).To(BeFalse(), "an upload no completion locked")
			expectAborted(ctx, rec, fresh)
			expectAborted(ctx, rec, locked)
			Expect(rawXattrs(ctx, keyHead(rec, key))).To(Equal(head), "the key's own head, which a refused completion and an abort do not write")
			expectWhole(ctx, bucket, versions)
		},
		Entry("never versioned, rejected by rgw-go", never, "rgw-go", NodeTimeout(5*time.Minute)),
		Entry("never versioned, rejected by radosgw", never, "radosgw", NodeTimeout(5*time.Minute)),
		Entry("versioned, rejected by rgw-go", versioned, "rgw-go", NodeTimeout(5*time.Minute)),
		Entry("versioned, rejected by radosgw", versioned, "radosgw", NodeTimeout(5*time.Minute)),
		Entry("indexless, rejected by rgw-go", indexless, "rgw-go", NodeTimeout(5*time.Minute)),
		Entry("indexless, rejected by radosgw", indexless, "radosgw", NodeTimeout(5*time.Minute)),
	)

	// radosgw's completion fails in its link, once the version's head is
	// written: the meta object stays with the lock's xattr, no record says
	// what was completed, and an instance entry alone names the version.
	DescribeTable("refuses while a version whose link failed names the parts",
		func(ctx SpecContext, kind string) {
			rec, versions := stored(ctx, kind)
			bucket := rec.Info.Bucket.Name
			id, parts, bodies := upload(ctx, bucket)
			objs := partObjects(ctx, rec, key+"."+id)

			_, entity := radosgwDeployment(ctx)
			setRadosgwOptions(ctx, entity, olhInjections[0])
			version := ""
			if kind == never {
				version = "v5"
			}
			failed := complete(ctx, bucket, id, version, parts)
			Expect(failed.status).To(Equal(http.StatusNotFound), "radosgw's completion whose link fails with the injected ENOENT: %s", failed.body)
			removeRadosgwOptions(ctx, entity, olhInjections[0])
			Expect(metaObjects(ctx, rec)).To(ContainElement(metaOID(rec, key, id)), "the meta object the failure left")
			Expect(everLocked(ctx, rec, id)).To(BeTrue(), "the xattr the failure left")

			var unlinked []string
			for _, d := range bucketIndexOf(ctx, bucket).Instance {
				if d.Name == key && d.VersionedEpoch == 0 && d.Instance != "" {
					unlinked = append(unlinked, d.Instance)
				}
			}
			Expect(unlinked).To(HaveLen(1), "the version only an instance entry names")
			versions = append(versions, storedVersion{id: unlinked[0], body: append(bodies[0], bodies[1]...)})
			expectWhole(ctx, bucket, versions)

			err := abort(ctx, bucket, id)
			Expect(statusOf(err)).To(Equal(http.StatusNotFound), "AbortMultipartUpload through rgw-go: %v", err)
			Expect(gcOIDs(gcList(ctx), id)).To(BeEmpty(), "the gc chain under the upload id")
			gcProcess(ctx)
			Expect(partObjects(ctx, rec, key+"."+id)).To(Equal(objs), "the version's parts")
			expectWhole(ctx, bucket, versions)
		},
		Entry("never versioned", never, NodeTimeout(10*time.Minute)),
		Entry("versioned", versioned, NodeTimeout(10*time.Minute)),
	)
})
