package auth

import (
	"bytes"
	"errors"
	"io"
	"maps"
	"net/http"
	"strconv"
	"strings"
	"testing"

	"github.com/jhoblitt/rgw-go/internal/op"
	"github.com/jhoblitt/rgw-go/internal/rgwtext"
)

// FuzzParseV4Credentials reads arbitrary Authorization and X-Amz-Date
// values on the header route, as net/http's server delivers them. A refusal
// must be InvalidArgument, AccessDenied or RequestTimeTooSkewed. Credentials
// it accepts hold a key without a '/', a credential of four '/' naming
// aws4_request, each field as the header spells it, and a date within the
// skew. The query route must then read the same credentials from a
// presigned URL that carries them, and refuse one whose signed headers or
// signature is empty. go test runs the seeds; go test
// -fuzz=FuzzParseV4Credentials explores from them.
func FuzzParseV4Credentials(f *testing.F) {
	const credential = "Credential=" + testAccessKey + "/" + testScope
	for _, seed := range []string{
		aws4Algorithm + " " + credential + ", SignedHeaders=host;x-amz-date, Signature=abc",
		aws4Algorithm + " " + credential + ",SignedHeaders=host,Signature=abc",
		aws4Algorithm + "\t Signature = abc ,, SignedHeaders=, " + credential + ",Signature=def",
		aws4Algorithm + " " + credential + ", SignedHeaders=host",
		aws4Algorithm + " " + credential + ", SignedHeaders=host, Signature",
		aws4Algorithm + " Credential=a/b/c/d/e/aws4_request, SignedHeaders=host, Signature=abc",
		aws4Algorithm + " Credential=/aws4_request///, SignedHeaders=host, Signature=abc",
		aws4Algorithm + " Credential=" + testAccessKey + "/20150830/us-east-1/s3/aws4, SignedHeaders=host, Signature=abc",
		aws4Algorithm,
		aws4Algorithm + "x",
	} {
		f.Add(seed, testDate)
	}
	f.Add(aws4Algorithm+" "+credential+", SignedHeaders=host, Signature=abc", "20150830T125101Z")
	f.Add(aws4Algorithm+" "+credential+", SignedHeaders=host, Signature=abc", "Sun, 30 Aug 2015 12:36:00 GMT")
	f.Add(aws4Algorithm+" "+credential+", SignedHeaders=host, Signature=abc", " 2015830T123600.5Z ")
	f.Fuzz(func(t *testing.T, authorization, date string) {
		if len(authorization) > 2048 || len(date) > 256 {
			return
		}
		ctx := t.Context()
		req, ok := serverRequest(ctx, wireHead(http.MethodGet, "/", fuzzHost, [][2]string{{"Authorization", authorization}, {"X-Amz-Date", date}}))
		if !ok {
			return
		}
		rv := newRequestView(req)
		sent, _ := rv.header("authorization")
		if !strings.HasPrefix(sent, aws4Algorithm) {
			return
		}
		c, err := parseV4Header(rv, signingTime)
		if err != nil {
			if c != nil || !errors.Is(err, op.ErrInvalidArgument) && !errors.Is(err, op.ErrAccessDenied) && !errors.Is(err, op.ErrRequestTimeTooSkewed) {
				t.Fatalf("%q at %q: refused with %v and %+v", sent, date, err, c)
			}
			return
		}
		cred := c.accessKey + "/" + c.scope
		at, parsed := parseISO8601Basic(c.date)
		switch {
		case strings.Contains(c.accessKey, "/"), strings.Count(cred, "/") != 4, !strings.Contains(cred, aws4Request):
			t.Fatalf("%q: the credential %q and scope %q", sent, c.accessKey, c.scope)
		case !strings.Contains(sent, cred), !strings.Contains(sent, c.signedHeaders), !strings.Contains(sent, c.signature):
			t.Fatalf("%q: read as %+v, which it does not spell", sent, *c)
		case !parsed || !timeSkewOK(signingTime, at):
			t.Fatalf("%q: the date %q, read as %s, is accepted at %s", sent, c.date, at, signingTime)
		}

		target := "/?X-Amz-Algorithm=" + aws4Algorithm + "&X-Amz-Credential=" + awsEscape(cred, false) +
			"&X-Amz-Date=" + awsEscape(c.date, false) + "&X-Amz-Expires=1800&X-Amz-SignedHeaders=" + awsEscape(c.signedHeaders, false) +
			"&X-Amz-Signature=" + awsEscape(c.signature, false)
		presigned, ok := serverRequest(ctx, wireHead(http.MethodGet, target, fuzzHost, nil))
		if !ok {
			t.Fatalf("net/http's server refuses the presigned form %q", target)
		}
		q, err := parseV4Query(newRequestView(presigned), signingTime)
		if c.signedHeaders == "" || c.signature == "" {
			if q != nil || !errors.Is(err, op.ErrAccessDenied) {
				t.Fatalf("%q: the query route reads empty signed headers or signature as %+v, %v", target, q, err)
			}
			return
		}
		if err != nil || *q != *c {
			t.Fatalf("%q reads as %+v on the header route, and %q as %+v, %v on the query route", sent, *c, target, q, err)
		}
	})
}

