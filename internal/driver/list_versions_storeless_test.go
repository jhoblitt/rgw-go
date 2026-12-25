package driver_test

import (
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	rgwcls "github.com/jhoblitt/rgw-go/internal/cls/rgw"
	"github.com/jhoblitt/rgw-go/internal/driver"
	"github.com/jhoblitt/rgw-go/internal/meta"
	"github.com/jhoblitt/rgw-go/internal/op"
)

var _ = Describe("the null version's data and its plain entry, as a delete judges them", func() {
	olh := func(more ...string) map[string][]byte {
		attrs := map[string][]byte{meta.AttrOLHIDTag: []byte("tag")}
		for _, name := range more {
			attrs[name] = nil
		}
		return attrs
	}
	DescribeTable("a head stores null data",
		func(st *op.ObjectState, stores bool) { Expect(driver.StoresNullForTest(st)).To(Equal(stores)) },
		Entry("none", &op.ObjectState{}, false),
		Entry("an OLH alone", &op.ObjectState{Exists: true, Attrs: olh()}, false),
		Entry("an OLH without its tag", &op.ObjectState{Exists: true, Attrs: map[string][]byte{meta.AttrOLHVer: []byte("1")}}, false),
		Entry("one with no OLH, empty and without an ETag", &op.ObjectState{Exists: true}, true),
		Entry("an OLH with a manifest", &op.ObjectState{Exists: true, Attrs: olh(), Manifest: &meta.Manifest{}}, true),
		Entry("an OLH with bytes", &op.ObjectState{Exists: true, Attrs: olh(), Size: 1}, true),
		Entry("an OLH with an ETag", &op.ObjectState{Exists: true, Attrs: olh(meta.AttrETag)}, true),
	)
	plain := func(change func(en *rgwcls.DirEntry)) rgwcls.DirEntry {
		en := rgwcls.NewDirEntry()
		en.Key.Name, en.Exists = "k", true
		change(&en)
		return en
	}
	DescribeTable("a plain entry's write has ended",
		func(en rgwcls.DirEntry, idx string, settled bool) {
			Expect(driver.SettledPlainForTest(en, rgwcls.BIEntry{Idx: idx})).To(Equal(settled))
		},
		Entry("of a key that is there", plain(func(*rgwcls.DirEntry) {}), "k", true),
		Entry("of a key that is not there", plain(func(en *rgwcls.DirEntry) { en.Exists = false }), "k", false),
		Entry("with a pending op", plain(func(en *rgwcls.DirEntry) { en.PendingMap = []rgwcls.PendingEntry{{}} }), "k", false),
		Entry("of a version", plain(func(en *rgwcls.DirEntry) { en.Flags = rgwcls.FlagVer }), "k", false),
		Entry("of a version marker", plain(func(en *rgwcls.DirEntry) { en.Flags = rgwcls.FlagVerMarker }), "k", false),
		Entry("stored behind the version marker", plain(func(*rgwcls.DirEntry) {}), rgwcls.InstanceIndexKey(rgwcls.ObjKey{Name: "k"}, false), false),
	)
})
