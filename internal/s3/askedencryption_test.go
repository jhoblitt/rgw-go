//go:build integration

package s3_test

import (
	"bytes"
	"context"
	"encoding/base64"
	"fmt"
	"maps"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"sync"
	"sync/atomic"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jhoblitt/rgw-go/internal/acl"
	"github.com/jhoblitt/rgw-go/internal/denc"
	"github.com/jhoblitt/rgw-go/internal/driver"
	"github.com/jhoblitt/rgw-go/internal/meta"
	"github.com/jhoblitt/rgw-go/internal/op"
	"github.com/jhoblitt/rgw-go/internal/radosclient"
	"github.com/jhoblitt/rgw-go/internal/sse"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephlink"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephtest"
)

const (
	sseOtherHeader     = "X-Amz-Server-Side-Encryption-Other"
	sseCustomerFooHdr  = "X-Amz-Server-Side-Encryption-Customer-Foo"
	sseCustomerHdr     = "X-Amz-Server-Side-Encryption-Customer"
	overHTTP           = "http://s3.example.com"
	requireSSLConfName = "rgw_crypt_require_ssl"
)

func (a writeAnswer) String() string { return fmt.Sprintf("%d %s %q", a.Status, a.Code, a.Message) }

var (
	storedInClear = writeAnswer{Status: 200}
	accessDenied  = writeAnswer{Status: 403, Code: "AccessDenied"}
	notServed     = writeAnswer{Status: 501, Code: "NotImplemented"}
	insecure      = writeAnswer{Status: 400, Code: "InvalidRequest"}
)

func badContext(msg string) writeAnswer { return writeAnswer{400, "InvalidRequest", msg} }

// transportCheck is where rgw_crypt_require_ssl refuses a kind of encryption
// over plain HTTP: v19.2.7 checks every algorithm, v20.2.4 aws:kms alone, and
// neither a refusal of names.
type transportCheck int

const (
	checkedNowhere transportCheck = iota
	checkedOnSquid
	checkedOnBoth
)

// wanted is a write's answer over TLS, and where the transport check answers
// in its place over plain HTTP.
type wanted struct {
	answer writeAnswer
	check  transportCheck
}

func (u wanted) at(rel denc.Release, tls bool) writeAnswer {
	if !tls && (u.check == checkedOnBoth || u.check == checkedOnSquid && rel < denc.Tentacle) {
		return insecure
	}
	return u.answer
}

func always(a writeAnswer) wanted { return wanted{answer: a} }

var (
	unservedAES256    = wanted{badArgument(""), checkedOnSquid}
	unservedAlgorithm = wanted{badArgument(msgAlgorithm), checkedOnSquid}
	unservedNoKeyID   = wanted{badArgument(msgKeyIDMissing), checkedOnBoth}
)

func unservedKey(id string) wanted { return wanted{badArgument(msgRetrieve + id), checkedOnBoth} }

func unservedContext(msg string) wanted { return wanted{badContext(msg), checkedOnBoth} }

// cryptCase is one row of the table of what a write can ask: the bucket's
// stored default, the headers, and the answer.
type cryptCase struct {
	name string
	// stored is the bucket's default encryption attr, nil for none.
	stored []byte
	hdr    []string
	// want is the answer to an authorized requester.
	want wanted
	// early is whether the request alone shows the refusal, which a
	// PutObject then answers before it authorizes the requester.
	early bool
	// late is the answer of a write that authorizes the requester first,
	// where it is not want.
	late *writeAnswer
	// attrs are the encryption names a stored write keeps.
	attrs []string
}

// wantOf is a's answer to an authorized requester.
func (c cryptCase) wantOf(a asking) wanted {
	if c.late != nil && !a.early {
		return always(*c.late)
	}
	return c.want
}

// defaultRule is a bucket's default encryption as stored.
func defaultRule(algorithm, keyID string, bucketKey bool) []byte {
	return encodeEncryption(sse.BucketEncryptionConfig{Rule: &sse.ServerSideEncryptionConfiguration{
		Apply:            sse.ApplyServerSideEncryptionByDefault{SSEAlgorithm: algorithm, KMSMasterKeyID: keyID},
		BucketKeyEnabled: bucketKey,
	}})
}

func b64(s string) string { return base64.StdEncoding.EncodeToString([]byte(s)) }

func incomplete(name string) wanted {
	return always(badArgument(fmt.Sprintf(msgIncomplete, strings.ToLower(name))))
}

func mismatch(algorithm string) wanted {
	return always(badArgument(fmt.Sprintf(msgMismatch, algorithm)))
}

// defaultCases are the rows of a write that names nothing, one per form a
// bucket's default can take.
func defaultCases() []cryptCase {
	return []cryptCase{
		{name: "no default", want: always(storedInClear)},
		{name: "a default without a rule", stored: encodeEncryption(sse.BucketEncryptionConfig{}), want: always(storedInClear)},
		{name: "a default that holds nothing", stored: defaultRule("", "", false), want: always(storedInClear)},
		{name: "a default of a bucket key alone, which says how to use KMS and not to", stored: defaultRule("", "", true), want: always(storedInClear)},
		{name: "a default of AES256", stored: defaultRule("AES256", "", false), want: unservedAES256},
		{name: "a default of aws:kms", stored: defaultRule("aws:kms", "", false), want: unservedNoKeyID},
		{name: "a default of aws:kms with a bucket key", stored: defaultRule("aws:kms", "", true), want: unservedNoKeyID},
		{name: "a default of aws:kms with a key id", stored: defaultRule("aws:kms", "kid", false), want: unservedKey("kid")},
		{name: "a default of aws:kms with a key id and a bucket key", stored: defaultRule("aws:kms", "kid", true), want: unservedKey("kid")},
		{name: "a default of aws:kms:dsse", stored: defaultRule("aws:kms:dsse", "", false), want: unservedAlgorithm},
		{name: "a default of an algorithm nobody serves", stored: defaultRule("ROT13", "", false), want: unservedAlgorithm},
		{name: "a default of a key id without an algorithm", stored: defaultRule("", "kid", false), want: unservedKey("kid")},
		{name: "a default of a key id and a bucket key without an algorithm", stored: defaultRule("", "kid", true), want: unservedKey("kid")},
		{name: "a default of AES256 with a bucket key", stored: defaultRule("AES256", "", true), want: mismatch("AES256")},
		{name: "a default of AES256 with a key id", stored: defaultRule("AES256", "kid", false), want: mismatch("AES256")},
		{name: "a default of aws:kms:dsse with a key id", stored: defaultRule("aws:kms:dsse", "kid", false), want: mismatch("aws:kms:dsse")},
		{name: "a default of aws:kms:dsse with a bucket key", stored: defaultRule("aws:kms:dsse", "", true), want: mismatch("aws:kms:dsse")},
		{name: "a default that does not decode", stored: []byte{1}, want: always(badArgument(msgUndecodable))},
		{name: "a default of no bytes", stored: []byte{}, want: always(badArgument(msgUndecodable))},
	}
}

// contextCases are the rows of aws:kms with an encryption context, with a key
// id and without.
func contextCases() []cryptCase {
	var cs []cryptCase
	for _, x := range []struct {
		name, context, msg string
	}{
		{"not base64", "%%%", msgContextBase64},
		{"not JSON", b64("not json"), msgContextNotJSON},
		{"cut short", b64(`{"a":`), msgContextCut},
		{"with bytes after its JSON", b64(`{} x`), msgContextTrailing},
		{"with a NUL after its JSON", b64("{}\x00"), msgContextNUL},
		{"an array", b64(`[1]`), msgContextArray},
		{"a string", b64(`"a"`), msgContextArray},
		{"holding a number", b64(`{"a":1}`), msgContextNumber},
		{"holding a number in an array in an object", b64(`{"a":{"b":["c",2]}}`), msgContextNumber},
	} {
		cs = append(cs,
			cryptCase{
				name: "aws:kms with a key id and a context " + x.name, want: unservedContext(x.msg),
				hdr: []string{sseHeaderName, "aws:kms", sseKMSKeyHeader, "k", sseContextHeader, x.context},
			},
			cryptCase{
				name: "aws:kms without a key id and a context " + x.name, want: unservedContext(x.msg),
				hdr: []string{sseHeaderName, "aws:kms", sseContextHeader, x.context},
			})
	}
	return append(cs,
		cryptCase{
			name: "aws:kms with a key id and an empty context", want: unservedKey("k"),
			hdr: []string{sseHeaderName, "aws:kms", sseKMSKeyHeader, "k", sseContextHeader, ""},
		},
		cryptCase{
			name: "aws:kms with a key id and a context of strings, literals and arrays", want: unservedKey("k"),
			hdr: []string{sseHeaderName, "aws:kms", sseKMSKeyHeader, "k", sseContextHeader, b64(`{"a":"b","c":[true,null,{"d":"é"}]}`)},
		},
		cryptCase{
			name: "aws:kms with a key id and a context with blanks around it", want: unservedKey("k"),
			hdr: []string{sseHeaderName, "aws:kms", sseKMSKeyHeader, "k", sseContextHeader, b64(" \r\n{\"a\" : \"b\"}\t\r\n ")},
		},
		cryptCase{
			name: "aws:kms without a key id and a context of an empty object", want: unservedNoKeyID,
			hdr: []string{sseHeaderName, "aws:kms", sseContextHeader, b64(`{}`)},
		})
}

