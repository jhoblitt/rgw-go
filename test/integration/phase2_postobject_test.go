//go:build integration

package integration_test

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	awss3 "github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jhoblitt/rgw-go/internal/meta"
	"github.com/jhoblitt/rgw-go/internal/op"
)

// postUser owns the POST object gate's buckets. Its name and keys are fixed,
// so a run that stopped partway leaves it for the next run to remove first.
const postUser = "postobject-gate"

var postKey = keyPair{access: "POSTGATEEXAMPLEKEY01", secret: "postGateExampleSecret" + strings.Repeat("0", 18) + "1"}

// formBoundary is what parts the fields of the gate's forms.
const formBoundary = "post-object-gate"

// signedForm is a browser's form that uploads file under fields to bucket. A
// policy of k's allows each field whatever its value, signed with Signature
// Version 4.
func signedForm(k keyPair, bucket string, fields map[string]string, file []byte) []byte {
	GinkgoHelper()
	now := time.Now().UTC()
	day := now.Format("20060102")
	fields = maps.Clone(fields)
	maps.Copy(fields, map[string]string{
		"x-amz-algorithm":  "AWS4-HMAC-SHA256",
		"x-amz-credential": k.access + "/" + day + "/us-east-1/s3/aws4_request",
		"x-amz-date":       now.Format("20060102T150405Z"),
	})
	conditions := []any{map[string]string{"bucket": bucket}}
	for name := range fields {
		conditions = append(conditions, []string{"starts-with", "$" + name, ""})
	}
	policy, err := json.Marshal(map[string]any{"expiration": now.Add(time.Hour).Format("2006-01-02T15:04:05Z"), "conditions": conditions})
	Expect(err).NotTo(HaveOccurred())
	fields["policy"] = base64.StdEncoding.EncodeToString(policy)
	sum := []byte("AWS4" + k.secret)
	for _, part := range []string{day, "us-east-1", "s3", "aws4_request", fields["policy"]} {
		mac := hmac.New(sha256.New, sum)
		mac.Write([]byte(part))
		sum = mac.Sum(nil)
	}
	fields["x-amz-signature"] = hex.EncodeToString(sum)

	var b bytes.Buffer
	for _, name := range slices.Sorted(maps.Keys(fields)) {
		fmt.Fprintf(&b, "--%s\r\nContent-Disposition: form-data; name=%q\r\n\r\n%s\r\n", formBoundary, name, fields[name])
	}
	fmt.Fprintf(&b, "--%s\r\nContent-Disposition: form-data; name=\"file\"; filename=\"f\"\r\n\r\n%s\r\n--%s--\r\n", formBoundary, file, formBoundary)
	return b.Bytes()
}

// formType is the Content-Type of a signedForm.
const formType = "multipart/form-data; boundary=" + formBoundary

// postedObject is an object as a gateway serves it.
type postedObject struct {
	size            int
	md5, etag       string
	contentType     string
	metadata        map[string]string
	grants          []string
	tags            map[string]string
	anonymousStatus int
	// checksum is the SHA256 a checksum-mode GET shows.
	checksum, class, redirect string
}

// readPosted is what g serves of bucket's key.
func readPosted(ctx context.Context, g sseGateway, bucket, key string) postedObject {
	GinkgoHelper()
	c := s3At(g.base, postKey)
	out, err := c.GetObject(ctx, &awss3.GetObjectInput{Bucket: aws.String(bucket), Key: aws.String(key), ChecksumMode: types.ChecksumModeEnabled})
	Expect(err).NotTo(HaveOccurred(), "GetObject of %s through %s", key, g.name)
	defer func() { Expect(out.Body.Close()).To(Succeed()) }()
	body, err := io.ReadAll(out.Body)
	Expect(err).NotTo(HaveOccurred(), "reading %s through %s", key, g.name)
	acl, err := c.GetObjectAcl(ctx, &awss3.GetObjectAclInput{Bucket: aws.String(bucket), Key: aws.String(key)})
	Expect(err).NotTo(HaveOccurred(), "GetObjectAcl of %s through %s", key, g.name)
	tagging, err := c.GetObjectTagging(ctx, &awss3.GetObjectTaggingInput{Bucket: aws.String(bucket), Key: aws.String(key)})
	Expect(err).NotTo(HaveOccurred(), "GetObjectTagging of %s through %s", key, g.name)
	o := postedObject{
		size: len(body), md5: md5Hex(body), etag: strings.Trim(aws.ToString(out.ETag), `"`),
		contentType: aws.ToString(out.ContentType), metadata: out.Metadata, tags: map[string]string{},
		checksum: aws.ToString(out.ChecksumSHA256), class: string(out.StorageClass), redirect: aws.ToString(out.WebsiteRedirectLocation),
	}
	for _, grant := range acl.Grants {
		o.grants = append(o.grants, aws.ToString(grant.Grantee.ID)+aws.ToString(grant.Grantee.URI)+" "+string(grant.Permission))
	}
	for _, t := range tagging.TagSet {
		o.tags[aws.ToString(t.Key)] = aws.ToString(t.Value)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, g.base+"/"+bucket+"/"+key, http.NoBody)
	Expect(err).NotTo(HaveOccurred())
	resp, err := rawClient.Do(req)
	Expect(err).NotTo(HaveOccurred())
	Expect(resp.Body.Close()).To(Succeed())
	o.anonymousStatus = resp.StatusCode
	return o
}

