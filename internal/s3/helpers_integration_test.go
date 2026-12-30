//go:build integration

package s3_test

import (
	"bytes"
	"context"
	"crypto/md5" //nolint:gosec // an S3 ETag and the name of an SSE-C key are MD5s
	"encoding/base64"
	"encoding/hex"
	"encoding/xml"
	"io"
	"log/slog"
	"maps"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strconv"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jhoblitt/rgw-go/internal/acl"
	"github.com/jhoblitt/rgw-go/internal/authz"
	"github.com/jhoblitt/rgw-go/internal/cephconf"
	"github.com/jhoblitt/rgw-go/internal/denc"
	"github.com/jhoblitt/rgw-go/internal/meta"
	"github.com/jhoblitt/rgw-go/internal/op"
	"github.com/jhoblitt/rgw-go/internal/s3"
	"github.com/jhoblitt/rgw-go/internal/tags"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephsite"
)

func md5Of(b []byte) string {
	sum := md5.Sum(b) //nolint:gosec // an S3 ETag is an MD5
	return hex.EncodeToString(sum[:])
}

func encodeTags(set tags.Set) []byte {
	e := denc.NewEncoder()
	set.Encode(e, denc.Squid)
	return e.Bytes()
}

// The messages a v19.2.7 and a v20.2.4 radosgw without a key server answered
// with, recorded on 2026-12-23 (docs/exclusions.md, "What radosgw answers
// without a key server"), and the two rgw-go gives a name sent empty that
// radosgw takes for none (docs/differences.md).
const (
	msgPair         = "Server side error - can't do sse-c & sse-kms|sse-s3"
	msgUndecodable  = "Server side error - can't decode bucket_encryption_conf"
	msgIncomplete   = "incomplete rest sse parms: %s not valid without kms"
	msgMismatch     = "algorithm <%s> but got sse-kms attributes"
	msgRetrieve     = "Failed to retrieve the actual key, kms-keyid: "
	msgKeyIDMissing = "Server Side Encryption with KMS managed key requires HTTP header x-amz-server-side-encryption-aws-kms-key-id"
	msgAlgorithm    = "Server Side Encryption with KMS managed key requires HTTP header x-amz-server-side-encryption : aws:kms or AES256"
	msgEmptySSEC    = "Requests specifying Server Side Encryption with Customer provided keys must not send a server-side-encryption-customer header with no value."

	msgContextBase64   = "bad context: attempt to decode a value not in base64 char set"
	msgContextNotJSON  = "bad context: did not consume all of input: @ 1"
	msgContextTrailing = "bad context: did not consume all of input: @ 3"
	msgContextNUL      = "bad context: did not consume all of input: @ 2"
	msgContextCut      = "bad context: parse error: @ 5 Invalid value."
	msgContextArray    = "context: internal error adding defaults"
	msgContextNumber   = "context: can't make canonical"
)

// writeAnswer is one write's answer: 200, or the status, code and message of
// its error document.
type writeAnswer struct {
	Status        int
	Code, Message string
}

func badArgument(msg string) writeAnswer { return writeAnswer{400, "InvalidArgument", msg} }

// answered is rec's answer, the message read back from the document.
func answered(rec *httptest.ResponseRecorder) writeAnswer {
	GinkgoHelper()
	if rec.Code < 300 {
		return writeAnswer{Status: rec.Code}
	}
	var doc struct{ Code, Message string }
	Expect(xml.Unmarshal(rec.Body.Bytes(), &doc)).To(Succeed(), rec.Body.String())
	return writeAnswer{rec.Code, doc.Code, doc.Message}
}

// encryptedUploadKey is the SSE-C key encryptedUpload's upload names.
func encryptedUploadKey() []byte { return bytes.Repeat([]byte{7}, 32) }

// overTLS is the origin of a request httptest sends over TLS.
const overTLS = "https://s3.example.com"

// sseCRequest is the SSE-C headers that name key, as a ListParts sends them.
func sseCRequest(key []byte) []string {
	sum := md5.Sum(key) //nolint:gosec // SSE-C names its key by the key's MD5
	return []string{
		"X-Amz-Server-Side-Encryption-Customer-Algorithm", "AES256",
		"X-Amz-Server-Side-Encryption-Customer-Key", base64.StdEncoding.EncodeToString(key),
		"X-Amz-Server-Side-Encryption-Customer-Key-Md5", base64.StdEncoding.EncodeToString(sum[:]),
	}
}

