# Task state tracking design

## Intent

rgw-go's phase 2 has 257 planned tasks. Their state is recorded twice: in
per-unit SDD ledgers, as `- Task F10: MERGED #283` lines the controller writes
from memory, and in `.superpowers/sdd/00-index/phase2-state.txt`, a file
maintained by hand. On 2026-12-07 the owner asked for the progress bar and it
read 173/257 — nine days stale, because the hand file had not been touched
since 2026-11-28 while twenty-eight pull requests merged.

The structured record covers **57 of 180 completed tasks: 32% compliance.** The
mechanical cause is that `.superpowers/tools/ledger_append.py` appends
`"- " + line` with no validation — no id check, no state enum — so the grammar
exists only in an agent's memory, and memory does not survive compaction. This
was already filed as **PP-9, "the progress ledger has an implicit grammar"**,
rated Minor and carried unfixed, with a recorded recurrence. The severity was
misjudged: a grammar only an un-compacted agent remembers degrades to about a
third.

This replaces both records with one, owned by a program.

## Why not derive state from merged pull requests

The obvious automation is wrong, and this project has three counter-examples
from a single week:

- F41's deadline fix merged; its specs were still flaky, and two more pull
  requests followed.
- WP-36 merged without the s3-tests test PP-19 requires.
- V32 merged with a reproduced data leak, recorded as a follow-up task.

Under derived completion all three would have flipped to done on merge. **A
merged pull request means shipped, not finished.** Completion is a judgment
against written criteria, made deliberately, and it is the one fact no
automation can supply. (Prior art agrees: of every agent task tracker surveyed,
none auto-completes from a merged pull request, and none offers it.)

## Goals

- One source of truth for task state, with no second record to reconcile.
- Status is computed, never hand-calculated and never hand-maintained.
- Every task carries a description and acceptance criteria, written before the
  work.
- A task becomes done only when an agent checks it against those criteria and
  records the check, with evidence of what was checked.
- Tasks form a directed acyclic graph; cycles are refused when written.
- A task cannot be started while any task it depends on is unfinished. This is
  enforced by the program, not by instructions.
- The owner runs the same tool, from a terminal, without the agent's help and
  without Claude Code.

## Non-goals

- Replacing the plans. Plans stay the authored source of what a task *is*;
  this tracks *where each task stands*.
- A web interface, a daemon, or a server. The owner is at a terminal.
- Time tracking, estimates, burndown, assignees beyond a single claimant.
- Semantic checking of acceptance criteria. No program judges whether prose was
  satisfied; see "Executable where possible" below.

## Anti-goals

Things that would make this a failure even if it worked:

- **A second place to look.** If the tool's answer and the repository's reality
  can disagree silently, this has reproduced the defect it replaces.
- **Ceremony that gets skipped.** Prior art's clearest lesson: "updating
  tickets is the unpaid ETL job of software development, and unpaid ETL jobs
  get skipped." A transition that costs three commands will be skipped, and
  32% compliance is what skipping looks like.
- **A check that cannot fail.** This project shipped two of those recently: a
  harness invariant that counted something always zero, and a registry summary
  table nothing reconciled against its own entries.
- **A gate the agent can route around.** `balls` ships this defect knowingly:
  `claim` enforces its gate while `update status=...` sets the field directly.
  Gate the field, not only the convenience verb.

## Constraints

- **Go**, per the repository's conventions; a CLI, not a skill and not an MCP
  server, so the owner can run it directly.
- Lives in this repository and is built from it, so a clone yields the tool.
- Must work with up to four agents in flight on separate worktrees and
  branches.
- The repository's ruleset requires a pull request and passing checks to land
  on `main`; direct pushes to `main` are refused.
- Must survive context compaction: nothing load-bearing may depend on an agent
  remembering a convention.

## Approaches

### A — definitions and state both in the repository on `main`

Task files committed; state changes ride in the pull request that does the
work.

Rejected for two reasons. Completion is decided *after* a pull request merges,
so recording it needs its own commit to `main` — which under the ruleset means
a pull request and a full CI run to tick a box. That is exactly the friction
that produced batching and then drift. And in-tree mutable state forks with
branches: a task closed on a branch is open again on `main` until merge, which
the prior-art sweep names as the structural defect of in-tree issue files.

### B — a side branch in this repository, one file per task

An `refs/tasks/log` ref with no shared history, checked out as a second
worktree. Code pull requests never touch it; the tool commits and pushes to it
directly, with no pull request and no CI.

Viable, and the shape `balls` had at 0.3.x. Everything stays in one repository:
one clone, one backup, and the owner can read it with `git log`. The costs are
real but bounded — an orphan branch looks like any other, so a mirror push can
delete it and branch protection tends to miss it, and parallel agents pushing
one branch race, needing compare-and-swap with retry.

### C — definitions in the repository, state as an event log on a side branch

**Chosen.** Split the data by what it actually is.

*Definitions* — description, acceptance criteria, dependency edges — are
authored content. They live in the repository on `main`, beside the plans, and
change through pull requests. Changing a task's acceptance criteria **should**
cost a review.

*State* — claimed, done, with evidence — is an append-only event log on an
`refs/tasks/log` ref: one immutable file per event, named by content hash.

Why this over B:

- **Conflicts become structurally impossible** rather than merely unlikely. Two
  branches never write the same file, because every event has its own name.
  This matters more than it sounds: the prior-art sweep found that `balls`
  tried a merge-friendly schema with sorted keys and `merge=union`, and
  **abandoned it** in its 0.5.0 rewrite for refuse-on-conflict. A design whose
  correctness rests on git merging text well is a design someone else already
  retreated from.
- **Status cannot drift from a stored field, because there is no stored
  field.** Status is a fold over events. `balls` reached the same conclusion
  independently: "no `status`/`state` field: status is a DERIVED view."
- **Evidence has a natural home.** The done event records which criteria were
  checked, how, and with what result.
- **Friction lands in the right place.** Tightening criteria costs a reviewed
  pull request; recording that you finished costs one command.

## Decisions

### The blocker primitive

One edge type, not two: a blocker is `{task, on}` where `on` is the operation
it blocks — `claim` or `close`.

- `on=claim` is the owner's dependency rule: a task cannot start while this
  blocker is unresolved.
- `on=close` is acceptance gating: a task cannot be marked done while this
  blocker is unresolved.

This is taken from `balls` 0.5.x, which collapsed a dedicated `gates` edge type
into exactly this: "there is no special gate type — 'review before close,'
sign-offs and build gates are all emergent."

