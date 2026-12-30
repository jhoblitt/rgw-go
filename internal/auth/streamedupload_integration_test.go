//go:build integration

package auth_test

import (
	"bufio"
	"bytes"
	"context"
	"crypto/tls"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"encoding/xml"
	"errors"
	"fmt"
	"hash/crc32"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync/atomic"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	v4 "github.com/aws/aws-sdk-go-v2/aws/signer/v4"
	"github.com/aws/aws-sdk-go-v2/credentials"
	awss3 "github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/aws/smithy-go"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jhoblitt/rgw-go/internal/auth"
	"github.com/jhoblitt/rgw-go/internal/meta"
	"github.com/jhoblitt/rgw-go/internal/op"
	"github.com/jhoblitt/rgw-go/internal/s3"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephsite"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephtest"
)

// unseekable hides all of a reader but its Read, so that the SDK can neither
// measure nor rewind it.
type unseekable struct{ io.Reader }

// uploadGateway serves alice's bucket plain over TLS from a site on the
// cluster.
type uploadGateway struct {
	store *cephsite.Store
	plain *op.BucketRecord
	srv   *httptest.Server
	// asked is the last request's framing: its Transfer-Encoding, its
	// x-amz-content-sha256 and whether it sent a decoded length.
	asked atomic.Pointer[framed]
}

// counted counts the Reads of r.
type counted struct {
	r io.Reader
	n int
}

func (c *counted) Read(p []byte) (int, error) {
	c.n++
	return c.r.Read(p)
}

type framed struct {
	chunked bool
	hash    string
	sized   bool
}

func newUploadGateway(ctx context.Context, options map[string]string) *uploadGateway {
	GinkgoHelper()
	g := &uploadGateway{store: cephsite.New(ctx, cephsite.Config{Options: options})}
	alice := g.store.AddUser(user("alice", nil))
	g.plain = g.store.AddBucket("plain", meta.UserOwner(alice.Info.UserID), nil)
	env := g.store.Env()
	env.Authz, env.Metrics = op.OwnerOnly{}, op.NopMetrics{}
	h := s3.NewHandler(env, auth.New(auth.DefaultConfig(), g.store, g.store), s3.Config{})
	g.srv = httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, sized := r.Header["X-Amz-Decoded-Content-Length"]
		g.asked.Store(&framed{len(r.TransferEncoding) > 0, r.Header.Get("X-Amz-Content-Sha256"), sized})
		h.ServeHTTP(w, r)
	}))
	DeferCleanup(g.srv.Close)
	return g
}

// client is aws-sdk-go-v2's client as config.LoadDefaultConfig configures it.
func (g *uploadGateway) client() *awss3.Client {
	return awss3.New(awss3.Options{
		Region: "us-east-1", BaseEndpoint: aws.String(g.srv.URL), UsePathStyle: true,
		Credentials:                credentials.NewStaticCredentialsProvider(accessKeyOf("alice"), secretOf("alice"), ""),
		HTTPClient:                 g.srv.Client(),
		RetryMaxAttempts:           1,
		RequestChecksumCalculation: aws.RequestChecksumCalculationWhenSupported,
	})
}

// send is req's answer: its status and body.
func (g *uploadGateway) send(req *http.Request) (int, string) {
	GinkgoHelper()
	resp, err := g.srv.Client().Do(req)
	Expect(err).NotTo(HaveOccurred())
	defer func() { Expect(resp.Body.Close()).To(Succeed()) }()
	body, err := io.ReadAll(resp.Body)
	Expect(err).NotTo(HaveOccurred())
	return resp.StatusCode, string(body)
}

// kept names what the bucket's data pool holds.
func (g *uploadGateway) kept() []string {
	GinkgoHelper()
	pool, ns, _ := g.store.Head(g.plain, meta.ObjKey{Name: "k"})
	return slices.Sorted(maps.Keys(g.store.Site.Objects(pool, ns)))
}

func (g *uploadGateway) read(ctx context.Context, key string) []byte {
	GinkgoHelper()
	out, err := g.client().GetObject(ctx, &awss3.GetObjectInput{Bucket: aws.String("plain"), Key: aws.String(key)})
	Expect(err).NotTo(HaveOccurred())
	defer func() { Expect(out.Body.Close()).To(Succeed()) }()
	data, err := io.ReadAll(out.Body)
	Expect(err).NotTo(HaveOccurred())
	return data
}

// quota gives the bucket room for size bytes.
func (g *uploadGateway) quota(ctx context.Context, size int64) {
	GinkgoHelper()
	g.plain.Info.Quota = meta.Quota{Enabled: true, MaxSize: size, MaxObjects: -1}
	Expect(g.store.PutBucketInfo(ctx, g.plain)).To(Succeed())
}

