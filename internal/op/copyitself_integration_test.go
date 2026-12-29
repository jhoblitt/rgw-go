//go:build integration

package op_test

import (
	"context"
	"fmt"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jhoblitt/rgw-go/internal/acl"
	"github.com/jhoblitt/rgw-go/internal/authz"
	"github.com/jhoblitt/rgw-go/internal/driver"
	"github.com/jhoblitt/rgw-go/internal/meta"
	"github.com/jhoblitt/rgw-go/internal/op"
	"github.com/jhoblitt/rgw-go/internal/radosclient"
	"github.com/jhoblitt/rgw-go/internal/tags"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephsite"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephtap"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephtest"
)

// beforeRead is a store of objects that runs fn before the round'th read of a
// source.
type beforeRead struct {
	op.ObjectStore
	round int
	fn    func()
}

func (b *beforeRead) PrefetchObject(ctx context.Context, rec *op.BucketRecord, key meta.ObjKey) (*op.ObjectState, error) {
	if b.round--; b.round == 0 {
		b.fn()
	}
	return b.ObjectStore.PrefetchObject(ctx, rec, key)
}

// readsNoAttrs takes a read of an object's data alone.
func readsNoAttrs(o cephtap.Op) bool {
	return !slices.ContainsFunc(o.Steps(), func(s radosclient.Step) bool { _, ok := s.(*radosclient.GetXattrsStep); return ok })
}