const (
	sseCAlgorithmHeader = "X-Amz-Server-Side-Encryption-Customer-Algorithm"
	sseCCopyAlgorithm   = "X-Amz-Copy-Source-Server-Side-Encryption-Customer-Algorithm"
)

// beganEncrypted stores alice's upload of k in plain as a radosgw stores one
// it began with mode, its meta object holding the crypt attrs
// rgw_s3_prepare_encrypt gives it
// (https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_crypt.cc#L1045-L1315 at v20.2.4),
// SSE-C's naming encryptedUploadKey, and returns its id. rgw-go refuses
// every write that asks for encryption, so only the store makes one.
func (w *writeWorld) beganEncrypted(ctx context.Context, mode string) string {
	GinkgoHelper()
	return w.beganEncryptedWith(ctx, mode, op.UploadChecksum{})
}

// beganEncryptedWith is beganEncrypted of an upload created with checksum
// uc, which the store keeps on Tentacle alone.
func (w *writeWorld) beganEncryptedWith(ctx context.Context, mode string, uc op.UploadChecksum) string {
	GinkgoHelper()
	owner := meta.UserOwner(w.alice.Info.UserID)
	keySel := bytes.Repeat([]byte{9}, 32)
	attrs := map[string][]byte{meta.AttrACL: encodeACL(acl.DefaultPolicy(owner, "Alice")), meta.AttrCryptMode: []byte(mode)}
	switch mode {
	case "SSE-C-AES256":
		sum := md5.Sum(encryptedUploadKey()) //nolint:gosec // SSE-C names its key by the key's MD5
		attrs[meta.AttrCryptKeyMD5] = sum[:]
	case "SSE-KMS", "AES256":
		attrs[meta.AttrCryptKeyID] = []byte("kid")
		attrs[meta.AttrCryptPrefix+"keysel"] = keySel
		attrs[meta.AttrCryptPrefix+"context"] = []byte(`{"aws:s3:arn":"arn:aws:s3:::plain/k"}`)
	case "RGW-AUTO":
		attrs[meta.AttrCryptPrefix+"keysel"] = keySel
	}
	up, err := w.store.CreateUpload(ctx, w.bucket(ctx), meta.ObjKey{Name: "k"}, op.UploadParams{
		Owner: owner, OwnerName: "Alice", Placement: meta.PlacementRule{Name: "default-placement"}, Attrs: attrs, Checksum: uc,
	})
	Expect(err).NotTo(HaveOccurred())
	return up.ID
}

// plainUploadWithPart begins alice's upload of k in plain, with no crypt
// mode and a part of "x", and returns its id.
func plainUploadWithPart(w *writeWorld) string {
	GinkgoHelper()
	id := w.initUpload(w.alice, "/plain/k")
	Expect(w.send(w.alice, http.MethodPut, overTLS+"/plain/k?uploadId="+id+"&partNumber=1", "x").Code).To(Equal(200))
	return id
}

// completePlain sends alice's completion of upload id of k in plain, naming
// its part of "x", over TLS, authenticated on route, with query added and
// each pair of hdr.
func completePlain(w *writeWorld, route op.AuthRoute, id, query string, hdr ...string) *httptest.ResponseRecorder {
	return w.sendAllOn(route, w.alice, http.MethodPost, overTLS+withQuery("/plain/k?uploadId="+id, query), completion(md5Hex("x")), hdr...)
}

// expectNotCompleted checks that k in plain is not completed, and that upload
// id and its part stay.
func expectNotCompleted(ctx context.Context, w *writeWorld, id string, rel denc.Release) {
	GinkgoHelper()
	Expect(w.stat(ctx, "k").Exists).To(BeFalse(), "release %d: nothing is completed", rel)
	Expect(w.uploads(ctx)).To(HaveLen(1), "release %d: the upload stays", rel)
	Expect(w.parts(ctx, "k", id)).To(HaveLen(1), "release %d: its part stays", rel)
}

// serveWorld serves w as alice behind a real HTTP server, so that a spec
// sees the framing a client sees.
func serveWorld(w *writeWorld) *httptest.Server {
	srv := httptest.NewServer(s3.NewHandler(w.env, authAs(w.alice), testConfig(s3.Config{})))
	DeferCleanup(srv.Close)
	return srv
}

