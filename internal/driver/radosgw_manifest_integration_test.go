//go:build integration

package driver_test

import (
	"bytes"
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync/atomic"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	awshttp "github.com/aws/aws-sdk-go-v2/aws/transport/http"
	awss3 "github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jhoblitt/rgw-go/internal/auth"
	"github.com/jhoblitt/rgw-go/internal/cephconf"
	"github.com/jhoblitt/rgw-go/internal/denc"
	"github.com/jhoblitt/rgw-go/internal/driver"
	"github.com/jhoblitt/rgw-go/internal/lifecycle"
	"github.com/jhoblitt/rgw-go/internal/meta"
	"github.com/jhoblitt/rgw-go/internal/op"
	"github.com/jhoblitt/rgw-go/internal/radosclient"
	"github.com/jhoblitt/rgw-go/internal/radosclient/goceph"
	"github.com/jhoblitt/rgw-go/internal/s3"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephlink"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephsite"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephtap"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephtest"
	"github.com/jhoblitt/rgw-go/internal/testutil/rgwpause"
)

const cold = "COLD"

// Bodies of one stripe, of three, and of two, the least S3 lets a part be that is
// not the last.
var (
	smallBody = strings.Repeat("s", 1000)
	largeBody = strings.Repeat("l", 9<<20)
	partBody  = strings.Repeat("5", 5<<20)
)

// mixedSite is the bucket "mixed" of a site that an rgw-go and a radosgw serve.
// Its placement has the storage class COLD in a pool of its own.
type mixedSite struct {
	*cephsite.Store
	rec     *op.BucketRecord
	rgwGo   *awss3.Client
	radosgw *awss3.Client
}

func newMixedSite(ctx context.Context, versioning types.BucketVersioningStatus, edits ...func(*cephsite.Config)) *mixedSite {
	GinkgoHelper()
	return newMixedSiteOf(ctx, versioning, "", edits...)
}

// newMixedSiteOf is newMixedSite with both classes compressing by compression,
// unless it is "".
func newMixedSiteOf(ctx context.Context, versioning types.BucketVersioningStatus, compression string, edits ...func(*cephsite.Config)) *mixedSite {
	GinkgoHelper()
	const target = "default-placement"
	pools := meta.NewZonePlacementInfo()
	pools.StorageClasses = meta.ZoneStorageClasses{
		meta.StorageClassStandard: {DataPool: &meta.Pool{Name: "standard"}},
		cold:                      {DataPool: &meta.Pool{Name: "cold"}},
	}
	if compression != "" {
		for name, class := range pools.StorageClasses {
			class.CompressionType = &compression
			pools.StorageClasses[name] = class
		}
	}
	cfg := cephsite.Config{
		ZoneGroup: meta.ZoneGroup{IsMaster: true, PlacementTargets: map[string]meta.ZoneGroupPlacementTarget{
			target: {Name: target, StorageClasses: []string{meta.StorageClassStandard, cold}},
		}},
		Params:  meta.ZoneParams{PlacementPools: map[string]meta.ZonePlacementInfo{target: pools}},
		Options: map[string]string{"rgw_multipart_min_part_size": "1", "rgw_lc_debug_interval": "1", "rgw_lc_max_objs": "1"},
	}
	for _, edit := range edits {
		edit(&cfg)
	}
	w := &mixedSite{Store: cephsite.New(ctx, cfg)}
	user := meta.NewUserInfo()
	user.UserID, user.DisplayName = meta.UserID{ID: "alice"}, "Alice"
	user.AccessKeys = map[string]meta.AccessKey{"ALICE": {ID: "ALICE", Secret: "secret", Active: true}}
	w.AddUser(user)
	w.rgwGo = serve(w.Store.Store)
	Expect(w.rgwGo.CreateBucket(ctx, &awss3.CreateBucketInput{Bucket: aws.String("mixed")})).Error().NotTo(HaveOccurred())
	if versioning != "" {
		w.version(ctx, versioning)
	}
	w.radosgw = cephtest.S3Client(rgwpause.Start(ctx, w).URL, "ALICE", "secret")
	return w
}

// serve is a client of an rgw-go over s.
func serve(s *driver.Store) *awss3.Client {
	env := s.Env()
	env.Authz, env.Metrics = op.OwnerOnly{}, op.NopMetrics{}
	srv := httptest.NewServer(s3.NewHandler(env, auth.New(auth.DefaultConfig(), s, s), s3.Config{}))
	DeferCleanup(srv.Close)
	return cephtest.S3Client(srv.URL, "ALICE", "secret")
}

// tapped is a client of another rgw-go on the site, and the tap its requests
// to Ceph go through.
func (w *mixedSite) tapped(ctx context.Context) (*awss3.Client, *cephtap.Tap) {
	GinkgoHelper()
	g, tap, _ := w.tappedStore(ctx)
	return g, tap
}

