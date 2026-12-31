//go:build integration

package admin_test

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"net/http"
	"strconv"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jhoblitt/rgw-go/internal/admin"
	rgwcls "github.com/jhoblitt/rgw-go/internal/cls/rgw"
	"github.com/jhoblitt/rgw-go/internal/denc"
	"github.com/jhoblitt/rgw-go/internal/meta"
	"github.com/jhoblitt/rgw-go/internal/op"
	"github.com/jhoblitt/rgw-go/internal/radosclient"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephtap"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephtest"
)

// goCephUsage is go-ceph's rgw/admin Usage document (rgw/admin/usage.go at
// the pinned fork commit), the shape Rook decodes.
type goCephUsage struct {
	Entries []struct {
		User    string `json:"user"`
		Buckets []struct {
			Bucket     string `json:"bucket"`
			Time       string `json:"time"`
			Epoch      uint64 `json:"epoch"`
			Owner      string `json:"owner"`
			Categories []struct {
				Category      string `json:"category"`
				BytesSent     uint64 `json:"bytes_sent"`
				BytesReceived uint64 `json:"bytes_received"`
				Ops           uint64 `json:"ops"`
				SuccessfulOps uint64 `json:"successful_ops"`
			} `json:"categories"`
		} `json:"buckets"`
	} `json:"entries"`
	Summary []struct {
		User  string `json:"user"`
		Total struct {
			BytesReceived uint64 `json:"bytes_received"`
			Ops           uint64 `json:"ops"`
		} `json:"total"`
	} `json:"summary"`
}

