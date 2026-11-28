package s3

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"maps"
	"mime/multipart"
	"regexp"
	"slices"
	"strings"
	"testing"
	"testing/iotest"

	"github.com/jhoblitt/rgw-go/internal/op"
)

// fuzzBoundary is the boundary of the forms FuzzFormReader writes.
const fuzzBoundary = "fuzz-boundary-7d1f"

// formOutcome is what a formReader makes of a body: the fields before the
// file, the file part and its data, and each step's refusal.
type formOutcome struct {
	fields, filename          string
	hasFile                   bool
	file                      []byte
	err, fileErr, drainErr    string
	fieldsRead, longestInForm int
}

// readForm reads src as a POST form through each step the handler takes,
// the file in reads of size bytes, and checks what any body may give: every
// refusal a 400 *op.Error, a field no longer than maxLine, and a file part
// exactly when Fields does not refuse.
func readForm(t *testing.T, src io.Reader, contentType string, maxLine, size int) formOutcome {
	t.Helper()
	refusal := func(step string, err error) string {
		if opErr, ok := errors.AsType[*op.Error](err); !ok || opErr.Status != 400 {
			t.Fatalf("%s refuses with %T %v", step, err, err)
		}
		return err.Error()
	}
	var out formOutcome
	fr, err := newFormReader(src, contentType, maxLine)
	if err != nil {
		out.err = refusal("newFormReader", err)
		return out
	}
	fields, file, err := fr.Fields()
	var b strings.Builder
	for name, value := range fields.All() {
		fmt.Fprintf(&b, "%q=%q\n", name, value)
		out.fieldsRead++
		out.longestInForm = max(out.longestInForm, len(value))
	}
	out.fields = b.String()
	switch {
	case out.longestInForm > max(maxLine, 1):
		t.Fatalf("a field of %d bytes with a longest line of %d", out.longestInForm, maxLine)
	case (err == nil) != (file != nil):
		t.Fatalf("Fields gives the file %v and %v", file, err)
	case err != nil:
		out.err = refusal("Fields", err)
		return out
	}
	out.hasFile, out.filename = true, file.Filename
	buf := make([]byte, size)
	for idle := 0; ; {
		n, err := file.Read(buf)
		out.file = append(out.file, buf[:n]...)
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			out.fileErr = refusal("the file's Read", err)
			return out
		}
		if n > 0 {
			idle = 0
		} else if idle++; idle > 4 {
			t.Fatalf("the file's Read makes no progress after %d bytes", len(out.file))
		}
	}
	if err := fr.Drain(); err != nil {
		out.drainErr = refusal("Drain", err)
	}
	return out
}

var fuzzFieldName = regexp.MustCompile(`^[A-Za-z0-9_-]{1,64}$`)

