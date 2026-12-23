package s3_test

import (
	"context"
	"fmt"
	"maps"
	"net/http"
	"net/http/httptest"
	"strings"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jhoblitt/rgw-go/internal/denc"
	"github.com/jhoblitt/rgw-go/internal/meta"
	"github.com/jhoblitt/rgw-go/internal/op"
	"github.com/jhoblitt/rgw-go/internal/sse"
)

// followingWrite is a write whose encryption radosgw takes from elsewhere
// than a PutObject's, and that rgw-go answers as a PutObject where radosgw
// would store in the clear what was asked to be encrypted: a CopyObject of
// src to dst.
type followingWrite struct {
	name string
	// cases are the rows of the write.
	cases func() []cryptCase
	send  func(w *writeWorld, route op.AuthRoute, who *op.UserRecord, origin, id, query string, hdr ...string) *httptest.ResponseRecorder
}

var (
	copyWrite = followingWrite{
		"CopyObject", copyCases,
		func(w *writeWorld, route op.AuthRoute, who *op.UserRecord, origin, _, query string, hdr ...string) *httptest.ResponseRecorder {
			return w.sendAllOn(route, who, http.MethodPut, origin+withQuery("/plain/dst", query), "",
				append([]string{"X-Amz-Copy-Source", "/plain/src"}, hdr...)...)
		},
	}
	followingWrites = []followingWrite{copyWrite}
)

// followingWorld is a world with an upload of k, whose id it returns, begun
// before the bucket had stored for its default encryption, nil for none.
func followingWorld(ctx context.Context, rel denc.Release, stored []byte) (*writeWorld, string) {
	GinkgoHelper()
	w := newWriteWorld(ctx, rel)
	id := w.initUpload(w.alice, "/plain/k")
	if stored != nil {
		w.setBucketAttrs(ctx, map[string][]byte{op.AttrBucketEncryption: stored})
	}
	return w, id
}

// expectFollowed checks rec against want, and that a refusal left nothing: no
// object, version or index entry but src's, no part, and the upload.
func expectFollowed(ctx context.Context, w *writeWorld, a followingWrite, id string, rec *httptest.ResponseRecorder, want writeAnswer, why string) {
	GinkgoHelper()
	Expect(answered(rec)).To(Equal(want), why)
	names, parts := []string{"src"}, 0
	switch {
	case want.Status != 200:
	case a.name == copyWrite.name:
		names = []string{"dst", "src"}
		Expect(w.stat(ctx, "dst").Attrs).NotTo(HaveKey(meta.AttrCryptMode), why)
	default:
		parts = 1
	}
	res, err := w.store.ListObjects(ctx, w.bucket(ctx), op.ListObjectsParams{MaxKeys: 1000, ListVersions: true})
	Expect(err).NotTo(HaveOccurred())
	got := make([]string, 0, len(res.Entries))
	for _, e := range res.Entries {
		got = append(got, e.Key.Name)
	}
	Expect(got).To(Equal(names), why)
	Expect(w.uploads(ctx)).To(HaveLen(1), why)
	Expect(w.parts(ctx, "k", id)).To(HaveLen(parts), why)
}

