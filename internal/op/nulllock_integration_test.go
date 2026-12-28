//go:build integration

package op_test

import (
	"bytes"
	"context"
	"fmt"
	"net/http"
	"strings"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jhoblitt/rgw-go/internal/meta"
	"github.com/jhoblitt/rgw-go/internal/op"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephtap"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephtest"
)

var lockedNull = meta.ObjKey{Name: "small", Instance: meta.NullInstance}

// The request loaded the bucket's record while its versioning was suspended,
// and read the key's OLH head while that held no data.
var _ = Describe("a write of the null version that began before the one there was locked", cephtest.CheckCluster, func() {
	const enabled, suspended, locks = meta.BucketVersioned, meta.BucketVersioned | meta.BucketVersionsSuspended, meta.BucketObjLockEnabled

	put := func(ifNoneMatch *string) func(context.Context, *writeFixture) func() error {
		return func(ctx context.Context, f *writeFixture) func() error {
			return func() error {
				o := &op.PutObject{ACL: f.copyOf("").ACL, Body: strings.NewReader("other"), Size: 5}
				o.IfNoneMatch = ifNoneMatch
				return op.Run(ctx, o, f.req(http.MethodPut, "plain", "small"))
			}
		}
	}
	for name, prepare := range map[string]func(ctx context.Context, f *writeFixture) func() error{
		"PutObject":               put(nil),
		"PutObject If-None-Match": put(new("*")),
		"CopyObject": func(ctx context.Context, f *writeFixture) func() error {
			f.put(ctx, "src", []byte("other"))
			return func() error { return op.Run(ctx, f.copyOf("src"), f.req(http.MethodPut, "plain", "small")) }
		},
		"CompleteMultipartUpload": func(ctx context.Context, f *writeFixture) func() error {
			id := f.initUpload(ctx, "small")
			doc := completeDoc(xmlPart("1", f.uploadPart(ctx, "small", id, 1, []byte("other"))))
			return func() error {
				return op.Run(ctx, &op.CompleteMultipart{UploadID: id}, f.bodyReq(http.MethodPost, "small", doc))
			}
		},
	} {
		for was, removed := range map[string]meta.ObjKey{"its null version deleted": lockedNull, "a null delete marker current": {Name: "small"}} {
			conditional := strings.Contains(name, "If-None-Match")
			if conditional && removed == lockedNull {
				continue // v1 is current
			}
			for lock, attrs := range map[string]map[string][]byte{
				"a legal hold":           {meta.AttrObjectLegalHold: legalHoldBytes("ON")},
				"a GOVERNANCE retention": {meta.AttrObjectRetention: retentionBytes("GOVERNANCE", day(3))},
				"a COMPLIANCE retention": {meta.AttrObjectRetention: retentionBytes("COMPLIANCE", day(3))},
				"a hold taken off":       {meta.AttrObjectLegalHold: legalHoldBytes("OFF")},
			} {
				for _, now := range []uint32{enabled | locks, suspended | locks} {
					// The compare of the head write refuses the write, and then the
					// condition or the lock decides its answer.
					var answer error
					switch {
					case conditional:
						answer = op.ErrPreconditionFailed
					case now&meta.BucketVersionsSuspended == 0:
						answer = op.ErrSlowDown // the next attempt writes a version of its own
					case lock != "a hold taken off":
						answer = op.ErrAccessDenied
					}
					It(fmt.Sprintf("never replaces it: %s, %s, %s, the bucket's flags %#x by then", name, lock, was, now), func(ctx SpecContext) {
						f := newMPSite(ctx)
						flags := func(flags uint32) {
							GinkgoHelper()
							f.rec = editBucket(ctx, f.store, func(rec *op.BucketRecord) { rec.Info.Flags = flags })
						}
						flags(enabled)
						f.putVersion(ctx, "small", "v1", "one")
						flags(suspended)
						Expect(f.store.DeleteObject(ctx, f.rec, removed, op.DeleteParams{})).Error().NotTo(HaveOccurred())
						send := prepare(ctx, f)
						f.site().Settle(f.rec)

						arm := f.site().Site.On(cephtap.Writes, f.at(f.headOf(meta.ObjKey{Name: "small"})), cephtap.Calls("obj_remove")).
							Before(func(ctx context.Context, _ cephtap.Op) {
								defer GinkgoRecover()
								// The write held here has its index entry prepared, so none settles.
								_, err := f.store.PutObject(ctx, f.rec, meta.ObjKey{Name: "small"}, strings.NewReader("precious"),
									op.PutParams{Size: 8, Attrs: map[string][]byte{meta.AttrACL: f.aliceACL}})
								Expect(err).NotTo(HaveOccurred())
								flags(now)
								st, err := f.store.StatObject(ctx, f.rec, lockedNull)
								Expect(err).NotTo(HaveOccurred())
								Expect(f.store.SetObjectAttrs(ctx, st, attrs, nil)).To(Succeed())
							}).Send()
						err := send()
						Expect(arm.Hits()).To(Equal(1), "the write came to its head op")

						if answer != nil {
							Expect(err).To(MatchError(answer))
						} else {
							Expect(err).NotTo(HaveOccurred(), "the older of the two writes")
						}
						st, serr := f.store.PrefetchObject(ctx, f.rec, lockedNull)
						Expect(serr).NotTo(HaveOccurred())
						Expect(st.Exists).To(BeTrue())
						Expect(string(st.Head)).To(Equal("precious"))
						for attr, v := range attrs {
							Expect(bytes.Equal(st.Attrs[attr], v)).To(BeTrue(), attr)
						}
					})
				}
			}
		}
	}
})
