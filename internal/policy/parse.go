package policy

import (
	"context"
	"log/slog"
	"slices"
	"strconv"
	"strings"

	"github.com/jhoblitt/rgw-go/internal/denc"
	"github.com/jhoblitt/rgw-go/internal/rgwtext"
)

// ParseOptions are Policy's constructor arguments
// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/rgw_iam_policy.cc#L1815-L1826 at v19.2.6,
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_iam_policy.cc#L1850-L1861 at v20.2.4).
type ParseOptions struct {
	// Tenant gives its value to every resource ARN whose account is "" or
	// "*", and refuses a resource of any account but its own; nil accepts
	// every account unchanged, as radosgw does for an account user's
	// identity policies and for the managed policies.
	Tenant *string
	// RejectInvalidPrincipals fails the parse on a principal radosgw does not
	// support, where it would otherwise be logged and dropped: PutBucketPolicy
	// passes rgw_policy_reject_invalid_principals, a stored policy false.
	RejectInvalidPrincipals bool
	// Release selects the actions a policy may name (Known) and the release's
	// parse rules (Semantics).
	Release denc.Release
	// Context is what a dropped principal is logged under, the request's
	// when a request's authorization parses the policy; nil logs outside
	// any request.
	Context context.Context
}

// ParseError is PolicyParseException
// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/rgw_iam_policy.h#L563-L579 at v19.2.6,
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_iam_policy.h#L616-L632 at v20.2.4).
// Offset is rapidjson's: a byte offset into the policy text, comments
// included. Annotation is the parser's own message when it refused the
// document, and rapidjson's message for a syntax error.
type ParseError struct {
	Offset     int64
	Annotation string
}

// Error is radosgw's message, which PutBucketPolicy and the IAM APIs return
// to the client: "At character offset N, <annotation>".
func (e *ParseError) Error() string {
	return "At character offset " + strconv.FormatInt(e.Offset, 10) + ", " + e.Annotation
}

// Parse parses an IAM policy document as radosgw's PolicyParser does, driven
// by rapidjson's reader with comments allowed and numbers kept as their text.
// Policy.Text is text exactly as given, which PutBucketPolicy stores; the
// parse ends at text's first NUL byte, as rapidjson's StringStream does.
// Principals and resources keep document order, which evaluation does not
// depend on; the principals radosgw's set takes for equal are kept once.
func Parse(text string, opts ParseOptions) (*Policy, error) {
	return newParser(text, opts).parse()
}

// tokenKind is rgw::IAM::TokenKind
// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/rgw_iam_policy_keywords.h#L9-L12 at v19.2.6
// and v20.2.4).
type tokenKind uint8

const (
	kindPseudo tokenKind = iota
	kindTop
	kindStatement
	kindCondOp
	kindCondKey
	kindVersionKey
	kindEffectKey
	kindPrincType
)

// tokenID is the subset of rgw::IAM::TokenID the parser tells apart by
// identity; the condition operators, versions and effects are told apart
// by keyword.specific instead.
type tokenID uint8

const (
	tokTop tokenID = iota
	tokVersion
	tokID
	tokStatement
	tokSid
	tokEffect
	tokPrincipal
	tokNotPrincipal
	tokAction
	tokNotAction
	tokResource
	tokNotResource
	tokCondition
	tokAWS
	tokFederated
	tokService
	tokCanonicalUser
	tokOther
)

// seenBit is PolicyParser::dex
// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/rgw_iam_policy.cc#L277-L314 at v19.2.6,
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_iam_policy.cc#L287-L324 at v20.2.4):
// Version is 0x1 and each id up to CanonicalUser the next bit.
func seenBit(id tokenID) uint32 { return 1 << (id - tokVersion) }

// statementBits are the keys a statement may name once, which set and reset
// keep in PolicyParser::v: every key from Sid on, the principal types
// included.
const statementBits uint32 = (1<<(tokOther-tokVersion) - 1) &^ (1<<(tokSid-tokVersion) - 1)

// keyword is rgw::IAM::Keyword
// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/rgw_iam_policy_keywords.gperf#L8-L15).
type keyword struct {
	name       string
	kind       tokenKind
	id         tokenID
	specific   uint8
	arrayable  bool
	objectable bool
}

