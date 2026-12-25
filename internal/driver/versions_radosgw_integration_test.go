//go:build integration

package driver_test

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/smithy-go/middleware"
	smithyhttp "github.com/aws/smithy-go/transport/http"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	rgwcls "github.com/jhoblitt/rgw-go/internal/cls/rgw"
	"github.com/jhoblitt/rgw-go/internal/denc"
	"github.com/jhoblitt/rgw-go/internal/meta"
	"github.com/jhoblitt/rgw-go/internal/op"
	"github.com/jhoblitt/rgw-go/internal/radosclient"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephtest"
	"github.com/jhoblitt/rgw-go/internal/testutil/rgwpause"
)

// kRadosgw is a radosgw on a spec's site, for requests on the key k, which it
// answers whole between two steps of rgw-go's, or is held within while rgw-go
// goes on (begin). It holds the bucket's record as it was when the spec
// started it.
type kRadosgw struct {
	*rgwpause.Gateway
	c              *site
	client, system *s3.Client
	bucket, shard  string
	head           string // k's object, and the OLH head
	enabled        bool   // the bucket's versioning is
	begun          []*kBegun
}

// wipe removes what the writes of k left, so that a sweep's next case has the
// site as it was without the price of another radosgw. It does nothing and
// returns false while a request is held, which only the radosgw's end ends.
func (r *kRadosgw) wipe() bool {
	GinkgoHelper()
	if slices.ContainsFunc(r.begun, func(b *kBegun) bool { return b.next != kStepAnswer }) {
		return false
	}
	r.begun = nil
	for oid := range r.c.Objects(testDataPool, "") {
		r.c.Remove(testDataPool, "", oid)
	}
	for oid := range r.c.Objects(gcPoolName, gcNS) {
		r.c.Remove(gcPoolName, gcNS, oid)
	}
	r.c.Remove(rookIndexPool, "", r.shard)
	seedShardHeader(r.c, rookIndexPool, r.shard, rgwcls.DirHeader{Stats: map[uint8]rgwcls.CategoryStats{}})
	r.c.ResetCounters()
	return true
}

// radosgwBody is the data of every object kRadosgw puts, and radosgwMissing
// what get answers for a key that is not there.
const radosgwBody, radosgwMissing = "radosgw's", "404"

// startKRadosgw starts a radosgw on c, whose rgw-go's clock has to be at the
// real time or past it.
func startKRadosgw(ctx context.Context, c *site, rec *op.BucketRecord) *kRadosgw {
	GinkgoHelper()
	system := meta.NewUserInfo()
	system.UserID, system.DisplayName, system.System = meta.UserID{ID: "system"}, "System", 1
	system.AccessKeys = map[string]meta.AccessKey{"SYSTEM": {ID: "SYSTEM", Secret: "secret", Active: true}}
	seedUser(c, system, nil, meta.ObjVersion{Ver: 1, Tag: "system"})
	gw, client := startRadosgw(ctx, c, rec)
	return &kRadosgw{
		Gateway: gw, c: c, client: client, system: cephtest.S3Client(gw.URL, "SYSTEM", "secret"),
		bucket: rec.Info.Bucket.Name, shard: indexShardOID(rec, "k"), head: olhHeadOID(meta.ObjKey{Name: "k"}),
		enabled: rec.Info.VersioningEnabled(),
	}
}

// kBucket is the bucket that has k. Its own quota has no limit, in the place of
// the period's of 7 objects: wipe takes objects that both gateways' quota caches
// go on counting.
func kBucket() *op.BucketRecord {
	rec := testBucket(putBucketID, 11)
	rec.Info.Quota = meta.Quota{MaxSize: -1, MaxObjects: -1, Enabled: true}
	return rec
}

// withQuery adds a parameter to a request's query, unless value is "".
func withQuery(name, value string) func(*s3.Options) {
	return s3.WithAPIOptions(func(stack *middleware.Stack) error {
		return stack.Build.Add(middleware.BuildMiddlewareFunc("query "+name,
			func(ctx context.Context, in middleware.BuildInput, next middleware.BuildHandler) (middleware.BuildOutput, middleware.Metadata, error) {
				req, ok := in.Request.(*smithyhttp.Request)
				if ok && value != "" {
					q := req.URL.Query()
					q.Set(name, value)
					req.URL.RawQuery = q.Encode()
				}
				return next.HandleBuild(ctx, in)
			}), middleware.After)
	})
}