// argsOf is the arguments RGWHTTPArgs::parse reads from query, sys ones
// included, without the empty name, which names nothing.
func argsOf(query string) map[string]string {
	rv := &requestView{rawQuery: query, params: map[string]string{}, sysParams: map[string]string{}, subres: map[string]string{}}
	rv.parseQuery()
	args := maps.Clone(rv.params)
	maps.Copy(args, rv.sysParams)
	delete(args, "")
	return args
}

// withoutSignature is query without the pairs a presigned request's
// canonical query leaves out: those whose key, as sent, is X-Amz-Signature
// in any ASCII case.
func withoutSignature(query string) string {
	var kept []string
	for pair := range strings.SplitSeq(query, "&") {
		if key, _, _ := strings.Cut(pair, "="); asciiLower(key) != "x-amz-signature" {
			kept = append(kept, pair)
		}
	}
	return strings.Join(kept, "&")
}

// knownQueryGap reports whether query is one whose canonical form is known
// not to name the arguments it is served on. FuzzCanonicalQueryV4 and
// FuzzSigV4Agreement leave these forms out until each is fixed:
//
//   - a malformed percent-escape, which the canonical query decodes in
//     the key or the value alone and RGWHTTPArgs::parse in the whole pair;
//   - two names that differ as sent and that RGWHTTPArgs::parse folds
//     into one, as it lower-cases a name holding "X-Amz-", so the canonical
//     query's order is not the order the last value is taken in;
//   - a query that begins with '?', which RGWHTTPArgs::parse drops and
//     the canonical query takes into its first key;
//   - a pair with an escaped '=' and no '=' as sent, which
//     RGWHTTPArgs::parse splits at the escaped one and the canonical query
//     takes whole as a key, with the '=' it then adds.
func knownQueryGap(query string) bool {
	if malformedEscape(query) || strings.HasPrefix(query, "?") {
		return true
	}
	spelt := map[string]string{}
	for pair := range strings.SplitSeq(query, "&") {
		name, _, split := strings.Cut(rgwtext.URLDecode(pair, true), "=")
		if split && !strings.Contains(pair, "=") {
			return true
		}
		folded := name
		if strings.Contains(name, "X-Amz-") {
			folded = asciiLower(name)
		}
		if first, seen := spelt[folded]; seen && first != name {
			return true
		}
		spelt[folded] = name
	}
	return false
}

// malformedEscape reports whether s holds a '%' without two hex digits
// after it.
func malformedEscape(s string) bool {
	for i := range len(s) {
		if s[i] != '%' {
			continue
		}
		if i+2 >= len(s) {
			return true
		}
		for _, c := range []byte{s[i+1], s[i+2]} {
			if !isDigit(c) && (lowerASCII(c) < 'a' || lowerASCII(c) > 'f') {
				return true
			}
		}
	}
	return false
}