func (w *mixedSite) tappedStore(ctx context.Context) (*awss3.Client, *cephtap.Tap, *driver.Store) {
	GinkgoHelper()
	cfg := cephlink.Config()
	cfg.Args = w.Args()
	c, err := goceph.Connect(ctx, cfg)
	Expect(err).NotTo(HaveOccurred())
	DeferCleanup(c.Close)
	tap := cephtap.New(c)
	s, err := driver.Open(ctx, tap, cephconf.NewOptions(c), driver.Options{})
	Expect(err).NotTo(HaveOccurred())
	DeferCleanup(s.Close)
	return serve(s), tap, s
}

func (w *mixedSite) version(ctx context.Context, status types.BucketVersioningStatus) {
	GinkgoHelper()
	Expect(w.rgwGo.PutBucketVersioning(ctx, &awss3.PutBucketVersioningInput{
		Bucket: aws.String("mixed"), VersioningConfiguration: &types.VersioningConfiguration{Status: status},
	})).Error().NotTo(HaveOccurred())
	var err error
	w.rec, err = w.GetBucket(ctx, "", "mixed")
	Expect(err).NotTo(HaveOccurred())
}

func (w *mixedSite) bucket(ctx context.Context) *op.BucketRecord {
	GinkgoHelper()
	if w.rec == nil {
		var err error
		w.rec, err = w.GetBucket(ctx, "", "mixed")
		Expect(err).NotTo(HaveOccurred())
	}
	return w.rec
}

func put(ctx context.Context, g *awss3.Client, key, body, class string) {
	GinkgoHelper()
	Expect(g.PutObject(ctx, &awss3.PutObjectInput{
		Bucket: aws.String("mixed"), Key: aws.String(key), Body: strings.NewReader(body), StorageClass: types.StorageClass(class),
	})).Error().NotTo(HaveOccurred())
}

// upload is an upload of a key with its parts sent.
type upload struct {
	key, id, body string
	parts         []types.CompletedPart
}

// begin starts an upload of key through g and sends it parts.
func begin(ctx context.Context, g *awss3.Client, key, class string, parts ...string) *upload {
	GinkgoHelper()
	out, err := g.CreateMultipartUpload(ctx, &awss3.CreateMultipartUploadInput{Bucket: aws.String("mixed"), Key: aws.String(key), StorageClass: types.StorageClass(class)})
	Expect(err).NotTo(HaveOccurred())
	u := &upload{key: key, id: aws.ToString(out.UploadId), body: strings.Join(parts, "")}
	for i, body := range parts {
		u.parts = append(u.parts, u.send(ctx, g, int32(i+1), body)) //nolint:gosec // a part number
	}
	return u
}

func (u *upload) send(ctx context.Context, g *awss3.Client, n int32, body string) types.CompletedPart {
	GinkgoHelper()
	out, err := g.UploadPart(ctx, &awss3.UploadPartInput{
		Bucket: aws.String("mixed"), Key: aws.String(u.key), UploadId: aws.String(u.id), PartNumber: aws.Int32(n), Body: strings.NewReader(body),
	})
	Expect(err).NotTo(HaveOccurred())
	return types.CompletedPart{PartNumber: aws.Int32(n), ETag: out.ETag}
}

func (u *upload) complete(ctx context.Context, g *awss3.Client) (*awss3.CompleteMultipartUploadOutput, error) {
	return g.CompleteMultipartUpload(ctx, &awss3.CompleteMultipartUploadInput{
		Bucket: aws.String("mixed"), Key: aws.String(u.key), UploadId: aws.String(u.id), MultipartUpload: &types.CompletedMultipartUpload{Parts: u.parts},
	})
}

// resend is u with part n sent again through rgw-go, or added after the last,
// in a body of its own. u stays as it is.
func (w *mixedSite) resend(ctx context.Context, u *upload, n int) *upload {
	GinkgoHelper()
	const size = 5 << 20 // every part's
	body := strings.Repeat(string(rune('a'+n)), size)
	if strings.HasPrefix(u.body[min((n-1)*size, len(u.body)):], body) {
		body = strings.ToUpper(body)
	}
	next := *u
	next.parts = append(slices.Clone(u.parts[:n-1]), u.send(ctx, w.rgwGo, int32(n), body)) //nolint:gosec // a part number
	next.parts = append(next.parts, u.parts[min(n, len(u.parts)):]...)
	next.body = u.body[:(n-1)*size] + body + u.body[min(n*size, len(u.body)):]
	return &next
}

// statusOf is the HTTP status of the answer err is, 0 for another error or none.
func statusOf(err error) int {
	if answer, ok := errors.AsType[*awshttp.ResponseError](err); ok {
		return answer.HTTPStatusCode()
	}
	return 0
}

// pool opens a pool of the site's past every gateway.
func (*mixedSite) pool(ctx context.Context, p meta.Pool) radosclient.Pool {
	GinkgoHelper()
	h, err := cephlink.Cluster().Pool(ctx, p.Name, p.NS)
	Expect(err).NotTo(HaveOccurred())
	DeferCleanup(h.Close)
	return h
}

func (w *mixedSite) uploads(ctx context.Context) radosclient.Pool {
	GinkgoHelper()
	return w.pool(ctx, w.ZoneParams().PlacementPools["default-placement"].DataExtraPool)
}