// kStep is one of the requests to Ceph that a radosgw's request on k is made
// of.
type kStep string

const (
	kStepPrepare  kStep = "its prepare"
	kStepCreate   kStep = "its first write of the head"
	kStepHead     kStep = "its write of the head"
	kStepRemove   kStep = "its removal of the version's head"
	kStepComplete kStep = "its completion"
	kStepInit     kStep = "its init"
	kStepLink     kStep = "its link"
	kStepUnlink   kStep = "its unlink"
	kStepReadLog  kStep = "its read of the log"
	kStepApply    kStep = "its apply"
	kStepTrim     kStep = "its trim"
	kStepAnswer   kStep = "its answer"
)

// The steps of a request, in radosgw's order, over a key with an OLH, or for
// kPutSteps any key.
var (
	// A PutObject on a bucket whose versioning is enabled reads k's head
	// before its prepare, and again only once its init was refused.
	kPutSteps = []kStep{kStepPrepare, kStepHead, kStepComplete, kStepInit, kStepLink, kStepReadLog, kStepApply, kStepTrim, kStepAnswer}
	// One on any other bucket writes the head as if there were none. Refused,
	// it reads the head and writes over it, and reads it again before its init.
	kNullPutSteps = []kStep{kStepPrepare, kStepCreate, kStepHead, kStepComplete, kStepInit, kStepLink, kStepReadLog, kStepApply, kStepTrim, kStepAnswer}
	// A DeleteObject of a version. An apply that is refused, the head's olh.ver
	// being past the log's epochs, ends this request and a PutObject alike.
	kDeleteSteps = []kStep{kStepInit, kStepUnlink, kStepReadLog, kStepPrepare, kStepRemove, kStepComplete, kStepApply, kStepTrim, kStepAnswer}
)

// kRequest is an S3 request on k, which returns the version it made.
type kRequest struct {
	steps []kStep
	own   bool // its version's head is not k's
	send  func(ctx context.Context) (string, error)
}

// putting is a PutObject of k by client, of a version with a head of its own
// or of the null version, whose head is k's.
func (r *kRadosgw) putting(client *s3.Client, own bool, query ...func(*s3.Options)) kRequest {
	steps := kNullPutSteps
	if own {
		steps = kPutSteps
	}
	return kRequest{steps, own, func(ctx context.Context) (string, error) {
		out, err := client.PutObject(ctx, &s3.PutObjectInput{
			Bucket: aws.String(r.bucket), Key: aws.String("k"), Body: strings.NewReader(radosgwBody),
		}, query...)
		if err != nil {
			return "", err
		}
		return aws.ToString(out.VersionId), nil
	}}
}

// aPut is a PutObject of k that names versionId=instance, or none for "".
// Only a bucket whose versioning is not enabled writes the version named.
func (r *kRadosgw) aPut(instance string) kRequest {
	return r.putting(r.client, r.enabled || instance != "" && instance != meta.NullInstance, withQuery("versionId", instance))
}

// aPutOf is a PutObject of k whose version is instance on a bucket whose
// versioning is enabled. Only a system user's request chooses one, as one that
// syncs a version from another zone does
// (https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_op.h#L2117-L2143 at v19.2.7,
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_op.h#L2280-L2306 at v20.2.4).
func (r *kRadosgw) aPutOf(instance string) kRequest {
	return r.putting(r.system, true, withQuery("rgwx-version-id", instance))
}

// aDeleteOf is a DeleteObject of k's version instance.
func (r *kRadosgw) aDeleteOf(instance string) kRequest {
	return kRequest{kDeleteSteps, true, func(ctx context.Context) (string, error) {
		_, err := r.client.DeleteObject(ctx, &s3.DeleteObjectInput{
			Bucket: aws.String(r.bucket), Key: aws.String("k"), VersionId: aws.String(instance),
		})
		return instance, err
	}}
}

