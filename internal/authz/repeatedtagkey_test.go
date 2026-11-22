package authz_test

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jhoblitt/rgw-go/internal/denc"
	"github.com/jhoblitt/rgw-go/internal/meta"
	"github.com/jhoblitt/rgw-go/internal/op"
	"github.com/jhoblitt/rgw-go/internal/s3"
	"github.com/jhoblitt/rgw-go/internal/tags"
)

// errorCodeRE finds an S3 error document's Code.
var errorCodeRE = regexp.MustCompile(`<Code>([^<]*)</Code>`)

// A tag set that names a key twice: radosgw takes it, adds the key to the
// environment once with several values, and its typed condition operators
// read one of them, Squid's the value added last and Tentacle's the first.
// Amazon S3 refuses such a set, and rgw-go refuses it on every write that
// stores one: a header before the write is authorized, a body once it is.
var _ = Describe("a tag set that names a key twice", func() {
	for _, rel := range []struct {
		name    string
		release denc.Release
	}{{"Squid", denc.Squid}, {"Tentacle", denc.Tentacle}} {
		Describe("on "+rel.name, func() {
			const (
				setTags  = "X-Amz-Tagging"
				levelKey = "s3:RequestObjectTag/level"
				// eight is eight tags that come before level's two.
				eight = "a=1&b=1&c=1&d=1&e=1&f=1&g=1&h=1&"
			)
			var (
				f   *fixture
				who op.Identity
				h   *s3.Handler
			)
			numeric := func(effect, action, key, resource string) string {
				return stmt(effect, `"*"`, action, resource, `{"NumericGreaterThan": {"`+key+`": "5"}}`)
			}
			allowAll := func() op.Identity {
				return withUserPolicy(accountIdentity(ownAcct, "u1", meta.IdentityRGW), doc(policyStmt("Allow", "Action", "*", "s3:*")))
			}
			BeforeEach(func() {
				f = newFixture(rel.release)
				for _, id := range []string{"alice", "bob"} {
					f.store.AddUser(meta.UserInfo{UserID: meta.UserID{ID: id}, DisplayName: id, OpMask: op.OpTypeAll})
				}
				f.store.AddAccount(meta.AccountInfo{ID: ownAcct, Name: "own"})
				env := &op.Env{
					Zone: f.store, Users: f.store, Accounts: f.store, Buckets: f.store, Objects: f.store, Multipart: f.store,
					Stats: f.store, Usage: f.store, Metadata: f.store, Metrics: op.NopMetrics{},
					Authz: f.eval,
					Now:   func() time.Time { return time.Unix(0x68d7a1b2, 0) }, HostID: "4155-z-zg",
				}
				as := s3.AuthenticatorFunc(func(context.Context, *http.Request, op.PayloadForms) (*op.AuthResult, error) {
					return &op.AuthResult{Identity: who}, nil
				})
				h = s3.NewHandler(env, as, s3.Config{TransIDSuffix: "-4155-z", ServerHeader: "Ceph Object Gateway"})
				who = allowAll()
				f.setPolicy("acctbkt", doc(numeric("Deny", "s3:PutObject", levelKey, "arn:aws:s3:::*")))
			})

			// body is a Tagging document holding the key, value pairs kv.
			body := func(kv ...string) string {
				var b strings.Builder
				b.WriteString("<Tagging><TagSet>")
				for i := 0; i+1 < len(kv); i += 2 {
					b.WriteString("<Tag><Key>" + kv[i] + "</Key><Value>" + kv[i+1] + "</Value></Tag>")
				}
				b.WriteString("</TagSet></Tagging>")
				return b.String()
			}
			// send serves one request and returns its status and its error
			// document's Code, "" for none.
			send := func(ctx context.Context, method, target, body string, hdr ...string) (int, string) {
				GinkgoHelper()
				var rd io.Reader
				if body != "" {
					rd = strings.NewReader(body)
				}
				req := httptest.NewRequestWithContext(ctx, method, target, rd)
				for i := 0; i+1 < len(hdr); i += 2 {
					req.Header.Add(hdr[i], hdr[i+1])
				}
				rec := httptest.NewRecorder()
				h.ServeHTTP(rec, req)
				code := ""
				if m := errorCodeRE.FindStringSubmatch(rec.Body.String()); m != nil {
					code = m[1]
				}
				return rec.Code, code
			}
			// writes sends each of PutObject, a CopyObject of acctbkt's o that
			// replaces its metadata, and a CreateMultipartUpload, of k into
			// bucket with hdr, and returns each one's status and error code.
			writes := func(ctx context.Context, bucket string, hdr ...string) map[string][2]any {
				GinkgoHelper()
				got := map[string][2]any{}
				status, code := send(ctx, http.MethodPut, "/"+bucket+"/k", "x", hdr...)
				got["PutObject"] = [2]any{status, code}
				status, code = send(ctx, http.MethodPut, "/"+bucket+"/k", "",
					append(hdr, "X-Amz-Copy-Source", "/acctbkt/o", "X-Amz-Metadata-Directive", "REPLACE")...)
				got["CopyObject"] = [2]any{status, code}
				status, code = send(ctx, http.MethodPost, "/"+bucket+"/k?uploads", "", hdr...)
				got["CreateMultipartUpload"] = [2]any{status, code}
				return got
			}
			// stored is k's tag set in acctbkt, and whether k exists.
			stored := func(ctx context.Context, key string) (tags.Set, bool) {
				GinkgoHelper()
				st, err := f.store.StatObject(ctx, f.record("", "acctbkt"), meta.ObjKey{Name: key})
				Expect(err).NotTo(HaveOccurred())
				if !st.Exists {
					return tags.Set{}, false
				}
				d := denc.NewDecoder(st.Attrs[tags.Attr])
				set := tags.Decode(d)
				Expect(d.Err()).NotTo(HaveOccurred())
				return set, true
			}
			uploads := func(ctx context.Context) []op.Upload {
				GinkgoHelper()
				res, err := f.store.ListUploads(ctx, f.record("", "acctbkt"), op.ListUploadsParams{MaxUploads: 1000})
				Expect(err).NotTo(HaveOccurred())
				return res.Uploads
			}

			It("refuses it on the three writes with 400 InvalidArgument, storing nothing and leaving no upload", func(ctx SpecContext) {
				for _, hdr := range []string{"level=9&level=1", "level=1&level=9", eight + "level=1&level=9", "level=1&lev%65l=9"} {
					for name, got := range writes(ctx, "acctbkt", setTags, hdr) {
						Expect(got).To(Equal([2]any{http.StatusBadRequest, "InvalidArgument"}), "%s %q", name, hdr)
					}
					_, exists := stored(ctx, "k")
					Expect(exists).To(BeFalse(), "%q stored nothing", hdr)
					Expect(uploads(ctx)).To(BeEmpty(), "%q left no upload", hdr)
				}
			})

			It("judges a header naming the key once as before", func(ctx SpecContext) {
				for name, got := range writes(ctx, "acctbkt", setTags, "level=9") {
					Expect(got).To(Equal([2]any{http.StatusForbidden, "AccessDenied"}), "%s level=9", name)
				}
				for name, got := range writes(ctx, "acctbkt", setTags, "level=1") {
					Expect(got[0]).To(Equal(http.StatusOK), "%s level=1", name)
				}
				set, _ := stored(ctx, "k")
				Expect(set.Tags).To(Equal([]tags.Tag{{Key: "level", Value: "1"}}))
			})

			It("refuses it before the requester is authorized, after the bucket is loaded", func(ctx SpecContext) {
				who = bob()
				for name, got := range writes(ctx, "acctbkt", setTags, "level=1&level=9") {
					Expect(got).To(Equal([2]any{http.StatusBadRequest, "InvalidArgument"}), "%s by a requester the bucket refuses", name)
				}
				for name, got := range writes(ctx, "acctbkt", setTags, "level=1") {
					Expect(got).To(Equal([2]any{http.StatusForbidden, "AccessDenied"}), "%s naming the key once", name)
				}
				status, code := send(ctx, http.MethodPost, "/acctbkt/k?uploads", "", setTags, "level=1&level=9&")
				Expect([2]any{status, code}).To(Equal([2]any{http.StatusForbidden, "AccessDenied"}),
					"an upload whose header does not parse, which it parses once authorized")
				for name, got := range writes(ctx, "nosuchbkt", setTags, "level=1&level=9") {
					Expect(got).To(Equal([2]any{http.StatusNotFound, "NoSuchBucket"}), "%s to a missing bucket", name)
				}
			})

			// "The key and values are case sensitive", so two keys that differ
			// in case are two tags, and a Deny reads the spelling it does not
			// name as Amazon S3 reads that one.
			It("keeps keys that differ only in case apart, the Deny holding where either spelling makes it hold", func(ctx SpecContext) {
				for _, hdr := range []string{"Level=9&level=1", "level=1&Level=9"} {
					for name, got := range writes(ctx, "acctbkt", setTags, hdr) {
						Expect(got).To(Equal([2]any{http.StatusForbidden, "AccessDenied"}), "%s %q", name, hdr)
					}
				}
				for name, got := range writes(ctx, "acctbkt", setTags, "Level=1&level=2") {
					Expect(got[0]).To(Equal(http.StatusOK), "%s Level=1&level=2", name)
				}
				set, _ := stored(ctx, "k")
				Expect(set.Tags).To(Equal([]tags.Tag{{Key: "Level", Value: "1"}, {Key: "level", Value: "2"}}))
			})

			// The RADOS driver keeps the source's tags under COPY
			// (internal/driver/copy.go); memstore applies the request's attrs,
			// so only the answer is checked.
			It("serves a copy that keeps its source's metadata, which does not store the header", func(ctx SpecContext) {
				for _, directive := range [][]string{nil, {"X-Amz-Metadata-Directive", "COPY"}} {
					hdr := append([]string{setTags, "level=9&level=1", "X-Amz-Copy-Source", "/acctbkt/o"}, directive...)
					status, _ := send(ctx, http.MethodPut, "/acctbkt/k", "", hdr...)
					Expect(status).To(Equal(http.StatusOK), "directive %v", directive)
				}
			})

			// Such a copy's s3:PutObjectTagging check, which radosgw does not
			// make, still takes the header's keys.
			It("refuses a copy that keeps its source's metadata under a Deny of s3:PutObjectTagging either value meets", func(ctx SpecContext) {
				f.setPolicy("acctbkt", doc(numeric("Deny", "s3:PutObjectTagging", levelKey, "arn:aws:s3:::*")))
				for hdr, want := range map[string]int{"level=9&level=1": 403, "level=1&level=9": 403, "level=1&level=2": 200} {
					status, _ := send(ctx, http.MethodPut, "/acctbkt/k", "", setTags, hdr, "X-Amz-Copy-Source", "/acctbkt/o")
					Expect(status).To(Equal(want), "%q", hdr)
				}
				f.setPolicy("acctbkt", doc(stmt("Deny", `"*"`, "s3:PutObjectTagging", "arn:aws:s3:::*",
					`{"StringNotEquals": {"s3:RequestObjectTag/project": "a"}}`)))
				for hdr, want := range map[string]int{"project=a&project=b": 403, "project=b&project=a": 403, "project=a&project=a": 200, "project=a": 200} {
					status, _ := send(ctx, http.MethodPut, "/acctbkt/k", "", setTags, hdr, "X-Amz-Copy-Source", "/acctbkt/o")
					Expect(status).To(Equal(want), "%q under a negated string Deny", hdr)
				}
				f.setPolicy("acctbkt", doc(stmt("Deny", `"*"`, "s3:PutObjectTagging", "arn:aws:s3:::*",
					`{"StringNotEquals": {"s3:RequestObjectTag/owner": ["${aws:username}", "admin"]}}`)))
				// radosgw's runtime reading finds no key for these values: the
				// requester's name alone is served on Squid and refused on
				// Tentacle, as each release's radosgw answers it.
				alone := http.StatusOK
				if rel.release == denc.Tentacle {
					alone = http.StatusForbidden
				}
				for hdr, want := range map[string]int{"owner=carol&owner=u1": 403, "owner=u1&owner=carol": 403, "owner=carol": 403, "owner=u1": alone} {
					status, _ := send(ctx, http.MethodPut, "/acctbkt/k", "", setTags, hdr, "X-Amz-Copy-Source", "/acctbkt/o")
					Expect(status).To(Equal(want), "%q under a negated Deny naming a policy variable", hdr)
				}
			})

			It("refuses a part whose tag header names a key twice", func(ctx SpecContext) {
				status, _ := send(ctx, http.MethodPost, "/acctbkt/k?uploads", "")
				Expect(status).To(Equal(http.StatusOK))
				ups := uploads(ctx)
				Expect(ups).To(HaveLen(1))
				part := "/acctbkt/k?partNumber=1&uploadId=" + ups[0].ID
				for _, hdr := range []string{"level=9&level=1", "level=1&level=9"} {
					got, code := send(ctx, http.MethodPut, part, "x", setTags, hdr)
					Expect([2]any{got, code}).To(Equal([2]any{http.StatusBadRequest, "InvalidArgument"}), "%q", hdr)
				}
				up, err := f.store.GetUpload(ctx, f.record("", "acctbkt"), meta.ObjKey{Name: "k"}, ups[0].ID)
				Expect(err).NotTo(HaveOccurred())
				parts, err := f.store.ListParts(ctx, up, 0, 1000)
				Expect(err).NotTo(HaveOccurred())
				Expect(parts.Parts).To(BeEmpty())
				status, _ = send(ctx, http.MethodPut, part, "x", setTags, "level=9")
				Expect(status).To(Equal(http.StatusForbidden), "the Deny reads a part's tags")
				status, _ = send(ctx, http.MethodPut, part, "x", setTags, "level=1")
				Expect(status).To(Equal(http.StatusOK))
			})

			It("refuses a tagging body that names a key twice with 400 InvalidTag, leaving the object's tags", func(ctx SpecContext) {
				status, _ := send(ctx, http.MethodPut, "/acctbkt/o?tagging", body("project", "a"))
				Expect(status).To(Equal(http.StatusOK))
				for _, kv := range [][]string{{"level", "9", "level", "1"}, {"level", "1", "a", "1", "level", "9"}} {
					got, code := send(ctx, http.MethodPut, "/acctbkt/o?tagging", body(kv...))
					Expect([2]any{got, code}).To(Equal([2]any{http.StatusBadRequest, "InvalidTag"}), "%v", kv)
					set, _ := stored(ctx, "o")
					Expect(set.Tags).To(Equal([]tags.Tag{{Key: "project", Value: "a"}}), "the tags unchanged by %v", kv)
				}
				status, _ = send(ctx, http.MethodPut, "/acctbkt/o?tagging", body("Level", "9", "level", "1"))
				Expect(status).To(Equal(http.StatusOK), "keys that differ only in case")
				set, _ := stored(ctx, "o")
				Expect(set.Tags).To(Equal([]tags.Tag{{Key: "Level", Value: "9"}, {Key: "level", Value: "1"}}))
			})

			It("refuses a bucket tagging body that names a key twice with 400 InvalidTag, leaving the bucket's tags", func(ctx SpecContext) {
				bucketTags := func() []tags.Tag {
					GinkgoHelper()
					raw, ok := f.record("", "acctbkt").Attrs[tags.Attr]
					Expect(ok).To(BeTrue(), "the bucket holds a tag set")
					d := denc.NewDecoder(raw)
					set := tags.Decode(d)
					Expect(d.Err()).NotTo(HaveOccurred())
					return set.Tags
				}
				status, _ := send(ctx, http.MethodPut, "/acctbkt?tagging", body("team", "red"))
				Expect(status).To(Equal(http.StatusOK))
				for _, kv := range [][]string{{"team", "red", "team", "blue"}, {"team", "blue", "a", "1", "team", "red"}, {"team", "red", "team", "red"}} {
					got, code := send(ctx, http.MethodPut, "/acctbkt?tagging", body(kv...))
					Expect([2]any{got, code}).To(Equal([2]any{http.StatusBadRequest, "InvalidTag"}), "%v", kv)
					Expect(bucketTags()).To(Equal([]tags.Tag{{Key: "team", Value: "red"}}), "the tags unchanged by %v", kv)
				}
				status, _ = send(ctx, http.MethodPut, "/acctbkt?tagging", body("Team", "blue", "team", "red"))
				Expect(status).To(Equal(http.StatusOK), "keys that differ only in case")
				Expect(bucketTags()).To(Equal([]tags.Tag{{Key: "Team", Value: "blue"}, {Key: "team", Value: "red"}}))
			})
		})
	}
})
