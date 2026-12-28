//go:build integration

package driver_test

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/url"
	"slices"
	"strings"

	"github.com/aws/aws-sdk-go-v2/aws"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jhoblitt/rgw-go/internal/acl"
	"github.com/jhoblitt/rgw-go/internal/denc"
	"github.com/jhoblitt/rgw-go/internal/driver"
	"github.com/jhoblitt/rgw-go/internal/meta"
	"github.com/jhoblitt/rgw-go/internal/op"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephtest"
	"github.com/jhoblitt/rgw-go/internal/testutil/rgwpause"
	"github.com/jhoblitt/rgw-go/internal/testutil/signtest"
)

// adminGateway is a real radosgw on a site, for an administrator's requests.
type adminGateway struct{ *rgwpause.Gateway }

// startAdminRadosgw starts a radosgw on the site c, whose options are on's: c
// itself, or c with others on top. It stores the administrator there.
func startAdminRadosgw(ctx context.Context, c *site, on rgwpause.Site) *adminGateway {
	GinkgoHelper()
	admin := meta.NewUserInfo()
	admin.UserID, admin.DisplayName = meta.UserID{ID: "admin"}, "Admin"
	admin.AccessKeys = map[string]meta.AccessKey{"ADMIN": {ID: "ADMIN", Secret: "secret", Active: true}}
	admin.Caps = meta.Caps{"buckets": meta.CapAll, "metadata": meta.CapAll}
	seedUser(c, admin, nil, meta.ObjVersion{Ver: 1, Tag: "admin"})
	return &adminGateway{rgwpause.Start(ctx, on)}
}

// send sends method to /admin/bucket with the query, and is the answer's
// status.
func (g *adminGateway) send(ctx context.Context, method string, query url.Values) (int, error) {
	status, _, err := g.ask(ctx, method, "/admin/bucket?"+query.Encode(), "")
	return status, err
}

// ask sends method to path with the body, and is the answer's status and body.
func (g *adminGateway) ask(ctx context.Context, method, path, body string) (int, []byte, error) {
	sum := fmt.Sprintf("%x", sha256.Sum256([]byte(body)))
	req, err := http.NewRequestWithContext(ctx, method, g.URL+path, strings.NewReader(body))
	if err != nil {
		return 0, nil, err
	}
	req.Header.Set("X-Amz-Content-Sha256", sum)
	if err = signtest.Sign(ctx, req, aws.Credentials{AccessKeyID: "ADMIN", SecretAccessKey: "secret"}, sum, "default"); err != nil {
		return 0, nil, err
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return 0, nil, err
	}
	answer, err := io.ReadAll(resp.Body)
	GinkgoWriter.Printf("radosgw's answer to %s of %s: %s %s\n", method, path, resp.Status, answer)
	return resp.StatusCode, answer, errors.Join(err, resp.Body.Close())
}

// linkOf is the query of a link of the bucket name to uid, with the new name
// to unless that is empty.
func linkOf(uid, name, to string) url.Values {
	query := url.Values{"uid": {uid}, "bucket": {name}}
	if to != "" {
		query.Set("new-bucket-name", to)
	}
	return query
}

// link is the status of radosgw's link linkOf names: PUT /admin/bucket, which
// does what "radosgw-admin bucket link" does.
func (g *adminGateway) link(ctx context.Context, uid, name, to string) int {
	GinkgoHelper()
	status, err := g.send(ctx, http.MethodPut, linkOf(uid, name, to))
	Expect(err).NotTo(HaveOccurred())
	return status
}

// unlink is the status of radosgw's unlink of the bucket name from uid.
func (g *adminGateway) unlink(ctx context.Context, uid, name string) int {
	GinkgoHelper()
	status, err := g.send(ctx, http.MethodPost, url.Values{"uid": {uid}, "bucket": {name}})
	Expect(err).NotTo(HaveOccurred())
	return status
}

