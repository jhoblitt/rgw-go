package frontend_test

import (
	"bytes"
	"context"
	"crypto/md5" //nolint:gosec // the ETag PutObject computes over a body
	"fmt"
	"io"
	"math/rand/v2"
	"net"
	"net/http"
	"testing"

	"github.com/jhoblitt/rgw-go/internal/frontend"
)

// benchConn serves h and returns a connection to it.
func benchConn(b *testing.B, h http.HandlerFunc) net.Conn {
	b.Helper()
	s, err := frontend.New(frontend.Spec{
		Endpoints: []string{"127.0.0.1:0"}, RequestTimeout: frontend.DefaultRequestTimeout, MaxHeaderSize: frontend.DefaultMaxHeaderSize,
	}, h)
	if err != nil {
		b.Fatal(err)
	}
	if err = s.Listen(); err != nil {
		b.Fatal(err)
	}
	ctx, cancel := context.WithCancel(b.Context())
	done := make(chan error, 1)
	go func() { done <- s.Serve(ctx) }()
	c, err := (&net.Dialer{}).DialContext(ctx, "tcp", s.Addrs()[0].String())
	if err != nil {
		b.Fatal(err)
	}
	b.Cleanup(func() {
		if err := c.Close(); err != nil {
			b.Error(err)
		}
		cancel()
		if err := <-done; err != nil {
			b.Error(err)
		}
	})
	return c
}

// roundTrips sends request over and over on one connection and reads each
// response, every one of which is as long as the first.
func roundTrips(b *testing.B, c net.Conn, request []byte) {
	b.Helper()
	response := make([]byte, 4<<10)
	if _, err := c.Write(request); err != nil {
		b.Fatal(err)
	}
	n, err := c.Read(response)
	if err != nil {
		b.Fatal(err)
	}
	b.ReportAllocs()
	for b.Loop() {
		if _, err := c.Write(request); err != nil {
			b.Fatal(err)
		}
		if _, err := io.ReadFull(c, response[:n]); err != nil {
			b.Fatal(err)
		}
	}
}

// BenchmarkKeepAlive is a request with nothing to do on a kept connection.
func BenchmarkKeepAlive(b *testing.B) {
	c := benchConn(b, func(http.ResponseWriter, *http.Request) {})
	roundTrips(b, c, []byte("GET /b/o HTTP/1.1\r\nHost: s3\r\nX-Amz-Date: 20261222T000000Z\r\nContent-Length: 0\r\n\r\n"))
}

// BenchmarkSmallPut is a PUT of three bytes, in each framing of a body, which
// the handler reads.
func BenchmarkSmallPut(b *testing.B) {
	for name, request := range map[string]string{"length": ordinaryPut("/b/o"), "chunked": chunkedPut("/b/o")} {
		b.Run(name, func(b *testing.B) {
			c := benchConn(b, func(w http.ResponseWriter, r *http.Request) {
				if _, err := io.Copy(io.Discard, r.Body); err != nil {
					http.Error(w, err.Error(), http.StatusBadRequest)
				}
			})
			roundTrips(b, c, []byte(request))
		})
	}
}

// BenchmarkPutBody is a PUT whose body the handler hashes as PutObject does,
// so the framing scan is measured against the least a PutObject costs.
func BenchmarkPutBody(b *testing.B) {
	const size = 4 << 20
	random := make([]byte, size)
	rng := rand.NewChaCha8([32]byte{31})
	_, _ = rng.Read(random) //nolint:errcheck // it never fails
	line := []byte("2026-12-22T00:00:00Z INFO an ordinary line of a log, of eighty bytes or so.....\n")
	for _, body := range []struct {
		name string
		data []byte
	}{
		{"random", random},
		{"text", bytes.Repeat(line, size/len(line))},
		{"newlines", bytes.Repeat([]byte("\n"), size)},
		{"candidates", bytes.Repeat([]byte("transfer-encoding\n"), size/18)},
	} {
		b.Run(body.name, func(b *testing.B) {
			buf := make([]byte, 1<<20)
			c := benchConn(b, func(w http.ResponseWriter, r *http.Request) {
				h := md5.New() //nolint:gosec // as above
				if _, err := io.CopyBuffer(struct{ io.Writer }{h}, struct{ io.Reader }{r.Body}, buf); err != nil {
					http.Error(w, err.Error(), http.StatusBadRequest)
				}
			})
			b.SetBytes(int64(len(body.data)))
			roundTrips(b, c, append(fmt.Appendf(nil, "PUT /b/o HTTP/1.1\r\nHost: s3\r\nContent-Length: %d\r\n\r\n", len(body.data)), body.data...))
		})
	}
}
