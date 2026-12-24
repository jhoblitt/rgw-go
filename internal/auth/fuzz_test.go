package auth

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/textproto"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	v4 "github.com/aws/aws-sdk-go-v2/aws/signer/v4"

	"github.com/jhoblitt/rgw-go/internal/denc"
	"github.com/jhoblitt/rgw-go/internal/meta"
	"github.com/jhoblitt/rgw-go/internal/op"
	"github.com/jhoblitt/rgw-go/internal/op/opfakes"
	"github.com/jhoblitt/rgw-go/internal/s3"
	"github.com/jhoblitt/rgw-go/internal/vhost"
)

const (
	// fuzzMaxWire bounds a fuzzed request: its head is far below the
	// frontend's header limit, and a body adds nothing a target reads past.
	fuzzMaxWire = 8 << 10
	// fuzzHost is the gateway's one S3 name in every target.
	fuzzHost = "s3.example.com"
	// anyForms is put_obj's payload forms, the only route that takes both.
	anyForms = op.PayloadSigned | op.PayloadChunked
)

func fuzzNames() vhost.Names { return vhost.Names{S3: []string{fuzzHost}} }

// fuzzVerifier is a verifier at signingTime under fuzzNames whose store
// holds testAccessKey with testSecret and no other key. Each call builds its
// own fake: a counterfeiter fake keeps the arguments of every call it takes,
// which a fuzz run would grow without bound.
func fuzzVerifier() *Verifier {
	info := meta.NewUserInfo()
	info.UserID = meta.UserID{ID: "fuzz"}
	info.AccessKeys = map[string]meta.AccessKey{testAccessKey: {ID: testAccessKey, Secret: testSecret, Active: true}}
	store := &opfakes.FakeUserStore{}
	store.GetUserByAccessKeyCalls(func(_ context.Context, key string) (*op.UserRecord, error) {
		if key != testAccessKey {
			return nil, op.ErrNoSuchUser
		}
		return &op.UserRecord{Info: info}, nil
	})
	store.GetUserReturns(nil, op.ErrNoSuchUser)
	cfg := DefaultConfig()
	cfg.HostNames = fuzzNames()
	cfg.Now = func() time.Time { return signingTime }
	return New(cfg, store, nil)
}

func tokenByte(c byte) bool {
	return isAlnum(c) || strings.IndexByte("!#$%&'*+-.^_`|~", c) >= 0
}

func hostByte(c byte) bool {
	return isAlnum(c) || strings.IndexByte("!$%&()*+,-.:;=[']_~", c) >= 0
}

// serverRequest is the request net/http's HTTP/1 server hands a handler for
// the bytes raw, and false where the server answers them itself. It is
// http.ReadRequest and the checks conn.readRequest makes of what that
// returns (net/http/server.go:1062-1087 at Go 1.27.3): an HTTP/1 version, a
// Host header on HTTP/1.1, a Host of host bytes, header names that are
// tokens and values without a control byte but the tab. http.ReadRequest
// drops the Host header it promotes, so the head is read a second time for
// it.
func serverRequest(ctx context.Context, raw []byte) (*http.Request, bool) {
	req, err := http.ReadRequest(bufio.NewReader(bytes.NewReader(raw)))
	if err != nil || req.ProtoMajor != 1 {
		return nil, false
	}
	tp := textproto.NewReader(bufio.NewReader(bytes.NewReader(raw)))
	if _, err = tp.ReadLine(); err != nil {
		return nil, false
	}
	hdr, err := tp.ReadMIMEHeader()
	if err != nil {
		return nil, false
	}
	hosts := hdr["Host"]
	if req.ProtoAtLeast(1, 1) && len(hosts) == 0 && req.Method != http.MethodConnect {
		return nil, false
	}
	if len(hosts) == 1 && strings.IndexFunc(hosts[0], func(r rune) bool { return r > 0x7f || !hostByte(byte(r)) }) >= 0 {
		return nil, false
	}
	for name, values := range hdr {
		if name == "" || strings.IndexFunc(name, func(r rune) bool { return r > 0x7f || !tokenByte(byte(r)) }) >= 0 {
			return nil, false
		}
		for _, v := range values {
			for i := range len(v) {
				if c := v[i]; c != '\t' && (c < ' ' || c == 0x7f) {
					return nil, false
				}
			}
		}
	}
	return req.WithContext(ctx), true
}

