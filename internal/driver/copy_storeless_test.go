package driver_test

import (
	"context"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jhoblitt/rgw-go/internal/acl"
	"github.com/jhoblitt/rgw-go/internal/cksum"
	"github.com/jhoblitt/rgw-go/internal/cls/refcount"
	"github.com/jhoblitt/rgw-go/internal/denc"
	"github.com/jhoblitt/rgw-go/internal/driver"
	"github.com/jhoblitt/rgw-go/internal/meta"
	"github.com/jhoblitt/rgw-go/internal/op"
)

// refsOf decodes the refcount xattr of a stored object.
func refsOf(c cluster, pool, oid string) refcount.Refcount {
	GinkgoHelper()
	o := c.stored(pool, "", oid)
	Expect(o).NotTo(BeNil(), "%s exists", oid)
	b, ok := o.Xattrs[refcount.XattrName]
	Expect(ok).To(BeTrue(), "%s has a refcount", oid)
	return refcount.DecodeRefcount(denc.NewDecoder(b))
}

// seedCompressedSource writes the head <marker>_<name> holding data, with
// the etag "e-<name>", alice's ACL, a trivial manifest of len(data) bytes
// in 4 MiB head and stripe chunks, and ci as its compression info; a source
// longer than the head chunk gets the rest as its first tail. It returns the
// prefetched state.
func seedCompressedSource(ctx context.Context, c cluster, s *driver.Store, rec *op.BucketRecord, name string, data []byte, ci meta.CompressionInfo) *op.ObjectState {
	GinkgoHelper()
	key := meta.ObjKey{Name: name}
	rule := meta.PlacementRule{Name: "default-placement"}
	m := meta.NewTrivialManifest(meta.Obj{Bucket: rec.Info.Bucket, Key: key}, rule, rule, ".comp_", 4<<20, 4<<20)
	m.SetObjSize(uint64(len(data)))
	head := data[:m.HeadSize]
	c.store(testDataPool, "", rec.Info.Bucket.Marker+"_"+name, &stored{Data: head, Xattrs: map[string][]byte{
		meta.AttrETag:        []byte("e-" + name),
		meta.AttrACL:         encode(acl.DefaultPolicy(alice, "Alice")),
		meta.AttrManifest:    encode(m),
		meta.AttrCompression: encode(ci),
		meta.AttrIDTag:       []byte("tx-" + name + "\x00"),
	}})
	if rest := data[m.HeadSize:]; len(rest) > 0 {
		c.Put(testDataPool, "", meta.Stripe{Obj: m.TailObj(1)}.OID(), rest)
	}
	st, err := s.PrefetchObject(ctx, rec, key)
	Expect(err).NotTo(HaveOccurred())
	return st
}

// compositeFlags are the flags of a checksum combined as a composite.
const compositeFlags = cksum.FlagV2 | cksum.FlagCombined | cksum.FlagComposite
