//go:build integration

package driver_test

import (
	"bytes"
	"net/http"
	"strings"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jhoblitt/rgw-go/internal/meta"
	"github.com/jhoblitt/rgw-go/internal/op"
	"github.com/jhoblitt/rgw-go/internal/op/opfakes"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephsite"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephtap"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephtest"
)

// bodySink collects the body a GetObject sends.
type bodySink struct{ body bytes.Buffer }

func (*bodySink) WriteHeader(int, http.Header)  {}
func (s *bodySink) Write(p []byte) (int, error) { return s.body.Write(p) }
func (*bodySink) Flush() error                  { return nil }

var _ = Describe("GetObject of one part over the driver", cephtest.CheckCluster, func() {
	It("reads the part head once, its first stripe with its stat, as radosgw's prefetch does", func(ctx SpecContext) {
		s := cephsite.New(ctx, cephsite.Config{Options: map[string]string{"rgw_multipart_min_part_size": "1"}})
		rec := s.AddBucket("plain", meta.UserOwner(meta.UserID{ID: "alice"}), nil)
		key := meta.ObjKey{Name: "multipart.bin"}
		second := readPayload(8<<20, 7)
		up := s.AddUpload(rec, key, op.UploadParams{Placement: rec.Info.PlacementRule})
		var parts []op.CompletePart
		for i, data := range []string{"first", string(second), "third"} {
			res, err := s.PutPart(ctx, up, i+1, strings.NewReader(data), op.PutParams{Size: int64(len(data))})
			Expect(err).NotTo(HaveOccurred())
			parts = append(parts, op.CompletePart{Number: i + 1, ETag: res.ETag})
		}
		_, err := s.Complete(ctx, up, parts)
		Expect(err).NotTo(HaveOccurred())
		s.Settle(rec, key)
		st, err := s.StatObject(ctx, rec, key)
		Expect(err).NotTo(HaveOccurred())
		partKey := func(ns, name string) meta.ObjKey { return meta.ObjKey{NS: ns, Name: st.Manifest.Prefix + name} }
		pool, ns, head := s.Head(rec, key)
		_, _, partHead := s.Head(rec, partKey(meta.NSMultipart, ".2"))
		_, _, partTail := s.Head(rec, partKey(meta.NSShadow, ".2_1"))

		env := s.Env()
		env.Authz, env.Metrics = &opfakes.FakeAuthorizer{}, op.NopMetrics{}
		sink := &bodySink{}
		part := 2
		o := &op.GetObject{GetData: true, PartNumber: &part, Sink: sink}
		r := &op.Request{
			Method: http.MethodGet, Bucket: "plain", Object: key,
			Env: env, Header: http.Header{}, Identity: op.Identity{OpMask: op.OpTypeAll},
		}
		reads := s.Site.Record(cephtap.Reads, cephtap.In(s.Site.Place(pool, ns)))
		Expect(op.Run(ctx, o, r)).To(Succeed())

		Expect(o.Status).To(Equal(http.StatusPartialContent))
		Expect(sink.body.Bytes()).To(Equal(second), "part 2 is 8 MiB")
		Expect(*o.PartsCount).To(Equal(3))
		var oids []string
		for _, call := range callsOf(reads.Ops()) {
			oids = append(oids, call.oid)
		}
		Expect(oids).To(ConsistOf(head, partHead, partTail),
			"the multipart head's stat, the part head's stat with its first 4 MiB, and the part's second stripe")
	})
})
