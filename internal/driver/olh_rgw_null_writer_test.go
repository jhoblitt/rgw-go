package driver_test

import (
	"context"
	"errors"
	"slices"
	"strings"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	rgwcls "github.com/jhoblitt/rgw-go/internal/cls/rgw"
	"github.com/jhoblitt/rgw-go/internal/denc"
	"github.com/jhoblitt/rgw-go/internal/meta"
	"github.com/jhoblitt/rgw-go/internal/radosclient"
	"github.com/jhoblitt/rgw-go/internal/testutil/fakerados"
)

// rgwNullWriter is a radosgw-shaped PutObject on a bucket never versioned, at
// the instance its rgwWriter's key names: none, or "null" for one naming
// versionId=null. Its head is k's own, stored as o. It is a versioned write,
// which links its version, only when it names an instance or finds the OLH on
// the head it reads first
// (https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/driver/rados/rgw_rados.cc#L3176 and
// https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/driver/rados/rgw_rados.cc#L3312-L3315 at v19.2.7,
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/driver/rados/rgw_rados.cc#L3273 at v20.2.4),
// and it compares the head's write tag only when it read one.
type rgwNullWriter struct {
	*rgwWriter
	o      *fakerados.Object
	idTag  []byte
	linked bool // the write links its version
	over   bool // the write ended before its last step
	acked  bool
}

// Steps are the write's steps in radosgw's order, each of which does nothing
// once the write is over.
func (w *rgwNullWriter) Steps() []func(context.Context) {
	steps := []func(context.Context){w.readTarget, w.Prepare, w.writeHead, w.Complete, w.link, w.ReadLog, w.Apply, w.Trim}
	for i, step := range steps {
		steps[i] = func(ctx context.Context) {
			if !w.over {
				step(ctx)
			}
			if !w.over && (i == len(steps)-1 || i == 3 && !w.linked) {
				w.over, w.acked = true, true
			}
		}
	}
	return steps
}

func (w *rgwNullWriter) readTarget(ctx context.Context) {
	GinkgoHelper()
	w.ReadHead(ctx)
	_, olh := w.head.Attrs[meta.AttrOLHVer]
	w.idTag = w.head.Attrs[meta.AttrIDTag]
	w.linked = olh || w.key.Instance != ""
	// docs/ceph-upstream-bugs.md, "radosgw answers 404 to a write naming
	// versionId=null over a key with no null version".
	w.over = olh && w.key.Instance != "" && w.head.Manifest == nil
}

func (w *rgwNullWriter) writeHead(ctx context.Context) {
	GinkgoHelper()
	p, err := w.c.Pool(ctx, testDataPool, "")
	Expect(err).NotTo(HaveOccurred())
	op := radosclient.NewWriteOp()
	if len(w.idTag) > 0 {
		op.CmpXattr(meta.AttrIDTag, radosclient.CmpEQ, w.idTag)
	}
	op.Create(false)
	rgwcls.ObjRemove(op, []string{meta.AttrOLHPrefix}, w.rel)
	op.WriteFull(w.o.Data)
	for name, v := range w.o.Xattrs {
		op.SetXattr(name, v)
	}
	w.headVer, err = p.Write(ctx, olhHeadOID(w.key), op, radosclient.OpFlagNone)
	if errors.Is(err, radosclient.ErrCanceled) || errors.Is(err, radosclient.ErrNotFound) {
		// Another write or a delete replaced the head, or a delete removed it:
		// the write is taken for one that came before it
		// (https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/driver/rados/rgw_rados.cc#L3414-L3423 at v19.2.7).
		// radosgw does not wait for the cancel, which the class refuses when a
		// delete has removed the entry since.
		c := rgwcls.CompleteOp{Op: rgwcls.OpCancel, Key: rgwcls.ObjKey{Name: w.key.Name, Instance: w.key.Instance}, Tag: w.tag}
		if cerr := w.shardWrite(ctx, func(op *radosclient.WriteOp) { rgwcls.BucketCompleteOp(op, c, w.rel) }); !errors.Is(cerr, radosclient.ErrInvalid) {
			Expect(cerr).NotTo(HaveOccurred())
		}
		w.over = true
		return
	}
	Expect(err).NotTo(HaveOccurred())
}

// link is set_olh to its link, whose ENOENT, the version's entry gone, fails
// the write.
func (w *rgwNullWriter) link(ctx context.Context) {
	GinkgoHelper()
	w.ReadHead(ctx)
	w.InitRetrying(ctx)
	l := rgwcls.LinkOLHOp{
		Key: rgwcls.ObjKey{Name: w.key.Name, Instance: w.key.Instance}, OLHTag: string(w.head.Attrs[meta.AttrOLHIDTag]),
		OpTag: w.opTag, ZonesTrace: w.zonesTrace(),
	}
	err := w.shardWrite(ctx, func(op *radosclient.WriteOp) { rgwcls.LinkOLH(op, l, w.rel) })
	if errors.Is(err, radosclient.ErrNotFound) {
		w.over = true
		return
	}
	Expect(err).NotTo(HaveOccurred())
}

// readAsRadosgw is radosgw's GET of w's key: the body, or "404". It follows
// the OLH from the head as read, replaying the log first when a modification
// is pending, a replay the head refuses answering 404
// (https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/driver/rados/rgw_rados.cc#L8984-L9018 at v19.2.7,
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/driver/rados/rgw_rados.cc#L9730-L9766 at v20.2.4).
func readAsRadosgw(ctx context.Context, w *rgwWriter) string {
	GinkgoHelper()
	const missing = "404"
	r := *w
	r.ReadHead(ctx)
	if !r.head.Exists {
		return missing
	}
	o := r.c.Object(testDataPool, "", olhHeadOID(r.key))
	if _, olh := r.head.Attrs[meta.AttrOLHVer]; !olh {
		return string(o.Data)
	}
	for name := range r.head.Attrs {
		if !strings.HasPrefix(name, meta.AttrOLHPendingPrefix) {
			continue
		}
		r.ReadLog(ctx)
		r.Apply(ctx)
		if len(r.log.Log) > 0 && !r.applied {
			return missing
		}
		r.Trim(ctx)
		break
	}
	b, ok := r.head.Attrs[meta.AttrOLHInfo]
	if !ok {
		return missing
	}
	info := meta.DecodeOLHInfo(denc.NewDecoder(b))
	switch in := info.Target.Key.Instance; {
	case info.Removed, in == meta.NullInstance && r.head.Manifest == nil:
		return missing
	case !slices.Contains([]string{"", meta.NullInstance}, in):
		if o = r.c.Object(testDataPool, "", instanceHeadOID(info.Target.Key)); o == nil {
			return missing
		}
	}
	return string(o.Data)
}
