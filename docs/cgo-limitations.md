# go-ceph and cgo limitations

This registry records every limitation rgw-go hits in its RADOS client that
comes from go-ceph, librados's C API, or the cgo boundary. It is the input to
the phase 1 question the design spec poses: whether a pure-Go RADOS client
would remove a real bottleneck or cost.

Each entry names its class:

- **Inherent** means the limit comes from librados, its C API, or cgo itself.
  Only a pure-Go client removes it.
- **Binding** means go-ceph's Go wrapper is missing something or gets it wrong.
  The jhoblitt/go-ceph fork can fix it, so it is not an argument for a rewrite.

Each entry also records how it was found, its status, and what the phase 1
benchmark should measure. Add an entry whenever a task, review or benchmark
finds a new limit, and update the status when one is fixed or measured.

## Phase 1 measurement

**Measured on a quiet host.** The gateway-level profile of Task 15 completes
this.

The seam microbenchmark and its `rados bench` floor ran on 2026-10-02 with
`make bench-seam` at rgw-go 35c9247, Squid from 03:29:16 to 04:27:43 UTC and
Tentacle from 04:29:34 to 05:29:26 UTC; each sweep took its three CPU
profiles itself, as its last cells. The run directories are
[2026-10-02-seam-squid](benchmarks/2026-10-02-seam-squid/REPORT.md) and
[2026-10-02-seam-tentacle](benchmarks/2026-10-02-seam-tentacle/REPORT.md).
They replace the preliminary runs of 2026-10-01, measured on a busy host,
which stay in git history ([benchmarks/README.md](benchmarks/README.md)).

Nothing else built, tested or benchmarked on the host during the sweeps.
The 1-minute load before each sweep's first cell was 0.98 on Squid and 1.14
on Tentacle (`env.json`). `noise.log`, which samples every 15 s the load and
up to 12 processes that used 5% of a CPU or more, and named at most 7 in any
sample, shows no process outside the sweep and the cluster above 58% of one
CPU in any sample; the 1-minute load there, the benchmark's and the
cluster's own included, had a median of 3.67 and a maximum of 7.12 during
Squid's sweep and a median of 3.59 and a maximum of 7.93 during Tentacle's.

| Conditions | Squid | Tentacle |
|---|---|---|
| Ceph, the cluster's image | 19.2.6, `quay.io/ceph/ceph:v19.2.6` | 20.2.4, `quay.io/ceph/ceph:v20.2.4` |
| The judged floor's `rados bench` | `quay.io/ceph/ceph:v19.2.6`, the cluster's own | `quay.io/ceph/ceph:v19.2.6`, the linked librados's release; the cluster's own image ran once more beside each bracketed floor, not judged |
| librados the benchmark links | the host's 19.2.6-1.fc43 | the host's 19.2.6-1.fc43 |

Common to both: one rooket kind worker (rooket 3d8551957e08) with one 10 GiB
BlueStore OSD, which the kernel reports as rotational, on a file the host
serves over iSCSI, and the pool `rgw-go-test` (32 PGs, one replica); an AMD
Ryzen 9 7950X3D, 32 threads, 62 GiB, kernel 7.2.6-100.fc43; go1.27.1 with
the default GOMAXPROCS, 32;
`objecter_inflight_ops` 1024 and `objecter_inflight_op_bytes` 100 MiB, so the
in-flight limiter's derived bounds were 1008 operations and 98304000 bytes.
Each cell ran in each mode in a benchmark process of its own. A 4 MiB write
cell or floor run wrote 1000 objects and an over-budget cell 640; every
other cell ran for testing.B's 20 s, and every other floor run for 20 s.
Each cell the throughput and latency criteria compare, and read4m, ran
between a floor run just before its three modes and one just after.

Every mode is judged: sync, callback and pipe are each a way to use
librados through cgo, so each can answer whether a pure-Go client would
remove a bottleneck. The numbers below are `hack/bench/report`'s reading of
the committed data. (a) and (b) divide each compared cell by the mean of its
two floor runs, and the report names a cell whose two runs differ by more
than 10% of their mean as an unstable floor beside the verdict, which it
does not change:

| Criterion | Squid sync | Squid callback | Squid pipe | Tentacle sync | Tentacle callback | Tentacle pipe |
|---|---|---|---|---|---|---|
| (a) throughput >= 0.8x floor | PASS 0.85x (read4k at 64), +0.05 | PASS 0.86x (write4k at 64), +0.06 | PASS 0.88x (write4m at 1), +0.08 | PASS 0.94x (write4m at 1), +0.14 | PASS 0.97x (write4m at 1), +0.17 | PASS 0.94x (write4m at 1), +0.14 |
| (b) mean latency <= 1.25x floor | PASS 1.18x (read4k at 64), +0.07 | PASS 1.16x (write4k at 64), +0.09 | PASS 1.13x (write4m at 1), +0.12 | PASS 1.06x (write4m at 1), +0.19 | PASS 1.03x (write4m at 1), +0.22 | PASS 1.07x (write4m at 1), +0.18 |
| measured: CPU per operation, read4k at 256 | 26 µs | 31 µs | 30 µs | 24 µs | 27 µs | 34 µs |
| measured: boundary cost, read4k at 256 | 3.1%, about 0.8 µs | 5.0%, about 1.6 µs | 9.3%, about 2.8 µs | 2.8%, about 0.7 µs | 5.1%, about 1.4 µs | 8.8%, about 3.0 µs |
| measured: largest thread growth | +532 (read4k at 512) | +89 (headwrite4k at 512) | +79 (indexrtt at 512) | +532 (write4k at 512) | +35 (read4k at 512) | +99 (headwrite4k at 512) |
| measured: share of CPU with a cgo frame on the stack | 37.3% | 24.9% | 19.2% | 37.2% | 24.3% | 18.2% |

The unstable floors named beside (a) and (b) are, on Squid, read4k at 256
(21.5% apart in operations a second, 21.6% in mean latency) and write4m at 4
(22.9%); on Tentacle, read4k at 64 (15.1% and 15.2%), read4k at 256
(18.9%), write4k at 256 (10.8% and 10.7%) and write4m at 4 (25.2%).

**Every mode meets both criteria on both releases, so cgo is not a phase 1
bottleneck at the seam.** The aims are the lowest latency, the highest
throughput and the lowest CPU use. The three modes' throughput and latency
are close, no mode leads in every cell, and a cell's two floor runs differed
by up to 25.2%. Sync uses the least CPU per operation on both releases: 26
µs on Squid and 24 µs on Tentacle at read4k at 256 in flight, against 27 to
34 µs for callback and pipe. The boundary cost, the part of that CPU a
pure-Go client would no longer spend, is about 0.7 to 3.0 µs per operation
in every mode; pipe's leaves out an unmeasured write per completion (below).
rados bench records no CPU, so CPU is compared between the modes and not
against a C client; a floor that records it is the next benchmark's to add.

Thread growth and the cgo-frame share are measured, not judged. Fewer
threads matter only where they buy throughput, latency or CPU. Sync grew
about one thread per operation in flight, +532 at 512, and its 4 KiB reads
there ran at 63437 and 63091 operations a second (Squid, Tentacle), against
62294 and 61134 in callback and 61801 and 60803 in pipe; its 4 KiB writes at
512 were mixed, each cell run once. The cgo-frame share counts the C
librados runs on the Go thread, work a pure-Go client would also do, as a
cost of the boundary, and because it is a share of the whole profile, a
more efficient Go side would raise it with nothing at the boundary changed.
The criteria took this form on 2026-10-02, after these runs: every mode is
judged, and thread growth and the boundary cost are measured rather than
gates. The two reports were regenerated from their committed data; no
benchmark was re-run.

(a) and (b) leave read4m out, for the reasons below. What the numbers show:

