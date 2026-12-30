package driver

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"maps"
	"path/filepath"
	"testing"

	"github.com/jhoblitt/rgw-go/internal/acl"
	rgwcls "github.com/jhoblitt/rgw-go/internal/cls/rgw"
	"github.com/jhoblitt/rgw-go/internal/denc"
	"github.com/jhoblitt/rgw-go/internal/denc/fuzztest"
	"github.com/jhoblitt/rgw-go/internal/denc/goldentest"
	"github.com/jhoblitt/rgw-go/internal/meta"
	"github.com/jhoblitt/rgw-go/internal/op"
)

// goldenSeeds are the corpus bytes of typ under another package's testdata.
func goldenSeeds(f *testing.F, pkg, typ string) [][]byte {
	f.Helper()
	cs, err := goldentest.Load(filepath.Join("..", pkg, "testdata"), typ)
	if err != nil {
		f.Fatal(err)
	}
	var out [][]byte
	for _, c := range cs {
		out = append(out, c.Bin)
	}
	return out
}

// The head attrs FuzzDecodeState sets, one bit of its mask each.
const (
	hasETag = 1 << iota
	hasCompression
	hasManifest
)

// FuzzDecodeState fills an object state from arbitrary head attrs, as a head
// read from RADOS fills one, and then plans a read of a range of it. An attr
// that does not decode must answer UnknownError, radosgw's -EIO, and nothing
// else may fail. A manifest that decodes is patched to the head read: the
// state's size becomes the manifest's, and the manifest names the head. The
// read's block window, when the block map gives one, lies within the block
// map and within the stored bytes, and what its decoder holds is counted
// without wrapping. go test runs the seeds; go test -fuzz=FuzzDecodeState
// explores from them.
func FuzzDecodeState(f *testing.F) {
	f.Add(uint8(0), []byte(nil), []byte(nil), []byte(nil), uint64(0), uint64(0), uint64(0))
	f.Add(uint8(hasETag), []byte("d41d8cd98f00b204e9800998ecf8427e\x00"), []byte(nil), []byte(nil), uint64(0), uint64(0), uint64(0))
	f.Add(uint8(hasCompression|hasManifest), []byte(nil), []byte(nil), []byte(nil), uint64(0), uint64(0), uint64(1))
	for _, m := range goldenSeeds(f, "meta", "RGWObjManifest") {
		f.Add(uint8(hasManifest), []byte(nil), []byte(nil), m, uint64(4<<20), uint64(0), uint64(1))
	}
	for _, c := range goldenSeeds(f, "meta", "RGWCompressionInfo") {
		f.Add(uint8(hasCompression), []byte(nil), c, []byte(nil), uint64(4<<20), uint64(0), uint64(1))
	}
	f.Fuzz(func(t *testing.T, mask uint8, etag, comp, manifest []byte, size, ofs, length uint64) {
		if len(comp) > fuzztest.MaxInput || len(manifest) > fuzztest.MaxInput {
			return
		}
		key := meta.ObjKey{Name: "k"}
		rec := &op.BucketRecord{Info: meta.BucketInfo{
			Bucket:        meta.BucketID{Name: "b", Marker: "m", ID: "m"},
			PlacementRule: meta.PlacementRule{Name: "default-placement"},
		}}
		st := &op.ObjectState{Bucket: rec, Key: key, Exists: true, Size: size, Attrs: map[string][]byte{}}
		if mask&hasETag != 0 {
			st.Attrs[meta.AttrETag] = bytes.Clone(etag)
		}
		if mask&hasCompression != 0 {
			st.Attrs[meta.AttrCompression] = comp
		}
		if mask&hasManifest != 0 {
			st.Attrs[meta.AttrManifest] = manifest
		}
		before := fuzztest.Allocated()
		err := decodeState(context.Background(), st)
		if grew, limit := fuzztest.Allocated()-before, fuzztest.AllocLimit(len(comp)+len(manifest)); grew > limit {
			t.Fatalf("decoding %d attr bytes allocated %d, more than %d", len(comp)+len(manifest), grew, limit)
		}
		if err != nil {
			if !errors.Is(err, op.ErrUnknown) {
				t.Fatalf("%v is not UnknownError", err)
			}
			return
		}
		if n := len(st.ETag); n > 0 && n == len(etag) && etag[n-1] == 0 {
			t.Fatalf("the etag %q keeps its trailing NUL", st.ETag)
		}
		if (st.Manifest != nil) != (mask&hasManifest != 0) || (st.Compression != nil) != (mask&hasCompression != 0) {
			t.Fatalf("mask %#x left manifest %v and compression %v", mask, st.Manifest != nil, st.Compression != nil)
		}
		if m := st.Manifest; m != nil {
			if st.Size != m.ObjSize || m.HeadSize != size || m.Obj.Key != key || m.Obj.Bucket != rec.Info.Bucket {
				t.Fatalf("the manifest was not patched to the head: size %d, manifest %d, head size %d, head %+v", st.Size, m.ObjSize, m.HeadSize, m.Obj)
			}
		}
		ci := st.Compression
		if ci == nil {
			return
		}
		rng := op.ByteRange{Offset: ofs, Length: length}
		hold := decoderHold(st, rng)
		if rng.Length == 0 || rng.Offset > ci.OrigSize || rng.Length > ci.OrigSize-rng.Offset {
			if hold != 0 {
				t.Fatalf("a read past the object holds %d", hold)
			}
			return
		}
		win, err := compressedWindow(st, rng)
		if err != nil {
			if !errors.Is(err, op.ErrUnknown) || hold != 0 {
				t.Fatalf("a refused block map answers %v and holds %d", err, hold)
			}
			return
		}
		if win.First < 0 || win.First > win.Last || win.Last >= len(ci.Blocks) {
			t.Fatalf("the window takes blocks %d-%d of %d", win.First, win.Last, len(ci.Blocks))
		}
		if win.CompEnd < win.CompOfs || win.CompEnd >= st.Size {
			t.Fatalf("the window reads stored bytes %d-%d of %d", win.CompOfs, win.CompEnd, st.Size)
		}
		if got := decodeBlocks(ci, win); got != hold {
			t.Fatalf("the decoder holds %d, counted again %d", hold, got)
		}
	})
}

