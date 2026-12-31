//go:build integration

package driver_test

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"math"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing/synctest"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"golang.org/x/sync/errgroup"

	"github.com/jhoblitt/rgw-go/internal/acl"
	rgwcls "github.com/jhoblitt/rgw-go/internal/cls/rgw"
	"github.com/jhoblitt/rgw-go/internal/cls/version"
	"github.com/jhoblitt/rgw-go/internal/denc"
	"github.com/jhoblitt/rgw-go/internal/driver"
	"github.com/jhoblitt/rgw-go/internal/meta"
	"github.com/jhoblitt/rgw-go/internal/op"
	"github.com/jhoblitt/rgw-go/internal/radosclient"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephlink"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephsched"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephsite"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephtap"
)

// The pools of a schedule's zone, as its Site takes them.
const (
	schedIndex   = "index"
	schedData    = "data"
	schedCold    = "cold"
	schedExtra   = "extra"
	schedRoot    = "root"
	schedGC      = "gc"
	schedControl = "control"

	coldClass = "COLD"
)

// schedPools are the pools that a schedule's judge reads and its setup writes.
var schedPools = []string{schedIndex, schedData, schedCold, schedExtra, schedRoot, schedGC}

// schedLane is a site that one schedule after another has for itself.
type schedLane struct {
	site  *cephsite.Site
	pools map[string]radosclient.Pool // past the tap
	conf  map[string]string
	// written is what the gateways of the schedule under way wrote.
	written *cephtap.Log
	// prepared is which request sent the index operation of a tag.
	prepared sync.Map
}

// newSchedLane stages the site: a zone with a cold class beside STANDARD, and
// the user alice.
func newSchedLane(c radosclient.Cluster) *schedLane {
	GinkgoHelper()
	ctx := context.Background()
	placement := meta.NewZonePlacementInfo()
	placement.IndexPool, placement.DataExtraPool = meta.Pool{Name: schedIndex}, meta.Pool{Name: schedExtra}
	placement.StorageClasses = meta.ZoneStorageClasses{
		meta.StorageClassStandard: {DataPool: &meta.Pool{Name: schedData}},
		coldClass:                 {DataPool: &meta.Pool{Name: schedCold}},
	}
	const target = "default-placement"
	l := &schedLane{pools: map[string]radosclient.Pool{}, conf: map[string]string{}}
	l.site = cephsite.Stage(ctx, cephsite.Config{
		Cluster: c,
		ZoneGroup: meta.ZoneGroup{IsMaster: true, PlacementTargets: map[string]meta.ZoneGroupPlacementTarget{
			target: {Name: target, StorageClasses: []string{meta.StorageClassStandard, coldClass}},
		}},
		Params: meta.ZoneParams{
			DomainRoot: meta.Pool{Name: schedRoot}, GCPool: meta.Pool{Name: schedGC}, ControlPool: meta.Pool{Name: schedControl},
			PlacementPools: map[string]meta.ZonePlacementInfo{target: placement},
		},
	})
	for _, arg := range l.site.Args() {
		name, value, _ := strings.Cut(strings.TrimPrefix(arg, "--"), "=")
		l.conf[strings.ReplaceAll(name, "-", "_")] = value
	}
	for _, name := range schedPools {
		at := l.site.Place(name, "")
		p, err := l.site.Direct.Pool(ctx, at.Name, at.NS)
		Expect(err).NotTo(HaveOccurred())
		DeferCleanup(p.Close)
		l.pools[name] = p
	}
	store, err := l.site.Open(ctx, nil, driver.Options{})
	Expect(err).NotTo(HaveOccurred())
	info := meta.NewUserInfo()
	info.UserID, info.DisplayName = *alice.User, "Alice"
	store.AddUser(info)
	l.written = l.site.Record(cephtap.Writes)
	l.site.Before(func(ctx context.Context, o cephtap.Op) {
		for _, st := range o.Steps() {
			if x, ok := st.(*radosclient.ExecStep); ok && x.Method == "bucket_prepare_op" {
				l.prepared.Store(rgwcls.DecodePrepareOp(denc.NewDecoder(x.In)).Tag, cephsched.Who(ctx))
			}
		}
	}, cephtap.Writes)
	return l
}

