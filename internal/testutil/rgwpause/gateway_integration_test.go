//go:build integration

package rgwpause_test

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jhoblitt/rgw-go/internal/denc"
	"github.com/jhoblitt/rgw-go/internal/meta"
	"github.com/jhoblitt/rgw-go/internal/op"
	"github.com/jhoblitt/rgw-go/internal/radosclient"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephlink"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephsite"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephtest"
	"github.com/jhoblitt/rgw-go/internal/testutil/rgwpause"
)

const (
	bucket = "bucket"
	body   = "a body"
	link   = "exec rgw.bucket_link_olh"
)

// versionedPut are the index's methods of a versioned PUT, in order.
var versionedPut = []string{"bucket_prepare_op", "bucket_complete_op", "bucket_link_olh", "bucket_read_olh_log", "bucket_trim_olh_log"}

var _ = Describe("a real radosgw on a spec's own site", cephtest.CheckCluster, func() {
	var (
		site        *cephsite.Store
		start       func(context.Context) *rgwpause.Gateway
		gw          *rgwpause.Gateway
		client      *s3.Client
		index, data meta.Pool
	)

	put := func(ctx context.Context, key string) error {
		_, err := client.PutObject(ctx, &s3.PutObjectInput{Bucket: aws.String(bucket), Key: aws.String(key), Body: strings.NewReader(body)})
		return err
	}
	// putting is a PUT of key in flight.
	putting := func(ctx context.Context, key string) <-chan error {
		done := make(chan error, 1)
		go func() { done <- put(ctx, key) }()
		return done
	}
	versioning := func(ctx context.Context, status types.BucketVersioningStatus) {
		GinkgoHelper()
		_, err := client.PutBucketVersioning(ctx, &s3.PutBucketVersioningInput{
			Bucket: aws.String(bucket), VersioningConfiguration: &types.VersioningConfiguration{Status: status},
		})
		Expect(err).NotTo(HaveOccurred())
	}
	versions := func(ctx context.Context, key string) []types.ObjectVersion {
		GinkgoHelper()
		out, err := client.ListObjectVersions(ctx, &s3.ListObjectVersionsInput{Bucket: aws.String(bucket), Prefix: aws.String(key)})
		Expect(err).NotTo(HaveOccurred())
		Expect(out.DeleteMarkers).To(BeEmpty())
		return out.Versions
	}
	expectBody := func(ctx context.Context, key string) {
		GinkgoHelper()
		out, err := client.GetObject(ctx, &s3.GetObjectInput{Bucket: aws.String(bucket), Key: aws.String(key)})
		Expect(err).NotTo(HaveOccurred(), "GET of %s", key)
		defer out.Body.Close() //nolint:errcheck // read to its end below
		b, err := io.ReadAll(out.Body)
		Expect(err).NotTo(HaveOccurred())
		Expect(string(b)).To(Equal(body), "the body of %s", key)
	}

	// calls are the gateway's requests to the bucket's index and data, and
	// those that go past librados, whose pool is unknown.
	calls := func() []rgwpause.Call {
		return slices.DeleteFunc(gw.Calls(), func(c rgwpause.Call) bool {
			return c.Pool != index && c.Pool != data && c.Form != "objecter"
		})
	}
	// during are those it sends for f, which returns once it is answered.
	during := func(f func()) []rgwpause.Call {
		GinkgoHelper()
		from := len(calls())
		f()
		return calls()[from:]
	}
	// onePut are those of one PUT.
	onePut := func(ctx context.Context) []rgwpause.Call {
		GinkgoHelper()
		sent := during(func() { Expect(put(ctx, "listed")).To(Succeed()) })
		Expect(len(sent)).To(BeNumerically(">", len(versionedPut)), "the index's methods and the head's writes, heard: %v", sent)
		return sent
	}
	// atLink is a PUT of "k" in flight, held before it links its version.
	atLink := func(ctx context.Context) (*rgwpause.Hold, <-chan error) {
		GinkgoHelper()
		h := gw.Hold(rgwpause.At{Pool: index, Step: link})
		done := putting(ctx, "k")
		Expect(h.Reached(ctx)).To(And(HaveField("Pool", index), HaveField("Steps", ContainElement(link))))
		return h, done
	}
	// stored is the version of each object of the bucket, by pool and name,
	// read past every gateway.
	stored := func(ctx context.Context) map[string]uint64 {
		GinkgoHelper()
		out := map[string]uint64{}
		for _, pool := range []meta.Pool{index, data} {
			p, err := cephlink.Cluster().Pool(ctx, pool.Name, pool.NS)
			Expect(err).NotTo(HaveOccurred())
			var oids []string
			Expect(p.ListObjects(ctx, func(oid, _ string) error { oids = append(oids, oid); return nil })).To(Succeed())
			for _, oid := range oids {
				read := radosclient.NewReadOp()
				read.Stat()
				version, err := p.Read(ctx, oid, read, radosclient.OpFlagNone)
				Expect(err).NotTo(HaveOccurred(), "reading %s/%q", pool, oid)
				out[pool.String()+"/"+oid] = version
			}
			Expect(p.Close()).To(Succeed())
		}
		return out
	}

	BeforeEach(func(ctx SpecContext) {
		site = cephsite.New(ctx, cephsite.Config{})
		user := meta.NewUserInfo()
		user.UserID, user.DisplayName = meta.UserID{ID: "alice"}, "Alice"
		user.AccessKeys = map[string]meta.AccessKey{"ALICE": {ID: "ALICE", Secret: "secret", Active: true}}
		site.AddUser(user)
		placement := site.ZoneParams().PlacementPools["default-placement"]
		index, data = placement.IndexPool, *placement.StorageClasses[meta.StorageClassStandard].DataPool
		start = func(ctx context.Context) *rgwpause.Gateway { return rgwpause.Start(ctx, site) }
	})

	JustBeforeEach(func(ctx SpecContext) {
		gw = start(ctx)
		client = cephtest.S3Client(gw.URL, "ALICE", "secret")
		_, err := client.CreateBucket(ctx, &s3.CreateBucketInput{Bucket: aws.String(bucket)})
		Expect(err).NotTo(HaveOccurred())
		versioning(ctx, types.BucketVersioningStatusEnabled)
		Expect(put(ctx, "first")).To(Succeed())
	})

	It("is heard, each request in the order radosgw sends them", func(ctx SpecContext) {
		expect := func(calls []rgwpause.Call, methods ...string) {
			GinkgoHelper()
			var got []string
			for _, c := range calls {
				if last := c.Steps[len(c.Steps)-1]; c.Pool == index {
					got = append(got, strings.TrimPrefix(last, "exec rgw."))
				}
			}
			Expect(got).To(Equal(methods), "the index's methods in %v", calls)
			Expect(calls).NotTo(ContainElement(HaveField("Form", "objecter")), "a request that goes past librados")
		}
		expect(onePut(ctx), versionedPut...)

		first := versions(ctx, "first")
		Expect(first).To(HaveLen(1))
		expect(during(func() {
			_, err := client.DeleteObject(ctx, &s3.DeleteObjectInput{Bucket: aws.String(bucket), Key: aws.String("first"), VersionId: first[0].VersionId})
			Expect(err).NotTo(HaveOccurred())
		}), "bi_get", "bucket_unlink_instance", "bucket_read_olh_log", "bucket_prepare_op", "bucket_complete_op", "bucket_clear_olh")

		versioning(ctx, types.BucketVersioningStatusSuspended)
		expect(during(func() { Expect(put(ctx, "suspended")).To(Succeed()) }), "bucket_prepare_op", "bucket_complete_op")
	})

	It("is held at each request of one PUT in turn, which lands once let go and not before", func(ctx SpecContext) {
		sent := onePut(ctx)
		nth := map[meta.Pool]int{}
		holds := make([]*rgwpause.Hold, len(sent))
		for i, c := range sent {
			nth[c.Pool]++
			holds[i] = gw.Hold(rgwpause.At{Pool: c.Pool, Nth: nth[c.Pool]})
		}
		before := stored(ctx)
		done := putting(ctx, "walked")
		var report strings.Builder
		for i, h := range holds {
			call, err := h.Reached(ctx)
			Expect(err).NotTo(HaveOccurred(), "request %d", i)
			Expect(forms([]rgwpause.Call{call})).To(Equal(forms(sent[i:i+1])), "request %d, %s", i, call)
			Consistently(stored).WithArguments(ctx).WithContext(ctx).WithTimeout(200*time.Millisecond).WithPolling(50*time.Millisecond).
				Should(Equal(before), "while request %d is held, %s", i, call)

			Expect(h.Release()).To(Succeed(), "request %d", i)
			if i+1 < len(holds) {
				_, err = holds[i+1].Reached(ctx)
				Expect(err).NotTo(HaveOccurred(), "request %d after %d was let go", i+1, i)
			} else {
				Eventually(done).WithContext(ctx).WithTimeout(30 * time.Second).WithPolling(10 * time.Millisecond).Should(Receive(BeNil()))
			}
			var want []string
			if strings.HasSuffix(call.Form, "write") {
				want = []string{call.Pool.String() + "/" + call.Object}
			}
			var after map[string]uint64
			Eventually(func() []string { after = stored(ctx); return changed(before, after) }).WithContext(ctx).
				WithTimeout(10*time.Second).WithPolling(20*time.Millisecond).Should(Equal(want), "after request %d was let go, %s", i, call)
			before = after
			fmt.Fprintln(&report, i, call)
		}
		AddReportEntry("held in turn", report.String(), ReportEntryVisibilityFailureOrVerbose)
		expectBody(ctx, "walked")
		Expect(versions(ctx, "walked")).To(HaveExactElements(HaveField("IsLatest", HaveValue(BeTrue()))))
	})

	It("answers others while one PUT is held, and finishes that one with what was left of it", func(ctx SpecContext) {
		sent := onePut(ctx)
		nth := map[meta.Pool]int{}
		for i, c := range sent {
			nth[c.Pool]++
			key := fmt.Sprintf("held-%d", i)
			h := gw.Hold(rgwpause.At{Pool: c.Pool, Nth: nth[c.Pool]})
			done := putting(ctx, key)
			call, err := h.Reached(ctx)
			Expect(err).NotTo(HaveOccurred(), "request %d", i)
			expectBody(ctx, "first")
			Expect(done).NotTo(Receive(), "the PUT held at request %d, %s", i, call)

			rest := during(func() {
				Expect(h.Release()).To(Succeed(), "request %d", i)
				Eventually(done).WithContext(ctx).WithTimeout(30*time.Second).WithPolling(10*time.Millisecond).
					Should(Receive(BeNil()), "the PUT held at request %d, %s", i, call)
			})
			Expect(forms(rest)).To(Equal(forms(sent[i+1:])), "what follows request %d, %s", i, call)
			expectBody(ctx, key)
			Expect(versions(ctx, key)).To(HaveLen(1), "the versions of %s", key)
		}
	})

	It("dies at a held request, which is then never sent, and rgw-go writes the key after it", func(ctx SpecContext) {
		h, done := atLink(ctx)
		left := stored(ctx)
		gw.Kill()
		Eventually(done).WithContext(ctx).WithTimeout(10 * time.Second).WithPolling(10 * time.Millisecond).Should(Receive(HaveOccurred()))
		Expect(h.Release()).To(MatchError(rgwpause.ErrGone))
		Consistently(stored).WithArguments(ctx).WithContext(ctx).WithTimeout(time.Second).WithPolling(100 * time.Millisecond).Should(Equal(left))

		rec, err := site.GetBucket(ctx, "", bucket)
		Expect(err).NotTo(HaveOccurred())
		key := meta.ObjKey{Name: "k"}
		Expect(site.StatObject(ctx, rec, key)).To(HaveField("Exists", BeFalse()), "a version radosgw never linked")
		Expect(site.PutObject(ctx, rec, key, strings.NewReader(body), op.PutParams{Size: int64(len(body))})).Error().NotTo(HaveOccurred())
		Expect(site.StatObject(ctx, rec, key)).To(HaveField("Size", BeEquivalentTo(len(body))))
	})

	It("is overtaken by rgw-go between two of its requests, and goes on", func(ctx SpecContext) {
		h, done := atLink(ctx)
		rec, err := site.GetBucket(ctx, "", bucket)
		Expect(err).NotTo(HaveOccurred())
		const overtaking = "rgw-go's longer body"
		Expect(site.PutObject(ctx, rec, meta.ObjKey{Name: "k"}, strings.NewReader(overtaking), op.PutParams{Size: int64(len(overtaking))})).
			Error().NotTo(HaveOccurred())
		Expect(versions(ctx, "k")).To(ContainElement(And(
			HaveField("Size", HaveValue(BeEquivalentTo(len(overtaking)))), HaveField("IsLatest", HaveValue(BeTrue())),
		)), "while radosgw is held before its link")

		Expect(h.Release()).To(Succeed())
		Eventually(done).WithContext(ctx).WithTimeout(30 * time.Second).WithPolling(10 * time.Millisecond).Should(Receive(BeNil()))
		Expect(versions(ctx, "k")).To(HaveExactElements(
			And(HaveField("Size", HaveValue(BeEquivalentTo(len(body)))), HaveField("IsLatest", HaveValue(BeTrue()))),
			And(HaveField("Size", HaveValue(BeEquivalentTo(len(overtaking)))), HaveField("IsLatest", HaveValue(BeFalse()))),
		), "the version linked last is the latest")
		Expect(site.StatObject(ctx, rec, meta.ObjKey{Name: "k"})).To(HaveField("Size", BeEquivalentTo(len(body))), "as rgw-go reads it")
	})

	Describe("whose holds the spec has checked itself", func() {
		var (
			limit time.Duration
			ends  func() error // what Start checks at a spec's end
		)

		// dies ends radosgw as the kernel does when memory is short.
		dies := func() {
			GinkgoHelper()
			Expect(syscall.Kill(pidOf(gw), syscall.SIGKILL)).To(Succeed())
		}

		BeforeEach(func() {
			limit = time.Minute
			start = func(ctx context.Context) *rgwpause.Gateway {
				var g *rgwpause.Gateway
				g, ends = rgwpause.StartApart(ctx, site, "", limit)
				return g
			}
		})

		It("fails no spec that let go, or killed what it held", func(ctx SpecContext) {
			h, done := atLink(ctx)
			Expect(h.Release()).To(Succeed())
			Eventually(done).WithContext(ctx).WithTimeout(30 * time.Second).WithPolling(10 * time.Millisecond).Should(Receive(BeNil()))
			Expect(ends()).To(Succeed())
			atLink(ctx)
			gw.Kill()
			Expect(ends()).To(Succeed())
		})

		It("fails a spec whose hold no request matched", func() {
			gw.Hold(rgwpause.At{Pool: index, Step: "exec rgw.no_such_method"})
			Expect(ends()).To(MatchError(rgwpause.ErrUnmatched))
		})

		It("fails no spec whose hold may take none", func() {
			gw.Hold(rgwpause.At{Pool: index, Step: "exec rgw.no_such_method", MayTakeNone: true})
			Expect(ends()).To(Succeed())
		})

		When("the limit passes", func() {
			BeforeEach(func() { limit = 2 * time.Second })

			It("fails a spec that acts after the PUT it held has finished, and never asks", func(ctx SpecContext) {
				_, done := atLink(ctx)
				Eventually(done).WithContext(ctx).WithTimeout(30 * time.Second).WithPolling(10 * time.Millisecond).Should(Receive(BeNil()))
				Expect(ends()).To(MatchError(rgwpause.ErrLimit))
			})

			It("fails a Kill after the send went out", func(ctx SpecContext) {
				h, done := atLink(ctx)
				Eventually(done).WithContext(ctx).WithTimeout(30 * time.Second).WithPolling(10 * time.Millisecond).Should(Receive(BeNil()))
				Expect(InterceptGomegaFailure(gw.Kill)).To(MatchError(ContainSubstring(rgwpause.ErrLimit.Error())))
				_, err := h.Reached(ctx)
				Expect(err).To(MatchError(rgwpause.ErrLimit))
			})
		})

		It("fails a spec, and a Kill, when radosgw died at the hold", func(ctx SpecContext) {
			atLink(ctx)
			dies()
			Expect(ends()).To(And(MatchError(rgwpause.ErrGone), MatchError(ContainSubstring("the hold"))))
			Expect(InterceptGomegaFailure(gw.Kill)).To(MatchError(ContainSubstring(rgwpause.ErrGone.Error())))
		})

		It("fails a spec, and a Kill, when radosgw died and nothing was held", func() {
			dies()
			Eventually(ends).WithTimeout(10 * time.Second).WithPolling(20 * time.Millisecond).Should(MatchError(rgwpause.ErrGone))
			Expect(InterceptGomegaFailure(gw.Kill)).To(MatchError(ContainSubstring(rgwpause.ErrGone.Error())))
		})

		It("is held at no request that would stop its others, and at every other one of the index", func(ctx SpecContext) {
			other := 0
			create := func(ctx context.Context, name string) error {
				_, err := client.CreateBucket(ctx, &s3.CreateBucketInput{Bucket: aws.String(name)})
				return err
			}
			for _, of := range []struct {
				what           string
				prepare, serve func(ctx context.Context, name string) error
			}{
				{"a listing", nil, func(ctx context.Context, _ string) error {
					_, err := client.ListObjectsV2(ctx, &s3.ListObjectsV2Input{Bucket: aws.String(bucket)})
					return err
				}},
				{"a bucket's creation", nil, create},
				{"a bucket's removal", create, func(ctx context.Context, name string) error {
					_, err := client.DeleteBucket(ctx, &s3.DeleteBucketInput{Bucket: aws.String(name)})
					return err
				}},
			} {
				serving := func(ctx context.Context, n int) func() error {
					GinkgoHelper()
					name := fmt.Sprintf("%s-%d", strings.ReplaceAll(strings.ReplaceAll(of.what, " ", "-"), "'", ""), n)
					if of.prepare != nil {
						Expect(of.prepare(ctx, name)).To(Succeed())
					}
					return func() error { return of.serve(ctx, name) }
				}
				f := serving(ctx, 0)
				sent := slices.DeleteFunc(during(func() { Expect(f()).To(Succeed()) }), func(c rgwpause.Call) bool { return c.Pool != index })
				Expect(len(sent)).To(BeNumerically(">", 2), "%s goes to every shard", of.what)

				locked := 0
				for n := 1; n <= len(sent); n++ {
					f := serving(ctx, n)
					h := gw.Hold(rgwpause.At{Pool: index, Nth: n})
					done := make(chan error, 1)
					go func() { done <- f() }()
					call, err := h.Reached(ctx)
					if errors.Is(err, rgwpause.ErrLocked) {
						locked++
						Expect(h.Release()).To(MatchError(rgwpause.ErrLocked))
					} else {
						Expect(err).NotTo(HaveOccurred(), "request %d of %s", n, of.what)
						other++
						short, cancel := context.WithTimeout(ctx, 10*time.Second)
						Expect(put(short, fmt.Sprintf("other-%d", other))).To(Succeed(), "while request %d of %s is held, %s", n, of.what, call)
						cancel()
						Expect(h.Release()).To(Succeed())
					}
					Eventually(done).WithContext(ctx).WithTimeout(30*time.Second).WithPolling(5*time.Millisecond).Should(Receive(BeNil()), "%s", of.what)
				}
				if cephlink.Release() == denc.Squid {
					Expect(locked).To(BeNumerically(">", 2), "%s", of.what)
				} else {
					Expect(locked).To(BeZero(), "%s", of.what)
				}
			}
		})

		It("runs none of radosgw's work in the background", func() {
			tasks, err := filepath.Glob(fmt.Sprintf("/proc/%d/task/*/comm", pidOf(gw)))
			Expect(err).NotTo(HaveOccurred())
			var names []string
			for _, task := range tasks {
				name, err := os.ReadFile(task) //nolint:gosec // a thread of the spec's own gateway
				Expect(err).NotTo(HaveOccurred())
				names = append(names, strings.TrimSpace(string(name)))
			}
			slices.Sort(names)
			names = slices.Compact(names)
			AddReportEntry("threads", strings.Join(names, " "), ReportEntryVisibilityFailureOrVerbose)
			Expect(names).To(ContainElement("http_manager"), "the names of radosgw's threads")
			Expect(names).NotTo(ContainElement(Or(
				Equal("rgw_gc"), Equal("rgw_obj_expirer"), HavePrefix("rgw_lc_"), Equal("rgw_reshard"), Equal("rgw_restore"), HaveSuffix("_st_syn"),
			)))
		})
	})

	Describe("that a spec leaves held", func() {
		var h *rgwpause.Hold

		// A cleanup from before the gateway's start runs after Start's.
		BeforeEach(func() {
			DeferCleanup(func() { Expect(h.Release()).To(Succeed(), "let go before the gateway was ended") })
		})

		It("is let go at the spec's end", func(ctx SpecContext) { h, _ = atLink(ctx) })
	})

	Describe("whose address another server has", func() {
		BeforeEach(func() {
			start = func(ctx context.Context) *rgwpause.Gateway {
				taken := httptest.NewServer(http.NotFoundHandler())
				DeferCleanup(taken.Close)
				failure := InterceptGomegaFailure(func() {
					rgwpause.StartApart(ctx, site, strings.TrimPrefix(taken.URL, "http://"), time.Minute)
				})
				Expect(failure).To(MatchError(ContainSubstring("another server answers")))
				return rgwpause.Start(ctx, site)
			}
		})

		It("does not start, and the next one does", func(ctx SpecContext) {
			Expect(put(ctx, "k")).To(Succeed())
		})
	})
})