// wireHead is an HTTP/1.1 request head: the request line, the Host header,
// each header of hdrs in order, and the empty line.
func wireHead(method, target, host string, hdrs [][2]string) []byte {
	var b bytes.Buffer
	fmt.Fprintf(&b, "%s %s HTTP/1.1\r\nHost: %s\r\n", method, target, host)
	for _, h := range hdrs {
		fmt.Fprintf(&b, "%s: %s\r\n", h[0], h[1])
	}
	b.WriteString("\r\n")
	return b.Bytes()
}

// awsEscape is the URI encoding AWS's signers send: every byte but an
// unreserved one, and '/' when keepSlash, as %XX in upper case.
func awsEscape(s string, keepSlash bool) string {
	var b strings.Builder
	for i := range len(s) {
		c := s[i]
		if isAlnum(c) || strings.IndexByte("-_.~", c) >= 0 || c == '/' && keepSlash {
			b.WriteByte(c)
			continue
		}
		fmt.Fprintf(&b, "%%%02X", c)
	}
	return b.String()
}

// printable reports whether s is a header value every signer canonicalizes
// alike: printable ASCII with no space at either end.
func printable(s string) bool {
	if s == "" || s[0] == ' ' || s[len(s)-1] == ' ' {
		return false
	}
	for i := range len(s) {
		if s[i] < ' ' || s[i] > '~' {
			return false
		}
	}
	return true
}

// splice is b with del%4 bytes at pos replaced by ins.
func splice(b []byte, pos uint16, del uint8, ins []byte) []byte {
	p := int(pos) % (len(b) + 1)
	d := min(int(del)%4, len(b)-p)
	return slices.Concat(b[:p], ins, b[p+d:])
}

// vectorSeeds is the request each testdata/v4 and testdata/v2 vector
// describes, as its client sends it.
func vectorSeeds(f *testing.F) [][]byte {
	var seeds [][]byte
	frame := func(method, target, host string, headers map[string][]string, authorization, body string) {
		var hdrs [][2]string
		for _, name := range slices.Sorted(maps.Keys(headers)) {
			for _, v := range headers[name] {
				hdrs = append(hdrs, [2]string{name, v})
			}
		}
		if authorization != "" {
			hdrs = append(hdrs, [2]string{"Authorization", authorization})
		}
		if body != "" {
			hdrs = append(hdrs, [2]string{"Content-Length", strconv.Itoa(len(body))})
		}
		seeds = append(seeds, append(wireHead(method, target, host, hdrs), body...))
	}
	load := func(dir string, each func(raw []byte) error) {
		paths, err := filepath.Glob(filepath.Join("testdata", dir, "*.json"))
		if err != nil || len(paths) == 0 {
			f.Fatalf("no vectors under testdata/%s: %v", dir, err)
		}
		for _, path := range paths {
			raw, err := os.ReadFile(path)
			if err == nil {
				err = each(raw)
			}
			if err != nil {
				f.Fatalf("%s: %v", path, err)
			}
		}
	}
	load("v4", func(raw []byte) error {
		v := &v4Vector{}
		if err := json.Unmarshal(raw, v); err != nil {
			return err
		}
		authorization := ""
		if !v.Presigned {
			authorization = v.authorization()
		}
		frame(v.Method, v.target(), v.Host, v.Headers, authorization, v.Body)
		return nil
	})
	load("v2", func(raw []byte) error {
		v := &v2Vector{}
		if err := json.Unmarshal(raw, v); err != nil {
			return err
		}
		sig := v.Signature
		if sig == "" {
			sig = v2Sign(v.Secret, v.Expect.StringToSign)
		}
		target, authorization := v.Target, "AWS "+v.Expect.AccessKey+":"+sig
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
			authorization = ""
		}
		frame(v.Method, target, v.Host, v.Headers, authorization, "")
		return nil
	})
	return seeds
}

// wireOutcome is what Verifier.Authenticate makes of a request, in values
// that compare.
type wireOutcome struct {
	err                   string
	anonymous, unverified bool
	accessKey             string
	route                 op.AuthRoute
	payloadHash           string
	contentLength         int64
	body, bodyErr         string
}

