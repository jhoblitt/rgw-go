package op_test

import (
	"context"
	"encoding/base64"
	"errors"
	"io"
	"maps"
	"math"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"testing/iotest"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jhoblitt/rgw-go/internal/acl"
	"github.com/jhoblitt/rgw-go/internal/authz"
	"github.com/jhoblitt/rgw-go/internal/cephconf"
	"github.com/jhoblitt/rgw-go/internal/denc"
	"github.com/jhoblitt/rgw-go/internal/meta"
	"github.com/jhoblitt/rgw-go/internal/op"
	"github.com/jhoblitt/rgw-go/internal/op/opfakes"
	"github.com/jhoblitt/rgw-go/internal/policy"
	"github.com/jhoblitt/rgw-go/internal/sse"
	"github.com/jhoblitt/rgw-go/internal/tags"
	"github.com/jhoblitt/rgw-go/internal/testutil/storeless"
)

// errReader fails its first Read with err.
type errReader struct{ err error }

func (r errReader) Read([]byte) (int, error) { return 0, r.err }

// postExpires is the expiration of the specs' policies, and postNow the time
// they are checked at.
const postExpires = "2030-01-01T00:00:00Z"

var postNow = time.Date(2029, 12, 31, 0, 0, 0, 0, time.UTC)

// anyValue is the condition that lets a field hold any value.
func anyValue(field string) string { return `["starts-with", "$` + field + `", ""]` }

// postUpload is a browser upload into plain, a bucket of alice's.
type postUpload struct {
	r  *op.Request
	op *op.PostObject
	// fields are the form's names and values, in pairs.
	fields   []string
	filename string
	// conditions, when not nil, has the form carry a policy of them, signed by
	// bob with Signature Version 2 but for the credentials fields holds.
	conditions []string
	// signer is the identity the form's credentials resolve to, and authErr
	// what verifying them answers.
	signer  op.Identity
	authErr error
	// creds are the credentials Authenticate was given, nil when it was not
	// called.
	creds *op.BrowserUploadCredentials
	// asked and sent are what the headers and the query string ask of the
	// encryption.
	asked, sent map[string]string
}

func postUser(id string) op.Identity {
	u := meta.UserInfo{UserID: meta.UserID{ID: id}, DisplayName: strings.ToUpper(id), OpMask: op.OpTypeAll}
	return op.Identity{User: &u, Owner: meta.UserOwner(u.UserID), OpMask: op.OpTypeAll}
}

// newPostUpload is an anonymous upload of key k.
func newPostUpload() *postUpload {
	alice := postUser("alice").Owner
	u := &postUpload{fields: []string{"key", "k"}, filename: "cat.jpg", signer: postUser("bob")}
	u.r = &op.Request{
		ID: "tx1", Method: http.MethodPost, Bucket: "plain", Header: http.Header{}, Query: url.Values{},
		ContentLength: 1000, Identity: op.Anonymous(), AuthRoute: op.RouteAnonymous,
		Env: &op.Env{
			Metrics: op.NopMetrics{}, Now: func() time.Time { return postNow },
			Conf: cephconf.NewOptions(cephconf.MapGetter{"rgw_max_put_size": "5000"}),
		},
		BucketRec: &op.BucketRecord{
			Info:  meta.BucketInfo{Bucket: meta.BucketID{Name: "plain"}, Owner: alice},
			Attrs: map[string][]byte{meta.AttrACL: encodedPolicy(acl.DefaultPolicy(alice, "ALICE"))},
		},
	}
	u.op = &op.PostObject{
		Form: func(context.Context) (*op.PostForm, error) {
			fields := u.form()
			return &op.PostForm{
				Fields: func(yield func(string, string) bool) {
					for i := 0; i+1 < len(fields); i += 2 {
						if !yield(fields[i], fields[i+1]) {
							return
						}
					}
				},
				Filename: u.filename, File: strings.NewReader("data"), Drain: func() error { return nil },
			}, nil
		},
		Authenticate: func(_ context.Context, c op.BrowserUploadCredentials) error {
			u.creds = &c
			if u.authErr != nil {
				return u.authErr
			}
			u.r.Identity, u.r.AuthRoute = u.signer, op.RouteBrowserUpload
			return nil
		},
		AskedEncryption: func(*op.Request) (asked, sent map[string]string) { return u.asked, u.sent },
	}
	return u
}

// signedPostUpload is an upload with a policy of the bucket, the key and conditions.
func signedPostUpload(conditions ...string) *postUpload {
	u := newPostUpload()
	u.conditions = append([]string{`{"bucket": "plain"}`, anyValue("key")}, conditions...)
	return u
}

func postPolicyDoc(conditions []string) string {
	return `{"expiration": "` + postExpires + `", "conditions": [` + strings.Join(conditions, ", ") + `]}`
}

// form is the fields with the policy's, which fields override.
func (u *postUpload) form() []string {
	if u.conditions == nil {
		return u.fields
	}
	return append([]string{
		"AWSAccessKeyId", "AKID", "signature", "SIG",
		"policy", base64.StdEncoding.EncodeToString([]byte(postPolicyDoc(u.conditions))),
	}, u.fields...)
}

func (u *postUpload) add(fields ...string) *postUpload {
	u.fields = append(slices.Clone(u.fields), fields...)
	return u
}

func (u *postUpload) read(ctx context.Context) error { return u.op.ReadForm(ctx, u.r) }

// expectRefusal is that err is want with want's status and message.
func expectRefusal(err error, want *op.Error, message string) {
	GinkgoHelper()
	Expect(err).To(MatchError(want))
	Expect(op.AsError(err).Status).To(Equal(want.Status))
	Expect(op.AsError(err).Message).To(Equal(message))
}

// postAlice is the bucket's owner in its ACL.
var postAlice = acl.Owner{ID: meta.ParseOwner("alice"), DisplayName: "ALICE"}

func postFullControl(o acl.Owner) acl.Grant {
	return acl.Grant{Type: acl.GranteeCanonUser, ID: o.ID, Name: o.DisplayName, Permission: acl.PermFullControl}
}

// postACL is what an ACL field gives the object.
type postACL struct {
	full    string // who has full control of the object, "" for a refusal
	refusal *op.Error
	extra   []acl.Grant // beside the owner's FULL_CONTROL
}

var (
	postEveryoneReads = []acl.Grant{{Type: acl.GranteeGroup, Group: acl.GroupAllUsers, Permission: acl.PermRead}}
	postAliceFull     = []acl.Grant{postFullControl(postAlice)}
	postNotSupported  = postACL{refusal: op.ErrACLsNotSupported}
	postBadACL        = postACL{refusal: op.ErrInvalidArgument}
	postWriterOwns    = postACL{full: "writer"}
	postAliceOwns     = postACL{full: "alice"}
)

// postACLSettings are the bucket's ownership settings, and what each gives for
// no acl field, private, public-read, bucket-owner-full-control and an unknown
// name in turn.
var postACLSettings = []struct {
	name string
	attr []byte
	want [5]postACL
}{
	{"no setting", nil, [5]postACL{
		postWriterOwns, postWriterOwns, {"writer", nil, postEveryoneReads}, {"writer", nil, postAliceFull}, postBadACL,
	}},
	{"ObjectWriter", ownershipAttr(acl.ObjectWriter), [5]postACL{
		postWriterOwns, postWriterOwns, {"writer", nil, postEveryoneReads}, {"writer", nil, postAliceFull}, postBadACL,
	}},
	{"BucketOwnerPreferred", ownershipAttr(acl.BucketOwnerPreferred), [5]postACL{
		postWriterOwns, postWriterOwns, {"writer", nil, postEveryoneReads}, postAliceOwns, postBadACL,
	}},
	{"BucketOwnerEnforced", ownershipAttr(acl.BucketOwnerEnforced), [5]postACL{
		postAliceOwns, postNotSupported, postNotSupported, postAliceOwns, postNotSupported,
	}},
	{"a setting that does not decode, which enforces", []byte{0xff}, [5]postACL{
		postAliceOwns, postNotSupported, postNotSupported, postAliceOwns, postNotSupported,
	}},
}

