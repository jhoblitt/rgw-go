# Task state tracking Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development (recommended) or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** One program that owns rgw-go's task state, where recording a transition is how work starts and ships rather than a chore beside it.

**Architecture:** Definitions live in the repository and already exist as the plans' `Depends on:` lines. State is an append-only log of content-addressed events on an orphan `tasks` branch, read and written through git plumbing with no checkout, folded **in log order**. One blocker primitive `{task, on, release}` expresses the dependency rule, acceptance gating, and the merged-versus-done distinction the plans already use. Recording rides on tools that cannot be skipped: `task claim` is how an implementer gets its brief, `ship.sh` writes the binding when it opens a pull request, and `merge_gate.sh` refuses a merge naming no task.

**Implementation language: Go.** A Go command in a Go repository, built from it, following `hack/parity`'s layout — `cmd/pitmaster/main.go` with a package doc carrying usage lines, implementation under `internal/task/`. Go 1.27, cobra for the CLI, Ginkgo v2 and Gomega for every spec, per the repository's `go-conventions` canon. No part of this is a shell script, a Python tool or a skill: the owner runs the same compiled binary from a terminal that the agent runs through Bash.

**Spec:** `docs/superpowers/specs/2026-12-07-task-state-tracking-design.md`


## The tool is its own repository (2026-12-10, owner's decision)

The tool does not live in rgw-go. **Where a task below still assumes it does,
this section governs.**

| What | Where |
|---|---|
| The tool | **`jhoblitt/pitmaster`**, public. Binary `pitmaster`, module `github.com/jhoblitt/pitmaster`, env prefix `PITMASTER_`. Released by semantic-release plus goreleaser. |
| The plugin and skills that drive it | **`jhoblitt/pitmaster-claude`**, public, following the other `*-claude` marketplace repos. |
| rgw-go's task **state** | **A branch in the rgw-go repository**, nothing else. No tool code, no definitions format baked in. |
| rgw-go's task **definitions** | The phase-2 plan files it already has, found and parsed according to a config file in rgw-go. |

### What this changes

- **The state ref is a branch**, not `refs/tasks/log`. A branch is what the
  owner asked for and it is the better choice anyway: a ref outside
  `refs/heads` has unverified ruleset and push-protection coverage, which
  round 6 flagged and nobody confirmed. It is an orphan branch — no commit of
  it shares history with `main` — so it never appears in a diff or a merge.
- **pitmaster is generic; rgw-go's conventions are configuration.** The
  measured dependency grammar, the 263 `Depends on:` lines, the flagging rule
  for a rationale tail naming an id the head does not, and the phase-2 plan
  layout are **not** pitmaster's. pitmaster reads a config file naming where
  definitions live and which grammar reads them; rgw-go's config supplies
  rgw-go's answers. The measurements stay in the design as the thing the
  config has to be able to express, not as the tool's built-in behaviour.
- **Task 3 and Task 4** therefore take a config contract as their seam: a
  definition source and a dependency parser chosen by configuration, with
  rgw-go's grammar as the first implementation and the golden set as its test
  data. The measured counts -- 264 headings, 264 definitions, 36 flagged, 14 unparsed -- remain the acceptance test for that
  implementation.
- **Task 12's CLI** is pitmaster's own `cmd/pitmaster` command tree, which the
  scaffold already provides; it is no longer a `hack/` command in rgw-go.
- **Task 13's check** stays in rgw-go, because that is the repository whose
  pull requests it judges. It invokes a released `pitmaster` rather than
  building one, so rgw-go's CI gains a pinned tool version and no Go build.
- **`make check` for the tool** runs in pitmaster. rgw-go's gates are
  unchanged by any of this.

### What has not changed

Every decision eight rounds of review settled still holds: one writer, a
push-then-read-back log, `Shipped` derived from merged pull requests rather
than asserted, acceptance obligations that are the plan fields a task already
carries, the two obligations checked against committed data, `*` meaning
every other task, and an advisory check until measured compliance justifies
requiring it.

---

## Round 8: the plan after the cuts (2026-12-09, final)

Eight rounds of adversarial review ended with "do not build it as written;
build a smaller version". The design's "Round 8, final" section has the
measurements; this is the task list that survives. **Where a task below
disagrees with this section, this section governs.**

| Task | Status after round 8 |
|---|---|
| 1 Event record | Build. Drop `CriteriaSet` and `Adjudicated` from `EventKind`. |
| 2 Fold | Build. Table total over every (state, kind) pair. |
| 3 Definitions | Build, changed: **acceptance obligations are the plan fields the task already has** (`Specs:`, s3-tests, registry, security review). No criteria artifact, no `task criteria`, no criteria files, no retroactive machinery. |
| 4 Graph | Build. `*` excludes the declarer and every task transitively depending on it; ranges expand before any split. |
| 5 Log | Build. One writer, push fast-forward only, confirmed by read-back. |
| 6 Claim/release/force | Build, **much smaller**: the witness gate and the audit are cut. |
| 7 Close | Build, changed: **one result per plan field**, two of them checked against committed data — an s3-tests test id must be in `test/s3tests/baseline/*.json`, and a registry entry's title must be in the named file. The rest are recorded as stated, with a named actor and no pretence of verification. |
| 8 Retract | Build. |
| 9 Status | Build. Shows the merge commit's `ci` conclusion **as context only, naming the attempt it read** — a conclusion is not stable for a SHA (one run returned failure, failure, success across three attempts under one run id). |
| 9b DAG export | **Deferred.** `dependencies.md` is not an oracle and nothing depends on the export. |
| 10 Reconcile | Build, narrowed: history is a count, not a finding; `none` needs a category checked against changed paths. |
| 11 Migration | Build, and it is still the riskiest task: silent mistakes, append-only log. **It no longer blocks on a human pass** — see below. |
| 12 CLI | Build. Verbs: `register`, `claim`, `release`, `close`, `retract`, `status`, `show`, `sync`, `push`, `check`, `reconcile`, `migrate`. No `criteria`, no `adjudicate`, no `deps --set`. |
| 13 The check | Build **advisory**. Requiring it is a phase-gate decision on measured trailer compliance. |
| 14 Turn enforcement on | **Cut from this plan.** It belongs to the phase gate, with the compliance number in hand. |