// linkHeld has radosgw link as linkOf says, and returns once it is held before
// it sends the write at. There it stays until the hold's release, or until g is
// killed.
func (g *adminGateway) linkHeld(ctx context.Context, at rgwpause.At, uid, name, to string) *rgwpause.Hold {
	GinkgoHelper()
	hold := g.Hold(at)
	go func() {
		status, err := g.send(ctx, http.MethodPut, linkOf(uid, name, to))
		GinkgoWriter.Printf("the held link of %s to %s ended: status %d, %v\n", name, uid, status, err)
	}()
	_, err := hold.Reached(ctx)
	Expect(err).NotTo(HaveOccurred())
	return hold
}

// uncached is a site whose radosgw caches no metadata. It watches no control
// object and notifies none, so it tells no other gateway what it writes.
type uncached struct{ *site }

func (u uncached) Args() []string { return append(u.site.Args(), "--rgw-cache-enabled=false") }

// startRadosgw starts the radosgw that takes the site's radosgw requests from
// then on, to the spec's end. It tells the other gateways what it writes. A spec
// that has it take one while a request of rgw-go's is held starts it before.
func (f *removalSite) startRadosgw(ctx context.Context) {
	GinkgoHelper()
	Expect(f.deaf).To(BeNil(), "s would hear of what this radosgw writes")
	f.gw = startAdminRadosgw(ctx, f.c, f.c)
	DeferCleanup(f.endRadosgw)
}

// endRadosgw ends the radosgw that startRadosgw started, if it did, for a spec
// that goes on to another site, so that one is alive at a time. Its watches
// outlive it for a while, and a notify on this site would wait for them.
func (f *removalSite) endRadosgw() {
	GinkgoHelper()
	if f.gw != nil {
		f.gw.Kill()
		f.gw = nil
	}
}

// byRadosgw has a real radosgw take the request, and is the status it answers:
// the one startRadosgw started, or one of the request's own, which ends with
// it as radosgw-admin does, and tells the other gateways nothing.
func (f *removalSite) byRadosgw(ctx context.Context, request func(g *adminGateway) int) int {
	GinkgoHelper()
	if f.gw != nil {
		return request(f.gw)
	}
	g := startAdminRadosgw(ctx, f.c, uncached{f.c})
	defer g.Kill()
	return request(g)
}

// radosgwLink is a real radosgw's link of the bucket name to uid, renamed when
// to is not empty. It heeds no record or claim of rgw-go's, and keeps them as
// it keeps every attr but the ACL.
func (f *removalSite) radosgwLink(ctx context.Context, uid, name, to string) {
	GinkgoHelper()
	Expect(f.byRadosgw(ctx, func(g *adminGateway) int { return g.link(ctx, uid, name, to) })).To(Equal(http.StatusOK))
}

// writeAt is radosgw's write to the object that has the step.
func (f *removalSite) writeAt(o object, step string) rgwpause.At {
	return rgwpause.At{Pool: f.c.Place(o.pool, o.ns), Object: o.oid, Step: step}
}

// renameWrites are the writes a radosgw makes for its rename of rec to c for
// bob, those of radosgwRename, in that order.
func (f *removalSite) renameWrites(rec *op.BucketRecord) []rgwpause.At {
	list := func(owner meta.Owner) object {
		pool, oid := driver.OwnerBucketsObj(f.s, owner)
		return object{pool.Name, pool.NS, oid}
	}
	root := func(oid string) object { return object{rookMetaPool, rookRoot, oid} }
	return []rgwpause.At{
		f.writeAt(list(aliceOwner), "exec user.remove_bucket"),
		f.writeAt(root(newInstance(rec)), "create"),
		f.writeAt(list(bobOwner), "exec user.set_buckets_info"),
		f.writeAt(root("c"), "create"),
		f.writeAt(root("b"), "remove"),
		f.writeAt(root(rec.Info.Bucket.InstanceOID()), "remove"),
	}
}

