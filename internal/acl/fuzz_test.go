package acl_test

import (
	"reflect"
	"testing"

	"github.com/jhoblitt/rgw-go/internal/acl"
	"github.com/jhoblitt/rgw-go/internal/denc/fuzztest"
	"github.com/jhoblitt/rgw-go/internal/meta"
)

// decoders are the package's decoders, each under ceph-dencoder's name for
// its type where the type has goldens. FuzzDecoders' corpus names a decoder
// by its index here: append, never reorder.
var decoders = []fuzztest.Target{
	fuzztest.Of("ACLPermission", acl.DecodePermission),
	fuzztest.Of("ACLGranteeType", acl.DecodeGranteeType),
	fuzztest.Of("ACLGrant", acl.DecodeGrant),
	fuzztest.Of("Ownership", acl.DecodeOwnership),
	fuzztest.Of("Referer", acl.DecodeReferer),
	fuzztest.Of("RGWAccessControlList", acl.DecodeList),
	fuzztest.Of("ACLOwner", acl.DecodeOwner),
	fuzztest.Of("RGWAccessControlPolicy", acl.DecodePolicy),
	fuzztest.Of("PublicAccessBlock", acl.DecodePublicAccessBlock),
}

// reparses reports an id that parse_owner and to_string do not give back:
// one whose string starts with "$$" before an id holding a "$".
func reparses(id string) bool { return meta.ParseOwner(id).String() != id }

// rules are what the package's types lose between a decode and an encode.
// Both entries are an unfixed finding (fuzz_findings_test.go, "a stored id
// that starts with two dollar signs"): Encode parses the to_string form of
// an id again, so such an id is written as another. Its fix removes them.
var rules = &fuzztest.Rules{
	Unstable: map[reflect.Type]func(any) bool{
		reflect.TypeFor[acl.Grant](): func(v any) bool {
			g, ok := v.(acl.Grant)
			return ok && reparses(g.ID)
		},
		reflect.TypeFor[acl.Owner](): func(v any) bool {
			o, ok := v.(acl.Owner)
			return ok && reparses(o.ID)
		},
	},
}

// FuzzDecoders decodes arbitrary bytes with one of the package's decoders,
// under fuzztest.Codec.Check's properties: the decode reads no more than it
// was given, allocates in proportion to it, and fails only with denc's errors;
// a value it accepts encodes, on both releases, to bytes that decode whole,
// to that value, and encode to themselves. The goldens seed it. go test runs
// the seeds; go test -fuzz=FuzzDecoders explores from them.
func FuzzDecoders(f *testing.F) {
	fuzztest.Run(f, "testdata", decoders, rules)
}
