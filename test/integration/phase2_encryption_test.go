//go:build integration

package integration_test

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/md5"  //nolint:gosec // Content-MD5 is an MD5, not a security control
	"crypto/sha1" //nolint:gosec // SigV2 signs with HMAC-SHA1
	"encoding/base64"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	awss3 "github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"golang.org/x/sync/errgroup"

	"github.com/jhoblitt/rgw-go/internal/meta"
	"github.com/jhoblitt/rgw-go/internal/op"
	"github.com/jhoblitt/rgw-go/internal/radosclient"
	"github.com/jhoblitt/rgw-go/internal/testutil/signtest"
)

// sseUser owns the encryption gate's buckets. Its name and keys are fixed, so
// a run that stopped partway leaves it for the next run to remove first.
const sseUser = "encryption-gate"

var sseKey = keyPair{access: "SSEGATEEXAMPLEKEY001", secret: "sseGateExampleSecret" + strings.Repeat("0", 19) + "1"}

// The names a write asks for encryption by.
const (
	sseAlgorithm = "x-amz-server-side-encryption"
	sseKeyID     = sseAlgorithm + "-aws-kms-key-id"
	sseBucketKey = sseAlgorithm + "-bucket-key-enabled"
	sseContext   = sseAlgorithm + "-context"
)

// sseSideBySide is how many requests, or buckets, the gate has under way at
// once.
const sseSideBySide = 16

// sseData is the body of every object and part the gate writes.
var sseData = []byte("twenty-two bytes long.")

// sseGateway is one gateway as the encryption gate reaches it.
type sseGateway struct{ name, base string }

// sseCall is a request the gate builds by hand: an SDK sends no encryption
// header without a value, no default without an algorithm, and none of a
// query's names.
type sseCall struct {
	key                 keyPair
	method, path, query string
	header              map[string]string
	body                []byte
	sigV2               bool
	// unsigned sends the request with no signature, as a form is sent.
	unsigned bool
	// tls has the request pass for one that came over TLS, to a proxy that
	// says so.
	tls bool
}

// sseSignV2 signs req in its Authorization header with SigV2, whose string to
// sign holds every x-amz- header and, of the query, the sub-resources alone.
func sseSignV2(req *http.Request, k keyPair) {
	req.Header.Set("Date", time.Now().UTC().Format(http.TimeFormat))
	amz := map[string]string{}
	for name, vs := range req.Header {
		if lower := strings.ToLower(name); strings.HasPrefix(lower, "x-amz-") {
			amz[lower] = strings.Join(vs, ",")
		}
	}
	var sts strings.Builder
	for _, v := range []string{req.Method, req.Header.Get("Content-Md5"), req.Header.Get("Content-Type"), req.Header.Get("Date")} {
		sts.WriteString(v + "\n")
	}
	for _, name := range slices.Sorted(maps.Keys(amz)) {
		sts.WriteString(name + ":" + amz[name] + "\n")
	}
	sts.WriteString(req.URL.Path)
	sep := "?"
	query := req.URL.Query()
	for _, name := range []string{"partNumber", "uploadId", "uploads"} {
		if !query.Has(name) {
			continue
		}
		sts.WriteString(sep + name)
		if v := query.Get(name); v != "" {
			sts.WriteString("=" + v)
		}
		sep = "&"
	}
	mac := hmac.New(sha1.New, []byte(k.secret))
	mac.Write([]byte(sts.String()))
	req.Header.Set("Authorization", "AWS "+k.access+":"+base64.StdEncoding.EncodeToString(mac.Sum(nil)))
}

// sseSend sends c to g.
func sseSend(ctx context.Context, g sseGateway, c sseCall) (adminResponse, error) {
	target := g.base + c.path
	if c.query != "" {
		target += "?" + c.query
	}
	what := c.method + " " + c.path + "?" + c.query + " on " + g.name
	var rd io.Reader = http.NoBody
	if len(c.body) > 0 {
		rd = bytes.NewReader(c.body)
	}
	req, err := http.NewRequestWithContext(ctx, c.method, target, rd)
	if err != nil {
		return adminResponse{}, fmt.Errorf("building %s: %w", what, err)
	}
	for name, v := range c.header {
		req.Header.Set(name, v)
	}
	switch {
	case c.unsigned:
	case c.sigV2:
		sseSignV2(req, c.key)
	default:
		req.Header.Set("X-Amz-Content-Sha256", unsignedPayloadHash)
		if err = signtest.Sign(ctx, req, c.key.creds(), unsignedPayloadHash, "us-east-1"); err != nil {
			return adminResponse{}, fmt.Errorf("signing %s: %w", what, err)
		}
	}
	if c.tls {
		// Unsigned, as the proxy that adds it cannot sign.
		req.Header.Set("X-Forwarded-Proto", "https")
	}
	resp, err := rawClient.Do(req)
	if err != nil {
		return adminResponse{}, fmt.Errorf("%s: %w", what, err)
	}
	b, err := io.ReadAll(resp.Body)
	if err = errors.Join(err, resp.Body.Close()); err != nil {
		return adminResponse{}, fmt.Errorf("reading %s: %w", what, err)
	}
	return adminResponse{status: resp.StatusCode, header: resp.Header, body: b}, nil
}

// sseMust is sseSend of a request the gate's fixtures rest on, which must
// succeed.
func sseMust(ctx context.Context, g sseGateway, c sseCall) (adminResponse, error) {
	c.key = sseKey
	r, err := sseSend(ctx, g, c)
	if err == nil && r.status/100 != 2 {
		err = fmt.Errorf("%s %s?%s on %s: %d %s", c.method, c.path, c.query, g.name, r.status, r.body)
	}
	return r, err
}

// sseAnswer is what the gate compares an answer by. Code and Message are
// those of an error document, in a 200's body too: a CopyObject may fail once
// its 200 is sent. Encryption is the x-amz-server-side-encryption header, by
// which an answer claims that what it stored is encrypted: the gate wants it
// empty throughout, as without a key server nothing it writes is.
type sseAnswer struct {
	Status        int
	Code, Message string
	Encryption    string
}

func sseAnswerOf(r adminResponse) sseAnswer {
	a := sseAnswer{Status: r.status, Encryption: strings.Join(r.header.Values(sseAlgorithm), ",")}
	var e struct {
		XMLName xml.Name `xml:"Error"`
		Code    string   `xml:"Code"`
		Message string   `xml:"Message"`
	}
	if xml.Unmarshal(r.body, &e) == nil {
		a.Code, a.Message = e.Code, e.Message
	}
	return a
}

func (a sseAnswer) String() string {
	s := fmt.Sprintf("%d %s %q", a.Status, a.Code, a.Message)
	if a.Encryption != "" {
		s += " claiming " + a.Encryption
	}
	return s
}

// sseTransport is which releases refuse an answer's request first when it
// comes over plain HTTP, for rgw_crypt_require_ssl: none, both, or v19.2.7.
type sseTransport int

const (
	anyTransport sseTransport = iota
	needsTLS
	needsTLSOnSquid
)

// sseOutcome is a row of the first table of docs/exclusions.md's "What radosgw
// answers without a key server": the answer over TLS, and whom plain HTTP
// gives 400 InvalidRequest with no message instead.
type sseOutcome struct {
	answer sseAnswer
	needs  sseTransport
}

func (o sseOutcome) over(tls bool) sseAnswer {
	if !tls && (o.needs == needsTLS || o.needs == needsTLSOnSquid && manifest.Release == "squid") {
		return sseAnswer{Status: http.StatusBadRequest, Code: "InvalidRequest"}
	}
	return o.answer
}

func sseInvalid(message string) sseAnswer {
	return sseAnswer{Status: http.StatusBadRequest, Code: "InvalidArgument", Message: message}
}

