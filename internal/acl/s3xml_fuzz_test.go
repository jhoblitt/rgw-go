package acl_test

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"maps"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/jhoblitt/rgw-go/internal/acl"
	"github.com/jhoblitt/rgw-go/internal/denc"
	"github.com/jhoblitt/rgw-go/internal/meta"
	"github.com/jhoblitt/rgw-go/internal/xmltext"
)

// maxFuzzACL is the longest document FuzzParseS3XML feeds.
const maxFuzzACL = 64 << 10

// fuzzResolver knows every user and account but the one with no id and
// those whose id starts with "no", each under a name made from its id, and
// every address whose local part names one of them.
type fuzzResolver struct{}

func (fuzzResolver) DisplayName(_ context.Context, o meta.Owner) (string, error) {
	id := o.String()
	if id == "" || strings.HasPrefix(id, "no") {
		return "", acl.ErrNoSuchOwner
	}
	return "name of " + id, nil
}

func (r fuzzResolver) OwnerByEmail(ctx context.Context, email string) (acl.Owner, error) {
	local, _, ok := strings.Cut(email, "@")
	if !ok {
		return acl.Owner{}, acl.ErrUnresolvableEmail
	}
	o := meta.ParseOwner(local)
	name, err := r.DisplayName(ctx, o)
	if err != nil {
		return acl.Owner{}, err
	}
	return acl.Owner{ID: o.String(), DisplayName: name}, nil
}