// The pseudo keywords for the document's top level and for a condition key
// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/rgw_iam_policy.cc#L219-L222 at v19.2.6,
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_iam_policy.cc#L229-L232 at v20.2.4).
var (
	kwTop     = &keyword{name: "<Top>", kind: kindPseudo, id: tokTop}
	kwCondKey = &keyword{name: "<Condition Key>", kind: kindCondKey, id: tokOther, arrayable: true}
)

// keywords is rgw_iam_policy_keywords.gperf's table
// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/rgw_iam_policy_keywords.gperf#L17-L138 at v19.2.6,
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_iam_policy_keywords.gperf#L17-L139 at v20.2.4,
// where the one added line is a comment), which looks up a key or string
// exactly. A key or string holding a NUL is no keyword in radosgw either:
// gperf's hash of its length and its first and fourth bytes never places it
// on the keyword it starts with.
var keywords = func() map[string]*keyword {
	ks := []*keyword{
		{name: "Version", kind: kindTop, id: tokVersion},
		{name: "Id", kind: kindTop, id: tokID},
		{name: "Statement", kind: kindTop, id: tokStatement, arrayable: true, objectable: true},
		{name: "Sid", kind: kindStatement, id: tokSid},
		{name: "Effect", kind: kindStatement, id: tokEffect},
		{name: "Principal", kind: kindStatement, id: tokPrincipal, objectable: true},
		{name: "NotPrincipal", kind: kindStatement, id: tokNotPrincipal, arrayable: true, objectable: true},
		{name: "Action", kind: kindStatement, id: tokAction, arrayable: true},
		{name: "NotAction", kind: kindStatement, id: tokNotAction, arrayable: true},
		{name: "Resource", kind: kindStatement, id: tokResource, arrayable: true},
		{name: "NotResource", kind: kindStatement, id: tokNotResource, arrayable: true},
		{name: "Condition", kind: kindStatement, id: tokCondition, arrayable: true, objectable: true},
		{name: "2008-10-17", kind: kindVersionKey, id: tokOther, specific: uint8(V2008_10_17)},
		{name: "2012-10-17", kind: kindVersionKey, id: tokOther, specific: uint8(V2012_10_17)},
		{name: "Allow", kind: kindEffectKey, id: tokOther, specific: uint8(Allow)},
		{name: "Deny", kind: kindEffectKey, id: tokOther, specific: uint8(Deny)},
		{name: "AWS", kind: kindPrincType, id: tokAWS, arrayable: true},
		{name: "Federated", kind: kindPrincType, id: tokFederated, arrayable: true},
		{name: "Service", kind: kindPrincType, id: tokService, arrayable: true},
		{name: "CanonicalUser", kind: kindPrincType, id: tokCanonicalUser, arrayable: true},
	}
	for op, name := range operatorNames {
		ks = append(ks, &keyword{
			name: name, kind: kindCondOp, id: tokOther, specific: uint8(op), arrayable: true, objectable: true,
		})
	}
	m := make(map[string]*keyword, len(ks))
	for _, k := range ks {
		m[k.name] = k
	}
	return m
}()

// parseState is ParseState
// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/rgw_iam_policy.cc#L224-L260 at v19.2.6,
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_iam_policy.cc#L234-L270 at v20.2.4):
// the keyword whose value is being read, and whether that value is an
// array or object still open.
type parseState struct {
	w            *keyword
	arraying     bool
	objecting    bool
	condIfExists bool
}

// parser is PolicyParser and its ParseState methods
// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/rgw_iam_policy.cc#L262-L809 at v19.2.6,
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_iam_policy.cc#L272-L828 at v20.2.4),
// the handler rapidjson drives. A method that refuses an event sets
// annotation and returns false.
type parser struct {
	opts   ParseOptions
	sem    Semantics
	policy *Policy
	s      []parseState
	// seen holds the keys already given where each may appear once; v holds
	// the ones of the current statement, which an object closing inside an
	// array clears from seen.
	seen, v    uint32
	annotation string
	// The sets of the current statement's lists.
	principals, notPrincipals distinct[Principal]
	resources, notResources   distinct[ARN]
	actions                   actionPatterns
	dropped                   droppedPrincipals
}

