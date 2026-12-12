# hand.txt — basis notes

Derivation of `/home/jhoblitt/tmp-claude-personal/rgw-go-gate/hand.txt`: the
hand-kept record of rgw-go phase 2 as it stood at adoption.

A row exists in `hand.txt` only if it has a line in "Verified rows" below.

## Status

- [x] Format check against the real parser
- [x] Task universe from the plans
- [x] The spine: the controller's own phase2-state.txt
- [x] Ledger pass
- [x] Merged pull request cross-check
- [x] Verified rows
- [x] Dry run: the close count equals the `done` count

## Format check

Checked by running the parser, not by reading it:
`/home/jhoblitt/tmp-claude-personal/rgw-go-gate/pitmaster migrate --dry-run`
over a probe file, `/home/jhoblitt/tmp-claude-personal/rgw-go-gate/handwork/probe.txt`.

**A trailing `  # <basis>` after a row is NOT tolerated. The row is dropped.**
`parseHand` splits on `strings.Fields` and refuses anything but exactly two
fields (`internal/task/migrate.go:374-377` on `main` of
`/home/jhoblitt/github/pitmaster`). The probe's two `done` rows — one bare, one
with a trailing comment — produced `1 closed at adoption` and:

    warn  unparsed  handwork/probe.txt:2: the record "BC-17 done  # B-bucket-config/progress.md:26" does not read as a task id and one of done or busy
    warn  unparsed  handwork/probe.txt:6: the record "V22 busy  # trailing comment on a busy row" does not read as a task id and one of done or busy

Every row of the pre-existing `hand.txt` (kept as `hand.txt.regex-prior` in the
scratch directory `handwork/` — the gate directory is read-only to the sandbox,
so the copy lives at `handwork/hand.txt.regex-prior`) carried such a comment, so
the migration would have closed nothing. `hand.txt` therefore carries bare
`<id> <state>` rows and each row's basis lives here. A whole-line `#` comment IS
skipped (probe line 1), so the file's header block is safe.

Second finding from the same run: **ids are case-sensitive and the lowercase
suffix is part of the id.** `BC-28A` draws
`the record names "BC-28A", which is not an id this grammar spells`, because the
grammar is `[A-Za-z]+(?:-?[0-9]+[a-z]?|-[a-z]+)` and the plan heading is
`BC-28a`. The prior script upper-cased every id, so its `BC-28A`, `BC-13C`,
`C10A`, `L5A`, `V13A`, `V15B`, `WP-20B` and the rest named nothing. Every row
here is spelled as the plan heading spells it; nothing is case-folded.

## Task universe

264 ids, taken from the parser rather than from a regex of my own: with an empty
hand file every definition comes back as an `unrecorded` finding, and that list
is `handwork/universe.txt` (264 lines). The brief's count of 264 is confirmed.

The plan files were read from a ref, never from the stale clone:
`git show origin/pitmaster-config:docs/superpowers/plans/2026-10-13-phase-2/<f>`
into `handwork/plans/`, which seeds 264. `git diff origin/main
origin/pitmaster-config -- docs/superpowers/plans/2026-10-13-phase-2/` is
**empty**, so the two refs agree on the universe, and the final verification run
used the `tasks-check` worktree's own checkout of that directory, which also
seeds 264.

Every row's id was checked for membership in that file. An id outside it is not
written, whatever any record says — which is what drops `V12b-p` below.

## The spine: the controller's own hand-kept record

The ledgers led to a file the brief does not name:
`/home/jhoblitt/github/rgw-go/.claude/worktrees/phase-1-exec/.superpowers/sdd/00-index/phase2-state.txt`.
Its own header declares exactly the format pitmaster reads:

    # Phase 2 task states for tools/phase2_bar.py: "<ID> done|busy", the last line per task wins.
    # done = merged; busy = dispatched, in review, or open as a PR. No line = waiting.

It is append-only, 322 records over 324 lines, and the ledgers record each
append to it (`00-index/progress.md:553`, `:671`, `:925`, `:945`, `:953`,
`:971`, `:972`). Folded to its last word per task it gives **180 done, 6 busy,
79 of the 264 ids with no record** — which is precisely what
`internal/task/migrate.go` reports having been measured against: "the 180
records the file marks done and the 179 tasks this closes: the odd one is
`V12b-p`", and "79 of the first consumer's 264 ids". So this file, folded, IS
the record the design was measured on, and it is the spine of `hand.txt`.

It is not the whole answer, because it is stale: its last write is 2026-11-28,
the ledgers run to 2026-12-01, and the forge has merges to 2026-12-12. Three
corrections follow, and nothing else was changed.

### Correction 1 — `V12b-p` dropped (no row)

`phase2-state.txt:214` then `:218` record `V12b-p busy` then `V12b-p done`. No
plan heading declares `V12b-p`, it is absent from `universe.txt`, and the
grammar cannot spell it. `migrate.go` names this exact id as the one record of
180 that it refuses to close. A row would name no task, so there is none. (The
real `V12b` is a separate id, declared in the plans, recorded done at
`phase2-state.txt:204`, and it has a row.)

### Correction 2 — `F16` dropped (no row, and see "Needs the owner")

`phase2-state.txt` marks F16 done. The ledger says it never merged:

    F-floor-19.2.7/progress.md:154  - Task F16: SUPERSEDED by F18 (owner, 2026-10-14); its agent was stopped
    F-floor-19.2.7/progress.md:153  F16 marked superseded, graph regenerated (144 tasks)
    F-floor-19.2.7/progress.md:201  Unit F code tasks: all merged (F16 superseded)

No merged pull request names F16 (its would-be work is F18's, #310 numbered the
supersession). `done` means merged, F16 did not merge, and a `done` row would
close a task on a basis the ledgers contradict. Left out.

### Correction 3 — 17 tasks finished, and 2 started, after the fold's last write

Added as `done`, each with a ledger line naming the merge AND a merged pull
request whose branch names the task: **F27, F28, F29, F30, F34, F35, F41, F43,
S15, S16, V25, V27, V32, WP-31, WP-36, WP-37, WP-38**. Five of those (S15, S16,
V25, V27, WP-31) the fold still carried as `busy`; twelve it had no record of at
all.