var _ = Describe("admin usage routes", cephtest.CheckCluster, func() {
	const acct = "RGW00000000000000001"
	var (
		fx *siteFixture
		// asked is what the requests asked of the usage log.
		asked *cephtap.Log
	)
	at := func(day, h int) uint64 { return uint64(time.Date(2026, 9, day, h, 0, 0, 0, time.UTC).Unix()) }
	put := func(user, bucket string, epoch uint64, cat string, ops uint64) {
		fx.store.AddUsage(op.UsageRecord{
			Owner: user, Bucket: bucket, Epoch: epoch,
			Categories: map[string]op.UsageData{cat: {BytesReceived: 10 * ops, Ops: ops, SuccessfulOps: ops}},
		})
	}
	addUser := func(id, caps string) {
		GinkgoHelper()
		info := meta.NewUserInfo()
		info.UserID = meta.UserID{ID: id}
		if caps != "" {
			Expect(info.Caps.AddString(caps)).To(Succeed())
		}
		fx.store.AddUser(info)
	}
	BeforeEach(func(ctx SpecContext) {
		fx = newSiteFixture(ctx, admin.Config{})
		fx.env.UsageReader = fx.store
		pool, ns, _ := fx.store.UsageShard("")
		asked = fx.store.Site.Record(cephtap.In(fx.store.Site.Place(pool, ns)))
		addUser("reader", "usage=read")
		addUser("writer", "usage=write")
		addUser("usager", "usage=*")
		addUser("other", "users=*;buckets=*;metadata=*;zone=read;info=read")
		for _, b := range []struct {
			name  string
			owner meta.Owner
		}{
			{"plain", meta.UserOwner(meta.UserID{ID: "alice"})},
			{"acctb", meta.AccountOwner(acct)},
		} {
			fx.store.AddOwner(b.owner)
			_, err := fx.store.CreateBucket(context.Background(), op.CreateBucketParams{
				Name: b.name, Owner: b.owner, Placement: meta.PlacementRule{Name: "default-placement"},
			})
			Expect(err).NotTo(HaveOccurred())
		}
	})
	get := func(path string) string {
		GinkgoHelper()
		res := fx.get(path, "usager")
		b := body(res)
		Expect(res.StatusCode).To(Equal(http.StatusOK), b)
		return b
	}
	// shardNumber is the place of a usage object in a listing of every user's.
	shardNumber := func(oid string) int {
		GinkgoHelper()
		n, err := strconv.Atoi(strings.TrimPrefix(oid, "usage."))
		Expect(err).NotTo(HaveOccurred())
		return n
	}
	left := func() []string {
		GinkgoHelper()
		recs, _, err := fx.store.ReadUsage(context.Background(), "", "", 0, math.MaxUint64, 1000, &op.UsageIter{})
		Expect(err).NotTo(HaveOccurred())
		var out []string
		for _, r := range recs {
			out = append(out, r.User+"/"+r.Bucket)
		}
		return out
	}
	cat := func(name string, ops uint64) string {
		return fmt.Sprintf(`{"category":%q,"bytes_sent":0,"bytes_received":%d,"ops":%d,"successful_ops":%d}`, name, 10*ops, ops, ops)
	}

	It("shows the entries and summary as RGWUsage::show writes them, which go-ceph decodes", func() {
		e := at(25, 1)
		put("alice", "plain", e, "put_obj", 1)
		res := fx.get("/admin/usage?show-summary=true", "usager")
		b := body(res)
		Expect(res.StatusCode).To(Equal(http.StatusOK), b)
		Expect(res.Header.Get("Content-Type")).To(Equal("application/json"))
		Expect(b).To(Equal(fmt.Sprintf(`{"entries":[{"user":"alice","buckets":[{"bucket":"plain","time":"2026-09-25T01:00:00.000000Z",`+
			`"epoch":%d,"owner":"alice","categories":[%s],"s3select":{"bytes_processed":0,"bytes_returned":0}}]}],`+
			`"summary":[{"user":"alice","categories":[%s],"total":{"bytes_sent":0,"bytes_received":10,"ops":1,"successful_ops":1,`+
			`"bytes_processed":0,"bytes_returned":0}}]}`, e, cat("put_obj", 1), cat("put_obj", 1))))
		var doc goCephUsage
		Expect(json.Unmarshal([]byte(b), &doc)).To(Succeed())
		Expect(doc.Entries[0].Buckets[0].Epoch).To(Equal(e))
		Expect(doc.Summary[0].Total.Ops).To(Equal(uint64(1)))
	})

	It("names a payer that is not the owner, and lists the categories in name order", func() {
		fx.store.AddUsage(op.UsageRecord{
			Owner: "alice", Payer: "carol", Bucket: "plain", Epoch: at(25, 1),
			Categories: map[string]op.UsageData{"put_obj": {Ops: 1}, "get_obj": {Ops: 2}},
		})
		b := get("/admin/usage?show-summary=false")
		Expect(b).To(ContainSubstring(`"user":"carol"`))
		Expect(b).To(ContainSubstring(`"owner":"alice","payer":"carol","categories":[{"category":"get_obj"`))
	})

	It("writes the records of no user at the listing's start outside any user section", func() {
		put("", "nobody", at(25, 1), "put_obj", 1)
		put("alice", "plain", at(25, 1), "put_obj", 1)
		b := get("/admin/usage?show-summary=false")
		Expect(b).To(HavePrefix(`{"entries":[{"bucket":"nobody","time":`))
		Expect(b).To(ContainSubstring(`"s3select":{"bytes_processed":0,"bytes_returned":0}},{"user":"alice","buckets":[{"bucket":"plain"`))
	})

	// page is as many entries as one read of the usage log returns. It merges
	// those of one user and bucket into one record.
	const page = 1000
	// fill stores a page of user's, spread over buckets, and then one entry in
	// the bucket next, all from the first hour of the 25th on.
	fill := func(user string, buckets []string, next string) {
		GinkgoHelper()
		entry := func(i int, bucket string) rgwcls.UsageLogEntry {
			return rgwcls.UsageLogEntry{Owner: user, Bucket: bucket, Epoch: at(25, 1) + uint64(i)} //nolint:gosec // an index
		}
		var info rgwcls.UsageLogInfo
		for i := range page {
			info.Entries = append(info.Entries, entry(i, buckets[i*len(buckets)/page]))
		}
		if next != "" {
			info.Entries = append(info.Entries, entry(page, next))
		}
		pool, ns, oid := fx.store.UsageShard(user)
		fx.store.Site.Apply(pool, ns, oid, func(w *radosclient.WriteOp, r denc.Release) { rgwcls.UsageLogAdd(w, info, r) })
	}

	It("opens a section for records of no user once another user's came first", func() {
		// Those of no user are in the first shard, which a user has to share to
		// come before them.
		_, _, first := fx.store.UsageShard("")
		_, _, shared := fx.store.UsageShard("adam")
		Expect(shared).To(Equal(first))
		fill("adam", []string{"plain"}, "")
		put("", "nobody", at(25, 2), "put_obj", 1)
		b := get("/admin/usage?show-summary=false")
		Expect(b).To(HavePrefix(`{"entries":[{"user":"adam","buckets":[{"bucket":"plain"`))
		Expect(b).To(ContainSubstring(`]},{"user":"","buckets":[{"bucket":"nobody"`))
	})

	Describe("rendering the entries page by page", func() {
		// record is one bucket record of the document, whose first entry is
		// i seconds into the first hour of the 25th, without a category.
		record := func(bucket, owner string, i int) string {
			t := time.Date(2026, 9, 25, 1, 0, i, 0, time.UTC)
			return fmt.Sprintf(`{"bucket":%q,"time":%q,"epoch":%d,"owner":%q,`+
				`"categories":[],"s3select":{"bytes_processed":0,"bytes_returned":0}}`,
				bucket, t.Format("2006-01-02T15:04:05.000000Z"), t.Unix(), owner)
		}
		// buckets names those of alice's first page, enough of them to outgrow
		// what net/http holds back of a response, and firstPage writes their
		// records.
		buckets := func() []string {
			names := make([]string, 100)
			for i := range names {
				names[i] = fmt.Sprintf("a%02d", i)
			}
			return names
		}
		firstPage := func() string {
			names := buckets()
			records := make([]string, len(names))
			for i, b := range names {
				records[i] = record(b, "alice", i*page/len(names))
			}
			return strings.Join(records, ",")
		}

		It("writes each page as it is read, in the document radosgw writes", func(ctx SpecContext) {
			fill("alice", buckets(), "b")
			_, _, alices := fx.store.UsageShard("alice")
			_, _, bobs := fx.store.UsageShard("bob")
			Expect(shardNumber(alices)).To(BeNumerically("<", shardNumber(bobs)), "the shards are read in order")
			fx.store.AddUsage(op.UsageRecord{Owner: "bob", Bucket: "b1", Epoch: at(25, 1)})
			written := make(chan struct{})
			fx.store.Site.On(cephtap.Reads, fx.store.Site.At(fx.store.UsageShard("alice"))).Skip(1).
				Before(func(ctx context.Context, _ cephtap.Op) {
					Eventually(ctx, written).WithTimeout(10*time.Second).Should(BeClosed(), "the first page goes out before the second is read")
				}).Send()
			req, err := http.NewRequestWithContext(ctx, http.MethodGet, fx.server.URL+"/admin/usage?show-summary=false", nil)
			Expect(err).NotTo(HaveOccurred())
			req.Header.Set("X-Test-User", "usager")
			res, err := http.DefaultClient.Do(req)
			Expect(err).NotTo(HaveOccurred())
			Expect(res.StatusCode).To(Equal(http.StatusOK))
			start := make([]byte, 2048)
			_, err = io.ReadFull(res.Body, start)
			Expect(err).NotTo(HaveOccurred())
			close(written)
			Expect(string(start)+body(res)).To(Equal(
				`{"entries":[{"user":"alice","buckets":[`+firstPage()+`,`+record("b", "alice", page)+`]},`+
					`{"user":"bob","buckets":[`+record("b1", "bob", 0)+`]}]}`),
				"a user's run crosses a page, and the next user opens a section of its own")
		})

		It("ends the response where it stands when a page after the first fails", func() {
			fill("alice", buckets(), "b")
			fx.store.Site.On(cephtap.Reads, fx.store.Site.At(fx.store.UsageShard("alice"))).Skip(1).Refuse(cephtap.EIO)
			res := fx.get("/admin/usage?show-summary=false", "usager")
			Expect(res.StatusCode).To(Equal(http.StatusOK), "the status is fixed once a page has gone out")
			Expect(body(res)).To(Equal(`{"entries":[{"user":"alice","buckets":[`+firstPage()),
				"the document ends unclosed, as radosgw's does")
		})

		It("answers the error document when the first page fails", func() {
			fx.store.Site.On(cephtap.Reads, fx.store.Site.At(fx.store.UsageShard(""))).Refuse(cephtap.EIO)
			res := fx.get("/admin/usage", "usager")
			Expect(res.StatusCode).To(Equal(500))
			Expect(errCode(res)).To(Equal("UnknownError"))
		})

		It("names the length of a listing that fits the response buffer and frames a larger one chunked", func() {
			put("alice", "plain", at(25, 1), "put_obj", 1)
			res := fx.get("/admin/usage?show-summary=false", "usager")
			b := body(res)
			Expect(res.ContentLength).To(Equal(int64(len(b))), "net/http completes a short body with its length, as radosgw's frontend does")
			Expect(res.TransferEncoding).To(BeEmpty())

			for i := range 30 {
				put("alice", fmt.Sprintf("plain%02d", i), at(25, 1), "put_obj", 1)
			}
			res = fx.get("/admin/usage?show-summary=false", "usager")
			b = body(res)
			Expect(len(b)).To(BeNumerically(">", 2048))
			// The framing is all this pins: net/http chunks any body that
			// outgrows its response buffer, whether the route wrote it page
			// by page or whole. That the pages go out as they are read is
			// pinned by "ends the response where it stands when a page after
			// the first fails", which needs a page already written.
			Expect(res.TransferEncoding).To(Equal([]string{"chunked"}), "a listing larger than the buffer names no length")
			Expect(b).To(ContainSubstring(`{"bucket":"plain29",`))
			Expect(b).To(HaveSuffix(`"categories":[` + cat("put_obj", 1) + `],"s3select":{"bytes_processed":0,"bytes_returned":0}}]}]}`))
		})
	})

	It("filters by uid and by start and end dates", func() {
		put("alice", "plain", at(25, 1), "put_obj", 1)
		put("alice", "plain", at(25, 17), "get_obj", 2)
		put("bob", "b", at(25, 17), "put_obj", 1)
		var doc goCephUsage
		Expect(json.Unmarshal([]byte(get("/admin/usage?uid=alice&start=2026-09-25+16:00:00&end=2026-09-26")), &doc)).To(Succeed())
		Expect(doc.Entries).To(HaveLen(1))
		Expect(doc.Entries[0].User).To(Equal("alice"))
		Expect(doc.Entries[0].Buckets).To(HaveLen(1))
		Expect(doc.Entries[0].Buckets[0].Epoch).To(Equal(at(25, 17)))
		Expect(doc.Entries[0].Buckets[0].Categories[0].Category).To(Equal("get_obj"))
	})

	It("reads a date it cannot parse as the default, as radosgw drops get_epoch's return", func() {
		put("alice", "plain", at(25, 1), "put_obj", 1)
		var doc goCephUsage
		Expect(json.Unmarshal([]byte(get("/admin/usage?start=yesterday&end=never")), &doc)).To(Succeed())
		Expect(doc.Entries).To(HaveLen(1))
	})

	It("reads a boolean it cannot parse as its default, as get_bool does", func() {
		put("alice", "plain", at(25, 1), "put_obj", 1)
		Expect(get("/admin/usage?show-entries=flase&show-summary=0")).To(HavePrefix(`{"entries":[{"user":"alice"`))
		Expect(get("/admin/usage?show-entries=false&show-summary=")).To(HavePrefix(`{"summary":[`), "an empty value is true")
	})

	It("shows an empty usage section when neither part is asked for", func() {
		Expect(get("/admin/usage")).To(Equal(`{"entries":[],"summary":[]}`), "an empty usage log")
		put("alice", "plain", at(25, 1), "put_obj", 1)
		Expect(get("/admin/usage?show-entries=false&show-summary=false")).To(Equal(`{}`))
		Expect(get("/admin/usage?show-entries=false&show-summary=false&format=xml")).To(Equal(`<?xml version="1.0" encoding="UTF-8"?><usage></usage>`))
	})

	It("renders XML as radosgw's XMLFormatter does", func() {
		put("alice", "plain", at(25, 1), "put_obj", 1)
		b := get("/admin/usage?show-summary=true&format=xml")
		Expect(b).To(HavePrefix(`<?xml version="1.0" encoding="UTF-8"?><usage><entries><user><user>alice</user><buckets><bucket><bucket>plain</bucket><time>`))
		Expect(b).To(ContainSubstring(`<owner>alice</owner><categories><entry><category>put_obj</category><bytes_sent>0</bytes_sent>` +
			`<bytes_received>10</bytes_received><ops>1</ops><successful_ops>1</successful_ops></entry></categories><s3select>` +
			`<bytes_processed>0</bytes_processed><bytes_returned>0</bytes_returned></s3select></bucket></buckets></user></entries>` +
			`<summary><user><user>alice</user>`))
		Expect(b).To(HaveSuffix(`<total><bytes_sent>0</bytes_sent><bytes_received>10</bytes_received><ops>1</ops>` +
			`<successful_ops>1</successful_ops><bytes_processed>0</bytes_processed><bytes_returned>0</bytes_returned></total>` +
			`</user></summary></usage>`))
	})

	It("filters the categories shown, s3select's counters among them", func() {
		put("alice", "plain", at(25, 1), "put_obj", 1)
		b := get("/admin/usage?categories=get_obj&format=xml")
		Expect(b).To(ContainSubstring(`<bucket><bucket>plain</bucket>`))
		Expect(b).To(ContainSubstring(`<owner>alice</owner><categories></categories><s3select></s3select></bucket>`))
		Expect(b).To(ContainSubstring(`<total><bytes_sent>0</bytes_sent><bytes_received>0</bytes_received><ops>0</ops>`))
		b = get("/admin/usage?categories=get_obj;put_obj%20s3select&show-summary=false")
		Expect(b).To(ContainSubstring(`"categories":[`+cat("put_obj", 1)+`],"s3select":{"bytes_processed":0`), "get_str_list's delimiters")
	})

	It("reads a bucket's usage under its owner", func() {
		put("alice", "plain", at(25, 1), "put_obj", 1)
		put("alice", "other", at(25, 1), "put_obj", 1)
		var doc goCephUsage
		Expect(json.Unmarshal([]byte(get("/admin/usage?bucket=plain&uid=alice")), &doc)).To(Succeed())
		Expect(doc.Entries).To(HaveLen(1))
		Expect(doc.Entries[0].Buckets).To(HaveLen(1))
		Expect(doc.Entries[0].Buckets[0].Bucket).To(Equal("plain"))
	})

	It("answers 404 NoSuchKey for a missing bucket and 500 UnknownError for an account's", func() {
		for _, method := range []string{http.MethodGet, http.MethodDelete} {
			res := fx.request(method, "/admin/usage?bucket=missing", "usager")
			Expect(res.StatusCode).To(Equal(404), method)
			Expect(body(res)).To(ContainSubstring(`"Code":"NoSuchKey"`))
			res = fx.request(method, "/admin/usage?bucket=acctb", "usager")
			Expect(res.StatusCode).To(Equal(500), method)
			Expect(body(res)).To(ContainSubstring(`"Code":"UnknownError"`))
		}
		Expect(asked.Ops()).To(BeEmpty())
	})

	Describe("DELETE", func() {
		BeforeEach(func() {
			put("alice", "plain", at(25, 1), "put_obj", 1)
			put("bob", "b", at(25, 17), "put_obj", 1)
		})

		It("refuses to trim everything without remove-all", func() {
			res := fx.request(http.MethodDelete, "/admin/usage", "writer")
			Expect(res.StatusCode).To(Equal(400))
			Expect(body(res)).To(ContainSubstring(`"Code":"InvalidArgument"`))
			Expect(fx.request(http.MethodDelete, "/admin/usage?remove-all=maybe", "writer").StatusCode).To(Equal(400))
			Expect(left()).To(Equal([]string{"alice/plain", "bob/b"}))
		})

		It("trims everything with remove-all, and a following GET shows no entries", func() {
			res := fx.request(http.MethodDelete, "/admin/usage?remove-all=true", "writer")
			Expect(res.StatusCode).To(Equal(200))
			Expect(body(res)).To(BeEmpty())
			Expect(get("/admin/usage")).To(Equal(`{"entries":[],"summary":[]}`))
		})

		It("trims only the uid's usage", func() {
			Expect(fx.request(http.MethodDelete, "/admin/usage?uid=alice", "writer").StatusCode).To(Equal(200))
			Expect(left()).To(Equal([]string{"bob/b"}))
		})

		It("trims a range of every user's usage with remove-all alone", func() {
			Expect(fx.request(http.MethodDelete, "/admin/usage?start=2026-09-25+16:00:00", "writer").StatusCode).To(Equal(400))
			Expect(left()).To(Equal([]string{"alice/plain", "bob/b"}))
			Expect(fx.request(http.MethodDelete, "/admin/usage?start=2026-09-25+16:00:00&remove-all=true", "writer").StatusCode).To(Equal(200))
			Expect(left()).To(Equal([]string{"alice/plain"}))
		})

		It("refuses a date it cannot parse with 400, trimming nothing", func() {
			for _, q := range []string{"uid=alice&start=yesterday", "uid=alice&end=never", "remove-all=true&start=2026-09-25T16:00:00%25q"} {
				res := fx.request(http.MethodDelete, "/admin/usage?"+q, "writer")
				Expect(res.StatusCode).To(Equal(400), q)
			}
			Expect(asked.Ops()).To(BeEmpty())
			Expect(left()).To(Equal([]string{"alice/plain", "bob/b"}))
		})
	})

	DescribeTable("refuses a caller without radosgw's cap with 403, reading and trimming nothing",
		func(method, query, user string) {
			put("alice", "plain", at(25, 1), "put_obj", 1)
			res := fx.request(method, "/admin/usage"+query, user)
			Expect(res.StatusCode).To(Equal(403), body(res))
			Expect(asked.Ops()).To(BeEmpty())
			Expect(left()).To(Equal([]string{"alice/plain"}))
		},
		Entry("an anonymous show", http.MethodGet, "", ""),
		Entry("a show without caps", http.MethodGet, "", "nocaps"),
		Entry("a show with usage=write alone", http.MethodGet, "", "writer"),
		Entry("a show with other cap types", http.MethodGet, "", "other"),
		Entry("an anonymous trim", http.MethodDelete, "?remove-all=true", ""),
		Entry("a trim without caps", http.MethodDelete, "?remove-all=true", "nocaps"),
		Entry("a trim with usage=read alone", http.MethodDelete, "?remove-all=true", "reader"),
		Entry("a trim with other cap types", http.MethodDelete, "?remove-all=true", "other"),
		Entry("a trim naming a uid with usage=read alone", http.MethodDelete, "?uid=alice", "admin"),
	)

	DescribeTable("admits a caller with radosgw's cap",
		func(method, query, user string) {
			put("alice", "plain", at(25, 1), "put_obj", 1)
			Expect(fx.request(method, "/admin/usage"+query, user).StatusCode).To(Equal(200))
			Expect(asked.Ops()).NotTo(BeEmpty())
		},
		Entry("a show with usage=read", http.MethodGet, "", "reader"),
		Entry("a trim with usage=write", http.MethodDelete, "?remove-all=true", "writer"),
	)
})