// part starts an upload of key and returns the target of its first part.
func (g *uploadGateway) part(ctx context.Context, key string) string {
	GinkgoHelper()
	out, err := g.client().CreateMultipartUpload(ctx, &awss3.CreateMultipartUploadInput{Bucket: aws.String("plain"), Key: aws.String(key)})
	Expect(err).NotTo(HaveOccurred())
	return "/plain/" + key + "?partNumber=1&uploadId=" + aws.ToString(out.UploadId)
}

func crcOf(data []byte) string {
	return base64.StdEncoding.EncodeToString(binary.BigEndian.AppendUint32(nil, crc32.ChecksumIEEE(data)))
}

// streamed is a PUT of data to target as alice in aws-chunked chunks of at
// most size bytes, with a chunked Transfer-Encoding and no decoded length. as
// changes the framed payload, nil for none. hdr alternates the names and values
// of headers of its own, which the signature covers.
func (g *uploadGateway) streamed(ctx context.Context, target, form string, data []byte, size int, as func(stream []byte) []byte, hdr ...string) *http.Request {
	GinkgoHelper()
	req, err := http.NewRequestWithContext(ctx, http.MethodPut, g.srv.URL+target, nil)
	Expect(err).NotTo(HaveOccurred())
	if form != streamingSigned {
		req.Header.Set("X-Amz-Trailer", "x-amz-checksum-crc32")
	}
	for i := 0; i < len(hdr); i += 2 {
		req.Header.Set(hdr[i], hdr[i+1])
	}
	now := time.Now()
	signedAt(ctx, withPayloadHash(req, form), "alice", now)
	seed, err := hex.DecodeString(signatureOf(req))
	Expect(err).NotTo(HaveOccurred())
	signer := v4.NewStreamSigner(aws.Credentials{AccessKeyID: accessKeyOf("alice"), SecretAccessKey: secretOf("alice")}, "s3", "us-east-1", seed)
	var stream bytes.Buffer
	for _, chunk := range append(slices.Collect(slices.Chunk(data, size)), nil) {
		ext := ""
		if form != streamingUnsignedTrailer {
			sig, err := signer.GetSignature(ctx, nil, chunk, now)
			Expect(err).NotTo(HaveOccurred())
			ext = fmt.Sprintf(";chunk-signature=%x", sig)
		}
		fmt.Fprintf(&stream, "%x%s\r\n", len(chunk), ext)
		if len(chunk) > 0 {
			stream.Write(chunk)
			stream.WriteString("\r\n")
		}
	}
	if form != streamingSigned {
		stream.WriteString("x-amz-checksum-crc32:" + crcOf(data) + "\r\n")
	}
	stream.WriteString("\r\n")
	framed := stream.Bytes()
	if as != nil {
		framed = as(framed)
	}
	req.Body, req.ContentLength = io.NopCloser(bytes.NewReader(framed)), -1
	return req
}