// FuzzCanonicalQueryV4 canonicalizes arbitrary query strings a request
// target can carry, which holds no control byte and no space. The canonical
// query must be made of unreserved bytes, upper-case escapes, '=' and '&',
// with its pairs in key order, and must canonicalize to itself. It is what a
// signature covers of the query, so the arguments RGWHTTPArgs::parse reads
// from it must be the ones it reads from the query itself (argsOf): a
// signature then covers every argument the request is served on. It also
// holds the encoder to its decoder: url_decode gives any string back from
// aws4_uri_encode. go test runs the seeds; go test
// -fuzz=FuzzCanonicalQueryV4 explores from them.
func FuzzCanonicalQueryV4(f *testing.F) {
	for _, seed := range []string{
		"", "list-type=2&prefix=a%2Fb&max-keys=10", "acl", "a=1&a=2&A=0", "b=2&a=1&&", "a+b=c+d", "a%3Db=c",
		"X-Amz-Signature=00&x-amz-signature=11&X-AMZ-SIGNATURE=22&X-Amz-Signatur%65=33", "rgwx-uid=u&uploads",
		"k=%e4%bd%a0%E5%A5%BD&~=_.-", "=v&k=", "?a=1", "a=b=c&d=%26%3d%2B%25", "x=%00&%00=y",
		// One query for each kind knownQueryGap leaves out, for the day its
		// fix takes it out of there.
		"versionId%=v1&acl=%zz", "X-Amz-Meta-A=1&x-amz-meta-a=2", "?acl=", "versionId%3Dv1",
	} {
		f.Add(seed, false)
		f.Add(seed, true)
	}
	f.Fuzz(func(t *testing.T, query string, presigned bool) {
		if len(query) > 2048 || strings.IndexFunc(query, func(r rune) bool { return r <= ' ' || r == 0x7f }) >= 0 {
			return
		}
		for _, slash := range []bool{false, true} {
			if got := aws4URIEncode(query, slash); aws4Recode(got, slash) != got || rgwtext.URLDecode(got, false) != query {
				t.Fatalf("%q encodes as %q, which decodes as %q and recodes as %q", query, got, rgwtext.URLDecode(got, false), aws4Recode(got, slash))
			}
		}
		canonical := canonicalQueryV4(query, presigned)
		covered := query
		if presigned {
			covered = withoutSignature(query)
		}
		if want := canonicalQueryV4(covered, false); canonical != want {
			t.Fatalf("%q canonicalizes as %q, and %q, without its signature, as %q", query, canonical, covered, want)
		}
		if again := canonicalQueryV4(canonical, false); again != canonical {
			t.Fatalf("%q canonicalizes as %q, and that as %q", query, canonical, again)
		}
		prev := ""
		for i, pair := range strings.Split(canonical, "&") {
			key, _, ok := strings.Cut(pair, "=")
			if canonical == "" {
				break
			}
			if !ok || i > 0 && key < prev {
				t.Fatalf("%q canonicalizes as %q, whose pair %q is out of order or has no '='", query, canonical, pair)
			}
			prev = key
		}
		for i := range len(canonical) {
			c := canonical[i]
			escape := c == '%' && i+2 < len(canonical) && strings.IndexByte(upperHex, canonical[i+1]) >= 0 && strings.IndexByte(upperHex, canonical[i+2]) >= 0
			if !isAlnum(c) && strings.IndexByte("-_.~=&", c) < 0 && !escape {
				t.Fatalf("%q canonicalizes as %q, with the byte %q at %d", query, canonical, c, i)
			}
		}
		if knownQueryGap(covered) {
			return
		}
		if got, want := argsOf(canonical), argsOf(covered); !maps.Equal(got, want) {
			t.Fatalf("%q is served on the arguments %q, and its canonical form %q signs %q", query, want, canonical, got)
		}
	})
}

// contentLengthOf is parse_content_length as its header describes it,
// written apart from parseContentLength: an empty value is 0, and any other
// is white space, an optional sign and digits to the end that fit a 64-bit
// long. ok is false where modify_request_state refuses the value, a negative
// one included.
func contentLengthOf(s string) (n int64, ok bool) {
	if s == "" {
		return 0, true
	}
	s = strings.TrimLeft(s, " \t\n\v\f\r")
	digits := strings.TrimLeft(s, "+-")
	if len(s)-len(digits) > 1 || digits == "" || strings.Trim(digits, "0123456789") != "" {
		return 0, false
	}
	n, err := strconv.ParseInt(s, 10, 64)
	return n, err == nil && n >= 0
}

