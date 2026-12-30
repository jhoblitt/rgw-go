//go:build integration

package s3_test

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jhoblitt/rgw-go/internal/meta"
	"github.com/jhoblitt/rgw-go/internal/op"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephtest"
)

// quotaWrite is a request that adds a client's bytes to alice's bucket plain.
type quotaWrite struct {
	name string
	// lengthless is that it can be sent without a Content-Length.
	lengthless bool
	// send is the request with body, or its copy's source of the same bytes.
	send func(w *ownWorld, who op.Identity, id string, body io.Reader) ownAnswer
}

// quotaSource is alice's object, of the body's bytes, that the copies read.
const quotaSource = "/alices/src"

func quotaWrites() []quotaWrite {
	sent := func(w *ownWorld, who op.Identity, method, target string, body io.Reader, hdr ...string) ownAnswer {
		return ownAnswerOf(serveReq(w.h(who, nil, nil), method, target, body, hdr...))
	}
	return []quotaWrite{
		{"PutObject", true, func(w *ownWorld, who op.Identity, _ string, body io.Reader) ownAnswer {
			return sent(w, who, http.MethodPut, "/plain/new", body)
		}},
		{"a POST object", false, func(w *ownWorld, who op.Identity, _ string, body io.Reader) ownAnswer {
			file, err := io.ReadAll(body)
			Expect(err).NotTo(HaveOccurred())
			return w.do(who, http.MethodPost, "/plain", postFields("key", "new")+postFileHead("f")+string(file)+"\r\n--"+postBoundary+"--\r\n",
				"Content-Type", "multipart/form-data; boundary="+postBoundary)
		}},
		{"UploadPart", true, func(w *ownWorld, who op.Identity, id string, body io.Reader) ownAnswer {
			return sent(w, who, http.MethodPut, partTarget(1, id, ""), body)
		}},
		{"UploadPartCopy", false, func(w *ownWorld, who op.Identity, id string, _ io.Reader) ownAnswer {
			return w.do(who, http.MethodPut, partTarget(1, id, ""), "", "Content-Length", "0", "X-Amz-Copy-Source", quotaSource)
		}},
		{"CopyObject", false, func(w *ownWorld, who op.Identity, _ string, _ io.Reader) ownAnswer {
			return w.do(who, http.MethodPut, "/plain/new", "", "Content-Length", "0", "X-Amz-Copy-Source", quotaSource)
		}},
	}
}

const quotaSize = 5000

var (
	quotaBody = strings.Repeat("s", quotaSize)
	quotaFull = ownAnswer{http.StatusForbidden, "QuotaExceeded"}
)

// fullQuotas leave plain, whose one object is of a byte, no room for quotaBody.
var fullQuotas = map[string]func(ctx context.Context, w *ownWorld){
	"a full bucket quota": func(ctx context.Context, w *ownWorld) {
		w.setQuota(ctx, meta.Quota{Enabled: true, MaxSize: -1, MaxObjects: 1})
	},
	"a full quota of its owner's": func(ctx context.Context, w *ownWorld) {
		Expect(w.store.SyncOwnerStats(ctx, w.alice.Owner)).To(Succeed())
		info := *w.alice.User
		info.UserQuota = meta.Quota{Enabled: true, MaxSize: -1, MaxObjects: 1}
		w.store.AddUser(info)
	},
	"a bucket quota the body overruns": func(ctx context.Context, w *ownWorld) {
		w.setQuota(ctx, meta.Quota{Enabled: true, MaxSize: 4096 + quotaSize - 1, MaxObjects: -1})
	},
}