// sameNote reports whether a and b are one record: the same instants, tag,
// removals and claim.
func sameNote(a, b unlistedNote) bool {
	if !a.Time.Equal(b.Time) || !bytes.Equal(a.OLHTag, b.OLHTag) || !maps.Equal(a.Removals, b.Removals) {
		return false
	}
	if a.Claim == nil || b.Claim == nil {
		return a.Claim == b.Claim
	}
	return a.Claim.By == b.Claim.By && a.Claim.At.Equal(b.Claim.At)
}

// FuzzStoredRecords reads arbitrary bytes as each record the driver reads
// from an xattr or an omap value outside the typed head attrs, and as each
// key it parses. None may panic.
//
// policyOwner reads an ACL's owner without its grants, and acl.DecodePolicy
// reads the whole ACL: where the whole ACL decodes, the owner alone must, to
// the same owner.
//
// lcListedValue reads a lifecycle entry either way: where it reads one as
// cls_rgw_lc_entry, that is the entry.
//
// An unlisted-version record that parses names its removals, writes back as
// JSON that parses to the same record, and is listable first exactly when it
// holds a refused removal and none pending. An unlisted-version key that
// parses names a version whose key parses to the same version.
//
// go test runs the seeds; go test -fuzz=FuzzStoredRecords explores from them.
func FuzzStoredRecords(f *testing.F) {
	for _, s := range [][]byte{
		nil,
		[]byte(`{"time":"2026-11-01T00:00:00Z","olh_tag":"dGFn","removals":{"op1":"refused","op2":"pending"}}`),
		[]byte(`{"time":"2026-11-01T00:00:00Z"}`),
		[]byte(`{"time":"2026-11-01T00:00:00+23:59","removals":{},"claim":{"by":"x","at":"0000-01-01T00:00:00Z"}}`),
		[]byte(`{"removals":null}`),
		[]byte(`null`),
		[]byte(`{"time":"yesterday"}`),
		[]byte(`{"removals":{"":"pending","":"refused"}}`),
		[]byte("name/instance"),
		[]byte("_shadow_tail%2Fx/v%00%25"),
		[]byte("__under/"),
		[]byte("a/b/c"),
		[]byte("/i"),
		[]byte("bad%zz/i"),
		[]byte("tenant/name:id"),
		[]byte("tenant:name:id"),
	} {
		f.Add(s)
	}
	for _, typ := range []struct{ pkg, name string }{
		{"acl", "RGWAccessControlPolicy"},
		{"cls/rgw", "cls_rgw_lc_entry"},
		{"meta", "RGWUploadPartInfo"},
		{"meta", "RGWOLHInfo"},
	} {
		for _, s := range goldenSeeds(f, typ.pkg, typ.name) {
			f.Add(s)
		}
	}
	f.Fuzz(func(t *testing.T, b []byte) {
		if len(b) > fuzztest.MaxInput {
			return
		}
		owner, oerr := policyOwner(b)
		d := denc.NewDecoder(b)
		if whole := acl.DecodePolicy(d); d.Err() == nil && (oerr != nil || !owner.Equal(whole.Owner)) {
			t.Fatalf("%x: the ACL decodes with owner %+v, its owner alone as %+v, %v", b, whole.Owner, owner, oerr)
		}
		if oerr != nil && !owner.Equal(acl.Owner{}) {
			t.Fatalf("%x: an owner that does not decode reads as %+v", b, owner)
		}

		d = denc.NewDecoder(b)
		entry := rgwcls.DecodeLCEntry(d)
		if got, ok := lcListedValue(b); d.Err() == nil && (!ok || got != entry) {
			t.Fatalf("%x: a cls_rgw_lc_entry %+v is listed as %+v, %v", b, entry, got, ok)
		}

		if _, err := decodePartInfo("part.1", b); err != nil && !errors.Is(err, op.ErrUnknown) {
			t.Fatalf("%x: a part info fails with %v, not UnknownError", b, err)
		}
		head := &op.ObjectState{Bucket: &op.BucketRecord{}, Key: meta.ObjKey{Name: "k"}}
		if _, err := decodeOLHInfo(head, b); err != nil && !errors.Is(err, op.ErrUnknown) {
			t.Fatalf("%x: an olh info fails with %v, not UnknownError", b, err)
		}

		note, ok := parseUnlistedNote(b)
		if first := listableFirst(unlistedEntry{v: b}); first != (ok && note.holds(removalRefused) && !note.holds(removalPending)) {
			t.Fatalf("%q: listable first %v, parsed %v as %+v", b, first, ok, note)
		}
		if ok {
			if note.Removals == nil {
				t.Fatalf("%q: a record without removals", b)
			}
			out, err := json.Marshal(note)
			if err != nil {
				t.Fatalf("%q: the record does not write back: %v", b, err)
			}
			if again, ok := parseUnlistedNote(out); !ok || !sameNote(note, again) {
				t.Fatalf("%q: writes back as %q, which reads as %+v (%v), not %+v", b, out, again, ok, note)
			}
			note.merge(unlistedVersion{opTag: "fuzz", state: removalRefused})
			if !note.holds(removalRefused) {
				t.Fatalf("%q: a merged refusal is not held", b)
			}
		}

		k := string(b)
		if v, ok := parseUnlistedKey(k); ok {
			if again, ok := parseUnlistedKey(unlistedKey(v)); !ok || again != v {
				t.Fatalf("%q names %+v, whose key %q names %+v (%v)", k, v, unlistedKey(v), again, ok)
			}
		}
		if id, err := parseInstanceKey(k); err != nil {
			if !errors.Is(err, op.ErrInvalidArgument) {
				t.Fatalf("%q: an instance key fails with %v, not InvalidArgument", k, err)
			}
		} else if id.ID == "" {
			t.Fatalf("%q names an instance without an id: %+v", k, id)
		}
		name, ns := parseIndexKey(k)
		if len(name)+len(ns) > len(k) {
			t.Fatalf("%q splits into the longer %q and %q", k, name, ns)
		}
	})
}