func newParser(text string, opts ParseOptions) *parser {
	return &parser{
		opts:          opts,
		sem:           SemanticsFor(opts.Release),
		policy:        &Policy{Text: text},
		annotation:    "No error?",
		principals:    distinct[Principal]{key: principalKey},
		notPrincipals: distinct[Principal]{key: principalKey},
		resources:     distinct[ARN]{key: resourceKey},
		notResources:  distinct[ARN]{key: resourceKey},
		actions:       actionPatterns{match: newActionMatcher().match},
		dropped:       droppedPrincipals{ctx: opts.Context},
	}
}

func (p *parser) parse() (*Policy, error) {
	r := &jsonReader{src: rgwtext.CString(p.policy.Text), h: p}
	err := r.parse()
	p.dropped.finish()
	if err != nil {
		return nil, err
	}
	return p.policy, nil
}

func (p *parser) top() *parseState { return &p.s[len(p.s)-1] }

func (p *parser) pop() { p.s = p.s[:len(p.s)-1] }

func (p *parser) push(k *keyword) { p.s = append(p.s, parseState{w: k}) }

func (p *parser) refuse(annotation string) bool {
	p.annotation = annotation
	return false
}

func (p *parser) refusal() string { return p.annotation }

// literal is PolicyParser's own Default override, which rapidjson's
// BaseReaderHandler::Null and Bool call: it refuses them without an
// annotation of its own
// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/rgw_iam_policy.cc#L436-L438 at v19.2.6,
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_iam_policy.cc#L446-L448 at v20.2.4),
// so the message is radosgw's initial "No error?"
// (docs/ceph-upstream-bugs.md, the entry on JSON true, false and null).
func (p *parser) literal() bool { return false }

// emptyStatement is what every statement that sets nothing points at, so that
// one costs a policy a pointer. Nothing may write to it: the parser takes a
// statement to change from change.
var emptyStatement = new(Statement)

// statement is the current statement, to read, or nil before the first.
func (p *parser) statement() *Statement {
	if n := len(p.policy.Statements); n > 0 {
		return p.policy.Statements[n-1]
	}
	return nil
}

// change is the current statement, to write to.
func (p *parser) change() *Statement {
	last := &p.policy.Statements[len(p.policy.Statements)-1]
	if *last == emptyStatement {
		*last = new(Statement)
	}
	return *last
}

func (p *parser) set(id tokenID) {
	p.seen |= seenBit(id)
	if seenBit(id)&statementBits != 0 {
		p.v |= seenBit(id)
	}
}

// resetStatement is ParseState::reset, which obj_end calls when any object
// closes inside an array: it forgets the keys the current statement gave.
// For an object in a Condition, NotPrincipal or condition operator array,
// not just in the Statement array, that lets the statement give them again
// (docs/ceph-upstream-bugs.md, "radosgw's policy parser forgets a
// statement's keys when an object in an array closes").
func (p *parser) resetStatement() {
	p.seen &^= p.v
	p.v = 0
}

func (p *parser) startObject() bool {
	if len(p.s) == 0 {
		p.s = append(p.s, parseState{w: kwTop, objecting: true})
		return true
	}
	st := p.top()
	if !st.w.objectable || st.objecting {
		return p.refuse("The " + st.w.name + " keyword cannot introduce an object.")
	}
	st.objecting = true
	if st.w.id == tokStatement {
		p.policy.Statements = append(p.policy.Statements, emptyStatement)
		p.principals.reset()
		p.notPrincipals.reset()
		p.resources.reset()
		p.notResources.reset()
	}
	return true
}

func (p *parser) endObject() bool {
	if len(p.s) == 0 {
		return p.refuse("Attempt to end unopened object at top level.")
	}
	st := p.top()
	if !st.objecting {
		return p.refuse("Attempt to end unopened object on keyword `" + st.w.name + "`.")
	}
	st.objecting = false
	if st.arraying {
		p.resetStatement()
	} else {
		p.pop()
	}
	return true
}

func (p *parser) startArray() bool {
	if len(p.s) == 0 {
		return p.refuse("Array not allowed at top level.")
	}
	st := p.top()
	if !st.w.arrayable || st.arraying {
		return p.refuse("`" + st.w.name + "` does not take array.")
	}
	st.arraying = true
	return true
}

func (p *parser) endArray() bool {
	if len(p.s) == 0 {
		return false
	}
	st := p.top()
	if !st.arraying || st.objecting {
		return p.refuse("Attempt to close unopened array.")
	}
	p.pop()
	return true
}

