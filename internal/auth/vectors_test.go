package auth

import (
	"bytes"
	"encoding/json"
	"errors"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jhoblitt/rgw-go/internal/op"
	"github.com/jhoblitt/rgw-go/internal/vhost"
)

// v4Vector is one testdata/v4 file: a request, how it is signed, and what
// authDataV4 must make of it.
type v4Vector struct {
	Name    string              `json:"name"`
	Method  string              `json:"method"`
	Target  string              `json:"target"`
	Host    string              `json:"host"`
	Headers map[string][]string `json:"headers"`
	Body    string              `json:"body"`
	// Presigned selects the query route; a header vector gets an
	// Authorization header, verbatim when Authorization is set and built
	// from SignedHeaders, Scope and Signature otherwise.
	Presigned     bool   `json:"presigned"`
	Authorization string `json:"authorization"`
	SignedHeaders string `json:"signed_headers"`
	Scope         string `json:"scope"`
	Secret        string `json:"secret"`
	// Signature is the client's; empty means the one Expect's canonical
	// request yields, so a canonicalization that differs from the recorded
	// text fails on the canonical_request assertion.
	Signature string `json:"signature"`
	// Note says where a given Signature came from; the runner ignores it.
	Note     string    `json:"note"`
	Now      time.Time `json:"now"`
	Insecure bool      `json:"insecure"`
	Expect   struct {
		CanonicalRequest string `json:"canonical_request"`
		Date             string `json:"date"`
		AccessKey        string `json:"access_key"`
		// Error is the op.Error code authDataV4 fails with.
		Error string `json:"error"`
		// VerifyFalse expects the request to parse and verify to refuse it.
		VerifyFalse bool `json:"verify_false"`
		// Message, when present, is that op.Error's message.
		Message *string `json:"message"`
	} `json:"expect"`
	// A presigned vector sends Expect.Date as X-Amz-Date and Expect.AccessKey
	// in X-Amz-Credential. Expires is its X-Amz-Expires, "300" when empty,
	// and QueryExtra what its query carries after X-Amz-SignedHeaders and
	// before X-Amz-Signature.
	Expires    string `json:"expires"`
	QueryExtra string `json:"query_extra"`
}

func (v *v4Vector) authorization() string {
	if v.Authorization != "" {
		return v.Authorization
	}
	sig := v.Signature
	if sig == "" {
		sig = signatureV4(signingKeyV4(v.Secret, v.Scope), stringToSignV4(v.Expect.Date, v.Scope, v.Expect.CanonicalRequest))
	}
	return aws4Algorithm + " Credential=" + v.Expect.AccessKey + "/" + v.Scope +
		", SignedHeaders=" + v.SignedHeaders + ", Signature=" + sig
}

// target is Target, to which a presigned vector appends its credentials as
// query parameters, signed as authorization signs a header vector.
func (v *v4Vector) target() string {
	if !v.Presigned {
		return v.Target
	}
	sep, expires, sig := "?", v.Expires, v.Signature
	if strings.Contains(v.Target, "?") {
		sep = "&"
	}
	if expires == "" {
		expires = "300"
	}
	if sig == "" {
		sig = signatureV4(signingKeyV4(v.Secret, v.Scope), stringToSignV4(v.Expect.Date, v.Scope, v.Expect.CanonicalRequest))
	}
	q := sep + "X-Amz-Algorithm=" + aws4Algorithm +
		"&X-Amz-Credential=" + v.Expect.AccessKey + "%2F" + strings.ReplaceAll(v.Scope, "/", "%2F") +
		"&X-Amz-Date=" + v.Expect.Date +
		"&X-Amz-Expires=" + expires +
		"&X-Amz-SignedHeaders=" + v.SignedHeaders
	if v.QueryExtra != "" {
		q += "&" + v.QueryExtra
	}
	return v.Target + q + "&X-Amz-Signature=" + sig
}

func loadV4Vector(path string) *v4Vector {
	raw, err := os.ReadFile(path)
	Expect(err).NotTo(HaveOccurred())
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	v := &v4Vector{}
	Expect(dec.Decode(v)).To(Succeed(), "decoding %s", path)
	Expect(v.Name).To(Equal(strings.TrimSuffix(filepath.Base(path), ".json")), "a vector is named after its file")
	return v
}

