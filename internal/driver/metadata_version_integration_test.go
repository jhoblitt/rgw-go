//go:build integration

package driver_test

import (
	"context"
	"encoding/json"
	"net/http"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jhoblitt/rgw-go/internal/acl"
	"github.com/jhoblitt/rgw-go/internal/cls/otp"
	"github.com/jhoblitt/rgw-go/internal/denc"
	"github.com/jhoblitt/rgw-go/internal/driver"
	"github.com/jhoblitt/rgw-go/internal/meta"
	"github.com/jhoblitt/rgw-go/internal/op"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephtest"
	"github.com/jhoblitt/rgw-go/internal/testutil/otptest"
)

// A version guards a write only while the record never has it twice. A document
// names the version its record had when it was read, which is an older one than
// the record has when a copy is edited and put back.
var _ = Describe("a metadata document put back over a later record", cephtest.CheckCluster, func() {
	const lim, grace = time.Minute, time.Second
	var (
		c      *site
		s      *driver.Store
		alice  meta.UserID
		bucket *op.BucketRecord
	)
	BeforeEach(func(ctx SpecContext) {
		otptest.RedactDevices()
		c = newIndexSite(ctx)
		var err error
		s, err = openOn(ctx, c, map[string]string{"rgw_cache_enabled": "false"}, driver.Options{})
		Expect(err).NotTo(HaveOccurred())
		alice = meta.UserID{ID: "alice"}
		info := meta.NewUserInfo()
		info.UserID = alice
		Expect(s.PutUser(ctx, &op.UserRecord{Info: info}, op.PutUserOptions{Exclusive: true})).To(Succeed())
		owner, policy := meta.UserOwner(alice), denc.NewEncoder()
		acl.DefaultPolicy(owner, "alice").Encode(policy, denc.Squid)
		bucket, err = s.CreateBucket(ctx, op.CreateBucketParams{
			Name: "plain", Owner: owner, Placement: meta.PlacementRule{Name: "default-placement"},
			Attrs: map[string][]byte{meta.AttrACL: policy.Bytes()}, Exclusive: true,
		})
		Expect(err).NotTo(HaveOccurred())
	})
	get := func(ctx context.Context, section, key string) op.MetadataEntry {
		GinkgoHelper()
		e, err := s.Get(ctx, section, key)
		Expect(err).NotTo(HaveOccurred())
		return e
	}
	put := func(ctx context.Context, section, key string, e op.MetadataEntry) {
		GinkgoHelper()
		Expect(s.Put(ctx, section, key, e, op.PutMetadataOptions{})).To(Succeed())
	}
	suspended := func(doc []byte) []byte {
		GinkgoHelper()
		var d map[string]any
		Expect(json.Unmarshal(doc, &d)).To(Succeed())
		d["suspended"] = 1
		out, err := json.Marshal(d)
		Expect(err).NotTo(HaveOccurred())
		return out
	}
	// rename writes the user again, as a request that read it would.
	rename := func(ctx context.Context, rec *op.UserRecord, name string) error {
		rec.Info.DisplayName = name
		return s.PutUser(ctx, rec, op.PutUserOptions{IfVersion: new(rec.Version)})
	}
	read := func(ctx context.Context) *op.UserRecord {
		GinkgoHelper()
		rec, err := s.GetUser(ctx, alice)
		Expect(err).NotTo(HaveOccurred())
		return rec
	}

	for section, keyOf := range map[string]func() string{
		"user":            func() string { return "alice" },
		"bucket":          func() string { return "plain" },
		"bucket.instance": func() string { return "plain:" + bucket.Info.Bucket.ID },
	} {
		It("raises the version of its record: "+section, func(ctx SpecContext) {
			key := keyOf()
			older := get(ctx, section, key)
			put(ctx, section, key, op.MetadataEntry{Data: older.Data})
			now := get(ctx, section, key)
			Expect(now.Version).To(Equal(meta.ObjVersion{Ver: older.Version.Ver + 1, Tag: older.Version.Tag}))
			for _, ver := range []meta.ObjVersion{older.Version, now.Version, {Ver: 1, Tag: "another"}, {Ver: 100, Tag: now.Version.Tag}} {
				put(ctx, section, key, op.MetadataEntry{Data: older.Data, Version: ver})
				next := get(ctx, section, key)
				Expect(next.Version).To(Equal(meta.ObjVersion{Ver: now.Version.Ver + 1, Tag: now.Version.Tag}), "a document of %+v", ver)
				now = next
			}
		}, NodeTimeout(lim), GracePeriod(grace))
	}

	It("gives its record a version it never had, when a put writes it anew: otp", func(ctx SpecContext) {
		data, err := json.Marshal(op.OTPDocument{Devices: []otp.OTPInfo{otpDevice("a")}})
		Expect(err).NotTo(HaveOccurred())
		put(ctx, "otp", otpKey, op.MetadataEntry{Data: data})
		older := get(ctx, "otp", otpKey)
		put(ctx, "otp", otpKey, op.MetadataEntry{Data: data, Version: older.Version})
		Expect(get(ctx, "otp", otpKey).Version.Tag).NotTo(Equal(older.Version.Tag))
	}, NodeTimeout(lim), GracePeriod(grace))

	It("gives its record a version it never had, when the record was removed: user", func(ctx SpecContext) {
		info := meta.NewUserInfo()
		info.UserID = meta.UserID{ID: "bob"}
		Expect(s.PutUser(ctx, &op.UserRecord{Info: info}, op.PutUserOptions{Exclusive: true})).To(Succeed())
		older := get(ctx, "user", "bob")
		Expect(s.Remove(ctx, "user", "bob")).To(Succeed())
		put(ctx, "user", "bob", op.MetadataEntry{Data: older.Data, Version: older.Version})
		Expect(get(ctx, "user", "bob").Version.Tag).NotTo(Equal(older.Version.Tag))
	}, NodeTimeout(lim), GracePeriod(grace))

	It("holds against a write that read the record before it: a suspension", func(ctx SpecContext) {
		doc := get(ctx, "user", "alice")
		Expect(rename(ctx, read(ctx), "two")).To(Succeed())
		stale := read(ctx) // by a request that is slow to write
		put(ctx, "user", "alice", op.MetadataEntry{Data: suspended(doc.Data), Version: doc.Version})
		Expect(rename(ctx, read(ctx), "three")).To(Succeed())
		Expect(read(ctx).Info.Suspended).NotTo(BeZero())

		Expect(rename(ctx, stale, "stale")).To(MatchError(op.ErrConcurrentModification))
		Expect(read(ctx).Info.Suspended).NotTo(BeZero())
	}, NodeTimeout(lim), GracePeriod(grace))

	// The other side, for docs/ceph-upstream-bugs.md, "radosgw's metadata put
	// sets the record's version back".
	It("does not hold on radosgw, which writes the document's version", func(ctx SpecContext) {
		const path = "/admin/metadata/user?key=alice"
		g := startAdminRadosgw(ctx, c, c)
		DeferCleanup(g.Kill)
		status, body, err := g.ask(ctx, http.MethodGet, path, "")
		Expect(err).NotTo(HaveOccurred())
		Expect(status).To(Equal(http.StatusOK))
		var doc map[string]json.RawMessage
		Expect(json.Unmarshal(body, &doc)).To(Succeed())
		first := read(ctx).Version
		Expect(rename(ctx, read(ctx), "two")).To(Succeed())
		stale := read(ctx)
		doc["data"] = suspended(doc["data"])
		edited, err := json.Marshal(doc)
		Expect(err).NotTo(HaveOccurred())
		status, _, err = g.ask(ctx, http.MethodPut, path, string(edited))
		Expect(err).NotTo(HaveOccurred())
		Expect(status).To(BeNumerically("<", 300))
		Expect(read(ctx).Version).To(Equal(first))
		Expect(rename(ctx, read(ctx), "three")).To(Succeed())
		Expect(read(ctx).Info.Suspended).NotTo(BeZero())
		Expect(rename(ctx, stale, "stale")).To(Succeed(), "the version it read is back")
		Expect(read(ctx).Info.Suspended).To(BeZero(), "the suspension is lifted")
	}, NodeTimeout(2*time.Minute), GracePeriod(grace))
})
