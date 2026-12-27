package authz_test

import (
	"net/http"
	"net/url"
	"slices"
	"strings"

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

// What a write may send for its ACL, its tags and its encryption, by its headers or
// its form, and the checks it may make for them.
var (
	writeHeaders = []string{"X-Amz-Tagging", "k=v", "X-Amz-Acl", "public-read", "X-Amz-Server-Side-Encryption", "AES256"}
	writeForm    = &op.PostFormConditions{CannedACL: "public-read", Tags: &tags.Set{Tags: []tags.Tag{{Key: "k", Value: "v"}}}}
	writeChecks  = []policy.Action{policy.S3PutObject, policy.S3PutObjectAcl, policy.S3PutObjectTagging, policy.S3PutObjectRetention}
)

// The query is the requester's to write, and which op a request is is the
// dispatch's to choose.
var _ = Describe("the keys and the tags of a check", func() {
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
			Entry("PutObject", http.MethodPut, "o", "", writeHeaders, nil, "put_obj", writeChecks),
			Entry("UploadPart", http.MethodPut, "o", "uploadId=u&partNumber=1", []string{"X-Amz-Tagging", "k=v"}, nil, "put_obj", []policy.Action{policy.S3PutObject}),
			Entry("CopyObject", http.MethodPut, "o", "", append([]string{"X-Amz-Copy-Source", "b/s"}, writeHeaders...), nil, "copy_obj",
				append([]policy.Action{policy.S3GetObject, policy.S3GetObjectVersion}, writeChecks...)),
			Entry("CreateMultipartUpload", http.MethodPost, "o", "uploads", writeHeaders, nil, "init_multipart", writeChecks),
			Entry("CompleteMultipartUpload", http.MethodPost, "o", "uploadId=u", nil, nil, "complete_multipart", []policy.Action{policy.S3PutObject}),
			Entry("POST object", http.MethodPost, "", "", nil, writeForm, "post_obj", writeChecks),
			Entry("ListObjects", http.MethodGet, "", "prefix=p", nil, nil, "list_bucket", []policy.Action{policy.S3ListBucket}),
			Entry("PutObjectTagging", http.MethodPut, "o", "tagging", writeHeaders, nil, "put_obj_tags",
				[]policy.Action{policy.S3PutObjectTagging, policy.S3PutObjectVersionTagging}),
			Entry("PutObjectAcl", http.MethodPut, "o", "acl", writeHeaders, nil, "put_acls", []policy.Action{policy.S3PutObjectAcl, policy.S3PutObjectVersionAcl}),
			Entry("GetObject", http.MethodGet, "o", "", nil, nil, "get_obj", []policy.Action{policy.S3GetObject, policy.S3GetObjectVersion}),
			Entry("HeadObject", http.MethodHead, "o", "", nil, nil, "get_obj", []policy.Action{policy.S3GetObject, policy.S3GetObjectVersion}),
			Entry("DeleteObject", http.MethodDelete, "o", "", nil, nil, "delete_obj", []policy.Action{policy.S3DeleteObject, policy.S3DeleteObjectVersion}),
		)

		// Any request may send any header, and a key's value is the request's to
		// choose only for the op that acts on the header.
		DescribeTable("take nothing from a header the op does not read, on "+rel.String(),
			func(method, key, query, route string, form *op.PostFormConditions, reads []string, actions ...policy.Action) {
				cfg := envConfig(rel)
				request := func(hdr ...string) *op.Request {
					r := envRequest(method, "b", key, query, hdr...)
					r.PostForm = form
					r.AuthRoute = op.RouteSigV4Header
					return r
				}
				headers := []string{
					"X-Amz-Server-Side-Encryption", "AES256", "X-Amz-Server-Side-Encryption-Aws-Kms-Key-Id", "id",
					"X-Amz-Server-Side-Encryption-Customer-Algorithm", "AES256", "X-Amz-Tagging", "k=v", "X-Amz-Tagging-Directive", "REPLACE",
					"X-Amz-Metadata-Directive", "REPLACE", "X-Amz-Acl", "public-read", "X-Amz-Grant-Read", `id="bob"`,
				}
				var sent []string
				for i := 0; i < len(headers); i += 2 {
					if !slices.ContainsFunc(reads, func(p string) bool { return strings.HasPrefix(headers[i], p) }) {
						sent = append(sent, headers[i], headers[i+1])
					}
				}
				Expect(sent).NotTo(BeEmpty())
				for _, source := range []string{"/src/k", "src/k?versionId=v"} {
					with := request(append([]string{"X-Amz-Copy-Source", source}, sent...)...)
					chosen, err := s3.Dispatch(with, rel)
					Expect(err).NotTo(HaveOccurred())
					Expect(chosen.Name).To(Equal(route))
					for _, a := range actions {
						Expect(authz.CheckKeysOf(cfg, with, a)).To(Equal(authz.CheckKeysOf(cfg, request(), a)), a.String())
					}
				}
			},
			Entry("GetObject", http.MethodGet, "o", "", "get_obj", nil, nil, policy.S3GetObject, policy.S3GetObjectVersion),
			Entry("HeadObject", http.MethodHead, "o", "", "get_obj", nil, nil, policy.S3GetObject, policy.S3GetObjectVersion),
			Entry("GetObjectTagging", http.MethodGet, "o", "tagging", "get_obj_tags", nil, nil, policy.S3GetObjectTagging),
			Entry("DeleteObject", http.MethodDelete, "o", "", "delete_obj", nil, nil, policy.S3DeleteObject, policy.S3DeleteObjectVersion),
			Entry("ListObjects", http.MethodGet, "", "", "list_bucket", nil, nil, policy.S3ListBucket),
			Entry("UploadPartCopy", http.MethodPut, "o", "uploadId=u&partNumber=1", "put_obj", nil,
				[]string{"X-Amz-Server-Side-Encryption", "X-Amz-Tagging"}, policy.S3PutObject, policy.S3GetObject, policy.S3GetObjectVersion),
			Entry("CreateMultipartUpload", http.MethodPost, "o", "uploads", "init_multipart", nil,
				[]string{"X-Amz-Server-Side-Encryption", "X-Amz-Tagging", "X-Amz-Acl", "X-Amz-Grant"}, policy.S3PutObject, policy.S3PutObjectTagging),
			Entry("CompleteMultipartUpload", http.MethodPost, "o", "uploadId=u", "complete_multipart", nil,
				[]string{"X-Amz-Server-Side-Encryption"}, policy.S3PutObject),
			Entry("POST object", http.MethodPost, "", "", "post_obj", writeForm,
				[]string{"X-Amz-Server-Side-Encryption", "X-Amz-Acl", "X-Amz-Grant"}, policy.S3PutObject, policy.S3PutObjectTagging),
		)
	}
})
