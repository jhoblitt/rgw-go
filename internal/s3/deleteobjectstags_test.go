package s3_test

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"sync/atomic"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jhoblitt/rgw-go/internal/denc"
	"github.com/jhoblitt/rgw-go/internal/meta"
	"github.com/jhoblitt/rgw-go/internal/op"
	"github.com/jhoblitt/rgw-go/internal/s3"
	"github.com/jhoblitt/rgw-go/internal/tags"
)

// countedStats counts the heads read through StatObject.
type countedStats struct {
	op.ObjectStore
	n *atomic.Int64
}

func (c countedStats) StatObject(ctx context.Context, rec *op.BucketRecord, key meta.ObjKey) (*op.ObjectState, error) {
	c.n.Add(1)
	return c.ObjectStore.StatObject(ctx, rec, key)
}

// unreadable is a store none of whose heads can be read: each read calls
// onRead, when set, and fails with ctx's error once ctx is over.
type unreadable struct {
	op.ObjectStore
	onRead func()
}

func (u unreadable) StatObject(ctx context.Context, _ *op.BucketRecord, key meta.ObjKey) (*op.ObjectState, error) {
	if u.onRead != nil {
		u.onRead()
	}
	return nil, fmt.Errorf("reading the head of %s: %w", key.Name, cmp.Or[error](ctx.Err(), op.ErrServiceUnavailable))
}

// deletedVersions is a store of versions whose DeleteObject records the key
// it is handed, memstore serving no versioned delete.
type deletedVersions struct {
	versions
	mu      *sync.Mutex
	deleted *[]meta.ObjKey
}

func (d deletedVersions) DeleteObject(_ context.Context, _ *op.BucketRecord, key meta.ObjKey, _ op.DeleteParams) (*op.DeleteObjectResult, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	*d.deleted = append(*d.deleted, key)
	return &op.DeleteObjectResult{}, nil
}