// authenticateWire authenticates the request the bytes raw are, checks the
// result against what any request may get, and returns it. It is nil where
// net/http's server answers raw itself.
func authenticateWire(t *testing.T, raw []byte) *wireOutcome {
	t.Helper()
	req, ok := serverRequest(t.Context(), raw)
	if !ok {
		return nil
	}
	res, err := fuzzVerifier().Authenticate(t.Context(), req, anyForms)
	if err != nil {
		opErr, ok := errors.AsType[*op.Error](err)
		if !ok || res != nil {
			t.Fatalf("%q: refused with %T %v and the result %v", raw, err, err, res)
		}
		if (opErr.Status < 400 || opErr.Status > 499) && !errors.Is(err, op.ErrNotImplemented) {
			t.Fatalf("%q: refused with status %d: %v", raw, opErr.Status, err)
		}
		return &wireOutcome{err: err.Error()}
	}
	if res == nil {
		t.Fatalf("%q: neither a result nor an error", raw)
	}
	id := res.Identity
	out := &wireOutcome{
		anonymous: id.Anonymous, unverified: id.Unverified, accessKey: id.AccessKey, route: res.Route,
		payloadHash: res.PayloadSHA256, contentLength: res.ContentLength,
	}
	authorizations := req.Header.Values("Authorization")
	signedHeader := len(authorizations) > 0 && authorizations[len(authorizations)-1] != ""
	switch {
	case id.Anonymous != (res.Route == op.RouteAnonymous):
		t.Fatalf("%q: anonymous is %t on route %d", raw, id.Anonymous, res.Route)
	case id.Anonymous && (signedHeader && req.Method != http.MethodOptions || id.Unverified || id.AccessKey != ""):
		t.Fatalf("%q: served as anonymous with Authorization %q, unverified %t, key %q", raw, authorizations, id.Unverified, id.AccessKey)
	case id.Anonymous && (res.Body != nil || res.PayloadSHA256 != unsignedPayload || res.ContentLength != req.ContentLength):
		t.Fatalf("%q: an anonymous result with a body %v, hash %q or length %d", raw, res.Body, res.PayloadSHA256, res.ContentLength)
	case !id.Anonymous && id.AccessKey != testAccessKey:
		t.Fatalf("%q: authenticated as the key %q, which the store does not hold", raw, id.AccessKey)
	case !id.Anonymous && !slices.Contains([]op.AuthRoute{op.RouteSigV2Header, op.RouteSigV2Query, op.RouteSigV4Header, op.RouteSigV4Query}, res.Route):
		t.Fatalf("%q: a signed result on route %d", raw, res.Route)
	case id.Unverified != (!id.Anonymous && req.Method == http.MethodOptions):
		t.Fatalf("%q: unverified is %t for a %s", raw, id.Unverified, req.Method)
	case res.Body != nil && res.Route != op.RouteSigV4Header && res.Route != op.RouteSigV4Query:
		t.Fatalf("%q: a verifying body on route %d", raw, res.Route)
	}
	if res.Body != nil {
		// A verifying reader strips framing or passes the body through, so
		// it never yields more than the request holds.
		got, err := io.ReadAll(io.LimitReader(res.Body, int64(len(raw))+1))
		if len(got) > len(raw) {
			t.Fatalf("%q: the body reads as more than the request's %d bytes", raw, len(raw))
		}
		out.body = string(got)
		if err != nil {
			out.bodyErr = err.Error()
			if opErr, ok := errors.AsType[*op.Error](err); ok && (opErr.Status < 400 || opErr.Status > 499) {
				t.Fatalf("%q: the body ends with status %d: %v", raw, opErr.Status, err)
			}
		}
	}
	return out
}

