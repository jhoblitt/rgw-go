<!-- go-conventions:begin -->
## Go conventions

This repository follows the go-conventions plugin: `/plugin marketplace add
jhoblitt/conventions-claude`, then `/plugin install
go-conventions@conventions-claude`, and load `go-conventions:go-conventions`
before writing Go here.

- Module: `github.com/jhoblitt/rgw-go`
- Binary: `rgw-go` (`cmd/rgw-go`)
- Environment prefix: `RGW_GO_`
<!-- go-conventions:end -->

## rgw-go facts

- cgo: every local build and test compiles go-ceph against librados 20.2.4 and links
  gperftools 2.9.1's tcmalloc, as radosgw does. Never use the system packages or Ceph v19.2.6.
  On this machine the headers are Ceph v20.2.4's `src/include` under
  `$HOME/.local/share/rgw-go/ceph-v20.2.4/`, and the library sets, copied from the
  pinned Tentacle image, are `$HOME/.local/lib/rgw-go-20.2.4/` and
  `$HOME/.local/lib/rgw-go-tcmalloc-2.9.1/`. `gobuild.sh` sets `CGO_CFLAGS` and
  `CGO_LDFLAGS`; the latter's rpath is load-bearing, since without it a binary runs the system
  libraries, and it must be a DT_RPATH (`-Wl,--disable-new-dtags`), since a DT_RUNPATH does
  not reach the copies' own dependencies. CI installs neither: it runs every librados job in
  the release's builder, built from that release's Ceph image (`hack/image/builder.sh`,
  `run.sh`), and `hack/image/check.sh` runs `make check` in Tentacle's check image on any host.
- Host load: every go, make and golangci-lint command on this host, the agents' and the
  controller's, runs through `.claude/worktrees/phase-1-exec/.superpowers/tools/ctrl/gobuild.sh`,
  a host-wide semaphore of four slots (`GOBUILD_SLOTS`) with `GOFLAGS=-p=4 GOMAXPROCS=4`, so at
  most four builds or tests run at once. Never run them outside it. Uncapped parallel runs took
  the owner's desktop past a load of 600 on 2026-10-21.
- go-ceph comes from the jhoblitt/go-ceph fork through a `replace` in go.mod pinned to a
  commit on the fork's `rgw-go` integration branch; Dependabot does not follow a replace, so it
  is bumped by hand. Every pinned ref must be on `rgw-go`, and
  every change reaches `rgw-go` by PR into the fork, merged on green fork CI. Any PR opened
  on upstream ceph/go-ceph is merged into `rgw-go` first, unmodified, so its SHAs match. The fork's APIs sit behind the `ceph_preview` build tag,
  which every build, test and lint passes (Makefile `GO_TAGS`, .golangci.yml, CI).
- `docs/cgo-limitations.md` is the registry of go-ceph, librados and cgo limitations for
  the pure-Go question; add or update an entry whenever a task, review or benchmark finds one.
- `docs/rados-format-opportunities.md` is the registry of changes to radosgw's RADOS formats
  that would improve performance while staying S3-compliant; add an entry whenever work meets
  one. rgw-go keeps the formats byte-identical, and recording an entry never blocks a task.
- `docs/ceph-upstream-bugs.md` is the registry of defects in upstream ceph/ceph that rgw-go
  meets (radosgw, the RGW classes, librados, librbd, the OSD, the monitors, the manager); add
  or update an entry, with evidence at a named release tag, whenever work meets one, and share
  it with rgw-rs. Every entry's **Upstream** line links its tracker.ceph.com issues and
  upstream PRs; update it in the same change that files, finds or closes one.
- rgw-go does not copy radosgw's broken behaviour. Where Ceph has merged a fix, implement the
  whole fix on both releases, whether or not Squid or Tentacle has it, and also where it refuses a
  request that they serve. Never propose a weakened form or a wait for the oldest supported
  release; only the owner departs from a merged fix (owner, 2026-12-25). RADOS formats stay
  byte-identical (design spec, section 8).
- Every behaviour that differs from radosgw is recorded in `docs/differences.md` in the same
  change that introduces it; a feature rgw-go will not implement is recorded in
  `docs/exclusions.md`.