var _ = Describe("An upload that sends no length", cephtest.CheckCluster, func() {
	var (
		data          []byte
		streamedForms []string
	)

	BeforeEach(func() {
		// Over a head's 4 MiB, so that a cut or refused one has written tails.
		data = bytes.Repeat([]byte("0123456789abcdef"), 6<<20/16)
		streamedForms = []string{streamingSigned, streamingUnsignedTrailer}
	})

	It("is taken from aws-sdk-go-v2 with a body it cannot seek, whole and as a part", func(ctx SpecContext) {
		g := newUploadGateway(ctx, nil)
		c := g.client()
		for key, want := range map[string][]byte{"whole": data, "small": []byte("hello"), "empty": {}} {
			_, err := c.PutObject(ctx, &awss3.PutObjectInput{Bucket: aws.String("plain"), Key: aws.String(key), Body: unseekable{bytes.NewReader(want)}})
			Expect(err).NotTo(HaveOccurred(), key)
			Expect(*g.asked.Load()).To(Equal(framed{chunked: true, hash: streamingUnsignedTrailer}), "%s: what the SDK sends", key)
			Expect(bytes.Equal(g.read(ctx, key), want)).To(BeTrue(), key)
			head, err := c.HeadObject(ctx, &awss3.HeadObjectInput{Bucket: aws.String("plain"), Key: aws.String(key), ChecksumMode: types.ChecksumModeEnabled})
			Expect(err).NotTo(HaveOccurred(), key)
			Expect(aws.ToString(head.ChecksumCRC32)).To(Equal(crcOf(want)), "%s: the trailer's checksum", key)
		}

		up, err := c.CreateMultipartUpload(ctx, &awss3.CreateMultipartUploadInput{Bucket: aws.String("plain"), Key: aws.String("parts"), ChecksumAlgorithm: types.ChecksumAlgorithmCrc32})
		Expect(err).NotTo(HaveOccurred())
		done := &types.CompletedMultipartUpload{}
		for n, part := range map[int32][]byte{1: data, 2: []byte("tail")} {
			out, perr := c.UploadPart(ctx, &awss3.UploadPartInput{
				Bucket: aws.String("plain"), Key: aws.String("parts"), UploadId: up.UploadId, PartNumber: &n, Body: unseekable{bytes.NewReader(part)},
			})
			Expect(perr).NotTo(HaveOccurred(), "part %d", n)
			Expect(*g.asked.Load()).To(Equal(framed{chunked: true, hash: streamingUnsignedTrailer}), "part %d: what the SDK sends", n)
			done.Parts = append(done.Parts, types.CompletedPart{PartNumber: &n, ETag: out.ETag, ChecksumCRC32: out.ChecksumCRC32})
		}
		slices.SortFunc(done.Parts, func(a, b types.CompletedPart) int { return int(*a.PartNumber - *b.PartNumber) })
		_, err = c.CompleteMultipartUpload(ctx, &awss3.CompleteMultipartUploadInput{
			Bucket: aws.String("plain"), Key: aws.String("parts"), UploadId: up.UploadId, MultipartUpload: done,
		})
		Expect(err).NotTo(HaveOccurred())
		Expect(bytes.Equal(g.read(ctx, "parts"), append(bytes.Clone(data), "tail"...))).To(BeTrue())
	})

	It("is taken in signed and unsigned chunks, whole and as a part", func(ctx SpecContext) {
		g := newUploadGateway(ctx, nil)
		for _, form := range streamedForms {
			code, body := g.send(g.streamed(ctx, "/plain/"+form, form, data, 1<<20, nil))
			Expect(code).To(Equal(http.StatusOK), "%s: %s", form, body)
			Expect(bytes.Equal(g.read(ctx, form), data)).To(BeTrue(), form)
			code, body = g.send(g.streamed(ctx, g.part(ctx, "p-"+form), form, data, 1<<20, nil))
			Expect(code).To(Equal(http.StatusOK), "a part, %s: %s", form, body)
		}
	})

	It("stores nothing of one that ends before its last chunk, has a changed byte, or lacks its trailer", func(ctx SpecContext) {
		g := newUploadGateway(ctx, nil)
		const chunk = 1 << 20
		type change struct {
			as   func(s []byte) []byte
			code int
			want string
		}
		// A cut between two chunks: every chunk before it is whole.
		betweenChunks := func(s []byte) []byte {
			frame := bytes.Index(s, []byte("\r\n")) + chunk + 2*len("\r\n")
			return s[:5*frame]
		}
		afterData := func(s []byte) []byte { return bytes.TrimSuffix(betweenChunks(s), []byte("\r\n")) }
		for _, form := range streamedForms {
			changes := map[string]change{
				"cut halfway":              {func(s []byte) []byte { return s[:len(s)/2] }, 400, "RequestTimeout"},
				"cut between two chunks":   {betweenChunks, 400, "RequestTimeout"},
				"cut after a chunk's data": {afterData, 400, "RequestTimeout"},
				"cut before its last chunk": {func(s []byte) []byte {
					return s[:bytes.LastIndex(s, []byte("\r\n0"))+2]
				}, 400, "RequestTimeout"},
			}
			if form == streamingSigned {
				changes["a byte of its data changed"] = change{func(s []byte) []byte { s[len(s)-1000] ^= 1; return s }, 403, "SignatureDoesNotMatch"}
				changes["cut between two chunks, another's final chunk behind"] = change{func(s []byte) []byte {
					return append(bytes.Clone(betweenChunks(s)), "0;chunk-signature="+strings.Repeat("0", 64)+"\r\n\r\n"...)
				}, 403, "SignatureDoesNotMatch"}
			} else {
				changes["a byte of its data changed"] = change{func(s []byte) []byte { s[len(s)-1000] ^= 1; return s }, 400, "BadDigest"}
				changes["its trailer gone"] = change{func(s []byte) []byte { return s[:bytes.LastIndex(s, []byte("\r\n0"))+len("\r\n0\r\n")] }, 400, "InvalidArgument"}
			}
			for name, c := range changes {
				for _, target := range []string{"/plain/k", g.part(ctx, "cut")} {
					before := g.kept()
					code, body := g.send(g.streamed(ctx, target, form, data, chunk, c.as))
					Expect(code).To(Equal(c.code), "%s, %s, %s: %s", form, name, target, body)
					Expect(body).To(ContainSubstring("<Code>"+c.want+"</Code>"), "%s, %s, %s", form, name, target)
					Eventually(g.kept).WithTimeout(20*time.Second).Should(Equal(before), "%s, %s, %s", form, name, target)
				}
			}
		}
	})

	It("lacks a listed trailer: a checksum's refuses it, and another's only where no decoded length is sent", func(ctx SpecContext) {
		g := newUploadGateway(ctx, nil)
		g.store.AddObject(g.plain, meta.ObjKey{Name: "k"}, "before", op.PutParams{})
		const crc = "x-amz-checksum-crc32"
		bare := func([]byte) []byte { return []byte("5\r\nhello\r\n0\r\n\r\n") }
		for _, c := range []struct {
			list, sized string
			as          func([]byte) []byte
			code        int
			want        string
		}{
			{crc, "", bare, 400, "InvalidArgument"},
			{crc, "5", bare, 400, "BadDigest"},
			{"x-amz-meta-b", "", bare, 400, "InvalidArgument"},
			{crc + ",x-amz-meta-b", "", nil, 400, "InvalidArgument"},
			{crc + ",x-amz-meta-b", "5", nil, 200, ""},
			{"x-amz-meta-b", "5", bare, 200, ""},
		} {
			for _, target := range []string{"/plain/k", g.part(ctx, "p")} {
				before := g.kept()
				req := g.streamed(ctx, target, streamingUnsignedTrailer, []byte("hello"), 5, c.as)
				req.Header.Set("X-Amz-Trailer", c.list)
				if c.sized != "" {
					req.Header.Set("X-Amz-Decoded-Content-Length", c.sized)
				}
				signedAt(ctx, req, "alice", time.Now())
				code, body := g.send(req)
				Expect(code).To(Equal(c.code), "%+v, %s: %s", c, target, body)
				if c.code != http.StatusOK {
					Expect(body).To(ContainSubstring("<Code>"+c.want+"</Code>"), "%+v, %s", c, target)
					Eventually(g.kept).WithTimeout(20*time.Second).Should(Equal(before), "%+v, %s", c, target)
					Expect(g.read(ctx, "k")).To(Equal([]byte("before")), "%+v, %s", c, target)
				}
			}
			if c.code == http.StatusOK {
				Expect(g.read(ctx, "k")).To(Equal([]byte("hello")), "%+v", c)
				g.store.AddObject(g.plain, meta.ObjKey{Name: "k"}, "before", op.PutParams{})
			}
		}
	})

	It("is not read when it asks for a copy, nor taken for the connection's next request", func(ctx SpecContext) {
		g := newUploadGateway(ctx, nil)
		g.store.AddObject(g.plain, meta.ObjKey{Name: "src"}, "source", op.PutParams{})
		g.store.AddObject(g.plain, meta.ObjKey{Name: "hidden"}, "hidden", op.PutParams{})
		g.store.AddObject(g.plain, meta.ObjKey{Name: "next"}, "next", op.PutParams{})
		get := func(key string) []byte {
			req, err := http.NewRequestWithContext(ctx, http.MethodGet, g.srv.URL+"/plain/"+key, nil)
			Expect(err).NotTo(HaveOccurred())
			signedAt(ctx, withPayloadHash(req, "UNSIGNED-PAYLOAD"), "alice", time.Now())
			req.Close = key == "next"
			var raw bytes.Buffer
			Expect(req.Write(&raw)).To(Succeed())
			return raw.Bytes()
		}
		transport, ok := g.srv.Client().Transport.(*http.Transport)
		Expect(ok).To(BeTrue())
		dialer := &tls.Dialer{Config: transport.TLSClientConfig}
		for _, form := range streamedForms {
			key := "copy-" + form
			garbage := func([]byte) []byte { return append([]byte("not a chunk\r\n"), get("hidden")...) }
			target := g.part(ctx, key)
			req := g.streamed(ctx, target, form, nil, 1, garbage)
			req.Header.Set("X-Amz-Copy-Source", "/plain/src")
			signedAt(ctx, req, "alice", time.Now())

			conn, err := dialer.DialContext(ctx, "tcp", g.srv.Listener.Addr().String())
			Expect(err).NotTo(HaveOccurred())
			Expect(conn.SetDeadline(time.Now().Add(time.Minute))).To(Succeed())
			Expect(req.Write(conn)).To(Succeed())
			_, err = conn.Write(get("next"))
			Expect(err).NotTo(HaveOccurred())
			answers := bufio.NewReader(conn)
			var etag string
			for _, want := range []string{"<CopyPartResult", "next"} {
				resp, rerr := http.ReadResponse(answers, nil)
				Expect(rerr).NotTo(HaveOccurred(), "%s, %s", form, want)
				body, rerr := io.ReadAll(resp.Body)
				Expect(rerr).NotTo(HaveOccurred(), "%s, %s", form, want)
				Expect(resp.Body.Close()).To(Succeed())
				Expect(resp.StatusCode).To(Equal(http.StatusOK), "%s, %s: %s", form, want, body)
				Expect(string(body)).To(ContainSubstring(want), form)
				if want != "next" {
					Expect(resp.Close).To(BeFalse(), form)
					var part struct{ ETag string }
					Expect(xml.Unmarshal(body, &part)).To(Succeed(), "%s: %s", form, body)
					etag = part.ETag
				}
			}
			_, err = answers.ReadByte()
			Expect(err).To(MatchError(io.EOF), "%s: a third answer", form)
			Expect(conn.Close()).To(Succeed())

			_, id, _ := strings.Cut(target, "uploadId=")
			_, err = g.client().CompleteMultipartUpload(ctx, &awss3.CompleteMultipartUploadInput{
				Bucket: aws.String("plain"), Key: aws.String(key), UploadId: aws.String(id),
				MultipartUpload: &types.CompletedMultipartUpload{Parts: []types.CompletedPart{{PartNumber: aws.Int32(1), ETag: aws.String(etag)}}},
			})
			Expect(err).NotTo(HaveOccurred(), form)
			Expect(g.read(ctx, key)).To(Equal([]byte("source")), form)

			read := &counted{r: strings.NewReader("not a chunk")}
			direct := httptest.NewRequestWithContext(ctx, http.MethodPut, "https://s3.example.com"+g.part(ctx, key), read)
			direct.ContentLength, direct.TransferEncoding = -1, []string{"chunked"}
			direct.Header.Set("X-Amz-Copy-Source", "/plain/src")
			signedAt(ctx, withPayloadHash(direct, form), "alice", time.Now())
			rec := httptest.NewRecorder()
			g.srv.Config.Handler.ServeHTTP(rec, direct)
			Expect(rec.Code).To(Equal(http.StatusOK), "%s: %s", form, rec.Body)
			Expect(read.n).To(BeZero(), "%s: Reads of the body", form)
		}
	})

	It("is refused when anything its signature covers but the body is changed", func(ctx SpecContext) {
		g := newUploadGateway(ctx, nil)
		signedTrailer := "STREAMING-AWS4-HMAC-SHA256-PAYLOAD-TRAILER"
		for _, form := range streamedForms {
			changes := map[string]func(*http.Request){
				"the key":                      func(r *http.Request) { r.URL.Path = "/plain/other" },
				"the query":                    func(r *http.Request) { r.URL.RawQuery = "partNumber=1&uploadId=u" },
				"the form of its chunks":       func(r *http.Request) { r.Header.Set("X-Amz-Content-Sha256", signedTrailer) },
				"the form, to an unsigned one": func(r *http.Request) { r.Header.Set("X-Amz-Content-Sha256", "UNSIGNED-PAYLOAD") },
				"a decoded length, added":      func(r *http.Request) { r.Header.Set("X-Amz-Decoded-Content-Length", "3") },
				"a trailer list, added to":     func(r *http.Request) { r.Header.Set("X-Amz-Trailer", "x-amz-checksum-crc32,x-amz-meta-b") },
				"the date": func(r *http.Request) {
					r.Header.Set("X-Amz-Date", time.Now().Add(-time.Minute).UTC().Format("20060102T150405Z"))
				},
			}
			if form == streamingSigned {
				changes["the form, to unsigned chunks"] = func(r *http.Request) { r.Header.Set("X-Amz-Content-Sha256", streamingUnsignedTrailer) }
			} else {
				changes["the form, to signed chunks"] = func(r *http.Request) { r.Header.Set("X-Amz-Content-Sha256", streamingSigned) }
				changes["the trailer list, taken away"] = func(r *http.Request) { r.Header.Del("X-Amz-Trailer") }
			}
			for name, change := range changes {
				req := g.streamed(ctx, "/plain/k", form, []byte("hello"), 5, nil)
				change(req)
				code, body := g.send(req)
				Expect(code).To(Equal(http.StatusForbidden), "%s, %s: %s", form, name, body)
				Expect(g.kept()).To(BeEmpty(), "%s, %s", form, name)
			}
		}
	})

	It("stores nothing of one whose client goes away halfway", func(ctx SpecContext) {
		g := newUploadGateway(ctx, nil)
		gone := errors.New("the body's source fails")
		half := func() io.Reader {
			return unseekable{io.MultiReader(bytes.NewReader(data[:len(data)-100]), &failing{gone})}
		}
		before := g.kept()
		_, err := g.client().PutObject(ctx, &awss3.PutObjectInput{Bucket: aws.String("plain"), Key: aws.String("k"), Body: half()})
		Expect(err).To(MatchError(gone))
		g.srv.Close() // waits for the request the client left
		Expect(g.kept()).To(Equal(before))
	})

	It("is held to rgw_max_put_size as it arrives, with nothing left behind", func(ctx SpecContext) {
		g := newUploadGateway(ctx, map[string]string{"rgw_max_put_size": "6291456"})
		Expect(data).To(HaveLen(6291456), "the most it takes")
		for _, form := range streamedForms {
			for _, target := range []string{"/plain/k", g.part(ctx, "k")} {
				code, body := g.send(g.streamed(ctx, target, form, data, 1<<20, nil))
				Expect(code).To(Equal(http.StatusOK), "%s, %s: %s", form, target, body)
				before := g.kept()
				// Cut before its last chunk, so what refuses the upload has not
				// read that far. radosgw judges the size a chunk of
				// rgw_max_chunk_size at a time, 8 MiB here. The server reads
				// the little that is left before it closes the connection.
				cut := func(s []byte) []byte { return s[:bytes.LastIndex(s, []byte("\r\n0"))+2] }
				code, body = g.send(g.streamed(ctx, target, form, append(bytes.Clone(data), make([]byte, 2<<20+64<<10)...), 1<<20, cut))
				Expect(code).To(Equal(http.StatusBadRequest), "%s, %s: %s", form, target, body)
				Expect(body).To(ContainSubstring("<Code>EntityTooLarge</Code>"), "%s, %s", form, target)
				Eventually(g.kept).WithTimeout(20*time.Second).Should(Equal(before), "%s, %s", form, target)
			}
		}
	})

	It("is held to its bucket's quota, with nothing left behind", func(ctx SpecContext) {
		g := newUploadGateway(ctx, nil)
		target := g.part(ctx, "k")
		g.quota(ctx, int64(len(data))-1)
		before := g.kept()
		for _, to := range []string{"/plain/k", target} {
			for _, form := range streamedForms {
				code, body := g.send(g.streamed(ctx, to, form, data, 1<<20, nil))
				Expect(code).To(Equal(http.StatusForbidden), "%s, %s: %s", form, to, body)
				Expect(body).To(ContainSubstring("<Code>QuotaExceeded</Code>"), "%s, %s", form, to)
				Eventually(g.kept).WithTimeout(20*time.Second).Should(Equal(before), "%s, %s", form, to)
			}
		}
		_, err := g.client().PutObject(ctx, &awss3.PutObjectInput{Bucket: aws.String("plain"), Key: aws.String("k"), Body: unseekable{bytes.NewReader(data)}})
		apiErr, ok := errors.AsType[smithy.APIError](err)
		Expect(ok).To(BeTrue(), "%v", err)
		Expect(apiErr.ErrorCode()).To(Equal("QuotaExceeded"))
		code, body := g.send(g.streamed(ctx, "/plain/k", streamingSigned, data[:1<<20], 1<<20, nil))
		Expect(code).To(Equal(http.StatusOK), body)
	})

	It("is refused with a Content-Length, before its body is read", func(ctx SpecContext) {
		g := newUploadGateway(ctx, nil)
		for _, form := range streamedForms {
			req := g.streamed(ctx, "/plain/k", form, []byte("hello"), 5, nil)
			body, err := io.ReadAll(req.Body)
			Expect(err).NotTo(HaveOccurred())
			req.Body, req.ContentLength = io.NopCloser(bytes.NewReader(body)), int64(len(body))
			code, answer := g.send(req)
			Expect(code).To(Equal(http.StatusBadRequest), form)
			Expect(answer).To(ContainSubstring("<Code>InvalidArgument</Code>"), form)
			Expect(g.kept()).To(BeEmpty(), form)
		}
	})
})