// pidOf is the gateway's pid on this host, which sees into a builder's
// container: the radosgw whose command line has the gateway's address.
func pidOf(gw *rgwpause.Gateway) int {
	GinkgoHelper()
	lines, err := filepath.Glob("/proc/[0-9]*/cmdline")
	Expect(err).NotTo(HaveOccurred())
	for _, path := range lines {
		line, err := os.ReadFile(path) //nolint:gosec // a process may be gone by now
		if err != nil || !strings.HasPrefix(string(line), "radosgw\x00") ||
			!strings.Contains(string(line), "endpoint="+strings.TrimPrefix(gw.URL, "http://")+"\x00") {
			continue
		}
		pid, err := strconv.Atoi(strings.Split(path, "/")[2])
		Expect(err).NotTo(HaveOccurred())
		return pid
	}
	Fail("no radosgw at " + gw.URL)
	return 0
}

// changed are the names whose version differs between before and after, or that
// only one of them has, sorted.
func changed(before, after map[string]uint64) []string {
	var out []string
	for name, version := range after {
		if v, ok := before[name]; !ok || v != version {
			out = append(out, name)
		}
	}
	for name := range before {
		if _, ok := after[name]; !ok {
			out = append(out, name)
		}
	}
	slices.Sort(out)
	return out
}

// forms are the calls' forms and pools, which do not differ from one key's PUT
// to the next's.
func forms(calls []rgwpause.Call) []string {
	out := make([]string, len(calls))
	for i, c := range calls {
		out[i] = c.Form + " " + c.Pool.String()
	}
	return out
}