// FuzzFormReader reads arbitrary bytes as a POST object form, and reads
// back a form mime/multipart writes. The reader must not panic or stall,
// must refuse only with a 400 *op.Error, must keep each field within the
// longest line and the file within the body, and must give the same fields,
// file and refusals however the body arrives: whole, a byte at a time, and
// with io.EOF on its last read. From a form written by mime/multipart with
// the fuzzed fields, the fuzzed file and a field after it, it must give back
// those fields, a later one of a name replacing an earlier, and the file's
// bytes whole. go test runs the seeds; go test -fuzz=FuzzFormReader explores
// from them.
func FuzzFormReader(f *testing.F) {
	const b = "--" + fuzzBoundary
	for _, body := range []string{
		b + "\r\nContent-Disposition: form-data; name=\"key\"\r\n\r\nfoo.txt\r\n" + b + "\r\nContent-Disposition: form-data; name=\"file\"; filename=\"a.txt\"\r\n\r\nhello\r\n" + b + "--\r\n",
		"preamble\r\n" + b + " \t\r\nContent-Disposition: form-data; name=file\r\nContent-Type: text/plain\r\n\r\nhello\r\n" + b + "--",
		b + "\r\nContent-Disposition: form-data; name=\"a\"\r\n\r\n1\r\n" + b + "\r\ncontent-disposition: form-data; NAME=\"A\"; name=\"a;b\"\r\n\r\n2\r\n" + b + "--\r\n",
		b + "\r\nContent-Disposition: form-data; name=\"FILE\"\r\n\r\nhel\r\n" + b + "lo\r\n" + b + "x\r\n" + b + "\r\nContent-Disposition: form-data; name=\"after\"\r\n\r\nx\r\n" + b + "--\r\n",
		b + "\r\nno colon\r\n\r\nx\r\n" + b + "--\r\n",
		b + "\r\nContent-Disposition: form-data; name=\"file\"\r\n\r\nhello",
		b + "--\r\n", b + "-", b, "", "\r\n", b + "\r\n\r\n\r\n" + b + "--x\r\n",
		b + "\r\nContent-Disposition: form-data; name=\"a\x01\"\r\n\r\n1\r\n" + b + "--\r\n",
	} {
		f.Add([]byte(body), "key=foo.txt\nacl=private\nKEY=bar", []byte("hello\r\nworld"), uint16(8), uint16(7))
	}
	f.Fuzz(func(t *testing.T, body []byte, fieldsText string, file []byte, maxLine, size uint16) {
		if len(body) > 16<<10 || len(fieldsText) > 4096 || len(file) > 8<<10 {
			return
		}
		contentType := "multipart/form-data; boundary=" + fuzzBoundary
		readSize := int(size)%4096 + 1
		whole := readForm(t, bytes.NewReader(body), contentType, int(maxLine), readSize)
		if len(whole.file) > len(body) {
			t.Fatalf("%q gives a file of %d bytes", body, len(whole.file))
		}
		for name, src := range map[string]io.Reader{
			"a byte at a time":             iotest.OneByteReader(bytes.NewReader(body)),
			"with io.EOF on its last read": iotest.DataErrReader(bytes.NewReader(body)),
		} {
			other := readForm(t, src, contentType, int(maxLine), 1)
			if other.fields != whole.fields || other.hasFile != whole.hasFile || other.filename != whole.filename || !bytes.Equal(other.file, whole.file) ||
				other.err != whole.err || other.fileErr != whole.fileErr || other.drainErr != whole.drainErr {
				t.Fatalf("%q with a longest line of %d reads as %+v whole and as %+v %s", body, maxLine, whole, other, name)
			}
		}

		// The longest line bounds a part's header lines too, so the written
		// form is read with room for the ones mime/multipart writes.
		limit := 1024 + int(maxLine)
		var form bytes.Buffer
		w := multipart.NewWriter(&form)
		if err := w.SetBoundary(fuzzBoundary); err != nil {
			t.Fatal(err)
		}
		type field struct{ name, value string }
		sent := map[string]*field{}
		for line := range strings.SplitSeq(fieldsText, "\n") {
			name, value, ok := strings.Cut(line, "=")
			if !ok || !fuzzFieldName.MatchString(name) || strings.EqualFold(name, "file") || len(value) > limit || strings.Contains(value, fuzzBoundary) {
				continue
			}
			if err := w.WriteField(name, value); err != nil {
				t.Fatal(err)
			}
			if e, seen := sent[lowerASCIIString(name)]; seen {
				e.value = value
			} else {
				sent[lowerASCIIString(name)] = &field{name, value}
			}
		}
		if bytes.Contains(file, []byte(fuzzBoundary)) || form.Len() > limit+formFieldsAllowance {
			return
		}
		part, err := w.CreateFormFile("file", "upload.bin")
		if err == nil {
			_, err = part.Write(file)
		}
		if err == nil {
			err = w.WriteField("after", "x")
		}
		if err == nil {
			err = w.Close()
		}
		if err != nil {
			t.Fatal(err)
		}
		var want strings.Builder
		for _, k := range slices.Sorted(maps.Keys(sent)) {
			fmt.Fprintf(&want, "%q=%q\n", sent[k].name, sent[k].value)
		}
		got := readForm(t, bytes.NewReader(form.Bytes()), w.FormDataContentType(), limit, readSize)
		if got.err != "" || got.fileErr != "" || got.drainErr != "" || got.fields != want.String() || got.filename != "upload.bin" || !bytes.Equal(got.file, file) {
			t.Fatalf("%q reads as %+v, where its fields are %q and its file %q", form.Bytes(), got, want.String(), file)
		}
	})
}