// requestCases are the rows of a write that names something, into a bucket
// without a default and into one with a default its names leave unused.
func requestCases() []cryptCase {
	kms := defaultRule("aws:kms", "dflt", true)
	undecodable := new(badArgument(msgUndecodable))
	cs := []cryptCase{
		{name: "AES256", hdr: []string{sseHeaderName, "AES256"}, want: unservedAES256},
		{name: "aws:kms", hdr: []string{sseHeaderName, "aws:kms"}, want: unservedNoKeyID},
		{name: "aws:kms with an empty key id", hdr: []string{sseHeaderName, "aws:kms", sseKMSKeyHeader, ""}, want: unservedNoKeyID},
		{name: "aws:kms with a key id", hdr: []string{sseHeaderName, "aws:kms", sseKMSKeyHeader, "k"}, want: unservedKey("k")},
		{name: "aws:kms with a key id XML escapes", hdr: []string{sseHeaderName, "aws:kms", sseKMSKeyHeader, `<a&"b'>`}, want: unservedKey(`<a&"b'>`)},
		{name: "aws:kms with a key id and a bucket key", hdr: []string{sseHeaderName, "aws:kms", sseKMSKeyHeader, "k", sseBucketKeyHdr, "true"}, want: unservedKey("k")},
		{name: "aws:kms:dsse", hdr: []string{sseHeaderName, "aws:kms:dsse"}, want: unservedAlgorithm},
		{name: "an algorithm nobody serves", hdr: []string{sseHeaderName, "ROT13"}, want: unservedAlgorithm},
		{name: "an algorithm in another case", hdr: []string{sseHeaderName, "aes256"}, want: unservedAlgorithm},

		{name: "a header sent twice, AES256 and then aws:kms", hdr: []string{sseHeaderName, "AES256", sseHeaderName, "aws:kms"}, want: unservedNoKeyID},
		{name: "a header sent twice, aws:kms and then AES256", hdr: []string{sseHeaderName, "aws:kms", sseHeaderName, "AES256"}, want: unservedAES256},
		{name: "a header sent with a value and then none", hdr: []string{sseHeaderName, "AES256", sseHeaderName, ""}, want: unservedAES256},
		{name: "a header sent with none and then a value", hdr: []string{sseHeaderName, "", sseHeaderName, "AES256"}, want: unservedAES256},
		{
			name: "a key id sent twice", want: unservedKey("k2"),
			hdr: []string{sseHeaderName, "aws:kms", sseKMSKeyHeader, "k1", sseKMSKeyHeader, "k2"},
		},
		{
			name: "a key id sent with a value and then none", want: unservedKey("k1"),
			hdr: []string{sseHeaderName, "aws:kms", sseKMSKeyHeader, "k1", sseKMSKeyHeader, ""},
		},

		{name: "an empty algorithm", hdr: []string{sseHeaderName, ""}, want: always(badArgument(msgAlgorithm)), early: true},
		{name: "the three SSE-C headers", hdr: sseCRequest(encryptedUploadKey()), want: always(notServed), early: true},
		{name: "the SSE-C algorithm alone", hdr: []string{sseCAlgorithmHeader, "AES256"}, want: always(notServed), early: true},
		{name: "another SSE-C name", hdr: []string{sseCustomerFooHdr, "x"}, want: always(notServed), early: true},
		{name: "an empty SSE-C algorithm beside a key", hdr: []string{sseCAlgorithmHeader, "", sseKeyHeader, "a2V5"}, want: always(notServed), early: true},
		{name: "an empty SSE-C algorithm", hdr: []string{sseCAlgorithmHeader, ""}, want: always(badArgument(msgEmptySSEC)), early: true},
		{name: "a copy source's SSE-C key", hdr: []string{sseCopyKeyHeader, "a2V5"}, want: always(notServed), early: true},

		{name: "a name no gateway gives a meaning", hdr: []string{sseOtherHeader, "v"}, want: always(storedInClear), attrs: []string{sseOtherHeader, "v"}},
		{name: "the same, empty", hdr: []string{sseOtherHeader, ""}, want: always(storedInClear), attrs: []string{sseOtherHeader, ""}},
		{name: "a name only the first 20 bytes of the prefix match", hdr: []string{sseTwentyBytesHdr, "v"}, want: always(storedInClear), attrs: []string{sseTwentyBytesHdr, "v"}},
		{
			name: "both, beside AES256", want: unservedAES256,
			hdr: []string{sseOtherHeader, "v", sseTwentyBytesHdr, "v", sseHeaderName, "AES256"},
		},
		{name: "the prefix of SSE-C's names without its dash", hdr: []string{sseCustomerHdr, "v"}, want: always(storedInClear), attrs: []string{sseCustomerHdr, "v"}},
		{name: "the prefix of SSE-C's names without its dash beside a key id", hdr: []string{sseCustomerHdr, "v", sseKMSKeyHeader, "k"}, want: incomplete(sseKMSKeyHeader), early: true},
		{name: "the prefix of SSE-C's names without its dash beside AES256", hdr: []string{sseCustomerHdr, "v", sseHeaderName, "AES256"}, want: unservedAES256},
		{name: "a name no gateway gives a meaning beside an SSE-C name", hdr: []string{sseCAlgorithmHeader, "AES256", sseOtherHeader, "v"}, want: always(badArgument(msgPair)), early: true},

		{name: "AES256 over a default of aws:kms with a key id", stored: kms, hdr: []string{sseHeaderName, "AES256"}, want: unservedAES256},
		{name: "aws:kms over a default of aws:kms with a key id it does not take", stored: kms, hdr: []string{sseHeaderName, "aws:kms"}, want: unservedNoKeyID},
		{name: "aws:kms with a key id over a default with another", stored: kms, hdr: []string{sseHeaderName, "aws:kms", sseKMSKeyHeader, "k"}, want: unservedKey("k")},
		{name: "AES256 over a default refused for its own names", stored: defaultRule("AES256", "", true), hdr: []string{sseHeaderName, "AES256"}, want: unservedAES256},
		{name: "a key id over a default of aws:kms", stored: kms, hdr: []string{sseKMSKeyHeader, "k"}, want: incomplete(sseKMSKeyHeader), early: true},
		{name: "SSE-C over a default of AES256", stored: defaultRule("AES256", "", false), hdr: sseCRequest(encryptedUploadKey()), want: always(notServed), early: true},
		{name: "an empty algorithm over a default of AES256", stored: defaultRule("AES256", "", false), hdr: []string{sseHeaderName, ""}, want: always(badArgument(msgAlgorithm)), early: true},
		{
			name: "a name no gateway gives a meaning over a default of AES256", stored: defaultRule("AES256", "", false),
			hdr: []string{sseOtherHeader, "v"}, want: unservedAES256,
		},
		{name: "AES256 over a default that does not decode", stored: []byte{1}, hdr: []string{sseHeaderName, "AES256"}, want: always(badArgument(msgUndecodable))},
		{name: "aws:kms with a key id over a default that does not decode", stored: []byte{1}, hdr: []string{sseHeaderName, "aws:kms", sseKMSKeyHeader, "k"}, want: always(badArgument(msgUndecodable))},
		{name: "a key id over a default that does not decode", stored: []byte{1}, hdr: []string{sseKMSKeyHeader, "k"}, want: incomplete(sseKMSKeyHeader), early: true, late: undecodable},
		{name: "a context over a default that does not decode", stored: []byte{1}, hdr: []string{sseContextHeader, "e30="}, want: incomplete(sseContextHeader), early: true, late: undecodable},
		{
			name: "AES256 with a key id over a default that does not decode", stored: []byte{1},
			hdr: []string{sseHeaderName, "AES256", sseKMSKeyHeader, "k"}, want: mismatch("AES256"), early: true, late: undecodable,
		},
		{name: "SSE-C over a default that does not decode", stored: []byte{1}, hdr: sseCRequest(encryptedUploadKey()), want: always(notServed), early: true, late: undecodable},
		{name: "an empty SSE-C algorithm over a default that does not decode", stored: []byte{1}, hdr: []string{sseCAlgorithmHeader, ""}, want: always(badArgument(msgEmptySSEC)), early: true, late: undecodable},
		{name: "an empty algorithm over a default that does not decode", stored: []byte{1}, hdr: []string{sseHeaderName, ""}, want: always(badArgument(msgAlgorithm)), early: true, late: undecodable},
		{name: "a copy source's SSE-C key over a default that does not decode", stored: []byte{1}, hdr: []string{sseCopyKeyHeader, "a2V5"}, want: always(notServed), early: true, late: undecodable},
		{
			name: "an SSE-C name beside AES256 over a default that does not decode", stored: []byte{1},
			hdr: []string{sseCAlgorithmHeader, "AES256", sseHeaderName, "AES256"}, want: always(badArgument(msgPair)), early: true,
		},
	}
	for _, kmsName := range []string{sseKMSKeyHeader, sseBucketKeyHdr, sseContextHeader} {
		for _, value := range []string{"true", ""} {
			cs = append(cs, cryptCase{
				name: fmt.Sprintf("%s %q without an algorithm", kmsName, value), hdr: []string{kmsName, value},
				want: incomplete(kmsName), early: true,
			})
			for _, algorithm := range []string{"AES256", "aws:kms:dsse", "ROT13"} {
				cs = append(cs, cryptCase{
					name: fmt.Sprintf("%s %q beside %s", kmsName, value, algorithm), hdr: []string{sseHeaderName, algorithm, kmsName, value},
					want: mismatch(algorithm), early: true,
				})
			}
		}
		cs = append(cs, cryptCase{
			name: kmsName + " with a value beside an empty algorithm", hdr: []string{sseHeaderName, "", kmsName, "true"},
			want: always(badArgument(msgAlgorithm)), early: true,
		})
	}
	for _, other := range []string{sseHeaderName, sseKMSKeyHeader, sseBucketKeyHdr, sseContextHeader, sseOtherHeader} {
		for _, value := range []string{"AES256", ""} {
			cs = append(cs, cryptCase{
				name: fmt.Sprintf("an SSE-C name beside %s %q", other, value), hdr: []string{sseCAlgorithmHeader, "AES256", other, value},
				want: always(badArgument(msgPair)), early: true,
			})
		}
	}
	return cs
}

