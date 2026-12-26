package auth

import (
	"bufio"
	"bytes"
	"context"
	"fmt"
	"net/http"
	"net/textproto"
	"slices"
	"strings"

	"github.com/jhoblitt/rgw-go/internal/op"
)

const (
	// fuzzHost is the gateway's one S3 name in every target.
	fuzzHost = "s3.example.com"
	// anyForms is put_obj's payload forms, the only route that takes both.
	anyForms = op.PayloadSigned | op.PayloadChunked
)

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