// FuzzParseCopySource reads arbitrary x-amz-copy-source values, and the
// value written for a fuzzed tenant, bucket, key and version. The parse must
// not panic and must agree with op.CopySourceBucket, which the handler asks
// before it authenticates: both take a value or neither does, but for a
// bucket that ends at its colon, and the bucket one reads is the other's,
// with its tenant. A source it accepts has a key, and a tenant only from the
// value or the default. A source written as an SDK writes it reads back to
// the names it was written from. go test runs the seeds; go test
// -fuzz=FuzzParseCopySource explores from them.
func FuzzParseCopySource(f *testing.F) {
	for _, seed := range []string{
		"/bucket/key", "bucket/key", "bucket/a/b/c", "/t:bucket/key?versionId=v1", "bucket/key?versionId=a+b&versionId=c%20d", "bucket",
		"bucket/", "/", "", "//key", ":bucket/key", "t:/key", "bucket%2Fkey", "bucket/key%3FversionId=v", "bucket/k?x=1", "b/%zz", "b/k%",
		"bucket/key?versionId", "bucket/key??versionId=v", "bucket/k\x00y?versionId=\x00",
	} {
		f.Add(seed, "tenant", "bucket", "key", "v1")
	}
	f.Fuzz(func(t *testing.T, value, tenant, bucket, name, version string) {
		if len(value) > 1024 || len(tenant) > 64 || len(bucket) > 64 || len(name) > 256 || len(version) > 64 {
			return
		}
		gotTenant, gotBucket, key, ok := parseCopySource(value, "default")
		token, parsed := op.CopySourceBucket(value)
		switch {
		case ok && (!parsed || token != gotBucket && token != gotTenant+":"+gotBucket):
			t.Fatalf("%q reads as %q:%q, where op.CopySourceBucket gives %q, %t", value, gotTenant, gotBucket, token, parsed)
		case !ok && parsed && !strings.HasSuffix(token, ":"):
			t.Fatalf("%q is refused, where op.CopySourceBucket gives %q", value, token)
		case !ok && (gotTenant != "" || gotBucket != "" || key.Name != "" || key.Instance != ""):
			t.Fatalf("%q is refused with %q:%q/%+v", value, gotTenant, gotBucket, key)
		case ok && (key.Name == "" || strings.Contains(gotBucket, "/") || gotTenant != "default" && !strings.Contains(token, ":")):
			t.Fatalf("%q reads as %q:%q/%+v", value, gotTenant, gotBucket, key)
		}

		if bucket == "" || name == "" || strings.ContainsAny(bucket, "/:") || strings.Contains(tenant, "/") || strings.Contains(tenant, ":") {
			return
		}
		escape := func(s string, keepSlash bool) string {
			var b strings.Builder
			for i := range len(s) {
				c := s[i]
				if isASCIIAlnum(c) || strings.IndexByte("-_.~", c) >= 0 || c == '/' && keepSlash {
					b.WriteByte(c)
					continue
				}
				fmt.Fprintf(&b, "%%%02X", c)
			}
			return b.String()
		}
		written := "/" + escape(tenant, false) + "%3A" + escape(bucket, false) + "/" + escape(name, true)
		if version != "" {
			written += "?versionId=" + escape(version, false)
		}
		gotTenant, gotBucket, key, ok = parseCopySource(written, "default")
		if !ok || gotTenant != tenant || gotBucket != bucket || key.Name != name || key.Instance != version {
			t.Fatalf("%q, written for %q:%q/%q at %q, reads as %q:%q/%+v, %t", written, tenant, bucket, name, version, gotTenant, gotBucket, key, ok)
		}
	})
}