### When a dependency releases: only on `done`

> **Superseded 2026-12-08.** A blocker now carries `merged` or `done`; 24 of
> the existing dependency lines say merged. The task-bloat reasoning below
> still holds for `done`. See "Superseded decisions".

A blocker with `on=claim` resolves when its task is marked **done**, never when
its pull requests merge. The owner ruled this on 2026-12-08, and the reason is
not pedantry about words:

> "We want to leave open that even after merging the last planned PR in a task,
> an additional follow up PR will be needed based on what was discovered. I
> don't want to repeat the problems we've had with task bloat where tiny tasks
> are created for small follow up PRs."

Releasing on merge would force a choice every time a merged task turns out to
need more work: close it dishonestly, or mint a micro-task to carry one small
pull request. Neither is acceptable, and the second is a failure mode this
project has already lived through. A task therefore spans however many pull
requests it takes, planned or discovered, and stays open until its criteria are
met.

The cost is that the graph can stall behind acceptance work. That is what the
escape hatch below is for, and the two decisions were made together.

### The escape hatch

Any gate can be overridden. The override is a last resort and it is never
silent:

- it writes a distinct `forced` event carrying a reason, so the exception is a
  record rather than an absence;
- `status` marks a task whose current state rests on a forced transition;
- the reconciliation check reports forced transitions rather than passing over
  them.

The point is not to make the gate unbreakable — Org-mode, the only widely-used
tool that truly blocks, ships a deliberate escape hatch — but to make breaking
it leave a mark. A gate with no hatch gets routed around outside the tool,
where nothing records it at all.

### Registration is cheap; the gate is at the start, not the end

A task may be registered with nothing but an id and a title. **Acceptance
criteria must exist before a task can be claimed**, not before it can be closed.

This is the owner's refinement of 2026-12-08 and it is better than gating the
close, for two reasons. Cheap registration attacks the failure mode that
produced this project: prior art's clearest finding is that "updating tickets
is the unpaid ETL job of software development, and unpaid ETL jobs get skipped",
and a capture step that costs one argument does not get skipped. And criteria
written at claim time are written *before the work*, which is when they are
worth something — criteria authored at close time describe what was built.

It also dissolves the migration problem. The 180 historical tasks get done
events with no criteria; they never meet a claim gate because they are already
finished. Tasks already in progress at adoption are not retro-gated: the claim
gate applies to claims made after the tool lands. *(My call, 2026-12-08.)*

### Criteria are set by an event, and reviewed after the fact

Round 1 found a contradiction the first rework left standing. Criteria were
required before a claim **and** lived in definition files on `main`, which
change only through a reviewed pull request. Composed, that means: before an
agent may start any of the ~80 unfinished tasks — all seeded `Draft` with no
criteria — it must first open a preparatory pull request to `main` carrying
nothing but criteria, and wait for review and a full CI run. That is precisely
the pull-request-for-bookkeeping bottleneck that produced batching and then the
nine-day drift. Keeping both halves would have rebuilt the disease.

Neither horn is acceptable on its own: criteria nobody reviews are criteria an
agent writes to pass its own gate, and criteria behind a pull request are
criteria nobody writes.

The resolution splits *setting* from *reviewing*:

- **`task criteria <id>` writes a `CriteriaSet` event.** One command, no pull
  request, no CI. The claim gate is satisfied by the event, so starting work
  costs nothing beyond stating what finished means.
- **The definition file on `main` remains the reviewed home.** The task's own
  work pull request carries the criteria into it, where they are reviewed
  alongside the change they describe — which is where a reviewer can actually
  judge whether they were the right criteria.
- **Reconciliation reports criteria set by event that never reached the
  repository**, so the review is deferred rather than skipped. A task closed
  against event-only criteria is a finding, not a silent pass.

The owner's requirement — that changing acceptance criteria costs a review —
holds for every task whose criteria have landed. What changes is that the
*first* statement of criteria no longer blocks the work on a round trip through
CI.

### The derived states

Status is a fold over events, never a stored field:

| State | Means |
|---|---|
| `draft` | registered, no acceptance criteria yet |
| `blocked` | has criteria, but an `on=claim` blocker is unresolved |
| `ready` | has criteria, blockers resolved, unclaimed |
| `in progress` | claimed |
| `done` | closed against its criteria |

`draft` is deliberately a first-class state rather than an error: it is where a
task lives between "we know this needs doing" and "we know what finished looks
like".

### Acceptance criteria, and what "checked" means

Each task carries numbered criteria. Each is either:

- **Executable** — a command. *(Superseded 2026-12-08: the tool **records** a
  result it is given; it does not run multi-minute builds, which queue behind
  the host-wide semaphore and would judge a `main` another change broke.)* The
  tool records the exit status and the
  output's tail, and refuses the done transition if it fails. This is the
  pattern worth stealing from `balls` 0.5.x, whose close runs the repository's
  own pre-commit hook **on the exact tree that will land** and aborts on
  failure, leaving the task claimed and the workspace standing so nobody can
  report done.
- **Attested** — prose an agent judges. The tool cannot check it, so it records
  *what the agent says it checked*, which makes a bad call falsifiable by a
  later reader rather than invisible.

A task with no criteria cannot be **claimed**. `Claudia` shows what the weaker
form costs: it allows skipping verification when no criteria are defined, which
converts its gate into an opt-out.

### Cycles

Refused at write time, when an edge is added, naming the full cycle. Not at
query time — a cycle that renders as `(cycle)` in a report is a cycle that has
already misled someone.

### Concurrency

Events are immutable and content-named, so creation never conflicts. The branch
push uses fast-forward-only compare-and-swap: a losing writer re-reads and
retries. No lock file — `balls` removed both of its flocks with the reasoning
that "a lock would trade a torn field for a stale lockfile bricking every later
write."

### Reconciliation, which is the part that must be able to fail

A CI check, run on every pull request, that fails when the tracker and the
repository disagree:

- a task recorded done whose named pull request did not merge;
- an open pull request claiming a task that nobody claimed;
- a plan task heading with no definition file, or a definition with no heading.

"A board that disagrees with the repo fails the gate like a red test." This is
the descendant of this repository's own `merge_gate.sh`, which already refuses
a merge until every review item has an explicit recorded disposition, and which
already encodes the principle in miniature: *a fixed code-scanning alert is not
an acknowledgement.*

