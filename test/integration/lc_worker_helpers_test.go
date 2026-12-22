//go:build integration

package integration_test

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"iter"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	awss3 "github.com/aws/aws-sdk-go-v2/service/s3"
	s3types "github.com/aws/aws-sdk-go-v2/service/s3/types"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"golang.org/x/sync/errgroup"

	rgwcls "github.com/jhoblitt/rgw-go/internal/cls/rgw"
	"github.com/jhoblitt/rgw-go/internal/denc"
	"github.com/jhoblitt/rgw-go/internal/meta"
	"github.com/jhoblitt/rgw-go/internal/op"
	"github.com/jhoblitt/rgw-go/internal/radosclient"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephtest"
)

// lcWorkerEntity is the cephx entity gateway's lifecycle worker runs as.
// hack/rooket/no-lc-worker.sh finds a worker a run left behind by it, so the
// cluster's name is in it: two clusters can run their workers on one host.
func lcWorkerEntity(gateway string) string {
	return "client.rgw.lc-worker." + manifest.RooketName + "." + gateway
}

// lcWorker is a gateway a spec runs for its lifecycle workers alone, beside
// the two deployed gateways, whose workers stay off and which serve the
// spec's requests.
type lcWorker struct {
	*cephtest.Kept
	name string
}

// lcAct is one thing a worker says it did: the bucket's name, the key and
// the instance as it listed them, "" for the null version.
type lcAct struct{ bucket, key, instance string }

// lcWorkerRun is how a worker differs from its deployed gateway.
type lcWorkerRun struct {
	// day is rgw_lc_debug_interval, a lifecycle day.
	day time.Duration
	// delay is rgw_lc_thread_delay, which both gateways wait after a listing
	// page.
	delay time.Duration
	// workers is rgw_lc_max_worker and slots rgw_lc_max_wp_worker, the
	// entries a worker acts on at once; 0 leaves the deployed gateway's.
	workers, slots int
	// stops are where the worker stops, or is killed, in turn.
	stops []lcStop
}

// lcStop is a point a worker stops at without being told to, so that a slow
// kubectl exec does not decide how far it gets: once it has acted on acts
// keys under under, or with acts 0 at the end of a pass. A spec waits for it
// with AwaitStop, and then goes by what the bucket holds, not by the log,
// whose end may be on its way.
type lcStop struct {
	sig   syscall.Signal
	acts  int
	under string
}

// cephtestStops is r's stops in the log of gateway's worker.
func (r lcWorkerRun) cephtestStops(gateway string) []cephtest.Stop {
	stops := make([]cephtest.Stop, len(r.stops))
	for i, s := range r.stops {
		lines, pattern := s.acts, ""
		switch {
		case s.acts == 0:
			lines, pattern = 1, lcPassEnd[gateway]
		case gateway == "radosgw":
			pattern = `(DELETED|TRANSITIONED):.*\]\):` + s.under
		default:
			pattern = `"msg":"(` + strings.Join(lcActed, "|") + `)".*"key":"` + s.under
		}
		stops[i] = cephtest.Stop{Signal: s.sig, Lines: lines, Pattern: pattern}
	}
	return stops
}

func (r lcWorkerRun) options() map[string]string {
	o := map[string]string{
		"rgw_enable_lc_threads": "true",
		"rgw_lc_debug_interval": strconv.Itoa(int(r.day / time.Second)),
		"rgw_lc_thread_delay":   strconv.FormatInt(r.delay.Milliseconds(), 10),
		// A worker killed while it held a shard's lock leaves it for this
		// long, 90 s by default, many of these days.
		"rgw_lc_lock_max_time": "5",
	}
	if r.workers > 0 {
		o["rgw_lc_max_worker"] = strconv.Itoa(r.workers)
	}
	if r.slots > 0 {
		o["rgw_lc_max_wp_worker"] = strconv.Itoa(r.slots)
	}
	return o
}

// deployedOptions is every option the monitors hold for entity, a deployed
// gateway's, by name.
func deployedOptions(ctx context.Context, entity string) map[string]string {
	GinkgoHelper()
	var got map[string]struct {
		Value string `json:"value"`
	}
	out := cephCmd(ctx, "config", "get", entity, "-f", "json")
	Expect(json.Unmarshal([]byte(out), &got)).To(Succeed(), "ceph config get %s: %s", entity, out)
	Expect(got).To(HaveKey("rgw_enable_lc_threads"), "the options of %s", entity)
	Expect(got["rgw_enable_lc_threads"].Value).To(Equal("false"),
		"%s's own lifecycle workers must be off: run make lc-mode RELEASE=%s LC=off", entity, manifest.Release)
	opts := make(map[string]string, len(got))
	for k, v := range got {
		opts[k] = v.Value
	}
	return opts
}