**Adoption is no longer a precondition.** The claim gate binds on the **58
clean open dependency lines** from day one; for the other **27**, `claim`
prints the line and does not refuse until one plan pull request rewrites them.

**Three tasks split** (owner's ruling, reading 1): **BC-27**, **BC-26**,
**F22** — six ids in one plan pull request, plus the lines of BC-32, F23 and
F25. C13 is a state question: its row must not claim all of it shipped.

**Day one, measured:** 86 open tasks, 42 startable, 25 blocked plus the phase
gate, 18 shipped awaiting acceptance, 180 closed at adoption, 18 standing
findings.

**Order:** unfreeze `main` (nothing has merged since 2026-12-01 because a
required check cannot start), then Tasks 1 to 5, then 7, 9, 10, 11, 12, 13.

---

## Global Constraints

- **Go 1.27.** cobra for the CLI; Ginkgo v2 + Gomega for specs; `log/slog` if anything logs. Layout mirrors `hack/parity`.
- **`make build` builds `bin/pitmaster`; both the agent and the owner run the binary.** Never `go run`: it takes a slot in the four-slot host-wide build semaphore, so a status read would queue behind a compile.
- **Exit codes are contract and are tested:** `0` success, `1` refused (unmet gate, failed criterion, lost race), `2` usage error.
- **Status is never stored.** A field named `status` or `state` on a task is a defect.
- **The fold orders by log position**, never by an event's self-reported clock.
- No network is required to read state or decide a gate.
- Four agents run at once in separate worktrees of one clone; `.git/worktrees` is read-only to them outside their own worktree, and git can serve a stale view of `.git`.
- The ruleset requires a pull request and green checks to land on `main`.

## What already exists and must be reused, not rebuilt

Verified on `origin/main`. The first draft of this plan rebuilt all three.

- **263 `Depends on:` lines** for 264 headings (F16 has none), and **86 are prose under a strict comma grammar; 47 need a human once rationale prose is ignored, of which only 27 are on open tasks**, not id lists: ranges, pull-request parts, quantifiers, and negation. They are a human shorthand no machine has ever read.
- **`dependencies.md` has no generator**, tracked or untracked; its header's "Generated from" describes a process that no longer exists. It omits 32 tasks and differs from `ready.py`'s parse by 80 edges, so it is not an oracle.
- **`ready.py` is two regexes**, reading only each line's first physical line while 92 wrap, with no notion of merged, ranges, parts or negation. It is an advisory scraper, not a parser, and must not become a gate.

**So the lines are parsed only where they are unambiguous.** Task 3 parses clean id lists, reports every other line as a migration-blocking error — the migration does not finish until every open task's line parses. Task 4 reports a cycle as a migration finding rather than failing every verb, because `main` already holds one (BC-26/BC-27). Task 9b writes the export `dependencies.md` claims to have.

## Review Focus

From the adversarial review of 2026-12-08, whose top finding three reviewers reached independently.

1. **An agent ships work leaving no record** — no claim, no trailer, no close. Every check in the first draft fired on something *written*, so this produced zero findings. It is the 32% case. (Tasks 10, 13.)
2. **A task whose dependency says "X merged" blocked behind X's acceptance**, so a task's own follow-ups cannot be claimed until the task they follow up is finished. (Tasks 3, 4.)
3. **Close reached without a claim**, on a draft with zero criteria satisfied by zero results. (Task 7.)
4. **A force that never lapses** becomes the standard route past a dead agent's claim, adoption, and every merged-edge. (Tasks 6, 10.)
5. **A ref missing, diverged, rewritten or `gc`'d** read as an empty log reports every task waiting, and would be believed. (Task 5.)

---

## File Structure

| File | Responsibility |
|---|---|
| `cmd/pitmaster/main.go` | package doc with usage lines; delegates to `internal/task` |
| `internal/task/event.go` | the event record, canonical encoding, content id, `Result` |
| `internal/task/fold.go` | events to derived state, in log order |
| `internal/task/def.go` | definitions: the plans' `Depends on:` lines plus criteria files |
| `internal/task/graph.go` | blockers, release conditions, cycle detection |
| `internal/task/log.go` | the orphan ref: read, append-at-tip, integrity |
| `internal/task/gate.go` | claim, release, close, retract, the lapsing force |
| `internal/task/status.go` | status, JSON, the flood bar |
| `internal/task/export.go` | the graph as Mermaid or Graphviz |
| `internal/task/reconcile.go` | contradiction **and omission** |
| `internal/task/migrate.go` | seed from the plans; backfill what is corroborated |
| `internal/task/cli.go` | cobra wiring and the exit-code contract |

---

### Task 1: The event record and its content id

**Files:** Create `event.go`, `event_test.go`, `task_suite_test.go`

**Interfaces:** Produces `type Event struct` with `Task, Kind, Actor, Reason, DefHash, Overrides, Parent string` — **`Actor` is provenance, not identity**: the authenticated login where one exists, plus a free-form session label. It is a constant in this project — one login across all 702 non-Dependabot pull requests, and no credential at all inside the sandbox — so **no gate may depend on two actors differing** and `Evidence []Result`, where `Parent` is the log tip the event was appended at, so two otherwise identical events do not hash to one id and coalesce; `EventKind` constants `Registered, CriteriaSet, Claimed, Shipped, Done, Released, Retracted, Forced, ClosedAtAdoption`; `type Result struct { Criterion int; Command []string; ExitCode int; Tail, Attested, Tree string }`; `func (e Event) ID() string`; `Encode`/`Decode`. Every event carries a **schema version**; a binary meeting a newer version refuses with a message naming `make build`, because four worktrees build at different times and a silently-misread log is worse than a refusal.

- [ ] **Step 1: Specs** — **a log containing a newer schema version is refused, naming the rebuild command**; **two events identical but for `Parent` have different ids**, so a repeated intentional action is not silently coalesced; identical content yields one id; any field change changes it; `Decode(Encode(e))` round-trips including empty `Evidence`; encoding 100 times yields one id, so no map iteration reaches the bytes.
- [ ] **Step 2: Watch them fail.**
- [ ] **Step 3: Implement.** `Overrides` names the refusal a `Forced` event overrides, so Task 6 can lapse it. `Result.Tree` records the tree an executable criterion ran against; evidence naming no tree is unfalsifiable.
- [ ] **Step 4: Specs pass.**
- [ ] **Step 5: Commit** `feat(task): add the content-addressed event record`

---

### Task 2: The fold, in log order

The fold's table is **total over every (state, kind) pair**, written out rather than implied, including the pairs that look impossible: `Shipped` after `Done` (a follow-up merging after acceptance — recorded, state unchanged), `Claimed` after `Shipped` (the acceptance path), `Claimed` after `Done`, and a second `Done`. An unlisted pair is a bug, not a default.

**Files:** Create `fold.go`, `fold_test.go`

**Interfaces:** Consumes `Event` (1). Produces `type Status string` — `Draft, Blocked, Ready, InProgress, Shipped, Done`; `type State struct { Status Status; Claimant, ForcedOver, DefHash string; Forced bool }`; `func Fold([]Event) map[string]State`.

**`Shipped` is a distinct state.** Without it a forgotten close reads `InProgress`, identical to live work, and the drift the tool exists to show is invisible.

- [ ] **Step 1: Specs** — the state table; **order is the log's** — pin it by folding events whose log order contradicts any field they carry, and assert log order wins; `Retracted` returns a task to its prior status; `Forced` sets `ForcedOver` and does not clear on a later ordinary event; an event for an unknown task is retained and reported, not dropped.
- [ ] **Step 2: Watch them fail.**
- [ ] **Step 3: Implement `Fold`.**
- [ ] **Step 4: Specs pass.**
- [ ] **Step 5: Commit** `feat(task): derive status by folding the log in order`

---

### Task 3: Definitions, from the lines that already exist

**Files:** Create `def.go`, `def_test.go`, `docs/tasks/README.md`

**Interfaces:** Produces `type Release string` — `ReleaseMerged, ReleaseDone`; `type GateOp string` — `OpClaim, OpClose`; `type Blocker struct { Task string; On GateOp; Rel Release }`; `type Criterion struct { Text string; Command []string }`; `type Def struct { ID, Title, Unit, Heading string; Criteria []Criterion; Blockers []Blocker }`; `func LoadDefs(repo, ref, planDir, critDir string) (map[string]Def, []Finding, error)`; `func (d Def) Hash() string`.

**Dependencies are parsed from the plans, not re-authored.** Criteria live in their own small files so adding them never rewrites a plan.

- [ ] **Step 1: Specs** — `Depends on: S1, V0.` yields blockers with `Rel=ReleaseDone`; `Depends on: V32 merged.` yields `Rel=ReleaseMerged`; `nothing` yields none; a prerequisite naming an unknown id becomes a `Finding`, not an error; `Unit` comes from the definition, **not** the id prefix — pin `WP-22` in the `T` unit file, which is real today; a task with no criteria file loads and is `Draft`; `Hash()` covers criteria and blockers and ignores whitespace. **A `merged` release opens only when every pull request the task names is merged**, or a task shipping in parts releases its dependents on part one while the behaviour they need is in part two. **the 18 backfilled ships have no criteria, because none existed when they merged: accepting one writes its criteria at acceptance time, marked retroactive in the event and reported as such, so a retroactive acceptance is never indistinguishable from one planned in advance.** **`Claimed` on a `Shipped` task is the acceptance path of all 18 backfilled ships and 19 of the 41 startable tasks depend on it: it is legal and recorded.**
- [ ] **Step 2: Watch them fail.**
- [ ] **Step 3: Implement.** Definitions are read **from `ref` through git**, never from the working tree: worktrees run 9 to 183 commits behind `origin/main`, so a filesystem read decides against a stale graph. **The grammar is the design's "The dependency grammar, measured" section, including its safety rule**: rationale prose after the ids is ignored, *unless the discarded tail names an id the head does not*, in which case the line is flagged — 35 real lines would otherwise silently lose an edge. **Committing the golden set is this task's deliverable, not a property it already has**: the parser prints the clean, flagged and unparseable sets, those become test data, and a change in them fails the test. Measured against rgw-go with the committed config: 264 headings, 264 definitions, 0 lost, 36 flagged, 14 unparsed. Read `ready.py` to see what it accepts, and do not port it: it reads one physical line of each, and 92 wrap.
- [ ] **Step 4: Specs pass.**
- [ ] **Step 5: Commit** `feat(task): load definitions from the plans' dependency lines`

---

### Task 4: The graph

**Files:** Create `graph.go`, `graph_test.go`

**Interfaces:** Consumes `Def`, `Blocker`, `Release`, `GateOp` (3); `State`, `Status` (2). Produces `func BuildGraph(map[string]Def) (Graph, error)`; `func (g Graph) Unresolved(task string, op GateOp, st map[string]State) []string`.

- [ ] **Step 1: Specs** — **`*` expands to every task except the one declaring it**, so the phase gate cannot depend on itself; **a range is expanded to explicit ids before any task splits**, since `BC-23 to BC-26` means nothing once an endpoint becomes two tasks; a cycle is **reported as a finding naming every task in the loop in order, not an error** — `main` holds BC-26/BC-27 today, so a build that fails on a cycle fails every verb on arrival; a self-edge is a cycle; a mixed `claim`/`close` cycle is still a cycle; `on=claim` and `on=close` are independent; **`ReleaseMerged` resolves at `Shipped` or `Done`, `ReleaseDone` only at `Done`** — pin the real case: V37 depends on "V32 merged" and is claimable once V32 ships, before V32's acceptance; a blocker whose task has no definition is unresolved and named.
- [ ] **Step 2: Watch them fail.**
- [ ] **Step 3: Implement.** Detection at build time, not query time.
- [ ] **Step 4: Specs pass.**
- [ ] **Step 5: Commit** `feat(task): build the blocker graph with release conditions`

---

### Task 5: The log on the orphan ref

**Files:** Create `log.go`, `log_test.go`

**Interfaces:** Consumes `Event` (1). Produces `func OpenLog(repo, ref string) (*Log, error)` — the ref is **local**; all worktrees share one `.git`, so local compare-and-swap is mutual exclusion across every agent, with no network; `(*Log).Read() ([]Event, error)`; `(*Log).Tip() string`; `(*Log).AppendAt(tip string, e Event) error`; `(*Log).Push() error` and `(*Log).PushStatus() (local, remote string, err error)` — **every verb that appends calls `Push` as its last act and prints the failure without re-running itself**: the append already landed, `Parent` is in the content hash, so re-running the verb mints a second event. **A lost push response is three states, not a failure**: the remote may hold the event, may be at its parent, or may already be ahead because another worker published. So the push is **fast-forward only and confirmed by reading back** — a fetched remote that contains the local tip's commit is the receipt, which makes a retry safe in all three. A push that cannot fast-forward is the one real error: it exits non-zero with a distinct code and "log diverged from the remote"; **`task push` is the repair verb**, idempotent, and `task status` prints the remote's lag so a stale copy is visible rather than assumed. Events are published to a public repository, so a `Reason` carries no detail that would not go in a commit message; `ErrLostRace`, `ErrRefMissing`, `ErrRefDiverged`.

**`AppendAt` takes the tip the caller's gate decision was made against.** That is what makes compare-and-swap the mutual exclusion rather than a patch over it.

- [ ] **Step 1: Specs** — **`InitLog` creates the ref on a clone that has none**, so a fresh checkout has a write path and `ErrRefMissing` is a diagnosis rather than a dead end; append then read; two appends from one tip: the second gets `ErrLostRace` and **writes nothing**; a missing ref gives `ErrRefMissing`, **never an empty slice and a nil error**; a ref whose history does not descend from `tip` gives `ErrRefDiverged`; an undecodable blob is reported with its object id and the rest still reads; reads need no network and work from a linked worktree.
- [ ] **Step 2: Watch them fail.**
- [ ] **Step 3: Implement.** One blob per event. Decide `os/exec` versus a library against the linked-worktree and stale-`.git` constraints; state the choice in the package doc.
- [ ] **Step 4: Specs pass.**
- [ ] **Step 5: Commit** `feat(task): read and append the event log on an orphan ref`

---

### Task 6: Claim, release, and a force that lapses

**Files:** Create `gate.go`, `gate_test.go`

**Interfaces:** Produces `func Claim(...) (brief string, err error)`; `func Release(...) error`; `func SetCriteria(l *Log, task string, cs []Criterion, actor string) error`.

**Claiming is enforced by the required check, not by withholding the brief** — the brief is plan text anyone can read, so withholding it was theatre. `Claim` prints criteria, blockers and the plan excerpt as a convenience.

> **CUT (round 8).** There is no criteria artifact and no `CriteriaSet`
> event. A task's acceptance obligations are the plan fields it already
> carries (`Specs:`, s3-tests, registry, security review), written in a plan
> pull request that is already merged. All 85 open tasks have them today;
> authoring a second set meant retyping 85 of them. The steps below are
> superseded by the task table at the top of this plan.

- [ ] **Step 1: Specs** — **`SetCriteria` writes a `CriteriaSet` event and needs no pull request**, so stating what finished means costs one command. **That convenience is also the cheapest fabrication in the design, and the close gate is what closes it**: on a task whose dependencies are `nothing`, one vacuous criterion set and attested by the same actor in the same minute is a complete false `Done` with no force and no finding. So **at least one criterion per task must close on a WITNESSED result** — a CI run id and conclusion that `sync` fetches from GitHub against the merge commit, which is the only input in this system the closer cannot type; **a typed exit code is recorded as unwitnessed and satisfies nothing**, because the tool does not run the command and never did, and **a task closed with no witnessed result is listed by name in `status --audit` and by `reconcile`, permanently** — self-authorship is the predicate, not attestation: auditing attestations catches the honest shape and misses the dishonest one, since a claimant can pick a criterion a real command satisfies trivially ("the checkout exists") and close with evidence that proves nothing. Criteria that came from the definition file in a reviewed pull request are clean — the record does not hide that a human vouched instead of a command. An attestation stays legal, because some criteria genuinely are judgments; it is never invisible; the claim gate is satisfied by criteria from the event log **or** from the definition file, whichever exists, and prefers the file when both do; claiming with no criteria from either source is refused naming the task; with an unresolved `on=claim` blocker, refused naming it; an already-claimed task refused naming the claimant; **the gate is evaluated at a tip and `AppendAt` uses that tip, so of two interleaved claims exactly one lands and the loser gets `ErrLostRace` with no event written**; `Release` frees a claim, so a dead agent is not a reason to force; a force requires a reason **and** names the refusal it overrides, and **the named refusal must be one the gate actually raised in that call** — a force citing a refusal that never held is refused, or lapsing is vacuous; `State` keeps **every** unlapsed override, not the most recent, so a second force cannot erase the record of the first; **a force lapses** — once the named refusal no longer holds, reconcile stops reporting it.
- [ ] **Step 2: Watch them fail.**
- [ ] **Step 3: Implement.**
- [ ] **Step 4: Specs pass.**
- [ ] **Step 5: Commit** `feat(task): claim returns the brief, release frees a claim, force lapses`

---

### Task 7: Close, against a live claim

**Files:** Modify `gate.go`, `gate_test.go`

**Interfaces:** Consumes `Result` (1). Produces `func Close(...) error`.

- [ ] **Step 1: Specs** — **close accepts the claimant or the controller**, since the only sanctioned handoff has the implementer claim and the controller close, and refusing every other closer makes that handoff illegal; a close by neither is refused, so a draft with zero criteria is not closable by zero results; fewer results than criteria is refused naming the uncovered ones; a non-zero `ExitCode` is refused naming the criterion; a prose criterion needs a non-empty `Attested`; a `Result` carrying a `Command` and no `Tree` is refused; **each criterion is covered exactly once** — two results for criterion 1 and none for criterion 2 is refused, which the count check alone admits; a `Result` carries **the tree the command ran against, read locally from `git rev-parse HEAD^{tree}`** — not the tree the pull request eventually lands, which is unknowable before merge and changes under a rebase; **the tree is recorded, never verified**: `git merge-base --is-ancestor` over tree objects does not answer this question at all (checked on this checkout), and 38% of merges land a tree differing from the head's. It is provenance for a human reading the log, and the plan claims nothing more for it; the `Done` event pins the **criteria content** the claim saw, not the whole definition — pinning the definition hash refuses a close for the very thing the design asks, since review of criteria carried in the task's own pull request changes that hash between claim and close; **the list that binds is the one the claim saw**, and a close whose criteria text differs from it is reported with both texts side by side — no program can tell reworded from weakened, so the tool shows the difference and never adjudicates it; an unresolved `on=close` blocker refuses.
- [ ] **Step 2: Watch them fail.**
- [ ] **Step 3: Implement.** The tool records an executable criterion's result; it does not run multi-minute builds, which queue behind one host-wide lock and would run against a `main` another change may have broken.
- [ ] **Step 4: Specs pass.**
- [ ] **Step 5: Commit** `feat(task): close against a live claim, recording evidence and its tree`

---

### Task 8: Retraction

**Files:** Modify `gate.go`, `gate_test.go`

**Interfaces:** Produces `func Retract(...) error`.

- [ ] **Step 1: Specs** — retracting `Done` folds back to the prior status; a reason is required; **a retraction whose dependents already claimed succeeds and reports them** rather than cascading; pin the report's shape, which Task 10 consumes.
- [ ] **Step 2: Watch them fail.** **Step 3: Implement.** **Step 4: Specs pass.**
- [ ] **Step 5: Commit** `feat(task): retract a judgment without cascading`

---

### Task 9: Status, JSON, the flood bar

**Files:** Create `status.go`, `status_test.go`

**Interfaces:** Produces `func Render(io.Writer, map[string]Def, map[string]State, RenderOpts) error`.

- [ ] **Step 1: Specs** — the bar keeps `phase2_bar.py`'s glyphs (`█ ▒ ░`) so the owner's familiar output survives; **`Shipped` is distinct from `InProgress` in both renderings**, because a forgotten close is the thing being surfaced; a `Forced` state is marked; `--json` round-trips; a unit with no definitions renders empty rather than being omitted, which the current bar does today.
- [ ] **Step 2: Watch them fail.** **Step 3: Implement.** **Step 4: Specs pass.**
- [ ] **Step 5: Commit** `feat(task): render status, JSON and the flood bar`

---

### Task 9b (DEFERRED — round 8): The graph as a picture, replacing the existing generator

**Files:** Create `export.go`, `export_test.go`

**Interfaces:** Produces `func Export(io.Writer, map[string]Def, map[string]State, Graph, ExportFormat, ExportOpts) error`.

**This replaces `dependencies.md`'s generator.** Read that file's header first: it already draws cross-unit prerequisites as dashed boxes and links each node to its task. Those conventions are kept.

- [ ] **Step 1: Specs** — Mermaid and DOT; `on=claim` and `on=close` edges visually distinct, asserted by the token appearing on the right edge; `ReleaseMerged` edges distinguishable from `ReleaseDone`; nodes carry derived status and mark `Forced`; `--unit` keeps cross-boundary edges with the far node marked external; `--task X --depth N` emits a neighbourhood; **byte-identical across runs** — sort, never iterate a map; ids containing format-reserved characters are escaped; a non-DAG returns `BuildGraph`'s cycle error rather than emitting a broken graph.
- [ ] **Step 2: Watch them fail.** **Step 3: Implement.** **Step 4: Specs pass.**
- [ ] **Step 5: Commit** `feat(task): export the task graph, replacing the dependencies generator`

---

### Task 10: Reconciliation, including omission

**Files:** Create `reconcile.go`, `reconcile_test.go`

**Interfaces:** Produces `func ParseTrailer(body string) ([]string, []string, error)` — the task ids and the `none` categories a pull-request body names; `func Sync(l *Log, prs PRLookup, since string) ([]Event, error)` — idempotent, derives `Shipped` from merged pull requests carrying a trailer, and is the only writer of that kind. **A pull request is identified as `owner/repo#number`, never a bare integer**: work lands in `jhoblitt/ceph` (54) and the go-ceph fork (17) as well as here, and bare numbers collide across all three. **`sync` reads the body as it stood at merge**, not as it stands now, or editing a merged pull request's body retroactively mints a shipment; **`sync` runs on a timer and on a merge notification**, and `status` prints its last-run age, because a board whose freshness is invisible is trusted exactly when it is wrong. **Nothing un-ships**: a `Shipped` for a pull request later reverted stays, and the revert's own pull request is the next event; `type Severity int`; `type Finding struct { Task, Kind, Detail string; Severity Severity }`; `func Reconcile(...) []Finding`; `type PRLookup interface { MergedFor(task string) ([]int, error); MergedWithoutTask() ([]int, error) }`.

**`MergedWithoutTask` is the finding the first draft lacked.** Every other check fires on something written; this one fires on nothing being written, which is the 32% case.

- [ ] **Step 1: Specs** — **a merged pull request naming no task yields a finding**; **a task whose criteria exist only as an event and never reached its definition file yields a finding**, so the deferred review is not a skipped one, and a task closed against event-only criteria yields one at error severity; a `Shipped` task whose pull requests merged with no close yields one; a `Done` task whose lookup reports no merged pull request yields one; a definition claiming a non-existent heading yields one naming both; a heading with no definition yields one, a definition with no heading does **not**; a closed task whose definition hash changed yields one; **an unlapsed `Forced` yields one carrying its reason**; a retraction with claimed dependents yields one per dependent; **a backfilled `Done` is exempt from the merged-pull-request finding** and reported under its own kind, since it predates the trailer and would otherwise make the check red on the day it lands; **reconcile exits non-zero if it loaded no definitions or no headings at all**, because finding nothing to check is not finding nothing wrong; **`reconcile` exits non-zero when any finding is at or above error severity** — pin that exit code, since a check that cannot fail is this project's recurring defect.
- [ ] **Step 2: Watch them fail.** **Step 3: Implement.** `PRLookup` is an interface: specs use a fake, CI a `gh`-backed one. Some tasks ship into `jhoblitt/ceph` and the go-ceph fork, so the lookup needs a token beyond `contents: read` — Task 13 wires it.
- [ ] **Step 4: Specs pass.**
- [ ] **Step 5: Commit** `feat(task): reconcile contradiction and omission`

---

### Task 11: Migration, honestly

**Files:** Create `migrate.go`, `migrate_test.go`

**Interfaces:** Consumes `Finding` (10). Produces `func SeedDefs(planDir string) ([]Def, []Finding, error)`; `func Backfill(hand, ledgerDir string) ([]Event, []Finding, error)`. There is no `Adjudicate`: it was the cheapest dishonest path in the design — one ungated command that marks a task done — and the design deleted it.

**Verified counts.** 264 headings. The hand file marks 180 done; **57 are corroborated by a ledger line**; **79 ids have no record at all**. "180 done" is not reconstructible, so this writes what is defensible and lists the rest.

- [ ] **Step 1: Specs** — `SeedDefs` emits one definition per heading with its parsed blockers and no criteria, so every seeded task is `Draft`; an id that already has a definition is left alone and reported; **the migration's debt is paid once, in review, before the tool runs** — a committed **18-row table of task to pull request** read by `sync` once, **each row carrying the merge commit and the branch name so a reviewer has something independent to check** — a row asserting only "task X shipped in pull request N" is unreviewable, and a wrong row cannot be undone in an append-only log, since no pull request body has ever carried a trailer and `sync` would otherwise recover 0 of 18; and **a reviewed pass over the 47 flagged dependency lines** — measured, not estimated: pitmaster's own parser, run against these files with the committed config, loads a definition for **all 264** headings and loses none; **36** declarations are flagged because the rationale names an id the head does not (mechanical: confirm it is or is not a prerequisite) and **14** are unparsed. An earlier count of 216/35/12 came from a throwaway script rather than from the parser and is superseded. The 12 put to the owner are **settled** (design, "The owner's rulings on the twelve"): a blocker never names a part, so **open** multi-pull-request tasks split while a closed task keeps its id for ever (most of the ten named are already done; splitting them would break `ClosedAtAdoption`, the hand records, `ready.py`'s keys, `dependencies.md`'s anchors and the registries attributing work to them), and **every range is expanded to explicit ids before any split**, since `BC-23 to BC-26` means nothing once an endpoint becomes two tasks — which resolves BC-26/BC-27 as BC-27a to BC-26 to BC-27b rather than deadlocking it; `*` means every task, for the phase gate, while V15b's positional "every task above" is rejected for an explicit list; and the schedule harness becomes a registered **closed** task: it merged in `#727` on 2026-11-30, so this imports a historical fact and T-9 and T-10 are not blocked at all. Closed tasks' lines are never parsed. **`Backfill` writes one `ClosedAtAdoption` event covering all 179 hand-done tasks**, never reported, because closing 57 and leaving 122 in a different state is what made the bar read 57-of-264 and listed 31 finished tasks as startable. There is no `Adjudicated` kind, no "unrecorded" kind and no unparsed-line block. **History is a count on the bar, never a finding**, so day one carries 0 standing findings instead of 345; the 79 unrecorded ids are a distinct finding kind; ids parse for every real shape — pin `F10`, `V3b`, `WP-31`, `T-6`, `BC-22`, `CL4`.
- [ ] **Step 2: Watch them fail.** **Step 3: Implement.** **Step 4: Specs pass.**
- [ ] **Step 5: Commit** `feat(task): seed definitions and backfill only what is corroborated`

---

### Task 12: The CLI

**Files:** Create `main.go`, `cli.go`, `cli_test.go`

- [ ] **Step 1: Specs** — subcommands `register`, `criteria`, `claim`, `release`, `close`, `retract`, `status`, `graph`, `show`, `sync`, `push`, `check`, `reconcile`, `migrate`; `show <id>` prints a task's criteria, blockers and plan excerpt read-only, so a re-dispatched implementer is never locked out of its brief; **`register` takes an id and a title and nothing else and writes no file**, so capture costs one command and never a pull request; `graph --format mermaid|dot [--unit U] [--task X --depth N]` writes to stdout; **the exit-code contract asserted on all three paths** — refused `1`, usage `2`, success `0`; `--force` requires `--reason` and `--overrides` at the CLI layer as well as in the gate; `status` on a missing ref exits non-zero rather than printing an empty board.
- [ ] **Step 2: Watch them fail.** **Step 3: Implement**, following `hack/parity`'s cobra shape and package-doc usage block.
- [ ] **Step 4: Specs pass.**
- [ ] **Step 5: Commit** `feat(task): wire the CLI and the exit-code contract`

---

### Task 13: Put recording where GitHub enforces it

**Files:** Create `.github/workflows/tasks.yml`; create `internal/task/trailer.go`, `trailer_test.go`; modify `Makefile`; retire `phase2-state.txt`; point `phase2_bar.py` and `ready.py` at the tool.

**A required check is the strongest lever here, and it is weaker than it sounds.** Measured 2026-12-09: every `pull_request_target` run of `ledgers.yml` since 12-05 ends in `startup_failure`, nothing has merged since 12-01, and pull request #734 satisfied the required context with **its own copy of the workflow** — a required context is a string, and a branch that edits the workflow supplies it. So the check catches forgetting, not evasion, and `task reconcile` therefore **also runs on `main` after merge**, where a branch cannot have edited what judges it.

**This task is why the design was rewritten, and the first rework put it in the wrong place.** `.superpowers/` has **zero tracked files**, so welding the path to `ship.sh` and `merge_gate.sh` would have put the critical path where no commit, pull request or review can see it — and an agent can run `gh pr create` itself regardless, as the 2026-12-07 pull requests did. The only unskippable thing here is a **required status check**, because the ruleset refuses a merge without one.

- [ ] **Step 1: Specs** — **the claim gate binds on a task whose own dependency line parses — the 58 clean open lines on day one — and for the 27 flagged ones `claim` prints the line and does not refuse**, so adoption is not a precondition and no plan pull request gates the tool's first use; **the pull-request check tests only that pull request** — names a task, the task exists, the task is claimed, **and the claim is live for that task with its blockers released**, since "has a `Claimed` event" is satisfied by naming any shipped or finished task and would make starting a blocked task free — and **does not run the repository-wide reconciliation**, which as a required check would make every merge depend on every unrelated finding; **the check fails a pull request whose named task has no `Claimed` event**, which is what actually enforces claiming — withholding the brief did not, since the brief is plan text anyone can read; `ParseTrailer(body string) ([]string, error)` reads every `Task: <id>` line, accepts **several** (4 merged pull requests carried two tasks, and 24 tasks took two or more), and accepts `none` **with a category** — plan, registry, process, dependency, or `other` with a one-line reason, since four categories fit only about two thirds of the honest cases and a forced-fit category is worse than a stated reason — since a bare `none` is the one-call fix for any red check and therefore the predicted bypass; **reconcile lists the `none` pull requests that touched non-test product code**, about three a week, which is a list a human can read; the check **fails a pull request whose body names no task at all**, so `Task: none` is a recorded answer rather than an omission — 248 of 460 pull requests since phase 2 began are plan, registry, process or dependency work, and a scheme with no answer for them is bypassed on day one; **`MergedWithoutTask` applies only to pull requests merged after a pinned adoption event**, the log's first, or it reports all 717 merged pull requests on day one and gets switched off; **CI never writes the log** — it reads a copy fetched from the desktop's pushed ref, because two writers with no sync was this round's lead finding: the claim would live on the desktop where the check cannot see it, and `Shipped` would live in CI where no gate reads it. Instead **`task sync` derives `Shipped` on the desktop from GitHub's merged pull requests**, idempotently, which also recovers the 18 tasks that merged between 11-28 and 12-01 and every pull request CI missed; so `Shipped` means merged and not "a draft was opened", which in the first rework released dependents a median of 31 minutes and at worst 146 hours early and had no reverse edge for a pull request closed unmerged; `make build` builds `bin/pitmaster`; the workflow also runs `task reconcile` and fails on error-severity findings.
- [ ] **Step 2: Watch them fail.**
- [ ] **Step 3: Implement.** Resolve the handoff the brief rules create: `impl-brief-common.md` forbids implementers to push, so the implementer claims and the controller ships and closes. Both are recorded actors, the check requires the `Claimed` event rather than caring which actor shipped, and **`close` accepts the controller as well as the claimant** — Task 7 refusing any closer but the claimant makes the only sanctioned handoff illegal. The closer is recorded, and a close by neither is refused. The workflow follows `ledgers.yml`, including its `pull_request_target` trigger and `edited` type so a trailer added after opening re-runs it. Point the flood bar and `ready.py` at `task status --json`. `.superpowers/` is untracked, so retiring the hand file is a filesystem step rather than part of a commit, and `ship.sh` keeps a convenience `--task` flag but **no enforcement role** — nothing may depend on an agent choosing to use it.
- [ ] **Step 4:** The pull-request check **reads only**. `task sync` and `task reconcile` run **on the desktop** — on a timer and after a merge notification — never in the workflow: putting them in CI is the two-writer split again, and this plan said both things in one task. Dependabot's 32 pull requests cannot write a trailer, so the check treats a Dependabot author as `none: dependency` automatically. **the check lints the dependency lines of any pull request touching a plan file** — 37 of the 78 lines added since 2026-11-16 are prose, so a one-time cleanup with no lint decays at roughly the rate it was cleaned; a new or edited line that does not parse, names an unknown id, or closes a cycle fails the check, which is the only thing that keeps the migration from being re-paid every month. **A follow-up pull request naming a backfilled task must pass**: `Shipped`/`Done` satisfies the claim test as well as `Claimed` does, or honesty fails the check where `Task: none` passes it.
- [ ] **Step 5:** Run `make check`; confirm green.
- [ ] **Step 6: Commit** `feat(task): make shipping and merging record task state`

---

## Order

| Wave | Tasks | Waits on |
|---|---|---|
| 1 | 1, 3 | nothing |
| 2 | 2, 5 | 1 |
| 3 | 4 | 2, 3 |
| 4 | 6 | 2, 4, 5 |
| 5 | 7, 8 | 6 |
| 6 | 9, 9b | 4, 7, 8 |
| 7 | 10 | 8, 9 |
| 8 | 11, 12 | 10 |
| 9 | 13 | 12 |

Tasks 1 and 3 are independent. Tasks 7 and 8 both modify `gate.go` and must not run in parallel. Tasks 9 and 9b are independent of each other. Task 13 is last because it binds the finished tool into the tools that cannot be skipped.

---

## Task 14: turn enforcement on — CUT (round 8)

> **Cut from this plan.** Requiring the check is a phase-gate decision taken
> on measured trailer compliance, not a task here. The entry condition below
> was also written against counts the owner's rulings changed.

**Why this is a task and not a sentence.** Every earlier round moved
enforcement somewhere better and left *switching it on* as a clause. A check
that is not in the branch ruleset's required contexts is advisory, and the
plan's own words — "a separate ruleset change" — name no owner, no entry
condition and no test. Until this task runs, a pull request with no trailer
merges exactly as before, which is the status quo the whole design exists to
end.

**Files:** `docs/superpowers/plans/2026-10-13-phase-2/` (the grammar rewrite),
the branch ruleset (via `gh api`), `docs/porting-process.md`.

**Interfaces:** Consumes Task 11's migration and Task 13's check.

- [ ] **Step 1: The entry condition, observable before the switch.**
  **positive assertions, printed and checked, not the absence of an error** —
  an exit code means "no error-severity finding" and an empty board satisfies
  that most easily. `task status --audit` prints: 264 tasks known, 179 closed
  at adoption, 18 shipped awaiting acceptance, every open task's dependency
  line parsing, and **the standing-finding count the rulings actually produce, which is 18 by design and not 0** — an entry condition written against numbers a later ruling changed stops the task on its first run. Each is a number someone reads. If any is
  wrong, this task stops.
- [ ] **Step 2: A negative test, before the ruleset changes.** Open a pull
  request with no `Task:` trailer and confirm the check **fails** it; open one
  naming a task with no claim and confirm the same. A check nobody has watched
  fail is not known to work: `ledgers` reported `success` while failing to
  start on nine runs.
- [ ] **Step 3: Add `tasks` to the required contexts** with `gh api`, naming
  the context string exactly as the workflow reports it.
- [ ] **Step 4: Confirm a trailerless pull request is now blocked from
  merging**, not merely red, and that one with a trailer merges.
- [ ] **Step 5: Record it** in `docs/porting-process.md` as the entry that
  closes PP-9, with the date and the measured compliance before and after.
- [ ] **Step 6: Commit** `feat(task): require the task check on main`
