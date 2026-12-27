package gateway

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/jhoblitt/rgw-go/hack/internal/harness"
)

// requestTimeout is how long a request of elbencho's or s3send's may move no
// byte before it is an error: elbencho's --s3reqtimeout fails a request that
// transferred nothing for that long, and s3send's -request-timeout one that
// sent none of its body and received none of its answer, so that a gateway
// that stops answering some threads fails the phase in place of leaving a
// lower rate, and a slow one is measured.
const requestTimeout = 30 * time.Second

// el is elbencho against endpoint as bench, without live statistics.
func (st *state) el(endpoint string, args ...string) harness.Cmd {
	return harness.Cmd{
		Name: st.elbencho,
		Args: append([]string{
			"--s3endpoints", endpoint, "--s3key", benchKey, "--s3region", st.apiName,
			"--s3nocompress", "--s3reqtimeout", strconv.FormatInt(requestTimeout.Milliseconds(), 10), "--nolive",
		}, args...),
		Env: []string{"AWS_SECRET_ACCESS_KEY=" + benchSecret},
	}
}

// send is s3send against endpoint as bench; like elbencho's, its secret
// reaches it through the environment.
func (st *state) send(endpoint string, args ...string) harness.Cmd {
	return harness.Cmd{
		Name: st.s3send,
		Args: append([]string{
			"-endpoint", endpoint, "-key", benchKey, "-region", st.apiName, "-request-timeout", requestTimeout.String(),
		}, args...),
		Env: []string{"AWS_SECRET_ACCESS_KEY=" + benchSecret},
	}
}

// stepKind is what a step of a profile is.
type stepKind int

const (
	// needSpace waits for the data pool to have room for the profile's dataset.
	needSpace stepKind = iota
	// prepare runs an unmeasured command against the gateway: a bucket to
	// create, a set to write for a read phase, objects to remove.
	prepare
	// measure runs a measured phase.
	measure
	// collect collects the tails of the objects a large write left, since the
	// parity options leave nothing else collecting them.
	collect
)

// step is one step of a profile: a kind, and what a command's kinds run.
type step struct {
	kind stepKind
	// what the command does, for messages: a phase's tool and arguments.
	what string
	cmd  harness.Cmd
	// last says the phase is the profile's last, which rgw-go is profiled
	// through.
	last bool
}

// steps are what profile name does, in their order: the whole of what a run
// measures, decided before any of it runs.
func (st *state) steps(name string) []step {
	p := profile{state: st, name: name}
	switch name {
	case "small-put":
		return p.smallPut()
	case "small-get":
		return p.smallGet()
	case "noop":
		return p.noop()
	case "large-put":
		return p.largePut()
	case "large-get":
		return p.largeGet()
	case "comp-small-put":
		return p.smallSendPut("-storage-class", compClass, "-compressible")
	case "comp-small-get":
		return p.compSmallGet()
	case "comp-large-put":
		return p.compLargePut()
	case "comp-large-get":
		return p.compLargeGet()
	case "crc-put":
		return p.smallSendPut("-checksum", "crc32")
	case "ver-put":
		return p.verPut()
	case "ver-get":
		return p.verGet()
	default:
		return p.list()
	}
}

// profile makes the steps of one profile.
type profile struct {
	*state
	name string
}

// prep is an elbencho command that is not measured.
func (p profile) prep(what string, args ...string) step {
	return step{kind: prepare, what: what, cmd: p.el(p.endpoint, args...)}
}

// prepSend is prep for an s3send command.
func (p profile) prepSend(what string, args ...string) step {
	return step{kind: prepare, what: what, cmd: p.send(p.endpoint, args...)}
}

// phase is a measured elbencho phase, which appends its results to the
// profile's json and csv.
func (p profile) phase(last bool, args ...string) step {
	return step{kind: measure, last: last, what: "elbencho " + strings.Join(args, " "), cmd: p.el(p.endpoint, append([]string{
		"--lat", "--latpercent", "--latpercent9s", "1", "--lathisto",
		"--csvfile", filepath.Join(p.dir, p.name+".csv"), "--jsonfile", filepath.Join(p.dir, p.name+".json"),
	}, args...)...)}
}