func runV4Vector(ctx SpecContext, path string) {
	v := loadV4Vector(path)
	req := httptest.NewRequestWithContext(ctx, v.Method, "http://"+v.Host+v.target(), strings.NewReader(v.Body))
	for name, values := range v.Headers {
		for _, value := range values {
			req.Header.Add(name, value)
		}
	}
	if !v.Presigned {
		req.Header.Set("Authorization", v.authorization())
	}
	cfg := DefaultConfig()
	cfg.Insecure = v.Insecure

	d, err := authDataV4(newRequestView(req), v.Presigned, &cfg, v.Now)
	if v.Expect.Error != "" {
		opErr, _ := errors.AsType[*op.Error](err)
		Expect(opErr).To(HaveField("Code", v.Expect.Error), "error %v", err)
		if v.Expect.Message != nil {
			Expect(opErr).To(HaveField("Message", *v.Expect.Message), "error %v", err)
		}
		return
	}
	Expect(err).NotTo(HaveOccurred())
	Expect(d.canonicalRequest).To(Equal(v.Expect.CanonicalRequest))
	Expect(d.v4.date).To(Equal(v.Expect.Date))
	Expect(d.accessKey).To(Equal(v.Expect.AccessKey))
	ok, err := d.verify(v.Secret)
	Expect(err).NotTo(HaveOccurred())
	Expect(ok).To(Equal(!v.Expect.VerifyFalse), "verify")
}

// v2Vector is one testdata/v2 file: a request, how it is signed, and what
// authDataV2 must make of it.
type v2Vector struct {
	Name    string              `json:"name"`
	Method  string              `json:"method"`
	Target  string              `json:"target"`
	Host    string              `json:"host"`
	Headers map[string][]string `json:"headers"`
	// Presigned selects the query route: Target gets QueryExtra, then
	// AWSAccessKeyId, Expires unless it is empty, and Signature. A header
	// vector gets "Authorization: AWS <access key>:<signature>".
	Presigned  bool     `json:"presigned"`
	Expires    string   `json:"expires"`
	QueryExtra string   `json:"query_extra"`
	DNSNames   []string `json:"dns_names"`
	Secret     string   `json:"secret"`
	// Signature is the client's; empty means the one Expect's string to sign
	// yields.
	Signature string `json:"signature"`
	// Note says where a given Signature came from; the runner ignores it.
	Note   string    `json:"note"`
	Now    time.Time `json:"now"`
	Expect struct {
		StringToSign string `json:"string_to_sign"`
		AccessKey    string `json:"access_key"`
		// Error is the op.Error code authDataV2 fails with.
		Error string `json:"error"`
		// Message, when present, is that op.Error's message.
		Message *string `json:"message"`
		// VerifyFalse expects the request to parse and verify to refuse it.
		VerifyFalse bool `json:"verify_false"`
	} `json:"expect"`
}

func loadV2Vector(path string) *v2Vector {
	raw, err := os.ReadFile(path)
	Expect(err).NotTo(HaveOccurred())
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	v := &v2Vector{}
	Expect(dec.Decode(v)).To(Succeed(), "decoding %s", path)
	Expect(v.Name).To(Equal(strings.TrimSuffix(filepath.Base(path), ".json")), "a vector is named after its file")
	return v
}

func runV2Vector(ctx SpecContext, path string) {
	v := loadV2Vector(path)
	sig := v.Signature
	if sig == "" {
		sig = v2Sign(v.Secret, v.Expect.StringToSign)
	}
	target := v.Target
	if v.Presigned {
		sep := "?"
		if strings.Contains(target, "?") {
			sep = "&"
		}
		if v.QueryExtra != "" {
			target += sep + v.QueryExtra
			sep = "&"
		}
		target += sep + "AWSAccessKeyId=" + url.QueryEscape(v.Expect.AccessKey)
		if v.Expires != "" {
			target += "&Expires=" + v.Expires
		}
		target += "&Signature=" + url.QueryEscape(sig)
	}
	req := httptest.NewRequestWithContext(ctx, v.Method, "http://"+v.Host+target, nil)
	for name, values := range v.Headers {
		for _, value := range values {
			req.Header.Add(name, value)
		}
	}
	if !v.Presigned {
		req.Header.Set("Authorization", "AWS "+v.Expect.AccessKey+":"+sig)
	}
	cfg := DefaultConfig()
	cfg.HostNames = vhost.Names{S3: v.DNSNames}

	d, err := authDataV2(newRequestView(req), &cfg, v.Now)
	if v.Expect.Error != "" {
		opErr, _ := errors.AsType[*op.Error](err)
		Expect(opErr).To(HaveField("Code", v.Expect.Error), "error %v", err)
		if v.Expect.Message != nil {
			Expect(opErr).To(HaveField("Message", *v.Expect.Message), "error %v", err)
		}
		return
	}
	Expect(err).NotTo(HaveOccurred())
	Expect(d.stringToSign).To(Equal(v.Expect.StringToSign))
	Expect(d.accessKey).To(Equal(v.Expect.AccessKey))
	ok, err := d.verify(v.Secret)
	Expect(err).NotTo(HaveOccurred())
	Expect(ok).To(Equal(!v.Expect.VerifyFalse), "verify")
}