// lapse takes u's lock from the completion that holds it, if any, as the end
// of its term does.
func (w *mixedSite) lapse(ctx context.Context, u *upload) {
	GinkgoHelper()
	const lock = "RGWCompleteMultipart"
	p, oid := w.uploads(ctx), metaOID(w.bucket(ctx), u.key, u.id)
	lockers, err := p.ListLockers(ctx, oid, lock)
	Expect(err).NotTo(HaveOccurred())
	for _, l := range lockers {
		Expect(p.BreakLock(ctx, oid, lock, l.Client, l.Cookie)).To(Succeed())
	}
}

// collect frees all that is queued for the garbage collector.
func (w *mixedSite) collect(ctx context.Context) {
	GinkgoHelper()
	settle(w.Store.Store)
	gc := w.GCWorkerForTest()
	gc.SetNow(func() time.Time { return time.Now().Add(48 * time.Hour) })
	for range 2 {
		Expect(gc.Process(ctx, false)).To(Succeed())
	}
}

// fault is what is wrong with the object of u, of the version given if any:
// a gateway that does not serve its body, or "".
func (w *mixedSite) fault(ctx context.Context, u *upload, version *string) string {
	for name, g := range map[string]*awss3.Client{"rgw-go": w.rgwGo, "radosgw": w.radosgw} {
		out, err := g.GetObject(ctx, &awss3.GetObjectInput{Bucket: aws.String("mixed"), Key: aws.String(u.key), VersionId: version})
		if err != nil {
			return fmt.Sprintf("%s: %v", name, err)
		}
		b, err := io.ReadAll(out.Body)
		if err != nil {
			return fmt.Sprintf("%s: %v", name, err)
		}
		if string(b) != u.body {
			return fmt.Sprintf("%s: %d bytes that are not the upload's %d", name, len(b), len(u.body))
		}
		if err := out.Body.Close(); err != nil {
			return err.Error()
		}
	}
	return ""
}

func (w *mixedSite) stat(ctx context.Context, key string) *op.ObjectState {
	GinkgoHelper()
	st, err := w.StatObject(ctx, w.bucket(ctx), meta.ObjKey{Name: key})
	Expect(err).NotTo(HaveOccurred())
	Expect(st.Exists).To(BeTrue(), "%s is stored", key)
	return st
}

func decodeManifest(b []byte) meta.Manifest {
	GinkgoHelper()
	d := denc.NewDecoder(b)
	m := meta.DecodeManifest(d)
	Expect(d.Err()).NotTo(HaveOccurred())
	return m
}

func encodeManifest(m meta.Manifest) []byte {
	e := denc.NewEncoder()
	m.Encode(e, cephlink.Release())
	return e.Bytes()
}

// record is the record of part n of u, as stored and decoded.
func (w *mixedSite) record(ctx context.Context, u *upload, n uint32) ([]byte, meta.UploadPartInfo) {
	GinkgoHelper()
	read := radosclient.NewReadOp()
	res := read.OmapGetValsByKeys([]string{meta.MultipartPartKey(n)})
	Expect(w.uploads(ctx).Read(ctx, metaOID(w.bucket(ctx), u.key, u.id), read, radosclient.OpFlagNone)).Error().NotTo(HaveOccurred())
	b := res.Values[meta.MultipartPartKey(n)]
	d := denc.NewDecoder(b)
	info := meta.DecodeUploadPartInfo(d)
	Expect(d.Err()).NotTo(HaveOccurred())
	return b, info
}

// recordRule stores the bucket's placement rule in the record of each part of
// u, where an rgw-go once kept it.
func (w *mixedSite) recordRule(ctx context.Context, u *upload) {
	GinkgoHelper()
	records := map[string][]byte{}
	for i := range u.parts {
		n := uint32(i + 1) //nolint:gosec // a part number
		_, info := w.record(ctx, u, n)
		Expect(info.Manifest.HeadPlacementRule).To(BeZero())
		info.Manifest.HeadPlacementRule = w.bucket(ctx).Info.PlacementRule
		e := denc.NewEncoder()
		info.Encode(e, cephlink.Release())
		records[meta.MultipartPartKey(n)] = e.Bytes()
	}
	write := radosclient.NewWriteOp()
	write.OmapSet(records)
	Expect(w.uploads(ctx).Write(ctx, metaOID(w.bucket(ctx), u.key, u.id), write, radosclient.OpFlagNone)).Error().NotTo(HaveOccurred())
}

// setsManifest matches the write of an object's head.
var setsManifest = cephtap.Step(func(st *radosclient.SetXattrStep) bool { return st.Name == meta.AttrManifest })

