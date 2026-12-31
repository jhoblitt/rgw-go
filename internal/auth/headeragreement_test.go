package auth

import (
	"context"
	"fmt"
	"go/scanner"
	"go/token"
	"io/fs"
	"maps"
	"math/rand/v2"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jhoblitt/rgw-go/internal/acl"
	"github.com/jhoblitt/rgw-go/internal/authz"
	"github.com/jhoblitt/rgw-go/internal/denc"
	"github.com/jhoblitt/rgw-go/internal/meta"
	"github.com/jhoblitt/rgw-go/internal/op"
	"github.com/jhoblitt/rgw-go/internal/policy"
	"github.com/jhoblitt/rgw-go/internal/tags"
)

// heldHeaders are the headers rgw-go reads whose answer a run of white
// space can change, or whose reader takes no run, and one it does not know,
// which stands for a header added later.
var heldHeaders = []string{
	"x-amz-copy-source", "x-amz-tagging", "x-amz-expected-bucket-owner", "x-amz-storage-class",
	"x-amz-grant-read", "x-amz-grant-write", "x-amz-grant-read-acp", "x-amz-grant-write-acp", "x-amz-grant-full-control",
	"x-amz-server-side-encryption-aws-kms-key-id", "x-amz-server-side-encryption-context", "x-amz-server-side-encryption",
	"x-amz-website-redirect-location", "x-amz-acl", "x-amz-metadata-directive", "x-amz-tagging-directive",
	"x-amz-copy-source-range", "x-amz-copy-source-if-match", "x-amz-copy-source-if-none-match", "x-amz-if-match-size",
	"x-amz-delete-if-unmodified-since", "x-amz-object-lock-mode", "x-amz-object-lock-retain-until-date",
	"x-amz-object-lock-legal-hold", "x-amz-bucket-object-lock-enabled", "x-amz-object-ownership",
	"x-amz-bypass-governance-retention", "x-amz-mfa",
	"x-amz-request-payer", "x-amz-object-attributes", "x-amz-max-parts", "x-amz-part-number-marker", "x-amz-checksum-mode",
	"x-amz-checksum-algorithm", "x-amz-sdk-checksum-algorithm", "x-amz-checksum-type", "x-amz-checksum-crc32",
	"x-amz-decoded-content-length", "x-amz-security-token", "x-amz-date", "x-amz-content-sha256",
	"x-amz-server-side-encryption-customer-algorithm", "x-amz-server-side-encryption-customer-key",
	"x-amz-server-side-encryption-customer-key-md5", "x-amz-copy-source-server-side-encryption-customer-algorithm",
	"x-amz-copy-source-server-side-encryption-customer-key", "x-amz-copy-source-server-side-encryption-customer-key-md5",
	"x-amz-metadata", "x-amz-added-later",
	"if-match", "if-none-match", "range", "origin", "access-control-request-method", "x-forwarded-proto", "x-forwarded-for", "referer",
}

// servedHeaders are the headers outside x-amz- rgw-go names in a read of a
// request header and serves with any white space, signed or not.
var servedHeaders = []string{
	"access-control-request-headers", // its reader splits at white space
	"forwarded",                      // read for proto=https, which holds none
	"content-md5",                    // a space leaves the digest, or is refused
	"content-type",                   // stored as sent
	"content-length",                 // net/http's own reading
	"accept",                         // the format of an Admin Ops answer
	"authorization",                  // read for its presence, and not signed
	"date",                           // the verifier's own reading, whose instant the signature covers
	"user-agent",                     // a policy key, as sent (docs/differences.md)
}

// otherAmzNames are the x-amz- names in rgw-go's code that are no request
// header a handler reads.
var otherAmzNames = []string{
	// Response headers.
	"x-amz-abort-date", "x-amz-abort-rule-id", "x-amz-delete-marker", "x-amz-expiration", "x-amz-mp-parts-count",
	"x-amz-replication-status", "x-amz-request-charged", "x-amz-request-id", "x-amz-restore", "x-amz-tagging-count",
	"x-amz-version-id", "x-amz-copy-source-version-id",
	// Query parameters.
	"x-amz-algorithm", "x-amz-credential", "x-amz-expires", "x-amz-signature", "x-amz-signedheaders",
	// A line of an aws-chunked trailer section, and prefixes of names.
	"x-amz-trailer-signature", "x-amz-grant", "x-amz-server-side-en", "x-amz-copy-source-server-side-encryption",
}

