//go:build integration

package s3_test

import (
	"bufio"
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/md5"  //nolint:gosec // an ETag is an MD5
	"crypto/sha1" //nolint:gosec // Signature Version 2 is an HMAC of SHA-1
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/xml"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jhoblitt/rgw-go/internal/acl"
	"github.com/jhoblitt/rgw-go/internal/auth"
	"github.com/jhoblitt/rgw-go/internal/authz"
	"github.com/jhoblitt/rgw-go/internal/cephconf"
	"github.com/jhoblitt/rgw-go/internal/denc"
	"github.com/jhoblitt/rgw-go/internal/driver"
	"github.com/jhoblitt/rgw-go/internal/meta"
	"github.com/jhoblitt/rgw-go/internal/op"
	"github.com/jhoblitt/rgw-go/internal/s3"
	"github.com/jhoblitt/rgw-go/internal/tags"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephsite"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephtest"
	"github.com/jhoblitt/rgw-go/internal/testutil/rgwpause"
)

// postGateway serves a site with the bucket plain of alice's and one of
// acme$bob's, over HTTP and with the verifier the gateway has.
type postGateway struct {
	store *cephsite.Store
	url   string
	// stop ends the server once every request is over, its last log included.
	stop        func()
	plain, acme *op.BucketRecord
	// shares are the bytes each request's form asked the budget for.
	mu     sync.Mutex
	shares []int64
	// panics makes the request panic once its form holds a share.
	panics atomic.Bool
}

// notedShare notes what a form asks of its share.
type notedShare struct {
	op.MemoryShare
	g *postGateway
}

func (s notedShare) Hold(ctx context.Context, n int64) error {
	s.g.mu.Lock()
	s.g.shares = append(s.g.shares, n)
	s.g.mu.Unlock()
	err := s.MemoryShare.Hold(ctx, n)
	if s.g.panics.Load() {
		panic("a spec's panic")
	}
	return err
}

func (g *postGateway) asked() []int64 {
	g.mu.Lock()
	defer g.mu.Unlock()
	return append([]int64(nil), g.shares...)
}

func newPostGateway(ctx context.Context, o driver.Options) *postGateway {
	GinkgoHelper()
	store, err := cephsite.Stage(ctx, cephsite.Config{}).Open(ctx, nil, o)
	Expect(err).NotTo(HaveOccurred())
	g := &postGateway{store: store}
	bucket := func(tenant, id, name string) *op.BucketRecord {
		u := meta.UserInfo{
			UserID: meta.UserID{Tenant: tenant, ID: id}, DisplayName: strings.ToUpper(id), MaxBuckets: 1000, OpMask: op.OpTypeAll,
			AccessKeys: map[string]meta.AccessKey{"AK" + id: {ID: "AK" + id, Secret: "secret-" + id, Active: true}},
		}
		store.AddUser(u)
		owner := meta.UserOwner(u.UserID)
		e := denc.NewEncoder()
		acl.DefaultPolicy(owner, u.DisplayName).Encode(e, store.Release())
		zg := store.ZoneGroup()
		rec, err := store.CreateBucket(ctx, op.CreateBucketParams{
			Tenant: tenant, Name: name, Owner: owner, Zonegroup: zg.ID, Placement: zg.DefaultPlacement, Exclusive: true,
			Attrs: map[string][]byte{meta.AttrACL: e.Bytes()},
		})
		Expect(err).NotTo(HaveOccurred())
		return rec
	}
	g.plain, g.acme = bucket("", "alice", "plain"), bucket("acme", "bob", "plain")

	env := store.Env()
	env.Metrics, env.Now = op.NopMetrics{}, time.Now
	env.Conf = cephconf.NewOptions(cephconf.MapGetter{"rgw_max_put_size": "5368709120", "rgw_max_chunk_size": "4194304", "rgw_trust_forwarded_https": "true"})
	env.Authz = authz.New(authz.DefaultConfig(store.Release()))
	share := env.FormShare
	env.FormShare = func(ctx context.Context) op.MemoryShare { return notedShare{share(ctx), g} }
	srv := httptest.NewServer(s3.NewHandler(env, auth.New(auth.DefaultConfig(), store, store), s3.Config{}))
	DeferCleanup(srv.Close)
	g.url, g.stop = srv.URL, srv.Close
	return g
}

const (
	postBoundary = "form-boundary"
	postFileEnd  = "\r\n--" + postBoundary + "--\r\n"
)

// signedPostFields are fields, name after value, behind a policy of id's that
// allows them all and the credentials that sign it.
func signedPostFields(id, bucket string, extra []string, fields ...string) string {
	conditions := []string{fmt.Sprintf(`{"bucket": %q}`, bucket)}
	for i := 0; i < len(fields); i += 2 {
		conditions = append(conditions, fmt.Sprintf(`["starts-with", "$%s", ""]`, fields[i]))
	}
	doc := `{"expiration": "2099-01-01T00:00:00Z", "conditions": [` + strings.Join(append(conditions, extra...), ", ") + `]}`
	signed := base64.StdEncoding.EncodeToString([]byte(doc))
	mac := hmac.New(sha1.New, []byte("secret-"+id))
	mac.Write([]byte(signed))
	return postFields(append([]string{
		"AWSAccessKeyId", "AK" + id, "signature", base64.StdEncoding.EncodeToString(mac.Sum(nil)), "policy", signed,
	}, fields...)...)
}