// key is ParseState::key. Under Condition an IfExists suffix is cut before
// the lookup; under a condition operator any key no keyword has is a
// condition key.
func (p *parser) key(s string) bool {
	if len(p.s) == 0 {
		return p.refuse("Key not allowed at top level.")
	}
	st := p.top()
	token, ifExists := s, false
	if st.w.id == tokCondition {
		token, ifExists = strings.CutSuffix(s, "IfExists")
	}
	k := keywords[token]
	if k == nil {
		if st.w.kind != kindCondOp {
			return p.refuse("Unknown key `" + token + "`.")
		}
		c := Condition{Op: Operator(st.w.specific), Key: s, IfExists: st.condIfExists}
		p.push(kwCondKey)
		t := p.change()
		t.Conditions = append(t.Conditions, c)
		return true
	}
	expected := st.w.id == tokTop && k.kind == kindTop ||
		st.w.id == tokStatement && k.kind == kindStatement ||
		(st.w.id == tokPrincipal || st.w.id == tokNotPrincipal) && k.kind == kindPrincType
	switch {
	case expected && p.seen&seenBit(k.id) == 0:
		p.set(k.id)
		p.push(k)
		return true
	case st.w.id == tokCondition && k.kind == kindCondOp:
		p.push(k)
		p.top().condIfExists = ifExists
		return true
	}
	return p.refuse("Token `" + k.name + "` is not allowed in the context of `" + st.w.name + "`.")
}

// str is ParseState::do_string.
func (p *parser) str(s string) bool {
	if len(p.s) == 0 {
		return p.refuse("String not allowed at top level.")
	}
	st := p.top()
	t := p.statement()
	if st.w.kind != kindPseudo && st.w.kind != kindTop {
		t = p.change()
	}
	wildcard := s != "" && s[0] == '*'
	isAction, validAction := false, false
	switch {
	case st.w.id == tokVersion:
		k := keywords[s]
		if k == nil || k.kind != kindVersionKey {
			return p.refuse("`" + s + "` is not a valid version. Valid versions are `2008-10-17` and `2012-10-17`.")
		}
		p.policy.Version = Version(k.specific)
	case st.w.id == tokID:
		p.policy.ID = &s
	case st.w.id == tokSid:
		t.Sid = &s
	case st.w.id == tokEffect:
		k := keywords[s]
		if k == nil || k.kind != kindEffectKey {
			return p.refuse("`" + s + "` is not a valid effect.")
		}
		t.Effect = Effect(k.specific)
	// radosgw tests only a Principal's, NotPrincipal's or Action's first
	// byte for "*" (docs/ceph-upstream-bugs.md, "radosgw takes any policy
	// Action starting with a wildcard for every action").
	case st.w.id == tokPrincipal && wildcard:
		t.Principals = p.principals.add(t.Principals, WildcardPrincipal())
	case st.w.id == tokNotPrincipal && wildcard:
		t.NotPrincipals = p.notPrincipals.add(t.NotPrincipals, WildcardPrincipal())
	case st.w.id == tokAction || st.w.id == tokNotAction:
		isAction = true
		dst := &t.Actions
		if st.w.id == tokNotAction {
			dst = &t.NotActions
		}
		if wildcard {
			*dst, validAction = AllValue(), true
		} else {
			validAction = p.actions.add(dst, s, p.opts.Release)
		}
	case st.w.id == tokResource || st.w.id == tokNotResource:
		a, ok := ParseARN(s, true)
		if !ok {
			return p.refuse("`" + s + "` is not a valid ARN. Resource ARNs should have a format like " +
				"`arn:aws:s3::tenant:resource' or `arn:aws:s3:::resource`.")
		}
		tenant := p.opts.Tenant
		if a.Account != "" && tenant != nil && a.Account != *tenant && a.Account != "*" {
			return p.refuse("Policy owned by tenant `" + *tenant + "` cannot grant access to resource owned by tenant `" +
				a.Account + "`.")
		}
		if tenant != nil && (a.Account == "" || a.Account == "*") {
			a.Account = *tenant
		}
		if st.w.id == tokResource {
			t.Resources = p.resources.add(t.Resources, a)
		} else {
			t.NotResources = p.notResources.add(t.NotResources, a)
		}
	case st.w.kind == kindCondKey:
		c := &t.Conditions[len(t.Conditions)-1]
		if s != "" && s[0] == '$' {
			if len(s) < 2 || s[1] != '{' || s[len(s)-1] != '}' {
				return p.refuse("Invalid interpolation `" + s + "`.")
			}
			c.IsRuntime = true
		}
		c.Values = append(c.Values, s)
	case st.w.kind == kindPrincType:
		if len(p.s) <= 1 {
			return p.refuse("Principle isn't allowed at top level.")
		}
		pr, why, ok := p.principal(st.w, s)
		switch {
		case ok && p.s[len(p.s)-2].w.id == tokPrincipal:
			held := len(t.Principals)
			t.Principals = p.principals.add(t.Principals, pr)
			if len(t.Principals) == held && countsAsEveryone(pr) {
				t.droppedOpenPrincipal = true
			}
		case ok:
			t.NotPrincipals = p.notPrincipals.add(t.NotPrincipals, pr)
		case p.opts.RejectInvalidPrincipals:
			return p.refuse(why.about(s))
		default:
			p.dropped.add(s, why)
		}
	default:
		// v20.2.4 asserts a statement exists before this branch and aborts
		// on a string under Statement; rgw-go refuses it as v19.2.6 does
		// (docs/differences.md).
		return p.refuse("`" + s + "` is not valid in the context of `" + st.w.name + "`.")
	}

	if !st.arraying {
		p.pop()
	}
	if isAction && !validAction {
		return p.refuse("`" + s + "` is not a valid action.")
	}
	// v20.2.4's refusal, which v19.2.7 lacks
	// (https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_iam_policy.cc#L771-L776);
	// Amazon S3 does not support the pair.
	if t != nil && t.Effect == Allow && len(t.NotPrincipals) > 0 {
		return p.refuse("Allow with NotPrincipal is not allowed.")
	}
	return true
}

