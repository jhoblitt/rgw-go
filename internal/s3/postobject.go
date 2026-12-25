package s3

import (
	"context"
	"encoding/xml"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"strconv"
	"strings"

	"github.com/jhoblitt/rgw-go/internal/op"
	"github.com/jhoblitt/rgw-go/internal/rgwtext"
	"github.com/jhoblitt/rgw-go/internal/xmltext"
)

// postObjectRoutes is the browser-based POST object route, of a bucket and,
// the key in its path unread, of an object. It takes auth because radosgw
// authenticates the form inside the op, in RGWPostObj_ObjStore_S3::get_policy
// (https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_rest_s3.cc#L3190 at v19.2.7,
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_rest_s3.cc#L3326 at v20.2.4).
func postObjectRoutes(_ *op.Env, auth Authenticator) []routeSet {
	routes := map[string]HandlerFunc{"post_obj": func(ctx context.Context, w http.ResponseWriter, r *op.Request) error {
		return postObject(ctx, w, r, auth)
	}}
	return []routeSet{{scope: op.ScopeBucket, handlers: routes}, {scope: op.ScopeObject, handlers: routes}}
}

// maxFormRefusalLogged bounds what is logged of a form's refusal, which quotes
// the policy and the names of the form's fields as long as the client made
// them.
const maxFormRefusalLogged = 1024

// postObject is post_obj, whose op reads the form once the bucket is loaded, so
// that a refusal of the Content-Type, and the 100 Continue that net/http sends
// with the body's first read, come after a refusal of the bucket, as in
// radosgw's get_params. What the form holds is drawn from the memory budget
// until the request ends.
func postObject(ctx context.Context, w http.ResponseWriter, r *op.Request, auth Authenticator) error {
	o := newPostObject(r, auth)
	if err := op.Run(ctx, o, r); err != nil {
		if slog.Default().Enabled(ctx, slog.LevelDebug) && !op.ClientGone(ctx, err) {
			slog.DebugContext(ctx, "POST object refused",
				slog.String("code", op.ErrorCode(err)), slog.String("error", rgwtext.Clip(err.Error(), maxFormRefusalLogged)))
		}
		return err
	}
	return writePostObjectResponse(w, r, o)
}

// newPostObject is the op of r, whose form its credentials' auth judges.
func newPostObject(r *op.Request, auth Authenticator) *op.PostObject {
	form := &postForm{r: r, auth: auth}
	return &op.PostObject{
		Form:            form.read,
		Authenticate:    form.authenticate,
		AskedEncryption: func(r *op.Request) (asked, sent map[string]string) { return askedEncryption(r, false) },
		Secure:          secure,
	}
}

// postForm is the form of one POST object as its op's hooks take it.
type postForm struct {
	r      *op.Request
	auth   Authenticator
	reader *formReader
}

// defaultMaxChunkSize is rgw_max_chunk_size's default.
const defaultMaxChunkSize = 4 << 20

// read is op.PostObject's Form. It keeps none of the form but the reader.
func (f *postForm) read(ctx context.Context) (*op.PostForm, error) {
	maxLine := defaultMaxChunkSize
	if f.r.Env.Conf != nil {
		if v, err := f.r.Env.Conf.Size("rgw_max_chunk_size"); err == nil {
			maxLine = int(min(v, 1<<31-1)) //nolint:gosec // within int
		}
	}
	fr, err := newFormReader(f.r.Body, header(f.r, "Content-Type"), maxLine)
	if err != nil {
		return nil, err
	}
	if f.r.Env.FormShare != nil {
		share := f.r.Env.FormShare(ctx)
		fr.hold = func(n int64) error { return share.Hold(ctx, n) }
	}
	f.reader = fr
	fields, file, err := fr.Fields()
	if err != nil {
		return nil, err
	}
	name := file.Filename
	file.Filename = ""
	return &op.PostForm{Fields: fields.All(), Filename: name, File: file, Drain: fr.Drain, Judged: fr.judged}, nil
}

// authenticate is op.PostObject's Authenticate. It logs a failure as the
// request's own authentication does (LogAuthError), and returns its answer
// alone, since its cause can name the credentials. Only an authenticated
// form's policy is parsed, so its cost is drawn here.
func (f *postForm) authenticate(ctx context.Context, creds op.BrowserUploadCredentials) error {
	res, err := f.auth.AuthenticateBrowserUpload(ctx, creds)
	switch {
	case op.ClientGone(ctx, err):
		return err
	case err != nil:
		LogAuthError(ctx, err)
		return op.AsError(err)
	}
	ApplyAuth(f.r, res)
	return f.reader.holdBeside(formFieldCost*f.reader.read + formPolicyCost*int64(len(creds.Policy)))
}