// sseBadContext is the refusal of an encryption context radosgw cannot read.
func sseBadContext(message string) sseOutcome {
	return sseOutcome{sseAnswer{Status: http.StatusBadRequest, Code: "InvalidRequest", Message: message}, needsTLS}
}

// The key ids the gate's writes and its buckets' defaults name.
const (
	sseAskedKey   = "asked-key"
	sseDefaultKey = "default-key"
)

const sseAlgorithmMessage = "Server Side Encryption with KMS managed key requires HTTP header x-amz-server-side-encryption : aws:kms or AES256"

// The table's answers, and 403, which its writes get from a bucket that does
// not admit them.
var (
	sseStored       = sseOutcome{answer: sseAnswer{Status: http.StatusOK}}
	sseDenied       = sseOutcome{answer: sseAnswer{Status: http.StatusForbidden, Code: "AccessDenied"}}
	sseNoVault      = sseOutcome{sseInvalid(""), needsTLSOnSquid}
	sseNoKeyID      = sseOutcome{sseInvalid("Server Side Encryption with KMS managed key requires HTTP header " + sseKeyID), needsTLS}
	sseNoKMS        = sseOutcome{sseInvalid("Failed to retrieve the actual key, kms-keyid: " + sseAskedKey), needsTLS}
	sseNoDefaultKMS = sseOutcome{sseInvalid("Failed to retrieve the actual key, kms-keyid: " + sseDefaultKey), needsTLS}
	sseUnknown      = sseOutcome{sseInvalid(sseAlgorithmMessage), needsTLSOnSquid}
	sseNotBase64    = sseBadContext("bad context: attempt to decode a value not in base64 char set")
	sseNotJSON      = sseBadContext("bad context: did not consume all of input: @ 1")
	sseNoObject     = sseBadContext("context: internal error adding defaults")
	sseHoldsNumber  = sseBadContext("context: can't make canonical")

	sseUndecodable     = sseOutcome{answer: sseInvalid("Server side error - can't decode bucket_encryption_conf")}
	sseKeyIDAlone      = sseOutcome{answer: sseInvalid("incomplete rest sse parms: " + sseKeyID + " not valid without kms")}
	sseBucketKeyAlone  = sseOutcome{answer: sseInvalid("incomplete rest sse parms: " + sseBucketKey + " not valid without kms")}
	sseContextAlone    = sseOutcome{answer: sseInvalid("incomplete rest sse parms: " + sseContext + " not valid without kms")}
	sseKMSBesideAES256 = sseOutcome{answer: sseInvalid("algorithm <AES256> but got sse-kms attributes")}
	sseKMSBesideDSSE   = sseOutcome{answer: sseInvalid("algorithm <aws:kms:dsse> but got sse-kms attributes")}

	// sseEmpty is rgw-go's refusal of an algorithm with no value, which
	// radosgw stores, and sseCompletion that of a completion that names an
	// encryption, which radosgw completes.
	sseEmpty      = sseOutcome{answer: sseInvalid(sseAlgorithmMessage)}
	sseCompletion = sseAnswer{Status: http.StatusNotImplemented, Code: "NotImplemented"}
)

// The entries of docs/differences.md that answers of rgw-go's rest on where
// they are not the table's.
const (
	diffEmptyName   = "A write that sends `x-amz-server-side-encryption`, its KMS key id or an SSE-C header with no value is refused 400"
	diffCopyNames   = "A CopyObject that names an encryption is refused as a PutObject is"
	diffCopyDefault = "A CopyObject into a bucket with a default encryption is refused as a PutObject is"
	diffCopyKeys    = "A copy's encryption headers are condition keys"
	diffPartNames   = "A part that names an algorithm is refused when its upload is not encrypted"
	diffPartKeys    = "A part's encryption condition keys leave out the bucket's default encryption"
	diffKeyDefault  = "A default with a KMS key id and no algorithm is taken for aws:kms"
	diffQuery       = "Encryption named in the query of a write whose query radosgw ignores is refused"
	diffSigV2       = "A SigV2 request's unsigned query meta and encryption settings are not read"
	diffAuthorize   = "PutObject and CopyObject authorize a request before they read what the store holds for it"
	diffMultipart   = "The multipart routes authorize a request before they read what the store holds for it"
)

// sseWant is what each gateway answers one op of a row.
type sseWant struct {
	radosgw, rgwgo sseOutcome
	// squid is v19.2.7's radosgw's answer where it is not v20.2.4's.
	squid *sseOutcome
}

func bothAnswer(o sseOutcome) sseWant { return sseWant{radosgw: o, rgwgo: o} }

func answersDiffer(radosgw, rgwgo sseOutcome) sseWant { return sseWant{radosgw: radosgw, rgwgo: rgwgo} }

// copyAnswers is a CopyObject's: v20.2.4's radosgw's and rgw-go's. v19.2.7's
// reads no encryption header and no default, and stores the copy.
func copyAnswers(tentacle, rgwgo sseOutcome) sseWant {
	return sseWant{radosgw: tentacle, rgwgo: rgwgo, squid: &sseStored}
}

func (w sseWant) of(g sseGateway, tls bool) sseAnswer {
	switch {
	case g.name == "rgw-go":
		return w.rgwgo.over(tls)
	case w.squid != nil && manifest.Release == "squid":
		return w.squid.over(tls)
	default:
		return w.radosgw.over(tls)
	}
}

// sseRow is a way of asking for encryption, by header, by query or through a
// bucket's default, and each op's answers to it. create is
// CreateMultipartUpload's, and part both UploadPart's and UploadPartCopy's,
// into an upload that began before its bucket had a default or a policy.
type sseRow struct {
	what   string
	bucket string
	header map[string]string
	query  string
	// sigV2 signs the row's requests with SigV2 in their headers, and
	// stranger has a user the bucket admits to nothing send them.
	sigV2, stranger         bool
	put, create, part, copy sseWant
	// diffs name the entries that the differences between the two gateways
	// rest on.
	diffs []string
}

// alike reports whether r's gateways answer each op alike on the suite's
// release.
func (r sseRow) alike() bool {
	radosgw, rgwgo := sseGateway{name: "radosgw"}, sseGateway{name: "rgw-go"}
	return !slices.ContainsFunc([]sseWant{r.put, r.create, r.part, r.copy}, func(w sseWant) bool {
		return w.of(radosgw, true) != w.of(rgwgo, true) || w.of(radosgw, false) != w.of(rgwgo, false)
	})
}

// sseBucketSpec is a bucket the rows write to: its default as a Rule's
// content, or as the attr's bytes where no gateway stores it, and whether its
// policy requires an encryption.
type sseBucketSpec struct {
	rule  string
	attr  []byte
	denys bool
}

func sseDefault(content string) string {
	return "<ApplyServerSideEncryptionByDefault>" + content + "</ApplyServerSideEncryptionByDefault>"
}

const (
	sseBucketKeyOn = "<BucketKeyEnabled>true</BucketKeyEnabled>"
	sseKeyElement  = "<KMSMasterKeyID>" + sseDefaultKey + "</KMSMasterKeyID>"
	sseAES256      = "<SSEAlgorithm>AES256</SSEAlgorithm>"
	sseKMS         = "<SSEAlgorithm>aws:kms</SSEAlgorithm>"
)

// The buckets of the gate's rows, by what is in them.
const (
	noDefault       = "no default"
	aes256          = "a default of AES256"
	aes256BucketKey = "a default of AES256 with a bucket key"
	aes256KeyID     = "a default of AES256 with a key id"
	kms             = "a default of aws:kms"
	kmsKeyID        = "a default of aws:kms with a key id"
	kmsBucketKey    = "a default of aws:kms with a key id and a bucket key"
	dsse            = "a default of aws:kms:dsse"
	bucketKeyAlone  = "a default of a bucket key alone"
	keyIDAlone      = "a default of a key id alone"
	emptyDefault    = "a default that holds nothing"
	undecodable     = "a default that does not decode"

	requiring = " under a policy that requires an encryption"
)

