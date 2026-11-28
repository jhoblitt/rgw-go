package vhost

import (
	"bufio"
	"net"
	"net/http"
	"net/netip"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/jhoblitt/rgw-go/internal/rgwtext"
)

// findInSet is rgw_find_host_in_domains as radosgw runs it, written apart
// from findHostInDomains: it walks the names as a std::set orders them, in
// byte order without repeats or the empty name, and stops at the first one
// host equals, or ends in after a '.', whatever the ASCII case.
func findInSet(host string, names []string) (domain, subdomain string) {
	set := slices.Compact(slices.Sorted(slices.Values(names)))
	for _, name := range set {
		if name == "" || len(name) > len(host) {
			continue
		}
		pos := len(host) - len(name)
		if cLower(host[pos:]) != cLower(name) {
			continue
		}
		if pos == 0 {
			return host, ""
		}
		if host[pos-1] != '.' {
			continue
		}
		return host[pos:], host[:pos-1]
	}
	return "", ""
}

// cLower is s as tolower leaves each of its bytes in the C locale.
func cLower(s string) string {
	b := []byte(s)
	for i, c := range b {
		if 'A' <= c && c <= 'Z' {
			b[i] = c - 'A' + 'a'
		}
	}
	return string(b)
}

// dottedDigits is the second half of looks_like_ip_address: digits split by
// exactly three periods, none leading or doubled.
var dottedDigits = regexp.MustCompile(`^[0-9]+\.[0-9]+\.[0-9]+\.[0-9]*$`)

// FuzzResolve resolves arbitrary hosts under arbitrary names. Hostname and
// Resolve must not panic. Hostname gives a part of the Host, the whole of
// one without a ':' or a '[', and the host net.SplitHostPort gives when the
// port is digits. Resolve must answer as RGWREST::preprocess does, written
// here from its source over findInSet: a website name's match replaces an S3
// name's under the website API, and a host in no name, or with an empty
// subdomain, is its own bucket when any name is configured and it is a
// bucket name that looks like no IP address. A bucket and domain together
// spell the host, and an address netip reads as IPv6, or digits around three
// dots, looks like an IP address. go test runs the seeds; go test
// -fuzz=FuzzResolve explores from them.
func FuzzResolve(f *testing.F) {
	for _, host := range []string{
		"example.com", "example.com:8080", "S3.Example.com:7480", "[::1]:8080", "[::1]", "example.com:", "example.com:http", "[::1", "",
		"bkt.S3.Example.com", "a.b.example.com", "www.example.org", "bkt.s3.éxample.com", "10.0.0.1", "::1", "ab", "xs3.example.com",
		"a.x.s3.example.com", ".s3.example.com", "Site.WEB.example.com", ".web.example.com", "192.0.2.1", "999.1.2.3", "1.2.3.",
		"1..2.3", "::ffff:10.0.0.1", "ab\xff", strings.Repeat("a", 256), "a/bc", "site.web.example.com",
	} {
		f.Add(host, "s3.example.com", "web.example.com", true)
		f.Add(host, "s3.example.com,,example.com,x.s3.example.com", "x.web.example.com,,web.example.com", true)
		f.Add(host, "example.com", "site.example.com", false)
		f.Add(host, "", "", true)
	}
	f.Fuzz(func(t *testing.T, sent, s3Names, websiteNames string, websiteAPI bool) {
		if len(sent) > 512 || len(s3Names) > 512 || len(websiteNames) > 512 {
			return
		}
		host := Hostname(sent)
		switch {
		case !strings.Contains(sent, host):
			t.Fatalf("Hostname(%q) is %q, no part of it", sent, host)
		case !strings.ContainsAny(sent, ":[") && host != sent:
			t.Fatalf("Hostname(%q) is %q", sent, host)
		}
		if name, port, err := net.SplitHostPort(sent); err == nil && strings.Trim(port, "0123456789") == "" && (strings.HasPrefix(sent, "[") || !strings.Contains(name, ":")) && host != name {
			t.Fatalf("Hostname(%q) is %q, where its host is %q", sent, host, name)
		}

		n := Names{S3: strings.Split(s3Names, ","), Website: strings.Split(websiteNames, ","), WebsiteAPI: websiteAPI}
		var want Target
		if host != "" {
			want.Domain, want.Bucket = findInSet(host, n.S3)
			if websiteAPI {
				if domain, subdomain := findInSet(host, n.Website); domain != "" {
					want = Target{Bucket: subdomain, Domain: domain, Website: true}
				}
			}
			configured := strings.Trim(s3Names, ",") != "" || strings.Trim(websiteNames, ",") != ""
			if want.Bucket == "" && want.Domain != host && configured && !LooksLikeIPAddress(host) && validBucketName(host) {
				want.Bucket = host
			}
		}
		got := Resolve(host, n)
		if got != want {
			t.Fatalf("Resolve(%q) under %+v is %+v, where preprocess gives %+v", host, n, got, want)
		}
		if got.Bucket != "" && got.Domain != "" && got.Bucket != host && got.Bucket+"."+got.Domain != host {
			t.Fatalf("Resolve(%q) under %+v is %+v, which does not spell the host", host, n, got)
		}

		addr, err := netip.ParseAddr(host)
		ipv6 := err == nil && addr.Is6() && addr.Zone() == ""
		if looks := LooksLikeIPAddress(host); looks != (ipv6 || dottedDigits.MatchString(host)) {
			t.Fatalf("LooksLikeIPAddress(%q) is %t, IPv6 %t", host, looks, ipv6)
		}
	})
}