// One policy gives one answer whichever op deletes
// (docs/differences.md, "DeleteObjects judges each key with the key's tags").
var _ = Describe("multi_object_delete under a policy naming an object's tag", func() {
	for _, rel := range []denc.Release{denc.Squid, denc.Tentacle} {
		Describe("on "+rel.String(), func() {
			var w *writeWorld
			BeforeEach(func(ctx SpecContext) { w = newWriteWorld(ctx, rel) })

			tagged := func(k, v string) map[string][]byte {
				GinkgoHelper()
				var set tags.Set
				Expect(set.Add(k, v, tags.MaxObjectTags)).To(Succeed())
				return map[string][]byte{tags.Attr: encodeTags(set)}
			}
			// put stores, in plain, the keys the specs delete: prot, tagged
			// protected=true, ok, tagged status=approved, and bare, untagged.
			put := func(ctx context.Context) {
				GinkgoHelper()
				w.put(ctx, "prot", "x", tagged("protected", "true"))
				w.put(ctx, "ok", "x", tagged("status", "approved"))
				w.put(ctx, "bare", "x", nil)
			}
			setPolicy := func(effect, who, cond string) {
				GinkgoHelper()
				rec := w.send(w.alice, http.MethodPut, "/plain?policy", `{"Version":"2012-10-17","Statement":[{"Effect":"`+effect+
					`","Principal":{"AWS":["arn:aws:iam:::user/`+who+`"]},"Action":["s3:DeleteObject","s3:DeleteObjectVersion"],`+
					`"Resource":"arn:aws:s3:::plain/*","Condition":`+cond+`}]}`)
				Expect(rec.Code).To(Equal(http.StatusNoContent), rec.Body.String())
			}
			const (
				isProtected = `{"StringEquals":{"s3:ExistingObjectTag/protected":"true"}}`
				notApproved = `{"StringNotEquals":{"s3:ExistingObjectTag/status":"approved"}}`
			)
			// deleteKeys deletes names in one DeleteObjects as who and returns
			// the names its document answers AccessDenied, every other being
			// answered Deleted.
			deleteKeys := func(who *op.UserRecord, names ...string) []string {
				GinkgoHelper()
				objects := make([]string, len(names))
				for i, n := range names {
					objects[i] = "<Key>" + n + "</Key>"
				}
				rec := w.send(who, http.MethodPost, "/plain?delete", deleteDoc(objects...))
				Expect(rec.Code).To(Equal(http.StatusOK), rec.Body.String())
				var refused []string
				for _, n := range names {
					if strings.Contains(rec.Body.String(), "<Error><Key>"+n+"</Key><VersionId></VersionId><Code>AccessDenied</Code><Message>AccessDenied</Message></Error>") {
						refused = append(refused, n)
						continue
					}
					Expect(rec.Body.String()).To(ContainSubstring("<Deleted><Key>"+n+"</Key></Deleted>"), n)
				}
				return refused
			}

			DescribeTable("refuses and keeps the keys a DeleteObject is refused, and deletes the others",
				func(ctx SpecContext, effect, cond string, refused ...string) {
					who := w.alice
					if effect == "Allow" {
						who = w.bob
					}
					setPolicy(effect, who.Info.UserID.ID, cond)
					names := []string{"prot", "ok", "bare"}

					put(ctx)
					var single []string
					for _, n := range names {
						if w.send(who, http.MethodDelete, "/plain/"+n, "").Code == http.StatusForbidden {
							single = append(single, n)
						}
					}
					Expect(single).To(Equal(refused), "DeleteObject of each")

					put(ctx)
					Expect(deleteKeys(who, names...)).To(Equal(refused), "one DeleteObjects")
					for _, n := range names {
						Expect(w.stat(ctx, n).Exists).To(Equal(strings.Contains(strings.Join(refused, " "), n)), n)
					}
				},
				Entry("a Deny under a positive operator", "Deny", isProtected, "prot"),
				Entry("a Deny under a negated operator", "Deny", notApproved, "prot", "bare"),
				Entry("an Allow, the only grant", "Allow", isProtected, "ok", "bare"),
			)
			It("answers a key named twice for each time it is named", func(ctx SpecContext) {
				w.conf["rgw_multi_obj_del_max_aio"] = "1"
				setPolicy("Deny", "alice", isProtected)
				put(ctx)
				rec := w.send(w.alice, http.MethodPost, "/plain?delete", deleteDoc("<Key>prot</Key>", "<Key>bare</Key>", "<Key>prot</Key>", "<Key>bare</Key>"))
				denied := "<Error><Key>prot</Key><VersionId></VersionId><Code>AccessDenied</Code><Message>AccessDenied</Message></Error>"
				Expect(rec.Body.String()).To(Equal(deleteResultOpen + denied + "<Deleted><Key>bare</Key></Deleted>" +
					denied + "<Deleted><Key>bare</Key></Deleted></DeleteResult>"))
				Expect(w.stat(ctx, "prot").Exists).To(BeTrue())
				Expect(w.stat(ctx, "bare").Exists).To(BeFalse())
			})
			It("judges a key naming a version by that version's tags, and one naming none by the current version's", func(ctx SpecContext) {
				w.put(ctx, "k", "x", nil)
				for _, v := range []struct {
					instance string
					attrs    map[string][]byte
				}{{"v1", tagged("protected", "true")}, {"v2", nil}} {
					_, err := w.store.PutObject(ctx, w.bucket(ctx), meta.ObjKey{Name: "k", Instance: v.instance}, strings.NewReader("x"),
						op.PutParams{Size: 1, Attrs: v.attrs})
					Expect(err).NotTo(HaveOccurred())
				}
				setPolicy("Deny", "alice", isProtected)
				w.setBucketInfo(ctx, func(i *meta.BucketInfo) { i.Flags |= meta.BucketVersioned })
				for _, current := range []string{"v2", "v1"} {
					var deleted []meta.ObjKey
					w.env.Objects = deletedVersions{
						ObjectStore: w.store, current: map[string]string{"k": current},
						mu: &sync.Mutex{}, deleted: &deleted,
					}
					rec := w.send(w.alice, http.MethodPost, "/plain?delete", deleteDoc(
						"<Key>k</Key><VersionId>v1</VersionId>", "<Key>k</Key><VersionId>v2</VersionId>", "<Key>k</Key>"))
					Expect(rec.Body.String()).To(ContainSubstring("<Error><Key>k</Key><VersionId>v1</VersionId><Code>AccessDenied</Code>"), "v1, protected")
					want := []meta.ObjKey{{Name: "k", Instance: "v2"}}
					if current == "v2" {
						want = append(want, meta.ObjKey{Name: "k"})
					} else {
						Expect(rec.Body.String()).To(ContainSubstring("<Error><Key>k</Key><VersionId></VersionId><Code>AccessDenied</Code>"), "v1 current")
					}
					Expect(deleted).To(ConsistOf(want), "with %s current", current)
				}
			})
			It("refuses and keeps a key whose tags cannot be read, as a refused key, and deletes the others", func(ctx SpecContext) {
				setPolicy("Deny", "alice", isProtected)
				put(ctx)
				w.put(ctx, "bad", "x", map[string][]byte{tags.Attr: {0xff, '&'}})
				w.env.Objects = failingStats{ObjectStore: w.store, k: "ok"}
				Expect(deleteKeys(w.alice, "bad", "ok", "bare")).To(Equal([]string{"bad", "ok"}))
				Expect(w.stat(ctx, "bad").Exists).To(BeTrue())
				Expect(w.stat(ctx, "ok").Exists).To(BeTrue())
				Expect(w.stat(ctx, "bare").Exists).To(BeFalse())
			})
			It("refuses and keeps, for an admin, a key a Deny on a tag holds or whose tags cannot be read", func(ctx SpecContext) {
				setPolicy("Deny", "alice", isProtected)
				put(ctx)
				w.put(ctx, "bad", "x", map[string][]byte{tags.Attr: {0xff, '&'}})
				admin := s3.AuthenticatorFunc(func(context.Context, *http.Request, op.PayloadForms) (*op.AuthResult, error) {
					return &op.AuthResult{Identity: op.Identity{
						User: &w.alice.Info, Owner: meta.UserOwner(w.alice.Info.UserID), OpMask: op.OpTypeAll, Admin: true,
					}}, nil
				})
				rec := serveReq(s3.NewHandler(w.env, admin, testConfig(s3.Config{})), http.MethodPost, "/plain?delete",
					strings.NewReader(deleteDoc("<Key>prot</Key>", "<Key>bad</Key>", "<Key>bare</Key>")))
				Expect(rec.Body.String()).To(And(
					ContainSubstring("<Error><Key>prot</Key><VersionId></VersionId><Code>AccessDenied</Code>"),
					ContainSubstring("<Error><Key>bad</Key><VersionId></VersionId><Code>AccessDenied</Code>"),
					ContainSubstring("<Deleted><Key>bare</Key></Deleted>")))
				Expect(w.stat(ctx, "prot").Exists).To(BeTrue())
				Expect(w.stat(ctx, "bad").Exists).To(BeTrue())
			})
			DescribeTable("warns of a bounded number of a request's keys whose tags cannot be read, and counts the rest",
				func(ctx SpecContext, canceled bool, want []string) {
					const keys = 1000
					setPolicy("Deny", "alice", isProtected)
					names := make([]string, keys)
					for i := range names {
						names[i] = fmt.Sprintf("<Key>key%04d</Key>", i)
					}
					rctx, cancel := context.WithCancel(ctx)
					defer cancel()
					u := unreadable{ObjectStore: w.store}
					if canceled {
						u.onRead = cancel
					}
					w.env.Objects = u
					logs := captureLogAt(slog.LevelWarn)
					req := httptest.NewRequestWithContext(rctx, http.MethodPost, "/plain?delete", strings.NewReader(deleteDoc(names...)))
					rec := httptest.NewRecorder()
					w.handler(w.alice).ServeHTTP(rec, req)
					Expect(strings.Count(rec.Body.String(), "<Code>AccessDenied</Code>")).To(Equal(keys))
					var got []string
					for line := range strings.Lines(logs.String()) {
						var l struct {
							Msg        string `json:"msg"`
							Unreported int    `json:"unreported"`
						}
						Expect(json.Unmarshal([]byte(line), &l)).To(Succeed(), line)
						got = append(got, fmt.Sprint(l.Msg, " ", l.Unreported))
					}
					Expect(got).To(Equal(want))
				},
				Entry("reads that fail", false, append(slices.Repeat([]string{"refusing a request whose policies need tags that cannot be read 0"}, 10),
					"multi-object delete refused more keys whose tags cannot be read 990")),
				Entry("a client that went away at the first read", true, nil),
			)
			It("answers a missing key Deleted", func() {
				setPolicy("Deny", "alice", isProtected)
				Expect(deleteKeys(w.alice, "missing")).To(BeEmpty())
			})
			DescribeTable("reads a head for each key only when a policy names a tag",
				func(ctx SpecContext, cond string, perKey int) {
					const keys = 1000
					if cond != "" {
						setPolicy("Deny", "alice", cond)
					}
					names := make([]string, keys)
					for i := range names {
						names[i] = fmt.Sprintf("key%04d", i)
						w.put(ctx, names[i], "x", nil)
					}
					var n atomic.Int64
					w.env.Objects = countedStats{ObjectStore: w.store, n: &n}
					Expect(deleteKeys(w.alice, names...)).To(BeEmpty())
					Expect(n.Load()).To(BeEquivalentTo(keys * perKey))
				},
				Entry("no policy", "", 0),
				Entry("a policy naming no tag", `{"StringEquals":{"aws:UserAgent":"nobody"}}`, 0),
				Entry("a policy naming a tag", isProtected, 1),
			)
		})
	}
})