func allCryptCases() []cryptCase {
	return append(append(defaultCases(), requestCases()...), contextCases()...)
}

// querySpellings are the cases a query may spell an encryption name in. A name
// that holds "X-Amz-" is lowered as the query is read (argName), and one all in
// upper case is not.
var querySpellings = map[string]func(string) string{
	"in lower case":         strings.ToLower,
	"as a header spells it": strings.Clone,
	"in upper case":         strings.ToUpper,
}

// queryNames is hdr's pairs as a query string, each name spelled by spell.
func queryNames(hdr []string, spell func(string) string) string {
	pairs := make([]string, 0, len(hdr)/2)
	for i := 0; i+1 < len(hdr); i += 2 {
		pairs = append(pairs, spell(hdr[i])+"="+url.QueryEscape(hdr[i+1]))
	}
	return strings.Join(pairs, "&")
}

// asking is a write that asks for encryption by a header, the query or its
// bucket's default: PutObject and CreateMultipartUpload, sent to targets of
// their own in plain.
type asking struct {
	name string
	// early is whether the write answers a refusal the request alone shows
	// before it authorizes the requester.
	early bool
	send  func(w *writeWorld, route op.AuthRoute, who *op.UserRecord, origin, query string, hdr ...string) *httptest.ResponseRecorder
	// attrs are the attrs of what the write stored, nil when it stored nothing.
	attrs func(ctx context.Context, w *writeWorld) map[string][]byte
}

var askingWrites = []asking{
	{
		"PutObject", true,
		func(w *writeWorld, route op.AuthRoute, who *op.UserRecord, origin, query string, hdr ...string) *httptest.ResponseRecorder {
			return w.sendAllOn(route, who, http.MethodPut, origin+withQuery("/plain/new", query), "x", hdr...)
		},
		func(ctx context.Context, w *writeWorld) map[string][]byte {
			GinkgoHelper()
			if st := w.stat(ctx, "new"); st.Exists {
				return st.Attrs
			}
			return nil
		},
	},
	{
		"CreateMultipartUpload", false,
		func(w *writeWorld, route op.AuthRoute, who *op.UserRecord, origin, query string, hdr ...string) *httptest.ResponseRecorder {
			return w.sendAllOn(route, who, http.MethodPost, origin+withQuery("/plain/new?uploads", query), "", hdr...)
		},
		func(ctx context.Context, w *writeWorld) map[string][]byte {
			GinkgoHelper()
			ups := w.uploads(ctx)
			if len(ups) == 0 {
				return nil
			}
			Expect(ups).To(HaveLen(1))
			up, err := w.upload(ctx, ups[0].Key.Name, ups[0].ID)
			Expect(err).NotTo(HaveOccurred())
			return up.Attrs
		},
	},
}

// expectBucketUntouched checks that plain holds what newWriteWorld put in it
// and nothing else: no other object, version or index entry, and no upload.
func expectBucketUntouched(ctx context.Context, w *writeWorld, why string) {
	GinkgoHelper()
	res, err := w.store.ListObjects(ctx, w.bucket(ctx), op.ListObjectsParams{MaxKeys: 1000, ListVersions: true})
	Expect(err).NotTo(HaveOccurred())
	names := make([]string, 0, len(res.Entries))
	for _, e := range res.Entries {
		names = append(names, e.Key.Name)
	}
	Expect(names).To(Equal([]string{"src"}), why)
	Expect(w.uploads(ctx)).To(BeEmpty(), why)
}

// cryptWorld is a world whose bucket has stored for its default encryption,
// nil for none.
func cryptWorld(ctx context.Context, rel denc.Release, stored []byte) *writeWorld {
	GinkgoHelper()
	w := newWriteWorld(ctx, rel)
	if stored != nil {
		w.setDefault(ctx, stored)
	}
	return w
}

// setDefault stores plain's default encryption.
func (w *writeWorld) setDefault(ctx context.Context, stored []byte) {
	GinkgoHelper()
	if len(stored) > 0 {
		w.setBucketAttrs(ctx, map[string][]byte{op.AttrBucketEncryption: stored})
		return
	}
	// No gateway stores an attr of no bytes, and one that is running has the
	// bucket in its cache.
	site := ceph(w.store).Site
	pool, ns, oid := ceph(w.store).Instance(w.bucket(ctx).Info.Bucket)
	site.Apply(pool, ns, oid, func(w *radosclient.WriteOp, _ denc.Release) { w.SetXattr(op.AttrBucketEncryption, stored) })
	store, err := site.Open(ctx, nil, driver.Options{})
	Expect(err).NotTo(HaveOccurred())
	w.store = store
	w.env.Zone, w.env.Users, w.env.Accounts, w.env.Buckets, w.env.Objects = store, store, store, store, store
	w.env.Multipart, w.env.Stats, w.env.Usage, w.env.Metadata = store, store, store, store
}

// cryptWorlds is how many worlds a spec of many rows serves them from.
const cryptWorlds = 8

