//go:build integration

package driver_test

import (
	"context"
	"fmt"
	"net/http"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jhoblitt/rgw-go/internal/denc"
	"github.com/jhoblitt/rgw-go/internal/meta"
	"github.com/jhoblitt/rgw-go/internal/op"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephtap"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephtest"
)

const (
	keyIndex   = "users.keys"
	swiftIndex = "users.swift"
	holders    = "users.keys.rgw-go-key-holders"
	emailIndex = "users.email"
)

// addsErinKey is PUT /admin/user?key of her key.
func addsErinKey(key string) *op.CreateKey {
	o := op.NewCreateKey()
	o.UID = meta.UserID{ID: "erin"}
	o.Key.AccessKey, o.Key.SecretKey, o.Key.GenerateKey = key, "SK"+key[2:], false
	return o
}

// addsErinSubuser is PUT /admin/user?subuser of erin:sw with a Swift key.
func addsErinSubuser() *op.CreateSubuser {
	o := op.NewCreateSubuser()
	o.UID, o.Subuser, o.Perm = meta.UserID{ID: "erin"}, "sw", "full"
	o.Key.SecretKey = "s"
	return o
}

// A naming is a request that names a key of erin.
type naming struct {
	// ns and oid are the key's index.
	ns, oid string
	// maker says the request makes erin, who is there for the others.
	maker   bool
	request func() op.Op
	// again is what the request answers once its key is in the user.
	again error
}

var namings = map[string]naming{
	"a user's creation": {keyIndex, "AKerin", true, func() op.Op {
		o := newErin("AKerin", "")
		o.Key.SecretKey = "SKerin"
		return o
	}, op.ErrUserAlreadyExists},
	"a key's creation": {keyIndex, "AKerin", false, func() op.Op { return addsErinKey("AKerin") }, nil},
	"a user's change": {keyIndex, "AKerin", false, func() op.Op {
		o := op.NewModifyUser()
		o.UID, o.Key.AccessKey, o.Key.SecretKey = meta.UserID{ID: "erin"}, "AKerin", "SKerin"
		return o
	}, nil},
	"a subuser's Swift key": {swiftIndex, "erin:sw", false, func() op.Op { return addsErinSubuser() }, nil},
	"a Swift key's creation": {swiftIndex, "erin:sw", false, func() op.Op {
		o := op.NewCreateKey()
		o.UID, o.Key.Subuser, o.Key.Type, o.Key.SecretKey, o.Key.GenerateKey = meta.UserID{ID: "erin"}, "erin:sw", op.KeyTypeSwift, "s", false
		return o
	}, nil},
}

var _ = Describe("a request that names a user's key", cephtest.CheckCluster, func() {
	for _, rel := range []denc.Release{denc.Squid, denc.Tentacle} {
		Context(fmt.Sprintf("on %v", rel), cephtest.On(rel), func() {
			world := func(ctx context.Context, n naming) *suspendWorld {
				GinkgoHelper()
				w := newSuspendWorld(ctx)
				if !n.maker {
					Expect(w.run(ctx, w.s.Env(), newErin("AKFIRST", ""))).To(Succeed())
				}
				return w
			}
			for what, n := range namings {
				It("indexes the key though the index's write failed once and the user has the key by then, for "+what, func(ctx SpecContext) {
					w := world(ctx, n)
					w.c.On(cephtap.Writes, w.c.At(rookMetaPool, n.ns, n.oid)).Refuse(cephtap.EIO)
					Expect(w.run(ctx, w.s.Env(), n.request())).To(MatchError(op.ErrUnknown))
					u := w.userNow("erin")
					Expect(u).NotTo(BeNil())
					Expect(w.indexed(n.ns, n.oid)).To(BeEmpty())
					err := w.run(ctx, w.s.Env(), n.request())
					if n.again == nil {
						Expect(err).NotTo(HaveOccurred())
					} else {
						Expect(err).To(MatchError(n.again))
					}
					Expect(w.indexed(n.ns, n.oid)).To(Equal("erin"))
					if n.ns == keyIndex {
						Expect(w.send(ctx, w.other, "erin", http.MethodGet, "/")).To(HavePrefix("200"))
					}
				})

				It("is refused, before the user is written, when the index names another user, for "+what, func(ctx SpecContext) {
					w := world(ctx, n)
					w.c.On(cephtap.Writes, w.c.At(rookMetaPool, n.ns, n.oid)).Refuse(cephtap.EIO)
					Expect(w.run(ctx, w.s.Env(), n.request())).NotTo(Succeed())
					dan := meta.NewUserInfo()
					dan.UserID = meta.UserID{ID: "dan"}
					seedUser(w.c, dan, nil, meta.ObjVersion{Ver: 1, Tag: "dan"})
					w.c.store(rookMetaPool, n.ns, n.oid, &stored{Data: encode(meta.UID("dan"))})
					before := w.c.Object(rookMetaPool, "users.uid", "erin")
					writes := w.c.Record(cephtap.Writes, w.c.At(rookMetaPool, "users.uid", "erin"))
					Expect(w.run(ctx, w.s.Env(), n.request())).NotTo(Succeed())
					Expect(writes.Ops()).To(BeEmpty())
					Expect(w.c.Object(rookMetaPool, "users.uid", "erin").Data).To(Equal(before.Data))
					Expect(w.indexed(n.ns, n.oid)).To(Equal("dan"))
				})
			}

			It("does not index a creation's key whose secret is another than the stored one", func(ctx SpecContext) {
				n := namings["a user's creation"]
				w := world(ctx, n)
				w.c.On(cephtap.Writes, w.c.At(rookMetaPool, n.ns, n.oid)).Refuse(cephtap.EIO)
				Expect(w.run(ctx, w.s.Env(), n.request())).NotTo(Succeed())
				Expect(w.run(ctx, w.s.Env(), newErin("AKerin", ""))).To(MatchError(op.ErrUserAlreadyExists))
				Expect(w.indexed(n.ns, n.oid)).To(BeEmpty())
			})

			It("leaves the index of a key it deactivates alone", func(ctx SpecContext) {
				w := world(ctx, namings["a key's creation"])
				Expect(w.run(ctx, w.s.Env(), addsErinKey("AKerin"))).To(Succeed())
				o := addsErinKey("AKerin")
				o.Key.Active = new(false)
				Expect(w.run(ctx, w.s.Env(), o)).To(Succeed())
				Expect(w.indexed(keyIndex, "AKerin")).To(BeEmpty())
			})

			It("costs an ordinary change of the user nothing", func(ctx SpecContext) {
				w := world(ctx, namings["a key's creation"])
				writes := w.c.Record(cephtap.Writes)
				o := op.NewModifyUser()
				o.UID, o.DisplayName = meta.UserID{ID: "erin"}, "Erin"
				Expect(w.run(ctx, w.s.Env(), o)).To(Succeed())
				var oids []string
				for _, sent := range writes.Ops() {
					oids = append(oids, sent.OID)
				}
				Expect(oids).To(ConsistOf("erin", "AKFIRST"), "she and the claim of the key she keeps")
			})
		})
	}
})