// sendPhase is a measured s3send put bounded by BENCH_SECONDS, its result in
// <profile>-<label>.json.
func (p profile) sendPhase(last bool, label string, args ...string) step {
	return step{kind: measure, last: last, what: "s3send " + strings.Join(args, " "), cmd: p.send(p.endpoint, append([]string{
		"-op", "put", "-duration", itoa(p.cfg.Seconds) + "s", "-out", filepath.Join(p.dir, p.name+"-"+label+".json"),
	}, args...)...)}
}

// itoa is n in decimal, as elbencho's and httpload's arguments take it.
func itoa(n int64) string {
	return strconv.FormatInt(n, 10)
}

// eachConc is phase at each concurrency.
func (p profile) eachConc(phase func(last bool, threads string) step) []step {
	steps := make([]step, len(p.cfg.Conc))
	for i, t := range p.cfg.Conc {
		steps[i] = phase(i == len(steps)-1, itoa(t))
	}
	return steps
}

// smallPut PUTs 4 KiB objects at each concurrency, BENCH_PUT_OBJECTS per
// thread.
func (p profile) smallPut() []step {
	return append([]step{{kind: needSpace}, p.prep("creating bench-small", "-d", "-t", "1", "bench-small")},
		p.eachConc(func(last bool, t string) step {
			return p.phase(last, "-w", "-t", t, "-n", "0", "-N", itoa(p.cfg.PutObjects),
				"-s", "4k", "-b", "4k", "--timelimit", itoa(p.cfg.Seconds), "bench-small")
		})...)
}

// smallGet GETs 4 KiB objects at each concurrency, looping over a read set
// written first.
func (p profile) smallGet() []step {
	return append([]step{
		{kind: needSpace},
		p.prep(fmt.Sprintf("writing %d x %d objects of 4 KiB to read", p.cfg.Top(), p.cfg.GetObjects),
			"-d", "-w", "-t", itoa(p.cfg.Top()), "-n", "0", "-N", itoa(p.cfg.GetObjects), "-s", "4k", "-b", "4k", "bench-small"),
	}, p.readSmall("bench-small")...)
}

// readSmall GETs 4 KiB objects of bucket at each concurrency, looping over the
// read set already written.
func (p profile) readSmall(bucket string) []step {
	return p.eachConc(func(last bool, t string) step {
		return p.phase(last, "-r", "-t", t, "-n", "0", "-N", itoa(p.cfg.GetObjects),
			"-s", "4k", "-b", "4k", "--timelimit", itoa(p.cfg.Seconds), "--infloop", bucket)
	})
}

// noop runs httpload's anonymous GET / at each concurrency, which radosgw
// answers without touching RADOS.
func (p profile) noop() []step {
	return p.eachConc(func(last bool, t string) step {
		return step{kind: measure, last: last, what: "httpload at " + t, cmd: harness.Cmd{Name: p.httpload, Args: []string{
			"-url", p.endpoint + "/", "-threads", t, "-duration", itoa(p.cfg.Seconds) + "s",
			"-out", filepath.Join(p.dir, "noop-"+t+".json"),
		}}}
	})
}

// largePut PUTs 64 MiB objects, whole and in 8 MiB parts, each write's
// objects removed after it.
func (p profile) largePut() []step {
	return p.largeWrites(func(w largeWrite) step {
		return p.phase(w.parts, "-w", "-t", itoa(p.cfg.LargeThreads), "-n", "0", "-N", itoa(p.cfg.LargeObjects),
			"-s", "64m", "-b", w.block, "--timelimit", itoa(p.cfg.Seconds), w.bucket)
	})
}

// largeWrite is one of a large profile's two writes: 64 MiB objects whole,
// then in 8 MiB parts, which are the last measured, so rgw-go is profiled
// through them.
type largeWrite struct {
	bucket string
	// block is elbencho's -b: the object, or its parts.
	block string
	parts bool
	// label names the write in the file of an s3send result.
	label string
}

