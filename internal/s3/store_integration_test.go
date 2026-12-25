//go:build integration

package s3_test

import (
	"cmp"
	"context"
	"crypto/md5" //nolint:gosec // S3's ETag
	"encoding/hex"
	"slices"
	"strings"
	"syscall"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"golang.org/x/sync/errgroup"

	rgwcls "github.com/jhoblitt/rgw-go/internal/cls/rgw"
	"github.com/jhoblitt/rgw-go/internal/denc"
	"github.com/jhoblitt/rgw-go/internal/meta"
	"github.com/jhoblitt/rgw-go/internal/op"
	"github.com/jhoblitt/rgw-go/internal/radosclient"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephlink"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephsite"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephtap"
)

// storeConfig says what store a spec needs.
type storeConfig struct {
	// Release is the cluster's, so a spec that names one release carries
	// that release's label.
	Release   denc.Release
	ZoneGroup meta.ZoneGroup
	Period    meta.Period
	Params    meta.ZoneParams
	// Now is the store's clock; nil is the real one.
	Now func() time.Time
}

// newStore is an empty site of the spec's own on the run's cluster.
func newStore(ctx context.Context, cfg storeConfig) *cephsite.Store {
	GinkgoHelper()
	Expect(cfg.Release).To(Equal(cephlink.Release()), "a store of another release than the cluster's: label the spec with its release")
	c := cephsite.Config{ZoneGroup: cfg.ZoneGroup, Period: cfg.Period, Params: cfg.Params, Now: cfg.Now}
	if c.Period.ID != "" {
		c.Realm = meta.Realm{ID: "realm-1", Name: "realm"} // without one, a gateway reads no period
	}
	return cephsite.New(ctx, c)
}

// at is a clock that stands at t.
func at(t time.Time) func() time.Time { return func() time.Time { return t } }

// inData matches what the gateway sends to the data pool of rec's bucket.
func inData(s *cephsite.Store, rec *op.BucketRecord) cephtap.Match {
	GinkgoHelper()
	pool, ns, _ := s.Head(rec, meta.ObjKey{})
	return cephtap.In(s.Site.Place(pool, ns))
}

// failRead refuses the gateway's next read of key's head with EIO.
func failRead(s *cephsite.Store, rec *op.BucketRecord, key string) {
	GinkgoHelper()
	pool, ns, oid := s.Head(rec, meta.ObjKey{Name: key})
	s.Site.FailNextRead(pool, ns, oid, syscall.EIO)
}

// setXattrs writes attrs to the head of rec's key past the gateway, which
// stores no attr of no bytes.
func setXattrs(s *cephsite.Store, rec *op.BucketRecord, key meta.ObjKey, attrs map[string][]byte) {
	GinkgoHelper()
	if len(attrs) == 0 {
		return // Ceph refuses a write of nothing
	}
	pool, ns, oid := s.Head(rec, key)
	s.Site.Apply(pool, ns, oid, func(w *radosclient.WriteOp, _ denc.Release) {
		for name, v := range attrs {
			w.SetXattr(name, v)
		}
	})
}

// lcEntries are the entries of the lifecycle queue, which hold a bucket each.
func lcEntries(s *cephsite.Store) []rgwcls.LCEntry {
	GinkgoHelper()
	p := s.ZoneParams().LCPool
	var entries []rgwcls.LCEntry
	for _, shard := range s.Site.Objects(p.Name, p.NS) {
		for _, b := range shard.Omap {
			d := denc.NewDecoder(b)
			entries = append(entries, rgwcls.DecodeLCEntry(d))
			Expect(d.Err()).NotTo(HaveOccurred())
		}
	}
	slices.SortFunc(entries, func(a, b rgwcls.LCEntry) int { return strings.Compare(a.Bucket, b.Bucket) })
	return entries
}

// entriesOf is what the index lists of key in plain, its versions and delete
// markers, the current one first.
func (w *writeWorld) entriesOf(ctx context.Context, key string) []op.ObjectEntry {
	GinkgoHelper()
	res, err := w.store.ListObjects(ctx, w.bucket(ctx), op.ListObjectsParams{Prefix: key, MaxKeys: 1000, ListVersions: true})
	Expect(err).NotTo(HaveOccurred())
	return slices.DeleteFunc(res.Entries, func(e op.ObjectEntry) bool { return e.Key.Name != key })
}

// markerOf is the version of the delete marker that key in plain is at.
func (w *writeWorld) markerOf(ctx context.Context, key string) string {
	GinkgoHelper()
	entries := w.entriesOf(ctx, key)
	Expect(entries).NotTo(BeEmpty(), "%s has neither a version nor a marker", key)
	Expect(entries[0]).To(SatisfyAll(HaveField("IsLatest", true), HaveField("DeleteMarker", true)))
	return cmp.Or(entries[0].Key.Instance, meta.NullInstance)
}

// partSizes are what the parts of addMultipart's objects hold, the sizes of
// the squid-multipart golden's.
var partSizes = []int{8 << 20, 8 << 20, 4 << 20}

// addMultipart uploads key in parts of partSizes, whose bytes are zeros.
func addMultipart(s *cephsite.Store, rec *op.BucketRecord, key string) *op.ObjectState {
	GinkgoHelper()
	zeros := strings.Repeat("\x00", slices.Max(partSizes))
	parts := make([]string, len(partSizes))
	named := make([]op.CompletePart, len(partSizes))
	for i, size := range partSizes {
		parts[i] = zeros[:size]
		sum := md5.Sum([]byte(parts[i])) //nolint:gosec // the ETag S3 gives a part
		named[i] = op.CompletePart{Number: i + 1, ETag: hex.EncodeToString(sum[:])}
	}
	up := s.AddUpload(rec, meta.ObjKey{Name: key}, op.UploadParams{}, parts...)
	_, err := s.Complete(context.Background(), up, named)
	Expect(err).NotTo(HaveOccurred())
	st, err := s.StatObject(context.Background(), rec, meta.ObjKey{Name: key})
	Expect(err).NotTo(HaveOccurred())
	return st
}

// puts is how many objects putAll puts at once.
const puts = 32

// putAll puts an object of one byte under each of keys.
func putAll(ctx context.Context, s *cephsite.Store, rec *op.BucketRecord, keys []string) {
	GinkgoHelper()
	g, ctx := errgroup.WithContext(ctx)
	g.SetLimit(puts)
	for _, k := range keys {
		g.Go(func() error {
			_, err := s.PutObject(ctx, rec, meta.ObjKey{Name: k}, strings.NewReader("x"), op.PutParams{Size: 1})
			return err
		})
	}
	Expect(g.Wait()).To(Succeed())
}
