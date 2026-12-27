# Disposable Rook clusters

One-worker Rook clusters on kind for the integration specs and the phase 0
gate, one per Ceph release, stood up by
[rooket](https://github.com/jhoblitt/rooket) from a released Rook with the
release's Ceph image pinned. Each runs the chart's `ceph-objectstore` object
store on one OSD, with host networking so that librados and S3 clients on the
host reach its mon, OSD and radosgw. Nothing here touches any other cluster.

```sh
make cluster-up RELEASE=squid     # quay.io/ceph/ceph:v19.2.7 under Rook v1.21.1
make populate RELEASE=squid
# the integration specs, in Squid's builder: some fail on another version's librados
make integration RELEASE=squid CGO_RUN=hack/rooket/in-builder.sh
make check-cluster RELEASE=squid  # the specs that share a cluster ("Specs that share a cluster")
make gate RELEASE=squid           # the phase 0 gate, test/gate/
make read-gate RELEASE=squid      # the corpus read through rgw-go and the radosgw, compared
make s3tests RELEASE=squid        # s3-tests against the radosgw, after the gate
make admin-suite RELEASE=squid    # go-ceph's rgw/admin suite against the radosgw
make rgw-go-up RELEASE=squid      # rgw-go on the host at http://127.0.0.1:7481, under the parity settings
make s3tests-parity RELEASE=squid # s3-tests against rgw-go, compared with radosgw's baseline
make admin-parity RELEASE=squid   # go-ceph's rgw/admin suite against rgw-go, compared with radosgw's baseline
make admin-gate RELEASE=squid     # rgw-go's admin API compared with radosgw's, byte for byte
make rgw-go-down RELEASE=squid
make cluster-down RELEASE=squid

make cluster-up RELEASE=tentacle  # quay.io/ceph/ceph:v20.2.4 under Rook v1.21.1
make populate RELEASE=tentacle
make integration RELEASE=tentacle
make gate RELEASE=tentacle
make read-gate RELEASE=tentacle
make s3tests RELEASE=tentacle
make admin-suite RELEASE=tentacle
make rgw-go-up RELEASE=tentacle
make s3tests-parity RELEASE=tentacle
make admin-parity RELEASE=tentacle
make admin-gate RELEASE=tentacle
make rgw-go-down RELEASE=tentacle
make cluster-down RELEASE=tentacle
```

Each release is its own rooket cluster, `rgw-go-<release>`, so both can run at
once and neither collides with another rooket cluster on the host. Reach one
with `ROOKET_NAME=rgw-go-<release> rooket k ...`, never with the ambient
`kubectl`; `ROOKET=<path>` makes the targets run a rooket other than the one
on `PATH`.

To run several clusters of one release at once, give each its own checkout,
since `hack/rooket/out/` holds one cluster of a release, and set
`RGW_GO_CLUSTER=<suffix>`, up to 16 lower-case letters and digits, for every
target: the cluster is then `rgw-go-<release>-<suffix>`. `make cluster-up` and
`make cluster-down` refuse a checkout that holds another cluster's `out/`. An
rgw-go beside another one needs its own `RGW_GO_PORT` and
`RGW_GO_METRICS_PORT` too.

`make integration` runs the write path's oracle, `test/integration/write_test.go`,
which removes the buckets it writes and the garbage they leave, so `make gate`
still passes after it.

It also runs the multipart oracle, `test/integration/multipart_test.go`,
which serves rgw-go's S3 handler from the spec process over a RADOS
connection of its own, beside the cluster's radosgw, and drives alice's
uploads in the bucket `mp-oracle` through both gateways: each reads back what
the other wrote, completes an upload the other started, and lists its parts
and uploads with the same documents; a re-uploaded part's first upload and an
aborted upload's parts reach the GC under the upload id; the
`RGWCompleteMultipart` lock held from the spec refuses either gateway's
completion with radosgw's 500; `radosgw-admin object stat` shows the manifest
rgw-go decodes; and `bucket check` stays clean, but for a live upload's
re-uploaded part head, which it reports for radosgw's upload too. It counts
the RADOS operations a 5 MiB UploadPart costs rgw-go, and removes `mp-oracle`
and its garbage when it ends. To run it alone against a release's cluster:

```sh
RGW_GO_TEST_CEPH_CONF=$PWD/hack/rooket/out/squid/ceph.conf \
  go test -tags=ceph_preview,integration -race -count=1 ./test/integration \
  -ginkgo.focus='multipart oracle'
```

`make cluster-up` rewrites `out/<release>/` without the `manifest.json` the
gate reads, so `make populate` runs before `make gate` after every
`make cluster-up`, in a fresh worktree too. Against a populated cluster it
writes the same data and manifest again.

## Prerequisites

- rooket at the release `.github/actions/rooket-cluster/action.yml` pins, the
  setup CI's cluster workflows share, with its own prerequisites: a container
  engine, `kind`, `kubectl`, `helm`, and the iSCSI tooling. In CI,
  [jhoblitt/rooket-action](https://github.com/jhoblitt/rooket-action) installs
  that rooket, and `kind`, `kubectl` and `helm` at the action's own pins, and
  the iSCSI tooling, and selects the runner's docker. Every `cluster-up` creates
  the OSD's iSCSI target and every `cluster-down` removes it with the disk
  image, so both need root; `rooket sudoers install` removes the prompt.
- The AWS CLI v2, `jq` and `python3`, for `populate.sh`.
- `jq`, for `rgw-go-up.sh` and `rgw-go-down.sh`, and for `make test`, whose
  specs run their reads of `rgw-go.log`.
- `git`, `curl` and `python3` with `venv`, with access to GitHub and PyPI,
  for `hack/s3tests/run.sh`.
- `git`, `curl`, `jq` and Go with cgo and the librados headers below, with
  access to GitHub and the Go module proxy, for `hack/admin/run.sh`.
- librados 19.2.6 or later with its headers: both releases' admin keys are
  AES256KRB5, which older librados cannot parse. CI installs none: it runs
  every command that links librados in the release's builder and rgw-go
  from its derived image ("Running in the builder" below), so a host needs
  only a container engine for them.
- gperftools's full tcmalloc, `libtcmalloc.so.4`, which every build that
  links librados links, as radosgw does; no gperftools headers. A builder
  links its Ceph image's own, gperftools 2.9.1 in both releases' images. A
  copy outside the linker's default directories, such as one taken from the
  release's Ceph image with its libunwind, libstdc++ and libgcc_s, needs its
  directory in `-L` and in the executable's DT_RPATH, which
  `-Wl,--disable-new-dtags` makes the rpath be; beside a private librados
  set:

  ```sh
  CGO_LDFLAGS='-L<librados dir> -L<tcmalloc dir> -Wl,--disable-new-dtags,-rpath,<librados dir>,-rpath,<tcmalloc dir>'
  ```

  The image's files carry no RUNPATH, so only a DT_RPATH finds their own
  dependencies beside them. A plain `-Wl,-rpath` is a DT_RUNPATH where the
  toolchain defaults to new dtags, as Fedora's gcc does; a DT_RUNPATH
  reaches only the executable's own NEEDED, so the process loads the host's
  libunwind, libstdc++ and libgcc_s beside the copy, and goceph's tcmalloc
  spec fails.

## Layout

| Path | Role |
|---|---|
| `squid/`, `tentacle/` | rooket configuration homes, recorded with the cluster: the `host-network` profile and the chart values |
| `up.sh` | `rooket up --wait`, then checks every Ceph pod runs the pinned image, creates the `rgw-go-test` pool the integration specs use, runs `rooket ceph-config`, and checks the host reaches the radosgw |
| `populate.sh` | writes the data set through the radosgw and records it in `manifest.json` |
| `attach.sh`, `pins.sh`, `nodes.sh` | `attach.sh <release>` writes the client config of a running cluster to `out/`, for `make cluster-shared`, and a `manifest.json` without the data set; `pins.sh <release>` prints what the checkout pins for a cluster, and `nodes.sh <release>` the containers there are of it, for `hack/checkcluster` |
| `down.sh` | stops the release's rgw-go, then `rooket down --delete-disks`, and removes `out/<release>/`, even when rooket fails |
| `diag.sh` | collects pod logs, Rook status and Ceph's view for CI, with no admin keyring or S3 secret key, each call bounded by a timeout |
| `core.sh` | reports the cores of crashed Ceph clients in the toolbox as backtraces with no argument, command line or key, read in a container of the toolbox's image that takes gdb and the image's own debuginfo; it needs `TMPDIR`, outside `/tmp`, for the copied cores; `--self-test` crashes a process to prove it (`hack/corereport`) |
| `aligned-pools.sh` | makes the pools with a write alignment that a cluster lacks, for `make check-cluster`; their CRUSH rule takes the cluster's one OSD three times |
| `admin.sh`, `endpoint.sh` | `admin.sh <release> <args...>` runs `radosgw-admin` in the toolbox on the site `manifest.json` records and `endpoint.sh <release>` prints the radosgw's URL, for the integration specs (`internal/testutil/cephtest`) |
| `rgw-go-up.sh`, `rgw-go-down.sh` | set the parity options for both gateways and run rgw-go against the cluster, built on the host or from a derived image; stop it |
| `rgw-go-start.sh` | starts rgw-go-up.sh's rgw-go, a host build under `nohup` or `RGW_GO_IMAGE`'s in a container on the host's network, and prints its pid |
| `in-builder.sh` | runs a command in the release's builder beside its cluster, on the host's network with `builder-rooket.sh`, kubectl and the cluster's kubeconfig mounted; the Makefile's `CGO_RUN` |
| `builder-rooket.sh` | stands in for rooket inside a builder, which has no container engine for rooket to probe: does what `rooket kubectl` does, alone |
| `read-gate.sh` | `make read-gate`: starts rgw-go, runs the gate's read specs against it and the radosgw, and stops it |
| `lib.sh` | the Rook release, cluster naming, toolbox and radosgw lookup helpers, and the parity options, that the scripts share |
| `parity-options-check.sh` | `make parity-options-check`: fails when a release's chart values give the radosgw other options than `parity_options` |

The chart values pin `cephImage.tag`, a plain `vX.Y.Z` that is the one place
a release's Ceph version is set: `up.sh` checks every daemon runs it and
`populate.sh` records it for the gate. They also turn the dashboard off (with
it on, Rook creates a `dashboard-admin` user in the zone) and drop the
chart's block pool and filesystem, which rgw-go does not use. rooket's
one-worker base already fits the chart's `ceph-objectstore` object store to a
single OSD; the values' entry for it, which rooket merges onto the base's by
name, adds to its gateway the parity options as `rgwConfig` (see "Running
rgw-go against the cluster") and, as `rgwCommandFlags`, a frontend with
`tcp_nodelay=1` (see "Running the gateway comparison"). rooket's `rgw` profile is not
used: its CephObjectStoreUser and bucket claim would add a user and a bucket
to the zone the gate counts. `host-network` sits in `config.yaml` rather than
on the command line because Rook cannot move a running cluster onto host
networking, so every later `up` must keep it.

## Specs that share a cluster

A spec labeled `cephtest.CheckCluster` keeps to RADOS namespaces of its own,
in pools the run creates and removes, so any number of runs can share a
cluster. `make check-cluster` runs those specs, four processes at a time:

```sh
make cluster-shared RELEASE=squid   # once in a checkout
make check-cluster RELEASE=squid
make check-cluster RELEASE=squid PKGS="./internal/driver ./internal/cls/..." FOCUS='noncurrent'
```

`make cluster-shared` attaches the checkout to `rgw-go-<release>-shared`, one
cluster of a release for every checkout on the host. It starts the cluster
when there is none, and leaves the client config in
`hack/rooket/out/shared/<release>/`, beside the config of a cluster of the
checkout's own.

It never takes a cluster down under a run. It takes all sixteen process slots
first, and the runs that come meanwhile wait behind it:

- A cluster that fails its health check three times is broken. The runs on it
  are stopped by their own watch, so it waits five minutes for them. Then it
  looks again, and replaces the cluster if it is still broken. If runs are
  still on it, it changes nothing and names them.
- A cluster a day old is replaced when no run is on it, and used otherwise.
- `REPLACE=true` starts a new cluster for everybody, whatever state the old
  one is in. It waits as long as the runs on it take.

An interrupt does not stop a removal, as root's podman service would go on
with it: `make cluster-shared` waits until the cluster is gone, and starts
none. A removal that takes over ten minutes goes on by itself and keeps the
slots, and `make cluster-shared` fails and names the nodes that still stand.

It changes nothing, and says why, when a pin or a chart value differs between
the checkout and the cluster, the Ceph version included, and when the cluster
is there but its client config cannot be read. `make cluster-down` refuses the
shared cluster, since it does not look for runs.

The slots are locks on files in `XDG_RUNTIME_DIR`, or in `/run/user/<uid>`
without it. Where neither is, or the variable is relative, nothing runs until
`XDG_RUNTIME_DIR` is the absolute path of a directory that everything on the
host can use. The scripts that start the cluster and take it down get no
terminal, so rooket cannot ask for root's password there; `rooket sudoers
install` spares it the question.

Use of the cluster outside `make check-cluster` holds no slot. So that no one
takes the cluster down under it, run it under a shared lock on the last one:
`flock -s "$XDG_RUNTIME_DIR/rgw-go-check.rgw-go-<release>-shared.slot15"
<command>`.

`CLUSTER_START_WITH=<command>` runs the start through a command that spaces
the host's cluster starts, which gets the suffix `shared`, the release and the
start's command line.

The shared cluster keeps its OSD's disk in memory, `/dev/shm`, where a write
takes a fraction of the time one takes on disk. The disk never takes more
than `CLUSTER_DISK_GB`, 6 GiB unless set; `CLUSTER_DISK=<directory>` puts it
on disk instead, and `CLUSTER_DISK=memory` works for `make cluster-up` too. A
run watches the cluster while its specs run, and stops with a message when
the disk is 85 % full, where no run starts either, or the cluster no longer
answers, since a write to a full cluster waits and never fails. A spec that
writes without end can fill the disk faster than Ceph reports its use: the OSD
then aborts, and the cluster has to be replaced, as the message says.

`make check-cluster` uses the shared cluster when the checkout is attached to
it, else the checkout's own (`make cluster-up`), or the one `RGW_GO_CLUSTER`
names. Without one it fails, and it reads no other `ceph.conf`. It fails too
when a spec it picked skips itself or is pending, and when a package it picked
runs no suite. A cluster runs sixteen spec processes at once, and runs wait
for them in the order they came. A run that fails says which it was: the
cluster broke, or the specs failed on a sound one.

`make check-cluster` compiles first, and may then wait for other runs. It can
run in two parts: `make check-cluster-build PKGS=<packages>`, which compiles
for both releases, and `make check-cluster-run RELEASE=<release>
PKGS=<packages>`, which compiles nothing. On a host where builds take a lock,
run each of the two under it, so that the lock is free between them. The
second part fails when a source changed since the first, or when a package it
is to run was not in it.

`PART=2/3` runs the second of three parts of the specs. CI runs each part of a
release in a job of its own, on a cluster of its own, and `PARTS` in
`.github/workflows/integration.yml` says how many there are. A spec's full text
decides its part, so a new spec needs no entry anywhere, and an `Ordered`
container goes to one part whole. `hack/specreport` then holds the reports of
all the parts together to the dry run's list: it fails on a part that did not
run and on a spec that ran in no part or in two.

Three more pools belong to the cluster, for the specs of a write's alignment:
`rgw-go-align-3`, `-8` and `-32`, erasure-coded, whose alignment is that many
MiB. The first run on a cluster makes them (`aligned-pools.sh`). A run may
write only namespaces of its own there, and its end empties those.

Some of these specs draw schedules: several requests for one key, whose RADOS
operations reach the cluster in an order that a seed decides
(`internal/testutil/cephsched`), and a look at what each schedule left. The run
above draws 100 to 200 of each family. `make check-schedules` draws more:

```sh
make check-schedules RELEASE=squid                         # 5000 a family
make check-schedules RELEASE=squid SCHEDULES=60000 FOCUS='several replays'
make check-schedules RELEASE=squid SCHEDULES=1 SEED=5250 FOCUS='several replays' PROCS=1
```

The last runs one schedule again, from the seed a failure names, and prints its
steps. What is printed under a family's `SCHEDULES` says how many different
orders its seeds came to. A run fails when it finds a fault, and prints the first
seed of each kind with the steps it took and what Ceph refused of them. It fails
too when a seed that it ran twice did not give the same schedule, and when its
seeds came to too few orders to show anything.

A fault whose schedule took the steps of a defect that an open task of the plan
mends does not fail the run. It prints a line for each, with the task, how many
schedules met it and the first seed:

```
known: V46 LISTED-NO-DATA in 5 schedules, the first seed 1527
```

`documented` in the task's place is an outcome that `docs/differences.md` states.

The families are a null write against a removal of the null version, several
replays of one logged removal, many writes of one key, copies of a key onto
itself, a removal that stopped after its prepare and the passes that settle it,
alone and beside a multipart completion, a head's write that the OSD carries out
twice, deletes of a key's versions that may be refused, beside tag writes, legal
holds, transitions, writers and readers, and replays of a log of several pages.

The defects are listed with their steps in
`internal/driver/schedule_known_integration_test.go`. A task that mends one takes
it out of the list, and the same schedules then fail if they still meet it.

Some of these specs run a fuzz test (`internal/testutil/cephfuzz`), on its
written inputs, once a release. Two targets have the tests try others:

```sh
make fuzz-usage-trim RELEASE=squid                       # for a minute, with 4 workers
make fuzz-auth RELEASE=squid                             # three tests, a minute each
make fuzz-auth RELEASE=squid FUZZ=SigV4 FUZZTIME=30m PROCS=6
```

`FuzzUsageTrimQuery` holds `DELETE /admin/usage` to removing no usage of a user
whom its query does not name. `FuzzAuthenticate`, `FuzzSigV4Agreement` and
`FuzzSigV2Agreement` hold a request that passes the check of its signature to
being served as the one that was signed.

Each worker has a site of its own, so it meets no other worker and no other
run. An input that fails is written to the package's `testdata/fuzz/`; committed
there, every run tries it from then on. A run of an hour or more, of all its
tests together, needs a longer `CHECKCLUSTER_TIMEOUT` too, such as
`CHECKCLUSTER_TIMEOUT=3h`.

What needs more than a namespace stays in `make integration`, on a cluster of
its own: a spec that reads the populated data, runs `radosgw-admin`, or
changes a setting of the cluster.

A package's specs get their cluster from `internal/testutil/`: `cephlink` is
the run's connection and a namespace in its pool, and `cephsite` a
`driver.Store` on a zone of the spec's own. `rgwpause` starts the release's
radosgw on such a zone, so that rgw-go and radosgw work on the same buckets,
and holds it before a request to RADOS that the spec names by its pool or its
object: the spec acts there, lets it go on, or ends it as a crash would. The
spec fails when the request went on or radosgw ended before that. That radosgw
runs in the release's builder (`hack/image/run.sh`), on the host as in CI. A
spec process starts one builder, at its first radosgw, which takes 2 to 4
seconds; a radosgw in it takes 0.2 to 0.6 seconds and some 60 MiB of memory.

At most 16 such radosgw run on a host at once, over every checkout and cluster,
and two of them for one spec process. A start waits for a free slot.
`rgwpause.Admin` runs the release's `radosgw-admin` on the zone.

## Finding the radosgw

The scripts find the radosgw, and the realm, zonegroup and zone it serves, in
Ceph's service map. A radosgw registers there under a new gid each time it
starts or reloads its realm. The manager drops the old gid as soon as that
instance closes its session, but one that ends without closing it stays until
it has sent no beacon for a minute (`mgr_service_beacon_grace`), so after a
restart or a reload the map can list both for about that long. `make
cluster-up` against a running cluster can restart the radosgw through its
helm upgrade, and `populate.sh` reloads it. The scripts therefore wait up to
three minutes for the map to settle, to one radosgw or, after a reload, to
the reloaded one, and then stop with the entries they saw. A reload that has
not finished by then has hung; a restart of the radosgw's pod has ended such
a hang, and `docs/ceph-upstream-bugs.md` records its probable causes. That
stop names the restart command, with `ROOKET_NAME` set; the scripts never
restart the radosgw themselves. A map that has not settled to one radosgw by
then lists none that is running or more than one, since the manager has
long dropped any that stopped.

## Output

`hack/rooket/out/<release>/` is ignored by git and removed by `make cluster-down`:

- `ceph.conf` and `ceph.client.admin.keyring`, from `rooket ceph-config`; the
  conf names the keyring, so `CEPH_CONF=hack/rooket/out/squid/ceph.conf` is
  all a host client needs.
- `image`, the Ceph image every daemon and the toolbox run.
- `manifest.json`, written by `populate.sh`: the pinned Ceph version, the
  rooket cluster, the realm, zonegroup and zone, the pools, the compressing
  storage classes with their codecs (`storage_classes`), the users `alice`
  and `t1$bob` with their S3 keys, the buckets `plain` and `t1/tenanted` with
  the id, marker and index shard count `radosgw-admin bucket stats` reports,
  and the objects in `plain`, a compressed one with its `storage_class` and
  `compression`. `attach.sh` writes one that ends with the zone, for the
  integration specs that need no data set.
- `ceph.client.rgw.rgw-go.keyring`, `rgw-go.log`, `rgw-go.pid`,
  `rgw-go.flags`, `rgw-go.endpoint` and `rgw-go.metrics`, from
  `rgw-go-up.sh`: rgw-go's key, its JSON log, its process, the serve flags it
  was started with, one a line, its S3 URL and its metrics address.
  `rgw-go-down.sh` removes the last four.

## Population

`populate.sh` writes everything through the radosgw: users with
`radosgw-admin` in the Rook toolbox, buckets and objects with the AWS CLI
against the radosgw's node IP. Rook names the realm, zonegroup, zone and pools
after the object store, so nothing is hard-coded: the site is the one the
radosgw reports in Ceph's service map, and the pools and placement come from
the zone and zonegroup. Every `radosgw-admin` call names the realm, zonegroup
and zone; without them it creates, and works in, a `default` zone the radosgw
never serves.

The zonegroup gets a cloud-s3 storage class, so that a placement tier is
encoded. The default placement gets a storage class per codec radosgw
compresses with, `COMP_ZLIB`, `COMP_SNAPPY`, `COMP_ZSTD` and `COMP_LZ4`, each
on the STANDARD class's data pool: radosgw compresses by the storage class an
object is written to, and `radosgw-admin` adds a class to the zone only once
the zonegroup's placement target lists it. The realm's period is committed
once with all of them, as Rook would otherwise commit it at a later
reconcile; these changes and the commit are made with the Rook operator's
`radosgw-admin`, as below. The script then waits for the radosgw to reload
its zonegroup and zone from the period, which took 3 to 28 s in the reloads
seen. One 19.2.6 radosgw was still paused minutes into that reload; the
script stops after three minutes, and deleting the radosgw's pod recovers
it. `docs/ceph-upstream-bugs.md` records the probable causes of the delay and
of the hang.

`multipart.bin` is 20 MiB and goes up with `aws s3 cp`, which switches to
multipart at 8 MiB. `_underscore.bin` exercises radosgw's escaping of a
leading underscore in RADOS object names. `comp-<codec>.bin` is 1 MiB of its
key repeated, written to its codec's storage class; radosgw stores an object
as written when it cannot load the class's compressor, so the script stops
unless `radosgw-admin object stat` shows the object compressed with the
codec. The other objects hold pseudo-random bytes seeded by the key; either
way a rerun writes the same data. The script is safe to rerun against a
populated cluster.

`make populate` then adds the storage classes the s3-tests conf names, as
"Lifecycle runs" describes, before any rgw-go starts: rgw-go reads the zone
only when it starts.

Rook's operator writes the realm, zonegroup, zone and periods with the
`radosgw-admin` of its own image, Ceph 20.2.4 in Rook v1.21.1. `populate.sh`
changes them with that same `radosgw-admin`, run in the operator's pod with
the config and keyring the operator uses, so on the Squid cluster they stay in
Tentacle's encoding, as Rook leaves them. The gate accepts a root pool object
that is not the cluster release's encoding only when it is the operator
release's encoding byte for byte, and when rgw-go's re-encoding of it for the
cluster's release equals what the cluster's own `ceph-dencoder` writes after
decoding it, which is what the cluster's radosgw would write back. When the
two releases differ, the gate fails unless some root pool object is in the
operator release's encoding.

Checks after populating:

```sh
export ROOKET_NAME=rgw-go-squid
rooket k -n rook-ceph exec deploy/rook-ceph-tools -- rados -p ceph-objectstore.rgw.meta -N users.uid ls
rooket k -n rook-ceph exec deploy/rook-ceph-tools -- rados -p ceph-objectstore.rgw.buckets.index ls
```

`users.uid` holds `alice`, `alice.buckets`, `t1$bob` and `t1$bob.buckets`; the
index pool holds eleven `.dir.<bucket id>.<n>` shards per bucket.

## Running rgw-go against the cluster

```sh
make rgw-go-up RELEASE=squid      # build bin/rgw-go and start it
make rgw-go-up RELEASE=squid RGW_GO_FLAGS=--rados-completions=pipe
make s3tests RELEASE=squid GATEWAY=rgw-go RUN=try1
make rgw-go-down RELEASE=squid
```

`rgw-go-up.sh <release> [flags...]` starts rgw-go through `rgw-go-start.sh`,
beside the cluster's radosgw and on the site that radosgw serves, as
`rgw-go serve --metrics-addr=127.0.0.1:9481 [flags...] -- <radosgw's options>`.
By default it builds `bin/rgw-go` with cgo, taking `CGO_CFLAGS` and
`CGO_LDFLAGS` from the environment, and runs it on the host; with
`RGW_GO_IMAGE` naming a derived image (`make image`) it runs that image's
rgw-go instead, as "Running in the builder" below describes.
radosgw's options name rgw-go's entity, keyring and `ceph.conf`, the realm,
zonegroup and zone, and `--rgw-frontends="beast endpoint=127.0.0.1:7481"`,
so that rgw-go listens on the loopback address only. Each release has its
own ports, so both clusters can have an rgw-go at once: 7481 and 9481 for
Squid, 7482 and 9482 for Tentacle. `RGW_GO_PORT` and `RGW_GO_METRICS_PORT`
override them. It restarts an rgw-go it started, and stops before changing
anything when something else answers on the port. Once rgw-go answers the
anonymous `GET /` with 200, as Rook's probe expects of radosgw, the script
writes `out/<release>/rgw-go.endpoint`, which `make s3tests` and `make
admin-suite` read for `GATEWAY=rgw-go`.

The script starts rgw-go with `RGW_GO_SERVICE_MAP=false`, the setting that
keeps rgw-go out of the manager's service map once it registers there as
radosgw does. librados reports there the Ceph build the process links,
and a host rgw-go linking another build than the cluster's would add a second
one to `ceph versions`, which fails the harness's one-build checks
(`up.sh`'s, and the phase 0 gate's). Every rgw-go the harness starts on the host runs
so: each Makefile target that runs one exports `RGW_GO_SERVICE_MAP=false` to
everything it starts, which `in-builder.sh` passes into the release's builder
under `CGO_RUN`, and the Go specs start rgw-go only through
`cephtest.StartRGWGo` (`internal/testutil/cephtest`), which sets it again. A
spec in that package's suite fails any other tracked file outside `docs/` and
Markdown that names the binary, `cmd/rgw-go` or `bin/rgw-go`, or builds it
from a package pattern, until it is allow-listed there with its reason.

rgw-go runs as its own cephx entity, `client.rgw.rgw-go`, with radosgw's caps
under Rook, `mon 'allow rw' osd 'allow rwx'`. The script creates it on its
first run and fetches its key into `ceph.client.rgw.rgw-go.keyring` on each
run. It then sets the parity options in the monitors' config store, for that
entity and for the radosgw's (`client.rgw.ceph.objectstore.a`, checked as
under "go-ceph's rgw/admin suite" below), so that both gateways run alike:
`rgw_dynamic_resharding`, `rgw_enable_gc_threads`, `rgw_enable_lc_threads`
and `rgw_run_sync_thread` false, so that no background worker runs beside
the requests; `rgw_d3n_l1_local_datacache_enabled` false, so that no read
cache sits between the gateway and RADOS; the three usage options the
rgw/admin suite needs; and `rgw_lc_debug_interval` 10, a lifecycle day of
10 s, the day s3-tests' lifecycle tests wait on, which no request reads.
`parity_options` in `lib.sh` lists them. `rgw_enable_lc_threads` is the LC
mode's (see "Lifecycle runs"): the script gives rgw-go's entity
`RGW_GO_LC_THREADS`, false unless `make lc-mode` passes true, and leaves the
radosgw's to the object store's `rgwConfig`.

None of them is a startup-only option to the monitors, so `ceph config set`
reaches the running radosgw at once and `ceph config show` reports the new
value straight away. But radosgw reads the GC, LC, sync and reshard settings
only when it builds its store, at startup and at each realm reload, and
`config show` cannot tell whether it has done so since. The script therefore
compares the time each parity option last changed, from `ceph config log`,
in any section the radosgw reads (`global`, `client`, `client.rgw` and on to
its own, masked or not), with the `start_stamp` of the radosgw's service map
entry, which the manager stamps when that instance registers, after it has
built its store. When an option changed later, this run or an earlier one
that stopped before restarting the radosgw, it restarts the radosgw's
deployment, which interrupts any other client of the radosgw, and waits
until the service map lists a radosgw started after every change. Otherwise
it leaves the radosgw alone.

The check has three limits. A change made by hand while the radosgw starts,
after it has read its options but before the manager stamps it, looks older
than the start and is missed. A manager that loses its service map, or
stamps the radosgw afresh, makes a stale radosgw look new. And it compares
the monitors' clock with the manager's, which agree here because every kind
node shares the host's kernel and its clock.

Each time it reconciles the object store, `make cluster-up` against a
running cluster among the times, Rook writes its own options for the
radosgw's entity, `rgw_run_sync_thread=true` among them, before it creates
or updates the radosgw's deployment. The chart values therefore give the
object store's gateway the parity options as `rgwConfig`, which Rook writes
in place of its own (`generateMonConfigOptions` in rook
pkg/operator/ceph/object/config.go). The radosgw of a fresh cluster starts
under them, a reconcile leaves them as they are, and `make rgw-go-up`
leaves the radosgw's options, and the radosgw, alone unless they were
changed by hand. `make
parity-options-check`, part of `make check`, fails when the two releases'
`rgwConfig` and `parity_options` differ. The entity and the options stay
when rgw-go stops; the gate counts neither.

`rgw-go-down.sh` sends rgw-go `TERM`, under which it drains its requests as
radosgw does, waits up to 30 s for it to exit and kills it after that, and
fails when rgw-go was killed or ended with an error. It keeps `rgw-go.log`,
which `diag.sh` collects with the rest of `out/<release>/`. `make
cluster-down` runs it first, and goes on when no rgw-go is running.

### Running in the builder

CI installs no Ceph package on its runners. Every command that links
librados runs in the release's builder, and rgw-go runs from the release's
derived image, so each cluster's specs and gateway run that release's own
librados and tcmalloc, Squid's 19.2.7 on the Squid cluster:

```sh
export RGW_GO_ENGINE=docker CGO_RUN=hack/rooket/in-builder.sh
RGW_GO_IMAGE=$(RGW_GO_IMAGE_TEST=1 make -s image RELEASE=squid)
export RGW_GO_IMAGE
make integration RELEASE=squid      # the go tests in Squid's builder
make rgw-go-up RELEASE=squid        # rgw-go from the derived image
make admin-parity RELEASE=squid
```

The specs that register in the manager's service map, those of
`internal/cli`, goceph and `test/integration`, fail before they register when
librados is of another version than the cluster, so on a host with Tentacle's
librados `make integration RELEASE=squid` needs `CGO_RUN`.

`CGO_RUN` names what the Makefile runs a librados-linking command through,
given the release first: the go tests of `make integration`, `make gate` and
`make admin-gate`, and `hack/admin/run.sh`, whose go test builds go-ceph's
suite. `hack/rooket/in-builder.sh` runs it in the release's builder
(`hack/image/run.sh`) on the host's network, which reaches the cluster's
daemons at its node's address and its API server on loopback. rooket itself
cannot run in a builder: every rooket command first probes for rootful podman
or a running docker, and a builder has neither. Everything run there uses
only `rooket kubectl`, so `builder-rooket.sh`, which runs kubectl with
`KUBECONFIG` at the kubeconfig of the cluster `ROOKET_NAME` names, as `rooket
kubectl` does, is mounted read-only as `rooket` on the container's `PATH`,
and at `ROOKET`'s path when that names one. The host's kubectl is mounted on
`PATH`, and the cluster's rooket state, which holds its kubeconfig, under the
container's `HOME`, both read-only. The cluster lifecycle, `make lc-mode`,
the s3-tests venv and the pure-Go harness commands stay on the host.

With `RGW_GO_IMAGE` set, `rgw-go-start.sh` starts the image's
`/usr/bin/rgw-go` in a detached container, removed when rgw-go exits, on the
host's network, where it binds `127.0.0.1:<port>` as the host binary would. It
runs as the caller, with the checkout mounted at its own path for its log, its
keyring and the conf, and the caller's `RGW_GO_*` settings and `GODEBUG`.
`rgw-go.pid` holds that rgw-go's host pid, so `rgw-go-down.sh`, `make
lc-mode` and the gateway comparison see it as they see a host binary. Every
parity guarantee above holds unchanged: the scripts set the same options on
the same entities and pass rgw-go the same command line.

### By hand

rgw-go runs on the host against a populated cluster with the command line Rook
gives radosgw. Named `radosgw`, the binary takes its whole command line as
ceph's; rgw-go's own settings come from `RGW_GO_*` variables, and
`RGW_GO_SERVICE_MAP=false` keeps it out of the service map, as above:

```sh
out=hack/rooket/out/squid
go build -tags=ceph_preview -o "${TMPDIR}/radosgw" ./cmd/rgw-go
RGW_GO_SERVICE_MAP=false RGW_GO_METRICS_ADDR=127.0.0.1:9283 RGW_GO_LOG_LEVEL=debug \
"${TMPDIR}/radosgw" --foreground --name=client.admin -c "${out}/ceph.conf" \
	--default-log-to-stderr=true --default-err-to-stderr=true \
	'--rgw-frontends=beast endpoint=127.0.0.1:8080' \
	--rgw-realm="$(jq -r .realm "${out}/manifest.json")" \
	--rgw-zonegroup="$(jq -r .zonegroup "${out}/manifest.json")" \
	--rgw-zone="$(jq -r .zone "${out}/manifest.json")"
```

Rook's probe, an anonymous `curl -i http://127.0.0.1:8080/`, answers 200 with
`Server: Ceph Object Gateway (squid)` and the empty listing:

```xml
<?xml version="1.0" encoding="UTF-8"?><ListAllMyBucketsResult xmlns="http://s3.amazonaws.com/doc/2006-03-01/"><Owner><ID>anonymous</ID></Owner><Buckets></Buckets></ListAllMyBucketsResult>
```

`http://127.0.0.1:9283/metrics` and `/debug/pprof/` serve the metrics and
profiles. `serve_integration_test.go` in `internal/cli` runs this command
through `cephtest.StartRGWGo` under `make integration`, over TLS too, and
stops it with SIGTERM.

## The read gate

```sh
make read-gate RELEASE=squid
```

`read-gate.sh` starts rgw-go with `rgw-go-up.sh`, runs the specs in
`test/gate` labelled `read` against it and the cluster's radosgw, and stops
rgw-go however they end; `make gate` leaves those specs out. Each spec sends
one signed request to both gateways and requires rgw-go's status, headers and
body to be radosgw's, an error document's request and host ids aside, since
they end in each process's librados instance id, and what `docs/differences.md`
gives of a read by `partNumber`, its 206, `Content-Range` and ETag, and of `*` in
`If-Match` and `If-None-Match`: every populated object read
whole and by HEAD, through a raw client and through
aws-sdk-go-v2, ranges across the head, tail-stripe, part and compression
boundaries, the conditional headers, `partNumber`, the `response-*`
overrides, `?tagging` and `?acl`. GetObjectAttributes is compared on
Tentacle; on Squid, whose radosgw answers it as a GetObject, rgw-go's answer
is checked on its own. One spec counts the RADOS read ops of a request from
`rgw_go_rados_ops_total` at the address `rgw-go.metrics` names: one for a GET
of an object its head holds whole. That counter is the whole process's, so
each count is taken between two one-second windows in which it holds still,
and only a count two such measurements agree on is judged. The gate needs a
populated cluster and is no benchmark.

## The seam microbenchmark

`make bench-seam RELEASE=squid` runs `hack/bench/seam`, a Go command, which sweeps the
seam microbenchmark in `test/bench/seam` over the `rgw-go-test` pool, each
cell in each completion mode in a benchmark process of its own, so that a
cell's thread growth is its own, measures its floor with `rados bench`,
run on the host through `ROOKET_ENGINE` (podman by default), and renders
`hack/bench/out/<release>/seam-<UTC time>/REPORT.md` with
`hack/bench/report`. Each cell the throughput and latency criteria compare
runs alone, between a floor run just before its three modes and one just
after them, and its ratios divide by the two runs' mean; any other mirror
cell has one floor run. The floor's `rados` comes from
`quay.io/ceph/ceph:v<version>` for the version of the librados the benchmark
links (`BENCH_FLOOR_IMAGE` overrides the name, not the check), so that both
sides use one client release; the sweep stops when that image cannot be
found or runs another release. Where the cluster's own image is another
release, its `rados bench` also runs once at each judged cell, reported
beside the floor and not judged. It measures the host as much as the seam, so run it
with nothing else busy; `noise.log` in the run directory samples the load and
the busiest processes every 15 seconds. Each 4 MiB write waits for 5 GiB free
in the pool, writes about 3.9 GiB and is removed before the next, and the
sweep leaves the pool as it found it; one that fails partway removes the
floor's objects and those of the benchmark process that was running, then
exits with the failure's status. A watchdog stops a benchmark process or a
floor run that outlives its limit, since go test's `-timeout` does not apply
to benchmarks; `BENCH_TIMEOUT` and `BENCH_FLOOR_TIMEOUT` override the limits.
The Go cells take their client config from
the release's rooket output, as the floor does, and the sweep refuses an
`RGW_GO_TEST_CEPH_CONF` naming another file. A full sweep took about an hour per
release on a 32-thread host. `BENCH_QUICK=1` runs a short sweep; any other
value of it is refused. Every setting is checked before anything touches the
cluster, and `BENCH_PLAN=1` prints the sweep's schedule, each benchmark
process with its watchdog limit, each floor run and each wait for the pool's
space, then exits. The command's package doc lists its settings, and
`go run ./hack/bench/seam --help` every flag and its environment name.

`make bench-seam RELEASE=squid BENCH_LIMITER=1` re-runs only the sweep's
over-budget cell, write4m at 64 in flight past the byte budget, under the
in-flight limiter. The cell runs in sync, callback and pipe mode, each in a
benchmark process of its own, with the limiter's byte bound at 100 MiB,
librados's default `objecter_inflight_op_bytes`, and its operation bound
derived, as rgw-go runs. `BENCH_INFLIGHT_BYTES` sets another bound. The run
writes `overbudget-<mode>.jsonl`, `env.json`, `sweep.log`, `noise.log` and
`bench-<mode>.log` into `hack/bench/out/<release>/seam-<UTC time>-limited/`,
or `seam-<UTC time>-limited-<bytes>/` for another bound. It runs no floor and
renders no `REPORT.md`, since `hack/bench/report` renders only a whole sweep.
`BENCH_PLAN=1` prints its schedule. `BENCH_QUICK=1` runs 128 objects a
process instead of 640, and `BENCH_OVER_OBJECTS`, `BENCH_TIMEOUT` and
`BENCH_MIN_AVAIL_GIB` work as they do for the sweep; the settings only the
sweep reads are refused. Setting `BENCH_INFLIGHT_BYTES` without
`BENCH_LIMITER=1` is refused rather than starting the sweep.

## Running the gateway comparison

`make bench-gateway RELEASE=<release> GATEWAY=radosgw|rgw-go` runs
`hack/bench/gateway`, a Go command: elbencho against the gateway for the S3
profiles, `hack/bench/httpload` for the anonymous `GET /` baseline,
`hack/bench/s3send` for the three requests elbencho cannot send (a PUT into a
storage class, a PUT carrying a CRC32, and the PutBucketVersioning that turns a
bucket's versioning on), a sampler of the gateway's process once a second, and
for rgw-go a CPU profile of each profile's last phase and its GC trace. It has
thirteen profiles: small-put, small-get, noop, large-put, large-get and list,
and, for a compressing storage class, a CRC32 and a versioned bucket,
comp-small-put, comp-small-get, comp-large-put, comp-large-get, crc-put,
ver-put and ver-get. It writes
`hack/bench/out/<release>/gateway-<gateway>-<UTC time>/` and its `REPORT.md`,
which tables every profile the run recorded, those of a run of the last seven
alone included; the command's package doc lists the profiles, the files and the
settings, and `go run ./hack/bench/gateway --help` every flag and its
environment name.
`PROFILES="small-get noop"` runs some profiles only, and `BENCH_SMOKE=1` runs
every profile with 5 s phases at one concurrency, which proves the tooling and
measures nothing; any other value of it is refused. Every setting is checked
before anything touches the cluster, and every command the run starts is
killed past a bound of its own. A run that fails or is interrupted still
removes the bench user, stops the rgw-go it started and compacts the OSD.

`make elbencho` builds the pinned [jhoblitt/elbencho](https://github.com/jhoblitt/elbencho)
fork statically in an Alpine container (`RGW_GO_ENGINE` picks the engine) into
`hack/bench/out/elbencho`, and `bench-gateway` builds it when it is missing.
The build takes about 8 minutes and keeps about 5 GiB of source and external
libraries in `hack/bench/out/elbencho-src`, which `ELBENCHO_SRC` moves to a
filesystem with room. The Alpine image is pinned by digest and its packages
are not upgraded, but Alpine keeps only each package's latest release, so a
later build can link a newer libcurl; `hack/bench/out/elbencho.commit` records
the image and the toolchain and library versions a binary was built with,
and every run copies them into its `env.json`.

elbencho and s3send sign as the user `bench`, created with fixed keys. A radosgw
run refuses to start while an rgw-go runs against the cluster, and both refuse a
gateway whose entity lacks the parity options, so `make rgw-go-up` runs once
first; an rgw-go run starts its own rgw-go and stops it when it ends.

Both fail a request that moves no byte for 30 s (`--s3reqtimeout 30000` for
elbencho, `-request-timeout 30s` for s3send, one constant in the gateway
command). elbencho's request "fails if no data was transferred for this long",
which its HTTP client judges over a window of a few seconds; s3send cancels a
request once none of its body has gone out and none of its answer has come in
for that long, the wait for the answer counting as nothing moving. A request
that is slow but moving is not cut, so a slow gateway is measured. s3send counts
a request that stalls as an error and exits 1, so a gateway that holds some
threads' requests fails the phase rather than leaving a lower rate; a phase in
which it stored nothing fails too, and its result's `in_flight` counts the
requests the end of the phase cut.

The seven profiles after list's:

- **comp-small-put, comp-small-get, comp-large-put and comp-large-get** write
  and read through the storage class `COMP_ZLIB`, one of the classes `make
  populate` adds to the default placement, each with a compressor of its own on
  STANDARD's data pool. A run of any of them first reads `zone get` and refuses
  a zone whose default placement lacks the class or gives it no compressor,
  naming `make populate RELEASE=<release>`: a profile that wrote uncompressed
  under a compressing name would be a silent mismeasurement. elbencho has no
  option for a storage class, so s3send writes the objects, bytes that deflate
  compresses to about half; elbencho reads them, with small-get's and
  large-get's commands, over keys s3send names as elbencho names those of its
  ranks (`r<rank>-f<index>`). A comp read profile is therefore small-get or
  large-get with the same client, over objects the gateway stores compressed.
- **crc-put** is small-put's PUTs with a CRC32, sent by `s3send -checksum
  crc32`: `x-amz-sdk-checksum-algorithm: CRC32` and the value in
  `x-amz-checksum-crc32` over plain HTTP, the form botocore sends by default (an
  aws-chunked trailer in place of the value header over TLS, which the
  comparison's plain-HTTP endpoints do not exercise). It is that form because a
  Tentacle radosgw acts on it: it builds its PutObject checksum filter only from
  an algorithm header
  ([rgw_op.cc:4601-4611](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_op.cc#L4601-L4611),
  [rgw_cksum_pipe.h:65-82](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_cksum_pipe.h#L65-L82)),
  so both gateways compute and check the CRC32. The Go SDK's own default, the
  value header alone, is not measured: rgw-go verifies such a value and a
  Tentacle radosgw does not (`docs/differences.md`, "A checksum value without an
  algorithm header names its algorithm and is verified"), so a profile of it
  would compare work with none. Squid's radosgw has no PutObject checksum filter
  at all (v19.2.7 has no `rgw_cksum_pipe.cc`), so on Squid crc-put compares
  rgw-go's work with none.
- **ver-put and ver-get** run on `bench-ver`, which elbencho creates and s3send
  sets versioned in the profile's preparation: at the pinned commit elbencho's
  create phase sets Suspended, and only its delete phase, in the run that
  deletes the bucket, sets Enabled. ver-put's phases write into the same bucket
  at each concurrency, so every version stays. A phase's keys (`r<thread>-f<index>`)
  include the earlier phases', whose threads are fewer, so the share of its PUTs
  that the previous phase's threads make of its own write new versions of keys
  the previous phase got to write before its time limit (an eighth, a quarter,
  then a half at the default concurrencies), and the rest write a key for the first
  time; a smoke run, with one concurrency, writes no new version. What ver-put
  measures is that mix. Its objects a thread are `BENCH_PUT_OBJECTS` times the
  top concurrency over the sum of the concurrencies, 1 570 at the defaults, so
  that the versions its phases keep, at most 767 730 of 4 KiB, come to
  small-put's dataset, which `make bench-plan-check` holds to half the data pool.
  A multi-object delete would only add delete markers to a versioned bucket, so
  after the profile the run removes `bench-ver` with `radosgw-admin bucket rm
  --purge-objects`, which lists every version and deletes them one after
  another. Nobody has timed that on a cluster. The removal has a bound of its
  own, 90 minutes; it logs its start, its end and its duration to `run.log`; and
  the run reads the bucket back with `bucket stats`, since `bucket rm` exits 0
  when it removes nothing (`docs/ceph-upstream-bugs.md`, "radosgw-admin bucket rm
  exits 0 when it removes nothing"). `rooket kubectl` exits 1 for any command
  that fails, so the run looks a bucket up with a shell in the toolbox that runs
  `bucket stats` and prints its exit status on the last line of its output, and
  `run.log` records that output. Only status 2, which is what `bucket stats`
  says of a bucket that does not exist, counts as removed: status 0, a bucket
  still there, fails the run, and so do any other status, an output that ends
  in no status and a toolbox that could not run the shell. The same lookup tells
  which bench buckets there are to empty after each profile and as the run ends,
  and one that tells nothing fails the run in the same way. A failed removal is
  not tried again when it ends: remove-user.sh takes the bucket with the user. The
  smoke run's duration in `run.log` decides whether the bound or the method
  (`--bypass-gc`, which nobody has run here) changes.

The clusters' one OSD holds 10 GiB, and the parity options leave no garbage
collector running. A run first collects any garbage left queued and reads the
data pool's free space, and refuses to start when a profile's dataset, the
most object data the profile holds at once, is more than half of it; the
other half is room for the bucket index and the OSD's own metadata. The
defaults hold at most 3 GiB at once, small-put's, comp-small-put's and
crc-put's 3 000 objects of 4 KiB per thread at 256 threads and ver-put's
versions, and 2 GiB in the large and comp-large profiles, which write one
64 MiB object per thread at 32 threads and remove it before the next write.
After each profile the run removes every bench object and collects the
garbage, and when it ends it removes the user with its buckets, collects the
garbage and compacts the OSD, so that `make gate` passes after it and the
next run does not start on the tombstones its deletes left in the OSD's
RocksDB. `BENCH_PLAN=1 BENCH_IDLE_AVAIL=<bytes>` prints each profile's
dataset against that much free space without touching a cluster, and `make
bench-plan-check`, part of `make check`, fails when the defaults need more
than 8 220 119 040 B, the least the data pool could take on an idle cluster
in the seam sweeps. `BENCH_IDLE_AVAIL` without `BENCH_PLAN=1` is refused
rather than starting a run.

Both gateways answer with TCP_NODELAY on. Rook starts the radosgw with the
frontend `beast port=80`, and beast turns TCP_NODELAY on only for
`tcp_nodelay=1`; the chart values' `rgwCommandFlags` give the radosgw `beast
port=80 tcp_nodelay=1`, which Rook passes after its own frontend, so the
radosgw keeps it. rgw-go keeps Go's TCP_NODELAY unless its frontend sets
`tcp_nodelay` to anything else (`docs/differences.md`, "TCP options"). A run
refuses a gateway that answers with it off and records the gateway's
frontends and their TCP_NODELAY in `env.json`; `report gateway` names them
in its header and refuses to compare runs that differ in it, or in their
profiles or settings. Under Rook's own frontend the Tentacle radosgw answered
each anonymous `GET /` after a connection's first in about 41 ms, the first
in half a millisecond; with `tcp_nodelay=1`, every one in 0.2 to 0.5 ms.

A cluster brought up before the chart values carried `rgwCommandFlags` takes
them with `make cluster-up`, whose helm upgrade restarts the radosgw, then
`make populate`, since `cluster-up` rewrites `out/<release>/` and so drops
`manifest.json`. The measured runs, Squid first and each release's radosgw
before its rgw-go, on a quiet host:

```sh
export CGO_CFLAGS=... CGO_LDFLAGS=...   # as for make rgw-go-up; leave GOMAXPROCS unset
make elbencho
make cluster-up RELEASE=squid && make populate RELEASE=squid  # a cluster without rgwCommandFlags only
make rgw-go-up RELEASE=squid && make rgw-go-down RELEASE=squid
make bench-gateway RELEASE=squid GATEWAY=radosgw     # about 80 minutes, to confirm
make bench-gateway RELEASE=squid GATEWAY=rgw-go      # about 80 minutes, to confirm
make gate RELEASE=squid
make cluster-up RELEASE=tentacle && make populate RELEASE=tentacle  # likewise
make rgw-go-up RELEASE=tentacle && make rgw-go-down RELEASE=tentacle
make bench-gateway RELEASE=tentacle GATEWAY=radosgw  # about 80 minutes, to confirm
make bench-gateway RELEASE=tentacle GATEWAY=rgw-go   # about 80 minutes, to confirm
make gate RELEASE=tentacle
go run ./hack/bench/report gateway --dir hack/bench/out/squid/gateway-radosgw-<time> \
  --dir hack/bench/out/squid/gateway-rgw-go-<time> --out hack/bench/out/squid/gateway.md
go run ./hack/bench/report gateway --dir hack/bench/out/tentacle/gateway-radosgw-<time> \
  --dir hack/bench/out/tentacle/gateway-rgw-go-<time> --out hack/bench/out/tentacle/gateway.md
```

The durations scale the `BENCH_SMOKE=1` runs on Tentacle to the full phases,
and are estimates: small-put, small-get and noop run six 60 s phases each,
about 6.5 minutes apiece with small-get's read set of 102 400 objects written
first; large-put and large-get about 2 and 3 minutes; list about 4.5 minutes,
most of it writing its 102 400 keys; 2 to 3 minutes to start, render, remove
the user and compact the OSD, a minute more for rgw-go, which `rgw-go-up.sh`
builds and starts; and the removals after each profile, which the smoke ran
at about 1 600 objects a second: about a minute each for small-get's and
list's 102 400, and for small-put's however many its phases wrote, up to
768 000. A phase that finishes its objects first, as small-put's lower
concurrencies do, is shorter.

Those durations, and the 40 minutes of the six profiles, are the ones before the
seven after them. Each of those has the phase structure of the profile it
mirrors, so by the same estimate a run of all thirteen takes about 80 minutes,
and the versioned bucket's two removals come on top of it, whose time nobody
has measured. That is an estimate to confirm at the first smoke run and the
first full run on a cluster, not a measurement; `run.log`'s seconds for the
removals are the numbers to read.

What shapes the numbers before they are read:

- The gateways sit in different places. radosgw runs host-networked in the
  rooket node, a container behind the engine's bridge network, under its
  pod's 2 GiB memory limit and no CPU limit; rgw-go runs on the host and
  listens on loopback, and every RADOS operation it sends crosses the bridge.
  elbencho and httpload run on the host for both.
- Only the radosgw run pays for its samples on the same host: each is a
  `rooket kubectl exec`, where rgw-go's are read from `/proc`. Only rgw-go
  runs with `GODEBUG=gctrace=1`, and under its CPU profiler during each
  profile's last phase.
- A 2 s gap after every phase and every preparation keeps their CPU out of
  the next phase's, but not their threads out of rgw-go's thread high-water:
  Go parks an idle OS thread rather than ending it, so the column is the most
  threads the run has needed by then, not that phase's own.
- The GC figures cover the whole profile, its preparations and removals
  included.
- A multipart PUT's row counts parts: elbencho counts one IO per UploadPart
  and none for the upload's Create and Complete.

## The derived image

`make image RELEASE=<release>` builds the image Rook runs rgw-go in and prints
its reference, `ghcr.io/jhoblitt/rgw-go:local-<tag>` for the release's pinned
`cephImage.tag`. That name is never pushed, so a kind node with the image
loaded never tries to pull it. The image is the release's Ceph image with
`/usr/bin/rgw-go` added, `/usr/bin/radosgw` a symlink to it and Ceph's own
radosgw kept as `/usr/bin/radosgw.ceph`; every other Ceph binary is the
base's, because under Rook this image is every daemon's and the toolbox's.

```sh
img=$(make -s image RELEASE=squid)
RGW_GO_IMAGE_TEST=1 make -s image RELEASE=tentacle   # and check what it built
```

rgw-go is built with cgo in a builder made from the same Ceph image
(`hack/image/Containerfile.builder`), so it links against the librados and
glibc it runs with. `hack/image/builder.sh <release>` prints a release's
builder, building it first when the engine lacks it; `--print` names it
without building, by the hash of its base image's name and its Containerfile.
The first build of a release's builder pulls from quay.io and docker.io and
installs `librados-devel` from download.ceph.com; the builder is then reused
until `Containerfile.builder` or the release's Ceph image changes.
`RGW_GO_ENGINE` picks the container engine, podman when installed, else
docker; rootless Docker is not supported.

`hack/image/run.sh [engine run arguments...] -- <release> <command...>` runs
any command in that builder, with the checkout mounted at its own path, the
command in the caller's directory and as the caller, the host's module cache,
and a Go build cache per builder, since Go's cache does not notice a change in
the C headers cgo compiles against. Arguments before `--` go to the engine's
`run`, as `--network=host` or a mount does. It takes `GOOS`, `GOARCH`,
`GOAMD64`, `CGO_ENABLED` and `GOFLAGS` from its environment, and `GOMAXPROCS`,
`GOLANGCI_LINT_CONCURRENCY` and `CITECHECK_CEPH` when they are set, and names
the release's Ceph version in `RGW_GO_TEST_CEPH_VERSION`, which a goceph spec
requires the librados it runs to be. `hack/image/cgo-build.sh` runs `go` there
for the Ceph tag in `RGW_GO_CEPH_TAG`, which a release's chart values must
pin, as a goreleaser build's `tool` must; releases build through it.

`RGW_GO_STAGE=check` makes both use the release's check image instead
(`hack/image/Containerfile.check`): the builder with golangci-lint at the
Makefile's `GOLANGCI_LINT_VERSION`, checked against its release's checksums,
and a golangci-lint cache per builder. The release builder itself carries no
linter. `hack/image/check.sh [make targets...]` runs `make check`, or the
targets given, in Tentacle's check image, with the ceph clone
`citecheck-files-check` reads, `CITECHECK_CEPH` or citecheck's default,
mounted read-only. A host's `GOFLAGS=-p=4 GOMAXPROCS=4` cap reaches the
container too:

```sh
hack/image/check.sh                                  # make check with CI's librados, tcmalloc, Go and golangci-lint
hack/image/run.sh -- squid go test -run '^$' ./...   # compile and link every test against Squid's librados
```

`RGW_GO_IMAGE_TEST=1` checks that rgw-go carries the checkout's version stamp,
that `/usr/bin/radosgw` resolves to it, that every library it links is in the
image, that `radosgw.ceph`, `ceph`, `radosgw-admin` and `rados` print the base
image's versions, and that the image names its base. `hack/image/out/`,
ignored by git, holds each release's binary and each builder's Go build and
golangci-lint caches.

## s3-tests

```sh
make gate RELEASE=squid                                # first: the gate counts the zone's users
make s3tests RELEASE=squid GATEWAY=radosgw RUN=try1    # GATEWAY=rgw-go runs the same set against rgw-go
make s3tests RELEASE=squid GATEWAY=radosgw SET=gate    # the gate set, gate-only tests included
make s3tests RELEASE=squid GATEWAY=radosgw LC=radosgw  # in an LC mode, under "Lifecycle runs"
```

`hack/s3tests/run.sh` runs s3-tests, the suite ceph/ceph carries in
`src/test/rgw/s3-tests` now that ceph/s3-tests takes no changes, at the commit
`hack/s3tests/PIN` pins (`run.sh --print-commit`) on the `rgw-go-s3tests`
branch of [jhoblitt/ceph](https://github.com/jhoblitt/ceph): ceph/ceph `main`
with the suite fixes rgw-go needs on top. `PIN` is the single place the pin is
set: exactly 40 lowercase hex digits and a newline, which `run.sh` and the
recorder, `hack/parity`, read the same way, by that one rule.
A commit is merged into that branch before the change that pins it, and the
branch only ever gains commits, so no rewrite can take a pinned commit away. It runs
against the release's radosgw, or against the rgw-go whose URL
`out/<release>/rgw-go.endpoint` holds. The set
is `test_s3.py` and `test_headers.py` minus the tests of the s3-tests markers
`hack/s3tests/excluded-markers.txt` lists, of features not implemented yet and
of `docs/exclusions.md`, plus the tests `hack/s3tests/include-phase2.txt`
names, and minus the tests `hack/s3tests/deselect-phase2.txt` and
`deselect-phase3.txt` name. A marker stays listed while it also marks tests
of a feature not served yet, and the include list names the tests it removes
that phase 2 serves; a deselect list names tests that call a later phase's
feature but carry none of those markers. That is the gate set, which a phase
gate runs and `make s3tests-record` records, in two parts ("Recording"). The
pr set, which `SET=pr`, the default, runs, and with it the `s3tests` workflow
on every pull request, is the gate set less the tests
`hack/s3tests/gate-only.txt` names: tests only a gate and a run on demand
afford, such as the time-driven lifecycle tests, which sleep while their
rules come due. `SET=gate` runs the gate set. Both gateways run
the same set, `fails_on_rgw` tests included, since both must fail those
alike. The selection is a Go command, `hack/s3tests`, which `run.sh` builds
into `bin/s3tests` from its own tree each time it runs: `run.sh` collects the
tests with pytest twice, under the expression the command makes of the
markers and without it, which alone holds the include list's tests; the
command picks the set's node ids from the two collections and the lists, and
pytest runs exactly those ids, in collection order (`go doc ./hack/s3tests`).
`run.sh` gives the command every flag, so that neither an `S3TESTS_` variable
the command would read nor a config file one names changes a run. Each run
of `make s3tests` first sets the LC mode `LC` names, `off` by default (see
"Lifecycle runs").

`run.sh` creates the s3-tests users with `radosgw-admin`, with fixed keys so
that every run writes the same conf: `s3tests-main` with its subuser
`s3tests-main:read`, which holds `read` access, `s3tests-alt`,
`s3tests-suspended`, which is suspended, `s3tt$s3tests-tenant`, `s3tests-iam`
with the `user-policy`, `roles` and `oidc-provider` caps, and `s3tests-root1`
and `s3tests-root2`, the roots of the accounts `RGW11111111111111111` and
`RGW22222222222222222`. They stay for later runs, and the gate fails on a
zone that holds users the manifest does not list, so `make gate` runs before
`make s3tests`, never after. Before and after each run `run.sh` removes the
buckets the three s3 users own: s3-tests removes only those of its own run,
and `test_list_buckets_paginated` wants the main user to own none. It then
collects the tails of the objects the run deleted, several hundred megabytes,
with `radosgw-admin gc process --include-all`: radosgw's own collector waits
two hours, and the parity settings turn it off.

For `make gate` to pass again, remove the users with their buckets, then
the accounts, then the tails the removal leaves for the collector, which
the gate's data pool check would count, and last the account roots'
`<uid>.buckets` objects in `users.uid`, which the gate counts too. Either
gateway's quota user sync writes that object for every user when the
gateway starts, and radosgw's user removal leaves it for a user in an
account (`docs/ceph-upstream-bugs.md`, "radosgw's removal of an account
user leaves the bucket list its quota sync wrote"), so it is there only
when a gateway started while the roots existed. `run.sh` creates the users
and accounts again on its next run.

```sh
export ROOKET_NAME=rgw-go-squid
admin() {
	rooket k -n rook-ceph exec deploy/rook-ceph-tools -- radosgw-admin "$@" \
		--rgw-realm=ceph-objectstore --rgw-zonegroup=ceph-objectstore --rgw-zone=ceph-objectstore
}
for uid in s3tests-main s3tests-alt s3tests-suspended 's3tt$s3tests-tenant' s3tests-iam s3tests-root1 s3tests-root2; do
	admin user rm --uid "${uid}" --purge-data
done
admin account rm --account-id RGW11111111111111111
admin account rm --account-id RGW22222222222222222
admin gc process --include-all
uids() {
	rooket k -n rook-ceph exec deploy/rook-ceph-tools -- rados -p ceph-objectstore.rgw.meta -N users.uid "$@"
}
for uid in s3tests-root1 s3tests-root2; do
	if uids stat "${uid}.buckets" >/dev/null 2>&1; then uids rm "${uid}.buckets"; fi
done
```

Each run leaves `hack/s3tests/out/<release>-<gateway>-<run>.xml`, the junit
report `hack/parity` reads, with `.log` (pytest's output), `.conf` (the
s3-tests conf), `.freeze` (the Python version and the packages the venv
held, which `constraints.txt` fixes), `.ids` (the pytest node ids
the run selected, one a line, which `hack/parity diff --selection` reads)
and `.gate-only.ids` (those of the gate set's tests `gate-only.txt` names,
whichever set ran, which `--gate-only` reads) beside it. `out/src` holds the
pinned commit alone, fetched without file contents and checked out sparsely,
so of all of Ceph only the suite in `src/test/rgw/s3-tests` is on disk, with
the files directly in its parent directories and at the top level, which
cone mode always keeps: a few megabytes. pytest runs from the suite's
directory. It and the venv
in `out/venv` are rebuilt when the pin changes, which "Moving the s3-tests
pin" below covers, and the venv when `constraints.txt` does. `run.sh` exits 0
when pytest ran the whole set, whatever the tests' outcomes, and nonzero when
it could not.

s3-tests' `requirements.txt` pins almost nothing, so a client release
changes what the tests send, and so their outcomes, unseen. The venv is
therefore built under `hack/s3tests/constraints.txt`, beside `PIN`. It is
the `.freeze` file of the venv the ledgers were last recorded under,
verbatim: the Python that built it, then each package at its version, as
`pip freeze` lists them. `run.sh` gives it to `pip install -c`, then has
`hack/parity venv` compare the venv's `pip freeze` with it, which stops the
run with the difference when the venv holds a package it does
not name, or another version of one it does, as a requirement it did not
know installs at its latest version. It only warns of another Python, which
is no package, though `pytest_freeze` below holds it.

The botocore it holds, 1.44.3, uses both of its checksum defaults, and one
test of the suite turns off the one for requests in its own client. It sends
a CRC32, in `x-amz-checksum-crc32` beside `x-amz-sdk-checksum-algorithm:
CRC32`, with every PutObject and UploadPart whose test names no other
checksum, and with every request S3 wants a digest of, such as a
DeleteObjects or a PutBucketPolicy. It sends `x-amz-checksum-mode: ENABLED`
with every GetObject, and holds the body it reads to any checksum it is
answered but one with a part count, `<checksum>-<parts>`, so a part's own
checksum is checked too. A presigned request, a HeadObject, a
CreateMultipartUpload, a CompleteMultipartUpload and an UploadPartCopy get
neither. So the whole set runs through a gateway's checksum code, not the
tests of the `checksum` marker alone, and a fault there shows as failures
across the suite.

`pytest_freeze` is the first twelve hex digits of the SHA-256 of the `.freeze`
file. It is in every ledger entry's meta and in the result `make
s3tests-parity` records for rgw-go's run, and `hack/parity diff` refuses a run
whose `pytest_freeze` is not the one the ledger's newest entries carry, before
it compares any outcome (exit 2, naming both digests): a venv that drifts is a
tooling mismatch, not a changed outcome nobody sees. The one exception is
another patch release of the constraints' Python: CI takes `python3` from the
runner image, which moves under its label, and that must not fail every pull
request until a full record. The result `make s3tests-parity` records also
carries two keys no ledger entry does, `pytest_packages`, the same digest of
the freeze's package lines alone, and `pytest_python`, the Python's
major.minor, and `make` gives `diff` the constraints. `diff` then accepts a run
whose `pytest_freeze` is another when its package lines are the constraints'
and its Python's major.minor is the one their first line names, printing a note
on stderr that names both Pythons (the run's by its minor version and "(patch
not recorded)", which is all its record keeps), as long as the constraints are the freeze the ledger's
newest entries were recorded under. A changed package, another minor version, or
a record that carries neither key still fails. `run.sh` asks the same
of a run of rgw-go at its start, through `hack/parity venv --mode compare`,
against the ledger `S3TESTS_BASELINE` names, which `make` sets to `BASELINE`,
the release's committed ledger by default, so that a run in another venv
stops before it spends the cluster's time; `PARITY_ALLOW_META_DRIFT=true`
lets a local try through there as `--allow-meta-drift` does for `diff`, and
`diff` reads the same variable, so exporting it also waives `diff`'s
source-commit and release checks at the end of `make s3tests-parity`. A run
of radosgw is a record, and another Python only warns: the record decides, and
unlike the comparison it holds even a patch release to the ledgers' venv.
`constraints.txt`'s own digest is the ledgers' newest entries' `pytest_freeze`,
which a spec holds it to, so a change to the constraints and the record under
them land together.

To move the venv, replace `constraints.txt` with the `.freeze` file of a run
under the venv you want, from the `s3tests-reports-<release>` artifact of a CI
run (`s3tests/out/<release>-radosgw-base1.freeze`), and record both ledgers
in full under it with a reason ("A full record" below). The Python is the CI
runner's `python3`, set by the runner image and recorded on the first line of
`constraints.txt`. A record made on a host with another Python, even another
patch release, has another `pytest_freeze` and moves the venv, so record in
CI.

`run.sh`'s fourth argument is the set, `pr` or `gate`, which `make s3tests
SET=` passes. A fifth, a file of pytest node ids
(`s3tests/functional/test_s3.py::test_x`) one a line, `#` starting a comment,
runs only those tests, and a test's id without its parametrization runs each
of them; `make s3tests TESTS=FILE` passes it. `run.sh` stops before any test
runs when an id is not in the set: no such test at the pin, the markers or
a deselect list remove it, or, for the pr set, `gate-only.txt` names it.
Such a run's `.ids` holds only those tests, so a `hack/parity diff
--selection` of it by hand lists every other ledger test as dropped from the
pr set, as expected.
`make s3tests-record` runs the pr set and then the gate-only tests, and
`make s3tests-record-tests` the gate set, whatever `SET` says, so that a
TESTS file of a record may name a gate-only test ("Recording" below).

To try a change to s3-tests before it is pinned, `S3TESTS_REPO` and
`S3TESTS_COMMIT` in the environment make `run.sh`, and every target that
calls it, run another clone of Ceph, a local clone's path among them (a
relative path is taken from the directory `run.sh` starts in, which is the
repository root under `make`), at another commit, which must be a full
commit id. `run.sh --print-commit`
prints that commit, and on stderr that it came from the environment, not
`PIN`, so a result recorded from such a run carries it; `make s3tests-parity`
refuses to compare it with the ledger, whose chain ends at the pin, and
`make s3tests-record` refuses to record it. `bin/parity diff
--allow-meta-drift` compares the outcomes anyway. A
local clone serves the fetch without file contents only with
`uploadpack.allowFilter` set: without it git fetches every file of the
commit, which a clone made without file contents cannot serve.

```sh
git -C "$HOME/src/ceph" config uploadpack.allowFilter true
S3TESTS_REPO=$HOME/src/ceph S3TESTS_COMMIT=$(git -C "$HOME/src/ceph" rev-parse HEAD) \
	make s3tests RELEASE=squid GATEWAY=radosgw RUN=try1
```

Each line of `excluded-markers.txt` is a marker, under the comment naming
its feature's phase or its exclusion. Each line of a deselect list is a pytest
node id and, after `#`, the calls that need the feature; it removes every
parametrization of that test. Each line of an include list is a pytest node
id, or a test's id without its parametrization for every parametrization, and
after `#` why phase 2 runs it, under its area's comment; it adds the tests it
names. `run.sh` stops before any test runs when a deselect line names no test
the markers leave, because it was renamed, removed or marked at the pinned
commit, or when a deselect line would also remove a test of the set it does
not name were it given to pytest's `--deselect`, which removes every node id
that starts with its argument. It stops too when an include line names no
collected test, because it was renamed or removed, or names a test the
markers leave, and when an include line and a deselect line name the same
test. Each line of `gate-only.txt` is a pytest node id, or a test's id
without its parametrization for each parametrization the gate set holds, and
after `#` why it waits for the gate, under its area's comment; `run.sh` stops
when one names no test of the gate set, for either set. The command names
every such line before it stops.
`run.sh --print-deselect` prints a digest of the listed ids, each include
line's after a `+`, which each recorded entry carries in its meta; with no
include line it is the deselect lists' digest alone, and the comparison no
longer checks it. The gate-only lines stay out of it, so a run of either set
carries the same digest. The PR that lands a later phase's feature deletes
its lines and its markers' lines, adds include lines for its tests that a
marker still listed removes, and gate-only lines for those the pr set cannot
afford, and records the tests they free in both ledgers, as "Adding tests"
below does.

## Lifecycle runs

```sh
make lc-mode RELEASE=squid LC=radosgw                  # radosgw's lifecycle worker alone
make s3tests RELEASE=squid GATEWAY=radosgw LC=radosgw TESTS=lc.txt
make lc-mode RELEASE=squid LC=off                      # the parity mode again
```

The LC mode is harness configuration: which gateways run their lifecycle
worker. `off`, the parity mode, runs neither, and the pr set is recorded
and compared under it; `radosgw` and `rgw-go` run that gateway's alone,
the gateway under test's, and the gate-only tests, which wait for a worker
to expire or transition what they wrote, are recorded under `radosgw` and
compared at a phase gate under `rgw-go`; `both` runs both, which then share
the zone's lifecycle shards. `make lc-mode` sets the mode `LC` names, `off`
by default. `make s3tests`, `make s3tests-parity` and `make
s3tests-record-tests` set their own `LC` first. `make s3tests-record`
refuses `LC` and sets each set's mode itself ("Recording" below): `off` for
the pr set, the mode a pull request's check compares it in, and `radosgw`
for the gate-only tests, the radosgw counterpart of the `rgw-go` mode the
phase gate compares them in. Each result and ledger entry they record
carries its mode as the meta `lc`. `make admin-suite`, and with it `make
admin-record` and `make admin-parity`, sets the parity mode first. The
gateway comparison checks both entities for every parity option, so it runs
in the parity mode only, and names `make lc-mode LC=off` for a radosgw left
in another.

radosgw reads `rgw_enable_lc_threads` only when it builds its store, at
startup and at each realm reload, and Rook writes the radosgw entity's options
from the object store's `rgwConfig` at every reconcile, so a `ceph config set`
alone would not outlast the next one. `make lc-mode` therefore sets the option
in the running object store's `rgwConfig`, waits until Rook has reconciled it
(`status.observedGeneration`), and then, as `rgw-go-up.sh` does for the parity
options, restarts the radosgw when the one running started before the option
last changed in a section it reads, and waits until the service map lists one
started after the change. rgw-go reads the option once, when it starts, from
its own entity, which `rgw-go-up.sh` sets from `RGW_GO_LC_THREADS`: `make
lc-mode` restarts rgw-go through `make rgw-go-up` with the mode's value when
it runs with another, giving it as `RGW_GO_FLAGS` the serve flags
`rgw-go.flags` records, and starts one, with none, for a mode that runs its
worker when none runs; for a mode that runs none, no rgw-go is started. It
refuses, before it changes either gateway, a recorded flag `RGW_GO_FLAGS`
cannot carry through make and the shell, naming the restart to make by hand,
and an rgw-go with no `rgw-go.flags` record at all, such as one started before
`rgw-go-up.sh` kept one: `make rgw-go-up` once, with the flags that rgw-go
should keep, writes the record. A later `make rgw-go-up` gives rgw-go the
parity value again, and `make cluster-up` against a running cluster restores
the chart's `rgwConfig`, which is why each s3-tests target sets its mode
afresh. `make lc-mode` prints what each gateway runs with: the running
radosgw's option, as `ceph config show` reports it, with its start, and
rgw-go's entity's, with its pid. rgw-go registers no daemon with the manager,
so its entity's value stands for the running rgw-go's, and a change to it made
by hand while rgw-go runs goes unseen.

The lifecycle tests also need storage classes. `make populate` adds two
plain ones, `LUKEWARM` and `FROZEN`, the names Ceph's own lifecycle suite
gives them, through `hack/s3tests classes --release`, to the default
placement of the radosgw's zonegroup and zone, on the STANDARD class's data
pool and uncompressed, with the Rook operator's `radosgw-admin`, as
`populate.sh` adds its compressing classes. It commits the realm's period
only when it added one or the period lacks one, and waits for the radosgw to
reload it. An rgw-go that runs then reads the zone only when it starts, so
the command warns that it knows none of the new classes until `make
rgw-go-up` restarts it. `run.sh` writes the two, as `hack/s3tests classes`
prints them, into `storage_classes` in the conf's `[s3 main]`; s3-tests adds
STANDARD itself, and its transition tests skip below three classes.
s3-tests' own `lc_debug_interval` stays at its default, 10 s, the day
`rgw_lc_debug_interval` gives both gateways. `test_copy_enc` and
`test_copy_part_enc` take a parametrization for each pair of classes when
they are collected, but carry the excluded `encryption` marker, so the set
stays as it was.

## Parity baselines

`test/s3tests/baseline/<release>.json` is radosgw's baseline on that
release's cluster: a ledger, which only ever grows. Its chain names each
s3-tests commit the suite has been pinned at, and each test holds a list of
entries, each an outcome radosgw gave, stamped with the commit, the Ceph
version and the time it was recorded at, the number of runs, whether the
runs disagreed, which makes the test `unstable`, and why the entry was
needed. A test's last entry is its baseline. rgw-go's run is compared with
it, and must match every outcome but an unstable one's, failures included.
`hack/parity`'s package doc holds the ledger's schema and the comparison's
rules.

Nothing in a ledger is edited, removed or reordered. A record appends an
entry only for a test whose outcome, unstable flag or Ceph version changed,
or whose entry an s3-tests change made stale, and an entry that changes the
outcome or the unstable flag, or retires a test the set no longer runs,
needs a reason. That rule is the guard against a radosgw regression
entering the baseline unremarked: a failure recorded as the baseline lets
the same failure on rgw-go pass. A reason that starts `unreviewed:` marks a
draft, which the comparison accepts but nothing lets into the repository.

A reason must say something, a letter or a digit at least, and no ledger text
may hold a control or format character, a zero-width space or a bidi override
among them.

`make check` validates the four ledgers. The `ledgers` workflow runs
`hack/parity check --base --head` on every pull request, a required check that
reports even when no ledger changes; the ledger directories it reads and the
`run.sh` a pin's proof reads come from the default branch's build and the base
branch's history. It fails a pull request that removes a ledger, changes
what one holds other than by appending, replaces one with a link, or adds one
anywhere else; that leaves an appended change or base pin without its reason
or with a draft's; or that appends an additive or reworded s3-tests pin which
`hack/parity pin`'s proof, run again against a fetch of `jhoblitt/ceph`
without file contents, does not admit as it says. Its summary lists each
changed ledger's appended pins, each base pin with its reason and every
outcome it re-stamps, counting those it carries forward unchanged, and every
appended entry that changes an outcome or an unstable flag, with its reason.
Everything `hack/parity` prints escapes control characters and holds no GitHub
Actions workflow command, so text in a ledger reads back in the job's log as it
was written.

These are a regression test's integrity checks against honest mistakes: they
keep the baseline append-only, require a reason for a changed outcome, keep a
pin bump that is not purely additive from carrying old outcomes over, and keep
pins on `rgw-go-s3tests`'s history. Every s3-tests pin the pull request brings
in, in a ledger or in `hack/s3tests/PIN`, must be on that history, as "Moving
the s3-tests pin" describes, and `PIN` must hold it by the rule.

The workflow runs on `pull_request_target`, so GitHub runs it as the default
branch holds it: every pull request is checked by the rules already merged,
and a change to the workflow takes effect once it merges. The job builds the
checker from the default branch, with `setup-go`'s cache off and module and
build caches of its own, then fetches the pull request's head by its commit
id and reads that commit's ledgers from git, against the merge base of the
head and the base branch. `pull_request_target` runs with the repository's
token, so the job reads the pull request and never checks it out or runs
it.

### Recording

```sh
make gate RELEASE=squid            # first: the gate counts the zone's users
make rgw-go-up RELEASE=squid       # sets the parity options on radosgw's entity too, but its LC option
make s3tests-record RELEASE=squid  # REASONS=FILE for changed outcomes; OUT=FILE appends to another ledger
```

`make s3tests-record` makes two records, whatever `SET` says, and sets each
one's LC mode itself. It runs the pr set against radosgw twice in `off`, the
mode a pull request's check compares it in, as `RUN=base1` and `RUN=base2`.
Each run leaves in its `.gate-only.ids` the gate-only tests its selection
left out, and the two must leave the same. When they left any, it runs
those twice, as `RUN=tests1` and `RUN=tests2`, in `radosgw`, the radosgw
counterpart of the `rgw-go` mode the phase gate compares them in: they wait
for a lifecycle worker. Then it records into a copy of `OUT`, by default
`test/s3tests/baseline/<release>.json`, kept beside it. First the pr set, as
a full record that leaves the tests `base2.gate-only.ids` names to the record
after it (`hack/parity record --leave`): it retires every other ledger test
the runs lack, and keeps the gate-only tests' entries as they are. Then the
gate-only tests, appended alone. The full record comes first because it is
the one that may append a pin or move the venv, and a record of chosen
tests runs at the chain's head. The copy replaces `OUT` only once both
records have succeeded, so a run that stops anywhere, on a failed run or a
refused record, leaves `OUT` as it was. Each entry carries the meta
`release`, `ceph_version` from `manifest.json`, `gateway=radosgw`,
`s3tests_commit`, `deselect`, `pytest_freeze` and `lc`, the LC mode of its
runs. `LC` no longer chooses that mode, so the target refuses it; `make
s3tests-record-tests` records chosen tests in the mode `LC` names. It
refuses to start before `make rgw-go-up`, so that radosgw records under the
parity options rgw-go is compared under, its `rgw_enable_lc_threads` the
mode each run's `make lc-mode` sets.

A record that would change an outcome or an unstable flag, or retire a
test, stops and names each one, and `OUT` is left as it was. Each needs a
line in `REASONS`, or, for a gate-only test, in `GATE_ONLY_REASONS`, since a
record refuses a reason for a test it does not append: a file of a test id,
blanks and the reason, one a line:

```text
s3tests.functional.test_s3::test_x radosgw 19.2.7 answers 400 where 19.2.6 answered 200
```

`PIN_REASON` is the full record's alone, and `DRAFT` both records'. After a
run that stopped, run the same `make s3tests-record` again, with the reasons
it named added: `OUT` holds neither record, so both are made afresh.

`pytest_freeze` is the first twelve hex digits of the SHA-256 of the
`.freeze` file beside the last run, whose venv `constraints.txt` fixes.

The `s3tests` workflow's `record-baseline` input runs the same target on the
runner with `DRAFT`, appending to a copy of the committed ledger as a draft:
each change that needs a reason gets `unreviewed: recorded by <run URL>`.
The job summary lists those entries, the workflow compares rgw-go with the
copy, the pr set in the parity mode as on a pull request, and uploads it as
the artifact `s3tests-baseline-<release>`. Such a dispatch's job may run
100 minutes rather than a pull request's 45, for the gate-only tests'
sleeps. A record there and one here differ only in `recorded`, in
`pytest_freeze` when the hosts' Python differs, and in any outcome the two
hosts' radosgw give differently, which the summary shows rather than
letting it in silently. `make check` and the `ledgers` job refuse the draft
until each `unreviewed:` reason is replaced by the change's own, and a
reasons file cannot give one. Every reader holds a ledger to the exact form
`hack/parity` writes, one pin or entry a line, so that its diff reads as the
tools read it; `go run ./hack/parity fmt FILE` rewrites a hand-edited ledger
into that form.

### A full record

A full record, at the pin, is due when the Ceph pin moves: every entry
under the old version is stale, and the comparison names each test so
until the record appends one under the new version. It also enters the tests
a deselect list stops removing and retires those one starts removing. When
the s3-tests pin moves to a commit `make s3tests-pin` cannot prove keeps the
outcomes, write the new commit to `hack/s3tests/PIN` by hand and record in full with
`PIN_REASON`, a line saying why the move cannot be proven: the record appends
a base pin carrying it, after which every earlier entry is stale until the
record replaces it. Such a pin re-stamps every outcome at a source no proof
ties to the one before, so a record that would append one without
`PIN_REASON` stops, and `DRAFT` gives it the draft's reason, which `make
check` refuses like any other.

A change to `hack/s3tests/constraints.txt` alone, with the pin where it is,
is recorded the same way. A record whose `pytest_freeze` is not the one the
ledger's newest entries carry moves the venv: it must be a full record (a
`TESTS` file's cannot, since every test needs an entry under the new venv),
it stops without `PIN_REASON`, and it appends an entry for every test it
ran, those whose outcome holds carrying `PIN_REASON` as theirs. A test whose
outcome changes under the new venv needs its own line in `REASONS`, as
anywhere. The gate-only tests the full record leaves get no entry from it:
the record of them after it runs them under the new venv, and appends one
only where a test's state changes, since a venv alone makes no entry stale,
so a gate-only test's entry may name the venv before. `make check` fails
while the constraints and the ledgers' newest `pytest_freeze` disagree, so
one never lands without the other. A pin move that changes
`requirements.txt` is the same record, with the pin: write the new `PIN`,
edit the constraints so the venv `run.sh` builds holds what the new
requirements install, and record in full with `PIN_REASON`. `make
s3tests-pin` leaves `requirements.txt` alone, which it says.

### Moving the s3-tests pin

```sh
make s3tests-pin CLONE="$HOME/src/ceph" NEW="$(git -C "$HOME/src/ceph" rev-parse rgw-go-s3tests)" TESTS=added.txt
```

Every s3-tests pin, in `hack/s3tests/PIN` or a ledger, must be the tip of
`jhoblitt/ceph`'s `rgw-go-s3tests` or an ancestor of it, so that pins stay on
the branch's history: a commit of a fork, of another branch or of none is
refused as a likely mistake, by `make s3tests-pin` and by the `ledgers`
workflow, each asking a treeless fetch of the branch. The proof below is a
regression test's check against honest mistakes: it keeps a pin bump that is
not purely additive from carrying the old outcomes over, and stays
conservative, so whatever it does not recognize needs a full record.

`make s3tests-pin` runs `hack/parity pin`, which moves the pin in `PIN` and
appends it to both ledgers when `NEW` is on `rgw-go-s3tests` and a clone of
Ceph that holds both the pin and `NEW` proves the move keeps every outcome
they hold:

- additive, when `NEW` descends from the pin and the suite's directory only
  gains tests: no line changed or removed, no file added or removed, and
  nothing changed but test modules (`test_*.py`) and `pytest.ini`. A test
  module may gain only whole new tests between its existing statements: a
  one-line `def test_<name>(<bare names>):`, a name the module did not hold,
  with its body, every line of it indented, under any number of bare
  `@pytest.mark.<name>` decorators, each followed by a comment at most, as
  the suite writes them, and each naming a marker `pytest.ini` registers at
  `NEW`, so that no built-in such as `parametrize` or `skipif` passes. A
  mark's arguments refuse, literal or not: Python evaluates them when pytest
  imports the module, and pytest judges them when it collects it, where a
  `parametrize` whose names and values disagree fails the module and every
  test in it. Any other top-level line, a fixture, an
  import, an assignment, a class, a comment, refuses, as does any line added
  inside an existing test or statement. An added line must be printable ASCII
  ending at a line feed, with no tab, no `;` and no backslash at its end, and
  no string or continuation may carry it across lines: the proof does not
  parse Python, and these keep its reading of each line Python's; a test
  they refuse needs a full record. `pytest.ini` may gain only markers, with
  no control character or line separator, which pytest's ini reader takes
  for a line break. It writes the node ids of the tests it adds to `run.sh`'s
  test files to `TESTS`. The proof cannot judge what it would have to run
  Python to see: what the new tests do when they run.
- reworded, when the commits on the two lines since they met are as many,
  with the same tree at each, as rewording commits, for example to sign them
  before they are pushed, leaves them.

Anything else it refuses, naming each line and file that keeps the move from
being additive: that needs a full record. Merge `NEW` into `rgw-go-s3tests`
before the change that pins it: `hack/parity pin` and the `ledgers` job both
refuse a commit the branch does not hold, and the job proves the pin again
from there.

### Adding tests

A test added to s3-tests needs only its own record, not the whole set
again. Push it to `rgw-go-s3tests`, then:

```sh
make s3tests-pin CLONE="$HOME/src/ceph" NEW=<commit> TESTS=added.txt
make gate RELEASE=squid && make rgw-go-up RELEASE=squid
make s3tests-record-tests RELEASE=squid TESTS=added.txt
```

and the last two lines again with `RELEASE=tentacle`. Delete from
`added.txt` any test the set's markers remove, which `run.sh` refuses.
`make s3tests-record-tests` runs the listed tests against radosgw twice, as
`RUN=tests1` and `RUN=tests2`, and appends them alone; every other test
keeps its entries. It runs them in the parity mode unless `LC` names
another, so record tests `gate-only.txt` names apart from the others, with
`LC=radosgw`, the mode `make s3tests-record` records them in. A new test's
first entry needs no reason. Commit `run.sh` and both ledgers together.

## Comparing rgw-go with the baseline

```sh
make gate RELEASE=squid           # first: the gate counts the zone's users
make rgw-go-up RELEASE=squid
make s3tests-parity RELEASE=squid
make s3tests-parity RELEASE=squid SET=gate        # the gate set, at a phase gate
make s3tests-parity RELEASE=squid BASELINE=path/to/just-recorded.json
make rgw-go-down RELEASE=squid
```

`make s3tests-parity` runs the pr set, or with `SET=gate` the gate set,
against the rgw-go `make rgw-go-up` started, as `make s3tests GATEWAY=rgw-go
RUN=parity`, records the run in `out/<release>/s3tests-rgw-go.json` with the
release, the Ceph version from `manifest.json`, the s3-tests commit, the
deselect digest, the venv's `pytest_freeze`, `pytest_packages` and
`pytest_python`, and the LC mode, and compares it, under
`hack/s3tests/constraints.txt`, with `BASELINE`, by default
`test/s3tests/baseline/<release>.json`. It needs a populated cluster, for
`manifest.json`. A run of the pr set is compared over the tests it selected
alone, `bin/parity diff --selection` reading the run's `.ids` and
`--gate-only` its `.gate-only.ids`: a ledger test outside the selection that
the run lacks is not compared, so it does not fail the run. A gate-only test
passes silently; any other such test, unless retired, is a test the pull
request's selection no longer runs, such as one a new deselect or marker
line, or a deleted include line, removes, and the comparison lists it after
the differences, under `dropped from the pr set: <n> ledger tests ...`, as
an indented `<test>: baseline <outcome>`, and counts it in its summary when
it fails. With `SUMMARY=FILE` it also appends that list, when it is not
empty, to FILE as markdown under the same heading; the `s3tests` workflow
points it at the job summary, so a pull request's reviewer sees the tests it
drops on a green run. A run of the gate set is compared over every test of
the ledger, so it fails on a dropped test as missing, or as stale when its
last entry is, until a record retires it; it skips one whose last entry is
current and unstable, which the next full record of the gate set retires,
stopping for its reason. A selected test the run lacks is still missing, and
one the ledger lacks has no baseline entry. It prints one line per test
whose outcome differs, and `<test>: baseline stale, re-record` for each
whose last entry was recorded under another Ceph version or before the
chain's last base pin, and fails unless there is none. `hack/parity` runs
as a built binary, `bin/parity`, so make's error line carries the
comparison's own status: 1 for a test that differs or is stale, 2 for a run
at another s3-tests commit than the ledger's head, for another release, or
in another venv than the ledger's newest entries were recorded under. A stale
test, a moved pin and a moved venv are recorded as under "Parity baselines".
make itself exits 2 for either status.

The comparison skips the tests `test/s3tests/known-differences-<release>.txt`
lists: one regular expression per line over `hack/parity`'s test ids
(`s3tests.functional.test_s3::<test>`), each under a comment naming the
`docs/differences.md` entry that decides the difference. It fails on a line
that matches no test, and on one whose test no longer differs, so the list
cannot outlive its differences; a pr set's comparison takes a line that
matches only a ledger test outside the run's selection, a gate-only or a
dropped test's, as matching, unless a comparison of the gate set would skip
that test too: its last entry retired, or current and unstable. A line
starting with `~ ` is the other kind of entry, for a test whose outcome on
rgw-go depends on timing, as its exclusion says: its test is skipped
whether it differs or agrees, and only an entry that matches no test fails.
No entry on either list uses that form at present; every entry is plain.
Only a recorded exclusion goes there. A difference that is not one is a bug
in rgw-go, and a test that needs a later phase's feature goes on that
phase's deselect list, which removes it on both gateways. Squid's list is
mostly the Tentacle feature level rgw-go serves on Squid too, which Squid's
radosgw fails.

The `s3tests` workflow (`.github/workflows/s3tests.yml`) runs `make
rgw-go-up` and `make s3tests-parity`, the pr set, against a Squid cluster on
every pull request that changes the S3 path, and against either release on
demand, so CI and a local run judge alike; its `s3-tests` job is the check
to require.
It runs no gate, and needs none: nothing after it counts the users.

### A unit's tests

`test/s3tests/<unit>-groups.txt` names the tests that judge one area of
the S3 path, one extended regular expression per line over `hack/parity`'s
test ids, so that `grep -E -f` keeps a diff's lines for that area alone.
The write path's, `w-groups.txt`, selects PUT, DELETE, COPY, DeleteObjects,
the conditional writes and the object ACL and tagging subresources; the
multipart uploads', `p-groups.txt`, selects CreateMultipartUpload,
UploadPart, UploadPartCopy, CompleteMultipartUpload, AbortMultipartUpload
and ListMultipartUploads, and partNumber reads of the result. After
`make s3tests-parity`:

```sh
go run ./hack/parity diff --baseline test/s3tests/baseline/squid.json \
	--candidate hack/rooket/out/squid/s3tests-rgw-go.json \
	--selection hack/s3tests/out/squid-rgw-go-parity.ids \
	--gate-only hack/s3tests/out/squid-rgw-go-parity.gate-only.ids | grep -E -f test/s3tests/w-groups.txt
```

The diff runs without `--known`, so it prints the recorded differences
too: every line the filter keeps is a known-differences entry, whose
exclusion decides it, an upstream Ceph defect, which goes in
`docs/ceph-upstream-bugs.md`, or a bug in rgw-go, or a test dropped from the
pr set. `--selection` and `--gate-only` keep the gate-only tests a run of the
pr set leaves out from showing as missing; a run of the gate set needs
neither.

## go-ceph's rgw/admin suite

```sh
make admin-suite RELEASE=squid GATEWAY=radosgw RUN=try1       # GATEWAY=rgw-go runs it against rgw-go
```

`hack/admin/run.sh` runs [go-ceph](https://github.com/ceph/go-ceph)'s admin
ops suite, `TestRadosGWTestSuite` in `rgw/admin`, at the tag it pins
(`GO_CEPH_TAG`), against the release's radosgw or against the rgw-go whose URL
`out/<release>/rgw-go.endpoint` holds. It fetches the tag into
`hack/admin/_out/.go-ceph`, which git ignores; `golangci-lint fmt` walks a
directory whose name starts with `_`, unlike go's `./...`, but skips one
that starts with `.`, so `make check` never formats the checkout. Before
each run it resets the checkout to the tag and applies two patches:

- `hack/admin/endpoint.patch`: upstream hard-codes the suite's endpoint, and
  the patch makes `SetupConnection` read `RGW_GO_ADMIN_ENDPOINT`.
- `hack/admin/subtest-t.patch`: upstream's subtests assert on their method's
  test, `suite.T()`, so a subtest passes whatever it checks and a failure
  shows only on its method. The patch makes every subtest assert on its own
  `t`, so `hack/parity` compares each subtest.

Bumping the tag regenerates both patches with `git diff` in a checkout of the
new tag and records both ledgers in full, with `PIN_REASON` naming the bump,
which appends a base pin at the new tag, carrying it, to each.

`go test` skips, on both gateways, the subtests
`hack/admin/deselect-phase2.txt` names: subtests that set up what they read
through the admin API with a phase 2 S3 feature, at present
none. Each line is a test id as `go test -json` reports it;
`run.sh` turns the lines into one `-skip` pattern, stops before the run when a
line names no method or subtest of the checkout, and after it when the run
still reports one. `run.sh --print-deselect` prints a digest of the listed
ids, which each recorded entry carries in its meta. The PR that lands a
feature deletes its lines and records both ledgers, which enters the subtests
it frees.

`go test` runs the suite with `-tags ceph_preview`, which the account tests
need, and with `CEPH_CONF` naming `out/<release>/ceph.conf`, since
`TestGetInfo` connects through librados and compares the cluster's fsid with
the one the gateway reports; `run.sh` refuses to run without that conf.
go-ceph picks its expectations for a release from `CEPH_VERSION`, as its CI
sets it. At this tag the only ones that differ between `squid`, `tentacle`
and `main` are `TestAccount`'s skips of GET and DELETE on `/admin/account`,
which it takes for every release up to `tentacle`:

- Squid runs as `squid` and keeps the skips: v19.2.7's radosgw checks a cap
  named `account` for both calls, which no caps command grants, so they
  answer 403 to the `admin` user.
- Tentacle runs as `main`: v20.2.4's radosgw checks `accounts`, which the
  `admin` user holds, so both calls run and are compared.

The suite's packages are cgo, so `CGO_CFLAGS` and `CGO_LDFLAGS` come from the
caller's environment where the librados headers are not installed.

The suite signs as the user `admin`, with the example keys go-ceph's CI gives
it (access key `AKIAIOSFODNN7EXAMPLE`) and the caps
`buckets=*;users=*;usage=read;metadata=read;info=read;accounts=*`. `run.sh`
creates it, or adds the caps when it exists, and stops when it exists without
the key. Before and after each run it removes what the suite creates and
removes again, which a run that stops partway leaves behind: the users
`leseb`, `test`, `test-user1`, `test-user2` and `test-user-bucket-rename`, the
buckets `test`, `bucket-object-lock`, `initial-name` and `renamed-name`, the
account `RGW12345678901234567`, and every key of `admin` but its own. The
`admin` user signs with AWS's documented example keys and holds the users,
buckets and accounts caps, so a trap removes it with `hack/admin/remove-user.sh`,
which also collects the garbage the removal leaves, whenever `run.sh` exits,
passed, failed or stopped partway. `make gate` passes after a run.

For `GATEWAY=radosgw` the script sets, on the radosgw's own config entity, the
usage-log options go-ceph's CI sets and `TestUsage` needs:

| Option | Set to | Default |
|---|---|---|
| `rgw_enable_usage_log` | `true` | `false`, but Rook already sets `true` |
| `rgw_usage_log_tick_interval` | `1` | `30` |
| `rgw_usage_log_flush_threshold` | `1` | `1024` |

The entity is `client.rgw.` and the radosgw's id in the service map,
`client.rgw.ceph.objectstore.a` on these clusters: Rook names it after the
radosgw's deployment, `rook-ceph-rgw-ceph-objectstore-a`, with the dashes
after `rook-ceph-rgw` mapped to dots. The script stops unless `ceph config
show` reports that entity running with the frontends the radosgw reports, so
the options cannot land in a section no daemon reads. They persist in the
monitors' config store. When the script changes one, it restarts the
radosgw's deployment, which interrupts any other client of the radosgw, and
it then checks that the running radosgw reports all three. For
`GATEWAY=rgw-go`, `make rgw-go-up` sets them, for both gateways.

Each run leaves `hack/admin/_out/<release>-<gateway>-<run>.jsonl`, the
`go test -json` stream `hack/parity` reads, with `.log`, go test's stderr,
beside it. `run.sh` exits 0 when the suite ran to its end, whatever the tests'
outcomes, and nonzero when it did not: the package failed to build, the test
binary panicked, or the gateway could not be reached.

`test/admin/baseline/<release>.json` is radosgw's ledger for the suite, as
"Parity baselines" describes for s3-tests, its chain the go-ceph tags it has
been pinned at:

```sh
make rgw-go-up RELEASE=squid     # sets the parity options on radosgw's entity too, but its LC option
make admin-record RELEASE=squid  # REASONS=FILE for changed outcomes; OUT=FILE appends to another ledger
```

`make admin-record` runs the suite against radosgw twice, as `RUN=base1` and
`RUN=base2`, and appends both runs to `OUT`, by default
`test/admin/baseline/<release>.json`, with the meta `release`, `ceph_version`
from `manifest.json`, `gateway=radosgw`, `go_ceph_tag` and `deselect`. Like
`make s3tests-record` it refuses to start before `make rgw-go-up`, so that
radosgw records under the parity options rgw-go is compared under, the parity
mode's `rgw_enable_lc_threads` set by `make admin-suite`'s `make lc-mode
LC=off`, and it stops on a changed outcome or unstable flag, or a retired
subtest, that `REASONS` gives no reason for. A subtest whose outcome differed
between the runs is `unstable`, and a comparison skips it. The comparison
refuses a run at another go-ceph tag than the ledger's head or for another
release, and names each subtest stale under another Ceph version, so bumping
`GO_CEPH_TAG` or a Ceph pin records both releases' ledgers in the same change.

Each baseline holds the suite's 82 subtests. On both releases radosgw fails
four of them, each because it lists the whole zone and expects only the
suite's own buckets and users, while the populated zone also holds `plain`,
`t1/tenanted`, `alice` and `t1$bob`:

- `TestBucket/list_buckets` expects 1 bucket and `TestBucket/list_bucket_is_now_zero`
  0; the zone lists 3, then 2.
- `TestListBucketsWithStat/list_buckets_with_stat` expects 1 bucket, `test`
  owned by `admin`; the zone lists 3, the first `tenanted` owned by `t1$bob`.
- `TestUser/get_users` expects 2 users; a populated zone lists 4 with the
  suite's `leseb`, and more once other harnesses have added theirs, such as
  the six s3-tests users.

rgw-go must fail them alike. A method whose subtests fail is left to them;
the other methods pass. Squid skips `TestAccount`'s get and delete subtests,
as above, and Tentacle passes them.

### Comparing rgw-go with the baseline

```sh
make rgw-go-up RELEASE=squid
make admin-parity RELEASE=squid
make admin-parity RELEASE=squid ADMIN_BASELINE=path/to/just-recorded.json
make rgw-go-down RELEASE=squid
```

`make admin-parity` runs the suite against the rgw-go `make rgw-go-up`
started, as `make admin-suite GATEWAY=rgw-go RUN=parity`, records the run in
`out/<release>/admin-rgw-go.json` with the release, the Ceph version from
`manifest.json`, the go-ceph tag and the deselect digest, and compares it
with `ADMIN_BASELINE`, by default `test/admin/baseline/<release>.json`. It
prints one line per subtest whose outcome differs and fails unless there is
none; as for `make s3tests-parity`, `bin/parity`'s status is 1 for a
subtest that differs or is stale and 2 for a run at another go-ceph tag than
the ledger's head, or for another release. No subtest differs for a recorded
exclusion at this tag, so there is no known-differences list: a subtest that
needs a later phase's feature goes on that phase's deselect list, and any
other difference is a bug in rgw-go.

## Running the admin gate

```sh
make cluster-up RELEASE=squid && make populate RELEASE=squid && make rgw-go-up RELEASE=squid
make admin-suite RELEASE=squid GATEWAY=rgw-go RUN=n1  # go-ceph's suite against rgw-go
make admin-parity RELEASE=squid                       # the same, compared with radosgw's baseline
make admin-gate RELEASE=squid                         # rgw-go's admin API compared with radosgw's
```

and the same with `RELEASE=tentacle`. go-ceph's admin client reaches rgw-go
through `RGW_GO_ADMIN_ENDPOINT`: `hack/admin/run.sh` sets it to the URL in
`out/<release>/rgw-go.endpoint` for `GATEWAY=rgw-go` (`hack/admin/endpoint.patch`
makes the suite read it), and `make admin-gate` reads that file unless the
variable names another rgw-go.

`make admin-gate` runs the specs of `test/integration` labelled `rgw-go`,
which `make integration` leaves out: the admin gate, `admin_test.go`, the
CORS gate, `phase2_cors_test.go`, the `?layout` and otp gate,
`phase2_layout_otp_test.go`, and the lifecycle gate, `lc_test.go`, which
need the rgw-go `make rgw-go-up` started, and the website gate,
`phase2_website_test.go`, below. The lifecycle gate also needs the LC mode
`off`, so that no worker changes an entry under it, as do the lifecycle
workers' specs, `lc_workers_test.go`, which start workers of their own beside
the two gateways: an rgw-go built from the tree, and the release's radosgw in
the toolbox, each with its deployed gateway's options. `make lc-gate` runs the
specs labelled `lc-gate`, `lc_mixed_test.go`, which take minutes: both
gateways' workers at once for several lifecycle days, crashed and stalled. CI
runs it for a change to lifecycle code. A worker dies with the specs that
started it; `no-lc-worker.sh` fails `make admin-gate`, `make lc-gate` and
`make lc-mode` when one has not. The admin gate's specs
sign as the user `rgwgo-admin`, which holds Rook's admin-ops
caps and `info`, `ratelimit` and the write caps the trim, index check and
metadata requests need, and they:

- compare `GetInfo`'s `cluster_id` on both gateways with `ceph fsid`;
- make the admin calls Rook makes, in Rook's order, through go-ceph's client
  against rgw-go, asserting the fields Rook reads;
- send every read the admin API serves, each gateway's own user and account
  creates and changes, an AccessDenied, a NoSuchKey, a NoSuchBucket and a
  405 of each path to both gateways in JSON and XML, and the info and an
  error in HTML, and require the bodies to be equal byte for byte once the
  values two runs of one gateway differ in are masked, keyed on their names:
  the request and host ids, and for the fixtures each gateway creates their
  ids, markers, versions, tags, times and keys. Each request also checks
  `Content-Length`, `Content-Type` and `Accept-Ranges` on both gateways as
  `docs/differences.md`, "Admin responses carry a Content-Type on every body",
  says. A request whose answer a `docs/differences.md` entry records as
  different names that entry and must differ;
- page a metadata listing through rgw-go to the keys radosgw lists whole;
- read a write rgw-go logged back from its usage log and trim it within 5 s;
- remove buckets with tail stripes through each gateway with
  `purge-objects`, whose tails go to the GC, and with `bypass-gc`, which
  rgw-go removes whole and radosgw leaks one object's tail
  (`docs/ceph-upstream-bugs.md`, "radosgw's admin API bypass-gc removal
  leaks a tail and runs unbounded"); the spec removes the leaked stripe.

Its fixtures are `rgwgo-admin` and users, buckets and accounts named
`admin-gate-*`. The specs remove them, their usage records and the garbage
their removal leaves before and after they run, so `make gate` passes after
them. `rgwgo-admin` holds every admin cap with keys committed in the spec, so
`make admin-gate` also removes it with `hack/admin/remove-user.sh` in a trap
when `go test` ends, however it ends, as `run.sh` does for its `admin`. Neither
user is in an account, so its removal also removes the `<uid>.buckets` object
the gateways' quota sync wrote.

The subuser access level gate lists and creates buckets with the key of a
subuser of each access level, through both gateways: radosgw serves every
request, and rgw-go only what the level holds or the user's policy allows. Its
fixtures are the user `subuserlevel-gate` and its `rgwgo-level-*` buckets; it
removes them, the user's usage records and the garbage before and after it
runs.

The CORS gate writes one CORS configuration through each gateway, has the
other serve it, and compares the `user.rgw.cors` attr each leaves. Its
fixtures are the user `cors-gate` and its `rgwgo-cors-*` buckets; it
removes the user with its buckets, the user's usage records and the garbage
the removal leaves before and after it runs.

The `?layout` and otp gate sends the `?layout` of every populated object, and
of each shape of object rgw-go writes, to both gateways and requires the same
bytes, and makes otp devices with `radosgw-admin mfa create` and through
rgw-go's otp and user sections, requiring each gateway to show, list, check,
keep and remove what the other made. It signs as the admin user
`layout-otp-gate`, which holds `metadata=*`, and its fixtures are that user
with its `rgwgo-layout-*` bucket, and nine `rgwgo-otp-*` users: one for the
spec that shows the devices `radosgw-admin` made, two for each of the put and
remove specs, and one for each entry of the replay and drop tables. It removes
them, the usage records and the garbage before and after it runs, and removes
each otp user's `user:<uid>` object in the zone's otp pool, which a user's
removal leaves. The replay specs wait for a 30 s TOTP step with at least 22 s
left, which takes up to 22 s when the current step has fewer.

A passing `make admin-gate` prints no more than `ok`. With `-v -ginkgo.v`
added to its `go test`, each `?layout` answer is printed as a
`LAYOUT-GOLDEN-JSON` line holding the document and the head's stored
manifest. Those lines are the goldens `internal/driver`'s specs lay objects
out against. To make them again, for a release's new cluster image, save the
lines of that release's job and write the files from them:

```sh
gh run view --job JOB --log | grep -F 'LAYOUT-GOLDEN-JSON ' > internal/driver/testdata/layout/squid.jsonl
go run ./hack/layoutgolden --release squid
```

`hack/layoutgolden` replaces `internal/driver/testdata/layout/<release>/` with
`<shape>.bin` and `<shape>.json` for each line, and its package doc says how
a line becomes the two. Commit the capture with its goldens: a spec in
`hack/layoutgolden` requires the checked-in goldens to be what it makes of
the checked-in captures.

The website gate needs no `make rgw-go-up`: it builds an rgw-go of its own and
runs it on a loopback port as `client.admin`, with `rgw_dns_s3website_name`,
`rgw_enable_static_website` and the background workers off on its command
line. radosgw reads its website name only when it starts, so the gate sets
`rgw_dns_s3website_name` and `rgw_enable_static_website` on the radosgw's own
config section, `client.rgw.` and its deployment's name past `rook-ceph-rgw`,
dashes mapped to dots (`client.rgw.ceph.objectstore.a` on these clusters),
restarts the radosgw, and when it ends removes both and restarts it again:
about 100-145 s per release. Its fixtures are the user `website-gate` and its
buckets, which it removes before and after it runs. A run killed before its
cleanup, by `go test`'s timeout among others, leaves both options on that
section and its rgw-go running; remove them by hand and restart the radosgw:

```sh
k() { ROOKET_NAME=rgw-go-squid rooket k "$@"; }  # or rgw-go-tentacle
k -n rook-ceph exec deploy/rook-ceph-tools -- ceph config rm client.rgw.ceph.objectstore.a rgw_dns_s3website_name
k -n rook-ceph exec deploy/rook-ceph-tools -- ceph config rm client.rgw.ceph.objectstore.a rgw_enable_static_website
k -n rook-ceph rollout restart deploy/rook-ceph-rgw-ceph-objectstore-a
pkill -f 'rgw-go serve -- --name=client.admin'
```