// largeWrites makes the buckets, and has write's step for each of the two,
// each time with the space it needs free and its objects removed after it.
func (p profile) largeWrites(write func(largeWrite) step) []step {
	steps := []step{p.prep("creating bench-large and bench-large-mpu", "-d", "-t", "1", "bench-large", "bench-large-mpu")}
	for _, w := range []largeWrite{
		{"bench-large", "64m", false, "whole"},
		{"bench-large-mpu", "8m", true, "parts"},
	} {
		steps = append(steps, step{kind: needSpace}, write(w))
		steps = append(steps, p.removeLarge(w.bucket)...)
	}
	return steps
}

// largeGet reads 64 MiB objects in 4 MiB ranges and whole, looping over a
// set written first.
func (p profile) largeGet() []step {
	return append([]step{
		{kind: needSpace},
		p.prep(fmt.Sprintf("writing %d x %d objects of 64 MiB to read", p.cfg.LargeThreads, p.cfg.LargeObjects),
			"-d", "-w", "-t", itoa(p.cfg.LargeThreads), "-n", "0", "-N", itoa(p.cfg.LargeObjects), "-s", "64m", "-b", "64m", "bench-large"),
	}, p.readLarge()...)
}

// readLarge reads the 64 MiB objects of bench-large in 4 MiB ranges and
// whole, looping over the set already written, and removes them.
func (p profile) readLarge() []step {
	read := func(last bool, block string) step {
		return p.phase(last, "-r", "-t", itoa(p.cfg.LargeThreads), "-n", "0", "-N", itoa(p.cfg.LargeObjects),
			"-s", "64m", "-b", block, "--timelimit", itoa(p.cfg.Seconds), "--infloop", "bench-large")
	}
	return append([]step{read(false, "4m"), read(true, "64m")}, p.removeLarge("bench-large")...)
}

// smallSendPut PUTs 4 KiB objects with s3send at each concurrency,
// BENCH_PUT_OBJECTS per thread, with the s3send flags extra adds: the storage
// class or the checksum that elbencho cannot send.
func (p profile) smallSendPut(extra ...string) []step {
	return append([]step{{kind: needSpace}, p.prep("creating bench-small", "-d", "-t", "1", "bench-small")},
		p.eachConc(func(last bool, t string) step {
			return p.sendPhase(last, t, append([]string{
				"-bucket", "bench-small", "-threads", t, "-objects", itoa(p.cfg.PutObjects), "-size", itoa(objSmall),
			}, extra...)...)
		})...)
}

// compSmallGet GETs 4 KiB objects at each concurrency, looping over a read
// set s3send wrote through compClass first; the reads are small-get's.
func (p profile) compSmallGet() []step {
	return append([]step{
		{kind: needSpace},
		p.prep("creating bench-small", "-d", "-t", "1", "bench-small"),
		p.prepSend(fmt.Sprintf("writing %d x %d objects of 4 KiB through %s to read", p.cfg.Top(), p.cfg.GetObjects, compClass),
			"-op", "put", "-bucket", "bench-small", "-threads", itoa(p.cfg.Top()), "-objects", itoa(p.cfg.GetObjects), "-size", itoa(objSmall),
			"-storage-class", compClass, "-compressible"),
	}, p.readSmall("bench-small")...)
}

// compLargePut PUTs 64 MiB objects through compClass, whole and in 8 MiB
// parts, each write's objects removed after it.
func (p profile) compLargePut() []step {
	return p.largeWrites(func(w largeWrite) step {
		args := []string{
			"-bucket", w.bucket, "-threads", itoa(p.cfg.LargeThreads), "-objects", itoa(p.cfg.LargeObjects), "-size", itoa(objLarge),
			"-storage-class", compClass, "-compressible",
		}
		if w.parts {
			args = append(args, "-block", itoa(objLargePart))
		}
		return p.sendPhase(w.parts, w.label, args...)
	})
}

// compLargeGet reads 64 MiB objects in 4 MiB ranges and whole, looping over a
// set s3send wrote through compClass first; the reads are large-get's.
func (p profile) compLargeGet() []step {
	return append([]step{
		{kind: needSpace},
		p.prep("creating bench-large", "-d", "-t", "1", "bench-large"),
		p.prepSend(fmt.Sprintf("writing %d x %d objects of 64 MiB through %s to read", p.cfg.LargeThreads, p.cfg.LargeObjects, compClass),
			"-op", "put", "-bucket", "bench-large", "-threads", itoa(p.cfg.LargeThreads), "-objects", itoa(p.cfg.LargeObjects), "-size", itoa(objLarge),
			"-storage-class", compClass, "-compressible"),
	}, p.readLarge()...)
}

