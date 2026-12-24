package admin_test

import (
	"context"
	"fmt"
	"net/http"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jhoblitt/rgw-go/internal/admin"
	"github.com/jhoblitt/rgw-go/internal/meta"
	"github.com/jhoblitt/rgw-go/internal/op"
	"github.com/jhoblitt/rgw-go/internal/op/opfakes"
)

var _ = Describe("admin usage routes", func() {
	var fx *fixture
	BeforeEach(func() {
		fx = newStorelessFixture(admin.Config{})
		info := meta.NewUserInfo()
		info.UserID = meta.UserID{ID: "usager"}
		Expect(info.Caps.AddString("usage=*")).To(Succeed())
		users := new(opfakes.FakeUserStore)
		users.GetUserReturns(&op.UserRecord{Info: info}, nil)
		fx.users, fx.env.Buckets, fx.env.Zone = users, new(opfakes.FakeBucketStore), new(opfakes.FakeZoneInfo)
	})
	get := func(path string) string {
		GinkgoHelper()
		res := fx.get(path, "usager")
		b := body(res)
		Expect(res.StatusCode).To(Equal(http.StatusOK), b)
		return b
	}

	It("opens a section for records of no user once another user's came first", func() {
		pages := new(opfakes.FakeUsageReader)
		pages.ReadUsageReturnsOnCall(0, []op.UsageRecord{{User: "alice", Owner: "alice", Bucket: "plain"}}, true, nil)
		pages.ReadUsageReturnsOnCall(1, []op.UsageRecord{{Bucket: "nobody"}}, false, nil)
		fx.env.UsageReader = pages
		b := get("/admin/usage?show-summary=false")
		Expect(b).To(ContainSubstring(`]},{"user":"","buckets":[{"bucket":"nobody"`))
	})

	Describe("rendering the entries page by page", func() {
		var e uint64
		// record is one bucket record of the document, every field but the
		// bucket and the owner at its zero.
		record := func(bucket, owner string) string {
			return fmt.Sprintf(`{"bucket":%q,"time":"2026-09-25T01:00:00.000000Z","epoch":%d,"owner":%q,`+
				`"categories":[],"s3select":{"bytes_processed":0,"bytes_returned":0}}`, bucket, e, owner)
		}
		// reusedPages is a store that hands out one page at a time and
		// overwrites the last page's records on its next read, so a record
		// rendered after the page it came from shows up scribbled over.
		reusedPages := func(recs ...op.UsageRecord) *opfakes.FakeUsageReader {
			fake := new(opfakes.FakeUsageReader)
			var last []op.UsageRecord
			i := 0
			fake.ReadUsageCalls(func(context.Context, string, string, uint64, uint64, uint32, *op.UsageIter) ([]op.UsageRecord, bool, error) {
				for j := range last {
					last[j] = op.UsageRecord{User: "scribbled", Owner: "scribbled", Bucket: "scribbled"}
				}
				last = []op.UsageRecord{recs[i]}
				i++
				return last, i < len(recs), nil
			})
			return fake
		}
		BeforeEach(func() { e = uint64(time.Date(2026, 9, 25, 1, 0, 0, 0, time.UTC).Unix()) })

		It("writes each page as it is read, in the document radosgw writes", func() {
			fx.env.UsageReader = reusedPages(
				op.UsageRecord{User: "alice", Owner: "alice", Bucket: "a1", Epoch: e},
				op.UsageRecord{User: "alice", Owner: "alice", Bucket: "a2", Epoch: e},
				op.UsageRecord{User: "bob", Owner: "bob", Bucket: "b1", Epoch: e},
			)
			Expect(get("/admin/usage?show-summary=false")).To(Equal(
				`{"entries":[{"user":"alice","buckets":[`+record("a1", "alice")+`,`+record("a2", "alice")+`]},`+
					`{"user":"bob","buckets":[`+record("b1", "bob")+`]}]}`),
				"a user's run crosses a page, and the next user opens a section of its own")
		})

		It("ends the response where it stands when a page after the first fails", func() {
			pages := new(opfakes.FakeUsageReader)
			pages.ReadUsageReturnsOnCall(0, []op.UsageRecord{{User: "alice", Owner: "alice", Bucket: "a1", Epoch: e}}, true, nil)
			pages.ReadUsageReturnsOnCall(1, nil, false, op.ErrInternalError)
			fx.env.UsageReader = pages
			res := fx.get("/admin/usage?show-summary=false", "usager")
			Expect(res.StatusCode).To(Equal(http.StatusOK), "the status is fixed once a page has gone out")
			Expect(body(res)).To(Equal(`{"entries":[{"user":"alice","buckets":[`+record("a1", "alice")),
				"the document ends unclosed, as radosgw's does")
		})

		It("answers the error document when the first page fails", func() {
			first := new(opfakes.FakeUsageReader)
			first.ReadUsageReturns(nil, false, op.ErrInternalError)
			fx.env.UsageReader = first
			res := fx.get("/admin/usage", "usager")
			Expect(res.StatusCode).To(Equal(500))
			Expect(errCode(res)).To(Equal("InternalError"))
		})
	})
})
