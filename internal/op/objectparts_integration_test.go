//go:build integration

package op_test

import (
	"context"
	"fmt"
	"strconv"
	"strings"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jhoblitt/rgw-go/internal/cksum"
	"github.com/jhoblitt/rgw-go/internal/denc"
	"github.com/jhoblitt/rgw-go/internal/meta"
	"github.com/jhoblitt/rgw-go/internal/op"
	"github.com/jhoblitt/rgw-go/internal/radosclient"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephsite"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephstate"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephtap"
)

// partStripe is the stripe size of an objectReadFixture's site, so that a part
// of 8 KiB has a head, which holds the first half of it, and a tail.
const partStripe = 4 << 10

// threeParts are the parts of the specs' multipart object: 8, 8 and 4 KiB.
func threeParts() []string {
	return []string{string(payload(8 << 10)), strings.Repeat("b", 8<<10), strings.Repeat("c", 4<<10)}
}

func (f *objectReadFixture) site() *cephsite.Store {
	GinkgoHelper()
	s, ok := f.store.(*cephsite.Store)
	Expect(ok).To(BeTrue(), "the fixture is not on a site")
	return s
}

// newColdReadSite is newObjectReadSite with plain in COLD, whose data is in a
// pool of its own, so that a read under another placement finds nothing.
func newColdReadSite(ctx context.Context) *objectReadFixture {
	GinkgoHelper()
	f := newObjectReadSiteOf(ctx, cephsite.Config{}, func(classes map[string]meta.ZoneStorageClass) {
		classes["COLD"] = meta.ZoneStorageClass{DataPool: &meta.Pool{Name: "cold.data"}}
	})
	standard := f.headOf(meta.ObjKey{Name: "k"})
	f.rec.Info.PlacementRule.StorageClass = "COLD"
	Expect(f.store.PutBucketInfo(ctx, f.rec)).To(Succeed())
	Expect(f.headOf(meta.ObjKey{Name: "k"})).NotTo(Equal(standard))
	return f
}

// put stores key in plain with data under alice's ACL.
func (f *objectReadFixture) put(key, data string) *op.ObjectState {
	GinkgoHelper()
	return f.site().AddObject(f.rec, meta.ObjKey{Name: key}, data, op.PutParams{Attrs: f.aliceACL()})
}

// complete stores key in plain as an upload of parts, which numbers numbers, or
// without it one after the other from 1.
func (f *objectReadFixture) complete(ctx context.Context, key meta.ObjKey, parts []string, numbers ...int) *op.ObjectState {
	GinkgoHelper()
	return f.completeIn(ctx, f.rec.Info.PlacementRule, key, parts, numbers...)
}

// completeIn is complete of an upload to the placement rule.
func (f *objectReadFixture) completeIn(ctx context.Context, rule meta.PlacementRule, key meta.ObjKey, parts []string, numbers ...int) *op.ObjectState {
	GinkgoHelper()
	s := f.site()
	up := s.AddUpload(f.rec, meta.ObjKey{Name: key.Name}, op.UploadParams{Placement: rule, Attrs: f.aliceACL()})
	chosen := make([]op.CompletePart, len(parts))
	for i, data := range parts {
		n := i + 1
		if len(numbers) > 0 {
			n = numbers[i]
		}
		res, err := s.PutPart(ctx, up, n, strings.NewReader(data), op.PutParams{Size: int64(len(data))})
		Expect(err).NotTo(HaveOccurred())
		chosen[i] = op.CompletePart{Number: n, ETag: res.ETag}
	}
	up.Key = key
	_, err := s.Complete(ctx, up, chosen)
	Expect(err).NotTo(HaveOccurred())
	s.Settle(f.rec, key)
	st, err := s.StatObject(ctx, f.rec, key)
	Expect(err).NotTo(HaveOccurred())
	Expect(st.Manifest).NotTo(BeNil())
	return st
}

// copyToOther copies the multipart object st, whose tail the copy shares, to its
// key in a second bucket of alice's.
func (f *objectReadFixture) copyToOther(ctx context.Context, st *op.ObjectState) *op.BucketRecord {
	GinkgoHelper()
	other, err := f.store.CreateBucket(ctx, op.CreateBucketParams{
		Name: "other", Owner: f.alice.Owner, Placement: f.rec.Info.PlacementRule, Attrs: f.aliceACL(),
	})
	Expect(err).NotTo(HaveOccurred())
	_, err = f.store.CopyObject(ctx, st, other, st.Key, op.CopyParams{
		Attrs: f.aliceACL(), StorageClass: st.Manifest.TailPlacement.PlacementRule.StorageClass,
	})
	Expect(err).NotTo(HaveOccurred())
	return other
}

// partOf is the key of the head of part n of the multipart object st.
func partOf(st *op.ObjectState, n int) meta.ObjKey {
	return meta.ObjKey{NS: meta.NSMultipart, Name: st.Manifest.Prefix + "." + strconv.Itoa(n)}
}

