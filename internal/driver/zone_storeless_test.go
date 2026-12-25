package driver_test

import (
	"bytes"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jhoblitt/rgw-go/internal/denc"
	"github.com/jhoblitt/rgw-go/internal/meta"
)

// editRoot decodes the root object oid, lets edit change it and stores it
// back.
func editRoot[T encoder](c cluster, oid string, decode func(*denc.Decoder) T, edit func(*T)) {
	GinkgoHelper()
	edited := func(b []byte) []byte {
		GinkgoHelper()
		d := denc.NewDecoder(b)
		v := decode(d)
		Expect(d.Err()).NotTo(HaveOccurred(), oid)
		edit(&v)
		return encode(v)
	}
	if _, ok := inMemory(c); ok {
		c.Put(meta.RootPool, "", oid, edited(rootData(c, oid)))
		return
	}
	realOne(c).editRoot(oid, edited)
}

// rootData returns a root object's bytes.
func rootData(c cluster, oid string) []byte {
	GinkgoHelper()
	obj := storedOn(c, meta.RootPool, "", oid)
	Expect(obj).NotTo(BeNil(), oid)
	return bytes.Clone(obj.Data)
}