### Exit codes

Documented and tested, because no surveyed tool documents one: `0` success,
`1` the operation was refused (a gate, an unmet dependency, a failed
criterion), `2` usage error. A refusal and a crash must not look alike to a
script.

## Adversarial review, 2026-12-08: the premise failed

Three reviewers — fable, astra and hydrogen, reading the design and plan
together — returned the same headline independently: **wrong in its bones, the
premise fails, nothing puts recording on the critical path.** Convergence
across three model families on the top finding is the strongest signal this
review could produce, and the design below is revised rather than patched.

### The misdiagnosis

The failure was filed as PP-9, "the ledger has an implicit grammar", and this
document answered it with better storage. That was the wrong diagnosis.
`phase2-state.txt` is **already** an append-only log folded last-line-wins. It
never conflicted. It never drifted from a stored field. Nothing was appended to
it for nine days. In fable's words: *a validated grammar fixes malformed lines,
not absent ones.* The original failure was **omission**, and nothing in the
first draft addressed omission.

The project had already written the principle down. `ship.sh`'s own header,
after an identical failure a week earlier:

> "it cannot be a step someone remembers — it has to be this script's last
> line."

The first draft's wiring task touched the Makefile, a workflow and the flood
bar, and touched none of `ship.sh`, `merge_gate.sh`, the dispatch brief, or the
skill step that appends completions. Every transition remained a call an agent
must remember to make, which is the thing that failed.

### What already exists, which the first draft reinvented

Verified on `origin/main` after the review claimed it, and after a first check
of mine wrongly reported it absent — the dependency lines are list items and an
anchored regex missed all 271 of them:

- **Every task already declares its dependencies.** 263 `Depends on:` lines (verified again 2026-12-09; 271 and 264 were both
  wrong) across the phase-2 unit files, naming prerequisites and the pull
  requests each task expects.
- **The graph is already generated from them**:
  `docs/superpowers/plans/2026-10-13-phase-2/dependencies.md`, "generated from
  every task's **Depends on:** line in the unit files", carrying Mermaid graphs
  with cross-unit prerequisites drawn as dashed boxes.
- **Readiness is already computed**: `.superpowers/tools/ctrl/ready.py` folds
  the state file against those dependency lines.

So the dependency graph, its Mermaid rendering and readiness were all to be
rebuilt from scratch beside working versions. The DAG export of Task 9b is a
*replacement* for `dependencies.md`'s generator, not a new capability, and the
edges come from the existing lines rather than from the wave tables.

### The revision: recording rides on the critical path

The structural fix, which all three reviewers name: a transition must be the
way to get something the agent already wants, not a chore beside it.

- **`task claim` is how an implementer gets its brief.** The brief is printed
  by the claim, so claiming is not bookkeeping before the work — it is how the
  work starts. An unclaimed task yields no brief.
- **`ship.sh` takes the task id** and writes both the `Task:` trailer and a
  `shipped` event as part of opening the pull request. It already refuses to
  half-ship; it gains one more thing it will not skip.
- **`merge_gate.sh` refuses a merge whose pull request names no task.** It
  already refuses a merge until every review item has a recorded disposition.
- **Reconciliation detects omission, not only contradiction.** The first draft's
  six findings all fired on something *written*; a merged pull request with no
  task binding produced nothing. That is precisely the 32% case, and it is now
  the first finding the check reports.

### Corrections the review forced

- **A dependency on "X merged" is expressible.** 24 of the existing dependency
  lines say merged, not done. Done-only release would make V37, V38, V39 and
  V41 unclaimable behind V32's acceptance — their own follow-ups blocked by the
  task they follow up. Blockers therefore carry `on=claim|close` **and** a
  release condition of `merged|done`, defaulting to done, with merged written
  where the plans already say so.
- **Close requires an active claim by the closing actor.** Without it a draft
  task with zero criteria is closable by zero results, routing around both the
  criteria gate and every blocker.
- **Fold orders by log position, not by the event's own timestamp**, and the
  gate is evaluated at the tip being swapped from, so compare-and-swap *is* the
  mutual exclusion. The first draft's check-append-verify patched a hole it had
  created by folding on a self-reported clock.
- **Force must lapse.** A force names the refusal it overrides and expires with
  it; reconciliation fails on an unacknowledged force. Otherwise, as all three
  noted, it is the only route past a dead agent's claim, past adoption, and
  past every merged-edge — standard procedure by the end of week one.
- **The migration backfills 57, not 180.** Verified: 264 headings, 180 marked
  done by hand, 57 of those corroborated by a ledger line, 79 ids with no
  record at all. The remainder is adjudication, and no verb yet records an
  adjudication.

## Round-1 findings the first rework missed

Five more from the round-1 reviews, applied 2026-12-08.

### Definitions are read at a pinned ref, never from the working tree

Measured today: the agent worktrees run **9, 12, 36, 39 and 39 commits behind
`origin/main`**, and the main clone 183 behind. A gate that calls
`LoadDefs("docs/tasks/")` against whatever the caller happens to have checked
out decides against a stale graph — it can miss a blocker that merged this
morning, and two agents in different worktrees can reach opposite decisions
about the same task in the same minute.

Definitions are therefore resolved from a **named ref**, `origin/main` by
default, read through git rather than the filesystem. A `--defs-ref` flag
exists for testing and for the owner, and the ref actually used is printed with
any refusal, so a surprising decision can be traced to the tree it was made
against.

### An event carries the tip it was appended at

Two intended occurrences with identical content hash to one id and coalesce
into a single file, silently losing one. Including the parent tip in the
event's content makes two events from different tips distinct, and gives the
log a causal chain as a side effect — the fold's order stops depending on
anything self-reported.

### Backfilled judgments are exempt from the merged-pull-request check

A `Done` event written by the migration predates the `Task:` trailer
convention entirely, so the pull-request lookup finds nothing and reports every
backfilled task. The new check would be red on the day it lands, which is how a
check gets disabled. Backfilled events carry their origin in `Reason`, and
reconciliation exempts them from that finding while still reporting them under
a distinct kind, so they are visible without being failures.

### Registration needs no file

`register` writes a `Registered` event carrying id and title and nothing else.
Requiring a definition file would mean a pull request to capture a task, which
is the ceremony this design exists to remove — and review findings become tasks
continually.

### Reconciliation refuses to pass vacuously

