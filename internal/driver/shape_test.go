//go:build integration

package driver_test

import (
	"context"
	"fmt"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jhoblitt/rgw-go/internal/acl"
	"github.com/jhoblitt/rgw-go/internal/denc"
	"github.com/jhoblitt/rgw-go/internal/meta"
	"github.com/jhoblitt/rgw-go/internal/op"
	"github.com/jhoblitt/rgw-go/internal/radosclient"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephtap"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephtest"
	"github.com/jhoblitt/rgw-go/test/bench/seam"
)

// composition is what one RADOS write op carries, compared step type by step
// type: an xattr by its name, a class call by its class and method, a create
// by whether it is exclusive.
type composition struct {
	Steps []string
	Mtime bool
	Flags radosclient.OpFlags
}

func composed(w interface {
	Steps() []radosclient.Step
	Mtime() (time.Time, bool)
}, flags radosclient.OpFlags,
) composition {
	var kinds []string
	for _, st := range w.Steps() {
		switch x := st.(type) {
		case *radosclient.SetXattrStep:
			kinds = append(kinds, "SetXattr "+x.Name)
		case *radosclient.ExecStep:
			kinds = append(kinds, "Exec "+x.Class+"."+x.Method)
		case *radosclient.CreateStep:
			kinds = append(kinds, fmt.Sprintf("Create exclusive=%t", x.Exclusive))
		default:
			kinds = append(kinds, strings.TrimPrefix(fmt.Sprintf("%T", st), "*radosclient."))
		}
	}
	_, mtime := w.Mtime()
	return composition{Steps: kinds, Mtime: mtime, Flags: flags}
}

// shapeWrites runs one iteration of the seam benchmark's shape name at rel
// against a pool of c's own, and returns the compositions of the writes the
// iteration issued, Prepare's left out.
func shapeWrites(ctx context.Context, c *site, name string, rel denc.Release) []composition {
	GinkgoHelper()
	shapes, err := seam.ByName([]string{name})
	Expect(err).NotTo(HaveOccurred())
	sh := shapes[0]
	c.AddPool("bench-"+name, "")
	pool, err := c.Pool(ctx, "bench-"+name, "")
	Expect(err).NotTo(HaveOccurred())
	Expect(sh.Prepare(ctx, pool, rel, 1)).To(Succeed())
	writes := c.Record(cephtap.Writes, cephtap.In(c.Place("bench-"+name, "")))
	Expect(sh.Run(ctx, pool, 0, 0)).To(Succeed())
	ops := writes.Ops()
	out := make([]composition, 0, len(ops))
	for i := range ops {
		out = append(out, composed(ops[i].Write, ops[i].Flags))
	}
	Expect(out).To(HaveLen(sh.Ops()), "shape %s's writes against its Ops", name)
	return out
}

// The seam benchmark's headwrite4k and indexrtt shapes stand for the RADOS
// ops of a PUT within the head; their numbers say something about the
// gateway only while the driver sends those ops.
var _ = Describe("the seam benchmark's PUT shapes", cephtest.CheckCluster, func() {
	DescribeTable("compose what PutObject sends for a new 4 KiB object",
		func(ctx SpecContext, rel denc.Release) {
			mtime := time.Date(2026, 10, 11, 12, 0, 0, 0, time.UTC)
			c := newPutSite(ctx)
			s := openPutStore(ctx, c, rel, nil, mtime)
			rec := testBucket(putBucketID, 11)
			seedShards(c, rec)
			seedRecordInstance(c, rec)
			shard := indexShardOID(rec, "k")
			headOID := putBucketID + "_k"
			c.ResetCounters()

			body := strings.Repeat("x", 4<<10)
			_, err := s.PutObject(ctx, rec, meta.ObjKey{Name: "k"}, strings.NewReader(body), op.PutParams{
				Size: int64(len(body)),
				Attrs: map[string][]byte{
					meta.AttrACL:         encode(acl.DefaultPolicy(alice, "Alice")),
					meta.AttrContentType: []byte("application/octet-stream\x00"),
				},
			})
			Expect(err).NotTo(HaveOccurred())
			settle(s)

			Expect(c.WriteOrder(testDataPool, "")).To(Equal([]string{headOID}), "the data pool's writes: the head alone")
			Expect(c.WriteOrder(rookIndexPool, "")).To(Equal([]string{shard, shard}), "the index pool's writes: the prepare and the complete")
			Expect(c.Reads(testDataPool, "", headOID)).To(BeZero(), "a new object's head is not read")
			heads := c.WritesTo(testDataPool, "", headOID)
			Expect(heads).To(HaveLen(1), "one head write")
			Expect([]composition{composed(heads[0], heads[0].Flags())}).To(Equal(shapeWrites(ctx, c, "headwrite4k", rel)),
				"the head write against headwrite4k")

			index := c.WritesTo(rookIndexPool, "", shard)
			got := make([]composition, 0, len(index))
			for _, w := range index {
				got = append(got, composed(w, w.Flags()))
			}
			Expect(got).To(Equal(shapeWrites(ctx, c, "indexrtt", rel)), "the index prepare and complete against indexrtt")
		},
		Entry("on Squid", cephtest.On(denc.Squid), denc.Squid),
		Entry("on Tentacle", cephtest.On(denc.Tentacle), denc.Tentacle),
	)
})
