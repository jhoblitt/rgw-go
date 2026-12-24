//go:build integration

package s3_test

import (
	"context"
	"strings"
	"syscall"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"golang.org/x/sync/errgroup"

	"github.com/jhoblitt/rgw-go/internal/meta"
	"github.com/jhoblitt/rgw-go/internal/op"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephlink"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephsite"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephtap"
)

func init() {
	newSite = func(ctx context.Context, cfg storeConfig) testStore {
		GinkgoHelper()
		Expect(cfg.Release).To(Equal(cephlink.Release()), "a store of another release than the cluster's: label the spec with its release")
		return cephsite.New(ctx, cephsite.Config{ZoneGroup: cfg.ZoneGroup, Period: cfg.Period, Now: cfg.Now})
	}
}

// ceph is a cluster spec's store as what it is, a site that the spec can read
// and disturb past the gateway.
func ceph(s testStore) *cephsite.Store {
	GinkgoHelper()
	c, ok := s.(*cephsite.Store)
	Expect(ok).To(BeTrue(), "a store of type %T", s)
	return c
}

// inData matches what the gateway sends to the data pool of rec's bucket.
func inData(s testStore, rec *op.BucketRecord) cephtap.Match {
	GinkgoHelper()
	pool, ns, _ := ceph(s).Head(rec, meta.ObjKey{})
	return cephtap.In(ceph(s).Site.Place(pool, ns))
}

// failRead refuses the gateway's next read of key's head with EIO.
func failRead(s testStore, rec *op.BucketRecord, key string) {
	GinkgoHelper()
	pool, ns, oid := ceph(s).Head(rec, meta.ObjKey{Name: key})
	ceph(s).Site.FailNextRead(pool, ns, oid, syscall.EIO)
}

// puts is how many objects putAll puts at once.
const puts = 32

// putAll puts an object of one byte under each of keys.
func putAll(ctx context.Context, s testStore, rec *op.BucketRecord, keys []string) {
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
