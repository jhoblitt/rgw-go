package policy

import (
	"slices"
	"strconv"

	"github.com/jhoblitt/rgw-go/internal/meta"
)

// Identity is what Statement::eval_principal asks of rgw::auth::Identity
// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/rgw_iam_policy.cc#L1244-L1276 at v19.2.6,
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_iam_policy.cc#L1248-L1280 at v20.2.4).
type Identity interface {
	// IsIdentity is Identity::is_identity: whether p names this identity.
	IsIdentity(p Principal) bool
	// IdentityType is get_identity_type; meta.IdentityRole selects
	// EvalPrincipal's rules for a role.
	IdentityType() meta.IdentityType
}

// Effect is rgw::IAM::Effect
// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/rgw_iam_policy_keywords.h#L123-L127 at v19.2.6,
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_iam_policy_keywords.h#L124-L128 at v20.2.4).
// Deny is numbered first, unlike radosgw's enum, so that the zero value is
// the effect radosgw gives a statement that names none
// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/rgw_iam_policy.h#L541 at v19.2.6,
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_iam_policy.h#L594 at v20.2.4).
type Effect uint8

// The effects.
const (
	// Deny refuses the request, whatever allows it.
	Deny Effect = iota
	// Allow grants the request unless something denies it.
	Allow
	// Pass is the effect of a statement or policy that does not apply.
	Pass
)

// String returns the effect's name, "Allow", "Deny" or "Pass".
func (e Effect) String() string {
	switch e {
	case Deny:
		return "Deny"
	case Allow:
		return "Allow"
	case Pass:
		return "Pass"
	}
	return "Effect(" + strconv.Itoa(int(e)) + ")"
}

// Statement is rgw::IAM::Statement
// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/rgw_iam_policy.h#L533-L559 at v19.2.6,
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_iam_policy.h#L586-L612 at v20.2.4).
// radosgw keeps the principals and resources in flat sets; evaluation only
// asks whether some entry matches, so their order and repeats do not matter
// here.
type Statement struct {
	Sid           *string
	Principals    []Principal
	NotPrincipals []Principal
	// Effect is what the statement gives a request it applies to; one that
	// names none denies, as radosgw's does.
	Effect       Effect
	Actions      ActionSet
	NotActions   ActionSet
	Resources    []ARN
	NotResources []ARN
	Conditions   []Condition

	// droppedOpenPrincipal is set when Principal listed a principal that
	// counts as every principal for IsPublic, and radosgw's principal set
	// dropped it as equal to one already held (principalKey). Evaluation
	// never sees it, as radosgw's does not.
	droppedOpenPrincipal bool
}

// Eval is Statement::eval
// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/rgw_iam_policy.cc#L1192-L1233 at v19.2.6,
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_iam_policy.cc#L1196-L1237 at v20.2.4):
// the statement's Effect when it applies to id, a and res and every condition
// holds in env under sem, and Pass otherwise. A nil id is a request evaluated
// without an identity, as radosgw evaluates identity policies
// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/rgw_common.cc#L1153 at v19.2.6,
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_common.cc#L1166 at v20.2.4);
// a nil res is a request without a resource. A statement applies to a resource
// only when it names Resource or NotResource, and to a request without a
// resource only when it names neither. When it names Resource, NotResource is
// not consulted. A Deny that names only NotAction covers actions as
// coversAction says, and an ARN's account is compared as accountMatches says,
// not as Statement::eval does.
func (s *Statement) Eval(env Env, id Identity, a Action, res *ARN, sem Semantics) Effect {
	return s.eval(newReadings(env), id, a, res, sem)
}

// eval is Eval, and Deny where the evaluation costs more than its request's
// Budget holds, whatever the statement's effect and whatever its matches
// answered.
func (s *Statement) eval(env *readings, id Identity, a Action, res *ARN, sem Semantics) Effect {
	effect := s.judge(env, id, a, res, sem)
	if env.budget.refuses() {
		return Deny
	}
	return effect
}

func (s *Statement) judge(env *readings, id Identity, a Action, res *ARN, sem Semantics) Effect {
	env.budget.spend(statementSteps + principalSteps*(len(s.Principals)+len(s.NotPrincipals)))
	if s.EvalPrincipal(id) == Deny {
		return Pass
	}
	named, excepted := s.accountMatches()
	switch {
	case res == nil:
		if len(s.Resources) > 0 || len(s.NotResources) > 0 {
			return Pass
		}
	case len(s.Resources) > 0:
		if !matchesAny(s.Resources, *res, named, env.budget) {
			return Pass
		}
	case len(s.NotResources) > 0:
		if matchesAny(s.NotResources, *res, excepted, env.budget) {
			return Pass
		}
	default:
		return Pass
	}
	if !s.coversAction(a) {
		return Pass
	}
	if s.evalConditions(env, sem) {
		return s.Effect
	}
	return Pass
}