// signedV4PostFields are signedPostFields under Signature Version 4, by a
// policy that expires at expires.
func signedV4PostFields(id, bucket, expires string, fields ...string) string {
	const day = "20261224"
	fields = append([]string{
		"x-amz-algorithm", "AWS4-HMAC-SHA256", "x-amz-credential", "AK" + id + "/" + day + "/us-east-1/s3/aws4_request", "x-amz-date", day + "T000000Z",
	}, fields...)
	conditions := []string{fmt.Sprintf(`{"bucket": %q}`, bucket)}
	for i := 0; i < len(fields); i += 2 {
		conditions = append(conditions, fmt.Sprintf(`["starts-with", "$%s", ""]`, fields[i]))
	}
	signed := base64.StdEncoding.EncodeToString([]byte(`{"expiration": "` + expires + `", "conditions": [` + strings.Join(conditions, ", ") + `]}`))
	key := []byte("AWS4secret-" + id)
	for _, part := range []string{day, "us-east-1", "s3", "aws4_request", signed} {
		mac := hmac.New(sha256.New, key)
		mac.Write([]byte(part))
		key = mac.Sum(nil)
	}
	return postFields(append(fields, "policy", signed, "x-amz-signature", hex.EncodeToString(key))...)
}

func postFields(fields ...string) string {
	var b strings.Builder
	for i := 0; i < len(fields); i += 2 {
		fmt.Fprintf(&b, "--%s\r\nContent-Disposition: form-data; name=%q\r\n\r\n%s\r\n", postBoundary, fields[i], fields[i+1])
	}
	return b.String()
}

func postFileHead(filename string) string {
	return fmt.Sprintf("--%s\r\nContent-Disposition: form-data; name=\"file\"; filename=%q\r\n\r\n", postBoundary, filename)
}

type postAnswer struct {
	status int
	header http.Header
	body   string
}

// slowForm is a form of length bytes that its client sends piece by piece.
type slowForm struct {
	io.Reader
	length int64
}

// send posts body to path, hdr alternating header names and values.
func (g *postGateway) send(ctx context.Context, path string, body io.Reader, hdr ...string) postAnswer {
	GinkgoHelper()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, g.url+path, body)
	Expect(err).NotTo(HaveOccurred())
	if slow, ok := body.(slowForm); ok {
		req.ContentLength = slow.length
	}
	req.Header.Set("Content-Type", "multipart/form-data; boundary="+postBoundary)
	for i := 0; i < len(hdr); i += 2 {
		req.Header.Set(hdr[i], hdr[i+1])
	}
	client := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	resp, err := client.Do(req)
	Expect(err).NotTo(HaveOccurred())
	defer func() { Expect(resp.Body.Close()).To(Succeed()) }()
	doc, err := io.ReadAll(resp.Body)
	Expect(err).NotTo(HaveOccurred())
	return postAnswer{resp.StatusCode, resp.Header, string(doc)}
}

// dial opens a connection, sends a form's request for path under the framing
// header given, and body as it is framed. The spec's end closes it.
func (g *postGateway) dial(ctx context.Context, path, framing, body string) *net.TCPConn {
	GinkgoHelper()
	return g.dialAt(ctx, g.url, path, framing, body)
}

func (g *postGateway) dialAt(ctx context.Context, url, path, framing, body string) *net.TCPConn {
	GinkgoHelper()
	addr := strings.TrimPrefix(url, "http://")
	var d net.Dialer
	conn, err := d.DialContext(ctx, "tcp", addr)
	Expect(err).NotTo(HaveOccurred())
	DeferCleanup(conn.Close)
	_, err = fmt.Fprintf(conn, "POST %s HTTP/1.1\r\nHost: %s\r\nContent-Type: multipart/form-data; boundary=%s\r\n%s\r\n\r\n%s",
		path, addr, postBoundary, framing, body)
	Expect(err).NotTo(HaveOccurred())
	tcp, ok := conn.(*net.TCPConn)
	Expect(ok).To(BeTrue())
	return tcp
}

// usageSite is a site whose radosgw stores each request's usage as it ends.
type usageSite struct{ *cephsite.Store }

func (s usageSite) Args() []string {
	return append(slices.Clone(s.Store.Args()), "--rgw-enable-usage-log=true", "--rgw-usage-log-flush-threshold=0")
}

func (g *postGateway) stored(ctx context.Context, rec *op.BucketRecord, name string) string {
	GinkgoHelper()
	st, err := g.store.StatObject(ctx, rec, meta.ObjKey{Name: name})
	Expect(err).NotTo(HaveOccurred())
	Expect(st.Exists).To(BeTrue(), name)
	var b strings.Builder
	Expect(g.store.ReadObject(ctx, st, op.ByteRange{Length: st.Size}, &b)).To(Succeed())
	return b.String()
}

func (a postAnswer) refusal() (code, message string) {
	GinkgoHelper()
	var doc struct{ Code, Message string }
	Expect(xml.Unmarshal([]byte(a.body), &doc)).To(Succeed(), "%.200s", a.body)
	return doc.Code, doc.Message
}

