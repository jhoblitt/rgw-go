package op

import (
	"encoding/base64"
	"fmt"
	"strconv"

	"github.com/jhoblitt/rgw-go/internal/cksum"
	"github.com/jhoblitt/rgw-go/internal/xmltext"
)

// PartChecksum is the checksum a Part of a completion names for itself, as the
// client holds it: the Checksum<ALG> element that Amazon S3's CompletedPart
// has beside the ETag. radosgw reads none
// (https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_multi.cc#L24-L71 at v19.2.7,
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_multi.cc#L24-L71 at v20.2.4).
type PartChecksum struct {
	// Element is the element's name, a key of partChecksumElements; "" for a
	// Part that names no checksum.
	Element string
	// Value is the element's text as sent.
	Value string
	// Several is whether the Part names more than one.
	Several bool
}

// partChecksumElement is an algorithm a part's element may name.
type partChecksumElement struct {
	algorithm  string
	digestSize int
}

// partChecksumElements are the elements that name a part's checksum: those of
// Amazon S3's CompletedPart, and radosgw's own two, whose names its ListParts
// gives. A name is matched as written, like every element's.
var partChecksumElements = func() map[string]partChecksumElement {
	els := map[string]partChecksumElement{
		"ChecksumMD5":       {"md5", 16},
		"ChecksumXXHASH64":  {"xxhash64", 8},
		"ChecksumXXHASH128": {"xxhash128", 16},
		"ChecksumXXH3":      {cksum.XXH3.Info().Name, cksum.XXH3.Info().DigestSize},
	}
	for t := cksum.CRC32; t.Info().Name != ""; t++ {
		i := t.Info()
		els[i.Element] = partChecksumElement{i.Name, i.DigestSize}
	}
	return els
}()

// partChecksum is the checksum part, a completion's Part, names. An element
// without text names none: the AWS CRT sends one for every part whose checksum
// it does not know, as after a resumed upload's ListParts that shows none
// (https://github.com/awslabs/aws-c-s3/blob/84231afd1563d3935446f4cf6c40b9245040c430/source/s3_request_messages.c#L885-L912).
func partChecksum(part *xmltext.Element) PartChecksum {
	var c PartChecksum
	for _, e := range part.Children {
		if _, ok := partChecksumElements[e.Name]; !ok || e.Text == "" {
			continue
		}
		if c.Element != "" {
			c.Several = true
			break
		}
		c.Element, c.Value = e.Name, e.Text
	}
	return c
}

// CheckPartChecksums refuses the checksums parts name that could be no part's:
// one that is not the base64 of its algorithm's digest, and several in one
// Part. Amazon S3 refuses both with this answer before it looks at any part
// (https://github.com/aws/aws-emulator-evaluation-suite/blob/8105249defdbe2bc58a38aabfe5ac240df3eb4e3/wire/s3/multipart-create-forms-part-digests-and-completion-orders.json).
func CheckPartChecksums(parts []CompletePart) error {
	for i := range parts {
		c := &parts[i].Checksum
		if c.Element == "" {
			continue
		}
		size := partChecksumElements[c.Element].digestSize
		// The decoder reads past line breaks, which the length leaves no room for.
		digest, err := base64.StdEncoding.DecodeString(c.Value)
		if c.Several || err != nil || len(digest) != size || len(c.Value) != base64.StdEncoding.EncodedLen(size) {
			return fmt.Errorf("%w: part %d", ErrInvalidArgument.WithMessage("Invalid Base64 or multiple checksums present in request"), parts[i].Number)
		}
	}
	return nil
}

// MatchChecksum holds the checksum p names to stored, that of the part it
// names, in an upload of checksum type typ. As Amazon S3 answers them, another
// algorithm's is ErrBadDigest, whatever its value, and another value
// ErrInvalidPart, the answer to an ETag that is not the part's
// (https://github.com/aws/aws-emulator-evaluation-suite/blob/8105249defdbe2bc58a38aabfe5ac240df3eb4e3/wire/s3/multipart-complete-part-checksum-elements-per-algorithm.json,
// https://github.com/aws/aws-emulator-evaluation-suite/blob/8105249defdbe2bc58a38aabfe5ac240df3eb4e3/wire/s3/complete-multipart-part-checksum-value-mismatch-with-matching-etag.json).
// It has nothing to hold it to where stored is nil or of another type, a part
// the upload cannot complete with.
//
// An upload of no type, cksum.None, takes parts of any algorithm and of none,
// and there the element is held to what the part itself was stored with: one
// that differs is ErrInvalidPart
// (https://github.com/aws/aws-emulator-evaluation-suite/blob/8105249defdbe2bc58a38aabfe5ac240df3eb4e3/wire/s3/multipart-complete-2.json),
// and so is one of an algorithm stored is not of, which no recording decides.
func (p CompletePart) MatchChecksum(typ cksum.Type, stored *cksum.Cksum) error {
	if p.Checksum.Element == "" {
		return nil
	}
	named := partChecksumElements[p.Checksum.Element].algorithm
	switch {
	case typ == cksum.None:
		if stored != nil && stored.Type.Info().Name == named && stored.Armor() == p.Checksum.Value {
			return nil
		}
	case named != typ.Info().Name:
		return ErrBadDigest.WithMessage("The " + named + " you specified for part " + strconv.Itoa(p.Number) + " did not match what we received.")
	case stored == nil || stored.Type != typ || stored.Armor() == p.Checksum.Value:
		return nil
	}
	return fmt.Errorf("%w: part %d's checksum", ErrInvalidPart.WithMessage("One or more of the specified parts could not be found.  "+
		"The part may not have been uploaded, or the specified entity tag may not match the part's entity tag."), p.Number)
}