// copyCases are a CopyObject's rows. A bucket's default and an algorithm
// answer as a PutObject's do, but once the requester is authorized; the names
// that ask for nothing of themselves are ignored; and an SSE-C name is 501
// whatever stands beside it.
func copyCases() []cryptCase {
	kms, aes := defaultRule("aws:kms", "kid", false), defaultRule("AES256", "", false)
	emptyKeyID := always(badArgument(msgKeyIDMissing))
	cs := []cryptCase{
		{name: "AES256", hdr: []string{sseHeaderName, "AES256"}, want: unservedAES256},
		{name: "aws:kms", hdr: []string{sseHeaderName, "aws:kms"}, want: unservedNoKeyID},
		{name: "aws:kms with a key id", hdr: []string{sseHeaderName, "aws:kms", sseKMSKeyHeader, "k"}, want: unservedKey("k")},
		{name: "aws:kms with an empty key id", hdr: []string{sseHeaderName, "aws:kms", sseKMSKeyHeader, ""}, want: unservedNoKeyID},
		{name: "aws:kms with a key id and a bucket key", hdr: []string{sseHeaderName, "aws:kms", sseKMSKeyHeader, "k", sseBucketKeyHdr, "true"}, want: unservedKey("k")},
		{name: "aws:kms:dsse", hdr: []string{sseHeaderName, "aws:kms:dsse"}, want: unservedAlgorithm},
		{name: "an algorithm nobody serves", hdr: []string{sseHeaderName, "ROT13"}, want: unservedAlgorithm},
		{name: "two algorithms, the last of which counts", hdr: []string{sseHeaderName, "AES256", sseHeaderName, "aws:kms"}, want: unservedNoKeyID},
		{name: "an algorithm and then none", hdr: []string{sseHeaderName, "AES256", sseHeaderName, ""}, want: unservedAES256},
		{name: "no algorithm and then one", hdr: []string{sseHeaderName, "", sseHeaderName, "AES256"}, want: unservedAES256},

		{name: "a key id", hdr: []string{sseKMSKeyHeader, "k"}, want: incomplete(sseKMSKeyHeader)},
		{name: "a key id and then none", hdr: []string{sseKMSKeyHeader, "k", sseKMSKeyHeader, ""}, want: incomplete(sseKMSKeyHeader)},
		{name: "a key id with a bucket key and a context", hdr: []string{sseKMSKeyHeader, "k", sseBucketKeyHdr, "true", sseContextHeader, "%%%"}, want: incomplete(sseKMSKeyHeader)},
		{name: "an empty key id", hdr: []string{sseKMSKeyHeader, ""}, want: emptyKeyID, early: true},
		{name: "an empty key id beside a bucket key", hdr: []string{sseKMSKeyHeader, "", sseBucketKeyHdr, "true"}, want: emptyKeyID, early: true},
		{name: "a bucket key", hdr: []string{sseBucketKeyHdr, "true"}, want: always(storedInClear)},
		{name: "an empty bucket key", hdr: []string{sseBucketKeyHdr, ""}, want: always(storedInClear)},
		{name: "a context", hdr: []string{sseContextHeader, "%%%"}, want: always(storedInClear)},
		{name: "an empty context", hdr: []string{sseContextHeader, ""}, want: always(storedInClear)},
		{name: "a bucket key and a context", hdr: []string{sseBucketKeyHdr, "true", sseContextHeader, "e30="}, want: always(storedInClear)},

		{name: "an empty algorithm", hdr: []string{sseHeaderName, ""}, want: always(badArgument(msgAlgorithm)), early: true},
		{name: "an empty algorithm beside a key id", hdr: []string{sseHeaderName, "", sseKMSKeyHeader, "k"}, want: always(badArgument(msgAlgorithm)), early: true},
		{name: "an empty algorithm beside a bucket key", hdr: []string{sseHeaderName, "", sseBucketKeyHdr, "true"}, want: always(badArgument(msgAlgorithm)), early: true},

		{name: "SSE-C", hdr: sseCRequest(encryptedUploadKey()), want: always(notServed), early: true},
		{name: "an SSE-C name nobody gives a meaning", hdr: []string{sseCustomerFooHdr, "v"}, want: always(notServed), early: true},
		{name: "an empty SSE-C algorithm", hdr: []string{sseCAlgorithmHeader, ""}, want: always(badArgument(msgEmptySSEC)), early: true},
		{name: "an empty SSE-C algorithm beside AES256", hdr: []string{sseCAlgorithmHeader, "", sseHeaderName, "AES256"}, want: always(badArgument(msgEmptySSEC)), early: true},
		{name: "the source's SSE-C key", hdr: []string{sseCopyKeyHeader, "a2V5"}, want: always(notServed), early: true},
		{name: "the source's SSE-C key beside AES256", hdr: []string{sseCopyKeyHeader, "a2V5", sseHeaderName, "AES256"}, want: always(notServed), early: true},
		{name: "the source's SSE-C algorithm, empty", hdr: []string{sseCCopyAlgorithm, ""}, want: always(storedInClear)},

		{name: "a name no gateway gives a meaning", hdr: []string{sseOtherHeader, "v"}, want: always(storedInClear)},
		{name: "a name only the first 20 bytes of the prefix match", hdr: []string{sseTwentyBytesHdr, "v"}, want: always(storedInClear)},
		{name: "both, beside AES256", hdr: []string{sseOtherHeader, "v", sseTwentyBytesHdr, "v", sseHeaderName, "AES256"}, want: unservedAES256},

		{name: "AES256 over a default of aws:kms with a key id", stored: kms, hdr: []string{sseHeaderName, "AES256"}, want: unservedAES256},
		{name: "aws:kms over a default of aws:kms with a key id it does not take", stored: kms, hdr: []string{sseHeaderName, "aws:kms"}, want: unservedNoKeyID},
		{name: "aws:kms with a key id over a default with another", stored: kms, hdr: []string{sseHeaderName, "aws:kms", sseKMSKeyHeader, "k"}, want: unservedKey("k")},
		{name: "AES256 over a default refused for its own names", stored: defaultRule("AES256", "", true), hdr: []string{sseHeaderName, "AES256"}, want: unservedAES256},
		{name: "a key id over a default of aws:kms", stored: kms, hdr: []string{sseKMSKeyHeader, "k"}, want: incomplete(sseKMSKeyHeader)},
		{name: "a bucket key over a default of AES256, which it does not join", stored: aes, hdr: []string{sseBucketKeyHdr, "true"}, want: unservedAES256},
		{name: "a context over a default of aws:kms, which it does not join", stored: kms, hdr: []string{sseContextHeader, "%%%"}, want: unservedKey("kid")},
		{name: "a name no gateway gives a meaning over a default of AES256", stored: aes, hdr: []string{sseOtherHeader, "v"}, want: unservedAES256},
		{name: "SSE-C over a default of AES256", stored: aes, hdr: sseCRequest(encryptedUploadKey()), want: always(notServed), early: true},
		{name: "an empty algorithm over a default of AES256", stored: aes, hdr: []string{sseHeaderName, ""}, want: always(badArgument(msgAlgorithm)), early: true},
		{name: "AES256 over a default that does not decode", stored: []byte{1}, hdr: []string{sseHeaderName, "AES256"}, want: always(badArgument(msgUndecodable))},
		{name: "aws:kms with a key id over a default that does not decode", stored: []byte{1}, hdr: []string{sseHeaderName, "aws:kms", sseKMSKeyHeader, "k"}, want: always(badArgument(msgUndecodable))},
		{name: "a bucket key over a default that does not decode", stored: []byte{1}, hdr: []string{sseBucketKeyHdr, "true"}, want: always(badArgument(msgUndecodable))},
		{name: "a key id over a default that does not decode", stored: []byte{1}, hdr: []string{sseKMSKeyHeader, "k"}, want: always(badArgument(msgUndecodable))},
		{name: "AES256 with a key id over a default that does not decode", stored: []byte{1}, hdr: []string{sseHeaderName, "AES256", sseKMSKeyHeader, "k"}, want: always(badArgument(msgUndecodable))},
		{name: "SSE-C over a default that does not decode", stored: []byte{1}, hdr: sseCRequest(encryptedUploadKey()), want: always(notServed), early: true},
	}
	for _, value := range []string{"true", ""} {
		for _, kmsName := range []string{sseKMSKeyHeader, sseBucketKeyHdr, sseContextHeader} {
			for _, algorithm := range []string{"AES256", "aws:kms:dsse", "ROT13"} {
				cs = append(cs, cryptCase{
					name: fmt.Sprintf("%s %q beside %s", kmsName, value, algorithm), want: mismatch(algorithm),
					hdr: []string{sseHeaderName, algorithm, kmsName, value},
				})
			}
		}
		for _, other := range []string{sseHeaderName, sseKMSKeyHeader, sseBucketKeyHdr, sseContextHeader, sseOtherHeader} {
			cs = append(cs, cryptCase{
				name: fmt.Sprintf("an SSE-C name beside %s %q", other, value), want: always(notServed), early: true,
				hdr: []string{sseCAlgorithmHeader, "AES256", other, value},
			})
		}
	}
	return append(append(defaultCases(), contextCases()...), cs...)
}