// FuzzAuthenticate authenticates arbitrary bytes as net/http's server would
// hand them to the handler. Authenticate must not panic, and must answer a
// result or an *op.Error of a 4xx status or NotImplemented, the same on both
// of two calls. Only an unsigned request is anonymous, only a preflight
// unverified, a signed result names the one key the store holds, and a
// verifying body yields no more than the request held and ends in io.EOF, a
// 4xx *op.Error or the body's own error. go test runs the seeds, the
// requests of testdata/v4 and testdata/v2; go test -fuzz=FuzzAuthenticate
// explores from them.
func FuzzAuthenticate(f *testing.F) {
	for _, seed := range vectorSeeds(f) {
		f.Add(seed)
	}
	f.Add([]byte("OPTIONS /b/k HTTP/1.1\r\nHost: s3.example.com\r\nAuthorization: AWS AKIDEXAMPLE:x\r\nDate: Sun, 30 Aug 2015 12:36:00 GMT\r\nAccess-Control-Request-Method: GET\r\n\r\n"))
	f.Add([]byte("GET http://bkt.s3.example.com/k?acl HTTP/1.1\r\nHost: ignored\r\nAuthorization: AWS4-HMAC-SHA256 Credential=AKIDEXAMPLE/20150830/us-east-1/s3/aws4_request,SignedHeaders=host,Signature=00\r\nX-Amz-Date: 20150830T123600Z\r\n\r\n"))
	f.Add([]byte("PUT /b/k HTTP/1.1\r\nHost: s3.example.com\r\nAuthorization: AWS4-HMAC-SHA256 Credential=AKIDEXAMPLE/20150830/us-east-1/s3/aws4_request, SignedHeaders=host;x-amz-content-sha256;x-amz-date;x-amz-decoded-content-length, Signature=00\r\nX-Amz-Date: 20150830T123600Z\r\nX-Amz-Content-Sha256: STREAMING-UNSIGNED-PAYLOAD-TRAILER\r\nX-Amz-Decoded-Content-Length: 11\r\nX-Amz-Trailer: x-amz-checksum-crc32\r\nTransfer-Encoding: chunked\r\n\r\n35\r\nb\r\nhello world\r\n0\r\nx-amz-checksum-crc32:DUoRhQ==\r\n\r\n\r\n0\r\n\r\n"))
	f.Fuzz(func(t *testing.T, raw []byte) {
		if len(raw) > fuzzMaxWire {
			return
		}
		first := authenticateWire(t, raw)
		if first == nil {
			return
		}
		if second := authenticateWire(t, raw); *first != *second {
			t.Fatalf("%q: authenticated as %+v and then as %+v", raw, *first, *second)
		}
	})
}

var (
	agreementMethods = [...]string{http.MethodGet, http.MethodPut, http.MethodPost, http.MethodDelete, http.MethodHead}
	// agreementParams are query parameters S3 routes on or reads, and one it
	// does not know.
	agreementParams = [...]string{
		"versionId", "uploadId", "partNumber", "tagging", "acl", "uploads", "delete", "prefix",
		"max-keys", "list-type", "response-content-type", "x",
	}
	// v2Signed are the sub-resources a SigV2 signature covers with their
	// value: signedSubresourcesV2 but for encryption and object-lock, which
	// radosgw never signs, and policy, which is signed without its value.
	v2Signed = [...]string{
		"acl", "cors", "delete", "lifecycle", "location", "logging", "notification", "partNumber",
		"policyStatus", "publicAccessBlock", "requestPayment", "response-cache-control",
		"response-content-disposition", "response-content-encoding", "response-content-language",
		"response-content-type", "response-expires", "tagging", "torrent", "uploadId", "uploads",
		"versionId", "versioning", "versions", "website",
	}
	// v2Params are the ones of v2Signed a fuzzed request carries.
	v2Params = [...]string{
		"acl", "cors", "delete", "lifecycle", "location", "partNumber", "policyStatus",
		"response-content-type", "tagging", "uploadId", "uploads", "versionId", "versioning",
		"versions", "website",
	}
)

// pick is the one or two distinct names of from that sel's nibbles choose.
func pick(from []string, sel uint8) []string {
	var names []string
	for _, i := range []int{int(sel & 0x0f), int(sel >> 4)} {
		if i < len(from) && !slices.Contains(names, from[i]) {
			names = append(names, from[i])
		}
	}
	return names
}

// served is how the S3 handler reads req, as text: the route Dispatch picks
// at each release, the tenant, bucket, object and version ParseRequest
// names, each query argument, and the value of each header of names as
// op.HeaderValue reads it, less the white space a signature need not cover:
// all of it for an exempt header (foldExempt) and for one outside x-amz- but
// decidingHeaders.
// It is false for a request the router or the parse refuses before
// authentication.
func served(req *http.Request, names []string) (string, bool) {
	cfg := s3.Config{DNSNames: fuzzNames().S3}
	if _, query := vhost.RequestTarget(req); s3.MalformedPath(req, cfg.HostNames()) || s3.AmbiguousQuery(query) {
		return "", false
	}
	p, err := s3.ParseRequest(req, cfg, signingTime)
	if err != nil {
		return "", false
	}
	r := p.Req
	var b strings.Builder
	for _, rel := range []denc.Release{denc.Squid, denc.Tentacle} {
		route, err := s3.Dispatch(r, rel)
		if err != nil {
			route.Name = "refused: " + err.Error()
		}
		fmt.Fprintf(&b, "%s: %s\n", rel, route.Name)
	}
	fmt.Fprintf(&b, "%s host=%q tenant=%q bucket=%q object=%q version=%q\n", r.Method, r.Host, r.Tenant, r.Bucket, r.Object.Name, r.Object.Instance)
	for _, k := range slices.Sorted(maps.Keys(r.Query)) {
		if k != "" {
			fmt.Fprintf(&b, "?%q=%q\n", k, r.Query[k])
		}
	}
	for _, name := range names {
		v, ok := op.HeaderValue(req.Header, name)
		if name == payloadHashHeader && !ok {
			// A request without the header is signed, and its body read, as
			// one that sends UNSIGNED-PAYLOAD (expectedPayloadHash).
			v, ok = unsignedPayload, true
		}
		switch {
		case ok && (strings.HasPrefix(name, "x-amz-") || decidingHeaders[name]) && !foldExempt(name, v):
			fmt.Fprintf(&b, "%s: %q\n", name, v)
		case ok:
			fmt.Fprintf(&b, "%s: %q\n", name, strings.Fields(v))
		}
	}
	return b.String(), true
}