// radosgwOwnArgs are the arguments of the deployed radosgw its worker does
// not take: its identity, its frontend, and what names the pod it runs in, a
// file or an environment variable the toolbox does not have. Any other
// reaches the worker as it is.
var radosgwOwnArgs = []string{
	"id", "keyring", "host", "service_unique_id", "rgw_frontends", "rgw_mime_types_file",
	"mon_host", "mon_initial_members", "foreground", "setuser", "setgroup",
}

// deployedRadosgwArgs is the deployed radosgw's command line but for
// radosgwOwnArgs, read from its container.
func deployedRadosgwArgs(ctx context.Context, deploy string) []string {
	GinkgoHelper()
	var args []string
	out := kubectl(ctx, "-n", "rook-ceph", "get", deploy, "-o", `jsonpath={.spec.template.spec.containers[?(@.name=="rgw")].args}`)
	Expect(json.Unmarshal(out, &args)).To(Succeed(), "%s's arguments: %s", deploy, out)
	kept := slices.DeleteFunc(slices.Clone(args), func(a string) bool {
		name, _, _ := strings.Cut(strings.TrimPrefix(a, "--"), "=")
		return slices.Contains(radosgwOwnArgs, strings.ReplaceAll(name, "-", "_"))
	})
	for _, a := range kept {
		Expect(a).To(HavePrefix("--"), "an argument of %s that is no option", deploy)
		Expect(a).NotTo(ContainSubstring("$("), "an argument of %s that its pod's environment fills in; add it to radosgwOwnArgs or give the worker its value", deploy)
	}
	return kept
}

// startLCWorker starts gateway's lifecycle worker with run over the options
// and arguments of the deployed gateway of that name, until the node that
// started it ends. A radosgw is the release's own, run in the toolbox, which
// runs the cluster's image; an rgw-go is built from this tree. The worker
// serves no spec's request, on a loopback port of its own. It must be the
// only one of its gateway, and own are the only buckets with a lifecycle
// configuration, since it works through every one the zone has.
func startLCWorker(ctx context.Context, gateway string, run lcWorkerRun, own ...meta.BucketID) *lcWorker {
	GinkgoHelper()
	return prepareLCWorker(ctx, gateway, run, own...)(ctx)
}