func sseBucketSpecs() map[string]sseBucketSpec {
	return map[string]sseBucketSpec{
		noDefault:       {},
		aes256:          {rule: sseDefault(sseAES256)},
		aes256BucketKey: {rule: sseDefault(sseAES256) + sseBucketKeyOn},
		aes256KeyID:     {rule: sseDefault(sseAES256 + sseKeyElement)},
		kms:             {rule: sseDefault(sseKMS)},
		kmsKeyID:        {rule: sseDefault(sseKMS + sseKeyElement)},
		kmsBucketKey:    {rule: sseDefault(sseKMS+sseKeyElement) + sseBucketKeyOn},
		dsse:            {rule: sseDefault("<SSEAlgorithm>aws:kms:dsse</SSEAlgorithm>")},
		bucketKeyAlone:  {rule: sseBucketKeyOn},
		keyIDAlone:      {rule: sseDefault(sseKeyElement)},
		emptyDefault:    {rule: sseDefault("")},
		// A struct header that says nine bytes follow, and none does.
		undecodable: {attr: []byte{1, 1, 9, 0, 0, 0}},

		noDefault + requiring:  {denys: true},
		aes256 + requiring:     {rule: sseDefault(sseAES256), denys: true},
		kmsKeyID + requiring:   {rule: sseDefault(sseKMS + sseKeyElement), denys: true},
		keyIDAlone + requiring: {rule: sseDefault(sseKeyElement), denys: true},
	}
}

// sseBucket is a bucket of an sseBucketSpec with an upload of sseUploadKey in
// it that names no encryption, and what the rows have left there so far.
type sseBucket struct {
	name, upload     string
	objects, uploads []string
	parts            []int32
}

const (
	sseUploadKey = "upload"
	sseSourceKey = "source"
)

// sseEach runs f for each of items side by side and requires all to succeed.
func sseEach[T any](ctx context.Context, items []T, f func(context.Context, T) error) {
	GinkgoHelper()
	eg, ctx := errgroup.WithContext(ctx)
	eg.SetLimit(sseSideBySide)
	for _, item := range items {
		eg.Go(func() error { return f(ctx, item) })
	}
	Expect(eg.Wait()).To(Succeed())
}

// sseAtOnce runs fs side by side, each of which may assert, and ends the node
// if one failed.
func sseAtOnce(fs ...func()) {
	GinkgoHelper()
	done := make([]bool, len(fs))
	var wg sync.WaitGroup
	for i, f := range fs {
		wg.Go(func() {
			defer GinkgoRecover()
			f()
			done[i] = true
		})
	}
	wg.Wait()
	Expect(done).NotTo(ContainElement(false), "one of the steps run side by side failed")
}

// sseRemoveBuckets removes every bucket c's user owns with what it holds,
// side by side. A radosgw-admin user rm would purge them one after another,
// and on Tentacle might hang in any of them (purgeBucket).
func sseRemoveBuckets(ctx context.Context, c *awss3.Client) {
	GinkgoHelper()
	owned, err := c.ListBuckets(ctx, &awss3.ListBucketsInput{})
	Expect(err).NotTo(HaveOccurred())
	sseEach(ctx, owned.Buckets, func(ctx context.Context, b types.Bucket) error {
		objs, err := c.ListObjectsV2(ctx, &awss3.ListObjectsV2Input{Bucket: b.Name})
		if err != nil {
			return err
		}
		for _, o := range objs.Contents {
			if _, err = c.DeleteObject(ctx, &awss3.DeleteObjectInput{Bucket: b.Name, Key: o.Key}); err != nil {
				return err
			}
		}
		ups, err := c.ListMultipartUploads(ctx, &awss3.ListMultipartUploadsInput{Bucket: b.Name})
		if err != nil {
			return err
		}
		for _, u := range ups.Uploads {
			if _, err = c.AbortMultipartUpload(ctx, &awss3.AbortMultipartUploadInput{Bucket: b.Name, Key: u.Key, UploadId: u.UploadId}); err != nil {
				return err
			}
		}
		_, err = c.DeleteBucket(ctx, &awss3.DeleteBucketInput{Bucket: b.Name})
		return err
	})
}

// sseRequirePolicy denies every write to bucket whose policy environment holds
// no x-amz-server-side-encryption.
func sseRequirePolicy(bucket string) []byte {
	return fmt.Appendf(nil, `{"Version":"2012-10-17","Statement":[{"Effect":"Deny","Principal":"*","Action":"s3:PutObject",`+
		`"Resource":"arn:aws:s3:::%s/*","Condition":{"Null":{"s3:x-amz-server-side-encryption":"true"}}}]}`, bucket)
}

// sseBegin creates a bucket through g and an upload of key in it that names no
// encryption.
func sseBegin(ctx context.Context, g sseGateway, key string) (*sseBucket, error) {
	b := &sseBucket{name: randName("sse")}
	if _, err := sseMust(ctx, g, sseCall{method: http.MethodPut, path: "/" + b.name}); err != nil {
		return nil, err
	}
	r, err := sseMust(ctx, g, sseCall{method: http.MethodPost, path: "/" + b.name + "/" + key, query: "uploads="})
	if err != nil {
		return nil, err
	}
	var up struct {
		UploadID string `xml:"UploadId"`
	}
	if err := xml.Unmarshal(r.body, &up); err != nil || up.UploadID == "" {
		return nil, fmt.Errorf("no upload id in %s: %w", r.body, err)
	}
	b.upload = up.UploadID
	return b, nil
}

// sseConfigure puts s on b through g, or its attr through the suite's own
// store, which notifies both gateways as it writes.
func sseConfigure(ctx context.Context, g sseGateway, b *sseBucket, s sseBucketSpec) error {
	if s.rule != "" {
		doc := `<ServerSideEncryptionConfiguration xmlns="http://s3.amazonaws.com/doc/2006-03-01/"><Rule>` + s.rule +
			`</Rule></ServerSideEncryptionConfiguration>`
		sum := md5.Sum([]byte(doc)) //nolint:gosec // see the import
		if _, err := sseMust(ctx, g, sseCall{
			method: http.MethodPut, path: "/" + b.name, query: "encryption=", body: []byte(doc),
			header: map[string]string{"Content-MD5": base64.StdEncoding.EncodeToString(sum[:])},
		}); err != nil {
			return err
		}
	}
	if s.attr != nil {
		rec, err := store.GetBucket(ctx, "", b.name)
		if err != nil {
			return err
		}
		if err = store.PutBucketAttrs(ctx, rec, map[string][]byte{op.AttrBucketEncryption: s.attr}, nil); err != nil {
			return err
		}
	}
	if s.denys {
		_, err := sseMust(ctx, g, sseCall{method: http.MethodPut, path: "/" + b.name, query: "policy=", body: sseRequirePolicy(b.name)})
		return err
	}
	return nil
}

// sseWrite is one request of a row: the op as one gateway is to answer it.
type sseWrite struct {
	op      string
	gateway sseGateway
	call    sseCall
	want    sseAnswer
	// got is the answer, and left records in the row's bucket what a 200
	// leaves there.
	got  sseAnswer
	left func()
}

