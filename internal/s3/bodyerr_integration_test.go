//go:build integration

package s3_test

import (
	"bufio"
	"context"
	"crypto/md5"
	"encoding/base64"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jhoblitt/rgw-go/internal/frontend"
	"github.com/jhoblitt/rgw-go/internal/meta"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephtap"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephtest"
	"github.com/jhoblitt/rgw-go/internal/testutil/rgwpause"
)

// chunkedEnds follow one whole chunk and make a body that is malformed, with
// what radosgw answers it. It reads two of them as valid, which net/http
// bounds, and refuses one that net/http takes.
var chunkedEnds = []struct {
	name, end string
	radosgw   ownAnswer
	taken     bool
}{
	{"a bare LF behind a chunk's size", "4\nseen\r\n0\r\n\r\n", chunkInvalid, false},
	{"a size of 0x4", "0x4\r\nseen\r\n0\r\n\r\n", chunkInvalid, false},
	{"a size that is no number", "zz\r\nseen\r\n0\r\n\r\n", chunkUnknown, false},
	{"no size", "\r\nseen\r\n0\r\n\r\n", chunkUnknown, false},
	{"a size of -1", "-1\r\nseen\r\n0\r\n\r\n", chunkUnknown, false},
	{"a size over 64 bits", "10000000000000004\r\nseen\r\n0\r\n\r\n", chunkUnknown, false},
	{"no CRLF behind a chunk", "4\r\nseenXX0\r\n\r\n", chunkUnknown, false},
	{"a CR inside a chunk's line", "4;a=\rb\r\nseen\r\n0\r\n\r\n", chunkUnknown, false},
	{"17 digits with leading zeros", "00000000000000001\r\n \r\n0\r\n\r\n", chunkStored, false},
	{"an extension of 5000 bytes", "1;a=" + strings.Repeat("b", 5000) + "\r\n \r\n0\r\n\r\n", chunkStored, false},
	{"20 extensions of 1000 bytes", strings.Repeat("1;a="+strings.Repeat("b", 1000)+"\r\n \r\n", 20) + "0\r\n\r\n", chunkStored, false},
	// With nothing behind it v19.2.7 answers this one, and the last below,
	// nothing.
	{"a bare LF behind the last chunk's size", "0\n\r\n" + chunkBehind, chunkInvalid, false},
	{"a trailer line without a colon", "0\r\nnocolon\r\n\r\n", chunkExists, false},
	{"a trailer name with a space", "0\r\nA B: c\r\n\r\n", chunkExists, true},
	{"a trailer line ended by a bare LF", "0\r\nA: b\n\r\n" + chunkBehind, chunkUnknown, true},
}

const chunkBehind = "GET / HTTP/1.1\r\nHost: s3\r\n\r\n"

var (
	chunkInvalid = ownAnswer{http.StatusBadRequest, "InvalidArgument"}
	chunkUnknown = ownAnswer{http.StatusInternalServerError, "UnknownError"}
	chunkExists  = ownAnswer{http.StatusConflict, "BucketAlreadyExists"}
	chunkCut     = ownAnswer{http.StatusBadRequest, "RequestTimeout"}
	chunkStored  = ownAnswer{} // a status below 300, which differs by route
)

