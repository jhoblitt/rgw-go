//go:build integration

package s3_test

import (
	"net/http"
	"strconv"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jhoblitt/rgw-go/internal/denc"
	"github.com/jhoblitt/rgw-go/internal/meta"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephlink"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephstate"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephtest"
	"github.com/jhoblitt/rgw-go/internal/testutil/rgwpause"
)

var _ = Describe("a part copied from an object only a radosgw makes", cephtest.CheckCluster, func() {
	It("has data of its own, to which nothing is appended, where the source is appendable", func(ctx SpecContext) {
		w := newPartVersions(ctx, "")
		appends := func(key string, pos int, data string) ownAnswer {
			return ownAnswerOf(w.radosgw(ctx, http.MethodPut, "/plain/"+key+"?append&position="+strconv.Itoa(pos), data))
		}
		first, second := partOf("a"), partOf("b")
		Expect(appends("src", 0, first)).To(Equal(ownOK))
		Expect(appends("src", len(first), second)).To(Equal(ownOK))
		id := w.begins()
		for n, hdr := range [][]string{nil, {"X-Amz-Copy-Source-Range", "bytes=5242880-10485759"}} {
			hdr = append([]string{"Content-Length", "0", "X-Amz-Copy-Source", "/plain/src"}, hdr...)
			Expect(ownAnswerOf(w.send(w.alice, http.MethodPut, partTarget(n+1, id, ""), "", hdr...))).To(Equal(ownOK))
		}
		Expect(appends("src", len(first+second), "more")).To(Equal(ownOK), "an append to the source")
		Expect(w.do(w.alice, http.MethodDelete, "/plain/src", "")).To(Equal(ownGone))
		rgwpause.Admin(ctx, w.store, "gc", "process", "--include-all")
		rec := w.rgwgo(ctx, http.MethodPost, "/plain/k?uploadId="+id, completion(md5Hex(first+second), md5Hex(second)))
		Expect(ownAnswerOf(rec)).To(Equal(ownOK))
		w.expectWhole(ctx, "", first, second, second)
		Expect(appends("k", len(first+second+second), "more")).To(Equal(ownAnswer{http.StatusConflict, "ObjectNotAppendable"}))
	})

	It("is 403 InvalidObjectState, a range's too, while the source is in a cloud, and is stored once it is restored", func(ctx SpecContext) {
		w := newPartVersions(ctx, "")
		id := w.begins()
		for _, tier := range []string{meta.TierTypeCloudS3, meta.TierTypeCloudS3Glacier} {
			for _, restored := range []bool{false, true} {
				Expect(w.do(w.alice, http.MethodPut, "/plain/src", "data")).To(Equal(ownOK))
				pool, ns, oid := w.store.Head(w.bucket(ctx, "plain"), meta.ObjKey{Name: "src"})
				w.store.Site.Edit(pool, ns, oid, func(o *cephstate.Object) {
					d := denc.NewDecoder(o.Xattrs[meta.AttrManifest])
					m := meta.DecodeManifest(d)
					Expect(d.Err()).NotTo(HaveOccurred())
					m.TierType = tier
					if !restored {
						m.ObjSize, o.Data = 0, nil
					}
					e := denc.NewEncoder()
					m.Encode(e, cephlink.Release())
					o.Xattrs[meta.AttrManifest] = e.Bytes()
				})
				before := w.stored(ctx)
				for _, hdr := range [][]string{nil, {"X-Amz-Copy-Source-Range", "bytes=0-1"}} {
					hdr = append([]string{"Content-Length", "0", "X-Amz-Copy-Source", "/plain/src"}, hdr...)
					answer := ownAnswerOf(w.send(w.alice, http.MethodPut, partTarget(1, id, ""), "", hdr...))
					if restored {
						Expect(answer).To(Equal(ownOK), "%s, %q", tier, hdr)
						continue
					}
					Expect(answer).To(Equal(ownAnswer{http.StatusForbidden, "InvalidObjectState"}), "%s, %q", tier, hdr)
					Expect(w.stored(ctx)).To(ConsistOf(before))
				}
			}
		}
	})
})