var _ = Describe("the POST object routes", cephtest.CheckCluster, func() {
	md5Of := func(data string) string {
		sum := md5.Sum([]byte(data)) //nolint:gosec // an ETag is an MD5
		return hex.EncodeToString(sum[:])
	}

	It("answers as the form's success fields ask, and stores the file whatever they say", func(ctx SpecContext) {
		const there = "http://app.example/done"
		g := newPostGateway(ctx, driver.Options{})
		query := func(data string) string {
			return "?bucket=plain&key=up%2Fa%20b%26.txt&etag=%22" + md5Of(data) + "%22"
		}
		for i, c := range []struct {
			name     string
			fields   []string
			status   int
			location func(data string) string
		}{
			{name: "none", status: 204},
			{name: "200", fields: []string{"success_action_status", "200"}, status: 200},
			{name: "201", fields: []string{"success_action_status", " 201 "}, status: 201},
			{name: "204", fields: []string{"success_action_status", "204"}, status: 204},
			{name: "a signed status", fields: []string{"success_action_status", "+200"}, status: 200},
			{name: "a negative status", fields: []string{"success_action_status", "-200"}, status: 204},
			{name: "a status past 32 bits", fields: []string{"success_action_status", "4294967497"}, status: 204},
			{name: "another status", fields: []string{"success_action_status", "404"}, status: 204},
			{name: "no number", fields: []string{"success_action_status", "201x"}, status: 204},
			{name: "an empty status", fields: []string{"success_action_status", ""}, status: 204},
			{
				name: "a redirect, before a status", fields: []string{"success_action_redirect", there, "success_action_status", "201"},
				status: 303, location: func(data string) string { return there + query(data) },
			},
			{name: "an empty redirect", fields: []string{"success_action_redirect", "", "success_action_status", "200"}, status: 200},
			{name: "a redirect that is no URL", fields: []string{"success_action_redirect", "http://[::1"}, status: 204},
			{name: "a redirect with a line end", fields: []string{"success_action_redirect", there + "\r\nSet-Cookie: a=b"}, status: 204},
		} {
			data := fmt.Sprintf("data %d", i)
			body := signedPostFields("alice", "plain", nil, append([]string{"key", "up/${filename}"}, c.fields...)...) +
				postFileHead("a b&.txt") + data + postFileEnd
			got := g.send(ctx, "/plain", strings.NewReader(body))

			Expect(got.status).To(Equal(c.status), "%s: %s", c.name, got.body)
			Expect(g.stored(ctx, g.plain, "up/a b&.txt")).To(Equal(data), c.name)
			want, etag := "", ""
			if c.location != nil {
				want = c.location(data)
			}
			if c.status == 204 {
				etag = `"` + md5Of(data) + `"`
			}
			Expect(got.header.Get("Location")).To(Equal(want), c.name)
			Expect(got.header.Get("ETag")).To(Equal(etag), c.name)
			Expect(got.header).NotTo(HaveKey("Set-Cookie"), c.name)
			Expect(got.header.Get("Accept-Ranges")).To(Equal("bytes"), c.name)
			if c.status != 201 {
				Expect(got.body).To(BeEmpty(), c.name)
				continue
			}
			Expect(got.header.Get("Content-Type")).To(Equal("application/xml"))
			Expect(got.body).To(Equal("<PostResponse><Location>" + g.url + "/plain/up%2Fa%20b%26.txt</Location><Bucket>plain</Bucket>" +
				"<Key>up/a b&amp;.txt</Key><ETag>&quot;" + md5Of(data) + "&quot;</ETag></PostResponse>"))
		}
	})

	It("names a tenant before its bucket, in a redirect and in a 201's document", func(ctx SpecContext) {
		g := newPostGateway(ctx, driver.Options{})
		send := func(fields ...string) postAnswer {
			body := signedPostFields("bob", "plain", nil, append([]string{"key", "k"}, fields...)...) + postFileHead("f") + "data" + postFileEnd
			return g.send(ctx, "/acme:plain", strings.NewReader(body))
		}
		got := send("success_action_redirect", "http://app.example/")
		Expect(got.status).To(Equal(303), got.body)
		Expect(got.header.Get("Location")).To(Equal("http://app.example/?tenant=acme&bucket=plain&key=k&etag=%22" + md5Of("data") + "%22"))
		got = send("success_action_status", "201")
		Expect(got.status).To(Equal(201), got.body)
		Expect(got.body).To(HavePrefix("<PostResponse><Location>" + g.url + "/acme:plain/k</Location><Tenant>acme</Tenant><Bucket>plain</Bucket>"))
		Expect(g.stored(ctx, g.acme, "k")).To(Equal("data"))
	})

	It("stores under the form's key a form sent to an object's URL", func(ctx SpecContext) {
		g := newPostGateway(ctx, driver.Options{})
		got := g.send(ctx, "/plain/other", strings.NewReader(signedPostFields("alice", "plain", nil, "key", "k")+postFileHead("f")+"data"+postFileEnd))
		Expect(got.status).To(Equal(204), got.body)
		Expect(g.stored(ctx, g.plain, "k")).To(Equal("data"))
		st, err := g.store.StatObject(ctx, g.plain, meta.ObjKey{Name: "other"})
		Expect(err).NotTo(HaveOccurred())
		Expect(st.Exists).To(BeFalse())
	})

	It("refuses a form whose tagging document holds anything S3 does not define, and stores nothing of it, where radosgw stores its file", func(ctx SpecContext) {
		g := newPostGateway(ctx, driver.Options{})
		post := func(key, tagging, data string) postAnswer {
			return g.send(ctx, "/plain", strings.NewReader(signedPostFields("alice", "plain", nil, "key", key, "tagging", tagging)+postFileHead("f")+data+postFileEnd))
		}
		Expect(post("old", taggingDoc(1), "old data").status).To(Equal(204))
		pool, ns, oid := g.store.Head(g.plain, meta.ObjKey{Name: "old"})
		g.store.Settle(g.plain, meta.ObjKey{Name: "old"})
		before := g.store.Site.Objects(pool, ns)
		Expect(before).To(HaveKey(oid))
		Expect(before[oid].Xattrs).To(HaveKey(tags.Attr))
		for name, doc := range undefinedTaggings {
			for _, key := range []string{"old", "new"} {
				By(name + ", to the key " + key)
				got := post(key, doc, "new data")
				Expect(got.status).To(Equal(400), got.body)
				code, message := got.refusal()
				Expect([]string{code, message}).To(Equal([]string{"InvalidArgument", "Invalid Tagging XML"}))
				Expect(g.store.Site.Objects(pool, ns)).To(Equal(before))
			}
		}
		listed, err := g.store.ListObjects(ctx, g.plain, op.ListObjectsParams{MaxKeys: 10})
		Expect(err).NotTo(HaveOccurred())
		Expect(listed.Entries).To(HaveExactElements(HaveField("Key.Name", "old")))
	})

	It("refuses a form whose tagging document holds anything S3 does not define on a versioned bucket, and adds no version and no index entry", func(ctx SpecContext) {
		g := newPostGateway(ctx, driver.Options{})
		g.plain.Info.Flags |= meta.BucketVersioned
		Expect(g.store.PutBucketInfo(ctx, g.plain)).To(Succeed())
		post := func(key, tagging, data string) postAnswer {
			return g.send(ctx, "/plain", strings.NewReader(signedPostFields("alice", "plain", nil, "key", key, "tagging", tagging)+postFileHead("f")+data+postFileEnd))
		}
		Expect(post("old", taggingDoc(1), "first").status).To(Equal(204))
		Expect(post("old", taggingDoc(2), "second").status).To(Equal(204))
		g.store.Settle(g.plain)
		listed, err := g.store.ListObjects(ctx, g.plain, op.ListObjectsParams{MaxKeys: 10, ListVersions: true})
		Expect(err).NotTo(HaveOccurred())
		Expect(listed.Entries).To(HaveLen(2))
		dataPool, dataNS, _ := g.store.Head(g.plain, meta.ObjKey{Name: "old"})
		indexPool, indexNS, _ := g.store.Shard(g.plain, "old")
		data, index := g.store.Site.Objects(dataPool, dataNS), g.store.Site.Objects(indexPool, indexNS)
		for name, doc := range undefinedTaggings {
			for _, key := range []string{"old", "new"} {
				By(name + ", to the key " + key)
				got := post(key, doc, "new data")
				Expect(got.status).To(Equal(400), got.body)
				code, message := got.refusal()
				Expect([]string{code, message}).To(Equal([]string{"InvalidArgument", "Invalid Tagging XML"}))
				Expect(g.store.Site.Objects(dataPool, dataNS)).To(Equal(data))
				Expect(g.store.Site.Objects(indexPool, indexNS)).To(Equal(index))
			}
		}
	})

	It("counts the whole form in the usage log's bytes received", func(ctx SpecContext) {
		g := newPostGateway(ctx, driver.Options{})
		body := signedPostFields("alice", "plain", nil, "key", "k") + postFileHead("f") + strings.Repeat("d", 1<<20) + postFileEnd
		Expect(g.send(ctx, "/plain", strings.NewReader(body)).status).To(Equal(204))
		Eventually(g.store.Usage).WithContext(ctx).WithTimeout(10 * time.Second).Should(ConsistOf(And(
			HaveField("Category", "post_obj"), HaveField("BytesReceived", BeEquivalentTo(len(body))),
		)))
	})

	It("refuses the bucket before the form, and the form before its credentials", func(ctx SpecContext) {
		g := newPostGateway(ctx, driver.Options{})
		code, _ := g.send(ctx, "/missing", strings.NewReader("x"), "Content-Type", "text/plain").refusal()
		Expect(code).To(Equal("NoSuchBucket"))
		got := g.send(ctx, "/plain", strings.NewReader("x"), "Content-Type", "text/plain")
		Expect(got.status).To(Equal(400))
		code, message := got.refusal()
		Expect([]string{code, message}).To(Equal([]string{"InvalidArgument", "Request Content-Type is not multipart/form-data"}))
		forged := strings.ReplaceAll(signedPostFields("alice", "plain", nil, "key", "k"), "AKalice", "AKbob") + postFileHead("f") + "data" + postFileEnd
		got = g.send(ctx, "/plain", strings.NewReader(forged))
		code, _ = got.refusal()
		Expect([]any{got.status, code}).To(Equal([]any{403, "AccessDenied"}))
		Expect(got.body).NotTo(ContainSubstring("browser upload"))
		st, err := g.store.StatObject(ctx, g.plain, meta.ObjKey{Name: "k"})
		Expect(err).NotTo(HaveOccurred())
		Expect(st.Exists).To(BeFalse())
	})

	It("answers a form its client cuts short RequestTimeout, wherever it is cut", func(ctx SpecContext) {
		logged := captureLogAt(slog.LevelInfo)
		g := newPostGateway(ctx, driver.Options{})
		form := signedPostFields("alice", "plain", nil, "key", "k")
		head := form + postFileHead("f")
		for _, sent := range []string{form[:200], head[:len(head)-3], head + "da"} {
			framings := map[string]string{fmt.Sprintf("Content-Length: %d", len(sent)+5000): sent}
			if sent != head+"da" { // a chunked form is refused for its missing length once its fields are read
				framings["Transfer-Encoding: chunked"] = fmt.Sprintf("%x\r\n%s", len(sent)+5000, sent)
				framings["Transfer-Encoding:  chunked"] = fmt.Sprintf("%x\r\n%s\r\n", len(sent), sent)
			}
			for framing, framed := range framings {
				conn := g.dial(ctx, "/plain", framing, framed)
				Expect(conn.CloseWrite()).To(Succeed())
				resp, err := http.ReadResponse(bufio.NewReader(conn), nil)
				Expect(err).NotTo(HaveOccurred())
				doc, err := io.ReadAll(resp.Body)
				Expect(err).NotTo(HaveOccurred())
				code, _ := postAnswer{resp.StatusCode, resp.Header, string(doc)}.refusal()
				Expect([]any{resp.StatusCode, code}).To(Equal([]any{400, "RequestTimeout"}), "%q cut after %d bytes", framing, len(sent))
			}
		}
		g.stop()
		Expect(logged.String()).NotTo(ContainSubstring(`"level":"ERROR"`))
		st, err := g.store.StatObject(ctx, g.plain, meta.ObjKey{Name: "k"})
		Expect(err).NotTo(HaveOccurred())
		Expect(st.Exists).To(BeFalse())
	})

	It("takes no more of the budget for a form no one has signed than it has sent", func(ctx SpecContext) {
		const forms = 300
		g := newPostGateway(ctx, driver.Options{MemoryLimit: 1 << 30})
		for range forms {
			g.dial(ctx, "/plain", "Content-Length: 5000", "-")
		}
		Eventually(func() int { return len(g.asked()) }).WithContext(ctx).WithTimeout(10 * time.Second).Should(BeNumerically(">=", 2*forms))
		Expect(g.store.MemoryBudgetStats().FormHeld).To(And(BeNumerically(">", 0), BeNumerically("<=", forms*1100)))
		got := g.send(ctx, "/plain", strings.NewReader(signedPostFields("alice", "plain", nil, "key", "k")+postFileHead("f")+"data"+postFileEnd))
		Expect(got.status).To(Equal(204), got.body)
	})

	It("gives a form's share back when its request panics", func(ctx SpecContext) {
		g := newPostGateway(ctx, driver.Options{MemoryLimit: 1 << 30})
		g.panics.Store(true)
		form := signedPostFields("alice", "plain", nil, "key", "k") + postFileHead("f") + "data" + postFileEnd
		got := g.send(ctx, "/plain", strings.NewReader(form))
		Expect(got.status).To(Equal(500))
		Expect(g.asked()).NotTo(BeEmpty())
		Eventually(func() int64 { return g.store.MemoryBudgetStats().FormHeld }).WithContext(ctx).WithTimeout(10 * time.Second).Should(BeZero())
		g.panics.Store(false)
		Expect(g.send(ctx, "/plain", strings.NewReader(form)).status).To(Equal(204))
	})

	It("refuses an encryption the request's headers ask for, by whether the request is secure", func(ctx SpecContext) {
		g := newPostGateway(ctx, driver.Options{})
		form := signedPostFields("alice", "plain", nil, "key", "k") + postFileHead("f") + "data" + postFileEnd
		kms := []string{"X-Amz-Server-Side-Encryption", "aws:kms", "X-Amz-Server-Side-Encryption-Aws-Kms-Key-Id", "key-1"}
		for _, c := range []struct {
			headers []string
			code    string
		}{
			{[]string{"X-Amz-Server-Side-Encryption", "AES256", "X-Forwarded-Proto", "https"}, "InvalidArgument"},
			{kms, "InvalidRequest"},
			{append(kms, "X-Forwarded-Proto", "https"), "InvalidArgument"},
		} {
			got := g.send(ctx, "/plain", strings.NewReader(form), c.headers...)
			Expect(got.status).To(Equal(400), "%v: %s", c.headers, got.body)
			code, _ := got.refusal()
			Expect(code).To(Equal(c.code), "%v", c.headers)
		}
		st, err := g.store.StatObject(ctx, g.plain, meta.ObjKey{Name: "k"})
		Expect(err).NotTo(HaveOccurred())
		Expect(st.Exists).To(BeFalse())
	})

	It("authorizes a form as its signer, whom the bucket may refuse", func(ctx SpecContext) {
		g := newPostGateway(ctx, driver.Options{})
		got := g.send(ctx, "/plain", strings.NewReader(signedPostFields("bob", "plain", nil, "key", "k")+postFileHead("f")+"data"+postFileEnd))
		code, _ := got.refusal()
		Expect([]any{got.status, code}).To(Equal([]any{403, "AccessDenied"}))
		st, err := g.store.StatObject(ctx, g.plain, meta.ObjKey{Name: "k"})
		Expect(err).NotTo(HaveOccurred())
		Expect(st.Exists).To(BeFalse())
	})

	It("takes a Signature Version 4 form as often as it is sent, until its policy expires", func(ctx SpecContext) {
		g := newPostGateway(ctx, driver.Options{})
		send := func(expires, data string) postAnswer {
			return g.send(ctx, "/plain", strings.NewReader(signedV4PostFields("alice", "plain", expires, "key", "k")+postFileHead("f")+data+postFileEnd))
		}
		for _, data := range []string{"once", "again"} {
			Expect(send("2099-01-01T00:00:00Z", data).status).To(Equal(204))
			Expect(g.stored(ctx, g.plain, "k")).To(Equal(data))
		}
		got := send("2026-12-24T00:00:00Z", "late")
		code, message := got.refusal()
		Expect([]any{got.status, code, message}).To(Equal([]any{403, "AccessDenied", "Policy expired"}))
		Expect(g.stored(ctx, g.plain, "k")).To(Equal("again"))
	})

	It("stores nothing of a form its bucket's quota has no room for, and lets go of its share", func(ctx SpecContext) {
		g := newPostGateway(ctx, driver.Options{MemoryLimit: 1 << 30})
		g.plain.Info.Quota = meta.Quota{Enabled: true, MaxSize: 100 << 10, MaxObjects: -1}
		Expect(g.store.PutBucketInfo(ctx, g.plain)).To(Succeed())
		send := func(key string, n int) postAnswer {
			return g.send(ctx, "/plain", strings.NewReader(signedPostFields("alice", "plain", nil, "key", key)+postFileHead("f")+strings.Repeat("d", n)+postFileEnd))
		}
		Expect(send("fits", 10<<10).status).To(Equal(204))
		got := send("over", 200<<10)
		code, _ := got.refusal()
		Expect([]any{got.status, code}).To(Equal([]any{403, "QuotaExceeded"}))
		st, err := g.store.StatObject(ctx, g.plain, meta.ObjKey{Name: "over"})
		Expect(err).NotTo(HaveOccurred())
		Expect(st.Exists).To(BeFalse())
		Eventually(func() int64 { return g.store.MemoryBudgetStats().FormHeld }).WithContext(ctx).WithTimeout(10 * time.Second).Should(BeZero())
	})

	It("logs a form's usage as a radosgw does, but for its bytes and a cut form's bucket", func(ctx SpecContext) {
		g := newPostGateway(ctx, driver.Options{})
		radosgw := rgwpause.Start(ctx, usageSite{g.store})
		pool, ns, oid := g.store.UsageShard("alice")
		// The two gateways' entries, as the form's bucket and what is counted.
		type counted struct {
			bucket                    string
			ops, successful, received uint64
		}
		before := map[string]counted{}
		theirs := func() []counted {
			var out []counted
			for _, e := range g.store.Site.UsageEntries(pool, ns, oid) {
				u, ok := e.UsageMap["post_obj"]
				if !ok {
					continue
				}
				was := before[e.Bucket]
				if u.Ops > was.ops {
					out = append(out, counted{e.Bucket, u.Ops - was.ops, u.SuccessfulOps - was.successful, u.BytesReceived - was.received})
				}
			}
			return out
		}
		form := signedPostFields("alice", "plain", nil, "key", "k") + postFileHead("f") + "data" + postFileEnd
		for _, c := range []struct {
			name, body, bucket, theirBucket string
			cut, successful                 int
		}{
			{"stored", form, "plain", "plain", 0, 1},
			{"refused", strings.Replace(form, "AKalice", "AKbob", 1), "plain", "plain", 0, 0},
			{"cut", form[:len(form)-60], "plain", "-", 60, 0},
		} {
			for _, url := range []string{g.url, radosgw.URL} {
				conn := g.dialAt(ctx, url, "/plain", fmt.Sprintf("Content-Length: %d", len(c.body)+c.cut), c.body)
				if c.cut > 0 {
					Expect(conn.CloseWrite()).To(Succeed())
				}
				resp, err := http.ReadResponse(bufio.NewReader(conn), nil)
				Expect(err).NotTo(HaveOccurred())
				GinkgoWriter.Printf("%s at %s: %s\n", c.name, url, resp.Status)
			}
			Eventually(theirs).WithContext(ctx).WithTimeout(10*time.Second).Should(
				ConsistOf(counted{c.theirBucket, 1, uint64(c.successful), 0}), c.name) //nolint:gosec // 0 or 1
			for _, e := range g.store.Site.UsageEntries(pool, ns, oid) {
				u := e.UsageMap["post_obj"]
				before[e.Bucket] = counted{e.Bucket, u.Ops, u.SuccessfulOps, u.BytesReceived}
			}
			var ours op.UsageEntry
			Eventually(func() int { return len(g.store.Usage()) }).WithContext(ctx).WithTimeout(10 * time.Second).Should(BeNumerically(">", 0))
			entries := g.store.Usage()
			ours = entries[len(entries)-1]
			Expect(counted{ours.Bucket, ours.Ops, ours.SuccessfulOps, ours.BytesReceived}).To(
				Equal(counted{c.bucket, 1, uint64(c.successful), uint64(len(c.body))}), c.name) //nolint:gosec // 0 or 1
			Expect(ours.Category).To(Equal("post_obj"))
		}
	})

	It("sends a policy refusal's message whole, and logs its start", func(ctx SpecContext) {
		logged := captureLogAt(slog.LevelDebug)
		g := newPostGateway(ctx, driver.Options{})
		value := strings.Repeat("v", 1<<20)
		body := signedPostFields("alice", "plain", []string{`["eq", "$x-amz-meta-a", "` + value + `"]`}, "key", "k") +
			postFields("x-amz-meta-a", "other") + postFileHead("f") + "data" + postFileEnd
		got := g.send(ctx, "/plain", strings.NewReader(body))
		Expect(got.status).To(Equal(403))
		_, message := got.refusal()
		Expect(message).To(ContainSubstring(value))
		g.stop() // the request is logged after its client has the answer
		var line string
		for l := range strings.Lines(logged.String()) {
			Expect(len(l)).To(BeNumerically("<", 4096), "%.200s", l)
			if strings.Contains(l, "POST object refused") {
				line = l
			}
		}
		Expect(line).To(And(ContainSubstring(`"code":"AccessDenied"`), ContainSubstring("vvvv")))
	})

	It("holds a slow client's largest form in the memory budget, and lets go of it before the file", func(ctx SpecContext) {
		const mib = 1 << 20
		g := newPostGateway(ctx, driver.Options{MemoryLimit: 1 << 30})
		held := func() int64 { return g.store.MemoryBudgetStats().FormHeld }
		// live is the heap in use beside the buffers the budget counts as the
		// store's.
		live := func() int64 {
			g.store.Site.ResetCounters()
			st := g.store.MemoryBudgetStats()
			runtime.GC()
			var m runtime.MemStats
			runtime.ReadMemStats(&m)
			return int64(m.HeapAlloc) - st.PieceHeld - st.HoldHeld //nolint:gosec // a heap is no 8 EiB
		}
		// "x-ignore-" fields need no condition.
		big := func(n int) string { return strings.Repeat("0123456789abcdef", n/16) }
		first := postFields("x-ignore-a", big(7*mib/4))
		second := postFields("x-ignore-b", big(mib/4)) + signedPostFields("alice", "plain", nil, "key", "k")
		third, last := postFileHead(big(11*mib/4))+"da", "ta"+postFileEnd
		length := int64(len(first) + len(second) + len(third) + len(last))
		before := live()
		r, w := io.Pipe()
		done := make(chan postAnswer, 1)
		go func() {
			defer GinkgoRecover()
			done <- g.send(ctx, "/plain", slowForm{r, length})
		}()
		write := func(s string) {
			GinkgoHelper()
			_, err := io.Copy(w, strings.NewReader(s))
			Expect(err).NotTo(HaveOccurred())
		}
		write(first)
		Eventually(held).WithContext(ctx).WithTimeout(10*time.Second).Should(BeNumerically(">", 8*mib), "while the fields are read")
		write(second + third)
		Eventually(held).WithContext(ctx).WithTimeout(10*time.Second).Should(And(BeNumerically(">", 0), BeNumerically("<", mib/4)), "while the file is read")
		Eventually(func() int64 { return live() - before }).WithContext(ctx).WithTimeout(10*time.Second).Should(BeNumerically("<", 3*mib/2),
			"while the file is read")
		// The client's own copy was in the first reading, so it stays for the last.
		runtime.KeepAlive([]string{first, second, third})

		write(last)
		Expect(w.Close()).To(Succeed())
		var got postAnswer
		Eventually(done).WithContext(ctx).WithTimeout(10 * time.Second).Should(Receive(&got))
		Expect(got.status).To(Equal(204), got.body)
		Expect(g.stored(ctx, g.plain, "k")).To(Equal("data"))
		Eventually(held).WithContext(ctx).WithTimeout(10 * time.Second).Should(BeZero())
	})

	It("counts whatever the write keeps of a form for as long as the client sends its file", func(ctx SpecContext) {
		const most = 4<<20 - 4096
		pad, blank := strings.Repeat("x", most), strings.Repeat(" ", most)
		g := newPostGateway(ctx, driver.Options{MemoryLimit: 1 << 30})
		// Anyone may write, so a form needs no policy to name its fields.
		owner := acl.Owner{ID: meta.ParseOwner("alice"), DisplayName: "ALICE"}
		public, err := acl.Canned(owner, owner, "public-read-write")
		Expect(err).NotTo(HaveOccurred())
		e := denc.NewEncoder()
		public.Encode(e, g.store.Release())
		g.plain.Attrs[meta.AttrACL] = e.Bytes()
		Expect(g.store.PutBucketInfo(ctx, g.plain)).To(Succeed())
		var small strings.Builder
		for i := range 45000 {
			small.WriteString(postFields(fmt.Sprintf("x-amz-meta-%d", i), "v"))
		}
		for _, c := range []struct{ name, fields string }{
			{"a checksum's value", postFields("key", "k", "x-amz-checksum-algorithm", "CRC32C", "x-amz-checksum-crc32c", pad)},
			{"a checksum's value of no named algorithm", postFields("key", "k", "x-amz-checksum-sha256", pad)},
			{"a list of trailers", postFields("key", "k", "x-amz-trailer", "x-amz-checksum-crc32,"+pad)},
			{"a list of empty trailers", postFields("key", "k", "x-amz-trailer", "x-amz-checksum-crc32"+strings.Repeat(",", most))},
			{"one attribute", postFields("key", "k", "x-amz-meta-a", pad)},
			{"many attributes", postFields("key", "k") + small.String()},
			{"a redirect", postFields("key", "k", "success_action_redirect", "http://app.example/"+pad)},
			{"a padded status", postFields("key", "k", "success_action_status", "200"+blank)},
			{"a padded key", postFields("key", "k"+blank)},
			{"a padded acl", postFields("key", "k", "acl", "private"+blank)},
			{"a padded storage class", postFields("key", "k", "x-amz-storage-class", "STANDARD"+blank)},
			{"a padded tag set", postFields("key", "k", "tagging",
				"<Tagging><TagSet><Tag><Key>a</Key><Value>b</Value></Tag>"+blank+"</TagSet></Tagging>")},
			{"a padded key id", strings.Replace(signedPostFields("alice", "plain", nil, "key", "k"), "AKalice", "AKalice"+blank, 1)},
		} {
			form := c.fields + postFileHead("f") + "da"
			g.mu.Lock()
			g.shares = nil
			g.mu.Unlock()
			live := func() int64 {
				g.store.Site.ResetCounters()
				runtime.GC()
				st := g.store.MemoryBudgetStats()
				var m runtime.MemStats
				runtime.ReadMemStats(&m)
				return int64(m.HeapAlloc) - st.PieceHeld - st.HoldHeld //nolint:gosec // a heap is no 8 EiB
			}
			before := live()
			r, w := io.Pipe()
			req, err := http.NewRequestWithContext(ctx, http.MethodPost, g.url+"/plain", r)
			Expect(err).NotTo(HaveOccurred())
			req.ContentLength = int64(len(form)) + 100
			req.Header.Set("Content-Type", "multipart/form-data; boundary="+postBoundary)
			gone := make(chan string, 1)
			go func() {
				defer GinkgoRecover()
				resp, doErr := http.DefaultClient.Do(req)
				if doErr != nil {
					gone <- ""
					return
				}
				body, readErr := io.ReadAll(resp.Body)
				Expect(readErr).NotTo(HaveOccurred())
				Expect(resp.Body.Close()).To(Succeed())
				gone <- resp.Status + ": " + string(body)
			}()
			_, err = io.Copy(w, strings.NewReader(form))
			Expect(err).NotTo(HaveOccurred(), c.name)
			// The share shrinks once the fields are judged.
			Eventually(func() bool {
				asked := g.asked()
				return len(asked) > 1 && asked[len(asked)-1] < slices.Max(asked)
			}).WithContext(ctx).WithTimeout(10*time.Second).Should(BeTrue(), c.name)
			held := g.store.MemoryBudgetStats().FormHeld
			Eventually(func() int64 { return live() - before }).WithContext(ctx).WithTimeout(10*time.Second).
				Should(BeNumerically("<", held+1<<20), c.name)
			runtime.KeepAlive(form)
			Expect(w.CloseWithError(io.ErrUnexpectedEOF)).To(Succeed())
			var answer string
			Eventually(gone).WithContext(ctx).WithTimeout(10*time.Second).Should(Receive(&answer), c.name)
			Expect(answer).To(BeEmpty(), c.name)
			Eventually(func() int64 { return g.store.MemoryBudgetStats().FormHeld }).WithContext(ctx).WithTimeout(10 * time.Second).Should(BeZero())
		}
	})

	It("draws for a policy before it is parsed, once its signature is good", func(ctx SpecContext) {
		g := newPostGateway(ctx, driver.Options{MemoryLimit: 1 << 30})
		policy := strings.Repeat(" ", 300<<10)
		form := signedPostFields("alice", "plain", []string{policy + `{"key": "k"}`}, "key", "k") + postFileHead("f") + "data" + postFileEnd
		cost := int64(48 * len(policy))
		got := g.send(ctx, "/plain", strings.NewReader(strings.Replace(form, "AKalice", "AKbob", 1)))
		Expect(got.status).To(Equal(403), got.body)
		Expect(g.asked()).To(HaveEach(BeNumerically("<", cost)), "a forged form")
		got = g.send(ctx, "/plain", strings.NewReader(form))
		Expect(got.status).To(Equal(204), got.body)
		Expect(g.asked()).To(ContainElement(BeNumerically(">", cost)))
	})

	It("answers SlowDown when the budget has no room for the form to grow", func(ctx SpecContext) {
		g := newPostGateway(ctx, driver.Options{MemoryLimit: 1 << 30})
		blocker, stop := context.WithCancel(ctx)
		defer stop()
		stats := g.store.MemoryBudgetStats()
		Expect(g.store.FormShare(blocker).Hold(ctx, stats.FormCap-(1<<20))).To(Succeed())
		form := signedPostFields("alice", "plain", nil, "key", "k") + postFields("x-ignore-a", strings.Repeat("x", 1<<20)) +
			postFileHead("f") + "data" + postFileEnd
		got := g.send(ctx, "/plain", bytes.NewReader([]byte(form)))
		code, _ := got.refusal()
		Expect([]any{got.status, code}).To(Equal([]any{503, "SlowDown"}))
		stop()
		Eventually(func() int { return g.send(ctx, "/plain", bytes.NewReader([]byte(form))).status }).WithContext(ctx).WithTimeout(10 * time.Second).Should(Equal(204))
	})
})