// net/http's verdict on the framing of a body reaches every route that reads
// one; the frontend's own specs hold each verdict.
var _ = Describe("a malformed chunked body", cephtest.CheckCluster, func() {
	const (
		timeout = 2 * time.Second
		policy  = `{"Version":"2012-10-17","Statement":[{"Effect":"Allow","Principal":"*",` +
			`"Action":["s3:PutBucketPolicy","s3:GetBucketPolicy"],"Resource":["arn:aws:s3:::plain","arn:aws:s3:::plain/*"]}]}`
	)
	var (
		w    *ownWorld
		addr string
	)
	BeforeEach(func(ctx SpecContext) {
		w = newOwnWorld(ctx)
		srv, err := frontend.New(frontend.Spec{
			Endpoints: []string{"127.0.0.1:0"}, RequestTimeout: timeout, MaxHeaderSize: frontend.DefaultMaxHeaderSize,
		}, w.h(w.alice, nil, nil))
		Expect(err).NotTo(HaveOccurred())
		Expect(srv.Listen()).To(Succeed())
		serveCtx, cancel := context.WithCancel(context.WithoutCancel(ctx))
		served := make(chan error, 1)
		go func() { served <- srv.Serve(serveCtx) }()
		DeferCleanup(func() {
			cancel()
			Eventually(served).WithTimeout(frontend.DrainTimeout).WithPolling(10 * time.Millisecond).Should(Receive(Not(HaveOccurred())))
		})
		addr = srv.Addrs()[0].String()
		// radosgw is asked by nobody in particular.
		Expect(w.do(w.alice, http.MethodPut, "/plain?acl", "", "Content-Length", "0", "X-Amz-Acl", "public-read-write")).To(Equal(ownOK))
		Expect(w.do(w.alice, http.MethodPut, "/plain?policy", policy)).To(Equal(ownGone))
	})

	chunk := func(data string) string { return fmt.Sprintf("%x\r\n%s\r\n", len(data), data) }

	// open sends target with a chunked body to the gateway at.
	open := func(ctx context.Context, at, target, body string) *net.TCPConn {
		GinkgoHelper()
		c, err := (&net.Dialer{}).DialContext(ctx, "tcp", at)
		Expect(err).NotTo(HaveOccurred())
		DeferCleanup(func() { _ = c.Close() }) //nolint:errcheck // a spec may have closed it
		Expect(c.SetDeadline(time.Now().Add(20 * time.Second))).To(Succeed())
		go func() {
			// A gateway that refuses the body may close before it is all sent.
			_, _ = io.WriteString(c, target+" HTTP/1.1\r\nHost: s3\r\nTransfer-Encoding: chunked\r\n\r\n"+body) //nolint:errcheck // as said
		}()
		tcp, ok := c.(*net.TCPConn)
		Expect(ok).To(BeTrue())
		return tcp
	}
	answer := func(c net.Conn) ownAnswer {
		GinkgoHelper()
		res, err := http.ReadResponse(bufio.NewReader(c), nil)
		Expect(err).NotTo(HaveOccurred())
		body, err := io.ReadAll(res.Body)
		Expect(err).NotTo(HaveOccurred())
		if res.StatusCode < 300 {
			return chunkStored
		}
		_, after, _ := strings.Cut(string(body), "<Code>")
		code, _, _ := strings.Cut(after, "</Code>")
		return ownAnswer{res.StatusCode, code}
	}
	// data are the names in plain's data pool.
	data := func(ctx context.Context) []string {
		GinkgoHelper()
		pool, ns, _ := w.store.Head(w.bucket(ctx, "plain"), meta.ObjKey{Name: "x"})
		p, err := w.store.Site.Pool(ctx, pool, ns)
		Expect(err).NotTo(HaveOccurred())
		var names []string
		Expect(p.ListObjects(ctx, func(oid, _ string) error {
			names = append(names, oid)
			return nil
		})).To(Succeed())
		return names
	}
	getPolicy := func() string { return w.send(w.alice, http.MethodGet, "/plain?policy", "").Body.String() }

	It("is 400 InvalidArgument and stores nothing, streamed or read whole", func(ctx SpecContext) {
		before := data(ctx)
		// Its head and a stripe are written before the body is found malformed.
		big := strings.Repeat("0123456789abcdef", 9<<20/16)
		for _, e := range chunkedEnds {
			if e.taken {
				continue
			}
			By(e.name)
			Expect(answer(open(ctx, addr, "PUT /plain/new", chunk("seen")+e.end))).To(Equal(chunkInvalid), "PutObject")
			Expect(answer(open(ctx, addr, "PUT /plain/new", chunk(big)+e.end))).To(Equal(chunkInvalid), "PutObject of 9 MiB")
			Expect(answer(open(ctx, addr, "PUT /plain?policy", chunk(" "+policy)+e.end))).To(Equal(chunkInvalid), "PutBucketPolicy")
			Expect(w.do(w.alice, http.MethodGet, "/plain/new", "")).To(Equal(ownAnswer{http.StatusNotFound, "NoSuchKey"}))
			Expect(getPolicy()).To(Equal(policy))
		}
		Expect(data(ctx)).To(ConsistOf(before))
	})

	It("is served when net/http takes its trailer", func(ctx SpecContext) {
		for _, e := range chunkedEnds {
			if e.taken {
				Expect(answer(open(ctx, addr, "PUT /plain/new", chunk("seen")+e.end))).To(Equal(chunkStored), e.name)
				Expect(w.send(w.alice, http.MethodGet, "/plain/new", "")).To(HaveHTTPBody("seen"))
			}
		}
	})

	It("is answered so by radosgw", func(ctx SpecContext) {
		radosgw := strings.TrimPrefix(rgwpause.Start(ctx, w.store).URL, "http://")
		for _, e := range chunkedEnds {
			By(e.name)
			Expect(answer(open(ctx, radosgw, "PUT /plain/new", chunk("seen")+e.end))).To(Equal(e.radosgw), "%s: PutObject", e.name)
			Expect(answer(open(ctx, radosgw, "PUT /plain?policy", chunk(policy)+e.end))).To(Equal(e.radosgw), "%s: PutBucketPolicy", e.name)
		}
	})

	It("is 400 InvalidArgument for a part, a DeleteObjects and an upload's completion too", func(ctx SpecContext) {
		id, ok := w.begin("up", "X-Amz-Acl", "bucket-owner-full-control")
		Expect(ok).To(Equal(ownOK))
		Expect(w.do(w.alice, http.MethodPut, "/plain/kept", "kept")).To(Equal(ownOK))
		doc := `<Delete><Object><Key>kept</Key></Object></Delete>`
		sum := md5.Sum([]byte(doc)) //nolint:gosec // the Content-MD5 S3 asks for
		header := " HTTP/1.1\r\nContent-MD5: " + base64.StdEncoding.EncodeToString(sum[:]) + "\r\nX-Drop:"
		for _, e := range []string{"zz\r\n", "0\r\nnocolon\r\n\r\n"} {
			before := data(ctx)
			Expect(answer(open(ctx, addr, "PUT /plain/up?partNumber=2&uploadId="+id, chunk("part")+e))).To(Equal(chunkInvalid))
			Expect(answer(open(ctx, addr, "POST /plain?delete"+header, chunk(doc)+e))).To(Equal(chunkInvalid))
			Expect(answer(open(ctx, addr, "POST /plain/up?uploadId="+id, chunk("<CompleteMultipartUpload/>")+e))).To(Equal(chunkInvalid))
			Expect(data(ctx)).To(ConsistOf(before))
			Expect(w.do(w.alice, http.MethodGet, "/plain/kept", "")).To(Equal(ownOK))
		}
	})

	// A chunked form is 411 for the length it lacks once its fields are read,
	// so only a body malformed among them comes to this.
	It("is 400 InvalidArgument among a POST object's fields, and is not read behind them", func(ctx SpecContext) {
		const line = "POST /plain HTTP/1.1\r\nContent-Type: multipart/form-data; boundary=" + postBoundary + "\r\nX-Drop:"
		fields := postFields("key", "form")
		file := fields + postFileHead("f") + strings.Repeat("0123456789abcdef", 9<<20/16)
		before := data(ctx)
		radosgw := strings.TrimPrefix(rgwpause.Start(ctx, w.store).URL, "http://")
		for _, e := range chunkedEnds {
			if e.taken {
				continue
			}
			By(e.name)
			own := e.radosgw
			if own == chunkStored {
				own = chunkInvalid // the form ends inside the field
			}
			for at, inField := range map[string]ownAnswer{addr: chunkInvalid, radosgw: own} {
				Expect(answer(open(ctx, at, line, chunk(fields[:len(fields)-4])+e.end))).To(Equal(inField), "in a field")
				Expect(answer(open(ctx, at, line, chunk(file)+e.end))).To(Equal(ownAnswer{http.StatusLengthRequired, "MissingContentLength"}), "in the file")
			}
		}
		Expect(data(ctx)).To(ConsistOf(before))
	})

	for _, target := range []struct{ name, line, body string }{
		{"PutObject", "PUT /plain/new", "seen"},
		{"PutBucketPolicy", "PUT /plain?policy", " " + policy},
	} {
		// Each ends inside the trailer, where net/http hides why.
		for _, end := range []string{"0\r\n", "0\r\nA: b\r\n"} {
			It(fmt.Sprintf("is told from a %s whose trailer never ends, %q", target.name, end), func(ctx SpecContext) {
				before := data(ctx)

				By("cut off")
				c := open(ctx, addr, target.line, chunk(target.body)+end)
				<-time.After(200 * time.Millisecond)
				Expect(c.CloseWrite()).To(Succeed())
				Expect(answer(c)).To(Equal(chunkCut))

				By("stalled")
				c = open(ctx, addr, target.line, chunk(target.body)+end)
				got, err := io.ReadAll(c)
				Expect(got).To(BeEmpty(), "a connection that timed out was answered")
				if err != nil {
					Expect(err).To(MatchError(ContainSubstring("connection reset")))
				}

				By("reset")
				c = open(ctx, addr, target.line, chunk(target.body)+end)
				<-time.After(200 * time.Millisecond)
				Expect(c.SetLinger(0)).To(Succeed())
				Expect(c.Close()).To(Succeed())

				Consistently(func() []string { return data(ctx) }).WithTimeout(500 * time.Millisecond).WithPolling(100 * time.Millisecond).Should(ConsistOf(before))
				Expect(getPolicy()).To(Equal(policy))
			})
		}
	}

	It("is not what a store's failure during a well-formed one is answered with", func(ctx SpecContext) {
		before := data(ctx)
		big := strings.Repeat("x", 9<<20)
		for why, want := range map[cephtap.Refusal]ownAnswer{
			cephtap.EIO:       chunkUnknown,
			cephtap.ETIMEDOUT: {http.StatusRequestTimeout, "RequestTimeout"},
		} {
			arm := w.store.Site.On(cephtap.Writes, inData(w.store, w.bucket(ctx, "plain"))).Refuse(why)
			Expect(answer(open(ctx, addr, "PUT /plain/new", chunk(big)+"0\r\n\r\n"))).To(Equal(want), why.String())
			Expect(arm.Hits()).To(Equal(1))
		}
		Expect(w.do(w.alice, http.MethodGet, "/plain/new", "")).To(Equal(ownAnswer{http.StatusNotFound, "NoSuchKey"}))
		Expect(data(ctx)).To(ConsistOf(before))
	})
})
