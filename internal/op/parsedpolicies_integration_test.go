//go:build integration

package op_test

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jhoblitt/rgw-go/internal/acl"
	"github.com/jhoblitt/rgw-go/internal/authz"
	"github.com/jhoblitt/rgw-go/internal/cephconf"
	"github.com/jhoblitt/rgw-go/internal/meta"
	"github.com/jhoblitt/rgw-go/internal/op"
	"github.com/jhoblitt/rgw-go/internal/tags"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephsite"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephtest"
)

// overtaken is a site's buckets whose first read by name answers rec, a record
// the store has replaced since, and counts the records read again.
type overtaken struct {
	op.BucketStore
	rec   *op.BucketRecord
	taken atomic.Bool
	again atomic.Int32
	// lost is how many of the reads again fail.
	lost atomic.Int32
}

func (b *overtaken) GetBucket(ctx context.Context, tenant, name string) (*op.BucketRecord, error) {
	if !b.taken.Swap(true) {
		return b.rec, nil
	}
	b.again.Add(1)
	return b.BucketStore.GetBucket(ctx, tenant, name)
}

func (b *overtaken) GetBucketInstanceUncached(ctx context.Context, id meta.BucketID) (*op.BucketRecord, error) {
	b.again.Add(1)
	if b.lost.Add(-1) >= 0 {
		return nil, errors.New("the read is lost")
	}
	return b.BucketStore.GetBucketInstanceUncached(ctx, id)
}

// heldBody is a body that notes, at each read, how many parsed policies held
// says are held.
type heldBody struct {
	io.Reader
	held func() int
	seen []int
}

func (b *heldBody) Read(p []byte) (int, error) {
	b.seen = append(b.seen, b.held())
	return b.Reader.Read(p)
}

// completing is an op that calls then as its run completes.
type completing struct {
	op.Op
	then func()
}

func (c completing) Complete(context.Context, *op.Request) { c.then() }

// markedPolicies are the policies parsed with a principal that is dropped, as
// the log of the parse has them.
func markedPolicies(log string) int { return strings.Count(log, "ignored policy principal") }