// put has radosgw answer aPut(instance), and mustPut one that names no version
// and succeeds.
func (r *kRadosgw) put(ctx context.Context, instance string) (string, error) {
	GinkgoHelper()
	return r.begin(ctx, r.aPut(instance), kStepAnswer).end(ctx)
}

func (r *kRadosgw) mustPut(ctx context.Context) string {
	GinkgoHelper()
	return r.begin(ctx, r.aPut(""), kStepAnswer).mustEnd(ctx)
}

// putAtEpoch is a put of k that links its version at the OLH epoch given, as
// a transition of a noncurrent version links it at the version's own. Only a
// system user's request names one (aPutOf).
func (r *kRadosgw) putAtEpoch(ctx context.Context, epoch uint64) string {
	GinkgoHelper()
	return r.begin(ctx, r.putting(r.system, true, withQuery("rgwx-versioned-epoch", strconv.FormatUint(epoch, 10))), kStepAnswer).mustEnd(ctx)
}

// kBegun is a request that a radosgw has begun, held before one of its steps
// or answered.
type kBegun struct {
	r *kRadosgw
	kRequest
	next    kStep
	hold    *rgwpause.Hold // nil once next is kStepAnswer
	isNew   bool           // k had no head when it began
	others  []string       // the ops pending in the index before it could prepare its own
	ops     []string       // those it prepared, once it is held with them pending
	settled bool           // the index has its completion
	done    chan struct{}  // closed once radosgw answered
	version string
	err     error
}

// begin sends radosgw a request, and returns when it is about to send the step
// next, or has answered.
func (r *kRadosgw) begin(ctx context.Context, request kRequest, next kStep) *kBegun {
	GinkgoHelper()
	b := &kBegun{r: r, kRequest: request, isNew: r.c.Object(testDataPool, "", r.head) == nil, others: r.pending(), done: make(chan struct{})}
	r.begun = append(r.begun, b)
	first := b.toward(next)
	b.arm(first)
	go func() {
		defer close(b.done)
		b.version, b.err = request.send(ctx)
	}()
	b.reach(ctx)
	if first != next {
		b.on(ctx, next)
	}
	return b
}

// toward is next, or the link or unlink before it that the request has yet to
// come to. A request that finds another writer's pending attr on the OLH head
// replays the log before it prepares, by the same steps as after its link.
func (b *kBegun) toward(next kStep) kStep {
	link := slices.IndexFunc(b.steps, func(s kStep) bool { return s == kStepLink || s == kStepUnlink })
	if next != kStepAnswer && slices.Index(b.steps, next) > link && slices.Index(b.steps, b.next) < link {
		return b.steps[link]
	}
	return next
}

// on has the request go on until it is about to send the step next, or has
// answered.
func (b *kBegun) on(ctx context.Context, next kStep) {
	GinkgoHelper()
	Expect(slices.Index(b.steps, next)).To(BeNumerically(">", slices.Index(b.steps, b.next)), "%s comes after %s", next, b.next)
	if first := b.toward(next); first != next {
		b.on(ctx, first)
	}
	if !b.past(kStepPrepare) {
		b.others = b.r.pending()
	}
	held := b.hold
	b.arm(next)
	Expect(held.Release()).To(Succeed())
	b.reach(ctx)
}

// end has the request go on to its answer, and returns the version it made.
func (b *kBegun) end(ctx context.Context) (string, error) {
	GinkgoHelper()
	if b.next != kStepAnswer {
		b.on(ctx, kStepAnswer)
	}
	return b.version, b.err
}

// mustEnd is an end that succeeds.
func (b *kBegun) mustEnd(ctx context.Context) string {
	GinkgoHelper()
	version, err := b.end(ctx)
	Expect(err).NotTo(HaveOccurred(), "radosgw's request")
	return version
}

func (b *kBegun) arm(next kStep) {
	GinkgoHelper()
	Expect(b.steps).To(ContainElement(next))
	b.next, b.hold = next, nil
	if next != kStepAnswer {
		b.hold = b.r.Hold(b.at(next))
	}
}