// FuzzClassifyPayload classifies arbitrary x-amz-content-sha256 values over
// bodies of every framing, and reads the body through the completer the
// class picks. A refusal must be XAmzContentSHA256Mismatch, for a request
// without a body whose hash is neither unsigned nor the empty string's. A
// body is left unverified only when the request has none or its hash is an
// unsigned form that names no trailer; any other is hashed whole, and then
// reads to its end exactly when the hash is its SHA-256, or is aws-chunked,
// whose decoded length must parse as parse_content_length reads it
// (contentLengthOf) and bounds what is read. Only the exact unsigned trailer
// form goes without chunk signatures. go test runs the seeds; go test
// -fuzz=FuzzClassifyPayload explores from them.
func FuzzClassifyPayload(f *testing.F) {
	for _, hash := range []string{
		unsignedPayload, emptyPayloadHash, helloHash, strings.ToUpper(helloHash), streamingPayload, streamingUnsignedTrailer,
		streamingPayloadTrailer, "", "STREAMING-", "xUNSIGNED-PAYLOADy", "UNSIGNED-PAYLOAD-TRAILER", "STREAMING-UNSIGNED-PAYLOAD-TRAILER ",
	} {
		f.Add(hash, int64(5), false, "5", []byte("hello"))
		f.Add(hash, int64(0), false, "", []byte(nil))
		f.Add(hash, int64(-1), true, " +11", []byte("b\r\nhello world\r\n0\r\n\r\n"))
	}
	f.Add(streamingUnsignedTrailer, int64(22), false, "-1", []byte("b\r\nhello world\r\n0\r\n\r\n"))
	f.Add(streamingUnsignedTrailer, int64(22), false, "9223372036854775808", []byte("b\r\nhello world\r\n0\r\n\r\n"))
	f.Fuzz(func(t *testing.T, hash string, contentLength int64, chunkedTE bool, decoded string, body []byte) {
		if len(hash) > 256 || len(decoded) > 64 || len(body) > 4096 || contentLength < -1 {
			return
		}
		req := &http.Request{
			Method: http.MethodPut, RequestURI: "/b/k", ProtoMajor: 1, ProtoMinor: 1, Host: fuzzHost,
			Header:        http.Header{"X-Amz-Content-Sha256": {hash}, "X-Amz-Decoded-Content-Length": {decoded}},
			ContentLength: contentLength, Body: io.NopCloser(bytes.NewReader(body)),
		}
		if chunkedTE {
			req.TransferEncoding, req.ContentLength = []string{"chunked"}, -1
		}
		rv := newRequestView(req)
		empty := req.ContentLength == 0 && !chunkedTE
		unsigned := strings.Contains(hash, unsignedPayload)
		streaming, trailer := strings.HasPrefix(hash, "STREAMING-"), strings.HasSuffix(hash, "TRAILER")
		pc, err := classifyPayload(rv, hash)
		if err != nil {
			if !errors.Is(err, op.ErrContentSHA256Mismatch) || !empty || unsigned || hash == emptyPayloadHash || pc != (payloadClass{}) {
				t.Fatalf("%q, length %d: refused with %v and %+v", hash, req.ContentLength, err, pc)
			}
			return
		}
		switch {
		case pc.kind == payloadNone && !empty && (!unsigned || trailer):
			t.Fatalf("%q, length %d: a body left unverified", hash, req.ContentLength)
		case pc.kind == payloadSingle && (empty || streaming), pc.kind == payloadChunked && (empty || !streaming):
			t.Fatalf("%q, length %d: classed %+v", hash, req.ContentLength, pc)
		case pc.kind == payloadChunked && (pc.unsignedChunked != (hash == streamingUnsignedTrailer) || pc.trailerSignature != (hash == streamingPayloadTrailer)):
			t.Fatalf("%q: classed %+v", hash, pc)
		case pc.acceptedBy(anyForms) != nil, (pc.acceptedBy(0) == nil) != (pc.kind == payloadNone):
			t.Fatalf("%q: %+v is accepted by every form as %v, and by none as %v", hash, pc, pc.acceptedBy(anyForms), pc.acceptedBy(0))
		}

		d := &authData{payload: pc, payloadHash: hash, signature: streamSeed, v4: &v4Credentials{date: streamDate, scope: streamScope}}
		r, n, trailers, err := d.completer(rv, testSecret)
		switch pc.kind {
		case payloadNone:
			if r != nil || n != req.ContentLength || trailers != nil || err != nil {
				t.Fatalf("%q: an unverified body gets the completer %v, %d, %v, %v", hash, r, n, trailers, err)
			}
		case payloadSingle:
			if err != nil || n != req.ContentLength || trailers != nil {
				t.Fatalf("%q: a single chunk gets the completer %d, %v, %v", hash, n, trailers, err)
			}
			got, readErr := io.ReadAll(r)
			if !bytes.Equal(got, body) || (readErr == nil) != (sha256Hex(string(body)) == hash) || readErr != nil && !errors.Is(readErr, op.ErrContentSHA256Mismatch) {
				t.Fatalf("%q: the body %q reads as %q, %v", hash, body, got, readErr)
			}
		case payloadChunked:
			want, ok := contentLengthOf(decoded)
			if !ok {
				if r != nil || !errors.Is(err, op.ErrInvalidArgument) {
					t.Fatalf("%q: the decoded length %q gets the completer %v, %v", hash, decoded, r, err)
				}
				return
			}
			if err != nil || n != want || (trailers != nil) != trailer {
				t.Fatalf("%q: the decoded length %q gets the completer %d, %v, %v", hash, decoded, n, trailers, err)
			}
			if got, _ := io.ReadAll(io.LimitReader(r, int64(len(body))+1)); int64(len(got)) > min(want, int64(len(body))) { //nolint:errcheck // any verdict may end this body
				t.Fatalf("%q: %d bytes read from the body %q of decoded length %d", hash, len(got), body, want)
			}
		}
	})
}
