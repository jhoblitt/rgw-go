//go:build integration

package auth_test

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"fmt"
	"io"
	"math/rand/v2"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jhoblitt/rgw-go/internal/admin"
	"github.com/jhoblitt/rgw-go/internal/auth"
	"github.com/jhoblitt/rgw-go/internal/authz"
	"github.com/jhoblitt/rgw-go/internal/denc"
	"github.com/jhoblitt/rgw-go/internal/meta"
	"github.com/jhoblitt/rgw-go/internal/op"
	"github.com/jhoblitt/rgw-go/internal/s3"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephlink"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephsite"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephtest"
	"github.com/jhoblitt/rgw-go/internal/testutil/rgwpause"
	"github.com/jhoblitt/rgw-go/internal/testutil/signtest"
)

// movedAnswer is a status and, for a refusal, its error code.
type movedAnswer struct {
	status int
	code   string
}

var (
	movedServed   = movedAnswer{http.StatusOK, ""}
	movedMismatch = movedAnswer{http.StatusForbidden, "SignatureDoesNotMatch"}
	movedDenied   = movedAnswer{http.StatusForbidden, "AccessDenied"}
	movedTwo      = movedAnswer{http.StatusBadRequest, "InvalidArgument"}
)

// Each request is sent to rgw-go and to a radosgw of the release over HTTP, at
// the real time, by one who holds alice's signature and not her secret where
// it is moved (docs/differences.md, "A request that carries a presigned URL's
// parameters is not authenticated by its Authorization header").
var _ = Describe("a signature moved between a URL and a header, beside a radosgw on the same site", cephtest.CheckCluster, func() {
	const oneMechanism = "Only one auth mechanism allowed"
	var rgwGo, disabled, radosgw, key, secret string

	BeforeEach(func(ctx SpecContext) {
		key, secret = accessKeyOf("alice"), secretOf("alice")
		store := cephsite.New(ctx, cephsite.Config{})
		alice := store.AddUser(user("alice", func(u *meta.UserInfo) { u.Caps = meta.Caps{"users": 3} }))
		owner := meta.UserOwner(alice.Info.UserID)
		// urls and headers deny the requests of one s3:authType.
		for name, authType := range map[string]string{"plain": "", "urls": "REST-QUERY-STRING", "headers": "REST-HEADER"} {
			rec := store.AddBucket(name, owner, func(rec *op.BucketRecord) {
				if authType != "" {
					rec.Attrs[op.AttrIAMPolicy] = []byte(`{"Version": "2012-10-17", "Statement": [{"Effect": "Deny", "Principal": "*",` +
						` "Action": "s3:GetObject", "Resource": "arn:aws:s3:::` + name + `/*",` +
						` "Condition": {"StringEquals": {"s3:authType": "` + authType + `"}}}]}`)
				}
			})
			store.AddObject(rec, meta.ObjKey{Name: "k"}, "data", op.PutParams{})
		}
		env := store.Env()
		env.Authz, env.Metrics = authz.New(authz.DefaultConfig(cephlink.Release())), op.NopMetrics{}
		// The handlers without the router, which refuses the queries a
		// signature and the arguments read differently before either is asked
		// (docs/differences.md): the verifier holds without it.
		serve := func(cfg auth.Config) string {
			v := auth.New(cfg, store, store)
			mux := http.NewServeMux()
			mux.Handle("/", s3.NewHandler(env, v, s3.Config{}))
			mux.Handle("/admin/", admin.NewHandler(env, v, admin.Config{Prefix: "admin"}))
			srv := httptest.NewServer(mux)
			DeferCleanup(srv.Close)
			return srv.URL
		}
		rgwGo = serve(auth.DefaultConfig())
		cfg := auth.DefaultConfig()
		cfg.DisablePresignedURLs = true
		disabled = serve(cfg)
		radosgw = rgwpause.Start(ctx, store).URL
	})

	newReq := func(ctx context.Context, method, target, body string) *http.Request {
		GinkgoHelper()
		var r io.Reader
		if body != "" {
			r = strings.NewReader(body)
		}
		req, err := http.NewRequestWithContext(ctx, method, target, r)
		Expect(err).NotTo(HaveOccurred())
		return req
	}
	send := func(req *http.Request) (movedAnswer, string) {
		GinkgoHelper()
		resp, err := http.DefaultClient.Do(req)
		Expect(err).NotTo(HaveOccurred())
		defer resp.Body.Close() //nolint:errcheck // read to its end below
		body, err := io.ReadAll(resp.Body)
		Expect(err).NotTo(HaveOccurred())
		a := movedAnswer{status: resp.StatusCode}
		if resp.StatusCode >= 400 {
			_, after, _ := strings.Cut(strings.ReplaceAll(string(body), `"Code":"`, "<Code>"), "<Code>")
			a.code = after[:strings.IndexAny(after+"<", `<"`)]
		}
		return a, string(body)
	}
	// expect sends build's request to each gateway.
	expect := func(what string, build func(base string) *http.Request, wantGo, wantRadosgw movedAnswer) {
		GinkgoHelper()
		got, body := send(build(rgwGo))
		theirs, theirBody := send(build(radosgw))
		GinkgoWriter.Printf("ANSWER %s: rgw-go %v, radosgw %v\n", what, got, theirs)
		Expect(got).To(Equal(wantGo), "%s, rgw-go: %s", what, body)
		if wantGo == movedTwo {
			Expect(body).To(ContainSubstring(oneMechanism), what)
		}
		Expect(theirs).To(Equal(wantRadosgw), "%s, radosgw: %s", what, theirBody)
	}
	// presigned is alice's URL for method on target, signed ago and good for
	// expires seconds.
	presigned := func(ctx context.Context, method, target, body string, ago time.Duration, expires string) *http.Request {
		GinkgoHelper()
		creds := aws.Credentials{AccessKeyID: key, SecretAccessKey: secret}
		u, _, err := sdkSigner().PresignHTTP(ctx, creds, newReq(ctx, method, withQuery(target, "X-Amz-Expires="+expires), ""), "UNSIGNED-PAYLOAD",
			"s3", "us-east-1", time.Now().Add(-ago).UTC())
		Expect(err).NotTo(HaveOccurred())
		return newReq(ctx, method, u, body)
	}
	// toHeader is req, a SigV4 presigned request, with its signature moved to
	// an Authorization header.
	toHeader := func(req *http.Request) *http.Request {
		GinkgoHelper()
		q := req.URL.Query()
		var kept []string
		for p := range strings.SplitSeq(req.URL.RawQuery, "&") {
			if !strings.HasPrefix(p, "X-Amz-Signature=") {
				kept = append(kept, p)
			}
		}
		req.URL.RawQuery = strings.Join(kept, "&")
		req.Header.Set("Date", q.Get("X-Amz-Date"))
		req.Header.Set("Authorization", "AWS4-HMAC-SHA256 Credential="+q.Get("X-Amz-Credential")+
			", SignedHeaders="+q.Get("X-Amz-SignedHeaders")+", Signature="+q.Get("X-Amz-Signature"))
		return req
	}
	// signed is alice's own header-signed request.
	signed := func(ctx context.Context, target string) *http.Request {
		GinkgoHelper()
		req := newReq(ctx, http.MethodGet, target, "")
		req.Header.Set("X-Amz-Content-Sha256", "UNSIGNED-PAYLOAD")
		Expect(signtest.Sign(ctx, req, aws.Credentials{AccessKeyID: key, SecretAccessKey: secret}, "UNSIGNED-PAYLOAD", "us-east-1")).To(Succeed())
		return req
	}

	It("refuses a presigned URL's signature in the header, at any age and under any policy", func(ctx SpecContext) {
		for _, c := range []struct {
			ago              time.Duration
			asSent, inHeader movedAnswer
		}{
			{0, movedServed, movedServed},
			{5 * time.Minute, movedDenied, movedServed},
			{14 * time.Minute, movedDenied, movedServed},
			{16 * time.Minute, movedDenied, movedAnswer{http.StatusForbidden, "RequestTimeTooSkewed"}},
		} {
			get := func(base string) *http.Request {
				return presigned(ctx, http.MethodGet, base+"/plain/k", "", c.ago, "10")
			}
			expect("as sent, "+c.ago.String(), get, c.asSent, c.asSent)
			expect("moved, "+c.ago.String(), func(base string) *http.Request { return toHeader(get(base)) }, movedTwo, c.inHeader)
		}
		expect("moved, an upload", func(base string) *http.Request {
			return toHeader(presigned(ctx, http.MethodPut, base+"/plain/up", "body", 5*time.Minute, "10"))
		}, movedTwo, movedServed)
		expect("moved, with a session token", func(base string) *http.Request {
			return toHeader(presigned(ctx, http.MethodGet, base+"/plain/k?X-Amz-Security-Token=t", "", 5*time.Minute, "10"))
		}, movedTwo, movedServed)
		expect("moved, the admin API", func(base string) *http.Request {
			return toHeader(presigned(ctx, http.MethodGet, base+"/admin/user?format=json&uid=alice", "", 5*time.Minute, "10"))
		}, movedTwo, movedServed)
	})

	It("holds a Deny on s3:authType for the presigned request and the moved one, where radosgw holds none", func(ctx SpecContext) {
		for bucket, want := range map[string]struct{ url, header movedAnswer }{
			"urls": {movedDenied, movedServed}, "headers": {movedServed, movedDenied},
		} {
			get := func(base string) *http.Request {
				return presigned(ctx, http.MethodGet, base+"/"+bucket+"/k", "", 0, "300")
			}
			expect(bucket+" denied, presigned", get, want.url, movedServed)
			expect(bucket+" denied, moved", func(base string) *http.Request { return toHeader(get(base)) }, movedTwo, movedServed)
			expect(bucket+" denied, header-signed", func(base string) *http.Request { return signed(ctx, base+"/"+bucket+"/k") }, want.header, movedServed)
		}
	})

	It("refuses each of a presigned URL's parameters beside a header, and serves every other", func(ctx SpecContext) {
		for _, name := range []string{
			"X-Amz-Algorithm", "X-Amz-Credential", "X-Amz-Date", "X-Amz-Expires", "X-Amz-SignedHeaders", "X-Amz-Signature",
			"x-amz-algorithm", "X-AMZ-ALGORITHM", "x-Amz-expires", "X-Amz-Algorithm=1&X-Amz-Algorithm",
		} {
			expect(name, func(base string) *http.Request { return signed(ctx, base+"/plain/k?"+name+"=1") }, movedTwo, movedServed)
		}
		for _, name := range []string{
			"X-Amz-Meta", "x-amz-acl", "x-amz-meta-date", "X-Amz-Security-Token", "X-Amz-Algorithms", "x-id", "Expires", "Signature", "Date", "X-Amz",
		} {
			expect(name, func(base string) *http.Request { return signed(ctx, base+"/plain/k?"+name+"=1") }, movedServed, movedServed)
		}
		for query, want := range map[string]movedAnswer{"X-Amz-Expires=1": movedTwo, "X-Amz-Meta=1": movedServed} {
			expect("a SigV2 header beside "+query, func(base string) *http.Request {
				req := newReq(ctx, http.MethodGet, base+"/plain/k?"+query, "")
				date := time.Now().UTC().Format(http.TimeFormat)
				req.Header.Set("Date", date)
				req.Header.Set("Authorization", "AWS "+key+":"+v2Signature(secret, "GET\n\n\n"+date+"\n/plain/k"))
				return req
			}, want, movedServed)
		}
		expect("a parameter's name as another's value", func(base string) *http.Request {
			return signed(ctx, base+"/plain/k?x-id=X-Amz-Algorithm")
		}, movedServed, movedServed)
	})

	It("refuses a moved signature however its names are written, with presigned URLs disabled or not", func(ctx SpecContext) {
		names := []string{"X-Amz-Algorithm", "X-Amz-Credential", "X-Amz-Date", "X-Amz-Expires", "X-Amz-SignedHeaders"}
		// each is f of every parameter of the URL but the signature.
		each := func(f func(name, value string) string) func(string) string {
			return func(query string) string {
				pieces := strings.Split(query, "&")
				for i, p := range pieces {
					name, value, _ := strings.Cut(p, "=")
					if slices.Contains(names, name) {
						pieces[i] = f(name, value)
					}
				}
				return strings.Join(pieces, "&")
			}
		}
		type written struct {
			what    string
			rewrite func(query string) string
			// served is whether the signature covers the query, so that radosgw
			// serves it, and seen whether either reading of it holds a name.
			served, seen bool
		}
		cases := []written{
			{"a % after every name", each(func(n, v string) string { return n + "%=" + v }), true, true},
			{"a cut escape after every name", each(func(n, v string) string { return n + "%4=" + v }), true, true},
			{"a % after every value", each(func(n, v string) string { return n + "=" + v + "%" }), true, true},
			{"a letter of every name escaped", each(func(n, v string) string { return "%58" + n[1:] + "=" + v }), true, true},
			{"a letter escaped and a % after every name", each(func(n, v string) string { return "%58" + n[1:] + "%=" + v }), true, true},
			{"empty pieces", func(q string) string { return "&" + q + "&&" }, true, true},
			{"a bad escape after every name", each(func(n, v string) string { return n + "%zz=" + v }), false, false},
			{"a bad escape after every value", each(func(n, v string) string { return n + "=" + v + "%zz" }), false, true},
			{"every = escaped", each(func(n, v string) string { return n + "%3D" + v }), false, true},
			{"an escaped = in every value", each(func(n, v string) string { return n + "=" + v + "%3D" }), false, true},
			{"an escaped = after every name", each(func(n, v string) string { return n + "%3D=" + v }), false, true},
			{"every name in capitals", each(func(n, v string) string { return strings.ToUpper(n) + "=" + v }), false, true},
			{"every name in small letters", each(func(n, v string) string { return strings.ToLower(n) + "=" + v }), false, true},
			{"a + before every name", each(func(n, v string) string { return "+" + n + "=" + v }), false, false},
			{"a + after every name", each(func(n, v string) string { return n + "+=" + v }), false, false},
			{"a space after every value", each(func(n, v string) string { return n + "=" + v + "%20" }), false, true},
			{"every parameter twice", each(func(n, v string) string { return n + "=" + v + "&" + n + "=" + v }), false, true},
			{"a value with no name", func(q string) string { return q + "&=v" }, false, true},
			{"a leading ?", func(q string) string { return "?" + q }, false, true},
			{"a leading ? and a % after every name", func(q string) string {
				return "?" + each(func(n, v string) string { return n + "%=" + v })(q)
			}, false, true},
		}
		for _, name := range names {
			cases = append(cases, written{"a % after " + name, func(q string) string { return strings.Replace(q, name+"=", name+"%=", 1) }, true, true})
		}
		for _, c := range cases {
			moved := func(target string) func(string) *http.Request {
				return func(base string) *http.Request {
					req := toHeader(presigned(ctx, http.MethodGet, base+target, "", 5*time.Minute, "10"))
					req.URL.RawQuery = c.rewrite(req.URL.RawQuery)
					return req
				}
			}
			want, theirs, off := movedMismatch, movedMismatch, movedMismatch
			if c.served {
				theirs = movedServed
			}
			if c.seen {
				want, off = movedTwo, movedDenied
			}
			expect(c.what, moved("/plain/k"), want, theirs)
			a, body := send(moved("/plain/k")(disabled))
			Expect(a).To(Equal(off), "%s, presigned URLs disabled: %s", c.what, body)
			for _, base := range []string{rgwGo, disabled} {
				a, body = send(moved("/admin/user?format=json&uid=alice")(base))
				Expect(a.status).To(BeNumerically(">=", 400), "%s, the admin API: %s", c.what, body)
			}
		}
	})

	// A rewriting that leaves the canonical query as it was leaves the
	// signature good, and every one of them is refused before the signature is
	// computed; one that changes it is refused either way.
	It("serves no moved signature, however its query is written", func(ctx SpecContext) {
		rnd := rand.New(rand.NewPCG(46, 46)) //nolint:gosec // a spec's own, repeatable
		answers := map[movedAnswer]int{}
		for range 400 {
			req := toHeader(presigned(ctx, http.MethodGet, rgwGo+"/plain/k", "", 5*time.Minute, "10"))
			pieces := strings.Split(req.URL.RawQuery, "&")
			for range 1 + rnd.IntN(3) {
				i := rnd.IntN(len(pieces))
				p := pieces[i]
				if p == "" {
					continue
				}
				switch rnd.IntN(8) {
				case 0: // one byte percent-encoded
					if j := rnd.IntN(len(p)); p[j] != '=' && p[j] != '%' {
						pieces[i] = p[:j] + fmt.Sprintf("%%%02x", p[j]) + p[j+1:]
					}
				case 1: // the first "=" percent-encoded
					pieces[i] = strings.Replace(p, "=", "%3D", 1)
				case 2: // the letter case of one byte changed
					j := rnd.IntN(len(p))
					pieces[i] = p[:j] + strings.ToUpper(p[j:j+1]) + p[j+1:]
				case 3: // sent twice
					pieces = append(pieces, p)
				case 4: // in another order
					rnd.Shuffle(len(pieces), func(a, b int) { pieces[a], pieces[b] = pieces[b], pieces[a] })
				case 5: // an empty piece
					pieces = slices.Insert(pieces, i, "")
				case 6: // a space, a NUL or an escape that is none, in the name
					name, value, _ := strings.Cut(p, "=")
					pieces[i] = name + []string{"+", "%20", "%00", "%09", "%"}[rnd.IntN(5)] + "=" + value
				case 7: // no value
					pieces[i], _, _ = strings.Cut(p, "=")
				}
			}
			req.URL.RawQuery = strings.Join(pieces, "&")
			a, body := send(req)
			Expect(a.status).To(BeNumerically(">=", 400), "%s: %s", req.URL.RawQuery, body)
			answers[a]++
		}
		GinkgoWriter.Println("ANSWERS", answers)
		Expect(answers[movedTwo]).To(BeNumerically(">", 350))
	})

	It("takes no header's signature in a URL", func(ctx SpecContext) {
		expect("SigV4", func(base string) *http.Request {
			req := signed(ctx, base+"/plain/k")
			fields := map[string]string{}
			for part := range strings.SplitSeq(strings.TrimPrefix(req.Header.Get("Authorization"), "AWS4-HMAC-SHA256 "), ",") {
				name, val, _ := strings.Cut(strings.TrimSpace(part), "=")
				fields[name] = val
			}
			q := url.Values{
				"X-Amz-Algorithm": {"AWS4-HMAC-SHA256"}, "X-Amz-Date": {req.Header.Get("X-Amz-Date")}, "X-Amz-Expires": {"300"},
				"X-Amz-Credential": {fields["Credential"]}, "X-Amz-SignedHeaders": {fields["SignedHeaders"]}, "X-Amz-Signature": {fields["Signature"]},
			}
			req.Header.Del("Authorization")
			req.URL.RawQuery = q.Encode()
			return req
		}, movedMismatch, movedMismatch)
		date := time.Now().UTC().Format(http.TimeFormat)
		for expires, want := range map[string]movedAnswer{date: movedDenied, "": movedDenied, "4000000000": movedMismatch} {
			expect("SigV2, Expires "+expires, func(base string) *http.Request {
				q := url.Values{"AWSAccessKeyId": {key}, "Expires": {expires}, "Signature": {v2Signature(secret, "GET\n\n\n"+date+"\n/plain/k")}}
				return newReq(ctx, http.MethodGet, base+"/plain/k?"+q.Encode(), "")
			}, want, want)
		}
	})

	It("takes no SigV2 URL's signature in a header", func(ctx SpecContext) {
		expires := strconv.FormatInt(time.Now().Add(time.Hour).Unix(), 10)
		sig := v2Signature(secret, "GET\n\n\n"+expires+"\n/plain/k")
		expect("as sent", func(base string) *http.Request {
			return newReq(ctx, http.MethodGet, base+"/plain/k?AWSAccessKeyId="+key+"&Expires="+expires+"&Signature="+url.QueryEscape(sig), "")
		}, movedServed, movedServed)
		for date, want := range map[string]movedAnswer{expires: movedDenied, time.Now().UTC().Format(http.TimeFormat): movedMismatch} {
			for _, header := range []string{"Date", "X-Amz-Date"} {
				expect(header+" "+date, func(base string) *http.Request {
					req := newReq(ctx, http.MethodGet, base+"/plain/k?Expires="+expires, "")
					req.Header.Set(header, date)
					req.Header.Set("Authorization", "AWS "+key+":"+sig)
					return req
				}, want, want)
			}
		}
	})

	It("takes no form's signature in a header or a URL, and no URL's in a header beside a form", func(ctx SpecContext) {
		now := time.Now().UTC()
		scope, date := now.Format("20060102")+"/us-east-1/s3/aws4_request", now.Format("20060102T150405Z")
		policy := base64.StdEncoding.EncodeToString([]byte(`{"expiration": "` + now.Add(time.Hour).Format("2006-01-02T15:04:05.000Z") +
			`", "conditions": [{"bucket": "plain"}, ["starts-with", "$key", ""], {"x-amz-date": "` + date + `"}]}`))
		sum := []byte("AWS4" + secret)
		for _, part := range append(strings.Split(scope, "/"), policy) {
			m := hmac.New(sha256.New, sum)
			m.Write([]byte(part))
			sum = m.Sum(nil)
		}
		sig := hex.EncodeToString(sum)
		expect("in a header", func(base string) *http.Request {
			req := newReq(ctx, http.MethodGet, base+"/plain/k", "")
			req.Header.Set("Date", date)
			req.Header.Set("Authorization", "AWS4-HMAC-SHA256 Credential="+key+"/"+scope+", SignedHeaders=host, Signature="+sig)
			return req
		}, movedMismatch, movedMismatch)
		expect("in a URL", func(base string) *http.Request {
			q := url.Values{
				"X-Amz-Algorithm": {"AWS4-HMAC-SHA256"}, "X-Amz-Date": {date}, "X-Amz-Expires": {"300"},
				"X-Amz-Credential": {key + "/" + scope}, "X-Amz-SignedHeaders": {"host"}, "X-Amz-Signature": {sig},
			}
			return newReq(ctx, http.MethodGet, base+"/plain/k?"+q.Encode(), "")
		}, movedMismatch, movedMismatch)
		// v20.2.4 asks that a Content-Type be signed, which the URL's is not.
		theirs := movedAnswer{http.StatusNoContent, ""}
		if cephlink.Release() == denc.Tentacle {
			theirs = movedDenied
		}
		expect("a presigned POST's in a header, with a form", func(base string) *http.Request {
			var b bytes.Buffer
			w := multipart.NewWriter(&b)
			Expect(w.WriteField("key", "formed")).To(Succeed())
			f, err := w.CreateFormFile("file", "f")
			Expect(err).NotTo(HaveOccurred())
			_, err = f.Write([]byte("data"))
			Expect(err).NotTo(HaveOccurred())
			Expect(w.Close()).To(Succeed())
			req := toHeader(presigned(ctx, http.MethodPost, base+"/plain", b.String(), 5*time.Minute, "10"))
			req.Header.Set("Content-Type", w.FormDataContentType())
			return req
		}, movedTwo, theirs)
	})
})