// uploadChanges are what a client does to an upload of the parts given while a
// completion of it is stalled, before it completes it again through the other
// gateway. Both completions name the parts it left, of which the last three have
// none.
var uploadChanges = []struct {
	name  string
	parts []string
	// before is done before the first completion.
	before, do func(ctx context.Context, w *mixedSite, u *upload) *upload
}{
	{name: "part 2 sent again", parts: twoParts, do: func(ctx context.Context, w *mixedSite, u *upload) *upload { return w.resend(ctx, u, 2) }},
	{name: "part 1 sent again", parts: twoParts, do: func(ctx context.Context, w *mixedSite, u *upload) *upload { return w.resend(ctx, u, 1) }},
	{name: "part 3 added", parts: twoParts, do: func(ctx context.Context, w *mixedSite, u *upload) *upload { return w.resend(ctx, u, 3) }},
	{name: "both parts sent again", parts: twoParts, do: resendBoth},
	// The first completion names parts under prefixes drawn at random, which
	// the second finds only among the parts' past ones.
	{name: "both parts sent again twice", parts: twoParts, before: resendBoth, do: resendBoth},
	{name: "the one part sent again", parts: []string{partBody}, do: func(ctx context.Context, w *mixedSite, u *upload) *upload { return w.resend(ctx, u, 1) }},
}

var twoParts = []string{partBody, partBody}

func resendBoth(ctx context.Context, w *mixedSite, u *upload) *upload {
	GinkgoHelper()
	return w.resend(ctx, w.resend(ctx, u, 1), 2)
}