// doRequest sends method, path and body to srv; hdr alternates header names
// and values. The response comes back unread.
func doRequest(ctx context.Context, srv *httptest.Server, method, path, body string, hdr ...string) *http.Response {
	GinkgoHelper()
	req, err := http.NewRequestWithContext(ctx, method, srv.URL+path, strings.NewReader(body))
	Expect(err).NotTo(HaveOccurred())
	for i := 0; i+1 < len(hdr); i += 2 {
		req.Header.Set(hdr[i], hdr[i+1])
	}
	resp, err := srv.Client().Do(req)
	Expect(err).NotTo(HaveOccurred())
	return resp
}

func encodePublicAccess(b acl.PublicAccessBlock) []byte {
	e := denc.NewEncoder()
	b.Encode(e, denc.Squid)
	return e.Bytes()
}

// captureLog is captureLogAt at slog's default level, info.
func captureLog() *bytes.Buffer { return captureLogAt(slog.LevelInfo) }

// writeWorld is the store the object write specs run on: alice's bucket
// "plain", whose ACL is her private default under "Alice", holding "src"
// ("hello", alice's ACL), and bob, who owns nothing, authorized by the
// policy evaluator. A storeless spec's has alice alone.
type writeWorld struct {
	store      *cephsite.Store
	env        *op.Env
	conf       cephconf.MapGetter
	alice, bob *op.UserRecord
}

func newWriteWorld(ctx context.Context, rel denc.Release) *writeWorld {
	GinkgoHelper()
	return newWriteWorldAt(ctx, rel, writeMtime)
}

// newWriteWorldAt is newWriteWorld with the store's clock at mtime.
func newWriteWorldAt(ctx context.Context, rel denc.Release, mtime time.Time) *writeWorld {
	GinkgoHelper()
	alice := meta.UserInfo{UserID: meta.UserID{ID: "alice"}, DisplayName: "Alice", OpMask: op.OpTypeAll}
	store := newStore(ctx, storeConfig{Release: rel, Now: at(mtime)})
	w := &writeWorld{store: store, conf: cephconf.MapGetter{}}
	w.alice = store.AddUser(alice)
	w.bob = store.AddUser(meta.UserInfo{UserID: meta.UserID{ID: "bob"}, DisplayName: "Bob", OpMask: op.OpTypeAll})
	w.env = testEnv(store)
	w.env.Authz = authz.New(authz.DefaultConfig(rel))
	w.env.Conf = cephconf.NewOptions(w.conf)
	owner := meta.UserOwner(w.alice.Info.UserID)
	_, err := store.CreateBucket(ctx, op.CreateBucketParams{
		Name: "plain", Owner: owner, Placement: meta.PlacementRule{Name: "default-placement"},
		Attrs: map[string][]byte{meta.AttrACL: encodeACL(acl.DefaultPolicy(owner, "Alice"))},
	})
	Expect(err).NotTo(HaveOccurred())
	w.put(ctx, "src", "hello", nil)
	return w
}

// handler is the world's handler as who, built after the spec set its
// configuration.
func (w *writeWorld) handler(who *op.UserRecord) http.Handler {
	return s3.NewHandler(w.env, authAs(who), testConfig(s3.Config{}))
}

// send serves method and target as who with body, sent with its length
// when it is not empty; hdr alternates header names and values.
func (w *writeWorld) send(who *op.UserRecord, method, target, body string, hdr ...string) *httptest.ResponseRecorder {
	var b io.Reader
	if body != "" {
		b = strings.NewReader(body)
	}
	return serveReq(w.handler(who), method, target, b, hdr...)
}

// sendTampered serves alice's method and target with body, whose payload
// check fails where the body ends.
func (w *writeWorld) sendTampered(method, target, body string, hdr ...string) *httptest.ResponseRecorder {
	auth := s3.AuthenticatorFunc(func(context.Context, *http.Request, op.PayloadForms) (*op.AuthResult, error) {
		return &op.AuthResult{
			Identity:      op.Identity{User: &w.alice.Info, Owner: meta.UserOwner(w.alice.Info.UserID), OpMask: w.alice.Info.OpMask},
			Body:          &failingBody{r: strings.NewReader(body), err: op.ErrContentSHA256Mismatch},
			ContentLength: int64(len(body)),
		}, nil
	})
	return serveReq(s3.NewHandler(w.env, auth, testConfig(s3.Config{})), method, target, strings.NewReader(body), hdr...)
}