// cryptRow is one request into a bucket whose default encryption is stored,
// nil for none. serve sends it, checks what came of it and returns its answer.
type cryptRow struct {
	stored []byte
	serve  func(w *writeWorld) *httptest.ResponseRecorder
}

// serveCryptRows serves rows from up to worlds worlds at once. A row finds
// plain as newWriteWorld left it but for the default: a refused one leaves it
// so, and what another stored is removed after it.
func serveCryptRows(ctx context.Context, worlds int, rows []cryptRow) {
	GinkgoHelper()
	next := make(chan cryptRow, len(rows))
	for _, r := range rows {
		next <- r
	}
	close(next)
	var wg sync.WaitGroup
	for range min(worlds, len(rows)) {
		w := newWriteWorld(ctx, cephlink.Release())
		wg.Go(func() {
			defer GinkgoRecover()
			var stored []byte
			for r := range next {
				clear(w.conf)
				switch {
				case r.stored != nil && (stored == nil || !bytes.Equal(stored, r.stored)):
					w.setDefault(ctx, r.stored)
				case r.stored == nil && stored != nil:
					Expect(w.store.PutBucketAttrs(ctx, w.bucket(ctx), nil, []string{op.AttrBucketEncryption})).To(Succeed())
				}
				stored = r.stored
				if r.serve(w).Code < http.StatusMultipleChoices {
					w.removeNew(ctx)
				}
			}
		})
	}
	wg.Wait()
}

// removeNew removes what a write of askingWrites or followingWrites stored,
// and the upload of the latter.
func (w *writeWorld) removeNew(ctx context.Context) {
	GinkgoHelper()
	for _, up := range w.uploads(ctx) {
		Expect(w.send(w.alice, http.MethodDelete, "/plain/"+up.Key.Name+"?uploadId="+up.ID, "").Code).To(Equal(http.StatusNoContent))
	}
	for _, key := range []string{"new", "dst"} {
		Expect(w.send(w.alice, http.MethodDelete, "/plain/"+key, "").Code).To(Equal(http.StatusNoContent))
	}
}

// expectAnswer checks rec against want, what a refusal left in plain, and
// that a write that was stored is marked encrypted by nothing and keeps of
// its encryption names exactly attrs.
func expectAnswer(ctx context.Context, w *writeWorld, a asking, rec *httptest.ResponseRecorder, want writeAnswer, attrs []string, why string) {
	GinkgoHelper()
	Expect(answered(rec)).To(Equal(want), why)
	if want.Status != 200 {
		expectBucketUntouched(ctx, w, why)
		return
	}
	got := a.attrs(ctx, w)
	Expect(got).NotTo(BeNil(), why)
	Expect(got).NotTo(HaveKey(meta.AttrCryptMode), why)
	kept := map[string]string{}
	for name, v := range got {
		if strings.HasPrefix(name, meta.AttrPrefix+"x-amz-server-side-en") {
			kept[strings.TrimPrefix(name, meta.AttrPrefix)] = string(v)
		}
	}
	names := map[string]string{}
	for i := 0; i+1 < len(attrs); i += 2 {
		names[strings.ToLower(attrs[i])] = attrs[i+1] + "\x00"
	}
	Expect(kept).To(Equal(names), why)
}

// transports are the origins of a request over TLS and over plain HTTP.
var transports = map[bool]string{true: overTLS, false: overHTTP}

// signedQueryRoutes are the routes on which a write takes its query's
// encryption, and unsignedQueryRoutes those on which the query only refuses.
var (
	signedQueryRoutes = map[string]op.AuthRoute{
		"SigV4Header": op.RouteSigV4Header, "SigV4Query": op.RouteSigV4Query, "Anonymous": op.RouteAnonymous,
	}
	unsignedQueryRoutes = map[string]op.AuthRoute{
		"SigV2Header": op.RouteSigV2Header, "SigV2Query": op.RouteSigV2Query, "Unknown": op.RouteUnknown,
	}
)

// everyRoute has an entry for each authentication route, in its spec's words.
func everyRoute() []TableEntry {
	return []TableEntry{
		Entry("on a route that is not known", op.RouteUnknown),
		Entry("on the anonymous route", op.RouteAnonymous),
		Entry("signed by a v2 header", op.RouteSigV2Header),
		Entry("signed by a v2 query", op.RouteSigV2Query),
		Entry("signed by a v4 header", op.RouteSigV4Header),
		Entry("signed by a v4 query", op.RouteSigV4Query),
	}
}

// queryCase is a CreateMultipartUpload whose query names an encryption.
type queryCase struct {
	name, query string
	hdr         []string
	want        wanted
}

// createQueryCases is what a CreateMultipartUpload's query asks for. radosgw
// ignores the query. An algorithm, a key id or an SSE-C name there asks all
// the same.
func createQueryCases() []queryCase {
	return []queryCase{
		{name: "AES256", query: "x-amz-server-side-encryption=AES256", want: unservedAES256},
		{name: "AES256 in another case", query: "X-Amz-Server-Side-Encryption=AES256", want: unservedAES256},
		{name: "AES256 in upper case", query: "X-AMZ-SERVER-SIDE-ENCRYPTION=AES256", want: unservedAES256},
		{name: "aws:kms", query: "x-amz-server-side-encryption=aws:kms", want: unservedNoKeyID},
		{name: "aws:kms:dsse", query: "x-amz-server-side-encryption=aws:kms:dsse", want: unservedAlgorithm},
		{name: "AES256 and then none", query: "x-amz-server-side-encryption=AES256&x-amz-server-side-encryption=", want: unservedAES256},
		{name: "a key id alone", query: "x-amz-server-side-encryption-aws-kms-key-id=k", want: incomplete(sseKMSKeyHeader)},
		{name: "a key id beside a header's AES256", query: "x-amz-server-side-encryption-aws-kms-key-id=k", hdr: []string{sseHeaderName, "AES256"}, want: mismatch("AES256")},
		{name: "AES256 with a bucket key beside it", query: "x-amz-server-side-encryption=AES256&x-amz-server-side-encryption-bucket-key-enabled=true", want: mismatch("AES256")},
		{name: "the SSE-C algorithm", query: "x-amz-server-side-encryption-customer-algorithm=AES256", want: always(notServed)},
		{name: "an SSE-C key in another case", query: "X-Amz-Server-Side-Encryption-Customer-Key=a2V5", want: always(notServed)},
		{name: "an SSE-C algorithm beside a header's AES256", query: "x-amz-server-side-encryption-customer-algorithm=AES256", hdr: []string{sseHeaderName, "AES256"}, want: always(badArgument(msgPair))},
		{name: "a bucket key alone", query: "x-amz-server-side-encryption-bucket-key-enabled=true", want: always(storedInClear)},
		{name: "a context alone", query: "x-amz-server-side-encryption-context=" + url.QueryEscape("%%%"), want: always(storedInClear)},
		{name: "a bucket key beside a header's AES256", query: "x-amz-server-side-encryption-bucket-key-enabled=true", hdr: []string{sseHeaderName, "AES256"}, want: unservedAES256},
		{name: "an empty algorithm", query: "x-amz-server-side-encryption=", want: always(storedInClear)},
		{name: "an empty key id", query: "x-amz-server-side-encryption-aws-kms-key-id=", want: always(storedInClear)},
		{name: "an empty SSE-C algorithm", query: "x-amz-server-side-encryption-customer-algorithm=", want: always(storedInClear)},
		{name: "a name no gateway gives a meaning", query: "x-amz-server-side-encryption-other=v", want: always(storedInClear)},
		{name: "an empty algorithm beside a header's AES256", query: "x-amz-server-side-encryption=", hdr: []string{sseHeaderName, "AES256"}, want: unservedAES256},
		{name: "an algorithm in lower case before one in upper case", query: "x-amz-server-side-encryption=ROT13&X-AMZ-SERVER-SIDE-ENCRYPTION=AES256", want: unservedAlgorithm},
	}
}

