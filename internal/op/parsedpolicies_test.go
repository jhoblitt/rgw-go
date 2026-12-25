package op_test

import (
	"context"
	"go/ast"
	"go/parser"
	"go/token"
	"path/filepath"
	"strconv"
	"strings"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jhoblitt/rgw-go/internal/denc"
	"github.com/jhoblitt/rgw-go/internal/meta"
	"github.com/jhoblitt/rgw-go/internal/op"
	"github.com/jhoblitt/rgw-go/internal/op/opfakes"
	"github.com/jhoblitt/rgw-go/internal/policy"
	"github.com/jhoblitt/rgw-go/internal/testutil/storeless"
)

// policyProbe is an op of name that reads its bucket's policy and its
// identity's where it checks its requester's permission, and has execute called
// in Execute.
type policyProbe struct {
	name    string
	execute func(r *op.Request)
}

func (p policyProbe) Name() string                                          { return p.name }
func (policyProbe) Action() policy.Action                                   { return policy.S3GetObject }
func (policyProbe) OpMask() uint32                                          { return op.OpTypeRead }
func (policyProbe) Init(context.Context, *op.Request) error                 { return nil }
func (policyProbe) Complete(context.Context, *op.Request)                   {}
func (policyProbe) VerifyPermission(_ context.Context, r *op.Request) error { return readPolicies(r) }

func (p policyProbe) Execute(_ context.Context, r *op.Request) error {
	p.execute(r)
	return nil
}

func readPolicies(r *op.Request) error {
	if _, err := r.BucketPolicy(context.Background(), r.BucketRec, denc.Tentacle); err != nil {
		return err
	}
	_, err := r.IdentityPolicies(denc.Tentacle, nil, func(*op.Identity, denc.Release) ([]*policy.Policy, error) { return nil, nil })
	return err
}

// opNames are the names of every type of the package that is an op, one with
// Name, VerifyPermission and Execute methods, from its source.
func opNames() []string {
	GinkgoHelper()
	files, err := filepath.Glob("*.go")
	Expect(err).NotTo(HaveOccurred())
	methods := map[string]map[string]*ast.FuncDecl{}
	consts := map[string]ast.Expr{}
	fset := token.NewFileSet()
	for _, file := range files {
		if strings.HasSuffix(file, "_test.go") {
			continue
		}
		f, err := parser.ParseFile(fset, file, nil, parser.SkipObjectResolution)
		Expect(err).NotTo(HaveOccurred())
		for _, d := range f.Decls {
			switch d := d.(type) {
			case *ast.FuncDecl:
				if d.Recv == nil {
					continue
				}
				recv := d.Recv.List[0].Type
				if star, ok := recv.(*ast.StarExpr); ok {
					recv = star.X
				}
				if id, ok := recv.(*ast.Ident); ok {
					if methods[id.Name] == nil {
						methods[id.Name] = map[string]*ast.FuncDecl{}
					}
					methods[id.Name][d.Name.Name] = d
				}
			case *ast.GenDecl:
				for _, s := range d.Specs {
					if v, ok := s.(*ast.ValueSpec); ok && len(v.Names) == len(v.Values) {
						for i, n := range v.Names {
							consts[n.Name] = v.Values[i]
						}
					}
				}
			}
		}
	}
	var names []string
	for typ, m := range methods {
		if m["Name"] == nil || m["VerifyPermission"] == nil || m["Execute"] == nil {
			continue
		}
		body := m["Name"].Body.List
		Expect(body).To(HaveLen(1), "%s.Name is one return", typ)
		ret, ok := body[0].(*ast.ReturnStmt)
		Expect(ok).To(BeTrue(), typ)
		val := ret.Results[0]
		if id, named := val.(*ast.Ident); named {
			val = consts[id.Name]
		}
		lit, ok := val.(*ast.BasicLit)
		Expect(ok).To(BeTrue(), "%s.Name returns a constant", typ)
		name, err := strconv.Unquote(lit.Value)
		Expect(err).NotTo(HaveOccurred())
		names = append(names, name)
	}
	return names
}

