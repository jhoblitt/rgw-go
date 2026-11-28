package meta_test

import (
	"errors"
	"testing"

	"github.com/jhoblitt/rgw-go/internal/denc"
	"github.com/jhoblitt/rgw-go/internal/denc/fuzztest"
	"github.com/jhoblitt/rgw-go/internal/meta"
)

// walkLimit stands for MaxStripes and MaxWalkStripes in FuzzManifestWalk, so
// that a manifest laying out millions of stripes is refused at once.
const walkLimit = 512

// walkError fails unless err is one a walk of a manifest documents: a
// manifest the C++ iterator would fault or never finish on, or one past the
// walk's bound.
func walkError(t *testing.T, what string, err error) {
	t.Helper()
	if err != nil && !errors.Is(err, denc.ErrMalformed) && !errors.Is(err, meta.ErrTooManyStripes) {
		t.Fatalf("%s fails with %v, neither ErrMalformed nor ErrTooManyStripes", what, err)
	}
}

// touch reads everything a StripeIter answers, which must not fault wherever
// the iterator stands.
func touch(it *meta.StripeIter) (ofs, stripeOfs uint64, obj meta.Obj, inHead bool) {
	_, _, _ = it.StripeSize(), it.LocOfs(), it.PartID()
	obj, _, inHead = it.Location()
	return it.Ofs(), it.StripeOfs(), obj, inHead
}

// FuzzManifestWalk decodes arbitrary bytes as the user.rgw.manifest attr and
// walks the manifest every way a reader does, each under a bound of
// walkLimit stripes. No walk may panic or run past its bound, and each fails
// only with ErrMalformed or ErrTooManyStripes. Stripes and a loop of Seek and
// Next from offset 0 are one walk, so they must name the same stripes in the
// same order. A seek stands at the offset asked for, or at the object's end
// past it. A part's bounds lie within the object. A second manifest decoded
// from the same input is appended as a multipart part's is, which fails only
// with ErrExplicitManifest, and the result is walked the same way. go test
// runs the seeds; go test -fuzz=FuzzManifestWalk explores from them.
func FuzzManifestWalk(f *testing.F) {
	cs, err := loadGoldens("RGWObjManifest")
	if err != nil {
		f.Fatal(err)
	}
	for _, c := range cs {
		f.Add(c.Bin, c.Bin, uint64(0), uint16(1))
		f.Add(c.ReEnc, []byte(nil), uint64(4<<20), uint16(2))
	}
	f.Add([]byte(nil), []byte(nil), uint64(0), uint16(0))
	f.Fuzz(func(t *testing.T, b, partBytes []byte, ofs uint64, part uint16) {
		if len(b) > fuzztest.MaxInput || len(partBytes) > fuzztest.MaxInput {
			return
		}
		d := denc.NewDecoder(b)
		m := meta.DecodeManifest(d)
		if d.Err() != nil {
			return
		}
		walk(t, m, ofs, int(part))

		d = denc.NewDecoder(partBytes)
		p := meta.DecodeManifest(d)
		if d.Err() != nil {
			return
		}
		if err := m.Append(p); err != nil {
			if !errors.Is(err, meta.ErrExplicitManifest) {
				t.Fatalf("Append fails with %v, not ErrExplicitManifest", err)
			}
			return
		}
		walk(t, m, ofs, int(part))
	})
}

// walk is FuzzManifestWalk's walks of one manifest.
func walk(t *testing.T, m meta.Manifest, ofs uint64, part int) {
	t.Helper()
	_ = m.HasTail()
	if _, err := m.PartsCount(); err != nil {
		walkError(t, "PartsCount", err)
	}

	stripes, err := m.StripesUpTo(walkLimit)
	walkError(t, "Stripes", err)
	if err == nil {
		if len(stripes) > walkLimit {
			t.Fatalf("Stripes returned %d stripes under a bound of %d", len(stripes), walkLimit)
		}
		it, serr := m.Seek(0)
		if serr != nil {
			t.Fatalf("Stripes walked a manifest whose first stripe Seek refuses: %v", serr)
		}
		for i, s := range stripes {
			_, stripeOfs, obj, inHead := touch(it)
			if stripeOfs != s.Ofs || obj != s.Obj || inHead != s.InHead {
				t.Fatalf("stripe %d is at %d in %+v (head %v) by Stripes, at %d in %+v (head %v) by Seek and Next",
					i, s.Ofs, s.Obj, s.InHead, stripeOfs, obj, inHead)
			}
			if nerr := it.Next(); nerr != nil {
				t.Fatalf("Stripes walked past stripe %d, where Next fails: %v", i, nerr)
			}
		}
		// A manifest without rules has one stripe, its head, which Next
		// cannot leave.
		if !it.Done() && (m.ExplicitObjs || len(m.Rules) > 0) {
			t.Fatalf("after Stripes' %d stripes, Seek and Next stand at %d of %d", len(stripes), it.Ofs(), m.ObjSize)
		}
	}

	it, err := m.Seek(ofs)
	walkError(t, "Seek", err)
	if err == nil {
		at, _, _, _ := touch(it)
		if at > m.ObjSize || !m.ExplicitObjs && at != min(ofs, m.ObjSize) {
			t.Fatalf("a seek to %d of %d stands at %d", ofs, m.ObjSize, at)
		}
		for range walkLimit {
			if it.Done() {
				break
			}
			if nerr := it.Next(); nerr != nil {
				walkError(t, "Next", nerr)
				break
			}
			touch(it)
		}
	}

	w, err := m.WalkPartsUpTo(walkLimit)
	walkError(t, "WalkParts", err)
	if err == nil {
		_, _, _ = w.Part()
		if _, ferr := w.Find(part); ferr != nil {
			walkError(t, "Find", ferr)
		} else if _, serr := w.Skip(); serr != nil {
			walkError(t, "Skip", serr)
		}
	}

	pofs, size, _, ok, err := m.PartBoundsUpTo(part, walkLimit)
	walkError(t, "PartBounds", err)
	if err == nil && ok && (pofs > m.ObjSize || size > m.ObjSize-pofs) {
		t.Fatalf("part %d is %d bytes at %d of an object of %d", part, size, pofs, m.ObjSize)
	}
}