// bodyFraming is how a client can say where a body ends: a chunked
// Transfer-Encoding, or the length of the framed payload.
type bodyFraming struct {
	name string
	sent func(req *http.Request)
}

var chunkedBody = bodyFraming{"chunked", func(*http.Request) {}}

var sizedBody = bodyFraming{"with a Content-Length", func(req *http.Request) {
	body, err := io.ReadAll(req.Body)
	Expect(err).NotTo(HaveOccurred())
	req.Body, req.ContentLength = io.NopCloser(bytes.NewReader(body)), int64(len(body))
}}

// An SDK that streams a file's checksum in a trailer sends an empty file so:
// botocore, with a chunked Transfer-Encoding and a decoded length of 0.
var _ = Describe("An empty upload in chunks that says it decodes to 0 bytes", cephtest.CheckCluster, func() {
	const crc = "x-amz-checksum-crc32"
	type kind struct {
		name, form, target string
		copied             bool
	}
	var g *uploadGateway
	BeforeEach(func(ctx SpecContext) {
		g = newUploadGateway(ctx, nil)
		g.store.AddObject(g.plain, meta.ObjKey{Name: "src"}, "source", op.PutParams{})
	})
	kinds := func(ctx context.Context) []kind {
		var ks []kind
		for _, form := range []string{streamingSigned, streamingUnsignedTrailer} {
			ks = append(ks,
				kind{"PutObject, " + form, form, "/plain/k", false},
				kind{"UploadPart, " + form, form, g.part(ctx, "p"), false},
				kind{"UploadPartCopy, " + form, form, g.part(ctx, "c"), true})
		}
		return ks
	}
	send := func(ctx context.Context, k kind, f bodyFraming, as func([]byte) []byte, hdr ...string) (int, string) {
		hdr = append([]string{"X-Amz-Decoded-Content-Length", "0"}, hdr...)
		if k.copied {
			hdr = append(hdr, "X-Amz-Copy-Source", "/plain/src")
		}
		req := g.streamed(ctx, k.target, k.form, nil, 1, as, hdr...)
		f.sent(req)
		code, body := g.send(req)
		var doc struct{ Code, ETag string }
		if body != "" {
			Expect(xml.Unmarshal([]byte(body), &doc)).To(Succeed(), body)
		}
		return code, doc.Code + doc.ETag
	}

	It("is stored as one with a Content-Length is, whole, as a part and as a copy's request", func(ctx SpecContext) {
		for _, k := range kinds(ctx) {
			for _, f := range []bodyFraming{sizedBody, chunkedBody} {
				if k.target == "/plain/k" {
					g.store.AddObject(g.plain, meta.ObjKey{Name: "k"}, "before", op.PutParams{})
				}
				code, answer := send(ctx, k, f, nil)
				Expect(code).To(Equal(http.StatusOK), "%s, %s: %s", k.name, f.name, answer)
				if k.target == "/plain/k" {
					Expect(g.read(ctx, "k")).To(BeEmpty(), "%s, %s", k.name, f.name)
					continue
				}
				key, query, _ := strings.Cut(strings.TrimPrefix(k.target, "/plain/"), "?")
				_, id, _ := strings.Cut(query, "uploadId=")
				up, err := g.store.GetUpload(ctx, g.plain, meta.ObjKey{Name: key}, id)
				Expect(err).NotTo(HaveOccurred())
				parts, err := g.store.ListParts(ctx, up, 0, 10)
				Expect(err).NotTo(HaveOccurred())
				Expect(parts.Parts).To(HaveLen(1), "%s, %s", k.name, f.name)
				want := map[bool]uint64{false: 0, true: uint64(len("source"))}[k.copied]
				Expect(parts.Parts[0].Size).To(BeEquivalentTo(want), "%s, %s", k.name, f.name)
			}
		}
	})

	It("is refused as one with a Content-Length is, with nothing stored", func(ctx SpecContext) {
		g.store.AddObject(g.plain, meta.ObjKey{Name: "k"}, "before", op.PutParams{})
		wrong := func([]byte) []byte { return []byte("0\r\n" + crc + ":" + crcOf([]byte("x")) + "\r\n\r\n") }
		none := func([]byte) []byte { return []byte("0\r\n\r\n") }
		data := func([]byte) []byte {
			return []byte("5\r\nhello\r\n0\r\n" + crc + ":" + crcOf([]byte("hello")) + "\r\n\r\n")
		}
		forged := func(s []byte) []byte {
			return bytes.Replace(s, []byte(";chunk-signature="), []byte(";chunk-signature=0"), 1)
		}
		for _, k := range kinds(ctx) {
			if k.copied {
				continue // its body is not read
			}
			changes := map[string]func([]byte) []byte{"a wrong checksum": wrong, "no checksum": none, "data behind a length of 0": data}
			if k.form == streamingSigned {
				changes = map[string]func([]byte) []byte{"a forged signature": forged, "data behind a length of 0": data}
			}
			for name, as := range changes {
				before := g.kept()
				sizedCode, sizedAnswer := send(ctx, k, sizedBody, as)
				Expect(sizedCode).To(BeNumerically(">=", 400), "%s, %s", k.name, name)
				code, answer := send(ctx, k, chunkedBody, as)
				Expect([]any{code, answer}).To(Equal([]any{sizedCode, sizedAnswer}), "%s, %s", k.name, name)
				Eventually(g.kept).WithTimeout(20*time.Second).Should(Equal(before), "%s, %s", k.name, name)
				Expect(g.read(ctx, "k")).To(Equal([]byte("before")), "%s, %s", k.name, name)
			}
		}
	})

	It("is refused as before with neither a Content-Length nor a chunked Transfer-Encoding", func(ctx SpecContext) {
		transport, ok := g.srv.Client().Transport.(*http.Transport)
		Expect(ok).To(BeTrue())
		dialer := &tls.Dialer{Config: transport.TLSClientConfig}
		for _, k := range kinds(ctx) {
			before := g.kept()
			hdr := []string{"X-Amz-Decoded-Content-Length", "0"}
			if k.copied {
				hdr = append(hdr, "X-Amz-Copy-Source", "/plain/src")
			}
			req := g.streamed(ctx, k.target, k.form, nil, 1, nil, hdr...)
			var raw strings.Builder
			fmt.Fprintf(&raw, "PUT %s HTTP/1.1\r\nHost: %s\r\nConnection: close\r\n", k.target, req.URL.Host)
			Expect(req.Header.Write(&raw)).To(Succeed())
			conn, err := dialer.DialContext(ctx, "tcp", g.srv.Listener.Addr().String())
			Expect(err).NotTo(HaveOccurred())
			Expect(conn.SetDeadline(time.Now().Add(time.Minute))).To(Succeed())
			_, err = io.WriteString(conn, raw.String()+"\r\n")
			Expect(err).NotTo(HaveOccurred())
			resp, err := http.ReadResponse(bufio.NewReader(conn), nil)
			Expect(err).NotTo(HaveOccurred(), k.name)
			body, err := io.ReadAll(resp.Body)
			Expect(err).NotTo(HaveOccurred(), k.name)
			Expect(errors.Join(resp.Body.Close(), conn.Close())).NotTo(HaveOccurred())
			status, refusal := http.StatusLengthRequired, "MissingContentLength"
			if k.form == streamingSigned { // a body signed as none is
				status, refusal = http.StatusBadRequest, "XAmzContentSHA256Mismatch"
			}
			Expect(resp.StatusCode).To(Equal(status), "%s: %s", k.name, body)
			Expect(string(body)).To(ContainSubstring("<Code>"+refusal+"</Code>"), k.name)
			Expect(g.kept()).To(Equal(before), k.name)
		}
	})
})