var _ = Describe("a request's parsed policies", cephtest.CheckCluster, func() {
	const (
		denyKept = `{"Effect":"Deny","Principal":"*","Action":["s3:DeleteObject","s3:DeleteObjectVersion"],"Resource":"*","Condition":{"StringEquals":{"s3:ExistingObjectTag/kept":"true"}}}`
		denyHeld = `{"Effect":"Deny","Principal":"*","Action":["s3:DeleteObject","s3:DeleteObjectVersion"],"Resource":"*","Condition":{"StringEquals":{"s3:ExistingObjectTag/held":"true"}}}`
	)
	// bucketPolicy is a policy whose parse markedPolicies counts.
	bucketPolicy := func(stmts ...string) []byte {
		mark := `{"Effect":"Allow","Principal":{"CanonicalUser":"mark"},"Action":"s3:GetObject","Resource":"*"}`
		return []byte(`{"Version":"2012-10-17","Statement":[` + strings.Join(append(stmts, mark), ",") + `]}`)
	}
	var (
		store   *cephsite.Store
		now     *op.BucketRecord
		buckets *overtaken
		r       *op.Request
	)
	BeforeEach(func(ctx SpecContext) {
		store = cephsite.New(ctx, cephsite.Config{})
		alice := postUser("alice")
		store.AddUser(*alice.User)
		old := store.AddBucket("plain", alice.Owner, func(rec *op.BucketRecord) {
			rec.Attrs[op.AttrIAMPolicy] = bucketPolicy(denyKept)
		})
		var err error
		now, err = store.GetBucket(ctx, "", "plain")
		Expect(err).NotTo(HaveOccurred())
		now.Info.Flags |= meta.BucketVersioned
		Expect(store.PutBucketInfo(ctx, now)).To(Succeed())
		buckets = &overtaken{BucketStore: store, rec: old}
		env := *store.Env()
		env.Buckets, env.Authz = buckets, authz.New(authz.DefaultConfig(store.Release()))
		r = &op.Request{
			ID: "tx1", Method: http.MethodPost, Header: http.Header{"Content-Length": {"1"}}, Bucket: "plain",
			Identity: alice, Env: &env, Body: strings.NewReader("x"), ContentLength: 1,
		}
	})
	held := func() int { return op.HeldPoliciesForTest(r) }
	// addKeys puts a version of n keys and returns their names.
	addKeys := func(n int) []string {
		var names []string
		for i := range n {
			names = append(names, fmt.Sprintf("k%d", i))
			store.AddObject(now, meta.ObjKey{Name: names[i], Instance: "v1"}, "x", op.PutParams{})
		}
		return names
	}
	addTagged := func(key, tag string) {
		set := encodedTags(tags.Set{Tags: []tags.Tag{{Key: tag, Value: "true"}}})
		store.AddObject(now, meta.ObjKey{Name: key, Instance: "v1"}, "x", op.PutParams{Attrs: map[string][]byte{tags.Attr: set}})
	}

	Describe("of a bucket whose versioning is set beside the request", func() {
		// The record the request loaded knows no version of a key, so that each
		// delete of one is overtaken.
		It("are parsed once of the record its keys each read again", func(ctx SpecContext) {
			names := addKeys(20)
			logs := captureLogs()
			m := &multiDelete{}
			Expect(op.Run(ctx, m.op(entriesOf(names...), nil), r)).To(Succeed())
			Expect(m.results).To(HaveLen(len(names)))
			for _, res := range m.results {
				Expect(res.Err).NotTo(HaveOccurred())
				Expect(res.DeleteMarker).To(BeTrue(), "the delete is made under the record read again")
			}
			Expect(buckets.again.Load()).To(BeEquivalentTo(len(names)), "each later round reads the record itself")
			Expect(markedPolicies(logs.String())).To(Equal(2), "the record loaded, and the one read again")
		})

		It("are of the record a later key reads, when the first key's read of it fails", func(ctx SpecContext) {
			names := addKeys(5)
			buckets.lost.Store(1)
			r.Env.Conf = cephconf.NewOptions(cephconf.MapGetter{"rgw_multi_obj_del_max_aio": "1"})
			m := &multiDelete{}
			Expect(op.Run(ctx, m.op(entriesOf(names...), nil), r)).To(Succeed())
			Expect(m.results).To(HaveLen(len(names)))
			Expect(m.results[0].Err).To(MatchError(ContainSubstring("the read is lost")))
			for _, res := range m.results[1:] {
				Expect(res.Err).NotTo(HaveOccurred(), res.Key.Name)
				Expect(res.DeleteMarker).To(BeTrue(), "the delete is made under the record read again")
			}
			Expect(buckets.again.Load()).To(BeEquivalentTo(len(names)))
		})

		It("judge a delete made again by the policy the bucket has since", func(ctx SpecContext) {
			Expect(store.PutBucketAttrs(ctx, now, map[string][]byte{op.AttrIAMPolicy: bucketPolicy(denyHeld)}, nil)).To(Succeed())
			names := addKeys(3)
			addTagged("held", "held")
			addTagged("kept", "kept")
			m := &multiDelete{}
			Expect(op.Run(ctx, m.op(entriesOf(append(names, "held", "kept")...), nil), r)).To(Succeed())
			errs := errByKey(m.results)
			Expect(errs["held"]).To(MatchError(op.ErrAccessDenied), "the policy set since forbids it")
			Expect(errs["kept"]).To(MatchError(op.ErrAccessDenied), "the policy the request loaded does")
			for _, name := range names {
				Expect(errs[name]).NotTo(HaveOccurred())
			}

			buckets.taken.Store(false)
			one := *r
			one.Object = meta.ObjKey{Name: "held"}
			Expect(op.Run(ctx, &op.DeleteObject{}, &one)).To(MatchError(op.ErrAccessDenied))
		})

		// The version is as the first check read it, so that nothing but the
		// check made again stands between it and its removal.
		It("keep a null version that the policy the bucket has since protects", func(ctx SpecContext) {
			null := meta.ObjKey{Name: "null", Instance: meta.NullInstance}
			set := encodedTags(tags.Set{Tags: []tags.Tag{{Key: "held", Value: "true"}}})
			store.AddObject(now, null, "x", op.PutParams{Attrs: map[string][]byte{tags.Attr: set}})
			Expect(store.PutBucketAttrs(ctx, now, map[string][]byte{op.AttrIAMPolicy: bucketPolicy(denyHeld)}, nil)).To(Succeed())
			m := &multiDelete{}
			Expect(op.Run(ctx, m.op([]op.DeleteObjectsEntry{{Key: null}}, nil), r)).To(Succeed())
			Expect(m.results).To(HaveLen(1))
			Expect(m.results[0].Err).To(MatchError(op.ErrAccessDenied))
			st, err := store.StatObject(ctx, now, null)
			Expect(err).NotTo(HaveOccurred())
			Expect(st.Exists).To(BeTrue())
		})
	})

	It("are not held by a bucket write that is made again, nor while its body is read", func(ctx SpecContext) {
		var seen []int
		o := &op.PutBucketTagging{Params: func(_ context.Context, o *op.PutBucketTagging) error {
			seen = append(seen, held())
			o.Set = tags.Set{Tags: []tags.Tag{{Key: "a", Value: "b"}}}
			return nil
		}}
		Expect(op.Run(ctx, o, r)).To(Succeed())
		Expect(buckets.again.Load()).To(BeEquivalentTo(1))
		Expect(seen).To(Equal([]int{0}))
		Expect(held()).To(BeZero())
	})

	Describe("of an op that checks in Execute", func() {
		// answered runs a DeleteObjects of n keys whose client takes nothing of
		// what at writes until no policy is held.
		answered := func(ctx SpecContext, n int, at string) *multiDelete {
			GinkgoHelper()
			buckets.rec = now
			names := addKeys(n)
			body := &heldBody{Reader: strings.NewReader("x"), held: held}
			r.Body = body
			m := &multiDelete{}
			o := m.op(entriesOf(names...), nil)
			var once sync.Once
			slow := func(event string) {
				if event != at {
					return
				}
				once.Do(func() {
					defer GinkgoRecover()
					Eventually(held).WithTimeout(time.Minute).Should(BeZero(), "a client that reads nothing holds up no key")
				})
			}
			begin, result := o.Begin, o.Result
			o.Begin = func() error { slow("begin"); return begin() }
			o.Result = func(res op.DeleteResult) { slow("result"); result(res) }
			Expect(op.Run(ctx, o, r)).To(Succeed())
			Expect(body.seen).NotTo(BeEmpty())
			Expect(body.seen).To(HaveEach(0))
			Expect(m.events[:2]).To(Equal([]string{"parse x", "begin"}))
			Expect(m.results).To(HaveLen(n))
			for _, res := range m.results {
				Expect(res.Err).NotTo(HaveOccurred())
			}
			return m
		}
		It("DeleteObjects are let go though its client does not take the response's start", func(ctx SpecContext) { answered(ctx, 40, "begin") })
		It("DeleteObjects are let go though its client takes no key's result", func(ctx SpecContext) { answered(ctx, 40, "result") })

		It("DeleteObjects are let go before it answers a request it refuses whole", func(ctx SpecContext) {
			m := &multiDelete{}
			o := m.op(nil, op.ErrMalformedXML)
			o.Status = func(error) { m.record(fmt.Sprintf("status, %d held", held())) }
			Expect(op.Run(ctx, o, r)).NotTo(Succeed())
			Expect(m.events).To(Equal([]string{"parse x", "status, 0 held"}))
		})

		DescribeTable("are let go by the time the response is written, and the body is never read",
			func(ctx SpecContext, o op.Op) {
				buckets.rec = now
				r.Object = meta.ObjKey{Name: "k"}
				r.Body = &heldBody{held: func() int { Fail("the body is read"); return 0 }}
				Expect(op.Run(ctx, o, r)).To(Succeed())
				Expect(held()).To(BeZero())
			},
			Entry("DeleteObject", &op.DeleteObject{}),
			Entry("DeleteBucket", &op.DeleteBucket{}),
			Entry("GetBucketPolicyStatus", &op.GetBucketPolicyStatus{}),
		)

		It("CreateBucket are not held while the body is read", func(ctx SpecContext) {
			var seen []int
			r.Bucket = "fresh"
			buckets.taken.Store(true)
			ownership := acl.ObjectWriter
			o := &op.CreateBucket{
				ACL: acl.DefaultPolicy(r.Identity.Owner, "ALICE"), ObjectOwnership: &ownership,
				Params: func(context.Context, *op.CreateBucket) error { seen = append(seen, held()); return nil },
			}
			Expect(op.Run(ctx, o, r)).To(Succeed())
			Expect(seen).To(Equal([]int{0}))
			Expect(held()).To(BeZero())
		})
	})

	It("of a DeleteBucket are those of the record it found changed, and no more of the one it loaded", func(ctx SpecContext) {
		var after []int
		o := completing{&op.DeleteBucket{}, func() { after = append(after, held()) }}
		logs := captureLogs()
		Expect(op.Run(ctx, o, r)).To(Succeed())
		Expect(markedPolicies(logs.String())).To(Equal(2))
		Expect(after).To(Equal([]int{2}))
	})
})