// rawNumber is ParseState::number: a number is only a condition value.
func (p *parser) rawNumber(s string) bool {
	if len(p.s) == 0 {
		return p.refuse("Number not allowed at top level.")
	}
	st := p.top()
	if st.w.kind != kindCondKey {
		return p.refuse("Numbers are not allowed outside condition arguments.")
	}
	t := p.statement()
	c := &t.Conditions[len(t.Conditions)-1]
	c.Values = append(c.Values, s)
	if !st.arraying {
		p.pop()
	}
	return true
}

// unsupportedARN is parse_principal's message for an AWS or Federated
// principal it cannot read.
const unsupportedARN = " is not a supported AWS or Federated ARN. Supported ARNs are forms like: " +
	"`arn:aws:iam::tenant:root` or a bare tenant name for a tenant, " +
	"`arn:aws:iam::tenant:role/role-name` for a role, " +
	"`arn:aws:sts::tenant:assumed-role/role-name/role-session-name` for an assumed role, " +
	"`arn:aws:iam::tenant:user/user-name` for a user, " +
	"`arn:aws:iam::tenant:oidc-provider/idp-url` for OIDC."

// unsupported is why parse_principal refuses a principal: its message, which
// starts with the principal itself, quoted, when quotes is set.
type unsupported struct {
	quotes bool
	text   string
}

// about is the message for the principal s.
func (u unsupported) about(s string) string {
	if u.quotes {
		return "`" + s + "`" + u.text
	}
	return u.text
}

// principal is ParseState::parse_principal
// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/rgw_iam_policy.cc#L521-L587 at v19.2.6,
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_iam_policy.cc#L531-L599 at v20.2.4)
// for a value under principal type w; why says why it is not one radosgw
// supports.
func (p *parser) principal(w *keyword, s string) (pr Principal, why unsupported, ok bool) {
	switch w.id {
	case tokAWS, tokFederated:
		if w.id == tokAWS && s == "*" {
			return WildcardPrincipal(), unsupported{}, true
		}
		if a, ok := ParseARN(s, false); ok {
			if a.Resource == "root" {
				return AccountPrincipal(a.Account), unsupported{}, true
			}
			if typ, name, found := strings.Cut(a.Resource, "/"); found {
				switch typ {
				case "user":
					return UserPrincipal(a.Account, name), unsupported{}, true
				case "role":
					return RolePrincipal(a.Account, name), unsupported{}, true
				case "oidc-provider":
					return OIDCProviderPrincipal(name), unsupported{}, true
				case "assumed-role":
					return AssumedRolePrincipal(a.Account, name), unsupported{}, true
				}
			}
		} else if !strings.ContainsAny(s, ":/") {
			return AccountPrincipal(s), unsupported{}, true
		}
		return Principal{}, unsupported{quotes: true, text: unsupportedARN}, false
	case tokCanonicalUser:
		return Principal{}, unsupported{text: "RGW does not support canonical users."}, false
	case tokService:
		if p.sem.ServicePrincipals {
			return ServicePrincipal(s), unsupported{}, true
		}
	}
	return Principal{}, unsupported{text: "RGW does not support principals of type `" + w.name + "`."}, false
}

