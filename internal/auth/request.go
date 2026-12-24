package auth

import (
	"net"
	"net/http"
	"strings"

	"github.com/jhoblitt/rgw-go/internal/rgwtext"
	"github.com/jhoblitt/rgw-go/internal/vhost"
)

// aws4Algorithm is AWS4_HMAC_SHA256_STR.
const aws4Algorithm = "AWS4-HMAC-SHA256"

// sysParamPrefix is RGW_SYS_PARAM_PREFIX
// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/rgw_common.h#L78 at v19.2.6).
const sysParamPrefix = "rgwx-"

var (
	// subResources are the names RGWHTTPArgs::append files under
	// sub_resources with their value
	// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/rgw_common.cc#L927-L961 at v19.2.6,
	// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_common.cc#L940-L974 at v20.2.4).
	subResources = map[string]bool{
		"acl": true, "cors": true, "notification": true, "location": true, "logging": true, "usage": true,
		"lifecycle": true, "delete": true, "uploads": true, "partNumber": true, "uploadId": true, "versionId": true,
		"start-date": true, "end-date": true, "versions": true, "versioning": true, "website": true,
		"requestPayment": true, "torrent": true, "tagging": true, "append": true, "position": true,
		"policyStatus": true, "publicAccessBlock": true,
		"response-content-type": true, "response-content-language": true, "response-expires": true,
		"response-cache-control": true, "response-content-disposition": true, "response-content-encoding": true,
	}
	// adminSubResources are the names of which append files only the first a
	// query carries, with an empty value
	// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/rgw_common.cc#L962-L975 at v19.2.6,
	// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_common.cc#L975-L988 at v20.2.4).
	// parseQuery files policy as well, wherever it stands: SigV2 signs it,
	// alone of the nine, and the S3 and the admin dispatch read it wherever
	// it stands (docs/differences.md).
	adminSubResources = map[string]bool{
		"subuser": true, "key": true, "caps": true, "index": true, "policy": true, "quota": true,
		"list": true, "object": true, "sync": true,
	}
)

// requestView is the part of req_info the engines read.
type requestView struct {
	req *http.Request
	// rawPath is req_info.request_uri before RGWREST::preprocess prepends a
	// virtual-hosted bucket: the target as sent, absolute form reduced.
	rawPath string
	// rawQuery is req_info.request_params, the query as sent.
	rawQuery string
	// params is RGWHTTPArgs::val_map, sysParams its sys_val_map (the rgwx-
	// names) and subres its sub_resources.
	params, sysParams, subres map[string]string
}

// newRequestView builds req_info's view of req, its target split as
// vhost.RequestTarget splits it.
func newRequestView(req *http.Request) *requestView {
	path, query := vhost.RequestTarget(req)
	rv := &requestView{
		req: req, rawPath: path, rawQuery: query,
		params: map[string]string{}, sysParams: map[string]string{}, subres: map[string]string{},
	}
	rv.parseQuery()
	return rv
}

// parseQuery is RGWHTTPArgs::parse and append
// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/rgw_common.cc#L848-L975 at v19.2.6,
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_common.cc#L861-L988 at v20.2.4),
// but for where policy is filed (adminSubResources).
// Each '&'-separated piece is url-decoded as query text before it is split
// at its first '=', so an escaped '=' splits too. A name containing
// "X-Amz-" is lower-cased; the last of a repeated name wins.
func (rv *requestView) parseQuery() {
	if rv.rawQuery == "" {
		return
	}
	adminAdded := false
	for piece := range strings.SplitSeq(strings.TrimPrefix(rv.rawQuery, "?"), "&") {
		name, val, _ := strings.Cut(rgwtext.URLDecode(piece, true), "=")
		if strings.Contains(name, "X-Amz-") {
			name = asciiLower(name)
		}
		if strings.HasPrefix(name, sysParamPrefix) {
			rv.sysParams[name] = val
		} else {
			rv.params[name] = val
		}
		switch {
		case subResources[name]:
			rv.subres[name] = val
		case adminSubResources[name] && (!adminAdded || name == "policy"):
			rv.subres[name] = ""
			adminAdded = true
		}
	}
}