// FuzzParseS3XML parses arbitrary AccessControlPolicy documents against a
// resolver that knows nearly every grantee. A refusal must be a *ParseError
// of ErrInvalid or ErrUnresolvableEmail. A policy ParseS3XML returns must
// have an owner, grants of one S3 permission each to a canonical user or one
// of the two groups, and the user and group maps authorization reads holding
// exactly what those grants give. It must be the policy its own MarshalS3XML
// parses back to, and the one its Encode decodes to on both releases, whose
// bytes Encode writes again. The same document is read as a
// PublicAccessBlockConfiguration too, as checkPublicAccessBlock says.
func FuzzParseS3XML(f *testing.F) {
	canon := func(id string) string { return "<ID>" + id + "</ID>" }
	for _, doc := range []string{
		"",
		aclDoc(),
		aclDoc(xmlGrant("CanonicalUser", canon("bob"), "READ")),
		aclDoc(xmlGrant("CanonicalUser", canon("bob")+"<DisplayName>ignored</DisplayName>", "full_control", "READ"),
			xmlGrant("Group", "<URI>"+acl.URIAllUsers+"</URI>", "WRITE"),
			xmlGrant("Group", "<URI>"+acl.URIAuthenticatedUsers+"</URI>", "READ_ACP"),
			xmlGrant("AmazonCustomerByEmail", "<EmailAddress>carol@x</EmailAddress>", "WRITE_ACP"),
			xmlGrant("CanonicalUser", canon("t$bob"), "WRITE"), xmlGrant("CanonicalUser", canon("bob"), "WRITE")),
		aclDoc(xmlGrant("CanonicalUser", canon("RGW12345678901234567"), "READ")),
		aclDoc(xmlGrant("CanonicalUser", canon("nobody"), "READ")),
		aclDoc(xmlGrant("AmazonCustomerByEmail", "<EmailAddress>nobody@x</EmailAddress>", "READ")),
		aclDoc(xmlGrant("AmazonCustomerByEmail", "<EmailAddress></EmailAddress>", "READ")),
		aclDoc(xmlGrant("Group", "<URI>http://acs.amazonaws.com/groups/s3/LogDelivery</URI>", "READ")),
		aclDoc(xmlGrant("Referer", canon("bob"), "READ")),
		aclDoc(xmlGrant("CanonicalUser", canon("bob"), "EXECUTE")),
		aclDoc(xmlGrant("CanonicalUser", canon("bob"))),
		aclDoc(`<Grant><Grantee><ID>bob</ID></Grantee><Permission>READ</Permission></Grant>`),
		aclDoc(`<Other><Grant/></Other>`),
		`<AccessControlPolicy><Owner><ID>t$a&quot;b</ID><DisplayName>A &amp; B &lt;x&gt;</DisplayName></Owner><AccessControlList/></AccessControlPolicy>`,
		`<AccessControlPolicy><Owner><ID></ID></Owner><AccessControlList/></AccessControlPolicy>`,
		`<AccessControlPolicy><Owner><DisplayName>x</DisplayName></Owner><AccessControlList/></AccessControlPolicy>`,
		`<AccessControlPolicy><AccessControlList/></AccessControlPolicy>`,
		`<AccessControlPolicy><Owner><ID>alice</ID></Owner></AccessControlPolicy>`,
		`<AccessControlList><Owner><ID>alice</ID></Owner></AccessControlList>`,
		`<AccessControlPolicy><Owner><ID>alice</ID></Owner><AccessControlList>`,
		`<PublicAccessBlockConfiguration xmlns="http://s3.amazonaws.com/doc/2006-03-01/"><BlockPublicAcls>true</BlockPublicAcls>` +
			`<IgnorePublicAcls>FALSE</IgnorePublicAcls><BlockPublicPolicy> 1 </BlockPublicPolicy><RestrictPublicBuckets>0</RestrictPublicBuckets></PublicAccessBlockConfiguration>`,
		`<PublicAccessBlockConfiguration/>`,
		`<PublicAccessBlockConfiguration><BlockPublicAcls> true</BlockPublicAcls></PublicAccessBlockConfiguration>`,
		`<PublicAccessBlockConfiguration><BlockPublicAcls>2</BlockPublicAcls></PublicAccessBlockConfiguration>`,
		`<PublicAccessBlockConfiguration><BlockPublicAcls>true</BlockPublicAcls><BlockPublicAcls>false</BlockPublicAcls></PublicAccessBlockConfiguration>`,
		`<PublicAccessBlockConfiguration><blockPublicAcls>true</blockPublicAcls></PublicAccessBlockConfiguration>`,
		`<PublicAccessBlockConfiguration><BlockPublicPolicy>tru<![CDATA[e]]></BlockPublicPolicy></PublicAccessBlockConfiguration>`,
	} {
		f.Add([]byte(doc))
	}
	f.Fuzz(func(t *testing.T, doc []byte) {
		if len(doc) > maxFuzzACL {
			return
		}
		checkPublicAccessBlock(t, doc)
		ctx := t.Context()
		p, err := acl.ParseS3XML(ctx, fuzzResolver{}, doc)
		if err != nil {
			pe, ok := errors.AsType[*acl.ParseError](err)
			if !ok || (!errors.Is(pe.Err, acl.ErrInvalid) && !errors.Is(pe.Err, acl.ErrUnresolvableEmail)) {
				t.Fatalf("%q: %v is not a *ParseError of ErrInvalid or ErrUnresolvableEmail", doc, err)
			}
			if !reflect.DeepEqual(p, acl.Policy{}) {
				t.Fatalf("%q: the policy %+v with the refusal %v", doc, p, err)
			}
			return
		}
		if p.Owner.ID == "" || p.Owner.ID != meta.ParseOwner(p.Owner.ID).String() {
			t.Fatalf("%q: the owner %q", doc, p.Owner.ID)
		}
		users, groups := map[string]int32{}, map[uint32]int32{}
		for _, e := range p.ACL.Grants {
			g := e.Grant
			switch g.Permission {
			case acl.PermRead, acl.PermWrite, acl.PermReadACP, acl.PermWriteACP, acl.PermFullControl:
			default:
				t.Fatalf("%q: a grant of %#x", doc, g.Permission)
			}
			switch g.Type {
			case acl.GranteeCanonUser:
				if g.ID == "" || e.Key != g.ID || g.ID != meta.ParseOwner(g.ID).String() || g.Email != "" || g.Group != 0 || g.URLSpec != "" {
					t.Fatalf("%q: the grant %+v under %q", doc, g, e.Key)
				}
				users[g.ID] |= int32(g.Permission) //nolint:gosec // an S3 permission is at most 0x0f
			case acl.GranteeGroup:
				if (g.Group != acl.GroupAllUsers && g.Group != acl.GroupAuthenticatedUsers) || e.Key != "" || g.ID != "" || g.Email != "" || g.URLSpec != "" {
					t.Fatalf("%q: the grant %+v under %q", doc, g, e.Key)
				}
				groups[g.Group] |= int32(g.Permission) //nolint:gosec // an S3 permission is at most 0x0f
			default:
				t.Fatalf("%q: a grant of type %d", doc, g.Type)
			}
		}
		if !maps.Equal(p.ACL.UserMap, users) || !maps.Equal(p.ACL.GroupMap, groups) || len(p.ACL.RefererList) != 0 {
			t.Fatalf("%q: the grants %+v give %v and %v, the maps hold %v, %v and %v",
				doc, p.ACL.Grants, users, groups, p.ACL.UserMap, p.ACL.GroupMap, p.ACL.RefererList)
		}

		dumped := p.MarshalS3XML()
		back, err := acl.ParseS3XML(ctx, fuzzResolver{}, dumped)
		if err != nil || !reflect.DeepEqual(inMapOrder(back), inMapOrder(p)) {
			t.Fatalf("%q: stored as %+v, its dump %q parses as %+v, %v", doc, p, dumped, back, err)
		}
		for _, rel := range []denc.Release{denc.Squid, denc.Tentacle} {
			e := denc.NewEncoder()
			p.Encode(e, rel)
			stored := bytes.Clone(e.Bytes())
			d := denc.NewDecoder(stored)
			read := acl.DecodePolicy(d)
			if d.Err() != nil || d.Remaining() != 0 || !reflect.DeepEqual(inMapOrder(read), inMapOrder(p)) {
				t.Fatalf("%q on %s: stored as %+v, read back as %+v, %v", doc, rel, p, read, d.Err())
			}
			e = denc.NewEncoder()
			read.Encode(e, rel)
			if !bytes.Equal(e.Bytes(), stored) {
				t.Fatalf("%q on %s: the policy read back encodes as other bytes", doc, rel)
			}
			if got := read.MarshalS3XML(); !bytes.Equal(got, dumped) {
				t.Fatalf("%q on %s: read back it dumps as %q, not %q", doc, rel, got, dumped)
			}
		}
	})
}