// prepareLCWorker does all of startLCWorker that comes before the worker's
// process, and returns what starts it, for a spec that has a lifecycle day
// running by then.
func prepareLCWorker(ctx context.Context, gateway string, run lcWorkerRun, own ...meta.BucketID) func(context.Context) *lcWorker {
	GinkgoHelper()
	expectOnlyLCBuckets(ctx, own)
	entity := lcWorkerEntity(gateway)
	deploy, from := "", "client.rgw.rgw-go"
	if gateway == "radosgw" {
		deploy, from = radosgwDeployment(ctx)
	}
	opts := deployedOptions(ctx, from)
	delete(opts, "rgw_frontends")
	maps.Copy(opts, run.options())

	var auth []struct {
		Caps map[string]string `json:"caps"`
	}
	out := cephCmd(ctx, "auth", "get", from, "-f", "json")
	Expect(json.Unmarshal([]byte(out), &auth)).To(Succeed(), "the caps of %s", from)
	Expect(auth).To(HaveLen(1), "the caps of %s", from)
	create := []string{"auth", "get-or-create", entity}
	for _, daemon := range slices.Sorted(maps.Keys(auth[0].Caps)) {
		create = append(create, daemon, auth[0].Caps[daemon])
	}
	keyring := cephCmd(ctx, create...) + "\n"
	DeferCleanup(func(ctx context.Context) { tryCeph(ctx, "auth", "rm", entity) }, NodeTimeout(time.Minute))

	args := []string{"--name=" + entity}
	for _, k := range slices.Sorted(maps.Keys(opts)) {
		args = append(args, "--"+strings.ReplaceAll(k, "_", "-")+"="+opts[k])
	}
	w := &lcWorker{name: gateway}
	if gateway == "radosgw" {
		file := "/tmp/" + entity + ".keyring"
		toolboxIn(ctx, []byte(keyring), "sh", "-c", `umask 077 && cat >"$0"`, file)
		DeferCleanup(func(ctx context.Context) { toolboxIn(ctx, nil, "rm", "-f", file) }, NodeTimeout(time.Minute))
		argv := slices.Concat([]string{"/usr/bin/radosgw"}, deployedRadosgwArgs(ctx, deploy), args, []string{
			"--keyring=" + file, "--foreground", "--rgw-frontends=beast endpoint=127.0.0.1:17480",
			"--admin-socket=", "--log-to-file=false", "--log-to-stderr=true", "--err-to-stderr=true", "--debug-rgw=1", "--debug-rgw-lifecycle=5",
		})
		via := []string{cmp.Or(os.Getenv("RGW_GO_TEST_ROOKET"), "rooket"), "kubectl", "-n", "rook-ceph", "exec", "-i", "deploy/rook-ceph-tools", "--"}
		return func(ctx context.Context) *lcWorker {
			GinkgoHelper()
			w.Kept = cephtest.StartKept(ctx, via, append(os.Environ(), "ROOKET_NAME="+manifest.RooketName), run.cephtestStops(gateway), argv)
			w.awaitLog(ctx, "the radosgw worker's version", func(log []byte) bool { return radosgwBuild.Match(log) })
			build := radosgwBuild.FindSubmatch(w.log())
			Expect(string(build[1])).To(Equal(manifest.CephVersion), "the version of the radosgw worker, which must be the release's")
			AddReportEntry("lifecycle worker radosgw", string(build[0]))
			return w
		}
	}

	file := filepath.Join(GinkgoT().TempDir(), "keyring")
	Expect(os.WriteFile(file, []byte(keyring), 0o600)).To(Succeed())
	return func(ctx context.Context) *lcWorker {
		GinkgoHelper()
		w.Kept = cephtest.StartKeptRGWGo(ctx, cephtest.Serve, run.cephtestStops(gateway), slices.Concat([]string{"--", "-c", conf}, manifest.AdminFlags(), args, []string{
			"--keyring=" + file, "--rgw-frontends=beast endpoint=" + loopbackAddr(ctx),
		}), "RGW_GO_LOG_LEVEL=debug", "RGW_GO_LOG_FORMAT=json")
		w.awaitLog(ctx, "the rgw-go worker to serve", func([]byte) bool { return w.serving() != "" })
		AddReportEntry("lifecycle worker rgw-go", "built from this tree: "+w.serving())
		return w
	}
}

// expectOnlyLCBuckets requires every lifecycle entry of the zone to be one
// of own's, or of a bucket that is gone.
func expectOnlyLCBuckets(ctx context.Context, own []meta.BucketID) {
	GinkgoHelper()
	for key := range allLCEntries(ctx) {
		name := strings.Split(key, ":")
		if slices.ContainsFunc(own, func(b meta.BucketID) bool { return key == b.Tenant+":"+b.Name+":"+b.Marker }) {
			continue
		}
		rec, err := store.GetBucket(ctx, name[0], name[1])
		if err != nil {
			Expect(err).To(MatchError(op.ErrNoSuchBucket), "GetBucket %s", key)
			continue
		}
		Expect(rec.Info.Bucket.Marker).NotTo(Equal(name[2]), "a worker would act on %s, which is not this spec's", key)
	}
}

// log is what w has written so far.
func (w *lcWorker) log() []byte { return w.Session.Out.Contents() }

// awaitLog waits until ok holds for w's log, and fails at once when w exits.
func (w *lcWorker) awaitLog(ctx context.Context, what string, ok func(log []byte) bool) {
	GinkgoHelper()
	Eventually(func() bool {
		if code := w.Session.ExitCode(); code != -1 && !ok(w.log()) {
			StopTrying(fmt.Sprintf("the %s worker exited %d", w.name, code)).Now()
		}
		return ok(w.log())
	}).WithContext(ctx).WithTimeout(time.Minute).WithPolling(20*time.Millisecond).Should(BeTrue(), "waiting for %s", what)
}

// lcRecord is what the specs read of a record of rgw-go's JSON log.
type lcRecord struct {
	Msg, Bucket, Key, Instance string
}

// records is rgw-go's log, record by record.
func (w *lcWorker) records() iter.Seq2[lcRecord, string] {
	return func(yield func(lcRecord, string) bool) {
		for l := range strings.Lines(string(w.log())) {
			var r lcRecord
			if json.Unmarshal([]byte(l), &r) == nil && !yield(r, l) {
				return
			}
		}
	}
}

// logged is how many records of rgw-go's log have the message msg.
func (w *lcWorker) logged(msg string) int {
	n := 0
	for r := range w.records() {
		if r.Msg == msg {
			n++
		}
	}
	return n
}

// serving is the line rgw-go logs once it serves, "" until then.
func (w *lcWorker) serving() string {
	for r, line := range w.records() {
		if r.Msg == "serving" {
			return line
		}
	}
	return ""
}