// param is RGWHTTPArgs::get.
func (rv *requestView) param(name string) (string, bool) {
	v, ok := rv.params[name]
	return v, ok
}

// header is RGWEnv::get for a signed-header token. Beast files a header as
// HTTP_ and its name upper-cased with '-' and '_' swapped, and radosgw maps a
// token the same way into a map that ignores case
// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/rgw_asio_client.cc#L36-L66;
// https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/rgw_auth_s3.cc#L749-L755,
// https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/rgw_env.cc#L46-L53 at v19.2.6),
// so a token finds the header whose name equals it but for case, and the last
// of a repeated header. net/http keeps the Host header in req.Host and a
// chunked Transfer-Encoding in req.TransferEncoding; for an absolute-form
// target it puts the target's authority in req.Host and drops the Host
// header, which beast keeps. HTTP/1.1 requires a Host header, so an empty
// req.Host there is one sent empty, which beast files as an empty HTTP_HOST;
// under HTTP/1.0 net/http leaves an empty header and none alike.
func (rv *requestView) header(name string) (string, bool) {
	switch asciiLower(name) {
	case "host":
		return rv.req.Host, rv.req.Host != "" || rv.req.ProtoAtLeast(1, 1)
	case "transfer-encoding":
		if len(rv.req.TransferEncoding) > 0 {
			return strings.Join(rv.req.TransferEncoding, ","), true
		}
	}
	vs := rv.req.Header.Values(name)
	if len(vs) == 0 {
		return "", false
	}
	return vs[len(vs)-1], true
}

// headerValues is every instance of a header, in the order sent, where
// header answers the last alone, as radosgw's environment holds it. It is
// the aws-chunked trailer list's reading, which op.TrailerNames refuses when
// a request carries more than one instance; a signature covers the last
// instance either way (canonicalHeadersV4 signs through header). Host and
// Transfer-Encoding, which header answers from outside the map, are not
// asked for here.
func (rv *requestView) headerValues(name string) []string {
	return rv.req.Header.Values(name)
}

// contentLength is the request's Content-Length, -1 for a chunked transfer
// encoding.
func (rv *requestView) contentLength() int64 { return rv.req.ContentLength }

// chunkedTE reports a chunked Transfer-Encoding, the only one net/http
// accepts.
func (rv *requestView) chunkedTE() bool { return len(rv.req.TransferEncoding) > 0 }

// localPort is SERVER_PORT, the listener's port, and whether beast would
// also set SERVER_PORT_SECURE, which it does on a TLS listener
// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/rgw_asio_client.cc#L86-L91).
func (rv *requestView) localPort() (port string, secure bool) {
	secure = rv.req.TLS != nil
	addr, ok := rv.req.Context().Value(http.LocalAddrContextKey).(net.Addr)
	if !ok {
		return "", secure
	}
	_, port, err := net.SplitHostPort(addr.String())
	if err != nil {
		return "", secure
	}
	return port, secure
}

// version and route are radosgw's AwsVersion and AwsRoute.
type version uint8

const (
	versionUnknown version = iota
	versionV2
	versionV4
)

type route uint8

const (
	routeQuery route = iota
	routeHeaders
)

// discoverFlavour is radosgw's choice of signature version and route
// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/rgw_rest_s3.cc#L5071-L5105 at v19.2.6,
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_rest_s3.cc#L5631-L5665 at v20.2.4):
// a non-empty Authorization header is the header route, v4 or v2 by its
// prefix; otherwise the query decides, by an exact x-amz-algorithm or a
// non-empty AWSAccessKeyId.
func discoverFlavour(rv *requestView) (version, route) {
	if a, _ := rv.header("authorization"); a != "" {
		switch {
		case strings.HasPrefix(a, aws4Algorithm):
			return versionV4, routeHeaders
		case strings.HasPrefix(a, "AWS "):
			return versionV2, routeHeaders
		}
		return versionUnknown, routeHeaders
	}
	if alg, _ := rv.param("x-amz-algorithm"); alg == aws4Algorithm {
		return versionV4, routeQuery
	}
	if id, _ := rv.param("AWSAccessKeyId"); id != "" {
		return versionV2, routeQuery
	}
	return versionUnknown, routeQuery
}