// maxDroppedLogged is how many of the principals a parse drops it logs one by
// one, and maxPrincipalLogged how many bytes of each. A stored policy is
// parsed for every request on its bucket, and may be a megabyte of principals
// or one principal of a megabyte.
const (
	maxDroppedLogged   = 10
	maxPrincipalLogged = 256
)

// droppedPrincipals logs the principals a parse drops, under ctx. The message
// and the keys are fixed, and a principal is only ever an attribute's value,
// which slog's handlers quote and escape, so none can end its line.
type droppedPrincipals struct {
	ctx   context.Context //nolint:containedctx // it lives as long as the parse, which ParseOptions gives its context
	count int
}

func (d *droppedPrincipals) add(s string, why unsupported) {
	d.count++
	if d.count > maxDroppedLogged {
		return
	}
	shown := rgwtext.Clip(s, maxPrincipalLogged)
	attrs := []slog.Attr{slog.String("principal", shown), slog.String("reason", why.about(shown))}
	if len(shown) < len(s) {
		attrs = append(attrs, slog.Int("principal_bytes", len(s)))
	}
	slog.LogAttrs(d.ctx, slog.LevelWarn, "ignored policy principal", attrs...)
}

// finish logs how many principals add left out.
func (d *droppedPrincipals) finish() {
	if more := d.count - maxDroppedLogged; more > 0 {
		slog.WarnContext(d.ctx, "ignored more policy principals", slog.Int("more", more))
	}
}

// principalKey is what radosgw's principal set compares of pr. Principal's ==
// and < compare only the kind and the rgw_user, tenant and id
// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/rgw_basic_types.h#L228-L234 at v19.2.6,
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_basic_types.h#L245-L251 at v20.2.4),
// which an OIDC provider and a service leave empty, so the set keeps the
// first of them and drops the rest (docs/ceph-upstream-bugs.md, "radosgw
// drops all but the first OIDC provider or Service principal in a
// statement").
func principalKey(pr Principal) Principal {
	if pr.Kind == PrincipalService {
		pr.ID = ""
	}
	pr.IDPURL = ""
	return pr
}

// resourceKey is the whole ARN: a repeated one is held once. radosgw's
// flat_set orders ARNs inconsistently and may keep a repeat
// (docs/ceph-upstream-bugs.md, "radosgw's ARN ordering is not a strict weak
// ordering"), which evaluation cannot tell from one entry.
func resourceKey(a ARN) ARN { return a }

// scannedList is the longest list distinct searches entry by entry, which
// spares a policy of ordinary size the set's allocation.
const scannedList = 8

// distinct is the set beside one of a statement's lists, which holds the
// keys of a list longer than scannedList. An entry then costs the same to add
// however many the list holds.
type distinct[T comparable] struct {
	key  func(T) T
	held map[T]struct{}
}

// reset forgets the list for the next statement's. The map is dropped, not
// cleared: clearing costs what its largest list did, for each statement.
func (d *distinct[T]) reset() { d.held = nil }

// add appends v to list, the list d has followed since its reset, unless an
// entry with v's key is there already.
func (d *distinct[T]) add(list []T, v T) []T {
	k := d.key(v)
	switch {
	case d.held != nil:
		if _, ok := d.held[k]; ok {
			return list
		}
	case slices.ContainsFunc(list, func(e T) bool { return d.key(e) == k }):
		return list
	case len(list) < scannedList:
		return append(list, v)
	default:
		d.held = make(map[T]struct{}, 2*scannedList)
		for _, e := range list {
			d.held[d.key(e)] = struct{}{}
		}
	}
	d.held[k] = struct{}{}
	return append(list, v)
}
