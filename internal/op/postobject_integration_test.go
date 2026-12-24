//go:build integration

package op_test

import (
	"context"
	"crypto/md5" //nolint:gosec // an ETag is an MD5
	"encoding/hex"
	"hash"
	"io"
	"runtime"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jhoblitt/rgw-go/internal/acl"
	"github.com/jhoblitt/rgw-go/internal/authz"
	"github.com/jhoblitt/rgw-go/internal/cephconf"
	"github.com/jhoblitt/rgw-go/internal/driver"
	"github.com/jhoblitt/rgw-go/internal/meta"
	"github.com/jhoblitt/rgw-go/internal/op"
	"github.com/jhoblitt/rgw-go/internal/tags"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephsite"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephtest"
)

// postSite is where the forms of a spec go: plain, a bucket of alice's, on a
// site of the spec's own, judged by the bucket's ACL and policy.
type postSite struct {
	store *cephsite.Store
	rec   *op.BucketRecord
}

// newPostSite has change, unless it is nil, edit plain's record.
func newPostSite(ctx context.Context, change func(rec *op.BucketRecord)) *postSite {
	GinkgoHelper()
	return postSiteOn(cephsite.New(ctx, cephsite.Config{}), change)
}

func postSiteOn(store *cephsite.Store, change func(rec *op.BucketRecord)) *postSite {
	GinkgoHelper()
	alice, bob := postUser("alice"), postUser("bob")
	store.AddUser(*alice.User)
	store.AddUser(*bob.User)
	rec := store.AddBucket("plain", alice.Owner, func(rec *op.BucketRecord) {
		rec.Attrs[meta.AttrACL] = encodedPolicy(acl.DefaultPolicy(alice.Owner, "ALICE"))
		if change != nil {
			change(rec)
		}
	})
	return &postSite{store: store, rec: rec}
}

// send has u, whose form alice signs unless it says who, go through op.Run to
// the site.
func (s *postSite) send(ctx context.Context, u *postUpload) error {
	GinkgoHelper()
	env := *u.r.Env
	env.Zone, env.Users, env.Buckets = s.store, s.store, s.store
	env.Objects, env.Stats, env.Usage = s.store, s.store, s.store
	env.Authz = authz.New(authz.DefaultConfig(s.store.Release()))
	u.r.Env, u.r.BucketRec = &env, nil
	return op.Run(ctx, u.op, u.r)
}

// signedBy is a form that id signs under conditions, with data for its file.
func signedBy(id, data string, conditions ...string) *postUpload {
	u := signedPostUpload(conditions...)
	u.signer = postUser(id)
	return u.holding(strings.NewReader(data), nil)
}

// holding has the form's file be file, and drain, unless it is nil, read the
// parts after it.
func (u *postUpload) holding(file io.Reader, drain func() error) *postUpload {
	form := u.op.Form
	u.op.Form = func(ctx context.Context) (*op.PostForm, error) {
		f, err := form(ctx)
		if err != nil {
			return nil, err
		}
		f.File = file
		if drain != nil {
			f.Drain = drain
		}
		return f, nil
	}
	return u
}

func (s *postSite) stat(ctx context.Context, name string) *op.ObjectState {
	GinkgoHelper()
	st, err := s.store.StatObject(ctx, s.rec, meta.ObjKey{Name: name})
	Expect(err).NotTo(HaveOccurred())
	return st
}

func (s *postSite) data(ctx context.Context, st *op.ObjectState) string {
	GinkgoHelper()
	size := st.Size
	if st.Compression != nil {
		size = st.Compression.OrigSize
	}
	var b strings.Builder
	Expect(s.store.ReadObject(ctx, st, op.ByteRange{Length: size}, &b)).To(Succeed())
	return b.String()
}

// versions is what a listing of plain with versions shows.
func (s *postSite) versions(ctx context.Context) []meta.ObjKey {
	GinkgoHelper()
	s.store.Settle(s.rec)
	res, err := s.store.ListObjects(ctx, s.rec, op.ListObjectsParams{ListVersions: true, MaxKeys: 100})
	Expect(err).NotTo(HaveOccurred())
	var keys []meta.ObjKey
	for i := range res.Entries {
		keys = append(keys, res.Entries[i].Key)
	}
	return keys
}