// sseWrites are r's requests: each op through each gateway, over TLS and over
// plain HTTP, each to a key or a part number of its own.
func (r sseRow) sseWrites(gateways []sseGateway, b *sseBucket, source string, stranger keyPair, tag string) []*sseWrite {
	key := sseKey
	if r.stranger {
		key = stranger
	}
	with := func(more map[string]string) map[string]string {
		h := maps.Clone(r.header)
		if h == nil {
			h = map[string]string{}
		}
		maps.Copy(h, more)
		return h
	}
	query := func(q string) string { return strings.Trim(q+"&"+r.query, "&") }
	copied := with(map[string]string{"x-amz-copy-source": source})
	var ws []*sseWrite
	for _, g := range gateways {
		for _, tls := range []bool{true, false} {
			add := func(what string, want sseWant, method, name, q string, h map[string]string, body []byte, left func()) {
				ws = append(ws, &sseWrite{op: what, gateway: g, want: want.of(g, tls), left: left, call: sseCall{
					key: key, method: method, path: "/" + b.name + "/" + name, query: query(q), header: h, body: body, sigV2: r.sigV2, tls: tls,
				}})
			}
			object := func(what string) string { return fmt.Sprintf("%s-%s-%s-tls-%t", tag, g.name, what, tls) }
			part := func(what string, h map[string]string, body []byte) {
				b.parts = append(b.parts, 0)
				n := len(b.parts)
				add(what, r.part, http.MethodPut, sseUploadKey, "partNumber="+strconv.Itoa(n)+"&uploadId="+url.QueryEscape(b.upload), h, body,
					func() { b.parts[n-1] = int32(n) }) //nolint:gosec // a few hundred parts
			}
			put, cp, begun := object("put"), object("copy"), object("create")
			add("PutObject", r.put, http.MethodPut, put, "", r.header, sseData, func() { b.objects = append(b.objects, put) })
			add("CopyObject", r.copy, http.MethodPut, cp, "", copied, nil, func() { b.objects = append(b.objects, cp) })
			add("CreateMultipartUpload", r.create, http.MethodPost, begun, "uploads=", r.header, nil, func() { b.uploads = append(b.uploads, begun) })
			part("UploadPart", r.header, sseData)
			part("UploadPartCopy", copied, nil)
		}
	}
	return ws
}

// sseHeld is what radosgw lists in b: its objects, its uploads and the parts of
// its first one.
func sseHeld(ctx context.Context, radosgw *awss3.Client, b *sseBucket) (held sseBucket, err error) {
	held.name, held.upload = b.name, b.upload
	objs, err := radosgw.ListObjectsV2(ctx, &awss3.ListObjectsV2Input{Bucket: aws.String(b.name)})
	if err != nil {
		return held, err
	}
	for _, o := range objs.Contents {
		held.objects = append(held.objects, aws.ToString(o.Key))
	}
	ups, err := radosgw.ListMultipartUploads(ctx, &awss3.ListMultipartUploadsInput{Bucket: aws.String(b.name)})
	if err != nil {
		return held, err
	}
	for _, u := range ups.Uploads {
		if aws.ToString(u.Key) != sseUploadKey {
			held.uploads = append(held.uploads, aws.ToString(u.Key))
		}
	}
	parts, err := radosgw.ListParts(ctx, &awss3.ListPartsInput{
		Bucket: aws.String(b.name), Key: aws.String(sseUploadKey), UploadId: aws.String(b.upload),
	})
	if err != nil {
		return held, err
	}
	for _, p := range parts.Parts {
		held.parts = append(held.parts, aws.ToInt32(p.PartNumber))
	}
	if aws.ToBool(objs.IsTruncated) || aws.ToBool(ups.IsTruncated) || aws.ToBool(parts.IsTruncated) {
		return held, fmt.Errorf("a listing of %s is truncated", b.name)
	}
	return held, nil
}

// leavings is what b's rows left there by their answers.
func (b *sseBucket) leavings() string {
	parts := slices.DeleteFunc(slices.Clone(b.parts), func(n int32) bool { return n == 0 })
	return fmt.Sprintf("objects %q, uploads %q, parts %v", slices.Sorted(slices.Values(b.objects)), slices.Sorted(slices.Values(b.uploads)), parts)
}

// sseConfig is a configuration both gateways take, the document each answers
// GetBucketEncryption with, and the corpus's encoding of it.
type sseConfig struct {
	rule types.ServerSideEncryptionRule
	// stored is the file that holds the encoding.
	stored string
	// sections are the default's elements, and bucketKey the one after them,
	// its value left as {on}.
	sections, bucketKey string
}

func (c sseConfig) document(on string) string {
	return blockXMLHeader + `<ServerSideEncryptionConfiguration xmlns="http://s3.amazonaws.com/doc/2006-03-01/"><Rule>` +
		`<ApplyServerSideEncryptionByDefault>` + c.sections + `</ApplyServerSideEncryptionByDefault>` +
		strings.ReplaceAll(c.bucketKey, "{on}", on) + `</Rule></ServerSideEncryptionConfiguration>`
}

// sseConfigs are the AES256 and the aws:kms configurations of the
// ceph-object-corpus, whose own bytes internal/sse's goldens hold.
func sseConfigs() []sseConfig {
	goldens := filepath.Join("..", "..", "internal", "sse", "testdata")
	corpus := filepath.Join(goldens, "goldens", "RGWBucketEncryptionConfig", "19.2.0-404-g78ddc7f9027")
	def := func(alg types.ServerSideEncryption, keyID *string) *types.ServerSideEncryptionByDefault {
		return &types.ServerSideEncryptionByDefault{SSEAlgorithm: alg, KMSMasterKeyID: keyID}
	}
	return []sseConfig{
		{
			rule:     types.ServerSideEncryptionRule{ApplyServerSideEncryptionByDefault: def(types.ServerSideEncryptionAes256, nil)},
			stored:   filepath.Join(corpus, "a41b4cc542d3810529a7b641fa6afe1e.bin"),
			sections: "<SSEAlgorithm>AES256</SSEAlgorithm>",
		},
		{
			rule: types.ServerSideEncryptionRule{ApplyServerSideEncryptionByDefault: def(types.ServerSideEncryptionAwsKms, aws.String("testkey-1"))},
			// The corpus holds this rule as a ServerSideEncryptionConfiguration,
			// which the goldens carry inside its RGWBucketEncryptionConfig.
			stored:   filepath.Join(goldens, "carried", "goldens", "RGWBucketEncryptionConfig", "v19.2.7", "corpus-ssec-0a19d88f.bin"),
			sections: "<SSEAlgorithm>aws:kms</SSEAlgorithm><KMSMasterKeyID>testkey-1</KMSMasterKeyID>",
		},
		{
			rule: types.ServerSideEncryptionRule{
				ApplyServerSideEncryptionByDefault: def(types.ServerSideEncryptionAwsKms, aws.String("some:key")), BucketKeyEnabled: aws.Bool(true),
			},
			stored:    filepath.Join(corpus, "fbd159a1e06ff7b425be41c49b261614.bin"),
			sections:  "<SSEAlgorithm>aws:kms</SSEAlgorithm><KMSMasterKeyID>some:key</KMSMasterKeyID>",
			bucketKey: "<BucketKeyEnabled>{on}</BucketKeyEnabled>",
		},
	}
}

// expectSSEDocument waits for g's GetBucketEncryption of bucket to answer
// document: the other gateway's write reaches g's cache through its notify.
func expectSSEDocument(ctx context.Context, g sseGateway, bucket, document string) {
	GinkgoHelper()
	Eventually(func(g2 Gomega) string {
		r, err := sseSend(ctx, g, sseCall{key: sseKey, method: http.MethodGet, path: "/" + bucket, query: "encryption="})
		g2.Expect(err).NotTo(HaveOccurred())
		return string(r.body)
	}).WithContext(ctx).WithTimeout(10*time.Second).WithPolling(100*time.Millisecond).Should(Equal(document),
		"GetBucketEncryption of %s on %s", bucket, g.name)
}