// postResponse is the document of a 201
// (https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_rest_s3.cc#L3382-L3405 at v19.2.7,
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_rest_s3.cc#L3518-L3541 at v20.2.4).
type postResponse struct {
	XMLName  xml.Name     `xml:"PostResponse"`
	Location xmltext.Text `xml:"Location"`
	Tenant   xmltext.Text `xml:"Tenant,omitempty"`
	Bucket   xmltext.Text `xml:"Bucket"`
	Key      xmltext.Text `xml:"Key"`
	ETag     xmltext.Text `xml:"ETag"`
}

// writePostObjectResponse is RGWPostObj_ObjStore_S3::send_response of a stored
// file
// (https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_rest_s3.cc#L3305-L3420 at v19.2.7,
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_rest_s3.cc#L3441-L3556 at v20.2.4):
// 303 to the form's success_action_redirect; without one, its
// success_action_status of 200 or 201, the latter with a document; and
// otherwise 204, which alone carries the ETag header. The document has no XML
// declaration, since nothing calls dump_start. A field Amazon S3 would
// not take counts as absent (docs/differences.md, "A POST object's success
// fields are read as Amazon S3 reads them").
func writePostObjectResponse(w http.ResponseWriter, r *op.Request, o *op.PostObject) error {
	h := w.Header()
	SetContentLength(h, 0)
	if to, ok := postRedirect(r, o); ok {
		SetHeader(h, "Location", to)
		writeEmpty(w, r, http.StatusSeeOther)
		return nil
	}
	v, _ := o.Field("success_action_status")
	status, _ := strconv.ParseInt(v, 10, 32) //nolint:errcheck // what is no number is no status
	switch status {
	case http.StatusOK:
		writeEmpty(w, r, http.StatusOK)
	case http.StatusCreated:
		doc, err := xml.Marshal(postResponse{
			Location: xmltext.Text(postLocation(r)), Tenant: xmltext.Text(r.Tenant),
			Bucket: xmltext.Text(r.Bucket), Key: xmltext.Text(r.Object.Name), ETag: quotedETag(o.ETag),
		})
		if err != nil {
			return fmt.Errorf("encoding a POST object's response: %w", err)
		}
		SetCommonHeaders(w, r)
		h.Set("Content-Type", "application/xml")
		SetContentLength(h, uint64(len(doc)))
		w.WriteHeader(http.StatusCreated)
		_, _ = w.Write(doc) //nolint:errcheck,gosec // a failed write means the client is gone, and the document's text is escaped
	default:
		SetHeader(h, "ETag", `"`+o.ETag+`"`)
		writeEmpty(w, r, http.StatusNoContent)
	}
	return nil
}

// postRedirect is the success_action_redirect with the tenant, if there is one,
// the bucket, the key and the ETag, each url-encoded, as its query, and false
// for a form whose field is absent, empty or no URL.
func postRedirect(r *op.Request, o *op.PostObject) (string, bool) {
	to, ok := o.Field("success_action_redirect")
	if !ok || to == "" {
		return "", false
	}
	if _, err := url.Parse(to); err != nil {
		return "", false
	}
	var b strings.Builder
	b.WriteString(to)
	b.WriteByte('?')
	if r.Tenant != "" {
		b.WriteString("tenant=" + op.URLEncode(r.Tenant, true) + "&")
	}
	b.WriteString("bucket=" + op.URLEncode(r.Bucket, true) + "&key=" + op.URLEncode(r.Object.Name, true) +
		"&etag=" + op.URLEncode(`"`+o.ETag+`"`, true))
	return b.String(), true
}

// postLocation is the 201's Location: domainURI, then the names, each
// url-encoded, its slashes too, where completeLocation's are not.
func postLocation(r *op.Request) string {
	bucket := op.URLEncode(r.Bucket, true)
	if r.Tenant != "" {
		bucket = op.URLEncode(r.Tenant, true) + ":" + bucket
	}
	return domainURI(r) + "/" + bucket + "/" + op.URLEncode(r.Object.Name, true)
}