// postUsage is what the usage log holds of postUser's POST objects in bucket.
type postUsage struct {
	Category      string `json:"category"`
	BytesSent     uint64 `json:"bytes_sent"`
	BytesReceived uint64 `json:"bytes_received"`
	Ops           uint64 `json:"ops"`
	SuccessfulOps uint64 `json:"successful_ops"`
}

func postUsages(ctx context.Context, g Gomega, bucket string) []postUsage {
	var log struct {
		Entries []struct {
			Buckets []struct {
				Bucket     string      `json:"bucket"`
				Categories []postUsage `json:"categories"`
			} `json:"buckets"`
		} `json:"entries"`
	}
	out, err := radosgwAdmin(ctx, "usage", "show", "--uid", postUser)
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(json.Unmarshal(out, &log)).To(Succeed(), "%s", out)
	var posts []postUsage
	for _, e := range log.Entries {
		for _, b := range e.Buckets {
			for _, c := range b.Categories {
				if b.Bucket == bucket && c.Category == "post_obj" {
					posts = append(posts, c)
				}
			}
		}
	}
	return posts
}

// postedEntry is bucket's index entry of key, as radosgw-admin bi list shows
// it. The key, the write's tag and epoch and the entry's mtime are each
// write's own: they are checked against the head object, whose radosgw-admin
// object stat is head, and left out.
func postedEntry(ctx context.Context, rec *op.BucketRecord, key string, head adminObject) map[string]any {
	GinkgoHelper()
	var entry map[string]any
	Eventually(func(g Gomega) {
		var listed []struct {
			Type  string         `json:"type"`
			Entry map[string]any `json:"entry"`
		}
		out, err := radosgwAdmin(ctx, "bi", "list", "--bucket", rec.Info.Bucket.Name, "--object", key)
		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(json.Unmarshal(out, &listed)).To(Succeed(), "%s", out)
		g.Expect(listed).To(HaveLen(1), "%s", out)
		g.Expect(listed[0].Type).To(Equal("plain"))
		entry = listed[0].Entry
		g.Expect(entry).To(HaveKeyWithValue("pending_map", BeEmpty()), "the ops under way on %s", key)
	}).WithContext(ctx).WithTimeout(10 * time.Second).WithPolling(200 * time.Millisecond).Should(Succeed())

	Expect(entry).To(HaveKeyWithValue("name", key))
	Expect(entry).To(HaveKeyWithValue("tag", head.Tag), "the tag of %s's write", key)
	Expect(entry).To(HaveKeyWithValue("ver", HaveKeyWithValue("epoch", BeNumerically(">", 0))), "the epoch of %s", key)
	about, ok := entry["meta"].(map[string]any)
	Expect(ok).To(BeTrue(), "the entry's meta: %v", entry)
	Expect(about).To(HaveKeyWithValue("size", BeEquivalentTo(head.manifest().ObjSize)), "the stored size of %s", key)
	written, ok := about["mtime"].(string)
	Expect(ok).To(BeTrue(), "the entry's mtime: %v", about)
	mtime, err := time.Parse(time.RFC3339Nano, written)
	Expect(err).NotTo(HaveOccurred())
	Expect(mtime).To(BeTemporally("~", stat(ctx, rec, key).Mtime, time.Second), "the entry's mtime of %s against its head's", key)
	for _, own := range []string{"name", "tag", "ver"} {
		delete(entry, own)
	}
	// Two encoders of one codec need not store one size.
	delete(about, "size")
	delete(about, "mtime")
	return entry
}

