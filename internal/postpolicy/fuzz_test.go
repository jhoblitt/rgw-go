package postpolicy_test

import (
	"errors"
	"maps"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jhoblitt/rgw-go/internal/postpolicy"
)

// fuzzSeeds are s3-tests' POST policy documents (test_s3.py at the pinned
// s3-tests), as json.JSONEncoder writes them, the forms JSONParser reads
// differently from Go's Unmarshal, and a policy for each of json_spirit's
// grammar cases: stray commas, C white space, raw control and non-UTF-8
// bytes, dropped and non-hex escapes, signs, leading zeros and bare dots,
// each half of a surrogate pair alone, the long integer part, and the forms
// rgw-go refuses.
func fuzzSeeds() []string {
	exp := `"expiration": "2030-01-01T00:00:00Z"`
	base := `{"bucket": "bkt"}, ["starts-with", "$key", "foo"], {"acl": "private"}, ["starts-with", "$Content-Type", "text/plain"]`
	return []string{
		`{` + exp + `,, "conditions": [{"bucket": "bkt"},, ["eq", "$key", "k"],],}`,
		"{\f" + exp + ",\v\"conditions\":\r[{\"bucket\":\t\"bkt\"}]\n}",
		`{` + exp + `, "conditions": [{"bucket": "b` + "\x01\x00\xff" + `"}, {"b` + "\xc3" + `": "bkt"}]}`,
		`{` + exp + `, "conditions": [{"bucket": "b\qkt"}, ["eq", "$key", "` + u("0g41") + `"], ["eq", "$x", "ab\u12"]]}`,
		`{` + exp + `, "conditions": [["content-length-range", +1, 010], ["eq", "$x", .5], ["eq", "$y", 5.], ["eq", "$z", -.5e1]]}`,
		`{` + exp + `, "conditions": [["eq", "$x", "` + u("d83d") + `"], ["eq", "$y", "` + u("de00") + `x"], ["eq", "$z", "` + u("d83d") + u("0041") + `"]]}`,
		`{` + exp + `, "conditions": [["eq", "$x", 1` + strings.Repeat("0", 300) + `.0], ["eq", "$y", ` + strings.Repeat("9", 309) + `.0]]}`,
		`{` + exp + `, "conditions": [{"bucket": "\x41"}, {"acl": "\101"}, ["eq", "$x", 1e301], ["eq", "$y", 1e126]]}`,
		string(policyDoc("2030-01-01T00:00:00Z", `["eq", "$x", `+strings.Repeat("[", 9997)+strings.Repeat("]", 9997)+`]`)),
		`{` + exp + `, "conditions": [` + base + `, ["content-length-range", 0, 1024]]}`,
		`{` + exp + `, "conditions": [{"bUcKeT": "bkt"}, ["StArTs-WiTh", "$KeY", "foo"], {"AcL": "private"}, ["StArTs-WiTh", "$CoNtEnT-TyPe", "text/plain"], ["content-length-range", 0, 1024]]}`,
		`{` + exp + `, "conditions": [{"bucket": "bkt"}, ["starts-with", "$key", "\\$foo"], {"acl": "private"}]}`,
		`{` + exp + `, "conditions": [` + base + `, ["eq", "$success_action_redirect", "http://h/"], ["content-length-range", 0, 1024]]}`,
		`{"expiration": "2029-12-31 00:00:00.000000+00:00", "conditions": [` + base + `]}`,
		`{` + exp + `, "conditions": [` + base + `, ["starts-with", "$x-amz-meta-foo",  "bar"]]}`,
		`{` + exp + `, "CONDITIONS": [` + base + `]}`,
		`{"EXPIRATION": "2030-01-01T00:00:00Z", "conditions": [` + base + `]}`,
		`{"conditions": [` + base + `]}`,
		`{` + exp + `}`,
		`{` + exp + `, "conditions": [` + base + `, ["content-length-range", 0, 0]]}`,
		`{` + exp + `, "conditions": [` + base + `, ["content-length-range", 0]]}`,
		`{` + exp + `, "conditions": [` + base + `, ["content-length-range", -1, 0]]}`,
		`{` + exp + `, "conditions": [` + base + `, ["content-length-range", 4194304, 12582912]]}`,
		`{` + exp + `, "conditions": [{ }]}`,
		`{` + exp + `, "conditions": [` + base + `, ["eq", "$x-amz-meta-foo",  ""], ["starts-with", "$tagging", ""]]}`,
		`{` + exp + `, ` + exp + `, "conditions": {"b": ["eq", "$key", 1e3], "a": {"z": 0.3, "acl": [true, null, {"k": -0}]}}}`,
		`{` + exp + `, "conditions": [["eq", "$x", 18446744073709551615], ["eq", "$y", -9223372036854775808], ["eq", "$z", 1.5e-7]]}`,
		`{` + exp + `, "conditions": [["EQ` + u("0000") + `", "$k` + u("0000") + `x", "` + u("d83d") + u("de00") + `"]]} trailing`,
		`[[[[[[[[[[[[[[[[[[[[[[[[[[[[[[[[]]]]]]]]]]]]]]]]]]]]]]]]]]]]]]]]`,
		`"x"`, `5`, ``, `1e3` + strings.Repeat(" ", 14),
	}
}