// reach waits for the step next, and for the index completion before it, which
// radosgw does not wait for. A write that radosgw refuses with 404 once it has
// prepared never completes (docs/ceph-upstream-bugs.md, "radosgw answers 404 to
// a write naming versionId=null over a key with no null version").
func (b *kBegun) reach(ctx context.Context) {
	GinkgoHelper()
	if b.hold == nil {
		Eventually(b.done).WithContext(ctx).WithTimeout(30*time.Second).Should(BeClosed(), "radosgw's answer")
		if b.err != nil {
			return
		}
	} else {
		reached, answered := context.WithCancel(ctx)
		defer answered()
		go func() {
			select {
			case <-b.done:
				answered()
			case <-reached.Done():
			}
		}()
		_, err := b.hold.Reached(reached)
		if err != nil && reached.Err() != nil && ctx.Err() == nil {
			Fail(fmt.Sprintf("radosgw answered %q, %v before %s", b.version, b.err, b.next))
		}
		Expect(err).NotTo(HaveOccurred(), "radosgw came to %s", b.next)
	}
	left := func() []string {
		return slices.DeleteFunc(b.r.pending(), func(tag string) bool {
			return slices.Contains(b.others, tag) || b.ops != nil && !slices.Contains(b.ops, tag)
		})
	}
	switch {
	case b.settled || !b.past(kStepPrepare):
	case b.past(kStepComplete):
		Eventually(left).WithContext(ctx).WithTimeout(10*time.Second).WithPolling(5*time.Millisecond).Should(BeEmpty(), "what radosgw's request prepared in the index")
		b.settled = true
	case b.ops == nil:
		b.ops = left()
		Expect(b.ops).NotTo(BeEmpty(), "what radosgw prepared before %s", b.next)
	}
}

// past reports whether the request has sent step.
func (b *kBegun) past(step kStep) bool {
	return slices.Index(b.steps, b.next) > slices.Index(b.steps, step)
}

// at is the request to Ceph that step is.
func (b *kBegun) at(step kStep) rgwpause.At {
	index := func(method string) rgwpause.At {
		return rgwpause.At{Pool: b.r.c.Place(rookIndexPool, ""), Object: b.r.shard, Step: "exec rgw." + method}
	}
	data := func(object, step string) rgwpause.At {
		return rgwpause.At{Pool: b.r.c.Place(testDataPool, ""), Object: object, Step: step}
	}
	switch step {
	case kStepPrepare:
		return index("bucket_prepare_op")
	case kStepCreate:
		return data(b.r.head, "write_full")
	case kStepHead:
		if b.own {
			return data("", "write_full")
		}
		return data(b.r.head, "exec rgw.obj_remove")
	case kStepRemove:
		return data("", "exec rgw.obj_remove")
	case kStepComplete:
		return index("bucket_complete_op")
	case kStepInit:
		if b.isNew && b.own {
			return data(b.r.head, "create")
		}
		return data(b.r.head, "assert_exists")
	case kStepLink:
		return index("bucket_link_olh")
	case kStepUnlink:
		return index("bucket_unlink_instance")
	case kStepReadLog:
		return index("bucket_read_olh_log")
	case kStepApply:
		return data(b.r.head, "cmpxattr "+meta.AttrOLHVer)
	case kStepTrim:
		return index("bucket_trim_olh_log")
	}
	Fail("no request is " + string(step))
	return rgwpause.At{}
}

// pending is the tags of the ops pending on the entries of k's shard that a
// completion names: k's own and its versions'. A list entry holds a copy of
// what was pending when the class made it, until the link that follows.
func (r *kRadosgw) pending() []string {
	GinkgoHelper()
	var tags []string
	for key, b := range r.c.Object(rookIndexPool, "", r.shard).Omap {
		if key == rgwcls.OLHDataKey("k") || strings.HasPrefix(key, "k\x00v") {
			continue
		}
		d := denc.NewDecoder(b)
		en := rgwcls.DecodeDirEntry(d)
		Expect(d.Err()).NotTo(HaveOccurred(), "the entry %q", key)
		for _, p := range en.PendingMap {
			tags = append(tags, p.Tag)
		}
	}
	return tags
}