var _ = Describe("a completion that stalled past its lock while another gateway completed its upload", cephtest.CheckCluster, func() {
	const (
		unversioned = types.BucketVersioningStatus("")
		suspended   = types.BucketVersioningStatusSuspended
	)
	// stall runs an rgw-go's completion of an upload of key that begin starts,
	// has during run before op n of it, its lock lapsed, and returns the upload.
	// No clock tells rgw-go of the stall. fired is whether there was such an op
	// before the look at the lock that follows its head write.
	type stalled struct {
		u     *upload
		fired bool
		at    string
		err   error
	}
	stall := func(ctx context.Context, w *mixedSite, g *awss3.Client, tap *cephtap.Tap, u *upload, n int64, during func()) stalled {
		GinkgoHelper()
		out := stalled{u: u}
		var ops atomic.Int64
		var written atomic.Bool
		arm := tap.On().Every().Before(func(_ context.Context, o cephtap.Op) {
			defer GinkgoRecover()
			if cephtap.Calls("assert_locked")(o) {
				written.Store(true)
			}
			if ops.Add(1) != n || written.Load() {
				return
			}
			out.fired, out.at = true, fmt.Sprintf("%s %s", o.Kind, o.OID)
			w.lapse(ctx, u)
			during()
		}).Send()
		_, out.err = u.complete(ctx, g)
		arm.Disarm()
		return out
	}

	for _, kind := range []struct {
		name       string
		versioning types.BucketVersioningStatus
		over       bool
		class      string
		parts      []string
	}{
		{name: "an unversioned object", versioning: unversioned, parts: []string{"one", "two"}},
		{name: "an unversioned object of one part", versioning: unversioned, parts: []string{"one"}},
		{name: "an unversioned object of another storage class", versioning: unversioned, class: cold, parts: []string{"one", "two"}},
		{name: "an unversioned object over another", versioning: unversioned, over: true, parts: []string{"one", "two"}},
		{name: "a named version", versioning: types.BucketVersioningStatusEnabled, parts: []string{"one", "two"}},
		{name: "the null version", versioning: suspended, parts: []string{"one", "two"}},
		{name: "the null version over another", versioning: suspended, over: true, parts: []string{"one", "two"}},
	} {
		// each has during complete u at every op of the stalled completion in
		// turn, and checks that the object answered 200 for is whole.
		each := func(ctx context.Context, w *mixedSite, during func(ctx context.Context, u *upload) (version *string, err error)) {
			GinkgoHelper()
			g, tap := w.tapped(ctx)
			var bad []string
			n := int64(1)
			for ; ; n++ {
				key := fmt.Sprintf("k%d", n)
				if kind.over {
					put(ctx, w.radosgw, key, "before", "")
				}
				// A part's record keeps what its writer's gateway stored there.
				u := begin(ctx, w.rgwGo, key, kind.class, kind.parts...)
				var version *string
				var other error
				s := stall(ctx, w, g, tap, u, n, func() { version, other = during(ctx, u) })
				if !s.fired {
					break
				}
				w.collect(ctx)
				if why := w.fault(ctx, u, version); why != "" || other != nil {
					bad = append(bad, fmt.Sprintf("op %d (%s), the other answered %v and rgw-go %v: %s", n, s.at, other, s.err, why))
				}
			}
			Expect(n).To(BeNumerically(">", 8), "the ops of a completion before its head stands")
			Expect(bad).To(BeEmpty())
		}
		It("leaves "+kind.name+" that a radosgw completed", func(ctx SpecContext) {
			w := newMixedSite(ctx, kind.versioning)
			each(ctx, w, func(ctx context.Context, u *upload) (*string, error) {
				out, err := u.complete(ctx, w.radosgw)
				if err != nil {
					return nil, err
				}
				return out.VersionId, nil
			})
		}, SpecTimeout(3*time.Minute))
		if kind.versioning != types.BucketVersioningStatusEnabled {
			It("leaves "+kind.name+" that was completed with the placement rule an rgw-go once stored", func(ctx SpecContext) {
				w := newMixedSite(ctx, kind.versioning)
				each(ctx, w, func(ctx context.Context, u *upload) (*string, error) {
					if _, err := u.complete(ctx, w.radosgw); err != nil {
						return nil, err
					}
					st := w.stat(ctx, u.key)
					m := decodeManifest(st.Attrs[meta.AttrManifest])
					m.HeadPlacementRule = w.bucket(ctx).Info.PlacementRule
					head := radosclient.NewWriteOp()
					head.SetXattr(meta.AttrManifest, encodeManifest(m))
					data := w.ZoneParams().PlacementPools["default-placement"].StorageClasses[meta.StorageClassStandard].DataPool
					Expect(w.pool(ctx, *data).Write(ctx, w.bucket(ctx).Info.Bucket.Marker+"_"+u.key, head, radosclient.OpFlagNone)).
						Error().NotTo(HaveOccurred())
					return nil, nil
				})
			}, SpecTimeout(3*time.Minute))
		}
	}

	for _, versioning := range []types.BucketVersioningStatus{unversioned, suspended} {
		in := map[types.BucketVersioningStatus]string{unversioned: "no versions", suspended: "versions suspended"}[versioning]
		// keeps checks that u, answered 200, is whole, now and after a retry of
		// each completion.
		keeps := func(ctx context.Context, w *mixedSite, what string, u, refused *upload, err error) {
			GinkgoHelper()
			w.collect(ctx)
			Expect(w.fault(ctx, u, nil)).To(BeEmpty(), "%s: the object answered 200 for", what)
			Expect(statusOf(err)).To(Equal(http.StatusInternalServerError), "%s: rgw-go's answer: %v", what, err)
			for who, g := range map[string]*awss3.Client{"rgw-go": w.rgwGo, "radosgw": w.radosgw} {
				_, err := refused.complete(ctx, g)
				Expect(statusOf(err)).To(Equal(http.StatusInternalServerError), "%s: a retry of the refused one through %s: %v", what, who, err)
				Expect(u.complete(ctx, g)).Error().NotTo(HaveOccurred(), "%s: a retry of the other through %s", what, who)
			}
			w.collect(ctx)
			Expect(w.fault(ctx, u, nil)).To(BeEmpty(), "%s: after the retries", what)
		}
		for _, over := range []bool{false, true} {
			// rgw-go holds the lock all along, and no clock stands still. The radosgw
			// prepares its index op once rgw-go has looked for such a write.
			It(fmt.Sprintf("leaves the object of other parts that a radosgw's stalled completion lands just before its own, over another %t, in a bucket with %s", over, in), func(ctx SpecContext) {
				w := newMixedSite(ctx, versioning)
				gw := rgwpause.Start(ctx, w)
				late := cephtest.S3Client(gw.URL, "ALICE", "secret")
				g, tap := w.tapped(ctx)
				for i, change := range uploadChanges {
					key := fmt.Sprintf("k%d", i)
					nth := 1 // of the head writes, the first of which takes the key for free
					if over {
						put(ctx, w.radosgw, key, "before", "")
						nth = 2
					}
					u := begin(ctx, w.rgwGo, key, "", change.parts...)
					if change.before != nil {
						u = change.before(ctx, w, u)
					}
					landing := gw.Hold(rgwpause.At{Pool: w.ZoneParams().PlacementPools["default-placement"].IndexPool, Step: "exec rgw.bucket_prepare_op"})
					first := make(chan error, 1)
					go func() { _, err := u.complete(ctx, late); first <- err }()
					Expect(landing.Reached(ctx)).Error().NotTo(HaveOccurred())
					w.lapse(ctx, u)
					n := change.do(ctx, w, u)
					var landed *rgwpause.Hold
					tap.On(setsManifest, cephtap.Object(w.bucket(ctx).Info.Bucket.Marker+"_"+key)).Skip(nth - 1).Before(func(context.Context, cephtap.Op) {
						defer GinkgoRecover()
						landed = gw.Hold(rgwpause.At{Object: metaOID(w.bucket(ctx), key, u.id)})
						Expect(landing.Release()).To(Succeed())
						Expect(landed.Reached(ctx)).Error().NotTo(HaveOccurred())
						Expect(w.stat(ctx, key).Size).To(BeEquivalentTo(len(u.body)))
					}).Send()
					_, err := n.complete(ctx, g)
					Expect(landed.Release()).To(Succeed())
					Expect(<-first).NotTo(HaveOccurred(), "%s: the radosgw's answer", change.name)
					keeps(ctx, w, change.name, u, n, err)
				}
			}, SpecTimeout(3*time.Minute))
		}
		// nth is which of rgw-go's head writes stalls: the first takes the key
		// for free, and the second goes over the object it met there.
		for _, nth := range []int{1, 2} {
			at := fmt.Sprintf("head write %d of its own, while its clock stood still, in a bucket with %s", nth, in)
			// stillStalled completes u through rgw-go and has during run at at.
			stillStalled := func(ctx context.Context, w *mixedSite, g *awss3.Client, tap *cephtap.Tap, u *upload, during func()) error {
				GinkgoHelper()
				tap.On(setsManifest, cephtap.Object(w.bucket(ctx).Info.Bucket.Marker+"_"+u.key)).Skip(nth - 1).Before(func(context.Context, cephtap.Op) {
					defer GinkgoRecover()
					w.lapse(ctx, u)
					during()
				}).Send()
				_, err := u.complete(ctx, g)
				return err
			}
			It("leaves the object of other parts that a radosgw completed before "+at, func(ctx SpecContext) {
				w := newMixedSite(ctx, versioning)
				g, tap := w.tapped(ctx)
				for i, change := range uploadChanges {
					key := fmt.Sprintf("k%d", i)
					put(ctx, w.radosgw, key, "before", "")
					u := begin(ctx, w.rgwGo, key, "", change.parts...)
					if change.before != nil {
						u = change.before(ctx, w, u)
					}
					var n *upload
					err := stillStalled(ctx, w, g, tap, u, func() {
						n = change.do(ctx, w, u)
						Expect(n.complete(ctx, w.radosgw)).Error().NotTo(HaveOccurred())
					})
					keeps(ctx, w, change.name, n, u, err)
				}
			}, SpecTimeout(3*time.Minute))
			It("answers 200 for the same parts that a radosgw completed before "+at, func(ctx SpecContext) {
				w := newMixedSite(ctx, versioning)
				g, tap := w.tapped(ctx)
				put(ctx, w.radosgw, "k", "before", "")
				u := begin(ctx, w.rgwGo, "k", "", partBody, partBody)
				Expect(stillStalled(ctx, w, g, tap, u, func() {
					Expect(u.complete(ctx, w.radosgw)).Error().NotTo(HaveOccurred())
				})).To(Succeed())
				w.collect(ctx)
				Expect(w.fault(ctx, u, nil)).To(BeEmpty())
			}, SpecTimeout(2*time.Minute))
			It("leaves the object that a radosgw completed and moved to another class before "+at, func(ctx SpecContext) {
				w := newMixedSite(ctx, versioning)
				g, tap := w.tapped(ctx)
				put(ctx, w.radosgw, "k", "before", "")
				u := begin(ctx, w.rgwGo, "k", "", partBody, partBody)
				err := stillStalled(ctx, w, g, tap, u, func() {
					Expect(u.complete(ctx, w.radosgw)).Error().NotTo(HaveOccurred())
					Expect(w.radosgw.CopyObject(ctx, &awss3.CopyObjectInput{
						Bucket: aws.String("mixed"), Key: aws.String("k"), CopySource: aws.String("mixed/k"),
						StorageClass: types.StorageClass(cold), MetadataDirective: types.MetadataDirectiveReplace,
					})).Error().NotTo(HaveOccurred())
				})
				Expect(statusOf(err)).To(Equal(http.StatusInternalServerError), "rgw-go's answer: %v", err)
				w.collect(ctx)
				Expect(w.fault(ctx, u, nil)).To(BeEmpty())
				Expect(w.stat(ctx, "k").Manifest.TailPlacement.PlacementRule.StorageClass).To(Equal(cold))
			}, SpecTimeout(2*time.Minute))
			It("leaves the object that another request wrote once the upload was aborted before "+at, func(ctx SpecContext) {
				w := newMixedSite(ctx, versioning)
				g, tap := w.tapped(ctx)
				put(ctx, w.radosgw, "k", "before", "")
				u := begin(ctx, w.rgwGo, "k", "", partBody, partBody)
				err := stillStalled(ctx, w, g, tap, u, func() {
					Expect(w.radosgw.AbortMultipartUpload(ctx, &awss3.AbortMultipartUploadInput{
						Bucket: aws.String("mixed"), Key: aws.String("k"), UploadId: aws.String(u.id),
					})).Error().NotTo(HaveOccurred())
					put(ctx, w.radosgw, "k", "after", "")
				})
				Expect(statusOf(err)).To(Equal(http.StatusInternalServerError), "rgw-go's answer: %v", err)
				w.collect(ctx)
				Expect(w.fault(ctx, &upload{key: "k", body: "after"}, nil)).To(BeEmpty())
			}, SpecTimeout(2*time.Minute))
		}
	}
	It("replaces the object another upload of the same bytes made", func(ctx SpecContext) {
		w := newMixedSite(ctx, unversioned)
		g, tap := w.tapped(ctx)
		u, other := begin(ctx, w.rgwGo, "k", "", "one", "two"), begin(ctx, w.rgwGo, "k", "", "one", "two")
		tap.On(setsManifest).Before(func(context.Context, cephtap.Op) {
			defer GinkgoRecover()
			Expect(other.complete(ctx, w.radosgw)).Error().NotTo(HaveOccurred())
		}).Send()
		Expect(u.complete(ctx, g)).Error().NotTo(HaveOccurred())
		w.collect(ctx)
		Expect(w.stat(ctx, "k").Manifest.Prefix).To(Equal("k." + u.id))
		Expect(w.fault(ctx, u, nil)).To(BeEmpty())
	})
})