// copyQueryCases is what a CopyObject's query asks for, which radosgw ignores:
// a CreateMultipartUpload's rows, but that an SSE-C name is 501 whatever
// stands beside it.
func copyQueryCases() []queryCase {
	cs := createQueryCases()
	for i := range cs {
		if cs[i].want == always(badArgument(msgPair)) {
			cs[i].want = always(notServed)
		}
	}
	return append(cs,
		queryCase{name: "the KMS key id in upper case", query: "X-AMZ-SERVER-SIDE-ENCRYPTION-AWS-KMS-KEY-ID=k", want: incomplete(sseKMSKeyHeader)},
		queryCase{
			name: "AES256 beside a header's bucket key", query: "x-amz-server-side-encryption=AES256",
			hdr: []string{sseBucketKeyHdr, "true"}, want: mismatch("AES256"),
		},
	)
}

// allQueryRoutes are the authentication routes, those that sign a query's
// encryption and those that do not.
func allQueryRoutes() map[string]op.AuthRoute {
	routes := map[string]op.AuthRoute{}
	for _, m := range []map[string]op.AuthRoute{signedQueryRoutes, unsignedQueryRoutes} {
		maps.Copy(routes, m)
	}
	return routes
}

// A CopyObject answers as a PutObject on the same release where radosgw would store in the clear what was asked to be
// encrypted (docs/differences.md).
var _ = Describe("the encryption a CopyObject asks for", func() {
	for _, a := range followingWrites {
		for _, c := range a.cases() {
			It(fmt.Sprintf("answers a %s asking by its headers over each transport, per release: %s", a.name, c.name), func(ctx SpecContext) {
				for _, rel := range sseReleases {
					for tls, origin := range transports {
						w, id := followingWorld(ctx, rel, c.stored)
						rec := a.send(w, op.RouteSigV4Header, w.alice, origin, id, "", c.hdr...)
						expectFollowed(ctx, w, a, id, rec, c.want.at(rel, tls), fmt.Sprintf("release %d, tls %t", rel, tls))
					}
				}
			})

			It(fmt.Sprintf("tells a requester the bucket refuses only what the request shows, for a %s: %s", a.name, c.name), func(ctx SpecContext) {
				for _, rel := range sseReleases {
					for tls, origin := range transports {
						w, id := followingWorld(ctx, rel, c.stored)
						want := accessDenied
						if c.early {
							want = c.want.at(rel, tls)
						}
						rec := a.send(w, op.RouteSigV4Header, w.bob, origin, id, "", c.hdr...)
						expectFollowed(ctx, w, a, id, rec, want, fmt.Sprintf("release %d, tls %t", rel, tls))
					}
				}
			})
		}
	}

	Describe("named in the query", func() {
		It("is a CopyObject's when it asks, on every route, and otherwise ignored", func(ctx SpecContext) {
			for _, rel := range sseReleases {
				for name, route := range allQueryRoutes() {
					for _, c := range copyQueryCases() {
						for tls, origin := range transports {
							why := fmt.Sprintf("release %d, %s, tls %t: %s", rel, name, tls, c.name)
							w, id := followingWorld(ctx, rel, nil)
							refused := accessDenied
							if c.want == always(notServed) {
								refused = notServed
							}
							expectFollowed(ctx, w, copyWrite, id, copyWrite.send(w, route, w.bob, origin, id, c.query, c.hdr...), refused, why)
							expectFollowed(ctx, w, copyWrite, id, copyWrite.send(w, route, w.alice, origin, id, c.query, c.hdr...), c.want.at(rel, tls), why)
						}
					}
				}
			}
		})

		It("wins over the header on the routes that sign it and loses to it on the others", func(ctx SpecContext) {
			for _, rel := range sseReleases {
				for _, a := range followingWrites {
					for name, route := range allQueryRoutes() {
						want := badArgument("")
						if _, unsigned := unsignedQueryRoutes[name]; unsigned {
							want = badArgument(msgKeyIDMissing)
						}
						w, id := followingWorld(ctx, rel, nil)
						rec := a.send(w, route, w.alice, overTLS, id, "x-amz-server-side-encryption=AES256", sseHeaderName, "aws:kms")
						expectFollowed(ctx, w, a, id, rec, want, fmt.Sprintf("release %d, %s, %s", rel, a.name, name))
					}
				}
			}
		})
	})

	// The rows say what each write answers. This one says what none may do,
	// from the names alone, over TLS, where less is refused.
	It("is never stored in the clear, and a refusal leaves nothing behind, for every row, place and route", func(ctx SpecContext) {
		asks := func(names []string) bool {
			for i := 0; i+1 < len(names); i += 2 {
				name := strings.ToLower(names[i])
				if names[i+1] != "" && (name == "x-amz-server-side-encryption" || name == "x-amz-server-side-encryption-aws-kms-key-id" ||
					strings.HasPrefix(name, "x-amz-server-side-encryption-customer-")) {
					return true
				}
			}
			return false
		}
		defaultAsks := func(stored []byte) bool {
			d := denc.NewDecoder(stored)
			c := sse.DecodeBucketEncryptionConfig(d)
			return stored != nil && (d.Err() != nil || c.Rule != nil && (c.Rule.Apply.SSEAlgorithm != "" || c.Rule.Apply.KMSMasterKeyID != ""))
		}
		var refused, kept int
		for _, rel := range sseReleases {
			for _, a := range followingWrites {
				for _, c := range a.cases() {
					w, id := followingWorld(ctx, rel, c.stored)
					for name, route := range allQueryRoutes() {
						for _, inQuery := range []bool{false, true} {
							hdr, query := c.hdr, ""
							if inQuery {
								hdr, query = nil, queryNames(c.hdr, strings.ToUpper)
							} else if route != op.RouteSigV4Header {
								continue // no route changes what the headers ask for
							}
							rec := a.send(w, route, w.alice, overTLS, id, query, hdr...)
							why := fmt.Sprintf("release %d, %s, %s, %s, in the query %t: %s", rel, a.name, c.name, name, inQuery, rec.Body.String())
							if rec.Code < 300 {
								kept++
								Expect(asks(c.hdr)).To(BeFalse(), why)
								Expect(a.name == copyWrite.name && defaultAsks(c.stored)).To(BeFalse(), why)
								w, id = followingWorld(ctx, rel, c.stored)
								continue
							}
							refused++
							expectFollowed(ctx, w, a, id, rec, answered(rec), why)
						}
					}
				}
			}
		}
		Expect(refused).To(BeNumerically(">", 1000), "the rows were sent")
		Expect(kept).To(BeNumerically(">", 100), "and not all refused")
	})

	It("answers as over TLS over plain HTTP when rgw_crypt_require_ssl is off", func(ctx SpecContext) {
		for _, rel := range sseReleases {
			for _, a := range followingWrites {
				for _, c := range a.cases() {
					w, id := followingWorld(ctx, rel, c.stored)
					w.conf[requireSSLConfName] = "false"
					rec := a.send(w, op.RouteSigV4Header, w.alice, overHTTP, id, "", c.hdr...)
					expectFollowed(ctx, w, a, id, rec, c.want.at(rel, true), fmt.Sprintf("release %d, %s, %s", rel, a.name, c.name))
				}
			}
		}
	})

	It("answers as over TLS a write forwarded from it, only under rgw_trust_forwarded_https", func(ctx SpecContext) {
		for _, rel := range sseReleases {
			for _, a := range followingWrites {
				for _, hdr := range [][]string{{"X-Forwarded-Proto", "https"}, {"Forwarded", "for=1.2.3.4; proto=https"}} {
					why := fmt.Sprintf("release %d, %s, %v", rel, a.name, hdr)
					w, id := followingWorld(ctx, rel, nil)
					sent := append([]string{sseHeaderName, "aws:kms"}, hdr...)
					expectFollowed(ctx, w, a, id, a.send(w, op.RouteSigV4Header, w.alice, overHTTP, id, "", sent...), insecure, why)
					w.conf["rgw_trust_forwarded_https"] = "true"
					expectFollowed(ctx, w, a, id, a.send(w, op.RouteSigV4Header, w.alice, overHTTP, id, "", sent...), badArgument(msgKeyIDMissing), why)
				}
			}
		}
	})

	// v19.2.7 refuses an encrypted source whatever the copy asks for, and v20.2.4
	// opens the source's decryption before the copy's encryption.
	It("refuses a CopyObject from an encrypted source for the source, after the conditions and before the copy's algorithm", func(ctx SpecContext) {
		for _, rel := range sseReleases {
			for tls, origin := range transports {
				for _, mode := range []string{"SSE-KMS", "AES256", "SSE-C-AES256", ""} {
					for name, c := range map[string]struct {
						stored []byte
						hdr    []string
					}{
						"nothing":                          {},
						"AES256":                           {hdr: []string{sseHeaderName, "AES256"}},
						"aws:kms":                          {hdr: []string{sseHeaderName, "aws:kms"}},
						"an algorithm nobody serves":       {hdr: []string{sseHeaderName, "ROT13"}},
						"nothing under a default":          {stored: defaultRule("AES256", "", false)},
						"nothing under a default's key id": {stored: defaultRule("aws:kms", "kid", false)},
					} {
						why := fmt.Sprintf("release %d, tls %t, mode %q: %s", rel, tls, mode, name)
						w, id := followingWorld(ctx, rel, c.stored)
						w.put(ctx, "src", "hello", map[string][]byte{meta.AttrCryptMode: []byte(mode)})
						expectFollowed(ctx, w, copyWrite, id, copyWrite.send(w, op.RouteSigV4Header, w.alice, origin, id, "", c.hdr...), notServed, why)
						unmet := append([]string{"X-Amz-Copy-Source-If-Match", `"nope"`}, c.hdr...)
						Expect(answered(copyWrite.send(w, op.RouteSigV4Header, w.alice, origin, id, "", unmet...)).Code).To(Equal("PreconditionFailed"), why)
					}
				}
			}
		}
	})

	It("leaves no version of a copy into a versioned bucket it refuses", func(ctx SpecContext) {
		for _, rel := range sseReleases {
			w, id := followingWorld(ctx, rel, defaultRule("AES256", "", false))
			w.setBucketInfo(ctx, func(i *meta.BucketInfo) { i.Flags |= meta.BucketVersioned })
			rec := copyWrite.send(w, op.RouteSigV4Header, w.alice, overTLS, id, "")
			expectFollowed(ctx, w, copyWrite, id, rec, badArgument(""), fmt.Sprintf("release %d", rel))
		}
	})

	// radosgw stores each header name its block list does not hold, whether or
	// not a copy reads it.
	It("stores the names a CopyObject ignores as the attrs radosgw stores, under REPLACE", func(ctx SpecContext) {
		ignored := map[string]string{sseBucketKeyHdr: "true", sseContextHeader: "e30=", sseOtherHeader: "v", sseTwentyBytesHdr: "v"}
		for _, rel := range sseReleases {
			w, id := followingWorld(ctx, rel, nil)
			hdr := []string{"X-Amz-Metadata-Directive", "REPLACE"}
			for name, value := range ignored {
				hdr = append(hdr, name, value)
			}
			why := fmt.Sprintf("release %d", rel)
			expectFollowed(ctx, w, copyWrite, id, copyWrite.send(w, op.RouteSigV4Header, w.alice, overTLS, id, "", hdr...), storedInClear, why)
			attrs := w.stat(ctx, "dst").Attrs
			for name, value := range ignored {
				Expect(attrs).To(HaveKeyWithValue(meta.AttrPrefix+strings.ToLower(name), []byte(value+"\x00")), why)
			}
		}
	})

	Describe("to a bucket policy", func() {
		const algorithmKey, keyIDKey = "s3:x-amz-server-side-encryption", "s3:x-amz-server-side-encryption-aws-kms-key-id"
		deny := func(condition string) []byte {
			return []byte(`{"Version":"2012-10-17","Statement":[{"Effect":"Deny","Principal":{"AWS":["arn:aws:iam:::user/alice"]},` +
				`"Action":["s3:PutObject"],"Resource":["arn:aws:s3:::plain/*"],"Condition":` + condition + `}]}`)
		}
		null := func(key string) []byte { return deny(`{"Null":{"` + key + `":"true"}}`) }
		equals := func(key, value string) []byte { return deny(`{"StringEquals":{"` + key + `":"` + value + `"}}`) }

		// RGWCopyObj sets no encryption key, by its names or the default's.
		DescribeTable("shows a CopyObject no setting",
			func(ctx SpecContext, stored []byte, hdr []string, bucketPolicy []byte, want writeAnswer) {
				for _, rel := range sseReleases {
					for _, a := range followingWrites {
						w, id := followingWorld(ctx, rel, stored)
						w.setBucketAttrs(ctx, map[string][]byte{op.AttrIAMPolicy: bucketPolicy})
						rec := a.send(w, op.RouteSigV4Header, w.alice, overTLS, id, "", hdr...)
						expectFollowed(ctx, w, a, id, rec, want, fmt.Sprintf("release %d, %s", rel, a.name))
					}
				}
			},
			Entry("no default under a Null Deny on the algorithm", nil, nil, null(algorithmKey), accessDenied),
			Entry("a default of AES256 under a Null Deny on the algorithm", defaultRule("AES256", "", false), nil, null(algorithmKey), accessDenied),
			Entry("a default of AES256 under a Deny of AES256", defaultRule("AES256", "", false), nil, equals(algorithmKey, "AES256"), badArgument("")),
			Entry("a default of aws:kms with a key id under a Deny of the id", defaultRule("aws:kms", "kid", false), nil, equals(keyIDKey, "kid"), badArgument(msgRetrieve+"kid")),
			Entry("a default of a key id without an algorithm under a Null Deny on the algorithm",
				defaultRule("", "kid", false), nil, null(algorithmKey), accessDenied),
			Entry("a default of a key id without an algorithm under a Null Deny on the id",
				defaultRule("", "kid", false), nil, null(keyIDKey), accessDenied),
			Entry("a default refused for its own names under a Null Deny on the algorithm",
				defaultRule("AES256", "", true), nil, null(algorithmKey), accessDenied),
			Entry("a default that does not decode", []byte{1}, nil, null(algorithmKey), accessDenied),
			Entry("a request's AES256 under a Null Deny on the algorithm", nil, []string{sseHeaderName, "AES256"}, null(algorithmKey), accessDenied),
			Entry("a request's AES256 under a Deny of AES256", nil, []string{sseHeaderName, "AES256"}, equals(algorithmKey, "AES256"), badArgument("")),
			Entry("a request's algorithm over the default's", defaultRule("aws:kms", "kid", false), []string{sseHeaderName, "AES256"},
				equals(algorithmKey, "aws:kms"), badArgument("")),
		)

		It("shows a query's algorithm to a CopyObject on no route", func(ctx SpecContext) {
			for _, rel := range sseReleases {
				for name, route := range allQueryRoutes() {
					for _, a := range followingWrites {
						w, id := followingWorld(ctx, rel, nil)
						w.setBucketAttrs(ctx, map[string][]byte{op.AttrIAMPolicy: null(algorithmKey)})
						rec := a.send(w, route, w.alice, overTLS, id, "x-amz-server-side-encryption=AES256")
						expectFollowed(ctx, w, a, id, rec, accessDenied, fmt.Sprintf("release %d, %s, %s", rel, a.name, name))
					}
				}
			}
		})
	})

	// v20.2.4 prepares a copy's encryption where it writes the destination
	// (RGWCopyObjDPF::set_writer), past the size, the quota and the source's
	// conditions; a PutObject meets a default's own refusal once authorized.
	It("refuses a CopyObject in radosgw's order: the default's names first, its algorithm after the size, the quota and the conditions", func(ctx SpecContext) {
		for _, rel := range sseReleases {
			unmet := []string{"X-Amz-Copy-Source-If-Match", `"nope"`}
			for name, c := range map[string]struct {
				stored []byte
				hdr    []string
				early  *writeAnswer
			}{
				"AES256":           {hdr: []string{sseHeaderName, "AES256"}},
				"a default":        {stored: defaultRule("AES256", "", false)},
				"a key id":         {hdr: []string{sseKMSKeyHeader, "k"}, early: new(incomplete(sseKMSKeyHeader).answer)},
				"a refused rule":   {stored: defaultRule("AES256", "", true), early: new(mismatch("AES256").answer)},
				"undecoded":        {stored: []byte{1}, early: new(badArgument(msgUndecodable))},
				"both":             {stored: []byte{1}, hdr: []string{sseKMSKeyHeader, "k"}, early: new(badArgument(msgUndecodable))},
				"names mismatched": {hdr: []string{sseHeaderName, "AES256", sseKMSKeyHeader, "k"}, early: new(mismatch("AES256").answer)},
			} {
				for code, prepare := range map[string]func(w *writeWorld) []string{
					"PreconditionFailed": func(*writeWorld) []string { return unmet },
					"EntityTooLarge":     func(w *writeWorld) []string { w.conf["rgw_max_put_size"] = "0"; return nil },
					"QuotaExceeded": func(w *writeWorld) []string {
						w.setBucketInfo(ctx, func(i *meta.BucketInfo) { i.Quota = meta.Quota{MaxSize: -1, MaxObjects: 0, Enabled: true} })
						return nil
					},
				} {
					w, id := followingWorld(ctx, rel, c.stored)
					hdr := append(prepare(w), c.hdr...)
					got := answered(copyWrite.send(w, op.RouteSigV4Header, w.alice, overTLS, id, "", hdr...))
					if c.early != nil {
						Expect(got).To(Equal(*c.early), "release %d, %s, %s", rel, name, code)
						continue
					}
					Expect(got.Code).To(Equal(code), "release %d, %s", rel, name)
				}
			}
		}
	})
})
