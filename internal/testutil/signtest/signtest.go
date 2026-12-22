// Package signtest signs the requests specs write by hand, for the suites
// that compare gateways on the wire.
package signtest

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	v4 "github.com/aws/aws-sdk-go-v2/aws/signer/v4"
	"github.com/aws/smithy-go/encoding/httpbinding"
)

// Sign signs req for S3 in region with SigV4 over payloadHash and leaves its
// URL as written. aws-sdk-go-v2's signer writes the query it signed back into
// the request, sorted, every bare name given a '=' and every value encoded
// afresh, so a case about a query's order or spelling would test neither.
//
// The caller sets X-Amz-Content-Sha256 first where the request is to carry
// it: the signer does not add it.
//
// It refuses a query whose signature would not cover what is sent: one
// url.ParseQuery cannot read, whose unreadable pairs the signer leaves out,
// and one that repeats a name with its values out of order, which the signer
// sorts by their encoded form and both gateways take as they came. A case that wants such a query
// signs it itself.
func Sign(ctx context.Context, req *http.Request, creds aws.Credentials, payloadHash, region string) error {
	query, err := url.ParseQuery(req.URL.RawQuery)
	if err != nil {
		return fmt.Errorf("signing the query %q: %w", req.URL.RawQuery, err)
	}
	for name, values := range query {
		if !slices.IsSortedFunc(values, compareEncoded) {
			return fmt.Errorf("signing the query %q: the values of %q are out of order, and the signature would cover them sorted", req.URL.RawQuery, name)
		}
	}
	written := *req.URL
	// The gateways decode the path and encode it once, every reserved
	// character but '/' escaped, whichever way it was sent.
	req.URL.RawPath = httpbinding.EscapePath(req.URL.Path, false)
	signer := v4.NewSigner(func(o *v4.SignerOptions) { o.DisableURIPathEscaping = true })
	err = signer.SignHTTP(ctx, creds, req, payloadHash, "s3", region, time.Now())
	*req.URL = written
	return err
}

// compareEncoded orders two values as the signer's EncodeQuery does, by their
// encoded form: "a/b" is after "a-b", and "a%2Fb" before it.
func compareEncoded(a, b string) int {
	return strings.Compare(encodeValue(a), encodeValue(b))
}

func encodeValue(v string) string { return strings.ReplaceAll(url.QueryEscape(v), "+", "%20") }