- `docs/porting-process.md` is the registry of planning and orchestration problems in the port;
  add or update an entry whenever planning or managing the work costs rework, stalls, or needs the
  owner. A process and planning review reads it at the end of each phase, before the next phase's
  tasks are planned, and again at the end of phase 3, which also decides on skill changes.
- Never use the ambient kubectl or Ceph cluster. Cluster tests use disposable rooket clusters,
  `make cluster-up RELEASE=squid|tentacle` (hack/rooket/), reached only through `rooket k`
  with `ROOKET_NAME=rgw-go-<release>`.
- Any test may write RADOS directly for its setup, and read RADOS directly for its results (owner,
  2026-12-23): whole states, damaged ones, and those a dead or a running radosgw leaves half done,
  before rgw-go acts or while it is held in the middle of a request.
- Specs labeled `cephtest.CheckCluster` run with `make check-cluster RELEASE=squid|tentacle` on
  `rgw-go-<release>-shared`, which `make cluster-shared` attaches a checkout to; never take one
  down by hand.
- Implementation tasks go to Opus 5.5 code-workers in worktrees; judgment stays on the
  session model.
- `docs/exclusions.md` and `docs/differences.md` are canonical for rgw-rs too: announce every
  material change to either to the rgw-rs Claude session.
- Design: docs/superpowers/specs/2026-09-25-rgw-go-design.md. Plans: docs/superpowers/plans/.
- Progress is shown as a flood bar: `pitmaster status`, which renders the board beside it. The
  owner asks for the bar by name, as "the task flood bar". The board is pitmaster's
  (github.com/jhoblitt/pitmaster): each task's title, unit tag, dependencies, criteria and state
  live in its log on the `pitmaster-state` branch, and only the `pitmaster` command writes them.
  The plans say how a task is done; editing one changes nothing on the board. A pull request
  needs no task, and merging one finishes none. The tasks finished before the board began are
  `done` and `!forced`: nobody accepted them against criteria.

## Working rules (end-of-phase-1 review, docs/porting-process.md)

- A review finding is fixed in the PR whose review found it. One truly outside the PR's change
  becomes a numbered plan task before that PR merges; a ledger line is never its only record
  (PP-12).
- Unrelated changes never share a PR, and one task may ship as several PRs (PP-13).
- Every defect found is public: it goes into `docs/ceph-upstream-bugs.md`, and each possible
  security defect is also sent on for reproduction and disclosure, which the entry's Upstream
  line records as "sent for reproduction and disclosure". Never ask the owner about disclosure,
  and never link the private disclosure gists from the registry (PP-4).
- The parity ledgers and their tooling are a regression test, not a security boundary: harden
  them against honest mistakes only. Adversarial review is for the security boundaries the spec
  names (PP-14), and every change to the request path the design spec's threat model lists is
  one: anything an untrusted byte reaches, from the frontend to the cgo boundary (owner,
  2026-10-31).
- An instruction to act once a condition holds is the go-ahead: when it holds, check what can be
  observed (agents drained, sessions idle, load, running processes) and act, without asking
  again (PP-16).
- Every rgw-go fix, where it is reasonable, carries an s3-tests test that covers it, merged into
  jhoblitt/ceph's `rgw-go-s3tests` branch as part of the task. A task that changes s3-tests also
  moves the s3-tests pin itself, with the known-differences and deselect lines the move needs; no
  note defers the move to a later bump (PP-19).
- Where a spec on a real cluster holds the driver to a promise, the layers above do not handle its
  breach. An answer rgw-go does not expect or cannot read fails the request; it is never read as
  empty or as success.
- A citation of Ceph source is a GitHub link pinned to the tag or commit it was written against:
  in Markdown a link such as
  [rgw_op.cc:6902-6904](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_op.cc#L6902-L6904),
  in a Go comment the raw URL. rgw-go's own code is cited as a plain `path:line`. `make citecheck`
  checks them, and no other notation is used. Until unit CL's sweep (CL4) reaches a package, its
  Go comments keep their plain form, unchecked.
- Dependencies, conflicts and priorities live on the pitmaster board only; plan files do not state
  them. Take the next task from `pitmaster next`.
