package tags_test

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/jhoblitt/rgw-go/internal/denc"
	"github.com/jhoblitt/rgw-go/internal/tags"
)

// maxFuzzInput is the longest document or header the target feeds.
const maxFuzzInput = 64 << 10

// FuzzParse reads an arbitrary Tagging document and an arbitrary
// x-amz-tagging header under a limit. Each must be refused with
// ErrMalformedXML or ErrInvalidTag alone, the header never with the first.
// A set either returns must be one check_and_add_tag builds: within the
// limit, in key order, no key empty or past MaxKeyLen, no value past
// MaxValueLen. It must be the set its Encode decodes to, whose bytes Encode
// writes again, the set the header naming its tags reads as, and it must
// marshal as JSON. A set read from a document must also be the set its own
// MarshalS3XML parses back to.
func FuzzParse(f *testing.F) {
	docs := [][]byte{
		nil,
		tagging("<TagSet><Tag><Key>k</Key><Value>v</Value></Tag></TagSet>"),
		tagging("<TagSet></TagSet>"),
		tagging("<TagSet><Tag><Key>b</Key><Value>2</Value></Tag><Tag><Key>a</Key><Value>1</Value></Tag><Tag><Key>b</Key><Value>1</Value></Tag></TagSet>"),
		tagging("<TagSet><Tag><Key> k\n</Key><Value>a&amp;b&#13;&lt;\x7f</Value></Tag></TagSet>"),
		tagging("<TagSet><Tag><Key></Key><Value>v</Value></Tag></TagSet>"),
		tagging("<TagSet><Tag><Key>k</Key></Tag></TagSet>"),
		tagging("<TagSet><Tag><Value>v</Value></Tag></TagSet>"),
		tagging("<TagSet><Tag><Key>" + strings.Repeat("k", tags.MaxKeyLen+1) + "</Key><Value>v</Value></Tag></TagSet>"),
		tagging("<TagSet><Tag><Key>k</Key><Value>" + strings.Repeat("v", tags.MaxValueLen+1) + "</Value></Tag></TagSet>"),
		tagging(tagSetOf(tags.MaxObjectTags)),
		tagging(tagSetOf(tags.MaxObjectTags + 1)),
		tagging(tagSetOf(tags.MaxBucketTags + 1)),
		tagging(""),
		[]byte("<Other><TagSet><Tag/></TagSet></Other>"),
		[]byte("<Tagging><TagSet>"),
		[]byte(`<?xml version="1.0" encoding="UTF-8"?>` + "\n<Tagging>\n  <TagSet>\n    <Tag>\n      <Key>k</Key>\n      <Value>v</Value>\n    </Tag>\n  </TagSet>\n</Tagging>\n"),
	}
	headers := []string{
		"", "a=1&b&c=%26", "a=1&&b=2", "a=1&", "=v", "%zz=v", strings.Repeat("%41", 129) + "=v", "%4b%4B=%7e", "a+b=c+d",
		"k=q?a+b", "k?=a+b", "k=a=b", "k=ab%4", "k=ab%", "k=abc%zz", "k=%00", "k=a%\xc3\xbc", "k=%3Fa+b", "b=2&a=1&b=1",
	}
	for i, d := range docs {
		f.Add(d, headers[i%len(headers)], uint8(tags.MaxObjectTags))
	}
	for i, h := range headers {
		f.Add(docs[i%len(docs)], h, uint8(tags.MaxBucketTags))
	}
	f.Fuzz(func(t *testing.T, doc []byte, header string, n uint8) {
		if len(doc) > maxFuzzInput || len(header) > maxFuzzInput {
			return
		}
		limit := int(n) % (tags.MaxBucketTags + 2)

		s, err := tags.ParseXML(doc, limit)
		switch {
		case err != nil:
			if (!errors.Is(err, tags.ErrMalformedXML) && !errors.Is(err, tags.ErrInvalidTag)) || s.Len() != 0 {
				t.Fatalf("%q: %v, %v", doc, s, err)
			}
		default:
			checkSet(t, fmt.Sprintf("%q", doc), s, limit)
			dumped := s.MarshalS3XML()
			back, backErr := tags.ParseXML(dumped, limit)
			if backErr != nil || !slices.Equal(back.Tags, s.Tags) {
				t.Fatalf("%q: stored as %q, its dump %q parses as %q, %v", doc, s.Tags, dumped, back.Tags, backErr)
			}
		}

		h, err := tags.ParseHeader(header, limit)
		switch {
		case err != nil:
			if !errors.Is(err, tags.ErrInvalidTag) || h.Len() != 0 {
				t.Fatalf("header %q: %v, %v", header, h, err)
			}
		default:
			checkSet(t, fmt.Sprintf("header %q", header), h, limit)
		}
	})
}

// checkSet fails for a set check_and_add_tag would not have built under
// limit, or one that does not store, list and name itself consistently.
func checkSet(t *testing.T, input string, s tags.Set, limit int) {
	t.Helper()
	if s.Len() > limit {
		t.Fatalf("%s: %d tags under a limit of %d", input, s.Len(), limit)
	}
	for i, tag := range s.Tags {
		if tag.Key == "" || len(tag.Key) > tags.MaxKeyLen || len(tag.Value) > tags.MaxValueLen {
			t.Fatalf("%s: the tag %q", input, tag)
		}
		if i > 0 && s.Tags[i-1].Key > tag.Key {
			t.Fatalf("%s: tags out of key order: %q", input, s.Tags)
		}
	}
	for _, rel := range []denc.Release{denc.Squid, denc.Tentacle} {
		e := denc.NewEncoder()
		s.Encode(e, rel)
		stored := bytes.Clone(e.Bytes())
		d := denc.NewDecoder(stored)
		read := tags.Decode(d)
		if d.Err() != nil || d.Remaining() != 0 || !slices.Equal(read.Tags, s.Tags) {
			t.Fatalf("%s on %s: stored as %q, read back as %q, %v", input, rel, s.Tags, read.Tags, d.Err())
		}
		e = denc.NewEncoder()
		read.Encode(e, rel)
		if !bytes.Equal(e.Bytes(), stored) {
			t.Fatalf("%s on %s: the set read back encodes as other bytes", input, rel)
		}
	}
	var named strings.Builder
	for i, tag := range s.Tags {
		if i > 0 {
			named.WriteByte('&')
		}
		named.WriteString(escapeAll(tag.Key) + "=" + escapeAll(tag.Value))
	}
	again, err := tags.ParseHeader(named.String(), limit)
	if err != nil || !slices.Equal(again.Tags, s.Tags) {
		t.Fatalf("%s: the set %q, named by the header %q, reads as %q, %v", input, s.Tags, named.String(), again.Tags, err)
	}
	if b, err := s.MarshalJSON(); err != nil || !json.Valid(b) {
		t.Fatalf("%s: the set %q marshals as %q, %v", input, s.Tags, b, err)
	}
}

// escapeAll is s with every byte percent-encoded.
func escapeAll(s string) string {
	var b strings.Builder
	for i := range len(s) {
		fmt.Fprintf(&b, "%%%02X", s[i])
	}
	return b.String()
}