// get is what a GetObject of k reads, or radosgwMissing.
func (r *kRadosgw) get(ctx context.Context) string {
	GinkgoHelper()
	out, err := r.client.GetObject(ctx, &s3.GetObjectInput{Bucket: aws.String(r.bucket), Key: aws.String("k")})
	var re *smithyhttp.ResponseError
	if errors.As(err, &re) && re.HTTPStatusCode() == http.StatusNotFound {
		return radosgwMissing
	}
	Expect(err).NotTo(HaveOccurred(), "radosgw's GetObject")
	b, err := io.ReadAll(out.Body)
	Expect(errors.Join(err, out.Body.Close())).NotTo(HaveOccurred())
	return string(b)
}

// suggestionsTo decodes every dir_suggest_changes sent to the shard oid.
func suggestionsTo(c *site, oid string) (out []rgwcls.Suggestion) {
	GinkgoHelper()
	for _, w := range c.WritesTo(rookIndexPool, "", oid) {
		for _, st := range w.Steps() {
			x, ok := st.(*radosclient.ExecStep)
			if !ok || x.Method != "dir_suggest_changes" {
				continue
			}
			d := denc.NewDecoder(x.In)
			for d.Remaining() > 0 && d.Err() == nil {
				how := d.U8()
				out = append(out, rgwcls.Suggestion{Op: how &^ rgwcls.SuggestLog, Log: how&rgwcls.SuggestLog != 0, Entry: rgwcls.DecodeDirEntry(d)})
			}
			Expect(d.Err()).NotTo(HaveOccurred())
		}
	}
	return out
}

// landUpdateOn lands on the index shard oid the update a radosgw's listing sent
// while en was its key's plain entry: a dir_suggest_changes with no compare, whose
// entry goes over the version marker the key has by now.
func landUpdateOn(c *site, oid string, en rgwcls.DirEntry) {
	GinkgoHelper()
	c.Apply(rookIndexPool, "", oid, func(w *radosclient.WriteOp, r denc.Release) {
		rgwcls.SuggestChanges(w, []rgwcls.Suggestion{{Op: rgwcls.SuggestUpdate, Entry: en}}, r)
	})
	got, ok := c.Entry(rookIndexPool, "", oid, en.Key.Name)
	Expect(ok).To(BeTrue())
	Expect(got.Flags&rgwcls.FlagVerMarker).To(BeZero(), "the late update is over the marker")
	Expect(got.Exists).To(BeTrue())
}

// logDataOn has the zone of c log its data changes, which a store opened after this
// follows.
func logDataOn(c *site) {
	GinkgoHelper()
	editRoot(c, meta.PeriodOID("period-ceph-objectstore", 1), meta.DecodePeriod, func(p *meta.Period) {
		zg := p.PeriodMap.ZoneGroups["zg-ceph-objectstore"]
		z := zg.Zones[putZoneID]
		z.LogData = true
		zg.Zones[putZoneID] = z
		p.PeriodMap.ZoneGroups["zg-ceph-objectstore"] = zg
	})
}

// datePendingBack has the pending ops of the plain entries names on the index
// shard oid be older than the class's tag timeout, two minutes by the OSD's
// clock
// (https://github.com/ceph/ceph/blob/v19.2.7/src/cls/rgw/cls_rgw_types.h#L21 at v19.2.7,
// https://github.com/ceph/ceph/blob/v20.2.4/src/cls/rgw/cls_rgw_types.h#L24 at v20.2.4).
func datePendingBack(c *site, oid string, names ...string) {
	GinkgoHelper()
	for _, name := range names {
		en, ok := c.Entry(rookIndexPool, "", oid, name)
		Expect(ok).To(BeTrue(), name)
		Expect(en.PendingMap).NotTo(BeEmpty(), name)
		for i := range en.PendingMap {
			at := &en.PendingMap[i].Info.Timestamp
			*at = at.Add(-3 * time.Minute)
		}
		c.PutEntry(rookIndexPool, "", oid, name, en)
	}
}
