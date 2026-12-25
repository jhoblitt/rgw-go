package authz_test

import (
	"context"
	"log/slog"
	"net/http"
	"net/url"
	"strings"
	"sync"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/onsi/gomega/gbytes"

	"github.com/jhoblitt/rgw-go/internal/acl"
	"github.com/jhoblitt/rgw-go/internal/authz"
	"github.com/jhoblitt/rgw-go/internal/denc"
	"github.com/jhoblitt/rgw-go/internal/meta"
	"github.com/jhoblitt/rgw-go/internal/op"
	"github.com/jhoblitt/rgw-go/internal/op/opfakes"
	"github.com/jhoblitt/rgw-go/internal/policy"
)

// slowPolicy is a policy of one statement whose condition holds for slowAgent,
// after taking about share/16 of a request's budget for an Allow, and twice that
// for a Deny.
func slowPolicy(effect, principal string, share int) string {
	never := strings.Repeat(`"*a?N*", `, 270*share)
	return doc(stmt(effect, principal, "s3:*", "*", `{"StringLike": {"aws:UserAgent": [`+never+`"a*"]}}`))
}

var slowAgent = strings.Repeat("a", 16000)

// The evaluator judges every policy of a request within one policy.Budget
// (docs/differences.md, "A request whose policies cost too much to match is
// refused").
var _ = Describe("a request's policy budget", func() {
	const everyone = `"*"`
	var (
		eval *authz.Evaluator
		logs *gbytes.Buffer
	)
	BeforeEach(func() {
		eval = authz.New(evalConfig(denc.Tentacle))
		logs = gbytes.NewBuffer()
		old := slog.Default()
		slog.SetDefault(slog.New(slog.NewTextHandler(logs, nil)))
		DeferCleanup(func() { slog.SetDefault(old) })
	})

	// request is id's GET of key k of alice's public-read bucket b, whose policy
	// is text.
	request := func(id op.Identity, text string) *op.Request {
		owner := userOwner("", "alice")
		rec := &op.BucketRecord{Attrs: map[string][]byte{meta.AttrACL: aclAttr(publicRead(owner))}}
		rec.Info.Bucket.Name, rec.Info.Owner = "b", owner
		if text != "" {
			rec.Attrs[attrIAMPolicy] = []byte(text)
		}
		key := meta.ObjKey{Name: "k"}
		return &op.Request{
			ID: "tx1", Method: http.MethodGet, Header: http.Header{"User-Agent": {slowAgent}}, Query: url.Values{}, RemoteAddr: "10.9.9.9:1",
			Bucket: "b", Object: key, Identity: id, BucketRec: rec,
			ObjState: &op.ObjectState{Bucket: rec, Key: key, Exists: true, Attrs: map[string][]byte{meta.AttrACL: aclAttr(publicRead(owner))}},
		}
	}
	get := func(ctx context.Context, r *op.Request) error {
		return eval.VerifyObject(ctx, r, policy.S3GetObject, acl.PermRead)
	}

	It("refuses what the policy and the ACL allow once it is spent, and goes on answering an ordinary policy", func(ctx SpecContext) {
		r := request(anon(), slowPolicy("Allow", everyone, 10))
		r.PolicyBudget = policy.NewBudget()
		Expect(get(ctx, r)).To(Succeed(), "within the budget")
		Expect(get(ctx, r)).To(MatchError(op.ErrAccessDenied), "past it")

		for name, verify := range map[string]func() error{
			"a bucket": func() error { return eval.VerifyBucket(ctx, r, policy.S3ListBucket, acl.PermRead) },
			"a bucket, for its owner or a policy": func() error {
				return eval.VerifyBucketOwnerOrPolicy(ctx, r, policy.S3BypassGovernanceRetention, acl.PermWrite)
			},
			"a key of an explicit bucket": func() error {
				return eval.VerifyBucketIn(ctx, r, policy.S3DeleteObject, acl.PermWrite, r.BucketRec, r.Object)
			},
			"an object of an explicit bucket": func() error {
				return eval.VerifyObjectIn(ctx, r, policy.S3GetObject, acl.PermRead, r.BucketRec, r.ObjState)
			},
			"a delete marker": func() error {
				return eval.VerifyMarkerIn(ctx, r, policy.S3DeleteObject, acl.PermWrite, r.BucketRec, r.Object)
			},
			"a missing object, which may be listed": func() error {
				missing := *r
				missing.ObjState = nil
				return get(ctx, &missing)
			},
			"no bucket, by the user's own policy": func() error {
				own := *r
				own.Identity = withUserPolicy(bob(), slowPolicy("Allow", "", 10))
				return eval.VerifyUser(ctx, &own, policy.S3ListAllMyBuckets)
			},
			"an object, by the user's own policy": func() error {
				own := request(withUserPolicy(bob(), slowPolicy("Allow", "", 10)), "")
				own.PolicyBudget = r.PolicyBudget
				return get(ctx, own)
			},
		} {
			Expect(verify()).To(MatchError(op.ErrAccessDenied), name)
		}

		other := request(anon(), doc(stmt("Allow", everyone, "s3:*", "*", `{"StringLike": {"aws:UserAgent": "a*"}}`)))
		other.PolicyBudget = r.PolicyBudget
		Expect(get(ctx, other)).To(Succeed(), "an ordinary policy")
	})

	It("bounds a check of a request that brings none", func(ctx SpecContext) {
		Expect(get(ctx, request(anon(), slowPolicy("Allow", everyone, 20)))).To(MatchError(op.ErrAccessDenied))
	})

	It("is said once in the log to be why", func(ctx SpecContext) {
		r := request(anon(), slowPolicy("Allow", everyone, 20))
		r.PolicyBudget = policy.NewBudget()
		for range 3 {
			Expect(get(ctx, r)).To(MatchError(op.ErrAccessDenied))
		}
		Expect(strings.Count(string(logs.Contents()), "\n")).To(Equal(1), "%s", logs.Contents())
		Expect(logs).To(gbytes.Say(`level=WARN msg="denying a request whose policies cost too much to match" request_id=tx1 ` +
			`op=s3:GetObject bucket=b rule="bucket policy deny"`))
	})

	It("does not log a policy's own Deny", func(ctx SpecContext) {
		r := request(anon(), slowPolicy("Deny", everyone, 2))
		r.PolicyBudget = policy.NewBudget()
		Expect(get(ctx, r)).To(MatchError(op.ErrAccessDenied))
		Expect(logs.Contents()).To(BeEmpty())
	})

	It("is one for all the keys of a DeleteObjects", func(ctx SpecContext) {
		r := request(anon(), slowPolicy("Allow", everyone, 3))
		r.Method, r.Query, r.Object, r.ObjState = http.MethodPost, url.Values{"delete": {""}}, meta.ObjKey{}, nil
		r.Header.Set("Content-Length", "1")
		r.Body, r.ContentLength = strings.NewReader("x"), 1
		buckets, objects := &opfakes.FakeBucketStore{}, &opfakes.FakeObjectStore{}
		buckets.GetBucketReturns(r.BucketRec, nil)
		objects.DeleteObjectReturns(&op.DeleteObjectResult{}, nil)
		r.Env = &op.Env{Zone: &opfakes.FakeZoneInfo{}, Buckets: buckets, Objects: objects, Authz: eval}
		var (
			mu               sync.Mutex
			deleted, refused int
		)
		entries := make([]op.DeleteObjectsEntry, 20)
		for i := range entries {
			entries[i].Key.Name = strings.Repeat("k", i+1)
		}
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
		Expect(objects.DeleteObjectCallCount()).To(Equal(deleted))
	})
})