var (
	// radosgwBuild is the line radosgw starts its log with.
	radosgwBuild = regexp.MustCompile(`ceph version ([0-9.]+)\S* \([0-9a-f]+\) .*process radosgw`)
	// radosgwActed is what the worker's expirations and transitions log at
	// level 2
	// (https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_lc.cc#L1184-L1204 at v19.2.7,
	// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_lc.cc#L1204-L1224 at v20.2.4):
	// the bucket, tenant:name[id]), and the key, name[instance], or the name
	// alone for the null version.
	radosgwActed = regexp.MustCompile(`(?m) (?:DELETED: ?(?:current is-dm )?|TRANSITIONED:)[^:\s]*:([^\[\s]+)\[\S*?\]\):(\S+?)(?:\[([^\]\s]*)\])? `)
	// radosgwClaimed is the worker's claim, logged at level 5 once the entry
	// is stored
	// (https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_lc.cc#L2410 at v19.2.7,
	// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_lc.cc#L2477 at v20.2.4),
	// with the entry's key: Squid prints the entry's fields between colons
	// (https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_sal.h#L1582-L1585 at v19.2.7),
	// Tentacle names them
	// (https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_lc.cc#L261-L270 at v20.2.4).
	radosgwClaimed = regexp.MustCompile(`RGWLC::process\(\): START entry 2: (?:<ent: bucket=)?([^:]*:[^:]*:[^:;]*)[:;]`)
)

// lcActed are the messages rgw-go logs an action under
// (internal/driver/lc_actions.go, lc_transition.go).
var lcActed = []string{
	"lifecycle removed an expired object", "lifecycle wrote a delete marker over an expired object",
	"lifecycle removed an expired version", "lifecycle transitioned an object",
}

// acts is what w's log says it did, in order.
func (w *lcWorker) acts() []lcAct {
	acts := []lcAct{}
	if w.name == "radosgw" {
		for _, m := range radosgwActed.FindAllSubmatch(w.log(), -1) {
			acts = append(acts, lcAct{bucket: string(m[1]), key: string(m[2]), instance: string(m[3])})
		}
		return acts
	}
	for r := range w.records() {
		if slices.Contains(lcActed, r.Msg) {
			acts = append(acts, lcAct{bucket: strings.Split(r.Bucket, ":")[1], key: r.Key, instance: r.Instance})
		}
	}
	return acts
}

// lcEntryReader reads one bucket's lifecycle entry again and again, for a
// spec that watches it change.
type lcEntryReader struct {
	h        radosclient.Pool
	oid, key string
}

// lcReader is the reader of b's entry, which must exist.
func lcReader(ctx context.Context, b meta.BucketID) lcEntryReader {
	GinkgoHelper()
	es := lcEntries(ctx, b)
	Expect(es).To(HaveLen(1), "%s's lifecycle entries", b.Name)
	return lcEntryReader{h: pool(ctx, store.ZoneParams().LCPool), oid: es[0].shard, key: b.Tenant + ":" + b.Name + ":" + b.Marker}
}

// read is the entry RADOS holds, or the zero one when there is none. It
// fails gm and not the spec, so that an Eventually can poll it.
func (r lcEntryReader) read(ctx context.Context, gm Gomega) rgwcls.LCEntry {
	rop := radosclient.NewReadOp()
	omap := rop.OmapGetValsByKeys([]string{r.key})
	_, err := r.h.Read(ctx, r.oid, rop, radosclient.OpFlagNone)
	gm.Expect(err).NotTo(HaveOccurred(), "reading the omap of %s", r.oid)
	gm.Expect(omap.Err).NotTo(HaveOccurred(), "reading the omap of %s", r.oid)
	v, ok := omap.Values[r.key]
	if !ok {
		return rgwcls.LCEntry{}
	}
	d := denc.NewDecoder(v)
	e := rgwcls.DecodeLCEntry(d)
	gm.Expect(d.Err()).NotTo(HaveOccurred(), "the lifecycle entry %s", r.key)
	return e
}

// lcWatchers is the clients watching the zone's first notify object, which
// every gateway does, by name, each with its address.
func lcWatchers(ctx context.Context) map[string]string {
	GinkgoHelper()
	control := store.ZoneParams().ControlPool
	out := toolboxIn(ctx, nil, "rados", "-p", control.Name, "-N", control.NS, "listwatchers", "notify.0")
	clients := map[string]string{}
	for l := range strings.Lines(string(out)) {
		f := strings.Fields(l)
		Expect(len(f)).To(BeNumerically(">=", 2), "a watcher: %s", l)
		clients[f[1]] = strings.TrimPrefix(f[0], "watcher=")
	}
	return clients
}