// A PutObject and a CreateMultipartUpload answer what a radosgw without a key
// server answers: get_encryption_defaults' refusal of names and of a default,
// and rgw_s3_prepare_encrypt's of an algorithm (docs/exclusions.md, "Key
// management: SSE-KMS and SSE-S3 with every backend").
var _ = Describe("the encryption a PutObject or a CreateMultipartUpload asks for, itself or through its bucket's default", cephtest.CheckCluster, func() {
	for _, a := range askingWrites {
		for _, c := range allCryptCases() {
			It(fmt.Sprintf("answers a %s asking by its headers over each transport, per release: %s", a.name, c.name), func(ctx SpecContext) {
				rel := cephlink.Release()
				var rows []cryptRow
				for tls, origin := range transports {
					rows = append(rows, cryptRow{c.stored, func(w *writeWorld) *httptest.ResponseRecorder {
						rec := a.send(w, op.RouteSigV4Header, w.alice, origin, "", c.hdr...)
						expectAnswer(ctx, w, a, rec, c.wantOf(a).at(rel, tls), c.attrs, fmt.Sprintf("release %d, tls %t", rel, tls))
						return rec
					}})
				}
				serveCryptRows(ctx, 1, rows)
			})

			It(fmt.Sprintf("tells a requester the bucket refuses only what the request shows, for a %s: %s", a.name, c.name), func(ctx SpecContext) {
				rel := cephlink.Release()
				var rows []cryptRow
				for tls, origin := range transports {
					rows = append(rows, cryptRow{c.stored, func(w *writeWorld) *httptest.ResponseRecorder {
						want := accessDenied
						if c.early && a.early {
							want = c.want.at(rel, tls)
						}
						rec := a.send(w, op.RouteSigV4Header, w.bob, origin, "", c.hdr...)
						expectAnswer(ctx, w, a, rec, want, nil, fmt.Sprintf("release %d, tls %t", rel, tls))
						return rec
					}})
				}
				serveCryptRows(ctx, 1, rows)
			})
		}
	}

	It("answers as over TLS over plain HTTP when rgw_crypt_require_ssl is off", func(ctx SpecContext) {
		rel := cephlink.Release()
		var rows []cryptRow
		for _, a := range askingWrites {
			for _, c := range allCryptCases() {
				rows = append(rows, cryptRow{c.stored, func(w *writeWorld) *httptest.ResponseRecorder {
					w.conf[requireSSLConfName] = "false"
					rec := a.send(w, op.RouteSigV4Header, w.alice, overHTTP, "", c.hdr...)
					Expect(answered(rec)).To(Equal(c.wantOf(a).at(rel, true)), "release %d, %s, %s", rel, a.name, c.name)
					return rec
				}})
			}
		}
		serveCryptRows(ctx, cryptWorlds, rows)
	})

	It("answers the bucket's default to a versioned bucket's writes, leaving no version", func(ctx SpecContext) {
		rel := cephlink.Release()
		w := cryptWorld(ctx, rel, defaultRule("AES256", "", false))
		w.setBucketInfo(ctx, func(i *meta.BucketInfo) { i.Flags |= meta.BucketVersioned })
		for _, a := range askingWrites {
			rec := a.send(w, op.RouteSigV4Header, w.alice, overTLS, "")
			Expect(answered(rec)).To(Equal(badArgument("")), "release %d, %s", rel, a.name)
		}
		expectBucketUntouched(ctx, w, fmt.Sprintf("release %d", rel))
	})

	Describe("named in the query", func() {
		It("is a PutObject's as its headers', in any case, on the routes that take a query's encryption", func(ctx SpecContext) {
			rel := cephlink.Release()
			var rows []cryptRow
			for name, route := range signedQueryRoutes {
				for _, c := range allCryptCases() {
					if len(c.hdr) == 0 || c.hdr[0] == sseCopyKeyHeader {
						continue
					}
					for spelling, spell := range querySpellings {
						rows = append(rows, cryptRow{c.stored, func(w *writeWorld) *httptest.ResponseRecorder {
							rec := askingWrites[0].send(w, route, w.alice, overTLS, queryNames(c.hdr, spell))
							expectAnswer(ctx, w, askingWrites[0], rec, c.want.at(rel, true), nil,
								fmt.Sprintf("release %d, %s, %s: %s", rel, name, spelling, c.name))
							return rec
						}})
					}
				}
			}
			serveCryptRows(ctx, cryptWorlds, rows)
		})

		It("is a CreateMultipartUpload's when it asks, on every route, and otherwise ignored", func(ctx SpecContext) {
			rel := cephlink.Release()
			var rows []cryptRow
			for _, routes := range []map[string]op.AuthRoute{signedQueryRoutes, unsignedQueryRoutes} {
				for name, route := range routes {
					for _, c := range createQueryCases() {
						for tls, origin := range transports {
							why := fmt.Sprintf("release %d, %s, tls %t: %s", rel, name, tls, c.name)
							rows = append(rows, cryptRow{nil, func(w *writeWorld) *httptest.ResponseRecorder {
								rec := askingWrites[1].send(w, route, w.alice, origin, c.query, c.hdr...)
								expectAnswer(ctx, w, askingWrites[1], rec, c.want.at(rel, tls), nil, why)
								return rec
							}}, cryptRow{nil, func(w *writeWorld) *httptest.ResponseRecorder {
								rec := askingWrites[1].send(w, route, w.bob, origin, c.query, c.hdr...)
								expectAnswer(ctx, w, askingWrites[1], rec, accessDenied, nil, why)
								return rec
							}})
						}
					}
				}
			}
			serveCryptRows(ctx, cryptWorlds, rows)
		})

		It("only refuses a PutObject on the routes whose signature leaves the query's encryption out", func(ctx SpecContext) {
			rel := cephlink.Release()
			var rows []cryptRow
			for name, route := range unsignedQueryRoutes {
				for _, c := range []struct {
					name, query string
					hdr         []string
					want        writeAnswer
					early       bool
				}{
					{name: "AES256", query: "x-amz-server-side-encryption=AES256", want: badArgument("")},
					{name: "aws:kms", query: "x-amz-server-side-encryption=aws:kms", want: badArgument(msgKeyIDMissing)},
					{name: "a key id alone", query: "x-amz-server-side-encryption-aws-kms-key-id=k", want: incomplete(sseKMSKeyHeader).answer, early: true},
					{name: "the SSE-C algorithm", query: "x-amz-server-side-encryption-customer-algorithm=AES256", want: notServed, early: true},
					{name: "an SSE-C name beside a header's AES256", query: "x-amz-server-side-encryption-customer-algorithm=AES256", hdr: []string{sseHeaderName, "AES256"}, want: badArgument(msgPair), early: true},
					{name: "an empty algorithm", query: "x-amz-server-side-encryption=", want: badArgument(msgAlgorithm), early: true},
					{name: "a header's AES256 beside an empty query one", query: "x-amz-server-side-encryption=", hdr: []string{sseHeaderName, "AES256"}, want: badArgument("")},
					{name: "a query's AES256 beside an empty header", query: "x-amz-server-side-encryption=AES256", hdr: []string{sseHeaderName, ""}, want: badArgument("")},
					{name: "a header's aws:kms, which takes no key id from the query", query: "x-amz-server-side-encryption-aws-kms-key-id=k", hdr: []string{sseHeaderName, "aws:kms"}, want: badArgument(msgKeyIDMissing)},
					{name: "a header's aws:kms, which takes no context from the query", query: "x-amz-server-side-encryption-context=" + url.QueryEscape("%%%"), hdr: []string{sseHeaderName, "aws:kms", sseKMSKeyHeader, "k"}, want: badArgument(msgRetrieve + "k")},
					{name: "a header's AES256 beside a query's key id", query: "x-amz-server-side-encryption-aws-kms-key-id=k", hdr: []string{sseHeaderName, "AES256"}, want: mismatch("AES256").answer, early: true},
				} {
					why := fmt.Sprintf("release %d, %s: %s", rel, name, c.name)
					refused := accessDenied
					if c.early {
						refused = c.want
					}
					rows = append(rows, cryptRow{nil, func(w *writeWorld) *httptest.ResponseRecorder {
						rec := askingWrites[0].send(w, route, w.alice, overTLS, c.query, c.hdr...)
						expectAnswer(ctx, w, askingWrites[0], rec, c.want, nil, why)
						return rec
					}}, cryptRow{nil, func(w *writeWorld) *httptest.ResponseRecorder {
						rec := askingWrites[0].send(w, route, w.bob, overTLS, c.query, c.hdr...)
						expectAnswer(ctx, w, askingWrites[0], rec, refused, nil, why)
						return rec
					}})
				}
			}
			serveCryptRows(ctx, cryptWorlds, rows)
		})

		It("wins over the header on the routes that take it and loses to it on the others", func(ctx SpecContext) {
			rel := cephlink.Release()
			for _, a := range askingWrites {
				for name, route := range signedQueryRoutes {
					w := newWriteWorld(ctx, rel)
					rec := a.send(w, route, w.alice, overTLS, "x-amz-server-side-encryption=AES256", sseHeaderName, "aws:kms")
					Expect(answered(rec)).To(Equal(badArgument("")), "release %d, %s, %s", rel, a.name, name)
					expectBucketUntouched(ctx, w, a.name)
				}
				for name, route := range unsignedQueryRoutes {
					w := newWriteWorld(ctx, rel)
					rec := a.send(w, route, w.alice, overTLS, "x-amz-server-side-encryption=AES256", sseHeaderName, "aws:kms")
					Expect(answered(rec)).To(Equal(badArgument(msgKeyIDMissing)), "release %d, %s, %s", rel, a.name, name)
					expectBucketUntouched(ctx, w, a.name)
				}
			}
		})
	})

	// radosgw holds its query's parameters in a map and sets the names in that
	// order, so of two spellings the last in byte order stands, where a header's
	// last value does.
	Describe("in a query that spells a name in two cases", func() {
		const lower, upper = "x-amz-server-side-encryption=", "X-AMZ-SERVER-SIDE-ENCRYPTION="

		DescribeTable("takes the one in lower case, wherever it stands, and a value over an empty one",
			func(ctx SpecContext, query string, want writeAnswer) {
				rel := cephlink.Release()
				for name, route := range signedQueryRoutes {
					w := newWriteWorld(ctx, rel)
					rec := askingWrites[0].send(w, route, w.alice, overTLS, query)
					expectAnswer(ctx, w, askingWrites[0], rec, want, nil, fmt.Sprintf("release %d, %s", rel, name))
				}
			},
			Entry("before the other", lower+"ROT13&"+upper+"AES256", badArgument(msgAlgorithm)),
			Entry("after the other", upper+"AES256&"+lower+"ROT13", badArgument(msgAlgorithm)),
			Entry("holding what the other did", lower+"AES256&"+upper+"ROT13", badArgument("")),
			Entry("sent twice around the other", lower+"ROT13&"+upper+"ROT13&"+lower+"AES256", badArgument("")),
			Entry("empty, before the other", lower+"&"+upper+"AES256", badArgument("")),
			Entry("empty, after the other", upper+"AES256&"+lower, badArgument("")),
			Entry("over one part in upper case", "x-amz-SERVER-side-encryption=AES256&"+lower+"ROT13&x-AMZ-server-side-encryption=AES256", badArgument(msgAlgorithm)),
		)

		It("shows a policy the one in lower case", func(ctx SpecContext) {
			unlessAES256 := []byte(`{"Version":"2012-10-17","Statement":[{"Effect":"Deny","Principal":{"AWS":["arn:aws:iam:::user/alice"]},` +
				`"Action":["s3:PutObject"],"Resource":["arn:aws:s3:::plain/*"],"Condition":{"StringNotEquals":{"s3:x-amz-server-side-encryption":"AES256"}}}]}`)
			rel := cephlink.Release()
			for query, want := range map[string]writeAnswer{
				lower + "ROT13&" + upper + "AES256": accessDenied, upper + "AES256&" + lower + "ROT13": accessDenied,
				lower + "AES256&" + upper + "ROT13": badArgument(""), upper + "ROT13&" + lower + "AES256": badArgument(""),
			} {
				w := newWriteWorld(ctx, rel)
				w.setBucketAttrs(ctx, map[string][]byte{op.AttrIAMPolicy: unlessAES256})
				rec := askingWrites[0].send(w, op.RouteSigV4Header, w.alice, overTLS, query)
				expectAnswer(ctx, w, askingWrites[0], rec, want, nil, fmt.Sprintf("release %d, %s", rel, query))
			}
		})
	})

	It("gives a CreateMultipartUpload's aws:kms header a key id from its query on the routes that sign it alone", func(ctx SpecContext) {
		rel := cephlink.Release()
		for _, routes := range []map[string]op.AuthRoute{signedQueryRoutes, unsignedQueryRoutes} {
			for name, route := range routes {
				want := badArgument(msgRetrieve + "k")
				if _, unsigned := unsignedQueryRoutes[name]; unsigned {
					want = badArgument(msgKeyIDMissing)
				}
				w := newWriteWorld(ctx, rel)
				rec := askingWrites[1].send(w, route, w.alice, overTLS, "x-amz-server-side-encryption-aws-kms-key-id=k", sseHeaderName, "aws:kms")
				expectAnswer(ctx, w, askingWrites[1], rec, want, nil, fmt.Sprintf("release %d, %s", rel, name))
			}
		}
	})

	It("answers as over TLS a write forwarded from it, only under rgw_trust_forwarded_https", func(ctx SpecContext) {
		rel := cephlink.Release()
		for _, a := range askingWrites {
			for _, hdr := range [][]string{{"X-Forwarded-Proto", "https"}, {"Forwarded", "for=1.2.3.4; proto=https"}} {
				why := fmt.Sprintf("release %d, %s, %v", rel, a.name, hdr)
				w := newWriteWorld(ctx, rel)
				sent := append([]string{sseHeaderName, "aws:kms"}, hdr...)
				expectAnswer(ctx, w, a, a.send(w, op.RouteSigV4Header, w.alice, overHTTP, "", sent...), insecure, nil, why)
				w.conf["rgw_trust_forwarded_https"] = "true"
				expectAnswer(ctx, w, a, a.send(w, op.RouteSigV4Header, w.alice, overHTTP, "", sent...), badArgument(msgKeyIDMissing), nil, why)
			}
		}
	})

	// The rows above say what each write answers. This one says what none may:
	// store in the clear what a header, the query or the default asked to have
	// encrypted. It decides who asks by the names alone, not by the rows'
	// answers.
	for _, a := range askingWrites {
		DescribeTable("never stores what was asked to be encrypted, and leaves nothing behind a refusal, for a "+a.name+"'s every row and place", func(ctx SpecContext, route op.AuthRoute) {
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
			for _, c := range allCryptCases() {
				for _, inQuery := range []bool{false, true} {
					for _, origin := range transports {
						hdr, query := c.hdr, ""
						if inQuery {
							hdr, query = nil, queryNames(c.hdr, strings.ToLower)
						}
						rows = append(rows, cryptRow{c.stored, func(w *writeWorld) *httptest.ResponseRecorder {
							rec := a.send(w, route, w.alice, origin, query, hdr...)
							why := fmt.Sprintf("release %d, %s, %s, route %d, in the query %t, %s: %s", rel, c.name, a.name, route, inQuery, origin, rec.Body.String())
							if rec.Code >= 300 {
								refused.Add(1)
								expectBucketUntouched(ctx, w, why)
								return rec
							}
							kept.Add(1)
							Expect(asks(c.hdr) || defaultAsks(c.stored)).To(BeFalse(), why)
							return rec
						}})
					}
				}
			}
			serveCryptRows(ctx, cryptWorlds, rows)
			Expect(refused.Load()).To(BeNumerically(">", 200), "the rows were sent")
			Expect(kept.Load()).To(BeNumerically(">", 20), "and not all refused")
		}, everyRoute())
	}

	Describe("to a bucket policy", func() {
		deny := func(condition string) []byte {
			return []byte(`{"Version":"2012-10-17","Statement":[{"Effect":"Deny","Principal":{"AWS":["arn:aws:iam:::user/alice"]},` +
				`"Action":["s3:PutObject"],"Resource":["arn:aws:s3:::plain/*"],"Condition":` + condition + `}]}`)
		}
		const (
			algorithmKey = "s3:x-amz-server-side-encryption"
			keyIDKey     = "s3:x-amz-server-side-encryption-aws-kms-key-id"
		)
		null := func(key string) []byte { return deny(`{"Null":{"` + key + `":"true"}}`) }
		equals := func(key, value string) []byte { return deny(`{"StringEquals":{"` + key + `":"` + value + `"}}`) }

		// get_encryption_defaults fills the condition keys of a PutObject,
		// whose parameters are read before verify_permission, and not a
		// CreateMultipartUpload's, whose are read after it.
		DescribeTable("shows a default to a PutObject and only the request's names to a CreateMultipartUpload",
			func(ctx SpecContext, stored []byte, hdr []string, bucketPolicy []byte, put, create writeAnswer) {
				rel := cephlink.Release()
				for i, want := range []writeAnswer{put, create} {
					a := askingWrites[i]
					w := cryptWorld(ctx, rel, stored)
					w.setBucketAttrs(ctx, map[string][]byte{op.AttrIAMPolicy: bucketPolicy})
					rec := a.send(w, op.RouteSigV4Header, w.alice, overTLS, "", hdr...)
					Expect(answered(rec)).To(Equal(want), "release %d, %s", rel, a.name)
					if want.Status != 200 {
						expectBucketUntouched(ctx, w, a.name)
					}
				}
			},
			Entry("no default under a Null Deny on the algorithm", nil, nil, null(algorithmKey), accessDenied, accessDenied),
			Entry("a default of AES256 under a Null Deny on the algorithm",
				defaultRule("AES256", "", false), nil, null(algorithmKey), badArgument(""), accessDenied),
			Entry("a default of AES256 under a Deny of AES256",
				defaultRule("AES256", "", false), nil, equals(algorithmKey, "AES256"), accessDenied, badArgument("")),
			Entry("a default of aws:kms with a key id under a Deny of the id",
				defaultRule("aws:kms", "kid", false), nil, equals(keyIDKey, "kid"), accessDenied, badArgument(msgRetrieve+"kid")),
			Entry("a default of aws:kms with a key id under a Null Deny on the id",
				defaultRule("aws:kms", "kid", false), nil, null(keyIDKey), badArgument(msgRetrieve+"kid"), accessDenied),
			Entry("a default refused for its own names under a Null Deny on the algorithm",
				defaultRule("AES256", "", true), nil, null(algorithmKey), mismatch("AES256").answer, accessDenied),
			Entry("a default of a key id without an algorithm under a Null Deny on the algorithm, which it does not name",
				defaultRule("", "kid", false), nil, null(algorithmKey), accessDenied, accessDenied),
			Entry("a default of a key id without an algorithm under a Null Deny on the id, which it does",
				defaultRule("", "kid", false), nil, null(keyIDKey), badArgument(msgRetrieve+"kid"), accessDenied),
			Entry("a default of a bucket key alone under a Null Deny on the algorithm",
				defaultRule("", "", true), nil, null(algorithmKey), accessDenied, accessDenied),
			Entry("a default that does not decode, which fills nothing",
				[]byte{1}, nil, null(algorithmKey), accessDenied, accessDenied),
			Entry("a default that does not decode under a request that names an algorithm",
				[]byte{1}, []string{sseHeaderName, "AES256"}, null(algorithmKey), badArgument(msgUndecodable), badArgument(msgUndecodable)),
			Entry("a request's algorithm over the default's",
				defaultRule("aws:kms", "kid", false), []string{sseHeaderName, "AES256"}, equals(algorithmKey, "aws:kms"), badArgument(""), badArgument("")),
			Entry("a request's aws:kms, which takes no key id from the default",
				defaultRule("aws:kms", "kid", false), []string{sseHeaderName, "aws:kms"}, null(keyIDKey), accessDenied, accessDenied),
			Entry("the last of two algorithms", nil, []string{sseHeaderName, "AES256", sseHeaderName, "aws:kms"},
				equals(algorithmKey, "AES256"), badArgument(msgKeyIDMissing), badArgument(msgKeyIDMissing)),
			Entry("an algorithm's value and not the empty one after it", nil, []string{sseHeaderName, "AES256", sseHeaderName, ""},
				equals(algorithmKey, "AES256"), accessDenied, accessDenied),
			Entry("no algorithm in a name no gateway gives a meaning", nil, []string{sseOtherHeader, "AES256"},
				null(algorithmKey), accessDenied, accessDenied),
		)

		// Tentacle's rgw_iam_add_crypt_attrs adds the key and Squid's does not.
		It("shows a CreateMultipartUpload's SSE-C algorithm on Tentacle alone, before its 501", func(ctx SpecContext) {
			rel := cephlink.Release()
			want := accessDenied
			if rel >= denc.Tentacle {
				want = notServed
			}
			w := newWriteWorld(ctx, rel)
			w.setBucketAttrs(ctx, map[string][]byte{op.AttrIAMPolicy: null("s3:x-amz-server-side-encryption-customer-algorithm")})
			rec := askingWrites[1].send(w, op.RouteSigV4Header, w.alice, overTLS, "", sseCAlgorithmHeader, "AES256")
			expectAnswer(ctx, w, askingWrites[1], rec, want, nil, fmt.Sprintf("release %d", rel))
		})

		It("shows a query's algorithm to a PutObject on the routes that sign it alone, and to a CreateMultipartUpload on none", func(ctx SpecContext) {
			rel := cephlink.Release()
			for route, reads := range map[op.AuthRoute]bool{
				op.RouteSigV4Header: true, op.RouteSigV4Query: true, op.RouteAnonymous: true,
				op.RouteSigV2Header: false, op.RouteSigV2Query: false, op.RouteUnknown: false,
			} {
				for i, a := range askingWrites {
					w := newWriteWorld(ctx, rel)
					w.setBucketAttrs(ctx, map[string][]byte{op.AttrIAMPolicy: null(algorithmKey)})
					want := accessDenied
					if reads && i == 0 {
						want = badArgument("")
					}
					rec := a.send(w, route, w.alice, overTLS, "x-amz-server-side-encryption=AES256")
					Expect(answered(rec)).To(Equal(want), "release %d, %s, route %d", rel, a.name, route)
					expectBucketUntouched(ctx, w, a.name)
				}
			}
		})

		It("shows the header's algorithm and not the query's on SigV2", func(ctx SpecContext) {
			rel := cephlink.Release()
			for _, route := range []op.AuthRoute{op.RouteSigV2Header, op.RouteSigV2Query} {
				for value, want := range map[string]writeAnswer{"AES256": badArgument(msgKeyIDMissing), "aws:kms": accessDenied} {
					w := newWriteWorld(ctx, rel)
					w.setBucketAttrs(ctx, map[string][]byte{op.AttrIAMPolicy: equals(algorithmKey, value)})
					rec := askingWrites[0].send(w, route, w.alice, overTLS, "x-amz-server-side-encryption=AES256", sseHeaderName, "aws:kms")
					Expect(answered(rec)).To(Equal(want), "release %d, route %d, a Deny of %s", rel, route, value)
				}
			}
		})
	})

	It("refuses in radosgw's order: the default's names before the ACL's grantees, its algorithm after them and after the size", func(ctx SpecContext) {
		rel := cephlink.Release()
		noUser := []string{"X-Amz-Grant-Read", `id="nobody"`}
		for _, a := range askingWrites {
			w := cryptWorld(ctx, rel, defaultRule("AES256", "", true))
			Expect(answered(a.send(w, op.RouteSigV4Header, w.alice, overTLS, "", noUser...))).To(Equal(mismatch("AES256").answer), "release %d, %s", rel, a.name)
			w = cryptWorld(ctx, rel, []byte{1})
			Expect(answered(a.send(w, op.RouteSigV4Header, w.alice, overTLS, "", noUser...))).To(Equal(badArgument(msgUndecodable)), "release %d, %s", rel, a.name)
			w = cryptWorld(ctx, rel, defaultRule("AES256", "", false))
			Expect(answered(a.send(w, op.RouteSigV4Header, w.alice, overTLS, "", noUser...)).Code).To(Equal("NoSuchKey"), "release %d, %s", rel, a.name)
		}
		w := cryptWorld(ctx, rel, defaultRule("AES256", "", false))
		w.conf["rgw_max_put_size"] = "0"
		Expect(answered(askingWrites[0].send(w, op.RouteSigV4Header, w.alice, overTLS, "")).Code).To(Equal("EntityTooLarge"), "release %d", rel)
		w = cryptWorld(ctx, rel, defaultRule("AES256", "", false))
		w.setBucketInfo(ctx, func(i *meta.BucketInfo) { i.Quota = meta.Quota{MaxSize: -1, MaxObjects: 0, Enabled: true} })
		Expect(answered(askingWrites[0].send(w, op.RouteSigV4Header, w.alice, overTLS, "")).Code).To(Equal("QuotaExceeded"), "release %d", rel)
	})

	// init_processing refuses the storage class and the canned ACL before
	// get_params reads the default, which reads the encryption before the tags,
	// and get_encrypt_filter runs before the checksum request is read.
	It("refuses a PutObject in radosgw's order: its storage class, its canned ACL, its encryption, its tags, then its checksum", func(ctx SpecContext) {
		rel := cephlink.Release()
		why := fmt.Sprintf("release %d", rel)
		for _, a := range askingWrites {
			w := cryptWorld(ctx, rel, []byte{1})
			rec := a.send(w, op.RouteSigV4Header, w.alice, overTLS, "", "X-Amz-Storage-Class", "NOSUCHCLASS")
			expectAnswer(ctx, w, a, rec, badArgument(""), nil, why+", "+a.name)
		}
		put := askingWrites[0]
		w := cryptWorld(ctx, rel, []byte{1})
		w.setBucketAttrs(ctx, map[string][]byte{op.AttrPublicAccess: encodePublicAccess(acl.PublicAccessBlock{BlockPublicACLs: true})})
		expectAnswer(ctx, w, put, put.send(w, op.RouteSigV4Header, w.alice, overTLS, "", "X-Amz-Acl", "public-read"), accessDenied, nil, why)

		w = newWriteWorld(ctx, rel)
		rec := put.send(w, op.RouteSigV4Header, w.alice, overTLS, "", sseContextHeader, "e30=", "X-Amz-Tagging", "a=1&a=2")
		expectAnswer(ctx, w, put, rec, incomplete(sseContextHeader).answer, nil, why)
		rec = put.send(w, op.RouteSigV4Header, w.alice, overTLS, "", sseHeaderName, "aws:kms", "X-Amz-Checksum-Algorithm", "NOSUCHSUM")
		expectAnswer(ctx, w, put, rec, badArgument(msgKeyIDMissing), nil, why)
	})

	It("refuses a CreateMultipartUpload in radosgw's order: its checksum fields, its encryption, then its metadata", func(ctx SpecContext) {
		rel := cephlink.Release()
		w := newWriteWorld(ctx, rel)
		w.conf["rgw_max_attr_name_len"] = "30"
		longName := []string{sseHeaderName, "AES256", "X-Amz-Meta-" + strings.Repeat("n", 40), "v"}
		rec := askingWrites[1].send(w, op.RouteSigV4Header, w.alice, overTLS, "", longName...)
		Expect(answered(rec)).To(Equal(badArgument("")), "release %d", rel)
		rec = askingWrites[1].send(w, op.RouteSigV4Header, w.alice, overTLS, "", longName[2:]...)
		Expect(answered(rec).Code).To(Equal("UnknownError"), "release %d", rel)
		expectBucketUntouched(ctx, w, "metadata")
		if rel < denc.Tentacle {
			return // Squid reads no checksum fields
		}
		w = newWriteWorld(ctx, rel)
		rec = askingWrites[1].send(w, op.RouteSigV4Header, w.alice, overTLS, "", sseHeaderName, "AES256",
			"X-Amz-Checksum-Algorithm", "CRC64NVME", "X-Amz-Checksum-Type", "COMPOSITE")
		Expect(answered(rec).Code).To(Equal("InvalidRequest"))
		expectBucketUntouched(ctx, w, "checksum")
	})

	It("leaves an append to its own refusal, whatever algorithm it names or its bucket's default holds", func(ctx SpecContext) {
		rel := cephlink.Release()
		const target = overTLS + "/plain/new?append&position=0"
		w := cryptWorld(ctx, rel, defaultRule("AES256", "", false))
		Expect(answered(w.sendAll(w.alice, http.MethodPut, target, "x"))).To(Equal(notServed), "release %d", rel)
		Expect(answered(w.sendAll(w.alice, http.MethodPut, target, "x", sseHeaderName, "AES256"))).To(Equal(notServed), "release %d", rel)
		w = cryptWorld(ctx, rel, defaultRule("AES256", "", true))
		Expect(answered(w.sendAll(w.alice, http.MethodPut, target, "x"))).To(Equal(mismatch("AES256").answer), "release %d", rel)
		expectBucketUntouched(ctx, w, "append")
	})
})