// expectNoSSEDocument waits for g's GetBucketEncryption of bucket to find no
// configuration.
func expectNoSSEDocument(ctx context.Context, g sseGateway, bucket string) {
	GinkgoHelper()
	Eventually(func(g2 Gomega) sseAnswer {
		r, err := sseSend(ctx, g, sseCall{key: sseKey, method: http.MethodGet, path: "/" + bucket, query: "encryption="})
		g2.Expect(err).NotTo(HaveOccurred())
		return sseAnswerOf(r)
	}).WithContext(ctx).WithTimeout(10*time.Second).WithPolling(100*time.Millisecond).Should(Equal(sseAnswer{
		Status: http.StatusNotFound, Code: "ServerSideEncryptionConfigurationNotFoundError",
		Message: "The server side encryption configuration was not found",
	}), "GetBucketEncryption of %s on %s", bucket, g.name)
}

// sseOn is the text g writes for a BucketKeyEnabled that is true
// (docs/differences.md, "GetBucketEncryption writes BucketKeyEnabled as true").
func sseOn(g sseGateway) string {
	if g.name == "radosgw" {
		return "True"
	}
	return "true"
}

// expectOneConfiguration has w write c, which rd must read, then rd write it
// again and delete it, which w must see: each document, and the attr each
// leaves.
func expectOneConfiguration(ctx context.Context, w, rd sseGateway, clients map[string]*awss3.Client, c sseConfig) {
	GinkgoHelper()
	stored, err := os.ReadFile(c.stored)
	Expect(err).NotTo(HaveOccurred())
	b, err := sseBegin(ctx, sseGateway{name: "radosgw", base: endpoint}, sseUploadKey)
	Expect(err).NotTo(HaveOccurred())
	// Each gateway caches the bucket here, so the other's write reaches it only
	// through that gateway's notify.
	expectNoSSEDocument(ctx, rd, b.name)
	expectNoSSEDocument(ctx, w, b.name)
	for _, g := range []sseGateway{w, rd} {
		_, err = clients[g.name].PutBucketEncryption(ctx, &awss3.PutBucketEncryptionInput{
			Bucket:                            aws.String(b.name),
			ServerSideEncryptionConfiguration: &types.ServerSideEncryptionConfiguration{Rules: []types.ServerSideEncryptionRule{c.rule}},
		})
		Expect(err).NotTo(HaveOccurred(), "PutBucketEncryption of %s through %s", c.sections, g.name)
		Expect(bucketAttrs(ctx, b.name)).To(HaveKeyWithValue(op.AttrBucketEncryption, stored),
			"the %s %s wrote for %s, against the corpus's encoding", op.AttrBucketEncryption, g.name, c.sections)
		expectSSEDocument(ctx, rd, b.name, c.document(sseOn(rd)))
		expectSSEDocument(ctx, w, b.name, c.document(sseOn(w)))
	}
	_, err = clients[rd.name].DeleteBucketEncryption(ctx, &awss3.DeleteBucketEncryptionInput{Bucket: aws.String(b.name)})
	Expect(err).NotTo(HaveOccurred(), "DeleteBucketEncryption through %s", rd.name)
	Expect(bucketAttrs(ctx, b.name)).NotTo(HaveKey(op.AttrBucketEncryption), "after %s's DeleteBucketEncryption", rd.name)
	expectNoSSEDocument(ctx, w, b.name)
	expectNoSSEDocument(ctx, rd, b.name)
}

// headers is the header map of name, value pairs.
func headers(pairs ...string) map[string]string {
	h := map[string]string{}
	for i := 0; i < len(pairs); i += 2 {
		h[pairs[i]] = pairs[i+1]
	}
	return h
}

// askingRows are the ways a request asks for encryption itself, and what the
// table answers each: PutObject and CreateMultipartUpload alike, and the
// table's notes for a part and a copy. Nothing of a default counts for a
// request that names an algorithm.
func askingRows() []sseRow {
	partAndCopy := []string{diffPartNames, diffCopyNames}
	algorithm := func(what, bucket string, o sseOutcome, pairs ...string) sseRow {
		return sseRow{
			what: what, bucket: bucket, header: headers(pairs...),
			put: bothAnswer(o), create: bothAnswer(o), part: answersDiffer(sseStored, o), copy: copyAnswers(o, o), diffs: partAndCopy,
		}
	}
	// besides is a KMS name beside another algorithm, which v20.2.4's
	// CopyObject passes over: alone is its answer to the algorithm.
	besides := func(what string, o, alone sseOutcome, pairs ...string) sseRow {
		return sseRow{
			what: what, bucket: noDefault, header: headers(pairs...),
			put: bothAnswer(o), create: bothAnswer(o), part: bothAnswer(o), copy: copyAnswers(alone, o), diffs: []string{diffCopyNames},
		}
	}
	empty := func(what, bucket string, pairs ...string) sseRow {
		w := answersDiffer(sseStored, sseEmpty)
		return sseRow{what: what, bucket: bucket, header: headers(pairs...), put: w, create: w, part: w, copy: w, diffs: []string{diffEmptyName}}
	}
	return []sseRow{
		algorithm("AES256", noDefault, sseNoVault, sseAlgorithm, "AES256"),
		algorithm("AES256", aes256BucketKey, sseNoVault, sseAlgorithm, "AES256"),
		algorithm("AES256", kmsKeyID, sseNoVault, sseAlgorithm, "AES256"),
		algorithm("aws:kms", noDefault, sseNoKeyID, sseAlgorithm, "aws:kms"),
		algorithm("aws:kms", kmsKeyID, sseNoKeyID, sseAlgorithm, "aws:kms"),
		algorithm("aws:kms with a key id", noDefault, sseNoKMS, sseAlgorithm, "aws:kms", sseKeyID, sseAskedKey),
		algorithm("aws:kms with a key id and a bucket key", noDefault, sseNoKMS,
			sseAlgorithm, "aws:kms", sseKeyID, sseAskedKey, sseBucketKey, "true"),
		// e30= is {}.
		algorithm("aws:kms with a key id and a context", noDefault, sseNoKMS,
			sseAlgorithm, "aws:kms", sseKeyID, sseAskedKey, sseContext, "e30="),
		algorithm("aws:kms with a context that is not base64", noDefault, sseNotBase64, sseAlgorithm, "aws:kms", sseContext, "!!not base64!!"),
		algorithm("aws:kms with a context that is not JSON", noDefault, sseNotJSON,
			sseAlgorithm, "aws:kms", sseContext, base64.StdEncoding.EncodeToString([]byte("not json"))),
		algorithm("aws:kms with a context that is no object", noDefault, sseNoObject,
			sseAlgorithm, "aws:kms", sseContext, base64.StdEncoding.EncodeToString([]byte("[]"))),
		algorithm("aws:kms with a context that holds a number", noDefault, sseHoldsNumber,
			sseAlgorithm, "aws:kms", sseContext, base64.StdEncoding.EncodeToString([]byte(`{"a":1}`))),
		algorithm("aws:kms:dsse", noDefault, sseUnknown, sseAlgorithm, "aws:kms:dsse"),
		algorithm("an algorithm nobody has", noDefault, sseUnknown, sseAlgorithm, "ROT13"),
		besides("AES256 with a key id", sseKMSBesideAES256, sseNoVault, sseAlgorithm, "AES256", sseKeyID, sseAskedKey),
		besides("AES256 with a bucket key", sseKMSBesideAES256, sseNoVault, sseAlgorithm, "AES256", sseBucketKey, "true"),
		besides("AES256 with a context", sseKMSBesideAES256, sseNoVault, sseAlgorithm, "AES256", sseContext, "e30="),
		besides("aws:kms:dsse with a key id", sseKMSBesideDSSE, sseUnknown, sseAlgorithm, "aws:kms:dsse", sseKeyID, sseAskedKey),
		{
			what: "a key id alone", bucket: noDefault, header: headers(sseKeyID, sseAskedKey),
			put: bothAnswer(sseKeyIDAlone), create: bothAnswer(sseKeyIDAlone), part: bothAnswer(sseKeyIDAlone),
			copy: copyAnswers(sseStored, sseKeyIDAlone), diffs: []string{diffCopyNames},
		},
		{
			what: "a bucket key alone", bucket: noDefault, header: headers(sseBucketKey, "true"),
			put: bothAnswer(sseBucketKeyAlone), create: bothAnswer(sseBucketKeyAlone), part: bothAnswer(sseBucketKeyAlone),
			copy: bothAnswer(sseStored),
		},
		{
			what: "a context alone", bucket: noDefault, header: headers(sseContext, "e30="),
			put: bothAnswer(sseContextAlone), create: bothAnswer(sseContextAlone), part: bothAnswer(sseContextAlone),
			copy: bothAnswer(sseStored),
		},
		{
			what: "a bucket key alone", bucket: aes256, header: headers(sseBucketKey, "true"),
			put: bothAnswer(sseBucketKeyAlone), create: bothAnswer(sseBucketKeyAlone), part: bothAnswer(sseBucketKeyAlone),
			copy: copyAnswers(sseStored, sseNoVault), diffs: []string{diffCopyDefault},
		},
		empty("an algorithm with no value", noDefault, sseAlgorithm, ""),
		empty("an algorithm with no value", aes256, sseAlgorithm, ""),
		empty("an algorithm with no value and a key id", noDefault, sseAlgorithm, "", sseKeyID, sseAskedKey),
		{
			what: "AES256", bucket: undecodable, header: headers(sseAlgorithm, "AES256"),
			put: bothAnswer(sseUndecodable), create: bothAnswer(sseUndecodable), part: bothAnswer(sseUndecodable),
			copy: copyAnswers(sseNoVault, sseUndecodable), diffs: []string{diffCopyDefault},
		},
		{
			what: "a key id alone", bucket: undecodable, header: headers(sseKeyID, sseAskedKey),
			put: answersDiffer(sseUndecodable, sseKeyIDAlone), create: bothAnswer(sseUndecodable),
			part: answersDiffer(sseUndecodable, sseKeyIDAlone), copy: copyAnswers(sseStored, sseUndecodable),
			diffs: []string{diffAuthorize, diffMultipart, diffCopyDefault},
		},
	}
}

