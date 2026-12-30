//go:build integration

package s3_test

import (
	"context"
	"fmt"
	"maps"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"sync/atomic"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jhoblitt/rgw-go/internal/acl"
	"github.com/jhoblitt/rgw-go/internal/denc"
	"github.com/jhoblitt/rgw-go/internal/meta"
	"github.com/jhoblitt/rgw-go/internal/op"
	"github.com/jhoblitt/rgw-go/internal/sse"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephlink"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephtest"
)

// followingWrite is a write whose encryption radosgw takes from elsewhere
// than a PutObject's, and that rgw-go answers as a PutObject where radosgw
// would store in the clear what was asked to be encrypted: a CopyObject of
// src to dst, and part 1 of upload id of k, uploaded or copied from src or a
// range of it.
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
	partWrites = []followingWrite{
		{
			"UploadPart", partCases,
			func(w *writeWorld, route op.AuthRoute, who *op.UserRecord, origin, id, query string, hdr ...string) *httptest.ResponseRecorder {
				return w.sendAllOn(route, who, http.MethodPut, origin+withQuery("/plain/k?uploadId="+id+"&partNumber=1", query), "x", hdr...)
			},
		},
		{
			"UploadPartCopy", partCases,
			func(w *writeWorld, route op.AuthRoute, who *op.UserRecord, origin, id, query string, hdr ...string) *httptest.ResponseRecorder {
				return w.sendAllOn(route, who, http.MethodPut, origin+withQuery("/plain/k?uploadId="+id+"&partNumber=1", query), "",
					append([]string{"Content-Length", "0", "X-Amz-Copy-Source", "/plain/src"}, hdr...)...)
			},
		},
		{
			"UploadPartCopy of a range", partCases,
			func(w *writeWorld, route op.AuthRoute, who *op.UserRecord, origin, id, query string, hdr ...string) *httptest.ResponseRecorder {
				return w.sendAllOn(route, who, http.MethodPut, origin+withQuery("/plain/k?uploadId="+id+"&partNumber=1", query), "",
					append([]string{"Content-Length", "0", "X-Amz-Copy-Source", "/plain/src", "X-Amz-Copy-Source-Range", "bytes=1-3"}, hdr...)...)
			},
		},
	}
	followingWrites = append([]followingWrite{copyWrite}, partWrites...)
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