var _ = Describe("PostObject", storeless.Spec, func() {
	It("is radosgw's post_obj, a write of s3:PutObject", func() {
		o := &op.PostObject{}
		Expect(o.Name()).To(Equal("post_obj"))
		Expect(o.Action()).To(Equal(policy.S3PutObject))
		Expect(o.OpMask()).To(Equal(op.OpTypeWrite))
	})

	Describe("the form's fields", func() {
		// Each entry sends its field twice, in two spellings, and reads what the
		// upload takes of it.
		type twice struct {
			first, second string
			// early and late are the field's first value and its last.
			early, late string
			took        func(u *postUpload) string
		}
		attr := func(name string) func(*postUpload) string {
			return func(u *postUpload) string {
				return strings.TrimSuffix(string(u.op.AttrsForTest()[meta.AttrPrefix+name]), "\x00")
			}
		}
		field := func(name string) func(*postUpload) string {
			return func(u *postUpload) string {
				v, _ := u.op.Field(name)
				return v
			}
		}
		oneTag := func(k string) string {
			return "<Tagging><TagSet><Tag><Key>" + k + "</Key><Value>v</Value></Tag></TagSet></Tagging>"
		}
		DescribeTable("sent twice in two spellings are written with the last value, the one the policy judges",
			func(ctx SpecContext, c twice) {
				// Whichever value a condition names, the other is the one refused.
				eq := func(v string) string { return `["eq", "$` + c.first + `", ` + strconv.Quote(v) + `]` }
				u := signedPostUpload(eq(c.late))
				u.fields = append([]string{"key", "k"}, c.first, c.early, c.second, c.late)
				Expect(u.read(ctx)).To(Succeed())
				Expect(c.took(u)).To(Equal(c.late))

				u = signedPostUpload(eq(c.early))
				u.fields = append([]string{"key", "k"}, c.first, c.early, c.second, c.late)
				Expect(u.read(ctx)).To(MatchError(op.ErrAccessDenied), "a policy that only the first value meets")
			},
			Entry("key", twice{"key", "KEY", "a", "b", func(u *postUpload) string { return u.r.Object.Name }}),
			Entry("acl", twice{"acl", "Acl", "private", "public-read", func(u *postUpload) string { return u.r.PostForm.CannedACL }}),
			Entry("Content-Type", twice{"Content-Type", "content-type", "text/html", "text/plain", attr("content_type")}),
			Entry("x-amz-meta-*", twice{"X-Amz-Meta-Foo", "x-amz-meta-foo", "a", "b", attr("x-amz-meta-foo")}),
			Entry("x-amz-website-redirect-location", twice{
				"x-amz-website-redirect-location", "X-Amz-Website-Redirect-Location", "/a", "/b", attr("x-amz-website-redirect-location"),
			}),
			Entry("x-amz-storage-class", twice{
				"x-amz-storage-class", "X-AMZ-STORAGE-CLASS", "STANDARD", "COLD",
				func(u *postUpload) string { return u.r.PostForm.StorageClass },
			}),
			Entry("tagging", twice{"tagging", "Tagging", oneTag("a"), oneTag("b"), func(u *postUpload) string {
				Expect(u.r.PostForm.Tags).To(BeIdenticalTo(u.op.TagsForTest()))
				Expect(u.op.TagsForTest().Tags).To(HaveLen(1))
				return oneTag(u.op.TagsForTest().Tags[0].Key)
			}}),
			Entry("success_action_redirect", twice{
				"success_action_redirect", "Success_Action_Redirect", "http://a", "http://b", field("success_action_redirect"),
			}),
			Entry("success_action_status", twice{"success_action_status", "SUCCESS_action_status", "200", "201", field("SUCCESS_ACTION_STATUS")}),
			Entry("a checksum", twice{"x-amz-checksum-crc32", "X-Amz-Checksum-CRC32", "AAAAAA==", "BBBBBA==", field("x-amz-checksum-crc32")}),
		)

		It("are read without the white space around them, and judged by the policy with it, but for the key and the content type", func(ctx SpecContext) {
			u := signedPostUpload(`["eq", "$Content-Type", "text/plain"]`, `["eq", "$acl", " private\t"]`)
			u.conditions[1] = `["eq", "$key", "k"]`
			u.fields = []string{"key", " k\n", "Content-Type", "\ttext/plain ", "acl", " private\t"}
			Expect(u.read(ctx)).To(Succeed())
			Expect(u.r.Object.Name).To(Equal("k"))
			Expect(u.r.PostForm.CannedACL).To(Equal("private"))
			Expect(u.op.AttrsForTest()).To(Equal(map[string][]byte{meta.AttrContentType: []byte("text/plain\x00")}))
		})

		It("cannot name another bucket for the policy to judge", func(ctx SpecContext) {
			u := newPostUpload().add("bucket", "other")
			u.conditions = []string{`{"bucket": "other"}`, anyValue("key")}
			Expect(u.read(ctx)).To(MatchError(op.ErrAccessDenied))
		})

		It("set nothing for a form that has only a key", func(ctx SpecContext) {
			u := newPostUpload()
			Expect(u.read(ctx)).To(Succeed())
			Expect(u.r.PostForm).To(Equal(&op.PostFormConditions{}))
			Expect(u.op.AttrsForTest()).To(BeEmpty())
			Expect(u.r.CryptAttrs).To(BeEmpty())
			lo, hi := u.op.BoundsForTest()
			Expect([]int64{lo, hi}).To(Equal([]int64{0, math.MaxInt64}))
		})

		It("are the form's alone: a header or a query parameter of the same name sets nothing", func(ctx SpecContext) {
			u := newPostUpload()
			for _, name := range []string{"key", "acl", "x-amz-acl", "x-amz-storage-class", "x-amz-tagging", "tagging", "x-amz-meta-a", "policy"} {
				u.r.Header.Set(name, "public-read")
				u.r.Query.Set(name, "public-read")
			}
			Expect(u.read(ctx)).To(Succeed())
			Expect(u.r.PostForm).To(Equal(&op.PostFormConditions{}))
			Expect(u.op.AttrsForTest()).To(BeEmpty())
			Expect(u.creds).To(BeNil())
		})

		It("are not read when the form is refused", func(ctx SpecContext) {
			u := newPostUpload()
			u.op.Form = func(context.Context) (*op.PostForm, error) {
				return nil, op.ErrInvalidArgument.WithMessage("Malformed request")
			}
			expectRefusal(u.read(ctx), op.ErrInvalidArgument, "Malformed request")
		})
	})

	Describe("the key", func() {
		DescribeTable("is the form's, its first ${filename} replaced by the file's name",
			func(ctx SpecContext, key, filename, want string) {
				u := newPostUpload()
				u.fields, u.filename = []string{"key", key}, filename
				u.r.Object = meta.ObjKey{Name: "url", Instance: "v1"}
				Expect(u.read(ctx)).To(Succeed())
				Expect(u.r.Object).To(Equal(meta.ObjKey{Name: want}))
				got, _ := u.op.Field("key")
				Expect(got).To(Equal(want))
			},
			Entry("no variable", "a/b", "cat.jpg", "a/b"),
			Entry("a variable", "uploads/${filename}", "cat.jpg", "uploads/cat.jpg"),
			Entry("a variable alone", "${filename}", "cat.jpg", "cat.jpg"),
			Entry("two variables", "${filename}/${filename}", "cat.jpg", "cat.jpg/${filename}"),
			Entry("a file named like the variable, which is not replaced again", "a/${filename}", "${filename}", "a/${filename}"),
			Entry("a file name with a path, which stays whole", "a/${filename}", `C:\dir\cat.jpg`, `a/C:\dir\cat.jpg`),
			Entry("a file without a name", "a/${filename}", "", "a/"),
			Entry("the variable in another case", "a/${FileName}", "cat.jpg", "a/${FileName}"),
			Entry("1024 bytes", strings.Repeat("k", 1024), "", strings.Repeat("k", 1024)),
		)
		DescribeTable("loses the white space of the C locale around the field, and none that the file's name brings",
			func(ctx SpecContext, key, filename, want string) {
				u := newPostUpload()
				u.fields, u.filename = []string{"key", key}, filename
				Expect(u.read(ctx)).To(Succeed())
				Expect(u.r.Object.Name).To(Equal(want))
			},
			Entry("white space around the field", " \t\n\v\f\rk\r\f\v\n\t ", "", "k"),
			Entry("a no-break space at each end of it", "\u00a0k\u00a0", "", "\u00a0k\u00a0"),
			Entry("white space around the file's name", "${filename}", " cat.jpg ", " cat.jpg "),
		)
		DescribeTable("is refused",
			func(ctx SpecContext, fields []string, filename string, want *op.Error, message string) {
				u := newPostUpload()
				u.fields, u.filename = fields, filename
				expectRefusal(u.read(ctx), want, message)
			},
			Entry("when the form has none", []string{"acl", "private"}, "cat.jpg", op.ErrInvalidArgument, "Key not specified"),
			Entry("when it is empty", []string{"key", ""}, "cat.jpg", op.ErrInvalidArgument, "Empty object name"),
			Entry("when it is white space", []string{"key", " \t"}, "cat.jpg", op.ErrInvalidArgument, "Empty object name"),
			Entry("when it is the name of a file without one", []string{"key", "${filename}"}, "", op.ErrInvalidArgument, "Empty object name"),
			Entry("when it holds a NUL", []string{"key", "a\x00b"}, "", op.ErrInvalidArgument, ""),
			Entry("when the file's name holds one", []string{"key", "${filename}"}, "a\x00b", op.ErrInvalidArgument, ""),
			Entry("over 1024 bytes", []string{"key", strings.Repeat("k", 1025)}, "", op.ErrInvalidObjectName, ""),
			Entry("over 1024 bytes once replaced", []string{"key", strings.Repeat("k", 1000) + "${filename}"}, strings.Repeat("f", 25),
				op.ErrInvalidObjectName, ""),
			Entry("when it is not UTF-8", []string{"key", "\xff"}, "", op.ErrInvalidObjectName, ""),
		)
		// Amazon's guide: "All variables within the form are expanded before the
		// policy is validated ... Do not enter ["starts-with", "$key",
		// "user/betty/${filename}"]".
		DescribeTable("is judged by the policy once ${filename} is replaced",
			func(ctx SpecContext, condition string, want error) {
				u := newPostUpload()
				u.fields = []string{"key", "uploads/${filename}"}
				u.conditions = []string{`{"bucket": "plain"}`, condition}
				if want == nil {
					Expect(u.read(ctx)).To(Succeed())
					return
				}
				Expect(u.read(ctx)).To(MatchError(want))
			},
			Entry("eq the key as sent", `["eq", "$key", "uploads/${filename}"]`, op.ErrAccessDenied),
			Entry("eq the key replaced", `["eq", "$key", "uploads/cat.jpg"]`, nil),
			Entry("starts-with its directory", `["starts-with", "$key", "uploads/"]`, nil),
			Entry("starts-with the key as sent", `["starts-with", "$key", "uploads/${filename}"]`, op.ErrAccessDenied),
		)
		It("cannot leave the policy's prefix by the file's name", func(ctx SpecContext) {
			u := newPostUpload()
			u.fields, u.filename = []string{"key", "${filename}"}, "private/x"
			u.conditions = []string{`{"bucket": "plain"}`, `["starts-with", "$key", "uploads/"]`}
			Expect(u.read(ctx)).To(MatchError(op.ErrAccessDenied))
		})
	})

	Describe("the stored attributes", func() {
		It("are the content type, the metadata under lower-case names and the redirect, each ended by a NUL", func(ctx SpecContext) {
			u := newPostUpload().add("Content-Type", "text/plain", "X-Amz-Meta-Foo-BAR", " a\tb ", "x-amz-meta-", "none",
				"x-amz-meta-empty", "", "x-amz-metafoo", "none", "X-Amz-Website-Redirect-Location", "/there", "x-amz-meta-u", "é")
			Expect(u.read(ctx)).To(Succeed())
			Expect(u.op.AttrsForTest()).To(Equal(map[string][]byte{
				"user.rgw.content_type":                    []byte("text/plain\x00"),
				"user.rgw.x-amz-meta-foo-bar":              []byte(" a\tb \x00"),
				"user.rgw.x-amz-meta-empty":                {0},
				"user.rgw.x-amz-meta-u":                    []byte("é\x00"),
				"user.rgw.x-amz-website-redirect-location": []byte("/there\x00"),
			}))
		})
		It("hold no content type for an empty field", func(ctx SpecContext) {
			u := newPostUpload().add("Content-Type", " ")
			Expect(u.read(ctx)).To(Succeed())
			Expect(u.op.AttrsForTest()).To(BeEmpty())
		})
		DescribeTable("hold no control character, which would end a response's header",
			func(ctx SpecContext, value string) {
				for _, name := range []string{"Content-Type", "x-amz-meta-a", "X-Amz-Website-Redirect-Location"} {
					expectRefusal(newPostUpload().add(name, value).read(ctx), op.ErrInvalidArgument,
						"A form field stored as a header holds a control character")
				}
			},
			Entry("CR LF", "a\r\nSet-Cookie: x=y"),
			Entry("LF", "a\nb"),
			Entry("NUL", "a\x00b"),
			Entry("DEL", "a\x7fb"),
			Entry("ESC", "a\x1bb"),
		)
	})

	Describe("the credentials", func() {
		v2 := func() map[string]string { return map[string]string{"AWSAccessKeyId": " AK ", "signature": " s2 "} }
		v4 := func() map[string]string {
			return map[string]string{
				"x-amz-algorithm": " AWS4-HMAC-SHA256 ", "x-amz-credential": " AK/20291231/us/s3/aws4_request ",
				"x-amz-signature": " s4 ", "x-amz-date": "20291231T000000Z",
			}
		}
		// sign is an upload whose form carries the fields of creds but without,
		// and any condition its other fields need.
		sign := func(creds map[string]string, without string) *postUpload {
			u := newPostUpload()
			doc := postPolicyDoc([]string{
				`{"bucket": "plain"}`, anyValue("key"), anyValue("x-amz-algorithm"), anyValue("x-amz-credential"), anyValue("x-amz-date"),
				anyValue("x-amz-security-token"),
			})
			u.add("policy", base64.StdEncoding.EncodeToString([]byte(doc))+"\n")
			for _, name := range slices.Sorted(maps.Keys(creds)) {
				if name != without {
					u.add(name, creds[name])
				}
			}
			return u
		}
		It("are Signature Version 2's, trimmed, with the policy as sent", func(ctx SpecContext) {
			u := sign(v2(), "").add("x-amz-security-token", " tok ")
			Expect(u.read(ctx)).To(Succeed())
			Expect(u.creds.Policy).To(HaveSuffix("\n"))
			u.creds.Policy = ""
			Expect(*u.creds).To(Equal(op.BrowserUploadCredentials{AccessKey: "AK", Signature: "s2", SecurityToken: "tok"}))
			Expect(u.r.Identity).To(Equal(u.signer))
		})
		It("are Signature Version 4's under its algorithm", func(ctx SpecContext) {
			u := sign(v4(), "")
			Expect(u.read(ctx)).To(Succeed())
			u.creds.Policy = ""
			Expect(*u.creds).To(Equal(op.BrowserUploadCredentials{
				Algorithm: "AWS4-HMAC-SHA256", Credential: "AK/20291231/us/s3/aws4_request", Date: "20291231T000000Z", Signature: "s4",
			}))
		})
		DescribeTable("keep a signing time only where the policy they sign fixes it",
			func(ctx SpecContext, date string, kept bool) {
				at := time.Date(2029, 12, 31, 0, 0, 0, 0, time.UTC)
				u := signedPostUpload(date, anyValue("x-amz-algorithm"), anyValue("x-amz-credential"))
				u.add("x-amz-algorithm", "AWS4-HMAC-SHA256", "x-amz-credential", "c", "x-amz-signature", "s",
					"x-amz-date", "20291231T000000Z", "x-ignore-date", "20291231T000000Z", "AWSAccessKeyId", "", "signature", "")
				u.conditions = append(u.conditions, anyValue("AWSAccessKeyId"), anyValue("signature"))
				authenticate := u.op.Authenticate
				u.op.Authenticate = func(ctx context.Context, c op.BrowserUploadCredentials) error {
					u.r.SignedAt = &at
					return authenticate(ctx, c)
				}
				Expect(u.read(ctx)).To(Succeed())
				if kept {
					Expect(u.r.SignedAt).To(HaveValue(Equal(at)))
				} else {
					Expect(u.r.SignedAt).To(BeNil())
				}
			},
			Entry("an object condition", `{"x-amz-date": "20291231T000000Z"}`, true),
			Entry("an object condition in another case", `{"X-Amz-Date": "20291231T000000Z"}`, true),
			Entry("an eq", `["eq", "$X-Amz-Date", "20291231T000000Z"]`, true),
			Entry("an eq with another field", `["eq", "$x-amz-date", "$x-ignore-date"]`, false),
			Entry("a prefix", `["starts-with", "$x-amz-date", "20291231T"]`, false),
			Entry("a prefix that is the whole date", `["starts-with", "$x-amz-date", "20291231T000000Z"]`, false),
		)
		DescribeTable("are refused without a field their algorithm needs, before they are verified",
			func(ctx SpecContext, creds map[string]string, without, message string) {
				u := sign(creds, without)
				expectRefusal(u.read(ctx), op.ErrInvalidArgument, message)
				Expect(u.creds).To(BeNil())
				Expect(u.r.Identity.Anonymous).To(BeTrue())
			},
			Entry("SigV2's access key", v2(), "AWSAccessKeyId", "Missing aws2 access key"),
			Entry("SigV2's signature", v2(), "signature", "Missing aws2 signature"),
			Entry("SigV4's credential", v4(), "x-amz-credential", "Missing aws4 credential"),
			Entry("SigV4's signature", v4(), "x-amz-signature", "Missing aws4 signature"),
			Entry("SigV4's date", v4(), "x-amz-date", "Missing aws4 date"),
			Entry("SigV4's algorithm, which leaves SigV2", v4(), "x-amz-algorithm", "Missing aws2 access key"),
			Entry("an algorithm in lower case, which is SigV2",
				map[string]string{"x-amz-algorithm": "aws4-hmac-sha256", "x-amz-credential": "c", "x-amz-signature": "s"}, "", "Missing aws2 access key"),
			Entry("a policy alone", map[string]string{}, "", "Missing aws2 access key"),
			Entry("an empty token", map[string]string{"AWSAccessKeyId": "a", "signature": "s", "x-amz-security-token": " "}, "", "Invalid token"),
		)
		It("reach the verifier when they are empty, for it to refuse", func(ctx SpecContext) {
			u := sign(map[string]string{"AWSAccessKeyId": "", "signature": ""}, "")
			u.authErr = op.ErrInvalidAccessKeyID
			Expect(u.read(ctx)).To(MatchError(op.ErrInvalidAccessKeyID))
			Expect(u.creds).NotTo(BeNil())
		})
		It("of an empty policy field are verified too, and the policy then refused", func(ctx SpecContext) {
			u := newPostUpload().add("policy", "", "AWSAccessKeyId", "a", "signature", "s")
			Expect(u.read(ctx)).To(MatchError(op.ErrInvalidArgument))
			Expect(u.creds).NotTo(BeNil())
		})
		It("are not looked for in a form without a policy, whose identity stays the request's", func(ctx SpecContext) {
			u := newPostUpload().add("AWSAccessKeyId", "a", "signature", "s")
			Expect(u.read(ctx)).To(Succeed())
			Expect(u.creds).To(BeNil())
			Expect(u.r.Identity).To(Equal(op.Anonymous()))
			Expect(u.r.AuthRoute).To(Equal(op.RouteAnonymous))
		})
	})

	Describe("the identity of a form with a policy", func() {
		It("is refused when the credentials are, whatever the policy says", func(ctx SpecContext) {
			u := newPostUpload().add("AWSAccessKeyId", "a", "signature", "s", "policy", "!")
			u.authErr = op.ErrSignatureDoesNotMatch
			Expect(u.read(ctx)).To(MatchError(op.ErrSignatureDoesNotMatch))
		})
		It("is refused when the credentials leave the request as it was", func(ctx SpecContext) {
			u := signedPostUpload()
			u.op.Authenticate = func(context.Context, op.BrowserUploadCredentials) error { return nil }
			Expect(u.read(ctx)).To(MatchError(op.ErrAccessDenied), "an anonymous request")
			u = signedPostUpload()
			u.r.Identity, u.r.AuthRoute = postUser("carol"), op.RouteSigV4Header
			u.op.Authenticate = func(context.Context, op.BrowserUploadCredentials) error { return nil }
			Expect(u.read(ctx)).To(MatchError(op.ErrAccessDenied), "one signed in its header")
		})
		It("is refused when it is the anonymous user's or an unverified one", func(ctx SpecContext) {
			u := signedPostUpload()
			u.signer = op.Anonymous()
			Expect(u.read(ctx)).To(MatchError(op.ErrAccessDenied))
			u = signedPostUpload()
			u.signer.Unverified = true
			Expect(u.read(ctx)).To(MatchError(op.ErrInternalError))
		})
		It("is refused when its user is suspended, before the policy is read", func(ctx SpecContext) {
			u := newPostUpload().add("AWSAccessKeyId", "a", "signature", "s", "policy", "!")
			u.signer.User.Suspended = 1
			expectRefusal(u.read(ctx), op.ErrUserSuspended, "")
		})
	})

	Describe("the policy", func() {
		signedField := func(field string) *postUpload {
			return newPostUpload().add("AWSAccessKeyId", "a", "signature", "s", "policy", field)
		}
		// urlSafe is a policy whose standard base64 holds both characters that
		// the URL-safe alphabet replaces.
		urlSafe := func() string {
			doc := []byte(postPolicyDoc([]string{`{"bucket": "plain"}`, anyValue("key"), `["eq", "$x-amz-meta-a", "???>>>"]`}))
			enc := base64.URLEncoding.EncodeToString(doc)
			Expect(enc).To(And(ContainSubstring("-"), ContainSubstring("_")))
			return enc
		}
		padded := func(conditions ...string) string {
			doc := postPolicyDoc(append([]string{`{"bucket": "plain"}`, anyValue("key")}, conditions...))
			for len(doc)%3 != 1 {
				doc += " "
			}
			return base64.StdEncoding.EncodeToString([]byte(doc))
		}

		It("is read in the URL-safe alphabet, as ceph_unarmor reads it", func(ctx SpecContext) {
			Expect(signedField(urlSafe()).add("x-amz-meta-a", "???>>>").read(ctx)).To(Succeed())
			expectRefusal(signedField(urlSafe()).add("x-amz-meta-a", "x").read(ctx), op.ErrAccessDenied,
				"Policy condition failed: eq: $x-amz-meta-a, ???>>>")
		})
		It("ends at its first padded group, whatever follows", func(ctx SpecContext) {
			field := padded(`{"acl": "private"}`)
			Expect(field).To(HaveSuffix("=="))
			Expect(signedField(field+"!not base64").add("acl", "private").read(ctx)).To(Succeed())
			Expect(signedField(field+"!not base64").add("acl", "public-read").read(ctx)).To(MatchError(op.ErrAccessDenied))
		})
		DescribeTable("is refused",
			func(ctx SpecContext, field string, want *op.Error, message string) {
				expectRefusal(signedField(field).read(ctx), want, message)
			},
			Entry("with a group cut short", "eyJhIjo", op.ErrInvalidArgument, "Could not decode policy"),
			Entry("with a byte of neither alphabet", "ey!h", op.ErrInvalidArgument, "Could not decode policy"),
			Entry("that is no JSON", base64.StdEncoding.EncodeToString([]byte("nope")), op.ErrInvalidArgument, "Malformed JSON"),
			Entry("without an expiration", base64.StdEncoding.EncodeToString([]byte(`{"conditions": []}`)), op.ErrInvalidArgument,
				"Policy missing expiration"),
		)
		It("is refused once it has expired by the gateway's clock", func(ctx SpecContext) {
			u := signedPostUpload()
			u.r.Env.Now = func() time.Time { return postNow.AddDate(0, 0, 1) }
			expectRefusal(u.read(ctx), op.ErrAccessDenied, "Policy expired")
		})
		It("must name every field but the credentials of its own signature's version", func(ctx SpecContext) {
			expectRefusal(signedPostUpload().add("x-amz-meta-a", "v").read(ctx), op.ErrAccessDenied, "Policy missing condition: x-amz-meta-a")
			expectRefusal(signedPostUpload().add("x-amz-signature", "v").read(ctx), op.ErrAccessDenied, "Policy missing condition: x-amz-signature")
			u := signedPostUpload(anyValue("x-amz-algorithm"), anyValue("x-amz-credential"), anyValue("x-amz-date"), anyValue("AWSAccessKeyId"))
			u.add("x-amz-algorithm", "AWS4-HMAC-SHA256", "x-amz-credential", "c", "x-amz-signature", "s", "x-amz-date", "d")
			expectRefusal(u.read(ctx), op.ErrAccessDenied, "Policy missing condition: signature")
		})
		It("bounds the file's length", func(ctx SpecContext) {
			u := signedPostUpload(`["content-length-range", 10, 5]`, `["content-length-range", -3, 7]`)
			Expect(u.read(ctx)).To(Succeed())
			lo, hi := u.op.BoundsForTest()
			Expect([]int64{lo, hi}).To(Equal([]int64{10, 5}))
		})
	})

	Describe("the tags", func() {
		tagging := func(pairs ...string) string {
			var b strings.Builder
			for i := 0; i+1 < len(pairs); i += 2 {
				b.WriteString("<Tag><Key>" + pairs[i] + "</Key><Value>" + pairs[i+1] + "</Value></Tag>")
			}
			return "<Tagging><TagSet>" + b.String() + "</TagSet></Tagging>"
		}
		eleven := func() (pairs []string) {
			for i := range 11 {
				pairs = append(pairs, "k"+strconv.Itoa(i), "v")
			}
			return pairs
		}
		It("are the tagging field's document's, trimmed", func(ctx SpecContext) {
			u := newPostUpload().add("Tagging", "\n"+tagging("a", "1", "b", "2")+"\n")
			Expect(u.read(ctx)).To(Succeed())
			Expect(u.op.TagsForTest()).To(Equal(&tags.Set{Tags: []tags.Tag{{Key: "a", Value: "1"}, {Key: "b", Value: "2"}}}))
		})
		It("are an empty set for a document that holds none, and none without the field", func(ctx SpecContext) {
			u := newPostUpload().add("tagging", tagging())
			Expect(u.read(ctx)).To(Succeed())
			Expect(u.op.TagsForTest()).To(HaveValue(BeZero()))
			u = newPostUpload()
			Expect(u.read(ctx)).To(Succeed())
			Expect(u.op.TagsForTest()).To(BeNil())
		})
		DescribeTable("are refused",
			func(ctx SpecContext, doc string, want *op.Error, message string) {
				expectRefusal(newPostUpload().add("tagging", doc).read(ctx), want, message)
			},
			Entry("for an empty field", "", op.ErrInvalidArgument, "Invalid Tagging XML"),
			Entry("for a document whose root is not Tagging", "<Taging><TagSet/></Taging>", op.ErrInvalidArgument, "Invalid Tagging XML"),
			Entry("for a misspelled Tag", "<Tagging><TagSet><Tg/></TagSet></Tagging>", op.ErrInvalidArgument, "Invalid Tagging XML"),
			Entry("for a document cut short", "<Tagging><TagSet>", op.ErrInvalidArgument, "Invalid Tagging XML"),
			Entry("for a tag without a value", "<Tagging><TagSet><Tag><Key>a</Key></Tag></TagSet></Tagging>", op.ErrInvalidArgument, "Invalid Tagging XML"),
			Entry("for eleven tags", tagging(eleven()...), op.ErrInvalidTag, ""),
			Entry("for a key given twice", tagging("a", "1", "a", "2"), op.ErrInvalidTag, ""),
		)
	})

	It("reads the storage class without the white space around it", func(ctx SpecContext) {
		u := newPostUpload().add("x-amz-storage-class", " COLD\t")
		Expect(u.read(ctx)).To(Succeed())
		Expect(u.r.PostForm.StorageClass).To(Equal("COLD"))
	})

	It("refuses a form that sets an object lock, and takes one whose lock fields are empty", func(ctx SpecContext) {
		for _, name := range []string{"x-amz-object-lock-mode", "X-Amz-Object-Lock-Retain-Until-Date", "x-amz-object-lock-legal-hold"} {
			Expect(newPostUpload().add(name, "GOVERNANCE").read(ctx)).To(MatchError(op.ErrNotImplemented), name)
			Expect(newPostUpload().add(name, " ").read(ctx)).To(Succeed(), name)
			Expect(signedPostUpload().add(name, "GOVERNANCE").read(ctx)).To(MatchError(op.ErrAccessDenied), "%s, which the policy does not name", name)
		}
	})

	Describe("the request's length", func() {
		DescribeTable("must be declared, and no more than rgw_max_put_size",
			func(ctx SpecContext, length int64, want error) {
				u := newPostUpload()
				u.r.ContentLength = length
				if want == nil {
					Expect(u.read(ctx)).To(Succeed())
				} else {
					Expect(u.read(ctx)).To(MatchError(want))
				}
			},
			Entry("none", int64(-1), op.ErrMissingContentLength),
			Entry("at the limit", int64(5000), nil),
			Entry("over the limit", int64(5001), op.ErrEntityTooLarge),
		)
		// RGWPostObj::init_processing calls verify_params itself, before
		// verify_permission.
		DescribeTable("is answered before the requester is authorized, as radosgw answers it",
			func(ctx SpecContext, length int64, want *op.Error, status int) {
				u := newPostUpload()
				u.r.Env.Authz = authz.New(authz.DefaultConfig(denc.Tentacle))
				Expect(u.read(ctx)).To(Succeed())
				Expect(u.op.VerifyPermission(ctx, u.r)).To(MatchError(op.ErrAccessDenied), "a form of a length that is taken")
				u.r.ContentLength = length
				err := u.read(ctx)
				Expect(err).To(MatchError(want))
				Expect(op.AsError(err).Status).To(Equal(status))
			},
			Entry("none, of an anonymous form to a private bucket", int64(-1), op.ErrMissingContentLength, http.StatusLengthRequired),
			Entry("over the limit, of an anonymous form to a private bucket", int64(5001), op.ErrEntityTooLarge, http.StatusBadRequest),
		)
	})

	It("answers a form that is wrong in every way with radosgw's first refusal, then the next as each is put right", func(ctx SpecContext) {
		u := newPostUpload()
		u.r.ContentLength = -1
		u.authErr = op.ErrSignatureDoesNotMatch
		form := map[string]string{
			"x-amz-server-side-encryption-customer-key": "k", "x-amz-meta-a": "\n", "policy": "!",
			"x-amz-object-lock-mode": "GOVERNANCE", "tagging": "<",
		}
		set := func(k, v string) func() { return func() { form[k] = v } }
		drop := func(k string) func() { return func() { delete(form, k) } }
		policyOf := func(conditions ...string) string {
			return base64.StdEncoding.EncodeToString([]byte(postPolicyDoc(conditions)))
		}
		for _, step := range []struct {
			want    *op.Error
			message string
			fix     func()
		}{
			{op.ErrNotImplemented, "", drop("x-amz-server-side-encryption-customer-key")},
			{op.ErrInvalidArgument, "Key not specified", set("key", "\x00")},
			{op.ErrInvalidArgument, "", set("key", "\xff")},
			{op.ErrInvalidObjectName, "", set("key", "k")},
			{op.ErrInvalidArgument, "A form field stored as a header holds a control character", set("x-amz-meta-a", "v")},
			{op.ErrInvalidArgument, "Missing aws2 access key", set("AWSAccessKeyId", "a")},
			{op.ErrInvalidArgument, "Missing aws2 signature", func() { form["signature"], form["x-amz-security-token"] = "s", "" }},
			{op.ErrInvalidArgument, "Invalid token", drop("x-amz-security-token")},
			{op.ErrSignatureDoesNotMatch, "", func() { u.authErr, u.signer.User.Suspended = nil, 1 }},
			{op.ErrUserSuspended, "", func() { u.signer.User.Suspended = 0 }},
			{op.ErrInvalidArgument, "Could not decode policy", set("policy", "e30=")},
			{op.ErrInvalidArgument, "Policy missing expiration", set("policy", policyOf())},
			{op.ErrAccessDenied, "Policy missing condition: bucket", set("policy", policyOf(`{"bucket": "plain"}`, anyValue("key"),
				anyValue("x-amz-meta-a"), anyValue("x-amz-object-lock-mode"), anyValue("tagging")))},
			{op.ErrNotImplemented, "", drop("x-amz-object-lock-mode")},
			{op.ErrInvalidArgument, "Invalid Tagging XML", drop("tagging")},
			{op.ErrMissingContentLength, "", func() { u.r.ContentLength = 5001 }},
			{op.ErrEntityTooLarge, "", func() { u.r.ContentLength = 5000 }},
		} {
			next := newPostUpload()
			next.authErr, next.signer, next.r.ContentLength = u.authErr, u.signer, u.r.ContentLength
			next.fields = nil
			for k, v := range form {
				next.add(k, v)
			}
			expectRefusal(next.read(ctx), step.want, step.message)
			step.fix()
		}
		u.fields = nil
		for k, v := range form {
			u.add(k, v)
		}
		Expect(u.read(ctx)).To(Succeed())
	})

	Describe("the encryption fields", func() {
		const (
			sseAlg   = "x-amz-server-side-encryption"
			sseKey   = sseAlg + "-aws-kms-key-id"
			customer = sseAlg + "-customer-algorithm"
		)
		spellings := func(name string) []string {
			mixed := []byte(name)
			for i := 0; i < len(mixed); i += 2 {
				mixed[i] = strings.ToUpper(name)[i]
			}
			return []string{name, strings.ToUpper(name), string(mixed)}
		}
		DescribeTable("are read in any case, with a policy that requires them and without one",
			func(ctx SpecContext, name, value string, want map[string]string, refused error) {
				for _, spelled := range spellings(name) {
					for _, u := range []*postUpload{
						newPostUpload().add(spelled, value),
						signedPostUpload(`["eq", "$`+name+`", "`+value+`"]`).add(spelled, value),
					} {
						err := u.read(ctx)
						if refused != nil {
							Expect(err).To(MatchError(refused), spelled)
							continue
						}
						Expect(err).To(Succeed(), spelled)
						Expect(u.r.CryptAttrs).To(Equal(want), spelled)
					}
				}
			},
			Entry("SSE-S3", sseAlg, "AES256", map[string]string{sseAlg: "AES256"}, nil),
			Entry("SSE-KMS", sseAlg, "aws:kms", map[string]string{sseAlg: "aws:kms"}, nil),
			Entry("a KMS key id without an algorithm", sseKey, "k", nil, op.ErrInvalidArgument),
			Entry("a KMS context without an algorithm", sseAlg+"-context", "e30=", nil, op.ErrInvalidArgument),
			Entry("SSE-C's algorithm", customer, "AES256", nil, op.ErrNotImplemented),
			Entry("SSE-C's key", sseAlg+"-customer-key", "a2V5", nil, op.ErrNotImplemented),
			Entry("SSE-C's key digest", sseAlg+"-customer-key-md5", "bWQ1", nil, op.ErrNotImplemented),
			Entry("an algorithm with no value", sseAlg, "", nil, op.ErrInvalidArgument),
			Entry("an SSE-C name with no value", customer, "", nil, op.ErrInvalidArgument),
		)
		// Each entry's headers, or query string, ask what the form's fields are
		// laid over; attrs is what the policies see the write take.
		DescribeTable("count before the headers', and hide none by an empty value",
			func(ctx SpecContext, asked, sent map[string]string, fields []string, attrs map[string]string, refused error) {
				u := newPostUpload().add(fields...)
				u.asked, u.sent = asked, sent
				was := maps.Clone(asked)
				err := u.read(ctx)
				Expect(asked).To(Equal(was), "the request's own map is changed")
				if refused != nil {
					Expect(err).To(MatchError(refused))
					return
				}
				Expect(err).To(Succeed())
				Expect(u.r.CryptAttrs).To(Equal(attrs))
			},
			Entry("a header alone", map[string]string{sseAlg: "AES256"}, map[string]string{sseAlg: "AES256"}, nil, map[string]string{sseAlg: "AES256"}, nil),
			Entry("a header and a field with another value", map[string]string{sseAlg: "AES256"}, map[string]string{sseAlg: "AES256"},
				[]string{"X-Amz-Server-Side-Encryption", " aws:kms "}, map[string]string{sseAlg: "aws:kms"}, nil),
			Entry("a header and an empty field", map[string]string{sseAlg: "AES256"}, map[string]string{sseAlg: "AES256"},
				[]string{sseAlg, ""}, map[string]string{sseAlg: "AES256"}, nil),
			Entry("an empty header and a field", map[string]string{sseAlg: ""}, map[string]string{sseAlg: ""},
				[]string{sseAlg, "AES256"}, map[string]string{sseAlg: "AES256"}, nil),
			Entry("a header's SSE-C beside the form's algorithm", map[string]string{customer: "AES256"}, map[string]string{customer: "AES256"},
				[]string{sseAlg, "AES256"}, nil, op.ErrInvalidArgument),
			Entry("a query string's algorithm, which the policies do not see", map[string]string{sseAlg: "AES256"}, nil, nil, nil, nil),
			Entry("a query string's SSE-C name", map[string]string{customer: "AES256"}, nil, nil, nil, op.ErrNotImplemented),
			Entry("a query string's key id", map[string]string{sseKey: "k"}, nil, nil, nil, op.ErrInvalidArgument),
			Entry("a field sent with a value and then empty, which is empty", nil, nil,
				[]string{sseAlg, "AES256", "X-Amz-Server-Side-Encryption", ""}, nil, op.ErrInvalidArgument),
			Entry("a field sent as AES256 and then as aws:kms, beside a key id", nil, nil,
				[]string{sseAlg, "AES256", sseKey, "k", sseAlg, "aws:kms"}, map[string]string{sseAlg: "aws:kms", sseKey: "k"}, nil),
		)
		It("leave the bucket's default to fill what they do not name, for the policies to see", func(ctx SpecContext) {
			u := newPostUpload()
			u.r.BucketRec.Attrs[op.AttrBucketEncryption] = encryptionAttr(aesEncryption())
			Expect(u.read(ctx)).To(Succeed())
			Expect(u.r.CryptAttrs).To(Equal(map[string]string{sseAlg: "AES256"}))
		})
	})

	Describe("what the bucket holds against the write", func() {
		It("is not answered before the requester is authorized", func(ctx SpecContext) {
			u := newPostUpload().add("x-amz-storage-class", "NO_SUCH_CLASS", "acl", "no-such-acl")
			u.r.BucketRec.Attrs[op.AttrBucketEncryption] = []byte{0xff}
			u.r.BucketRec.Attrs[acl.AttrOwnershipControls] = ownershipAttr(acl.BucketOwnerEnforced)
			Expect(u.read(ctx)).To(Succeed())
			denied := &opfakes.FakeAuthorizer{}
			denied.VerifyBucketReturns(op.ErrAccessDenied)
			u.r.Env.Authz = denied
			Expect(u.op.VerifyPermission(ctx, u.r)).To(MatchError(op.ErrAccessDenied))
		})
		It("is answered first of its default encryption, one that does not decode", func(ctx SpecContext) {
			u := newPostUpload().add("x-amz-storage-class", "NO_SUCH_CLASS")
			u.r.BucketRec.Attrs[op.AttrBucketEncryption] = []byte{0xff}
			Expect(u.read(ctx)).To(Succeed())
			expectRefusal(u.op.Execute(ctx, u.r), op.ErrInvalidArgument, "Server side error - can't decode bucket_encryption_conf")
		})
		It("is answered so of a default whose settings contradict each other", func(ctx SpecContext) {
			u := newPostUpload()
			c := aesEncryption()
			c.Rule = &sse.ServerSideEncryptionConfiguration{Apply: c.Rule.Apply, BucketKeyEnabled: true}
			u.r.BucketRec.Attrs[op.AttrBucketEncryption] = encryptionAttr(c)
			Expect(u.read(ctx)).To(Succeed())
			Expect(u.op.Execute(ctx, u.r)).To(MatchError(op.ErrInvalidArgument))
		})
	})

	Describe("the permissions", func() {
		var authorizer *opfakes.FakeAuthorizer
		var refuse policy.Action
		BeforeEach(func() {
			authorizer, refuse = &opfakes.FakeAuthorizer{}, 0
			authorizer.VerifyBucketStub = func(_ context.Context, _ *op.Request, a policy.Action, _ acl.Permission) error {
				if a == refuse {
					return op.ErrAccessDenied
				}
				return nil
			}
		})
		// asked are the permissions VerifyPermission asks for on the form's key.
		asked := func(ctx context.Context, u *postUpload) (got []string, err error) {
			GinkgoHelper()
			u.r.Env.Authz = authorizer
			Expect(u.read(ctx)).To(Succeed())
			err = u.op.VerifyPermission(ctx, u.r)
			for i := range authorizer.VerifyBucketCallCount() {
				_, r, a, perm := authorizer.VerifyBucketArgsForCall(i)
				Expect(r.Object).To(Equal(meta.ObjKey{Name: "k"}))
				Expect(r.PostForm).NotTo(BeNil())
				want := acl.PermNone
				if a == policy.S3PutObject {
					want = acl.PermWrite
				}
				Expect(perm).To(Equal(want), a.String())
				got = append(got, a.String())
			}
			return got, err
		}
		const put, putACL, putTags = "s3:PutObject", "s3:PutObjectAcl", "s3:PutObjectTagging"
		DescribeTable("are s3:PutObject, and those of the ACL and the tags the form sets",
			func(ctx SpecContext, fields, want []string) {
				got, err := asked(ctx, newPostUpload().add(fields...))
				Expect(err).NotTo(HaveOccurred())
				Expect(got).To(Equal(want))
			},
			Entry("neither", nil, []string{put}),
			Entry("a public ACL", []string{"acl", "public-read"}, []string{put, putACL}),
			Entry("the ACL in another case, trimmed", []string{"ACL", " public-read "}, []string{put, putACL}),
			Entry("the private ACL", []string{"acl", "private"}, []string{put}),
			Entry("an empty ACL", []string{"acl", ""}, []string{put}),
			Entry("bucket-owner-full-control", []string{"acl", "bucket-owner-full-control"}, []string{put}),
			Entry("bucket-owner-read", []string{"acl", "bucket-owner-read"}, []string{put, putACL}),
			Entry("an ACL no one knows", []string{"acl", "Private"}, []string{put, putACL}),
			Entry("tags", []string{"tagging", "<Tagging><TagSet><Tag><Key>a</Key><Value>b</Value></Tag></TagSet></Tagging>"}, []string{put, putTags}),
			Entry("an empty tag set", []string{"Tagging", "<Tagging><TagSet/></Tagging>"}, []string{put, putTags}),
			Entry("both", []string{"tagging", "<Tagging><TagSet/></Tagging>", "acl", "public-read"}, []string{put, putACL, putTags}),
		)
		DescribeTable("refuse the upload when one is refused, and ask for none after it",
			func(ctx SpecContext, a policy.Action, want []string) {
				refuse = a
				got, err := asked(ctx, newPostUpload().add("tagging", "<Tagging><TagSet/></Tagging>", "acl", "public-read"))
				Expect(err).To(MatchError(op.ErrAccessDenied))
				Expect(got).To(Equal(want))
			},
			Entry("s3:PutObject", policy.S3PutObject, []string{put}),
			Entry("s3:PutObjectAcl", policy.S3PutObjectAcl, []string{put, putACL}),
			Entry("s3:PutObjectTagging", policy.S3PutObjectTagging, []string{put, putACL, putTags}),
		)

		// The rest run the evaluator, under a policy of plain's that lets every
		// one write under condition alone.
		allowIf := func(u *postUpload, condition string) {
			u.r.Env.Authz = authz.New(authz.DefaultConfig(denc.Tentacle))
			u.r.BucketRec.Attrs[op.AttrIAMPolicy] = []byte(`{"Version": "2012-10-17", "Statement": [{"Effect": "Allow", "Principal": "*",` +
				` "Action": "s3:PutObject*", "Resource": "arn:aws:s3:::plain/*", "Condition": {"StringEquals": {` + condition + `}}}]}`)
		}
		DescribeTable("are judged by the values the form sets, and not by a header's or a query parameter's",
			func(ctx SpecContext, condition string, fields, headers []string, query string) {
				for _, spoofed := range []bool{false, true} {
					u := signedPostUpload(anyValue("acl"), anyValue("tagging"), anyValue("x-amz-server-side-encryption"))
					allowIf(u, condition)
					if spoofed {
						for i := 0; i+1 < len(headers); i += 2 {
							u.r.Header.Set(headers[i], headers[i+1])
						}
						q, err := url.ParseQuery(query)
						Expect(err).NotTo(HaveOccurred())
						u.r.Query = q
					} else {
						u.add(fields...)
					}
					Expect(u.read(ctx)).To(Succeed())
					err := u.op.VerifyPermission(ctx, u.r)
					if spoofed {
						Expect(err).To(MatchError(op.ErrAccessDenied), "sent outside the form")
					} else {
						Expect(err).To(Succeed(), "in the form")
					}
				}
			},
			Entry("the canned ACL", `"s3:x-amz-acl": "bucket-owner-full-control"`, []string{"acl", "bucket-owner-full-control"},
				[]string{"X-Amz-Acl", "bucket-owner-full-control"}, "acl=bucket-owner-full-control&x-amz-acl=bucket-owner-full-control"),
			Entry("a tag", `"s3:RequestObjectTag/a": "b"`,
				[]string{"tagging", "<Tagging><TagSet><Tag><Key>a</Key><Value>b</Value></Tag></TagSet></Tagging>"},
				[]string{"X-Amz-Tagging", "a=b"}, "uploads&x-amz-tagging=a%3Db"),
			Entry("the encryption", `"s3:x-amz-server-side-encryption": "AES256"`, []string{"X-Amz-Server-Side-Encryption", "AES256"},
				nil, "uploads&x-amz-server-side-encryption=AES256"),
		)
		It("see the encryption of the bucket's default", func(ctx SpecContext) {
			u := newPostUpload()
			allowIf(u, `"s3:x-amz-server-side-encryption": "AES256"`)
			Expect(u.read(ctx)).To(Succeed())
			Expect(u.op.VerifyPermission(ctx, u.r)).To(MatchError(op.ErrAccessDenied))
			u.r.BucketRec.Attrs[op.AttrBucketEncryption] = encryptionAttr(aesEncryption())
			Expect(u.read(ctx)).To(Succeed())
			Expect(u.op.VerifyPermission(ctx, u.r)).To(Succeed())
		})
		It("are the form's signer's, and the anonymous user's without a policy", func(ctx SpecContext) {
			for _, c := range []struct {
				u    *postUpload
				want error
			}{{signedPostUpload(), nil}, {newPostUpload(), op.ErrAccessDenied}} {
				c.u.signer = postUser("alice")
				c.u.r.Env.Authz = authz.New(authz.DefaultConfig(denc.Squid))
				Expect(c.u.read(ctx)).To(Succeed())
				if c.want == nil {
					Expect(c.u.op.VerifyPermission(ctx, c.u.r)).To(Succeed())
				} else {
					Expect(c.u.op.VerifyPermission(ctx, c.u.r)).To(MatchError(c.want))
				}
			}
		})
	})

	// The answers are internal/authz/ownershipwrite_test.go's for the other
	// writes: Amazon S3's, but for the grants of an unknown name.
	Describe("the object's ACL", func() {
		for _, setting := range postACLSettings {
			for _, writer := range []string{"bob", op.AnonymousUserID} {
				It("under "+setting.name+", of "+writer+"'s upload, is the one the acl field names", func(ctx SpecContext) {
					for i, canned := range []string{"", "private", "public-read", "bucket-owner-full-control", "no-such-acl"} {
						u := newPostUpload()
						if writer == "bob" {
							u = signedPostUpload(anyValue("acl"))
						}
						if i > 0 {
							u.add("acl", canned)
						}
						if setting.attr != nil {
							u.r.BucketRec.Attrs[acl.AttrOwnershipControls] = setting.attr
						}
						// Headers that name an ACL of any other write.
						u.r.Header.Set("X-Amz-Acl", "public-read-write")
						u.r.Header.Set("X-Amz-Grant-Read", `id="carol"`)
						Expect(u.read(ctx)).To(Succeed(), canned)
						got, err := u.op.ChooseACLForTest(ctx, u.r)
						want := setting.want[i]
						if want.refusal != nil {
							expectRefusal(err, want.refusal, "Bad canned ACLs")
							continue
						}
						Expect(err).NotTo(HaveOccurred(), canned)
						// The bucket's owner owns what the anonymous user writes, who
						// has full control of it all the same.
						writer, owner := u.r.Identity.ACLOwner(), u.r.Identity.ACLOwner()
						if want.full == "alice" {
							writer = postAlice
						}
						if want.full == "alice" || u.r.Identity.Anonymous {
							owner = postAlice
						}
						p := acl.Policy{Owner: owner}
						p.ACL.AddGrant(postFullControl(writer))
						for _, g := range want.extra {
							p.ACL.AddGrant(g)
						}
						Expect(encodedPolicy(got)).To(Equal(encodedPolicy(p)), "acl %q", canned)
						Expect(got.IsPublic()).To(Equal(canned == "public-read"), "acl %q is public", canned)
					}
				})
			}
		}
		It("of an account's user's upload gives the object to the account, by the account's name", func(ctx SpecContext) {
			u := signedPostUpload()
			u.signer.Account = &meta.AccountInfo{ID: "RGW00000000000000001", Name: "Acme"}
			u.signer.Owner = meta.AccountOwner(u.signer.Account.ID)
			Expect(u.read(ctx)).To(Succeed())
			got, err := u.op.ChooseACLForTest(ctx, u.r)
			Expect(err).NotTo(HaveOccurred())
			want := acl.Policy{Owner: acl.Owner{ID: meta.ParseOwner("RGW00000000000000001"), DisplayName: "Acme"}}
			want.ACL.AddGrant(postFullControl(want.Owner))
			Expect(encodedPolicy(got)).To(Equal(encodedPolicy(want)))
		})
		DescribeTable("is refused under the bucket's block of public ACLs when it is public",
			func(ctx SpecContext, block []byte, refuses bool) {
				for _, writer := range []string{"bob", op.AnonymousUserID} {
					for _, canned := range []string{
						"", "private", "bucket-owner-read", "bucket-owner-full-control",
						"public-read", "public-read-write", "authenticated-read",
					} {
						u := newPostUpload()
						if writer == "bob" {
							u = signedPostUpload(anyValue("acl"))
						}
						u.add("acl", canned)
						if block != nil {
							u.r.BucketRec.Attrs[op.AttrPublicAccess] = block
						}
						Expect(u.read(ctx)).To(Succeed(), canned)
						_, err := u.op.ChooseACLForTest(ctx, u.r)
						if refuses && slices.Contains([]string{"public-read", "public-read-write", "authenticated-read"}, canned) {
							Expect(err).To(MatchError(op.ErrAccessDenied), "%s's %q", writer, canned)
						} else {
							Expect(err).NotTo(HaveOccurred(), "%s's %q", writer, canned)
						}
					}
				}
			},
			Entry("one that blocks them", publicAccessAttr(acl.PublicAccessBlock{BlockPublicACLs: true}), true),
			Entry("one that does not decode, which blocks", []byte{0xff}, true),
			Entry("but not one that blocks the rest alone",
				publicAccessAttr(acl.PublicAccessBlock{IgnorePublicACLs: true, BlockPublicPolicy: true, RestrictPublicBuckets: true}), false),
			Entry("nor without one", nil, false),
		)
		It("is refused when the bucket's own does not decode", func(ctx SpecContext) {
			u := newPostUpload()
			u.r.BucketRec.Attrs[meta.AttrACL] = []byte{0xff}
			Expect(u.read(ctx)).To(Succeed())
			_, err := u.op.ChooseACLForTest(ctx, u.r)
			Expect(err).To(MatchError(op.ErrUnknown))
		})
	})

	It("passes a refusal of the hooks through", func(ctx SpecContext) {
		broken := errors.New("broken")
		u := newPostUpload()
		u.op.Form = func(context.Context) (*op.PostForm, error) { return nil, broken }
		Expect(u.read(ctx)).To(MatchError(broken))
		u = signedPostUpload()
		u.authErr = io.ErrUnexpectedEOF
		Expect(u.read(ctx)).To(MatchError(io.ErrUnexpectedEOF))
	})
})