// defaultRows are the requests that name nothing, which the bucket's default
// asks for: the table's answer to a PutObject and a CreateMultipartUpload, and
// its notes for a part, whose upload decided, and a copy.
func defaultRows() []sseRow {
	asked := func(bucket string, o sseOutcome) sseRow {
		return sseRow{
			what: "nothing", bucket: bucket, put: bothAnswer(o), create: bothAnswer(o), part: bothAnswer(sseStored),
			copy: copyAnswers(sseStored, o), diffs: []string{diffCopyDefault},
		}
	}
	refused := func(bucket string, o sseOutcome) sseRow {
		r := asked(bucket, o)
		r.part = bothAnswer(o)
		return r
	}
	stored := func(bucket string) sseRow {
		w := bothAnswer(sseStored)
		return sseRow{what: "nothing", bucket: bucket, put: w, create: w, part: w, copy: w}
	}
	return []sseRow{
		stored(noDefault),
		stored(bucketKeyAlone),
		stored(emptyDefault),
		asked(aes256, sseNoVault),
		asked(kms, sseNoKeyID),
		asked(kmsKeyID, sseNoDefaultKMS),
		asked(kmsBucketKey, sseNoDefaultKMS),
		asked(dsse, sseUnknown),
		refused(aes256BucketKey, sseKMSBesideAES256),
		refused(aes256KeyID, sseKMSBesideAES256),
		refused(undecodable, sseUndecodable),
		{
			what: "nothing", bucket: keyIDAlone,
			put: answersDiffer(sseStored, sseNoDefaultKMS), create: answersDiffer(sseStored, sseNoDefaultKMS),
			part: bothAnswer(sseStored), copy: copyAnswers(sseStored, sseNoDefaultKMS), diffs: []string{diffKeyDefault, diffCopyDefault},
		},
	}
}

// queryRows ask in the query, which radosgw reads for a PutObject and a part
// alone, on every authentication route. radosgw's CopyObject reads none on
// either release.
func queryRows() []sseRow {
	const (
		algorithm = sseAlgorithm + "=AES256"
		noValue   = sseAlgorithm + "="
	)
	asks := func(what, query string, sigV2 bool) sseRow {
		w := answersDiffer(sseStored, sseNoVault)
		return sseRow{
			what: what, bucket: noDefault, query: query, sigV2: sigV2,
			put: bothAnswer(sseNoVault), create: w, part: w, copy: w, diffs: []string{diffQuery, diffPartNames},
		}
	}
	hides := func(what string, sigV2 bool) sseRow {
		w := answersDiffer(sseStored, sseNoVault)
		return sseRow{
			what: what, bucket: noDefault, header: headers(sseAlgorithm, "AES256"), query: noValue, sigV2: sigV2,
			put: w, create: bothAnswer(sseNoVault), part: w, copy: copyAnswers(sseNoVault, sseNoVault),
			diffs: []string{diffEmptyName, diffPartNames, diffCopyNames},
		}
	}
	return []sseRow{
		asks("AES256 in the query", algorithm, false),
		asks("AES256 in the query, in upper case", strings.ToUpper(sseAlgorithm)+"=AES256", false),
		asks("AES256 in the query, which SigV2 leaves unsigned", algorithm, true),
		hides("AES256 in a header and no value in the query", false),
		hides("AES256 in a header and no value in the query, which SigV2 leaves unsigned", true),
		{
			what: "a key id alone in the query", bucket: noDefault, query: sseKeyID + "=" + sseAskedKey,
			put: bothAnswer(sseKeyIDAlone), create: answersDiffer(sseStored, sseKeyIDAlone), part: bothAnswer(sseKeyIDAlone),
			copy: answersDiffer(sseStored, sseKeyIDAlone), diffs: []string{diffQuery},
		},
		{
			what: "a bucket key alone in the query", bucket: noDefault, query: sseBucketKey + "=true",
			put: bothAnswer(sseBucketKeyAlone), create: bothAnswer(sseStored), part: bothAnswer(sseBucketKeyAlone), copy: bothAnswer(sseStored),
		},
	}
}

// refusedRows are a stranger's, whom no bucket admits. radosgw refuses a
// PutObject's and a part's names, and a default it cannot use, before it
// authorizes the requester; rgw-go refuses the names alone there.
func refusedRows() []sseRow {
	row := func(what, bucket string, put sseWant, diffs []string, pairs ...string) sseRow {
		return sseRow{
			what: what + ", from a stranger", bucket: bucket, header: headers(pairs...), stranger: true,
			put: put, part: put, create: bothAnswer(sseDenied), copy: bothAnswer(sseDenied), diffs: diffs,
		}
	}
	stored := []string{diffAuthorize, diffMultipart}
	return []sseRow{
		row("nothing", noDefault, bothAnswer(sseDenied), nil),
		row("nothing", aes256, bothAnswer(sseDenied), nil),
		row("AES256", noDefault, bothAnswer(sseDenied), nil, sseAlgorithm, "AES256"),
		row("a key id alone", noDefault, bothAnswer(sseKeyIDAlone), nil, sseKeyID, sseAskedKey),
		row("AES256 with a key id", noDefault, bothAnswer(sseKMSBesideAES256), nil, sseAlgorithm, "AES256", sseKeyID, sseAskedKey),
		row("nothing", aes256BucketKey, answersDiffer(sseKMSBesideAES256, sseDenied), stored),
		row("nothing", undecodable, answersDiffer(sseUndecodable, sseDenied), stored),
		row("AES256", undecodable, answersDiffer(sseUndecodable, sseDenied), stored, sseAlgorithm, "AES256"),
		row("a key id alone", undecodable, answersDiffer(sseUndecodable, sseKeyIDAlone), stored, sseKeyID, sseAskedKey),
	}
}