// evictLCWorkers has the OSDs drop the watches of every client that was not
// in before, the workers a spec killed. Until they did, for
// osd_client_watch_timeout, each write to a bucket's record would wait for
// them. An OSD drops a blocklisted client's watches with the map that lists
// it (PrimaryLogPG::check_blocklisted_watchers).
func evictLCWorkers(ctx context.Context, before map[string]string) {
	GinkgoHelper()
	for client, addr := range lcWatchers(ctx) {
		if _, ok := before[client]; !ok {
			cephCmd(ctx, "osd", "blocklist", "add", addr, "120")
		}
	}
}

// endLCSpec leaves nothing of a spec behind, once its workers are killed:
// their watches go, then every bucket of lcWorkersUser's through g, each
// with its versions, uploads and lifecycle entry. radosgw-admin user rm
// --purge-data would take these specs' thousands of versions one by one.
func endLCSpec(ctx context.Context, g vGateway, before map[string]string) {
	GinkgoHelper()
	evictLCWorkers(ctx, before)
	list, err := g.s3.ListBuckets(ctx, &awss3.ListBucketsInput{})
	Expect(err).NotTo(HaveOccurred(), "ListBuckets through %s", g.name)
	for _, b := range list.Buckets {
		name := aws.ToString(b.Name)
		uploads, uerr := g.s3.ListMultipartUploads(ctx, &awss3.ListMultipartUploadsInput{Bucket: b.Name})
		Expect(uerr).NotTo(HaveOccurred(), "ListMultipartUploads of %s", name)
		for _, u := range uploads.Uploads {
			_, uerr = g.s3.AbortMultipartUpload(ctx, &awss3.AbortMultipartUploadInput{Bucket: b.Name, Key: u.Key, UploadId: u.UploadId})
			Expect(uerr).NotTo(HaveOccurred(), "AbortMultipartUpload of %s", name)
		}
		eg, egctx := errgroup.WithContext(ctx)
		eg.SetLimit(8)
		for batch := range slices.Chunk(listVersions(ctx, g, name, 1000), 100) {
			ids := make([]s3types.ObjectIdentifier, 0, len(batch))
			for _, v := range batch {
				ids = append(ids, s3types.ObjectIdentifier{Key: aws.String(v.Key), VersionId: aws.String(v.VersionID)})
			}
			eg.Go(func() error {
				out, derr := g.s3.DeleteObjects(egctx, &awss3.DeleteObjectsInput{
					Bucket: b.Name, Delete: &s3types.Delete{Objects: ids, Quiet: aws.Bool(true)}, BypassGovernanceRetention: aws.Bool(true),
				})
				if derr == nil && len(out.Errors) > 0 {
					derr = fmt.Errorf("deleting %s: %s", aws.ToString(out.Errors[0].Key), aws.ToString(out.Errors[0].Message))
				}
				return derr
			})
		}
		Expect(eg.Wait()).To(Succeed(), "emptying %s through %s", name, g.name)
		_, err = g.s3.DeleteBucket(ctx, &awss3.DeleteBucketInput{Bucket: b.Name})
		Expect(err).NotTo(HaveOccurred(), "DeleteBucket of %s through %s", name, g.name)
	}
}

// passesEnded is how many passes over every shard w has finished, which its
// log says for a worker of one thread.
func (w *lcWorker) passesEnded() int {
	return bytes.Count(w.log(), []byte(lcPassEnd[w.name]))
}

// skipped is the keys rgw-go's worker says it came to and left as they were.
func (w *lcWorker) skipped() []string {
	keys := []string{}
	for r := range w.records() {
		if strings.HasPrefix(r.Msg, "lifecycle skips ") {
			keys = append(keys, r.Key)
		}
	}
	return keys
}

// lcPassEnd is what each gateway's worker logs at a pass's end: radosgw the
// line of LCWorker::entry
// (https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_lc.cc#L211 at v19.2.7,
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_lc.cc#L211 at v20.2.4).
var lcPassEnd = map[string]string{"radosgw": "life cycle: stop worker=", "rgw-go": `"msg":"lifecycle: stop"`}

// awaitStop waits until w is seen in the state its n'th stop puts it in.
// What w then waits for takes a few lifecycle days at most.
func (w *lcWorker) awaitStop(ctx context.Context, n int) {
	GinkgoHelper()
	w.AwaitStop(ctx, n, 90*time.Second)
}