// seen is a file that calls look, with the room it was given, before each read.
type seen struct {
	io.Reader
	look func(room int)
}

func (f seen) Read(p []byte) (int, error) {
	f.look(len(p))
	return f.Reader.Read(p)
}

// liveHeap is the heap in use, but for the copy that the site keeps of every
// write.
func (s *postSite) liveHeap() uint64 {
	s.store.Site.ResetCounters()
	var m runtime.MemStats
	runtime.GC()
	runtime.ReadMemStats(&m)
	return m.HeapAlloc
}

// generated is a file of size bytes, no two of its reads alike, that calls each
// every step bytes.
type generated struct {
	size, taken, step, next int64
	each                    func()
	sum                     hash.Hash
}

func (g *generated) Read(p []byte) (int, error) {
	if g.taken >= g.next {
		g.each()
		g.next += g.step
	}
	n := int(min(int64(len(p)), g.size-g.taken))
	if n == 0 {
		return 0, io.EOF
	}
	for i := range p[:n] {
		p[i] = byte((g.taken + int64(i)) * 7 >> 3)
	}
	g.taken += int64(n)
	g.sum.Write(p[:n])
	return n, nil
}

var _ = Describe("a POST object on a cluster", cephtest.CheckCluster, func() {
	const canned, tagging = "public-read", "<Tagging><TagSet><Tag><Key>a</Key><Value>b</Value></Tag></TagSet></Tagging>"

	It("stores the file under the key, with the ACL, the tags and the headers its form names", func(ctx SpecContext) {
		s := newPostSite(ctx, nil)
		data := strings.Repeat("0123456789abcdef", 1<<18) + "tail" // past the first chunk
		u := signedBy("alice", data, anyValue("acl"), anyValue("tagging"), anyValue("Content-Type"), anyValue("x-amz-meta-color"),
			anyValue("x-amz-website-redirect-location"))
		u.fields = []string{
			"key", "up/${filename}", "acl", canned, "tagging", tagging, "Content-Type", "image/jpeg",
			"X-Amz-Meta-Color", "red", "x-amz-website-redirect-location", "/there",
		}
		Expect(s.send(ctx, u)).To(Succeed())

		st := s.stat(ctx, "up/cat.jpg")
		sum := md5.Sum([]byte(data)) //nolint:gosec // an ETag is an MD5
		Expect(st.ETag).To(Equal(hex.EncodeToString(sum[:])))
		Expect(u.op.ETag).To(Equal(st.ETag))
		Expect(u.op.Mtime).To(BeTemporally("==", st.Mtime))
		Expect(u.op.VersionID).To(BeEmpty())
		Expect(s.data(ctx, st)).To(Equal(data))
		public, err := acl.CannedFor(postUser("alice").ACLOwner(), postUser("alice").ACLOwner(), acl.ObjectWriter, canned)
		Expect(err).NotTo(HaveOccurred())
		var set tags.Set
		Expect(set.Add("a", "b", tags.MaxObjectTags)).To(Succeed())
		Expect(st.Attrs).To(And(
			HaveKeyWithValue(meta.AttrACL, encodedPolicy(public)),
			HaveKeyWithValue(tags.Attr, encodedTags(set)),
			HaveKeyWithValue(meta.AttrPrefix+"content_type", []byte("image/jpeg\x00")),
			HaveKeyWithValue(meta.AttrPrefix+"x-amz-meta-color", []byte("red\x00")),
			HaveKeyWithValue(meta.AttrPrefix+"x-amz-website-redirect-location", []byte("/there\x00")),
		))
	})

	It("stores an anonymous form's file for the bucket's owner, in the anonymous user's full control", func(ctx SpecContext) {
		s := newPostSite(ctx, func(rec *op.BucketRecord) {
			p, err := acl.Canned(postUser("alice").ACLOwner(), postUser("alice").ACLOwner(), "public-read-write")
			Expect(err).NotTo(HaveOccurred())
			rec.Attrs[meta.AttrACL] = encodedPolicy(p)
		})
		Expect(s.send(ctx, newPostUpload())).To(Succeed())
		st := s.stat(ctx, "k")
		Expect(s.data(ctx, st)).To(Equal("data"))
		p, err := op.ObjectACLFor(ctx, st, s.rec)
		Expect(err).NotTo(HaveOccurred())
		want := acl.Policy{Owner: postAlice}
		want.ACL.AddGrant(postFullControl(op.Anonymous().ACLOwner()))
		Expect(encodedPolicy(p)).To(Equal(encodedPolicy(want)))
	})

	It("adds a version under versioning, and replaces the null one once it is suspended", func(ctx SpecContext) {
		s := newPostSite(ctx, func(rec *op.BucketRecord) { rec.Info.Flags |= meta.BucketVersioned })
		var ids []string
		for _, data := range []string{"one", "two"} {
			u := signedBy("alice", data)
			Expect(s.send(ctx, u)).To(Succeed())
			Expect(u.op.VersionID).NotTo(BeEmpty())
			ids = append(ids, u.op.VersionID)
		}
		Expect(ids[0]).NotTo(Equal(ids[1]))
		Expect(s.versions(ctx)).To(Equal([]meta.ObjKey{{Name: "k", Instance: ids[1]}, {Name: "k", Instance: ids[0]}}))

		s.rec.Info.Flags |= meta.BucketVersionsSuspended
		Expect(s.store.PutBucketInfo(ctx, s.rec)).To(Succeed())
		for _, data := range []string{"three", "four"} {
			u := signedBy("alice", data)
			Expect(s.send(ctx, u)).To(Succeed())
			Expect(u.op.VersionID).To(Equal(meta.NullInstance))
		}
		Expect(s.versions(ctx)).To(HaveLen(3))
		Expect(s.data(ctx, s.stat(ctx, "k"))).To(Equal("four"))
	})

	It("stores a file of the policy's exact bounds, and a checksum its form names", func(ctx SpecContext) {
		s := newPostSite(ctx, nil)
		u := signedBy("alice", "123456789", `["content-length-range", 9, 9]`).add("x-amz-checksum-crc32", "y/Q5Jg==")
		Expect(s.send(ctx, u)).To(Succeed())
		st := s.stat(ctx, "k")
		Expect(st.Checksum).NotTo(BeNil())
		Expect(st.Checksum.Armor()).To(Equal("y/Q5Jg=="))
		Expect(u.op.Checksum).To(Equal(st.Checksum))
	})

	It("stores the file in the storage class its form names", func(ctx SpecContext) {
		site := cephsite.Stage(ctx, cephsite.Config{})
		site.EditZone("default", func(p *meta.ZoneParams) {
			classes := p.PlacementPools["default-placement"].StorageClasses
			classes["COLD"] = meta.ZoneStorageClass{DataPool: classes[meta.StorageClassStandard].DataPool}
		})
		store, err := site.Open(ctx, nil, driver.Options{})
		Expect(err).NotTo(HaveOccurred())
		s := postSiteOn(store, nil)
		Expect(s.send(ctx, signedBy("alice", "data", anyValue("x-amz-storage-class")).add("x-amz-storage-class", "COLD"))).To(Succeed())
		Expect(s.stat(ctx, "k").StorageClass).To(Equal("COLD"))
	})

	Describe("refused", func() {
		type refusal struct {
			change  func(rec *op.BucketRecord)
			upload  func() *postUpload
			want    *op.Error
			message string
		}
		public := func(name string) func() *postUpload {
			return func() *postUpload { return signedBy("alice", "data", anyValue("acl")).add("acl", name) }
		}
		header := func(name, value string) func() *postUpload {
			return func() *postUpload {
				u := signedBy("alice", "data")
				u.r.Header.Set(name, value)
				return u
			}
		}
		with := func(fields ...string) func() *postUpload {
			return func() *postUpload {
				return signedBy("alice", "data", anyValue("x-amz-storage-class"), anyValue("x-amz-server-side-encryption")).add(fields...)
			}
		}
		block := func(rec *op.BucketRecord) {
			rec.Attrs[op.AttrPublicAccess] = publicAccessAttr(acl.PublicAccessBlock{BlockPublicACLs: true})
		}
		DescribeTable("leaves the object that was there, and adds none",
			func(ctx SpecContext, c refusal) {
				s := newPostSite(ctx, nil)
				s.store.AddObject(s.rec, meta.ObjKey{Name: "k"}, "before", op.PutParams{})
				if c.change != nil {
					c.change(s.rec)
					Expect(s.store.PutBucketInfo(ctx, s.rec)).To(Succeed())
				}
				err := s.send(ctx, c.upload())
				Expect(err).To(MatchError(c.want))
				Expect(op.AsError(err).Message).To(Equal(c.message))
				Expect(s.versions(ctx)).To(Equal([]meta.ObjKey{{Name: "k"}}))
				Expect(s.data(ctx, s.stat(ctx, "k"))).To(Equal("before"))
			},
			Entry("a file over the policy's maximum", refusal{want: op.ErrEntityTooLarge, upload: func() *postUpload {
				return signedBy("alice", strings.Repeat("x", 5<<20), `["content-length-range", 0, 5242879]`)
			}}),
			Entry("a file under its minimum", refusal{want: op.ErrEntityTooSmall, upload: func() *postUpload {
				return signedBy("alice", strings.Repeat("x", 5<<20), `["content-length-range", 5242881, 6000000]`)
			}}),
			Entry("a file the client leaves short", refusal{want: op.ErrRequestTimeout, upload: func() *postUpload {
				return signedBy("alice", "").holding(io.MultiReader(strings.NewReader("da"), errReader{op.ErrRequestTimeout}), nil)
			}}),
			Entry("a form that fails after its file", refusal{want: op.ErrRequestTimeout, upload: func() *postUpload {
				return signedBy("alice", "").holding(strings.NewReader("data"), func() error { return op.ErrRequestTimeout })
			}}),
			Entry("a Content-MD5 of another file", refusal{want: op.ErrBadDigest, upload: header("Content-MD5", "CY9rzUYh03PK3k6DJie09g==")}),
			Entry("a Content-MD5 of fewer bytes", refusal{want: op.ErrInvalidDigest, upload: header("Content-MD5", "Y3Jj")}),
			Entry("a checksum of another file", refusal{want: op.ErrBadDigest, upload: with("x-amz-checksum-crc32", "y/Q5Jg==")}),
			Entry("a checksum of another file in a header", refusal{want: op.ErrBadDigest, upload: header("x-amz-checksum-crc32", "y/Q5Jg==")}),
			Entry("two checksums", refusal{
				want: op.ErrInvalidRequest, upload: with("x-amz-checksum-crc32", "y/Q5Jg==", "x-amz-checksum-crc32c", "4waSgw=="),
			}),
			Entry("an encryption the gateway has no key server for", refusal{
				want: op.ErrInvalidArgument, message: op.EncryptionKeyIDMessage,
				upload: func() *postUpload {
					u := with("X-Amz-Server-Side-Encryption", "aws:kms")()
					u.op.Secure = func(*op.Request) bool { return true }
					return u
				},
			}),
			Entry("a full quota", refusal{
				want: op.ErrQuotaExceeded, upload: with(),
				change: func(rec *op.BucketRecord) {
					rec.Info.Quota = meta.Quota{Enabled: true, MaxSize: 100, MaxObjects: -1}
				},
			}),
			// The store checks the file's own length, which fits.
			Entry("a request longer than the quota has room for, whose file is not", refusal{
				want: op.ErrQuotaExceeded,
				upload: func() *postUpload {
					u := signedBy("alice", "data")
					u.r.ContentLength = 5000
					return u
				},
				change: func(rec *op.BucketRecord) {
					rec.Info.Quota = meta.Quota{Enabled: true, MaxSize: 8500, MaxObjects: -1}
				},
			}),
			Entry("a storage class the zone lacks", refusal{
				want: op.ErrInvalidArgument, message: "The storage class you specified is not valid", upload: with("x-amz-storage-class", "COLD"),
			}),
			Entry("public-read under a block of public ACLs", refusal{want: op.ErrAccessDenied, change: block, upload: public("public-read")}),
			Entry("public-read-write under it", refusal{want: op.ErrAccessDenied, change: block, upload: public("public-read-write")}),
			Entry("authenticated-read under it", refusal{want: op.ErrAccessDenied, change: block, upload: public("authenticated-read")}),
			Entry("a requester the bucket does not let write, whatever else is wrong", refusal{
				want: op.ErrAccessDenied, upload: func() *postUpload {
					u := with("x-amz-storage-class", "COLD")()
					u.signer = postUser("bob")
					return u
				},
			}),
		)
	})

	It("is NoSuchBucket for a missing bucket, its form unread", func(ctx SpecContext) {
		s := newPostSite(ctx, nil)
		u := signedBy("alice", "data")
		u.r.Bucket = "missing"
		u.op.Form = func(context.Context) (*op.PostForm, error) {
			Fail("the form was read")
			return nil, nil
		}
		Expect(s.send(ctx, u)).To(MatchError(op.ErrNoSuchBucket))
	})

	It("refuses a form its bucket's tag denies, as it refuses a PutObject", func(ctx SpecContext) {
		var set tags.Set
		Expect(set.Add("frozen", "true", tags.MaxBucketTags)).To(Succeed())
		s := newPostSite(ctx, func(rec *op.BucketRecord) {
			rec.Attrs[tags.Attr] = encodedTags(set)
			rec.Attrs[op.AttrIAMPolicy] = []byte(`{"Version": "2012-10-17", "Statement": [{"Effect": "Deny", "Principal": "*",` +
				` "Action": "s3:PutObject", "Resource": "arn:aws:s3:::plain/*", "Condition": {"StringEquals": {"s3:ResourceTag/frozen": "true"}}}]}`)
		})
		Expect(s.send(ctx, signedBy("alice", "data"))).To(MatchError(op.ErrAccessDenied))
		Expect(s.versions(ctx)).To(BeEmpty())
	})

	// The store's own check takes the file's length, which fits (WP-58 is the
	// quota that is full).
	It("holds a system user's request to no quota", func(ctx SpecContext) {
		s := newPostSite(ctx, func(rec *op.BucketRecord) {
			rec.Info.Quota = meta.Quota{Enabled: true, MaxSize: 4500, MaxObjects: -1}
		})
		u := signedBy("alice", "data")
		u.signer.System, u.r.ContentLength = true, 5000
		Expect(s.send(ctx, u)).To(Succeed())
		Expect(s.data(ctx, s.stat(ctx, "k"))).To(Equal("data"))
	})

	It("takes no more memory for a file than the request's length", func(ctx SpecContext) {
		s := newPostSite(ctx, nil)
		var room int
		var held int64
		u := signedBy("alice", "").holding(seen{strings.NewReader("data"), func(n int) {
			room, held = max(room, n), max(held, s.store.MemoryBudgetStats().HoldHeld)
		}}, nil)
		Expect(s.send(ctx, u)).To(Succeed())
		Expect(room).To(BeNumerically("<=", u.r.ContentLength))
		Expect(held).To(BeNumerically("~", u.r.ContentLength, 512))
		Expect(s.data(ctx, s.stat(ctx, "k"))).To(Equal("data"))
	})

	// A request's length is above its file's, so only a wrong one is below it.
	DescribeTable("stores a file longer than the length its buffers are sized by whole",
		func(ctx SpecContext, compressed bool) {
			site := cephsite.Stage(ctx, cephsite.Config{})
			if compressed {
				site.EditZone("default", func(p *meta.ZoneParams) {
					classes, zlib := p.PlacementPools["default-placement"].StorageClasses, "zlib"
					class := classes[meta.StorageClassStandard]
					class.CompressionType = &zlib
					classes[meta.StorageClassStandard] = class
				})
			}
			store, err := site.Open(ctx, nil, driver.Options{})
			Expect(err).NotTo(HaveOccurred())
			s := postSiteOn(store, nil)
			data := strings.Repeat("0123456789abcdef", 9<<16) + "tail" // over two stripes
			u := signedBy("alice", data)
			u.r.ContentLength = 100
			u.r.Header.Set("x-amz-checksum-algorithm", "CRC64NVME")
			Expect(s.send(ctx, u)).To(Succeed())
			st := s.stat(ctx, "k")
			Expect(st.Compression != nil).To(Equal(compressed))
			Expect(s.data(ctx, st)).To(Equal(data))
			sum := md5.Sum([]byte(data)) //nolint:gosec // an ETag is an MD5
			Expect(st.ETag).To(Equal(hex.EncodeToString(sum[:])))
		},
		Entry("as it is", false),
		Entry("compressed", true),
	)

	It("holds none of the fields it has judged while the file arrives, but those of its response", func(ctx SpecContext) {
		const pad, bound = 4 << 20, 2 << 20
		s := newPostSite(ctx, nil)
		var before, during uint64
		u := signedBy("alice", "", anyValue("acl"), anyValue("tagging"), anyValue("x-amz-storage-class"), anyValue("success_action_status")).
			holding(seen{strings.NewReader("data"), func(int) {
				if during == 0 {
					during = s.liveHeap()
				}
			}}, nil)
		form := u.op.Form
		u.op.Form = func(ctx context.Context) (*op.PostForm, error) {
			f, err := form(ctx)
			fields := f.Fields
			// The fields are made as they are read, so that the op alone holds them.
			f.Fields = func(yield func(string, string) bool) {
				for name, value := range fields {
					if name != "key" && !yield(name, value) {
						return
					}
				}
				space := strings.Repeat(" ", pad)
				for name, value := range map[string]string{
					"key": "k", "acl": canned, "x-amz-storage-class": "STANDARD", "success_action_status": "201",
					"tagging": tagging, "x-ignore-a": "a", "x-amz-checksum-crc32": "rfPzYw==",
				} {
					if !yield(name, space+value) {
						return
					}
				}
			}
			return f, err
		}
		before = s.liveHeap()
		Expect(s.send(ctx, u)).To(Succeed())
		Expect(during).To(BeNumerically("<", before+bound), "the live heap grew from %d to %d bytes", before, during)
		status, ok := u.op.Field("success_action_status")
		Expect(ok).To(BeTrue())
		Expect(status).To(Equal("201"))
		st := s.stat(ctx, "k")
		Expect(st.Attrs).To(HaveKey(tags.Attr))
		Expect(s.data(ctx, st)).To(Equal("data"))
	})

	// 256 MiB is 64 of the 4 MiB stripes the store writes and 16 times what a
	// gateway has under way of one upload (rgw_put_obj_min_window_size), so a
	// file held whole, or a window that grows, is many times the bound.
	It("holds no more of a large file than it has under way", func(ctx SpecContext) {
		const size, bound = 256 << 20, 64 << 20
		s := newPostSite(ctx, nil)
		var most uint64
		before := s.liveHeap()
		file := &generated{size: size, step: 16 << 20, sum: md5.New(), each: func() { most = max(most, s.liveHeap()) }} //nolint:gosec // an ETag is an MD5
		u := signedBy("alice", "", `["content-length-range", 0, 268435456]`).holding(file, nil)
		u.r.ContentLength = size
		u.r.Env.Conf = cephconf.NewOptions(cephconf.MapGetter{"rgw_max_put_size": "5368709120"})
		u.r.Header.Set("x-amz-checksum-algorithm", "CRC32C")
		start := time.Now()
		Expect(s.send(ctx, u)).To(Succeed())
		AddReportEntry("large file", "stored in "+time.Since(start).String())
		Expect(u.op.ETag).To(Equal(hex.EncodeToString(file.sum.Sum(nil))))
		Expect(s.stat(ctx, "k").Size).To(BeEquivalentTo(size))
		Expect(most).To(BeNumerically("<", before+bound), "the live heap grew from %d to %d bytes", before, most)
		AddReportEntry("live heap", most-min(before, most))
	}, SpecTimeout(time.Minute))
})