// coveredHeaders are the header names a view of a and b compares: signed,
// and every x-amz- header either carries, which a signature must cover.
func coveredHeaders(signed []string, a, b *http.Request) []string {
	names := map[string]bool{}
	for _, name := range signed {
		if name != "" && asciiLower(name) != "host" {
			names[asciiLower(name)] = true
		}
	}
	for _, req := range []*http.Request{a, b} {
		for name := range req.Header {
			if lower := asciiLower(name); strings.HasPrefix(lower, "x-amz-") {
				names[lower] = true
			}
		}
	}
	return slices.Sorted(maps.Keys(names))
}

// sdkSigned is method on target at host with hdrs and body as
// aws-sdk-go-v2's S3 signer signs it at signingTime, presigned for 300
// seconds or in its Authorization header, over the body's hash when
// signedPayload and UNSIGNED-PAYLOAD otherwise: the head its client sends.
func sdkSigned(ctx context.Context, method, host, target string, hdrs http.Header, body []byte, presigned, signedPayload bool) ([]byte, error) {
	creq, err := http.NewRequestWithContext(ctx, method, "http://"+host+target, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	maps.Copy(creq.Header, hdrs)
	signer := v4.NewSigner(func(o *v4.SignerOptions) { o.DisableURIPathEscaping = true })
	sent := creq.Header
	if presigned {
		q := creq.URL.Query()
		q.Set("X-Amz-Expires", "300")
		creq.URL.RawQuery = q.Encode()
		signedURL, signedHeaders, err := signer.PresignHTTP(ctx, testCredentials(), creq, unsignedPayload, "s3", "us-east-1", signingTime)
		if err != nil {
			return nil, err
		}
		u, err := url.Parse(signedURL)
		if err != nil {
			return nil, err
		}
		target, sent = u.RequestURI(), signedHeaders
	} else {
		hash := unsignedPayload
		if signedPayload {
			hash = sha256Hex(string(body))
		}
		creq.Header.Set("X-Amz-Content-Sha256", hash)
		if err := signer.SignHTTP(ctx, testCredentials(), creq, hash, "s3", "us-east-1", signingTime); err != nil {
			return nil, err
		}
		target = creq.URL.RequestURI()
	}
	var lines [][2]string
	for _, name := range slices.Sorted(maps.Keys(sent)) {
		if name == "Host" || name == "Content-Length" {
			continue
		}
		for _, v := range sent[name] {
			lines = append(lines, [2]string{name, v})
		}
	}
	if len(body) > 0 {
		lines = append(lines, [2]string{"Content-Length", strconv.Itoa(len(body))})
	}
	return wireHead(method, target, host, lines), nil
}

// FuzzSigV4Agreement holds SigV4's canonical request to the request the S3
// handler serves. It builds a request from the fuzzed bucket, key, query
// values and header value, each sent as AWS's signers encode it, and has
// aws-sdk-go-v2's signer sign it with a known key, in its Authorization
// header or presigned: Authenticate must grant it, and a signed body must
// read back whole. It then replaces up to three bytes of the head with up to
// 48 others. If Authenticate still grants the changed request to the key,
// its signature covers the change, so the handler must serve it as it serves
// the signed one: the same route at each release, tenant, bucket, object,
// version and query arguments, and the same value of every signed or x-amz-
// header (served). go test runs the seeds; go test -fuzz=FuzzSigV4Agreement
// explores from them.
func FuzzSigV4Agreement(f *testing.F) {
	f.Add(uint8(0), "bucket", "key", uint8(0xf0), "v1", "", "", []byte(nil), uint8(0), uint16(0), uint8(0), []byte(nil))
	f.Add(uint8(1), "bucket", "a b/c+d%e?f#g\x00\xff", uint8(0x21), "upload id", "7", "meta  value", []byte("hello"), uint8(0x0c), uint16(14), uint8(1), []byte("K"))
	f.Add(uint8(3), "bkt", "key", uint8(0xf3), "", "", "", []byte(nil), uint8(0x03), uint16(9), uint8(0), []byte("%"))
	f.Add(uint8(0), "bucket", "key", uint8(0x7a), "text/plain", "a&b=c", "", []byte(nil), uint8(0x01), uint16(40), uint8(2), []byte("%2f"))
	f.Add(uint8(2), "bucket", "key", uint8(0xf5), "", "", "v", []byte("body"), uint8(0x04), uint16(200), uint8(0), []byte("\r\nX-Amz-Meta-Fz: w"))
	f.Fuzz(func(t *testing.T, method uint8, bucket, key string, params uint8, v1, v2, metaValue string, body []byte, flags uint8, pos uint16, del uint8, ins []byte) {
		if len(bucket) > 63 || len(key) > 256 || len(v1) > 128 || len(v2) > 128 || len(metaValue) > 128 || len(body) > 1024 || len(ins) > 48 {
			return
		}
		presigned, hosted, signedPayload, typed := flags&1 != 0, flags&2 != 0, flags&4 != 0, flags&8 != 0
		host, path := fuzzHost, "/"+bucket+"/"+key
		if hosted {
			host, path = "bkt."+fuzzHost, "/"+key
		}
		target := awsEscape(path, true)
		var pairs []string
		for i, name := range pick(agreementParams[:], params) {
			pairs = append(pairs, name+"="+awsEscape([]string{v1, v2}[i], false))
		}
		if len(pairs) > 0 {
			target += "?" + strings.Join(pairs, "&")
		}
		hdrs := http.Header{}
		if typed {
			hdrs.Set("Content-Type", "text/plain")
		}
		if printable(metaValue) {
			hdrs.Set("X-Amz-Meta-Fz", metaValue)
		}
		ctx := t.Context()
		head, err := sdkSigned(ctx, agreementMethods[int(method)%len(agreementMethods)], host, target, hdrs, body, presigned, signedPayload)
		if err != nil {
			t.Fatalf("the reference signer refuses %q: %v", target, err)
		}
		signed, ok := serverRequest(ctx, slices.Concat(head, body))
		if !ok {
			t.Fatalf("net/http's server refuses the signed request %q", head)
		}
		d, err := authDataV4(newRequestView(signed), presigned, &Config{UseRados: true}, signingTime)
		if err != nil {
			t.Fatalf("%q: the request the reference signer signed is refused: %v", head, err)
		}
		res, err := fuzzVerifier().Authenticate(ctx, signed, anyForms)
		if err != nil || res.Identity.AccessKey != testAccessKey || res.Identity.Unverified {
			t.Fatalf("%q: the request the reference signer signed is not granted to its key: %v, %v\ncanonical request %q", head, res, err, d.canonicalRequest)
		}
		if res.Body != nil {
			if got, readErr := io.ReadAll(res.Body); readErr != nil || !bytes.Equal(got, body) {
				t.Fatalf("%q: the signed body %q reads as %q, %v", head, body, got, readErr)
			}
		}

		changedHead := splice(head, pos, del, ins)
		if bytes.Equal(changedHead, head) {
			return
		}
		changed, ok := serverRequest(ctx, slices.Concat(changedHead, body))
		if !ok {
			return
		}
		res, err = fuzzVerifier().Authenticate(ctx, changed, anyForms)
		if err != nil || res.Identity.Anonymous || res.Identity.Unverified {
			return
		}
		names := coveredHeaders(strings.Split(d.v4.signedHeaders, ";"), signed, changed)
		got, ok := served(changed, names)
		if !ok {
			return
		}
		if want, _ := served(signed, names); got != want {
			t.Fatalf("the signature of\n%q\nis granted to\n%q\nwhich is served as\n%s\nwhere the signed request is served as\n%s", head, changedHead, got, want)
		}
	})
}

// v2StringToSign is SigV2's string to sign as AWS documents it (Amazon S3's
// "Signing and authenticating REST requests"): the method, Content-MD5,
// Content-Type and the date or Expires, a line each; the x-amz- headers by
// lower-case name, in order; and the resource, the bucket a virtual-hosted
// Host names, the path as sent, and the sub-resources in order with their
// decoded values.
func v2StringToSign(method, contentType, date string, amz map[string]string, resource string, subs map[string]string) string {
	var b strings.Builder
	fmt.Fprintf(&b, "%s\n\n%s\n%s\n", method, contentType, date)
	for _, name := range slices.Sorted(maps.Keys(amz)) {
		fmt.Fprintf(&b, "%s:%s\n", name, amz[name])
	}
	b.WriteString(resource)
	sep := "?"
	for _, name := range slices.Sorted(maps.Keys(subs)) {
		b.WriteString(sep + name)
		if subs[name] != "" {
			b.WriteString("=" + subs[name])
		}
		sep = "&"
	}
	return b.String()
}

// servedV2 is served for a SigV2 request: what its string to sign names
// that the handler reads, which is the method, the bucket and object, the
// sub-resources of v2Signed, whether the query holds policy, and the headers
// of names. Expires is left out: only authentication reads it, as far as its
// first NUL, which is all the string to sign holds of it.
func servedV2(req *http.Request, names []string) (string, bool) {
	cfg := s3.Config{DNSNames: fuzzNames().S3}
	if _, query := vhost.RequestTarget(req); s3.MalformedPath(req, cfg.HostNames()) || s3.AmbiguousQuery(query) {
		return "", false
	}
	p, err := s3.ParseRequest(req, cfg, signingTime)
	if err != nil {
		return "", false
	}
	r := p.Req
	var b strings.Builder
	fmt.Fprintf(&b, "%s tenant=%q bucket=%q object=%q\n", r.Method, r.Tenant, r.Bucket, r.Object.Name)
	for _, k := range v2Signed {
		if v, ok := r.Query[k]; ok {
			fmt.Fprintf(&b, "?%q=%q\n", k, v)
		}
	}
	fmt.Fprintf(&b, "policy=%t\n", r.Query.Has("policy"))
	for _, name := range names {
		if v, ok := op.HeaderValue(req.Header, name); ok {
			fmt.Fprintf(&b, "%s: %q\n", name, v)
		}
	}
	return b.String(), true
}

// FuzzSigV2Agreement holds SigV2's string to sign to the request the S3
// handler serves, as FuzzSigV4Agreement does for SigV4. It builds a request
// from the fuzzed bucket, key, sub-resource values, Content-Type and meta
// value, and signs the string AWS documents for it with a known key, in its
// Authorization header or presigned. authDataV2 must build that same string,
// and Authenticate must grant the request unless it is one rgw-go refuses
// once authenticated (packedSubresourceV2, expiresLineBreak, queryMetaV2).
// It then replaces up to three bytes of the head with up to 48 others. If
// Authenticate still grants the changed request to the key, the handler must
// read from it what the string to sign names as it reads the signed one
// (servedV2). SigV2 signs no other query argument, so the route is not
// compared. go test runs the seeds; go test -fuzz=FuzzSigV2Agreement
// explores from them.
func FuzzSigV2Agreement(f *testing.F) {
	f.Add(uint8(0), "bucket", "key", uint8(0xf0), "", "", "", "", uint8(0), uint16(0), uint8(0), []byte(nil))
	f.Add(uint8(1), "bucket", "a b/c+d%e", uint8(0x7e), "upload id", "9", "text/plain", "meta  value", uint8(0x04), uint16(12), uint8(1), []byte("K"))
	f.Add(uint8(0), "bkt", "key", uint8(0xfb), "text/plain", "", "", "", uint8(0x03), uint16(30), uint8(0), []byte("%"))
	f.Add(uint8(3), "bucket", "key", uint8(0xfc), "", "", "", "v", uint8(0x00), uint16(22), uint8(0), []byte("&versions"))
	f.Add(uint8(0), "bucket", "key", uint8(0xf0), "", "", "", "", uint8(0), uint16(len("GET /bucket/key?acl=")), uint8(0), []byte("&key&policy"))
	f.Fuzz(func(t *testing.T, method uint8, bucket, key string, params uint8, v1, v2, contentType, metaValue string, flags uint8, pos uint16, del uint8, ins []byte) {
		if len(bucket) > 63 || len(key) > 256 || len(v1) > 128 || len(v2) > 128 || len(contentType) > 64 || len(metaValue) > 128 || len(ins) > 48 {
			return
		}
		presigned, hosted, amzDate := flags&1 != 0, flags&2 != 0, flags&4 != 0
		verb := agreementMethods[int(method)%len(agreementMethods)]
		host, path, resource := fuzzHost, awsEscape("/"+bucket+"/"+key, true), ""
		if hosted {
			host, path, resource = "bkt."+fuzzHost, awsEscape("/"+key, true), "/bkt"
		}
		resource += path
		target, subs := path, map[string]string{}
		var pairs []string
		for i, name := range pick(v2Params[:], params) {
			subs[name] = []string{v1, v2}[i]
			pairs = append(pairs, name+"="+awsEscape(subs[name], false))
		}
		if len(pairs) > 0 {
			target += "?" + strings.Join(pairs, "&")
		}
		const httpDate = "Sun, 30 Aug 2015 12:36:00 GMT"
		var hdrs [][2]string
		amz := map[string]string{}
		if !printable(contentType) {
			contentType = ""
		}
		if contentType != "" {
			hdrs = append(hdrs, [2]string{"Content-Type", contentType})
		}
		if printable(metaValue) {
			hdrs = append(hdrs, [2]string{"X-Amz-Meta-Fz", metaValue})
			amz["x-amz-meta-fz"] = metaValue
		}
		date := strconv.FormatInt(signingTime.Unix()+300, 10)
		switch {
		case presigned:
		case amzDate:
			hdrs = append(hdrs, [2]string{"X-Amz-Date", httpDate})
			amz["x-amz-date"], date = httpDate, ""
		default:
			hdrs = append(hdrs, [2]string{"Date", httpDate})
			date = httpDate
		}
		sts := v2StringToSign(verb, contentType, date, amz, resource, subs)
		sig := v2Sign(testSecret, sts)
		if presigned {
			sep := "&"
			if len(subs) == 0 {
				sep = "?"
			}
			target += sep + "AWSAccessKeyId=" + testAccessKey + "&Expires=" + date + "&Signature=" + url.QueryEscape(sig)
		} else {
			hdrs = append(hdrs, [2]string{"Authorization", "AWS " + testAccessKey + ":" + sig})
		}
		ctx := t.Context()
		head := wireHead(verb, target, host, hdrs)
		signed, ok := serverRequest(ctx, head)
		if !ok {
			t.Fatalf("net/http's server refuses the signed request %q", head)
		}
		cfg := DefaultConfig()
		cfg.HostNames = fuzzNames()
		rv := newRequestView(signed)
		d, err := authDataV2(rv, &cfg, signingTime)
		if err != nil || d.stringToSign != sts {
			t.Fatalf("%q: the string to sign is %q, %v, where AWS documents %q", head, d.stringToSign, err, sts)
		}
		refused := packedSubresourceV2(rv)
		if presigned && refused == nil {
			if refused = expiresLineBreak(rv); refused == nil {
				_, refused = queryMetaV2(rv)
			}
		}
		res, err := fuzzVerifier().Authenticate(ctx, signed, anyForms)
		switch {
		case refused != nil && errors.Is(err, op.ErrAccessDenied):
			return
		case err != nil || refused != nil || res.Identity.AccessKey != testAccessKey || res.Identity.Unverified:
			t.Fatalf("%q: signed over %q, granted as %v, %v, with the refusal %v", head, sts, res, err, refused)
		}

		changedHead := splice(head, pos, del, ins)
		if bytes.Equal(changedHead, head) {
			return
		}
		changed, ok := serverRequest(ctx, changedHead)
		if !ok {
			return
		}
		res, err = fuzzVerifier().Authenticate(ctx, changed, anyForms)
		if err != nil || res.Identity.Anonymous || res.Identity.Unverified {
			return
		}
		signedNames := []string{"content-md5", "content-type"}
		if !presigned {
			signedNames = append(signedNames, "date")
		}
		names := coveredHeaders(signedNames, signed, changed)
		got, ok := servedV2(changed, names)
		if !ok {
			return
		}
		if want, _ := servedV2(signed, names); got != want {
			t.Fatalf("the signature of\n%q\nis granted to\n%q\nwhich is served as\n%s\nwhere the signed request is served as\n%s", head, changedHead, got, want)
		}
	})
}