// accountMatches is how the statement compares an ARN's account in Resource
// and in NotResource: each takes, of the comparisons with and without regard
// to case, the answer that grants less, for each ARN of a list by itself. An
// Allow applies to a resource only
// where both apply it, and a Deny where either does; a match in NotResource
// keeps a statement from applying, so it takes the opposite
// (docs/differences.md, "A statement matches an ARN's account by the
// comparison that grants less").
func (s *Statement) accountMatches() (resource, notResource AccountMatch) {
	if s.Effect == Deny {
		return AccountEitherWay, AccountBothWays
	}
	return AccountBothWays, AccountEitherWay
}

// coversAction is whether the statement applies to action a. radosgw's
// Statement::eval needs a in Action and not in NotAction
// (https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_iam_policy.cc#L1222 at v19.2.7,
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_iam_policy.cc#L1226 at v20.2.4),
// and its parser fills Action from an Action element alone, so there a
// statement that names only NotAction applies to no action. Here a Deny that
// names only NotAction applies to every action its NotAction does not name,
// as Amazon S3 applies NotAction
// (https://docs.aws.amazon.com/IAM/latest/UserGuide/reference_policies_elements_notaction.html),
// so that it refuses what it states; an Allow keeps radosgw's test, so that
// rgw-go never grants what a radosgw serving the same zone refuses
// (docs/differences.md, "A Deny that names NotAction and no Action refuses
// every action its NotAction does not name"). An Action or NotAction that
// names no action counts as none. A NotAction string that starts with "*"
// names every action, as radosgw's parser takes it, so a Deny naming only
// such a NotAction covers none. A value past the actions, such as ActionNone,
// is no action a Deny covers.
func (s *Statement) coversAction(a Action) bool {
	if s.Effect == Deny && s.Actions.IsZero() && !s.NotActions.IsZero() {
		return a < ActionCount && !s.NotActions.Has(a)
	}
	return s.Actions.Has(a) && !s.NotActions.Has(a)
}

// EvalPrincipal is Statement::eval_principal
// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/rgw_iam_policy.cc#L1244-L1276 at v19.2.6,
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_iam_policy.cc#L1248-L1280 at v20.2.4):
// Allow when the statement applies to id, Deny when it does not. Every
// statement applies to a nil id, and none that names neither Principal nor
// NotPrincipal applies to any other. An identity must be named by a
// non-empty Principal and must not be named by NotPrincipal, except that a
// role named by a non-empty Principal is not checked against NotPrincipal at
// all. The principal type radosgw reports alongside, for session policies,
// is not computed.
func (s *Statement) EvalPrincipal(id Identity) Effect {
	if id == nil {
		return Allow
	}
	if len(s.Principals) == 0 && len(s.NotPrincipals) == 0 {
		return Deny
	}
	if len(s.Principals) > 0 && !namesIdentity(s.Principals, id) {
		return Deny
	}
	if id.IdentityType() == meta.IdentityRole && len(s.Principals) > 0 {
		return Allow
	}
	if namesIdentity(s.NotPrincipals, id) {
		return Deny
	}
	return Allow
}

// EvalConditions is Statement::eval_conditions
// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/rgw_iam_policy.cc#L1278-L1285 at v19.2.6,
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_iam_policy.cc#L1282-L1289 at v20.2.4):
// Allow when every condition holds in env under sem, Deny otherwise. A
// statement that allows judges each condition on env as built, which is
// radosgw's environment but for the empty s3:x-amz-acl a part's check leaves
// out, and holds it only where radosgw's evaluation does, and Amazon S3's where
// Condition.EvalFor asks for that too; where Amazon S3's request context lacks a
// key env holds, or holds another value for it (env.MarkAbsent, env.SetAlso),
// the condition needs to hold there as well. One that denies judges each as
// Condition.EvalFor judges a Deny's, where Amazon S3's evaluation or
// radosgw's holds, on Amazon S3's request context, env with the values
// env.SetForDeny and env.AddForDeny give, and with Amazon S3's reading of a negated operator
// over several values (onAmazon); likewise on each second reading of a key
// Amazon's texts leave open (env.SetForDenyOr, env.SetForDenyOrAbsent) and on
// Amazon S3's reading of the keys env.MarkAbsent and env.SetAlso name, in every
// combination; and as radosgw does on env as built; and the condition holds
// where any holds, and wherever it reads a key env.SetForDenyUnknown or
// env.SetForDenyUnknownUnder names.
// So a Deny reads the keys Amazon S3 sets beside radosgw's, and a key radosgw
// leaves out is not absent to it where Amazon S3's request context holds it.
// A Deny statement is also judged on env without the keys env.MarkUnsent
// names, those radosgw adds for a header the request does not send, and its
// conditions hold where they all hold on either, so that a Deny written for
// the header's absence, by Null or an IfExists operator, still refuses. Where
// env.SetOtherForDeny sets another environment, a Deny's condition holds where
// it holds on either. A condition on the key env.SetSource names is judged on the
// object it describes too, in either effect.
func (s *Statement) EvalConditions(env Env, sem Semantics) Effect {
	if s.evalConditions(newReadings(env), sem) {
		return Allow
	}
	return Deny
}

