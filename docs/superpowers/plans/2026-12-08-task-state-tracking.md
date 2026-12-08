# Task state tracking Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development (recommended) or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** One program that owns rgw-go's task state, so status is computed rather than remembered and a task cannot start before its dependencies finish.

**Architecture:** Definitions (title, acceptance criteria, blockers) are files in the repository on `main`, changed through pull requests. State is an append-only log of content-addressed events on an orphan `tasks` branch, read and written through git plumbing without a checkout. Status is a fold over events; nothing is stored. One blocker primitive `{task, on}` with `on` in `claim|close` expresses both the dependency rule and acceptance gating.

**Tech Stack:** Go 1.27, cobra, Ginkgo v2 + Gomega, `go-git` or git plumbing via `os/exec` (builder's call, see Task 5).

**Spec:** `docs/superpowers/specs/2026-12-07-task-state-tracking-design.md`

## Global Constraints

- Go 1.27; the repository's `go-conventions` canon applies (cobra for the CLI, `log/slog` if anything logs, Ginkgo v2 + Gomega for every test).
- Layout follows `hack/parity`: `hack/task/main.go` with a package doc carrying usage lines, implementation under `hack/task/internal/task/`.
- The owner runs this from a terminal without Claude Code: `go run ./hack/task ...`, plus a `make task` target that builds `bin/task`.
- **Exit codes are part of the contract and are tested:** `0` success, `1` the operation was refused (unmet gate, failed criterion, lost race), `2` usage error. A refusal and a crash must not look alike to a script.
- Every task id already exists in the phase-2 plans. Ids are not minted by this tool except by `register`.
- **Status is never stored.** Any field named `status` or `state` on a task is a defect.
- No network access is required to read state or decide a gate.
- Content-addressed event filenames; no sequential ids anywhere.

## Review Focus

Five failure modes the spec implies that no single task's happy path exercises. Each has its test added to the task that owns the code.

1. **Two agents claim the same task in the same second.** Content-named events never collide, so the push succeeds for both; exactly one must end up holding the claim and the loser must exit 1 without a lingering event. (Task 6.)
2. **The `tasks` ref is missing, diverged, or rewritten.** A tool that silently starts an empty log reports every task as waiting and would be believed. (Task 5.)
3. **A definition changes after a task was closed against it.** Criteria live behind review on `main`; a later tightening must not silently re-interpret a past judgment. (Task 7, surfaced by Task 10.)
4. **A criterion's command does not terminate, or fails for a reason unrelated to the task.** Acceptance happens after merge, so an executable criterion runs against a `main` that may be broken by someone else. (Task 7.)
5. **A plan heading is renamed, split, or deleted after a definition exists.** Tasks have split mid-flight in this project (V5b to V5c); reconciliation must say which, not crash. (Task 10.)

---

## File Structure

| File | Responsibility |
|---|---|
| `hack/task/main.go` | package doc with usage lines; delegates to `internal/task` |
| `hack/task/internal/task/event.go` | the event record, canonical encoding, content id |
| `hack/task/internal/task/fold.go` | events to derived state |
| `hack/task/internal/task/def.go` | definition files: parse, validate, content hash |
| `hack/task/internal/task/graph.go` | blockers, cycle detection, readiness |
| `hack/task/internal/task/log.go` | the orphan-branch log: read, append, ff-only CAS, integrity |
| `hack/task/internal/task/gate.go` | claim and close gates, the force override |
| `hack/task/internal/task/status.go` | status and the flood bar, JSON output |
| `hack/task/internal/task/export.go` | the dependency graph as Mermaid or Graphviz |
| `hack/task/internal/task/reconcile.go` | tracker-versus-repo disagreement check |
| `hack/task/internal/task/migrate.go` | seed definitions from plans; backfill historical done |
| `hack/task/internal/task/cli.go` | cobra wiring and the exit-code contract |

---

### Task 1: The event record and its content id

**Files:**
- Create: `hack/task/internal/task/event.go`, `hack/task/internal/task/event_test.go`, `hack/task/internal/task/task_suite_test.go`

**Interfaces:**
- Produces: `type Event struct` with at least `Task string`, `Kind EventKind`, `Actor string`, `At time.Time`, `Reason string`, `DefHash string`, `Evidence []Result`; `EventKind` constants `Registered, Claimed, Done, Retracted, Forced`; `type Result struct { Criterion int; Command []string; ExitCode int; Tail string; Attested string }`, carried by `Event.Evidence`; `func (e Event) ID() string` returning the content id; `func Encode(Event) ([]byte, error)`; `func Decode([]byte) (Event, error)`.

- [ ] **Step 1: Write the failing specs**

`event_test.go`, Ginkgo, pinning:
- two events with identical content produce the same `ID()`;
- changing any one field changes `ID()`;
- `Decode(Encode(e))` equals `e`, including a zero `Reason` and an empty `Evidence`;
- `ID()` is stable across map iteration order — build an event whose `Evidence` has several entries and encode it 100 times, expecting one distinct id.

- [ ] **Step 2: Run them and watch them fail**

Run: `go run ./hack/... ` is not it — use `gobuild.sh go test ./hack/task/...`. Expected: build failure, `Event` undefined.

- [ ] **Step 3: Implement the record and the id**

Canonical encoding must be deterministic: sorted keys, no map iteration leaking into bytes. The id is a hash of the canonical bytes, truncated to a length that makes collision implausible at a few thousand events — the builder picks the function and length and states the choice in the package doc.

- [ ] **Step 4: Specs pass.** Expected: all green.
- [ ] **Step 5: Commit.** `feat(task): add the content-addressed event record`

---

### Task 2: The fold

**Files:**
- Create: `hack/task/internal/task/fold.go`, `fold_test.go`

**Interfaces:**
- Consumes: `Event`, `EventKind` (Task 1).
- Produces: `type State struct { Status Status; Claimant string; Forced bool; DefHash string; ClosedAt time.Time }`; `type Status string` with `Draft, Blocked, Ready, InProgress, Done`; `func Fold(events []Event, defs map[string]Def, g Graph) map[string]State`.

- [ ] **Step 1: Write the failing specs**

Pin the state table from the spec, and these rules specifically:
- a task with a definition but no criteria folds to `Draft`, never to `Ready`;
- the **latest** event per task decides; an earlier `Done` followed by a later `Retracted` folds to the pre-done status;
- a `Forced` event sets `Forced` true on the resulting state and does not clear on a later ordinary event for the same task;
- an event naming a task with no definition is retained and reported, not dropped silently.

- [ ] **Step 2: Run them and watch them fail.**
- [ ] **Step 3: Implement `Fold`.** Ordering is by the event's `At`, ties broken by `ID()` so the fold is total and reproducible.
- [ ] **Step 4: Specs pass.**
- [ ] **Step 5: Commit.** `feat(task): derive task status by folding events`

---

### Task 3: Definitions

**Files:**
- Create: `hack/task/internal/task/def.go`, `def_test.go`
- Create: `docs/tasks/README.md` describing the file format for a human author

**Interfaces:**
- Produces: `type Criterion struct { Text string; Command []string }`; `type Blocker struct { Task string; On GateOp }`; `type GateOp string` with `OpClaim, OpClose`; `type Def struct { ID, Title, Unit string; Criteria []Criterion; Blockers []Blocker; Heading string }`; `func LoadDefs(dir string) (map[string]Def, error)`; `func (d Def) Hash() string`.

- [ ] **Step 1: Write the failing specs**

- a definition with an id and title only loads, with no criteria — this is the `Draft` case and must not be an error;
- a criterion may be prose (`Text`) or executable (`Command`), and a criterion with neither is rejected naming the file;
- `Unit` comes from a field in the definition, **not** from the id prefix — pin this with a `WP-22` definition whose unit is `T`, which exists in the real plans today;
- `Hash()` changes when any criterion changes and not when unrelated whitespace does;
- a duplicate id across two files is an error naming both.

- [ ] **Step 2: Run them and watch them fail.**
- [ ] **Step 3: Implement loading.** One file per task under a directory the CLI takes as a flag, defaulting to `docs/tasks/`. Format is the builder's call between TOML and YAML frontmatter; pick what a human edits most comfortably and say why in `docs/tasks/README.md`.
- [ ] **Step 4: Specs pass.**
- [ ] **Step 5: Commit.** `feat(task): load task definitions`

---

### Task 4: The graph

**Files:**
- Create: `hack/task/internal/task/graph.go`, `graph_test.go`

**Interfaces:**
- Consumes: `Def`, `Blocker`, `GateOp` (Task 3); `State`, `Status` (Task 2).
- Produces: `type Graph struct`; `func BuildGraph(defs map[string]Def) (Graph, error)`; `func (g Graph) Unresolved(task string, op GateOp, st map[string]State) []string`.

- [ ] **Step 1: Write the failing specs**

- a cycle is rejected by `BuildGraph`, and the error **names every task in the loop in order** — a cycle reported as "a cycle exists" is a defect;
- a self-edge is a cycle;
- `on=claim` and `on=close` blockers are independent: a task whose only unresolved blocker is `on=close` is claimable;
- `Unresolved` treats a blocker whose task has **no definition** as unresolved and names it, rather than skipping it;
- a blocker is resolved only when the blocking task's folded status is `Done` — pin that a merged-but-not-done task does **not** resolve it, which is the owner's ruling of 2026-12-08.

- [ ] **Step 2: Run them and watch them fail.**
- [ ] **Step 3: Implement the graph.** Detection at build time, not query time.
- [ ] **Step 4: Specs pass.**
- [ ] **Step 5: Commit.** `feat(task): build the blocker graph and reject cycles`

---

### Task 5: The log on the orphan branch

**Files:**
- Create: `hack/task/internal/task/log.go`, `log_test.go`

**Interfaces:**
- Consumes: `Event`, `Encode`, `Decode` (Task 1).
- Produces: `type Log struct`; `func OpenLog(repo, ref string) (*Log, error)`; `func (l *Log) Read() ([]Event, error)`; `func (l *Log) Append(e Event) error`; `var ErrLostRace`, `var ErrRefMissing`, `var ErrRefDiverged`.

**Decisions this task owns:** whether to drive git through `os/exec` or a library. Requirements that decide it: no working-tree checkout of the ref (agents run in worktrees and `.git/worktrees` is read-only to them in the sandbox), reads must work with no network, and `Append` must be a fast-forward-only update of the ref.

- [ ] **Step 1: Write the failing specs**

Against a temporary repository created per spec:
- `Append` then `Read` returns the event;
- two `Append` calls from logs opened on the same ref both land, because events never collide by name;
- an `Append` whose ref moved underneath it returns `ErrLostRace` and **writes nothing**;
- a missing ref returns `ErrRefMissing` — pin that `Read` does **not** return an empty slice and nil error, which would report every task as waiting;
- a ref whose history is not a descendant of the last-seen tip returns `ErrRefDiverged`;
- an event blob that does not decode is reported with its object id, and the rest of the log still reads.

- [ ] **Step 2: Run them and watch them fail.**
- [ ] **Step 3: Implement the log.** One blob per event, named by its content id, under a tree on the orphan ref.
- [ ] **Step 4: Specs pass.**
- [ ] **Step 5: Commit.** `feat(task): read and append the event log on an orphan ref`

---

### Task 6: Claim, as a transaction

**Files:**
- Create: `hack/task/internal/task/gate.go`, `gate_test.go`

**Interfaces:**
- Consumes: `Fold`, `Graph`, `Log`, `Def`.
- Produces: `func Claim(l *Log, defs map[string]Def, g Graph, task, actor string, force bool, reason string) error`.

**This task fixes the hole the design review found:** content-named events never collide, so compare-and-swap orders pushes without providing mutual exclusion.

- [ ] **Step 1: Write the failing specs**

- claiming a task with **no criteria** is refused, naming the task — the owner's ruling that criteria are required at claim, not close;
- claiming a task with an unresolved `on=claim` blocker is refused, naming the blockers;
- claiming an already-claimed task is refused naming the current claimant;
- **the race:** two `Claim` calls for one task, interleaved so both pass their gate check before either appends, end with exactly one claimant; the loser returns an error and leaves no claim event that `Fold` would honour;
- `force=true` with a reason overrides a refused gate and writes a `Forced` event carrying that reason;
- `force=true` with an **empty** reason is refused — an unexplained override is the thing being prevented.

- [ ] **Step 2: Run them and watch them fail.**
- [ ] **Step 3: Implement `Claim`.** Check the gate, append, then **re-read and verify this claim is the one the fold honours**; if not, retract or abandon its own event and return the error. The verification after the append is the point of the task.
- [ ] **Step 4: Specs pass.**
- [ ] **Step 5: Commit.** `feat(task): claim a task as a transaction, with a recorded override`

---

### Task 7: Close, with evidence

**Files:**
- Modify: `hack/task/internal/task/gate.go`, `gate_test.go`

**Interfaces:**
- Consumes: `Result` (Task 1).
- Produces: `func Close(l *Log, defs map[string]Def, g Graph, task, actor string, results []Result, force bool, reason string) error`.

**Decision this task owns, from the spec:** the tool **records** an executable criterion's result; it does not run long builds itself. On this host every go and make command passes through one host-wide lock and `make check` runs for minutes, and acceptance happens after merge, so a criterion would run against a `main` another change may have broken. A short check may be run directly; the boundary is the builder's, stated in the package doc.

- [ ] **Step 1: Write the failing specs**

- closing with a result whose `ExitCode` is non-zero is refused, naming the criterion;
- closing with fewer results than criteria is refused, naming the uncovered criteria — a close that silently accepts partial coverage is the `Claudia` opt-out defect;
- a prose criterion requires a non-empty `Attested`;
- the written `Done` event carries the definition's `Hash()` at the time of judgment;
- closing while an `on=close` blocker is unresolved is refused;
- `force` behaves as in Task 6, including the empty-reason refusal.

- [ ] **Step 2: Run them and watch them fail.**
- [ ] **Step 3: Implement `Close`.**
- [ ] **Step 4: Specs pass.**
- [ ] **Step 5: Commit.** `feat(task): close a task against its criteria, recording evidence`

---

### Task 8: Retraction

**Files:**
- Modify: `hack/task/internal/task/gate.go`, `gate_test.go`

**Interfaces:**
- Produces: `func Retract(l *Log, task, actor, reason string) error`.

- [ ] **Step 1: Write the failing specs**

- retracting a `Done` task folds it back to its prior status;
- retraction requires a reason;
- **a retraction whose task has dependents already claimed under it succeeds and is reported** — it does not cascade; unwinding another agent's started work is worse than surfacing it. Pin the report's content, since Task 10 consumes it.

- [ ] **Step 2: Run them and watch them fail.**
- [ ] **Step 3: Implement `Retract`.**
- [ ] **Step 4: Specs pass.**
- [ ] **Step 5: Commit.** `feat(task): retract a judgment without cascading`

---

### Task 9: Status, JSON, and the flood bar

**Files:**
- Create: `hack/task/internal/task/status.go`, `status_test.go`

**Interfaces:**
- Produces: `func Render(w io.Writer, defs map[string]Def, st map[string]State, opts RenderOpts) error`; `type RenderOpts struct { JSON bool; Unit string; Bar bool }`.

- [ ] **Step 1: Write the failing specs**

- the bar renders one row per unit plus a total, with the glyphs the existing `phase2_bar.py` uses (`█` done, `▒` in flight, `░` waiting), so the owner's familiar output survives;
- a task whose state is `Forced` is marked in both renderings — an override must be visible where people look, not only in the log;
- `--json` output round-trips through a decoder and contains no derived-but-unexplained field;
- unit totals come from the definitions present, so a unit with no definitions renders as empty rather than being omitted — the current bar silently omits a whole unit today.

- [ ] **Step 2: Run them and watch them fail.**
- [ ] **Step 3: Implement rendering.**
- [ ] **Step 4: Specs pass.**
- [ ] **Step 5: Commit.** `feat(task): render status, JSON and the flood bar`

---

### Task 9b: The DAG as a picture

**Files:**
- Create: `hack/task/internal/task/export.go`, `export_test.go`

**Interfaces:**
- Consumes: `Graph` (Task 4), `Def` (Task 3), `State`/`Status` (Task 2).
- Produces: `type ExportFormat string` with `FormatMermaid, FormatDOT`; `func Export(w io.Writer, defs map[string]Def, st map[string]State, g Graph, f ExportFormat, opts ExportOpts) error`; `type ExportOpts struct { Unit string; Root string; Depth int }`.

**What the picture has to show, and why.** The two edge kinds are the whole
point of the graph: an `on=claim` edge means "cannot start until", an
`on=close` edge means "cannot finish until", and a reader who cannot tell them
apart is looking at the wrong graph. They must be visually distinct — a solid
and a dashed arrow, or equivalent — in both formats.

**Scale is a real constraint, not a nicety.** There are 264 tasks; a single
graph of all of them is unreadable, which is why `--unit` and a
`--task X --depth N` neighbourhood are part of the command rather than a later
nicety.

- [ ] **Step 1: Write the failing specs**

- both formats emit a node per task and an edge per blocker, with `on=claim`
  and `on=close` edges distinguishable — assert the distinguishing token
  appears on the right edges, not merely that two edge styles exist;
- nodes carry their derived status, and a `Forced` state is marked, matching
  Task 9's rule that an override is visible wherever people look;
- `Unit` filters to one unit **and** keeps edges that cross the boundary, with
  the far node marked as external — a filtered graph that silently drops a
  cross-unit dependency misrepresents the thing it is drawn to show, and this
  project's real Order tables cross units constantly;
- `Root` with `Depth` emits only that neighbourhood;
- **output is byte-identical across runs for the same input** — iterate a map
  in the implementation and this fails; sort. A diffable export is one that can
  be committed and reviewed;
- a task id containing characters the format reserves is escaped, and a spec
  pins one: ids here include `-` and could include `.`;
- `Export` on definitions that do not form a DAG returns the cycle error from
  `BuildGraph` rather than emitting a broken graph.

- [ ] **Step 2: Run them and watch them fail.**
- [ ] **Step 3: Implement `Export`.** Two small emitters over one traversal; no
  external rendering dependency — both formats are text, and the tool's job
  ends at emitting it.
- [ ] **Step 4: Specs pass.**
- [ ] **Step 5: Commit.** `feat(task): export the task graph as Mermaid or Graphviz`

---

### Task 10: Reconciliation

**Files:**
- Create: `hack/task/internal/task/reconcile.go`, `reconcile_test.go`

**Interfaces:**
- Produces: `type Finding struct { Task, Kind, Detail string }`; `func Reconcile(defs map[string]Def, st map[string]State, headings []string, prs PRLookup) []Finding`; `type PRLookup interface { MergedFor(task string) ([]int, error) }`.

**This is the piece that must be able to fail.** A board that disagrees with the repository fails the gate like a red test.

- [ ] **Step 1: Write the failing specs**

- a task folded `Done` whose `PRLookup` reports no merged pull request yields a finding;
- a definition claiming a plan heading that does not exist yields a finding naming both — this is the renamed or split task case from Review Focus;
- a plan heading with no definition yields a finding; a definition with **no** heading does **not**, because review findings legitimately become tasks with no plan entry;
- a task closed against a definition hash that no longer matches the current definition yields a finding;
- a `Forced` state yields a finding carrying its reason — forced transitions are surfaced, never passed over;
- a retraction with claimed dependents (Task 8) yields a finding per dependent.

- [ ] **Step 2: Run them and watch them fail.**
- [ ] **Step 3: Implement `Reconcile` and define the binding.** The tool cannot find a task's pull requests without one: branch names only hint (`v14a-versioned-reads`), and this repository's own rule keeps task ids out of code and commit subjects. **The binding is a `Task: <id>` trailer in the pull request body**, repeatable, so one pull request may carry several tasks and one task several pull requests — both happen here. Document it in `docs/tasks/README.md` beside the definition format. `PRLookup` is an interface so the specs use a fake and CI supplies a `gh`-backed one; some tasks ship into `jhoblitt/ceph` and the go-ceph fork, so the lookup needs a token beyond the default `contents: read`, which Task 12 wires.
- [ ] **Step 4: Specs pass.**
- [ ] **Step 5: Commit.** `feat(task): report disagreement between the tracker and the repository`

---

### Task 11: Migration

**Files:**
- Create: `hack/task/internal/task/migrate.go`, `migrate_test.go`

**Interfaces:**
- Consumes: `Finding` (Task 10).
- Produces: `func SeedDefs(planDir string) ([]Def, []Finding, error)`; `func BackfillDone(hand, ledgerDir string) ([]Event, []Finding, error)`.

**What the builder must know going in:** the plans hold **264** `### Task` headings, not the 257 quoted elsewhere. The old hand file has no line at all for 79 of them, including tasks that demonstrably merged, and its 140 "busy" lines cannot all mean in flight under a four-agent cap. **"180 done" is not reconstructible from either existing record.** This task produces a best effort plus an explicit list for a human to adjudicate; it must not invent evidence.

- [ ] **Step 1: Write the failing specs**

- `SeedDefs` produces one definition per heading, with `Heading` set and no criteria — every seeded task starts `Draft`;
- a heading whose id already has a definition is left alone and reported;
- `BackfillDone` writes `Done` events with **no criteria and no evidence**, each marked backfilled in its `Reason`;
- a task the hand file calls done but no ledger line corroborates is **not** backfilled; it is returned as a `Finding` for adjudication;
- ids are parsed for every shape the plans actually use — pin `F10`, `V3b`, `WP-31`, `T-6`, `BC-22`, `CL4`.

- [ ] **Step 2: Run them and watch them fail.**
- [ ] **Step 3: Implement the migration.**
- [ ] **Step 4: Specs pass.**
- [ ] **Step 5: Commit.** `feat(task): seed definitions from the plans and backfill history`

---

### Task 12: CLI, gates and wiring

**Files:**
- Create: `hack/task/main.go`, `hack/task/internal/task/cli.go`, `cli_test.go`
- Modify: `Makefile`, `.github/workflows/` (a reconcile job), `.superpowers/tools/phase2_bar.py` (read the tool), delete `.superpowers/sdd/00-index/phase2-state.txt`

**Interfaces:**
- Consumes: everything above.

- [ ] **Step 1: Write the failing specs**

- subcommands `register`, `claim`, `close`, `retract`, `status`, `graph`, `reconcile`, `migrate`, each with `--json` where it returns data;
- `graph --format mermaid|dot [--unit U] [--task X --depth N]` writes to stdout, so it pipes into a file or a renderer without the tool knowing about either;
- **the exit-code contract:** a refused gate exits `1`; an unknown subcommand or a missing required flag exits `2`; success exits `0` — assert all three, since no surveyed tool documents one and scripts will depend on it;
- `--force` requires `--reason`, at the CLI layer as well as in the gate;
- `status` with a missing ref exits non-zero rather than printing an empty board.

- [ ] **Step 2: Run them and watch them fail.**
- [ ] **Step 3: Implement the CLI**, following `hack/parity`'s cobra shape and its package-doc usage block.
- [ ] **Step 4: Specs pass.**
- [ ] **Step 5: Add `make task`**, a CI job running `reconcile`, and point the flood bar at `task status --bar`; delete the hand file in the same commit so there is never a moment with two records.
- [ ] **Step 6: Run `make check` and confirm green.**
- [ ] **Step 7: Commit.** `feat(task): wire the CLI, the reconcile gate and the flood bar`

---

## Order

| Wave | Tasks | Waits on |
|---|---|---|
| 1 | 1, 3 | nothing |
| 2 | 2, 5 | 1 (and 3, for Fold's defs argument) |
| 3 | 4 | 2, 3 |
| 4 | 6 | 2, 4, 5 |
| 5 | 7, 8, 9, 9b | 6 |
| 6 | 10 | 7, 8, 9 |
| 7 | 11, 12 | 10 |

Tasks 1 and 3 are independent and may run in parallel. Tasks 7, 8 and 9 all
modify `gate.go` or add beside it — 7 and 8 touch the same file and must not
run in parallel; 9 and 9b are independent of both and of each other. Task 11 consumes `Finding` from
Task 10, and Task 12 consumes everything.
</content>
