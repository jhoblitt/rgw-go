//go:build integration

package driver_test

import (
	"context"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	rgwcls "github.com/jhoblitt/rgw-go/internal/cls/rgw"
	"github.com/jhoblitt/rgw-go/internal/meta"
	"github.com/jhoblitt/rgw-go/internal/op"
	"github.com/jhoblitt/rgw-go/internal/radosclient"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephtap"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephtest"
)

// clearsIndex takes the clear of a key's OLH from the index.
var clearsIndex = cephtap.Calls("bucket_clear_olh")

// A GET has carried out the removal of the key's only version and removed its
// OLH head, and is still to clear the OLH entry from the index.
var _ = Describe("a null write between the two halves of a clear of its key's OLH", cephtest.CheckCluster, func() {
	onlyVersion := func(e lateRemoval) {
		e.suspended()
		e.onlyNull()
		e.settled()
	}

	// The write read the head before it went, finds none at its head op and
	// stores a plain object. The DELETE's replay finds that beside the OLH entry.
	It("reads as written where a DELETE's replay runs before the entry goes", func() {
		var w *request
		_, holds, faults := runOrder(true, func(e lateRemoval) {
			onlyVersion(e)
			d := e.deletes(0, "D", meta.NullInstance)
			e.until(d, "removal", e.takesData())
			w = e.writes(0, "W", op.PutParams{})
			e.until(w, "head", e.takesData())
			g := e.gets(0, "G")
			e.until(g, "clear of the index", clearsIndex)
			e.past(w, "completion", beforeCompletion)
			e.whole(d)
			e.whole(g)
			e.whole(w)
		})
		Expect(w.Err).NotTo(HaveOccurred())
		Expect(faults).To(BeEmpty())
		Expect(holds).To(Equal("W"))
	})

	// A radosgw's write compares nothing and clears nothing first, so it does
	// leave a plain object beside the entry.
	It("leaves a radosgw's object the plain one it is", func() {
		var got *op.ObjectState
		st, _, _ := runOrder(false, func(e lateRemoval) {
			onlyVersion(e)
			d := e.deletesAs(0, "D", meta.NullInstance, op.DeleteParams{Unjudged: true, LockDecided: true})
			e.until(d, "removal", e.takesData())
			g := e.gets(0, "G")
			e.until(g, "clear of the index", clearsIndex)
			w := radosclient.NewWriteOp()
			w.Create(true)
			w.WriteFull([]byte("radosgw"))
			for name, v := range e.attrs {
				w.SetXattr(name, v)
			}
			w.SetXattr(meta.AttrIDTag, []byte("radosgw\x00"))
			w.SetXattr(meta.AttrETag, []byte("radosgw"))
			complete := e.prepares(rgwcls.OpAdd, "radosgw")
			schedMust("a radosgw's write", e.write(schedData, e.headOID(""), w))
			complete(rgwcls.OpAdd)
			e.whole(d)
			e.whole(g)
			e.whole(e.joins(&request{}, "R", func(ctx context.Context) (err error) {
				got, err = e.gateways[0].StatObject(ctx, e.rec, schedKey(""))
				return err
			}))
		})
		Expect(st.olhAttrs).NotTo(HaveKey(meta.AttrOLHIDTag))
		Expect(got.Exists).To(BeTrue())
		Expect(got.Attrs).To(HaveKeyWithValue(meta.AttrETag, []byte("radosgw")))
	})

	// The DELETE makes the head again, and the write lands on it. The entry goes
	// under the write's link.
	It("is answered 200 where the entry goes just before its link", func() {
		var w *request
		_, _, faults := runOrder(true, func(e lateRemoval) {
			onlyVersion(e)
			e.logged()
			n := e.deletes(0, "N", meta.NullInstance)
			e.until(n, "read of the head", e.on(schedData, e.headOID("")))
			g := e.gets(0, "G")
			e.until(g, "clear of the index", clearsIndex)
			e.until(n, "unlink", cephtap.Calls("bucket_unlink_instance"))
			w = e.writes(0, "W", op.PutParams{})
			e.until(w, "link", beforeLink)
			e.whole(g)
			e.whole(w)
			e.whole(n)
		})
		Expect(w.Err).NotTo(HaveOccurred())
		Expect(faults).To(BeEmpty())
	})
})