// clean removes what a schedule stored: whatever a gateway wrote but for the
// control objects, which the next one's gateways store again, and the bucket.
func (l *schedLane) clean() error {
	type object struct {
		pool         meta.Pool
		oid, locator string
	}
	rec := schedBucket()
	left := map[object]bool{
		{pool: l.site.Place(schedIndex, ""), oid: schedShard(rec)}:              true,
		{pool: l.site.Place(schedIndex, ""), oid: schedShard(schedSources())}:   true,
		{pool: l.site.Place(schedRoot, ""), oid: rec.Info.Bucket.InstanceOID()}: true,
	}
	for _, o := range l.written.Ops() {
		if o.Pool != l.site.Place(schedControl, "") {
			left[object{o.Pool, o.OID, o.Locator}] = true
		}
	}
	g, ctx := errgroup.WithContext(context.Background())
	for o := range left {
		g.Go(func() error {
			p, err := l.site.Direct.Pool(ctx, o.pool.Name, o.pool.NS)
			if err != nil {
				return err
			}
			w := radosclient.NewWriteOp()
			w.Remove()
			if _, err = p.WithLocator(o.locator).Write(ctx, o.oid, w, radosclient.OpFlagNone); errors.Is(err, radosclient.ErrNotFound) {
				err = nil
			}
			return errors.Join(err, p.Close())
		})
	}
	err := g.Wait()
	l.written.Clear()
	l.prepared.Clear()
	l.site.ResetCounters()
	return err
}

// schedBucket is the bucket of every schedule, as a gateway has it in hand.
func schedBucket() *op.BucketRecord { return testBucket("b", 1) }

// schedSources is the bucket of what a schedule copies from. The judge of a key
// counts everything in the key's own.
func schedSources() *op.BucketRecord { return testBucket("src", 1) }

func schedShard(rec *op.BucketRecord) string { return indexShardOID(rec, "k") }

// request is a request of a schedule, with what its judge asks of it. One that
// stored what was there before the schedule began has begun and ended at 0.
type request struct {
	*cephsched.Actor
	// stores is the data a write of the key stores, "" for any other request.
	stores string
	// removes says that the request removes the key's null version, and marks
	// that it leaves a delete marker in its place.
	removes, marks bool
	// rewrites says that the request writes the head of the object it read, and
	// none of data that is new.
	rewrites bool
	// transitions says that the request is a lifecycle transition.
	transitions bool
	// may are the errors that the request can be answered.
	may []error
}

// schedEnv is a schedule on a lane's site: a bucket, whose key k is what it is
// about, and gateways that serve it.
type schedEnv struct {
	*cephsched.Sched
	lane     *schedLane
	rec      *op.BucketRecord
	gateways []*driver.Store
	attrs    map[string][]byte
	// requests are the schedule's, and what was there before them.
	requests []*request
	// unjudged are the kinds of fault that the family leaves out.
	unjudged []string
	// uploadIDs are the uploads whose abort queues their parts, though a
	// request that took the completed head away may have before it. They are
	// not removed twice.
	uploadIDs []string
	// sentBy is the gateway of each write tag that the schedule gave a request.
	sentBy sync.Map
	// kept are the keys of the other bucket that the schedule copies k to.
	kept []string
	// keeps says that the key has the version v1, which nothing here changes.
	keeps bool
	// small has every object fit in its head, without a tail.
	small bool
	// bare says that the key's head has no data when the schedule begins.
	bare bool
}

// schedMust fails the schedule, which its seed then names.
func schedMust(what string, err error) {
	if err != nil {
		panic(fmt.Errorf("%s: %w", what, err))
	}
}

// gatewayName is who gateway i's own work is in a schedule.
func gatewayName(i int) string { return fmt.Sprint("gateway", i) }