// bucket is plain as stored.
func (w *writeWorld) bucket(ctx context.Context) *op.BucketRecord {
	GinkgoHelper()
	rec, err := w.store.GetBucketUncached(ctx, "", "plain")
	Expect(err).NotTo(HaveOccurred())
	return rec
}

// put stores key in plain with data, alice's ACL and attrs.
func (w *writeWorld) put(ctx context.Context, key, data string, attrs map[string][]byte) {
	GinkgoHelper()
	all := map[string][]byte{meta.AttrACL: encodeACL(acl.DefaultPolicy(meta.UserOwner(w.alice.Info.UserID), "Alice"))}
	maps.Copy(all, attrs)
	_, err := w.store.PutObject(ctx, w.bucket(ctx), meta.ObjKey{Name: key}, strings.NewReader(data), op.PutParams{Size: int64(len(data)), Attrs: all})
	Expect(err).NotTo(HaveOccurred())
}

// stat is key's state in plain.
func (w *writeWorld) stat(ctx context.Context, key string) *op.ObjectState {
	GinkgoHelper()
	st, err := w.store.StatObject(ctx, w.bucket(ctx), meta.ObjKey{Name: key})
	Expect(err).NotTo(HaveOccurred())
	return st
}

// setBucketAttrs sets attrs on plain.
func (w *writeWorld) setBucketAttrs(ctx context.Context, set map[string][]byte) {
	GinkgoHelper()
	Expect(w.store.PutBucketAttrs(ctx, w.bucket(ctx), set, nil)).To(Succeed())
}

// setBucketInfo changes plain's info through edit.
func (w *writeWorld) setBucketInfo(ctx context.Context, edit func(*meta.BucketInfo)) {
	GinkgoHelper()
	rec := w.bucket(ctx)
	edit(&rec.Info)
	Expect(w.store.PutBucketInfo(ctx, rec)).To(Succeed())
}

// grantBob gives bob perm on plain's ACL beside alice's FULL_CONTROL.
func (w *writeWorld) grantBob(ctx context.Context, perm acl.Permission) {
	GinkgoHelper()
	p := acl.DefaultPolicy(meta.UserOwner(w.alice.Info.UserID), "Alice")
	p.ACL.AddGrant(acl.Grant{Type: acl.GranteeCanonUser, ID: meta.ParseOwner("bob"), Name: "Bob", Permission: perm})
	w.setBucketAttrs(ctx, map[string][]byte{meta.AttrACL: encodeACL(p)})
}

func md5Hex(s string) string {
	sum := md5.Sum([]byte(s)) //nolint:gosec // an ETag is an MD5
	return hex.EncodeToString(sum[:])
}

func md5B64(s string) string {
	sum := md5.Sum([]byte(s)) //nolint:gosec // a Content-MD5 is an MD5
	return base64.StdEncoding.EncodeToString(sum[:])
}

// failingBody yields data and then, where it would end, err: a verifying
// reader whose payload check failed.
type failingBody struct {
	r   io.Reader
	err error
}

func (b *failingBody) Read(p []byte) (int, error) {
	n, err := b.r.Read(p)
	if err == io.EOF {
		return n, b.err
	}
	return n, err
}

var uploadIDPattern = regexp.MustCompile(`<UploadId>([^<]+)</UploadId>`)

// initUpload creates an upload of target, which may carry a query, as who
// and returns its id.
func (w *writeWorld) initUpload(who *op.UserRecord, target string, hdr ...string) string {
	GinkgoHelper()
	return initUploadOn(w.handler(who), target, hdr...)
}

// initUploadOn creates an upload of target, which may carry a query,
// through h and returns its id.
func initUploadOn(h http.Handler, target string, hdr ...string) string {
	GinkgoHelper()
	sep := "?"
	if strings.Contains(target, "?") {
		sep = "&"
	}
	rec := serveReq(h, http.MethodPost, target+sep+"uploads", nil, hdr...)
	Expect(rec.Code).To(Equal(200), rec.Body.String())
	m := uploadIDPattern.FindStringSubmatch(rec.Body.String())
	Expect(m).To(HaveLen(2), rec.Body.String())
	return m[1]
}

