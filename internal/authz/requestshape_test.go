package authz_test

import (
	"net/http"
	"net/url"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jhoblitt/rgw-go/internal/authz"
	"github.com/jhoblitt/rgw-go/internal/denc"
	"github.com/jhoblitt/rgw-go/internal/op"
	"github.com/jhoblitt/rgw-go/internal/policy"
	"github.com/jhoblitt/rgw-go/internal/s3"
	"github.com/jhoblitt/rgw-go/internal/tags"
)

// subresources are the query keys the dispatch reads, for any method.
var subresources = []string{
	"acl", "annotation", "append", "attributes", "cors", "delete", "encryption", "layout", "legal-hold", "lifecycle", "list-type",
	"location", "logging", "mdsearch", "notification", "object-lock", "ownershipControls", "partNumber", "policy", "policyStatus",
	"publicAccessBlock", "renameObject", "replication", "requestPayment", "restore", "retention", "select-type", "tagging", "torrent",
	"uploadId", "uploads", "usage", "versionId", "versioning", "website",
}

// The query is the requester's to write, and which op a request is is the
// dispatch's to choose.
var _ = Describe("the keys and the tags of a check", func() {
	setTags := []string{"X-Amz-Tagging", "k=v", "X-Amz-Acl", "public-read", "X-Amz-Server-Side-Encryption", "AES256"}
	form := &op.PostFormConditions{CannedACL: "public-read", Tags: &tags.Set{Tags: []tags.Tag{{Key: "k", Value: "v"}}}}
	write := []policy.Action{policy.S3PutObject, policy.S3PutObjectAcl, policy.S3PutObjectTagging, policy.S3PutObjectRetention}

	for _, rel := range []denc.Release{denc.Squid, denc.Tentacle} {
		DescribeTable("are those of the op the dispatch chooses, whatever query key it does not read stands beside, on "+rel.String(),
			func(method, key, query string, hdr []string, form *op.PostFormConditions, route string, actions []policy.Action) {
				cfg := envConfig(rel)
				request := func(query string) *op.Request {
					r := envRequest(method, "b", key, query, hdr...)
					r.PostForm = form
					return r
				}
				plain := request(query)
				chosen, err := s3.Dispatch(plain, rel)
				Expect(err).NotTo(HaveOccurred())
				Expect(chosen.Name).To(Equal(route))
				walked := 0
				for _, extra := range subresources {
					for _, value := range []string{"", "x"} {
						r := request(query + "&" + url.QueryEscape(extra) + "=" + value)
						if plain.Query.Has(extra) || extra == "uploadId" && method == http.MethodPut {
							// A PUT's uploadId, which the handler reads, makes it a part.
							continue
						}
						if got, err := s3.Dispatch(r, rel); err != nil || got.Name != route {
							continue
						}
						walked++
						for _, a := range actions {
							Expect(authz.CheckKeysOf(cfg, r, a)).To(Equal(authz.CheckKeysOf(cfg, plain, a)), "%s with %s=%s", a, extra, value)
						}
					}
				}
				Expect(walked).To(BeNumerically(">", 10))
			},
			Entry("PutObject", http.MethodPut, "o", "", setTags, nil, "put_obj", write),
			Entry("UploadPart", http.MethodPut, "o", "uploadId=u&partNumber=1", []string{"X-Amz-Tagging", "k=v"}, nil, "put_obj", []policy.Action{policy.S3PutObject}),
			Entry("CopyObject", http.MethodPut, "o", "", append([]string{"X-Amz-Copy-Source", "b/s"}, setTags...), nil, "copy_obj",
				append([]policy.Action{policy.S3GetObject, policy.S3GetObjectVersion}, write...)),
			Entry("CreateMultipartUpload", http.MethodPost, "o", "uploads", setTags, nil, "init_multipart", write),
			Entry("CompleteMultipartUpload", http.MethodPost, "o", "uploadId=u", nil, nil, "complete_multipart", []policy.Action{policy.S3PutObject}),
			Entry("POST object", http.MethodPost, "", "", nil, form, "post_obj", write),
			Entry("ListObjects", http.MethodGet, "", "prefix=p", nil, nil, "list_bucket", []policy.Action{policy.S3ListBucket}),
			Entry("PutObjectTagging", http.MethodPut, "o", "tagging", setTags, nil, "put_obj_tags",
				[]policy.Action{policy.S3PutObjectTagging, policy.S3PutObjectVersionTagging}),
			Entry("PutObjectAcl", http.MethodPut, "o", "acl", setTags, nil, "put_acls", []policy.Action{policy.S3PutObjectAcl, policy.S3PutObjectVersionAcl}),
			Entry("GetObject", http.MethodGet, "o", "", nil, nil, "get_obj", []policy.Action{policy.S3GetObject, policy.S3GetObjectVersion}),
			Entry("DeleteObject", http.MethodDelete, "o", "", nil, nil, "delete_obj", []policy.Action{policy.S3DeleteObject, policy.S3DeleteObjectVersion}),
		)
	}
})