// dateHeaders are the exempt headers op.ParseHTTPTime reads.
var dateHeaders = []string{
	"if-modified-since", "if-unmodified-since",
	"x-amz-copy-source-if-modified-since", "x-amz-copy-source-if-unmodified-since", "x-amz-if-match-last-modified-time",
}

// headerFragments build a copy source, a tag set and a grant around runs of
// white space, and an escape that spells one.
var headerFragments = []string{" ", "\t", "\v", "a", "/b/k", "=", "&", ",", "id=", "%20"}

// anyGrantee resolves every id and address to an owner of that name.
type anyGrantee struct{}

func (anyGrantee) OwnerByEmail(_ context.Context, email string) (acl.Owner, error) {
	return acl.Owner{ID: meta.ParseOwner(email), DisplayName: email}, nil
}

func (anyGrantee) DisplayName(_ context.Context, id meta.Owner) (string, error) {
	return id.String(), nil
}

// headerReading is what a request's x-amz- header values give its readers:
// the value op.HeaderValue answers, the copy source's bucket, the tag set, the
// ACL the grants build, and the policy environment of a write and of an ACL's
// check on each release.
type headerReading struct {
	Value, Bucket string
	Sent          bool
	Tags          tags.Set
	ACL           acl.Policy
	Errs          [2]string
	Envs          []policy.Env
}

func readHeader(ctx context.Context, h http.Header, name string) headerReading {
	var r headerReading
	r.Value, r.Sent = op.HeaderValue(h, name)
	value := func(name string) string { v, _ := op.HeaderValue(h, name); return v }
	r.Bucket, _ = op.CopySourceBucket(value("x-amz-copy-source"))
	set, err := tags.ParseHeader(value("x-amz-tagging"), tags.MaxObjectTags)
	r.Tags, r.Errs[0] = set, fmt.Sprint(err)
	r.ACL, err = acl.FromHeaders(ctx, anyGrantee{}, acl.Owner{}, acl.GrantHeaders{
		Read: value("x-amz-grant-read"), Write: value("x-amz-grant-write"), ReadACP: value("x-amz-grant-read-acp"),
		WriteACP: value("x-amz-grant-write-acp"), FullControl: value("x-amz-grant-full-control"),
	})
	r.Errs[1] = fmt.Sprint(err)
	for _, rel := range []denc.Release{denc.Squid, denc.Tentacle} {
		req := &op.Request{
			Method: http.MethodPut, Header: h, Time: signingTime, AuthRoute: op.RouteSigV4Header,
			Bucket: "b", Object: meta.ObjKey{Name: "k"},
		}
		for _, a := range []policy.Action{policy.S3PutObject, policy.S3PutObjectAcl} {
			r.Envs = append(r.Envs, authz.BuildEnv(authz.Config{Release: rel, Now: func() time.Time { return signingTime }}, req, a))
		}
	}
	return r
}

// headerAgreement holds the requests the verifier admits to one reading for
// each canonical text of their headers.
type headerAgreement struct {
	first             map[string]http.Header
	admitted, matched int
}

func (a *headerAgreement) show(ctx context.Context, name string, values ...string) {
	GinkgoHelper()
	req := httptest.NewRequestWithContext(ctx, http.MethodPut, "http://s3.example.com/b/k", nil)
	for _, v := range values {
		req.Header.Add(name, v)
	}
	signed := "host;" + name
	text, err := canonicalHeadersV4(newRequestView(req), signed, false, "")
	if err != nil {
		Expect(err).To(MatchError(op.ErrInvalidArgument), "%s: %q", name, values)
		return
	}
	a.admitted++
	first, seen := a.first[text]
	if !seen {
		a.first[text] = req.Header
		return
	}
	a.matched++
	if got, want := readHeader(ctx, req.Header, name), readHeader(ctx, first, name); !reflect.DeepEqual(got, want) {
		Fail(fmt.Sprintf("one signature covers %q and %q (canonical headers %q), read as %+v and as %+v", first, req.Header, text, want, got))
	}
}