// likeRadosgws has write store something at key through an rgw-go and then
// through a radosgw, and compares the manifests that read finds there after
// each, but for what each draws at random.
func (w *mixedSite) likeRadosgws(ctx context.Context, key string, write func(ctx context.Context, g *awss3.Client), read func(ctx context.Context) []byte) {
	GinkgoHelper()
	var got [2][]byte
	for i, g := range []*awss3.Client{w.rgwGo, w.radosgw} {
		write(ctx, g)
		settle(w.Store.Store)
		got[i] = withoutRandom(key, read(ctx))
	}
	Expect(decodeManifest(got[0])).To(Equal(decodeManifest(got[1])), "rgw-go's manifest, and radosgw's")
	Expect(hex.EncodeToString(got[0])).To(Equal(hex.EncodeToString(got[1])))
}

// withoutRandom is the manifest b of key with an x for each character its
// writer drew.
func withoutRandom(key string, b []byte) []byte {
	GinkgoHelper()
	return masked(b, drawnFor(key, decodeManifest(b))...)
}

// drawnFor is what the writer of key's manifest m drew.
func drawnFor(key string, m meta.Manifest) []string {
	drawn := []string{m.Obj.Key.Instance, m.TailInstance}
	prefixes := []string{m.Prefix}
	for _, r := range m.Rules {
		prefixes = append(prefixes, r.OverridePrefix)
	}
	for _, p := range prefixes {
		if tail, ok := strings.CutPrefix(p, "."); ok { // of a tail, or else of a part
			p = strings.TrimSuffix(tail, "_")
		} else {
			p = strings.TrimPrefix(strings.TrimPrefix(p, key+"."), "2~")
		}
		drawn = append(drawn, p)
	}
	return drawn
}

