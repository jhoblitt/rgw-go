//go:build integration

package op_test

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"
	"sync/atomic"
	"time"
	"unicode/utf8"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jhoblitt/rgw-go/internal/acl"
	"github.com/jhoblitt/rgw-go/internal/denc"
	"github.com/jhoblitt/rgw-go/internal/meta"
	"github.com/jhoblitt/rgw-go/internal/op"
	"github.com/jhoblitt/rgw-go/internal/op/opfakes"
	"github.com/jhoblitt/rgw-go/internal/policy"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephtap"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephtest"
)

var _ = Describe("DeleteObjects", cephtest.CheckCluster, func() {
	var (
		f *writeFixture
		m *multiDelete
	)
	BeforeEach(func(ctx SpecContext) {
		f = newWriteSite(ctx)
		f.put(ctx, "a", []byte("a"))
		m = &multiDelete{}
	})

	It("parses the body read whole, begins once, then hands each key's outcome to Result", func(ctx SpecContext) {
		o := m.op(entriesOf("small", "missing", "", "a"), nil)
		Expect(op.Run(ctx, o, f.multiReq("x"))).To(Succeed())
		Expect(m.events[0]).To(Equal("parse x"))
		Expect(m.events[1]).To(Equal("begin"))
		Expect(m.events[2:]).To(HaveEach("result"))
		Expect(m.statuses).To(BeEmpty())
		Expect(errByKey(m.results)).To(Equal(map[string]error{"small": nil, "missing": nil, "": op.ErrInvalidArgument, "a": nil}))
		for _, res := range m.results {
			Expect(res.DeleteMarker).To(BeFalse(), res.Key.Name)
			Expect(res.MarkerVersionID).To(BeEmpty(), res.Key.Name)
		}
		Expect(f.stat(ctx, "small").Exists).To(BeFalse())
		Expect(f.stat(ctx, "a").Exists).To(BeFalse())
		Expect(f.store.Usage()).To(BeEmpty(), "the handler logs usage, not the op")
	})
	It("never calls Result concurrently while deleting up to rgw_multi_obj_del_max_aio keys at once", func(ctx SpecContext) {
		f.conf["rgw_multi_obj_del_max_aio"] = "4"
		names := make([]string, 8)
		for i := range names {
			names[i] = fmt.Sprintf("k%d", i)
			f.put(ctx, names[i], []byte("v"))
		}
		var inResult, maxInResult atomic.Int32
		o := m.op(entriesOf(names...), nil)
		o.Result = func(res op.DeleteResult) {
			n := inResult.Add(1)
			for {
				cur := maxInResult.Load()
				if n <= cur || maxInResult.CompareAndSwap(cur, n) {
					break
				}
			}
			time.Sleep(5 * time.Millisecond) // holds the call open so an overlap would be seen
			inResult.Add(-1)
			m.mu.Lock()
			m.results = append(m.results, res)
			m.mu.Unlock()
		}
		Expect(op.Run(ctx, o, f.multiReq("x"))).To(Succeed())
		Expect(maxInResult.Load()).To(Equal(int32(1)))
		Expect(m.results).To(HaveLen(8))
	})
	DescribeTable("takes a non-positive rgw_multi_obj_del_max_aio as 1, as std::max<uint32_t>(1, ...) does",
		func(ctx SpecContext, value string) {
			f.conf["rgw_multi_obj_del_max_aio"] = value
			Expect(op.Run(ctx, m.op(entriesOf("small", "a"), nil), f.multiReq("x"))).To(Succeed())
			Expect(m.results).To(HaveLen(2))
		},
		Entry("zero", "0"),
		Entry("one past uint32, which narrows to zero", "4294967296"),
	)
	Describe("a check that fails before the first key goes to Status alone", func() {
		It("refuses more keys than rgw_delete_multi_obj_max_num with Squid's bare MalformedXML", cephtest.On(denc.Squid), func(ctx SpecContext) {
			names := make([]string, 1001)
			for i := range names {
				names[i] = fmt.Sprintf("k%d", i)
			}
			o := m.op(entriesOf(names...), nil)
			err := op.Run(ctx, o, f.multiReq("x"))
			Expect(err).To(MatchError(op.ErrMalformedXML))
			Expect(messageOf(err)).To(BeEmpty())
			Expect(m.statuses).To(ConsistOf(MatchError(op.ErrMalformedXML)))
			Expect(m.events).NotTo(ContainElement("begin"))
		})
		It("refuses them on Tentacle with radosgw's message", cephtest.On(denc.Tentacle), func(ctx SpecContext) {
			f.conf["rgw_delete_multi_obj_max_num"] = "2"
			err := op.Run(ctx, m.op(entriesOf("a", "b", "c"), nil), f.multiReq("x"))
			Expect(err).To(MatchError(op.ErrMalformedXML))
			Expect(messageOf(err)).To(Equal("Object count limit 2 exceeded"))
			Expect(m.events).NotTo(ContainElement("begin"))
		})
		DescribeTable("takes the limit as radosgw's int holds it",
			func(ctx SpecContext, value string, keys int, want error) {
				f.conf["rgw_delete_multi_obj_max_num"] = value
				names := make([]string, keys)
				for i := range names {
					names[i] = fmt.Sprintf("k%d", i)
				}
				err := op.Run(ctx, m.op(entriesOf(names...), nil), f.multiReq("x"))
				if want == nil {
					Expect(err).NotTo(HaveOccurred())
					return
				}
				Expect(err).To(MatchError(want))
			},
			Entry("a negative limit is 1000", "-1", 1000, nil),
			Entry("a negative limit refuses 1001", "-5", 1001, op.ErrMalformedXML),
			Entry("a limit narrowed to zero by the int refuses one key", "4294967296", 1, op.ErrMalformedXML),
		)
		It("sends a Parse error through Status", func(ctx SpecContext) {
			perr := op.ErrMalformedXML.WithMessage("Failed to parse xml input")
			err := op.Run(ctx, m.op(nil, perr), f.multiReq("x"))
			Expect(err).To(MatchError(op.ErrMalformedXML))
			Expect(m.statuses).To(ConsistOf(MatchError(perr)))
			Expect(m.events).NotTo(ContainElement("begin"))
		})
		It("refuses an empty body as InvalidArgument without parsing it", func(ctx SpecContext) {
			err := op.Run(ctx, m.op(entriesOf("a"), nil), f.multiReq(""))
			Expect(err).To(MatchError(op.ErrInvalidArgument))
			Expect(m.parsed).To(BeZero())
			Expect(m.statuses).To(ConsistOf(MatchError(op.ErrInvalidArgument)))
		})
		It("refuses an empty list on Tentacle with radosgw's message", cephtest.On(denc.Tentacle), func(ctx SpecContext) {
			err := op.Run(ctx, m.op(nil, nil), f.multiReq("x"))
			Expect(err).To(MatchError(op.ErrMalformedXML))
			Expect(messageOf(err)).To(Equal("Missing required element Object"))
			Expect(m.statuses).To(HaveLen(1))
			Expect(m.events).NotTo(ContainElement("begin"))
		})
	})
	It("begins and sends no result for an empty list on Squid", cephtest.On(denc.Squid), func(ctx SpecContext) {
		Expect(op.Run(ctx, m.op(nil, nil), f.multiReq("x"))).To(Succeed())
		Expect(m.events).To(Equal([]string{"parse x", "begin"}))
	})
	It("deletes its keys though Begin fails, and calls no Result", SpecTimeout(time.Minute), func(ctx SpecContext) {
		o := m.op(entriesOf("small"), nil)
		o.Begin = func() error { return io.ErrClosedPipe }
		Expect(op.Run(ctx, o, f.multiReq("x"))).To(MatchError(io.ErrClosedPipe))
		Expect(f.stat(ctx, "small").Exists).To(BeFalse())
		Expect(m.results).To(BeEmpty())
	})
	Describe("Init reads the body as read_all_input does, chunked input included", func() {
		It("refuses a request with no Content-Length that is not chunked as MissingContentLength", func(ctx SpecContext) {
			r := f.req(http.MethodPost, "plain", "")
			r.Body, r.ContentLength = failingReader{}, 0
			Expect(op.Run(ctx, m.op(nil, nil), r)).To(MatchError(op.ErrMissingContentLength))
			Expect(m.events).To(BeEmpty())
		})
		It("reads a chunked body to its end, as read_all_input ignores the allow_chunked its caller passes", func(ctx SpecContext) {
			r := f.req(http.MethodPost, "plain", "")
			r.Body, r.ContentLength = strings.NewReader("abc"), -1
			Expect(op.Run(ctx, m.op(entriesOf("a"), nil), r)).To(Succeed())
			Expect(m.events[0]).To(Equal("parse abc"))
		})
		It("refuses a chunked body past read_all_chunked_input's bound as InvalidRange", func(ctx SpecContext) {
			f.conf["rgw_max_put_param_size"] = "4"
			r := f.req(http.MethodPost, "plain", "")
			r.Body, r.ContentLength = strings.NewReader(strings.Repeat("x", 4096)), -1
			Expect(op.Run(ctx, m.op(nil, nil), r)).To(MatchError(op.ErrInvalidRange))
			Expect(m.events).To(BeEmpty())
		})
		It("refuses a Content-Length over rgw_max_put_param_size as InvalidRange unread", func(ctx SpecContext) {
			f.conf["rgw_max_put_param_size"] = "4"
			r := f.multiReq("12345")
			r.Body = failingReader{}
			Expect(op.Run(ctx, m.op(nil, nil), r)).To(MatchError(op.ErrInvalidRange))
			Expect(m.events).To(BeEmpty())
		})
		It("reads a body at rgw_max_put_param_size", func(ctx SpecContext) {
			f.conf["rgw_max_put_param_size"] = "4"
			Expect(op.Run(ctx, m.op(entriesOf("a"), nil), f.multiReq("1234"))).To(Succeed())
			Expect(m.events[0]).To(Equal("parse 1234"))
		})
		It("refuses a missing bucket before the body is touched", func(ctx SpecContext) {
			r := f.multiReq("x")
			r.Bucket, r.Body = "nope", failingReader{}
			Expect(op.Run(ctx, m.op(nil, nil), r)).To(MatchError(op.ErrNoSuchBucket))
			Expect(m.events).To(BeEmpty())
		})
		It("returns the body's verification verdict from its final Read, before parsing", func(ctx SpecContext) {
			r := f.multiReq("xyz")
			r.Body = io.MultiReader(strings.NewReader("xyz"), errReader{op.ErrContentSHA256Mismatch})
			Expect(op.Run(ctx, m.op(entriesOf("small"), nil), r)).To(MatchError(op.ErrContentSHA256Mismatch))
			Expect(m.events).To(BeEmpty())
			Expect(f.stat(ctx, "small").Exists).To(BeTrue())
		})
		It("reads an empty body to its final Read, whose verdict it returns", func(ctx SpecContext) {
			r := f.multiReq("")
			r.Body = errReader{op.ErrContentSHA256Mismatch}
			Expect(op.Run(ctx, m.op(nil, nil), r)).To(MatchError(op.ErrContentSHA256Mismatch))
			Expect(m.events).To(BeEmpty())
		})
		It("answers a body that ends short of its length as RequestTimeout", func(ctx SpecContext) {
			r := f.multiReq("xyz")
			r.Body = io.MultiReader(strings.NewReader("x"), errReader{io.ErrUnexpectedEOF})
			Expect(op.Run(ctx, m.op(nil, nil), r)).To(MatchError(op.ErrRequestTimeout))
		})
	})
	Describe("the request-level check", func() {
		It("refuses a suspended bucket once, marked before the op mask", func(ctx SpecContext) {
			authz := &opfakes.FakeAuthorizer{}
			authz.VerifyBucketReturns(op.BeforeVerify(op.ErrUserSuspended))
			f.env.Authz = authz
			r := f.multiReq("x")
			r.Identity.OpMask = op.OpTypeRead
			err := op.Run(ctx, m.op(entriesOf("small"), nil), r)
			Expect(err).To(MatchError(op.ErrUserSuspended))
			Expect(op.IsBeforeVerify(err)).To(BeTrue())
			Expect(authz.VerifyBucketInCallCount()).To(BeZero())
			Expect(m.events).To(BeEmpty())
		})
		It("passes a refusal that is not marked to the per-key checks", func(ctx SpecContext) {
			authz := &opfakes.FakeAuthorizer{}
			authz.VerifyBucketReturns(op.ErrAccessDenied)
			f.env.Authz = authz
			Expect(op.Run(ctx, m.op(entriesOf("small"), nil), f.multiReq("x"))).To(Succeed())
			Expect(authz.VerifyBucketInCallCount()).To(Equal(1))
			Expect(f.stat(ctx, "small").Exists).To(BeFalse())
		})
	})
	It("refuses a key the authorizer refuses with AccessDenied in its result and deletes the others", func(ctx SpecContext) {
		authz := &opfakes.FakeAuthorizer{}
		authz.VerifyBucketInStub = func(_ context.Context, _ *op.Request, _ policy.Action, _ acl.Permission, _ *op.BucketRecord, key meta.ObjKey) error {
			if key.Name == "small" {
				return op.ErrUserSuspended
			}
			return nil
		}
		f.env.Authz = authz
		Expect(op.Run(ctx, m.op(entriesOf("small", "a"), nil), f.multiReq("x"))).To(Succeed())
		Expect(errByKey(m.results)).To(Equal(map[string]error{"small": op.ErrAccessDenied, "a": nil}))
		Expect(f.stat(ctx, "small").Exists).To(BeTrue())
		Expect(f.stat(ctx, "a").Exists).To(BeFalse())
	})
	DescribeTable("authorizes each key in the request's bucket with the action its version selects",
		func(ctx SpecContext, instance string, want policy.Action) {
			authz := &opfakes.FakeAuthorizer{}
			f.env.Authz = authz
			Expect(op.Run(ctx, m.op([]op.DeleteObjectsEntry{{Key: meta.ObjKey{Name: "small", Instance: instance}}}, nil), f.multiReq("x"))).To(Succeed())
			_, _, a, perm, bucket, key := authz.VerifyBucketInArgsForCall(0)
			Expect(a).To(Equal(want))
			Expect(perm).To(Equal(acl.PermFor(want)))
			Expect(bucket.Info.Bucket.Name).To(Equal("plain"))
			Expect(key).To(Equal(meta.ObjKey{Name: "small", Instance: instance}))
		},
		Entry("no version", "", policy.S3DeleteObject),
		Entry("the null version, which radosgw authorizes as any version", "null", policy.S3DeleteObjectVersion),
	)
	DescribeTable("checks each entry's ETag, Size and LastModifiedTime on both releases",
		func(ctx SpecContext, e op.DeleteObjectsEntry, want error) {
			e.Key = meta.ObjKey{Name: "small"}
			Expect(op.Run(ctx, m.op([]op.DeleteObjectsEntry{e}, nil), f.multiReq("x"))).To(Succeed())
			Expect(m.results).To(HaveLen(1))
			if want != nil {
				Expect(m.results[0].Err).To(MatchError(want))
				Expect(f.stat(ctx, "small").Exists).To(BeTrue())
				return
			}
			Expect(m.results[0].Err).NotTo(HaveOccurred())
			Expect(f.stat(ctx, "small").Exists).To(BeFalse())
		},
		Entry("another ETag on Squid", cephtest.On(denc.Squid), op.DeleteObjectsEntry{IfMatch: new(md5Hex([]byte("other")))}, op.ErrPreconditionFailed),
		Entry("another ETag on Tentacle", cephtest.On(denc.Tentacle), op.DeleteObjectsEntry{IfMatch: new(md5Hex([]byte("other")))}, op.ErrPreconditionFailed),
		Entry("the ETag", op.DeleteObjectsEntry{IfMatch: new(md5Hex(payload(1024)))}, nil),
		Entry("an empty ETag, which no ETag is a prefix of", op.DeleteObjectsEntry{IfMatch: new("")}, op.ErrPreconditionFailed),
		Entry("another size", op.DeleteObjectsEntry{IfMatchSize: new(uint64(1))}, op.ErrPreconditionFailed),
		Entry("another last-modified time",
			op.DeleteObjectsEntry{IfMatchLastModified: smallMtime().Add(time.Second)}, op.ErrPreconditionFailed),
	)
	Describe("on a bucket with MFA delete", func() {
		var sent *cephtap.Log
		BeforeEach(func(ctx SpecContext) {
			f.setBucketFlags(ctx, meta.BucketVersioned|meta.BucketMFAEnabled)
			sent = f.written()
		})
		// versions are name's in plain, a delete marker as "marker".
		versions := func(ctx context.Context, name string) (got []string) {
			GinkgoHelper()
			f.site().Settle(f.rec)
			res, err := f.store.ListObjects(ctx, f.rec, op.ListObjectsParams{Prefix: name, ListVersions: true, MaxKeys: 10})
			Expect(err).NotTo(HaveOccurred())
			for _, e := range res.Entries {
				if e.DeleteMarker {
					got = append(got, "marker")
				} else {
					got = append(got, "null")
				}
			}
			return got
		}
		// run deletes es as id, whose x-amz-mfa verified a device of id's
		// user when verified.
		run := func(ctx context.Context, id op.Identity, verified bool, es ...op.DeleteObjectsEntry) error {
			r := f.multiReq("x")
			r.Identity, r.MFAVerified = id, verified
			return op.Run(ctx, m.op(es, nil), r)
		}
		// version is a request one of whose keys names a version.
		version := func() []op.DeleteObjectsEntry {
			return []op.DeleteObjectsEntry{{Key: meta.ObjKey{Name: "a"}}, {Key: meta.ObjKey{Name: "small", Instance: "null"}}}
		}
		expectRefused := func(err error) {
			GinkgoHelper()
			Expect(err).To(MatchError(op.ErrMFARequired))
			Expect(op.AsError(err).Errno).To(Equal(op.ErrMFARequired.Errno), "ERR_MFA_REQUIRED, which shares AccessDenied and 403 with EACCES")
			Expect(m.statuses).To(ConsistOf(MatchError(op.ErrMFARequired)))
			Expect(m.events).NotTo(ContainElement("begin"))
			Expect(sent.Ops()).To(BeEmpty(), "no key is deleted")
		}

		DescribeTable("refuses a request naming a version without the owner's verified x-amz-mfa before the first key, on both releases",
			func(ctx SpecContext) {
				expectRefused(run(ctx, f.alice, false, version()...))
			},
			Entry("Squid", cephtest.On(denc.Squid)),
			Entry("Tentacle, whose radosgw inverts the check", cephtest.On(denc.Tentacle)),
		)
		DescribeTable("deletes every key of a request naming a version under the owner's verified x-amz-mfa, on both releases",
			func(ctx SpecContext) {
				Expect(run(ctx, f.alice, true, version()...)).To(Succeed())
				Expect(errByKey(m.results)).To(Equal(map[string]error{"a": nil, "small": nil}))
				Expect(versions(ctx, "a")).To(Equal([]string{"marker", "null"}))
				Expect(versions(ctx, "small")).To(BeEmpty())
			},
			Entry("Squid", cephtest.On(denc.Squid)),
			Entry("Tentacle", cephtest.On(denc.Tentacle)),
		)
		It("deletes keys without versions unverified", func(ctx SpecContext) {
			es := []op.DeleteObjectsEntry{{Key: meta.ObjKey{Name: "small"}}, {Key: meta.ObjKey{Name: "a", Instance: ""}}}
			Expect(run(ctx, f.alice, false, es...)).To(Succeed())
			Expect(errByKey(m.results)).To(Equal(map[string]error{"small": nil, "a": nil}))
		})
		It("counts no requester's code but the owner's, even one each key's permission lets delete", func(ctx SpecContext) {
			f.env.Authz = &opfakes.FakeAuthorizer{}
			expectRefused(run(ctx, f.bob, true, version()...))
		})
		It("refuses an admin too, the check being the request's own and no permission op.Run overrides", func(ctx SpecContext) {
			admin := f.bob
			admin.Admin = true
			expectRefused(run(ctx, admin, false, version()...))
		})
		// S3's DeleteObjects reference: "If you provide an invalid token,
		// whether there are versioned keys in the request or not, the entire
		// Multi-Object Delete request will fail."
		Describe("an x-amz-mfa present", func() {
			noVersion := func() []op.DeleteObjectsEntry { return entriesOf("small", "a") }
			// sendMFA deletes es as id with the header present, its code
			// verifying a device of id's user when verified.
			sendMFA := func(ctx context.Context, id op.Identity, verified bool, es ...op.DeleteObjectsEntry) error {
				r := f.multiReq("x")
				r.Identity, r.MFAPresent, r.MFAVerified = id, true, verified
				return op.Run(ctx, m.op(es, nil), r)
			}
			DescribeTable("refuses the whole request when it does not verify the owner's device, though no key names a version",
				func(ctx SpecContext) {
					expectRefused(sendMFA(ctx, f.alice, false, noVersion()...))
				},
				Entry("Squid", cephtest.On(denc.Squid)),
				Entry("Tentacle", cephtest.On(denc.Tentacle)),
			)
			It("refuses another requester's own verified code, though no key names a version", func(ctx SpecContext) {
				f.env.Authz = &opfakes.FakeAuthorizer{}
				expectRefused(sendMFA(ctx, f.bob, true, noVersion()...))
			})
			It("deletes every key under the owner's verified code", func(ctx SpecContext) {
				Expect(sendMFA(ctx, f.alice, true, append(noVersion(), version()...)...)).To(Succeed())
				Expect(m.results).To(HaveLen(4))
				Expect(versions(ctx, "a")).To(ContainElements("marker", "null"))
				Expect(versions(ctx, "small")).To(Equal([]string{"marker"}))
			})
			It("changes nothing on a bucket without MFA delete", func(ctx SpecContext) {
				editBucket(ctx, f.store, func(rec *op.BucketRecord) { rec.Info.Flags = meta.BucketVersioned })
				Expect(sendMFA(ctx, f.alice, false, append(noVersion(), version()...)...)).To(Succeed())
				Expect(m.results).To(HaveLen(4))
				Expect(versions(ctx, "a")).To(ContainElements("marker", "null"))
				Expect(versions(ctx, "small")).To(Equal([]string{"marker"}))
			})
		})
	})
	It("deletes a key naming a version on a bucket whose versioning was never enabled", func(ctx SpecContext) {
		Expect(op.Run(ctx, m.op([]op.DeleteObjectsEntry{{Key: meta.ObjKey{Name: "small", Instance: "v1"}}}, nil), f.multiReq("x"))).To(Succeed())
		Expect(errByKey(m.results)).To(Equal(map[string]error{"small": nil}))
		Expect(f.stat(ctx, "small").Exists).To(BeTrue(), "the version named is not there, and nothing else is deleted")
	})

	// watch has f's requests delete through a deleteWatch.
	watch := func() *deleteWatch {
		w := &deleteWatch{ObjectStore: f.store}
		f.env.Objects = w
		return w
	}
	// answered is what the store said to its one delete of key.
	answered := func(w *deleteWatch, key meta.ObjKey) error {
		GinkgoHelper()
		var errs []error
		for _, r := range w.removed() {
			if r.key == key {
				errs = append(errs, r.err)
			}
		}
		Expect(errs).To(HaveLen(1), "the deletes of %v", key)
		return errs[0]
	}
	// unreadable has every read of an object whose name holds part refused with
	// EIO.
	unreadable := func(part string) {
		GinkgoHelper()
		f.site().Site.On(cephtap.Reads, func(o cephtap.Op) bool { return strings.Contains(o.OID, part) }).Every().Refuse(cephtap.EIO)
	}
	// fill stores each of names in plain.
	fill := func(ctx context.Context, names ...string) {
		GinkgoHelper()
		atOnce(names, func(name string) { f.put(ctx, name, []byte("v")) })
	}

	It("keeps at most rgw_multi_obj_del_max_aio deletes in flight", func(ctx SpecContext) {
		f.conf["rgw_multi_obj_del_max_aio"] = "3"
		names := []string{"k0", "k1", "k2", "k3", "k4", "k5", "k6", "k7"}
		fill(ctx, names...)
		w, looked := watch(), make(chan struct{})
		begun := func() int { return len(w.started()) }
		// The first three stay in flight until the first has seen no fourth come.
		w.beforeRemoval = func(_ context.Context, n int) {
			defer GinkgoRecover()
			switch {
			case n == 0:
				defer close(looked)
				Eventually(begun).WithTimeout(10 * time.Second).Should(BeNumerically(">=", 3))
				Consistently(begun).WithTimeout(50 * time.Millisecond).Should(Equal(3))
			case n < 3:
				<-looked
			}
		}
		Expect(op.Run(ctx, m.op(entriesOf(names...), nil), f.multiReq("x"))).To(Succeed())
		Expect(w.removed()).To(HaveLen(8))
		Expect(w.overlap()).To(Equal(3))
	})
	It("reports a lost race and any other failure as that key's error", func(ctx SpecContext) {
		fill(ctx, "race", "boom")
		other := f.rival(ctx)
		f.loseRaces(1, f.headOf(meta.ObjKey{Name: "race"}), func(ctx context.Context) {
			f.setHeadAttrs(ctx, other, "race", map[string][]byte{meta.AttrPrefix + "x-amz-meta-a": []byte("b")})
		})
		unreadable("boom")
		w := watch()
		Expect(op.Run(ctx, m.op(entriesOf("race", "gone", "boom"), nil), f.multiReq("x"))).To(Succeed())
		Expect(f.answers(f.headOf(meta.ObjKey{Name: "race"}))).To(HaveExactElements(lost))
		got := errByKey(m.results)
		Expect(got["race"]).To(MatchError(op.ErrConcurrentModification))
		Expect(answered(w, meta.ObjKey{Name: "gone"})).To(MatchError(op.ErrNoSuchKey))
		Expect(got["gone"]).NotTo(HaveOccurred())
		Expect(got["boom"]).To(MatchError(ContainSubstring("input/output error")))
		Expect(got["boom"]).To(BeIdenticalTo(answered(w, meta.ObjKey{Name: "boom"})))
	})
	// The response names a failed key's code alone, so the log is where its
	// cause goes: at the level WriteError logs a request's failure at, for at
	// most a bounded number of keys a request, with what the client sent
	// bounded too.
	Describe("the log of the keys it reports failed", func() {
		const (
			keyMsg     = "multi-object delete failed for a key"
			summaryMsg = "multi-object delete failed for some keys"
		)
		// unremovable has every removal of a version refused with EIO at the
		// index, which the store passes on as no S3 error.
		unremovable := func() {
			GinkgoHelper()
			f.site().Site.On(cephtap.Calls("bucket_unlink_instance")).Every().Refuse(cephtap.EIO)
		}
		// records is the JSON records logs holds whose message is msg.
		records := func(logs fmt.Stringer, msg string) []map[string]any {
			GinkgoHelper()
			var out []map[string]any
			for line := range strings.Lines(logs.String()) {
				var rec map[string]any
				Expect(json.Unmarshal([]byte(line), &rec)).To(Succeed(), "%q", line)
				if rec["msg"] == msg {
					out = append(out, rec)
				}
			}
			return out
		}

		It("names the bucket, the key, its version, the code and the cause of each, and counts them by code", func(ctx SpecContext) {
			fill(ctx, "stale", "fine")
			f.setBucketFlags(ctx, meta.BucketVersioned)
			f.putVersion(ctx, "boom", "v1", "one")
			unremovable()
			es := entriesOf("boom", "stale", "gone", "fine", "")
			es[0].Key.Instance, es[2].Key.Instance = "v1", "v9"
			es[1].IfMatch = new("other")
			w, logs := watch(), captureDebugLogs()
			Expect(op.Run(ctx, m.op(es, nil), f.multiReq("x"))).To(Succeed())
			cause := answered(w, es[0].Key).Error()
			Expect(cause).To(ContainSubstring("input/output error"))
			Expect(answered(w, es[2].Key)).To(MatchError(op.ErrNoSuchKey))
			Expect(records(logs, keyMsg)).To(ConsistOf(
				SatisfyAll(
					HaveKeyWithValue("level", "ERROR"),
					HaveKeyWithValue("bucket", "plain"),
					HaveKeyWithValue("key", "boom"),
					HaveKeyWithValue("key_len", BeEquivalentTo(4)),
					HaveKeyWithValue("instance", "v1"),
					HaveKeyWithValue("code", "InternalError"),
					HaveKeyWithValue("error", cause),
					HaveKeyWithValue("error_len", BeEquivalentTo(len(cause))),
				),
				SatisfyAll(
					HaveKeyWithValue("level", "DEBUG"),
					HaveKeyWithValue("key", "stale"),
					HaveKeyWithValue("instance", ""),
					HaveKeyWithValue("code", "PreconditionFailed"),
					HaveKeyWithValue("error", answered(w, es[1].Key).Error()),
				),
				SatisfyAll(
					HaveKeyWithValue("level", "DEBUG"),
					HaveKeyWithValue("key", ""),
					HaveKeyWithValue("code", "InvalidArgument"),
				),
			), "a key answered Deleted logs nothing")
			Expect(records(logs, summaryMsg)).To(ConsistOf(SatisfyAll(
				HaveKeyWithValue("level", "ERROR"),
				HaveKeyWithValue("bucket", "plain"),
				HaveKeyWithValue("failed_by_code", Equal(map[string]any{
					"InternalError": float64(1), "PreconditionFailed": float64(1), "InvalidArgument": float64(1),
				})),
			)))
		})

		It("logs at most the first few InternalErrors and UnknownErrors of a request at error level and the rest at debug", func(ctx SpecContext) {
			f.setBucketFlags(ctx, meta.BucketVersioned)
			// Neither code's failures fill the error lines alone.
			const each = op.MaxKeyErrorLogsForTest - 1
			var names []string
			var es []op.DeleteObjectsEntry
			for i := range each {
				name := fmt.Sprintf("boom-%d", i)
				names = append(names, name)
				es = append(es, op.DeleteObjectsEntry{Key: meta.ObjKey{Name: name, Instance: "v1"}},
					op.DeleteObjectsEntry{Key: meta.ObjKey{Name: fmt.Sprintf("unknown-%d", i)}})
			}
			atOnce(names, func(name string) { f.putVersion(ctx, name, "v1", "one") })
			unremovable()
			unreadable("unknown-")
			logs := captureDebugLogs()
			Expect(op.Run(ctx, m.op(es, nil), f.multiReq("x"))).To(Succeed())
			levels := map[string]int{}
			for _, rec := range records(logs, keyMsg) {
				levels[fmt.Sprint(rec["level"])]++
			}
			Expect(levels).To(Equal(map[string]int{"ERROR": op.MaxKeyErrorLogsForTest, "DEBUG": 2*each - op.MaxKeyErrorLogsForTest}),
				"every failed key logged once, the first of them at error level")
			Expect(records(logs, summaryMsg)).To(ConsistOf(SatisfyAll(
				HaveKeyWithValue("level", "ERROR"),
				HaveKeyWithValue("failed_by_code", HaveLen(2)),
				HaveKeyWithValue("failed_by_code", HaveKeyWithValue("InternalError", BeEquivalentTo(each))),
				HaveKeyWithValue("failed_by_code", HaveKeyWithValue("UnknownError", BeEquivalentTo(each))),
			)))
		})

		It("logs the summary at debug when no key failed with an InternalError or UnknownError", func(ctx SpecContext) {
			es := entriesOf("a", "small")
			es[0].IfMatch, es[1].IfMatch = new("other"), new("other")
			logs := captureDebugLogs()
			Expect(op.Run(ctx, m.op(es, nil), f.multiReq("x"))).To(Succeed())
			Expect(records(logs, summaryMsg)).To(ConsistOf(SatisfyAll(
				HaveKeyWithValue("level", "DEBUG"),
				HaveKeyWithValue("failed_by_code", HaveKeyWithValue("PreconditionFailed", BeEquivalentTo(2))),
			)))
		})

		// The cause names the object, by the bucket's id, which holds the gateway's
		// number, and then by the version. So the number's length says whether the
		// bound falls inside a two-byte rune of the cause, and of two versions whose
		// lengths differ by one byte it does for one.
		DescribeTable("cuts the key, its version and the cause at a rune's start within the bound, beside their lengths",
			func(ctx SpecContext, before string) {
				long := "a" + strings.Repeat("é", op.MaxLoggedLenForTest)
				Expect(utf8.RuneStart(long[op.MaxLoggedLenForTest])).To(BeFalse(), "%q", long)
				unreadable(long)
				es := entriesOf(long)
				es[0].Key.Instance = before + long
				w, logs := watch(), captureDebugLogs()
				Expect(op.Run(ctx, m.op(es, nil), f.multiReq("x"))).To(Succeed())
				cause := answered(w, es[0].Key).Error()
				// cut leaves out the rune that the bound falls inside.
				cut := func(s string) string {
					if utf8.RuneStart(s[op.MaxLoggedLenForTest]) {
						return s[:op.MaxLoggedLenForTest]
					}
					return s[:op.MaxLoggedLenForTest-1]
				}
				Expect(records(logs, keyMsg)).To(ConsistOf(SatisfyAll(
					HaveKeyWithValue("key", cut(long)),
					HaveKeyWithValue("key_len", BeEquivalentTo(len(long))),
					HaveKeyWithValue("instance", cut(es[0].Key.Instance)),
					HaveKeyWithValue("instance_len", BeEquivalentTo(len(es[0].Key.Instance))),
					HaveKeyWithValue("error", cut(cause)),
					HaveKeyWithValue("error_len", BeEquivalentTo(len(cause))),
				)))
			},
			Entry("of a version that the bound falls inside a rune of", ""),
			Entry("of a version one byte longer, that it falls between two runes of", "a"),
		)
	})
	Describe("on a versioned bucket", func() {
		// call is one delete the store saw.
		type call struct {
			key  meta.ObjKey
			skip bool
		}
		var w *deleteWatch
		BeforeEach(func(ctx SpecContext) {
			f.setBucketFlags(ctx, meta.BucketVersioned)
			w = watch()
		})
		calls := func() []call {
			var out []call
			for _, r := range w.removed() {
				out = append(out, call{r.key, r.p.SkipOLHUpdate})
			}
			return out
		}
		// keys is an entry for each of es, a name and after an @ its version.
		keys := func(es ...string) []op.DeleteObjectsEntry {
			out := make([]op.DeleteObjectsEntry, len(es))
			for i, e := range es {
				name, instance, _ := strings.Cut(e, "@")
				out[i] = op.DeleteObjectsEntry{Key: meta.ObjKey{Name: name, Instance: instance}}
			}
			return out
		}
		// conditional is es with a condition on the last that no object meets.
		conditional := func(es []op.DeleteObjectsEntry) []op.DeleteObjectsEntry {
			es[len(es)-1].IfMatch = new("other")
			return es
		}
		// store has plain hold each of versions, those of a name in order.
		store := func(ctx context.Context, versions ...string) {
			GinkgoHelper()
			for _, e := range keys(versions...) {
				f.putVersion(ctx, e.Key.Name, e.Key.Instance, e.Key.Instance)
			}
		}
		// current is the version of name that a request naming none reads, ""
		// when there is none.
		current := func(ctx context.Context, name string) string {
			GinkgoHelper()
			st := f.stat(ctx, name)
			if !st.Exists {
				return ""
			}
			return st.Key.Instance
		}

		DescribeTable("groups the keys by name, skipping the OLH update of each but the last of its name, and deletes the lasts after the rest",
			func(ctx SpecContext, flags uint32) {
				store(ctx, "a@v1", "b@v2")
				f.setBucketFlags(ctx, flags)
				f.conf["rgw_multi_obj_del_max_aio"] = "1"
				Expect(op.Run(ctx, m.op(keys("b", "a", "a@v1", "b@v2", "c", "a"), nil), f.multiReq("x"))).To(Succeed())
				Expect(calls()).To(Equal([]call{
					{meta.ObjKey{Name: "a"}, true},
					{meta.ObjKey{Name: "a", Instance: "v1"}, true},
					{meta.ObjKey{Name: "b"}, true},
					{meta.ObjKey{Name: "a"}, false},
					{meta.ObjKey{Name: "b", Instance: "v2"}, false},
					{meta.ObjKey{Name: "c"}, false},
				}), "std::map's name order, the request's order within a name")
				Expect(m.results).To(And(HaveLen(6), HaveEach(HaveField("Err", BeNil()))))
				for _, name := range []string{"a", "b", "c"} {
					Expect(f.stat(ctx, name).DeleteMarker).To(BeTrue(), name)
				}
			},
			Entry("versioning enabled", uint32(meta.BucketVersioned)),
			Entry("versioning suspended, which bucket->versioned() counts", uint32(meta.BucketVersioned|meta.BucketVersionsSuspended)),
		)
		It("starts no name's last delete until every other delete has returned, deleting in parallel within each group", func(ctx SpecContext) {
			f.conf["rgw_multi_obj_del_max_aio"] = "4"
			es := keys("k", "k", "k", "k", "k", "j", "j", "j", "j", "i")
			rest := len(es) - 3
			// The first delete stays in flight until the rest of its group have
			// returned and no last one has come.
			w.beforeRemoval = onCall(0, func(context.Context) {
				defer GinkgoRecover()
				Eventually(w.removed).WithTimeout(10 * time.Second).Should(HaveLen(rest - 1))
				Consistently(w.started).WithTimeout(50 * time.Millisecond).Should(HaveLen(rest))
			})
			Expect(op.Run(ctx, m.op(es, nil), f.multiReq("x"))).To(Succeed())
			Expect(w.removed()).To(HaveLen(len(es)))
			for i, c := range calls() {
				Expect(c.skip).To(Equal(i < rest), "delete %d", i)
			}
			Expect(w.overlap()).To(And(BeNumerically(">", 1), BeNumerically("<=", 4)))
		})
		// Ceph main runs a name's update after its last delete, whatever that
		// delete answered, once the key's response is sent
		// (https://github.com/ceph/ceph/blob/v22.0.0/src/rgw/rgw_multi_del.cc#L153-L167);
		// both floors run none
		// (https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_op.cc#L6924-L6979 at v19.2.7,
		// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_op.cc#L7857-L7891 at v20.2.4).
		Describe("a name whose last delete makes no update", func() {
			BeforeEach(func() { f.conf["rgw_multi_obj_del_max_aio"] = "1" })
			// updateFails has the update of a key's OLH fail, its head not read.
			updateFails := func(_ context.Context, key meta.ObjKey) {
				p := f.headOf(meta.ObjKey{Name: key.Name})
				f.site().Site.On(cephtap.Reads, f.at(p)).Every().Refuse(cephtap.EIO)
			}
			// refuses is an authorizer that refuses the delete of the version
			// instance, of any name.
			refuses := func(instance string) *opfakes.FakeAuthorizer {
				authz := &opfakes.FakeAuthorizer{}
				authz.VerifyBucketInStub = func(_ context.Context, _ *op.Request, _ policy.Action, _ acl.Permission, _ *op.BucketRecord, key meta.ObjKey) error {
					if key.Instance == instance {
						return op.ErrAccessDenied
					}
					return nil
				}
				return authz
			}
			DescribeTable("gets the name's update once its last delete has returned, whose result does not wait for it",
				func(ctx SpecContext, versions []string, reported error, left string) {
					store(ctx, versions...)
					w.beforeUpdate = func(context.Context, meta.ObjKey) {
						defer GinkgoRecover()
						Eventually(m.reported).WithTimeout(10 * time.Second).Should(Equal(3))
					}
					es := keys("k@v3", "k@v1", "k@v2")
					if reported != nil {
						es = conditional(es)
					}
					Expect(op.Run(ctx, m.op(es, nil), f.multiReq("x"))).To(Succeed())
					Expect(w.events()).To(Equal([]string{"delete k@v3", "delete k@v1", "delete k@v2", "update k@"}),
						"the update names the key's name alone")
					Expect(w.updated()[0].err).NotTo(HaveOccurred())
					last := m.results[2]
					Expect(last.Key).To(Equal(meta.ObjKey{Name: "k", Instance: "v2"}))
					Expect(last.DeleteMarker).To(BeFalse())
					Expect(last.MarkerVersionID).To(BeEmpty())
					if reported == nil {
						Expect(w.removed()[2].err).To(MatchError(op.ErrNoSuchKey))
						Expect(last.Err).NotTo(HaveOccurred())
					} else {
						Expect(last.Err).To(MatchError(reported))
					}
					Expect(current(ctx, "k")).To(Equal(left), "the version current is not one the skipped deletes removed")
				},
				Entry("a version gone, answered Deleted", []string{"k@v1", "k@v3"}, nil, ""),
				Entry("a failed condition", []string{"k@v1", "k@v2", "k@v3"}, op.ErrPreconditionFailed, "v2"),
			)
			It("gets the name's update after a store failure, whose key keeps its error though the update fails too", func(ctx SpecContext) {
				store(ctx, "k@v2", "k@v3")
				f.site().Site.On(cephtap.Calls("bucket_unlink_instance")).Skip(1).Refuse(cephtap.EIO)
				w.beforeUpdate = updateFails
				Expect(op.Run(ctx, m.op(keys("k@v3", "k@v2"), nil), f.multiReq("x"))).To(Succeed())
				Expect(w.updated()).To(HaveLen(1))
				Expect(w.updated()[0].err).To(MatchError(ContainSubstring("input/output error")))
				boom := w.removed()[1].err
				Expect(boom).To(MatchError(ContainSubstring("input/output error")))
				Expect(m.results).To(Equal([]op.DeleteResult{
					{Key: meta.ObjKey{Name: "k", Instance: "v3"}},
					{Key: meta.ObjKey{Name: "k", Instance: "v2"}, Err: boom},
				}))
			})
			// handle_individual_object answers a refused key before delete_obj
			// (https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_op.cc#L6837-L6847 at v19.2.7,
			// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_op.cc#L7765-L7775 at v20.2.4).
			It("gets the name's update when the permission refuses its last delete", func(ctx SpecContext) {
				store(ctx, "k@v1", "k@v2", "k@v3")
				f.env.Authz = refuses("v2")
				Expect(op.Run(ctx, m.op(keys("k@v1", "k@v3", "k@v2"), nil), f.multiReq("x"))).To(Succeed())
				Expect(w.events()).To(Equal([]string{"delete k@v1", "delete k@v3", "update k@"}),
					"the skipped deletes alone reach the store, and the update follows the refusal")
				Expect(m.results).To(ContainElement(op.DeleteResult{Key: meta.ObjKey{Name: "k", Instance: "v2"}, Err: op.ErrAccessDenied}))
				Expect(current(ctx, "k")).To(Equal("v2"))
			})
			It("gets one update for each such name, and none for a name whose last delete succeeds", func(ctx SpecContext) {
				store(ctx, "k@v1", "k@v2", "j@v1", "j@v2", "fine@v1", "fine@v2")
				es := slices.Concat(keys("fine@v1"), conditional(keys("k@v1", "j@v1", "k@v2")), conditional(keys("j")), keys("fine@v2"))
				Expect(op.Run(ctx, m.op(es, nil), f.multiReq("x"))).To(Succeed())
				got := map[meta.ObjKey]error{}
				for _, res := range m.results {
					got[res.Key] = res.Err
				}
				Expect(got[meta.ObjKey{Name: "k", Instance: "v2"}]).To(MatchError(op.ErrPreconditionFailed))
				Expect(got[meta.ObjKey{Name: "j"}]).To(MatchError(op.ErrPreconditionFailed))
				var updated []meta.ObjKey
				for _, u := range w.updated() {
					Expect(u.rec.Info.Bucket.Name).To(Equal("plain"))
					Expect(u.err).NotTo(HaveOccurred())
					updated = append(updated, u.key)
				}
				Expect(updated).To(ConsistOf(meta.ObjKey{Name: "k"}, meta.ObjKey{Name: "j"}))
			})
			DescribeTable("gets no update for a name no earlier delete of which reached the store",
				func(ctx SpecContext, es []op.DeleteObjectsEntry, deletes int) {
					store(ctx, "k@v1")
					f.env.Authz = refuses("denied")
					Expect(op.Run(ctx, m.op(conditional(es), nil), f.multiReq("x"))).To(Succeed())
					Expect(m.results[len(es)-1].Err).To(HaveOccurred())
					Expect(w.removed()).To(HaveLen(deletes))
					Expect(w.updated()).To(BeEmpty())
				},
				Entry("a name of one key", keys("k@v1"), 1),
				Entry("earlier deletes all refused by the permission", keys("k@denied", "k@denied", "k@v1"), 1),
				Entry("earlier deletes of the empty name, each InvalidArgument", keys("", "", "@v1"), 0),
			)
			It("runs the update to its end after the request's context ends", func(ctx SpecContext) {
				store(ctx, "k@v2", "k@v3")
				rctx, cancel := context.WithCancel(ctx)
				defer cancel()
				w.beforeRemoval = onCall(1, func(context.Context) { cancel() })
				var ended error
				var deadline bool
				w.beforeUpdate = func(ctx context.Context, _ meta.ObjKey) {
					ended = ctx.Err()
					_, deadline = ctx.Deadline()
				}
				Expect(op.Run(rctx, m.op(keys("k@v3", "k@v2"), nil), f.multiReq("x"))).To(Succeed())
				Expect(w.removed()[1].err).To(MatchError(context.Canceled))
				Expect(w.updated()).To(HaveLen(1))
				Expect(w.updated()[0].err).NotTo(HaveOccurred())
				Expect(ended).NotTo(HaveOccurred(), "the update's context outlives the request's")
				Expect(deadline).To(BeFalse(), "the bound counts from the request's end, not from the update's start")
				Expect(current(ctx, "k")).To(Equal("v2"))
			})
			It("ends the update once the request's context has been over for the grace", func(ctx SpecContext) {
				store(ctx, "k@v2", "k@v3")
				rctx, cancel := context.WithCancel(ctx)
				defer cancel()
				w.beforeRemoval = onCall(1, func(context.Context) { cancel() })
				w.beforeUpdate = func(ctx context.Context, _ meta.ObjKey) {
					select {
					case <-ctx.Done():
					case <-time.After(10 * time.Second):
					}
				}
				o := m.op(keys("k@v3", "k@v2"), nil)
				op.SetUpdateGraceForTest(o, 20*time.Millisecond)
				Expect(op.Run(rctx, o, f.multiReq("x"))).To(Succeed())
				Expect(w.updated()).To(HaveLen(1))
				Expect(w.updated()[0].err).To(MatchError(context.Canceled), "a stuck update, the client gone, ends with the grace")
			})
			// Ceph main logs a failed update_olh at level 0
			// (https://github.com/ceph/ceph/blob/v22.0.0/src/rgw/driver/rados/rgw_sal_rados.cc#L3218-L3221).
			It("logs a failed update at error level within the request's error-line cap, and counts it in the summary", func(ctx SpecContext) {
				names := op.MaxKeyErrorLogsForTest + 1
				var held []string
				var es []op.DeleteObjectsEntry
				for i := range names {
					e := keys(fmt.Sprintf("n%02d@v1", i), fmt.Sprintf("n%02d@v2", i))
					held, es = append(held, e[0].Key.Name), append(es, e...)
				}
				atOnce(held, func(name string) { f.putVersion(ctx, name, "v1", "x") })
				w.beforeUpdate = updateFails
				logs := captureDebugLogs()
				Expect(op.Run(ctx, m.op(es, nil), f.multiReq("x"))).To(Succeed())
				causes := map[string]string{}
				for _, u := range w.updated() {
					Expect(u.err).To(HaveOccurred())
					causes[u.key.Name] = u.err.Error()
				}
				Expect(w.updated()).To(HaveLen(names))
				Expect(m.results).To(HaveEach(HaveField("Err", BeNil())))
				levels := map[string]int{}
				var summary map[string]any
				for line := range strings.Lines(logs.String()) {
					var rec map[string]any
					Expect(json.Unmarshal([]byte(line), &rec)).To(Succeed(), "%q", line)
					switch rec["msg"] {
					case "multi-object delete failed to update a key's olh after its last delete":
						levels[fmt.Sprint(rec["level"])]++
						Expect(rec).To(HaveKeyWithValue("bucket", "plain"))
						Expect(rec).To(HaveKeyWithValue("key", MatchRegexp(`^n\d\d$`)))
						Expect(rec).To(HaveKeyWithValue("error", causes[fmt.Sprint(rec["key"])]))
					case "multi-object delete failed for some keys":
						summary = rec
					}
				}
				Expect(levels).To(Equal(map[string]int{"ERROR": op.MaxKeyErrorLogsForTest, "DEBUG": 1}))
				Expect(summary).To(HaveKeyWithValue("level", "ERROR"), "every key answered Deleted, and the updates failed")
				Expect(summary).To(HaveKeyWithValue("failed_olh_updates", BeEquivalentTo(names)))
			})
		})
		It("gets no update when each name's last delete succeeds, its own update replaying the skipped deletes", func(ctx SpecContext) {
			store(ctx, "k@v0", "k@v1", "k@v2", "j@v1")
			Expect(op.Run(ctx, m.op(keys("k@v1", "k@v2", "j@v1", "j"), nil), f.multiReq("x"))).To(Succeed())
			Expect(w.removed()).To(HaveLen(4))
			Expect(m.results).To(And(HaveLen(4), HaveEach(HaveField("Err", BeNil()))))
			Expect(w.updated()).To(BeEmpty())
			Expect(current(ctx, "k")).To(Equal("v0"))
			Expect(f.stat(ctx, "j").DeleteMarker).To(BeTrue())
		})
		It("skips no update on a bucket whose versioning was never enabled, deleting in the request's order", func(ctx SpecContext) {
			f.rec = editBucket(ctx, f.store, func(rec *op.BucketRecord) { rec.Info.Flags = 0 })
			atOnce([]string{"b", "c"}, func(name string) { f.put(ctx, name, []byte(name)) })
			f.conf["rgw_multi_obj_del_max_aio"] = "1"
			Expect(op.Run(ctx, m.op(keys("c", "a", "b"), nil), f.multiReq("x"))).To(Succeed())
			Expect(calls()).To(Equal([]call{{meta.ObjKey{Name: "c"}, false}, {meta.ObjKey{Name: "a"}, false}, {meta.ObjKey{Name: "b"}, false}}))
		})
		It("hands the store the requester as a delete marker's owner and no expected state", func(ctx SpecContext) {
			Expect(op.Run(ctx, m.op(keys("a"), nil), f.multiReq("x"))).To(Succeed())
			Expect(w.removed()).To(HaveLen(1))
			p := w.removed()[0].p
			Expect(p.MarkerOwner).To(Equal(f.alice.Owner))
			Expect(p.MarkerOwnerDisplayName).To(Equal("Alice"))
			Expect(p.Expect).To(BeNil())
		})
		It("reports the delete marker each delete made or removed, with its version, as send_partial_response takes del_op->result", func(ctx SpecContext) {
			store(ctx, "marker@v1", "version@v1")
			old, err := f.store.DeleteObject(ctx, f.rec, meta.ObjKey{Name: "marker"}, op.DeleteParams{})
			Expect(err).NotTo(HaveOccurred())
			suspended := *f.rec
			suspended.Info.Flags |= meta.BucketVersionsSuspended
			_, err = f.store.DeleteObject(ctx, &suspended, meta.ObjKey{Name: "null-marker"}, op.DeleteParams{})
			Expect(err).NotTo(HaveOccurred())
			f.site().Settle(f.rec)
			removed := meta.ObjKey{Name: "marker", Instance: old.VersionID}
			es := append(keys("marker", "null-marker@null", "version@v1", "gone@v9"), op.DeleteObjectsEntry{Key: removed})
			Expect(op.Run(ctx, m.op(es, nil), f.multiReq("x"))).To(Succeed())
			Expect(f.stat(ctx, "marker").DeleteMarker).To(BeTrue())
			f.site().Settle(f.rec)
			made := versionsIn(ctx, f.site(), "plain")[1] // after a
			Expect(made.Name).To(Equal("marker"))
			Expect(made.Instance).NotTo(Equal(old.VersionID))
			Expect(m.results).To(ConsistOf(
				op.DeleteResult{Key: meta.ObjKey{Name: "marker"}, DeleteMarker: true, MarkerVersionID: made.Instance},
				op.DeleteResult{Key: removed, DeleteMarker: true, MarkerVersionID: old.VersionID},
				op.DeleteResult{Key: meta.ObjKey{Name: "null-marker", Instance: "null"}, DeleteMarker: true, MarkerVersionID: "null"},
				op.DeleteResult{Key: meta.ObjKey{Name: "version", Instance: "v1"}},
				op.DeleteResult{Key: meta.ObjKey{Name: "gone", Instance: "v9"}},
			))
		})
		It("serves a bucket with object lock, deleting each key once its lock is checked", func(ctx SpecContext) {
			store(ctx, "b@v1")
			f.setBucketFlags(ctx, meta.BucketObjLockEnabled)
			Expect(op.Run(ctx, m.op(keys("a", "b@v1"), nil), f.multiReq("x"))).To(Succeed())
			Expect(m.statuses).To(BeEmpty())
			Expect(errByKey(m.results)).To(Equal(map[string]error{"a": nil, "b": nil}))
			Expect(w.removed()).To(HaveLen(2))
			Expect(w.asked()).To(HaveLen(1), "the version b names; a's delete marker removes nothing")
			Expect(w.asked()[0].forRemoval).To(BeTrue())
			Expect(w.asked()[0].key).To(Equal(meta.ObjKey{Name: "b", Instance: "v1"}))
		})
	})
})
