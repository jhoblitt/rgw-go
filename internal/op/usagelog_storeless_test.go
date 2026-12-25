package op_test

import (
	"net/http"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jhoblitt/rgw-go/internal/meta"
	"github.com/jhoblitt/rgw-go/internal/op"
	"github.com/jhoblitt/rgw-go/internal/testutil/storeless"
)

var _ = Describe("LogUsage", func() {
	var (
		t0    time.Time
		alice meta.Owner
		plain *op.BucketRecord
		bob   op.Identity
	)
	identity := func(id string) op.Identity {
		u := meta.NewUserInfo()
		u.UserID = meta.UserID{ID: id}
		return op.Identity{User: &u, Owner: meta.UserOwner(u.UserID), OpMask: op.OpTypeAll}
	}
	// request is a finished request whose Init loaded rec and whose response
	// went out with status. It began a minute before t0: log_usage stamps the
	// entry when the request is done, not when it began.
	request := func(id op.Identity, bucket string, rec *op.BucketRecord, status int) *op.Request {
		env := &op.Env{Now: func() time.Time { return t0 }}
		return &op.Request{
			Time:      t0.Add(-time.Minute),
			Bucket:    bucket,
			Identity:  id,
			BucketRec: rec,
			Status:    status,
			Env:       env,
		}
	}
	BeforeEach(func(ctx SpecContext) {
		t0 = time.Date(2026, 9, 29, 12, 34, 56, 0, time.UTC)
		alice = meta.UserOwner(meta.UserID{ID: "alice"})
		bob = identity("bob")
		plain = &op.BucketRecord{Info: meta.BucketInfo{Bucket: meta.BucketID{Name: "plain"}, Owner: alice}}
	})

	It("does nothing without an Env", storeless.Spec, func(ctx SpecContext) {
		r := request(bob, "plain", plain, http.StatusOK)
		r.Env = nil
		Expect(func() { op.LogUsage(ctx, r, "get_obj") }).NotTo(Panic())
	})
	It("does nothing without a usage logger", storeless.Spec, func(ctx SpecContext) {
		r := request(bob, "plain", plain, http.StatusOK)
		r.Env.Usage = nil
		Expect(func() { op.LogUsage(ctx, r, "get_obj") }).NotTo(Panic())
	})
})