// headOf is where the head is of key in plain.
func (f *objectReadFixture) headOf(key meta.ObjKey) place {
	GinkgoHelper()
	return placeOf(f.site().Head(f.rec, key))
}

// at matches what is sent to the head of key in plain.
func (f *objectReadFixture) at(key meta.ObjKey) cephtap.Match {
	GinkgoHelper()
	p := f.headOf(key)
	return f.site().Site.At(p.pool, p.ns, p.oid)
}

// editHead changes the stored head of key in plain.
func (f *objectReadFixture) editHead(key meta.ObjKey, change func(o *cephstate.Object)) {
	GinkgoHelper()
	p := f.headOf(key)
	f.site().Site.Edit(p.pool, p.ns, p.oid, change)
}

// setXattr has the head of key in plain hold v under name.
func (f *objectReadFixture) setXattr(key meta.ObjKey, name string, v []byte) {
	GinkgoHelper()
	f.editHead(key, func(o *cephstate.Object) { o.Xattrs[name] = v })
}

// encoder is a record as Ceph stores it.
type encoder interface {
	Encode(e *denc.Encoder, r denc.Release)
}

// setRecord has the head of key in plain hold rec under name, as a gateway of
// the cluster's release encodes it.
func (f *objectReadFixture) setRecord(key meta.ObjKey, name string, rec encoder) {
	GinkgoHelper()
	e := denc.NewEncoder()
	rec.Encode(e, f.store.Release())
	f.setXattr(key, name, e.Bytes())
}

// setChecksum has the head of key in plain hold c, unless c is nil.
func (f *objectReadFixture) setChecksum(key meta.ObjKey, c *cksum.Cksum) {
	GinkgoHelper()
	if c != nil {
		f.setRecord(key, meta.AttrCksum, *c)
	}
}

// editManifest changes the manifest that the head of key in plain holds.
func (f *objectReadFixture) editManifest(key meta.ObjKey, change func(m *meta.Manifest)) {
	GinkgoHelper()
	f.editHead(key, func(o *cephstate.Object) { f.changeManifest(o, change) })
}

// changeManifest changes the manifest of a head that a spec edits.
func (f *objectReadFixture) changeManifest(o *cephstate.Object, change func(m *meta.Manifest)) {
	GinkgoHelper()
	d := denc.NewDecoder(o.Xattrs[meta.AttrManifest])
	m := meta.DecodeManifest(d)
	Expect(d.Err()).NotTo(HaveOccurred())
	change(&m)
	e := denc.NewEncoder()
	m.Encode(e, f.store.Release())
	o.Xattrs[meta.AttrManifest] = e.Bytes()
}

// get runs a GET of key in plain, as mut has it, and returns what its sink was
// given.
func (f *objectReadFixture) get(ctx context.Context, key string, mut func(o *op.GetObject)) (*op.GetObject, *captureSink, error) {
	sink := &captureSink{}
	o := &op.GetObject{GetData: true, Sink: sink}
	if mut != nil {
		mut(o)
	}
	return o, sink, op.Run(ctx, o, f.req(key))
}

// lend has the fixture's ops go through a lender, which counts what they read.
func (f *objectReadFixture) lend() *lender {
	l := &lender{ObjectStore: f.store}
	f.env.Objects = l
	return l
}

// setFlags stores flags as those of plain.
func (f *objectReadFixture) setFlags(ctx context.Context, flags uint32) {
	GinkgoHelper()
	f.rec.Info.Flags = flags
	Expect(f.store.PutBucketInfo(ctx, f.rec)).To(Succeed())
}

// objectReads records what is read of the data of plain's zone from here on.
func (f *objectReadFixture) objectReads() *cephtap.Log {
	GinkgoHelper()
	s, p := f.site(), f.headOf(meta.ObjKey{Name: "k"})
	return s.Site.Record(cephtap.Reads, cephtap.In(s.Site.Place(p.pool, p.ns)))
}

// readOf names the objects of plain that log's reads went to, in order, and
// marks those that read data.
func (f *objectReadFixture) readOf(log *cephtap.Log) []string {
	GinkgoHelper()
	names := []string{}
	for _, o := range log.Ops() {
		name, ok := strings.CutPrefix(o.OID, f.rec.Info.Bucket.Marker+"_")
		Expect(ok).To(BeTrue(), "%s is no object of plain", o.OID)
		if cephtap.Has[*radosclient.ReadStep](o) {
			name += " data"
		}
		names = append(names, name)
	}
	return names
}

// partHeads are the names readOf gives the heads of the parts numbers of st.
func partHeads(st *op.ObjectState, numbers ...int) []string {
	names := make([]string, 0, len(numbers))
	for _, n := range numbers {
		names = append(names, fmt.Sprintf("_%s_%s", meta.NSMultipart, partOf(st, n).Name))
	}
	return names
}