// errText is err's text, "" for nil.
func errText(err error) string {
	if err == nil {
		return ""
	}
	return err.Error()
}

// knownMessage reports whether msg is one radosgw sets for a policy.
func knownMessage(msg string) bool {
	switch msg {
	case "Malformed JSON", "Policy missing expiration", "Failed to parse policy expiration",
		"Policy missing conditions", "Bad condition array, expecting 3 arguments",
		"Bad content-length-range param", "Failed to parse policy", "Policy expired":
		return true
	}
	for _, prefix := range []string{
		"Invalid condition: ", "Policy check failed, variable not found: ",
		"Policy check failed, variable not met condition: ", "Policy condition failed: eq: ",
		"Policy condition failed: starts-with: ", "Policy missing condition: ",
	} {
		if strings.HasPrefix(msg, prefix) {
			return true
		}
	}
	return false
}

// FuzzParse reads arbitrary documents as a POST policy, which any holder of
// a key can sign. A parse must not panic and must answer the same twice. A
// refusal must be a *postpolicy.Error naming ErrInvalidArgument with one of
// radosgw's messages. A policy it accepts keeps 0 <= MinLength, and Check
// against a form holding the fuzzed field must answer nil or a
// *postpolicy.Error naming ErrAccessDenied with one of radosgw's messages,
// the same on both of two calls. go test runs the seeds; go test
// -fuzz=FuzzParse explores from them.
func FuzzParse(f *testing.F) {
	for _, seed := range fuzzSeeds() {
		f.Add([]byte(seed), "key", "foo.txt")
	}
	at := time.Date(2029, 12, 31, 0, 0, 0, 0, time.UTC)
	f.Fuzz(func(t *testing.T, doc []byte, name, value string) {
		p, err := postpolicy.Parse(doc)
		again, err2 := postpolicy.Parse(doc)
		if !reflect.DeepEqual(p, again) || errText(err) != errText(err2) {
			t.Fatalf("%q parses as %+v, %v and then as %+v, %v", doc, p, err, again, err2)
		}
		if err != nil {
			pe, ok := errors.AsType[*postpolicy.Error](err)
			if !ok || !errors.Is(err, postpolicy.ErrInvalidArgument) || !knownMessage(pe.Message) {
				t.Fatalf("%q is refused with %T %v", doc, err, err)
			}
			return
		}
		if p.MinLength < 0 {
			t.Fatalf("%q gives the minimum length %d", doc, p.MinLength)
		}
		var answers [2]error
		for i := range answers {
			env := &postpolicy.Env{}
			env.Add(name, value)
			env.Add("bucket", "bkt")
			answers[i] = p.Check(env, at)
		}
		if errText(answers[0]) != errText(answers[1]) {
			t.Fatalf("%q checks as %v and then as %v", doc, answers[0], answers[1])
		}
		if err := answers[0]; err != nil {
			pe, ok := errors.AsType[*postpolicy.Error](err)
			if !ok || !errors.Is(err, postpolicy.ErrAccessDenied) || !knownMessage(pe.Message) {
				t.Fatalf("%q with %q=%q is refused with %T %v", doc, name, value, err, err)
			}
		}
	})
}

// fuzzLines are the fields of each of text's first sixteen lines, split at
// ':', when every byte of text is printable ASCII or a line feed, which a
// JSON string and a form field hold alike on both gateways.
func fuzzLines(text string) (lines [][]string, ok bool) {
	for i := range len(text) {
		if c := text[i]; c != '\n' && (c < ' ' || c > '~') {
			return nil, false
		}
	}
	for line := range strings.SplitSeq(text, "\n") {
		if len(lines) == 16 {
			break
		}
		lines = append(lines, strings.Split(line, ":"))
	}
	return lines, true
}

// lowerName is a field name as strcasecmp folds it.
func lowerName(s string) string {
	return strings.Map(func(r rune) rune {
		if 'A' <= r && r <= 'Z' {
			return r + 'a' - 'A'
		}
		return r
	}, s)
}

