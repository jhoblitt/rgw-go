package s3

import (
	"errors"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/jhoblitt/rgw-go/internal/denc"
	"github.com/jhoblitt/rgw-go/internal/meta"
	"github.com/jhoblitt/rgw-go/internal/op"
	"github.com/jhoblitt/rgw-go/internal/xmltext"
)

// maxFuzzBody is the longest body the target feeds.
const maxFuzzBody = 64 << 10

// maxRefusal is the longest text a refusal of a body may have.
const maxRefusal = 1024

// fuzzZone is a zone of one release; nothing else of it is asked.
type fuzzZone struct {
	op.ZoneInfo
	release denc.Release
}

func (z fuzzZone) Release() denc.Release { return z.release }

// fuzzRequestBodies are the bodies the specs read and refuse for the three
// documents the package parses itself.
func fuzzRequestBodies() []string {
	const (
		ns     = ` xmlns="http://s3.amazonaws.com/doc/2006-03-01/"`
		vHead  = `<VersioningConfiguration` + ns + `>`
		vTail  = `</VersioningConfiguration>`
		object = "<Object><Key>k</Key><VersionId>v</VersionId><ETag>e</ETag><Size>5</Size>" +
			"<LastModifiedTime>Mon, 28 Sep 2026 12:00:00 GMT</LastModifiedTime></Object>"
	)
	return []string{
		"",
		vHead + `<Status>Enabled</Status>` + vTail,
		vHead + `<MfaDelete>Disabled</MfaDelete><Status>Suspended</Status>` + vTail,
		"\xef\xbb\xbf<?xml version=\"1.0\"?>" + vHead + "\n  <Status>&#69;nabled</Status>\n" + vTail + "\n",
		vHead + `<Status><![CDATA[Suspended]]></Status><Foo>x</Foo>` + vTail,
		vHead + `<Status id="1">Ena<!-- c -->bled</Status>` + vTail,
		vHead + `<Status>Suspended</Status><Status>Enabled</Status>` + vTail,
		vHead + `<Status> Enabled</Status>` + vTail,
		vHead + `<Status>Enabled</Status><MfaDelete>true</MfaDelete>` + vTail,
		vHead + vTail,
		`<s3:VersioningConfiguration xmlns:s3="http://s3.amazonaws.com/doc/2006-03-01/"><s3:Status>Enabled</s3:Status></s3:VersioningConfiguration>`,
		vHead + `<Status>Enabled</Status>`,
		"<Delete/>",
		"<Delete>",
		"<Remove/>",
		"<Delete><Object/></Delete>",
		"<Delete><Quiet>TRUE</Quiet>" + object + "<Object><Key>a&amp;b</Key><VersionId></VersionId></Object></Delete>",
		"<Delete><Object><Key>k</Key><ETag></ETag><Size>-1</Size></Object><Other><Object><Key>inner</Key></Object></Other></Delete>",
		"<Delete><Object><Key>k</Key><Size>5 </Size></Object></Delete>",
		"<Delete><Object><Key>k</Key><LastModifiedTime></LastModifiedTime></Object></Delete>",
		"<Delete><Object><Key>k</Key><LastModifiedTime>Mon%2C%2028%20Sep%202026%2012%3A00%3A00%20GMT</LastModifiedTime></Object></Delete>",
		"<Delete><Object><Key></Key></Object></Delete>",
		"<Delete><Other><Object/></Other></Delete>",
		`<CreateBucketConfiguration` + ns + `><LocationConstraint>us-east-1</LocationConstraint></CreateBucketConfiguration>`,
		`<CreateBucketConfiguration><LocationConstraint>default:placement</LocationConstraint><BucketIndex><Type>normal</Type><NumShards>11</NumShards></BucketIndex></CreateBucketConfiguration>`,
		`<CreateBucketConfiguration><BucketIndex><Type>INDEXLESS</Type></BucketIndex></CreateBucketConfiguration>`,
		`<CreateBucketConfiguration><BucketIndex><Type>Indexless</Type><NumShards>1</NumShards></BucketIndex></CreateBucketConfiguration>`,
		`<CreateBucketConfiguration><BucketIndex><Type>Normal</Type><NumShards>0</NumShards></BucketIndex></CreateBucketConfiguration>`,
		`<CreateBucketConfiguration><BucketIndex><Type>Normal</Type><NumShards>+1</NumShards></BucketIndex></CreateBucketConfiguration>`,
		`<CreateBucketConfiguration><BucketIndex><Type>Normal</Type><NumShards>4294967296</NumShards></BucketIndex></CreateBucketConfiguration>`,
		`<CreateBucketConfiguration><BucketIndex><Type>Normal</Type><NumShards>70000</NumShards></BucketIndex></CreateBucketConfiguration>`,
		`<CreateBucketConfiguration><BucketIndex><Type>Sharded</Type></BucketIndex></CreateBucketConfiguration>`,
		`<CreateBucketConfiguration><BucketIndex/></CreateBucketConfiguration>`,
		`<CreateBucketConfiguration/>`,
		`<CreateBucket><LocationConstraint>x</LocationConstraint></CreateBucket>`,
	}
}