// The POST object gate is gate case 6: each gateway stores a browser's form
// that the other reads, and radosgw-admin finds the two objects alike. Its
// encryption rows are the encryption gate's
// (phase2_encryption_test.go).
//
// The rest of the case is shown where the op is tested, on a cluster of either
// release: a form's refusals, its versions, its bounds, quota and anonymous
// owner by internal/op/postobject_integration_test.go; its success fields, its
// signatures and the usage a refused form and a cut one leave, beside a
// radosgw, by internal/s3/postobject_integration_test.go. s3-tests'
// test_post_object_* hold the two gateways to the same forms.
var _ = Describe("the POST object gate", Ordered, ContinueOnFailure, Label("integration", "rgw-go", "phase2", "postobject"), func() {
	var gateways map[string]sseGateway

	BeforeAll(func(ctx SpecContext) {
		DeferCleanup(func(ctx SpecContext) { removeUserFixtures(ctx, postUser) }, NodeTimeout(3*time.Minute))
		removeUserFixtures(ctx, postUser)
		createUser(ctx, postUser, postKey)
		gateways = map[string]sseGateway{
			"radosgw": {name: "radosgw", base: endpoint}, "rgw-go": {name: "rgw-go", base: rgwgoAdminEndpoint()},
		}
	})

	newBucket := func(ctx context.Context) string {
		GinkgoHelper()
		name := randName("post")
		_, err := s3At(endpoint, postKey).CreateBucket(ctx, &awss3.CreateBucketInput{Bucket: aws.String(name)})
		Expect(err).NotTo(HaveOccurred())
		return name
	}
	post := func(ctx context.Context, g sseGateway, bucket string, status int, form []byte) adminResponse {
		GinkgoHelper()
		r, err := sseSend(ctx, g, sseCall{method: http.MethodPost, path: "/" + bucket, body: form, header: headers("Content-Type", formType), unsigned: true})
		Expect(err).NotTo(HaveOccurred())
		Expect(r.status).To(Equal(status), "the form through %s: %s", g.name, r.body)
		return r
	}

	DescribeTable("stores through each gateway an object both read alike",
		func(ctx SpecContext, size int, compressed bool) {
			bucket, file := newBucket(ctx), randBytes(size)
			sum := sha256.Sum256(file)
			checksum := base64.StdEncoding.EncodeToString(sum[:])
			class := ""
			if compressed {
				class = slices.Sorted(maps.Keys(manifest.StorageClasses))[0]
			}
			want := postedObject{
				size: size, md5: md5Hex(file), etag: md5Hex(file), contentType: "text/x-gate",
				metadata: map[string]string{"color": "blue", "note": "two words"}, tags: map[string]string{"team": "gate", "empty": ""},
				grants: []string{postUser + " FULL_CONTROL", "http://acs.amazonaws.com/groups/global/AllUsers READ"}, anonymousStatus: http.StatusOK,
				class: class, redirect: "/elsewhere",
			}
			// Squid's radosgw stores and shows no checksum (docs/differences.md,
			// "A POST policy needs no condition for a checksum field").
			keeps := func(g sseGateway) bool { return g.name == "rgw-go" || manifest.Release != "squid" }
			for _, w := range gateways {
				fields := map[string]string{
					"key": "by-" + w.name, "acl": "public-read", "Content-Type": want.contentType,
					"x-amz-meta-color": "blue", "x-amz-meta-note": "two words",
					"tagging":               "<Tagging><TagSet><Tag><Key>team</Key><Value>gate</Value></Tag><Tag><Key>empty</Key><Value></Value></Tag></TagSet></Tagging>",
					"x-amz-checksum-sha256": checksum, "x-amz-website-redirect-location": want.redirect,
				}
				if compressed {
					fields["x-amz-storage-class"] = class
				}
				answer := post(ctx, w, bucket, http.StatusNoContent, signedForm(postKey, bucket, fields, file))
				Expect(answer.header.Get("ETag")).To(Equal(`"`+want.etag+`"`), "%s's answer", w.name)
				for _, r := range gateways {
					got := readPosted(ctx, r, bucket, "by-"+w.name)
					Expect(got.grants).To(ConsistOf(want.grants), "the ACL %s stored, through %s", w.name, r.name)
					got.grants = want.grants
					want.checksum = ""
					if keeps(w) && keeps(r) {
						want.checksum = checksum
					}
					Expect(got).To(Equal(want), "what %s stored, through %s", w.name, r.name)
				}
			}

			theirs, ours := objectStat(ctx, bucket, "by-radosgw"), objectStat(ctx, bucket, "by-rgw-go")
			if !keeps(gateways["radosgw"]) {
				Expect(ours.Attrs).To(HaveKey(meta.AttrCksum))
				delete(ours.Attrs, meta.AttrCksum)
			}
			Expect(ours.keys()).To(Equal(theirs.keys()), "the attrs object stat shows")
			Expect(ours.Policy).To(MatchJSON(theirs.Policy))
			Expect([]any{ours.Size, ours.ETag}).To(Equal([]any{theirs.Size, theirs.ETag}))
			// The tail tag is each write's own.
			for _, o := range []adminObject{theirs, ours} {
				Expect(o.Attrs).To(HaveKeyWithValue(meta.AttrTailTag, Not(BeEmpty())))
				delete(o.Attrs, meta.AttrTailTag)
			}
			Expect(ours.Attrs).To(Equal(theirs.Attrs))
			layout := func(o adminObject) adminManifest {
				m := o.manifest()
				if m.Prefix != "" {
					Expect(m.Prefix).To(MatchRegexp(prefixShape))
					m.Prefix = ""
				}
				if compressed {
					c := o.compression()
					Expect([]any{c.Type, c.OrigSize}).To(Equal([]any{manifest.StorageClasses[class], uint64(size)}), "%s's compression", o.Name)
					expectBlocksTile(o.Name, c, m.ObjSize)
					m.ObjSize = 0
				}
				return m
			}
			Expect(layout(ours)).To(Equal(layout(theirs)), "the manifest object stat shows")

			rec, err := store.GetBucket(ctx, "", bucket)
			Expect(err).NotTo(HaveOccurred())
			Expect(postedEntry(ctx, rec, "by-rgw-go", ours)).To(Equal(postedEntry(ctx, rec, "by-radosgw", theirs)), "the index entries")
			expectBucketCheckClean(ctx, bucket)
		},
		Entry("of an empty file", 0, false),
		Entry("of one in its head object", 1000, false),
		Entry("of one with a tail", 9*mib, false),
		Entry("of one in a storage class that compresses", 9*mib, true),
	)

	// docs/ceph-upstream-bugs.md, "radosgw lets a public ACL through a block of
	// public ACLs on PutObject's grant headers, CopyObject and
	// CreateMultipartUpload".
	It("stores no public object under a block of public ACLs through rgw-go, where radosgw stores one anyone reads", func(ctx SpecContext) {
		bucket := newBucket(ctx)
		_, err := s3At(endpoint, postKey).PutPublicAccessBlock(ctx, &awss3.PutPublicAccessBlockInput{
			Bucket: aws.String(bucket), PublicAccessBlockConfiguration: &types.PublicAccessBlockConfiguration{BlockPublicAcls: aws.Bool(true)},
		})
		Expect(err).NotTo(HaveOccurred())
		form := func(key string) []byte {
			return signedForm(postKey, bucket, map[string]string{"key": key, "acl": "public-read"}, []byte("data"))
		}
		post(ctx, gateways["rgw-go"], bucket, http.StatusForbidden, form("by-rgw-go"))
		post(ctx, gateways["radosgw"], bucket, http.StatusNoContent, form("by-radosgw"))
		Expect(readPosted(ctx, gateways["radosgw"], bucket, "by-radosgw").anonymousStatus).To(Equal(http.StatusOK))
		Expect(bucketList(ctx, bucket)).To(And(HaveLen(1), HaveKey("by-radosgw")))
	})

	// docs/ceph-upstream-bugs.md, "radosgw's usage log counts no byte of a
	// POST object's body".
	It("logs each form's usage, rgw-go's with the bytes of its body and radosgw's with none", func(ctx SpecContext) {
		for name, g := range gateways {
			bucket := newBucket(ctx)
			form := signedForm(postKey, bucket, map[string]string{"key": "k", "success_action_status": "201"}, randBytes(1000))
			answer := post(ctx, g, bucket, http.StatusCreated, form)
			Expect(answer.body).NotTo(BeEmpty())
			want := postUsage{Category: "post_obj", Ops: 1, SuccessfulOps: 1, BytesSent: uint64(len(answer.body))}
			if name == "rgw-go" {
				want.BytesReceived = uint64(len(form))
			}
			Eventually(func(gm Gomega) []postUsage { return postUsages(ctx, gm, bucket) }).WithContext(ctx).WithTimeout(15*time.Second).
				WithPolling(500*time.Millisecond).Should(Equal([]postUsage{want}), "through %s", name)
		}
	})
})