// failing is a reader whose every Read fails.
type failing struct{ err error }

func (f *failing) Read([]byte) (int, error) { return 0, f.err }

// A client whose file grows while it is sent can say a length that its chunks
// go on past. radosgw stores what the length holds and answers 200.
var _ = Describe("An upload in chunks that carry more than the length they say they decode to", cephtest.CheckCluster, func() {
	const body = "hello world"
	var g *uploadGateway
	BeforeEach(func(ctx SpecContext) { g = newUploadGateway(ctx, nil) })

	for _, form := range []string{streamingSigned, streamingSignedTrailer, streamingUnsignedTrailer} {
		It("is refused, with nothing stored, as a PutObject and as an UploadPart: "+form, func(ctx SpecContext) {
			g.store.AddObject(g.plain, meta.ObjKey{Name: "k"}, "before", op.PutParams{})
			for _, target := range []string{"/plain/k", g.part(ctx, "p")} {
				for _, size := range []int{1, 5, len(body)} {
					for _, length := range []string{"0", "1", "5", "10"} {
						for _, f := range []bodyFraming{sizedBody, chunkedBody} {
							before := g.kept()
							req := g.streamed(ctx, target, form, []byte(body), size, nil, "X-Amz-Decoded-Content-Length", length)
							f.sent(req)
							code, answer := g.send(req)
							what := fmt.Sprintf("%s in chunks of %d, a length of %s, %s: %s", target, size, length, f.name, answer)
							Expect(code).To(Equal(http.StatusBadRequest), what)
							Expect(answer).To(ContainSubstring("<Code>InvalidArgument</Code>"), what)
							Eventually(g.kept).WithTimeout(20*time.Second).Should(Equal(before), what)
						}
					}
				}
			}
			Expect(g.read(ctx, "k")).To(Equal([]byte("before")))
		})
	}

	It("is stored when they carry just that", func(ctx SpecContext) {
		for _, form := range []string{streamingSigned, streamingUnsignedTrailer} {
			for _, size := range []int{1, 5, len(body)} {
				req := g.streamed(ctx, "/plain/k", form, []byte(body), size, nil, "X-Amz-Decoded-Content-Length", "11")
				code, answer := g.send(req)
				Expect(code).To(Equal(http.StatusOK), "%s in chunks of %d: %s", form, size, answer)
				Expect(g.read(ctx, "k")).To(Equal([]byte(body)))
			}
		}
	})
})
