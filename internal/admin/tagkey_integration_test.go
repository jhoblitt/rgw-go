//go:build integration

package admin_test

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"

	"github.com/aws/aws-sdk-go-v2/aws"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jhoblitt/rgw-go/internal/cephconf"
	"github.com/jhoblitt/rgw-go/internal/cli"
	"github.com/jhoblitt/rgw-go/internal/denc"
	"github.com/jhoblitt/rgw-go/internal/meta"
	"github.com/jhoblitt/rgw-go/internal/op"
	"github.com/jhoblitt/rgw-go/internal/tags"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephlink"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephsite"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephtest"
	"github.com/jhoblitt/rgw-go/internal/testutil/rgwpause"
	"github.com/jhoblitt/rgw-go/internal/testutil/signtest"
)

// tagKeyFormats are the formats of the admin bucket stats, each with what
// comes before a bucket's tag set in it and what comes after, whose
// read_tracker Tentacle alone writes. The rest of the stats holds ids, times
// and versions, which differ from run to run, so the specs compare the tag set.
var tagKeyFormats = []struct {
	name, before string
	after        *regexp.Regexp
}{
	{"json", `"tagset":`, regexp.MustCompile(`(,"read_tracker":\d+)?\}$`)},
	{"xml", `<tagset>`, regexp.MustCompile(`(<read_tracker>\d+</read_tracker>)?</stats>$`)},
	{"html", `<tagset>`, regexp.MustCompile(`(<li>read_tracker: \d+</li>)?</stats>$`)},
}

// tagSetOf is what doc, the bucket stats in the format i of tagKeyFormats,
// writes for the tag set, from its opening to its end, or all of doc when it
// is not of that form.
func tagSetOf(i int, doc string) string {
	f := tagKeyFormats[i]
	start, end := strings.Index(doc, f.before), f.after.FindStringIndex(doc)
	if start < 0 || end == nil || end[0] < start {
		return doc
	}
	return doc[start:end[0]]
}

// tagKeyGateway is a gateway on the spec's site.
type tagKeyGateway struct{ name, url string }

// send sends the request, signed as user, and is the answer's status and body.
func (g tagKeyGateway) send(ctx context.Context, user, method, target, body string) (int, string) {
	GinkgoHelper()
	req, err := http.NewRequestWithContext(ctx, method, g.url+target, strings.NewReader(body))
	Expect(err).NotTo(HaveOccurred())
	const unsigned = "UNSIGNED-PAYLOAD"
	req.Header.Set("X-Amz-Content-Sha256", unsigned)
	Expect(signtest.Sign(ctx, req, aws.Credentials{AccessKeyID: user, SecretAccessKey: "secret"}, unsigned, "us-east-1")).To(Succeed())
	res, err := http.DefaultClient.Do(req)
	Expect(err).NotTo(HaveOccurred())
	defer res.Body.Close() //nolint:errcheck // read to its end below
	answer, err := io.ReadAll(res.Body)
	Expect(err).NotTo(HaveOccurred())
	GinkgoWriter.Printf("%s: %s %s %q as %s: %d %q\n", g.name, method, target, body, user, res.StatusCode, answer)
	return res.StatusCode, string(answer)
}

// ok is send of a request that must succeed.
func (g tagKeyGateway) ok(ctx context.Context, user, method, target, body string) string {
	GinkgoHelper()
	status, answer := g.send(ctx, user, method, target, body)
	Expect(status).To(BeElementOf(http.StatusOK, http.StatusNoContent), "%s's %s %s: %s", g.name, method, target, answer)
	return answer
}

// tagging is a PutBucketTagging document of one tag, whose key is written as
// key is.
func tagging(key string) string {
	return "<Tagging><TagSet><Tag><Key>" + key + "</Key><Value>v</Value></Tag></TagSet></Tagging>"
}

// encodeTag is the attribute that holds the one tag of key.
func encodeTag(key string) []byte {
	e := denc.NewEncoder()
	tags.Set{Tags: []tags.Tag{{Key: key, Value: "v"}}}.Encode(e, cephlink.Release())
	return e.Bytes()
}