// sourceFiles gives each the text of every Go file of rgw-go but its tests.
func sourceFiles(each func(src []byte)) {
	GinkgoHelper()
	Expect(filepath.WalkDir("..", func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() || !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
			return err
		}
		src, err := os.ReadFile(path) //nolint:gosec // the module's own source
		if err == nil {
			each(src)
		}
		return err
	})).To(Succeed())
}

// headersReadInCode are the names outside x-amz-, in lower case, that
// rgw-go's code passes to a reader of one request header.
func headersReadInCode() []string {
	read := regexp.MustCompile(`\b(?:HeaderValue|headerPtr|header|hasHeader|Header\.Get|Header\.Values)\((?:[^"()]*, ?)?"([A-Za-z][A-Za-z0-9-]*)"\)`)
	found := map[string]bool{}
	sourceFiles(func(src []byte) {
		for _, m := range read.FindAllSubmatch(src, -1) {
			if name := asciiLower(string(m[1])); !strings.HasPrefix(name, "x-amz-") {
				found[name] = true
			}
		}
	})
	return slices.Sorted(maps.Keys(found))
}

// amzNamesInCode are the string constants in rgw-go's code, tests aside, that
// spell a whole x-amz- name, in lower case. A name built from parts is not
// among them.
func amzNamesInCode() []string {
	name := regexp.MustCompile("^x-amz-[a-z0-9-]*[a-z0-9]$")
	found := map[string]bool{}
	sourceFiles(func(src []byte) {
		var sc scanner.Scanner
		sc.Init(token.NewFileSet().AddFile("", -1, len(src)), src, nil, 0)
		for {
			_, tok, lit := sc.Scan()
			if tok == token.EOF {
				return
			}
			if tok != token.STRING {
				continue
			}
			if v, err := strconv.Unquote(lit); err == nil && name.MatchString(asciiLower(v)) {
				found[asciiLower(v)] = true
			}
		}
	})
	return slices.Sorted(maps.Keys(found))
}

