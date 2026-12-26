//go:build integration

package authz_test

import (
	"net/http"
	"net/url"
	"strings"
	"sync"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jhoblitt/rgw-go/internal/authz"
	"github.com/jhoblitt/rgw-go/internal/meta"
	"github.com/jhoblitt/rgw-go/internal/op"
	"github.com/jhoblitt/rgw-go/internal/policy"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephlink"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephsite"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephtap"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephtest"
)

var _ = Describe("a request's policy budget", cephtest.CheckCluster, func() {
	It("is one for all the keys of a DeleteObjects", func(ctx SpecContext) {
		store, eval := cephsite.New(ctx, cephsite.Config{}), authz.New(evalConfig(cephlink.Release()))
		owner := userOwner("", "alice")
		rec := store.AddBucket("b", owner, func(rec *op.BucketRecord) {
			rec.Attrs = map[string][]byte{
				meta.AttrACL: aclAttr(publicRead(owner)), attrIAMPolicy: []byte(slowPolicy("Allow", `"*"`, 3)),
			}
		})
		entries := make([]op.DeleteObjectsEntry, 20)
		var puts sync.WaitGroup
		for i := range entries {
			entries[i].Key.Name = strings.Repeat("k", i+1)
			puts.Go(func() {
				defer GinkgoRecover()
				store.AddObject(rec, entries[i].Key, "x", op.PutParams{})
			})
		}
		puts.Wait()
		env := store.Env()
		env.Authz = eval
		r := &op.Request{
			ID: "tx1", Method: http.MethodPost, Header: http.Header{"User-Agent": {slowAgent}, "Content-Length": {"1"}},
			Query: url.Values{"delete": {""}}, RemoteAddr: "10.9.9.9:1", Bucket: "b", Identity: anon(), BucketRec: rec,
			PolicyBudget: policy.NewBudget(), Body: strings.NewReader("x"), ContentLength: 1, Env: env,
		}
		pool, ns, _ := store.Head(rec, entries[0].Key)
		removals := store.Site.Record(cephtap.Writes, cephtap.In(store.Site.Place(pool, ns)))
		var (
			mu               sync.Mutex
			deleted, refused int
		)
		o := &op.DeleteObjects{
			Parse:  func([]byte) ([]op.DeleteObjectsEntry, error) { return entries, nil },
			Status: func(err error) { Fail(err.Error()) },
			Begin:  func() error { return nil },
			Result: func(res op.DeleteResult) {
				mu.Lock()
				defer mu.Unlock()
				if res.Err == nil {
					deleted++
					return
				}
				refused++
				Expect(res.Err).To(MatchError(op.ErrAccessDenied))
			},
		}
		Expect(op.Run(ctx, o, r)).To(Succeed())
		Expect(deleted + refused).To(Equal(len(entries)))
		// One check comes before the keys', and those that run at once share out
		// what is left between them.
		Expect(deleted).To(BeNumerically("<=", 5))
		Expect(removals.Ops()).To(HaveLen(deleted))
		Expect(store.Site.Objects(pool, ns)).To(HaveLen(refused))
	})
})