// masked is b with an x for each character of drawn.
func masked(b []byte, drawn ...string) []byte {
	for _, s := range drawn {
		if s != "" && s != meta.NullInstance {
			b = bytes.ReplaceAll(b, []byte(s), bytes.Repeat([]byte("x"), len(s)))
		}
	}
	return b
}

var _ = Describe("the manifest rgw-go stores, beside a radosgw's of the same request", cephtest.CheckCluster, func() {
	for _, versioning := range []types.BucketVersioningStatus{"", types.BucketVersioningStatusEnabled, types.BucketVersioningStatusSuspended} {
		in := map[types.BucketVersioningStatus]string{"": "no versions", types.BucketVersioningStatusEnabled: "versions", types.BucketVersioningStatusSuspended: "versions suspended"}[versioning]
		Describe("in a bucket with "+in, func() {
			var w *mixedSite
			BeforeEach(func(ctx SpecContext) { w = newMixedSite(ctx, versioning) })
			head := func(ctx context.Context) []byte { return w.stat(ctx, "k").Attrs[meta.AttrManifest] }

			for _, class := range []string{"", cold} {
				of := map[string]string{"": "the default class", cold: "another class"}[class]
				It("is the same for a PUT of "+of, func(ctx SpecContext) {
					for _, body := range []string{"", smallBody, largeBody} {
						w.likeRadosgws(ctx, "k", func(ctx context.Context, g *awss3.Client) { put(ctx, g, "k", body, class) }, head)
					}
				})
				It("is the same for a copy to "+of, func(ctx SpecContext) {
					put(ctx, w.radosgw, "small", smallBody, "")
					put(ctx, w.radosgw, "large", largeBody, "")
					put(ctx, w.radosgw, "cold", largeBody, cold)
					Expect(begin(ctx, w.radosgw, "parts", "", partBody, smallBody).complete(ctx, w.radosgw)).Error().NotTo(HaveOccurred())
					for _, src := range []string{"small", "large", "cold", "parts"} {
						By("copying " + src)
						w.likeRadosgws(ctx, "k", func(ctx context.Context, g *awss3.Client) {
							Expect(g.CopyObject(ctx, &awss3.CopyObjectInput{
								Bucket: aws.String("mixed"), Key: aws.String("k"), CopySource: aws.String("mixed/" + src), StorageClass: types.StorageClass(class),
							})).Error().NotTo(HaveOccurred())
						}, head)
					}
				})
				It("is the same for a completed upload to "+of, func(ctx SpecContext) {
					for _, parts := range [][]string{{smallBody}, {largeBody}, {partBody, partBody, smallBody}, {partBody, smallBody, partBody}, {partBody, ""}} {
						w.likeRadosgws(ctx, "k", func(ctx context.Context, g *awss3.Client) {
							Expect(begin(ctx, g, "k", class, parts...).complete(ctx, g)).Error().NotTo(HaveOccurred())
						}, head)
					}
					By("sending a part again")
					for _, n := range []int32{1, 2} {
						w.likeRadosgws(ctx, "k", func(ctx context.Context, g *awss3.Client) {
							u := begin(ctx, g, "k", class, partBody, partBody)
							u.parts[n-1] = u.send(ctx, g, n, largeBody)
							Expect(u.complete(ctx, g)).Error().NotTo(HaveOccurred())
						}, head)
					}
				})
			}
			It("is the same for a copy of an object onto itself", func(ctx SpecContext) {
				for _, class := range []string{"", cold} {
					for _, src := range []string{"put", "completed"} {
						By(fmt.Sprintf("an object %s, to %q", src, class))
						w.likeRadosgws(ctx, "k", func(ctx context.Context, g *awss3.Client) {
							if src == "put" {
								put(ctx, w.radosgw, "k", largeBody, "")
							} else {
								Expect(begin(ctx, w.radosgw, "k", "", partBody, smallBody).complete(ctx, w.radosgw)).Error().NotTo(HaveOccurred())
							}
							Expect(g.CopyObject(ctx, &awss3.CopyObjectInput{
								Bucket: aws.String("mixed"), Key: aws.String("k"), CopySource: aws.String("mixed/k"), StorageClass: types.StorageClass(class),
								MetadataDirective: types.MetadataDirectiveReplace, Metadata: map[string]string{"a": "b"},
							})).Error().NotTo(HaveOccurred())
						}, head)
					}
				}
			})
		})
	}

	It("is the same for a transition", func(ctx SpecContext) {
		w := newMixedSite(ctx, "")
		rule := lifecycle.Rule{ID: "cold", Status: "Enabled", Transitions: map[string]lifecycle.Transition{cold: {Days: "1", StorageClass: cold}}}
		Expect(w.PutBucketAttrs(ctx, w.bucket(ctx), map[string][]byte{op.AttrLC: lcAttr(rule)}, nil)).To(Succeed())
		w.rec = nil
		isCold := func(ctx context.Context) bool {
			return w.stat(ctx, "k").Manifest.TailPlacement.PlacementRule.StorageClass == cold
		}
		for _, src := range []string{smallBody, largeBody, "parts"} {
			w.likeRadosgws(ctx, "k", func(ctx context.Context, g *awss3.Client) {
				if src == "parts" {
					Expect(begin(ctx, w.radosgw, "k", "", partBody, smallBody).complete(ctx, w.radosgw)).Error().NotTo(HaveOccurred())
				} else {
					put(ctx, w.radosgw, "k", src, "")
				}
				for range 10 {
					time.Sleep(2 * time.Second) // two of the site's days
					if g == w.radosgw {
						rgwpause.Admin(ctx, w, "lc", "process")
					} else {
						run, err := w.LCHarnessForTest(time.Now).ClaimForTest(ctx, w.bucket(ctx))
						Expect(err).NotTo(HaveOccurred())
						Expect(run(ctx)).To(Succeed())
					}
					if isCold(ctx) {
						break
					}
				}
				Expect(isCold(ctx)).To(BeTrue(), "the object moved")
			}, func(ctx context.Context) []byte { return w.stat(ctx, "k").Attrs[meta.AttrManifest] })
		}
	}, SpecTimeout(5*time.Minute))

	It("is the same in a part's record, as is the rest of it", func(ctx SpecContext) {
		w := newMixedSite(ctx, "")
		put(ctx, w.radosgw, "src", largeBody, "")
		for _, class := range []string{"", cold} {
			for _, send := range []struct {
				name string
				fn   func(ctx context.Context, g *awss3.Client, u *upload)
			}{
				{"sent once", func(ctx context.Context, g *awss3.Client, u *upload) { u.send(ctx, g, 2, largeBody) }},
				{"empty", func(ctx context.Context, g *awss3.Client, u *upload) { u.send(ctx, g, 2, "") }},
				{"sent twice", func(ctx context.Context, g *awss3.Client, u *upload) {
					u.send(ctx, g, 2, largeBody)
					u.send(ctx, g, 2, smallBody)
				}},
				{"copied", func(ctx context.Context, g *awss3.Client, u *upload) {
					Expect(g.UploadPartCopy(ctx, &awss3.UploadPartCopyInput{
						Bucket: aws.String("mixed"), Key: aws.String("k"), UploadId: aws.String(u.id), PartNumber: aws.Int32(2), CopySource: aws.String("mixed/src"),
					})).Error().NotTo(HaveOccurred())
				}},
			} {
				By(fmt.Sprintf("a part %s, to %q", send.name, class))
				var got [2][]byte
				for i, g := range []*awss3.Client{w.rgwGo, w.radosgw} {
					u := begin(ctx, g, "k", class)
					send.fn(ctx, g, u)
					b, info := w.record(ctx, u, 2)
					modified := denc.NewEncoder()
					modified.Time(info.Modified)
					got[i] = masked(b, append(drawnFor("k", info.Manifest), strings.TrimPrefix(u.id, "2~"), string(modified.Bytes()))...)
				}
				Expect(hex.EncodeToString(got[0])).To(Equal(hex.EncodeToString(got[1])), "rgw-go's record, and radosgw's")
			}
		}
	})

	It("is the same of parts whose records name the placement rule an rgw-go once stored there", func(ctx SpecContext) {
		w := newMixedSite(ctx, "")
		for _, class := range []string{"", cold} {
			for _, parts := range [][]string{{smallBody}, {partBody, largeBody, smallBody}} {
				w.likeRadosgws(ctx, "k", func(ctx context.Context, g *awss3.Client) {
					u := begin(ctx, w.rgwGo, "k", class, parts...)
					w.recordRule(ctx, u)
					Expect(u.complete(ctx, g)).Error().NotTo(HaveOccurred())
					w.collect(ctx)
					Expect(w.fault(ctx, u, nil)).To(BeEmpty())
				}, func(ctx context.Context) []byte { return w.stat(ctx, "k").Attrs[meta.AttrManifest] })
			}
		}
	})
})