var _ = Describe("a system user's write to a bucket out of quota", cephtest.CheckCluster, func() {
	for quota, set := range fullQuotas {
		for _, write := range quotaWrites() {
			lengths := []bool{true}
			if write.lengthless {
				lengths = append(lengths, false)
			}
			for _, known := range lengths {
				It(fmt.Sprintf("is taken where every other user's is refused: %s, %s, length known: %t", write.name, quota, known), func(ctx SpecContext) {
					w := newOwnWorld(ctx)
					w.keeps(quotaSource, quotaBody)
					Expect(w.do(w.alice, http.MethodPut, "/plain/there", "x")).To(Equal(ownOK))
					id := w.begins()
					system, admin := w.privileged("sys"), w.privileged("adm")
					set(ctx, w)
					data := func() io.Reader {
						if known {
							return strings.NewReader(quotaBody)
						}
						return struct{ io.Reader }{strings.NewReader(quotaBody)}
					}
					Expect(write.send(w, w.alice, id, data())).To(Equal(quotaFull), "alice, who owns the bucket")
					Expect(write.send(w, admin, id, data())).To(Equal(quotaFull), "an admin who is no system user")
					Expect(write.send(w, system, id, data()).Status).To(BeElementOf(http.StatusOK, http.StatusNoContent), "the system user")
					Expect(write.send(w, w.alice, id, data())).To(Equal(quotaFull), "alice again")
				})
			}
		}
	}

	It("is taken as a POST object whose bucket fills while it is sent, where another user's is refused", func(ctx SpecContext) {
		for who, want := range map[string]ownAnswer{"adm": quotaFull, "sys": ownGone} {
			w := newOwnWorld(ctx)
			w.setQuota(ctx, meta.Quota{Enabled: true, MaxSize: -1, MaxObjects: 1})
			sent := postFields("key", "new") + postFileHead("f") + partOf("p")
			end := "\r\n--" + postBoundary + "--\r\n"
			req := httptest.NewRequestWithContext(ctx, http.MethodPost, "/plain", io.MultiReader(strings.NewReader(sent), pause(func() {
				Expect(w.do(w.alice, http.MethodPut, "/plain/there", "x")).To(Equal(ownOK), "the bucket's one object")
			}), strings.NewReader(end)))
			req.ContentLength = int64(len(sent) + len(end))
			req.Header.Set("Content-Type", "multipart/form-data; boundary="+postBoundary)
			rec := httptest.NewRecorder()
			w.h(w.privileged(who), nil, nil).ServeHTTP(rec, req)
			Expect(ownAnswerOf(rec)).To(Equal(want), who)
		}
	})

	It("counts towards the quota of the writes after it", func(ctx SpecContext) {
		for _, write := range quotaWrites() {
			w := newOwnWorld(ctx)
			w.keeps(quotaSource, quotaBody)
			id := w.begins()
			w.setQuota(ctx, meta.Quota{Enabled: true, MaxSize: 8192, MaxObjects: -1})
			system := w.privileged("sys")
			Expect(w.do(w.alice, http.MethodPut, "/plain/there", "x")).To(Equal(ownOK), "there is room before %s", write.name)
			Expect(write.send(w, system, id, strings.NewReader(quotaBody)).Status).To(BeElementOf(http.StatusOK, http.StatusNoContent), write.name)
			Expect(w.do(w.alice, http.MethodPut, "/plain/more", "x")).To(Equal(quotaFull), "after the system user's %s", write.name)
		}
	})
})

// pause is what happens at its place in an io.MultiReader.
type pause func()

func (p pause) Read([]byte) (int, error) {
	p()
	return 0, io.EOF
}

// setQuota gives plain quota q.
func (w *ownWorld) setQuota(ctx context.Context, q meta.Quota) {
	GinkgoHelper()
	rec := w.bucket(ctx, "plain")
	rec.Info.Quota = q
	Expect(w.store.PutBucketInfo(ctx, rec)).To(Succeed())
}

// privileged is a user of its own the authenticator would take for a system
// user, when id is "sys", and otherwise for an admin alone.
func (w *ownWorld) privileged(id string) op.Identity {
	GinkgoHelper()
	who := ownUser(w.store, id)
	who.Admin, who.System = true, id == "sys"
	return who
}