// upload is the upload id of key as the store holds it.
func (w *writeWorld) upload(ctx context.Context, key, id string) (*op.Upload, error) {
	return w.store.GetUpload(ctx, w.bucket(ctx), meta.ObjKey{Name: key}, id)
}

// uploads lists plain's uploads as the store holds them.
func (w *writeWorld) uploads(ctx context.Context) []op.Upload {
	GinkgoHelper()
	res, err := w.store.ListUploads(ctx, w.bucket(ctx), op.ListUploadsParams{MaxUploads: 1000})
	Expect(err).NotTo(HaveOccurred())
	return res.Uploads
}

// parts lists the parts of upload id of key as the store holds them.
func (w *writeWorld) parts(ctx context.Context, key, id string) []op.Part {
	GinkgoHelper()
	up, err := w.upload(ctx, key, id)
	Expect(err).NotTo(HaveOccurred())
	res, err := w.store.ListParts(ctx, up, 0, 1000)
	Expect(err).NotTo(HaveOccurred())
	return res.Parts
}

// completion is a CompleteMultipartUpload document naming each part by its
// number and ETag.
func completion(etags ...string) string {
	var b strings.Builder
	b.WriteString("<CompleteMultipartUpload>")
	for i, e := range etags {
		b.WriteString("<Part><PartNumber>" + strconv.Itoa(i+1) + `</PartNumber><ETag>"` + e + `"</ETag></Part>`)
	}
	b.WriteString("</CompleteMultipartUpload>")
	return b.String()
}

// capturedParts is a multipart store that records the PutParams of each
// part it writes.
type capturedParts struct {
	op.MultipartStore
	params *[]op.PutParams
}

func (c capturedParts) PutPart(ctx context.Context, up *op.Upload, n int, body io.Reader, p op.PutParams) (*op.PartResult, error) {
	*c.params = append(*c.params, p)
	return c.MultipartStore.PutPart(ctx, up, n, body, p)
}

// storedStateHeaders are headers that make a CreateMultipartUpload, a
// PutObject or a CopyObject consult the bucket, the grantees or the source,
// none of them refused by the request alone.
func storedStateHeaders() []string {
	return append(partStateHeaders(), "X-Amz-Acl", "public-read")
}

// partStateHeaders are storedStateHeaders for a part, which takes no ACL
// header.
func partStateHeaders() []string {
	return []string{"X-Amz-Object-Lock-Legal-Hold", "ON", "X-Amz-Storage-Class", "NOPE", "Content-MD5", md5B64("x")}
}

// configureStoredState gives plain everything a refusal could depend on: object
// lock, versioning, a quota no write fits, a default encryption and a block of
// public ACLs.
func (w *writeWorld) configureStoredState(ctx context.Context) {
	GinkgoHelper()
	w.setBucketInfo(ctx, func(i *meta.BucketInfo) {
		i.Flags |= meta.BucketObjLockEnabled | meta.BucketVersioned
		i.Quota = meta.Quota{MaxSize: -1, MaxObjects: 0, Enabled: true}
	})
	w.setBucketAttrs(ctx, map[string][]byte{
		op.AttrBucketEncryption: {1},
		op.AttrPublicAccess:     encodePublicAccess(acl.PublicAccessBlock{BlockPublicACLs: true}),
	})
}

// sendAllOn is sendAll authenticated on route, which decides whether the
// policy's environment reads the query's encryption parameters.
func (w *writeWorld) sendAllOn(route op.AuthRoute, who *op.UserRecord, method, target, body string, hdr ...string) *httptest.ResponseRecorder {
	var b io.Reader
	if body != "" {
		b = strings.NewReader(body)
	}
	req := httptest.NewRequestWithContext(GinkgoT().Context(), method, target, b)
	for i := 0; i+1 < len(hdr); i += 2 {
		req.Header.Add(hdr[i], hdr[i+1])
	}
	rec := httptest.NewRecorder()
	s3.NewHandler(w.env, authAsOn(who, route), testConfig(s3.Config{})).ServeHTTP(rec, req)
	return rec
}

// withQuery is target with query added, which may be empty.
func withQuery(target, query string) string {
	switch {
	case query == "":
		return target
	case strings.Contains(target, "?"):
		return target + "&" + query
	}
	return target + "?" + query
}