var _ = Describe("the policies a run has parsed", storeless.Spec, func() {
	var r *op.Request
	BeforeEach(func() {
		alice := postUser("alice")
		r = &op.Request{Identity: alice, Env: &op.Env{}, BucketRec: &op.BucketRecord{
			Info: meta.BucketInfo{Bucket: meta.BucketID{Name: "b"}},
			Attrs: map[string][]byte{op.AttrIAMPolicy: []byte(
				`{"Version":"2012-10-17","Statement":[{"Effect":"Allow","Principal":"*","Action":"s3:GetObject","Resource":"*"}]}`)},
		}}
	})

	It("are not held by any op in Execute but the few that check there, and by none past its run", func(ctx SpecContext) {
		// kept is how many parses each op holds as Execute starts and once it
		// has checked. It is written out here so that no op joins
		// parsesInExecute unseen.
		kept := map[string][2]int{
			"multi_object_delete":      {2, 2},
			"delete_obj":               {2, 2},
			"delete_bucket":            {2, 2},
			"get_bucket_policy_status": {2, 2},
			"create_bucket":            {0, 2},
		}
		names := opNames()
		Expect(len(names)).To(BeNumerically(">=", 100))
		Expect(names).To(ContainElements("get_obj", "put_bucket_tags", op.OptionsCORSName))
		Expect(names).To(ContainElements(op.OpsHoldingParsesForTest()), "each is the name of an op")
		for _, name := range append(names, "an op yet to be written") {
			ran := false
			Expect(op.Run(ctx, policyProbe{name: name, execute: func(r *op.Request) {
				ran = true
				kr := *r
				Expect(op.HeldPoliciesForTest(&kr)).To(Equal(kept[name][0]), "%s, as Execute starts", name)
				Expect(readPolicies(&kr)).To(Succeed())
				Expect(op.HeldPoliciesForTest(&kr)).To(Equal(kept[name][1]), "%s, once Execute has checked", name)
			}}, r)).To(Succeed())
			Expect(ran).To(BeTrue(), name)
			Expect(readPolicies(r)).To(Succeed())
			Expect(op.HeldPoliciesForTest(r)).To(BeZero(), "%s, once its run is over", name)
		}
		Expect(op.OpsHoldingParsesForTest()).To(HaveLen(len(kept)))
	})

	It("are none to an op that is executed outside Run, whose checks parse for themselves", func(ctx SpecContext) {
		f := newFakeFixture()
		f.env.Objects = &opfakes.FakeObjectStore{}
		m := &multiDelete{}
		for _, refused := range []error{nil, op.ErrMalformedXML} {
			o, mr := m.op(entriesOf("a", "b"), refused), f.multiReq("x")
			Expect(o.Init(ctx, mr)).To(Succeed())
			err := o.Execute(ctx, mr)
			if refused != nil {
				Expect(err).To(MatchError(refused))
				continue
			}
			Expect(err).NotTo(HaveOccurred())
			Expect(m.results).To(HaveLen(2))
		}

		buckets := &opfakes.FakeBucketStore{}
		buckets.DeleteBucketAuthorizedStub = func(_ context.Context, _ *op.BucketRecord, authorize func(*op.BucketRecord) error) error {
			return authorize(&op.BucketRecord{Info: r.BucketRec.Info})
		}
		r.Env = &op.Env{Buckets: buckets, Authz: op.OwnerOnly{}}
		Expect((&op.DeleteBucket{}).Execute(ctx, r)).To(MatchError(op.ErrAccessDenied), "the bucket is no longer alice's")
		Expect(readPolicies(r)).To(Succeed())
	})

	It("are not held past a run that ends in a refusal", func(ctx SpecContext) {
		r.Identity.OpMask = op.OpTypeWrite
		Expect(op.Run(ctx, policyProbe{name: "multi_object_delete"}, r)).NotTo(Succeed())
		Expect(op.HeldPoliciesForTest(r)).To(BeZero())
	})
})