// followed is a cryptRow whose serve is also given the id of an upload of k
// without encryption, as followingWorld's.
func followed(ctx context.Context, stored []byte, serve func(w *writeWorld, id string) *httptest.ResponseRecorder) cryptRow {
	return cryptRow{stored, func(w *writeWorld) *httptest.ResponseRecorder {
		if ups := w.uploads(ctx); len(ups) > 0 {
			return serve(w, ups[0].ID)
		}
		owner := meta.UserOwner(w.alice.Info.UserID)
		up, err := w.store.CreateUpload(ctx, w.bucket(ctx), meta.ObjKey{Name: "k"}, op.UploadParams{
			Owner: owner, OwnerName: "Alice", Placement: meta.PlacementRule{Name: "default-placement"},
			Attrs: map[string][]byte{meta.AttrACL: encodeACL(acl.DefaultPolicy(owner, "Alice"))},
		})
		Expect(err).NotTo(HaveOccurred())
		return serve(w, up.ID)
	}}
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

// partCases are the rows of a part of an upload without a crypt mode:
// PutObject's, with three differences. A part takes no encryption from the
// bucket's default, so of the defaults only those get_encryption_defaults
// itself refuses refuse it; a name that asks for nothing leaves it so; and an
// empty algorithm or SSE-C name is refused once the upload is read, and so
// once the requester is authorized and the default has not refused it.
func partCases() []cryptCase {
	cs := defaultCases()
	for i := range cs {
		if cs[i].want.check != checkedNowhere {
			cs[i].want = always(storedInClear)
		}
	}
	for _, c := range append(requestCases(), contextCases()...) {
		switch {
		case c.stored != nil && len(c.hdr) == 2 && c.hdr[0] == sseOtherHeader:
			c.want = always(storedInClear)
		case c.want == always(badArgument(msgAlgorithm)), c.want == always(badArgument(msgEmptySSEC)):
			c.early = false
			if c.late != nil {
				c.want = always(*c.late)
			}
		}
		cs = append(cs, c)
	}
	return cs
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

// A CopyObject, an UploadPart and an UploadPartCopy answer as a PutObject on
// the same release where radosgw would store in the clear what was asked to be
// encrypted (docs/differences.md).
var _ = Describe("the encryption a CopyObject or a part asks for", cephtest.CheckCluster, func() {
	for _, a := range followingWrites {
		for _, c := range a.cases() {
			It(fmt.Sprintf("answers a %s asking by its headers over each transport, per release: %s", a.name, c.name), func(ctx SpecContext) {
				rel := cephlink.Release()
				var rows []cryptRow
				for tls, origin := range transports {
					rows = append(rows, followed(ctx, c.stored, func(w *writeWorld, id string) *httptest.ResponseRecorder {
						rec := a.send(w, op.RouteSigV4Header, w.alice, origin, id, "", c.hdr...)
						expectFollowed(ctx, w, a, id, rec, c.want.at(rel, tls), fmt.Sprintf("release %d, tls %t", rel, tls))
						return rec
					}))
				}
				serveCryptRows(ctx, 1, rows)
			})

			It(fmt.Sprintf("tells a requester the bucket refuses only what the request shows, for a %s: %s", a.name, c.name), func(ctx SpecContext) {
				rel := cephlink.Release()
				var rows []cryptRow
				for tls, origin := range transports {
					want := accessDenied
					if c.early {
						want = c.want.at(rel, tls)
					}
					rows = append(rows, followed(ctx, c.stored, func(w *writeWorld, id string) *httptest.ResponseRecorder {
						rec := a.send(w, op.RouteSigV4Header, w.bob, origin, id, "", c.hdr...)
						expectFollowed(ctx, w, a, id, rec, want, fmt.Sprintf("release %d, tls %t", rel, tls))
						return rec
					}))
				}
				serveCryptRows(ctx, 1, rows)
			})
		}
	}

	Describe("named in the query", func() {
		It("is a CopyObject's when it asks, on every route, and otherwise ignored", func(ctx SpecContext) {
			rel := cephlink.Release()
			var rows []cryptRow
			for name, route := range allQueryRoutes() {
				for _, c := range copyQueryCases() {
					for tls, origin := range transports {
						why := fmt.Sprintf("release %d, %s, tls %t: %s", rel, name, tls, c.name)
						refused := accessDenied
						if c.want == always(notServed) {
							refused = notServed
						}
						rows = append(rows, followed(ctx, nil, func(w *writeWorld, id string) *httptest.ResponseRecorder {
							expectFollowed(ctx, w, copyWrite, id, copyWrite.send(w, route, w.bob, origin, id, c.query, c.hdr...), refused, why)
							rec := copyWrite.send(w, route, w.alice, origin, id, c.query, c.hdr...)
							expectFollowed(ctx, w, copyWrite, id, rec, c.want.at(rel, tls), why)
							return rec
						}))
					}
				}
			}
			serveCryptRows(ctx, cryptWorlds, rows)
		})

		for _, a := range partWrites {
			for _, name := range slices.Sorted(maps.Keys(signedQueryRoutes)) {
				It("is a part's as its headers', in any case, on the routes that take a query's encryption: "+a.name+", "+name, func(ctx SpecContext) {
					rel := cephlink.Release()
					var rows []cryptRow
					for _, c := range partCases() {
						if len(c.hdr) == 0 || c.hdr[0] == sseCopyKeyHeader {
							continue
						}
						rows = append(rows, followed(ctx, c.stored, func(w *writeWorld, id string) *httptest.ResponseRecorder {
							var rec *httptest.ResponseRecorder
							for spelling, spell := range querySpellings {
								rec = a.send(w, signedQueryRoutes[name], w.alice, overTLS, id, queryNames(c.hdr, spell))
								expectFollowed(ctx, w, a, id, rec, c.want.at(rel, true), fmt.Sprintf("release %d, %s, %s, %s: %s", rel, a.name, name, spelling, c.name))
							}
							return rec
						}))
					}
					serveCryptRows(ctx, cryptWorlds, rows)
				})
			}
		}

		It("only refuses a part on the routes whose signature leaves the query's encryption out", func(ctx SpecContext) {
			rel := cephlink.Release()
			var rows []cryptRow
			for name, route := range unsignedQueryRoutes {
				for _, a := range partWrites {
					for _, c := range []struct {
						name, query string
						hdr         []string
						want        writeAnswer
						early       bool
					}{
						{name: "AES256", query: "x-amz-server-side-encryption=AES256", want: badArgument("")},
						{name: "a key id alone", query: "x-amz-server-side-encryption-aws-kms-key-id=k", want: incomplete(sseKMSKeyHeader).answer, early: true},
						{name: "the SSE-C algorithm", query: "x-amz-server-side-encryption-customer-algorithm=AES256", want: notServed, early: true},
						{name: "a header's AES256 beside an empty query one", query: "x-amz-server-side-encryption=", hdr: []string{sseHeaderName, "AES256"}, want: badArgument("")},
						{name: "a header's aws:kms, which takes no key id from the query", query: "x-amz-server-side-encryption-aws-kms-key-id=k", hdr: []string{sseHeaderName, "aws:kms"}, want: badArgument(msgKeyIDMissing)},
						{name: "a header's aws:kms, which takes no context from the query", query: "x-amz-server-side-encryption-context=" + url.QueryEscape("%%%"), hdr: []string{sseHeaderName, "aws:kms", sseKMSKeyHeader, "k"}, want: badArgument(msgRetrieve + "k")},
					} {
						why := fmt.Sprintf("release %d, %s, %s: %s", rel, a.name, name, c.name)
						refused := accessDenied
						if c.early {
							refused = c.want
						}
						rows = append(rows, followed(ctx, nil, func(w *writeWorld, id string) *httptest.ResponseRecorder {
							expectFollowed(ctx, w, a, id, a.send(w, route, w.alice, overTLS, id, c.query, c.hdr...), c.want, why)
							rec := a.send(w, route, w.bob, overTLS, id, c.query, c.hdr...)
							expectFollowed(ctx, w, a, id, rec, refused, why)
							return rec
						}))
					}
				}
			}
			serveCryptRows(ctx, cryptWorlds, rows)
		})

		It("wins over the header on the routes that sign it and loses to it on the others", func(ctx SpecContext) {
			rel := cephlink.Release()
			w, id := followingWorld(ctx, rel, nil) // for all, since each is refused and leaves nothing
			for _, a := range followingWrites {
				for name, route := range allQueryRoutes() {
					want := badArgument("")
					if _, unsigned := unsignedQueryRoutes[name]; unsigned {
						want = badArgument(msgKeyIDMissing)
					}
					rec := a.send(w, route, w.alice, overTLS, id, "x-amz-server-side-encryption=AES256", sseHeaderName, "aws:kms")
					expectFollowed(ctx, w, a, id, rec, want, fmt.Sprintf("release %d, %s, %s", rel, a.name, name))
				}
			}
		})
	})

	// The rows say what each write answers. This one says what none may do,
	// from the names alone, over TLS, where less is refused. A part does not
	// take its bucket's default, so only its own names ask.
	for _, a := range followingWrites {
		DescribeTable("is never stored in the clear, and a refusal leaves nothing behind, for a "+a.name+"'s every row and place", func(ctx SpecContext, route op.AuthRoute) {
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
			var refused, kept atomic.Int64
			rel := cephlink.Release()
			var rows []cryptRow
			for _, c := range a.cases() {
				for _, inQuery := range []bool{false, true} {
					hdr, query := c.hdr, ""
					if inQuery {
						hdr, query = nil, queryNames(c.hdr, strings.ToUpper)
					} else if route != op.RouteSigV4Header {
						continue // no route changes what the headers ask for
					}
					rows = append(rows, followed(ctx, c.stored, func(w *writeWorld, id string) *httptest.ResponseRecorder {
						rec := a.send(w, route, w.alice, overTLS, id, query, hdr...)
						why := fmt.Sprintf("release %d, %s, %s, route %d, in the query %t: %s", rel, a.name, c.name, route, inQuery, rec.Body.String())
						if rec.Code < 300 {
							kept.Add(1)
							Expect(asks(c.hdr)).To(BeFalse(), why)
							Expect(a.name == copyWrite.name && defaultAsks(c.stored)).To(BeFalse(), why)
							return rec
						}
						refused.Add(1)
						expectFollowed(ctx, w, a, id, rec, answered(rec), why)
						return rec
					}))
				}
			}
			serveCryptRows(ctx, cryptWorlds, rows)
			Expect(refused.Load()).To(BeNumerically(">", 40), "the rows were sent")
			Expect(kept.Load()).To(BeNumerically(">", 4), "and not all refused")
		}, everyRoute())
	}

	for _, a := range followingWrites {
		It("answers as over TLS over plain HTTP when rgw_crypt_require_ssl is off: "+a.name, func(ctx SpecContext) {
			rel := cephlink.Release()
			var rows []cryptRow
			for _, c := range a.cases() {
				rows = append(rows, followed(ctx, c.stored, func(w *writeWorld, id string) *httptest.ResponseRecorder {
					w.conf[requireSSLConfName] = "false"
					rec := a.send(w, op.RouteSigV4Header, w.alice, overHTTP, id, "", c.hdr...)
					expectFollowed(ctx, w, a, id, rec, c.want.at(rel, true), fmt.Sprintf("release %d, %s, %s", rel, a.name, c.name))
					return rec
				}))
			}
			serveCryptRows(ctx, cryptWorlds, rows)
		})
	}

	It("answers as over TLS a write forwarded from it, only under rgw_trust_forwarded_https", func(ctx SpecContext) {
		rel := cephlink.Release()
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
	})

	// v19.2.7 refuses an encrypted source whatever the copy asks for, and v20.2.4
	// opens the source's decryption before the copy's encryption.
	It("refuses a CopyObject from an encrypted source for the source, after the conditions and before the copy's algorithm", func(ctx SpecContext) {
		rel := cephlink.Release()
		var rows []cryptRow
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
					rows = append(rows, followed(ctx, c.stored, func(w *writeWorld, id string) *httptest.ResponseRecorder {
						w.put(ctx, "src", "hello", nil)
						setXattrs(w.store, w.bucket(ctx), meta.ObjKey{Name: "src"}, map[string][]byte{meta.AttrCryptMode: []byte(mode)})
						expectFollowed(ctx, w, copyWrite, id, copyWrite.send(w, op.RouteSigV4Header, w.alice, origin, id, "", c.hdr...), notServed, why)
						unmet := append([]string{"X-Amz-Copy-Source-If-Match", `"nope"`}, c.hdr...)
						rec := copyWrite.send(w, op.RouteSigV4Header, w.alice, origin, id, "", unmet...)
						Expect(answered(rec).Code).To(Equal("PreconditionFailed"), why)
						return rec
					}))
				}
			}
		}
		serveCryptRows(ctx, cryptWorlds, rows)
	})

	It("leaves no version of a copy into a versioned bucket it refuses", func(ctx SpecContext) {
		rel := cephlink.Release()
		w, id := followingWorld(ctx, rel, defaultRule("AES256", "", false))
		w.setBucketInfo(ctx, func(i *meta.BucketInfo) { i.Flags |= meta.BucketVersioned })
		rec := copyWrite.send(w, op.RouteSigV4Header, w.alice, overTLS, id, "")
		expectFollowed(ctx, w, copyWrite, id, rec, badArgument(""), fmt.Sprintf("release %d", rel))
	})

	// radosgw stores each header name its block list does not hold, whether or
	// not a copy reads it.
	It("stores the names a CopyObject ignores as the attrs radosgw stores, under REPLACE", func(ctx SpecContext) {
		ignored := map[string]string{sseBucketKeyHdr: "true", sseContextHeader: "e30=", sseOtherHeader: "v", sseTwentyBytesHdr: "v"}
		rel := cephlink.Release()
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
	})

	Describe("to a bucket policy", func() {
		const algorithmKey, keyIDKey = "s3:x-amz-server-side-encryption", "s3:x-amz-server-side-encryption-aws-kms-key-id"
		statement := func(effect, who, condition string) string {
			return `{"Effect":"` + effect + `","Principal":{"AWS":["arn:aws:iam:::user/` + who + `"]},` +
				`"Action":["s3:PutObject"],"Resource":["arn:aws:s3:::plain/*"],"Condition":` + condition + `}`
		}
		document := func(statements ...string) []byte {
			return []byte(`{"Version":"2012-10-17","Statement":[` + strings.Join(statements, ",") + `]}`)
		}
		condition := func(operator, key, value string) string {
			return `{"` + operator + `":{"` + key + `":"` + value + `"}}`
		}
		deny := func(operator, key, value string) []byte {
			return document(statement("Deny", "alice", condition(operator, key, value)))
		}
		null := func(key string) []byte { return deny("Null", key, "true") }
		aes := func() []byte { return defaultRule("AES256", "", false) }
		kms := func() []byte { return defaultRule("aws:kms", "kid", false) }

		// A part of an upload begun without encryption is stored in the clear
		// whatever its bucket's default is by then, so a policy that lets one
		// through is one that takes an unencrypted write. radosgw's get_params
		// fills a part's keys from the default all the same, and so stores the
		// part under a policy that requires encryption. RGWCopyObj sets no
		// encryption key at all, and rgw-go those of the copy's headers.
		DescribeTable("shows a part or a CopyObject the settings its request sends and not its bucket's default",
			func(ctx SpecContext, stored []byte, hdr []string, bucketPolicy []byte, part, copied writeAnswer) {
				rel := cephlink.Release()
				for _, a := range followingWrites {
					want := part
					if a.name == copyWrite.name {
						want = copied
					}
					w, id := followingWorld(ctx, rel, stored)
					if bucketPolicy != nil {
						w.setBucketAttrs(ctx, map[string][]byte{op.AttrIAMPolicy: bucketPolicy})
					}
					rec := a.send(w, op.RouteSigV4Header, w.alice, overTLS, id, "", hdr...)
					expectFollowed(ctx, w, a, id, rec, want, fmt.Sprintf("release %d, %s", rel, a.name))
				}
			},
			Entry("a default of AES256 and no policy", aes(), nil, nil, storedInClear, badArgument("")),
			Entry("a default of AES256 under a Null Deny on the algorithm", aes(), nil, null(algorithmKey), accessDenied, accessDenied),
			Entry("a default of AES256 under a Deny of anything but AES256", aes(), nil, deny("StringNotEquals", algorithmKey, "AES256"), accessDenied, accessDenied),
			Entry("a default of aws:kms under a Deny of anything but aws:kms", kms(), nil, deny("StringNotEquals", algorithmKey, "aws:kms"), accessDenied, accessDenied),
			Entry("a default of aws:kms with a key id under a Deny of any other id", kms(), nil, deny("StringNotEquals", keyIDKey, "kid"), accessDenied, accessDenied),
			Entry("a default of a key id without an algorithm under a Null Deny on the id", defaultRule("", "kid", false), nil, null(keyIDKey), accessDenied, accessDenied),
			Entry("a default of a key id without an algorithm under a Null Deny on the algorithm", defaultRule("", "kid", false), nil, null(algorithmKey), accessDenied, accessDenied),
			Entry("a default refused for its own names under a Null Deny on the algorithm", defaultRule("AES256", "", true), nil, null(algorithmKey), accessDenied, accessDenied),
			Entry("a default that does not decode under a Null Deny on the algorithm", []byte{1}, nil, null(algorithmKey), accessDenied, accessDenied),
			Entry("no default under a Null Deny on the algorithm", nil, nil, null(algorithmKey), accessDenied, accessDenied),
			// These refuse an encryption, and the part has none.
			Entry("a default of AES256 under a Deny of AES256", aes(), nil, deny("StringEquals", algorithmKey, "AES256"), storedInClear, badArgument("")),
			Entry("a default of aws:kms with a key id under a Deny of the id", kms(), nil, deny("StringEquals", keyIDKey, "kid"), storedInClear, badArgument(msgRetrieve+"kid")),
			Entry("a request's AES256 under a Null Deny on the algorithm", nil, []string{sseHeaderName, "AES256"}, null(algorithmKey), badArgument(""), badArgument("")),
			Entry("a request's aws:kms under a Null Deny on the algorithm", nil, []string{sseHeaderName, "aws:kms"}, null(algorithmKey), badArgument(msgKeyIDMissing), badArgument(msgKeyIDMissing)),
			Entry("a request's AES256 under a Deny of AES256", nil, []string{sseHeaderName, "AES256"}, deny("StringEquals", algorithmKey, "AES256"), accessDenied, accessDenied),
			Entry("a request's algorithm over the default's", kms(), []string{sseHeaderName, "AES256"}, deny("StringEquals", algorithmKey, "aws:kms"), badArgument(""), badArgument("")),
			Entry("a request's name that asks for nothing under a Null Deny on the algorithm", aes(), []string{sseOtherHeader, "v"}, null(algorithmKey), accessDenied, accessDenied),
		)

		// Squid's Null holds for an absent key whatever its value says.
		It("leaves a Deny of any algorithm to what Null makes of an absent key, whatever the default", func(ctx SpecContext) {
			rel := cephlink.Release()
			for _, a := range followingWrites {
				want := storedInClear
				switch {
				case rel < denc.Tentacle:
					want = accessDenied
				case a.name == copyWrite.name:
					want = badArgument("")
				}
				w, id := followingWorld(ctx, rel, aes())
				w.setBucketAttrs(ctx, map[string][]byte{op.AttrIAMPolicy: deny("Null", algorithmKey, "false")})
				rec := a.send(w, op.RouteSigV4Header, w.alice, overTLS, id, "")
				expectFollowed(ctx, w, a, id, rec, want, fmt.Sprintf("release %d, %s", rel, a.name))
			}
		})

		DescribeTable("grants a part or a CopyObject nothing by the bucket's default",
			func(ctx SpecContext, cond string, part, copied writeAnswer) {
				rel := cephlink.Release()
				for _, a := range followingWrites {
					want := part
					if a.name == copyWrite.name {
						want = copied
					}
					w, id := followingWorld(ctx, rel, aes())
					read := strings.Replace(statement("Allow", "bob", "{}"), "s3:PutObject", "s3:GetObject", 1)
					w.setBucketAttrs(ctx, map[string][]byte{op.AttrIAMPolicy: document(read, statement("Allow", "bob", cond))})
					rec := a.send(w, op.RouteSigV4Header, w.bob, overTLS, id, "")
					expectFollowed(ctx, w, a, id, rec, want, fmt.Sprintf("release %d, %s", rel, a.name))
				}
			},
			Entry("where an Allow asks for the default's algorithm", condition("StringEquals", algorithmKey, "AES256"), accessDenied, accessDenied),
			Entry("where an Allow asks for no algorithm, which takes an unencrypted write", condition("Null", algorithmKey, "true"), storedInClear, badArgument("")),
		)

		// Every mode is refused whatever the policy says; one that requires
		// encryption, and a request that names none, is refused first.
		It("refuses a part of an encrypted upload that names nothing before the upload's mode does, whatever the default", func(ctx SpecContext) {
			rel := cephlink.Release()
			for _, a := range partWrites {
				for mode, own := range map[string]string{
					"SSE-KMS": msgRetrieve + "kid", "AES256": "Failed to retrieve the actual key",
					"SSE-C-AES256": "Requests specifying Server Side Encryption with Customer provided keys must provide a valid encryption algorithm.",
				} {
					w := newWriteWorld(ctx, rel)
					id := w.beganEncrypted(ctx, mode)
					w.setBucketAttrs(ctx, map[string][]byte{op.AttrBucketEncryption: aes()})
					why := fmt.Sprintf("release %d, %s, %s", rel, a.name, mode)
					expectFollowed(ctx, w, a, id, a.send(w, op.RouteSigV4Header, w.alice, overTLS, id, ""), badArgument(own), why)
					w.setBucketAttrs(ctx, map[string][]byte{op.AttrIAMPolicy: null(algorithmKey)})
					expectFollowed(ctx, w, a, id, a.send(w, op.RouteSigV4Header, w.alice, overTLS, id, ""), accessDenied, why)
				}
			}
		})

		It("shows a query's algorithm to a part on the routes that sign it alone, and to a CopyObject on none", func(ctx SpecContext) {
			rel := cephlink.Release()
			w, id := followingWorld(ctx, rel, nil) // for all, since each is refused and leaves nothing
			w.setBucketAttrs(ctx, map[string][]byte{op.AttrIAMPolicy: null(algorithmKey)})
			for name, route := range allQueryRoutes() {
				for _, a := range followingWrites {
					want := accessDenied
					if _, signed := signedQueryRoutes[name]; signed && a.name != copyWrite.name {
						want = badArgument("")
					}
					rec := a.send(w, route, w.alice, overTLS, id, "x-amz-server-side-encryption=AES256")
					expectFollowed(ctx, w, a, id, rec, want, fmt.Sprintf("release %d, %s, %s", rel, a.name, name))
				}
			}
		})
	})

	// A part takes its encryption from its upload, so a name of its own never
	// changes what an upload with a crypt mode answers it.
	It("leaves a part that names an algorithm to the mode of the upload it goes into", func(ctx SpecContext) {
		rel := cephlink.Release()
		for _, a := range partWrites {
			for mode, msg := range map[string]string{
				"SSE-KMS": msgRetrieve + "kid", "AES256": "Failed to retrieve the actual key",
				"SSE-C-AES256": "Requests specifying Server Side Encryption with Customer provided keys must provide a valid encryption algorithm.",
			} {
				w := newWriteWorld(ctx, rel)
				id := w.beganEncrypted(ctx, mode)
				for _, hdr := range [][]string{
					nil, {sseHeaderName, "AES256"}, {sseHeaderName, "aws:kms", sseKMSKeyHeader, "k"}, {sseHeaderName, "ROT13"}, {sseHeaderName, "aws:kms", sseContextHeader, "%%%"},
				} {
					rec := a.send(w, op.RouteSigV4Header, w.alice, overTLS, id, "", hdr...)
					expectFollowed(ctx, w, a, id, rec, badArgument(msg), fmt.Sprintf("release %d, %s, %s, %v", rel, a.name, mode, hdr))
				}
			}
		}
	})

	// v20.2.6 takes a part and a completion that name AES256 past the Null Deny,
	// into an upload that names nothing in a bucket without a default, and leaves
	// an unencrypted object (docs/ceph-upstream-bugs.md, "radosgw passes an
	// unencrypted part through a policy that requires encryption").
	It("lets no part and no completion name an encryption its upload was created without, under a policy that requires one or none", func(ctx SpecContext) {
		requiring := []byte(`{"Version":"2012-10-17","Statement":[{"Effect":"Deny","Principal":{"AWS":["arn:aws:iam:::user/alice"]},` +
			`"Action":["s3:PutObject"],"Resource":["arn:aws:s3:::plain/*"],"Condition":{"Null":{"s3:x-amz-server-side-encryption":"true"}}}]}`)
		rel := cephlink.Release()
		for tls, origin := range transports {
			for _, policy := range [][]byte{nil, requiring} {
				w := newWriteWorld(ctx, rel)
				id := plainUploadWithPart(w)
				before := w.parts(ctx, "k", id)
				if policy != nil {
					w.setBucketAttrs(ctx, map[string][]byte{op.AttrIAMPolicy: policy})
				}
				for _, c := range []struct {
					hdr  []string
					part wanted
				}{
					{[]string{sseHeaderName, "AES256"}, unservedAES256},
					{[]string{sseHeaderName, "aws:kms"}, unservedNoKeyID},
					{[]string{sseHeaderName, "aws:kms", sseKMSKeyHeader, "k"}, unservedKey("k")},
				} {
					why := fmt.Sprintf("release %d, tls %t, policy %t, %v", rel, tls, policy != nil, c.hdr)
					complete := func(hdr ...string) writeAnswer {
						return answered(w.sendAllOn(op.RouteSigV4Header, w.alice, http.MethodPost, origin+"/plain/k?uploadId="+id, completion(md5Hex("x")), hdr...))
					}
					for _, a := range partWrites {
						Expect(answered(a.send(w, op.RouteSigV4Header, w.alice, origin, id, "", c.hdr...))).To(Equal(c.part.at(rel, tls)), "%s: %s", a.name, why)
						if policy != nil {
							Expect(answered(a.send(w, op.RouteSigV4Header, w.alice, origin, id, ""))).To(Equal(accessDenied), "%s that names nothing: %s", a.name, why)
						}
					}
					Expect(complete(c.hdr...)).To(Equal(notServed), "the completion: %s", why)
					if policy != nil {
						Expect(complete()).To(Equal(accessDenied), "a completion that names nothing: %s", why)
					}
					Expect(w.parts(ctx, "k", id)).To(Equal(before), why)
					expectNotCompleted(ctx, w, id, rel)
				}
			}
		}
	})

	It("answers a part of an upload that does not exist NoSuchUpload, whatever algorithm it names", func(ctx SpecContext) {
		rel := cephlink.Release()
		for _, a := range partWrites {
			w, _ := followingWorld(ctx, rel, nil)
			rec := a.send(w, op.RouteSigV4Header, w.alice, overTLS, "2~nope", "", sseHeaderName, "AES256")
			Expect(answered(rec).Code).To(Equal("NoSuchUpload"), "release %d, %s", rel, a.name)
		}
	})

	// An unranged copy of no byte decides nothing of its source, so the part's
	// own name is all that refuses it.
	It("refuses an UploadPartCopy of an empty source that names an algorithm, and stores one that names nothing", func(ctx SpecContext) {
		copied := partWrites[1]
		rel := cephlink.Release()
		why := fmt.Sprintf("release %d", rel)
		w, id := followingWorld(ctx, rel, nil)
		w.put(ctx, "src", "", nil)
		expectFollowed(ctx, w, copied, id, copied.send(w, op.RouteSigV4Header, w.alice, overTLS, id, "", sseHeaderName, "AES256"), badArgument(""), why)
		expectFollowed(ctx, w, copied, id, copied.send(w, op.RouteSigV4Header, w.alice, overTLS, id, ""), storedInClear, why)
	})

	It("keeps an upload's other parts when it refuses one that names an algorithm", func(ctx SpecContext) {
		rel := cephlink.Release()
		for _, a := range partWrites {
			w, id := followingWorld(ctx, rel, nil)
			Expect(a.send(w, op.RouteSigV4Header, w.alice, overTLS, id, "").Code).To(Equal(200), "release %d, %s", rel, a.name)
			before := w.parts(ctx, "k", id)
			Expect(before).To(HaveLen(1))
			Expect(answered(a.send(w, op.RouteSigV4Header, w.alice, overTLS, id, "", sseHeaderName, "AES256"))).To(Equal(badArgument("")))
			Expect(w.parts(ctx, "k", id)).To(Equal(before), "release %d, %s", rel, a.name)
		}
	})

	// v20.2.4 prepares a copy's encryption where it writes the destination
	// (RGWCopyObjDPF::set_writer), past the size, the quota and the source's
	// conditions; a PutObject meets a default's own refusal once authorized.
	It("refuses a CopyObject in radosgw's order: the default's names first, its algorithm after the size, the quota and the conditions", func(ctx SpecContext) {
		rel := cephlink.Release()
		unmet := []string{"X-Amz-Copy-Source-If-Match", `"nope"`}
		var rows []cryptRow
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
				rows = append(rows, followed(ctx, c.stored, func(w *writeWorld, id string) *httptest.ResponseRecorder {
					quota := w.bucket(ctx).Info.Quota
					defer w.setBucketInfo(ctx, func(i *meta.BucketInfo) { i.Quota = quota })
					rec := copyWrite.send(w, op.RouteSigV4Header, w.alice, overTLS, id, "", append(prepare(w), c.hdr...)...)
					if got := answered(rec); c.early != nil {
						Expect(got).To(Equal(*c.early), "release %d, %s, %s", rel, name, code)
					} else {
						Expect(got.Code).To(Equal(code), "release %d, %s", rel, name)
					}
					return rec
				}))
			}
		}
		serveCryptRows(ctx, cryptWorlds, rows)
	})
})