// policyRows write under a policy that denies a write whose environment holds
// no x-amz-server-side-encryption. A PutObject's holds its bucket's default on
// both gateways and a CreateMultipartUpload's and a CopyObject's on neither.
// radosgw's CopyObject holds not even what it names, which rgw-go's does.
func policyRows() []sseRow {
	denied := bothAnswer(sseDenied)
	named := func(what string, put, create, part sseWant, diffs ...string) sseRow {
		return sseRow{what: what, bucket: noDefault + requiring, put: put, create: create, part: part, copy: denied, diffs: diffs}
	}
	defaulted := func(bucket string, put, part sseWant, diffs ...string) sseRow {
		return sseRow{what: "nothing", bucket: bucket + requiring, put: put, create: denied, part: part, copy: denied, diffs: diffs}
	}
	asked := bothAnswer(sseNoVault)
	part := answersDiffer(sseStored, sseNoVault)
	header := named("AES256", asked, asked, part, diffPartNames, diffCopyKeys)
	header.header, header.copy = headers(sseAlgorithm, "AES256"), answersDiffer(sseDenied, sseNoVault)
	noValue := named("an algorithm with no value", answersDiffer(sseStored, sseEmpty), answersDiffer(sseStored, sseEmpty),
		answersDiffer(sseStored, sseEmpty), diffEmptyName)
	noValue.header, noValue.copy = headers(sseAlgorithm, ""), answersDiffer(sseDenied, sseEmpty)
	query := named("AES256 in the query", asked, denied, part, diffPartNames)
	query.query = sseAlgorithm + "=AES256"
	unsigned := named("AES256 in the query, which SigV2 leaves unsigned", answersDiffer(sseNoVault, sseDenied), denied,
		answersDiffer(sseStored, sseDenied), diffSigV2)
	unsigned.query, unsigned.sigV2 = query.query, true
	return []sseRow{
		defaulted(noDefault, denied, denied),
		defaulted(aes256, asked, answersDiffer(sseStored, sseDenied), diffPartKeys),
		defaulted(kmsKeyID, bothAnswer(sseNoDefaultKMS), answersDiffer(sseStored, sseDenied), diffPartKeys),
		defaulted(keyIDAlone, denied, denied),
		header, noValue, query, unsigned,
	}
}