func (s *Statement) evalConditions(env *readings, sem Semantics) bool {
	if s.conditionsHold(env, sem) {
		return true
	}
	if s.Effect != Deny {
		return false
	}
	bare := env.bare()
	return bare != nil && s.conditionsHold(bare, sem)
}

func (s *Statement) conditionsHold(env *readings, sem Semantics) bool {
	for _, c := range s.Conditions {
		if env.budget.refuses() {
			return false
		}
		c.budget = env.budget
		if !c.holdsIn(s.Effect, env, c.semantics(sem)) {
			return false
		}
	}
	return true
}

// holdsIn is whether c holds in a statement of effect judged on env.
func (c Condition) holdsIn(effect Effect, env *readings, sem Semantics) bool {
	if open := env.env.open; open != "" && c.readsUnder(open) {
		return effect != Deny
	}
	if effect != Deny {
		return c.EvalFor(env.env, sem, effect) &&
			(!c.readsAny(env.setApart) || c.EvalFor(env.forAllow(), sem, effect)) && c.allowsSource(env, sem)
	}
	return c.denies(env, sem) ||
		env.other != nil && c.readsUnder(env.env.other.prefix) && c.denies(env.other(), sem)
}

// denies is whether c, a condition of a Deny, holds on one of the readings a
// Deny has of env's own environment.
func (c Condition) denies(env *readings, sem Semantics) bool {
	if c.readsAny(env.env.denyUnknown) || env.env.namesTagKeys(c) || slices.ContainsFunc(env.env.denyUnknownUnder, c.readsUnder) {
		return true
	}
	if c.deniesSource(env, c.onAmazon(sem)) {
		return true
	}
	return c.deniesSent(env, sem) && (!c.excludesSource(env) || c.deniesSent(env.respelled(), sem))
}

// deniesSent is denies on what the request sends alone.
func (c Condition) deniesSent(env *readings, sem Semantics) bool {
	onAmazon := c.onAmazon(sem)
	holds := func(ctx Env) bool { return c.EvalFor(ctx, onAmazon, Deny) }
	return holds(env.forDeny()) || c.Eval(env.env, sem) ||
		slices.ContainsFunc(env.others(), func(r denyReading) bool { return r.answers(c) && holds(r.env) })
}

// onAmazon is sem for c judged on Amazon S3's request context, where a
// negated operator over several values holds only when the key matches none
// of them, on either release: "When multiple values are listed in a policy
// for negated matching condition operators such as StringNotEquals and
// DateNotEquals, the effective permissions work like a logical AND"
// (https://github.com/awsdocs/iam-user-guide/blob/e2b8637a825b9f292bb04af61277d067dfcc5676/doc_source/reference_policies_multi-value-conditions.md?plain=1#L36).
// Squid's radosgw holds one where some value differs, and its judgement of
// its own environment still does. Values that name policy variables keep
// sem: EvalFor reads them as Amazon S3 does already, and radosgw's reading of
// them compares the key with another key's values, not with the list.
func (c Condition) onAmazon(sem Semantics) Semantics {
	if len(c.Values) > 1 && !c.IsRuntime {
		sem.NotMeansNone = true
	}
	return sem
}

func matchesAny(patterns []ARN, res ARN, m AccountMatch, budget *meter) bool {
	return slices.ContainsFunc(patterns, func(p ARN) bool { return p.match(res, m, budget) })
}

// namesIdentity is is_identity
// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/rgw_iam_policy.cc#L1235-L1242 at v19.2.6,
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_iam_policy.cc#L1239-L1246 at v20.2.4).
func namesIdentity(ps []Principal, id Identity) bool {
	return slices.ContainsFunc(ps, id.IsIdentity)
}
