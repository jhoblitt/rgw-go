package op_test

import (
	"net/http"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jhoblitt/rgw-go/internal/op"
	"github.com/jhoblitt/rgw-go/internal/testutil/storeless"
)

// https is that the headers say the request came over https, and open that they
// do not say it came over plain HTTP.
var _ = DescribeTable("a proxy's word on the scheme", storeless.Spec,
	func(h http.Header, https, open bool) {
		Expect(op.ForwardedHTTPS(h)).To(Equal(https), "ForwardedHTTPS")
		Expect(op.ForwardedMayBeHTTPS(h)).To(Equal(open), "ForwardedMayBeHTTPS")
	},
	Entry("no header of the two", http.Header{"X-Forwarded-For": {"https"}}, false, false),

	Entry("X-Forwarded-Proto https", http.Header{"X-Forwarded-Proto": {"https"}}, true, true),
	Entry("X-Forwarded-Proto in capitals", http.Header{"X-Forwarded-Proto": {"HTTPS"}}, true, true),
	Entry("X-Forwarded-Proto in white space", http.Header{"X-Forwarded-Proto": {" https\t"}}, true, true),
	Entry("X-Forwarded-Proto http", http.Header{"X-Forwarded-Proto": {"http"}}, false, false),
	Entry("X-Forwarded-Proto HTTP", http.Header{"X-Forwarded-Proto": {" HTTP "}}, false, false),
	Entry("X-Forwarded-Proto of proxies that all say https", http.Header{"X-Forwarded-Proto": {"https, HTTPS"}}, true, true),
	Entry("X-Forwarded-Proto of an earlier proxy's https", http.Header{"X-Forwarded-Proto": {"https, http"}}, false, true),
	Entry("X-Forwarded-Proto of a later proxy's https", http.Header{"X-Forwarded-Proto": {"http,https"}}, false, true),
	Entry("X-Forwarded-Proto of proxies that all say http", http.Header{"X-Forwarded-Proto": {"http, http"}}, false, false),
	Entry("X-Forwarded-Proto twice, https last", http.Header{"X-Forwarded-Proto": {"http", "https"}}, true, true),
	Entry("X-Forwarded-Proto twice, https first", http.Header{"X-Forwarded-Proto": {"https", "http"}}, false, true),
	Entry("X-Forwarded-Proto twice, http both", http.Header{"X-Forwarded-Proto": {"http", "http"}}, false, false),
	Entry("an empty X-Forwarded-Proto", http.Header{"X-Forwarded-Proto": {""}}, false, true),
	Entry("an X-Forwarded-Proto of no scheme known", http.Header{"X-Forwarded-Proto": {"on"}}, false, true),
	Entry("a quoted X-Forwarded-Proto", http.Header{"X-Forwarded-Proto": {`"https"`}}, false, true),

	Entry("a proto", http.Header{"Forwarded": {"proto=https"}}, true, true),
	Entry("a proto among others", http.Header{"Forwarded": {"for=192.0.2.60;proto=https;by=203.0.113.43"}}, true, true),
	Entry("a proto after white space", http.Header{"Forwarded": {"for=192.0.2.60; proto=https"}}, true, true),
	Entry("a proto with white space about its parts", http.Header{"Forwarded": {"proto = https "}}, true, true),
	Entry("a quoted proto", http.Header{"Forwarded": {`for="[2001:db8:cafe::17]:4711";proto="https"`}}, true, true),
	Entry("a quoted proto with a quoted pair", http.Header{"Forwarded": {`proto="h\ttps"`}}, true, true),
	Entry("a proto in capitals", http.Header{"Forwarded": {"For=192.0.2.60;Proto=HTTPS"}}, true, true),
	Entry("a proto of a later proxy", http.Header{"Forwarded": {"for=192.0.2.43, for=198.51.100.17;proto=https"}}, true, true),
	Entry("a proto of an earlier proxy", http.Header{"Forwarded": {"for=192.0.2.43;proto=https, for=198.51.100.17;proto=http"}}, true, true),
	Entry("Forwarded twice, https last", http.Header{"Forwarded": {"proto=http", "proto=https"}}, true, true),
	Entry("Forwarded twice, https first", http.Header{"Forwarded": {"proto=https", "proto=http"}}, false, true),
	Entry("http", http.Header{"Forwarded": {"for=192.0.2.60;proto=http"}}, false, false),
	Entry("quoted HTTP", http.Header{"Forwarded": {`proto="HTTP"`}}, false, false),
	Entry("no proto", http.Header{"Forwarded": {"for=192.0.2.60"}}, false, true),
	Entry("no proto, X-Forwarded-Proto http", http.Header{"Forwarded": {"for=192.0.2.60"}, "X-Forwarded-Proto": {"http"}}, false, false),
	Entry("empty pairs", http.Header{"Forwarded": {"proto=http;, "}}, false, false),
	Entry("the text in another parameter's quoted value", http.Header{"Forwarded": {`host="a;proto=https";proto=http`}}, false, false),
	Entry("the text after an escaped quote", http.Header{"Forwarded": {`host="a\";proto=https";proto=http`}}, false, false),
	Entry("the text in another parameter's value", http.Header{"Forwarded": {"host=proto=https;proto=http"}}, false, true),
	Entry("a name that ends in proto", http.Header{"Forwarded": {"xproto=https"}}, false, true),
	Entry("a name that ends in proto beside http", http.Header{"Forwarded": {"xproto=https;proto=http"}}, false, false),

	Entry("a scheme that starts with https", http.Header{"Forwarded": {"proto=httpsx"}}, false, true),
	Entry("a quote that does not end", http.Header{"Forwarded": {`host="a;proto=https`}}, false, true),
	Entry("a proto with an unended quote", http.Header{"Forwarded": {`proto="https`}}, false, true),
	Entry("a proto with text after its quote", http.Header{"Forwarded": {`proto="http"s`}}, false, true),
	Entry("a proto with text before its quote", http.Header{"Forwarded": {`proto=x"http"`}}, false, true),
	Entry("a lone backslash", http.Header{"Forwarded": {`proto="\`}}, false, true),
	Entry("a proto with no value", http.Header{"Forwarded": {"proto"}}, false, true),
	Entry("a proto with an empty value", http.Header{"Forwarded": {"proto="}}, false, true),
	Entry("a value with no name", http.Header{"Forwarded": {"=https"}}, false, true),
	Entry("two names", http.Header{"Forwarded": {"for proto=http"}}, false, true),
	Entry("an empty Forwarded", http.Header{"Forwarded": {" "}}, false, true),
	Entry("an empty Forwarded, X-Forwarded-Proto http", http.Header{"Forwarded": {""}, "X-Forwarded-Proto": {"http"}}, false, true),
	Entry("a space for a separator", http.Header{"Forwarded": {"for=1.2.3.4 proto=https"}}, false, true),
	Entry("a tab for a separator", http.Header{"Forwarded": {"for=1.2.3.4\tproto=https"}}, false, true),
	Entry("& for a separator", http.Header{"Forwarded": {"for=1.2.3.4&proto=https"}}, false, true),
	Entry("| for a separator", http.Header{"Forwarded": {"for=1.2.3.4|proto=https"}}, false, true),
	Entry(": for a separator", http.Header{"Forwarded": {"for=1.2.3.4:proto=https"}}, false, true),
	Entry("/ for a separator", http.Header{"Forwarded": {"for=1.2.3.4/proto=https"}}, false, true),
	Entry("a space for a separator, http beside it", http.Header{"Forwarded": {"for=1.2.3.4 proto=https;proto=http"}}, false, true),
	Entry("a percent-encoded name", http.Header{"Forwarded": {"pr%6fto=https"}}, false, true),
	Entry("a name with a no-break space", http.Header{"Forwarded": {"proto\u00a0=https"}}, false, true),
	Entry("a name with a no-break space beside http", http.Header{"Forwarded": {"proto\u00a0=https;proto=http"}}, false, true),
	Entry("an address that RFC 7239 has quoted, with http", http.Header{"Forwarded": {"for=[2001:db8::1]:80;proto=http"}}, false, true),
	Entry("an address that RFC 7239 has quoted, with https", http.Header{"Forwarded": {"for=[2001:db8::1]:80;proto=https"}}, false, true),
	Entry("an address that RFC 7239 has quoted, X-Forwarded-Proto https",
		http.Header{"Forwarded": {"for=[2001:db8::1]:80;proto=https"}, "X-Forwarded-Proto": {"https"}}, true, true),
	Entry("a later pair that does not read", http.Header{"Forwarded": {"proto=https;for"}}, false, true),
	Entry("X-Forwarded-Proto with another separator", http.Header{"X-Forwarded-Proto": {"http https"}}, false, true),
	Entry("X-Forwarded-Proto with an empty value", http.Header{"X-Forwarded-Proto": {"http,"}}, false, true),
	Entry("X-Forwarded-Proto https with an empty value", http.Header{"X-Forwarded-Proto": {"https,"}}, false, true),
	Entry("X-Forwarded-Proto with a no-break space", http.Header{"X-Forwarded-Proto": {"http\u00a0"}}, false, true),

	Entry("the two at odds, X-Forwarded-Proto https", http.Header{"Forwarded": {"proto=http"}, "X-Forwarded-Proto": {"https"}}, true, true),
	Entry("the two at odds, Forwarded https", http.Header{"Forwarded": {"proto=https"}, "X-Forwarded-Proto": {"http"}}, true, true),
)