// A copy of a key onto itself lands only on the head it read, and begins again
// from the source as it is when that head has changed. In these specs another
// gateway's request runs just before the copy's head write of one or more
// rounds.
var _ = Describe("a CopyObject of a key onto itself whose source changes while it runs", cephtest.CheckCluster, func() {
	const newMeta = meta.AttrMetaPrefix + "new"
	var (
		f     *writeFixture
		other *cephsite.Gateway
		lent  *lender
		its   tags.Set
	)
	const big = 4<<20 + 1 // more than a head holds
	oldTags := func() map[string][]byte { return map[string][]byte{tags.Attr: encodeTags(its)} }
	BeforeEach(func(ctx SpecContext) {
		f = newWriteSite(ctx)
		other = f.rival(ctx)
		lent = &lender{ObjectStore: f.store}
		f.env.Objects = lent
		its = tags.Set{}
		Expect(its.Add("its", "own", tags.MaxObjectTags)).To(Succeed())
	})
	// itself is alice's copy of k onto itself that replaces the metadata.
	itself := func(instance string) *op.CopyObject {
		o := f.copyOf("k")
		o.SrcKey.Instance = instance
		o.Replace, o.Attrs = true, map[string][]byte{newMeta: []byte("1\x00")}
		return o
	}
	// loses runs o with win just before the head writes of its first n rounds.
	loses := func(ctx context.Context, o *op.CopyObject, r *op.Request, n int, win func(ctx context.Context, round int)) error {
		GinkgoHelper()
		round, head := 0, f.headOf(meta.ObjKey{Name: "k"})
		f.loseRaces(n, head, func(ctx context.Context) { round++; win(ctx, round) })
		err := op.Run(ctx, o, r)
		sent := f.answers(head)
		Expect(len(sent)).To(BeNumerically(">=", n), "head writes sent")
		for _, answer := range sent[:n] {
			Expect(answer).To(HaveOccurred(), "a head write over what the other gateway stored")
		}
		return err
	}
	body := func(round int) string { return fmt.Sprint("another client's ", round) }
	puts := func(ctx context.Context, data string, attrs map[string][]byte) {
		GinkgoHelper()
		if attrs[meta.AttrACL] == nil {
			attrs[meta.AttrACL] = f.aliceACL
		}
		Expect(other.PutObject(ctx, f.rec, meta.ObjKey{Name: "k"}, strings.NewReader(data), op.PutParams{
			Size: int64(len(data)), Attrs: attrs, Mtime: time.Now(),
		})).Error().NotTo(HaveOccurred())
	}
	putsRound := func(ctx context.Context, round int) { puts(ctx, body(round), map[string][]byte{}) }
	tagSet := func(round int) []byte {
		GinkgoHelper()
		var s tags.Set
		Expect(s.Add("round", strconv.Itoa(round), tags.MaxObjectTags)).To(Succeed())
		return encodeTags(s)
	}
	tagsRound := func(ctx context.Context, round int) {
		f.setHeadAttrs(ctx, other, "k", map[string][]byte{tags.Attr: tagSet(round)})
	}
	stored := func(ctx context.Context) (string, *op.ObjectState) {
		GinkgoHelper()
		st := f.stat(ctx, "k")
		if !st.Exists {
			return "", st
		}
		sink := &captureSink{}
		Expect(f.store.ReadObject(ctx, st, op.ByteRange{Length: st.Size}, sink)).To(Succeed())
		return sink.body.String(), st
	}

	// allow is all bob may do with plain's objects, by its policy.
	const allow = `{"Effect":"Allow","Principal":{"AWS":"arn:aws:iam:::user/bob"},"Action":"s3:*","Resource":"arn:aws:s3:::plain/*"}`
	policyOf := func(statements ...string) map[string][]byte {
		return map[string][]byte{op.AttrIAMPolicy: []byte(`{"Version":"2012-10-17","Statement":[` + strings.Join(statements, ",") + `]}`)}
	}

	for _, source := range []struct {
		name     string
		size     int
		instance string
	}{
		{"a short object", 5, ""},
		{"an object with a tail", big, ""},
		{"a short object named versionId=null", 5, meta.NullInstance},
		{"an object with a tail named versionId=null", big, meta.NullInstance},
	} {
		for n := 1; n <= 3; n++ {
			It(fmt.Sprintf("keeps the tags set before %d of its head writes: %s", n, source.name), func(ctx SpecContext) {
				f.putAttrs(ctx, "k", string(payload(source.size)), oldTags())
				o := itself(source.instance)
				err := loses(ctx, o, f.req(http.MethodPut, "plain", "k"), n, tagsRound)
				data, st := stored(ctx)
				Expect(md5Hex([]byte(data))).To(Equal(md5Hex(payload(source.size))), "the data stays")
				Expect(st.Attrs).To(HaveKeyWithValue(tags.Attr, tagSet(n)), "the tags last answered 200")
				if n == 3 {
					Expect(err).To(MatchError(op.ErrInternalError))
					Expect(op.AsError(err)).To(Equal(op.ErrInternalError))
					Expect(st.Attrs).NotTo(HaveKey(newMeta))
				} else {
					Expect(err).NotTo(HaveOccurred())
					Expect(st.Attrs).To(HaveKeyWithValue(newMeta, []byte("1\x00")))
					Expect(o.Tags).To(Equal(tagSet(n)))
				}
				Expect(lent.lent()).To(Equal(min(n, 2)+1), "reads of the source")
				Expect(lent.released.Load()).To(BeEquivalentTo(lent.lent()), "heads given back")
			})
			It(fmt.Sprintf("leaves the data put before %d of its head writes: %s", n, source.name), func(ctx SpecContext) {
				f.putAttrs(ctx, "k", string(payload(source.size)), oldTags())
				o := itself(source.instance)
				err := loses(ctx, o, f.req(http.MethodPut, "plain", "k"), n, putsRound)
				data, st := stored(ctx)
				Expect(data).To(Equal(body(n)), "the data last answered 200")
				Expect(st.Attrs).NotTo(HaveKey(tags.Attr), "the tags of the object overwritten")
				if n == 3 {
					Expect(op.AsError(err)).To(Equal(op.ErrInternalError))
					Expect(st.Attrs).NotTo(HaveKey(newMeta))
					return
				}
				Expect(err).NotTo(HaveOccurred())
				Expect(st.Attrs).To(HaveKeyWithValue(newMeta, []byte("1\x00")))
				Expect(o.ETag).To(Equal(md5Hex([]byte(body(n)))))
				Expect(o.OrigSize).To(BeEquivalentTo(len(body(n))))
			})
		}
		It("answers 404 when the object is deleted before its head write: "+source.name, func(ctx SpecContext) {
			f.putAttrs(ctx, "k", string(payload(source.size)), nil)
			err := loses(ctx, itself(source.instance), f.req(http.MethodPut, "plain", "k"), 1, func(ctx context.Context, _ int) {
				Expect(other.DeleteObject(ctx, f.rec, meta.ObjKey{Name: "k"}, op.DeleteParams{})).Error().NotTo(HaveOccurred())
			})
			Expect(op.AsError(err)).To(Equal(op.ErrNoSuchKey))
			Expect(f.stat(ctx, "k").Exists).To(BeFalse())
		})
	}

	// The copy reads the data its first read of the head did not bring, from the
	// head it was told of alone.
	for _, instance := range []string{"", meta.NullInstance} {
		for n := 1; n <= 3; n++ {
			It(fmt.Sprintf("begins again when the object is replaced before %d of its reads of the data, the source's instance %q", n, instance), func(ctx SpecContext) {
				f.putAttrs(ctx, "k", string(payload(big-1)), nil)
				small := f.site().Site.Gateway(ctx, map[string]string{"rgw_max_chunk_size": "1048576"}, driver.Options{})
				f.env.Objects = small
				round := 0
				data := func(round int) string { return strings.Repeat(strconv.Itoa(round), big-1) }
				reads := small.Tap.On(cephtap.Reads, f.at(f.headOf(meta.ObjKey{Name: "k"})), readsNoAttrs).Times(n).
					Before(func(ctx context.Context, _ cephtap.Op) { round++; puts(ctx, data(round), map[string][]byte{}) }).Send()
				err := op.Run(ctx, itself(instance), f.req(http.MethodPut, "plain", "k"))
				Expect(reads.Hits()).To(Equal(n))
				got, st := stored(ctx)
				Expect(md5Hex([]byte(got))).To(Equal(md5Hex([]byte(data(n)))), "the data last answered 200")
				if n == 3 {
					Expect(op.AsError(err)).To(Equal(op.ErrInternalError))
					Expect(st.Attrs).NotTo(HaveKey(newMeta))
					return
				}
				Expect(err).NotTo(HaveOccurred())
				Expect(st.Attrs).To(HaveKeyWithValue(newMeta, []byte("1\x00")))
			})
		}
	}

	It("replaces the tags set meanwhile when the request replaces them", func(ctx SpecContext) {
		f.putAttrs(ctx, "k", "hello", oldTags())
		o := itself("")
		o.ReplaceTags, o.TagSet = true, &its
		Expect(loses(ctx, o, f.req(http.MethodPut, "plain", "k"), 1, tagsRound)).To(Succeed())
		Expect(f.stat(ctx, "k").Attrs).To(HaveKeyWithValue(tags.Attr, encodeTags(its)))
	})
	It("gives back the head of a round before it reads the next", func(ctx SpecContext) {
		f.putAttrs(ctx, "k", "hello", nil)
		Expect(loses(ctx, itself(""), f.req(http.MethodPut, "plain", "k"), 2, tagsRound)).To(Succeed())
		Expect(lent.releasedAtCopy.Load()).To(BeEquivalentTo(2), "as the third round's copy ends")
	})
	It("writes each later round under a tag of its own", func(ctx SpecContext) {
		f.putAttrs(ctx, "k", string(payload(big)), nil)
		copies := &copyTags{ObjectStore: f.store}
		f.env.Objects = copies
		Expect(loses(ctx, itself(""), f.req(http.MethodPut, "plain", "k"), 2, tagsRound)).To(Succeed())
		Expect(copies.tags).To(Equal([]string{writeReqID, "", ""}))
	})

	// Each round judges the source it read, as a request sent by then would.
	Describe("judges the object that replaced it", func() {
		DescribeTable("by the request's conditions",
			func(ctx SpecContext, set func(o *op.CopyObject), win func(ctx context.Context, round int), want error) {
				f.putAttrs(ctx, "k", "hello", nil)
				o := itself("")
				set(o)
				err := loses(ctx, o, f.req(http.MethodPut, "plain", "k"), 1, func(ctx context.Context, round int) { win(ctx, round) })
				if want == nil {
					Expect(err).NotTo(HaveOccurred())
					Expect(f.stat(ctx, "k").Attrs).To(HaveKey(newMeta))
					return
				}
				Expect(op.AsError(err)).To(Equal(want))
				Expect(f.stat(ctx, "k").Attrs).NotTo(HaveKey(newMeta))
			},
			Entry("If-Match naming the ETag a PUT replaced: 412",
				func(o *op.CopyObject) { o.IfMatch = new(md5Hex([]byte("hello"))) },
				func(ctx context.Context, round int) { putsRound(ctx, round) }, op.ErrPreconditionFailed),
			Entry("If-Match naming the ETag a tag write left: a copy",
				func(o *op.CopyObject) { o.IfMatch = new(md5Hex([]byte("hello"))) },
				func(ctx context.Context, round int) { tagsRound(ctx, round) }, nil),
			Entry("If-None-Match naming the ETag a PUT stored: 304",
				func(o *op.CopyObject) { o.IfNoneMatch = new(md5Hex([]byte(body(1)))) },
				func(ctx context.Context, round int) { putsRound(ctx, round) }, op.ErrNotModified),
			Entry("If-Unmodified-Since a time a PUT is later than: 412",
				func(o *op.CopyObject) { o.IfUnmodifiedSince = new(smallMtime().Add(time.Hour).Format(http.TimeFormat)) },
				func(ctx context.Context, round int) { putsRound(ctx, round) }, op.ErrPreconditionFailed),
		)
		It("by rgw_max_put_size", func(ctx SpecContext) {
			f.putAttrs(ctx, "k", "hello", nil)
			f.conf["rgw_max_put_size"] = "8"
			Expect(op.AsError(loses(ctx, itself(""), f.req(http.MethodPut, "plain", "k"), 1, putsRound))).To(Equal(op.ErrEntityTooLarge))
		})

		It("by its encryption, before the store is asked for a copy", func(ctx SpecContext) {
			f.putAttrs(ctx, "k", "hello", nil)
			copies := &copyTags{ObjectStore: f.store}
			f.env.Objects = copies
			err := loses(ctx, itself(""), f.req(http.MethodPut, "plain", "k"), 1, func(ctx context.Context, _ int) {
				f.setHeadAttrs(ctx, other, "k", map[string][]byte{meta.AttrCryptMode: []byte("SSE-C-AES256")})
			})
			Expect(op.AsError(err)).To(Equal(op.ErrNotImplemented))
			Expect(copies.tags).To(HaveLen(1), "copies asked of the store")
			Expect(f.stat(ctx, "k").Attrs).NotTo(HaveKey(newMeta))
		})
		It("by the cloud tier it went to", func(ctx SpecContext) {
			f.putAttrs(ctx, "k", "", nil) // the data is in the cloud where the size is 0
			err := loses(ctx, itself(""), f.req(http.MethodPut, "plain", "k"), 1, func(ctx context.Context, _ int) {
				f.tiered("k", meta.TierTypeCloudS3)
				tagsRound(ctx, 1)
			})
			Expect(err).To(MatchError(op.ErrInvalidObjectState))
			Expect(f.stat(ctx, "k").Attrs).NotTo(HaveKey(newMeta))
		})

		// bob may copy k by the bucket's policy, but not what it denies him.
		const deny = `{"Effect":"Deny","Principal":{"AWS":"arn:aws:iam:::user/bob"},"Action":["s3:GetObject","s3:GetObjectVersion"],"Resource":"arn:aws:s3:::plain/*"%s}`
		DescribeTable("by the permissions of the requester",
			func(ctx SpecContext, instance string, admin bool, win func(ctx context.Context), want error) {
				f.env.Authz = authz.New(authz.DefaultConfig(f.store.Release()))
				f.setBucketAttrs(ctx, policyOf(allow, fmt.Sprintf(deny, `,"Condition":{"StringEquals":{"s3:ExistingObjectTag/round":"1"}}`)))
				f.putAttrs(ctx, "k", "hello", oldTags())
				r := f.req(http.MethodPut, "plain", "k")
				r.Identity = f.bob
				r.Identity.Admin = admin
				err := loses(ctx, itself(instance), r, 1, func(ctx context.Context, _ int) { win(ctx) })
				st := f.stat(ctx, "k")
				if want == nil {
					Expect(err).NotTo(HaveOccurred())
					Expect(st.Attrs).To(HaveKey(newMeta))
					return
				}
				Expect(op.AsError(err)).To(Equal(want))
				Expect(st.Attrs).NotTo(HaveKey(newMeta))
			},
			Entry("which allow the new object", "", false, func(ctx context.Context) { putsRound(ctx, 1) }, nil),
			Entry("which its new tags deny", "", false, func(ctx context.Context) { tagsRound(ctx, 1) }, op.ErrAccessDenied),
			Entry("which its new tags deny, named versionId=null", meta.NullInstance, false, func(ctx context.Context) { tagsRound(ctx, 1) }, op.ErrAccessDenied),
			Entry("which its new tags deny any but an admin", "", true, func(ctx context.Context) { tagsRound(ctx, 1) }, nil),
			Entry("which a policy set before the new object denies", "", false, func(ctx context.Context) {
				f.setBucketAttrs(ctx, policyOf(allow, fmt.Sprintf(deny, "")))
				putsRound(ctx, 1)
			}, op.ErrAccessDenied),
			Entry("which do not let it learn that the object is gone", "", false, func(ctx context.Context) {
				Expect(other.DeleteObject(ctx, f.rec, meta.ObjKey{Name: "k"}, op.DeleteParams{})).Error().NotTo(HaveOccurred())
			}, op.ErrAccessDenied),
			Entry("which may have changed with the requester's record", "", false, func(ctx context.Context) {
				bob := *f.bob.User
				bob.DisplayName = "Robert"
				f.store.AddUser(bob)
				putsRound(ctx, 1)
			}, op.ErrSlowDown),
		)
	})

	// The source and the destination are one bucket, so a later round judges the
	// write by the record it judges the read by.
	Describe("judges the write by the bucket as it is then", func() {
		const deny = `{"Effect":"Deny","Principal":{"AWS":"arn:aws:iam:::user/bob"},"Action":"%s","Resource":"arn:aws:s3:::plain/*"}`
		DescribeTable("its policy",
			func(ctx SpecContext, action string, admin bool, want error) {
				f.env.Authz = authz.New(authz.DefaultConfig(f.store.Release()))
				f.setBucketAttrs(ctx, policyOf(allow))
				f.putAttrs(ctx, "k", "hello", oldTags())
				r := f.req(http.MethodPut, "plain", "k")
				r.Identity = f.bob
				r.Identity.Admin = admin
				r.Header.Set("X-Amz-Tagging", "its=own")
				o := itself("")
				o.ReplaceTags, o.TagSet = true, &its
				err := loses(ctx, o, r, 1, func(ctx context.Context, _ int) {
					f.setBucketAttrs(ctx, policyOf(allow, fmt.Sprintf(deny, action)))
					tagsRound(ctx, 1)
				})
				st := f.stat(ctx, "k")
				if want == nil {
					Expect(err).NotTo(HaveOccurred())
					Expect(st.Attrs).To(HaveKey(newMeta))
					return
				}
				Expect(op.AsError(err)).To(Equal(want))
				Expect(st.Attrs).NotTo(HaveKey(newMeta))
				Expect(st.Attrs).To(HaveKeyWithValue(tags.Attr, tagSet(1)))
			},
			Entry("which denies s3:PutObject alone", "s3:PutObject", false, op.ErrAccessDenied),
			Entry("which denies s3:PutObject alone, to an admin", "s3:PutObject", true, nil),
			Entry("which denies the tags of the request", "s3:PutObjectTagging", false, op.ErrAccessDenied),
			Entry("which denies what the copy does not do", "s3:DeleteObject", false, nil),
		)
		DescribeTable("its policy, on the tags the source has by then",
			func(ctx SpecContext, instance, action, cond string, admin bool, want error) {
				f.env.Authz = authz.New(authz.DefaultConfig(f.store.Release()))
				f.setBucketAttrs(ctx, policyOf(allow, strings.TrimSuffix(fmt.Sprintf(deny, action), "}")+cond+"}"))
				f.putAttrs(ctx, "k", "hello", nil)
				r := f.req(http.MethodPut, "plain", "k")
				r.Identity = f.bob
				r.Identity.Admin = admin
				err := loses(ctx, itself(instance), r, 1, tagsRound)
				st := f.stat(ctx, "k")
				if want == nil {
					Expect(err).NotTo(HaveOccurred())
					Expect(st.Attrs).To(HaveKey(newMeta))
					return
				}
				Expect(op.AsError(err)).To(Equal(want))
				Expect(st.Attrs).NotTo(HaveKey(newMeta))
			},
			Entry("which it denies", "", "s3:PutObject", `,"Condition":{"StringEquals":{"s3:RequestObjectTag/round":"1"}}`, false, op.ErrAccessDenied),
			Entry("which it denies, named versionId=null", meta.NullInstance, "s3:PutObject",
				`,"Condition":{"StringEquals":{"s3:RequestObjectTag/round":"1"}}`, false, op.ErrAccessDenied),
			Entry("which it denies any but an admin", "", "s3:PutObject", `,"Condition":{"StringEquals":{"s3:RequestObjectTag/round":"1"}}`, true, nil),
			Entry("which it does not name", "", "s3:PutObject", `,"Condition":{"StringEquals":{"s3:RequestObjectTag/round":"2"}}`, false, nil),
			Entry("which the requester may not set", "", "s3:PutObjectTagging", "", false, op.ErrAccessDenied),
		)
		DescribeTable("its settings",
			func(ctx SpecContext, set func(ctx context.Context), want error) {
				f.putAttrs(ctx, "k", "hello", nil)
				o := itself("")
				o.ACL = publicReadOf(f.alice.Owner)
				o.Secure = func(*op.Request) bool { return true }
				err := loses(ctx, o, f.req(http.MethodPut, "plain", "k"), 1, func(ctx context.Context, _ int) {
					set(ctx)
					tagsRound(ctx, 1)
				})
				Expect(err).To(MatchError(want))
				Expect(f.stat(ctx, "k").Attrs).NotTo(HaveKey(newMeta))
			},
			Entry("a block of public ACLs", func(ctx context.Context) {
				f.setBucketAttrs(ctx, map[string][]byte{op.AttrPublicAccess: publicAccessAttr(acl.PublicAccessBlock{BlockPublicACLs: true})})
			}, op.ErrAccessDenied),
			Entry("a quota", func(ctx context.Context) {
				f.rec = editBucket(ctx, other, func(rec *op.BucketRecord) {
					rec.Info.Quota = meta.Quota{Enabled: true, MaxSize: 1, MaxObjects: -1}
				})
			}, op.ErrQuotaExceeded),
			Entry("a default encryption, which rgw-go has no keys for", func(ctx context.Context) {
				f.setBucketAttrs(ctx, map[string][]byte{op.AttrBucketEncryption: encryptionAttr(aesEncryption())})
			}, op.ErrInvalidArgument),
		)
		It("and hands the store that record", func(ctx SpecContext) {
			f.putAttrs(ctx, "k", "hello", nil)
			copies := &copyTags{ObjectStore: f.store}
			f.env.Objects = copies
			const mark = meta.AttrPrefix + "spec"
			Expect(loses(ctx, itself(""), f.req(http.MethodPut, "plain", "k"), 1, func(ctx context.Context, _ int) {
				f.setBucketAttrs(ctx, map[string][]byte{mark: []byte("new")})
				tagsRound(ctx, 1)
			})).To(Succeed())
			Expect(copies.dsts).To(HaveExactElements(
				HaveField("Attrs", Not(HaveKey(mark))), HaveField("Attrs", HaveKeyWithValue(mark, []byte("new")))))
		})
		It("and has the handler build the object's ACL from it", func(ctx SpecContext) {
			f.putAttrs(ctx, "k", "hello", nil)
			r := f.req(http.MethodPut, "plain", "k")
			var seen []string
			o := itself("")
			o.Authorized = func(context.Context, *op.CopyObject) error {
				seen = append(seen, string(r.BucketRec.Attrs[meta.AttrPrefix+"spec"]))
				return nil
			}
			Expect(loses(ctx, o, r, 1, func(ctx context.Context, _ int) {
				f.setBucketAttrs(ctx, map[string][]byte{meta.AttrPrefix + "spec": []byte("new")})
				tagsRound(ctx, 1)
			})).To(Succeed())
			Expect(seen).To(Equal([]string{"", "new"}))
		})
	})

	It("writes nothing into a bucket created again under its name", func(ctx SpecContext) {
		f.putAttrs(ctx, "k", "hello", nil)
		was := f.rec
		err := loses(ctx, itself(""), f.req(http.MethodPut, "plain", "k"), 1, func(ctx context.Context, _ int) {
			Expect(other.DeleteObject(ctx, f.rec, meta.ObjKey{Name: "k"}, op.DeleteParams{})).Error().NotTo(HaveOccurred())
			f.rec = f.recreate(ctx, other)
			putsRound(ctx, 1)
		})
		Expect(op.AsError(err)).To(Equal(op.ErrConcurrentModification))
		Expect(f.rec.Info.Bucket.ID).NotTo(Equal(was.Info.Bucket.ID))
		data, st := stored(ctx)
		Expect(data).To(Equal(body(1)))
		Expect(st.Attrs).NotTo(HaveKey(newMeta))
		f.rec = was
		Expect(f.stat(ctx, "k").Exists).To(BeFalse(), "a head in the bucket removed")
	})

	// What the request read of the bucket at its start decides that the copy
	// writes in place, over the null version. A later round goes by it no more
	// once the bucket, or a lock on that version, says otherwise.
	Describe("when the version it writes over is not to be replaced any more", func() {
		holds := func(ctx context.Context) {
			GinkgoHelper()
			f.setHeadAttrs(ctx, other, "k", map[string][]byte{meta.AttrObjectLegalHold: legalHoldBytes("ON")})
		}
		setsFlags := func(ctx context.Context, flags uint32) {
			GinkgoHelper()
			f.rec = editBucket(ctx, other, func(rec *op.BucketRecord) { rec.Info.Flags = flags })
		}
		nullVersion := func(ctx context.Context) (string, *op.ObjectState) {
			GinkgoHelper()
			st, err := f.store.StatObject(ctx, f.rec, meta.ObjKey{Name: "k", Instance: meta.NullInstance})
			Expect(err).NotTo(HaveOccurred())
			Expect(st.Exists).To(BeTrue(), "the null version")
			sink := &captureSink{}
			Expect(f.store.ReadObject(ctx, st, op.ByteRange{Length: st.Size}, sink)).To(Succeed())
			return sink.body.String(), st
		}
		const versioned, locked = meta.BucketVersioned, meta.BucketVersioned | meta.BucketObjLockEnabled
		// The store refuses the later round's head write too (checkOverwrite).
		// This is the check before it, beginAgain's, which asks the store for no
		// copy.
		It("asks the store for no second copy over a legal hold put on it", func(ctx SpecContext) {
			setsFlags(ctx, locked|meta.BucketVersionsSuspended)
			f.putAttrs(ctx, "k", "hello", nil)
			copies := &copyTags{ObjectStore: f.store}
			f.env.Objects = copies
			err := loses(ctx, itself(""), f.req(http.MethodPut, "plain", "k"), 1, func(ctx context.Context, _ int) { holds(ctx) })
			Expect(op.AsError(err)).To(MatchError(op.ErrAccessDenied))
			Expect(copies.tags).To(HaveLen(1), "copies asked of the store")
		})
		for _, instance := range []string{"", meta.NullInstance} {
			DescribeTable(fmt.Sprintf("leaves it, the source's instance %q", instance),
				func(ctx SpecContext, flags uint32, win func(ctx context.Context), want error) {
					if flags != 0 {
						setsFlags(ctx, flags)
					}
					f.putAttrs(ctx, "k", "hello", nil)
					err := loses(ctx, itself(instance), f.req(http.MethodPut, "plain", "k"), 1, func(ctx context.Context, _ int) { win(ctx) })
					data, st := nullVersion(ctx)
					Expect(data).To(Equal("hello"))
					Expect(st.Attrs).NotTo(HaveKey(newMeta))
					Expect(op.AsError(err)).To(MatchError(want))
				},
				Entry("a legal hold put on it", uint32(locked|meta.BucketVersionsSuspended), holds, op.ErrAccessDenied),
				Entry("object lock enabled on the bucket, and a legal hold put on it", uint32(0), func(ctx context.Context) {
					setsFlags(ctx, uint32(locked))
					holds(ctx)
				}, op.ErrConcurrentModification),
				Entry("versioning enabled on the bucket, and its tags set", uint32(0), func(ctx context.Context) {
					setsFlags(ctx, uint32(versioned))
					tagsRound(ctx, 1)
				}, op.ErrConcurrentModification),
				Entry("versioning enabled on the bucket, and a version put", uint32(0), func(ctx context.Context) {
					setsFlags(ctx, uint32(versioned))
					Expect(other.PutObject(ctx, f.rec, meta.ObjKey{Name: "k", Instance: "v2"}, strings.NewReader("two"), op.PutParams{
						Size: 3, Attrs: map[string][]byte{meta.AttrACL: f.aliceACL},
					})).Error().NotTo(HaveOccurred())
				}, op.ErrConcurrentModification),
			)
		}
	})

	It("reads the bucket's record past the cache of a gateway that missed its change", func(ctx SpecContext) {
		f.putAttrs(ctx, "k", "hello", nil)
		f.env.Buckets = staleGateway(ctx, f.site(), "plain", func(rec *op.BucketRecord) { rec.Info.Flags = meta.BucketVersioned })
		err := loses(ctx, itself(""), f.req(http.MethodPut, "plain", "k"), 1, tagsRound)
		Expect(op.AsError(err)).To(MatchError(op.ErrConcurrentModification))
		Expect(f.stat(ctx, "k").Attrs).NotTo(HaveKey(newMeta))
	})
	It("reads the bucket's record after the head, whose state the record may forbid to write over", func(ctx SpecContext) {
		f.putAttrs(ctx, "k", "hello", nil)
		f.env.Objects = &beforeRead{ObjectStore: f.store, round: 2, fn: func() {
			f.rec = editBucket(ctx, other, func(rec *op.BucketRecord) { rec.Info.Flags = meta.BucketVersioned })
			tagsRound(ctx, 2)
		}}
		err := loses(ctx, itself(""), f.req(http.MethodPut, "plain", "k"), 1, tagsRound)
		Expect(op.AsError(err)).To(MatchError(op.ErrConcurrentModification))
		Expect(f.stat(ctx, "k").Attrs).NotTo(HaveKey(newMeta))
	})

	// On a suspended bucket the null version is the head of a key whose other
	// versions a delete of it brings back.
	Describe("on a bucket whose versioning is suspended", func() {
		BeforeEach(func(ctx SpecContext) {
			f.setBucketFlags(ctx, meta.BucketVersioned)
			f.putObject(ctx, meta.ObjKey{Name: "k", Instance: "v1"}, []byte("one"), map[string][]byte{
				meta.AttrACL: f.aliceACL, meta.AttrObjectLegalHold: legalHoldBytes("ON"),
			})
			f.setBucketFlags(ctx, meta.BucketVersioned|meta.BucketVersionsSuspended)
			f.putAttrs(ctx, "k", "hello", oldTags())
			f.store.Settle(f.rec, meta.ObjKey{Name: "k"})
		})
		deletesNull := func(ctx context.Context, _ int) {
			Expect(other.DeleteObject(ctx, f.rec, meta.ObjKey{Name: "k", Instance: meta.NullInstance}, op.DeleteParams{})).Error().NotTo(HaveOccurred())
		}
		for _, instance := range []string{"", meta.NullInstance} {
			It(fmt.Sprintf("keeps a PUT and tags, the source's instance %q", instance), func(ctx SpecContext) {
				o := itself(instance)
				Expect(loses(ctx, o, f.req(http.MethodPut, "plain", "k"), 2, func(ctx context.Context, round int) {
					if round == 1 {
						putsRound(ctx, round)
					} else {
						tagsRound(ctx, round)
					}
				})).To(Succeed())
				data, st := stored(ctx)
				Expect(data).To(Equal(body(1)))
				Expect(st.Attrs).To(HaveKeyWithValue(tags.Attr, tagSet(2)))
				Expect(st.Attrs).To(HaveKey(newMeta))
				Expect([]string{o.VersionID, o.SrcVersionID}).To(Equal([]string{meta.NullInstance, meta.NullInstance}))
			})
		}
		It("answers 404 for versionId=null once the null version is deleted, and leaves the version current again", func(ctx SpecContext) {
			err := loses(ctx, itself(meta.NullInstance), f.req(http.MethodPut, "plain", "k"), 1, deletesNull)
			Expect(op.AsError(err)).To(Equal(op.ErrNoSuchKey))
			data, st := stored(ctx)
			Expect(data).To(Equal("one"))
			Expect(st.Key.Instance).To(Equal("v1"))
		})
		It("copies the version a delete of the null version made current, though it is held, as a request sent then does", func(ctx SpecContext) {
			o := itself("")
			Expect(loses(ctx, o, f.req(http.MethodPut, "plain", "k"), 1, deletesNull)).To(Succeed())
			Expect([]string{o.VersionID, o.SrcVersionID}).To(Equal([]string{meta.NullInstance, "v1"}))
			data, st := stored(ctx)
			Expect(data).To(Equal("one"))
			Expect(st.Key.Instance).To(BeEmpty(), "the null version is current")
			Expect(st.Attrs).To(HaveKey(newMeta))
		})
		DescribeTable("judges the write by the version it copies by then",
			func(ctx SpecContext, named string, want error) {
				f.env.Authz = authz.New(authz.DefaultConfig(f.store.Release()))
				f.setBucketAttrs(ctx, policyOf(allow, `{"Effect":"Deny","Principal":"*","Action":"s3:PutObject","Resource":"arn:aws:s3:::plain/*",`+
					`"Condition":{"StringEquals":{"s3:x-amz-copy-source":"plain/k?versionId=`+named+`"}}}`))
				r := f.req(http.MethodPut, "plain", "k")
				r.Identity = f.bob
				r.Header.Set("X-Amz-Copy-Source", "plain/k")
				err := loses(ctx, itself(""), r, 1, deletesNull)
				if want == nil {
					Expect(err).NotTo(HaveOccurred())
					return
				}
				Expect(op.AsError(err)).To(Equal(want))
				_, st := stored(ctx)
				Expect(st.Key.Instance).To(Equal("v1"), "the version current again")
			},
			Entry("which a Deny names", "v1", op.ErrAccessDenied),
			Entry("which it does not", "v2", nil),
		)
	})
})