// The encryption gate is gate case 4: each gateway writes bucket encryption
// configurations the other reads, from one attr; rgw-go answers the writes
// that ask for encryption with what docs/exclusions.md, "What radosgw answers
// without a key server", records of the same release's radosgw, but where
// docs/differences.md says it does not; and radosgw is held to the same table,
// so that the table stays true of both releases. SSE-C's rows are left out, as
// rgw-go answers them 501.
//
// Neither the Rook store nor rgw-go-up's rgw-go serves TLS, so the table's TLS
// column is reached as it is behind a proxy that ends TLS: both gateways trust
// X-Forwarded-Proto for the container's length (rgw_trust_forwarded_https),
// which radosgw reads on each request (rgw_transport_is_secure,
// https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_common.cc#L1071-L1093 at v19.2.7,
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_common.cc#L1084-L1106 at v20.2.4),
// and the rgw-go is one of the gate's own.
var _ = Describe("the encryption gate", Ordered, ContinueOnFailure, Label("integration", "rgw-go", "phase2", "encryption"), func() {
	var (
		gateways map[string]sseGateway
		clients  map[string]*awss3.Client
		buckets  map[string]*sseBucket
		stranger keyPair
		// source is the CopySource every copy reads.
		source string
	)

	BeforeAll(func(ctx SpecContext) {
		var (
			entity, own string
			trust       = radosgwOption{name: "rgw_trust_forwarded_https", value: "true", def: "false"}
		)
		DeferCleanup(func(ctx SpecContext) {
			sseAtOnce(
				func() {
					// Whatever fails here, the user goes with what is left.
					defer removeUserFixtures(ctx, sseUser)
					sseRemoveBuckets(ctx, s3At(endpoint, sseKey))
				},
				func() {
					if entity != "" {
						removeRadosgwOptions(ctx, entity, trust)
					}
				},
			)
		}, NodeTimeout(3*time.Minute))
		By("making the user, and having both gateways trust a proxy that ends TLS")
		sseAtOnce(
			func() {
				removeUserFixtures(ctx, sseUser)
				createUser(ctx, sseUser, sseKey)
			},
			func() {
				_, entity = radosgwDeployment(ctx)
				cephCmd(ctx, "config", "set", entity, trust.name, trust.value)
				radosgwShows(ctx, entity, trust, trust.value)
			},
			func() {
				own = startSiteRGWGo(ctx, nil, []string{"--name=client.admin", "--rgw-trust-forwarded-https=true"}).base
			},
		)
		stranger = keyPair{access: alice().AccessKey, secret: alice().SecretKey}
		radosgw := sseGateway{name: "radosgw", base: endpoint}
		gateways = map[string]sseGateway{"radosgw": radosgw, "rgw-go": {name: "rgw-go", base: own}}
		clients = map[string]*awss3.Client{"radosgw": s3At(endpoint, sseKey), "rgw-go": s3At(own, sseKey)}

		By("making the buckets")
		specs := sseBucketSpecs()
		buckets = map[string]*sseBucket{}
		for what := range specs {
			buckets[what] = &sseBucket{}
		}
		sseEach(ctx, slices.Collect(maps.Keys(specs)), func(ctx context.Context, what string) error {
			b, err := sseBegin(ctx, radosgw, sseUploadKey)
			if err != nil {
				return err
			}
			*buckets[what] = *b
			return sseConfigure(ctx, radosgw, b, specs[what])
		})
		// The source is public, so that a stranger's copy is refused for its
		// destination.
		src := randName("sse")
		for _, c := range []sseCall{
			{method: http.MethodPut, path: "/" + src},
			{method: http.MethodPut, path: "/" + src + "/" + sseSourceKey, body: sseData, header: headers("x-amz-acl", "public-read")},
		} {
			_, err := sseMust(ctx, radosgw, c)
			Expect(err).NotTo(HaveOccurred())
		}
		source = "/" + src + "/" + sseSourceKey
	})

	DescribeTable("reads one gateway's configuration from the other, from one attr, the corpus's",
		func(ctx SpecContext, writer, reader string) {
			var writes []func()
			for _, c := range sseConfigs() {
				writes = append(writes, func() { expectOneConfiguration(ctx, gateways[writer], gateways[reader], clients, c) })
			}
			sseAtOnce(writes...)
		},
		Entry("written through radosgw", "radosgw", "rgw-go"),
		Entry("written through rgw-go", "rgw-go", "radosgw"),
	)

	// expectAnswers sends writes, each named in whats, and requires each answer
	// to be the wanted one and the buckets to hold what the answers say.
	expectAnswers := func(ctx context.Context, writes []*sseWrite, whats map[*sseWrite]string) {
		GinkgoHelper()
		sseEach(ctx, writes, func(ctx context.Context, w *sseWrite) error {
			resp, err := sseSend(ctx, w.gateway, w.call)
			w.got = sseAnswerOf(resp)
			return err
		})
		// Every answer that is not the wanted one is named, since a fault in
		// one rule shows in many.
		var wrong []string
		for _, w := range writes {
			if w.got.Status/100 == 2 {
				w.left()
			}
			if w.got != w.want {
				wrong = append(wrong, fmt.Sprintf("%s: got %s, want %s", whats[w], w.got, w.want))
			}
		}
		AddReportEntry("requests sent", len(writes))
		Expect(wrong).To(BeEmpty(), "\n%s", strings.Join(wrong, "\n"))

		// A refusal leaves nothing, and a 200 what it says.
		sseEach(ctx, slices.Collect(maps.Keys(buckets)), func(ctx context.Context, what string) error {
			held, err := sseHeld(ctx, clients["radosgw"], buckets[what])
			if want := buckets[what].leavings(); err == nil && held.leavings() != want {
				err = fmt.Errorf("the bucket with %s holds %s, and its answers left %s", what, held.leavings(), want)
			}
			return err
		})
	}

	DescribeTable("answers a write that asks for encryption as the table does, but where docs/differences.md says it does not",
		func(ctx SpecContext, tag string, rows func() []sseRow) {
			var writes []*sseWrite
			whats := map[*sseWrite]string{}
			for i, r := range rows() {
				what := fmt.Sprintf("%s, into a bucket with %s", r.what, r.bucket)
				Expect(buckets).To(HaveKey(r.bucket), what)
				if !r.alike() {
					Expect(r.diffs).NotTo(BeEmpty(), "%s: the gateways differ, and no entry of docs/differences.md is named", what)
				}
				ws := r.sseWrites([]sseGateway{gateways["radosgw"], gateways["rgw-go"]}, buckets[r.bucket], source, stranger, fmt.Sprintf("%s-%d", tag, i))
				for _, w := range ws {
					whats[w] = fmt.Sprintf("%s: %s of %s through %s, over TLS %t (%q)", manifest.Release, w.op, what, w.gateway.name, w.call.tls, r.diffs)
				}
				writes = append(writes, ws...)
			}
			expectAnswers(ctx, writes, whats)
		},
		Entry("asked by the request", "asking", askingRows),
		Entry("asked by the bucket's default", "default", defaultRows),
		Entry("asked in the query", "query", queryRows),
		Entry("asked by a requester the bucket refuses", "stranger", refusedRows),
		Entry("asked under a policy that requires an encryption", "policy", policyRows),
	)

	It("answers a POST object that asks for encryption as the table does, but where docs/differences.md says it does not", Label("postobject"), func(ctx SpecContext) {
		var writes []*sseWrite
		whats := map[*sseWrite]string{}
		for i, r := range postRows() {
			what := fmt.Sprintf("%s, into a bucket with %s", r.what, r.bucket)
			Expect(buckets).To(HaveKey(r.bucket), what)
			if !(sseRow{put: r.want}).alike() {
				Expect(r.diffs).NotTo(BeEmpty(), "%s: the gateways differ, and no entry of docs/differences.md is named", what)
			}
			ws := r.postWrites([]sseGateway{gateways["radosgw"], gateways["rgw-go"]}, buckets[r.bucket], stranger, fmt.Sprintf("form-%d", i))
			for _, w := range ws {
				whats[w] = fmt.Sprintf("%s: a POST object, fields %q, headers %q, query %q, of %s through %s, over TLS %t (%q)",
					manifest.Release, r.fields, r.header, r.query, what, w.gateway.name, w.call.tls, r.diffs)
			}
			writes = append(writes, ws...)
		}
		expectAnswers(ctx, writes, whats)
	})

	// docs/ceph-upstream-bugs.md, "radosgw passes an unencrypted part through a
	// policy that requires encryption". The upload names no encryption, and the
	// policy comes after it.
	DescribeTable("passes no unencrypted part through a policy that requires an encryption, where radosgw completes an object of one",
		func(ctx SpecContext, tls bool) {
			radosgw, rgwgo := gateways["radosgw"], gateways["rgw-go"]
			b, err := sseBegin(ctx, radosgw, sseUploadKey)
			Expect(err).NotTo(HaveOccurred())
			Expect(sseConfigure(ctx, radosgw, b, sseBucketSpec{denys: true})).To(Succeed())
			names := headers(sseAlgorithm, "AES256")
			answer := func(g sseGateway, c sseCall) sseAnswer {
				GinkgoHelper()
				c.key, c.path, c.tls = sseKey, "/"+b.name+"/"+sseUploadKey, tls
				r, sendErr := sseSend(ctx, g, c)
				Expect(sendErr).NotTo(HaveOccurred())
				return sseAnswerOf(r)
			}
			part := func(h map[string]string) sseCall {
				return sseCall{method: http.MethodPut, query: "partNumber=1&uploadId=" + url.QueryEscape(b.upload), header: h, body: sseData}
			}
			complete := func(h map[string]string) sseCall {
				return sseCall{method: http.MethodPost, query: "uploadId=" + url.QueryEscape(b.upload), header: h, body: []byte(
					"<CompleteMultipartUpload><Part><PartNumber>1</PartNumber><ETag>" + md5Hex(sseData) + "</ETag></Part></CompleteMultipartUpload>")}
			}
			holds := func(want string) {
				GinkgoHelper()
				held, heldErr := sseHeld(ctx, clients["radosgw"], b)
				Expect(heldErr).NotTo(HaveOccurred())
				Expect(held.leavings()).To(Equal(want))
			}

			By("sending parts that will not be encrypted")
			Expect(answer(rgwgo, part(nil))).To(Equal(sseDenied.answer), "rgw-go, a part that names nothing")
			Expect(answer(rgwgo, part(names))).To(Equal(sseNoVault.over(tls)), "rgw-go, a part that names AES256")
			Expect(answer(radosgw, part(nil))).To(Equal(sseDenied.answer), "radosgw, a part that names nothing")
			holds(`objects [], uploads [], parts []`)
			Expect(answer(radosgw, part(names))).To(Equal(sseStored.answer), "radosgw, a part that names AES256")
			holds(`objects [], uploads [], parts [1]`)

			By("completing the upload of radosgw's part")
			Expect(answer(rgwgo, complete(nil))).To(Equal(sseDenied.answer), "rgw-go, a completion that names nothing")
			Expect(answer(rgwgo, complete(names))).To(Equal(sseCompletion), "rgw-go, a completion that names AES256")
			Expect(answer(radosgw, complete(nil))).To(Equal(sseDenied.answer), "radosgw, a completion that names nothing")
			holds(`objects [], uploads [], parts [1]`)
			Expect(answer(radosgw, complete(names))).To(Equal(sseStored.answer), "radosgw, a completion that names AES256")

			By("reading the object of the policy's bucket")
			for _, g := range []sseGateway{radosgw, rgwgo} {
				r, getErr := sseSend(ctx, g, sseCall{key: sseKey, method: http.MethodGet, path: "/" + b.name + "/" + sseUploadKey, tls: tls})
				Expect(getErr).NotTo(HaveOccurred())
				Expect(r.status).To(Equal(http.StatusOK), "GetObject through %s: %s", g.name, r.body)
				Expect(r.body).To(Equal(sseData), "GetObject through %s", g.name)
				Expect(r.header.Values(sseAlgorithm)).To(BeEmpty(), "GetObject through %s", g.name)
			}
			oid := wpPartHeadOf(ctx, b.name, sseUploadKey, b.upload, 1)
			rop := radosclient.NewReadOp()
			rd := rop.Read(0, uint64(2*len(sseData)))
			_, err = dataPool(ctx).Read(ctx, oid, rop, radosclient.OpFlagNone)
			Expect(errors.Join(err, rd.Err)).NotTo(HaveOccurred(), "reading %s", oid)
			Expect(rd.Data[:rd.N]).To(Equal(sseData), "the part's bytes in %s", oid)
			for _, name := range []string{oid, wpHeadOf(ctx, b.name, sseUploadKey)} {
				Expect(slices.DeleteFunc(slices.Collect(maps.Keys(rawXattrs(ctx, name))), func(attr string) bool {
					return !strings.HasPrefix(attr, meta.AttrCryptPrefix)
				})).To(BeEmpty(), "the encryption attrs of %s", name)
			}
		},
		Entry("over TLS", true),
		Entry("over plain HTTP", false),
	)
})