// versionedBucket makes verBucket, with the space the profile needs free, and
// turns its versioning on, which elbencho cannot leave on.
func (p profile) versionedBucket() []step {
	return []step{
		{kind: needSpace},
		p.prep("creating "+verBucket, "-d", "-t", "1", verBucket),
		p.prepSend("enabling versioning on "+verBucket, "-op", "versioning", "-bucket", verBucket),
	}
}

// verPut PUTs 4 KiB objects into the versioned bucket at each concurrency,
// Config.VerObjects per thread. A phase's keys, by thread and index, include
// the earlier phases', whose threads are fewer: of a phase's PUTs the share
// its predecessor's threads make of its own are of keys the previous phase may
// have written, new versions if it did before its time limit, and the rest
// write a key for the first time. A run of one concurrency writes no new
// version, so what ver-put measures is that mix.
func (p profile) verPut() []step {
	return append(p.versionedBucket(), p.eachConc(func(last bool, t string) step {
		return p.phase(last, "-w", "-t", t, "-n", "0", "-N", itoa(p.cfg.VerObjects()),
			"-s", "4k", "-b", "4k", "--timelimit", itoa(p.cfg.Seconds), verBucket)
	})...)
}

// verGet GETs 4 KiB objects of the versioned bucket at each concurrency,
// looping over a read set written first, each key at one version.
func (p profile) verGet() []step {
	return slices.Concat(p.versionedBucket(), []step{
		p.prep(fmt.Sprintf("writing %d x %d objects of 4 KiB to read", p.cfg.Top(), p.cfg.GetObjects),
			"-w", "-t", itoa(p.cfg.Top()), "-n", "0", "-N", itoa(p.cfg.GetObjects), "-s", "4k", "-b", "4k", verBucket),
	}, p.readSmall(verBucket))
}

// list lists BENCH_LIST_THREADS * BENCH_LIST_OBJECTS empty keys with
// ListObjectsV2, from one thread and with one prefix per thread.
func (p profile) list() []step {
	keys, threads, objects := p.cfg.ListThreads*p.cfg.ListObjects, itoa(p.cfg.ListThreads), itoa(p.cfg.ListObjects)
	return []step{
		p.prep(fmt.Sprintf("writing %d empty objects to list", keys), "-d", "-w", "-t", threads, "-n", "0", "-N", objects, "-s", "0", "bench-list"),
		p.phase(false, "--s3listobj", itoa(keys), "-t", "1", "--timelimit", itoa(p.cfg.Seconds), "--infloop", "bench-list"),
		p.phase(true, "--s3listobjpar", "-t", threads, "-n", "0", "-N", objects,
			"--timelimit", itoa(p.cfg.Seconds), "--infloop", "bench-list"),
	}
}

// removeLarge removes a large write's objects and collects their tails.
func (p profile) removeLarge(bucket string) []step {
	return []step{
		p.prep("removing the objects of "+bucket,
			"-F", "-t", itoa(p.cfg.LargeThreads), "-n", "0", "-N", itoa(p.cfg.LargeObjects), "--nodelerr", bucket),
		{kind: collect},
	}
}

// runProfile runs profile name's steps, their output going to <name>.log.
func (r *Runner) runProfile(ctx context.Context, st *state, name string) (err error) {
	path := filepath.Join(st.dir, name+".log")
	f, err := harness.OpenLog(path)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, f.Close()) }()
	steps := st.steps(name)
	for i := range steps {
		s := &steps[i]
		switch s.kind {
		case needSpace:
			err = r.needSpace(ctx, st, name)
		case prepare:
			st.log.InfoContext(ctx, "prep", slog.String("profile", name), slog.String("what", s.what))
			s.cmd.Out = f
			if _, err = harness.Output(ctx, r.Exec, r.PrepTimeout, s.cmd); err != nil {
				return fmt.Errorf("%s: %s failed; see %s: %w", name, s.what, path, err)
			}
			err = r.quiet(ctx)
		case measure:
			st.log.InfoContext(ctx, "phase", slog.String("profile", name), slog.String("what", s.what))
			s.cmd.Out = io.MultiWriter(f, r.Stdout)
			err = r.measure(ctx, st, name, *s)
		case collect:
			if err = r.gcProcess(ctx, st, f); err != nil {
				return fmt.Errorf("%s: radosgw-admin gc process failed: %w", name, err)
			}
		}
		if err != nil {
			return err
		}
	}
	return nil
}