// open stores the bucket and opens the gateways. An object of theirs has 64
// bytes in its head and as many in each tail.
func (l *schedLane) open(s *cephsched.Sched, gateways int) *schedEnv {
	e := &schedEnv{Sched: s, lane: l, rec: schedBucket()}
	e.attrs = map[string][]byte{meta.AttrACL: encode(acl.DefaultPolicy(alice, "Alice"))}
	release := cephlink.Release()

	for _, rec := range []*op.BucketRecord{e.rec, schedSources()} {
		shard := radosclient.NewWriteOp()
		shard.Create(true)
		rgwcls.BucketInitIndex(shard)
		schedMust("storing an index", e.write(schedIndex, schedShard(rec), shard))
	}
	e.storeRecord()

	kv := maps.Clone(l.conf)
	kv["rgw_max_chunk_size"], kv["rgw_obj_stripe_size"] = "64", "64"
	kv["rgw_multipart_min_part_size"] = "1"
	for i := range gateways {
		// Its completions are its own in the schedule, not its requests'.
		ctx := cephsched.Named(context.Background(), gatewayName(i))
		st, err := driver.Open(ctx, l.site.Tap, conf(kv), driver.Options{Release: &release})
		schedMust("opening a gateway", err)
		s.Close(func() {
			st.EndLifetimeForTest()
			schedMust("closing a gateway", st.Close())
		})
		st.SetReshardWaitForTest(0)
		// How long a schedule takes is the host's, so nothing is late by itself.
		st.SetLateAfterForTest(math.MaxInt64)
		var n atomic.Int64
		st.SetRandForTest(func(k int) string { v := fmt.Sprintf("g%d%029d", i, n.Add(1)); return v[:min(k, len(v))] })
		driver.SetCondSleepForTest(st, func(ctx context.Context, _ time.Duration) error { return s.Wait(ctx, "backoff") })
		e.gateways = append(e.gateways, st)
	}
	return e
}

// storeRecord stores the bucket's record as it is in the gateways' hands: a
// delete that begins again reads it.
func (e *schedEnv) storeRecord() {
	release := cephlink.Release()
	instance := radosclient.NewWriteOp()
	instance.WriteFull(encodeAt(e.rec.Info, release))
	instance.SetXattr(version.XattrName, encodeAt(meta.ObjVersion{Ver: 1, Tag: "instance"}, release))
	schedMust("storing the instance", e.write(schedRoot, e.rec.Info.Bucket.InstanceOID(), instance))
}

// write stores what no gateway does, past the tap.
func (e *schedEnv) write(pool, oid string, w *radosclient.WriteOp) error {
	_, err := e.lane.pools[pool].Write(context.Background(), oid, w, radosclient.OpFlagNone)
	return err
}

// on matches the operations on an object of the site's.
func (e *schedEnv) on(pool, oid string) cephtap.Match { return e.lane.site.At(pool, "", oid) }

// metaOID is the meta object of the upload of k of that id.
func (e *schedEnv) metaOID(id string) string {
	return e.rec.Info.Bucket.Marker + "__multipart_k." + id + ".meta"
}

func schedKey(instance string) meta.ObjKey { return meta.ObjKey{Name: "k", Instance: instance} }

// headOID is the head of k's version, that of "" the key's OLH, which holds the
// null version too.
func (e *schedEnv) headOID(instance string) string {
	return e.rec.Info.Bucket.Marker + "_" + schedKey(instance).OID()
}

// schedBody is data that says who wrote it, with a tail.
func schedBody(name string) string { return strings.Repeat(name+".", 1+100/(len(name)+1)) }

func (e *schedEnv) body(name string) string {
	if e.small {
		return name + "."
	}
	return schedBody(name)
}

// tagOf is tag, noted as that of a write that the gateway serves.
func (e *schedEnv) tagOf(gateway int, tag string) string {
	e.sentBy.Store(tag, gateway)
	return tag
}

func (e *schedEnv) put(ctx context.Context, gateway int, instance, data string, p op.PutParams) error {
	p.Attrs, p.Size = e.attrs, int64(len(data))
	p.Tag = e.tagOf(gateway, cmp.Or(p.Tag, "tag-"+instance+data[:strings.IndexByte(data, '.')]))
	_, err := e.gateways[gateway].PutObject(ctx, e.rec, schedKey(instance), strings.NewReader(data), p)
	return err
}

func (e *schedEnv) remove(ctx context.Context, gateway int, instance string) error {
	return e.removeAs(ctx, gateway, instance, op.DeleteParams{Again: permitted})
}

// removeAs is remove with a delete's own params.
func (e *schedEnv) removeAs(ctx context.Context, gateway int, instance string, p op.DeleteParams) error {
	_, err := e.gateways[gateway].DeleteObject(ctx, e.rec, schedKey(instance), p)
	return err
}

