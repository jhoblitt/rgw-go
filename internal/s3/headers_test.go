//go:build integration

package s3_test

import (
	"bufio"
	"context"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"net/textproto"
	"strings"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jhoblitt/rgw-go/internal/meta"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephlink"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephtest"
)

// wireHeaders sends method for target to h over a plain TCP connection and
// returns the response's header lines as the server wrote them, without
// net/http's client, which canonicalizes every name it reads.
func wireHeaders(ctx context.Context, h http.Handler, method, target string) []string {
	GinkgoHelper()
	srv := httptest.NewServer(h)
	DeferCleanup(srv.Close)
	var d net.Dialer
	conn, err := d.DialContext(ctx, "tcp", srv.Listener.Addr().String())
	Expect(err).NotTo(HaveOccurred())
	DeferCleanup(conn.Close)
	_, err = fmt.Fprintf(conn, "%s %s HTTP/1.1\r\nHost: %s\r\nConnection: close\r\n\r\n", method, target, srv.Listener.Addr())
	Expect(err).NotTo(HaveOccurred())
	tr := textproto.NewReader(bufio.NewReader(conn))
	status, err := tr.ReadLine()
	Expect(err).NotTo(HaveOccurred())
	Expect(status).To(HavePrefix("HTTP/1.1 200 "))
	var lines []string
	for {
		line, err := tr.ReadLine()
		Expect(err).NotTo(HaveOccurred())
		if line == "" {
			return lines
		}
		lines = append(lines, line)
	}
}

// headerNames is the name of each header line.
func headerNames(lines []string) []string {
	names := make([]string, len(lines))
	for i, l := range lines {
		names[i], _, _ = strings.Cut(l, ":")
	}
	return names
}

var _ = Describe("response header names", cephtest.CheckCluster, func() {
	// radosgw sends each name as dump_header is handed it: a user metadata
	// name as its attr is stored after user.rgw.
	// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/rgw_rest_s3.cc#L581-L585 at v19.2.6,
	// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_rest_s3.cc#L698-L702 at v20.2.4),
	// and every other name as its source spells it. SDKs take the bytes after
	// x-amz-meta- for the metadata key.
	for _, method := range []string{http.MethodGet, http.MethodHead} {
		It(method+" sends user metadata, and radosgw's other names, in radosgw's case", func(ctx SpecContext) {
			w := newReadWorld(ctx, cephlink.Release())
			w.put(ctx, "mixed", []byte("data"), map[string][]byte{
				meta.AttrMetaPrefix + "lower":     []byte("one\x00"),
				meta.AttrMetaPrefix + "MixedCase": []byte("two\x00"),
			})
			lines := wireHeaders(ctx, w.handler(w.env(nil), w.alice), method, "/plain/mixed")
			Expect(lines).To(ContainElements("x-amz-meta-lower: one", "x-amz-meta-MixedCase: two"))
			Expect(headerNames(lines)).To(ContainElements("x-amz-request-id", "x-rgw-object-type", "ETag", "Last-Modified", "Content-Type", "Server"))
			for _, canonical := range []string{"X-Amz-Meta-Lower", "X-Amz-Meta-Mixedcase", "X-Amz-Request-Id", "X-Rgw-Object-Type", "Etag"} {
				Expect(headerNames(lines)).NotTo(ContainElement(canonical))
			}
		})
	}
})