// renameAt starts a real radosgw, whose rename of rec to c for bob it is: the
// whole of it, or its first n writes, held before the next one from then on. It
// may be called at a step of rgw-go's.
func (f *removalSite) renameAt(ctx context.Context, rec *op.BucketRecord, n int) func() {
	GinkgoHelper()
	f.startRadosgw(ctx)
	return func() {
		GinkgoHelper()
		if n == wholeRename {
			f.radosgwLink(ctx, "bob", "b", "c")
			return
		}
		f.gw.linkHeld(ctx, f.renameWrites(rec)[n], "bob", "b", "c")
	}
}

// renameDies is the same rename by a real radosgw killed after its first n
// writes, which told the other gateways nothing.
func (f *removalSite) renameDies(ctx context.Context, rec *op.BucketRecord, n int) {
	GinkgoHelper()
	g := startAdminRadosgw(ctx, f.c, uncached{f.c})
	g.linkHeld(ctx, f.renameWrites(rec)[n], "bob", "b", "c")
	g.Kill()
}

// left is what the rename of rec to c leaves of its two names: who lists each,
// its entry point, and its instance, whose times and ACL's display name are not
// compared.
func (f *removalSite) left(ctx context.Context, rec *op.BucketRecord) []string {
	GinkgoHelper()
	var left []string
	for _, b := range []meta.BucketID{rec.Info.Bucket, {Name: "c", ID: rec.Info.Bucket.ID, Marker: rec.Info.Bucket.Marker}} {
		left = append(left, fmt.Sprintf("%s is listed by %v", b.Name, f.listing(b.Name)))
		driver.DropCachedEntryPoint(f.other, b)
		driver.DropCachedInstance(f.other, b)
		if f.c.Object(rookMetaPool, rookRoot, b.Name) != nil {
			ep, _, _, err := driver.ReadEntryPoint(f.other, ctx, "", b.Name)
			Expect(err).NotTo(HaveOccurred())
			left = append(left, fmt.Sprintf("%s is an entry point of %v, linked %t, to its instance %t", b.Name, ep.Owner, ep.Linked, ep.Bucket == b))
		}
		if f.c.Object(rookMetaPool, rookRoot, b.InstanceOID()) != nil {
			got, err := f.other.GetBucketInstance(ctx, b)
			Expect(err).NotTo(HaveOccurred())
			policy := denc.NewDecoder(got.Attrs[meta.AttrACL])
			owner := acl.DecodePolicy(policy).Owner.ID
			Expect(policy.Err()).NotTo(HaveOccurred())
			got.Info.Bucket.ID, got.Info.Bucket.Marker, got.Info.CreationTime = "", "", meta.Time{}
			info, err := json.Marshal(got.Info)
			Expect(err).NotTo(HaveOccurred())
			left = append(left, fmt.Sprintf("%s has an instance, the ACL %s's, with the attrs %v: %s", b.Name, owner, slices.Sorted(maps.Keys(got.Attrs)), info))
		}
	}
	return left
}

var _ = Describe("a radosgw killed in its rename of a bucket", cephtest.CheckCluster, func() {
	for _, rel := range []denc.Release{denc.Squid, denc.Tentacle} {
		Context(fmt.Sprintf("on %v", rel), cephtest.On(rel), func() {
			// Other files' specs start from radosgwRename's writes.
			for n := range wholeRename + 1 {
				It(fmt.Sprintf("leaves after %d writes what the first %d of radosgwRename leave", n, n), func(ctx SpecContext) {
					by := func(rename func(f *removalSite, rec *op.BucketRecord)) []string {
						GinkgoHelper()
						f := newRemovalSite(ctx)
						rec := f.create(ctx, meta.BucketVersioned)
						rename(f, rec)
						return f.left(ctx, rec)
					}
					real := by(func(f *removalSite, rec *op.BucketRecord) {
						if n == wholeRename {
							f.radosgwLink(ctx, "bob", "b", "c")
						} else {
							f.renameDies(ctx, rec, n)
						}
					})
					Expect(real).To(Equal(by(func(f *removalSite, rec *op.BucketRecord) {
						stopAfter(f.radosgwRename(ctx, rec, renamedTo, bobOwner), n)
					})))
				})
			}
		})
	}
})