A wrong `--defs-ref`, a wrong root, or a changed heading grammar yields zero
definitions and therefore zero findings, which reads as green. Finding nothing
to check is not the same as finding nothing wrong: reconcile reports the counts
it worked from, and **exits non-zero when it loaded no definitions or no plan
headings at all.**

## Round 2: the reuse premise failed too

Measured on `origin/main` 2026-12-08, after round 2 disputed round 1's numbers
and my own:

- **263 `Depends on:` lines for 264 headings, and 86 are prose** — not id lists. They
  carry ranges ("V25 to V31"), parts ("L1 (c)"), quantifiers ("every task
  above") and **negation**: V32's own line reads *"It does not wait for V25 to
  V31"*, which a regex turns into blockers on V25 and V31. The pinned example
  in this design parsed backwards.
- **`dependencies.md` has no generator.** Its header says "Generated from every
  task's **Depends on:** line", and I read that sentence as evidence a
  generator exists. None does, tracked or untracked. It omits 32 tasks and
  differs from `ready.py`'s parse by 80 edges.
- **`ready.py` is two regexes, not a parser.** It reads only the first physical
  line, and 92 of the lines wrap.
- **Today's `main` already contains a cycle** between BC-26 and BC-27. Since
  `BuildGraph` rejects cycles, a tool seeded from these lines fails every verb
  on the day it lands.

So "reuse what exists" was as wrong as "put recording on the critical path"
was. The lines are a human shorthand that has never been machine-read, and
treating them as a grammar produces a graph wrong in both directions.

### The resolution: parse what parses, block on the rest

A partial graph silently missing an edge is worse than no graph, because it
lets a task start whose real prerequisite was never seen. So the incompleteness
is made explicit and fails safe:

- **Lines that are clean id lists are parsed into blockers** — about 181 of
  264.
- **A line that does not parse makes its task blocked pending adjudication**,
  not unblocked. `Draft` is the floor, never `Ready`. An unparsed dependency is
  a question, not an absence.
- **Each unparsed line is a `Finding`** naming the task and the text, so the 83
  are a worklist rather than silent gaps.
- **`BuildGraph` reports a cycle as a finding at migration time**, so BC-26 and
  BC-27 are adjudicated rather than bricking every verb.

This keeps the owner's rule honest: a task whose prerequisites are understood
is gated by them, and a task whose prerequisites are not understood cannot be
claimed by accident.

### Superseded decisions

Earlier sections of this document decided things later sections overturn, and
round 2 found the document arguing with itself. The later text governs:

- Dependency release is `merged` **or** `done` per blocker, not "only on
  `done`". The owner's task-bloat reasoning still holds for `done`; the merged
  condition exists because 24 dependency lines already say merged.
- The state table has **six** states; `Shipped` was added so a forgotten close
  is distinguishable from live work.
- The fold orders by **log position**, not "the latest event per task".
- The tool **records** an executable criterion's result; it does not run it.

## Round 2: the weld was in the wrong place

The first rework welded recording to `ship.sh` and `merge_gate.sh`. Measured
2026-12-08, that cannot work:

- **`.superpowers/` has zero tracked files.** Both scripts are untracked, so
  every edit to them is in no commit, no pull request, no CI run and no review.
  The critical path would have lived where nothing can see it.
- The path the plan named for the merge gate — `.superpowers/tools/ctrl/` —
  **does not exist**; the script is one directory up.
- An agent can always run `git push` and `gh pr create` itself. **It already
  has:** the pull requests opened on 2026-12-07 bypassed `ship.sh` entirely.
- Welding to shell scripts and Python tools contradicts this plan's own
  statement that the implementation is Go.

### The enforcement moves to a required check, and CI writes the event

The only thing in this project that is genuinely unskippable is **a required
status check on the pull request**, because the ruleset refuses a merge
without one. `ledgers.yml` is the working precedent, including its
`pull_request_target` trigger.

- **A required check refuses a pull request whose body names no task**, with
  `Task: none` an explicit, recorded answer for the plan, registry, process and
  dependency work that is not task work — measured, that is 248 of the 460
  pull requests merged since phase 2 began, so a scheme with no answer for it
  would be bypassed on its first day.
- **CI appends the `Shipped` event when a pull request carrying a task trailer
  merges.** Not the agent, and not at draft time.

That second point fixes a defect round 2 found in the first rework:
`Shipped` was written by `ship.sh` when it *opened* a draft, so
`ReleaseMerged` dependents were released a median of 31 minutes — and at worst
146 hours — before the work actually landed, and a pull request later closed
unmerged left its task `Shipped` for ever with no reverse edge. Writing the
event at merge, from CI, makes the state mean what its name says and gives it
no way to be wrong.

`ship.sh` keeps its convenience role and loses its enforcement role. Nothing
depends on an agent choosing to use it.

## Round 2, second pass: five more

### All worktrees share one `.git`, so the ref is local and the race is local

Verified: every worktree's `.git` file points into
`/home/jhoblitt/github/rgw-go/.git/worktrees/<name>`. There is **one object
store and one ref namespace** for all four agents. So `AppendAt`'s
compare-and-swap is mutual exclusion across every agent on this machine with
**no network at all**, which resolves the apparent conflict between "no network
to decide a gate" and "compare-and-swap across four worktrees". The remote copy
is a backup that CI pushes; nothing reads it to decide anything.

### The tool is a built binary, never `go run`

`go run ./hack/task` would take a slot in `gobuild.sh`'s four-slot host-wide
semaphore, so every `task status` would queue behind whatever build is running
— minutes, for a command that reads a log. `make task` builds `bin/task` once;
agents and the owner both invoke the binary. The only `go` commands that take a
slot are the ones that compile or test it.

### Claiming is enforced by the check, not by withholding the brief

"`task claim` returns the brief" was theatre: the brief is plan text on `main`
that anyone can read, so nothing was actually withheld, and a refused claim
left an implementer with a task id and a plan path it would simply `cat`.

The enforcement is the same required check that refuses an untagged pull
request: **a pull request whose named task has no `Claimed` event fails it.**
That is a real gate, because the merge depends on it. `claim` still prints the
task's criteria, blockers and plan excerpt as a convenience, and a read-only
`task show` exists so a re-dispatched implementer is never locked out of its
own brief.

### The omission check needs an adoption boundary

`MergedWithoutTask` over all history would report **717 merged pull requests**
on the day it lands, which is how a check gets switched off. It applies only to
pull requests merged after a pinned adoption commit, recorded in the log as the
first event, so the boundary is data rather than a constant someone edits.

### The uncorroborated 123 are adjudicated in bulk, not left `Draft`

Backfilling only the 57 corroborated leaves 123 hand-done tasks as `Draft`,
and measured, that blocks **61 of the 84 open tasks** behind prerequisites
nothing vouches for. Being conservative about evidence and then hard-gating on
the result is not conservative; it stops the fleet.

So the migration writes an `Adjudicated` event for each of the 123, carrying
the hand file as its stated basis. They are not `Done`: reconcile reports every
one, the flood bar marks them, and they are a visible debt to be discharged
rather than a silent claim of verification. The alternative — 200 judgments
laundered through `close --force` to restart the fleet — is how the override
becomes routine in week one.

## Round 3: one writer, and the limits of a required check

### Two copies and two writers was the worst idea in the design

The ref was local so compare-and-swap needed no network; then a GitHub check
read `Claimed` and CI wrote `Shipped`. Nothing moved events between the
desktop and GitHub, and GitHub has no `tasks` ref at all. The first task pull
request would have failed its check because the claim was on the desktop, and
the first merge would have written `Shipped` where no gate could read it.

**There is one writer: the desktop.** CI only reads a copy. `task sync`
derives `Shipped` from GitHub's merged pull requests, idempotently — which
also recovers the 18 open tasks that merged between 11-28 and 12-01, including
F41, WP-36 and V32, this design's own three counter-examples, which no other
verb could reach.

### A required check catches forgetting, not evasion

Measured 2026-12-09, the premise that a required check is unskippable is
weaker than it sounded:

- **Every `pull_request_target` run of `ledgers.yml` since 2026-12-01 ends in
  `startup_failure`**, which creates no check run at all. Nothing has merged in
  this repository since 2026-12-01.
- **A required context is only a string.** Pull request #734 moves the
  workflow to `pull_request`, and *its own copy* reported the required context
  and satisfied it. A branch that edits the workflow supplies its own judge.

So the check is worth having — it catches the omission that produced 32%
compliance — but it is not a wall. `task reconcile` therefore also runs on
`main` after merge, where a branch cannot have edited what judges it, and the
design no longer claims anything is unskippable.

### `Task: none` must carry a category

`none` is the honest answer for roughly half of what this repository merges,
and as a bare word it is also the one-call fix for any red check, which makes
it the predicted bypass. It therefore carries a category — plan, registry,
process, dependency — and reconcile reports the `none` pull requests that
touched non-test product code, which runs at about three a week and is a list
a human can actually read.

### Numbers corrected again

263 dependency lines for 264 headings, not 271 or 264. Median open-to-merge is
15.2 minutes over all 717 pull requests, not 31 — my sample was the last 30,
which skewed recent. The 146-hour maximum stands, and the argument for writing
`Shipped` at merge is unaffected.

## Round 3, second pass: the split brain, and what a check may be

All three reviewers reached the same lead finding, and my first answer fixed
only half of it.

### The log is pushed; the desktop is still the only writer

Making the desktop the sole writer stopped the two-writer race, but the check
still has to *read* the log, and a fresh runner cannot see a local ref. So the
desktop **pushes** `refs/tasks/log` after every append, and CI fetches it
read-only. One writer, one authoritative copy, and a push failure is a loud
local error rather than a silent divergence — the append already succeeded
locally, so the fix is to retry the push, never to re-mint the event.

### Reconcile is advisory on a pull request and binding on `main`

A repository-wide reconciliation as a *required* check makes every merge depend
on every unrelated finding and on GitHub's availability. This repository is
already living that failure: nothing has merged since 2026-12-01 because a
required check cannot start. So the pull-request check tests **only that
pull request** — does it name a task, does the task exist, is it claimed — and
the repository-wide reconciliation runs on `main` after merge and on a
schedule, where it can be red without freezing the fleet.

Adding the workflow does not make it required. Requiring it is a ruleset change
and an explicit, separate step, taken **after** the migration has run and the
board is honest — requiring it on day one would freeze merges behind 340
standing findings.

### `none` is checked against what the pull request touched

A category alone does not distinguish an implementation pull request from a
registry one, because both can type the same word. Reconcile compares the
declared category with the paths the pull request changed, and reports a `none`
that touched non-test product code. That is the ~3-a-week list a human can
actually read, and it makes the bypass visible rather than merely spelled.

### Two debts need a discharge path, or they are noise

- **The 123 adjudicated** need a transition to verified: `task close` against
  real criteria supersedes an `Adjudicated` event, and the bar shows the
  adjudicated count falling. A debt with no way down is a permanent warning
  everyone learns to scroll past.
- **An unparsed dependency line** needs an adjudication that is *not* a plan
  pull request, or 83 tasks wait on review: `task deps <id> --set "..."` writes
  the edges as an event, reported until the plan line is corrected to match.

### Criteria that land in the work's own pull request change their own hash

The design says criteria are carried into the definition file by the task's own
pull request, and that `Done` pins the hash read at claim. Both cannot hold:
review of those criteria changes the hash between claim and close, and the
close is refused for doing exactly what was asked. The pin is therefore on the
**criteria content** the claim saw, not on the whole definition, and a
reworded-but-equivalent criterion is reported rather than refused.

## Round 4: pay the migration's debt once, in review, before the tool runs

Round 4 walked day one against the real repository and found it unchanged by
three rounds of fixes: **61 of 85 open tasks blocked**, about **345 standing
findings**, `sync` recovering **0 of 18** merged tasks because no pull request
body has ever carried a trailer, and `ready.py` — the two-regex scraper this
replaces — showing 38 ready where the new tool shows 24. A tool that blocks
more than the scraper it replaces, and hands its owner 345 findings on the
first morning, does not get adopted; it gets bypassed.

The error was mine and it was structural: I kept choosing to **represent** the
unknown rather than **resolve** it. Every round added a finding kind, a debt
marker, an adjudication verb — machinery for carrying ignorance forward. The
migration should instead end with nothing unknown.

**So the debt is paid once, in review, before the tool runs:**

1. **An 18-row table of task to pull request**, committed with the migration
   and read by `sync` once. That is the whole of the history `sync` cannot
   derive, because no body carries a trailer.
2. **One plan pull request rewriting the 46 open tasks' dependency lines** into
   the grammar. **Twelve need the owner's judgment** — S28, BC-26, BC-27,
   BC-32, C16, F22, F23, T-gate, T-9, T-10, WP-14, WP-37 — including the
   BC-26/BC-27 cycle, which is a real question about the work and not a parsing
   problem. Closed tasks' lines are never parsed, so they need nothing.
3. **History is a count on the bar, never a finding.** What merged before
   adoption is context, not a defect to be reported every day.

Measured result: **0 standing findings**, 18 tasks `Shipped` awaiting
acceptance, about 39 startable and about 28 blocked by a genuinely open
prerequisite.

### What this deletes

Four things I invented in earlier rounds, each a way of carrying ignorance:

- **`deps --set`** — an unreviewed override, written by the claimant, with
  nothing stopping `--set "nothing"`, which was to be the designed path for 46
  of 85 tasks. It was cheaper than the force and never lapsed.
- **The `Adjudicated` debt of 123** — payable only by writing criteria after
  the fact, claiming a finished task, and producing evidence on a weeks-old
  tree that the close gate refuses.
- **The "unrecorded" finding kind** — which was 79 open tasks nobody had
  started, reported daily as if that were news.
- **The unparsed-line block** — a fail-safe for a case that no longer exists
  once the lines are written in the grammar.

With no standing findings, a check that tests a single pull request is safe to
require **in the same sitting**, which is what makes enforcement real rather
than deferred.

## The dependency grammar, measured

The first draft of this grammar was never run, and it showed: it required a
hyphen that 170 of 264 ids lack, so its own stated examples failed it, and it
ran to end-of-line when 254 of 263 items carry another `**Field:**` after the
dependency list. A grammar nobody has executed is not written down. This one
was run over all 263 real lines, and every number below is measured.

### The rule

A line is a Markdown list item, `- **Depends on:** <body>`, where the body
ends at the next bold field. The body is `nothing` or a list of ids separated
by commas or `and`, each optionally followed by `merged`; an id is letters,
an optional hyphen, digits, an optional letter suffix (`V32`, `S28`, `BC-28d`).
A range, `BC-3 to BC-7`, expands over the unit's numbering.

**The body may be followed by rationale prose, which the parser ignores.** The
rationale starts at the first `;`, `:`, `(`, sentence break, or one of a small
set of connectives (`which`, `whose`, `since`, `because`, `so`, `as`, `for`,
`after`, `once`). This is what makes the lines readable as written: they were
authored for humans, and the reason a dependency exists is the most useful
thing on the line.

### The one rule that makes ignoring prose safe

Discarding a tail can discard a real prerequisite. Measured: **35 of the 263
lines name an id in the rationale that does not appear in the head** — `S16,
which ... and S19` would parse as `S16` alone and lose an edge, and a lost
edge is worse than a line somebody has to read, because nothing reveals it.

So: **if the discarded rationale contains anything that looks like a task id
the head does not already name, the line is flagged for a human.** With that
rule, over the real files:

| | Lines |
|---|---|
| Parse with no human involvement | **216** |
| Flagged: rationale names an id the head does not | 35 |
| Flagged: not parseable at all | 12 |
| **Edges silently lost** | **0** |

The 12 unparseable ones are four kinds, and they are the only genuine design
questions: pull-request parts (`(a) nothing; (b) BC-23 to BC-26`, and V24's
three), quantifiers (`every task above`, `every task of every unit`), an
external branch (`the schedule harness merged`, on `origin/olhsched-harness`),
and three odd forms (`SM1's bump`, `CL5, its sweep included`, `V's versioned
writes (V7a, V11)`).

Together with the BC-26/BC-27 mutual dependency — which the parser now reports
as a cycle, because both lines parse — those are what the owner decides. The
other 35 are mechanical: confirm the tail's id is or is not a prerequisite.

### The golden set

The accepted set is committed as test data, not described in prose: the parser
prints the clean, flagged and unparseable sets, the counts above go in the
migration's commit message, and a change in any count fails the test. That is
the only way two readers can agree on what parses.

## The owner's rulings on the twelve, 2026-12-09

The twelve unparseable dependency lines were put to the owner. Four rulings,
each recorded with what it costs:

### 1. A blocker never names a part of a task. A task that ships as several pull requests is split into several tasks.

Eight of the twelve named a part — `BC-27 (a)`, `T-2 (a)`, `WP-10 (b)`,
`SM1's bump`, `CL5, its sweep included`, and V24's "Behaviour 7 PR" and
"lifecycle-and-listing PR" across four V-tasks. Part-level blockers are
**rejected**; so is depending on the whole task instead.

This is not the task bloat the owner ruled out earlier. That rule is about
inventing a tiny new task for an *unplanned* follow-up pull request discovered
mid-work. Splitting a task that was always going to ship as three pull
requests is recognising what it already is, and it buys a graph that can
actually express the order.

**It resolves the BC-26/BC-27 cycle correctly.** BC-26 depends on BC-27's
first pull request; BC-27's second depends on BC-26. As one task each that is
a deadlock, and depending on whole tasks would have manufactured one. Split —
BC-27a, BC-27b — the real order appears: BC-27a → BC-26 → BC-27b. No cycle
and nothing lost.

**Cost.** At least ten tasks split: BC-27, V24, T-2, WP-10, CL5, CL6, SM1,
SM4, T-5, T-6. The exact set is mechanical to enumerate — each task's own
`**PR:**` field says how many it ships — and the migration enumerates it
rather than guessing. Split ids take a letter suffix (`BC-27a`), which the
grammar already accepts. A task already merged under its unsplit id keeps that
id in history: the migration maps old to new and never rewrites a recorded
ship.

### 2. `*` is a dependency meaning every task. A positional quantifier is not.

T-gate depends on "every task of every unit", and as the phase gate it must
stay correct as tasks are added, so `*` is accepted and expanded at fold time.

V15b's "every task above" is **rejected**: "above" is a position in a
Markdown file, not a dependency, and no expansion of it can be relied on.
V15b gets an explicit id list, written once and reviewed.

### 3. A prerequisite outside the task list becomes a task.

The schedule harness, on `origin/olhsched-harness` and not on `main`, is
registered as a real task with its own `done`. T-9 and T-10 then depend on it
with no new blocker kind, and the harness's own state becomes visible, which
it is not today. There is exactly one kind of prerequisite.

### 4. No part-naming scheme is needed.

It followed from ruling 1, and the two schemes in the plans — letters and
descriptions — both disappear with the parts.

### What these rulings leave

Nothing in the twelve now needs the owner. The remaining work is mechanical:
split ten tasks, write V15b's list, register the harness, and confirm the 35
flagged lines whose rationale names an id the head does not.

## Round 6: the split applies only to open tasks

Round 6 attacked the owner's split ruling and found the version I wrote was
far more destructive than the ruling required.

### A closed task keeps its id for ever

Two reviewers independently measured that **most of the ten named tasks are
already done** — reported as nine of ten. Splitting a finished task rewrites
history for no benefit: it breaks the single `ClosedAtAdoption` event, orphans
the hand records and ledger rows that name the old id, invalidates `ready.py`
and `phase2_bar.py`'s keys, breaks `dependencies.md`'s nodes, anchors and deep
links, and falsifies the registries that attribute work to it —
`docs/ceph-upstream-bugs.md` attributes reviews to V24, and
`docs/porting-process.md` refers to SM1's.

So the rule is narrower than the ruling's text: **only a task that is still
open splits.** A task already closed keeps its id permanently, and the
migration enumerates the open multi-pull-request tasks rather than the ten,
which was a lower bound anyway — BC-26 itself has two deliveries and was not
on the list.

This is the whole value of the split preserved at a fraction of the cost: the
split exists so the graph can express the order of work *still to be done*.
Work already finished needs no order.

### Ranges are expanded before anything splits

`BC-23 to BC-26` and `WP-6 to WP-13` span ids that may split, and a range
whose endpoint becomes two tasks means nothing. The migration expands every
range to explicit ids **first**, then splits. Order matters and the plan says
so.

### `*` means every *other* task

Literal `*` includes its issuer, so T-gate's own dependency list would contain
T-gate: a guaranteed self-edge, and a cycle in the one task whose job is to
depend on everything. `*` is every task except the one declaring it.

### The harness is already merged

Verified: `#727`, "test(olhsched): commit the OLH schedule harness", merged
2026-11-30. So registering it imports a *historical fact*, not a new unstarted
task, and T-9 and T-10's prerequisite is already satisfied — they are not
blocked at all. The ruling stands; what it registers is a closed task.

### The attestation audit was the wrong predicate

Naming attested closes in the audit does not raise the cost of a false `Done`,
because a claimant can pick a criterion a genuine command satisfies trivially
— "the checkout exists" — and close with real evidence that proves nothing.
Auditing attestations catches the honest shape and misses the dishonest one.

**The predicate is self-authorship, not attestation.** A task whose criteria
were set by the actor who closed it is named, whether it closed on an
attestation or on a command. Criteria that came from the definition file in a
reviewed pull request are clean. That is the only version of this audit that
costs a fabricator anything, and it also cuts the noise: an attestation by
someone who did not write the criterion is unremarkable.

## Round 7: every input was typed by the closer

Three rounds of audit predicates failed for one reason I did not see until it
was demonstrated: **the closer types every input the audit reads.**

- `actor` is a string passed on the command line. Every agent and the
  controller run one binary, as one user, with one git identity and one token.
  A fabricator types one name for `criteria` and another for `close` and is
  not self-authored. It costs nothing.
- **The tool does not run the command.** The closer types the exit code. So
  "at least one criterion must close on a command `Result`" is satisfied by
  typing `0`.
- Under the sanctioned handoff the predicate is constant: the implementer's
  brief forbids it to push, every appending verb pushes, so the controller
  sets the criteria, claims and closes. **Every honestly closed task is
  self-authored**, and the audit lists exactly those. The 180 closed at
  adoption are never listed at all.
- "A reviewed pull request" means a merged one: the ruleset requires status
  checks and **no review**, and the median open-to-merge is 15 minutes. So
  putting criteria in a docs-only pull request launders them clean for the
  price of one small pull request.

### The fix: an unforgeable witness, or no claim

There is exactly one input in this system the closer cannot type: **a CI run
GitHub attests to.** So:

- **`actor` comes from the credential, never a flag** — the authenticated
  login, recorded by the tool, not supplied to it.
- **Evidence that satisfies a criterion is a CI run id and conclusion fetched
  from GitHub by `sync`**, against the merge commit. A typed exit code is
  recorded as **unwitnessed** and never satisfies the requirement. This is
  what makes the close gate mean anything: the witness is outside the closer's
  reach.
- A criterion that genuinely cannot be checked by a command stays an
  attestation, recorded as such, and the task is listed — but now the list is
  short and meaningful rather than naming every honest close.

### And the claim the design should stop making

Even with the witness, a determined fabricator with the owner's credentials
can write a passing CI job. **This system does not make a false `Done`
expensive, and the design no longer claims it does.** What it does is make the
record complete, attributable and inspectable: every transition has an actor
from a credential, a time, a reason, and either a witnessed result or an
explicit mark that nobody witnessed it.

That is what was actually asked for — a task is not done because its pull
requests merged, and somebody has to say what done meant and check it. It is
a bookkeeping guarantee, not a security boundary, and the parity ledgers'
precedent in this project is the right one: harden against honest mistakes,
and do not pretend a cooperative tool resists its own operator.

## Round 8, final: build the smaller version

Eight rounds, and the closing verdict is **do not build it as written; build a
smaller version of it.** The measurements behind that are the most useful
output of the whole review.

### The witness was advisory under a new name

Round 7's CI witness lasted one round. Measured over the 234 acceptance
obligations in the 85 open tasks' plan fields:

| Reachable by | Obligations | Share |
|---|---|---|
| A run on the merge commit | 76 | 32% |
| A pull-request run only (cluster suites, s3-tests) | 31 | 13% |
| **No CI run at all** (61 registry entries, 56 adversarial reviews, 10 harness tasks) | **127** | **54%** |

And where it does exist it is a constant: `ci` is `success` on **693 of 710**
merge commits, none of the 13 failures was ever re-run, and **17 of the 18
shipped tasks already hold a green merge-commit run before anyone accepts
them**. Its own examples defeat it — WP-36's merge commit is green though the
task lacked its required s3-tests test, and V32's is red because of an
unrelated flaky spec. A run's conclusion is one bit about a suite, and a spec
nobody wrote fails nothing.

So the witness gate and the audit are **cut**. `status` shows the merge
commit's `ci` conclusion as context, and claims nothing.

### The criteria already exist, in a reviewed pull request

The design had the controller author acceptance criteria as a second
artifact. But **all 85 open tasks already carry a `**Specs:**` field**, plus
s3-tests, registry and security-review obligations, written in plan pull
requests that are already merged. As written, no task has criteria on day one
and somebody retypes 85 sets of them.

So criteria are **the plan fields the task already has**. `CriteriaSet`,
`task criteria`, criteria files, and the event-only and retroactive machinery
are all cut with them.

### Two obligations can be checked against committed data

This is the real witness, and it was in the repository all along:

- **An s3-tests obligation names a test id that must be present in the
  committed ledger** (`test/s3tests/baseline/*.json`). Committed data, readable
  offline, not typed by the closer — and it **refuses WP-36 today, correctly**,
  which is exactly the failure that started this whole design.
- **A registry obligation's entry title must be present in the named file.**
  Partial: it cannot see an edit to an existing entry, and the design says so
  rather than implying more.

The rest — adversarial reviews, design judgments — are recorded as stated, by
a named actor, with no pretence that anything verified them.

### Adoption is not a precondition any more

- **The dependency-line rewrite stops being a gate.** The claim gate binds on
  the **58 clean open lines** from day one; for the other **27**, `claim`
  prints the line and does not refuse until one plan pull request rewrites
  them. The migration no longer blocks on a human pass.
- **Task 13's check is advisory in phase 2.** Requiring it is a decision at
  the phase gate, taken on measured trailer compliance — not a task in this
  plan. Task 14 is cut from here.
- **Three tasks split, not eleven** (below). Task 9b is deferred.

### The owner's two rulings, 2026-12-09

- **Split scope: only where an open task depends on a part.** That is
  **BC-27** (it is the cycle), **BC-26** (BC-32 names its part (a)), and
  **F22** (while FD-10 is undecided) — six ids in one plan pull request, plus
  the lines of BC-32, F23 and F25. C13 is a state question, not an order one:
  its row must simply not claim all of it shipped. The broader readings buy
  "one task, one pull request" against a `**PR:**` field that is a forecast —
  only 13 of 29 closed multi-part tasks merged the number they planned — and
  bring ids the grammar cannot spell.
- **The security claim stays dropped.** This is a bookkeeping guarantee, not a
  boundary, on the parity ledgers' precedent. The three things actually asked
  for survive the cuts: merging never implies done, every task's acceptance
  obligations exist before it can be claimed, and the record says who accepted
  it and on what.

## Round 8, addendum: the actor is provenance, not identity

Two reviewers independently measured what I had called a fix. **`Actor` from
the credential is a constant here:** all 702 non-Dependabot pull requests were
opened by `jhoblitt`, and the four implementers, the controller and the owner
share one login, one git identity and one token. Inside the Bash sandbox there
is no credential at all, so a credential-derived actor also breaks an offline
read.

So `Actor` is **provenance, not identity**: the authenticated login where one
is available, plus a free-form session label, recorded and never compared by a
gate. Nothing in the design may depend on two actors differing, because in
this project they never do. That is a limitation of a one-human project, not a
defect to engineer around, and it is the reason the security claim is gone.

**A related measurement, for the `ci` conclusion `status` now shows as
context:** a conclusion is not stable for a SHA. Run `46542045289` on
`84d8e352317` returned **failure, failure, success** across attempts 1 to 3,
under one run id. So the context line names the attempt it read, or it is
reporting a value that changes under it.

## Settled by the author, not the owner

These came from the builder check of 2026-12-07 and are my calls. Each changes
what gets built, so they are recorded rather than left implicit.

- **A claim is a transaction, not an append.** Content-named events never
  collide, so compare-and-swap orders pushes but provides no mutual exclusion:
  two agents can each mint a structurally valid claim for one task. Claim
  re-reads the log after winning the push and discards its own event if another
  claim landed first. This was a hole in the first draft.
- **A done event pins the definition it was judged against**, by content hash.
  Criteria live on `main` behind review while events live on a branch; without
  the pin, tightening criteria later would silently re-interpret past
  judgments. Reconciliation reports a task whose criteria changed after it
  closed.
- **The tool records an executable criterion's result; it does not run long
  builds itself.** On this host every go and make command passes through one
  host-wide lock and `make check` runs for many minutes, and acceptance happens
  after merge, so a criterion would run against `main` where unrelated breakage
  would fail an unrelated close. The tool takes a command's exit status and
  output tail as evidence, and may run short checks directly.
- **Retraction is an explicit event**, not a deletion. The fold applies the
  latest event per task *(superseded 2026-12-08: the fold orders by **log
  position**)*. A retracted done whose dependents already claimed is
  reported by reconciliation rather than cascading automatically — unwinding
  other agents' started work is worse than surfacing it.
- **Task ids come from the plans; unit comes from the definition, not the id
  prefix.** The plans hold `WP-` ids inside the `T` unit file, so deriving unit
  from the prefix is already wrong today.
- **A task may exist with no plan heading.** Review findings become tasks
  continually, and requiring a plan pull request to register one would reinstate
  the ceremony this design exists to remove. Reconciliation flags a definition
  that *claims* a heading that does not exist, not a definition without one.
- **Events carry an actor**, and review is modelled as an `on=close` blocker
  rather than a role check, so "someone else must accept this" is expressed with
  the same primitive as everything else.
- **The task-to-pull-request binding is a trailer in the pull request body.**
  Branch names only hint, and the repository's own rule keeps task ids out of
  code. Some tasks ship into other repositories, so reconciliation needs a token
  that can read them; the ledgers workflow runs with `contents: read` today.
- **State is reconstructible.** The event log is pushed to the remote, which is
  its durable copy; the tool verifies the log's integrity on read and reports a
  ref that has gone missing or diverged rather than silently starting over.
- **Exit codes are documented and tested**: `0` success, `1` refused, `2` usage
  error. A refusal and a crash must not look alike to a script, and no surveyed
  tool documents one.
- **The flood bar reads this tool.** `phase2-state.txt` is deleted, not kept in
  sync.

## What is left to the builder

- The event schema and the fold, including how a later event supersedes an
  earlier one.
- Identifier scheme for events; task ids come from the plans and already exist.
- Where definitions live in the tree, and how they are seeded from the existing
  257 task headings.
- How the dependency graph is seeded from the plans' existing wave-based Order
  tables, which already express "wave 2 waits on S1, S2, V0, V1, V2" and cross
  units.
- The backfill: 180 already-complete tasks need done events without criteria,
  marked explicitly as backfilled rather than given invented evidence.
- Whether the orphan branch is protected, and how its loss would be detected.
- The flood bar reads this tool rather than its own state file; the hand file
  is deleted.