// checkPublicAccessBlock reads body as a PublicAccessBlockConfiguration. A
// refusal must be ErrMalformedXML, short. A block read must be what the
// body's own tree holds, read without the parser: the four booleans alone
// under the root, each true or false in any ASCII case or 1 or 0 inside XML
// whitespace, false when absent. It must be the block its own MarshalS3XML
// parses back to and its Encode decodes to on both releases.
func checkPublicAccessBlock(t *testing.T, body []byte) {
	t.Helper()
	b, err := acl.ParsePublicAccessBlockXML(body)
	if err != nil {
		if !errors.Is(err, acl.ErrMalformedXML) || len(err.Error()) > 1024 || b != (acl.PublicAccessBlock{}) {
			t.Fatalf("%q as a public access block: %+v, %v", body, b, err)
		}
		return
	}
	root, err := xmltext.Parse(body)
	if err != nil || root.Name != "PublicAccessBlockConfiguration" {
		t.Fatalf("%q: read as a public access block, its tree is %v, %v", body, root, err)
	}
	var want acl.PublicAccessBlock
	fields := map[string]*bool{
		"BlockPublicAcls": &want.BlockPublicACLs, "IgnorePublicAcls": &want.IgnorePublicACLs,
		"BlockPublicPolicy": &want.BlockPublicPolicy, "RestrictPublicBuckets": &want.RestrictPublicBuckets,
	}
	for _, c := range root.Children {
		field := fields[c.Name]
		if field == nil {
			t.Fatalf("%q: read as a public access block with the element %s", body, c.Name)
		}
		switch folded, trimmed := strings.ToLower(c.Text), strings.Trim(c.Text, " \t\r\n"); {
		case len(c.Children) > 0, len(folded) != len(c.Text):
			t.Fatalf("%q: read with %s holding %q", body, c.Name, c.Text)
		case folded == "true", trimmed == "1":
			*field = true
		case folded == "false", trimmed == "0":
		default:
			t.Fatalf("%q: read with %s holding %q", body, c.Name, c.Text)
		}
	}
	if b != want {
		t.Fatalf("%q: read as %+v, its tree holds %+v", body, b, want)
	}
	if back, err := acl.ParsePublicAccessBlockXML(b.MarshalS3XML()); err != nil || back != b {
		t.Fatalf("%q: stored as %+v, its dump %q parses as %+v, %v", body, b, b.MarshalS3XML(), back, err)
	}
	for _, rel := range []denc.Release{denc.Squid, denc.Tentacle} {
		e := denc.NewEncoder()
		b.Encode(e, rel)
		d := denc.NewDecoder(e.Bytes())
		if read := acl.DecodePublicAccessBlock(d); d.Err() != nil || d.Remaining() != 0 || read != b {
			t.Fatalf("%q on %s: stored as %+v, read back as %+v, %v", body, rel, b, read, d.Err())
		}
	}
}

// inMapOrder is p with its grants in the grant multimap's order, by key with
// equal keys as they were added, and its empty maps and lists nil, as
// reflect.DeepEqual tells them apart and the decoder need not.
func inMapOrder(p acl.Policy) acl.Policy {
	p.ACL.Grants = slices.Clone(p.ACL.Grants)
	slices.SortStableFunc(p.ACL.Grants, func(a, b acl.GrantEntry) int { return cmp.Compare(a.Key, b.Key) })
	if len(p.ACL.Grants) == 0 {
		p.ACL.Grants = nil
	}
	if len(p.ACL.UserMap) == 0 {
		p.ACL.UserMap = nil
	}
	if len(p.ACL.GroupMap) == 0 {
		p.ACL.GroupMap = nil
	}
	if len(p.ACL.RefererList) == 0 {
		p.ACL.RefererList = nil
	}
	return p
}
