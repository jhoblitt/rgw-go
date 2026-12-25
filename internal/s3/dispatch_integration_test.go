//go:build integration

package s3_test

import (
	"context"
	"net/http"
	"strings"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jhoblitt/rgw-go/internal/denc"
	"github.com/jhoblitt/rgw-go/internal/meta"
	"github.com/jhoblitt/rgw-go/internal/op"
	"github.com/jhoblitt/rgw-go/internal/s3"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephlink"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephsite"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephtest"
)

// A floor radosgw lists, creates or deletes the bucket for these requests;
// rgw-go's own ops answer them, after authentication.
var _ = Describe("An ownershipControls request through the handler", cephtest.CheckCluster, func() {
	const document = `<OwnershipControls xmlns="http://s3.amazonaws.com/doc/2006-03-01/">` +
		`<Rule><ObjectOwnership>BucketOwnerEnforced</ObjectOwnership></Rule></OwnershipControls>`
	// withPlain holds alice's empty bucket "plain" at rel.
	withPlain := func(ctx context.Context, rel denc.Release) (*cephsite.Store, *op.UserRecord) {
		store := newStore(ctx, storeConfig{Release: rel})
		alice := store.AddUser(meta.UserInfo{UserID: meta.UserID{ID: "alice"}, OpMask: op.OpTypeAll})
		_, err := store.CreateBucket(ctx, op.CreateBucketParams{Name: "plain", Owner: meta.UserOwner(alice.Info.UserID)})
		Expect(err).NotTo(HaveOccurred())
		return store, alice
	}

	DescribeTable("is answered by its own op once authenticated, and lists, creates and deletes no bucket",
		func(ctx SpecContext, rel denc.Release, method, target, body string, forms op.PayloadForms, status int, code string) {
			store, alice := withPlain(ctx, rel)
			var authed []op.PayloadForms
			as := s3.AuthenticatorFunc(func(_ context.Context, _ *http.Request, got op.PayloadForms) (*op.AuthResult, error) {
				authed = append(authed, got)
				return &op.AuthResult{Identity: op.Identity{User: &alice.Info, Owner: meta.UserOwner(alice.Info.UserID), OpMask: alice.Info.OpMask}}, nil
			})
			rec := serveReq(newHandler(store, as, s3.Config{}), method, target, strings.NewReader(body))
			Expect(rec.Code).To(Equal(status), rec.Body.String())
			if code == "" {
				Expect(rec.Body.String()).To(BeEmpty())
			} else {
				Expect(rec.Body.String()).To(ContainSubstring("<Code>" + code + "</Code>"))
			}
			Expect(authed).To(Equal([]op.PayloadForms{forms}), "authenticated once, with the route's payload forms")
			_, err := store.GetBucket(ctx, "", "plain")
			Expect(err).NotTo(HaveOccurred(), "the empty bucket is still there")
			_, err = store.GetBucket(ctx, "", "fresh")
			Expect(err).To(MatchError(op.ErrNoSuchBucket), "no bucket was created")
		},
		Entry("GET on Squid", cephtest.On(denc.Squid), denc.Squid, "GET", "/plain?ownershipControls", "", op.PayloadForms(0), http.StatusNotFound, "OwnershipControlsNotFoundError"),
		Entry("GET with list-type=2 on Tentacle", cephtest.On(denc.Tentacle), denc.Tentacle, "GET", "/plain?ownershipControls&list-type=2", "", op.PayloadForms(0), http.StatusNotFound, "OwnershipControlsNotFoundError"),
		Entry("PUT of an OwnershipControls document on Squid", cephtest.On(denc.Squid), denc.Squid, "PUT", "/plain?ownershipControls", document, signed, http.StatusOK, ""),
		Entry("PUT with no body naming a free bucket name on Tentacle", cephtest.On(denc.Tentacle), denc.Tentacle, "PUT", "/fresh?ownershipControls", "", signed, http.StatusNotFound, "NoSuchBucket"),
		Entry("DELETE of an empty bucket on Squid", cephtest.On(denc.Squid), denc.Squid, "DELETE", "/plain?ownershipControls", "", op.PayloadForms(0), http.StatusNoContent, ""),
		Entry("DELETE of an empty bucket on Tentacle", cephtest.On(denc.Tentacle), denc.Tentacle, "DELETE", "/plain?ownershipControls", "", op.PayloadForms(0), http.StatusNoContent, ""),
	)
	It("answers a refused authentication with its own error, running no op", func(ctx SpecContext) {
		store, _ := withPlain(ctx, cephlink.Release())
		refusing := s3.AuthenticatorFunc(func(context.Context, *http.Request, op.PayloadForms) (*op.AuthResult, error) {
			return nil, op.ErrAccessDenied
		})
		rec := serveReq(newHandler(store, refusing, s3.Config{}), http.MethodDelete, "/plain?ownershipControls", nil)
		Expect(rec.Code).To(Equal(http.StatusForbidden), rec.Body.String())
		Expect(rec.Body.String()).To(ContainSubstring("<Code>AccessDenied</Code>"))
	})
})

