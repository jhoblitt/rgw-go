# Phase 2 unit T: gate tooling

Threat model: honest mistakes only. This unit is test and benchmark tooling: a selection that
silently drops or adds tests, a ledger recorded under the wrong selection or cluster mode, a
gate that skips a check. None of it is a security boundary (PP-14). Reviews do not treat a pull
request's author as an adversary, and no task hardens a check against one.

Sources: `research-writepath.md` §5.1 and §7.7 (WP-22, WP-23), `research-bucketconfig.md` §5.1
and its open question 7, `research-lock-lifecycle.md` §5 and §7's C12, all in
`research/`. rgw-go paths are at origin/main 0239625; s3-tests facts
are at the pin f6f2529dd9ef. Where this file departs from the reports, the drafting notes
say why.

## Scope

Spec §9: "Every phase gate includes writing with one gateway and reading with the other on a
shared zone, s3-tests parity with radosgw for the phase's ops, and a benchmark run." And: "Phase
1's s3-tests parity is held on every pull request, not only at the gate".

| Item | Tasks |
|---|---|
| The s3-tests selection moved from `hack/s3tests/run.sh` into Go | WP-22 |
| The include list for marker-excluded tests phase 2 serves, `hack/s3tests/include-phase2.txt` (D20; bucketconfig's open question 7) | WP-23 |
| P1's split: the time-driven lifecycle tests at the gate and on demand, the rest on every pull request | T-1 |
| C12's harness parts: `rgw_lc_debug_interval`, the LC worker per gateway under test, two plain storage classes, `storage_classes` in the conf | T-2 |
| The storage-class copy tests the include list can run (the writepath report's optional row) | T-3 |
| The benchmark run's phase 2 paths | T-4 |
| Upstream's new S3 tests in the test branch, with both gateways measured on them | T-15 |
| The phase 2 gate, as the index states it | T-gate |

Not in this unit: each area's recording task, which deletes its own deselect and marker lines,
adds its own include and gate-only lines and records the ledgers (V's, C12's, BC-8, BC-22,
BC-27b, BC-28f, BC-34, WP-14). C12 keeps its marker retirements, its lines, its recordings, the
admin subtest and the Rook patch. This unit gives them the machinery.

## Decisions

The index's rulings this unit carries are D20 and the pending-owner default P1. The unit's own
are TD-1 to TD-12.

| Id | Decision | Reason | Tasks |
|---|---|---|---|
| D20 | An include list, `hack/s3tests/include-phase2.txt`, runs the marker-excluded tests phase 2 serves; this unit owns its machinery, and each line lands with its area's recording task. The eight ownership tests need no line: each carries `object_ownership` and no other excluded marker ([test_s3.py:21555-21653](https://github.com/ceph/ceph/blob/f6f2529dd9efccf7710c8a2b561e5a2ab9d48bd3/src/test/rgw/s3-tests/s3tests/functional/test_s3.py#L21555-L21653)), so BC-28f lifts the marker (B6). | bucketconfig's open question 7; the six encryption-configuration tests ([test_s3.py:15342-15423](https://github.com/ceph/ceph/blob/f6f2529dd9efccf7710c8a2b561e5a2ab9d48bd3/src/test/rgw/s3-tests/s3tests/functional/test_s3.py#L15342-L15423)) share `sse_s3` and `encryption` with SSE write tests that stay out. | WP-23 |
| P1 | (the owner, 2026-10-13) The time-driven lifecycle s3-tests, about 1,100 s of sleeps, run at the gate and on demand only; the lifecycle configuration and header tests run on every pull request. | lock-lifecycle Q6: the per-PR set takes about 130 s (spec §9). | T-1 |
| TD-1 | The selection, the conf's new keys and the cluster modes live in a Go command, `hack/s3tests`, beside the lists it reads. `hack/parity` stays the ledger tool and gains only `diff --selection`. | run.sh's selection is already program logic (PP-15); the reports offered hack/parity or a new command, and these are run concerns, not ledger ones. | WP-22, T-1, T-2 |
| TD-2 | run.sh keeps its usage, `--print-commit`, `--print-deselect`, its outputs, and the lines hack/parity's pin proof reads: `S3TESTS_DIR`, `TEST_FILES`, `S3TESTS_REPO` and the pin line. Its selection lines go. | `hack/parity/internal/parity/repin.go:52-54` and `hack/parity/internal/parity/pin.go:48-54` parse them, and `runsh_test.go` runs `--print-commit`. | WP-22 |
| TD-3 | The excluded markers move to `hack/s3tests/excluded-markers.txt`, one marker a line under a comment naming its feature's phase or exclusion. | Each area then deletes its own line, as with the deselect lists; data, not shell. | WP-22 |
| TD-4 | pytest runs the selected node ids explicitly, in collection order, without `-m` or `--deselect`, from WP-22 on. | Go computes the set; the include list then needs no second pytest run, so one junit report remains; collection order keeps today's run order. | WP-22 |
| TD-5 | The selection hash covers the deselect lines, as today, and the include lines, each marked `+` before sorting. With an empty include list it is today's value, `999e22cc41a0` at 0239625. Markers and gate-only lines stay out, as markers are out today. | A recorded outcome names the selection that produced it; an empty addition keeps every existing entry's value. | WP-22, WP-23 |
| TD-6 | P1's split is a list of node ids, `hack/s3tests/gate-only.txt`, not a marker. | `lifecycle_expiration` also marks the four `test_lifecycle_expiration_header_*` tests, and `lifecycle_transition` marks `test_lifecycle_set_noncurrent_transition`, a configuration test ([test_s3.py:9519-9605](https://github.com/ceph/ceph/blob/f6f2529dd9efccf7710c8a2b561e5a2ab9d48bd3/src/test/rgw/s3-tests/s3tests/functional/test_s3.py#L9519-L9605), [test_s3.py:9962](https://github.com/ceph/ceph/blob/f6f2529dd9efccf7710c8a2b561e5a2ab9d48bd3/src/test/rgw/s3-tests/s3tests/functional/test_s3.py#L9962)); P1 keeps both kinds per PR. | T-1 |
| TD-7 | A recording always runs the gate set. The per-PR comparison runs the PR set and compares only it, through `parity diff --selection`. | A full record retires every ledger test it did not run, and diff reports a baseline test the candidate lacks as missing (`hack/parity/main.go`'s package doc). | T-1 |
| TD-8 | `rgw_lc_debug_interval=10` joins the parity options for both gateways, always. | One configuration for every recorded and compared run. With the LC threads off it changes nothing outside the LC mode; s3-tests treats a day as 10 s (`lc_debug_interval`'s default, [\_\_init\_\_.py:287-290](https://github.com/ceph/ceph/blob/f6f2529dd9efccf7710c8a2b561e5a2ab9d48bd3/src/test/rgw/s3-tests/s3tests/functional/__init__.py#L287-L290)). | T-2 |
| TD-9 | The LC worker runs on the gateway under test only (or on both, for C13). radosgw's option changes through the CephObjectStore's `rgwConfig`, and radosgw restarts on each change. | Rook v1.20.7 rewrites the radosgw entity's options from `rgwConfig` in the mon store at every reconcile ([`config.go:236-250`](https://github.com/rook/rook/blob/v1.20.7/pkg/operator/ceph/object/config.go#L236-L250)), so a plain `ceph config set` would not hold; radosgw reads its LC options only at startup; with both workers on, radosgw's would do rgw-go's expirations. | T-2 |
| TD-10 | Two plain storage classes join the default placement, on STANDARD's data pool, created by the Go command. | The transition tests skip below three classes and judge classes by listing ([test_s3.py:9875-9915](https://github.com/ceph/ceph/blob/f6f2529dd9efccf7710c8a2b561e5a2ab9d48bd3/src/test/rgw/s3-tests/s3tests/functional/test_s3.py#L9875-L9915)), and `configured_storage_classes` adds STANDARD itself ([\_\_init\_\_.py:203-209](https://github.com/ceph/ceph/blob/f6f2529dd9efccf7710c8a2b561e5a2ab9d48bd3/src/test/rgw/s3-tests/s3tests/functional/__init__.py#L203-L209)); populate.sh's compression classes share that pool; populate.sh is 311 lines and is not grown (PP-15). | T-2 |
| TD-11 | The `unencrypted-unencrypted` parametrizations of test_copy_enc and test_copy_part_enc join the include list. | Phase 1's cross-class copy has no other s3-test, and the include list runs them for free (writepath §5.1's optional row). | T-3 |
| TD-12 | The phase 2 gate also re-runs phase 0's and phase 1's gates. | Phase 2 changes what both gateways write and read; an earlier gate that stops passing is a phase 2 regression. | T-gate |

## Seams

**Consumed**

- Each unit's recording task edits only its own lines of the lists below: V's recording, C12, BC-8,
  BC-22, BC-27b, BC-28f, BC-34, WP-14.
- C12 fills `gate-only.txt` with the time-driven lifecycle tests and records them in the
  `radosgw` LC mode.
- hack/parity's ledger semantics (record, diff, check), and hack/bench's gateway command (T-4).

**Produced**

| Seam | Task | Consumers |
|---|---|---|
| `hack/s3tests/excluded-markers.txt`, the deselect lists in the command's list of files | WP-22 | every recording task |
| `hack/s3tests/include-phase2.txt` | WP-23 | BC-27b, T-3 |
| `hack/s3tests/gate-only.txt`; `make s3tests* SET=pr\|gate`; `parity diff --selection FILE` | T-1 | C12, WP-14, T-gate, `.github/workflows/s3tests.yml` through the Makefile |
| `make lc-mode LC=off\|radosgw\|rgw-go\|both`, and `LC=` on the s3-tests targets; the two plain classes; `storage_classes` in the conf | T-2 | C12, T-gate |
| `hack/internal/harness` (hack/bench's toolbox and kubectl helpers, moved) | T-2 (a) | T-2 (b), hack/bench |
| the phase 2 benchmark profiles | T-4 | T-gate |

The selection library's shape, a sketch (names are the implementer's; the behaviour binds):

```go
type ListLine struct{ ID, File string; Line int }
func ReadList(path string) ([]ListLine, error)
func MarkerExpr(markers []ListLine) string
func Select(in Input) ([]string, error) // ids in collection order; every refusal joined
func Hash(deselect, include []ListLine) string
```

`Input` holds the collected ids with and without the marker expression, the deselect, include
and gate-only lines, an optional TESTS subset, and the set, `pr` or `gate`.

## Hot files

| File | Tasks | Other units | Rule |
|---|---|---|---|
| `hack/s3tests/run.sh` | WP-22, WP-23, T-1, T-2 (b) | none | each leaves it glue |
| the `Makefile`'s s3-tests targets | WP-22, T-1, T-2 (b) | none | each its own targets |
| `hack/s3tests/{excluded-markers,deselect-phase2,deselect-phase3,include-phase2,gate-only}.txt` | WP-22, WP-23, T-1 create or move them; T-3 adds lines | every recording task | each task edits only its own lines |
| `test/s3tests/baseline/*.json`, `test/s3tests/known-differences-*.txt` | T-3 | every recording task | append-only, through the controller |
| `hack/parity/internal/parity/` (diff), `hack/parity/main.go` (its doc) | T-1 | none | single owner |
| `hack/rooket/lib.sh`, `hack/rooket/{squid,tentacle}/values/rook-ceph-cluster.yaml` | T-2 (b) | none | single owner |
| `hack/rooket/README.md` | WP-22, WP-23, T-1, T-2 (b) | none | each describes what it changes |
| `hack/bench/internal/harness` | T-2 (a) moves it | T-4 | T-4 uses it where T-2 (a) puts it |
| `hack/admin/deselect-phase2.txt`, `hack/admin/run.sh` | T-gate (a) | V's and C12's recordings delete the lines | T-gate (a) removes the file once it is empty |

## Tasks

### Task WP-22: the s3-tests selection in Go

- **Layer:** test tooling. **Cluster:** no.
- **Files:** create `hack/s3tests/main.go` and its library package under `hack/s3tests/internal/`,
  with their suite; create `hack/s3tests/excluded-markers.txt`; modify `hack/s3tests/run.sh`, the
  `Makefile` (the command is built before run.sh calls it), the header comments of
  `deselect-phase2.txt` and `deselect-phase3.txt`, and the harness section of
  `hack/rooket/README.md`.
- **Consumes:** run.sh's selection at 0239625. **Produces:** the command, its library (Seams),
  and `excluded-markers.txt`.
- **Behaviour:**
  1. **Moved without change:** everything run.sh decides at `hack/s3tests/run.sh:65-97` and
     `hack/s3tests/run.sh:306-344`:
     - the marker expression, `not <m1> and not <m2> ...` in the list's order;
     - the deselect lists' parsing: `#` starts a comment, trailing blanks and blank lines drop;
     - the prefix refusal: a line that would also deselect a collected test it does not name,
       since pytest's `--deselect` matches node-id prefixes;
     - the stale refusal: a line naming no test the markers leave;
     - the TESTS-file subset: each line must be in the set, and a file naming none is refused;
     - the hash `--print-deselect` prints: the sorted lines' sha256, its first 12 hex digits.
     Each refusal keeps run.sh's message. The command lists every refusal of a run, then exits 1.
  2. **The collected ids** are the `pytest --collect-only -q` lines run.sh hands over, those
     matching `^s3tests/.+\.py::`.
  3. **pytest runs the selected ids** explicitly, in collection order (TD-4).
  4. **run.sh** keeps TD-2's interface and lines and only sequences: build the expression,
     collect, call the command, run pytest on its ids.
  5. **`excluded-markers.txt`** holds run.sh's markers in run.sh's order, each under its comment
     (TD-3).
- **Specs:**
  - each refusal as a table row, with its message;
  - the marker expression for today's list equals run.sh's;
  - the hash of the lists at 0239625 is `999e22cc41a0`, the value every ledger entry records;
  - the pin's collection, captured once into testdata (it needs the venv and a conf, no
    gateway), selects the 416 ids run.sh selects today;
  - hack/parity's `runsh_test.go` passes against the new run.sh;
  - the pull request's own s3tests check, which its paths trigger, passes on Squid with no
    difference.
- **Exclusions and registry:** none.
- **PR:** one. **Brief:** about 150 lines.

### Task WP-23: the include list

- **Layer:** test tooling. **Cluster:** no.
- **Files:** the command's selection; create `hack/s3tests/include-phase2.txt` with its header
  alone; `hack/s3tests/run.sh` (a second collection); the s3-tests section of
  `hack/rooket/README.md` (the set, the two collections, the include list's lines and the digest).
- **Consumes:** WP-22. **Produces:** the include list's machinery (D20).
- **Behaviour:**
  1. **Two collections:** with the marker expression and without it. Both need the conf, since
     test_s3.py parses it at import to parametrize its encryption tests.
  2. **The set** is (marker-selected ∪ include) − deselect, in collection order.
  3. **An include line** names a collected test by its id, or a base id for all its
     parametrizations, and it must be a test the markers exclude. Any other line is stale and
     refused: removed, renamed, or already selected by the markers.
  4. **An include line and a deselect line** naming the same test are refused.
  5. **The hash** covers the include lines (TD-5).
  6. **The file's header** gives the format the deselect lists use (a node id, then `#` and
     why), and the rule that each line sits under its area's comment and lands with that area's
     recording task. BC-27b's six encryption-configuration tests are the first lines.
  7. **No setting from the environment.** The command also reads each flag from an `S3TESTS_`
     variable and from a config file, and run.sh shuts both out by giving every flag on every
     call ("Every call gives every flag, so that no such setting changes what a run runs", its
     comment on `s3tests_flags`). `hack/s3tests/internal/selection/runsh_test.go`'s `ambient()`
     pins that. A flag WP-23 adds, an include list's among them, joins `s3tests_flags`, or
     `run_flags` beside `--tests` for a value that changes per run, and `ambient()`; otherwise
     its `S3TESTS_` variable reaches the selection.
- **Specs:** the union; each stale kind; the overlap; a base id against a parametrization id;
  the hash with an empty list equal to WP-22's; the pull request's s3tests check unchanged with
  the empty list.
- **Exclusions and registry:** none.
- **PR:** one. **Brief:** about 100 lines.

### Task T-1: the per-PR and gate sets

- **Layer:** test tooling. **Cluster:** no.
- **Files:** the command's sets; create `hack/s3tests/gate-only.txt` with its header alone;
  modify `hack/parity/internal/parity/` (`diff --selection`), `hack/parity/main.go`'s package
  doc, the `Makefile`'s s3-tests targets, and the s3-tests and comparison sections of
  `hack/rooket/README.md` for what it adds (the PR and gate sets, `gate-only.txt`, the `.ids`
  files and `parity diff --selection`).
- **Consumes:** WP-23. **Produces:** `SET=pr|gate`, `gate-only.txt`, `parity diff --selection`
  (Seams).
- **Behaviour:**
  1. **The sets.** The gate set is WP-23's. The PR set is the gate set less the gate-only lines.
     A gate-only line names a test of the gate set, by id or base id, or it is stale and
     refused.
  2. **Recordings** (`make s3tests-record`, `s3tests-record-tests`) always run the gate set
     (TD-7). A TESTS file there may name gate-only tests.
  3. **`make s3tests-parity`** runs the PR set unless `SET=gate`. Each run writes its selected
     ids beside its report, `hack/s3tests/out/<release>-<gateway>-<run>.ids`.
     `.github/workflows/s3tests.yml` keeps calling the target, so the per-PR check runs the PR
     set.
  4. **`parity diff --selection FILE`** reads FILE's node ids and maps each to the ledger's id as
     junit names it, `classname::name` (`hack/parity/internal/parity/runfile.go:80`). A ledger
     test outside the selection is not compared and prints nothing. Every other rule holds: a
     selected test the candidate lacks is "missing", one the ledger lacks "no baseline entry".
  5. **Known differences under `--selection`.** An entry that matches no compared test but
     matches a ledger test outside the selection is not stale. One that matches nothing in
     either still fails the run.
  6. **No setting from the environment,** as WP-23's item 7 states it: a flag T-1 adds to the
     command, the set's and the gate-only list's among them, joins run.sh's `s3tests_flags`, or
     `run_flags` beside `--tests` for a value that changes per run, and `runsh_test.go`'s
     `ambient()`; otherwise its `S3TESTS_` variable reaches the selection.
- **Specs:** both sets; a stale gate-only line; diff with `--selection`: an unselected baseline
  test not compared, a selected test still compared both ways, a selected missing test still
  failing; the known-differences rule; a full record of the gate set retiring no gate-only
  test; the hash unchanged by gate-only lines.
- **Exclusions and registry:** none.
- **PR:** one. **Brief:** about 140 lines.

### Task T-2: the lifecycle runs' cluster configuration

- **Layer:** cluster tooling. **Cluster:** yes.
- **Files:**
  - (a) move `hack/bench/internal/harness` to `hack/internal/harness`, updating its importers,
    with no behaviour change;
  - (b) `hack/rooket/lib.sh` (`parity_options`), both releases' `values/rook-ceph-cluster.yaml`
    (`rgwConfig`), the command's `lc-mode` and `classes` subcommands, the `Makefile` (`LC=`,
    `make lc-mode`), `hack/s3tests/run.sh` (the conf's one new line), `hack/rooket/README.md`.
- **Consumes:** WP-22; T-1's sets. **Produces:** the modes, the classes and the conf key
  (Seams).
- **Behaviour:**
  1. **The debug interval (TD-8).** `rgw_lc_debug_interval=10` joins `parity_options`
     (`hack/rooket/lib.sh:17-18`) and both chart values' `rgwConfig`, which `make
     parity-options-check` holds equal. s3-tests' `lc_debug_interval` stays at its default.
  2. **The LC modes (TD-9):** `off` (the parity mode), `radosgw`, `rgw-go`, and `both` for C13.
     - radosgw's `rgw_enable_lc_threads` changes through the CephObjectStore's
       `spec.gateway.rgwConfig`. The switch then waits until the service map shows a radosgw
       started after the change, as `hack/rooket/rgw-go-up.sh:119-153` waits for the parity
       options.
     - rgw-go's own entity takes its option, and rgw-go restarts through `make rgw-go-up`.
     - `make lc-mode LC=off` restores the parity mode. Each s3-tests target sets the mode it
       names first, and each record and parity run carries it as `--meta lc=<mode>`.
  3. **The classes (TD-10).** Two plain classes join the zonegroup's and the zone's default
     placement on STANDARD's data pool, with no compression, idempotently, with a period commit
     only when something changed, as populate.sh does for its classes.
  4. **The conf.** `storage_classes` in `[s3 main]` names the two classes; s3-tests adds STANDARD
     itself. run.sh gains only the call that prints the names and the conf line that writes
     them.
  5. **Proof, on both releases:**
     - each mode leaves the LC threads on exactly where it says, read from the running daemons;
     - the phase 1 set recorded against radosgw in the `radosgw` mode equals the committed
       ledger, which TD-7's recordings in that mode rely on;
     - a transition test run through a TESTS file is collected with three classes and no longer
       skips.
- **Specs:** the mode decisions on the harness package's fake execer; the proof runs above,
  written into the task's notes with their run ids.
- **Exclusions and registry:** none; the README records the modes as harness configuration.
- **PR split:** (a) the harness move; (b) the options, modes, classes and conf. **Brief:** about 200
  lines.

### Task T-3: storage-class copies on the include list

- **Layer:** recording. **Cluster:** yes.
- **Files:** `hack/s3tests/include-phase2.txt` (this unit's lines); both s3-tests ledgers;
  known-differences files where a recorded difference has an exclusion.
- **Consumes:** WP-23, T-2's classes. **Produces:** 45 recorded tests (TD-11).
- **Behaviour:**
  1. Add the `unencrypted-unencrypted-<source class>-<destination class>-<size>`
     parametrizations of test_copy_enc and test_copy_part_enc
     ([test_s3.py:21943-22027](https://github.com/ceph/ceph/blob/f6f2529dd9efccf7710c8a2b561e5a2ab9d48bd3/src/test/rgw/s3-tests/s3tests/functional/test_s3.py#L21943-L22027)) over T-2's three classes: 36 ids and 9.
  2. Record both ledgers with `make s3tests-record-tests`, then run rgw-go's parity on both
     releases.
  3. A difference with an exclusion gets its known-differences line. One without is a finding
     against phase 1's copy, fixed in this PR or turned into a numbered task before it merges
     (PP-12).
- **Specs:** the ledger checks; `make s3tests-parity` clean on both releases.
- **Exclusions and registry:** none expected.
- **PR:** one, landed by the controller with the other recordings. **Brief:** about 60 lines.

### Task T-4: benchmark profiles for the phase 2 paths

- **Layer:** benchmark tooling. **Cluster:** yes, for its smoke runs.
- **Files:** `hack/bench/gateway` (profiles and their plan goldens); a small Go driver in
  `hack/bench` for any path elbencho cannot drive.
- **Consumes:** phase 1's gateway comparison; `hack/internal/harness`. **Produces:** profiles
  T-gate runs.
- **Behaviour:**
  1. **The paths,** against both gateways under the parity options: PUT and GET of small and
     large objects through a compressing class; PUT carrying a CRC32 checksum in the form the
     AWS SDKs send by default; PUT and GET on a versioned bucket.
  2. **What drives them.** The brief establishes, from the pinned elbencho fork commit
     (`0637a922cbb7`), which of these elbencho can send. A path it cannot drive gets a Go driver
     shaped like `hack/bench/httpload/main.go`. No option is assumed from memory.
  3. **Setup** (the versioned bucket, the class) runs as unmeasured prep phases, as phase 1's
     profiles prepare theirs.
- **Specs:** the profile plans as goldens, as phase 1's plan testdata are; a smoke run per
  gateway on Squid.
- **Exclusions and registry:** none.
- **PR:** one. **Brief:** about 150 lines.

### Task T-gate: the phase 2 gate

- **Layer:** gate. **Cluster:** yes.
- **Files:**
  - (a) delete `hack/s3tests/deselect-phase2.txt` and `hack/admin/deselect-phase2.txt`, with
    their entries in the command's list of files, the selection package's `DeselectLists`, and
    in `hack/admin/run.sh`'s `DESELECT_LISTS`, once both are empty ("A phase deletes its lines
    as it lands its features, and its file and entry here with the last of them", the doc of
    `DeselectLists`); and, as a harness edit, delete `excluded-markers.txt`'s static website
    lines, `s3website`, `s3website_routing_rules` and `s3website_redirect_location`, with their
    comment. At the pin, ab228b1 as at f6f2529dd9ef, the suite's `pytest.ini` declares those
    markers and no s3-tests test carries them, so no recording task frees a test by deleting
    them, and deleting them needs no ledger record. (a) checks that again at the pin current
    when it runs: a bump that added a test carrying one of them would make the deletion free
    that test, and so need its ledger record;
  - (b) the gate record, `gate.md` in the phase 2 plan's directory;
  - (c) the benchmark run's directories under `docs/benchmarks/` and their index lines.
- **Consumes:** every unit's merged tasks. **Produces:** phase 2's close.
- **Behaviour,** each check on Squid and then Tentacle, as phase 1's gates run:
  1. **Preconditions.**
     - Every task of every unit has merged, and every recording task's ledger appends have
       landed.
     - Neither phase 2 deselect list holds a line.
     - No line of `excluded-markers.txt` sits under a `phase 2:` comment. The check reads the
       file's own labels, so no list kept here can drift from it. Static website is phase 2 by
       spec §9, so its markers, `s3website`, `s3website_routing_rules` and
       `s3website_redirect_location`, are among them; (a) deletes those. Each remaining line
       sits under its exclusion's comment or a later phase's.
     - Every material change to `docs/exclusions.md` or `docs/differences.md` in phase 2 was
       announced to the rgw-rs session.
  2. **s3-tests parity:** `make s3tests-parity SET=gate LC=rgw-go` on each release: phase 1's
     set, the tests phase 2 freed, the include list and P1's time-driven tests. It is compared
     with the committed ledgers and each release's known-differences file, with no unexpected
     difference.
  3. **The go-ceph rgw/admin suite:** `make admin-parity` on each release, with no phase 2
     deselect left.
  4. **The Rook suite:** `rook.yml`, on demand, green on each release at the gate's commit, with
     `bucket/lifecycle` back in it (C12 drops it from the patch).
  5. **The cross-gateway cases:** `make integration` with the `phase2` label on each release (V15b,
     C13 in the `both` mode, BC-8, BC-16, BC-22, BC-27b, BC-34, WP-15, WP-24); `make check-cluster`
     on each release, which has BC-28f's; and phase 0's and phase 1's gates, `make gate`,
     `make read-gate` and `make admin-gate` (TD-12).
  6. **Zero open findings:** the controller's ledger lists none, and every finding a review raised
     is fixed in its PR or is a merged numbered task (PP-12).
  7. **The benchmark run:** T-4's profiles and phase 1's, against both gateways on each release,
     on a quiet host. Each run directory goes under `docs/benchmarks/` with its commands, the
     cluster description and the gateway's build stamp, phase 1's documentation rule.
  8. **The registry:** every phase 2 entry in `docs/ceph-upstream-bugs.md` carries its
     reproduction status, and each one left unreproduced says why.
  9. **The record:** `gate.md` lists each check with its command, release, commit and result (a
     workflow run or a log path).
- **Specs:** the checks above.
- **Exclusions and registry:** none of its own.
- **PR split:** (a) the empty lists' removal and the static website markers' deletion; (b) the gate
  record; (c) the benchmark results. **Brief:** about 120 lines.

### Task T-5: s3-tests, `_has_target_object_key_format` reports what it probes

Found by F5's task review (Minor 2), and numbered here before F5 merged (PP-12).

- **Layer:** s3-tests, on jhoblitt/ceph's `rgw-go-s3tests` branch. **Cluster:** no.
- **Files:** src/test/rgw/s3-tests/s3tests/functional/test_s3.py (`_has_target_object_key_format`),
  merged into `rgw-go-s3tests` by PR; docs/ceph-upstream-bugs.md (a new entry).
- **Behaviour:**
  1. The helper puts a bucket logging configuration with `TargetObjectKeyFormat` on a bucket that
     does not exist, and is meant to answer False when botocore refuses the parameter. Its
     `finally: return True` overrides the `except` branch's `return False` and swallows every other
     exception, so it always answers True ([test_s3.py:16439-16453](https://github.com/ceph/ceph/blob/d8552606423c86efe4df2d39c0b7e4b20ba69c73/src/test/rgw/s3-tests/s3tests/functional/test_s3.py#L16439-L16453), at ceph main
     d8552606423). Its callers ([test_s3.py:16563](https://github.com/ceph/ceph/blob/d8552606423c86efe4df2d39c0b7e4b20ba69c73/src/test/rgw/s3-tests/s3tests/functional/test_s3.py#L16563), [test_s3.py:17603](https://github.com/ceph/ceph/blob/d8552606423c86efe4df2d39c0b7e4b20ba69c73/src/test/rgw/s3-tests/s3tests/functional/test_s3.py#L17603)) never
     take the feature-absent path.
  2. The fix answers False on `ParamValidationError` and True once the request reaches the server,
     whatever the server answers, with nothing returned from `finally`.
- **Specs:** none in rgw-go. The changed module compiles and collects (`py_compile`, pytest
  `--collect-only`).
- **Exclusions and registry:** a new registry entry for the helper. It is not security-relevant, and
  its Upstream line is pending. rgw-go's pin does not move here.
- **PR:** the s3-tests PR into `rgw-go-s3tests`, and the registry entry in its own rgw-go PR.
  **Brief:** about 25 lines.

### Task T-6: the combined s3-tests pin bump

Deferred by BC-8 (its report's pin bump), WP-7 (PP-19) and L4's review (F5), and numbered here
before L4 merged (PP-12).

- **Layer:** s3-tests, on jhoblitt/ceph's `rgw-go-s3tests` branch, then rgw-go's pin and ledgers.
  **Cluster:** yes, Squid then Tentacle, one at a time.
- **Files:** src/test/rgw/s3-tests/s3tests/functional/test_s3.py, merged into `rgw-go-s3tests` by
  PR; hack/s3tests/PIN; test/s3tests/baseline/squid.json and tentacle.json;
  test/s3tests/known-differences-squid.txt and known-differences-tentacle.txt.
- **Behaviour:**
  1. Four s3-tests PRs into `rgw-go-s3tests`, one per change (PP-13), each onto the branch's tip
     (jhoblitt/ceph#31's merge, 4069f5e7f7f):
     - BC-8's two CORS tests: `test_cors_non_preflight_later_rule_allows_method`
       (`fails_on_rgw`) and `test_cors_non_preflight_requested_headers_choose_no_rule`.
     - WP-7's `test_object_checksum_type_full_object` (marker `checksum`): a PutObject naming
       SHA256 answers `ChecksumType` FULL_OBJECT and its `ChecksumSHA256`.
     - L4's two object-lock tests, in this order, since the second's context is the first's:
       `test_object_lock_multi_delete_bypass_denied`, then
       `test_object_lock_delete_bypass_by_bucket_write_grantee`.
     - The MFA timing fix. jhoblitt/ceph#31's `test_versioning_mfa_delete_object_version` and
       `test_versioning_mfa_delete_objects_version` each take their first code from
       `_mfa_code_after(serial, seed)`, which with no `after` returns the current step's code.
       cls_otp refuses a code at or below the last one it verified, so whichever test runs second
       within the first one's last step is refused at its first PutBucketVersioning, on radosgw
       and rgw-go alike. Both calls pass `int(time.time()) // 30` as `after`: both, because either
       can run second under another order or a selection. A `~` line is not the fix: no exclusion
       says rgw-go's outcome there depends on timing, and it would accept a regression of rgw-go's
       DeleteObjects MFA check.
  2. The rgw-go PR moves the pin to the merged head and records both ledgers in full, in one PR.
     The additive proof cannot admit the move: past the pin 4f4a1b6719e, jhoblitt/ceph#28 adds the
     top-level helper `_cors_headers_client`, #30 adds `_transition_kept_fields` and top-level
     comment lines, #31 adds `_mfa_code_after`, and the MFA fix changes lines inside two existing
     tests. So PIN is written by hand, with a `PIN_REASON` naming #28 to #31, the four PRs above
     and what the proof refuses, as 4f4a1b6's reason does.
  3. Known-differences lines, in both files, each under its group's comment:
     - `test_cors_non_preflight_origin_refused` (#28), under "A request whose Origin no CORS rule
       allows is refused".
     - `test_cors_non_preflight_later_rule_allows_method`, under "CORS rules are matched as Amazon
       S3 matches them". That group's comment describes only a preflight radosgw refuses 403,
       while this test is a signed PUT radosgw serves 200 without CORS headers, so the bump widens
       the comment or adds a second one under the same title.
     - `test_versioning_mfa_delete_objects_version`, a plain line once the fix is in, under a new
       group in each file whose comment ends
       `(differences: "DeleteObjects asks for MFA for the keys that name a version")`.

     None for `test_cors_non_preflight_requested_headers_choose_no_rule` or
     `test_versioning_mfa_delete_object_version`, which both gateways pass on both releases.
  4. No deselect or known-differences line for the tests a marker excludes, which the include list
     does not name: #29's five, #30's four, #31's four marked `versioning` or `delete_marker`,
     and WP-7's test. L4's two carry no marker (no test in test_s3.py carries `object_lock`),
     so T-6 deselected them in `hack/s3tests/deselect-phase2.txt` beside the other object-lock
     tests; C12 (a) lifts them with the rest.
  5. The MFA outcomes are confirmed on both releases at the merged head: rgw-go passing
     `test_versioning_mfa_delete_objects_version` alone was shown on Squid only.
- **Specs:** none in rgw-go. Each changed s3-tests module compiles and collects (`py_compile`,
  pytest `--collect-only`), and `make s3tests-parity` passes on both releases at the new pin.
- **Exclusions and registry:** nothing new. The MFA timing defect is in #31's tests, which are
  rgw-go's own, so it gets no registry entry.
- **PR:** the four s3-tests PRs into `rgw-go-s3tests`, then one rgw-go PR with the pin and both
  ledgers. **Brief:** about 60 lines.

### Task T-7: the s3-tests venv pinned and its freeze compared

Found by T-6's task review (I-1), and numbered here before T-6 merged (PP-12).

- **Layer:** test tooling. **Files:** `hack/s3tests/run.sh` (the venv's install), a constraints
  file beside `hack/s3tests/PIN`, the parity candidate's record and its comparison in the parity
  tooling, their specs; the CI workflow that builds the venv. **Cluster:** no.
- **Behaviour:**
  1. The venv installs s3-tests' requirements under a constraints file committed beside PIN that
     names every package's exact version. Its first content is the venv T-6 recorded both ledgers
     with at pin 5018895083e (botocore 1.44.0 among its 39 packages), so the ledgers stay valid
     and nothing is re-recorded.
  2. The parity candidate's record carries `pytest_freeze`, as a ledger entry does, and a
     comparison whose candidate freeze differs from the ledger head's fails as a tooling
     mismatch, before any outcome is compared.
  3. A pin bump moves the constraints file with PIN, and a change to the constraints alone is
     recorded like a pin move: both ledgers in full, with a reason.
- **Why:** run.sh installs unpinned, and CI builds a fresh venv on every run, so a client
  release changes outcomes unseen: botocore 1.44.0's standard retry mode flipped
  `test_headers::test_object_create_bad_contentlength_mismatch_below_aws2` during T-6, and
  legacy retries had masked rgw-go's BadDigest on Squid.
- **Specs:** a fresh venv's freeze equals the ledger head's; a candidate with another freeze is
  refused with a message naming both; the constraints file and PIN move together in the pin
  tooling's specs.
- **PR:** one. **Brief:** about 50 lines.

### Task T-8: the venv freeze compared on its packages and Python's minor version

Found by T-7's task review (Concern 1), and numbered here before T-7 merged (PP-12).

- **Layer:** test tooling. **Files:** the parity comparison and its command in `hack/parity`, the
  Makefile's candidate record, `hack/s3tests/run.sh`'s early check, their specs. **Cluster:** no.
- **Behaviour:**
  1. The parity candidate's record carries two candidate-only meta keys beside `pytest_freeze`:
     the digest of its freeze's package lines alone, and the venv's Python major.minor. No ledger
     entry changes, and no recorded digest moves.
  2. The comparison takes the constraints file as an optional input. It accepts a candidate whose
     whole-freeze digest differs from the ledger head's only when two things hold: its package
     lines equal the constraints' lines, and its Python major.minor equals the one the
     constraints' `# Python` line names. It prints a note naming both Python versions. Any other
     freeze difference still fails as a tooling mismatch, before any outcome is compared.
  3. run.sh's early check refuses at the start what the comparison would refuse at the end, and
     nothing else. It calls Go for the check rather than growing the script.
  4. The record path stays strict. The first record under another interpreter is a venv move,
     as T-7 defines one, since recording is when the ledgers should say which venv judged them.
- **Why:** T-7 hashes the whole freeze, and its first line is the runner's Python version. CI
  takes `python3` from the runner image, which moves under its label (PP-60). A Python patch
  release on the runner would fail every pull request's parity job until a full record.
- **Specs:**
  - A candidate that differs only in Python's patch version passes, with the note.
  - One that differs in a package line fails, naming the line.
  - One that differs in Python's minor version fails.
  - Without the constraints input, the comparison is T-7's.
  - The ledgers at this task's head equal main's.
- **PR:** one. **Brief:** about 40 lines.

### Task T-9: the schedule harness's parts-retired check, made real or withdrawn

**Folded into T-12 by the owner on 2026-12-23.** The harness runs on the in-memory Ceph that T-12
removes, so T-12 gives the check to whatever replaces the harness, and withdraws the claim until then.
What follows says what the check must do.

The check is in the harness's successor, the schedules of `internal/driver` on a cluster
(`tailFaults`, `internal/driver/schedule_judge_integration_test.go`). It takes the tails from each
head's manifest and the references each of them holds, and compares them with what the collector's
queue will give up. Two of its self-test's specs make it fire with requests or writes of their own: a
head write that lands twice with a delete between (V50), and a queued tail that a head still names.
It covers every family there is: V33's, V44's and V45's, V43's and T-10's, and V50's, which takes
the copies in another bucket into account too. V25's invariant, over a recorded completion, is
checked by T-10's. V21's, V22's, V23's and V25's own, of named versions, came last
(`internal/driver/schedule_refused_integration_test.go`). `hack/olhsched`, which the rest of this
section describes, is gone, and so are the files of it that T-10 and V46 name.

Found by the controller reading the newly committed schedule harness against the reviews that cite
its coverage, and numbered here rather than carried as a ledger line (PP-12). It is a gate defect
rather than a behaviour: nothing about the gateway changes, and what changes is whether a claim of
coverage is true.

- **Layer:** test tooling. **Cluster:** no.
- **Files:** `hack/olhsched/testdata/v33adv_a_test.go` (the GC column, the verdict function and the
  line format), `hack/olhsched/testdata/v21adv_b_test.go` (`advEnv.invariants`), the scripts that
  read the lines (`hack/olhsched/verdicts.sh`, `summ.sh`, `verdict-diff.py`),
  `hack/olhsched/README.md`; `docs/porting-process.md`.
- **Why:**
  - **What the check is.** The V33 family sums the entries queued on the 32 garbage-collector
    shards it seeds and prints the sum as `gc=<n>` on each schedule's line
    (`hack/olhsched/testdata/v33adv_a_test.go:253-264` and `:461-463`). Its own comment says what
    it is not: "It does not say whose tails they are: matching a queued tail against the manifest
    the OLH head still holds needs the manifest decoded, which this family does not do, so 'a head
    in place with its parts retired' is read here only as a count one tree reaches and the other
    does not."
  - **The premise that count rests on is false.** The number is `gc=0` on every line of every run,
    at base and at head, before and after V33's fix: no schedule in the family ever queues anything
    to the collector. So it is not "a count one tree reaches and the other does not" — it is a
    constant, and a constant distinguishes nothing. Confirming or refuting that on a fresh run is
    the task's first step, because everything below follows from it.
  - **Nothing consumes it in any case.** The family's verdict function
    (`hack/olhsched/testdata/v33adv_a_test.go:299-336`) never calls the GC sum, so the number
    reaches no verdict, and no script that reads the lines mentions it. `advEnv.invariants`
    (`hack/olhsched/testdata/v21adv_b_test.go:589-640`) reads no manifest, no GC shard and no tail
    either, and the harness's README lists the invariants the families model without naming one.
    The word "retired" appears exactly once in the whole of `hack/olhsched/`, in that comment.
  - **Why that matters outside the harness.** "No answer leaves the head in place with its parts
    retired" is V25's invariant, which Task V36 carries forward as something it must not disturb,
    and which three reviews have cited as satisfied. On this evidence the schedule harness checks
    it nowhere. The defect is the unsupported claim of coverage; whether the invariant itself holds
    is not in question here, and the task must not imply that it is.
- **Decision:** make it a real check if the harness can decode a manifest, and delete it, with a
  plain statement that the invariant is unverified, if it cannot. **Making it real is preferred.**
  Reason: the harness exists because a spec pins the behaviour its author thought of while these
  families draw the interleavings nobody did, and this invariant is the one a reviewer most wants
  from them; the deletion makes the gap honest but leaves the coverage gap where it is, while the
  match needs only the manifest the head already carries and the tails the shards already hold. The
  deletion is acceptable, not equivalent: if it is taken, every place that cites the harness as
  covering the invariant is corrected in the same change, and the README says which invariant the
  families do not model.
- **Behaviour:**
  1. The column either matches or is gone. If it matches, it compares the tails queued on the GC
     shards against the tails the manifest the head still holds names, and reports a fault when a
     tail the head still names is queued, or when a head is gone and a tail it named is not.
  2. A fault it reports reaches a verdict, so the family's verdict function carries it — or
     `advEnv.invariants` does, if the check belongs there instead — and the scripts that diff
     verdicts see it. A column no verdict reads is what this task exists to end.
  3. The check has a schedule that makes it fire. A check green on every schedule of every family
     repeats this task's own defect, so the task builds the arm that queues something to the
     collector — a schedule whose write overwrites data a previous write's manifest named is the
     candidate — and shows the check red before it shows it green.
  4. If no schedule can be made to fire it, the check is deleted under the second half of the
     decision rather than left in place green.
  5. The existing families' verdicts do not move. The task's gate is that every family's
     per-schedule line and `-total` line, at the same seeds, carries the same verdicts as before
     but for the new fault, which is what the verdict diff exists to show.
  6. Whichever branch is taken, the README's invariants list says what the families do and do not
     model, and the reviews' claim that the invariant is covered is either made true or withdrawn.
- **Seams:** the family's verdict function and, if the check is general rather than the V33 family's
  alone, `advEnv.invariants`. The task says which, and adds no third place a fault can be reported
  from.
- **Specs:** the harness runs no specs of its own; its gate is a run. The task's gate is:
  - the new arm's schedule, shown red with the check in place and the fault seeded, then green;
  - the verdict diff over every family at a fixed seed set, base against head, showing only the new
    fault;
  - `gc=` either carries a matched verdict or no longer appears in the line format.
- **s3-tests (PP-19):** none: this is harness tooling and reaches no S3 behaviour.
- **Exclusions and registry:** nothing in `docs/differences.md`. `docs/porting-process.md` gains an
  entry: a measurement column that no verdict reads was cited as coverage by three reviews, which
  is a planning cost rather than a code defect.
- The schedule harness is on main, so the files above are there to change. **PR:** one. **Brief:**
  about 30 lines.

### Task T-10: a schedule family for the recorded-completion fence

**Folded into T-12 by the owner on 2026-12-23,** for the same reason as T-9. What follows says which
schedules the replacement must draw.

Done, on a cluster, with V43's family: `stoppedRemoval` and `changedHead` in
`internal/driver/schedule_stopped_integration_test.go`. What the epoch reset leaves, a head with no
entry, a later pass lists again.

V33's second finding (F2) is the record's consumer fencing a head a recorded completion froze; a
re-review of its fix found that no schedule in the newly committed family reaches either the defect
or the fix. Numbered here rather than let an existing number stand in for coverage it does not
provide (PP-12).

- **Layer:** test tooling. **Cluster:** no.
- **Files:** a new family under `hack/olhsched/testdata/`, the focus set in `hack/olhsched/run.sh`,
  `hack/olhsched/README.md`; `docs/porting-process.md`.
- **Why:**
  - **What F2 is.** A null multipart completion answered 503 writes a record. The record's consumer
    runs `clearStaleRemovals` (`internal/driver/link_removal.go:201`), which fences the head
    (`fenceHead`, `internal/driver/link_removal.go:228`) — moving the very write tag the completion
    froze. The completion's retry then answers 404 NoSuchUpload, the abort answers the same, and
    `ListMultipartUploads` still reports the upload: no exit. V33's fix for it is
    `recordedCompletionHeld` in `internal/driver/mp_abort.go`, called from `clearStaleRemovals`.
  - **Nothing executes it.** No schedule in the newly committed 60,000-schedule family runs either
    function: not one of those schedules involves a multipart upload, and not one runs a consumer
    pass; V25's families run the consumer for named versions alone. So the whole of F2 — the 503,
    the error on the retry, and the upload that can be neither completed nor aborted — is outside
    every existing family's reach. The one spec that does pass reaches `fenceHead` directly, so it
    does not exercise the predicate either.
  - **Why the part-resend arm is load-bearing rather than decorative.** A re-review has already
    reproduced F2 in full by sending a part again: a part sent again takes a fresh random prefix,
    which for a one-part upload becomes the completed head's whole prefix, so a predicate that
    inverts a prefix looks for one the head no longer carries. A family without that arm would pass
    over the defect exactly as the existing ones do.
  - **The fix is being made now**, under V33's second fix round. So this family's job is not to find
    the defect: it is to **keep** it fixed, and to cover the shapes the fix's own specs will not.
- **Decision:** a family of its own, with a multipart fixture and a consumer pass, parameterized
  over at least a part-resend arm. Reason: the gap is structural rather than a missing assertion —
  no existing family has a multipart upload in it at all — so extending one would mean building the
  fixture anyway, and a family named for the finding is what a later reviewer will look for.
  Rejected: adding the assertions to the V33 family, which would lengthen its schedules for every
  arm while covering the multipart shapes in none of them.
- **Behaviour:**
  1. The fixture is a multipart upload of the null version on a bucket whose versioning is
     suspended, completed while a removal of the null data is pending, followed by a consumer pass
     over the record the completion's give-way wrote.
  2. Its parameters include a part-resend arm, which sends a part again before the completion, so
     that the completed head's prefix is not the one the upload's first part wrote.
  3. Each schedule reports, per release: what the completion answered, what an immediate retry
     answered, what an abort answered, whether `ListMultipartUploads` still names the upload, and
     whether the head's write tag moved across the consumer's pass.
  4. The faults it names are F2's end state and its neighbours: an upload that can be neither
     completed nor aborted; a head whose tag the consumer moved while a recorded completion held
     it; and a completion acknowledged over no data.
  5. It covers the three shapes the fix's own specs will not: a head assembled from more than one
     upload prefix; a meta object already gone when the consumer runs; and a completion of a
     different upload of the same key.
  6. It is red at the commit before V33's second fix round and green after it, and the task's report
     carries both runs. A family green at both commits has not reached the defect and is not
     finished.
  7. It draws the schedules of a head that moved. V33's final review found that a consumer's pass can
     judge one head and meet another at its fence, and V33 settled a rule: fence only the tag judged;
     if the head has moved, read it again, cancel nothing when it holds no null data, and otherwise
     cancel without a fence. V33's own specs script one placement of each schedule below. The family
     draws where the other actor lands, over every step of the pass, on both releases:
     - **G1**, a completion of an upload of the key lands its head write while the pass walks the
       key's uploads, and answers 503. The retry or the abort must still end the upload.
     - **M1**, the stalled remover itself moves the head: it resumes after the pass judged the head,
       takes the data, and is parked before its index completion until the pass is over. It runs with
       and without a null write landing over it before the pass goes on. The fault is an index entry
       that exists over no data.
     - **M3**, a null write moves the head and a second removal prepares against it before the fence.
       The second removal finishes, and the next null write succeeds.
     - **M4**, a null write lands inside each of several passes. The first pass repairs the key; a
       removal left pending by every pass is the fault.
     - **M5**, a completion moves the head and gives way, the remover resuming or not, then the upload
       retried or aborted. No upload is left, and no version is listed without its data.
     - **Epoch reset**, a cancel resets the index entry's epoch, whether or not the pass fenced the
       head, so a removal the pass never saw can complete late and take a null write off the listing.
       The write had answered 503, so no client was told it landed; the fault is a head left with no
       entry. The task says whether a later pass repairs it, and numbers a fix if none does.
  8. Each of those is shown red by a mutation under `hack/olhsched/mutations/`, since the trees that
     held the wrong rules are not commits of the branch as it merges:
     - the fence compares a head it read itself, not the one judged: G1, and M5 is expected to follow;
     - a moved head is canceled at once, without the second read: M1 without the null write, the one
       schedule that catches it;
     - a moved head is neither fenced nor canceled: M3 and M4.

     M5 was only ever run on the final rule. If no mutation reddens it, the report says so and the
     README lists it as a control.
- **Seams:** the harness's step scheduler and its actor spawning, as the existing families use them.
  No new harness seam if a multipart actor can be spawned the way a write and a delete are, and a
  named one, with its signature in the task's report, if it cannot.
- **Specs:** a run, as the harness's gate is:
  - the family at the commit before the fix: F2's end state reported, on the part-resend arm;
  - the same at the fix's head: no fault;
  - the three extra shapes of Behaviour 5, each at both commits;
  - the moved-head schedules of Behaviour 7 at V33's head: no fault; and under each mutation of
    Behaviour 8: the faults it names, on the schedules it names;
  - the verdict diff across the two trees, showing this family's faults and no change to any other
    family.
- **s3-tests (PP-19):** none: the window lies between two RADOS ops of one request, and no S3 client
  can hold it open.
- **Exclusions and registry:** nothing in `docs/differences.md`. `docs/porting-process.md` gains an
  entry: a finding's fix shipped with no schedule family reaching it, while an existing family was
  cited as its coverage.
- **PR:** one. **Brief:** about 45 lines. The family measures across V33's second fix round, and the
  schedule harness is on main, so it has a harness to join.

### Task T-11: the integration helpers send a query in the order the case writes it

F24's work found it on 2026-12-21: `adminCall` had sent every query with its names sorted, so a case
about order had tested nothing. That helper is fixed in PR #759. The others are not, and are numbered
here (PP-12).

- **Layer:** test tooling. **Cluster:** no, but for one run of the suites it changes, which can share
  the next gate's cluster slot.
- **Files:** a signing helper in `test/integration/` and its spec, the helpers listed below, and
  `test/gate/read_test.go`; `docs/porting-process.md`.
- **Why:**
  - aws-sdk-go-v2's signer writes the query it signed back into the request
    (`req.URL.RawQuery = rawQuery.String()` in `httpSigner.Build`, `aws/signer/v4/v4.go` at v1.51.0).
    That query is sorted by name and then by value, every name has an `=`, every value is encoded
    afresh, and a pair `url.ParseQuery` cannot read is gone. So `?versions&max-keys=1` goes out as
    `?max-keys=1&versions=`.
  - The cost was real. On main before #759 the admin gate's "object policy" case, written with
    `policy` first, went out with `object` first, and compared two bucket info answers.
  - The helpers that call `SignHTTP` and send what it leaves:

    | Helper | File | Reached through |
    |---|---|---|
    | `adminSend` | `test/integration/phase2_layout_otp_test.go` | itself |
    | `lockSend` | `test/integration/objectlock_test.go` | `expectSameDocument` |
    | `vRequest` | `test/integration/phase2_versioning_test.go` | `vCall`, `tryListVersions` |
    | `wpSend` | `test/integration/phase2_writepath_test.go` | the write-path helpers |
    | `rawRequest` | `test/integration/multipart_test.go` | `expectSameListing` |
    | `blockSign` | `test/integration/phase2_publicaccess_test.go` | `blockGet`, `exchangeBlock` |
    | `corsSign` | `test/integration/phase2_cors_test.go` | `corsSend`, `corsDocument` |
    | a call inside a spec | `test/integration/write_test.go` | the DeleteObjects failures |
    | `rawClient.do` | `test/gate/read_test.go`, outside `test/integration/` | `compare` and the specs |

  - **No existing case of theirs means something by its order.** Those that send more than one
    parameter are the versions listing (`versions`, `max-keys` and the two markers), the retention and
    legal-hold reads (`versionId` and the sub-resource), the part writes (`partNumber` and `uploadId`,
    already in sorted order) and the gate's `response-*` overrides, and no reader of those rests on
    order. The cases that do are the admin gate's two object policy cases, which go through
    `adminCall`. So nothing here is a hidden failure today. The task keeps the next such case from
    testing nothing, and sends `?versions` as clients do rather than `?versions=`.
- **Decision:** one signing helper, which signs and then restores the query as written, used by
  `adminCall` and every call above. Reason: the fix in place is two lines that each new helper must
  remember, and nine did not. A query the signer would read differently, one `url.ParseQuery` refuses,
  fails the spec at the helper, since the signature would not cover what is sent; a case that wants
  such a query signs it itself. Rejected: writing the queries sorted, which hides the question.
- **Behaviour:**
  1. The request line on the wire holds the query byte for byte as the case wrote it.
  2. The signature verifies on both gateways, since the canonical query is the same for either order.
  3. Calling `SignHTTP` anywhere else in `test/integration/` or `test/gate/` fails `make check`, by a
     lint rule or a spec; the task says which.
- **Seams:** the helper takes the request, the credentials, the payload hash and the region, which are
  all that the calls above differ in. Whether both directories share one or hold one each is the
  task's choice.
- **Specs:** without a cluster, against an `httptest` server:
  - a query out of order, with a bare name, an escaped value and a repeated name arrives as written;
  - rgw-go's own verifier accepts that request;
  - a query `url.ParseQuery` refuses fails at the helper;
  - the first of these fails with the restoring line removed;
  - then the integration and gate suites run once on both releases, with no case's result changed. A
    case that changes was testing something else, and is reported by name.
- **s3-tests (PP-19):** none: this is test tooling and reaches no gateway behaviour.
- **Exclusions and registry:** nothing in `docs/differences.md`. `docs/porting-process.md` gains an
  entry if #759 left none: a gate case that never sent what it was written to send.
- **PR:** one. **Brief:** about 25 lines.

### Task T-12: the in-memory stand-ins for Ceph are removed

The owner's task, 2026-12-23. No mock, fake or stand-in is added to rgw-go without the owner's explicit
yes, and the two it has go.

**Both were deleted on 2026-12-26,** once no spec used them. `make standins-check` fails a change that adds one back.

- **Layer:** every layer's specs. **Cluster:** yes, throughout.
- **Files:** `internal/testutil/fakerados` and what builds on it: the specs of `internal/driver`,
  `internal/cls/rgw` and `internal/cls/lock`, and `hack/olhsched`; `internal/memstore` and the specs of
  `internal/op`, `internal/s3`, `internal/auth`, `internal/authz`, `internal/admin` and `internal/cli`
  that use it; the Makefile, CI, `hack/image/check.sh` and `hack/rooket/`; the design spec's section 10.
- **Security boundary:** none of its own. A spec of a security boundary keeps its adversarial review when
  it moves (PP-14).
- **Why.** A spec that passes on an imitation shows what the imitation does. fakerados re-implements
  RADOS and the RGW object classes, and has had defects of its own; memstore re-implements the driver.
  The design approved neither: its section 10 gives the driver's behaviour to integration specs.
- **Decision** (the owner's, 2026-12-23): both are removed, and every spec that uses either runs on a
  disposable rooket cluster. Stubs with fixed answers were offered for the specs that do not depend on
  storage and turned down. The time is accepted. Some 7,500 specs use memstore, 5,900 of them on one
  release, and take under a minute in all today. A spec shared by both stores took 0.42 s on a cluster,
  and four processes ran 2.6 times as fast as one, so they are estimated at 16 to 25 minutes a release
  in four processes.
- **First, a plan the owner sees before any spec moves.** It says:
  1. every spec file that uses a stand-in, what it takes from it beyond plain storage (a failed or held
     operation, a set clock, a count of operations, a state no gateway writes), and how it runs on a
     cluster;
  2. how a spec fails, holds or counts an operation of the real client at a chosen point, if a spec must.
     A wrapper round librados that does so needs the owner's yes, as does anything else that answers for
     Ceph. A spec that nothing else can carry is listed with what is lost without it;
  3. how specs run side by side: a namespace, a pool or a bucket each, and how many processes one
     cluster carries, measured;
  4. what `make check` runs without a cluster, what CI runs and for how long, and how a developer gets a
     cluster;
  5. what replaces `hack/olhsched`, which draws the order of two requests' operations: T-9's check and
     T-10's schedules are requirements on it, and until it runs no document cites the harness for the
     invariant T-9 names;
  6. the order of the pull requests, each of which moves a group of specs and leaves both suites green.
- **Behaviour:**
  1. No package outside a spec's own file imitates Ceph, RADOS, an object class or the store, and a
     check fails a change that adds one of the two back.
  2. Every behaviour pinned today stays pinned, or the owner has agreed to lose it, by name. A moved spec
     fails under the break that its original caught.
  3. A disagreement between a stand-in and a cluster met on the way is a finding against rgw-go until it
     is shown to be the stand-in's.
- **s3-tests (PP-19):** none: no answer changes.
- **Exclusions and registry:** `docs/porting-process.md`: the stand-ins were built without the owner's
  yes. Registry entries that rest on a run on a stand-in alone are run on a radosgw, or say so.
- **PRs:** several, by the plan. **Brief:** about 60 lines.

### Task T-13: the benchmark watchdog's specs do not race their own grace

BC-28e's gate met it on 2026-12-23: one full `make check` failed in `hack/bench/seam/internal/seam`
and nowhere else, on a loaded host.

- **Layer:** test tooling. **Cluster:** no.
- **Files:** `hack/bench/seam/internal/seam/bench_test.go`.
- **Why:** the spec "SIGKILLs a client that outlives its container's kill once the grace has passed"
  (`hack/bench/seam/internal/seam/bench_test.go:153`) gives its run a grace of 300 ms. The grace also
  bounds the engine's `kill` command, a shell script that records the name it was given. A host that
  takes longer than 300 ms to start the script kills it before it writes, and the spec, which expects
  the name, fails. The watchdog did what it should.
- **Behaviour:** the specs of this file pass whatever the host's load, and a watchdog that does not send
  the kill, or does not wait out the grace, still fails them.
- **Decision:** the task's choice between a longer grace for the one spec and a fake engine that needs
  no process started inside the grace. A retry of the spec is not a fix.
- **Specs:** the file's own, 200 times over with the host's CPUs busy, with no failure; the two breaks
  above each fail one.
- **s3-tests (PP-19):** none: this is test tooling.
- **Exclusions and registry:** nothing.
- **PR:** one. **Brief:** about 10 lines.

### Task T-15: upstream's new S3 tests, and both gateways measured on them

Added on 2026-12-26 by the owner.

- **Layer:** test tooling and the parity ledgers. **Cluster:** yes, both releases.
- **Files:** the branch `rgw-go-s3tests` of `jhoblitt/ceph`; the pin (`hack/s3tests/PIN`); the selection's lists in
  `hack/s3tests`; the ledgers and the known differences in `test/s3tests`; `docs/ceph-upstream-bugs.md`; the plan, for
  the defects.
- **Why:** the branch left Ceph's main at 36ae747be89, on 2026-10-12. By 2026-12-25 main's S3 tests had 82 test
  functions that the branch has not, on object lock, lifecycle, the public access block, policies and copies among
  others. Each comes with a fix or a feature that Ceph has merged, so one that rgw-go fails is a fix that rgw-go may
  lack, and nothing shows it today.
- **Why late in the phase:** the merge brings what Ceph has added until then, and the gate runs on it.
- **Behaviour:**
  1. Main's S3 tests are merged into the branch by a pull request into it. The branch's own tests stay, and a test that
     both sides changed keeps what each change was for.
  2. The pin moves to the merge. Tests that need what a later phase serves are deselected, each line with its phase.
  3. radosgw's answers to the new tests are recorded in the ledger of each release, and rgw-go is run on them on both.
  4. No failure is left without a name. Each test that rgw-go fails is a known difference with its reason, or a defect
     with a task of its own, numbered before the pull request merges (PP-12). A test that radosgw fails and rgw-go
     passes says so.
  5. A test that Ceph changed since is recorded again, and a changed answer is explained in the pull request.
- **Decision:** a test is not changed to make a gateway pass. One that contradicts AWS stays as Ceph has it, and is a
  known difference that says so.
- **Seams:** none new.
- **Specs:** none of its own. The parity runs of both releases pass with the new pin, and the pull request lists every
  new test with both gateways' answers.
- **s3-tests (PP-19):** this is the task.
- **Exclusions and registry:** what the runs find: an entry in the registry for each defect of radosgw that has none.
- **PR:** two: the merge into the branch, then the pin with the ledgers. **Brief:** about 15 lines.

### Task T-16: the cluster jobs read the core a crashed Ceph tool leaves

Added on 2026-12-26, from the third crash of radosgw-admin in the integration gate.

- **Layer:** test tooling. **Cluster:** yes, both releases, in CI.
- **Files:** `hack/rooket/core.sh` and what it needs beside it; `.github/workflows/integration-cluster.yml`;
  `hack/rooket/README.md`; the crash's entry in `docs/ceph-upstream-bugs.md`.
- **What happened:** in the job `tentacle / cluster` of
  [run 51956597401](https://github.com/jhoblitt/rgw-go/actions/runs/51956597401/job/160646218416), on 2026-12-26,
  `radosgw-admin bucket check` died of SIGSEGV and left a core of 658,341,888 bytes in the toolbox. `cores.txt`, in the
  job's artifact `cluster-tentacle`, says "gdb could not be installed; frames stay as offsets" and
  "gdb: command not found". CI uploads no core, so this one went with its cluster.
- **Why:** the crash has come three times and cannot be made to come. The next step of its registry entry, "librados
  segfaults in the OSD op reply path under radosgw-admin bucket list and bucket check", is a core that somebody reads:
  it confirms or rules out the race in RGW's `shard_io.h` that the entry suspects.
- **Found by reading and by a run of each image, 2026-12-26:**
  1. `core.sh` installs gdb with `dnf` as the toolbox's user and discards what `dnf` prints. In the images of v19.2.7
     and v20.2.4, run as uid 2016, which owns that core, the same command exits 1 with "This command has to be run with
     superuser privileges". The job's log has the same status and not the message, so that this is why it failed there
     is an inference, a strong one. Both images lack gdb, so squid's job would fail alike.
  2. gdb alone does not name the frames: the images' `librados.so.2` is stripped. The script's comment speaks of
     debuginfo, but it installs none, and neither image has a repository file for Ceph's packages. Where the
     debuginfo of these exact builds can be had was not looked into.
  3. The script withholds its whole report if a line matches `cephx` or `keyring`, in any case. A backtrace of every
     thread can name a function or a source file of Ceph's that does, and would then be lost.
  4. It reads the build id of `/usr/lib64/libceph-common.so.2`. The library is in `/usr/lib64/ceph/`, so the report
     has none for it.
- **Behaviour:**
  1. When a core appears, the job's artifacts hold a backtrace of every thread, with the frames of Ceph's libraries
     named, on each release's image. gdb and the debuginfo match the image's build ids.
  2. What they need is there without root in the toolbox and without a change to the image the cluster runs.
  3. A step that fails says why in the report, with the tool's own message. It still does not fail the job.
- **Decision:** the core is not uploaded, whatever its size, so no size limit is set. A core of radosgw-admin holds the
  cluster's admin keyring in memory, the repository and its artifacts are public, and binary memory cannot be scrubbed;
  `core.sh` and the workflow already say so. The core is read inside the job.
- **Question for the author:** how to keep the check for key material (point 3) without losing a sound backtrace. It
  must still withhold a report that holds a key; matching a key's form and the cluster's own keys, as the scrub of the
  admin reports does, is one way.
- **Must not:** put a keyring, a cephx key, an S3 secret, a frame's arguments or a core into an artifact or the log.
  Nothing that gdb printed reaches the report but the lines known to be safe, also when gdb fails, and the value of
  every command-line flag is cut from the report.
- **A mirror that is down** fails no job that had no crash: the self-test then says that it checked nothing.
- **Specs:** a self-test in the job, on each release: a process crashed on purpose in the toolbox, with Ceph's
  libraries loaded, yields a report that names a known function of `librados.so.2`, and its core is then removed. A
  report into which a made-up key is put is withheld, and one that only names a cephx function is not. Without gdb the
  report says why.
- **s3-tests (PP-19):** none: this is test tooling.
- **Exclusions and registry:** the crash's entry says what a core now yields.
- **PR:** one. **Brief:** about 15 lines.

### Task T-17: the fakes of Ceph and of its gateway under hack/ are removed

Added on 2026-12-26 by the owner, whose ruling it is: remove them.

- **Layer:** test tooling. **Cluster:** yes, both releases, the shared ones.
- **Files:** `hack/internal/harness`, `hack/bench/gateway`, `hack/bench/seam`, `hack/bench/s3send`, `hack/bench/httpload`,
  `hack/s3tests/internal/clusterconf` and `hack/s3tests/internal/selection`; `hack/rooket` and `hack/checkcluster`; `hack/standins`; the design spec's section 10; `docs/porting-process.md`.
- **What is there:** two generated fakes, `FakeExecer` of the command runner and `FakeLauncher` of the benchmark's
  process launcher, and three clusters written by hand behind them, a `world_test.go` each in the gateway comparison,
  the seam sweep and the s3-tests cluster configuration. They answer `ceph`, `radosgw-admin`, `rados`, `kubectl` and
  `rooket` commands.
- **Why:** a spec that passes on an imitation shows what the imitation does. T-12 removed the ones the gateway's specs
  used. These are the last that were generated.
- **Older ones, written by hand,** found by the review of 2026-12-27 and removed in the same pull request:
  - `hack/rooket`: a shell function that answered `ceph service dump`, and a `rooket` script that answered for the
    toolbox in the specs of `no-lc-worker.sh`. The filter and the scan are now functions of `lib.sh`, on recorded
    service maps and on this host's processes, and what asks the cluster runs on one.
  - Answers typed into a spec of a pure function: `ceph versions` and `ceph osd dump` in `hack/checkcluster`,
    `ceph config log` in `clusterconf`, the bucket lookup and the pods' names in the gateway comparison, and three in
    `hack/internal/harness`. They are recordings now. One had been wrong: `radosgw-admin` says of a missing bucket
    "failure: (2002) Unknown error 2002: ", not "failure: no such bucket".
  - Two HTTP servers that answered for a gateway: `fakeS3` in `hack/bench/s3send`, which answered S3 requests "the way
    radosgw does", and the one in `hack/bench/httpload`, which answered an anonymous `GET /`. Their specs run against a
    real radosgw and a real rgw-go on a site of the spec's own. Where the fake held an answer back, a real radosgw is
    held at one of its requests to RADOS (`internal/testutil/rgwpause`), and what was sent is what net/http says it
    wrote (`net/http/httptrace`). The CPU profile's fetch, from a server that stood for rgw-go's metrics address, is
    from a real rgw-go.
  - In `hack/rooket`, a `kubectl` that printed its environment, and two `rooket` scripts, of which one answered
    `rooket list` with columns that rooket does not print. The first is a spec on the cluster, the list is a recording,
    and the last is `/bin/false`, with the command that `down.sh` gives it read from bash's trace.
- **Behaviour:**
  1. No spec under `hack/` has an answer of `ceph`, `radosgw-admin`, `rados`, `kubectl` or `rooket list`, nor one of a
     gateway to an HTTP request, that the real one did not give, but for one that the spec itself cuts short or changes
     in a named place. Both fakes, their directives and the three clusters are gone, and `unruled` in
     `hack/standins/internal/standins/list.go` is empty.
  2. `make standins-check` fails when a generated fake comes back, its directive alone, or one of T-12's two deleted
     packages. It looks for nothing else, so it cannot catch a stand-in written by hand, whether a type, a script on a
     spec's `PATH`, an HTTP server that plays a gateway or an answer typed into a spec. A review has to.
  3. A spec whose subject is the conversation with Ceph runs on a real cluster, in `make check-cluster`, on both
     releases.
  4. A spec whose subject is logic that needs no Ceph, such as a command line, a profile's order or arithmetic, is a
     spec of a pure function. What it parses of a tool's output was recorded from a cluster of a named release, and
     the file says which release and which command.
  5. A spec that can be neither is dropped. The pull request names each, with the real run that still covers what it
     checked, or says that none does.
- **Decision:** the command runner and the launcher are plain types and no interfaces, since nothing but a stand-in
  needs a second one. Where a tool's work takes a spec onto a cluster, the site it works on is a parameter, so that a
  spec gives it one of its own (`internal/testutil/cephsite`).
- **Stays, since it gives no answer of theirs:** the programs in specs that stand for the repository's own scripts, in
  `hack/checkcluster`'s specs of `make cluster-shared`, which may not take a real shared cluster down, and in
  `hack/s3tests/internal/selection`; a `rooket` there that ends the run which reaches it; and those that stand for the
  container engine, Go, Ginkgo and Python.
- **Must not:** run `radosgw-admin` on a shared cluster's default site or without a site; restart its radosgw, change
  its options or compact its OSD; add a stand-in of any kind to save a spec.
- **Specs:** those of behaviours 3 and 4, and a break of each tool that one of them catches.
- **s3-tests (PP-19):** none: this is test tooling.
- **Exclusions and registry:** the design spec's section 10 and `docs/porting-process.md` (PP-73) say that they are gone.
- **PR:** one, with T-16 and T-18. **Brief:** about 25 lines.

### Task T-18: a spec run does not end with a librados client left open

Added on 2026-12-26, from the review of T-12's last piece.

- **Layer:** test tooling. **Cluster:** yes, both releases.
- **Files:** `internal/testutil/cephlink/end.go` and its specs, `end_integration_test.go`.
- **What happened:** one of about 70 runs of the driver's 106 OLH specs, on tentacle with 6 processes on 2026-12-26,
  failed in one process's `AfterSuite` with every spec passed: "a client of librados is open that no spec will close".
  It counted one client. The run had a fault planted in `finishOLHLog`, which has no part in opening or closing a
  client. It was not reproduced.
- **Why:** such a failure turns a sound run red, and names a spec that did nothing wrong. A gate or a CI job that meets
  it is run again for nothing.
- **Found by reading and by a run of a C program, 2026-12-26:**
  1. `End` shuts the shared clients down and then counts, once, the threads named `ms_dispatch` under
     `/proc/self/task`. `clients` takes each for an open client.
  2. A thread that was joined can still be listed there for a moment: the kernel wakes the joiner before it takes the
     thread's entry away. A program that joins a thread of that name and then opens its `comm` found it still there in
     2 to 4 of 100 tries, 100,000 a run, on a loaded host with Linux 7.3.10. So a client that has been shut down can be
     counted as open.
  3. The failure names the first spec that was over while the client was open. For a client the process shares, that is
     often the first spec that ran there, whatever it did, so the name does not tell a shared client from a spec's own.
  4. That the one failure came this way is an inference. A spec that leaves a client open would fail most runs, not
     one in 70. A client that is still being shut down on another goroutine would also be counted: `goceph.Connect`
     does so where its context ends before the connection stands. No sign of that was seen, nor looked for.
- **Behaviour:**
  1. A client that has been shut down is never counted, however late the kernel takes its thread's entry away.
  2. A client that a spec leaves open still fails the suite, and the failure still names the first spec that was over
     while it was open. So does one that the spec dropped, which go-ceph has the garbage collector shut down, unless the
     collector did so before the end: nothing is collected while the count is repeated.
- **Decision:** the count is repeated until it is empty or a short limit has passed, and only what is left at the limit
  fails. A sound run then waits no longer than the kernel does.
- **Must not:** drop the check, or let an open client pass: with -race it can end the process with a signal after its
  suite passed, as the file's own comment says.
- **Specs:** the two specs of a process that ends stay as they are. One more has a thread of that name listed when the
  count begins and gone soon after, and the suite passes; without the change it fails. Another drops a client without
  closing it, and the suite fails.
- **s3-tests (PP-19):** none: this is test tooling.
- **Exclusions and registry:** nothing.
- **PR:** one. **Brief:** about 8 lines.

## Defects

None. This unit's tooling meets no radosgw defect; T-gate checks that every other unit's
registry entries carry their reproduction status. Two harness facts, recorded so no task
re-derives them:
- The lifecycle worker markers do not separate the time-driven tests from the configuration and
  header tests (TD-6).
- A plain `ceph config set` on radosgw's entity does not survive the Rook operator's next
  reconcile of `rgwConfig` (TD-9).