// suspended makes the bucket's versioning suspended, with the version v1 of k
// and, over it, a null version of the request "old".
func (e *schedEnv) suspended() {
	e.rec.Info.Flags |= meta.BucketVersioned
	schedMust("putting v1", e.put(context.Background(), 0, "v1", e.body("one"), op.PutParams{}))
	e.keeps = true
	e.rec.Info.Flags |= meta.BucketVersionsSuspended
	e.storeRecord()
	e.old()
}

// onlyNull removes the version v1, so that the null version is the key's only
// one and a removal of it clears the key's OLH.
func (e *schedEnv) onlyNull() {
	schedMust("removing v1", e.remove(context.Background(), 0, "v1"))
	e.keeps = false
}

// old stores the data that the schedule finds.
func (e *schedEnv) old() {
	data := e.body("old")
	schedMust("putting the old data", e.put(context.Background(), 0, "", data, op.PutParams{}))
	e.requests = append(e.requests, &request{Actor: &cephsched.Actor{Name: "old", Done: true}, stores: data})
}

// writes has a PUT of k's null version in the schedule.
func (e *schedEnv) writes(gateway int, name string, p op.PutParams) *request {
	r := &request{stores: e.body(name), may: []error{op.ErrSlowDown}}
	if p.IfMatch != "" {
		r.may = append(r.may, op.ErrNoSuchKey, op.ErrPreconditionFailed)
	}
	r.Actor = e.Go(name, func(ctx context.Context) error { return e.put(ctx, gateway, "", r.stores, p) })
	e.requests = append(e.requests, r)
	return r
}

// deletes has a DELETE of k's instance in the schedule, which removes the null
// version.
func (e *schedEnv) deletes(gateway int, name, instance string) *request {
	return e.deletesAs(gateway, name, instance, op.DeleteParams{Again: permitted})
}

// deletesAs is deletes with a delete's own params.
func (e *schedEnv) deletesAs(gateway int, name, instance string, p op.DeleteParams) *request {
	r := &request{removes: true, marks: instance == "" && e.rec.Info.Versioned()}
	// The client is answered 204 to the first two (answered204).
	r.may = []error{op.ErrNoSuchKey, op.ErrConcurrentModification, op.ErrSlowDown}
	r.Actor = e.Go(name, func(ctx context.Context) error { return e.removeAs(ctx, gateway, instance, p) })
	e.requests = append(e.requests, r)
	return r
}

// gets has a GET of k in the schedule, which follows the key's OLH.
func (e *schedEnv) gets(gateway int, name string) *request {
	r := &request{may: []error{op.ErrNoSuchKey}}
	r.Actor = e.Go(name, func(ctx context.Context) error {
		_, err := e.gateways[gateway].StatObject(ctx, e.rec, schedKey(""))
		return err
	})
	e.requests = append(e.requests, r)
	return r
}

// answers says what each request was answered.
func (e *schedEnv) answers() string {
	var out []string
	for _, r := range e.requests {
		if r.Name != "old" {
			out = append(out, r.Name+"="+answer(r.Actor))
		}
	}
	return strings.Join(out, " ")
}

func answer(a *cephsched.Actor) string {
	switch err := a.Err; {
	case !a.Done:
		return "died"
	case err == nil:
		return "OK"
	case errors.Is(err, op.ErrSlowDown):
		return "SlowDown"
	case errors.Is(err, op.ErrNoSuchKey):
		return "NoSuchKey"
	case errors.Is(err, op.ErrConcurrentModification):
		return "ConcurrentModification"
	default:
		return fmt.Sprintf("(%v)", err)
	}
}

// rest brings the key to rest: it is what is left once the passes over the
// bucket's record of canceled removals have run, each past the age at which
// one takes them up, and a GET has followed the key's OLH.
func (e *schedEnv) rest(passes int) {
	ctx := context.Background()
	for range passes {
		time.Sleep(130*time.Second + driver.UnlistedSettle)
		_, err := e.gateways[0].RelistUnlistedForTest(ctx, e.rec)
		schedMust("a pass over the bucket's record", err)
	}
	if _, err := e.gateways[0].StatObject(ctx, e.rec, schedKey("")); err != nil && !errors.Is(err, op.ErrNoSuchKey) {
		schedMust("following the key's OLH", err)
	}
	e.settled()
}