Added as `busy`: **F24** (`00-index/progress.md:1964`, "NOT SHIPPING F24 YET:
its round-2 gate is still in flight", and `:2009` its gate queued behind the
build lock) and **V33** (`:1991`, "V33-V35 are not merged yet", `:2009` its gate
queued). Neither has a merged pull request: no branch or title in the 727 merged
pull requests names them, and nothing merged after 2026-12-01 is phase 2 task
work at all — the eleven later merges are `upstream-links`, dependabot bumps, CI
and the pitmaster config itself.

`C13` stays `busy`, which the fold already said, and the check mattered: its
first pull request DID merge (`00-index/progress.md:1396`, "#697 MERGED (C13 PR
(a), 93ce9cb). Phase 2: C13's first PR is in"). It is a nine-behaviour task over
two files and `test/integration/lc_test.go` was never created, so the merge of
part (a) is not the task. A `done` row here would have been the expensive kind
of error.

## Traps this record steps around

- **A phase 1 branch of the same spelling.** `t3-compressed-population` (#63),
  `t8-image` (#66), `t9-release` (#147), `t10-rook-nightly` (#234) are phase 1's
  unit-T task numbers, a different namespace from phase 2's `T-gate-tooling`
  ids. Pull request evidence is therefore floored at 2026-10-13, the plan
  directory's own date.
- **A plan pull request that only numbers a task.** `#619 MERGED (T-8
  numbered)`, `#572` (plan T-6), `#670` (plan V26), `#677` (plan V30), `#682`
  (plan V31), `#693`/`#700` (numbering V34/V35), `#706` (plan F36-F38), `#708`
  (plan F39/F40), `#710` (plan F41), `#721` (plan F49/F50), `#728` (numbering
  V37-V41, WP-41, T-9, T-10), `#683` (plan S17/S18), `#660` (plan BC-32).
  Branches beginning `plan-` and titles beginning `docs(plan)` are classified
  separately and never count as a task finishing. This is what keeps V26,
  V28-V31, V34-V41, T-9, T-10, S17, S18, BC-32, F36-F40, F49, F50 and WP-39,
  WP-40 out of the file.
- **"dispatched" that means a plan writer, not the work.** `PLAN V34 writer
  dispatched`, `PLAN S17/S18 DISPATCHED`, `Six tasks dispatched for drafting`,
  and `so T-10 is dispatched` — which reads as a task dispatch and is the
  numbering of T-10 on the strength of a review verdict (`00-index:1933`,
  confirmed by `:1986`: "all eight task IDs resolve ... T-9 and T-10 in
  `T-gate-tooling.md`"). None of these starts the work.
- **A merge asserted in an aside.** `scanLedgers`' clause rule is reimplemented
  in `handwork/basis.py` so a line like `- Task BC-19: dispatched (BC-18 merged
  in #403)` cannot corroborate BC-19.
- **A Ceph version string read as a task.** `Squid v19.2.7` matched V19 and
  `ginkgo to v2.34.0` matched V2 until the matcher refused a digit-dot tail.
  V2's and V19's real pull requests are `v2-meta-olh` (#339) and
  `v19-replay-lock-guard` (#611).
- **A multi-PR task's part branches.** `c1a-`/`c1b-`, `l1a-`/`l1b-`/`l1c-`,
  `wp10a-`/`wp10b-`, `f5f6-` carry a part letter, so a plain `c1`/`l1`/`wp10`
  match misses them; the matcher accepts a part letter only where the lettered
  spelling is not itself a declared task, so `bc28a-ownership-type` still counts
  for `BC-28a` and never for `BC-28`.
- **The `X<N>` queue series and bare `Task <N>` numbering.** `X-followups` and
  the phase 1 unit ledgers (`A-auth`, `G-gateway-core`, `P-multipart`,
  `W-object-write`, `R-object-read`, `M-metadata-plane`, `N-admin-api`,
  `Z-authorization`, `T-gates-benchmarks`) carry ids and `Task <N>` numbers that
  are not phase 2 plan ids. Nothing from them reaches this file except where the
  id itself is a phase 2 id in `universe.txt`: an `X42` or a bare `Task 9` is
  left out.

## Verification run

From `/home/jhoblitt/github/rgw-go/.claude/worktrees/tasks-check`, writing
nothing:

    pitmaster migrate --dry-run --repo . \
      --plans docs/superpowers/plans/2026-10-13-phase-2 \
      --hand /home/jhoblitt/tmp-claude-personal/rgw-go-gate/hand.txt \
      --ledgers .../phase-1-exec/.superpowers/sdd \
      --shipments /home/jhoblitt/tmp-claude-personal/rgw-go-gate/ship.yml \
      --since 2026-12-01T00:00:00Z --actor jhoblitt --log-level error

    264 definitions seeded; would write:
        69 registered
       195 closed at adoption
        21 shipped, from the reviewed table

195 closes against 195 `done` rows, and 69 registered against 264 − 195: no row
was dropped. 66 `unrecorded` findings, which is exactly the 66 ids with no row.
Of the 14 `unparsed` findings, **none** names `hand.txt`; all 14 are
`Depends on:` declarations in the plan files.

## Verified rows

195 `done`, 3 `busy`. The ledger location is, in order of preference, the line
pitmaster's own corroboration rule finds (the task is the line's subject and its
own clause asserts a numbered merge), then a line in one of the ledgers' other
finish spellings, then one read by hand where neither rule reaches the sentence
that settles it. Every id also carries its `phase2-state.txt` line, which is the
spine and is not repeated per row.

| id | row | ledger line | merged pull request | basis |
| --- | --- | --- | --- | --- |
| `BC-10` | done | B-bucket-config/progress.md:58 <br>the ledgers' other finish spelling | #374 bc10-website-lib | both |
| `BC-11` | done | - | #369 bc11-website-ops | pull request only |
| `BC-12` | done | B-bucket-config/progress.md:118 <br>pitmaster's own rule: the task is the line's subject and its clause asserts the merge | #407 bc12-website-routes | both |
| `BC-13` | done | B-bucket-config/progress.md:129 <br>pitmaster's own rule: the task is the line's subject and its clause asserts the merge | #410 bc13b-website-request, #409 bc13a-website-apis-vhost | both |
| `BC-13c` | done | B-bucket-config/progress.md:236 <br>pitmaster's own rule: the task is the line's subject and its clause asserts the merge | #490 bc13c-website-wiring | both |
| `BC-14` | done | B-bucket-config/progress.md:197 <br>the ledgers' other finish spelling | #460 bc14-website-retarget | both |
| `BC-15` | done | B-bucket-config/progress.md:211 <br>the ledgers' other finish spelling | #465 bc15b-website-serve, #464 bc15a-website-html | both |
| `BC-16` | done | B-bucket-config/progress.md:282 <br>pitmaster's own rule: the task is the line's subject and its clause asserts the merge | #515 bc16-website-gate | both |
| `BC-17` | done | B-bucket-config/progress.md:35 <br>the ledgers' other finish spelling | #354 bc17-block-xml | both |
| `BC-18` | done | B-bucket-config/progress.md:105 <br>pitmaster's own rule: the task is the line's subject and its clause asserts the merge | #403 bc18-block-ops | both |
| `BC-19` | done | - | #412 bc19-block-routes | pull request only |
| `BC-2` | done | - | #342 bc2-cors-types | pull request only |
| `BC-20` | done | B-bucket-config/progress.md:49 <br>the ledgers' other finish spelling | #367 bc20-policy-status | both |
| `BC-21` | done | B-bucket-config/progress.md:121 <br>pitmaster's own rule: the task is the line's subject and its clause asserts the merge | #408 bc21-policy-status-route | both |
| `BC-22` | done | - | #607 bc22-publicaccess-gate | pull request only |
| `BC-23` | done | B-bucket-config/progress.md:53 <br>the ledgers' other finish spelling | #372 bc23-sse-config | both |
| `BC-24` | done | - | #382 bc24-encryption-ops | pull request only |
| `BC-25` | done | B-bucket-config/progress.md:155 <br>the ledgers' other finish spelling | #436 bc25-encryption-routes | both |
| `BC-28a` | done | - | #395 bc28a-ownership-type | pull request only |
| `BC-28b` | done | B-bucket-config/progress.md:143 <br>the ledgers' other finish spelling | #431 bc28b-s3tests-pin, #414 bc28b-ownership-dispatch | both |
| `BC-28c` | done | B-bucket-config/progress.md:227 <br>pitmaster's own rule: the task is the line's subject and its clause asserts the merge | #482 bc28c-ownership-acl, #480 bc28c-ownership-ops | both |
| `BC-29` | done | - | #457 bc29-form-reader | pull request only |
| `BC-3` | done | - | #399 bc3-cors-ops | pull request only |
| `BC-30` | done | - | #397 bc30-post-policy | pull request only |
| `BC-30b` | done | B-bucket-config/progress.md:284 <br>pitmaster's own rule: the task is the line's subject and its clause asserts the merge | #517 bc30b-shared-readers | both |
| `BC-31` | done | B-bucket-config/progress.md:163 <br>the ledgers' other finish spelling | #440 bc31-sigv2-rgwx-uid, #439 bc31-browser-upload-creds | both |
| `BC-35` | done | B-bucket-config/progress.md:262 <br>pitmaster's own rule: the task is the line's subject and its clause asserts the merge | #509 bc35-retitle-retries | both |
| `BC-4` | done | B-bucket-config/progress.md:256 <br>pitmaster's own rule: the task is the line's subject and its clause asserts the merge | #505 bc4-cors-refusal | both |
| `BC-5` | done | - | #349 bc5-preflight-signing | pull request only |
| `BC-6` | done | B-bucket-config/progress.md:245 <br>pitmaster's own rule: the task is the line's subject and its clause asserts the merge | #501 bc6-cors-routes | both |
| `BC-7` | done | B-bucket-config/progress.md:218 <br>pitmaster's own rule: the task is the line's subject and its clause asserts the merge | #479 bc7-cors-response-headers | both |
| `BC-8` | done | - | #568 bc8-cors-recording | pull request only |
| `BC-9` | done | B-bucket-config/progress.md:38 <br>the ledgers' other finish spelling | #356 bc9-website-type | both |
| `C1` | done | C-lifecycle/progress.md:18 <br>C1 task loop COMPLETE pending merges | #426 c1b-lifecycle-xml, #425 c1a-lifecycle-encodings | both |
| `C10a` | done | C-lifecycle/progress.md:105 <br>the ledgers' other finish spelling | #478 c10a-lc-abort, #477 c10a-lc-bucket | both |
| `C10b` | done | C-lifecycle/progress.md:116 <br>the ledgers' other finish spelling | #511 v12b-p-c10b-findings, #497 c10b-lc-versioned, #496 c10b-a-lc-current, #495 c10b-p2-await-plain, #494 c10b-p1-olh-mtime | both |
| `C11` | done | C-lifecycle/progress.md:137 <br>pitmaster's own rule: the task is the line's subject and its clause asserts the merge | #514 c11-lc-transition, #513 c11-linkversion-cancel | both |
| `C12` | done | 00-index/progress.md:988 <br>the ledgers' other finish spelling | #649 c12c-lifecycle-worker-parity, #613 c12a-object-lock-parity | both |
| `C14` | done | 00-index/progress.md:897 <br>the ledgers' other finish spelling | #634 c14-rule-id-encoding | both |
| `C15` | done | 00-index/progress.md:925 <br>the ledgers' other finish spelling | #641 c15-lifecycle-headers-more-ops | both |
| `C2` | done | W-object-write/progress.md:31 <br>the ledgers' other finish spelling | #437 c2-lifecycle-eval | both |
| `C3` | done | - | #418 c3-cls-rgw-lc-client | pull request only |
| `C4` | done | C-lifecycle/progress.md:40 <br>the ledgers' other finish spelling | #430 c4-fakerados-lc | both |
| `C5` | done | C-lifecycle/progress.md:48 <br>the ledgers' other finish spelling | #444 c5-lc-shard-store | both |
| `C6` | done | - | #456 c6b-lifecycle-get, #455 c6-lifecycle-ops | pull request only |
| `C7` | done | C-lifecycle/progress.md:63 <br>the ledgers' other finish spelling | #451 c7-lc-entry-effects | both |
| `C8` | done | 00-index/progress.md:855 <br>the ledgers' other finish spelling | #620 c8-lifecycle-headers | both |
| `C9` | done | C-lifecycle/progress.md:94 <br>the ledgers' other finish spelling | #471 c9-lc-worker | both |
| `CL1` | done | F-floor-19.2.7/progress.md:87 <br>pitmaster's own rule: the task is the line's subject and its clause asserts the merge | #297 cl1-citecheck-links | both |
| `CL2` | done | F-floor-19.2.7/progress.md:126 <br>pitmaster's own rule: the task is the line's subject and its clause asserts the merge | #303 cl2-markdown-links | both |
| `CL3` | done | F-floor-19.2.7/progress.md:128 <br>pitmaster's own rule: the task is the line's subject and its clause asserts the merge | #305 cl3-go-comments | both |
| `CL4` | done | F-floor-19.2.7/progress.md:209 <br>pitmaster's own rule: the task is the line's subject and its clause asserts the merge | #334 cl4-fix-resolver, #333 cl4-enforce, #324 cl4-auth, #323 cl4-driver, #322 cl4-small, #321 cl4-meta | both |
| `CL5` | done | F-floor-19.2.7/progress.md:161 <br>pitmaster's own rule: the task is the line's subject and its clause asserts the merge | #312 cl5-markdown-plain | both |
| `CL6` | done | F-floor-19.2.7/progress.md:210 <br>pitmaster's own rule: the task is the line's subject and its clause asserts the merge | #320 cl6-content | both |
| `F1` | done | F-floor-19.2.7/progress.md:14 <br>pitmaster's own rule: the task is the line's subject and its clause asserts the merge | #282 f1-spec-floor | both |
| `F10` | done | F-floor-19.2.7/progress.md:10 <br>pitmaster's own rule: the task is the line's subject and its clause asserts the merge | #283 f10-goldens-1927 | both |
| `F11` | done | F-floor-19.2.7/progress.md:140 <br>pitmaster's own rule: the task is the line's subject and its clause asserts the merge | #307 f11-squid-19.2.7 | both |
| `F12` | done | F-floor-19.2.7/progress.md:70 <br>pitmaster's own rule: the task is the line's subject and its clause asserts the merge | #291 f12-guardhead-instance | both |
| `F13` | done | F-floor-19.2.7/progress.md:121 <br>pitmaster's own rule: the task is the line's subject and its clause asserts the merge | #304 f13-unsigned-renamed-prefix | both |
| `F14` | done | F-floor-19.2.7/progress.md:105 <br>pitmaster's own rule: the task is the line's subject and its clause asserts the merge | #299 f14-complete-version-501 | both |
| `F15` | done | F-floor-19.2.7/progress.md:148 <br>pitmaster's own rule: the task is the line's subject and its clause asserts the merge | #308 f15-sigv2-relabel | both |
| `F17` | done | F-floor-19.2.7/progress.md:179 <br>pitmaster's own rule: the task is the line's subject and its clause asserts the merge | #314 f17-sigv2-split | both |
| `F18` | done | F-floor-19.2.7/progress.md:191 <br>pitmaster's own rule: the task is the line's subject and its clause asserts the merge | #318 f18-xamz-only | both |
| `F19` | done | F-floor-19.2.7/progress.md:201 <br>pitmaster's own rule: the task is the line's subject and its clause asserts the merge | #319 f19-sigv2-header-query | both |
| `F2` | done | F-floor-19.2.7/progress.md:20 <br>pitmaster's own rule: the task is the line's subject and its clause asserts the merge | #284 f2-registry-1927 | both |
| `F20` | done | F-floor-19.2.7/progress.md:184 <br>pitmaster's own rule: the task is the line's subject and its clause asserts the merge | #315 f20-partnumber | both |
| `F27` | done | 00-index/progress.md:1663 <br>MERGED EIGHT: ... #716 F27/F29 | #716 f27-f29-admin-rendering | both |
| `F28` | done | 00-index/progress.md:1663 <br>MERGED EIGHT: ... #714 F28 | #714 f28-instance-shard-bound | both |
| `F29` | done | 00-index/progress.md:1663 <br>MERGED EIGHT: ... #716 F27/F29 | #716 f27-f29-admin-rendering | both |
| `F3` | done | F-floor-19.2.7/progress.md:29 <br>pitmaster's own rule: the task is the line's subject and its clause asserts the merge | #286 f3-exclusions-1927 | both |
| `F30` | done | 00-index/progress.md:1563 <br>the ledgers' other finish spelling; also 00-index/progress.md:1663: MERGED EIGHT: #712 F30 | #723 f43-frontend-timeouts, #718 f30-s3tests-pin, #712 f30-frontend-deadlines | both |
| `F34` | done | 00-index/progress.md:1537 <br>MERGED #709 (F34/F35) | #709 f34-f35-meta-decoders | both |
| `F35` | done | 00-index/progress.md:1537 <br>MERGED #709 (F34/F35) | #709 f34-f35-meta-decoders | both |
| `F4` | done | F-floor-19.2.7/progress.md:78 <br>pitmaster's own rule: the task is the line's subject and its clause asserts the merge | #287 f4-sigv4-1927 | both |
| `F41` | done | 00-index/progress.md:1973 <br>the ledgers' other finish spelling; also 00-index/progress.md:1973: F41 MERGED - 26 today | #731 f41-flake-margin, #726 f41-metrics-read-bound | both |
| `F43` | done | 00-index/progress.md:2003 <br>#723 (F43) and #724 (WP-36) both carry NO s3-tests | #723 f43-frontend-timeouts | both |
| `F5` | done | F-floor-19.2.7/progress.md:79 <br>pitmaster's own rule: the task is the line's subject and its clause asserts the merge | - | ledger only |
| `F6` | done | F-floor-19.2.7/progress.md:80 <br>pitmaster's own rule: the task is the line's subject and its clause asserts the merge | - | ledger only |
| `F7` | done | F-floor-19.2.7/progress.md:81 <br>pitmaster's own rule: the task is the line's subject and its clause asserts the merge | #293 f7-reshard-enoent | both |
| `F8` | done | F-floor-19.2.7/progress.md:82 <br>pitmaster's own rule: the task is the line's subject and its clause asserts the merge | #294 f8-objlock-json | both |
| `F9` | done | F-floor-19.2.7/progress.md:106 <br>pitmaster's own rule: the task is the line's subject and its clause asserts the merge | #300 f9-instance-put-objlock | both |
| `L1` | done | L-object-lock/progress.md:11 <br>L1 task loop COMPLETE pending merges | #423 l1c-objectlock-eval, #422 l1b-objectlock-meta, #421 l1a-iso8601 | both |
| `L2` | done | L-object-lock/progress.md:29 <br>the ledgers' other finish spelling | #454 l2c-createbucket-acl, #453 l2b-createbucket-lock, #452 l2a-objectlock-config | both |
| `L3` | done | L-object-lock/progress.md:39 <br>pitmaster's own rule: the task is the line's subject and its clause asserts the merge | #491 l3-object-retention | both |
| `L4` | done | - | #573 l4-delete-enforcement | pull request only |
| `L5a` | done | L-object-lock/progress.md:50 <br>pitmaster's own rule: the task is the line's subject and its clause asserts the merge | #503 l5a-lock-write-path | both |
| `L5b` | done | 00-index/progress.md:552 <br>the ledgers' other finish spelling | #589 l5b-read-headers, #588 l5b-write-headers | both |
| `L6` | done | 00-index/progress.md:553 <br>the ledgers' other finish spelling | - | ledger only |
| `L7` | done | 00-index/progress.md:875 <br>the ledgers' other finish spelling | #628 l7-lock-condition-keys | both |
| `S1` | done | 00-index/progress.md:20 <br>the ledgers' other finish spelling | #331 s1-fakerados-method-tables | both |
| `S10` | done | 00-index/progress.md:1094 <br>the ledgers' other finish spelling | #662 s10-deny-condition-key-case | both |
| `S11` | done | 00-index/progress.md:877 <br>the ledgers' other finish spelling | #631 s11-xml-body-bound | both |
| `S12` | done | 00-index/progress.md:912 <br>the ledgers' other finish spelling | #638 s12-object-write-acl-tag-authz | both |
| `S13` | done | 00-index/progress.md:1148 <br>the ledgers' other finish spelling | #680 registry-sync-s13, #669 s13-copy-cmu-putobject-keys | both |
| `S14` | done | 00-index/progress.md:934 <br>the ledgers' other finish spelling | #686 s14-deny-request-context | both |
| `S15` | done | 00-index/progress.md:1423 <br>the ledgers' other finish spelling; also 00-index/progress.md:1423: #698 MERGED (S15, e200471) | #698 s15-complete-under-acl-deny | both |
| `S16` | done | 00-index/progress.md:1444 <br>the ledgers' other finish spelling; also 00-index/progress.md:1444: S16 MERGED as #705 (19 checks green) | #705 s16-repeated-tag-key | both |
| `S2` | done | 00-index/progress.md:15 <br>the ledgers' other finish spelling | #330 s2-route-sets | both |
| `S3` | done | 00-index/progress.md:33 <br>the ledgers' other finish spelling | #715 wp31-copy-tagging-directive, #686 s14-deny-request-context, #663 wp32-complete-multipart-encryption, #643 s9-deny-condition-eval, #641 c15-lifecycle-headers-more-ops, #638 s12-object-write-acl-tag-authz, #636 wp29-empty-ssec-algorithm, #634 c14-rule-id-encoding, #626 t7-s3tests-venv-pin, #620 c8-lifecycle-headers, #610 wp28-header-control-bytes, #589 l5b-read-headers, #588 l5b-write-headers, #582 wp13-checksum-reads, #577 s3tests-pin-5018895083e, #569 s7-xml-schema-scanner, #567 wp7-checksum-headers, #508 v11-s3tests-pin, #502 wp21-layout, #501 bc6-cors-routes, #491 l3-object-retention, #479 bc7-cors-response-headers, #476 v13d-mfa-header, #473 t2b-lc-modes, #470 v14b-list-encoding, #469 v14b-list-versions, #465 bc15b-website-serve, #464 bc15a-website-html, #457 bc29-form-reader, #454 l2c-createbucket-acl, #453 l2b-createbucket-lock, #452 l2a-objectlock-config, #436 bc25-encryption-routes, #431 bc28b-s3tests-pin, #414 bc28b-ownership-dispatch, #412 bc19-block-routes, #410 bc13b-website-request, #408 bc21-policy-status-route, #407 bc12-website-routes, #384 s3tests-pin-7cfa64a, #376 docs-claude-s3tests-pin, #353 v10-bucket-versioning, #336 s3-ispublic, #330 s2-route-sets, #325 s3tests-pin-ab228b1, #324 cl4-auth, #318 f18-xamz-only, #315 f20-partnumber, #298 t5-keyformat-registry, #275 x41-parity-ledgers | both |
| `S4` | done | 00-index/progress.md:30 <br>the ledgers' other finish spelling | #335 s4-class-methods-at-setup | both |
| `S5` | done | - | #343 s5-ignore-public-acls-swift | pull request only |
| `S6` | done | 00-index/progress.md:46 <br>pitmaster's own rule: the task is the line's subject and its clause asserts the merge | #346 s6-one-choose-from | both |
| `S7` | done | 00-index/progress.md:497 <br>All four stalled tasks (S7, BC-8, WP-7, L4) now MERGED | #569 s7-xml-schema-scanner | both |
| `S8` | done | 00-index/progress.md:792 <br>the ledgers' other finish spelling | #614 s8-notaction-deny | both |
| `S9` | done | 00-index/progress.md:945 <br>the ledgers' other finish spelling | #643 s9-deny-condition-eval | both |
| `SM1` | done | 00-index/progress.md:714 <br>the ledgers' other finish spelling | #601 sm1-goceph-service-map | both |
| `SM2` | done | 00-index/progress.md:671 <br>the ledgers' other finish spelling | #596 sm2-radosgw-readers | both |
| `SM3` | done | 00-index/progress.md:891 <br>the ledgers' other finish spelling | #633 sm3-service-registrar | both |
| `SM4` | done | 00-index/progress.md:1020 <br>the ledgers' other finish spelling | #652 sm4-service-map-register, #651 sm4-harness-off-switch | both |
| `SM5` | done | 00-index/progress.md:1048 <br>the ledgers' other finish spelling | #655 sm5-service-map-parity | both |
| `SM6` | done | 00-index/progress.md:1072 <br>the ledgers' other finish spelling | #659 sm6-goceph-servicemap-race | both |
| `T-1` | done | T-gate-tooling/progress.md:25 <br>the ledgers' other finish spelling | #438 t1-pr-gate-sets | both |
| `T-2` | done | T-gate-tooling/progress.md:45 <br>pitmaster's own rule: the task is the line's subject and its clause asserts the merge | #473 t2b-lc-modes, #468 t2a-harness-move | both |
| `T-3` | done | 00-index/progress.md:806 <br>the ledgers' other finish spelling | #616 t3-storage-class-copies | both |
| `T-4` | done | 00-index/progress.md:953 <br>the ledgers' other finish spelling | #644 t4-bench-profiles-phase2 | both |
| `T-5` | done | F-floor-19.2.7/progress.md:88 <br>pitmaster's own rule: the task is the line's subject and its clause asserts the merge | #298 t5-keyformat-registry | both |
| `T-6` | done | 00-index/progress.md:517 <br>the ledgers' other finish spelling | #583 process-pp50-53 | both |
| `T-7` | done | 00-index/progress.md:865 <br>the ledgers' other finish spelling | #626 t7-s3tests-venv-pin | both |
| `T-8` | done | 00-index/progress.md:915 <br>the ledgers' other finish spelling | #639 t8-freeze-python-minor | both |
| `V0` | done | V-versioning/progress.md:63 <br>pitmaster's own rule: the task is the line's subject and its clause asserts the merge | #380 v0-exec-reply | both |
| `V1` | done | V-versioning/progress.md:23 <br>pitmaster's own rule: the task is the line's subject and its clause asserts the merge | #521 rooket-action-v1, #341 v1-cls-rgw-olh | both |
| `V10` | done | - | #353 v10-bucket-versioning | pull request only |
| `V11` | done | V-versioning/progress.md:286 <br>pitmaster's own rule: the task is the line's subject and its clause asserts the merge | #508 v11-s3tests-pin, #507 v11-versioned-writes | both |
| `V12a` | done | V-versioning/progress.md:315 <br>pitmaster's own rule: the task is the line's subject and its clause asserts the merge | #518 v12a-versioned-deletes | both |
| `V12b` | done | V-versioning/progress.md:276 <br>pitmaster's own rule: the task is the line's subject and its clause asserts the merge | #511 v12b-p-c10b-findings, #504 v12b-admin-versioned | both |
| `V13a` | done | - | #393 v13a-otp-check | pull request only |
| `V13b` | done | V-versioning/progress.md:108 <br>the ledgers' other finish spelling | #448 v13b-otp-check | both |
| `V13c` | done | 00-index/progress.md:138 <br>the ledgers' other finish spelling | #467 v13c-mfa-verify | both |
| `V13d` | done | V-versioning/progress.md:218 <br>pitmaster's own rule: the task is the line's subject and its clause asserts the merge | #476 v13d-mfa-header | both |
| `V14a` | done | V-versioning/progress.md:308 <br>pitmaster's own rule: the task is the line's subject and its clause asserts the merge | #512 v14a-versioned-reads | both |
| `V14b` | done | V-versioning/progress.md:176 <br>the ledgers' other finish spelling | #470 v14b-list-encoding, #469 v14b-list-versions | both |
| `V15a` | done | 00-index/progress.md:650 <br>the ledgers' other finish spelling | #595 v15a-versioning-recording | both |
| `V15b` | done | V-versioning/progress.md:317 <br>the ledgers' other finish spelling | #646 v15b-cross-gateway-2, #645 v15b-cross-gateway-1 | both |
| `V15c` | done | 00-index/progress.md:998 <br>the ledgers' other finish spelling | #650 v15c-registry-reproduced | both |
| `V16` | done | 00-index/progress.md:636 <br>the ledgers' other finish spelling | #593 v16-concurrent-delete | both |
| `V17` | done | 00-index/progress.md:845 <br>the ledgers' other finish spelling | #617 v17-skipped-olh-updates | both |
| `V18` | done | 00-index/progress.md:836 <br>the ledgers' other finish spelling | #621 v18-link-after-delete | both |
| `V19` | done | - | #611 v19-replay-lock-guard | pull request only |
| `V2` | done | - | #339 v2-meta-olh | pull request only |
| `V20` | done | 00-index/progress.md:920 <br>the ledgers' other finish spelling | #640 v20-pending-removal-listable | both |
| `V21` | done | 00-index/progress.md:1116 <br>the ledgers' other finish spelling | #666 v21-replay-keeps-relinked-version, #379 registry-v21-legacy-version-keys | both |
| `V22` | done | 00-index/progress.md:1174 <br>the ledgers' other finish spelling | #671 v22-replay-removal-compare | both |
| `V23` | done | - | #681 v23-two-refused-deletes | pull request only |
| `V24` | done | 00-index/progress.md:1219 <br>the ledgers' other finish spelling | #679 v24-lc-listing-unlisted, #675 v24-deletebucket-unlisted, #674 v24-null-delete-no-orphan | both |
| `V25` | done | 00-index/progress.md:1671 <br>the ledgers' other finish spelling; also 00-index/progress.md:1671: #717 V25 MERGED, 19 green 0 failing | #717 v25-link-refuses-removal | both |
| `V27` | done | 00-index/progress.md:1545 <br>V27 is merged; the ruling landed there | #704 v27-null-delete-lock | both |
| `V32` | done | 00-index/progress.md:2010 <br>the ledgers' other finish spelling; also 00-index/progress.md:2010: V32 MERGED - 28 PRs today | #729 v32 | both |
| `V3a` | done | - | #401 v3a-versioned-index-keys | pull request only |
| `V3b` | done | V-versioning/progress.md:31 <br>pitmaster's own rule: the task is the line's subject and its clause asserts the merge | #350 registry-v3b-found-line, #347 v3b-fakerados-olh | both |
| `V4` | done | V-versioning/progress.md:51 <br>the ledgers' other finish spelling | #365 v4-olh-head | both |
| `V5a` | done | V-versioning/progress.md:80 <br>the ledgers' other finish spelling | #433 v5a-olh-index | both |
| `V5b` | done | V-versioning/progress.md:104 <br>the ledgers' other finish spelling | #445 v5b-setolh-unlink | both |
| `V5c` | done | V-versioning/progress.md:160 <br>the ledgers' other finish spelling | #466 v5c-olh-cond | both |
| `V6` | done | V-versioning/progress.md:127 <br>the ledgers' other finish spelling | #461 v6-head-follow | both |
| `V7a` | done | V-versioning/progress.md:208 <br>pitmaster's own rule: the task is the line's subject and its clause asserts the merge | #475 v7a-versioned-put | both |
| `V7b` | done | V-versioning/progress.md:254 <br>pitmaster's own rule: the task is the line's subject and its clause asserts the merge | #489 v7b-versioned-copy-complete-r | both |
| `V8a` | done | V-versioning/progress.md:195 <br>pitmaster's own rule: the task is the line's subject and its clause asserts the merge | #474 v8a-versioned-delete | both |
| `V8b` | done | V-versioning/progress.md:261 <br>the ledgers' other finish spelling | #493 v8b-admin-removals, #492 v8b-null-completion-r | both |
| `V8c` | done | V-versioning/progress.md:243 <br>the ledgers' other finish spelling | #484 v8c-b-delete-expect, #483 v8c-a-olh-null-replay | both |
| `V9` | done | V-versioning/progress.md:106 <br>the ledgers' other finish spelling | #446 v9-versioned-listings | both |
| `WP-1` | done | WP-write-path/progress.md:13 <br>pitmaster's own rule: the task is the line's subject and its clause asserts the merge | #340 wp1-cksum-types | both |
| `WP-10` | done | WP-write-path/progress.md:35 <br>MERGED #358 (WP-10 (a)) and (b) opened as #360 | #360 wp10b-compression-encode, #358 wp10a-compression-stage | both |
| `WP-11` | done | WP-write-path/progress.md:120 <br>the ledgers' other finish spelling | #443 wp11-copies | both |
| `WP-12` | done | WP-write-path/progress.md:128 <br>the ledgers' other finish spelling | #449 wp12-read-checksums | both |
| `WP-13` | done | 00-index/progress.md:520 <br>the ledgers' other finish spelling | #583 process-pp50-53, #582 wp13-checksum-reads | both |
| `WP-15` | done | 00-index/progress.md:819 <br>the ledgers' other finish spelling | #618 wp15-writepath-gate | both |
| `WP-16` | done | WP-write-path/progress.md:39 <br>the ledgers' other finish spelling | #364 wp16-otp-client | both |
| `WP-17` | done | - | #386 wp17-otp-emulator | pull request only |
| `WP-18` | done | WP-write-path/progress.md:74 <br>pitmaster's own rule: the task is the line's subject and its clause asserts the merge | #405 wp18b-op-section-table, #404 wp18a-driver-section-table | both |
| `WP-19` | done | WP-write-path/progress.md:141 <br>the ledgers' other finish spelling | #488 wp19-d-mfa-bounds, #487 wp19-c-otp-section, #486 wp19-b-fakerados-mtime, #485 wp19-a-otp-redact | both |
| `WP-2` | done | WP-write-path/progress.md:25 <br>pitmaster's own rule: the task is the line's subject and its clause asserts the merge | #352 wp2-cksum-combine | both |
| `WP-20` | done | - | #415 wp20-object-layout | pull request only |
| `WP-20b` | done | WP-write-path/progress.md:163 <br>pitmaster's own rule: the task is the line's subject and its clause asserts the merge | #506 wp20b-period-secret | both |
| `WP-21` | done | WP-write-path/progress.md:150 <br>the ledgers' other finish spelling | #502 wp21-layout | both |
| `WP-22` | done | - | #361 wp22-s3tests-select | pull request only |
| `WP-23` | done | - | #391 wp23-include-list | pull request only |
| `WP-24` | done | 00-index/progress.md:884 <br>the ledgers' other finish spelling | #629 wp24-layout-otp-gate | both |
| `WP-25` | done | - | #606 wp25-getobjectattributes-perms | pull request only |
| `WP-26` | done | - | #609 wp26-complete-encrypted | pull request only |
| `WP-27` | done | 00-index/progress.md:545 <br>the ledgers' other finish spelling | #587 wp27-encrypted-parts | both |
| `WP-28` | done | - | #610 wp28-header-control-bytes | pull request only |
| `WP-29` | done | 00-index/progress.md:904 <br>the ledgers' other finish spelling | #636 wp29-empty-ssec-algorithm | both |
| `WP-3` | done | - | #388 wp3-trailer-values | pull request only |
| `WP-30` | done | 00-index/progress.md:872 <br>the ledgers' other finish spelling | #627 wp30-copy-canonical-class | both |
| `WP-31` | done | 00-index/progress.md:1106 <br>the ledgers' other finish spelling; also 00-index/progress.md:1663: MERGED EIGHT: ... #715 WP-31 | #722 baseline-fold-wp31, #715 wp31-copy-tagging-directive | both |
| `WP-32` | done | 00-index/progress.md:1091 <br>the ledgers' other finish spelling | #663 wp32-complete-multipart-encryption | both |
| `WP-36` | done | 00-index/progress.md:2003 <br>#723 (F43) and #724 (WP-36) both carry NO s3-tests | #724 wp36 | both |
| `WP-37` | done | 00-index/progress.md:1663 <br>MERGED EIGHT: ... #713 WP-37/38 | #713 wp37-wp38-listparts-zlib | both |
| `WP-38` | done | 00-index/progress.md:1663 <br>MERGED EIGHT: ... #713 WP-37/38 | #713 wp37-wp38-listparts-zlib | both |
| `WP-4` | done | WP-write-path/progress.md:21 <br>pitmaster's own rule: the task is the line's subject and its clause asserts the merge | #348 wp4-block-encoders | both |
| `WP-5` | done | - | #383 wp5-checksum-contract | pull request only |
| `WP-6` | done | WP-write-path/progress.md:105 <br>the ledgers' other finish spelling | #434 wp6-checksum-requests | both |
| `WP-7` | done | - | #567 wp7-checksum-headers | pull request only |
| `WP-8` | done | WP-write-path/progress.md:101 <br>the ledgers' other finish spelling | #432 wp8-put-part-checksums | both |
| `WP-9` | done | WP-write-path/progress.md:117 <br>the ledgers' other finish spelling | #441 wp9-multipart-checksums | both |
| `C13` | busy | 00-index/progress.md:1396 <br>the ledgers' other finish spelling; also 00-index/progress.md:1396: #697 MERGED (C13 PR (a)): C13's FIRST PR is in | #697 c13-cross-gateway-lock | both |
| `F24` | busy | 00-index/progress.md:1964 <br>NOT SHIPPING F24 YET: its round-2 gate is still in flight | - | ledger only |
| `V33` | busy | 00-index/progress.md:1991 <br>V33-V35 are not merged yet | - | ledger only |

Three `done` rows show no pull request above, and two of the three do have one —
my matcher was conservative, not the record:

- `F5` and `F6` both merged in **#292 `f5f6-recomplete-etag`** (2026-10-14), a
  combined branch the per-id matcher does not spell. The ledger is explicit:
  `F-floor-19.2.7/progress.md:79` "Task F5: MERGED #292 (with F6...)" and `:80`
  "Task F6: MERGED #292 (with F5)".
- `L6` has no pull request of its own **by design**: `00-index/progress.md:539`
  rules "L6 ships in (a)", `:541` records the plan pull request #586 confirming
  it, and `:552` reports "#588 L5b (a) MERGED ...; L5b and L6 DONE". Its code
  merged inside L5b's #588.

## Needs the owner

One id, left out of `hand.txt`, where the two records genuinely disagree:

- **`F16`** — "the metadata sweep" task of unit F
  (`handwork/plans/F-floor-19.2.7.md:644`).
  - *For `done`:* the owner's own hand-kept `phase2-state.txt` marks it done,
    and unit F is otherwise complete, so the board reads F16 as settled.
  - *For no row:* the ledger says it was never merged —
    `F-floor-19.2.7/progress.md:154` "Task F16: SUPERSEDED by F18 (owner,
    2026-10-14); its agent was stopped", `:153` "F16 marked superseded", `:201`
    "Unit F code tasks: all merged (F16 superseded)". No merged pull request
    names it. Its definition carries no `Depends on:` field, so nothing in the
    graph waits behind it either way (the migration already flags that:
    `flagged F16 ... the definition carries no **Depends on:** field`).
  - *Why it is out rather than in:* `done` means merged and writes an
    undeletable `ClosedAtAdoption`; a task the owner superseded is finished as
    work but was never merged, and which of those the log should say is the
    owner's call, not mine. Omitting leaves it looking unstarted, which is the
    cheap direction.

## Doubts carried into rows that were written anyway

- **The 31 `done` rows resting on a pull request alone** (BC-11, BC-19, BC-2,
  BC-22, BC-24, BC-28a, BC-29, BC-3, BC-30, BC-5, BC-8, C1, C3, C6, L1, L4, S5,
  S7, V10, V13a, V19, V2, V23, V3a, WP-10, WP-17, WP-20, WP-22, WP-23, WP-25,
  WP-26, WP-28, WP-3, WP-5, WP-7 — less the four whose hand-read ledger lines
  are in the table). Each has a merged branch named for the task, merged after
  the plan's date, with a title describing that task's work, AND the owner's own
  `phase2-state.txt` marking it done. What is missing is only a ledger sentence
  in a spelling my rules catch. I am comfortable with these; a reviewer who
  wants a third witness has the branch name and the merge commit.
- **`C13 busy`.** Its part (a) merged, so a reader skimming for `#697 MERGED
  (C13 ...)` would call it done. I read the task definition
  (`handwork/plans/C-lifecycle.md:950`, nine behaviours across
  `objectlock_test.go` and `lc_test.go`) and only `objectlock_test.go` exists,
  covering cases 2-4. `busy` is right, but it is the row most likely to be
  challenged.
- **`F24` and `V33` as `busy` rather than omitted.** Both rest on ledger lines
  alone (no pull request ever opened that merged). If their worktrees were since
  abandoned they are closer to waiting than to busy — but `busy` is also what
  "dispatched, in review" means, and both were explicitly in flight behind a
  gate at the ledgers' last word. Neither choice can close a task wrongly, since
  `busy` writes no event.
- **The ledgers stop on 2026-12-01 and the record is dated "at adoption".** I
  checked the 11 pull requests merged after that date one by one; none is phase 2
  task work (`upstream-links`, `fix-ledgers-trigger`, `floodbar-memory`,
  `bugs-librados-segv`, `ci-core-capture`, `registry-ceph-json`, two dependency
  bumps, the Go builder bump, `pitmaster-config`, and `f41-flake-margin` #731,
  which is a test-margin fix to F41, already done). So no task finished in the
  gap, but that rests on reading those eleven, not on a record.
- **No ledger claims a merge the forge denies.** Every ledger merge assertion I
  relied on was looked up by number in the merged list, and all were present
  (#292, #298, #358, #360, #425, #426, #421-#423, #438, #472, #473, #568, #569,
  #573, #577, #582, #588, #589, #616, #626, #639, #643, #644, #697, #698, #705,
  #709, #712-#718, #723, #724, #726, #729, #731). The reverse check also came
  back clean: **no omitted id is named by a merged work pull request**, so no
  finished work is being recorded as unstarted.

## How to reproduce

Scripts in `/home/jhoblitt/tmp-claude-personal/rgw-go-gate/handwork/`, run with
`python3 -I`: `digest.py` and `perid.py` (ledger digests), `look.py <id>` (every
ledger mention of one id), `evidence.py <unit>` (per-id dossiers), `titles.py`
(id → plan heading), `prmap.py` + `pr.py` (merged pull requests by id and by
number), `fold.py` (fold `phase2-state.txt`), `basis.py` (the three-way basis
table), `write.py` (emit `hand.txt`), `notes_rows.py` (emit the table above).