// radosgw lists, creates or deletes the bucket, or reads, overwrites or
// deletes the object, for each of these requests.
var _ = Describe("A request for a configuration radosgw has no op for, through the handler", cephtest.CheckCluster, func() {
	const data = "the object's data"
	// withFull holds alice's empty bucket "plain" and her bucket "full", whose
	// object "k" holds data.
	withFull := func(ctx context.Context, rel denc.Release) (*cephsite.Store, s3.Authenticator) {
		store := newStore(ctx, storeConfig{Release: rel})
		alice := store.AddUser(meta.UserInfo{UserID: meta.UserID{ID: "alice"}, OpMask: op.OpTypeAll})
		_, err := store.CreateBucket(ctx, op.CreateBucketParams{Name: "plain", Owner: meta.UserOwner(alice.Info.UserID)})
		Expect(err).NotTo(HaveOccurred())
		full, err := store.CreateBucket(ctx, op.CreateBucketParams{Name: "full", Owner: meta.UserOwner(alice.Info.UserID)})
		Expect(err).NotTo(HaveOccurred())
		_, err = store.PutObject(ctx, full, meta.ObjKey{Name: "k"}, strings.NewReader(data), op.PutParams{Size: int64(len(data))})
		Expect(err).NotTo(HaveOccurred())
		return store, authAs(alice)
	}

	DescribeTable("answers 501 NotImplemented and writes nothing, on both releases",
		func(ctx SpecContext, method, target, body string, hdr ...string) {
			rel := cephlink.Release()
			store, as := withFull(ctx, rel)
			rec := serveReq(newHandler(store, as, s3.Config{}), method, target, strings.NewReader(body), hdr...)
			Expect(rec.Code).To(Equal(http.StatusNotImplemented), "%s: %s", releaseName(rel), rec.Body.String())
			Expect(rec.Body.String()).To(ContainSubstring("<Code>NotImplemented</Code>"), releaseName(rel))
			Expect(rec.Body.String()).NotTo(ContainSubstring(data), releaseName(rel))
			_, err := store.GetBucket(ctx, "", "plain")
			Expect(err).NotTo(HaveOccurred(), "%s: the empty bucket is still there", releaseName(rel))
			_, err = store.GetBucket(ctx, "", "fresh")
			Expect(err).To(MatchError(op.ErrNoSuchBucket), "%s: no bucket was created", releaseName(rel))
			full, err := store.GetBucket(ctx, "", "full")
			Expect(err).NotTo(HaveOccurred(), releaseName(rel))
			st, err := store.PrefetchObject(ctx, full, meta.ObjKey{Name: "k"})
			Expect(err).NotTo(HaveOccurred(), releaseName(rel))
			Expect(string(st.Head)).To(Equal(data), "%s: the object is still there with its data", releaseName(rel))
		},
		refusedRequests(),
	)
})

// refusedRequests is a GET, a PUT and a DELETE of each bucket configuration
// radosgw has no op for, against the empty bucket or a free name, and of an
// object's annotation, against the object that holds data, with a PUT of a
// RenameObject and an UpdateObjectEncryption onto that object.
func refusedRequests() []TableEntry {
	var entries []TableEntry
	for _, key := range []string{"analytics", "intelligent-tiering", "inventory", "metrics", "metadataConfiguration", "metadataTable"} {
		entries = append(entries,
			Entry("GET ?"+key+" lists nothing", "GET", "/plain?"+key, ""),
			Entry("PUT ?"+key+" with no body creates no bucket under a free name", "PUT", "/fresh?"+key, ""),
			Entry("DELETE ?"+key+" keeps the empty bucket", "DELETE", "/plain?"+key, ""))
	}
	return append(entries,
		Entry("GET ?annotation sends none of the object's data", "GET", "/full/k?annotation&annotationName=n", ""),
		Entry("PUT ?annotation keeps the object's data", "PUT", "/full/k?annotation&annotationName=n", "an annotation"),
		Entry("DELETE ?annotation keeps the object", "DELETE", "/full/k?annotation&annotationName=n", ""),
		Entry("PUT ?renameObject with no body keeps the data of the object under the new name", "PUT", "/full/k?renameObject", "",
			"Content-Length", "0", "x-amz-rename-source", "/full/other"),
		Entry("PUT ?encryption keeps the object's data", "PUT", "/full/k?encryption", "<ObjectEncryption/>"))
}
