//go:build integration

package s3_test

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jhoblitt/rgw-go/internal/authz"
	"github.com/jhoblitt/rgw-go/internal/denc"
	"github.com/jhoblitt/rgw-go/internal/frontend"
	"github.com/jhoblitt/rgw-go/internal/meta"
	"github.com/jhoblitt/rgw-go/internal/op"
	"github.com/jhoblitt/rgw-go/internal/s3"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephlink"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephsite"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephtest"
)

// readCounter counts the bytes read of a body.
type readCounter struct {
	io.Reader
	n int
}

func (c *readCounter) Read(p []byte) (int, error) {
	n, err := c.Reader.Read(p)
	c.n += n
	return n, err
}

// A requester's own policies decide s3:CreateBucket, no bucket policy existing
// yet (docs/differences.md, "A Deny reads the condition keys Amazon S3 sets").
var _ = Describe("a policy on the location constraint of a CreateBucket", cephtest.CheckCluster, func() {
	const (
		api      = "ceph-objectstore"
		denied   = "AccessDenied"
		badPlace = "InvalidLocationConstraint"
	)
	var (
		store *cephsite.Store
		env   *op.Env
		bob   *op.UserRecord
	)
	BeforeEach(func(ctx SpecContext) {
		pools := meta.NewZonePlacementInfo()
		pools.StorageClasses = meta.ZoneStorageClasses{meta.StorageClassStandard: {DataPool: &meta.Pool{}}}
		period := meta.NewPeriod()
		period.ID = "period-1"
		store = newStore(ctx, storeConfig{
			Release: cephlink.Release(), Period: period,
			ZoneGroup: meta.ZoneGroup{
				ID: "zg-1", Name: api, APIName: api, IsMaster: true,
				DefaultPlacement: meta.PlacementRule{Name: "default-placement"},
				PlacementTargets: map[string]meta.ZoneGroupPlacementTarget{
					"default-placement": {Name: "default-placement", StorageClasses: []string{meta.StorageClassStandard}},
				},
			},
			Params: meta.ZoneParams{PlacementPools: map[string]meta.ZonePlacementInfo{"default-placement": pools}},
		})
		bob = store.AddUser(meta.UserInfo{UserID: meta.UserID{ID: "bob"}, DisplayName: "Bob", OpMask: op.OpTypeAll, MaxBuckets: 1000})
		env = testEnv(store)
		env.Authz = authz.New(authz.DefaultConfig(cephlink.Release()))
	})
	// underPolicies is a handler for id with these user policies, by name.
	underPolicies := func(id op.Identity, policies map[string]string) *s3.Handler {
		e := denc.NewEncoder()
		denc.EncodeMap(e, policies, (*denc.Encoder).String, (*denc.Encoder).String)
		id.Attrs = map[string][]byte{"user.rgw.user-policy": e.Bytes()}
		auth := s3.AuthenticatorFunc(func(context.Context, *http.Request, op.PayloadForms) (*op.AuthResult, error) {
			return &op.AuthResult{Identity: id, Route: op.RouteSigV4Header}, nil
		})
		return s3.NewHandler(env, auth, testConfig(s3.Config{}))
	}
	// under is a handler for id with one user policy of the statements.
	under := func(id op.Identity, statements string) *s3.Handler {
		return underPolicies(id, map[string]string{"p": `{"Version":"2012-10-17","Statement":[` + statements + `]}`})
	}
	identity := func() op.Identity {
		return op.Identity{User: &bob.Info, Owner: meta.UserOwner(bob.Info.UserID), OpMask: bob.Info.OpMask}
	}
	statement := func(effect, action, cond string) string {
		return `{"Effect":"` + effect + `","Action":"` + action + `","Resource":"arn:aws:s3:::*","Condition":` + cond + `}`
	}
	config := func(inner string) string {
		return "<CreateBucketConfiguration>" + inner + "</CreateBucketConfiguration>"
	}
	named := func(constraint string) string {
		return config("<LocationConstraint>" + constraint + "</LocationConstraint>")
	}
	// answer checks rec's status and error code, code "" for a bucket created.
	answer := func(ctx SpecContext, rec *httptest.ResponseRecorder, status int, code string) {
		GinkgoHelper()
		Expect(rec.Code).To(Equal(status), rec.Body.String())
		_, err := store.GetBucket(ctx, "", "plain")
		if code == "" {
			Expect(err).NotTo(HaveOccurred())
			return
		}
		Expect(rec.Body.String()).To(ContainSubstring("<Code>" + code + "</Code>"))
		Expect(err).To(MatchError(op.ErrNoSuchBucket), "nothing created")
	}
	const (
		notHere  = `{"StringNotLike":{"s3:LocationConstraint":"` + api + `"}}`
		isHere   = `{"StringLike":{"s3:LocationConstraint":"` + api + `"}}`
		isOther  = `{"StringEquals":{"s3:LocationConstraint":"other"}}`
		notOther = `{"StringNotEquals":{"s3:LocationConstraint":"other"}}`
	)
	const malformed = "<CreateBucketConfiguration><LocationConstraint>" + api

	DescribeTable("refuses under a Deny",
		func(ctx SpecContext, cond, body string, status int, code string) {
			h := under(identity(), statement("Deny", "s3:CreateBucket", cond))
			answer(ctx, serveReq(h, http.MethodPut, "/plain", strings.NewReader(body)), status, code)
		},
		Entry("of all but this zonegroup, one naming it: served", notHere, named(api), 200, ""),
		Entry("of all but this zonegroup, one naming it and a placement: served", notHere, named(api+":default-placement"), 200, ""),
		Entry("of all but this zonegroup, one naming another, ahead of its location error", notHere, named("other"), 403, denied),
		Entry("of all but this zonegroup, one with no document", notHere, "", 403, denied),
		Entry("of all but this zonegroup, one naming none", notHere, named(""), 403, denied),
		Entry("of all but this zonegroup, one naming a placement alone", notHere, named(":default-placement"), 403, denied),
		Entry("of all but this zonegroup, one with a BucketIndex and no constraint", notHere,
			config("<BucketIndex><Type>Normal</Type></BucketIndex>"), 403, denied),
		Entry("of all but this zonegroup, a malformed document", notHere, malformed, 403, denied),
		Entry("of another zonegroup, one naming it", isOther, named("other"), 403, denied),
		Entry("of another zonegroup, one naming it and a placement", isOther, named("other:default-placement"), 403, denied),
		Entry("of another zonegroup, one naming this: served", isOther, named(api), 200, ""),
		Entry("of another zonegroup, one with no document: served", isOther, "", 200, ""),
		Entry("of another zonegroup, a malformed document, whose constraint cannot be told", isOther, malformed, 403, denied),
		Entry("of another zonegroup, a document of another root", isOther, "<Other/>", 403, denied),
		Entry("on another key, one naming another zonegroup, with its location error", `{"StringEquals":{"aws:username":"alice"}}`,
			named("other"), 400, badPlace),
		Entry("on another key, a malformed document, with its own error", `{"StringEquals":{"aws:username":"alice"}}`,
			malformed, 400, "InvalidArgument"),
	)

	DescribeTable("lets no Allow read the key, as radosgw does not",
		func(ctx SpecContext, cond, beside string, status int, code string) {
			id := identity()
			id.Account = &meta.AccountInfo{ID: "RGW00000000000000001", MaxBuckets: 1000}
			id.Owner = meta.AccountOwner(id.Account.ID)
			h := under(id, statement("Allow", "s3:CreateBucket", cond)+beside)
			rec := serveReq(h, http.MethodPut, "/plain", strings.NewReader(named(api)))
			Expect(rec.Code).To(Equal(status), rec.Body.String())
			if code != "" {
				answer(ctx, rec, status, code)
			}
		},
		Entry("one of this zonegroup grants nothing", isHere, "", 403, denied),
		Entry("one of all but another grants nothing", notOther, "", 403, denied),
		Entry("one of this zonegroup grants nothing beside a Deny that has the document read", isHere,
			","+statement("Deny", "s3:CreateBucket", isOther), 403, denied),
	)

	It("gives the key to s3:CreateBucket alone, and not to the s3:PutBucketAcl check of an ACL", func(ctx SpecContext) {
		h := under(identity(), statement("Deny", "s3:PutBucketAcl", isHere))
		answer(ctx, serveReq(h, http.MethodPut, "/plain", strings.NewReader(named(api)), "x-amz-acl", "public-read"), 200, "")
	})

	It("leaves an anonymous request's body unread", func(ctx SpecContext) {
		h := s3.NewHandler(env, s3.AnonymousOnly{}, testConfig(s3.Config{}))
		body := &readCounter{Reader: strings.NewReader(named(api))}
		answer(ctx, serveReq(h, http.MethodPut, "/plain", body), 403, denied)
		Expect(body.n).To(BeZero())
	})

	const (
		plainDeny = `{"Effect":"Deny","Action":"s3:CreateBucket","Resource":"*"}`
		userDeny  = `{"StringEquals":{"aws:username":"bob"}}`
	)

	DescribeTable("reads a refused request's body only for a Deny of s3:CreateBucket that asks for the constraint",
		func(ctx SpecContext, statements string, read bool) {
			body := &readCounter{Reader: strings.NewReader(named(strings.Repeat("x", 1<<19)))}
			rec := serveReq(under(identity(), statements), http.MethodPut, "/plain", body, "Content-Length", strconv.Itoa(1<<19+100))
			answer(ctx, rec, 403, denied)
			if read {
				Expect(body.n).NotTo(BeZero())
			} else {
				Expect(body.n).To(BeZero())
			}
		},
		Entry("a Deny with no condition", plainDeny, false),
		Entry("a Deny on another key", statement("Deny", "s3:CreateBucket", userDeny), false),
		Entry("a Deny with no condition beside an Allow on the key", plainDeny+","+statement("Allow", "s3:CreateBucket", isHere), false),
		Entry("a Deny with no condition beside a Deny of another action on the key",
			plainDeny+","+statement("Deny", "s3:GetObject", isHere), false),
		Entry("a Deny on the key", statement("Deny", "s3:CreateBucket", notHere), true),
		Entry("a Deny on the key as a variable", statement("Deny", "s3:CreateBucket",
			`{"StringNotEquals":{"aws:username":"${s3:LocationConstraint}"}}`), true),
		Entry("a Deny on the key that names NotAction", `{"Effect":"Deny","NotAction":"s3:GetObject","Resource":"*","Condition":`+notHere+`}`, true),
	)

	It("reads the document for a Deny on the constraint in any of the identity's policies", func(ctx SpecContext) {
		const unrelated = `{"Version":"2012-10-17","Statement":[{"Effect":"Deny","Action":"s3:DeleteBucket","Resource":"*"}]}`
		deny := `{"Version":"2012-10-17","Statement":[` + statement("Deny", "s3:CreateBucket", isOther) + `]}`
		// A policy's name orders it among the others.
		for _, policies := range []map[string]string{{"a": unrelated, "b": deny}, {"a": deny, "b": unrelated}} {
			h := underPolicies(identity(), policies)
			answer(ctx, serveReq(h, http.MethodPut, "/plain", strings.NewReader(named("other"))), 403, denied)
			body := &readCounter{Reader: strings.NewReader(named("other"))}
			answer(ctx, serveReq(h, http.MethodPut, "/plain", body, "Content-Length", strconv.Itoa(len(named("other")))), 403, denied)
			Expect(body.n).NotTo(BeZero())
		}
		h := underPolicies(identity(), map[string]string{"a": unrelated, "b": deny})
		answer(ctx, serveReq(h, http.MethodPut, "/plain", strings.NewReader(named(api))), 200, "")
	})

	Describe("behind the frontend", func() {
		// connect opens a connection to a gateway of the statements, whose
		// ended receives once for each request served.
		connect := func(ctx SpecContext, statements string) (*net.TCPConn, *bufio.Reader, <-chan struct{}) {
			GinkgoHelper()
			h, ended := under(identity(), statements), make(chan struct{}, 1)
			srv, err := frontend.New(frontend.Spec{
				Endpoints: []string{"127.0.0.1:0"}, RequestTimeout: time.Minute, MaxHeaderSize: frontend.DefaultMaxHeaderSize,
			}, http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
				h.ServeHTTP(w, req)
				ended <- struct{}{}
			}))
			Expect(err).NotTo(HaveOccurred())
			Expect(srv.Listen()).To(Succeed())
			serveCtx, cancel := context.WithCancel(context.WithoutCancel(ctx))
			served := make(chan error, 1)
			go func() { served <- srv.Serve(serveCtx) }()
			DeferCleanup(func() {
				cancel()
				Eventually(served).WithTimeout(frontend.DrainTimeout).WithPolling(10 * time.Millisecond).Should(Receive(Not(HaveOccurred())))
			})
			c, err := (&net.Dialer{}).DialContext(ctx, "tcp", srv.Addrs()[0].String())
			Expect(err).NotTo(HaveOccurred())
			DeferCleanup(func() { _ = c.Close() }) //nolint:errcheck // a spec may have closed it
			// Well within the frontend's timeout, so an answer that waits for a
			// body that does not come fails the spec.
			Expect(c.SetDeadline(time.Now().Add(20 * time.Second))).To(Succeed())
			tcp, ok := c.(*net.TCPConn)
			Expect(ok).To(BeTrue())
			return tcp, bufio.NewReader(c), ended
		}
		send := func(c net.Conn, text string) {
			GinkgoHelper()
			_, err := io.WriteString(c, text)
			Expect(err).NotTo(HaveOccurred())
		}
		head := func(hdr string) string { return "PUT /plain HTTP/1.1\r\nHost: s3\r\n" + hdr + "\r\n\r\n" }
		// next checks the next answer on r, its error code "" for none.
		next := func(r *bufio.Reader, status int, code string) {
			GinkgoHelper()
			res, err := http.ReadResponse(r, nil)
			Expect(err).NotTo(HaveOccurred())
			body, err := io.ReadAll(res.Body)
			Expect(err).NotTo(HaveOccurred())
			Expect(res.StatusCode).To(Equal(status), string(body))
			if code != "" {
				Expect(string(body)).To(ContainSubstring("<Code>" + code + "</Code>"))
			}
		}
		absent := func(ctx SpecContext) {
			GinkgoHelper()
			_, err := store.GetBucket(ctx, "", "plain")
			Expect(err).To(MatchError(op.ErrNoSuchBucket), "nothing created")
		}

		DescribeTable("answers a denied user before the body comes, and asks for none",
			func(ctx SpecContext, hdr, sent string) {
				c, r, _ := connect(ctx, statement("Deny", "s3:CreateBucket", userDeny))
				send(c, head(hdr)+sent)
				next(r, 403, denied)
				absent(ctx)
			},
			Entry("a body that does not come", "Content-Length: 200", ""),
			Entry("a body that stops", "Content-Length: 200", "<CreateBucketConfiguration>"),
			Entry("a body of the most a document may hold that does not come", "Content-Length: 1048576", ""),
			Entry("a chunked body that does not come", "Transfer-Encoding: chunked", ""),
			Entry("a chunked body that stops", "Transfer-Encoding: chunked", "5\r\n<Crea\r\n"),
			Entry("a client that waits for 100 Continue", "Content-Length: 200\r\nExpect: 100-continue", ""),
			Entry("a client that waits for 100 Continue, chunked", "Transfer-Encoding: chunked\r\nExpect: 100-continue", ""),
		)

		DescribeTable("sends 100 Continue where the body is needed",
			func(ctx SpecContext, cond, body string, status int, code string) {
				c, r, _ := connect(ctx, statement("Deny", "s3:CreateBucket", cond))
				send(c, head(fmt.Sprintf("Content-Length: %d\r\nExpect: 100-continue", len(body))))
				next(r, http.StatusContinue, "")
				send(c, body)
				next(r, status, code)
			},
			Entry("a Deny on the constraint that refuses", isOther, named("other"), 403, denied),
			Entry("a Deny on the constraint that serves", isOther, named(api), 200, ""),
			Entry("a Deny on another key that serves", `{"StringEquals":{"aws:username":"alice"}}`, named(api), 200, ""),
		)

		// The client's half-closed connection still takes the answer.
		DescribeTable("creates nothing for a client that goes away mid-body",
			func(ctx SpecContext, cond, hdr, sent string, status int, code string) {
				c, r, _ := connect(ctx, statement("Deny", "s3:CreateBucket", cond))
				send(c, head(hdr)+sent)
				Expect(c.CloseWrite()).To(Succeed())
				next(r, status, code)
				absent(ctx)

				c, _, ended := connect(ctx, statement("Deny", "s3:CreateBucket", cond))
				send(c, head(hdr)+sent)
				Expect(c.Close()).To(Succeed())
				Eventually(ended).WithTimeout(20 * time.Second).WithPolling(10 * time.Millisecond).Should(Receive())
				absent(ctx)
			},
			Entry("under a Deny whose constraint cannot be told", isOther, "Content-Length: 200", named(api), 403, denied),
			Entry("under a Deny whose constraint cannot be told, chunked", isOther, "Transfer-Encoding: chunked",
				fmt.Sprintf("%x\r\n%s\r\n", len(named(api)), named(api)), 403, denied),
			Entry("under a Deny on another key", `{"StringEquals":{"aws:username":"alice"}}`, "Content-Length: 200", named(api),
				400, "RequestTimeout"),
		)
	})
})