// completionNames are the encryptions a completion names below, and
// completionDefaults the defaults of the bucket it completes into.
var (
	completionNames = map[string][]string{
		"AES256": {sseHeaderName, "AES256"}, "aws:kms with a key id": {sseHeaderName, "aws:kms", sseKMSKeyHeader, "k"},
	}
	completionDefaults = map[string][]byte{
		"none": nil, "AES256": defaultRule("AES256", "", false), "aws:kms with a key id": defaultRule("aws:kms", "kid", true),
		"AES256 with a bucket key": defaultRule("AES256", "", true), "undecodable": {1},
	}
)

// A completion takes neither its bucket's default nor get_encryption_defaults'
// refusals, so its 501 for a name with a value is its own.
var _ = Describe("a CompleteMultipartUpload that names an encryption a PutObject would be answered 400 for", cephtest.CheckCluster, func() {
	for _, dflt := range slices.Sorted(maps.Keys(completionDefaults)) {
		It("is 501 with the upload and its part kept, whatever the bucket's default: "+dflt, func(ctx SpecContext) {
			rel, stored := cephlink.Release(), completionDefaults[dflt]
			for name, hdr := range completionNames {
				for _, inQuery := range []bool{false, true} {
					w := newWriteWorld(ctx, rel)
					id := plainUploadWithPart(w)
					if stored != nil {
						w.setBucketAttrs(ctx, map[string][]byte{op.AttrBucketEncryption: stored})
					}
					sent, query := hdr, ""
					if inQuery {
						sent, query = nil, queryNames(hdr, strings.ToLower)
					}
					rec := completePlain(w, op.RouteSigV4Header, id, query, sent...)
					Expect(answered(rec)).To(Equal(notServed), "release %d, %s, a default of %s, in the query %t", rel, name, dflt, inQuery)
					expectNotCompleted(ctx, w, id, rel)
				}
			}
		})
	}

	It("is 403 under a Null Deny without the header, whose key no default fills, and 501 with it", func(ctx SpecContext) {
		rel := cephlink.Release()
		for dflt, stored := range completionDefaults {
			w := newWriteWorld(ctx, rel)
			id := plainUploadWithPart(w)
			attrs := map[string][]byte{op.AttrIAMPolicy: []byte(`{"Version":"2012-10-17","Statement":[{"Effect":"Deny",` +
				`"Principal":{"AWS":["arn:aws:iam:::user/alice"]},"Action":["s3:PutObject"],"Resource":["arn:aws:s3:::plain/*"],` +
				`"Condition":{"Null":{"s3:x-amz-server-side-encryption":"true"}}}]}`)}
			if stored != nil {
				attrs[op.AttrBucketEncryption] = stored
			}
			w.setBucketAttrs(ctx, attrs)
			Expect(answered(completePlain(w, op.RouteSigV4Header, id, ""))).To(Equal(accessDenied), "release %d, a default of %s", rel, dflt)
			for name, hdr := range completionNames {
				Expect(answered(completePlain(w, op.RouteSigV4Header, id, "", hdr...))).To(Equal(notServed), "release %d, %s, a default of %s", rel, name, dflt)
			}
			expectNotCompleted(ctx, w, id, rel)
		}
	})

	It("completes an upload that names nothing, whatever default its bucket has by then", func(ctx SpecContext) {
		rel := cephlink.Release()
		for dflt, stored := range completionDefaults {
			if stored == nil {
				continue
			}
			w := newWriteWorld(ctx, rel)
			id := plainUploadWithPart(w)
			w.setBucketAttrs(ctx, map[string][]byte{op.AttrBucketEncryption: stored})
			rec := completePlain(w, op.RouteSigV4Header, id, "")
			Expect(rec.Code).To(Equal(200), "release %d, a default of %s: %s", rel, dflt, rec.Body.String())
		}
	})
})
