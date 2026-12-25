package op

import (
	"bytes"
	"context"
	"fmt"
	"maps"
	"sync"

	"github.com/jhoblitt/rgw-go/internal/denc"
	"github.com/jhoblitt/rgw-go/internal/meta"
	"github.com/jhoblitt/rgw-go/internal/policy"
)

// parsesInExecute has what becomes, once an op's permission check has passed,
// of the policies it parsed, by the op's Name. Any op not named here holds none
// from then on: a parse takes up to 12 times its policy's size, and an op may
// spend as long as its client likes reading a body or writing a response. A
// check such an op makes in Execute, a retried write's, parses again.
//
// An op named here checks in Execute. It must hold no parse while it reads from
// the client or writes to it, which parsedpolicies_integration_test.go shows of
// each.
var parsesInExecute = map[string]parseUse{
	// It checks each key, and its goroutine that writes to the client holds up
	// none of them.
	"multi_object_delete": parsesKept,
	// Its Execute neither reads from the client nor writes to it, as that of
	// the next two.
	"delete_obj":               parsesKept,
	"delete_bucket":            parsesKept,
	"get_bucket_policy_status": parsesKept,
	// It reads its body, and then makes up to four checks.
	"create_bucket": parsesAnew,
}

// parseUse is what Execute has of the parsed policies.
type parseUse int

const (
	// parsesDropped is that Execute holds none.
	parsesDropped parseUse = iota
	// parsesKept is that Execute's checks use those of the permission check.
	parsesKept
	// parsesAnew is that Execute starts with none, and its checks share theirs.
	parsesAnew
)

// parsedPolicies are the stored policies the checks of one run of an op have
// parsed, a failure to parse included. radosgw parses the bucket's once for the
// request
// (https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_op.cc#L599 at v19.2.7,
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_op.cc#L629 at v20.2.4)
// and the identity's as it authenticates. A parse is found by the record it was
// read from, never by a bucket's or a user's name nor by its text, which means
// something else in another tenant, so that no check is judged by another
// record's policy.
type parsedPolicies struct {
	buckets    parses[*BucketRecord, *policy.Policy]
	identities parses[*meta.UserInfo, []*policy.Policy]
}

// policies are those of the run r is in. Outside Run there are none to share,
// and what it returns holds none, so that each check parses for itself.
func (r *Request) policies() *parsedPolicies {
	if r.parsed != nil {
		return r.parsed
	}
	p := &parsedPolicies{}
	p.end()
	return p
}

// beforeExecute leaves the op of name what parsesInExecute says.
func (p *parsedPolicies) beforeExecute(name string) {
	switch parsesInExecute[name] {
	case parsesDropped:
		p.end()
	case parsesKept:
	case parsesAnew:
		p.buckets.clear(false)
		p.identities.clear(false)
	}
}

// end drops every parse and has a later check hold none.
func (p *parsedPolicies) end() {
	p.buckets.clear(true)
	p.identities.clear(true)
}

// forgetBucket drops the parse of rec, which another record replaces.
func (p *parsedPolicies) forgetBucket(rec *BucketRecord) { p.buckets.forget(rec) }

// parses are parses by the record of each. They are safe for concurrent use.
type parses[K comparable, T any] struct {
	mu   sync.Mutex
	held map[K]*parsed[T]
	// ended is that no parse is held any more.
	ended bool
}

// parsed is a parse of texts, a record's attrs, under rel.
type parsed[T any] struct {
	texts map[string][]byte
	rel   denc.Release
	// get parses once, and answers every call with that parse or its error.
	get func() (T, error)
}

// of is the parse of texts, rec's, under rel, which parse makes unless it is
// held already. A record whose texts were replaced since is parsed again.
func (ps *parses[K, T]) of(rec K, texts map[string][]byte, rel denc.Release, parse func() (T, error)) (T, error) {
	ps.mu.Lock()
	if ps.ended {
		ps.mu.Unlock()
		return parse()
	}
	p := ps.held[rec]
	if p == nil || p.rel != rel || !maps.EqualFunc(p.texts, texts, bytes.Equal) {
		p = &parsed[T]{texts: texts, rel: rel, get: sync.OnceValues(parse)}
		if ps.held == nil {
			ps.held = map[K]*parsed[T]{}
		}
		ps.held[rec] = p
	}
	ps.mu.Unlock()
	return p.get()
}

// forget drops rec's parse.
func (ps *parses[K, T]) forget(rec K) {
	ps.mu.Lock()
	defer ps.mu.Unlock()
	delete(ps.held, rec)
}

// clear drops every parse, and with end those of later checks too.
func (ps *parses[K, T]) clear(end bool) {
	ps.mu.Lock()
	defer ps.mu.Unlock()
	ps.held, ps.ended = nil, end
}

// textsOf are the attrs of names that attrs holds.
func textsOf(attrs map[string][]byte, names ...string) map[string][]byte {
	texts := map[string][]byte{}
	for _, name := range names {
		if b, ok := attrs[name]; ok {
			texts[name] = b
		}
	}
	return texts
}

// BucketPolicy is get_iam_policy_from_attr
// (https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_op.cc#L329-L338 at v19.2.7,
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_common.cc#L3276-L3285 at v20.2.4):
// rec's stored policy parsed with its bucket's tenant under rel and, as for
// every stored policy, unsupported principals dropped; nil for a bucket without
// one. A policy that does not parse is the *policy.ParseError, wrapped. The
// authorizer and GetBucketPolicyStatus both read the policy through it, so
// the status judges the policy the checks enforce.
//
// Within Run the checks of r and of its copies share one parse for each
// record, which none of them may change, for as long as parsesInExecute has it
// held; past that, and outside Run, each call parses.
func (r *Request) BucketPolicy(ctx context.Context, rec *BucketRecord, rel denc.Release) (*policy.Policy, error) {
	if rec == nil {
		return nil, nil
	}
	b, ok := rec.Attrs[AttrIAMPolicy]
	if !ok {
		return nil, nil
	}
	parse := func() (*policy.Policy, error) {
		p, err := policy.Parse(string(b), policy.ParseOptions{Tenant: &rec.Info.Bucket.Tenant, Release: rel, Context: ctx})
		if err != nil {
			return nil, fmt.Errorf("parsing the policy of bucket %s: %w", rec.Info.Bucket.Name, err)
		}
		return p, nil
	}
	return r.policies().buckets.of(rec, textsOf(rec.Attrs, AttrIAMPolicy), rel, parse)
}

// IdentityPolicies are what parse makes of the policies r's identity stores in
// the attrs of names, under rel, shared within Run as BucketPolicy's are.
func (r *Request) IdentityPolicies(rel denc.Release, names []string,
	parse func(id *Identity, rel denc.Release) ([]*policy.Policy, error),
) ([]*policy.Policy, error) {
	return r.policies().identities.of(r.Identity.User, textsOf(r.Identity.Attrs, names...), rel,
		func() ([]*policy.Policy, error) { return parse(&r.Identity, rel) })
}