// radosgw writes a tag's key as it is, and rgw-go escapes it
// (docs/differences.md, "A member's name is escaped in JSON and an element's
// is an XML name"; docs/ceph-upstream-bugs.md, "radosgw writes a bucket tag's
// key as a member name, unescaped, in the admin bucket stats").
var _ = Describe("a bucket tag's key in the admin bucket stats, beside a radosgw on the same site", cephtest.CheckCluster, func() {
	var (
		store    *cephsite.Store
		gateways []tagKeyGateway
	)
	BeforeEach(func(ctx SpecContext) {
		store = cephsite.New(ctx, cephsite.Config{})
		for id, caps := range map[string]string{"alice": "", "admin": "buckets=read;metadata=*"} {
			info := meta.NewUserInfo()
			info.UserID, info.DisplayName = meta.UserID{ID: id}, id
			info.AccessKeys = map[string]meta.AccessKey{id: {Secret: "secret", Active: true}}
			if caps != "" {
				Expect(info.Caps.AddString(caps)).To(Succeed())
			}
			store.AddUser(info)
		}
		gw, err := cli.NewGateway(cephconf.NewOptions(cephlink.Cluster()), store.Store, 4107, op.NopMetrics{})
		Expect(err).NotTo(HaveOccurred())
		mux := http.NewServeMux()
		mux.Handle("/", gw.S3Handler())
		mux.Handle("/admin/", gw.AdminHandler("admin"))
		srv := httptest.NewServer(mux)
		DeferCleanup(srv.Close)
		gateways = []tagKeyGateway{{"rgw-go", srv.URL}, {"radosgw", rgwpause.Start(ctx, store).URL}}
		for _, g := range gateways {
			g.ok(ctx, "alice", http.MethodPut, "/by-"+g.name, "")
		}
	})

	stored := func(ctx context.Context, bucket string) []byte {
		GinkgoHelper()
		rec, err := store.GetBucketUncached(ctx, "", bucket)
		Expect(err).NotTo(HaveOccurred())
		return rec.Attrs[tags.Attr]
	}

	DescribeTable("is escaped by rgw-go in every format, whichever gateway stored it, and written as it is by radosgw",
		func(ctx SpecContext, key string, put func(ctx context.Context, g tagKeyGateway, bucket, key string),
			rgwGo, radosgw [3]string, // in tagKeyFormats' order, radosgw's the same on both releases
		) {
			for _, by := range gateways {
				bucket := "by-" + by.name
				put(ctx, by, bucket, key)
				Expect(stored(ctx, bucket)).To(Equal(encodeTag(key)), "what %s stored", by.name)
				for i, f := range tagKeyFormats {
					what := f.name + " of the tags " + by.name + " stored, on " + cephlink.Release().String()
					target := "/admin/bucket?bucket=" + bucket + "&format=" + f.name
					doc := gateways[0].ok(ctx, "admin", http.MethodGet, target, "")
					Expect(tagSetOf(i, doc)).To(Equal(rgwGo[i]), what)
					if f.name == "json" {
						var read struct {
							Owner  string            `json:"owner"`
							Tagset map[string]string `json:"tagset"`
						}
						Expect(json.Unmarshal([]byte(doc), &read)).To(Succeed(), what)
						Expect(read.Owner).To(Equal("alice"), what)
						Expect(read.Tagset).To(HaveLen(1), what)
					} else {
						Expect(xmlElements(doc)).NotTo(BeEmpty(), what)
					}

					doc = gateways[1].ok(ctx, "admin", http.MethodGet, target, "")
					Expect(tagSetOf(i, doc)).To(Equal(radosgw[i]), "radosgw's %s: its entry in docs/ceph-upstream-bugs.md needs a new look", what)
				}
			}
		},
		Entry("markup's own bytes and a tab, by PutBucketTagging", "k<&\"\tz", putTagsOverS3,
			[3]string{
				`"tagset":{"k<&\"\tz":"v"}`,
				`<tagset><_escaped name="k%3C%26%22%09z">v</_escaped></tagset>`,
				"<tagset><li>k&lt;&amp;&quot;\tz: v</li></tagset>",
			}, [3]string{
				"\"tagset\":{\"k<&\"\tz\":\"v\"}",
				"<tagset><k<&\"\tz>v</k<&\"\tz></tagset>",
				"<tagset><li>k<&\"\tz: v</li></tagset>",
			}),
		// radosgw's JSON and XML of this key parse, and hold a second owner. In
		// the XML the element's end tag ends the comment its start tag opens.
		Entry("a key that ends the tag set and adds an owner, by PutBucketTagging",
			`!--></tagset><owner>mallory</owner><tagset>":""},"owner":"mallory","b":{"c`, putTagsOverS3,
			[3]string{
				`"tagset":{"!--></tagset><owner>mallory</owner><tagset>\":\"\"},\"owner\":\"mallory\",\"b\":{\"c":"v"}`,
				`<tagset><_escaped name="%21--%3E%3C%2Ftagset%3E%3Cowner%3Emallory%3C%2Fowner%3E%3Ctagset%3E%22%3A%22%22%7D%2C%22owner%22%3A%22mallory%22%2C%22b%22%3A%7B%22c">v</_escaped></tagset>`,
				`<tagset><li>!--&gt;&lt;/tagset&gt;&lt;owner&gt;mallory&lt;/owner&gt;&lt;tagset&gt;&quot;:&quot;&quot;},&quot;owner&quot;:&quot;mallory&quot;,&quot;b&quot;:{&quot;c: v</li></tagset>`,
			}, [3]string{
				`"tagset":{"!--></tagset><owner>mallory</owner><tagset>":""},"owner":"mallory","b":{"c":"v"}`,
				`<tagset><!--></tagset><owner>mallory</owner><tagset>":""},"owner":"mallory","b":{"c>v` +
					`</!--></tagset><owner>mallory</owner><tagset>":""},"owner":"mallory","b":{"c></tagset>`,
				`<tagset><li>!--></tagset><owner>mallory</owner><tagset>":""},"owner":"mallory","b":{"c: v</li></tagset>`,
			}),
		Entry("bytes no PutBucketTagging carries, by a put of the bucket instance's metadata", "k<&\"\x01\xffz",
			func(ctx context.Context, g tagKeyGateway, bucket, key string) {
				// v20.2.4's radosgw aborts on such a put over an instance that
				// there is (docs/ceph-upstream-bugs.md).
				if cephlink.Release() == denc.Tentacle {
					g = gateways[0]
				}
				putTagsAsMetadata(ctx, g, bucket, key)
			},
			[3]string{
				`"tagset":{"k<&\"\u0001` + "\ufffd" + `FFz":"v"}`,
				`<tagset><_escaped name="k%3C%26%22%01%FFz">v</_escaped></tagset>`,
				"<tagset><li>k&lt;&amp;&quot;\ufffd01\ufffdFFz: v</li></tagset>",
			}, [3]string{
				"\"tagset\":{\"k<&\"\x01\xffz\":\"v\"}",
				"<tagset><k<&\"\x01\xffz>v</k<&\"\x01\xffz></tagset>",
				"<tagset><li>k<&\"\x01\xffz: v</li></tagset>",
			}),
	)

	DescribeTable("is refused by both gateways' PutBucketTagging for bytes XML does not carry",
		func(ctx SpecContext, key string) {
			for _, g := range gateways {
				status, answer := g.send(ctx, "alice", http.MethodPut, "/by-"+g.name+"?tagging", tagging(key))
				Expect(status).To(Equal(http.StatusBadRequest), g.name)
				Expect(answer).To(ContainSubstring("<Code>MalformedXML</Code>"), g.name)
				Expect(stored(ctx, "by-"+g.name)).To(BeNil(), g.name)
			}
		},
		Entry("a control byte", "k\x01z"),
		Entry("a reference to one", "k&#x1;z"),
		Entry("a byte that is not UTF-8", "k\xffz"),
	)
})