// The entries of docs/differences.md that a POST object's answers rest on
// beside a PutObject's.
const (
	diffPostCase    = "A POST object's encryption fields are read in any case"
	diffPostMessage = "A POST object's refusal says why"
)

// postRow is an sseRow a POST object asks as: in its form's fields, its
// request's headers, or its query.
type postRow struct {
	sseRow
	fields map[string]string
	want   sseWant
}

// postAnswers is what a POST object is answered where another write is
// answered w: 204 for a write that is stored, and from radosgw no message with
// a refusal of the first table.
func postAnswers(w sseWant) sseWant {
	of := func(o sseOutcome, radosgw bool) sseOutcome {
		if o.answer.Status == http.StatusOK {
			o.answer.Status = http.StatusNoContent
		}
		if radosgw && o.needs != anyTransport {
			o.answer.Message = "" // diffPostMessage
		}
		return o
	}
	w.radosgw, w.rgwgo = of(w.radosgw, true), of(w.rgwgo, false)
	if w.squid != nil {
		squid := of(*w.squid, true)
		w.squid = &squid
	}
	return w
}

// postRows are the encryption gate's rows as a POST object asks them: by its
// fields, by its headers, and by its query, which radosgw reads of a POST
// object no more than of a CreateMultipartUpload; and those a form alone has.
func postRows() []postRow {
	var rows []postRow
	for _, r := range slices.Concat(askingRows(), defaultRows(), queryRows(), refusedRows(), policyRows()) {
		if r.sigV2 {
			continue // of a request's Authorization, which a form has none of
		}
		want := r.put
		if r.query != "" {
			want = r.create
		}
		inHeaders := r
		if len(r.header) > 0 {
			inHeaders.what += " in the headers"
			inFields := r
			inFields.header = nil
			rows = append(rows, postRow{sseRow: inFields, fields: r.header, want: postAnswers(want)})
		}
		rows = append(rows, postRow{sseRow: inHeaders, want: postAnswers(want)})
	}
	formOnly := func(what string, want sseWant, header, fields map[string]string, diffs ...string) postRow {
		return postRow{what: what, bucket: noDefault, header: header, diffs: diffs, fields: fields, want: postAnswers(want)}
	}
	aes := headers(sseAlgorithm, "AES256")
	rows = append(rows,
		formOnly("AES256 in a field in mixed case", answersDiffer(sseStored, sseNoVault), nil,
			headers("X-Amz-Server-Side-Encryption", "AES256"), diffPostCase),
		formOnly("AES256 in a header and no value in a field", answersDiffer(sseStored, sseNoVault), aes, headers(sseAlgorithm, ""), diffPostCase),
		formOnly("AES256 in a field and aws:kms in a header", bothAnswer(sseNoVault), headers(sseAlgorithm, "aws:kms"), aes),
	)
	for i, r := range rows {
		theirs, ours := r.want.radosgw.answer, r.want.rgwgo.answer
		if theirs.Code == ours.Code && theirs.Message != ours.Message {
			rows[i].diffs = append(slices.Clone(r.diffs), diffPostMessage)
		}
	}
	return rows
}

// postWrites are r's forms: one through each gateway over TLS and one over
// plain HTTP, each for a key of its own.
func (r postRow) postWrites(gateways []sseGateway, b *sseBucket, stranger keyPair, tag string) []*sseWrite {
	GinkgoHelper()
	key := sseKey
	if r.stranger {
		key = stranger
	}
	h := maps.Clone(r.header)
	if h == nil {
		h = map[string]string{}
	}
	h["Content-Type"] = formType
	var ws []*sseWrite
	for _, g := range gateways {
		for _, tls := range []bool{true, false} {
			name := fmt.Sprintf("%s-%s-post-tls-%t", tag, g.name, tls)
			fields := map[string]string{"key": name}
			maps.Copy(fields, r.fields)
			ws = append(ws, &sseWrite{
				op: "POST object", gateway: g, want: r.want.of(g, tls), left: func() { b.objects = append(b.objects, name) },
				call: sseCall{
					method: http.MethodPost, path: "/" + b.name, query: r.query, header: h,
					body: signedForm(key, b.name, fields, sseData), unsigned: true, tls: tls,
				},
			})
		}
	}
	return ws
}