var _ = Describe("SigV4's canonical headers and the header readers", func() {
	It("have every x-amz- name in rgw-go's code listed here, held, exempt or no request header", func() {
		names := amzNamesInCode()
		Expect(names).To(ContainElements("x-amz-copy-source", "x-amz-server-side-encryption-customer-key-md5"))
		listed := slices.Concat(heldHeaders, dateHeaders, otherAmzNames, []string{trailerListHeader})
		for _, name := range names {
			Expect(listed).To(ContainElement(name), "a request header is held to the rule: list it in heldHeaders, or exempt it with its reason")
		}
	})

	It("have every header outside x-amz- that rgw-go's code reads by name listed here, held or served", func() {
		names := headersReadInCode()
		Expect(names).To(ContainElements("if-none-match", "range", "origin", "referer"))
		listed := slices.Concat(heldHeaders, dateHeaders, servedHeaders)
		for _, name := range names {
			Expect(listed).To(ContainElement(name), "say whether a run in it changes a decision")
		}
	})

	It("let no run take a signed Referer past a Deny on aws:Referer, as one takes a User-Agent past aws:UserAgent", func(ctx SpecContext) {
		for _, rel := range []denc.Release{denc.Squid, denc.Tentacle} {
			for name, key := range map[string]string{"referer": "aws:Referer", "user-agent": "aws:UserAgent"} {
				p, err := policy.Parse(fmt.Sprintf(`{"Version": "2012-10-17", "Statement": [{"Effect": "Deny", "Principal": "*",
					"Action": "s3:PutObject", "Resource": "arn:aws:s3:::b/*", "Condition": {"StringEquals": {%q: "a b"}}}]}`, key),
					policy.ParseOptions{Release: rel})
				Expect(err).NotTo(HaveOccurred())
				res, ok := policy.ParseARN("arn:aws:s3:::b/k", false)
				Expect(ok).To(BeTrue())
				for sent, want := range map[string]policy.Effect{"a b": policy.Deny, "a  b": policy.Pass, "a b ": policy.Pass} {
					req := httptest.NewRequestWithContext(ctx, http.MethodPut, "http://s3.example.com/b/k", nil)
					req.Header.Set(name, sent)
					text, err := canonicalHeadersV4(newRequestView(req), "host;"+name, false, "")
					if name == "referer" && want == policy.Pass {
						Expect(err).To(MatchError(op.ErrInvalidArgument), "%s %s: %q", rel, name, sent)
					} else {
						Expect(err).NotTo(HaveOccurred(), "%s %s: %q", rel, name, sent)
						Expect(text).To(Equal("host:s3.example.com\n"+name+":a b\n"), "one signature")
					}
					env := authz.BuildEnv(authz.Config{Release: rel, Now: func() time.Time { return signingTime }}, &op.Request{
						Method: http.MethodPut, Header: req.Header, Time: signingTime, AuthRoute: op.RouteSigV4Header,
						Bucket: "b", Object: meta.ObjKey{Name: "k"},
					}, policy.S3PutObject)
					Expect(p.Eval(env, nil, policy.S3PutObject, &res, policy.SemanticsFor(rel))).To(Equal(want), "%s %s: %q", rel, name, sent)
				}
			}
		}
	})

	It("read every admitted value of a held header alike, whatever else has its signature", func(ctx SpecContext) {
		for _, name := range heldHeaders {
			a := &headerAgreement{first: map[string]http.Header{}}
			a.show(ctx, name) // none sent
			sequences(headerFragments, "", 3, func(v string) {
				a.show(ctx, name, v)
				// The canonical headers and every reader take the last instance.
				a.show(ctx, name, "id=other", v)
			})
			Expect(a.admitted).To(BeNumerically(">", 1000), "%s: admitted", name)
			Expect(a.matched).To(BeNumerically(">", 500), "%s: readings compared", name)
		}
	})

	It("refuse exactly the values of a held header whose canonical form is another value", func(ctx SpecContext) {
		sequences(headerFragments, "", 4, func(v string) {
			Expect(foldedInSignature("x-amz-copy-source", v)).To(Equal(collapseSpace(v) != v), "%q", v)
			Expect(foldedInSignature("if-none-match", v)).To(Equal(collapseSpace(v) != v), "%q", v)
			Expect(foldedInSignature("x-goog-copy-source", v)).To(BeFalse(), "%q", v)
			Expect(foldedInSignature("cache-control", v)).To(BeFalse(), "%q", v)
			Expect(foldedInSignature("x-amz-meta-a", v)).To(BeFalse(), "%q", v)
			Expect(foldedInSignature("x-amz-trailer", v)).To(BeFalse(), "%q", v)
		})
	})

	It("refuse an unsigned header before they judge a run, and judge none that rgw_sigv4_insecure lets go unsigned", func(ctx SpecContext) {
		text := func(signed string, insecure bool, hdr ...string) (string, error) {
			req := httptest.NewRequestWithContext(ctx, http.MethodPut, "http://s3.example.com/b/k", nil)
			for i := 0; i < len(hdr); i += 2 {
				req.Header.Set(hdr[i], hdr[i+1])
			}
			return canonicalHeadersV4(newRequestView(req), signed, insecure, "")
		}
		_, err := text("host;x-amz-tagging", false, "X-Amz-Tagging", "a  b", "X-Amz-Acl", "private")
		Expect(err).To(MatchError(op.ErrAccessDenied))
		got, err := text("host", true, "X-Amz-Tagging", "a  b")
		Expect(err).NotTo(HaveOccurred())
		Expect(got).To(Equal("host:s3.example.com\n"))
		_, err = text("host;X-Amz-Tagging", true, "X-Amz-Tagging", "a  b")
		Expect(err).To(MatchError(op.ErrInvalidArgument), "a token in capitals names the header too")
	})

	// respace is v with white space put in, or made longer, at random.
	respace := func(rng *rand.Rand, v string) string {
		var b strings.Builder
		for i := range len(v) {
			if isSpace(v[i]) || rng.IntN(8) == 0 {
				for range rng.IntN(3) {
					b.WriteByte(" \t\v"[rng.IntN(3)])
				}
			}
			b.WriteByte(v[i])
		}
		for range rng.IntN(3) {
			b.WriteByte(" \t"[rng.IntN(2)])
		}
		return b.String()
	}

	It("read an exempt date and its canonical form as one instant", func() {
		rng := rand.New(rand.NewPCG(uint64(GinkgoRandomSeed()), 51)) //nolint:gosec // a generator replayed from the suite's seed
		dates := []string{
			"Sun Nov  6 08:49:37 1994", "Sunday, 06-Nov-94 08:49:37 GMT", "Sun, 06 Nov 1994 08:49:37 GMT", "Sun, 06 Nov 1994 08:49:37 +0100",
			"1994-11-06T08:49:37Z", "1994-11-06 08:49:37", "1994-11-06T08:49:37. 5Z", "1994-11-06T08:49:37.  4294967295Z",
		}
		type reading struct {
			at  string
			bad bool
		}
		read := func(v string) reading {
			t, err := op.ParseHTTPTime(v)
			return reading{t.String(), err != nil}
		}
		exempt, parsed := 0, 0
		for range 40000 {
			v := respace(rng, dates[rng.IntN(len(dates))])
			for _, name := range dateHeaders {
				if collapseSpace(v) == v || foldedInSignature(name, v) {
					continue
				}
				exempt++
				got := read(v)
				if !got.bad {
					parsed++
				}
				Expect(got).To(Equal(read(collapseSpace(v))), "%s: %q", name, v)
			}
		}
		Expect(exempt).To(BeNumerically(">", 10000), "exempt values with a run")
		Expect(parsed).To(BeNumerically(">", 1000), "of them, dates")
	})

	It("hold a date in ISO 8601 form to the rule, as its reader scales a fraction by the white space in it", func() {
		one, err := op.ParseHTTPTime("1994-11-06T08:49:37. 4294967295Z")
		Expect(err).NotTo(HaveOccurred())
		two, err := op.ParseHTTPTime("1994-11-06T08:49:37.   4294967295Z")
		Expect(err).NotTo(HaveOccurred())
		short, err := op.ParseHTTPTime("1994-11-06T08:49:37. 5Z")
		Expect(err).NotTo(HaveOccurred())
		long, err := op.ParseHTTPTime("1994-11-06T08:49:37.  5Z")
		Expect(err).NotTo(HaveOccurred())
		Expect(one).To(Equal(two), "past nine bytes the scale is one")
		Expect(short).NotTo(Equal(long))
		for _, name := range dateHeaders {
			Expect(foldedInSignature(name, "1994-11-06T08:49:37.  5Z")).To(BeTrue(), name)
			Expect(foldedInSignature(name, "Sun Nov  6 08:49:37 1994")).To(BeFalse(), name)
		}
	})

	It("read an exempt trailer list and its canonical form as one list of names", func() {
		runs := 0
		sequences([]string{" ", "\t", ",", "x-amz-checksum-", "crc32"}, "", 6, func(v string) {
			if collapseSpace(v) == v || strings.ContainsAny(v, "\v") {
				return
			}
			runs++
			got, err := op.TrailerNames([]string{v})
			Expect(err).NotTo(HaveOccurred())
			want, err := op.TrailerNames([]string{collapseSpace(v)})
			Expect(err).NotTo(HaveOccurred())
			// A run inside a name stays in it, and no name holding white
			// space is a checksum's.
			for i, name := range got {
				got[i] = collapseSpace(name)
			}
			Expect(slices.Equal(got, want)).To(BeTrue(), "%q: %q and %q", v, got, want)
		})
		Expect(runs).To(BeNumerically(">", 1000))
	})
})