// putTagsOverS3 stores a tag of key, whose every byte is a character of
// XML's, by PutBucketTagging.
func putTagsOverS3(ctx context.Context, g tagKeyGateway, bucket, key string) {
	GinkgoHelper()
	escaped := strings.NewReplacer("&", "&amp;", "<", "&lt;", ">", "&gt;", `"`, "&quot;", "\t", "&#x9;").Replace(key)
	g.ok(ctx, "alice", http.MethodPut, "/"+bucket+"?tagging", tagging(escaped))
}

// putTagsAsMetadata stores a tag of key by a put of the bucket instance's
// metadata, which takes any bytes in an attribute.
func putTagsAsMetadata(ctx context.Context, g tagKeyGateway, bucket, key string) {
	GinkgoHelper()
	var stats struct {
		ID string `json:"id"`
	}
	Expect(json.Unmarshal([]byte(g.ok(ctx, "admin", http.MethodGet, "/admin/bucket?bucket="+bucket, "")), &stats)).To(Succeed())
	target := "/admin/metadata/bucket.instance?key=" + bucket + ":" + stats.ID
	d := json.NewDecoder(strings.NewReader(g.ok(ctx, "admin", http.MethodGet, target, "")))
	d.UseNumber()
	var entry map[string]any
	Expect(d.Decode(&entry)).To(Succeed())
	data, ok := entry["data"].(map[string]any)
	Expect(ok).To(BeTrue(), "%s's data: %v", g.name, entry)
	attrs, ok := data["attrs"].([]any)
	Expect(ok).To(BeTrue(), "%s's attrs: %v", g.name, data)
	data["attrs"] = append(attrs, map[string]any{"key": tags.Attr, "val": base64.StdEncoding.EncodeToString(encodeTag(key))})
	body, err := json.Marshal(entry)
	Expect(err).NotTo(HaveOccurred())
	g.ok(ctx, "admin", http.MethodPut, target, string(body))
}