// repeated is a file of n bytes that counts what is read of it.
type repeated struct{ n, taken int64 }

func (f *repeated) Read(p []byte) (int, error) {
	left := f.n - f.taken
	if left == 0 {
		return 0, io.EOF
	}
	n := min(int64(len(p)), left)
	f.taken += n
	return int(n), nil
}

var _ = Describe("a POST object's file", storeless.Spec, func() {
	// sized is a form whose file has size bytes, under a policy that bounds it
	// to minLen and maxLen, and how often its later parts were read.
	sized := func(ctx context.Context, size, minLen, maxLen int64) (*op.PostObject, *repeated, *int) {
		GinkgoHelper()
		u := signedPostUpload(`["content-length-range", ` + strconv.FormatInt(minLen, 10) + `, ` + strconv.FormatInt(maxLen, 10) + `]`)
		file, drained := &repeated{n: size}, 0
		form := u.op.Form
		u.op.Form = func(ctx context.Context) (*op.PostForm, error) {
			f, err := form(ctx)
			f.File, f.Drain = file, func() error { drained++; return nil }
			return f, err
		}
		Expect(u.read(ctx)).To(Succeed())
		return u.op, file, &drained
	}
	DescribeTable("is held to the policy's bounds, compared signed, the maximum after each read with data and the minimum at the end",
		func(ctx SpecContext, size, minLen, maxLen int64, want *op.Error) {
			o, _, drained := sized(ctx, size, minLen, maxLen)
			n, err := io.Copy(io.Discard, o.FileForTest())
			if want != nil {
				Expect(err).To(MatchError(want))
				return
			}
			Expect(err).NotTo(HaveOccurred())
			Expect(n).To(Equal(size))
			Expect(*drained).To(Equal(1))
		},
		Entry("an empty file under a maximum of -1", int64(0), int64(-1), int64(-1), nil),
		Entry("one byte over a maximum of -1", int64(1), int64(-1), int64(-1), op.ErrEntityTooLarge),
		Entry("one byte over a maximum of 0", int64(1), int64(0), int64(0), op.ErrEntityTooLarge),
		Entry("an empty file under a maximum below the minimum", int64(0), int64(10), int64(5), op.ErrEntityTooSmall),
		Entry("a file at a maximum below the minimum", int64(5), int64(10), int64(5), op.ErrEntityTooSmall),
		Entry("a file between a maximum and a minimum above it", int64(7), int64(10), int64(5), op.ErrEntityTooLarge),
		Entry("a file over both", int64(11), int64(10), int64(5), op.ErrEntityTooLarge),
		Entry("a file of the minimum", int64(10), int64(10), int64(20), nil),
		Entry("a file one byte short", int64(9), int64(10), int64(20), op.ErrEntityTooSmall),
		Entry("a file of the maximum", int64(20), int64(10), int64(20), nil),
		Entry("a file one byte over", int64(21), int64(10), int64(20), op.ErrEntityTooLarge),
	)

	It("is read no further than one read past the maximum, nor are the parts after it", func(ctx SpecContext) {
		o, file, drained := sized(ctx, 1<<40, 0, 1<<20)
		body, buf := o.FileForTest(), make([]byte, 64<<10)
		var err error
		for err == nil {
			_, err = body.Read(buf)
		}
		Expect(err).To(MatchError(op.ErrEntityTooLarge))
		Expect(file.taken).To(Equal(int64(1<<20 + 64<<10)))
		_, err = body.Read(buf)
		Expect(err).To(MatchError(op.ErrEntityTooLarge), "read again")
		Expect(file.taken).To(Equal(int64(1<<20 + 64<<10)))
		Expect(*drained).To(BeZero())
	})

	It("is any length without a policy", func(ctx SpecContext) {
		u := newPostUpload()
		Expect(u.read(ctx)).To(Succeed())
		Expect(io.ReadAll(u.op.FileForTest())).To(Equal([]byte("data")))
	})

	It("ends in the error of the parts after it, and in the client's own", func(ctx SpecContext) {
		for _, fail := range []func(f *op.PostForm, err error){
			func(f *op.PostForm, err error) { f.Drain = func() error { return err } },
			func(f *op.PostForm, err error) { f.File = io.MultiReader(strings.NewReader("da"), errReader{err}) },
		} {
			u, form := newPostUpload(), &op.PostForm{}
			open := u.op.Form
			u.op.Form = func(ctx context.Context) (*op.PostForm, error) {
				f, err := open(ctx)
				form = f
				fail(form, op.ErrRequestTimeout)
				return form, err
			}
			Expect(u.read(ctx)).To(Succeed())
			body := u.op.FileForTest()
			_, err := io.ReadAll(body)
			Expect(err).To(MatchError(op.ErrRequestTimeout))
			_, err = body.Read(make([]byte, 1))
			Expect(err).To(MatchError(op.ErrRequestTimeout), "read again")
		}
	})

	It("ends as well when its last bytes come with io.EOF", func(ctx SpecContext) {
		for minLen, want := range map[string]error{"4": nil, "5": op.ErrEntityTooSmall} {
			u := signedPostUpload(`["content-length-range", ` + minLen + `, 20]`)
			open, drained := u.op.Form, 0
			u.op.Form = func(ctx context.Context) (*op.PostForm, error) {
				f, err := open(ctx)
				f.File, f.Drain = iotest.DataErrReader(strings.NewReader("data")), func() error { drained++; return nil }
				return f, err
			}
			Expect(u.read(ctx)).To(Succeed())
			data, err := io.ReadAll(u.op.FileForTest())
			Expect(string(data)).To(Equal("data"))
			Expect(drained).To(Equal(1))
			if want == nil {
				Expect(err).NotTo(HaveOccurred())
			} else {
				Expect(err).To(MatchError(want))
			}
		}
	})

	It("answers the error of the parts after it ahead of a minimum it falls short of", func(ctx SpecContext) {
		u := signedPostUpload(`["content-length-range", 10, 20]`)
		open := u.op.Form
		u.op.Form = func(ctx context.Context) (*op.PostForm, error) {
			f, err := open(ctx)
			f.Drain = func() error { return op.ErrRequestTimeout }
			return f, err
		}
		Expect(u.read(ctx)).To(Succeed())
		_, err := io.ReadAll(u.op.FileForTest())
		Expect(err).To(MatchError(op.ErrRequestTimeout))
	})
})