// settled waits for the gateways' completions, which nothing holds any more.
// The first look at them comes when all of them have ended but those that wait
// for a time, so that the clock stands where it stands in every run.
func (e *schedEnv) settled() {
	for range 1000 {
		synctest.Wait()
		if !slices.ContainsFunc(e.gateways, func(s *driver.Store) bool { return s.PendingCompletionsForTest() > 0 }) {
			return
		}
		time.Sleep(time.Millisecond)
	}
	schedMust("settling the index", errors.New("a gateway's completions do not end"))
}

// The sizes of a run of schedules, which make check-schedules sets.
const (
	schedulesEnv   = "RGW_GO_SCHEDULES"
	firstSeedEnv   = "RGW_GO_SCHEDULES_FIRST"
	atOnceEnv      = "RGW_GO_SCHEDULES_AT_ONCE"
	schedulesLanes = 32
	// staleAfter ends a long run of a family with few orders.
	staleAfter = 1000
)

func fromEnv(name string, or int) int {
	GinkgoHelper()
	v := os.Getenv(name)
	if v == "" {
		return or
	}
	n, err := strconv.Atoi(v)
	Expect(err).NotTo(HaveOccurred(), name)
	return n
}

const (
	// floorOf is how many schedules of a family have come to half as many
	// different orders, and floorSteps the steps that a schedule takes at least
	// on average. Schedules whose operations nobody holds come to a handful of
	// orders in as many, or take the steps of their requests' beginnings alone.
	floorOf    = 120
	floorSteps = 10
)

// schedules is runSchedules with as many schedules as the environment says, from
// the seed it says, and seeds of them, from 0, in the suite.
func schedules(name string, seeds int, family func(l *schedLane, s *cephsched.Sched) cephsched.Outcome) *cephsched.Report {
	GinkgoHelper()
	seeds = fromEnv(schedulesEnv, seeds)
	Expect(seeds).To(BeNumerically(">", 0), "%s: no schedule shows nothing", schedulesEnv)
	report := runSchedules(name, fromEnv(firstSeedEnv, 0), seeds, family)
	Expect(report.Orders).To(BeNumerically(">=", min(report.Schedules, floorOf)/2), "different orders of %d schedules", report.Schedules)
	Expect(report.Steps).To(BeNumerically(">=", floorSteps*report.Schedules), "steps of %d schedules", report.Schedules)
	return report
}

// runSchedules runs schedules of a family and reports what they came to, of
// the suite's share only when the spec fails.
func runSchedules(name string, first, seeds int, family func(l *schedLane, s *cephsched.Sched) cephsched.Outcome) *cephsched.Report {
	GinkgoHelper()
	// Hundreds of schedules log more than anybody reads.
	defer slog.SetDefault(slog.Default())
	slog.SetDefault(slog.New(slog.DiscardHandler))
	report := cephsched.Run(cephsched.Config{
		Client: cephlink.Cluster(), AtOnce: min(seeds, fromEnv(atOnceEnv, schedulesLanes)), Seeds: seeds, Stale: staleAfter,
		First: uint64(first), //nolint:gosec // a seed
		Stage: func(c radosclient.Cluster) cephsched.Lane {
			l := newSchedLane(c)
			return cephsched.Lane{
				Tap: l.site.Tap, Clean: l.clean, Steps: takesTurns,
				Run: func(s *cephsched.Sched) cephsched.Outcome { return family(l, s) },
			}
		},
	})
	came, seen := report.String(), ReportEntryVisibilityFailureOrVerbose
	if os.Getenv(schedulesEnv) != "" {
		seen = ReportEntryVisibilityAlways
	}
	if seeds == 1 {
		came += report.Last.String()
	}
	AddReportEntry(fmt.Sprintf("SCHEDULES %s on %s", name, cephlink.Release()), came, seen)
	Expect(report.Err()).NotTo(HaveOccurred())
	return report
}

// takesTurns is every operation but the data of a tail, which nobody knows of
// before a head names it.
func takesTurns(o cephtap.Op) bool {
	return o.Kind != cephtap.KindWrite || slices.ContainsFunc(o.Steps(), func(st radosclient.Step) bool {
		switch st.(type) {
		case *radosclient.WriteFullStep, *radosclient.WriteStep, *radosclient.SetAllocHintStep, *radosclient.CreateStep:
			return false
		}
		return true
	})
}