// checkModel is RGWPolicy::check as radosgw runs it
// (https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_policy_s3.cc#L189-L235),
// written apart from Policy.Check over fields and conds as FuzzCheck reads
// them: the message it refuses with, "" when it accepts.
func checkModel(fields, conds [][]string) string {
	type field struct{ name, value string }
	vars, checked := map[string]*field{}, map[string]bool{}
	for _, f := range fields {
		if v, ok := vars[lowerName(f[0])]; ok {
			v.value = f[1]
			continue
		}
		vars[lowerName(f[0])] = &field{f[0], f[1]}
	}
	for _, c := range conds {
		if c[0] != "is" {
			continue
		}
		v, ok := vars[lowerName(c[1])]
		if !ok {
			return "Policy check failed, variable not found: " + c[1]
		}
		checked[lowerName(c[1])] = true
		if v.value != c[2] {
			return "Policy check failed, variable not met condition: " + c[1]
		}
	}
	value := func(s string) string {
		name, ok := strings.CutPrefix(s, "$")
		if !ok {
			return s
		}
		checked[lowerName(name)] = true
		if v, ok := vars[lowerName(name)]; ok {
			return v.value
		}
		return ""
	}
	for _, c := range conds {
		if c[0] == "is" {
			continue
		}
		first, second := value(c[1]), value(c[2])
		switch {
		case c[0] == "eq" && first != second:
			return "Policy condition failed: eq: " + c[1] + ", " + c[2]
		case c[0] == "starts-with" && !strings.HasPrefix(first, second):
			return "Policy condition failed: starts-with: " + c[1] + ", " + c[2]
		}
	}
	for _, name := range slices.Sorted(maps.Keys(vars)) {
		if !strings.HasPrefix(name, "x-ignore-") && !checked[name] {
			return "Policy missing condition: " + vars[name].name
		}
	}
	return ""
}

// FuzzCheck checks fuzzed forms against fuzzed policies. Each line of
// fields is a form field, name:value, and each line of conds a condition:
// is:name:value for an object, eq:a:b or starts-with:a:b for an array, an
// operand that opens with $ naming a field. The policy is written as JSON
// and parsed, so Parse must take it, and Check must answer as
// RGWPolicy::check does, written here from its source (checkModel): the same
// refusal, message for message, or none, and an expired policy refused
// whatever it holds. A checksum field, which rgw-go excepts on both releases,
// is left out. go test runs the seeds; go test -fuzz=FuzzCheck explores from
// them.
func FuzzCheck(f *testing.F) {
	f.Add("key:foo.txt\nacl:private\nContent-Type:text/plain\nbucket:bkt", "is:bucket:bkt\nstarts-with:$key:foo\nis:acl:private\nstarts-with:$Content-Type:text/plain", false)
	f.Add("key:foo.txt\nKEY:bar\nx-ignore-me:1\nX-IGNORE-you:2", "eq:$kEy:bar", false)
	f.Add("key:foo.txt\nextra:1", "starts-with:$key:foo", false)
	f.Add("key:foo.txt", "eq:$key:$missing\nis:missing:x", false)
	f.Add("key:foo.txt", "is:KEY:foo.txt\neq:literal:literal\nstarts-with:$key:", true)
	f.Add("a:1\nb:2\nB:3", "eq:$a:$a\neq:$b:3\nstarts-with:abc:ab\nstarts-with:ab:abc", false)
	f.Add("", "", false)
	at := time.Date(2029, 12, 31, 0, 0, 0, 0, time.UTC)
	f.Fuzz(func(t *testing.T, fieldsText, condsText string, expired bool) {
		if len(fieldsText) > 1024 || len(condsText) > 1024 {
			return
		}
		fieldLines, ok := fuzzLines(fieldsText)
		condLines, ok2 := fuzzLines(condsText)
		if !ok || !ok2 {
			return
		}
		var fields, conds [][]string
		env := &postpolicy.Env{}
		for _, line := range fieldLines {
			if len(line) != 2 || strings.HasPrefix(lowerName(line[0]), "x-amz-checksum-") {
				continue
			}
			fields = append(fields, line)
			env.Add(line[0], line[1])
		}
		var written []string
		for _, line := range condLines {
			if len(line) != 3 || line[0] != "is" && line[0] != "eq" && line[0] != "starts-with" {
				continue
			}
			quoted := make([]string, len(line))
			for i, s := range line {
				quoted[i] = `"` + strings.NewReplacer(`\`, `\\`, `"`, `\"`).Replace(s) + `"`
			}
			if line[0] == "is" {
				written = append(written, "{"+quoted[1]+": "+quoted[2]+"}")
			} else {
				written = append(written, "["+strings.Join(quoted, ", ")+"]")
			}
			conds = append(conds, line)
		}
		expiration := "2030-01-01T00:00:00Z"
		if expired {
			expiration = "2029-12-31T00:00:00Z"
		}
		text := `{"expiration": "` + expiration + `", "conditions": [` + strings.Join(written, ", ") + `]}`
		p, err := postpolicy.Parse([]byte(text))
		if err != nil {
			t.Fatalf("%s does not parse: %v", text, err)
		}
		want := checkModel(fields, conds)
		if expired {
			want = "Policy expired"
		}
		got := ""
		if refused := p.Check(env, at); refused != nil {
			pe, isRefusal := errors.AsType[*postpolicy.Error](refused)
			if !isRefusal || !errors.Is(refused, postpolicy.ErrAccessDenied) {
				t.Fatalf("%s against %q is refused with %T %v", text, fields, refused, refused)
			}
			got = pe.Message
		}
		if got != want {
			t.Fatalf("%s against %q answers %q, where RGWPolicy::check answers %q", text, fields, got, want)
		}
	})
}
