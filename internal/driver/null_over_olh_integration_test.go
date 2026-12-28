//go:build integration

package driver_test

import (
	"context"
	"slices"
	"strings"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jhoblitt/rgw-go/internal/meta"
	"github.com/jhoblitt/rgw-go/internal/op"
	"github.com/jhoblitt/rgw-go/internal/radosclient"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephtap"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephtest"
)

// nullWriters are the requests that store a null version, by name. Each gives
// one that stores name's data, ready to be sent.
var nullWriters = map[string]func(e lateRemoval, name string) func() *request{
	"PutObject": func(e lateRemoval, name string) func() *request {
		return func() *request { return e.writes(0, name, op.PutParams{}) }
	},
	"PutObject If-None-Match": func(e lateRemoval, name string) func() *request {
		return func() *request {
			data := e.body(name)
			return e.joins(&request{stores: data, may: []error{op.ErrSlowDown, op.ErrPreconditionFailed}}, name, func(ctx context.Context) error {
				return e.put(ctx, 0, "", data, op.PutParams{IfNoneMatch: "*"})
			})
		}
	},
	"CopyObject": func(e lateRemoval, name string) func() *request {
		ctx, g, data, from := context.Background(), e.gateways[0], e.body(name), meta.ObjKey{Name: "source-" + name}
		_, err := g.PutObject(ctx, schedSources(), from, strings.NewReader(data), op.PutParams{Attrs: e.attrs, Size: int64(len(data)), Tag: "tag-" + from.Name})
		schedMust("putting a copy's source", err)
		src, err := g.PrefetchObject(ctx, schedSources(), from)
		schedMust("reading a copy's source", err)
		return func() *request {
			return e.joins(&request{stores: data, may: []error{op.ErrSlowDown}}, name, func(ctx context.Context) error {
				_, err := g.CopyObject(ctx, src, e.rec, schedKey(""), op.CopyParams{Attrs: e.attrs, ReplaceAttrs: true, Tag: "tag-" + name})
				return err
			})
		}
	},
	"CompleteMultipartUpload": func(e lateRemoval, name string) func() *request {
		s := &stopped{schedEnv: e.schedEnv}
		u := s.starts(name, 0)
		return func() *request { return s.completes(0, name, u) }
	},
}

// Neither a GET nor a head names the tails of the write that lands first, so
// the judge finds them where the second takes no notice of it.
var _ = Describe("a null write over an OLH head without data", cephtest.CheckCluster, func() {
	// held has a write of the kind come to its head op over such a head.
	held := func(e lateRemoval, kind string, marker bool) *request {
		e.suspended()
		instance := meta.NullInstance
		if marker {
			instance = ""
		}
		schedMust("removing the null version", e.remove(context.Background(), 0, instance))
		e.requests, e.bare = nil, true
		send := nullWriters[kind](e, "A")
		e.settled()
		a := send()
		e.until(a, "head", e.onHead(cephtap.Calls("obj_remove")))
		return a
	}
	for kind := range nullWriters {
		conditional := strings.Contains(kind, "If-None-Match")
		for _, marker := range []bool{false, true} {
			if conditional && !marker {
				continue // v1 is current
			}
			under := ", its null version removed"
			if marker {
				under = ", under a null delete marker"
			}
			for other := range nullWriters {
				if other == "PutObject If-None-Match" && !marker {
					continue
				}
				It("leaves every tail named or queued: "+kind+" beside "+other+under, func() {
					var a, b *request
					_, holds, faults := runOrder(true, func(e lateRemoval) {
						send := nullWriters[other](e, "B")
						a = held(e, kind, marker)
						b = send()
						e.whole(b)
						e.whole(a)
					})
					if kind == "CompleteMultipartUpload" {
						// V48: the parts of a completion that loses to another write.
						faults = slices.DeleteFunc(faults, func(f string) bool { return f == tailsLeft })
					}
					Expect(faults).To(BeEmpty())
					Expect(b.Err).NotTo(HaveOccurred())
					Expect(holds).To(Equal("B"))
					if conditional {
						Expect(a.Err).To(MatchError(op.ErrPreconditionFailed), "the condition, judged on what B stored")
					} else {
						Expect(a.Err).NotTo(HaveOccurred(), "the older of the two")
					}
				})
			}
			if conditional {
				It("leaves every tail named or queued, over null data under a versioned delete marker: "+kind, func() {
					var a *request
					_, holds, faults := runOrder(true, func(e lateRemoval) {
						e.suspended()
						_, err := e.gateways[0].DeleteObject(context.Background(), e.enabled(), schedKey(""), op.DeleteParams{Again: permitted})
						schedMust("the marker", err)
						e.bare, e.unjudged = true, []string{entryStuck} // the marker's entry, whose instance is drawn
						send := nullWriters[kind](e, "A")
						e.settled()
						a = send()
						e.until(a, "head", e.onHead(cephtap.Calls("obj_remove")))
						b := e.writes(0, "B", op.PutParams{})
						e.whole(b)
						schedMust("B", b.Err)
						e.whole(a)
					})
					Expect(faults).To(BeEmpty())
					Expect(a.Err).To(MatchError(op.ErrPreconditionFailed))
					Expect(holds).To(Equal("B"))
				})
			}
			if conditional {
				// The marker's link makes the head, with a write tag. The write has waited
				// for a modification that nobody ends, so a pending one no longer
				// refuses it, and until B links, the head names the marker.
				It("leaves every tail named or queued, over the head of a delete marker for no object: "+kind, func() {
					var a, b *request
					_, _, faults := runOrder(true, func(e lateRemoval) {
						e.suspended()
						e.onlyNull()
						schedMust("removing the null version", e.remove(context.Background(), 0, meta.NullInstance))
						schedMust("the marker", e.remove(context.Background(), 0, ""))
						Expect(e.state().olhAttrs).To(HaveKeyWithValue(meta.AttrIDTag, Not(BeEmpty())))
						e.requests, e.bare = nil, true
						send := nullWriters[kind](e, "A")
						e.radosgwInit()
						e.settled()
						a = send()
						e.until(a, "head", e.onHead(cephtap.Calls("obj_remove")))
						b = e.writes(0, "B", op.PutParams{})
						e.past(b, "head", e.onHead(cephtap.Calls("obj_remove")))
						e.whole(a)
						e.whole(b)
					})
					Expect(faults).NotTo(ContainElement(tailsLeft))
					Expect(a.Err).NotTo(HaveOccurred())
					Expect(b.Err).NotTo(HaveOccurred())
				})
			}
			It("lands after another has only tagged the head: "+kind+under, func() {
				var a *request
				_, holds, faults := runOrder(true, func(e lateRemoval) {
					a = held(e, kind, marker)
					w := radosclient.NewWriteOp()
					w.SetXattr(meta.AttrIDTag, []byte("fence\x00"))
					schedMust("tagging the head", e.write(schedData, e.headOID(""), w))
					e.whole(a)
				})
				Expect(faults).To(BeEmpty())
				Expect(a.Err).NotTo(HaveOccurred())
				Expect(holds).To(Equal("A"))
			})
		}
	}
})