// quiet leaves the gateway idle for two samples after a phase, so that the
// samples a phase's CPU is read between see little of its neighbors, and
// after a preparation, whose CPU would otherwise be in the next phase's.
func (r *Runner) quiet(ctx context.Context) error {
	return r.Sleep(ctx, r.Quiet)
}

// measure runs s, a measured phase, taking rgw-go's CPU profile through it
// when it is the profile's last.
func (r *Runner) measure(ctx context.Context, st *state, profile string, s step) error {
	if s.last {
		r.startProfile(ctx, st, profile)
	}
	if _, err := harness.Output(ctx, r.Exec, r.phaseTimeout(st), s.cmd); err != nil {
		return fmt.Errorf("%s: %s failed: %w", profile, s.what, err)
	}
	if s.last {
		if err := r.waitProfile(ctx, st); err != nil {
			return err
		}
	}
	return r.quiet(ctx)
}

// phaseTimeout bounds a measured phase, an httpload run and a CPU profile:
// BENCH_SECONDS, and PhaseMargin for elbencho's setup and the connections'
// end.
func (r *Runner) phaseTimeout(st *state) time.Duration {
	return time.Duration(st.cfg.Seconds)*time.Second + r.PhaseMargin
}

// startProfile takes rgw-go's CPU profile over the next BENCH_SECONDS in the
// background, and waitProfile waits for it; a radosgw run takes none.
// run.log records when each starts and when it has ended.
func (r *Runner) startProfile(ctx context.Context, st *state, profile string) {
	if st.cfg.Gateway != "rgw-go" {
		return
	}
	st.out.InfoContext(ctx, "taking the CPU profile", slog.String("profile", profile), slog.Int64("seconds", st.cfg.Seconds))
	fetch, cancel := context.WithTimeout(ctx, r.phaseTimeout(st))
	done := make(chan error, 1)
	go func() { done <- r.fetchProfile(fetch, st, profile) }()
	st.profile = &running{end: cancel, done: done}
}

func (r *Runner) waitProfile(ctx context.Context, st *state) error {
	if st.profile == nil {
		return nil
	}
	err := st.profile.finish()
	st.profile = nil
	if err != nil {
		return fmt.Errorf("taking rgw-go's CPU profile failed: %w", err)
	}
	st.out.InfoContext(ctx, "took the CPU profile")
	return nil
}

// fetchProfile writes rgw-go's CPU profile over BENCH_SECONDS, from its
// metrics address's /debug/pprof/profile, to cpu-<profile>.pprof.
func (r *Runner) fetchProfile(ctx context.Context, st *state, profile string) (err error) {
	url := "http://" + st.metrics + "/debug/pprof/profile?seconds=" + itoa(st.cfg.Seconds)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, http.NoBody)
	if err != nil {
		return fmt.Errorf("requesting %s: %w", url, err)
	}
	resp, err := r.HTTP.Do(req)
	if err != nil {
		return fmt.Errorf("requesting %s: %w", url, err)
	}
	defer resp.Body.Close() //nolint:errcheck // read to its end below
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("requesting %s: %s", url, resp.Status)
	}
	path := filepath.Join(st.dir, "cpu-"+profile+".pprof")
	f, err := os.Create(path) //nolint:gosec // the path is in the run directory
	if err != nil {
		return fmt.Errorf("creating %s: %w", path, err)
	}
	defer func() { err = errors.Join(err, f.Close()) }()
	if _, err := io.Copy(f, resp.Body); err != nil {
		return fmt.Errorf("reading %s: %w", url, err)
	}
	return nil
}
