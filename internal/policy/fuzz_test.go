package policy_test

import (
	"encoding/json"
	"errors"
	"log"
	"log/slog"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/jhoblitt/rgw-go/internal/denc"
	"github.com/jhoblitt/rgw-go/internal/policy"
)

// withoutComments is text with each comment outside a string, /* to */ or //
// to the end of its line, replaced by a space, which is how rapidjson's
// kParseCommentsFlag reads one. A string or a comment that nothing closes is
// copied as it is.
func withoutComments(text string) string {
	var b strings.Builder
	for i := 0; i < len(text); {
		switch {
		case text[i] == '"':
			j := i + 1
			for j < len(text) && text[j] != '"' {
				if text[j] == '\\' {
					j++
				}
				j++
			}
			j = min(j+1, len(text))
			b.WriteString(text[i:j])
			i = j
		case strings.HasPrefix(text[i:], "/*"):
			j := strings.Index(text[i+2:], "*/")
			if j < 0 {
				return b.String() + text[i:]
			}
			b.WriteByte(' ')
			i += j + len("/**/")
		case strings.HasPrefix(text[i:], "//"):
			j := strings.IndexByte(text[i:], '\n')
			if j < 0 {
				j = len(text) - i - 1
			}
			b.WriteByte(' ')
			i += j + 1
		default:
			b.WriteByte(text[i])
			i++
		}
	}
	return b.String()
}

// parseChecked parses s under opts and holds the answer to what Parse's doc
// states: an accepted text kept whole, and JSON as encoding/json judges it
// once its comments are cut, or a *ParseError whose offset lies within the
// text up to end, its first NUL, where the parse ends.
func parseChecked(t *testing.T, s string, end int, opts policy.ParseOptions) (*policy.Policy, *policy.ParseError) {
	t.Helper()
	p, err := policy.Parse(s, opts)
	if err == nil {
		if p.Text != s {
			t.Fatalf("on %s: Text %q, parsed from %q", opts.Release, p.Text, s)
		}
		if bare := withoutComments(s[:end]); !json.Valid([]byte(bare)) {
			t.Fatalf("on %s: parsed %q, which is not JSON once its comments are cut: %q", opts.Release, s, bare)
		}
		return p, nil
	}
	pe, ok := errors.AsType[*policy.ParseError](err)
	if !ok {
		t.Fatalf("on %s: %v is not a *policy.ParseError", opts.Release, err)
	}
	if pe.Offset < 0 || pe.Offset > int64(end) {
		t.Fatalf("on %s: offset %d outside [0, %d]: %v", opts.Release, pe.Offset, end, err)
	}
	return nil, pe
}

// FuzzParse parses arbitrary text on both releases, with and without a
// tenant and with invalid principals rejected and not. Parse must not panic,
// must keep an accepted text whole, and must fail only with a *ParseError
// whose offset lies within the text up to its first NUL, where the parse
// ends. A text it accepts must be JSON as encoding/json judges it, once its
// comments are cut.
//
// The two ways a bucket policy is read must agree. PutBucketPolicy parses a
// body with invalid principals rejected or not, as the cluster is set, and
// every later authorization parses the stored text with them dropped. So a
// text the strict parse accepts must parse to the same policy with them
// dropped, and one the lenient parse refuses the strict parse must refuse
// too, no further into the text.
//
// go test runs the seeds; go test -fuzz=FuzzParse explores from them.
func FuzzParse(f *testing.F) {
	files, err := filepath.Glob(filepath.Join("testdata", "*.json"))
	if err != nil {
		f.Fatal(err)
	}
	for _, name := range files {
		b, err := os.ReadFile(name)
		if err != nil {
			f.Fatal(err)
		}
		f.Add(string(b))
	}
	for _, s := range []string{
		``,
		`{"Statement": "x"}`,
		`{"Statement": [{"Effect": "Allow", "Condition": [{"Bool": {"k": [1, "${a}", true]}}], "Effect": "Deny"}]}`,
		`{"Statement": {"Principal": {"AWS": ["*", "arn:aws:iam::t:user/u", "t"]}, "NotPrincipal": [{"Service": "x"}]}}`,
		`{"Statement": {"Principal": {"Federated": "arn:aws:iam::t:oidc-provider/a"}, "Action": "*x", "Resource": "arn:aws:s3::o:b"}}`,
		`/* c */ {"Id": "é😀", "Version": "2012-10-17"} // x`,
		`{"Statement": {"Condition": {"NumericEquals": {"k": [-1.5e300, 0.0001e-5, 12345678901234567890123.5, 1e309]}}}}`,
		"{\"Id\": \"\xff\"}\x00{",
		`{"Statement": {"Effect": "Allow", "NotPrincipal": {"AWS": ["arn:aws:iam::t:user/u", "a:b"]}, "Action": "s3:GetObject", "Resource": "arn:aws:s3:::b"}}`,
		`{"Statement": {"Effect": "Deny", "Principal": {"CanonicalUser": "x", "AWS": "a/b"}, "Action": "s3:*", "Resource": "*"}, "Id": 1}`,
	} {
		f.Add(s)
	}
	// Dropped principals log a warning each; keep them out of the output.
	oldLogger, oldWriter, oldFlags := slog.Default(), log.Writer(), log.Flags()
	slog.SetDefault(slog.New(slog.DiscardHandler))
	f.Cleanup(func() {
		slog.SetDefault(oldLogger)
		log.SetOutput(oldWriter)
		log.SetFlags(oldFlags)
	})
	tenant := "t"
	f.Fuzz(func(t *testing.T, s string) {
		end := len(s)
		if i := strings.IndexByte(s, 0); i >= 0 {
			end = i
		}
		for _, r := range []denc.Release{denc.Squid, denc.Tentacle} {
			for _, owner := range []*string{&tenant, nil} {
				strict, strictErr := parseChecked(t, s, end, policy.ParseOptions{Tenant: owner, RejectInvalidPrincipals: true, Release: r})
				stored, storedErr := parseChecked(t, s, end, policy.ParseOptions{Tenant: owner, Release: r})
				switch {
				case strictErr == nil && storedErr != nil:
					t.Fatalf("on %s: %q is accepted with invalid principals rejected and refused with them dropped: %v", r, s, storedErr)
				case strictErr == nil && !reflect.DeepEqual(strict, stored):
					t.Fatalf("on %s: %q parses as %+v with invalid principals rejected and as %+v with them dropped", r, s, strict, stored)
				case storedErr != nil && strictErr.Offset > storedErr.Offset:
					t.Fatalf("on %s: %q is refused at %d with invalid principals dropped and only at %d with them rejected", r, s, storedErr.Offset, strictErr.Offset)
				}
			}
		}
	})
}
