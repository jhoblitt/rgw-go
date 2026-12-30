package policy

import "github.com/jhoblitt/rgw-go/internal/denc"

// Semantics selects the release whose policy rules rgw-go follows where the
// two differ and Ceph has merged no fix for the older one's
// (docs/differences.md, "On Squid a negated condition holds only when none of
// its values matches, and Null reads its value"). The zero value is v19.2.6's;
// each field takes v20.2.4's rule in its place.
type Semantics struct {
	// RejectAllowWithNotPrincipal: an Allow statement with a NotPrincipal
	// fails the parse, "Allow with NotPrincipal is not allowed."
	// (https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_iam_policy.cc#L773-L776 at v20.2.4);
	// v19.2.6 accepts it.
	RejectAllowWithNotPrincipal bool
	// ServicePrincipals: a "Service" principal names that service
	// (https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_iam_policy.cc#L591-L592 at v20.2.4);
	// v19.2.6's parse_principal has no case for it and treats it as an
	// unsupported principal type
	// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/rgw_iam_policy.cc#L583-L586).
	ServicePrincipals bool
	// FindKeepsFirstValue: Env.Find answers as the environment's
	// unordered_multimap does in v20.2.4, built with GCC 13.3, whose emplace
	// keeps a key's first value first while the table holds 20 pairs or
	// fewer; v19.2.6, built with GCC 11.5, links each new value first, so
	// find returns the value added last. Env's doc cites the libstdc++ lines.
	// The rule follows the compiler, not the release: SemanticsFor models
	// upstream's el9 packages, and a Squid radosgw built with GCC 12 or later
	// behaves like Tentacle.
	FindKeepsFirstValue bool
}

// SemanticsFor returns r's Semantics: every rule v19.2.6's for Squid, and
// v20.2.4's for Tentacle.
func SemanticsFor(r denc.Release) Semantics {
	tentacle := r >= denc.Tentacle
	return Semantics{
		RejectAllowWithNotPrincipal: tentacle,
		ServicePrincipals:           tentacle,
		FindKeepsFirstValue:         tentacle,
	}
}