// FuzzRequestBodies reads one arbitrary body as each document the package
// parses itself: a VersioningConfiguration, a Delete on both releases and a
// CreateBucketConfiguration on both. Each refusal must be the S3 error its
// parser documents, short, with one of radosgw's messages or none. What a
// parser accepts must be what the body's own tree holds, read without it:
// the first Status and MfaDelete, each exactly a value radosgw takes; every
// Object of the root with its key, the same entries on both releases; the
// LocationConstraint, and on Tentacle a BucketIndex whose Type is Normal or
// Indexless with ASCII letters folded, as boost::iequals folds them. A
// versioning document or a delete written back from what was read must read
// as the same.
func FuzzRequestBodies(f *testing.F) {
	for _, b := range fuzzRequestBodies() {
		f.Add([]byte(b))
	}
	f.Fuzz(func(t *testing.T, body []byte) {
		if len(body) > maxFuzzBody {
			return
		}
		root, treeErr := xmltext.Parse(body)
		checkVersioning(t, body, root, treeErr)
		checkDelete(t, body, root, treeErr)
		checkCreateBucket(t, body, root, treeErr)
	})
}

func checkVersioning(t *testing.T, body []byte, root *xmltext.Element, treeErr error) {
	t.Helper()
	status, mfa, err := parseVersioningConfiguration(body)
	if err != nil {
		if !errors.Is(err, op.ErrMalformedXML) || op.AsError(err).Message != "" || len(err.Error()) > maxRefusal || status != 0 || mfa != nil {
			t.Fatalf("%q as a versioning configuration: %v", body, err)
		}
		return
	}
	if treeErr != nil || root.Name != "VersioningConfiguration" {
		t.Fatalf("%q: read as a versioning configuration, its tree is %v, %v", body, root, treeErr)
	}
	want := map[op.VersioningStatus]string{op.VersioningEnabled: "Enabled", op.VersioningSuspended: "Suspended"}[status]
	if s := root.FindFirst("Status"); s == nil || want == "" || s.Text != want {
		t.Fatalf("%q: read as status %d", body, status)
	}
	doc := `<VersioningConfiguration xmlns="` + xmlnsS3 + `"><Status>` + want + `</Status>`
	switch m := root.FindFirst("MfaDelete"); {
	case (m == nil) != (mfa == nil):
		t.Fatalf("%q: read with MfaDelete %v", body, mfa)
	case m != nil:
		if m.Text != map[bool]string{true: "Enabled", false: "Disabled"}[*mfa] {
			t.Fatalf("%q: read with MfaDelete %t", body, *mfa)
		}
		doc += `<MfaDelete>` + m.Text + `</MfaDelete>`
	}
	doc += `</VersioningConfiguration>`
	againStatus, againMFA, err := parseVersioningConfiguration([]byte(doc))
	if err != nil || againStatus != status || !reflect.DeepEqual(againMFA, mfa) {
		t.Fatalf("%q: written back as %q it reads as %d, %v, %v", body, doc, againStatus, againMFA, err)
	}
}

func checkDelete(t *testing.T, body []byte, root *xmltext.Element, treeErr error) {
	t.Helper()
	entries, quiet, err := parseDelete(body, denc.Squid)
	tentacle, tentacleQuiet, tentacleErr := parseDelete(body, denc.Tentacle)
	if (err == nil) != (tentacleErr == nil) || quiet != tentacleQuiet || !reflect.DeepEqual(entries, tentacle) {
		t.Fatalf("%q as a delete: %v, %t, %v on Squid and %v, %t, %v on Tentacle", body, entries, quiet, err, tentacle, tentacleQuiet, tentacleErr)
	}
	if err != nil {
		msg := op.AsError(tentacleErr).Message
		if !errors.Is(err, op.ErrInvalidArgument) || op.AsError(err).Message != "" || !errors.Is(tentacleErr, op.ErrMalformedXML) ||
			(msg != "Failed to parse xml input" && msg != "Missing require element Delete") || entries != nil || quiet {
			t.Fatalf("%q as a delete: %v on Squid, %v on Tentacle", body, err, tentacleErr)
		}
		return
	}
	if treeErr != nil || root.Name != "Delete" {
		t.Fatalf("%q: read as a delete, its tree is %v, %v", body, root, treeErr)
	}
	objects := slices.Collect(root.Find("Object"))
	if len(objects) != len(entries) {
		t.Fatalf("%q: %d entries for %d objects", body, len(entries), len(objects))
	}
	var doc strings.Builder
	doc.WriteString("<Delete>")
	if quiet {
		doc.WriteString("<Quiet>true</Quiet>")
	}
	rewritable := true
	for i, e := range entries {
		key := objects[i].FindFirst("Key")
		if key == nil || key.Text == "" || e.Key.Name != key.Text {
			t.Fatalf("%q: entry %d names %q", body, i, e.Key.Name)
		}
		doc.WriteString("<Object><Key>" + xmltext.Escape(e.Key.Name) + "</Key><VersionId>" + xmltext.Escape(e.Key.Instance) + "</VersionId>")
		if e.IfMatch != nil {
			doc.WriteString("<ETag>" + xmltext.Escape(*e.IfMatch) + "</ETag>")
		}
		if e.IfMatchSize != nil {
			doc.WriteString("<Size>" + strconv.FormatInt(int64(*e.IfMatchSize), 10) + "</Size>") //nolint:gosec // the size was read as an int64
		}
		rewritable = rewritable && e.IfMatchLastModified.IsZero()
		doc.WriteString("</Object>")
	}
	doc.WriteString("</Delete>")
	if !rewritable {
		return
	}
	again, againQuiet, err := parseDelete([]byte(doc.String()), denc.Tentacle)
	if err != nil || againQuiet != quiet || !reflect.DeepEqual(again, entries) {
		t.Fatalf("%q: written back as %q it reads as %v, %t, %v, not %v", body, doc.String(), again, againQuiet, err, entries)
	}
}

