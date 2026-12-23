# The OLH schedule harness

Adversarial schedules of the driver's OLH write path, over the `fakerados`
emulator, against two or more commits at once. It is the coverage ordinary
specs miss: a spec pins the behaviour its author thought of, and these
families draw thousands of interleavings of a delete, a write, a replay, a
lifecycle pass and a relist, then say what each one left behind. Three tasks'
reviews have needed it, and one of them (V25's round 4) broke a schedule no
spec covered.

Nothing here is part of the gateway, and nothing here runs in `make check`:
the family sources live under `testdata/`, which the go command ignores, and
`run.sh` copies them into an exported tree beside the driver's own specs.

## What it models

- **A step scheduler** (`testdata/v21adv_b_test.go`). Every RADOS op the Store
  sends parks its actor, and the scheduler lets one actor run to its next op.
  So an interleaving is a sequence of choices over op boundaries, and a family
  either scripts one (`until`, `past`) or draws one (`random`).
- **The emulator's faults as the real client answers them**: a write abandoned
  in flight that lands later (`abandon`, `ordered`), a call that never returns
  and whose context ends (`stall`), and a backoff the scheduler controls
  (`SetCondSleepForTest`).
- **radosgw's own `update_olh`** on the same emulator
  (`advEnv.rgwUpdateOLH`), so a family can ask what radosgw would have done
  with the log rgw-go wrote.
- **The invariants** a key must hold at rest (`advEnv.invariants`): a version
  listed but not stored, stored but not listed, an OLH naming a version that
  is gone, a pending attr or log entry left behind, more or fewer than one
  current entry, and a header count that disagrees with the entries.

The families are named for the task whose review built them: V21 and V22 for
the replay and the lifecycle transition, V23 for the removals, V25 for the
record of an unlisted removal, V33 for the first link of a write of the null
version (`testdata/v33adv_a_test.go`), V43 for a pass over a removal a stopped
delete left logged (`testdata/v43adv_a_test.go`), and V45 for several replays
of one logged removal of the null version (`testdata/v45adv_a_test.go`). V43
and V45 draw `V33ADV_SEEDS` schedules an arm. Some of their schedules, and of
V25's, leave an actor parked, which would hold the schedule's cluster, about
0.35 MB, until the run ends, so they let it run to its end once the schedule's
line is made (`v33Env.release`, `advEnv.release`); a family that leaves one
parked must do the same. An op
the subject sends from several
goroutines at once, as a quota check reads the index shards, cannot be
scheduled: `advCluster.ungated` lets it through. Nor can the read of an index
entry a removal sends beside its head op: `advReadsBeside` lets it through, so
a schedule never has it end after the head op, and a tree that sends it before
the head op is measured without that step.

## How to run it

Everything is written under the work directory: `$OLHSCHED_WORK`, or
`olhsched/` under `$TMPDIR`. `TMPDIR` must be set and must not be under `/tmp`,
which this project's scratch never uses.

```sh
export OLHSCHED_WORK=$HOME/tmp/olhsched          # or leave it to $TMPDIR
hack/olhsched/export.sh base origin/main         # a tree per commit
hack/olhsched/export.sh head my-branch
hack/olhsched/run.sh try 200 V33ADV base head    # tag, seeds, focus, trees
hack/olhsched/cmp.sh try base head               # what the two answered differently
```

`run.sh TAG SEEDS FOCUS TREE...` runs the specs `FOCUS` matches, as a Ginkgo
focus, on each tree in turn. The whole set is
`'V21ADV|V22ADV|V23ADV|V23R|V23SC|V25ADV|V33ADV|V43ADV|V45ADV'`.
Results:

- `out/TAG/<tree>-<part>.tsv` — one line per schedule, plus a `-total` line per
  family. A family names its own part.
- `logs/TAG-<tree>.log` — the run's output, with `exit=<status>` last.

Then read them:

```sh
hack/olhsched/summ.sh TAG base head        # only the -total lines, diffed
hack/olhsched/cmp.sh TAG base head         # every line, diffed
hack/olhsched/dangles.sh TAG head          # per part, how many lines show a fault
hack/olhsched/verdicts.sh TAG V33N base head
python3 hack/olhsched/verdict-diff.py "$OLHSCHED_WORK/out/TAG" base head
python3 hack/olhsched/answer-diff.py "$OLHSCHED_WORK/out/TAG" V33N base head
```

`verdict-diff.py` counts the shapes of lines; `answer-diff.py` pairs the two
trees by the schedule and says which way each answer moved, which is how an
invariant with a direction -- a success may become a refusal and not the
reverse -- is read at all.

`export-wt.sh NAME [WORKTREE]` exports a worktree's working files rather than a
ref, for a branch that is not committed yet. `waitlogs.py` waits for a
backgrounded run's logs to carry their exit line, since a build-slot wrapper's
own process is not the run.

On this host every go command goes through one host-wide build-slot wrapper;
name it in `GOBUILD` and `run.sh` takes one slot for the whole run:

```sh
GOBUILD=.../tools/ctrl/gobuild.sh hack/olhsched/run.sh try 200 V33ADV base head
```

## What a failure looks like

A family asserts almost nothing: it records. So read it in this order.

1. **The run's exit status**, last line of `logs/TAG-<tree>.log`. Non-zero
   means a family's own `Expect` failed, the scheduler found an actor stuck for
   30 s, or a schedule never ended (both panic with the trace). That is a bug
   in the family or a deadlock in the code under test, and the log names which.
2. **The `-total` lines**, through `summ.sh`. Each carries the tree's name and
   the verdicts it reached, so `summ.sh base head` is the differential: a
   verdict one tree reaches and the other does not is the finding. A count that
   goes down is the change working; a count that goes up, or a verdict only the
   newer tree reaches, is a regression.
3. **The schedule's own line**, in `out/TAG/<tree>-<part>.tsv`, found by the
   seed the total names. It carries the answers, the state at rest and the
   verdicts, which is enough to write the schedule up or to turn it into a
   spec.

A rerun of one tree can end a schedule differently under the same seed. The
driver sends its bucket index completions off the request path, and the harness
does not schedule them, so one lands before or after the next step as the host
has it: about 2.5 % of V45's lines change between two runs of one tree. A line
`cmp.sh` prints is therefore not yet a difference between the trees. Export one
commit under two or more names, run those too, and compare them with each other:
an ending that one tree's reruns also give, about as often, is the harness's,
and a rare one may take a dozen reruns to show.

Verdict names are the family's own; the shared ones come from
`advEnv.invariants` (`LISTED-NOT-STORED`, `OLH-NAMES-MISSING`,
`STORED-NOT-LISTED`, `CURRENT-FLAGS`, `STATS`, `PENDING-ATTR`, `PENDING-LOG`)
and `dangles.sh` counts them.

## Proving a family bites

A family that answers the same on a tree whose behaviour is gone measures
nothing. Two ways to check, in order of strength:

1. **The differential itself**: run the family on the commit before the change.
   V33ADV's N3 leaves the null version listed over no data in every schedule on
   `origin/main` and in none on V33's head, which is the behaviour being
   measured.
2. **A mutation**, for a behaviour whose predecessor is not a commit:
   `mutate.py TREE mutations/<name>.mut` makes one whole-line replacement in
   the exported tree and fails loudly if the lines have moved.
   `mutations/v33-no-cancel.mut` takes the cancel out of `linkNull` and leaves
   the wait, which is what shows the cancel to be the source of a state rather
   than the wait.

## What it costs

Measured on the owner's desktop, 2026-11-30, through the build-slot wrapper
(`GOFLAGS=-p=4 GOMAXPROCS=4`), compile included, one tree after another under
one slot, with other sessions building at the same time:

| run | per tree |
| --- | --- |
| the whole set at 2000 seeds | **509 s** on `origin/main`, **521 s** on a branch |
| V33ADV alone at 200 seeds (6000 schedules) | 5.5 s on `origin/main`, 6.4 s on a branch |

A same-day run of the set without `V33ADV`, on a quieter host, took 284 s and
287 s for its two trees, so the figure moves with the load and with what the
focus selects; take 5 to 10 minutes per tree for the whole set and seconds for
one family. The driver's own suite with `-race` takes about as long as the
whole set, which is the thing to compare it against: this is not an expensive
instrument, and the cost is dominated by the seed count a random family draws,
which `run.sh` takes as an argument for that reason.

## Maintaining it

The families compile *into* the driver's test package, so they use its
helpers and its test-only exports, and they break when those change. Two
mechanisms carry that:

- **Build tags.** `in-slot.sh` looks for the test-only exports a family needs
  in the tree it is about to run and passes `v21cap`, `v21bs` or `v25` when
  they are there, so one family text runs on trees from either side of the
  change that added them.
- **Export shims** (`testdata/*_export*_test.go`) are `package driver` files
  that reach the unexported code a family drives. They are the first thing to
  rot: `v22adv_export_test.go` stopped compiling when `copyData` gained a
  parameter. When a shim fails to compile, re-point it at the current code and
  say so in the commit, rather than deleting the family.

A family is never edited to make a tree pass. It records what a tree answers;
the answer is the finding.