// FuzzRequestTarget splits arbitrary request targets as net/http's server
// delivers them. RequestTarget must not panic. An origin-form target splits
// at its first '?' and joins back to itself, and its path and query are the
// ones net/http reads, the path once url_decode has decoded it. An
// absolute-form http or https target with a path before any '?' gives that
// path and query too. go test runs the seeds; go test
// -fuzz=FuzzRequestTarget explores from them.
func FuzzRequestTarget(f *testing.F) {
	for _, seed := range []string{
		"/b/a|b%2F?x=1&y", "http://h.example.com:8080/k%20v?y", "http://h?x=/y", "ftp://h/k?q", "/", "/b/k", "/b/k?", "/b/k??acl",
		"/a%2Fb+c%41?x=1", "*", "https://h/p/q?a=b?c", "ws://h/p", "wss://h", "http://h", "/%zz", "//h/p", "/p#f?q", "http:///p?q",
	} {
		f.Add(seed)
	}
	f.Fuzz(func(t *testing.T, target string) {
		if len(target) > 1024 {
			return
		}
		req, err := http.ReadRequest(bufio.NewReader(strings.NewReader("GET " + target + " HTTP/1.1\r\nHost: s3.example.com\r\n\r\n")))
		if err != nil || req.RequestURI != target {
			return
		}
		path, query := RequestTarget(req)
		before, after, found := strings.Cut(target, "?")
		switch {
		case strings.HasPrefix(target, "/"):
			if path != before || query != after {
				t.Fatalf("%q splits as %q and %q", target, path, query)
			}
			if query != req.URL.RawQuery || rgwtext.URLDecode(path, false) != req.URL.Path {
				t.Fatalf("%q splits as %q and %q, where net/http reads the path %q and the query %q", target, path, query, req.URL.Path, req.URL.RawQuery)
			}
		case (strings.HasPrefix(target, "http://") || strings.HasPrefix(target, "https://")) && strings.HasPrefix(req.URL.Path, "/") &&
			strings.Contains(strings.TrimPrefix(before, req.URL.Scheme+"://"), "/"):
			if query != req.URL.RawQuery || rgwtext.URLDecode(path, false) != req.URL.Path {
				t.Fatalf("%q splits as %q and %q, where net/http reads the path %q and the query %q", target, path, query, req.URL.Path, req.URL.RawQuery)
			}
		}
		if !strings.HasSuffix(target, path) && !strings.Contains(target, path+"?") || found && !strings.HasSuffix(target, query) {
			t.Fatalf("%q splits as %q and %q, which it does not hold", target, path, query)
		}
	})
}