- **The cgo share is steady across releases:**
  24.9% and 24.3% in callback, 19.2% and 18.2% in pipe, 37.3% and 37.2% in
  sync (Squid, Tentacle), in the CPU profile of read4k at 256 in flight.
  The share counts every sample with a frame of the cgo boundary on its
  stack, cgo's `runtime.cgoCheck*` pointer checks included, since the
  plan's list of frames is read as examples. Most of it is C that
  the calls into librados run on the Go thread: the runtime records a
  sample taken in C under the Go
  stack of the call, ending in `runtime.cgocall`
  ([proc.go:5844-5860](https://github.com/golang/go/blob/go1.27.1/src/runtime/proc.go#L5844-L5860)),
  and samples whose leaf is `runtime.cgocall` are 15.6% and 15.0% in
  callback, 14.7% and 13.9% in pipe, 34.2% and 34.4% in sync. librados's own
  threads, which the runtime records under `runtime._ExternalCode`
  ([signal_unix.go:544-552](https://github.com/golang/go/blob/go1.27.1/src/runtime/signal_unix.go#L544-L552)),
  took a further 41.3% to 51.3% of the sampled CPU in every mode.
- **The boundary cost, what a pure-Go client would no longer pay, is 3.1%
  and 2.8% in sync, 5.0% and 5.1% in callback and 9.3% and 8.8% in pipe**;
  the two releases agree to within 0.5 points in each mode, and the cgo
  share to within 1.0. The report divides each profile by
  the frame nearest each sample's leaf, so no sample counts twice, into
  three numbers besides the C:
  - **(i) the submit crossing** is the cgo machinery around the C a call runs:
    `runtime.cgocall`'s Go side, the `_Cfunc_` stubs, the pinner and the
    pointer checks. It counts the completion handler's own calls into C as
    well, which the walk from the leaf meets before the handler; their C
    stays in the C share. It is 4.9% and 5.0% in callback, 4.5% and 4.4% in
    pipe, and 3.1% and 2.8% in sync.
  - **(ii) the delivery** is how a completion reaches Go: the
    `runtime.cgocallback*` frames a callback arrives through, or the pipe's
    `(*aioPipe).drain` goroutine and the read it waits in, short of the
    handler either one calls. Sync has none, because its wake happens in C.
    It is 0.1% in callback on both releases and 4.8% and 4.5% in pipe.
  - **The Go completion handler**, `rados.aioComplete` and the Go it calls,
    is 4.3% and 4.1% in callback and 3.2% on both releases in pipe. It
    counts in neither (i) nor (ii): a pure-Go client runs a handler too.

  The boundary cost is (i) plus (ii). Callback pays almost all of it to
  submit, pipe about half to deliver; the pointer checks alone, which the
  boundary cost counts in (i), are 0.7% of callback's
  profile on both releases and 0.7% and 0.5% of pipe's.

  (ii) counts only the Go side of delivery. Pipe's C side is one 8-byte
  write(2) to the pipe per completion, on the librados thread that completes
  the operation (the fork's `rados/aio_notifier.go`, `aio_pipe_complete`),
  which the profile samples under `runtime._ExternalCode` with no frame to
  tell it from librados's other work. A pure-Go client would not pay it, so
  pipe's boundary cost is low by an unmeasured amount, against margins of 0.7
  and 1.2 points. Pipe's `runtime._ExternalCode` share is no higher than
  callback's (41.6% and 41.3% against 42.4% and 43.5%), which suggests the
  write is small.
- **Thread growth, measured, not judged.** Each cell ran in a benchmark
  process of its own, so its growth, its peak less its idle count, is its
  own. Callback's largest was +89 on Squid (headwrite4k at 512) and +35 on
  Tentacle (read4k at 512), where headwrite4k at 512 grew +33; pipe's was
  +79 on Squid (indexrtt at 512) and +99 on Tentacle (headwrite4k at 512).
  Each cell ran once, so each growth is a single measurement. Sync grew with
  the operations in flight: read4k +68 and +67 at 64, +265 and +274 at 256,
  +532 and +531 at 512, where callback grew +10 and +6, +24 and +15, +44 and
  +35, and pipe +10 and +5, +20 and +31, +27 and +55, at about the same
  throughput (read4k at 256: 56192 and 63708 ops/s in sync, 62351 and 61107
  in callback, 62044 and 59443 in pipe).
- **The in-flight limiter's evidence:** write4m at 64 in flight, 256 MiB
  budgeted, past the objecter's 100 MiB byte throttle. With the limiter's
  bounds above what the cell reaches, the process grew +35 threads in
  callback and in pipe on both releases; with the bounds derived from the
  throttle, +19, while 617 of the 640 writes parked on the limiter each
  time. No cell under the byte budget parked on it.
  Re-run on 2026-10-15 at Ceph 19.2.7 and 20.2.4, with the limiter's byte
  bound at 100 MiB ([2026-10-15-seam-limiter-squid](benchmarks/2026-10-15-seam-limiter-squid/),
  [2026-10-15-seam-limiter-tentacle](benchmarks/2026-10-15-seam-limiter-tentacle/)):
  +19 and +22 threads in callback and pipe on Squid, +19 and +20 on
  Tentacle, and +35 and +37 in sync, with 615 of the 640 writes parked on
  the limiter in every mode.
- **Throughput and latency held within the criteria against `rados bench`
  in both modes on both releases.** The worst cells, write4k at 64 on Squid
  in callback and write4m at 1 elsewhere, had floor runs within 6.2% of each
  other. Against either of its two floor runs alone, every compared cell with
  an unstable floor would still pass in callback and pipe, at worst 0.88x in
  throughput and 1.13x in latency (pipe, read4k at 256, Tentacle). read4k at
  64 to 512 in flight ran at 0.88x to 1.03x of the floor in callback and pipe
  on Squid and 0.90x to 1.01x on Tentacle; 4 MiB writes at 1, 4 and 16 ran
  at 95.5 to 138 objects a second on Squid and 112 to 163 on Tentacle across
  the modes, against floor runs of 105 to 137 and 118 to 166.
- **read4m is shown but not judged.** rados bench's 4 MiB rand does not
  read as the Go read4m cell does: rand picks each object at random with
  replacement among the objects written for it, where each Go worker reads
  its own, and its fixed object names land on fixed placement groups. Like
  every floor, judged or not, it also runs the upstream container's client
  library, where the benchmark links Fedora's build of the same release, and
  until every floor write passed `--no-hints` its objects carried allocation
  hints, which the Go cells do not send. In a cut-down Tentacle run before
  the 2026-10-02 sweeps it ran at about a quarter of the cell's rate (328 and
  377 objects a second against 1308 to 1318), flat across concurrency, and
  the matched-release image did not close the gap. The 2026-10-02 runs did
  not show that gap: the floor read 193 to 343 objects a second on Squid and
  193 to 381 on Tentacle, and the Go cells 194 to 388 and 203 to 535, 0.75x
  to 1.53x of the floor. Two follow-ups toward judging read4m are open: the
  Go read4m cell picking a random object among its conc each iteration,
  which would read as rand does; and the floor running a `rados` linked to
  the host's own librados, which would remove the client build's difference
  from every floor. Neither changes the floor's fixed placement groups.

## Inherent

### OS threads owned by librados

- **Evidence:** before issuing any operation, the Task 12 integration process
  had about 49 OS threads against Squid and 58 against Tentacle. librados runs
  its own messenger, finisher and timer threads.
- **Status:** accepted for now.
- **Measure:** thread count at idle and under load, per mode, against the
  design target of GOMAXPROCS plus a small constant. Count process-wide: the
  `Threads` field of `/proc/<pid>/status`, which rgw-go exports as
  `rgw_go_process_threads`, not `go_threads`. `go_threads` counts the Go
  runtime's thread records, so it misses every librados thread that never
  calls into Go, the messenger's workers among them
  (`PosixNetworkStack::spawn_worker` starts them as `std::thread`s,
  [PosixStack.h:51](https://github.com/ceph/ceph/blob/v19.2.6/src/msg/async/PosixStack.h#L51)),
  and it counts the spare record cgo keeps for callbacks from C threads,
  which has no thread of its own
  ([`runtime.mstartm0`](https://github.com/golang/go/blob/go1.27.1/src/runtime/proc.go#L1964-L1973)).
  Under Go 1.27.1 a cgo binary with no C threads reports one more
  `go_threads` than the kernel does.
- **Measured (quiet host):** a connected seam benchmark process with
  GOMAXPROCS 32 counted 26 to 28 threads before its first call in every mode
  on both releases, and librados's own threads took 41.3% to 51.3% of the
  sampled CPU of read4k at 256 in flight
  ([Squid](benchmarks/2026-10-02-seam-squid/REPORT.md),
  [Tentacle](benchmarks/2026-10-02-seam-tentacle/REPORT.md); "Phase 1
  measurement" above).

### A parked OS thread per synchronous operation

- **Evidence:** in sync mode each in-flight operation blocks one OS thread in
  a cgo call. The Task 12 integration run added 11 to 14 threads under its
  small load.
- **Mitigation:** the callback and pipe modes, which cut the growth rather
  than hold the count flat: in the 2026-10-02 runs their largest growth in
  any cell under the byte budget was +89 threads in callback (Squid) and +99
  in pipe (Tentacle), both headwrite4k at 512 in flight, where sync's was
  +532 on both releases
  ([Squid](benchmarks/2026-10-02-seam-squid/REPORT.md),
  [Tentacle](benchmarks/2026-10-02-seam-tentacle/REPORT.md)).
- **Measure:** threads and throughput versus concurrency, sync against the two
  async modes. Count from a fresh process: an OS thread the Go runtime no
  longer needs is parked on its idle list for reuse rather than exited
  (`stopm` and `mput`,
  [proc.go:3005-3026](https://github.com/golang/go/blob/go1.27.1/src/runtime/proc.go#L3005-L3026)
  and [:7246-7257](https://github.com/golang/go/blob/go1.27.1/src/runtime/proc.go#L7246-L7257)
  at go1.27.1), so after a warm-up burst a later sync burst often shows no
  rise at all. A thread exits only when a goroutine exits while locked to it
  with `runtime.LockOSThread`: `gdestroy` then unwinds the thread to
  `mstart0`, whose `mexit` ends it rather than return a thread the goroutine
  may have left in an unusual state to the pool
  ([proc.go:4569-4583](https://github.com/golang/go/blob/go1.27.1/src/runtime/proc.go#L4569-L4583),
  [:1901-1910](https://github.com/golang/go/blob/go1.27.1/src/runtime/proc.go#L1901-L1910)).
  `mexit` has no other caller, and its doc names that unwind as the way a
  thread exits
  ([:1989-1993](https://github.com/golang/go/blob/go1.27.1/src/runtime/proc.go#L1989-L1993)).
  The thread ends after its goroutine has returned, so a count taken at that
  moment can still include it. Nothing on the seam's paths locks a thread:
  neither the go-ceph fork nor rgw-go's `internal/` calls `LockOSThread`, so
  there the count only rises, and the seam benchmark counts a cell's idle
  threads before its first call. In the final-review measurements, 512
  concurrent reads rose sync mode by 0 to 70 threads, with 62 to 512 reads in
  flight, while callback and pipe rose by 0 with 350 to 512 in flight.
- **Measured (quiet host):** sync read4k grew +265 and +274 threads at 256
  in flight and +532 and +531 at 512 on Squid and Tentacle, where callback
  and pipe grew at most +31 at 256 and +55 at 512 at about the same
  throughput, each cell in a benchmark process of its own
  ([Squid](benchmarks/2026-10-02-seam-squid/REPORT.md),
  [Tentacle](benchmarks/2026-10-02-seam-tentacle/REPORT.md)).

### A stripe's pieces are written one at a time

- **Evidence:** radosgw's `RadosWriter::process` hands each piece of a tail
  stripe to the throttle and returns without waiting for it
  (`rgw_putobj_processor.cc:140-159` at v19.2.6, `:168-187` at v20.2.4), so
  a stripe's pieces are in flight together, sent from one thread in stream
  order, and the OSD applies them in that order. rgw-go must keep that
  order, or a later piece landing first would be truncated by the stripe's
  `write_full`, but `radosclient.Pool.Write` blocks until the write
  completes and has no submit-then-await split. So the tail writer
  (`tailWriter.write`, `internal/driver/stripe.go`) submits each piece only
  after the previous piece of its stripe has completed; different stripes
  still write in parallel within the put window. In sync mode this is
  inherent: the blocking `WriteOp.Operate` returns only at completion. In
  callback and pipe mode the fork's `WriteOp.OperateAsync` returns once
  `rados_aio_write_op_operate` has submitted
  (rados/write_op_operate_async.go:15-41 at go-ceph cbf97f85fcf5), and goceph
  waits for the completion after it (`internal/radosclient/goceph/pool.go`),
  so a seam that returned at submission could lift it there.
- **Cost:** confined to a chunk smaller than the stripe. Within one pool
  radosgw aligns both by the head pool's alignment, so with
  `rgw_max_chunk_size` and `rgw_obj_stripe_size` at their 4 MiB defaults a
  stripe is one piece. Default sizes still reach it when a storage class's
  tail pool is not the head's: the chunk then takes the tail pool's
  alignment and the stripe the head pool's (`AtomicObjectProcessor::prepare`,
  `rgw_putobj_processor.cc:280-317` at v19.2.6, `:308-345` at v20.2.4). An
  erasure-coded pool without overwrites requires alignment to its stripe
  width (`pg_pool_t::required_alignment`, `osd/osd_types.h:1754-1757` at
  v19.2.6), k times the 4 KiB default stripe unit (`OSDMonitor.cc:7820-7828`),
  so with k=3 the chunk is 4190208 bytes and a 4194304-byte stripe from a
  replicated head pool is written as a 4190208-byte piece and then a
  4096-byte one, the second a round trip after the first. An
  `rgw_max_chunk_size` set below the stripe size reaches it in any pool.
- **Status:** accepted; found in W Task 5's review.
- **Measure:** PUT throughput and latency of objects of several stripes
  into a tail pool whose chunk is smaller than the stripe (the k=3 layout
  above, and `rgw_max_chunk_size` at 1 MiB under the 4 MiB stripe), rgw-go
  against radosgw at the same `rgw_put_obj_min_window_size`, in each mode.
- **Measured:** not yet.

### Bucket index completions to one shard can land out of order

- **Evidence:** radosgw sends each `bucket_complete_op` with
  `aio_operate` and does not wait for it (`cls_obj_complete_op`,
  `driver/rados/rgw_rados.cc:9514-9518` at v19.2.6), and librados applies the
  operations one client submits to one object in submission order, so an
  object's completion reaches its index shard before any later operation the
  same gateway sends there. rgw-go has no submit-then-await split either
  (see "A stripe's pieces are written one at a time"), so its completion
  manager runs each completion's blocking write in a goroutine of its own
  (`completionManager.submit`, `internal/driver/completion.go`), and a
  completion can reach the shard after a later prepare or completion of the
  same entry. A failed UploadPart shows it: the part head's ADD completion
  can land after the prepare, or the completion, of the DEL that removes
  the head.
  The completions of two writes of one key, the second begun after the first
  was answered, can land the wrong way round too. The class skips the older,
  unless a cancel landed between them (`docs/ceph-upstream-bugs.md`,
  "cls_rgw complete_op writes a stale epoch back when it cancels"): then the
  listing keeps the older write's ETag, size and mtime until the key's next
  change. So the gateway remembers an entry's newest unawaited completion, and
  sends an older one as a cancel just below it (`entryOrder`,
  `internal/driver/completion.go`), which leaves the end wrong only when three
  change places on their way to librados. In a spec of 50 writers of one key,
  41 of 10974 runs ended so without this and 8 of 10535 with it, and under the
  race detector 99 of 3883 and 29 of 3562. That is on the emulator, which
  answers a write in microseconds and lands completions in any order. On a
  Tentacle cluster the driver ran four DELETEs of a key beside a PUT of it.
  Through one gateway the stored object was missing from the listing after 40
  of 9000 runs without this and 13 of 96000 with it: in each of the 13 a cancel
  or a DEL, and another DEL, were handed to `Pool.Write` 0.02 to 1.9 ms before
  the PUT's ADD and answered after it. With the PUT through a second gateway,
  whose completions the first does not know of, and the two rules taken in turn
  key by key in one process, it was missing after 564 of 95000 runs without this
  and 449 of 95000 with it, on Squid and Tentacle together.
- **Cost:** about 400 bytes and the key's name for each entry completed in
  the last second (`docs/differences.md`, "An index completion older than its
  entry's newest goes as a cancel"). Beyond that, one round trip to the index
  shard on every versioned write, on every version an OLH replay removes, and
  on every write or attr write of an object's plain or null entry on a bucket
  whose flags carry `BUCKET_VERSIONED`. A versioned write's link reads the instance entry its ADD completion writes, and a link
  that reached the shard first would list the version without its size or
  ETag, so the write waits for its completion before it links
  (`indexOp.completeSync`, `internal/driver/indexop.go`; `docs/differences.md`,
  "A versioned write awaits its index completion"), where radosgw sends both
  without waiting. An OLH replay removes each version and then, on the same
  shard, trims the log or clears the OLH. The clear removes the version
  marker, the plain entry through which the class reads the null version's
  instance entry
  ([cls_rgw.cc:946-978](https://github.com/ceph/ceph/blob/v19.2.7/src/cls/rgw/cls_rgw.cc#L946-L978),
  [cls_rgw.cc:1076-1108](https://github.com/ceph/ceph/blob/v20.2.4/src/cls/rgw/cls_rgw.cc#L1076-L1108)),
  so a DEL completion of the null version that reached the shard after it
  would find no entry pending its tag and be refused with EINVAL, leaving
  the instance entry stored as existing and counted in the shard header's
  stats. Every `DELETE ?versionId=null` of an object written before
  versioning was enabled, and not overwritten since, clears the OLH so.
  The replay waits for each removal's completion before its head op
  (`indexOp.completeDelSync`, `internal/driver/indexop.go`;
  `docs/differences.md`, "An OLH replay awaits the index completion of each
  version it removes"), where radosgw sends it without waiting. A suspended
  bucket's write of a key with no OLH links nothing, but the key's next
  delete links the null delete marker, which takes the pending op of the
  null entry it replaces
  ([cls_rgw.cc:1349-1357](https://github.com/ceph/ceph/blob/v19.2.7/src/cls/rgw/cls_rgw.cc#L1349-L1357),
  [cls_rgw.cc:1476-1484](https://github.com/ceph/ceph/blob/v20.2.4/src/cls/rgw/cls_rgw.cc#L1476-L1484)),
  and the write's completion, landing after that link, clears the op from
  the null data key alone: the marker stays pending for good, and listings
  report it from the OLH head. An attr write of the entry, which prepares an
  ADD on it too, leaves the same pending op. So such a write, any unversioned
  write of an object's plain or null entry on a bucket whose flags carry
  `BUCKET_VERSIONED`, and an attr write of such an entry wait for their
  completion before they answer (`completePlain`,
  `internal/driver/headwrite.go`, which `SetObjectAttrs` also calls). No
  other ADD whose completion goes unawaited reaches an un-namespaced entry.
  A completion or cancel sent without waiting still meets the marker's
  link: an unversioned delete's DEL, or a write's ADD, sent on a bucket not
  yet versioned whose versioning is then suspended, and on a suspended
  bucket with no versioning change the cancel of a null write that failed,
  which `cancelWrite` sends without waiting (`internal/driver/headwrite.go`).
  The marker's inheritance and a read's missing meta both concern the
  entries of one name, the name the shard is found from. So each OLH call,
  the link, the unlink, the log's read, trim and clear, `bi_get` and the
  awaited completions, first waits for every completion submitted before it
  for its own bucket and name to answer (`completionManager.awaitSent`,
  `internal/driver/completion.go`), which keeps librados' order where it
  matters, and for no other name's, though on its shard. A completion a
  reshard refused goes to its bucket's retrier, whose retry sends it to the
  shard that follows, where the reshard has copied the plain entry with its
  pending op: a retry landing after the marker's link there would leave the
  marker pending too, as radosgw's retry thread can
  (`docs/ceph-upstream-bugs.md`, "radosgw's listing repair of a null
  version's list entry overwrites or removes the key's version marker").
  The reshard moves an entry by its name, so the call also waits for the
  retry of each completion of its name a reshard refused, on whatever shard
  it lands, and a call that was waiting on the refused send follows it into
  its retry. The DEL of a multipart part that a listing's sweep sends
  (`deleteObjIndex`) holds no call: no OLH links a namespaced entry, and
  the other index ops on a part's entry find its shard from the upload's
  name. No call waits for a completion the gateway drops, which leaves its
  pending op, and so the marker linked after it pending, as radosgw's
  dropped one does: a first send that fails other than busy, a retry whose
  bucket instance cannot be read again or whose reshard guard fails, a
  completion whose shard lookup failed, one submitted after the manager
  stopped, and one the manager abandons as it stops. The cost is up to a
  round trip on such a call while a completion of its name is in flight,
  where radosgw sends both at once, and, while its bucket reshards, the wait
  for its name's retries (`completionManager.retryBucket`). One goroutine
  per bucket waits the reshard out, polling its status as the call itself
  does, and then sends the bucket's queued completions one at a time: first
  those of the names a call waits on, in the order the calls began waiting,
  then the rest by the order each name was queued, each name's in the order
  the reshard refused them. So once the reshard is over a call waits for the
  retry being sent, the retries of the names other calls began waiting on
  before it, and its own name's, never for the rest of the bucket's queue.
  The queue holds each request once: a refused completion that is the same
  request as one still queued, by bucket, name, index key, op, tag and
  version, is not queued again, and a call waiting on it waits for the one
  queued. Its length is so bounded by the distinct requests the reshard
  refused, plus a copy of the one being retried: every listing during a
  reshard refuses one DEL for every multipart part it sweeps, and repeated
  listings queue each part's once. No call waits out another bucket's
  reshard, as one would behind radosgw's one retry thread, and the
  goroutines retrying are bounded by the buckets resharding, however many
  completions a reshard refuses.
  cls_rgw refuses a
  completion whose
  tag is no longer pending with EINVAL (`cls/rgw/cls_rgw.cc:1065-1072` at
  v19.2.6, `:1200-1207` at v20.2.4), and turns one whose epoch is not past the
  entry's, in the same pool, into a cancel (`:1082-1086`, `:1217-1221`). So a
  late ADD after the DEL completed is refused, and one between the DEL's
  prepare and completion is undone by the completion: the entry ends removed
  in every order, and the driver's vanished-upload spec takes the shard's
  operations in any order (`internal/driver/mp_part_test.go`). A
  submit-then-await seam would restore librados' order, and would let a
  versioned write submit its completion and its link without waiting.

### The objecter throttle blocks the submitting thread

- **Evidence:** librados budgets every operation against
  `objecter_inflight_ops` (default 1024) and `objecter_inflight_op_bytes`
  (default 100 MiB), both in `src/common/options/global.yaml.in`
  ([v19.2.6](https://github.com/ceph/ceph/blob/v19.2.6/src/common/options/global.yaml.in#L2378-L2389)).
  `Objecter::_op_submit_with_budget` takes the budget inside the submit call
  ([Objecter.cc:2295](https://github.com/ceph/ceph/blob/v19.2.6/src/osdc/Objecter.cc#L2295-L2315)),
  and since `RadosClient::connect` turns on the balanced budget
  ([RadosClient.cc:263](https://github.com/ceph/ceph/blob/v19.2.6/src/librados/RadosClient.cc#L263)),
  `_throttle_op` waits in `Throttle::get` until other operations complete
  ([Objecter.cc:3356-3381](https://github.com/ceph/ceph/blob/v19.2.6/src/osdc/Objecter.cc#L3356-L3381)).
  The asynchronous calls submit on the caller's thread too
  (`IoCtxImpl::aio_operate_read` and `aio_operate` call `op_submit`), so
  once the budget is spent a callback- or pipe-mode submission pins an OS
  thread in its cgo call just as a synchronous one does.

  The byte budget charges a read the length it asks for, whatever the
  object holds, and a class call nothing: `Objecter::calc_op_budget` adds a
  read's extent length and a write-mode step's input
  ([Objecter.cc:3338-3354](https://github.com/ceph/ceph/blob/v19.2.6/src/osdc/Objecter.cc#L3338-L3354)
  at v19.2.6, [:3502-3518](https://github.com/ceph/ceph/blob/v20.2.4/src/osdc/Objecter.cc#L3502-L3518)
  at v20.2.4), and `ceph_osd_op_mode_read` excludes `CEPH_OSD_OP_CALL`
  ([rados.h:401-405](https://github.com/ceph/ceph/blob/v19.2.6/src/include/rados.h#L401-L405),
  [:402-406](https://github.com/ceph/ceph/blob/v20.2.4/src/include/rados.h#L402-L406)).
  radosgw's head read asks for `rgw_max_chunk_size`
  ([rgw_rados.cc:8853](https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/driver/rados/rgw_rados.cc#L8853)
  at v19.2.6, [:9797](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/driver/rados/rgw_rados.cc#L9797)
  at v20.2.4), 4 MiB by default
  ([rgw.yaml.in:84-95](https://github.com/ceph/ceph/blob/v19.2.6/src/common/options/rgw.yaml.in#L84-L95),
  [:84-98](https://github.com/ceph/ceph/blob/v20.2.4/src/common/options/rgw.yaml.in#L84-L98)).
  Reading the head of a 4 KiB object therefore costs 4 MiB of the 100 MiB
  byte budget, and at most 25 head reads fit in flight per process. That is
  radosgw's ceiling as much as rgw-go's: radosgw raises
  `objecter_inflight_ops` to 24576 and leaves the byte budget at its default
  ([rgw_main.cc:83](https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/rgw_main.cc#L83),
  [v20.2.4](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_main.cc#L83)).
  rgw-go's limiter, sized a sixteenth below the byte budget, allows at most
  23.
- **Status:** mitigated. goceph parks every Read and Write on the Cluster's
  in-flight limiter in Go, sized 16 operations and one sixteenth of the bytes
  below librados's own limits, which it reads through `rados_conf_get` after
  connect. It parks them before building their go-ceph operation, so a
  parked operation holds no copy of its payload in librados's memory
  (`internal/radosclient/goceph/pool.go:333-350` and `:405-425`). The
  operation margin is for the calls that take the objecter's
  budget without passing the limiter: each lock call holds one operation
  while it runs, and an object listing one for the whole listing. Watch and
  notify register linger operations, which take none
  (`Objecter::take_linger_budget`), and mon traffic goes through the
  MonClient.

  The limiter weighs each operation at least what `calc_op_budget` charges
  it
  ([Objecter.cc:3338-3354](https://github.com/ceph/ceph/blob/v19.2.7/src/osdc/Objecter.cc#L3338-L3354)
  at v19.2.7,
  [:3502-3518](https://github.com/ceph/ceph/blob/v20.2.4/src/osdc/Objecter.cc#L3502-L3518)
  at v20.2.4): a read its length; a write-mode step its input, which is a
  write's or an append's data, a setxattr's name and value, an rmxattr's
  name, or an omap set's or removal's encoded map or key set, count and
  length prefixes included; and a compared xattr its name and value
  lengths, as a read-mode step even in a write operation
  (`internal/radosclient/goceph/limiter.go:148-267`). librados charges every
  other step the seam has nothing, an omap comparison and a class call
  included; the limiter weighs exec inputs anyway. The lock calls and
  listings that pass around the limiter are a class call and a PG listing,
  which librados budgets no bytes, so the byte margin is slack. An operation
  librados charges more than `objecter_inflight_op_bytes` still blocks
  threads: the limiter clamps its weight to its own budget
  (`internal/radosclient/goceph/limiter.go:52-57`), but librados charges it
  whole, and while librados's count is past its maximum,
  `Throttle::_should_wait` holds every other submission, a zero-byte one
  included
  ([Throttle.h:47-54](https://github.com/ceph/ceph/blob/v19.2.7/src/common/Throttle.h#L47-L54)
  at v19.2.7,
  [:47-54](https://github.com/ceph/ceph/blob/v20.2.4/src/common/Throttle.h#L47-L54)
  at v20.2.4). An abandoned operation keeps its share until its completion
  fires, since `rados_aio_cancel` is unbound.
- **Measure:** throttle waits and thread count under the seam
  microbenchmark, `BenchmarkSeam` in `test/bench/seam`; the head read's cost
  in its `shape=headread4k` cells, whose `budget_bytes` is the 4 MiB the head
  read asks for, so the default `-budget-bytes`, the limiter's 98304000
  bytes, skips those above 23 in flight.
- **Measured (quiet host):** write4m at 64 in flight, past the byte
  throttle, grew the process by +35 threads in callback and in pipe on both
  releases with the limiter's bounds above what the cell reaches, and by +19
  with the derived bounds, 617 of 640 writes parking on the limiter; no cell
  under the byte budget parked on it
  ([Squid](benchmarks/2026-10-02-seam-squid/REPORT.md),
  [Tentacle](benchmarks/2026-10-02-seam-tentacle/REPORT.md)).

### Completions cross from C back to Go

- **Evidence:** an async completion must reach Go through a C-to-Go callback
  (a cgo callback on a librados finisher thread) or through a pipe the fork
  writes and a Go goroutine reads. The fork's aio mode is process-wide, so
  callback-mode and pipe-mode clusters cannot coexist.
- **Measure:** per-operation latency and CPU for callback and pipe against
  sync; this is the core of the cgo question.
- **Measured (quiet host):** read4k with one operation in flight had a
  median latency of 67.1 and 68.5 µs in sync, 74.7 and 75.2 in callback and
  91.3 and 79.6 in pipe on Squid and Tentacle, at 34.7 and 36.1, 45.6 and
  45.9, and 57.9 and 53.3 µs of CPU per operation; at 256 in flight the CPU
  was 25.5 and 23.7, 31.3 and 27.1, and 30.5 and 34.2 µs.
  `runtime.cgocallback` and the frames under it held 5.2% and 4.7% of
  callback mode's read4k profile at 256, almost all of it the Go completion
  handler, 4.3% and 4.1%, and its own calls into C: the delivery itself was
  0.1%. Pipe mode's delivery, `(*aioPipe).drain` and the pipe read it waits
  in, was 4.8% and 4.5%, besides its handler's 3.2% on both releases
  ([Squid](benchmarks/2026-10-02-seam-squid/REPORT.md),
  [Tentacle](benchmarks/2026-10-02-seam-tentacle/REPORT.md)).

### A write operation cannot return class-method output

- **Evidence:** `rados_write_op_exec` in librados.h has no output buffer,
  unlike `rados_read_op_exec`, although the OSD wire protocol can return data
  from a write. Modifying class methods that return data (2pc_queue reserve,
  user reset_user_stats2) must run inside a read operation with
  `LIBRADOS_OPERATION_RETURNVEC`.
- **Status:** worked around by the design's read-op route, which depends on
  the OSD accepting a modifying method in a read op. The goceph integration
  spec confirms it: cls hello write_return_data run in a ReturnVec ReadOp
  returns its output and its xattr persists. The route is bounded: the OSD
  serves such an op as a write, so without ReturnVec it returns no step's
  output, and with ReturnVec it fails the op with EOVERFLOW, applying
  nothing, when any step's output passes `osd_max_write_op_reply_len`, 64
  bytes by default (PrimaryLogPG::execute_ctx, `src/osd/PrimaryLogPG.cc:4210-4246`
  at v19.2.6, `:4287-4323` at v20.2.4). Found in the M Task 1 review;
  fakerados models both.

### The locator is per I/O context, not per operation

- **Evidence:** `rados_ioctx_locator_set_key` sets the locator on an I/O
  context. RGW sets a locator on every object whose name starts with `_`, so
  the client juggles I/O contexts per operation. Task 12's first version cached
  one context per locator, which grew without bound under user control.
- **Status:** pooled contexts with the locator set per operation
  (goceph/pool.go).
- **Measure:** cost of the extra locator set and context borrow per operation.
- **Measured:** not yet. No seam shape sets an object locator, so the
  2026-10-02 runs do not isolate it.

### The object version is per I/O context

- **Evidence:** `rados_get_last_version` takes an I/O context and races
  between concurrent synchronous writes on it. Sync mode therefore borrows a
  private I/O context per write. Async completions carry their own version.
- **Measure:** included in sync-mode per-operation cost.
- **Measured (quiet host):** sync write4k at 64 in flight took 33.3 and
  32.6 µs of CPU per operation on Squid and Tentacle, against 34.3 and 34.4
  in callback and 37.4 and 38.0 in pipe
  ([Squid](benchmarks/2026-10-02-seam-squid/REPORT.md),
  [Tentacle](benchmarks/2026-10-02-seam-tentacle/REPORT.md)).

### A synchronous op's version is undefined when no reply came

- **Evidence:** a write that fails still carries a version, which rgw-go
  completes a removal of a missing object at, as radosgw does (the `Write`
  doc, `internal/radosclient/cluster.go`). librados fills it only from an
  OSD reply
  ([Objecter.cc:3507-3508](https://github.com/ceph/ceph/blob/v19.2.7/src/osdc/Objecter.cc#L3507-L3508),
  [Objecter.cc:3680-3681](https://github.com/ceph/ceph/blob/v20.2.4/src/osdc/Objecter.cc#L3680-L3681)).
  An asynchronous completion starts at 0
  ([AioCompletionImpl.h:31](https://github.com/ceph/ceph/blob/v19.2.7/src/librados/AioCompletionImpl.h#L31),
  [AioCompletionImpl.h:31](https://github.com/ceph/ceph/blob/v20.2.4/src/librados/AioCompletionImpl.h#L31)),
  but the blocking `IoCtxImpl::operate` stores an uninitialized local
  whatever happened
  ([IoCtxImpl.cc:639-680](https://github.com/ceph/ceph/blob/v19.2.7/src/librados/IoCtxImpl.cc#L639-L680),
  [IoCtxImpl.cc:646-687](https://github.com/ceph/ceph/blob/v20.2.4/src/librados/IoCtxImpl.cc#L646-L687)).
  So in sync mode, after an op the Objecter ended itself, such as one whose
  pool was deleted or one that timed out, `rados_get_last_version` reads
  stack garbage. radosgw's `rgw_rados_operate` reads the same.
- **Status:** guarded but for one ENOENT; found in V22's second fix round.
  goceph reports a failed op's version only for an error an OSD's reply
  carries, ENOENT, EEXIST, ECANCELED, ERANGE and EOVERFLOW
  (`radosclient.ReplyVersion`), in every mode, and 0, unknown, for any
  other, a timeout, a lost connection or one the client raised itself; no
  caller completes an index entry at an unknown version. rgw-go's removals
  read the version only after a success or an ENOENT. The guard reads the
  errno alone, and one ENOENT comes with no reply: the Objecter ends an op
  whose pool has been deleted with ENOENT itself, in `_check_op_pool_dne`
  ([Objecter.cc:1556-1582](https://github.com/ceph/ceph/blob/v19.2.7/src/osdc/Objecter.cc#L1556-L1582),
  [Objecter.cc:1594-1620](https://github.com/ceph/ceph/blob/v20.2.4/src/osdc/Objecter.cc#L1594-L1620)).
  The guard takes that one for an OSD's, so a removal in a data pool deleted
  under the gateway completes its index entry at 0 in the asynchronous
  modes, and at the garbage in sync mode. radosgw's removal completes at the
  same version, so this is no difference from radosgw.
- **Note:** a pure-Go client would set the version from the reply, and mark
  it unknown when there was none.

### The C API cannot read back an I/O context's full-try

- **Evidence:** goceph sets full-try on every I/O context it opens, as
  radosgw's `rgw_init_ioctx` does (`rgw_tools.cc:97-98` at v19.2.6, `:98-99`
  at v20.2.4), through `rados_set_pool_full_try`. The C API has only that
  setter and `rados_unset_pool_full_try` (librados.h:3782-3784 at v19.2.6,
  :3783-3785 at v20.2.4), and go-ceph binds no more. Only the C++ API reads
  the flag back, with `IoCtx::get_pool_full_try()` (librados.hpp:1356 at
  v19.2.6, :1377 at v20.2.4). Reaching it from Go takes a C++ cgo shim over
  `IOContext.Pointer()`, and a connected cluster to open the context.
- **Status:** accepted; found in W Task 1's review. No spec asserts that
  goceph's contexts carry full-try. Its only observable effect is how an op
  on a full pool, or one at its quota, is answered.
- **Note:** a pure-Go client would set the flag on each op it encodes, where
  a unit spec can read it.

### Payload copies across the boundary

- **Evidence:** librados copies write payloads into its own buffers when the
  operation is built. Class-method output lands in C memory, and the fork copies
  it into Go. Reads land in pinned Go memory. goceph builds an operation only
  once the in-flight limiter admits it, so a write waiting for admission
  holds its Go buffer and no copy (see "librados's buffers live in
  tcmalloc's heap, as radosgw's do").
- **Measure:** allocation and copy cost on large objects; CPU profile with the
  cgo boundary attributed, as the spec's phase 1 section asks.
- **Measured (quiet host):** CPU per operation was 749 to 930 µs for
  read4m and 885 to 2574 µs for write4m, against 20 to 115 µs for read4k and
  write4k, across modes and concurrencies on both releases; the read4k
  profile at 256 is attributed in "Phase 1 measurement" above
  ([Squid](benchmarks/2026-10-02-seam-squid/REPORT.md),
  [Tentacle](benchmarks/2026-10-02-seam-tentacle/REPORT.md)). Those runs
  measure no allocation; the memory the copy costs is measured in part,
  below.
- **Measured (memory, Tentacle):** a write's bytes are held twice while in
  flight: once in rgw-go's Go buffer until the write completes, and once in
  librados's copy
  ([librados_c.cc:3768-3793](https://github.com/ceph/ceph/blob/v20.2.4/src/librados/librados_c.cc#L3768-L3793)).
  radosgw holds them once: it hands librados the bufferlist it already holds
  ([rgw_putobj_processor.cc:168-181](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/driver/rados/rgw_putobj_processor.cc#L168-L181)),
  and the C++ write op copies that bufferlist, which shares its buffers, not
  the bytes
  ([librados_cxx.cc:467-481](https://github.com/ceph/ceph/blob/v20.2.4/src/librados/librados_cxx.cc#L467-L481)).
  On 2026-11-02 rgw-go's C heap grew with writes and not with reads: from 83
  to 195 MiB across the PUT phases of 256 MiB objects at 1-2 in flight, and
  flat through the GETs
  ([2026-11-02-memory-tentacle](benchmarks/2026-11-02-memory-tentacle/REPORT.md),
  section 4). That growth is RssAnon less Go's resident estimate, not
  `malloc_info`, and by the end of the run 98% of glibc's heap was free, so
  it shows what the copies leave in glibc's heap (see "librados's buffers
  live in tcmalloc's heap, as radosgw's do"), not the bytes a write
  holds in flight. Neither those bytes, at 32 in flight, nor the copy's CPU
  is measured.

### librados's buffers live in tcmalloc's heap, as radosgw's do

- **Evidence:** librados copies every write's data into a bufferlist of its
  own, with `bl.append(buffer, len)` in `rados_write_op_write` and
  `rados_write_op_write_full`
  ([librados_c.cc:3768-3793](https://github.com/ceph/ceph/blob/v20.2.4/src/librados/librados_c.cc#L3768-L3793)),
  and links no allocator
  ([src/librados/CMakeLists.txt:34-36](https://github.com/ceph/ceph/blob/v20.2.4/src/librados/CMakeLists.txt#L34-L36)).
  The shipped libraries agree: `readelf -d` on `librados.so.2.0.0` and
  `libceph-common.so.2` from `quay.io/ceph/ceph:v20.2.4` lists no malloc,
  tcmalloc or jemalloc in NEEDED. radosgw links the build's allocator,
  tcmalloc when gperftools is found
  ([CMakeLists.txt:457-465](https://github.com/ceph/ceph/blob/v20.2.4/CMakeLists.txt#L457-L465),
  [src/rgw/CMakeLists.txt:495-500](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/CMakeLists.txt#L495-L500)).
  rgw-go links the same full tcmalloc, `libtcmalloc.so.4`
  (`internal/radosclient/goceph/tcmalloc.go:13`), into the own DT_NEEDED of
  every binary and test that links librados. gcc's driver puts libc after
  every library the link names, so in the loader's global scope tcmalloc's
  `malloc` and `free` come before libc's, and librados's, go-ceph's and
  libc's own calls bind to them. A goceph spec fails when the process's
  `malloc` is not the full tcmalloc's, or when its libunwind is mapped from
  another directory than tcmalloc
  (`internal/radosclient/goceph/tcmalloc_test.go:12-14`).
  Until 2026-11-03 rgw-go linked no allocator, so those 4 MiB copies came
  from glibc malloc. glibc gives a contended thread its own arena, its
  dynamic mmap threshold (mallopt(3)) moves chunks of that size into the
  arenas, and it keeps the arenas' top chunks.

  goceph builds a Read's or a Write's go-ceph op, and so makes its copies,
  only once the in-flight limiter admits the op
  (`internal/radosclient/goceph/pool.go:333-350` and `:405-425`). An op
  waiting for admission therefore holds none. The limiter's byte budget is a
  sixteenth under `objecter_inflight_op_bytes` unless `MaxInflightBytes`
  sets it. It weighs the payloads librados's objecter budgets, and exec
  inputs (`internal/radosclient/goceph/limiter.go:148-267`; see "The
  objecter throttle blocks the submitting thread"). So the copies it bounds
  are those of write data, of xattr names and values set, removed or
  compared, of omap keys and values set or removed, and of exec input, and
  even those have two exceptions:
  - An op weighing more than the whole budget takes all of it but holds its
    whole copy (`internal/radosclient/goceph/limiter.go:52-57`).
  - `objecter_inflight_op_bytes = 0` leaves the budget unbounded
    (`internal/radosclient/goceph/limiter.go:124-130`).

  The copies it does not weigh are bounded only by the operation count: an
  omap comparison's key and value, an omap read's keys and bounds, and class
  and method names. librados's own allocation per step stays bounded only by
  the operation count too, because librados does not budget it either, as
  the registry entry
  [radosgw holds about 8 KiB of librados memory for each metadata header a PUT sends](ceph-upstream-bugs.md#radosgw-holds-about-8-kib-of-librados-memory-for-each-metadata-header-a-put-sends)
  finds in radosgw. A small append to an empty bufferlist takes a whole
  buffer, because `refill_append_space` rounds the allocation up to
  `CEPH_BUFFER_ALLOC_UNIT`, 4096 bytes
  ([buffer.cc:52](https://github.com/ceph/ceph/blob/v20.2.4/src/common/buffer.cc#L52),
  [:1318-1338](https://github.com/ceph/ceph/blob/v20.2.4/src/common/buffer.cc#L1318-L1338),
  [:1348-1373](https://github.com/ceph/ceph/blob/v20.2.4/src/common/buffer.cc#L1348-L1373)
  at v20.2.4;
  [:48](https://github.com/ceph/ceph/blob/v19.2.7/src/common/buffer.cc#L48),
  [:1269-1289](https://github.com/ceph/ceph/blob/v19.2.7/src/common/buffer.cc#L1269-L1289),
  [:1291-1316](https://github.com/ceph/ceph/blob/v19.2.7/src/common/buffer.cc#L1291-L1316)
  at v19.2.7). A setxattr step with a non-empty value makes two such
  appends; an empty value appends nothing:
  - its value, into a list of its own
    ([librados_c.cc:3733-3745](https://github.com/ceph/ceph/blob/v20.2.4/src/librados/librados_c.cc#L3733-L3745),
    the same lines at v19.2.7);
  - its name, into the step's `indata`
    ([Objecter.h:190-197](https://github.com/ceph/ceph/blob/v20.2.4/src/osdc/Objecter.h#L190-L197)
    at v20.2.4,
    [:192-199](https://github.com/ceph/ceph/blob/v19.2.7/src/osdc/Objecter.h#L192-L199)
    at v19.2.7).

  An exec appends its class and method names the same way
  ([Objecter.h:227-243](https://github.com/ceph/ceph/blob/v20.2.4/src/osdc/Objecter.h#L227-L243)
  at v20.2.4,
  [:229-245](https://github.com/ceph/ceph/blob/v19.2.7/src/osdc/Objecter.h#L229-L245)
  at v19.2.7). This was measured against librados 20.2.4 with a scratch C
  program, not kept. It links librados, which `rados_create_write_op` needs
  no connection for, and adds `rados_write_op_setxattr` steps with a 2-byte
  value. It then compares glibc's `mallinfo2` `uordblks` plus `hblkhd`
  after building the op with the same sum before. One such step held 8448
  bytes, and 900 in one op held 7,621,040.
- **Status:** mitigated. rgw-go copies an op's payload into C memory only once
  the in-flight limiter admits the op. So the copies it weighs alive at once
  are bounded by the limiter's byte budget, with the two exceptions above.
  The unweighted copies and librados's per-step buffers are bounded only by
  the operation count: `objecter_inflight_ops` less 16, 1008 by default,
  unless `MaxInflightOps` sets it. With `objecter_inflight_ops = 0` nothing
  bounds the count (`internal/radosclient/goceph/limiter.go:116-123`).
  Earlier builds made every copy before parking on the limiter, so every
  parked op held its copies. What the C heap keeps after use is the
  allocator's: glibc's defaults kept what its arenas once held and grew with
  every load, where tcmalloc held the heap near what librados had in flight
  at no measurable CPU cost (the measurements below). So rgw-go links
  tcmalloc, as radosgw does. Under glibc, two settings mitigated the arena
  growth, measured at 1-2 in flight
  ([2026-11-02-memory-tentacle](benchmarks/2026-11-02-memory-tentacle/REPORT.md),
  section 6). `MALLOC_ARENA_MAX=2` left 2 arenas holding 50.0 MiB and cut
  the end-of-run VmRSS from 238 to 107 MiB, at no measured CPU cost.
  `GLIBC_TUNABLES=glibc.malloc.mmap_threshold=1048576` left 18.5 MiB and an
  end-of-run VmRSS of 77 MiB, for 29% more gateway CPU on 256 MiB objects,
  all of it system time. Neither applies to tcmalloc, and nothing sets them.
- **Measure:** the C heap under the linked tcmalloc in the derived image,
  whose glibc is 2.34 to the build host's 2.42, and under a pod's
  `memory.max`; Squid. The tcmalloc figures below preloaded the image's
  gperftools 2.9.1 into an rgw-go running on the host rather than linking
  it.
- **Measured (Tentacle, glibc):** after 256 MiB PUTs and GETs at 1-2 in
  flight, rgw-go's 41 arenas held 192.4 MiB, 98% of it free (`malloc_info`),
  and `malloc_trim(0)` returned 6.4 MiB of it
  ([2026-11-02-memory-tentacle](benchmarks/2026-11-02-memory-tentacle/REPORT.md)).
- **Measured (Tentacle, glibc against tcmalloc):** tcmalloc cost no
  measurable CPU on any load and held the C heap to what librados had in
  flight: 28 MiB after a sustained 256 MiB load against glibc's 181, and
  521 MiB after 32 concurrent 64 MiB PUTs against glibc's 869-895 MiB
  ([2026-11-03-allocator-tentacle](benchmarks/2026-11-03-allocator-tentacle/REPORT.md),
  section 1). That ran before the limiter admitted ops ahead of their
  copies. After it, at rgw-go 10b0eae on 2026-11-03, tcmalloc's heap
  peaked at 104 MiB at 32 concurrent 64 MiB PUTs and 105 MiB at 64, near
  the 92 MiB the limiter admitted, and six loads in a row on one process
  held it at 104-120 MiB. glibc's peaked at up to 483 and 697 MiB after one
  load and grew with every load: six took it from 499 to 1064 MiB at 32
  PUTs and from 720 to 1238 at 64, still growing.
- **Note:** a pure-Go client removes it: it would leave no C heap.

### A read needs its buffer sized up front

- **Evidence:** `rados_read_op_read` reads into a buffer of the length its
  caller gives, and go-ceph passes a Go buffer of that length. librados's
  C++ `read(0, 0)`, with which radosgw reads a whole system object into a
  bufferlist (`driver/rados/config/impl.cc:46-60` at v19.2.6), has no C
  equivalent: a zero length reads into an empty buffer, which librados
  fails with ERANGE when data remains (`radosclient.ReadStep`). A caller
  reading an object of unknown size therefore stats it first or reads into
  a buffer as large as the object can be. The driver reads each realm,
  period, zonegroup and zone object into a 4 MiB buffer (`rootObjectMax`),
  which goceph allocates in full for every such read.
- **Status:** accepted for the few reads at startup; a path that reads
  small objects often needs a size it knows, a stat, or a pooled buffer.
  The metadata reads (`sysobjs.read`) read into a 4 KiB buffer with a stat
  in the same operation, and read an object the stat shows larger again
  at that size, so only a metadata object above 4 KiB costs a second round
  trip.
- **Measure:** allocation per read against the object's size.
- **Measured:** not yet. The seam's read shapes reuse one buffer per worker,
  so the 2026-10-02 runs measure no allocation.

### Cancellation stops only the client

- **Evidence:** `rados_aio_cancel` makes the Objecter drop the operation with
  `-ECANCELED` (IoCtxImpl::aio_cancel). A write already sent to the OSD may
  still apply. Until the completion fires, Go buffers stay pinned and the I/O
  context must stay open. A pool closed with an abandoned operation in flight
  segfaulted in Task 12 before in-flight counting was added.
- **Note:** a pure-Go client has the same wire-level limit on sent writes, but
  owns its buffers and needs no pinning or reaper.
- **Abandoned tail writes:** a PUT's tail writes (`tailWriter.write`,
  `internal/driver/stripe.go`) run under the driver's lifetime context, not
  the request's, so a client that disconnects mid-PUT leaves no tail write
  abandoned while librados still reads its buffer; the write completes and
  the PUT then fails, and the writer removes its tails. A write that does
  return with a context error, as when the driver closes, may still be in
  flight with its buffer pinned until the completion fires, so the writer
  drops that buffer rather than return it to the pool, where the next PUT
  would overwrite bytes librados may yet send.

### An abandoned read's buffer is uncounted until librados completes it

- **Evidence:** a Read whose context ends returns at once, while librados
  may still write the read's pinned Go buffer until its completion fires
  (`radosclient.Pool.Read`, `internal/radosclient/cluster.go`); goceph keeps
  the op's in-flight limiter share until the reaper sees the completion
  (`internal/radosclient/goceph/pool.go:375-386`). The seam surfaces no
  completion to its caller, so the driver gives a read buffer's share of
  the memory budget back once the Read returns, and drops the buffer
  rather than pool it (`recycle`, `internal/driver/read.go`); a prefetch
  gives its share back the same way (`statHead`,
  `internal/driver/stat.go`). Until librados completes the op, that buffer
  is live and the budget does not count it.
- **Cost:** bounded by the in-flight limiter: an abandoned op keeps its
  limiter share, so the uncounted buffers never pass the limiter's byte
  bound, a sixteenth under `objecter_inflight_op_bytes`.
- **Note:** a pure-Go client owns its buffers and can drop a canceled read's
  reply, so it would count every buffer it holds.
- **Status:** accepted; found in the memory budget's design.
- **Measure:** uncounted bytes after cancellations under load, against the
  budget's held bytes.
- **Measured:** not yet.

### The librados at run time sets which cephx keys authenticate

- **Evidence:** Ceph 19.2.6 and 20.2.4 are the first releases whose cephx
  can parse AES256KRB5 keys, and an older librados fails `rados_connect`
  with such a key (`input/output error`), which is what the first
  integration workflow runs hit with noble's librados 19.2.3. Such keys are
  the default: Ceph's mkfs at those releases allows only AES256KRB5, and
  Rook, which allows both AES and AES256KRB5, makes AES256KRB5 the
  preferred type that new daemon keys, the RGW's included, take unless
  `cephx.daemon.keyType` overrides it. rgw-go therefore supports only
  librados 19.2.7 or later on Squid, the spec's cluster floor, or 20.2.4 or
  later on Tentacle. That is
  a support policy; technically the floor binds only when the key presented
  is AES256KRB5. It is a client floor, not a cluster floor: upgraded
  clusters keep their AES keys working. Under Rook the derived image is
  every daemon's image, so rgw-go's librados is the cluster's own release
  and meets the floor whenever the cluster can issue such keys. The headers
  used for building are unaffected.
- **Note:** a pure-Go client removes the coupling to the installed library
  only by implementing the AES256KRB5 cipher itself, RFC 8009
  AES256-CTS-HMAC-SHA384-192, wherever cephx uses a key: entity keys,
  tickets, authorizers and session keys. It then carries that work, and
  every future cipher change, instead of taking it from Ceph.
- **Detection:** `rados_version` reports the librados API version (3.0.0
  on every release), not the Ceph release. `goceph.Connect` reads the release
  from libceph-common's `ceph_version_to_str` by its mangled C++ symbol. It
  refuses a pre-Squid library up front and otherwise uses the release only to
  explain a failed connect. If the symbol disappears, both are skipped with a
  warning; the connect itself is unaffected.
- **Status:** accepted. CI runs each cluster's specs in that release's
  builder and rgw-go from its derived image, so the Squid cluster's run
  librados 19.2.7 and Tentacle's 20.2.4, each at its release's floor or
  above.

### Build and deployment cost

- **Evidence:** every build needs librados headers and the shared library.
  `CGO_ENABLED=0` and cross-compilation are impossible, so a release builds
  rgw-go once per Ceph release, in that release's builder (below), for
  linux/amd64 alone: no darwin or windows archive, and each archive names the
  Ceph release whose librados it links. CI builds and tests in that builder
  too, and installs no librados ("CI depended on the runner OS's Ceph
  packages" below). Every build that links librados also links gperftools's
  full tcmalloc, `libtcmalloc.so.4`, as radosgw does (see "librados's
  buffers live in tcmalloc's heap, as radosgw's do"), so it needs that
  library too, though no gperftools headers. A builder links the Ceph
  image's own, gperftools 2.9.1 in both releases' images, which radosgw
  already NEEDs, so CI's tests run the tcmalloc the derived image ships and
  the image adds nothing. A local build links a copy of the image's, with
  the image's libunwind, libstdc++ and libgcc_s beside it, through its
  directory in `-L` and in the executable's DT_RPATH; beside a private
  librados set, `CGO_LDFLAGS='-L<librados dir> -L<tcmalloc dir>
  -Wl,--disable-new-dtags,-rpath,<librados dir>,-rpath,<tcmalloc dir>'`.
  The copies carry no RUNPATH, so only a DT_RPATH finds their own
  dependencies beside them. A plain `-Wl,-rpath` becomes a DT_RUNPATH where
  the toolchain defaults to new dtags, as this build host's gcc does, and a
  DT_RUNPATH reaches only the executable's own NEEDED: the process then maps
  the copy and the host's libunwind, libstdc++ and libgcc_s, which the
  goceph spec refuses. Local sandboxed builds need `CCACHE_DISABLE=1`.
  Building the derived image adds two more costs:
  - A builder image per Ceph release (`hack/image/Containerfile.builder`),
    because the binary must link against the librados and glibc of the Ceph
    image it runs in: that image plus the `librados-devel` build matching the
    image's librados2, `git-core` and the Go toolchain. Building one needs a
    container engine and download.ceph.com, and adds about 305 MB over the
    Ceph image: 304.8 MB over `quay.io/ceph/ceph:v19.2.6` and 305.1 MB over
    `v20.2.4`, of which the Go toolchain is 257 MB and the package install
    48.1 MB (measured with podman 5.8.4).
  - A Go build cache per librados. Go's build cache "does not detect changes
    to C libraries imported with cgo" (`go help cache`, go1.27.1), and both
    floor images carry the same gcc, 11.5.0-15.el9, so a cache shared by
    builds against Squid's and Tentacle's librados could hand one release
    go-ceph objects compiled against the other's headers.
    `hack/image/run.sh`, which `cgo-build.sh` and CI run through, keeps one
    cache per builder.
- **Note:** a pure-Go client removes both: one `CGO_ENABLED=0` binary, built
  on any host with an ordinary build cache, would serve every release. The
  derived image stays one per release, because under Rook it is the Ceph
  image every daemon runs.

### CI depended on the runner OS's Ceph packages

- **Evidence:** until 2026-11-03 every CI job that linked librados
  installed it on the runner with apt: the unit jobs Ubuntu's own
  `librados-dev`, noble's 19.2.3 (run 41677861071), and the cluster jobs
  download.ceph.com's 20.2.4 noble packages, which served both clusters.
  - On 2026-11-03 GitHub's `ubuntu-latest` became ubuntu-26.04, resolute.
    The cluster jobs' install failed there: `librados2 20.2.4-1noble`
    depends on `libthrift-0.19.0t64`, which resolute does not have (run
    41703346092). Every integration and s3-tests run failed, so every pull
    request that touched code was red.
  - The unit jobs kept passing, on resolute's librados 20.2.0, which no
    release ships, and in #554's run on the runner image's gperftools 2.18.1
    (run 41703345976).
  - Neither set was the images': rgw-go ships with librados 19.2.7 or
    20.2.4 and gperftools 2.9.1, and the Squid cluster ran a Tentacle
    client.
- **Note:** a pure-Go client removes it. A `CGO_ENABLED=0` binary needs no
  librados on any host, so CI could build and test on any runner.
- **Status:** worked around. Every CI job that compiles, tests, lints,
  analyzes or runs rgw-go against librados runs in the release's builder,
  and rgw-go runs from the release's derived image, so each runs the librados
  and tcmalloc the release ships. No runner installs a Ceph package
  (`hack/rooket/README.md`, "Running in the builder"). The builders come
  from the Actions cache or are built: about 435 MiB each as zstd.

### A private librados's RUNPATH overrides the executable's rpath

- **Evidence:** Ceph's el9 builds of `librados.so.2` and
  `libceph-common.so.2` carry a DT_RUNPATH of `/usr/lib64/ceph`: `readelf -d`
  of each, as librados2-20.2.4-0.el9 installs it in the pinned
  `quay.io/ceph/ceph:v20.2.4` image, shows `Library runpath:
  [/usr/lib64/ceph]`. Ceph's build sets `CMAKE_INSTALL_RPATH` to
  `CEPH_INSTALL_FULL_PKGLIBDIR`, its package library directory, "so
  libceph-common can be found"
  ([CMakeLists.txt:6-13](https://github.com/ceph/ceph/blob/v19.2.7/src/CMakeLists.txt#L6-L13),
  [CMakeLists.txt:6-13](https://github.com/ceph/ceph/blob/v20.2.4/src/CMakeLists.txt#L6-L13)).
  The dynamic loader searches an object's DT_RUNPATH for that object's own
  dependencies, and for an object that has one it ignores every DT_RPATH,
  the executable's included (ld.so(8)). So a cgo binary linked against a
  private copy of librados with `-L<dir> -Wl,--disable-new-dtags,-rpath,<dir>`
  loads `librados.so.2` from `<dir>`, but librados looks for
  `libceph-common.so.2` in `/usr/lib64/ceph`, and libceph-common looks there
  for its own dependencies, `libthrift-0.15.0.so` among them. On the build
  host, where Fedora's librados2-19.2.6-1.fc43 installs a
  `libceph-common.so.2` in that directory, a probe linked so against an
  unmodified copy of the image's librados, libceph-common and libthrift
  resolves `libceph-common.so.2 => /usr/lib64/ceph/libceph-common.so.2`
  under `ldd`, and exits 127 with `symbol lookup error: .../librados.so.2:
  undefined symbol: _ZN7mempool6shardsE` before it prints anything, though
  it calls only `rados_version`: both libraries bind every symbol at load
  (`readelf -d`: `FLAGS BIND_NOW`), and 19.2.6's libceph-common lacks one
  that 20.2.4's librados needs.
- **What it means:** whoever links rgw-go against a librados that is not
  the system's, such as one copied from a Ceph image to build against a
  cluster's release, cannot select it with the executable's rpath alone.
  Where the host has another Ceph release's libraries in `/usr/lib64/ceph`,
  the process takes librados from the copy and libceph-common from the
  host. Here that failed at load, but the loader checks only that each
  symbol exists, so a mix in which no symbol is missing would load and run
  the two releases' code together. One of two changes keeps the set whole:
  - Rewrite the RUNPATH of each copied file that carries one to `$ORIGIN`,
    so that the set finds its Ceph members in its own directory however the
    executable was linked. The build host's environment does this, as a
    15-byte overwrite of the string in `.dynstr`, which fits because
    `$ORIGIN` is shorter than `/usr/lib64/ceph`; `readelf -W -d --dyn-syms
    -V` before and after differs in the runpath line alone. The two files'
    sha256 then differ from the RPM's digests, so their provenance is the
    pre-edit hash, which matches the RPM, and that diff.
  - Keep the files byte-identical and have the executable load the
    dependencies itself, adding
    `-Wl,--push-state,--no-as-needed -l:libceph-common.so.2 -l:libthrift-0.15.0.so -Wl,--pop-state`
    to CGO_LDFLAGS. The executable then lists both in its own DT_NEEDED,
    found through its own rpath, and the loader reuses the loaded object of
    that name when librados asks for it; `--no-as-needed` keeps the entries,
    since the executable calls neither directly. The same probe linked so
    against the unmodified copy resolves all three from the copy's
    directory and runs `rados_create`; rgw-go itself has not been built
    this way. It changes the symbol lookup order, `ldd` of the library
    alone still names the host's copy, and a binary linked without the
    extra flags falls back to the host's copy.

  Where librados is the system's, as in the derived image, the RUNPATH does
  no harm: there one package, librados2, installs both librados and
  `/usr/lib64/ceph/libceph-common.so.2`.
- **Plugins:** libceph-common loads its plugins, the compressors among them,
  from `plugin_dir`, which defaults to the same `/usr/lib64/ceph`
  (`@CEPH_INSTALL_FULL_PKGLIBDIR@`,
  [global.yaml.in:751-760](https://github.com/ceph/ceph/blob/v19.2.7/src/common/options/global.yaml.in#L751-L760),
  [global.yaml.in:751-760](https://github.com/ceph/ceph/blob/v20.2.4/src/common/options/global.yaml.in#L751-L760)),
  not from beside the library. `PluginRegistry::load` opens
  `<plugin_dir>/<type>/libceph_<name>.so`, or failing that
  `<plugin_dir>/libceph_<name>.so`, and once it is open refuses with EXDEV
  a plugin whose version string is not the library's own
  ([PluginRegistry.cc:135-171](https://github.com/ceph/ceph/blob/v19.2.7/src/common/PluginRegistry.cc#L135-L171),
  [PluginRegistry.cc:135-171](https://github.com/ceph/ceph/blob/v20.2.4/src/common/PluginRegistry.cc#L135-L171)),
  so a private set whose process needs a plugin fails to load it unless
  `plugin_dir` names a directory of that release's plugins. On the build
  host `/usr/lib64/ceph` holds no `compressor` or `crypto` directory, and
  the host's verification loaded no plugin.
- **Class:** inherent: it comes from how Ceph builds librados, not from
  go-ceph or cgo.
- **Status:** worked around on the build host by the RUNPATH rewrite.
- **Note:** a pure-Go client links no librados, so it has no library set to
  keep whole.
- **Found:** setting up the build host's library set for Ceph 20.2.4,
  2026-10-30; the probes above ran on 2026-10-31.

### go-ceph cuts object names at a NUL byte

- **Evidence:** librados's C API takes every object, pool, namespace and
  xattr name as a NUL-terminated `const char *`
  (`rados_write_op_operate`, `rados_read_op_operate`,
  include/rados/librados.h:3193-3196 and :3616-3619 at v19.2.6, :3194 and
  :3617 at v20.2.4), and go-ceph passes each Go string through
  `C.CString`, which the C side reads only up to the first NUL (go-ceph
  cbf97f85fcf5 rados/write_op.go:48, read_op.go:43,
  rados_write_op_setxattr.go:22, ioctx.go:134 for the namespace,
  conn.go:112 for the pool, and every other name argument in rados/). A Go
  string holding a NUL therefore names the object its first part names,
  silently. librados's C++ API, which radosgw uses, takes the name as a
  `std::string` (`IoCtx::operate`, include/rados/librados.hpp:1170 at
  v19.2.6, :1191 at v20.2.4) and keeps the whole name, so radosgw stores
  an object under a name holding a NUL where rgw-go would read or write
  another one. An omap listing's start and prefix are C strings too
  (read_op.go:99-100, read_op_omap_get_keys.go:126), while an omap key
  set, removed, compared or read by key goes with its length
  (`rados_write_op_omap_set2`, `rados_write_op_omap_rm_keys2`,
  `rados_read_op_omap_get_vals_by_keys2`, `rados_write_op_omap_cmp2`), so a
  NUL in one is kept.
- **Class:** inherent in the C API; go-ceph could refuse such a name with
  an error rather than cut it, which is an upstream candidate for
  ceph/go-ceph.
- **Status:** worked around. Every name that reaches go-ceph from user
  bytes has a NUL check above it:
  - The S3 and admin handlers refuse a NUL in the decoded path, as
    radosgw's `ERR_ZERO_IN_URL` does (`internal/s3/request.go`,
    `internal/admin/handler.go`, `internal/cli/serve.go`), which covers a
    bucket name and an object key given in the path.
  - The metadata sections refuse a NUL in the key on every get, put and
    remove, and in a document's bucket id, marker, entry point or instance
    owner, which names the owner's bucket list, explicit placement pool,
    attr name, user id, email, account id, which names the account's
    object, and access or Swift key id (400 InvalidArgument;
    `op.RefuseNULKey` and `op.RefuseNUL`,
    `internal/op/metadata.go`; docs/differences.md, "The metadata sections
    write only what keeps a user or bucket whole").
  - Where radosgw keeps a NUL, every other request argument that becomes
    part of such a name is refused with one before authentication, which
    reads the access key's index object: the S3 `versionId` and `uploadId`,
    every query argument's name (an `x-amz-meta-*` one names an xattr), and
    the `x-amz-copy-source`'s tenant, bucket, key and `versionId` as either
    of its parses reads them (400 InvalidArgument; `refuseNUL`,
    `internal/s3/request.go`); the admin `uid`, `tenant`, `email`,
    `access-key`, `subuser`, `account-id`, `bucket`, `bucket-id`,
    `new-bucket-name`, `object`, `id` and `name`, as `get_string` decodes
    them (400 InvalidArgument; `Args.RefuseNUL`,
    `internal/admin/request.go`); and a query's access key (403
    InvalidAccessKeyId) and a system user's `rgwx-uid` (403 AccessDenied),
    `internal/auth`. A list prefix or marker reaches the bucket index only
    inside an encoded class call, which keeps its NUL. docs/differences.md,
    "A NUL in a request argument that names a RADOS object is refused",
    records the difference from radosgw.
  - Beneath every check, goceph refuses an oid, a locator, an xattr name or
    an omap listing's start or prefix holding a NUL with
    `radosclient.ErrNULName` before the op reaches librados
    (`internal/radosclient/goceph/pool.go`, `translate.go`), so a name no
    check above covers fails rather than names another object. Pool and
    namespace names come from the zone configuration, not a request, and
    `Cluster.Pool` refuses one holding a NUL the same way
    (`internal/radosclient/goceph/cluster.go`).
- **Found:** N Task 8 re-review, 2026-10-08; the request checks and the
  goceph guard came with X23.

### librados' C API has no u64-mode cmpxattr

- **Evidence:** `rados_write_op_cmpxattr` and `rados_read_op_cmpxattr`
  compare an xattr in string mode only: both pass
  `CEPH_OSD_CMPXATTR_MODE_STRING`
  ([librados_c.cc:3667-3683](https://github.com/ceph/ceph/blob/v19.2.7/src/librados/librados_c.cc#L3667-L3683) and
  [librados_c.cc:4148-4164](https://github.com/ceph/ceph/blob/v19.2.7/src/librados/librados_c.cc#L4148-L4164),
  [librados_c.cc:3667-3683](https://github.com/ceph/ceph/blob/v20.2.4/src/librados/librados_c.cc#L3667-L3683) and
  [librados_c.cc:4148-4164](https://github.com/ceph/ceph/blob/v20.2.4/src/librados/librados_c.cc#L4148-L4164)),
  and go-ceph binds those. The C++ API's
  `ObjectOperation::cmpxattr(name, op, uint64_t)` sends
  `CEPH_OSD_CMPXATTR_MODE_U64`
  ([librados_cxx.cc:130-137](https://github.com/ceph/ceph/blob/v19.2.7/src/librados/librados_cxx.cc#L130-L137),
  [librados_cxx.cc:130-137](https://github.com/ceph/ceph/blob/v20.2.4/src/librados/librados_cxx.cc#L130-L137)),
  in which the OSD parses the stored value as a decimal number, an empty
  one as 0, and compares the operand with it
  ([PrimaryLogPG.cc:4937-4974](https://github.com/ceph/ceph/blob/v19.2.7/src/osd/PrimaryLogPG.cc#L4937-L4974),
  [PrimaryLogPG.cc:5005-5042](https://github.com/ceph/ceph/blob/v20.2.4/src/osd/PrimaryLogPG.cc#L5005-L5042)).
  radosgw guards `apply_olh_log`'s head op with `cmpxattr(olh.ver, GTE,
  last epoch)` in that mode
  ([rgw_rados.cc:8435](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/driver/rados/rgw_rados.cc#L8435),
  [rgw_rados.cc:9181](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/driver/rados/rgw_rados.cc#L9181))
  and `clear_olh`'s removal with `cmpxattr(olh.ver, EQ, ver)`
  ([rgw_rados.cc:8617](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/driver/rados/rgw_rados.cc#L8617),
  [rgw_rados.cc:9363](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/driver/rados/rgw_rados.cc#L9363)).
  In string mode a GTE puts "9" above "10".
- **Class:** inherent in the C API. Lifting it takes a librados change that
  adds the mode to the C functions, then a go-ceph binding; none is asked
  for upstream now, since the guard below is correct and compatible.
- **Status:** worked around. `applyOLHLog` (`internal/driver/olh_head.go`)
  guards on `cmpxattr(olh.ver, EQ, <the bytes it read>)` in string mode,
  which refuses an apply whenever another writer moved `olh.ver` since the
  head was read; docs/differences.md, "apply_olh_log's olh.ver guard is EQ
  on the bytes read, retried from a fresh read", records the difference.
  `clearOLHHead` compares the decimal `ver`, the bytes an apply writes,
  which the u64 EQ matches too. The state written is radosgw's.
- **Note:** a pure-Go client encodes the op itself and can send the u64
  mode.
- **Found:** phase 2 research for versioning, recorded with the OLH head
  operations, 2026-10-15.

### librados' C API cannot add perf counters to the manager report

- **Evidence:** a librados client that registers as a service daemon
  reports to the manager the perf counters of its own CephContext:
  `MgrClient::_send_report` walks `cct->get_perfcounters_collection()`
  ([MgrClient.cc:325-444](https://github.com/ceph/ceph/blob/v19.2.7/src/mgr/MgrClient.cc#L325-L444),
  [MgrClient.cc:326-438](https://github.com/ceph/ceph/blob/v20.2.4/src/mgr/MgrClient.cc#L326-L438)).
  radosgw shares one context between its process and its librados handle
  (`init_with_context`,
  [rgw_rados.cc:1129](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/driver/rados/rgw_rados.cc#L1129),
  [rgw_rados.cc:1166](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/driver/rados/rgw_rados.cc#L1166))
  and adds its `rgw` logger to it
  ([rgw_perf_counters.cc:102-108](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_perf_counters.cc#L102-L108),
  [rgw_perf_counters.cc:106-112](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_perf_counters.cc#L106-L112)),
  so its report carries them. librados.h declares no perf counter call at
  either tag, so a C client's context holds librados's own counters alone,
  and rgw-go, which counts its requests in Go, cannot add them to the
  report.
- **Class:** inherent in the C API.
- **Status:** accepted. `docs/differences.md`, "The manager gets none of
  radosgw's rgw perf counters from rgw-go", records the difference. rgw-go
  serves its own counters on its `--metrics-addr` listener, and
  ceph-exporter, which the prometheus module leaves the perf counters to by
  default, reads a daemon's admin socket rather than the manager.
- **Note:** a pure-Go client speaks the manager protocol itself, so it can
  report any counters; it then sends the registration, the beacons and the
  close itself too.
- **Found:** the service-map research, 2026-10-30.

## RADOS semantics that shape the client

These come from the OSD, not from cgo, so a pure-Go client has them too.

### A read in the same operation sees the object as it was before the operation

- **Evidence:** a ReadOp can run a modifying class method with RETURNVEC and
  the change persists, but a later read step in the same op returns the
  pre-op value (replicated pools read attrs from the object store;
  PrimaryLogPG getattr_maybe_cache). Class clients therefore rely on a
  method's own output, never on reading back its effect.
- **Status:** found in Task 12, confirmed on Squid and Tentacle.

### Two modifying class methods in one operation both see the pre-op state

- **Evidence:** the later one's write wins, e.g. two rgw_gc queue enqueues in
  one op keep only the second entry.
- **Status:** found in Task 14 (gc), confirmed on Squid.

### A class method run in a read operation leaves the object's mtime unchanged

- **Evidence:** radosgw runs reset_user_stats2 in an ObjectWriteOperation;
  rgw-go runs it in a ReturnVec ReadOp so it can return data, and a read op
  carries no mtime (PrimaryLogPG.cc). Harmless today because nothing reads
  `<user>.buckets`' mtime.
- **Status:** found in Task 14 (user) review.

## Binding

| Limitation | Found | Status |
|---|---|---|
| Empty or nil buffers panicked in `WriteOp.SetXattr` and the steps behind `Write`, `WriteFull`, `WriteSame`, `CmpExt` and `ReadOp.Read` (`&b[0]` with no length check) | Task 12 planning | Fixed on the fork's `rgw-go` branch by ceph/go-ceph#1345 (jhoblitt/go-ceph#5); upstream PR open |
| The same unguarded `&b[0]` in `IOContext.WriteFull`, `Append`, `GetXattr`, `SetXattr`, the ioctx buffer loops, the striper and `Checksum` | Fork follow-up | Fixed by the same ceph/go-ceph#1345, which also covers these sites and the striper |
| `ReadOp.Operate` reported a positive return as an error, breaking CmpXattr guards and discarding later steps' results | Task 11 review | Fixed on `rgw-go` by ceph/go-ceph#1344 (jhoblitt/go-ceph#6); upstream PR open |
| go-ceph's WriteOp reports a positive librados return as an error, although the OSD committed the write | Task 14 (rgw guard sign experiment) | Fixed on `rgw-go` by ceph/go-ceph#1344 (jhoblitt/go-ceph#6), sync and async; the goceph workaround stays harmless |
| `rados_read_op_stat2` needs Reef or later and was not version-gated | Task 11 review | Fixed |
| No async write with an mtime (`rados_aio_write_op_operate2` unbound), so mtime writes fall back to a blocking call | Task 12 review | Fixed on `rgw-go` (jhoblitt/go-ceph#12, fork-only): `WriteOp.OperateAsyncWithMtime`, Reef or later |
| The object-list iterator drops the locator (`rados_nobjects_list_next2` unbound) | Task 12 review | Fixed on `rgw-go` (jhoblitt/go-ceph#13, fork-only): `Iter.Locator()` |
| `rados_aio_cancel` is unbound | Registry audit | Open |
| No gap: a pool's required write alignment is bound. `IOContext.RequiresAlignment` and `IOContext.Alignment` call `rados_ioctx_pool_requires_alignment2` and `rados_ioctx_pool_required_alignment2` (rados/ioctx_pool_requires_alignment.go:16, rados/ioctx_pool_alignment.go:16 at go-ceph cbf97f85fcf5, and upstream go-ceph since v0.34.0 at the latest, outside `ceph_preview`), and `Pool.RequiredAlignment` (internal/radosclient/goceph/pool.go) asks them as `RGWRados::get_required_alignment` does | Unit W Task 1 | Nothing to lift; the seam method needed no fork change |
| `Iter.Token()` returns the listing cursor's hash position, which the Objecter moves past each fetched batch while librados hands the batch out one entry at a time, so a token taken mid-batch resumes after entries not yet returned; it is not a per-entry resume marker | Phase 1 planning (admin API) | Worked around: `Pool.ListObjectsFrom` seeks to the last object's placement hash and skips every entry hobject order puts at or before that object, since the seek restarts at the start of the hash's placement group (next row) |
| `Iter.Seek` (`rados_nobjects_list_seek`) is exact only once the listing has fetched. `Objecter::list_nobjects_seek(uint32_t)` sets the position but leaves `NListContext::sort_bitwise` alone, which is false on a fresh listing (osdc/Objecter.h:2223 at v19.2.6, :2190 at v20.2.4). The first fetch then takes the cluster's SORTBITWISE as a change of order and restarts at `hobject_t(hash=current_pg)`, the first position of the hash's placement group (osdc/Objecter.cc:3761-3773 and :3828-3835 at v19.2.6, :3934-3946 and :4001-4008 at v20.2.4). After a fetch the flag is true and `IoCtxImpl::nlist_seek` leaves it so (librados/IoCtxImpl.cc:538-543 at v19.2.6, :545-550 at v20.2.4), so a later seek is exact. go-ceph's `Iter()` opens a fresh listing and rgw-go seeks before the first `Next`, so every resumed page replays the start of the group, and the OSD walks every namespace's objects in that range: PGNLS filters the namespace object by object (osd/PrimaryLogPG.cc:1366-1369 at v19.2.6, :1408-1411 at v20.2.4). The constraint is that the C API cannot rebuild a cursor from a stored value. The exact `rados_nobjects_list_seek_cursor` takes a `rados_object_list_cursor`, which C hands out only from a live listing or enumeration (`rados_nobjects_list_get_cursor`, `rados_object_list_begin` and `_end`, `rados_object_list`'s next, `rados_object_list_slice`; include/rados/librados.h:1110-1272 at v19.2.6, :1111-1273 at v20.2.4), with no counterpart to C++'s `ObjectCursor::from_str` (librados.hpp:100 at both tags). The fork binds neither nobjects cursor call, only `rados_object_list` (rados/ioctx.go:331-358). A seek on an I/O context whose pool was deleted aborts the process: `list_nobjects_seek` calls `OSDMap::raw_pg_to_pg`, which `ceph_assert`s that the pool is in the client's map (osd/OSDMap.h:1432-1436 at v19.2.6, :1464-1468 at v20.2.4). An unseeked listing gets ENOENT instead (osdc/Objecter.cc:3813-3819, :3986-3992), the code `rados_nobjects_list_next2` also returns at a listing's end (librados/librados_c.cc:2473-2481 at both tags), so go-ceph's `Iter.Err` reads it as an empty listing. goceph reuses idle I/O contexts, so a context can predate the deletion by more than one call, and a pre-check would race it | N Task 2 review | Worked around for the replay: `radosclient.ListPage` skips by hobject order everything a seek replays before the resume point, so a resumed page re-reads up to one placement group. The abort is open (docs/ceph-upstream-bugs.md, "librados aborts the process on a listing seek after its pool is deleted"). Suggested lift, inferred from the code and not run: bind `rados_nobjects_list_seek_cursor` in the fork. A cursor seek to `rados_object_list_begin`, a fresh `hobject_t()` (librados/librados_c.cc:2239-2246; osdc/Objecter.cc:5143-5146 at v19.2.6, :5332-5335 at v20.2.4), sets `sort_bitwise` (Objecter.cc:3784, :3957), after which the hash seek is exact and the replay disappears |
| With several failing steps, the op-level errno is picked from a Go map, so it varies between runs | Task 12 review | Fixed on `rgw-go` by ceph/go-ceph#1344: step errors are reported in step order; the rgw-go workaround stays harmless |
| A failed unwatch removes the watcher but never closes its channels, leaking the dispatch goroutine | Task 12 review | Fixed on `rgw-go` by ceph/go-ceph#1341 (jhoblitt/go-ceph#2): `Delete` closes the channels even when the unwatch fails; the rgw-go workaround stays harmless |
| `OmapCmp` bound to `omap_cmp`, which truncates keys at a NUL byte | Task 11 | Fixed: binds `omap_cmp2` |
| Exec-step output parameters lived in Go memory written after the call returned | Task 11 ruling | Fixed on `rgw-go` by ceph/go-ceph#1343 (jhoblitt/go-ceph#8): C-allocated; the `ReadOp.Read` buffer is pinned too |
| After a successful unwatch, a watch callback that looked the watcher up before `Delete` can reach its `select` after `done` and `events` are closed and pick the send on the closed channel, which panics on a librados thread (go-ceph watcher.go:355-358); fix: close(done), rados_watch_flush, then close the channels. `watchErrorCb` has the same window on the errors channel | Task 12 review; final review | Fixed on `rgw-go` by ceph/go-ceph#1341 (jhoblitt/go-ceph#2): close `done`, `rados_watch_flush`, then close `events` and `errors` |
| `IOContext.WatchWithTimeout` and `Watcher.Delete` call librados synchronously (`rados_watch3`; `rados_unwatch2`, then `rados_watch_flush`; go-ceph cbf97f85fcf5 rados/watcher.go:109-123, :179-191), and the fork binds none of `rados_aio_watch2`, `rados_aio_unwatch` and `rados_aio_watch_flush`, which librados has (librados.h:2541, :2601, :2752 at v19.2.6; :2542, :2602, :2753 at v20.2.4). goceph's `Pool.Watch` checks ctx only on entry, and `watch.Close` unwatches and flushes synchronously (both in internal/radosclient/goceph/pool.go). With `rados_osd_op_timeout` at its default of 0, a watch or unwatch can wait as long as its PG is unavailable, so the driver's control-watch worker outlives its context and a SIGTERM waits for it. radosgw blocks the same way. `RGWWatcher::reinit` re-registers through the synchronous `register_watch` (svc_notify.cc:108, :160-168 at v19.2.6; :106, :125-133 at v20.2.4, which with `null_yield` calls the synchronous `watch2`, rgw_tools.cc:129-131). Shutdown waits for every unwatch and the flush: at v19.2.6 `finalize_watch` unwatches and flushes synchronously (:266-276, :328-341); at v20.2.4 it spawns each unwatch as an awaited `librados::async_unwatch` on a private io_context that `shutdown` runs to completion, and flushes synchronously (:226-240, :293-302, :314-328; rgw_tools.cc:138-142) | M Task 2 review | Open. Lifted by an aio watch, unwatch and flush binding in the fork, with which goceph returns at ctx's end and leaves the op in flight (see "Cancellation stops only the client"), or by a non-zero `rados_osd_op_timeout`, which the Objecter arms on the watch registration and the unwatch as on every other OSD op (`_op_submit_with_budget`, osdc/Objecter.cc:597 and :2317-2324 at v19.2.6, :617 and :2385 at v20.2.4) |
| `WatchWithTimeout` holds the package-wide `watchersMtx` for writing across the synchronous `rados_watch3` (rados/watcher.go:113-123), and the notify and error callbacks and `NotifyEvent.Ack` take it for reading (:370-372, :383-385, :271-273). While one registration blocks, no other watch in the process delivers a notify, reports an error or acks (goceph acks from its dispatch goroutine, `watch.dispatch` in internal/radosclient/goceph/pool.go). The driver re-registers a lost control watch while the others stay registered. So while that registration stays blocked, every notify a gateway, radosgw or rgw-go, sends to a control object whose PG is healthy waits out its notify timeout, `client_notify_timeout`, 10 s by default (mds-client.yaml.in:131-134; IoCtxImpl.cc:1800-1802 at v19.2.6, :1824-1826 at v20.2.4). So does each of the up to `rgw_max_notify_retries` invalidations, 10 by default (rgw.yaml.in:3368 at v19.2.6, :3553 at v20.2.4), that radosgw's `robust_notify` and rgw-go's `distribute` send after a timeout (svc_notify.cc:481-511 at v19.2.6, :468-498 at v20.2.4; internal/driver/notify.go). Each metadata write in the zone then waits up to (1 + 10) × 10 s = 110 s, after which its notify fails with ETIMEDOUT and is logged, and radosgw's write returns its own result (svc_sys_obj_cache.cc:344-353 at both releases). That lasts as long as the PG blocking the registration stays unavailable, which with `rados_osd_op_timeout` at 0 has no bound. `Delete` takes the same lock (rados/watcher.go:180-185), so no watch closes meanwhile either. radosgw takes its `watchers_lock` only after the watch call returns (`register_watch`, svc_notify.cc:160-168 at v19.2.6, :125-133 at v20.2.4) | M Task 2 fix round | Open. Lifted in the fork by not holding `watchersMtx` across the C call, for example by handing the callbacks the watcher through `rados_watch3`'s `arg` as a `cgo.Handle` rather than looking it up by cookie |
| `IOContext.LockExclusive` and `IOContext.Unlock` call librados synchronously (`rados_lock_exclusive` and `rados_unlock`; go-ceph cbf97f85fcf5 rados/ioctx.go:483-505, :582-594), and goceph's `Pool.LockExclusive` and `Pool.Unlock` check ctx only on entry (`withIOContext`, internal/radosclient/goceph/pool.go). With `rados_osd_op_timeout` at its default of 0, a lock or unlock waits as long as its PG is unavailable, whatever ctx does, so a caller cannot bound a shutdown that takes or releases one. Both calls send one write op holding cls_lock's `lock` or `unlock` exec (`IoCtx::lock_exclusive` and `IoCtx::unlock`, librados_cxx.cc:1772-1802 at v19.2.7, :1779-1809 at v20.2.4; cls_lock_client.cc:32-81 at both tags) | C9's re-review, round 1 | Worked around in the lifecycle worker, which sends that same op as a write op (`lcShard.tryLock` and `lcShard.unlock`, internal/driver/lc_worker.go), so goceph's callback and pipe completion modes stop waiting for it at ctx's end and leave it in flight. A lock left so may still land, so the worker unlocks after it; until 2026-12-22 it did not, and about three in four stops during a lifecycle pass left a shard locked for `rgw_lc_lock_max_time`. goceph's sync mode (`--rados-completions=sync`) still waits for the OSD, and in every mode `Close` still waits for an op left in flight (see "Cancellation stops only the client"), so a lock or unlock on an unavailable PG still holds the gateway's exit. The lifecycle entry writes' `guardLCModify` and `unlockLC` (internal/driver/lc_shards.go) and the GC's shard lock (internal/driver/gc.go) still use the synchronous calls. Lifted for every caller by sending cls_lock's exec as a write op, as the lifecycle worker does, which needs no fork change, by an aio lock and unlock binding in the fork, or by a non-zero `rados_osd_op_timeout` |
| (rgw-go seam, not go-ceph) `radosclient.ExecResult` reports a positive class return as success but does not surface the value | Task 12 | Open; add an accessor if a class client needs the value |
| go-ceph's read-op exec step dropped a failed call's output: `ReadOpExecStep.Bytes` returns `ErrOperationIncomplete` for a step whose prval is negative, although librados hands the output buffer over whatever the method returned ([librados_c.cc:4291-4323](https://github.com/ceph/ceph/blob/v19.2.7/src/librados/librados_c.cc#L4291-L4323), [librados_c.cc:4291-4323](https://github.com/ceph/ceph/blob/v20.2.4/src/librados/librados_c.cc#L4291-L4323)) and the OSD keeps a failed op's output in its reply ([PrimaryLogPG.cc:4210-4234](https://github.com/ceph/ceph/blob/v19.2.7/src/osd/PrimaryLogPG.cc#L4210-L4234), [PrimaryLogPG.cc:4287-4311](https://github.com/ceph/ceph/blob/v20.2.4/src/osd/PrimaryLogPG.cc#L4287-L4311)). cls_rgw's `bucket_list` encodes its reply, the marker to resume from included, before it answers advance-and-retry (-EFBIG) ([cls_rgw.cc:680-691](https://github.com/ceph/ceph/blob/v19.2.7/src/cls/rgw/cls_rgw.cc#L680-L691), [cls_rgw.cc:730-741](https://github.com/ceph/ceph/blob/v20.2.4/src/cls/rgw/cls_rgw.cc#L730-L741)), so that reply was lost | V Task 0 | Fixed on `rgw-go` (jhoblitt/go-ceph#16, fork-only): `ReadOpExecStep.Output`, behind `ceph_preview`, returns the output whatever the method returned. `radosclient.ExecResult.Reply` carries it beside the negative return value, filled by goceph's read-exec finisher and by fakerados (internal/radosclient/results.go, goceph/translate.go, internal/testutil/fakerados/steps.go) |
| go-ceph binds neither `rados_service_register` nor `rados_service_update_status`, upstream at v0.42.1 or on the fork's `rgw-go` at 2bd6901ea775, so rgw-go cannot register in the manager's service map | The service-map research, 2026-10-30 | Fixed on `rgw-go` (jhoblitt/go-ceph#17, fork-only): `Conn.ServiceRegister` and `Conn.ServiceUpdateStatus`, behind `ceph_preview`, encode the map as librados's dict and refuse an empty key or a NUL in a key or value, which `dict_to_map` would take for the dict's end or split into other pairs ([librados_c.cc:799-809](https://github.com/ceph/ceph/blob/v19.2.7/src/librados/librados_c.cc#L799-L809), [librados_c.cc:799-809](https://github.com/ceph/ceph/blob/v20.2.4/src/librados/librados_c.cc#L799-L809)) |
| A Go program built with `-race` that exits with status 0 runs C's `exit` (`racefini`, called by `os_beforeExit` and `main` in Go's runtime/proc.go), which destroys librados's static objects while the threads of a client still open use them. The process then dies with SIGSEGV or an uncaught C++ exception after its work is done: 60 of 80 exits under load in librados 20.2.4, on Squid and Tentacle, and none of 860 without `-race`, by which Go's exit runs none of that | T-12, after the CI run of #916 | No shipped binary is affected, as none is built with `-race`. Worked around for the specs: a suite's end shuts its clients down, and fails naming the spec that left one open (internal/testutil/cephlink/end.go) |