// createBucketRootMessage is the message for a document with another root, the
// one refusal of a parsed document that Squid makes.
const createBucketRootMessage = "Missing required element CreateBucketConfiguration"

// createBucketMessages are the messages of a CreateBucketConfiguration's
// refusals, none for a document that does not parse.
var createBucketMessages = []string{
	"",
	createBucketRootMessage,
	"Missing required element Type in BucketIndex",
	"Unknown Type in BucketIndex",
	"NumShards requires Type to be Normal",
	"Failed to parse integer NumShards in BucketIndex",
	"NumShards must be greater than 0",
	"NumShards cannot exceed " + strconv.Itoa(defaultMaxDynamicShards),
}

func checkCreateBucket(t *testing.T, body []byte, root *xmltext.Element, treeErr error) {
	t.Helper()
	for _, rel := range []denc.Release{denc.Squid, denc.Tentacle} {
		r := &op.Request{Env: &op.Env{Zone: fuzzZone{release: rel}}}
		lc, index, err := parseCreateBucketConfiguration(r, body)
		if err != nil {
			msg := op.AsError(err).Message
			if !errors.Is(err, op.ErrInvalidArgument) || !slices.Contains(createBucketMessages, msg) || (rel == denc.Squid && msg != "" && msg != createBucketRootMessage) || lc != "" || index != nil {
				t.Fatalf("%q as a bucket configuration on %s: %v", body, rel, err)
			}
			continue
		}
		if treeErr != nil || root.Name != "CreateBucketConfiguration" {
			t.Fatalf("%q: read as a bucket configuration on %s, its tree is %v, %v", body, rel, root, treeErr)
		}
		constraint := root.FindFirst("LocationConstraint")
		if (constraint == nil && lc != "") || (constraint != nil && lc != constraint.Text) {
			t.Fatalf("%q: read with the constraint %q on %s", body, lc, rel)
		}
		bi := root.FindFirst("BucketIndex")
		if (index != nil) != (bi != nil && rel == denc.Tentacle) {
			t.Fatalf("%q: read with index %+v on %s", body, index, rel)
		}
		if index == nil {
			continue
		}
		typ := bi.FindFirst("Type")
		if typ == nil || (!iequals(typ.Text, "Normal") && !iequals(typ.Text, "Indexless")) {
			t.Fatalf("%q: read with a BucketIndex whose Type is %v", body, typ)
		}
		if (index.Type == meta.IndexIndexless) != iequals(typ.Text, "Indexless") {
			t.Fatalf("%q: read %q as index type %s", body, typ.Text, index.Type)
		}
		shards := uint64(0)
		if n := bi.FindFirst("NumShards"); n != nil {
			v, err := strconv.ParseUint(n.Text, 10, 32)
			if err != nil || v == 0 || v > defaultMaxDynamicShards || !iequals(typ.Text, "Normal") || strings.Trim(n.Text, "0123456789") != "" {
				t.Fatalf("%q: read with a BucketIndex of type %q and %q shards", body, typ.Text, n.Text)
			}
			shards = v
		}
		if uint64(index.Shards) != shards {
			t.Fatalf("%q: read %d shards as %d", body, shards, index.Shards)
		}
	}
}

// iequals is boost::iequals in the C locale: equal lengths, and bytes equal
// once ASCII letters are folded.
func iequals(a, b string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range len(a) {
		x, y := a[i], b[i]
		if 'A' <= x && x <= 'Z' {
			x += 'a' - 'A'
		}
		if 'A' <= y && y <= 'Z' {
			y += 'a' - 'A'
		}
		if x != y {
			return false
		}
	}
	return true
}
