//go:build integration

package op_test

import (
	"context"
	"fmt"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jhoblitt/rgw-go/internal/denc"
	"github.com/jhoblitt/rgw-go/internal/driver"
	"github.com/jhoblitt/rgw-go/internal/meta"
	"github.com/jhoblitt/rgw-go/internal/op"
	"github.com/jhoblitt/rgw-go/internal/radosclient"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephsite"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephstate"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephtap"
)

var _ settler = (*cephsite.Store)(nil)

// newWriteSite is a writeFixture on a site of the spec's own on the run's
// cluster, whose release is the store's.
func newWriteSite(ctx context.Context) *writeFixture {
	GinkgoHelper()
	f := newWriteUsers()
	f.fill(ctx, cephsite.New(ctx, cephsite.Config{Now: smallMtime}))
	return f
}

// newMPSite is newWriteSite with the store as the multipart store and
// radosgw's part limit configured.
func newMPSite(ctx context.Context) *writeFixture {
	GinkgoHelper()
	f := newWriteSite(ctx)
	f.env.Multipart = f.store
	f.conf["rgw_multipart_part_upload_limit"] = "10000"
	return f
}

// on labels a spec that only release can pass, so that a run on the other
// leaves it out.
func on(release denc.Release) Labels { return Label(release.String()) }

// place is where an object is stored, as a Site's methods name it.
type place struct{ pool, ns, oid string }

func placeOf(pool, ns, oid string) place { return place{pool, ns, oid} }

// site is the store of a fixture that newWriteSite made.
func (f *writeFixture) site() *cephsite.Store {
	GinkgoHelper()
	s, ok := f.store.(*cephsite.Store)
	Expect(ok).To(BeTrue(), "the fixture is not on a site")
	return s
}

// headOf is where the head is of key in plain.
func (f *writeFixture) headOf(key meta.ObjKey) place {
	GinkgoHelper()
	return placeOf(f.site().Head(f.rec, key))
}

// instanceOf is where plain's instance record is.
func (f *writeFixture) instanceOf() place {
	GinkgoHelper()
	return placeOf(f.site().Instance(f.rec.Info.Bucket))
}

// rival is a second gateway on f's site, over a connection of its own: what it
// sends meets none of f's picks and is in none of f's counts.
func (f *writeFixture) rival(ctx context.Context) *cephsite.Gateway {
	GinkgoHelper()
	return f.site().Site.Gateway(ctx, nil, driver.Options{})
}

// loseRaces has win run before each of the next n writes f's gateway sends to
// the object at p, so that the write meets what win stored, and Ceph refuses
// it. The spec fails unless n writes come. It forgets what f has sent before.
func (f *writeFixture) loseRaces(n int, p place, win func(ctx context.Context)) {
	GinkgoHelper()
	s := f.site().Site
	s.On(cephtap.Writes, s.At(p.pool, p.ns, p.oid)).Times(n).
		Before(func(ctx context.Context, _ cephtap.Op) { win(ctx) }).Send()
	s.ResetCounters()
}

// answers is what Ceph said to each write f's gateway has sent to the object at
// p, nil for one that landed.
func (f *writeFixture) answers(p place) []error {
	GinkgoHelper()
	var errs []error
	for _, w := range f.site().Site.WritesTo(p.pool, p.ns, p.oid) {
		Expect(w.Op.Sent).To(Equal(1), "a write that Ceph has not answered, or twice")
		errs = append(errs, w.Op.Err)
	}
	return errs
}

// lost and landed match the answers to a write that met another's and to one
// that did not.
var (
	lost   = MatchError(radosclient.ErrCanceled)
	landed = BeNil()
)

// headWrite is what a write of a head does to its attrs.
type headWrite struct {
	guard []byte // the write tag the head must still have
	set   map[string][]byte
	rm    []string
	mtime time.Time
}

func headWriteOf(w cephstate.Sent) headWrite {
	GinkgoHelper()
	h := headWrite{set: map[string][]byte{}}
	for _, st := range w.Steps() {
		switch st := st.(type) {
		case *radosclient.CmpXattrStep:
			Expect(st.Name).To(Equal(meta.AttrIDTag))
			Expect(st.Op).To(Equal(radosclient.CmpEQ))
			h.guard = st.Value
		case *radosclient.SetXattrStep:
			h.set[st.Name] = st.Value
		case *radosclient.RmXattrStep:
			h.rm = append(h.rm, st.Name)
		default:
			Fail(fmt.Sprintf("a write of a head's attrs with a %T", st))
		}
	}
	var ok bool
	h.mtime, ok = w.Mtime()
	Expect(ok).To(BeTrue(), "the write carries no mtime")
	return h
}

// writeOfHead is the one write f's gateway has sent to the head of key in plain.
func (f *writeFixture) writeOfHead(key meta.ObjKey) headWrite {
	GinkgoHelper()
	p := f.headOf(key)
	sent := f.site().Site.WritesTo(p.pool, p.ns, p.oid)
	Expect(sent).To(HaveLen(1), "writes of %s", key)
	Expect(sent[0].Op.Err).NotTo(HaveOccurred())
	return headWriteOf(sent[0])
}

// setHeadAttrs lays set over the attrs of key in plain through s, as a request
// to that gateway does.
func (f *writeFixture) setHeadAttrs(ctx context.Context, s op.ObjectStore, key string, set map[string][]byte) {
	GinkgoHelper()
	st, err := s.StatObject(ctx, f.rec, meta.ObjKey{Name: key})
	Expect(err).NotTo(HaveOccurred())
	Expect(s.SetObjectAttrs(ctx, st, set, nil)).To(Succeed())
}

// editBucket stores through s what change makes of plain's record.
func editBucket(ctx context.Context, s op.BucketStore, change func(rec *op.BucketRecord)) {
	GinkgoHelper()
	rec, err := s.GetBucket(ctx, "", "plain")
	Expect(err).NotTo(HaveOccurred())
	change(rec)
	Expect(s.PutBucketInfo(ctx, rec)).To(Succeed())
}