// vectorFiles lists testdata/<dir>/*.json. Glob fails only on a malformed
// pattern, which a constant one is not.
func vectorFiles(dir string) []string {
	paths, err := filepath.Glob(filepath.Join("testdata", dir, "*.json"))
	if err != nil {
		panic(err)
	}
	return paths
}

func vectorEntries(dir string) []TableEntry {
	var entries []TableEntry
	for _, path := range vectorFiles(dir) {
		entries = append(entries, Entry(strings.TrimSuffix(filepath.Base(path), ".json"), path))
	}
	return entries
}

var _ = Describe("signature vectors", func() {
	It("finds the SigV4 vectors", func() {
		Expect(vectorFiles("v4")).NotTo(BeEmpty())
	})

	DescribeTable("testdata/v4", runV4Vector, vectorEntries("v4"))

	It("finds the SigV2 vectors", func() {
		Expect(vectorFiles("v2")).NotTo(BeEmpty())
	})

	DescribeTable("testdata/v2", runV2Vector, vectorEntries("v2"))
})

// chunkedVector is one testdata/chunked file: an aws-chunked payload, its
// chunk sizes and the chunk signatures a reference signer recorded for it.
type chunkedVector struct {
	Name          string `json:"name"`
	Secret        string `json:"secret"`
	Date          string `json:"date"`
	Scope         string `json:"scope"`
	SeedSignature string `json:"seed_signature"`
	PayloadRepeat struct {
		Byte  string `json:"byte"`
		Count int    `json:"count"`
	} `json:"payload_repeat"`
	ChunkSizes      []int    `json:"chunk_sizes"`
	ChunkSignatures []string `json:"chunk_signatures"`
	// ContentLength is the framed stream's length, the request's
	// Content-Length.
	ContentLength int `json:"content_length"`
}

// runChunkedVector checks each recorded signature against the chain
// chunkStringToSign gives, independently of the reader, then frames the
// payload with them and decodes it.
func runChunkedVector(path string) {
	raw, err := os.ReadFile(path)
	Expect(err).NotTo(HaveOccurred())
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	v := &chunkedVector{}
	Expect(dec.Decode(v)).To(Succeed(), "decoding %s", path)
	Expect(v.Name).To(Equal(strings.TrimSuffix(filepath.Base(path), ".json")), "a vector is named after its file")
	Expect(v.ChunkSignatures).To(HaveLen(len(v.ChunkSizes)))

	payload := bytes.Repeat([]byte(v.PayloadRepeat.Byte), v.PayloadRepeat.Count)
	key := signingKeyV4(v.Secret, v.Scope)
	var stream bytes.Buffer
	rest, prev := payload, v.SeedSignature
	for i, size := range v.ChunkSizes {
		data := rest[:size]
		rest = rest[size:]
		sig := signatureV4(key, chunkStringToSign(v.Date, v.Scope, prev, sha256Hex(string(data))))
		Expect(sig).To(Equal(v.ChunkSignatures[i]), "chunk %d's signature, chained from the one before", i)
		prev = sig
		stream.Write(chunkFrame(data, sig))
	}
	Expect(rest).To(BeEmpty(), "the chunks carry the whole payload")
	Expect(stream.Len()).To(Equal(v.ContentLength))

	r := newChunkedReader(&stream, chunkedParams{
		date: v.Date, scope: v.Scope, seedSignature: v.SeedSignature, signingKey: key,
		class: payloadClass{kind: payloadChunked}, decoded: new(uint64(len(payload))),
	})
	var got bytes.Buffer
	_, err = got.ReadFrom(r)
	Expect(err).NotTo(HaveOccurred())
	Expect(got.Bytes()).To(Equal(payload))
	expectEOF(r)
}

var _ = Describe("aws-chunked vectors", func() {
	It("finds the aws-chunked vectors", func() {
		Expect(vectorFiles("chunked")).NotTo(BeEmpty())
	})

	DescribeTable("testdata/chunked", runChunkedVector, vectorEntries("chunked"))
})
