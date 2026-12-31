# Phase 2 plan set: index

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development to implement this plan task by task. The unit files carry the tasks; this index carries what binds them all.

**Goal:** Phase 2 of `docs/superpowers/specs/2026-09-25-rgw-go-design.md` §9: versioning, lifecycle and bucket configuration, served from the same RADOS state radosgw reads and writes.

**Architecture:** Each phase 2 feature is built bottom up in rgw-go's existing layers:
- the class client (`internal/cls/...`);
- the metadata types (`internal/meta`);
- the driver (`internal/driver`);
- the op (`internal/op`);
- the S3 handler (`internal/s3`);
- the admin API.

Every on-RADOS form is radosgw's at Squid v19.2.7 and Tentacle v20.2.4. The S3 behaviour above those forms is the correct S3 behaviour, with each difference from radosgw recorded as an exclusion.

**Tech Stack:** Go 1.27, go-ceph through the jhoblitt/go-ceph fork (`ceph_preview`), Ginkgo v2 and Gomega, the generated fakes of the design spec's section 10, disposable rooket clusters.

**Spec:** `docs/superpowers/specs/2026-09-25-rgw-go-design.md`. §8's compatibility rule and §9's phase 2 paragraph bind every task.

## How this plan is written

The owner's rule, which settles PP-1: the plan carries behaviour and seams, not code. A task gives:
- its decisions and their reasons;
- the behaviour it must produce, with the radosgw lines it reproduces, cited at both tags;
- the interfaces at its seams;
- the specs that pin it.

No fenced block runs past 8 lines, and every Ceph citation in the set is a link to its lines at the tag or commit it was read at, `[<basename>:<from>-<to>](https://github.com/ceph/ceph/blob/<ref>/<path>#L<from>-L<to>)` (CL-D1), which `hack/citecheck` resolves (PP-2, PP-17). Where a task's text and an implementer's compiler disagree, the stated behaviour and the seams bind; the implementer records the ruling.

The set's files:

| File | Unit | Task ids begin with |
|---|---|---|
| `00-index.md` | this index, and the shared tasks under "Shared tasks" | S |
| `V-versioning.md` | the OLH protocol, versioned ops, ListObjectVersions, MFA delete | V |
| `L-object-lock.md` | object lock: configuration, retention, legal hold, enforcement | L |
| `C-lifecycle.md` | lifecycle configuration and the worker | C |
| `B-bucket-config.md` | CORS, website, encryption configuration, ownership controls, public access block, policy status, POST object | BC |
| `WP-write-path.md` | checksums, compression and placement on writes, `?layout`, admin otp | WP |
| `T-gate-tooling.md` | the s3-tests selection in Go, the include list, the harness, the removal of the in-memory stand-ins, the phase 2 gate | T, with WP-22 and WP-23 |
| `F-floor-19.2.7.md` | the floor bump to Squid v19.2.7: phase 1 maintenance that lands before phase 2, and the phase 1 maintenance found since | F |
| `CL-citation-links.md` | Ceph citations as clickable links, in the docs and in Go comments | CL |
| `SM-service-map.md` | rgw-go's registration in the manager's service map: the go-ceph binding, the harness's radosgw readers, the gateway's metadata and status | SM |

The board lists the tasks, and this index does not count or name them: `pitmaster status --detail --tag unit=F` prints a
unit's (the tag is the file name's part before the first hyphen, and `S` for the shared tasks), `pitmaster show <id>` one
task, and `pitmaster next` those to start.

`pitmaster graph` draws the dependencies between the tasks, which the board holds ("Where
relationships live").

Task ids are the research reports' (`research/research-*.md` beside this index), so every task traces to its verified research. The research cites v19.2.6, where it was done; the plan's units cite v19.2.7.

## Global Constraints

Every task's requirements include these. Values are copied from the spec and the owner's rules.

- **Floors:** Squid 19.2.7 or Tentacle 20.2.4, "feature level Tentacle where gateway-side" (spec §3, which F1 amends: the owner moved Squid from 19.2.6 on 2026-10-13). The two tags are `v19.2.7` and `v20.2.4`.
- **Layout:** "Bit-compatible with radosgw's RADOS layout. Same pools and namespaces, same object naming, same object-class index protocol, same versioned encodings" (spec §3).
- **Compatibility** (spec §8, the owner, 2026-10-13): "Compatibility means RADOS state, in both directions. ... It does not mean reproducing radosgw's defects."
  - rgw-go does the correct S3 thing as long as the RADOS state it writes stays compatible.
  - It prevents corruption of shared data even where radosgw allows it.
  - Each difference is an exclusion, listed in the parity check's known-differences file.
- **Defects** are public (spec §8). Each goes into `docs/ceph-upstream-bugs.md` with its class (security, data corruption, S3-correctness, cosmetic) and its reproduction status, which stays unreproduced until a running release shows the defect.
  - A possible security defect is also sent to the rgw-bug-reproduction session.
  - A serious defect is reported upstream once reproduced.
- **Findings** are fixed in the PR whose review found them. One truly outside the change becomes a numbered task before that PR merges (PP-12). The phase 2 gate requires zero open findings.
- **PRs:** unrelated changes never share a PR; a task states its PR split (PP-13).
- **Size:** one layer per task, and a brief one reviewer judges in one pass, under about 250 lines (PP-6).
- **Threat model:** each unit file states its threat model. Reviews judge a component against it, and adversarial review is for the spec's security boundaries only (PP-14).
- **Shell is glue:** parsing, validation and logic are Go with tests (PP-15).
- **s3-tests:** every rgw-go fix, where reasonable, carries an s3-tests test that covers it, merged into jhoblitt/ceph's `rgw-go-s3tests` branch as part of the task. The pin bump is its own change.
- **The next s3-tests pin bump** adds the lines that the tests landed since the pin need. BC-22 (Block and policy-status recording and gate) later deletes the bump's deselect lines and adds the known-differences lines its sub-bullet lists. The tests come from jhoblitt/ceph#10 (52de0d67ba8 and 5a0d460976c), #11 (f2508c087c2), #12 (ad55801ab22) and #13 (564c7ca60db). A deselect line is `s3tests/functional/test_s3.py::<name> # <calls>`, the calls that need the feature; a known-differences line is `^s3tests\.functional\.test_s3::<name>$`, under a reason comment that names its exclusion. A quoted reason is from the task report or review named after it.
  - **Deselect lines, at the bump.** rgw-go routes none of these ops until BC-19 and BC-21, and BC-22 records them:
    - `s3tests/functional/test_s3.py::test_block_public_condition_on_unlisted_key # PutPublicAccessBlock`
    - `s3tests/functional/test_s3.py::test_block_public_anonymous_root_principal # PutPublicAccessBlock`
    - `s3tests/functional/test_s3.py::test_restrict_public_anonymous_root_principal # PutPublicAccessBlock`
    - `s3tests/functional/test_s3.py::test_anon_canned_write_ignore_public_acls # PutPublicAccessBlock`
    - `s3tests/functional/test_s3.py::test_anon_owned_object_acl_ignore_public_acls # PutPublicAccessBlock`
    - `s3tests/functional/test_s3.py::test_anon_owned_object_acl_block_public_acls # PutPublicAccessBlock`
    - `s3tests/functional/test_s3.py::test_anon_put_object_block_public_acls # PutPublicAccessBlock`
    - `s3tests/functional/test_s3.py::test_get_fixed_source_ip_bucket_policy_status # GetBucketPolicyStatus`
    - `s3tests/functional/test_s3.py::test_public_block_misspelled_setting_refused # PutPublicAccessBlock, GetPublicAccessBlock, DeletePublicAccessBlock`
  - **V10's known differences, at the bump,** in both files, under one reason comment citing "PutBucketVersioning answers MalformedXML for a document that does not parse": rgw-go answers a Status or MfaDelete outside S3's values with 400 MalformedXML, and "radosgw answers 400 InvalidArgument at both tags" (V10's review). The bump also records the baselines in full (run.sh, "record the baselines in full"). The bump that brings in jhoblitt/ceph#12's tests lands after V10 serves PutBucketVersioning (jhoblitt/rgw-go#353): before that, both gateways fail those tests, and these lines would fail the comparison as stale.
    - `^s3tests\.functional\.test_s3::test_versioning_bucket_invalid_status$`
    - `^s3tests\.functional\.test_s3::test_versioning_bucket_invalid_mfa_delete$`
  - **BC-22** deletes the deselect lines above with its own, and adds:
    - in both files, under "A bucket policy is public as Amazon S3 judges it", `^s3tests\.functional\.test_s3::test_block_public_condition_on_unlisted_key$`: "rgw-go refuses a grant to everyone under aws:SecureTransport and radosgw stores it" (S3's report);
    - in both files, each under its own exclusion, `^s3tests\.functional\.test_s3::test_restrict_public_anonymous_root_principal$`. In Squid's, under "Squid clusters get Tentacle's checks outside the policy language": "Squid's radosgw fails it on the unenforced block". In Tentacle's, under "A bucket policy is public as Amazon S3 judges it": v20.2.4 serves the anonymous GetObject through `arn:aws:iam:::root` under RestrictPublicBuckets (`docs/ceph-upstream-bugs.md`, "Tentacle's is_public misses a fixed principal that admits the anonymous requester") (S3's report);
    - in Tentacle's file, under "A bucket policy is public as Amazon S3 judges it", `^s3tests\.functional\.test_s3::test_block_public_anonymous_root_principal$`: "v20.2.4 stored the policy under BlockPublicPolicy", which rgw-go refuses, as Squid's radosgw does (S3's report);
    - in both files, under "IgnorePublicAcls sets aside grants to the user anonymous and its ownership", `^s3tests\.functional\.test_s3::test_anon_canned_write_ignore_public_acls$` and `^s3tests\.functional\.test_s3::test_anon_owned_object_acl_ignore_public_acls$`, and under "BlockPublicAcls counts grants to the user anonymous and its ownership, but for an anonymous writer's own", `^s3tests\.functional\.test_s3::test_anon_owned_object_acl_block_public_acls$`: "rgw-go passes these and radosgw fails them" (S5's report). `test_anon_put_object_block_public_acls` gets no line, since both gateways pass it;
    - in Squid's file, under "A bucket policy is public as Amazon S3 judges it", `^s3tests\.functional\.test_s3::test_block_public_policy_with_principal$`: "rgw-go stores a grant to one account and Squid's radosgw refuses it"; and under "Squid clusters get Tentacle's checks outside the policy language", `^s3tests\.functional\.test_s3::test_block_public_restrict_public_buckets$`: "rgw-go enforces and Squid does not" (S3's report);
    - in both files, under "A PutPublicAccessBlock document is held to S3's schema", `^s3tests\.functional\.test_s3::test_public_block_misspelled_setting_refused$`: rgw-go refuses the misspelled `BlockPublicACLs` with 400 MalformedXML, and "radosgw answers 200", storing the setting false (BC-17's report);
    - under "A bucket policy is public as Amazon S3 judges it", the judgment GetBucketPolicyStatus reports: in both files, `^s3tests\.functional\.test_s3::test_get_fixed_source_ip_bucket_policy_status$`, where rgw-go reports a grant to everyone from 1.1.1.1/32 alone not public, and radosgw reports "IsPublic true for 1.1.1.1/32" on both releases; and in Squid's file, `^s3tests\.functional\.test_s3::test_get_nonpublicpolicy_principal_bucket_policy_status$`, where rgw-go reports a grant to one fixed account not public, and Squid's radosgw reports it public (S3's report). Before writing these policy-status lines, BC-22 captures Amazon S3's own GetBucketPolicyStatus answers, which no AWS source available to the sessions settles (BC-20's task review): the answer for a bucket with no policy, which the reviewer recalls, unverified, as 404 NoSuchBucketPolicy, and whether S3 counts the bucket ACL in IsPublic. Where AWS differs from the lines listed, the exclusion "A bucket policy is public as Amazon S3 judges it" decides, and BC-22 records it.
- **Go conventions:** go-conventions (Ginkgo v2 and Gomega specs, errors wrapped, slog). Every build, test and lint passes `ceph_preview`; cgo builds use the project CLAUDE.md's `CGO_CFLAGS` and `CGO_LDFLAGS`. No task ids in code.
- **Clusters:** only disposable rooket clusters (`make cluster-up RELEASE=squid|tentacle`), reached through
  `ROOKET_NAME=rgw-go-<release> rooket k`; never the ambient kubectl. A task marked "Cluster: yes" needs one.
  - Its specs labeled `cephtest.CheckCluster` run beside other tasks' on the shared clusters, with
    `make check-cluster RELEASE=squid|tentacle`. `make cluster-shared` attaches a checkout, and nobody takes a shared
    cluster down by hand.
  - What needs gateways of its own, a full, broken or restarted OSD, or the s3-tests takes a disposable cluster of its
    own (`make cluster-up`).
- **rgw-rs:** every material change to `docs/exclusions.md` or `docs/differences.md` is announced to the rgw-rs session.
- **Before phase 2's tasks start:** unit F moves the Squid floor to v19.2.7, and then spec §9 has the deferred benchmark run (the seam microbenchmark's final form, the pipeline baseline and the first gateway comparison) run on a quiet host.

## Review Focus

These are the five input classes the spec implies, no single task's own specs would reach, and that are most likely to bite an operator running a mixed fleet. Each names its owning task, which carries the spec.

1. **radosgw and rgw-go writing versions of one key at once.** Expected: no version is lost, both gateways list the same versions in the same order, and the OLH points at the newest. Owner: V5b, plus a mixed-writer case in V15b's gate.
2. **A versioned write that meets a reshard in progress.** Expected: the write completes, or retries after the reshard, with no orphaned instance entry and no OLH log left unapplied. Owner: V5b.
3. **Both lifecycle workers on one zone across a crash mid-bucket.** Expected: no object is expired twice, no newer version is expired by a stale pass, and a locked object is never expired. Owner: C9 and C10b, plus C13's mixed-worker gate.
4. **A checksum algorithm the other gateway cannot read.** Expected: refused at write, never stored, so a v20.2.4 radosgw never reads past its table. Owner: WP-6 and WP-8.
5. **A POST object form at its edges:** a boundary string inside the file data, a file field larger than memory, a `$key` condition with a `${filename}` key. Expected: AWS's answers, with bounded memory. Owner: BC-29 and BC-32.

## The owner's decisions

- **2026-10-13:** the compatibility rule above.
- **2026-10-13:** the model split. Opus implements every task and runs every task review. Fable, one subagent at a time, does the whole-plan review before execution and fix rounds 4 and 5 of a stuck task.
- **2026-10-13, the owner's answers to P1 to P5 and D1:**
  - **P1:** the time-driven lifecycle s3-tests, about 1,100 s of sleeps, run at the gate and on demand only. The lifecycle configuration and header tests run on every PR. This amends spec §9's per-PR set.
  - **P2:** admin object removal and bucket purge ignore object lock, as radosgw does, with an exclusion. Rook's bucket deletion relies on the purge.
  - **P3:** V5b (the OLH index protocol, `setOLH` and its races) also gets a Fable review after its task review. V5c, split from V5b for size and carrying D1's races, shares that one review. The other OLH tasks get the standard Opus review.
  - **P4:** ownership controls are built to v21's stored form (BC-28a to BC-28f). A floor radosgw ignores the attr, so the mixed-fleet ACL difference is an exclusion.
  - **P5:** all four v19.2.7 fixes that v20.2.4 lacks apply on both releases, each a Tentacle exclusion. They are the reshard retry, obj_lock in the bucket instance JSON, lifecycle's current-version `x-amz-expiration` and the SigV4 relaxation. For SigV4, the F task first shows that the relaxation does not reopen CVE-2026-54330 and quotes AWS's signed-header rule; if either fails, Tentacle keeps the stricter check and the owner sees that before the merge.
  - **D1 accepted:** atomic conditional writes on versioned buckets. A pending entry that no writer will remove delays that key's conditional writes by a bounded backoff and never refuses them. Such an entry is left by a crashed writer, or by radosgw's own noncurrent-version transition, until `rgw_olh_pending_timeout_sec` ages it out. Two racing conditional writers may both answer 412. This is recorded as an exclusion. (The owner accepted a one-hour refusal; the whole-plan review's N2 removed the refusal, and this line records the result.)
- **2026-12-23, the owner's review of the tasks added since the plan:**
  - A task joins a phase only after the owner has agreed to it, unless it fixes a defect. No work is done that no task covers, unless the owner directs it.
  - No mock, fake or stand-in without the owner's explicit yes. The in-memory stand-ins are removed and their specs run on real clusters (T-12), which T-9 and T-10 fold into. Running specs side by side is encouraged.
  - FD-10 is ruled: SigV2 requests are served as radosgw serves them (F22, F23). F25 is the one exception.
  - F42 and F46 are dropped, WP-40 is cut to one spec, and WP-39 matches Ceph. F32, F38, F39 and F61 stay as they are.
  - Added: WP-52, and S38, a subuser's level applied where ownership decides. S37 is deferred past phase 2.
  - Phase 2 ends when every task is done. The end-of-phase review and phase 3's planning wait for that.
- **2026-12-25, small tasks are joined,** so that one agent, one review and one CI run serve each group: WP-58 with F73, V52 with C19, C21 with V58, V59 with V61, V26 with V60, V55 with C22, V69 with V70, WP-47 with V36, F72 with the first half of F68, F69 with F74, F40 with F75, F86 with F47, S19 with WP-40, S18 with S23, S28 with S21, and C29 with C24. The task named first is the one that runs, and its section binds the group. V40 is dropped.
- **2026-12-26, the owner's answers to the questions that were open:**
  - **S43:** users outside any account are treated as Ceph's main treats them, and of several statements that allow, the order does not matter, as on AWS. This departs from main, where the last matching statement decides.
  - **S44:** a stored policy with Allow and NotPrincipal is treated as Tentacle treats it, on both releases, and a copy source that names such a bucket is refused.
  - **F76:** the removal of a user is refused with 409 naming the bucket that still names the user.
  - **`max_buckets`:** rgw-go follows Tentacle's definition: 0 is no limit, and a negative value refuses bucket creation. It changes only when a Tentacle release does. Ceph's main swapped the two, for users and accounts (af45a5288b6, [ceph/ceph#73449](https://github.com/ceph/ceph/pull/73449), [#82622](https://tracker.ceph.com/issues/82622)), marked for backport to tentacle and umbrella with no pull request yet. Main converts no stored value, and its manual page and the text of `rgw_user_max_buckets` still state the old meaning. The other account limits already read a negative value as unlimited. This departs from a merged fix (registry, "Ceph's main swaps the meaning of a max_buckets of 0 and of a negative one and converts no stored value").
  - **WP-64 and F94** are added, features to AWS's semantics, which the owner chose over Ceph's where they differ. **T-15** is added, upstream's new S3 tests late in the phase.
  - **T-12, the specs no cluster can run:** the generated fakes that stay are `FakeAuthorizer`, `FakeMetrics`, `FakeLayoutDocument`, `FakeNotifier`, `FakeMFAVerifier` and, for now, `FakeProbe`. `FakeProbe` stays on condition that every answer it gives has a spec on a real cluster of the real code giving it. The owner flagged it for an external review later, together with the hand-written listing pages of `internal/lifecycle/decide_test.go`, which no bucket index ever checked. Fuzz tests run on a real cluster. A version reply that does not decode fails the read.
  - **Short pages:** where a spec on a real cluster holds the driver to a promise, the layers above do not handle its breach, and an answer rgw-go does not expect or cannot read fails the request. The driver is held to full pages, so T-12 removes what coped with short ones: the second page in the count of an owner's buckets, the admin user list and the metadata list asking again for what is missing, and the guard against an empty page in the loops of ListBuckets, of the walk over an owner's buckets and of the admin bucket list.
  - **One board for every phase:** each task on it is tagged with its phase.
  - **Priorities:** a task has an integer priority on the board, and the next task to start comes from the board, not from the plan. "A task's priority" below gives the number. The rule that half of the free slots go to feature tasks ends once the board holds the numbers.
  - **Task relationships** (what waits for what, what must not run beside what, the order) are on the board alone. They
    moved there in one migration the same day and left the plan files ("Where relationships live").

## A task's priority

The owner's rule of 2026-12-26. The numbers themselves are on the board.

A higher number goes first. The number says how bad it is, for whoever uses the gateway, that this task is not done.

| Value | What belongs here | Example |
|---|---|---|
| 100 | What the owner puts before everything. Only the owner gives it. | T-12, the stand-ins for Ceph |
| 90 | **Serious harm in ordinary use:** one request does it, or two that overlap at any moment. | V71: a DELETE answered 204 leaves the object |
| 80 | **A promised feature that common clients miss:** an SDK or an ordinary S3 request fails or is misled without it. | F87: streamed uploads of Amazon's Go library are refused |
| 70 | **Serious harm that is unlikely:** it takes a narrow moment, or a request, setting or form of policy that few use. A feature belongs here when its absence lets a Deny be passed. | V65: a late PUT undoes a DELETE; S17: a Deny on old presigned links is not applied |
| 50 | **Serious harm only after something else went wrong,** or only through an administrator's request. Also a request that is refused or answered wrongly every time with nothing lost, a key or part that refuses every later write, and every other promised feature. | C27: a write hidden by a radosgw's late cleanup; WP-41: a checksum is not compared; F89: nine small answers |
| 30 | **Nothing lost, and it passes or stays out of sight:** a wrong answer at a narrow moment or after a failure, a wrong line in a listing, space never freed, leftovers that block a bucket's removal, faults only an operator meets. | WP-47: an abort leaves its parts |
| 10 | Tests, documents, tidying and cost; differences nobody can reach; what the owner or the plan calls low; the gate. | F61: a lint rule |

**Serious harm** is one of three things:

- a write that was answered as done is lost, or no read or no listing finds it;
- a delete that was answered as done did not happen, or is undone;
- someone gets in whom a policy, a suspension, a lock or a missing permission shuts out.

Two things are only wrong answers: an Allow that is read more widely than Amazon reads it, and a 204 for a delete that a lock rightly stopped.

### How to choose

1. Is it serious harm? Then ask what it takes: ordinary use 90, bad luck or rare use 70, a failure or an administrator 50. A slow request, or a radosgw at work beside rgw-go, is bad luck. A gateway that stops, a lost message and a damaged key are failures.
2. If not, is it a promised feature? A feature is a request, header, condition key or answer that rgw-go does not serve yet. Common clients miss it: 80. Otherwise 50.
3. If not, is the answer wrong every time? 50. Otherwise 30, or 10 if nobody can meet it.
4. A task of several parts takes the value of its worst part.
5. Between two values take the lower, and write the doubt in the task's reason. Use no number between the levels.
6. **Never raise a task because others wait for it.** The board does that by itself. The gate stays at 10: everything is before it, so a high gate would lift the whole board.
7. Radosgw having the same fault changes nothing. Nor does the size of the work.
8. When a review or a run shows that a fault is easier or harder to meet, change the number the same day.

### How features and defects take turns

No share is set. Features stand on three levels, and defects stand between them:

- Only serious harm in ordinary use goes before the features that common clients miss.
- Features that close a hole in a policy share 70 with the unlikely harm.
- The rest share 50. Leaks, passing errors and tidying (30 and 10) never go before a feature on their own number, however many arrive.
- Features cannot crowd out defects either: 13 were left on 2026-12-26, and none stands above 80.

**Tested** with seven slots that take the top line until the board is empty. All tasks are equally long, dependencies hold, and a task that others wait for sorts by the highest of them.

| | first 10 starts | first 20 | first 40 |
|---|---|---|---|
| Features, ties in the board's own order | 4 (40%) | 8 (40%) | 12 (30%) |
| Features, ties at random, mean of 2,000 runs | 4.5 (45%) | 6.4 (32%) | 11.1 (28%) |
| Lowest and highest of those runs | 4 to 7 | 4 to 8 | 9 to 12 |
| The old rule of one half, for comparison | 5 (50%) | 9 (45%) | 12 (30%) |

- The last feature is start 39 of 86. S43 is left out, since it still waited for the owner then.
- **New defects while the work goes on:** with seven new ones for every seven starts, at the levels of the 41 newest that are still open, every feature still starts, in round 13 at the latest (round 6 without new ones). If ties are mixed instead of oldest first, it is round 15.
- **Pitmaster's order inside a level is not known yet.** Oldest first is the better choice: with mixed ties and that same stream, the last of today's defects of 50 and above starts in round 21 on average, against round 12.

## Where relationships live

The board holds what waits for what, what must not run beside what, and each task's priority (the owner, 2026-12-26).
`pitmaster show ID` gives them for one task, and `pitmaster next` lists what to start. The plan states none of them: a
task's section names the functions and files it changes, and what it uses of another task's.

A new task adds its section to its unit file and nothing to this index; a shared task's section goes under "Shared
tasks". What a client or an operator meets until the task is done goes into that section, under "Why".

What makes a conflict (PP-5): two tasks that change the same function body do not run beside each other. Where each only
adds a field, a helper or a call line to a shared file they may, and whichever lands first, the later rebases.

Three rules are not about a pair of tasks, so the board cannot hold them:
- **The s3-tests pin moves one task at a time,** and so does what goes with it, the ledgers' new records. `PIN` names one
  commit, and a ledger's chain of records ends at it.
- **CL5b takes a quiet hour.** It edits `docs/ceph-upstream-bugs.md` and `docs/differences.md` throughout, and most
  branches add to one of them.
- **S28 stays apart from any task that changes `internal/acl` or authz's ACL checks,** one numbered later included, since
  it changes two fields that every ACL reader touches.

## Decisions

The controller's rulings on the research's open questions, under the owner's rules. Unit files refer to them by id.

| Id | Decision | Reason |
|---|---|---|
| D1 | A conditional write to a versioned bucket commits only if its condition held when its link landed. Each attempt evaluates the condition on the OLH head it reads and guards its init on the `olh.info` it read. While other writers' pending attrs remain, it also waits on them, up to a bound, then proceeds without that wait. After the link, the writer voids its write (unlinks it and answers 412) if another version or marker took an epoch between the one it read and its own, or if the version its If-Match matched is no longer listed (V5c). That post-link check carries the guarantee; two racing conditional writers may both answer 412. | radosgw's check-then-act loses updates under concurrency (research-versioning Q1); the guard keeps the RADOS form. A pending attr that no writer will remove, such as the one radosgw's own noncurrent-version transition leaves, delays conditional writes by the bound and never refuses them (review N2). |
| D2 | GET and HEAD of a delete marker's own version id answer 405 with `x-amz-delete-marker: true`. | S3's behaviour; it costs one bi_get on that path only (Q2). |
| D3 | `versionId` on PutObject, on CopyObject's destination and on CompleteMultipartUpload is ignored. | S3 has no such parameter (Q3). |
| D4 | CopyObject sends `x-amz-version-id` and `x-amz-copy-source-version-id`; `x-amz-version-id: null` is sent on versioned buckets where radosgw omits it. | S3's headers (Q4, Q5). |
| D5 | Versioned writes await the bucket index ADD completion in phase 2. | Correctness first; the extra round trip is measured before any per-shard queue (Q6). |
| D6 | `x-amz-delete-marker` on the 404 of a current delete marker on Squid too. | Tentacle feature level (Q7). |
| D7 | Phase 1's `list-type=2&versions` document stays as is. | It is not an S3 request; the phase 1 behaviour holds (Q8). |
| D8 | `docs/differences.md`'s two `bi_*` sentences are amended: `bi_get` is in scope for one version's index entry, on the versioned delete and on D2's 404. That is one read for a named instance, and up to three for `null` (the plain key, then the null delete marker's key, then the null data key, in the class's `read_key_entry` order). `bi_put`, `bi_list` and the repair paths stay out. rgw-rs is told. | Q9. |
| D9 | No upstream u64 cmpxattr now; the string-mode guard is recorded in docs/cgo-limitations.md. | Q10. |
| D10 | Both lifecycle workers may run on one zone, under radosgw's shard lock and claim protocol plus a claim re-check. | radosgw documents several LC threads per zone, and its locks arbitrate (lock-lifecycle Q1). |
| D11 | Current expiration on a versioning-suspended bucket writes a null delete marker. | radosgw's permanent delete loses data (Q2). |
| D12 | A retention period or date past what the stored form holds is refused; a default retention saturates at write time. | Fail closed and stay RADOS-compatible (Q3). |
| D13 | An expired retention counts as absent. | Q4. |
| D14 | Rules naming a cloud-s3 tier leave their bucket unclaimed, and the shard's head in place before it, so radosgw's worker transitions it. rgw-go's private walk past it wraps to the shard's first entry, so every other bucket of the shard is still processed on every pass (C-D4). Until C10b and C11 land, the worker leaves unclaimed any bucket with a rule it cannot apply (C-D16). | A mixed fleet keeps cloud transitions (Q5). |
| D15 | Every S3 response carries CORS headers once the request's bucket is loaded. | AWS's model; there is no per-release route table to keep (bucketconfig Q2). |
| D16 | Where the status or error code a client sees differs, rgw-go follows AWS. Where only document bytes differ that SDKs ignore, it keeps radosgw's. | The cross-gateway oracle stays byte-comparable (bucketconfig Q3). |
| D17 | One AWS-correct `IsPublic` judgment on both releases (task S3). | Squid's over-block and the three-key environment are defects (bucketconfig Q4). |
| D18 | A signed CORS preflight's signature is not checked, as radosgw and AWS do; phase 3's rate limiter must not charge OPTIONS CORS to the key's user. | bucketconfig Q5. |
| D19 | PutBucketEncryption is validated as AWS documents, with 400 MalformedXML otherwise; the stored form is unchanged. | bucketconfig Q6. |
| D20 | An include list, `hack/s3tests/include-phase2.txt`, runs the marker-excluded tests phase 2 serves; the T unit owns it. | bucketconfig Q7; writepath. |
| D21 | Writes accept CRC32, CRC32C, CRC64NVME, SHA1, SHA256 and SHA512 under AWS's names. They refuse MD5, XXHASH64, XXHASH128 (type ids 9-11, which a v20.2.4 radosgw reads past its table) and BLAKE3. XXHASH3 is refused with an exclusion: no new dependency in phase 2. | writepath Q1. |
| D22 | Squid serves single-object checksums and a part's own value; the multipart combination is Tentacle-only. | Its persistent forms are struct fields only Tentacle has (writepath Q2). |
| D23 | A streamed copy of an uncompressed source into a compressing placement is compressed, on both releases. | writepath Q3; the exclusion text of the earlier copy decision is rewritten. |
| D24 | Tentacle's CreateBucketConfiguration `BucketIndex` stays 501. | It sits in no phase (writepath Q4). |
| D25 | `?layout` is the object op RGWGetObjLayout, for users with the admin=read cap. | It exists only as the object op at both tags (writepath Q5). |

## Shared tasks

### Task S1: fakerados's rgw class as method tables

- **Layer:** emulator. **Files:** modify `internal/testutil/fakerados/cls_rgw.go`; create one empty table file per area to come (`cls_rgw_olh.go`, `cls_rgw_lc.go`). **Cluster:** no.
- **Produces:**
  - a method table type, a `name -> (handler, write flag)` entry list per file;
  - `RGWClass()` assembled from every table;
  - `RGWWriteMethods` derived from the write flags.
- **Behaviour:**
  1. `RGWClass()` dispatches by table lookup, not by a switch.
  2. A method absent from every table answers EOPNOTSUPP, as today.
  3. `RGWWriteMethods` equals today's list, so existing callers are unchanged.
  4. A name in two tables panics at assembly.
- **Specs:**
  - the existing `cls_rgw*_test.go` suites pass unchanged;
  - an unknown method is EOPNOTSUPP;
  - the derived write list equals the list at the base commit;
  - a duplicate name panics.
- **Why first:** PP-5. Versioning, lifecycle and the otp class all add class methods, and each adds a table file instead of editing one switch.
- **PR:** one. **Brief:** about 80 lines.

### Task S2: route sets per feature and the Env slots

- **Layer:** handler and op. **Files:** modify `internal/s3/handler.go` (`NewHandler`, `buildHandler`, `unitHandlers`); create `internal/s3/routesets.go` and one stub route-set file per phase 2 feature; declare in `internal/op` the three interfaces phase 2's `Env` fields hold, with the signatures their units give: `MFAVerifier` (`internal/op/mfa.go`, V13), `LifecycleStore` with `SetEntry` and `RemoveEntry` (`internal/op/lifecyclestore.go`, C5), and `LayoutStore` (`internal/op/layout.go`, WP-20); and add the fields `Env.MFA`, `Env.Lifecycle` and `Env.Layout`. Implementations come from those tasks. **Cluster:** no.
- **Produces:**
  - `type routeSet struct { scope op.Scope; handlers map[string]HandlerFunc }`;
  - one function per feature returning `[]routeSet`, given what its handlers need (the env, and the authenticator for POST object);
  - `NewHandler` binding every set through the existing `bind`.
- **Behaviour:**
  1. Routing is unchanged.
  2. `bind` keeps its panics, now across sets: an unknown scope or name, and a route bound twice.
  3. A feature task later edits only its own route-set file.
- **Specs:**
  - an empty set binds nothing;
  - a set binding a route twice panics;
  - a set naming a route its scope never dispatches panics;
  - every phase 1 route still dispatches as before (the existing handler suites pass).
- **Why first:** PP-5. Every handler task in V, L, C, B and WP otherwise edits `bucket.go` and `handler.go`.
- **PR:** one. **Brief:** about 80 lines.

### Task S3: one AWS-correct IsPublic

- **Layer:** policy (`internal/policy`). **Files:** modify `internal/policy/policy.go` (`Policy.IsPublic`) and its callers' arguments. **Cluster:** no.
- **Consumes:** `Policy`, `Semantics`. **Produces:** `func (p *Policy) IsPublic() bool`, with the same answer on both releases.
- **Behaviour** (D17):
  1. A policy is public exactly when AWS's definition says so: the S3 User Guide's "The meaning of 'public'", which lists the condition keys and values that make a wildcard-principal grant non-public.
     - The implementer reads that page and quotes the rules in the task's notes, citing the page. They are not written from memory (PP-2).
     - Each listed key and value becomes a spec row.
  2. This replaces the evaluation in radosgw's fixed three-key environment ([rgw_iam_policy.cc:1894-1898](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_iam_policy.cc#L1894-L1898)).
  3. It also replaces Squid's counting of Allow statements without a wildcard principal ([rgw_iam_policy.cc:1900-1922](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_iam_policy.cc#L1900-L1922), [rgw_iam_policy.cc:1935-1953](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_iam_policy.cc#L1935-L1953)).
  4. The registry entries for both defects record the choice, and an exclusion states the difference.
- **Specs:**
  - a table over AWS's documented public and non-public policy examples, each answered the same under both releases' `Semantics`;
  - the phase 1 BlockPublicPolicy and RestrictPublicBuckets specs, updated where their expectation was a floor defect, each change citing its registry entry.
- **Consumers:** BC-18 (the block ops) and BC-20 (policy status); `internal/authz`'s public-bucket checks.
- **PR:** one. **Brief:** about 120 lines.

### Task S4: fakerados refuses an unregistered class method at op setup

- **Layer:** emulator. **Files:** modify `internal/testutil/fakerados/cluster.go`, `steps.go` and `cls_rgw.go`, and the specs that register the rgw class. **Cluster:** no.
- **Why:** S1's review found that the fake checks only an op's class before its steps run, and refuses an unregistered method only when that method's own step runs. The OSD refuses the whole op first. `PrimaryLogPG::do_op` calls `maybe_init_op_info` ([PrimaryLogPG.cc:2008](https://github.com/ceph/ceph/blob/v19.2.7/src/osd/PrimaryLogPG.cc#L2008), [PrimaryLogPG.cc:2051](https://github.com/ceph/ceph/blob/v20.2.4/src/osd/PrimaryLogPG.cc#L2051)), and `OpInfo::set_from_op` answers EOPNOTSUPP for a method its class does not register ([osd_op_util.cc:189-196](https://github.com/ceph/ceph/blob/v19.2.7/src/osd/osd_op_util.cc#L189-L196), [osd_op_util.cc:189-196](https://github.com/ceph/ceph/blob/v20.2.4/src/osd/osd_op_util.cc#L189-L196)). That happens before the object is looked up and before any step runs, whatever the call's position or `FailOK` flag. The gap predates S1 and applies to every emulated class.
- **Produces:**
  - `(*Cluster).RegisterClassMethods(name string, fn ClassFunc, methods, writes []string)`; `RegisterClass` keeps today's behaviour, every name reaching `fn`;
  - `fakerados.RGWMethods`, every name the merged rgw tables hold, sorted, derived as `RGWWriteMethods` is.
- **Behaviour:**
  1. An op calling a method that its class registered through `RegisterClassMethods` without listing it fails with EOPNOTSUPP before any step runs, and changes nothing.
  2. A class registered through `RegisterClass` behaves as today.
  3. Every registration of the rgw class, including the specs' wrapping registrations, lists `RGWMethods` and `RGWWriteMethods`. A wrapper keeps the class's method set.
- **Specs:**
  - a table over the four shapes the review probed, each answering EOPNOTSUPP: a read op of the call alone on a missing object; a write op of the call alone on a missing object; a read op whose earlier `CmpXattr` fails; and `WriteFull` then the call flagged `FailOK` on a stored object, whose data stays unchanged;
  - a `RegisterClass` class still reaches its function for any name;
  - `RGWMethods` holds exactly the merged tables' names.
- **Consumers:** WP-17's otp class registers its method set from the start.
- **PR:** one. **Brief:** about 70 lines.

### Task S5: IgnorePublicAcls ignores Swift's public container grants

- **Layer:** acl and authz (`internal/acl`, `internal/authz`). **Files:** modify `internal/acl/eval.go` and the authz evaluator's ACL checks, their specs, and `docs/differences.md`. **Cluster:** for one spec, if the rooket clusters' radosgw serves Swift.
- **Why:** S3's review found that a public container grant written through Swift escapes IgnorePublicAcls, in radosgw at both tags and in rgw-go, which reproduces it. Two paths let it through:
  - the referer grants are read whatever IgnorePublicAcls says ([rgw_acl.cc:190-192](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_acl.cc#L190-L192), [rgw_acl.cc:190-192](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_acl.cc#L190-L192)); rgw-go's `internal/acl/eval.go` reads them outside its `ignorePublicACLs` gate;
  - with `rgw_enforce_swift_acls`, true by default, an object read falls back to the bucket ACL's Swift flags with IgnorePublicAcls off ([rgw_common.cc:1598-1599](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_common.cc#L1598-L1599), [rgw_common.cc:1655-1656](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_common.cc#L1655-L1656)); rgw-go's object ACL check passes `false` there too.

  With all four public access block settings on, a container a Swift user made public with `.r:*` serves anonymous S3 GetObject, and anonymous ListBucket whenever the request sends a Referer. The registry records the radosgw side.
- **Behaviour** (AWS: IgnorePublicAcls "causes Amazon S3 to ignore all public ACLs on a bucket and any objects that it contains"):
  1. Under IgnorePublicAcls, no referer grant is read. A Referer is the client's to send, so every referer grant is a grant to everyone.
  2. Under IgnorePublicAcls, the Swift fallback ignores the bucket ACL's grants to AllUsers and AuthenticatedUsers and its referer grants, as the bucket and object checks do.
  3. Without IgnorePublicAcls, both paths answer as today.
  4. `acl.Policy.IsPublic` counts a grant to AllUsers or AuthenticatedUsers of any flag, Swift's included, and any referer grant, as public, so the policy status BC-20 serves does not call such a bucket private.
  5. An exclusion states the difference from radosgw on both releases.
- **Specs:**
  - under IgnorePublicAcls, a stored bucket ACL with a `.r:*` referer grant and an AllUsers READ_OBJS grant denies an anonymous GetObject, and an anonymous ListBucket with and without a Referer; without it, both are allowed as today;
  - a referer grant to one domain is ignored under IgnorePublicAcls;
  - IsPublic is true for an ACL with only Swift flags or only a referer grant;
  - if the clusters' radosgw serves Swift, one cluster spec: radosgw's Swift API sets `X-Container-Read: .r:*`, S3 sets all four block settings, and rgw-go refuses the anonymous read. If they do not, the implementer records why, and the stored ACL's bytes from such a container pin the specs instead.
- **PR:** one. **Brief:** about 90 lines.

### Task S6: one choose_from

- **Layer:** meta, op and driver. **Files:** modify `internal/meta` (V2's `chooseFrom`, exported), `internal/op/adminuser_sub.go` and `internal/driver/writer.go`, and their specs. **Cluster:** no.
- **Why:** V2's review (N4) found three helpers reproducing radosgw's `choose_from` ([random_string.cc:33-42](https://github.com/ceph/ceph/blob/v19.2.7/src/common/random_string.cc#L33-L42), [random_string.cc:33-42](https://github.com/ceph/ceph/blob/v20.2.4/src/common/random_string.cc#L33-L42)): `meta.chooseFrom`, `op.randomFrom` and `driver.randAlnum`. radosgw casts each random `char` to `unsigned`, which sign-extends it on x86-64; `op.randomFrom` does so and the other two read the byte unsigned. For the 36- and 64-character tables the two reads pick the same characters, since both divide 2^32 - 256; for the 62-character plain table they differ.
- **Produces:** one exported helper in `internal/meta`, which op and driver call; the other two are deleted.
- **Behaviour:**
  1. The helper reads each byte as radosgw's cast does on x86-64, sign-extended, for every table.
  2. Each caller keeps its table and length, as its current specs pin.
- **Specs:** a byte table over the three table sizes, sign-extended reads included; the callers' existing specs pass unchanged.
- **PR:** one. **Brief:** about 40 lines.

### Task S7: one schema scanner for S3 XML request bodies

- **Layer:** library (`internal/xmltext`). **Files:** add the scanner to `internal/xmltext`; modify the five documents' scans, V10's `internal/s3/bucketversioning.go`, BC-17's `internal/acl/publicaccess.go`, BC-23's `internal/sse/xml.go`, BC-10's `internal/website/scan.go` and BC-28a's `internal/acl/ownership.go`, and their specs; and the PutPublicAccessBlock and PutBucketEncryption entries of `docs/differences.md` (Behaviour 4). V10's call site is in `internal/s3`, a handler package: an exception to the library layer, as V10 keeps its document's scan beside its handler, and the change there only swaps that scan for a call into the scanner. **Cluster:** no.
- **Why:** BC-10's review (Minor 4) found that four documents each carry a near-identical scan of their body's tokens before `xmltext.Parse` builds a tree, and BC-28a's ownership controls document added a fifth (BC-28a's re-review). Each refuses, as MalformedXML, much of the same structure: a declaration, whose internal subset can declare entities that expat expands; a prefixed element name; a namespace other than S3's; a second of an element its schema allows once; and, in BC-17, BC-23, BC-10 and BC-28a, unknown elements and attributes. Five guards for one rule drift apart as each document's review tunes its own: BC-28a's re-review found two of them over their own bound (Behaviour 3).
- **Produces:** one scanner over a document's table of the children each element holds, and which of them may repeat. A document adds its own checks of an element's text or children where that element ends, as BC-10's AWS constraints do.
- **Behaviour:**
  1. No document's answers change but for its error text: each keeps its refusals, their order, their Messages, and the leniency its task chose (V10 reads elements its schema does not name, where BC-17, BC-23, BC-10 and BC-28a refuse them).
  2. A refused body costs a read of its tokens up to the refusal, and no tree is built for it.
  3. Every document's client text in a refusal is cut by bytes before it is quoted, as `sse.quote` and `clip` (`internal/sse/xml.go:270-282`) and BC-28a's in `internal/acl/ownership.go` do, so each refusal's `Error()` is at most 512 bytes. A cut by runes, `%.64q` or `%.128s`, is not a bound: a non-printable rune quotes as up to ten bytes. That fixes two defects against their own specs:
     - BC-17's `internal/acl/publicaccess.go` cuts with `%.64q` (the attribute site at :191), and its spec asserts `< 512` (`internal/acl/publicaccess_test.go:366-378`, at :370); BC-28a's re-review probe gives 729 bytes for an xmlns of 64 × U+E0001, and 788 for a 64-byte attribute name with such a value.
     - BC-10's `internal/website/scan.go:76` cuts with `%.64q=%.64q`, and its bound is `maxRefusalText = 512` (`internal/website/fuzz_test.go:122`, and `internal/website/xml_test.go:328`); the probe gives 712 bytes for an xmlns of 64 × U+E0001.
  4. The PutPublicAccessBlock and PutBucketEncryption exclusions lose "so under the default the parser's limit is never reached" (`docs/exclusions.md:2556-2567` and `:2636-2647` at c02a9f8). Both ops ask for no chunked body, but `RGWOp::read_all_input` drops that argument and reads one ([rgw_op.cc:8629](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_op.cc#L8629) and [rgw_op.cc:8760](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_op.cc#L8760), [rgw_op.h:216-228](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_op.h#L216-L228) at v19.2.7; [rgw_op.cc:9597](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_op.cc#L9597) and [rgw_op.cc:9728](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_op.cc#L9728), [rgw_op.h:229-241](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_op.h#L229-L241) at v20.2.4; docs/ceph-upstream-bugs.md, "RGWOp::read_all_input ignores its allow_chunked argument"), and `read_all_chunked_input` checks the option only after a read fills its buffer ([rgw_rest.cc:1506-1540](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_rest.cc#L1506-L1540), [rgw_rest.cc:1506-1540](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_rest.cc#L1506-L1540)). So under the 1 MiB default radosgw reads and parses a chunked body of up to 1,175,551 bytes, and rgw-go, which reads it as radosgw does (`op.ReadParamBody`), refuses one over 1 MiB. Each entry says so, as BC-28a's "A PutBucketOwnershipControls document is held to S3's schema" does.
- **Specs:** each document's existing specs and fuzz targets pass unchanged; the scanner's own table over the shared refusals, once per leniency; and, in each document's short-refusal table, the probe inputs: 64 × U+E0001 in an xmlns, and a 64-byte attribute name with such a value.
- **PR:** one. **Brief:** about 130 lines.

### Task S8: a Deny that names NotAction refuses every action it does not name

Found by WP-25's adversarial review (M1), and numbered here before WP-25 merged (PP-12).

- **Layer:** policy (`internal/policy`). **Files:** the statement's action match in
  `internal/policy/statement.go` and its specs, `internal/policy/eval_test.go`;
  `docs/differences.md`; `docs/ceph-upstream-bugs.md`. **Cluster:** no.
- **Security boundary:** policy evaluation is authorization; adversarial review applies (PP-14).
- **Behaviour:**
  1. A Deny statement that names `NotAction` applies to every action its NotAction does not name,
     as Amazon S3 applies it (the IAM JSON policy reference's NotAction element, cited at
     implementation), so a Deny written with NotAction alone refuses the actions it covers.
     radosgw's `Statement::eval` passes any action its `action` mask lacks
     ([rgw_iam_policy.cc:1222](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_iam_policy.cc#L1222),
     [rgw_iam_policy.cc:1226](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_iam_policy.cc#L1226)),
     and its parser fills that mask only from an `Action` element
     ([rgw_iam_policy.cc:642-656](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_iam_policy.cc#L642-L656)),
     so a statement naming only NotAction matches no action and such a Deny refuses nothing.
     rgw-go copies that today (`internal/policy/statement.go:111`).
  2. An Allow statement that names only NotAction keeps radosgw's evaluation and grants nothing.
     Taking Amazon S3's semantics there would grant on rgw-go what radosgw refuses on the same
     zone; that is the owner's decision, and until the owner makes it rgw-go differs only on the
     refusing side.
  3. A statement naming both Action and NotAction is answered as radosgw answers it, verified at
     both tags at implementation.
- **Specs:** per release, a bucket policy allowing `s3:*` and denying NotAction `s3:GetObject`
  refuses PutObject, DeleteObject and GetObjectAttributes and serves GetObject; the same Deny with
  NotAction naming several actions; a NotAction-only Allow grants nothing, as before; an explicit
  Deny of an action keeps refusing it.
- **Exclusions and registry:** a `docs/differences.md` entry, since rgw-go refuses where radosgw
  serves; a `docs/ceph-upstream-bugs.md` entry whose Upstream line cites
  [#73983](https://tracker.ceph.com/issues/73983), Fix Under Review, and
  [ceph/ceph#66099](https://github.com/ceph/ceph/pull/66099), closed unmerged on 2026-10-22.
- **PR:** one. **Brief:** about 45 lines.

### Task S9: a Deny's condition holds where Amazon S3's or radosgw's evaluation holds

Found by L7's adversarial review (F2, F4), and numbered here before L7 merged (PP-12).

- **Layer:** policy (`internal/policy`). **Files:** condition evaluation in
  `internal/policy/condition.go`, the statement's use of it, and their specs;
  `docs/differences.md`; `docs/ceph-upstream-bugs.md`. **Cluster:** no.
- **Security boundary:** policy evaluation is authorization; adversarial review applies (PP-14).
- **Behaviour:**
  1. A negated condition operator (StringNotEquals, StringNotEqualsIgnoreCase, StringNotLike,
     NumericNotEquals, DateNotEquals, ArnNotEquals, ArnNotLike, NotIpAddress, and any other
     negated operator rgw-go parses) on a key the request context lacks holds in a Deny
     statement, as the IAM User Guide's condition operators page says Amazon S3 evaluates it
     (cited at implementation). radosgw's `Condition::eval` answers the condition's IfExists flag
     for every absent key but Null and the ForAllValues operators
     ([rgw_iam_policy.cc:854-869](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_iam_policy.cc#L854-L869),
     [rgw_iam_policy.cc:873-889](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_iam_policy.cc#L873-L889)), and rgw-go copies it today.
  2. On Squid, whose Null ignores its values (the registry's "Squid's negated condition operators
     hold when any pair differs, and its Null ignores its values"), a Null condition in a Deny
     statement holds when Squid's answer or Amazon S3's holds.
  3. An Allow statement keeps radosgw's evaluation for both. Amazon S3's answer there would grant
     on rgw-go what radosgw refuses on the same zone; that is the owner's decision, with S8's
     NotAction Allow, and until the owner makes it rgw-go differs only on the refusing side.
- **Specs:** per release, each negated operator on an absent key and on a present one, in a Deny
  and in an Allow statement; Null true and false on an absent and a present key, in each; the
  IfExists forms unchanged.
- **Exclusions and registry:** a `docs/differences.md` entry; the rgw-go lines of the registry
  entries L7 adds for the absent-key rule.
- **PR:** one. **Brief:** about 40 lines.

### Task S10: a Deny's condition key names match without regard to case

Found by L7's adversarial review (F3), and numbered here before L7 merged (PP-12).

- **Layer:** policy (`internal/policy`). **Files:** the condition key's parse and the environment
  lookup (`internal/policy/env.go`, the condition parser) and their specs; `docs/differences.md`;
  `docs/ceph-upstream-bugs.md`. **Cluster:** no.
- **Security boundary:** policy evaluation is authorization; adversarial review applies (PP-14).
- **Behaviour:**
  1. In a Deny statement, a condition's key name matches the request context's key whatever the
     case of either, as the IAM User Guide's condition element page says of Amazon S3 (cited at
     implementation). radosgw keeps the key as the policy spells it
     ([rgw_iam_policy.cc:476-483](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_iam_policy.cc#L476-L483),
     [rgw_iam_policy.cc:486-493](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_iam_policy.cc#L486-L493)) and finds it in an
     exact-match `std::unordered_multimap<std::string, std::string>`
     ([rgw_iam_policy.h:326](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_iam_policy.h#L326),
     [rgw_iam_policy.h:345](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_iam_policy.h#L345)), and rgw-go matches it today.
  2. An Allow statement keeps radosgw's exact match, as in S9, until the owner decides.
  3. Only the key's name folds: each operator keeps its own rule for the values.
- **Specs:** per release, an `aws:` and an `s3:` key spelled in another case, in a Deny and in an
  Allow statement; the exact spelling unchanged.
- **Exclusions and registry:** a `docs/differences.md` entry; the rgw-go line of the registry
  entry L7 adds for the key names.
- **PR:** one. **Brief:** about 30 lines.

### Task S11: a bound on an XML request body's elements and depth

Found by L7's adversarial review (F5), and numbered here before L7 merged (PP-12).

- **Layer:** the XML reader (`internal/xmltext`) and its specs; `docs/differences.md`.
  **Cluster:** no.
- **Security boundary:** the request path's parsing of untrusted bytes; adversarial review applies
  (PP-14).
- **Behaviour:**
  1. The tree builder refuses a document whose element count or nesting depth passes a bound, and
     stops building at the bound, with the error each op gives for a body it cannot parse. Today
     a body at `rgw_max_put_param_size` of nested or flat elements costs tens of milliseconds and
     60 to 110 times its size in allocation (measured at L7's head), and DeleteObjects and the
     lock subresources read such a body from a requester the permission check then refuses.
  2. The bounds admit every document an honest client sends within radosgw's own limits: the
     largest DeleteObjects, lifecycle configuration (`rgw_lc_max_rules`), CORS, tagging and
     website documents within `rgw_max_put_param_size`, measured at implementation; the bounds
     and their reasons are recorded.
  3. radosgw's `RGWXMLParser` sets no such bound on expat, installing only its element and
     character handlers ([rgw_xml.cc:219-221](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_xml.cc#L219-L221),
     [rgw_xml.cc:219-221](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_xml.cc#L219-L221)), so this is a difference.
- **Specs:** a document at each bound parses and one past it is refused, its allocation bounded
  (shown by an allocation count); each op's largest honest document parses.
- **Exclusions and registry:** a `docs/differences.md` entry.
- **PR:** one. **Brief:** about 35 lines.

### Task S12: the object writes authorize the ACL and tags they set as Amazon S3 does

Found by S8's adversarial review (B-I1), and numbered here before S8 merged (PP-12).

- **Layer:** op (`internal/op`) and authz. **Files:** the permission checks of PutObject,
  CreateMultipartUpload, CopyObject's destination and the POST upload, and their specs;
  `docs/differences.md`; `docs/ceph-upstream-bugs.md`. **Cluster:** no.
- **Security boundary:** request authorization; adversarial review applies (PP-14).
- **Behaviour:**
  1. A write that sets an object ACL (`x-amz-acl` or a grant header, or the POST form's `acl`) is
     also authorized as s3:PutObjectAcl, and one that sets tags (`x-amz-tagging`, or the POST
     form's `tagging`) as s3:PutObjectTagging, where Amazon S3's references require it (cited at
     implementation from the SDK's operation documentation, for each of the four operations; the
     PutObject reference requires both). radosgw evaluates s3:PutObject alone in each
     ([rgw_op.cc:3983](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_op.cc#L3983), [rgw_op.cc:4192](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_op.cc#L4192) for PutObject;
     [rgw_op.cc:6284](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_op.cc#L6284), [rgw_op.cc:6951](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_op.cc#L6951) for CreateMultipartUpload;
     [rgw_op.cc:5491](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_op.cc#L5491), [rgw_op.cc:6054](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_op.cc#L6054) for CopyObject;
     [rgw_op.cc:4600](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_op.cc#L4600), [rgw_op.cc:4893](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_op.cc#L4893) for the POST upload), and rgw-go
     copies it today.
  2. This follows rgw-go's CreateBucket, which already authorizes its ACL headers as
     s3:PutBucketAcl too (the registry's "radosgw's CreateBucket takes an ACL other than private
     without s3:PutBucketAcl"). It refuses on rgw-go writes radosgw serves, on both the Allow and
     the Deny side, so it is recorded as a difference.
- **Specs:** per release and per operation, a requester allowed s3:PutObject alone setting an ACL
  and setting tags; the same with the second action allowed; an explicit Deny of s3:PutObjectAcl
  or s3:PutObjectTagging, by Action and by NotAction; a write that sets neither, unchanged.
- **Exclusions and registry:** a `docs/differences.md` entry; the rgw-go line of the registry
  entry S8 adds ("radosgw's PutObject sets the object ACL and tags its headers name under
  s3:PutObject alone").
- **PR:** one. **Brief:** about 40 lines.

### Task S13: CopyObject and CreateMultipartUpload evaluate s3:PutObject with the ACL and tag condition keys

Found by S12's adversarial review (Important 1), and numbered here before S12 merged (PP-12).

- **Layer:** authz. **Files:** the policy environment of CopyObject's destination and of
  CreateMultipartUpload, and their specs; `docs/differences.md`; the registry entry S12 adds.
  **Cluster:** no.
- **Security boundary:** request authorization; adversarial review applies (PP-14).
- **Behaviour:**
  1. CopyObject and CreateMultipartUpload evaluate s3:PutObject with the request's
     `s3:x-amz-acl`, `s3:x-amz-grant-*` and request-tag condition keys, as PutObject does.
  2. Whether Amazon S3 sets those keys for the two operations is decided at implementation from
     Amazon's documentation of the s3:PutObject condition keys. If no Amazon text decides it, the
     keys are set: a policy written to govern every write of an object must not be skipped by two
     of them.
  3. Under such a policy, rgw-go then refuses CopyObject and CreateMultipartUpload writes that
     radosgw serves; the differences entry records it.
- **Why:** radosgw adds those keys to the environment only for PutObject and the ACL operations,
  not for CopyObject or CreateMultipartUpload, and rgw-go copies it (S12's registry entry). So a
  bucket policy that conditions s3:PutObject on `s3:x-amz-acl`, for example one that requires
  `bucket-owner-full-control`, binds a PutObject but not a CopyObject or a
  CreateMultipartUpload carrying the same headers. S12's own s3:PutObjectAcl and
  s3:PutObjectTagging checks carry the keys on all three writes, so the gap is in policies written
  against s3:PutObject alone.
- **Specs:** per release, a bucket policy conditioning s3:PutObject on `s3:x-amz-acl`
  (StringEquals, and StringNotEquals `bucket-owner-full-control`) and on a request tag: PutObject,
  CopyObject and CreateMultipartUpload carrying the same headers give the same answer.
- **PR:** one. **Brief:** about 35 lines.

### Task S14: a Deny reads the request context Amazon S3 builds

Found by S9's implementation and task review, and numbered here before S9 merged (PP-12).

- **Layer:** authz and policy. **Files:** the request context (`internal/authz/env.go`), the Deny
  seam S9 adds to condition evaluation, and their specs; `docs/differences.md`; the registry
  entries S9 adds. **Cluster:** no.
- **Security boundary:** policy evaluation is authorization; adversarial review applies (PP-14).
- **Behaviour:**
  1. A Deny statement's conditions read, besides radosgw's keys, the keys Amazon S3 sets on an S3
     request that radosgw leaves out or sets to another value, wherever rgw-go knows the value
     Amazon S3 gives:
     - aws:SecureTransport `false` on a request that is not secure, where radosgw sets the key only
       to `true`
       ([rgw_op.cc:865-867](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_op.cc#L865-L867),
       [rgw_op.cc:900-902](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_op.cc#L900-L902));
     - aws:CurrentTime and aws:EpochTime in Amazon S3's formats (the registry's "radosgw swaps
       aws:CurrentTime and aws:EpochTime");
     - the S3 keys the registry entry S9 adds for the class lists, such as s3:signatureversion,
       s3:authType and s3:x-amz-content-sha256.
  2. Each key's value comes from Amazon S3's documentation of it, cited at implementation. A key
     whose value no Amazon text decides stays as radosgw leaves it, and the differences entry
     names it.
  3. An Allow statement keeps radosgw's context, as S9 keeps its evaluation, until the owner
     decides. The added keys are visible to a Deny's conditions alone.
  4. Under a Deny whose condition holds only on Amazon S3's context, rgw-go refuses requests
     radosgw serves. The differences entry records it, and S9's paragraph on keys rgw-go does not
     set drops the keys this task sets.
- **Why:** S9 holds a Deny's negated operator on an absent key, as Amazon S3 does. But rgw-go's
  context lacks keys Amazon S3 always has, so such a Deny refuses every request it covers where
  Amazon S3 refuses only the requests whose value fails it. And a condition on a value radosgw
  never sets, such as aws:SecureTransport's `false`, never holds where Amazon S3's does.
- **Specs:** per release, in a Deny and in an Allow statement:
  - aws:SecureTransport on a secure and a plain request;
  - aws:CurrentTime and aws:EpochTime under a Numeric and a Date operator;
  - each added S3 key under a negated and a plain operator;
  - every Allow answer unchanged.
- **Exclusions and registry:** a `docs/differences.md` entry; the rgw-go lines of S9's two
  registry entries and of the time-swap entry.
- **PR:** one. **Brief:** about 40 lines.

### Task S15: CompleteMultipartUpload under a Deny on `s3:x-amz-acl`

Found by S13's implementation (concern 3) and task review (Minor 1), and numbered here before S13
merged (PP-12).

- **Layer:** authz, and under outcome (b) the multipart op. **Files:** the policy environment of
  CompleteMultipartUpload (`internal/authz/env.go`); under outcome (b), CreateMultipartUpload's
  record of the keys it carried (`internal/op/initmultipart.go`) and the completion's read of it;
  their specs; `docs/differences.md`; `docs/ceph-upstream-bugs.md`. **Cluster:** no.
- **Security boundary:** request authorization; adversarial review applies (PP-14).
- **Why:**
  - Under a bucket policy that denies s3:PutObject with `StringNotEquals` `s3:x-amz-acl`
    `bucket-owner-full-control`, the Deny form of "require bucket-owner-full-control", rgw-go
    refuses every CompleteMultipartUpload. The completion sends no ACL header, its s3:PutObject
    check carries no `s3:x-amz-acl`, and S9 holds a Deny's negated operator on an absent key true,
    as the IAM User Guide says Amazon does
    ([reference_policies_elements_condition_operators.md:10](https://github.com/awsdocs/iam-user-guide/blob/e2b8637a825b9f292bb04af61277d067dfcc5676/doc_source/reference_policies_elements_condition_operators.md?plain=1#L10)).
    So no multipart upload completes under that policy, whatever its CreateMultipartUpload sent.
  - radosgw completes them. `RGWCompleteMultipart::verify_permission` adds only the encryption
    keys
    ([rgw_op.cc:6348-6363](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_op.cc#L6348-L6363),
    [rgw_op.cc:7021-7036](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_op.cc#L7021-L7036)),
    and `Condition::eval` answers a negated operator on an absent key false
    ([rgw_iam_policy.cc:854-869](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_iam_policy.cc#L854-L869),
    [rgw_iam_policy.cc:873-889](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_iam_policy.cc#L873-L889);
    the registry's "radosgw's negated condition operators are false on an absent key").
  - Under Amazon's own recommended form, an Allow with `StringEquals` `s3:x-amz-acl`
    `bucket-owner-full-control` as the only grant
    ([ensure-object-ownership.md:41-67](https://github.com/awsdocs/amazon-s3-userguide/blob/1b918e0a0da664a139aad2ceb5d2ef10187c272f/doc_source/ensure-object-ownership.md?plain=1#L41-L67)),
    both gateways refuse every completion.
  - No pinned Amazon text says whether Amazon S3 sets `s3:x-amz-acl` on a completion, for
    example from the upload's CreateMultipartUpload. The user guide requires s3:PutObject "to
    complete a multipart upload"
    ([mpuoverview.md:125](https://github.com/awsdocs/amazon-s3-userguide/blob/1b918e0a0da664a139aad2ceb5d2ef10187c272f/doc_source/mpuoverview.md?plain=1#L125))
    and names no condition key there, and none of its pages that name `s3:x-amz-acl` or
    `bucket-owner-full-control` says how a multipart upload is judged against them (read at
    that commit). If Amazon omits the key, it refuses as rgw-go does; if it carries the
    upload's, it completes an upload created with the ACL.
- **Behaviour:**
  1. **Establish Amazon's answer first:** whether Amazon S3 serves a CompleteMultipartUpload under
     the Deny above, for an upload whose CreateMultipartUpload sent
     `x-amz-acl: bucket-owner-full-control`, one that sent another ACL, and one that sent none.
     The sources are pinned AWS documentation (the S3 user guide and API reference, the IAM User
     Guide, the Service Authorization Reference), AWS knowledge-center articles cited with the
     date they were read, and an s3-test that records Amazon's answer (one asserting the
     completion and not marked `fails_on_aws`). One lead, which does not settle it alone:
     [ensure-object-ownership.md:69-77](https://github.com/awsdocs/amazon-s3-userguide/blob/1b918e0a0da664a139aad2ceb5d2ef10187c272f/doc_source/ensure-object-ownership.md?plain=1#L69-L77)
     gives `aws s3 cp --acl bucket-owner-full-control` as the write that satisfies the Allow form,
     and names PutObject in the refusal. The CLI makes a multipart upload of a file above its
     multipart threshold; whether the page speaks for such a file is to be checked, not assumed.
     The task records each source read and its answer. If nothing settles it, the task says so
     and stops for the owner's ruling between (a) and (b). An answer that is neither (a) nor (b), such as completing an upload created
     without the ACL, also goes to the owner.
  2. **Outcome (a), refuse as now:** Amazon refuses, or the owner rules (a). It is fail-closed and
     follows the IAM rule. The completion's environment is unchanged. The differences entry of
     S9's absent-key rule, and S13's sentence that CompleteMultipartUpload adds no ACL key, state
     that under a negated Deny on `s3:x-amz-acl` no multipart upload completes on rgw-go, where
     radosgw completes it.
  3. **Outcome (b), the upload's keys:** Amazon completes the upload created with the ACL, or the
     owner rules (b). CreateMultipartUpload records the `s3:x-amz-acl` and `s3:x-amz-grant-*`
     keys it was judged with, those whose headers it sent, and the completion's s3:PutObject
     check carries them. An ACL header the completion itself sends still adds nothing, since the
     completion does not set the ACL.
     - The record keeps the RADOS formats byte-identical: the completed head carries exactly the
       attrs radosgw's completion writes, and radosgw still completes an upload rgw-go created.
       The upload stores its ACL as an encoded policy, not as the headers that made it
       (`internal/op/initmultipart.go`), so the task shows where the record lives, or how the
       keys are recovered, without a new attr reaching the head.
     - An upload with no record, one that radosgw created on the same zone among them, is judged
       as under (a): on an absent key.
     - Whether the recorded keys reach an Allow statement's conditions, or a Deny's alone as S14's
       added keys do, is the owner's, in the same ruling. If a Deny's alone, the Allow form above
       still refuses every completion, as radosgw does, and the differences entry says so.
  4. UploadPart is not changed here: both gateways judge it by its own headers, and an UploadPart
     that does not repeat the ACL header is refused under either policy form on both. Step 1
     records Amazon's answer for it too; one that differs becomes a numbered task (PP-12).
- **Specs:** per release, uploads created with `bucket-owner-full-control`, with `public-read`
  and with no ACL header, before the bucket policy is set (S13 judges a CreateMultipartUpload by
  its own headers), each completed:
  - under the `StringNotEquals` Deny: (a) 403 for all three; (b) 200, 403, 403;
  - under a positive Deny, `StringEquals` `s3:x-amz-acl` `public-read`: (a) 200 for all three;
    (b) 200, 403, 200;
  - under the Allow form as the only grant, as the owner's ruling sets it;
  - a completion that itself sends `x-amz-acl`, judged as one that sends none;
  - under (b), an upload with no record judged as under (a), and a completed head whose attrs are
    those radosgw's completion writes;
  - the encryption keys a completion adds, unchanged;
  - an s3-test of the completion under the Deny, where reasonable, with its pin move in this
    task's PR (PP-19); it is the natural home for S13's review's missing `StringNotEquals` case.
- **Exclusions and registry:** a `docs/differences.md` entry, or the lines above, for each
  answer that differs from radosgw's; the rgw-go line of the registry's "radosgw's negated
  condition operators are false on an absent key" names the completion's answer.
- **PR:** one. **Brief:** about 60 lines.

### Task S16: a Deny's typed operator over a repeated tag key

Found by S13's adversarial review (outside the PR, older than it), and numbered here before S13
merged (PP-12).

- **Layer:** tags and the S3 handlers, and policy for item 3. **Files:** the tag set's parse of a
  request (`internal/tags`); the tag reads of PutObject, CopyObject, CreateMultipartUpload and
  PutObjectTagging in `internal/s3`; for item 3, condition evaluation
  (`internal/policy/condition.go`); their specs; `docs/differences.md`;
  `docs/ceph-upstream-bugs.md`. **Cluster:** no.
- **Security boundary:** request authorization; adversarial review applies (PP-14).
- **Why:**
  - A Deny of s3:PutObject with `NumericGreaterThan` `s3:RequestObjectTag/level` `5` is evaded by
    repeating the key: Squid serves `level=9&level=1` and stores level=9, and Tentacle serves
    `level=1&level=9`, alone or after eight other tags. Each release refuses the other order.
    It holds for PutObject on main since S12, and for CopyObject under REPLACE and
    CreateMultipartUpload since S13 gave them the tag keys.
  - radosgw adds every pair of `x-amz-tagging` to the environment, a repeated key as one key
    with several values
    ([rgw_op.cc:3970-3972](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_op.cc#L3970-L3972),
    [rgw_op.cc:4179-4181](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_op.cc#L4179-L4181)),
    and its Numeric, Date, Bool, Binary and IpAddress operators compare the one value
    `env.find` returns
    ([rgw_iam_policy.cc:880](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_iam_policy.cc#L880)
    and the typed cases from
    [rgw_iam_policy.cc:918](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_iam_policy.cc#L918),
    [rgw_iam_policy.cc:900](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_iam_policy.cc#L900)
    and from
    [rgw_iam_policy.cc:938](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_iam_policy.cc#L938)).
    rgw-go's `policy.Env.Find` reproduces which value each release reads (`docs/differences.md`,
    "A typed condition on a repeated key reads the value upstream's builds read").
  - radosgw takes a repeated key on every write: `check_and_add_tag` refuses only a full set,
    an empty key and an overlong key or value, and the set is a `std::multimap`
    ([rgw_tag.cc:23-35](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_tag.cc#L23-L35),
    [rgw_tag.cc:23-35](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_tag.cc#L23-L35);
    [rgw_tag.h:13-16](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_tag.h#L13-L16),
    [rgw_tag.h:13-16](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_tag.h#L13-L16)).
    PutObjectTagging's body goes through the same check
    ([rgw_tag_s3.cc:32-53](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_tag_s3.cc#L32-L53),
    [rgw_tag_s3.cc:32-53](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_tag_s3.cc#L32-L53)).
    rgw-go's `tags.ParseHeader` keeps a repeated key too.
  - Amazon S3 refuses it. Its user guide: "Tags that are associated with an object must have
    unique tag keys"
    ([object-tagging.md:6](https://github.com/awsdocs/amazon-s3-userguide/blob/1b918e0a0da664a139aad2ceb5d2ef10187c272f/doc_source/object-tagging.md?plain=1#L6)).
    Its PutObjectTagging reference names the error, `InvalidTag`, "if the tag did not pass input
    validation", pointing to that page
    ([service-2.json:1307](https://github.com/boto/botocore/blob/6411f5c81a991cc868f29eddf1a8eb0beb9da37d/botocore/data/s3/2006-03-01/service-2.json#L1307),
    botocore 1.35.0). No pinned text names the error a header write gives.
  - The registry's "radosgw evaluates a repeated x-amz-tagging key as one multivalued
    s3:RequestObjectTag condition key" covers the negated string operators only, not the typed
    read.
- **Behaviour:**
  1. **Item 1 applies: refuse the repeated key.** Refusing is Amazon's documented answer, so a
     tag set that names a key twice is refused on every write that takes one, before the
     request is authorized:
     - PutObject's `x-amz-tagging`;
     - CopyObject's, exactly when the copy stores the header's tags (`replaceTags` today, the
       tagging directive once WP-31 serves it);
     - CreateMultipartUpload's. It parses its header once authorized today, as radosgw does
       (S13's report); the refusal moves ahead of the check, so no request passes a check that
       read one value of the key;
     - PutObjectTagging's body. It adds no `s3:RequestObjectTag` key in either gateway, so the
       evasion does not reach it, but Amazon's rule is about the set an object holds.
     Each op answers as it answers a tag set that fails `check_and_add_tag` today: 400
     InvalidArgument on the header writes, as PutObject refuses an eleven-tag header, and 400
     InvalidTag on PutObjectTagging, as the reference names. A later write that takes a tag set,
     such as the POST upload's `tagging` field, refuses it the same way.
     Whether Amazon counts keys that differ only in case as one is taken from Amazon's text at
     implementation. If no text decides, they stay distinct, as both gateways hold them today,
     and S10's Deny reading covers them.
  2. **Item 2, holding a Deny's typed operator over every value of a request key, does not
     apply** to the request's tags: once item 1 refuses a repeated key, no `s3:RequestObjectTag`
     key reaches the environment with two values.
  3. A repeated key still reaches the environment from a tag set radosgw stored on the same
     zone, through `s3:ExistingObjectTag/<key>`, since the decode of a stored set must not refuse
     it. There a Deny's typed operator holds if any value of the key makes it hold, which fails
     closed. An Allow keeps radosgw's read, as S9 keeps its evaluation, until the owner decides.
- **Specs:** per release:
  - under a bucket Deny of s3:PutObject with `NumericGreaterThan` `s3:RequestObjectTag/level`
    `5`: `level=9&level=1`, `level=1&level=9` and the latter after eight other tags, on PutObject,
    CopyObject under REPLACE and CreateMultipartUpload, each refused 400 with nothing stored and
    no upload left; `level=9` refused 403 and `level=1` served, unchanged;
  - PutObjectTagging with a body that repeats a key: 400 InvalidTag, the object's tags unchanged;
  - a copy under COPY with such a header: as before, since it does not store the header;
  - an object whose stored tag set repeats `level`, under a Deny of s3:GetObject with
    `NumericGreaterThan` `s3:ExistingObjectTag/level` `5`: refused for either order of the
    values; under an Allow so conditioned, unchanged;
  - an s3-test of the header writes and of PutObjectTagging, with its pin move in this task's
    PR (PP-19).
- **Exclusions and registry:** a `docs/differences.md` entry for the refusal, which radosgw does
  not make, and for item 3; the entry "A typed condition on a repeated key reads the value
  upstream's builds read" drops the request's tags from the keys that repeat. A
  `docs/ceph-upstream-bugs.md` entry for the typed read of a repeated key, mechanism only,
  possibly security-relevant and sent to rgw-bug-reproduction (PP-4); the rgw-go line of the
  repeated-key entry above.
- **PR:** one. **Brief:** about 55 lines.

### Task S17: a Deny reads s3:signatureAge, s3:TlsVersion and s3:LocationConstraint

**Checked on 2026-12-25: the fault stands** for all three keys: no code sets them. The Denies that Amazon
documents on them do not hold, on either gateway, and a client whose presigned URL is too old, or whose TLS is
too low, is served. POST object is served since BC-33, so (a) fills the form's credentials itself
(`internal/op/postobject.go`). Start with (a), which closes a Deny that Amazon's own guide gives. (c) needs a
document parsed before the request is authorized, for a policy that can only be an identity's, and goes last.
Line numbers below are those of the day the section was written; go by the function's name.

The policy specs need no store. Those that serve or create something run on a cluster of each release, by
T-12's fixture. **Deliberate breaks:** each key given to an Allow; an age counted in seconds; a date ahead of
the clock taken as young; a document that does not parse answered before the check.

Found by S14's task review (Important 2), and numbered here before S14 merged (PP-12).

- **Layer:** auth, the S3 handler, op and authz, in one slice per key. **Files:** (a) the auth
  result and the request (`internal/op/identity.go`, `internal/op/request.go`), the verifier's
  results (`internal/auth/verifier.go`, `internal/auth/sigv4.go`,
  `internal/auth/browserupload.go`, `internal/op/browserupload.go`) and `s3.ApplyAuth`
  (`internal/s3/handler.go`); (b) `s3.ParseRequest` (`internal/s3/request.go`) and the request;
  (c) CreateBucket (`internal/op/bucketops.go`, `internal/s3/bucket.go`) and the request; for
  each, S14's Deny-only context in `internal/authz/env.go`; their specs; `docs/differences.md`;
  `docs/ceph-upstream-bugs.md`. **Cluster:** yes, both releases.
- **Security boundary:** policy evaluation is authorization, and (c) parses a client's document
  before the request is authorized; adversarial review applies (PP-14).
- **Why:** S14 leaves the three keys absent, as radosgw does, because rgw-go does not hold their
  values when it authorizes (S14's report, ruling 3):
  - SigV4's signing time stays inside auth. `parseV4Query` and `parseV4Header` parse
    `X-Amz-Date` into private credentials (`internal/auth/sigv4.go:137-150`, `:191-195`), and
    `op.AuthResult` (`internal/op/identity.go:92-139`), which `s3.ApplyAuth` copies into the
    request (`internal/s3/handler.go:540-562`), carries no time.
  - The request holds TLS as a bool (`internal/op/request.go:81`), set from
    `http.Request.TLS != nil` (`internal/s3/request.go:109`). v20.2.4's frontend holds the
    version as `TLS_VERSION`, for bucket logging alone
    ([rgw_asio_frontend.cc:326-334](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_asio_frontend.cc#L326-L334)).
  - CreateBucket reads its `CreateBucketConfiguration` in `Params`, which Execute runs once
    VerifyPermission has passed (`internal/op/bucketops.go:139-155`, `:253-258`;
    `internal/s3/bucket.go:109-126`), as radosgw's `execute` calls `get_params` after
    `verify_permission`
    ([rgw_op.cc:3215-3244](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_op.cc#L3215-L3244)
    and [rgw_op.cc:3458-3462](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_op.cc#L3458-L3462),
    [rgw_op.cc:3443-3472](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_op.cc#L3443-L3472)
    and [rgw_op.cc:3686-3690](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_op.cc#L3686-L3690)).

  radosgw sets none of the three at either tag: a search of its rgw sources finds
  `s3:LocationConstraint` and `s3:signatureAge` only in rows its keyword table comments out
  ([rgw_iam_policy_keywords.gperf:110](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_iam_policy_keywords.gperf#L110),
  [:116](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_iam_policy_keywords.gperf#L116);
  [rgw_iam_policy_keywords.gperf:111](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_iam_policy_keywords.gperf#L111),
  [:117](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_iam_policy_keywords.gperf#L117))
  and `s3:TlsVersion` nowhere. So AWS's own Denies are judged on an absent key. The one that
  denies "any Amazon S3 presigned URL request ... if the signature is more than 10 minutes old"
  ([using-presigned-url.md:48](https://github.com/awsdocs/amazon-s3-userguide/blob/1b918e0a0da664a139aad2ceb5d2ef10187c272f/doc_source/using-presigned-url.md?plain=1#L48),
  [:62](https://github.com/awsdocs/amazon-s3-userguide/blob/1b918e0a0da664a139aad2ceb5d2ef10187c272f/doc_source/using-presigned-url.md?plain=1#L62))
  and the one of TLS below 1.2 never hold, and the one of every Region but one refuses every
  CreateBucket, by S9's absent-key rule.
- **Behaviour:** each key is visible to a Deny alone, through S14's Deny-only context
  (`policy.Env.SetForDeny`), so every Allow answer is unchanged (S14's Behaviour 3). The keys
  go on the actions S14 puts its S3 keys on, every `s3:` action rgw-go checks (S14's report,
  ruling 5), but for `s3:LocationConstraint`.
  1. **(a) `s3:signatureAge`** is "the length of time, in milliseconds", for "Presigned URLs" and
     "Presigned POST", and "In Signature Version 2, this value is always set to 0" (the S3 API
     Reference's
     [bucket-policy-s3-sigv4-conditions](http://web.archive.org/web/20260520053457/https://docs.aws.amazon.com/AmazonS3/latest/API/bucket-policy-s3-sigv4-conditions.html)
     as archived on 2026-05-20, read 2026-11-21); "the age in milliseconds of the request
     signature"
     ([list_amazons3.md:76](https://github.com/awsdocs/amazon-s3-developer-guide/blob/e5e6bbd2771d39e8ce3736849548a94b98d5094b/doc_source/list_amazons3.md?plain=1#L76)
     in the S3 developer guide's archived source).
     - **Seam:** `op.AuthResult` carries the version of the signature auth verified and, for
       SigV4, its signing time, and `s3.ApplyAuth` copies both into `op.Request` as it copies
       `Route`. The verifier sets them where it builds its result
       (`internal/auth/verifier.go:167-170`), from the time it parsed. `AuthenticateBrowserUpload`
       sets them from the form's algorithm and its `x-amz-date`, which
       `op.BrowserUploadCredentials` gains (`internal/op/browserupload.go:14-30`), parsed as
       SigV4's basic form (`internal/auth/encoding.go:130`) and refused nowhere, since radosgw
       checks it nowhere (`internal/auth/browserupload.go:23-28`).
     - **Values:** whole milliseconds, in decimal, from the signing time to the clock reading S14
       takes for `aws:CurrentTime`: a SigV4 presigned URL's from its `X-Amz-Date`; a SigV4 form's
       from its `x-amz-date`, a field the form's signed policy must name, since BC-30's `Check`
       refuses a field no condition checked (`internal/postpolicy/policy.go:194-221`,
       `internal/postpolicy/env.go:49-61`); `0` for a SigV2 presigned URL and a SigV2 form. A
       SigV4 form whose `x-amz-date` does not parse, which an uploader can send only where the
       signed policy admits it, gives none. A route Amazon does not name gets none, as radosgw
       leaves it (S14's Behaviour 2): the header route of either version, an anonymous request
       and an unknown route.
     - **A signing time in the future,** which a presigned SigV4 URL may carry since auth checks
       no skew on that route (`internal/auth/sigv4.go:177-178`), counts by its distance from the
       clock reading. A Deny on `NumericGreaterThan` then refuses a URL dated further ahead than
       its bound as it refuses one signed longer ago, so whatever date a URL names, such a Deny
       serves it only within the bound of that date. No Amazon text read gives a value there.
     - POST object is served since BC-33, so (a) fills the credentials' `x-amz-date` from the form.
  2. **(b) `s3:TlsVersion`** is "the TLS version used by the client", compared as a number:
     Amazon's examples deny "lower than 1.2, for example, 1.1 or 1.0" under `NumericLessThan`
     `1.2` and allow "higher than 1.1, for example, 1.2, 1.3"
     ([amazon-s3-policy-keys.md:288](https://github.com/awsdocs/amazon-s3-userguide/blob/1b918e0a0da664a139aad2ceb5d2ef10187c272f/doc_source/amazon-s3-policy-keys.md?plain=1#L288),
     [:291](https://github.com/awsdocs/amazon-s3-userguide/blob/1b918e0a0da664a139aad2ceb5d2ef10187c272f/doc_source/amazon-s3-policy-keys.md?plain=1#L291),
     [:306-307](https://github.com/awsdocs/amazon-s3-userguide/blob/1b918e0a0da664a139aad2ceb5d2ef10187c272f/doc_source/amazon-s3-policy-keys.md?plain=1#L306-L307),
     [:316](https://github.com/awsdocs/amazon-s3-userguide/blob/1b918e0a0da664a139aad2ceb5d2ef10187c272f/doc_source/amazon-s3-policy-keys.md?plain=1#L316)).
     - **Seam:** `op.Request` carries the negotiated version, which `ParseRequest` sets from
       `http.Request.TLS.Version` beside the bool.
     - **Value:** the version as `major.minor`, `1.2` or `1.3`, the two the frontend negotiates.
     - **None without TLS.** A plain-HTTP request carries no version, and no Amazon text read
       gives a value for one. So the Deny of TLS below 1.2 does not refuse it, the TLS-only Deny
       on `aws:SecureTransport` being the one that refuses plain HTTP (S14), and a negated form,
       such as `NumericNotEquals` `1.3`, refuses it by S9's absent-key rule.
     - **Untold behind a trusted proxy, and the Deny holds** (the owner, 2026-12-26; the plan
       had such requests served, the key absent). A request that a TLS-terminating proxy marks
       https under `rgw_trust_forwarded_https`, by `Forwarded` or `X-Forwarded-Proto`, has a
       version neither header passes on, so every condition of a Deny on the key holds for it,
       Amazon's Deny of TLS below 1.2 included. A header that is there counts as marked
       unless it names http, names no other scheme and reads whole by RFC 7239, so that no spelling
       is a way round.
     - **Today the Deny of TLS below 1.2 never fires,** on rgw-go or radosgw: the key is absent
       and `NumericLessThan` is not negated. What keeps TLS 1.0 and 1.1 out is the frontend's
       floor, TLS 1.2, which rgw-go sets itself whatever `ssl_options` says
       (`internal/frontend/tls.go:39-42`; the one TLS listener, `internal/frontend/server.go:49`,
       `:163`), not Go's default. The task keeps that floor; (b) lets the policy see the version
       above it.
  3. **(c) `s3:LocationConstraint`** is "a specific Region"
     ([list_amazons3.md:61](https://github.com/awsdocs/amazon-s3-developer-guide/blob/e5e6bbd2771d39e8ce3736849548a94b98d5094b/doc_source/list_amazons3.md?plain=1#L61)),
     the constraint a CreateBucket's configuration names: Amazon's example grants
     `s3:CreateBucket` under `StringLike` `sa-east-1` and denies it under `StringNotLike`, "a
     create bucket request is denied if the location constraint is not `sa-east-1`"
     ([amazon-s3-policy-keys.md:351](https://github.com/awsdocs/amazon-s3-userguide/blob/1b918e0a0da664a139aad2ceb5d2ef10187c272f/doc_source/amazon-s3-policy-keys.md?plain=1#L351),
     [:369](https://github.com/awsdocs/amazon-s3-userguide/blob/1b918e0a0da664a139aad2ceb5d2ef10187c272f/doc_source/amazon-s3-policy-keys.md?plain=1#L369),
     [:380](https://github.com/awsdocs/amazon-s3-userguide/blob/1b918e0a0da664a139aad2ceb5d2ef10187c272f/doc_source/amazon-s3-policy-keys.md?plain=1#L380),
     [:403-404](https://github.com/awsdocs/amazon-s3-userguide/blob/1b918e0a0da664a139aad2ceb5d2ef10187c272f/doc_source/amazon-s3-policy-keys.md?plain=1#L403-L404)).
     - **Order:** CreateBucket reads and parses its document before its s3:CreateBucket check
       and after its anonymous refusal (`internal/op/bucketops.go:145-147`), and only where a
       Deny of s3:CreateBucket in the identity's policies has a condition on the key. The body of
       every other refused request, an anonymous one's included, stays unread, as radosgw's does,
       and a client that sent `Expect: 100-continue` is sent none. The read keeps its bounds, the
       `rgw_max_put_param_size` of `readParamBody` (`internal/s3/bucket.go:149-174`) and S11's.
       PutObjectRetention is the pattern (`internal/op/objectretention.go:101-158`): the error of
       a document that does not read or parse is kept and answered where
       `Params` answers it today, after the name and ACL checks (`internal/s3/bucket.go:95-118`).
     - **Seam:** `op.Request` carries the constraint for the environment, as it carries `List`
       and `Lock` (`internal/op/request.go:120-126`), set before the s3:CreateBucket check; the op
       keeps the parsed document, or its error, for `Params`.
     - **Value:** the zonegroup the constraint names, the text before a `:`, the part that picks
       the bucket's zonegroup (`internal/s3/bucket.go:120-126`,
       `internal/op/bucketops.go:398-411`), so that a Deny of one zonegroup is not passed by
       naming a placement after it. None for a request with no document, or with a constraint
       absent or empty, which creates the bucket in the gateway's own zonegroup. Set for
       s3:CreateBucket alone, the one rgw-go action of the two the Service Authorization
       Reference lists the key for (`docs/ceph-upstream-bugs.md`, "radosgw sets few of the
       condition keys Amazon S3 sets on S3 requests"), so the further checks a CreateBucket
       makes, s3:PutBucketAcl among them (`internal/op/bucketops.go:259-273`), do not carry it.
     - **Error precedence, a `docs/differences.md` decision:** a document that does not read or
       parse has a constraint that cannot be told, so every condition of a Deny on the key holds
       and the request is refused 403 AccessDenied, where radosgw, whose Deny does not hold on an
       absent key, answers 400 InvalidArgument, as rgw-go did before
       (`internal/s3/bucket.go:238-249`). Every other answer keeps radosgw's order. Rejected:
       answering the 400 before authorization, which would tell a requester its policies refuse
       whether its document parses, and reorder every refused request.
- **Specs:** per release, in a Deny and in an Allow statement, each Allow answer unchanged:
  - (a) under a bucket Deny of s3:GetObject on `NumericGreaterThan` `s3:signatureAge` `600000`:
    a SigV4 presigned GET dated 11 minutes ago refused, one dated now served, one dated 11
    minutes ahead refused; a SigV2 presigned GET, a header-signed GET of either version and an
    anonymous GET served. Under `NumericEquals` `0` the SigV2 presigned GET refused; under
    `NumericNotEquals` `0` a header-signed GET refused, the key absent. Bounds of `1000` and
    `2000` against a URL 1.5 s old, holding and not (milliseconds). The auth result's version
    and time on each route, a SigV4 form's from its `x-amz-date`, none for one that does not
    parse, a SigV2 form's version alone. An Allow on `NumericLessThan` `600000` as the only
    grant refuses every route, as now.
  - (b) through `ParseRequest` and the evaluator, over TLS 1.2 and TLS 1.3 (the client's
    `MaxVersion`), over plain HTTP, and over plain HTTP from a trusted proxy that says https:
    under `NumericLessThan` `1.2` the proxied request alone refused; under `NumericLessThan`
    `1.3` TLS 1.2 and the proxied one refused; under `NumericNotEquals` `1.3` TLS 1.2, plain
    and proxied refused. An Allow on `NumericGreaterThan` `1.1` as the only grant refuses all,
    as now.
  - (c) under an identity Deny of s3:CreateBucket on `StringNotLike` `s3:LocationConstraint` the
    zonegroup's api name (CreateBucket reads the identity's policies alone,
    `internal/op/bucketops.go:148`): that name served, and with a placement after it; another
    zonegroup's refused 403, ahead of the location error it gets today; no document, an empty
    constraint and Tentacle's document with a `BucketIndex` and no constraint refused. Under
    `StringEquals` another zonegroup's name, that name with a placement refused. A malformed
    document refused 403 under either Deny, and 400 InvalidArgument with none. An anonymous
    CreateBucket refused 403 with its body unread. The s3:PutBucketAcl check of a CreateBucket with
    `x-amz-acl` `public-read` without the key. An Allow on `StringLike` the name as the only grant
    refuses every create, as now.
- **s3-tests (PP-19):**
  - (a): a bucket Deny of s3:GetObject on `NumericLessThan` `s3:signatureAge` `600000`, which
    refuses a fresh signature, refuses a SigV4 and a SigV2 presigned GET and serves a
    header-signed one; one on `NumericEquals` `0` refuses the SigV2 presigned GET. radosgw
    serves all of them, so the test is `fails_on_rgw`.
  - (b): a Deny on `NumericLessThan` `s3:TlsVersion` `1.4` refuses a GET over TLS, which radosgw
    serves, so `fails_on_rgw`. The test skips on a plain-HTTP run, as the harness's is
    (`hack/s3tests/run.sh:273`).
  - (c) needs an identity policy, which s3-tests sets through IAM under the `user_policy`
    marker, and the harness leaves IAM out until phase 3 (`hack/s3tests/excluded-markers.txt:49-55`).
    Its test is written with that marker and `fails_on_rgw`, and runs once phase 3 lifts it.
  - Each PR that adds a test moves the pin, with the known-differences lines its run needs.
- **Exclusions and registry:** S14's `docs/differences.md` entry, "A Deny reads the condition
  keys Amazon S3 sets", takes each key with its value, and drops it from the keys it leaves
  absent; (a)'s value for a future signing time and (c)'s error precedence are recorded there.
  The rgw-go line of the registry's "radosgw sets few of the condition keys Amazon S3 sets on S3
  requests" names the keys set.
- **PR split:** (a), (b) and (c), each with its specs, its s3-test and pin move, and its differences
  and registry edits: (a) first, (c) last. **Brief:** about 110 lines.

### Task S18: a Date Deny reads every W3C time form

**With S23** (the owner, 2026-12-25), in one pull request. Commits: S18 with its pin move, then S23. Each keeps its
own specs and deliberate breaks. One that review stops leaves the branch and becomes a task of its own before the
merge. Joined, beyond the specs of each: every Allow answer is what it was before the two.

**Checked on 2026-12-25: the fault stands.** A Deny over a key held as written still reads its Date values
through `policy.AsDate` alone (`Condition.EvalFor`, `internal/policy/condition.go`), which ends a time at `Z`.
So a Deny written with `+00:00` never holds, on either gateway. `amazonAnswer` now serves an Allow too
(`amazonAllows`, S31); this task changes neither. Line numbers below are those of the day the section was
written; go by the function's name.

**Changed on 2026-12-30, by the bundle's review.** An Allow's Date condition holds only where radosgw's evaluation
and Amazon S3's both do, as one that names a variable does (S47): `DateNotEquals` holds over a value radosgw skips, so
one with an offset granted at the instant it excludes. That is for a value that names one instant. One Amazon S3 cannot
read grants nothing, and a date without a time keeps radosgw's reading alone, but for four digits: those are a year
and a count of seconds, and both readings must hold. In a Deny's list one readable value that
holds decides, whatever stands beside it. "Every Allow answer is what it was" above no
longer stands.

**Deliberate breaks:** the new reading given to an Allow in place of radosgw's; an undefined answer taken to hold; an
offset dropped in place of applied; an unreadable value that ends the list.

Found by S14's adversarial review (outside the PR, older than it), and numbered here before S14
merged (PP-12).

- **Layer:** policy (`internal/policy`). **Files:** a Deny's evaluation of the Date operators in
  `internal/policy/condition.go` and its specs; `docs/differences.md`;
  `docs/ceph-upstream-bugs.md`. **Cluster:** no.
- **Security boundary:** policy evaluation is authorization; adversarial review applies (PP-14).
- **Why:**
  - A Deny whose Date condition is written with a UTC offset never holds: under
    `DateGreaterThan` `aws:CurrentTime` `2026-01-01T00:00:00+00:00`, or `-05:00`, a GetObject is
    served on main and at S14's head, on both releases (S14's adversarial review, probe P5).
    For a key the request holds as written, a Deny's Date operators convert through radosgw's
    reading (`internal/policy/condition.go:341-352`): `policy.AsDate` ends a time only at an
    upper-case `Z` (`internal/policy/convert.go:84-102`, `internal/iso8601/iso8601.go:84-86`),
    and the typed operators skip a condition value it cannot convert and are false where it
    cannot convert the key's value (`internal/policy/condition.go:1290-1327`).
  - radosgw reads them the same way at both tags: `as_date` hands a value that is not a number
    to `from_iso_8601`, whose `time_end` takes `Z` alone
    ([rgw_iam_policy.h:384-401](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_iam_policy.h#L384-L401),
    [rgw_iam_policy.h:403-420](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_iam_policy.h#L403-L420);
    [iso_8601.cc:74-78](https://github.com/ceph/ceph/blob/v19.2.7/src/common/iso_8601.cc#L74-L78),
    [iso_8601.cc:74-78](https://github.com/ceph/ceph/blob/v20.2.4/src/common/iso_8601.cc#L74-L78)),
    and its Date operators, `DateEquals` to `DateGreaterThanEquals`, skip such a value
    ([rgw_iam_policy.cc:940-959](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_iam_policy.cc#L940-L959),
    [rgw_iam_policy.cc:961-979](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_iam_policy.cc#L961-L979)).
    The registry's "radosgw's date conditions read no UTC offset" records it.
  - IAM takes "one of the W3C implementations of the ISO 8601 date formats" or epoch time
    ([reference_policies_elements_condition_operators.md:131](https://github.com/awsdocs/iam-user-guide/blob/e2b8637a825b9f292bb04af61277d067dfcc5676/doc_source/reference_policies_elements_condition_operators.md?plain=1#L131)),
    whose time zone designator is "Z or +hh:mm or -hh:mm"
    ([W3C-NOTE-datetime.html:165](https://github.com/exelearning/iteexe/blob/3f4452780a4b2cfd2bc9d9152e92dfd86d2ff0cc/exe/webui/docs/W3C-NOTE-datetime.html#L165),
    as `docs/differences.md` cites the note), and its policy checks name
    `YYYY-MM-DDThh:mm:ssTZD (1997-07-16T19:20:30+01:00)`
    ([access-analyzer-reference-policy-checks.md:1963](https://github.com/awsdocs/iam-user-guide/blob/e2b8637a825b9f292bb04af61277d067dfcc5676/doc_source/access-analyzer-reference-policy-checks.md?plain=1#L1963)).
  - rgw-go already reads those forms as Amazon S3 does, but only for a key the request holds in
    another case than the condition's (S10): `amazonAnswer` and its `amazonDates`
    (`internal/policy/condition.go:373-450`, `:761-794`), whose `amazonInstantValue` reads a
    date and time with an offset as the instant it names (`:863-916`).
- **Behaviour:**
  1. In a Deny, a Date operator over a key the request holds as written holds where radosgw's
     evaluation holds, or where Amazon S3's answer over that key, S10's `amazonAnswer`, is
     defined and holds. That reads an offset in the condition's values and in the key's value
     alike, so a request's or an object's tag written with one is read too, and `DateNotEquals`
     holds when no value names the key's instant.
  2. Where Amazon S3's answer is undefined, radosgw's evaluation alone decides, as it does for
     every other typed operator on a key held as written. It is undefined in the cases
     `docs/differences.md`'s "A Deny's condition key names match whatever their case" lists:
     where the readings of a date without a time, or of four digits, differ; for a value in no
     W3C form; and for a key holding several values. So the task adds a hold only where the IAM
     text decides one. It differs from the other-case path, where a condition with no answer
     holds, because there radosgw finds no key.
  3. **Which forms hold:** epoch seconds and every W3C form: a date and time with `Z`,
     `+hh:mm` or `-hh:mm`, to the minute, to the second or with a fraction of it; and a date, a
     year and month or a year, which Amazon S3's answer reads as any instant of it, as
     `docs/differences.md` says. A lower-case `t` or `z` is in none of them. It has no Amazon
     answer, and radosgw converts nothing that holds one, so a condition does not hold on such
     a value, in a Deny as in an Allow, on either gateway. The policy checks' wider "YYYY-MM-DD
     or other ISO 8601 date/time format"
     ([access-analyzer-reference-policy-checks.md:2198](https://github.com/awsdocs/iam-user-guide/blob/e2b8637a825b9f292bb04af61277d067dfcc5676/doc_source/access-analyzer-reference-policy-checks.md?plain=1#L2198))
     names no further form. Rejected: holding such a condition, as the other-case path holds one
     with no answer, which would refuse every request at every time for one mistyped letter;
     and reading a lower-case `z` as `Z`, a form no Amazon text names.
  4. An Allow keeps radosgw's evaluation, as S9 keeps it.
- **Specs:** per release, in a Deny and in an Allow statement, under each of the six Date
  operators, on `aws:CurrentTime` and `aws:EpochTime` in S14's Deny context and in radosgw's
  environment, and on a request tag:
  - a condition value with `Z`, `+00:00`, `-05:00`, and an offset that moves the instant across
    the request's time (a clock face ahead of it naming an instant behind it), each to the
    minute, to the second and with a fraction;
  - a lower-case `t` and a lower-case `z`, holding in neither statement;
  - a date alone, four digits and epoch seconds, unchanged;
  - the key's value written with an offset; the same key in another case, unchanged (S10);
  - `DateNotEquals` whose only value has an offset, which radosgw's half holds on Tentacle and
    not on Squid;
  - every Allow answer unchanged.
- **s3-tests (PP-19):** a bucket Deny of s3:GetObject on `DateGreaterThan` `aws:CurrentTime` an
  hour before the request, written with `+00:00`, with `-05:00`, and as a clock face ahead of
  the request whose offset names that past instant, each refused, where radosgw serves them, so
  `fails_on_rgw`; the same instant with a lower-case `z`, served by both. The task moves the pin
  with the known-differences lines.
- **Exclusions and registry:** `docs/differences.md`: the entry "A Deny's condition holds where
  Amazon S3's evaluation or radosgw's holds" adds the Date operators to the cases where a key
  held as written takes Amazon S3's answer, and says a lower-case `t` or `z` holds nowhere; "A
  Deny's condition key names match whatever their case" points to it. No registry entry is
  added: radosgw reads the offset forms as `policy.AsDate` does, which "radosgw's date
  conditions read no UTC offset" records at both tags, and that entry's rgw-go line says a Deny
  reads them for a key held as written too.
- S14 changed the same Deny evaluation (`policy.Statement`'s conditions and
  `policy.Condition.EvalFor`). **PR:** one. **Brief:** about 50 lines.

### Task S19: a write's s3:PutObjectTagging check carries its tags whatever its query holds

**With WP-40** (the owner, 2026-12-25), in one pull request. Commits: S19 with its pin move, then WP-40's spec.
Each keeps its own specs and deliberate breaks. One that review stops leaves the branch and becomes a task of its
own before the merge.

**Checked on 2026-12-25: the fault stands** (`opKeys`, `internal/authz/env.go:649`), and any requester can
bring it by adding `tagging` to the query of a CreateMultipartUpload. A Deny of s3:PutObjectTagging on a
request tag then does not hold. radosgw makes no such check at all, so rgw-go is never the laxer of the two.
Its s3:PutObject check carries the tags whatever the query holds. WP-31 is merged, so nothing holds this task
back. A POST object is told apart by its form already. Line numbers below are those of the day the section was
written; go by the function's name.

**Deliberate breaks:** the query read again for a write; the tagging op's own check given the header's tags.

Found by the authorization sweep of 2026-11-21 (F-A), on main, and numbered here (PP-12). It
overlaps public tracker [#82944](https://tracker.ceph.com/issues/82944), which reports the same
keys missing from radosgw's s3:PutObject check, the gap S13 closed on rgw-go.

- **Layer:** authz and op. **Files:** the policy environment (`opKeys`, `internal/authz/env.go`)
  and the write's check (`verifyACLAndTags`, `internal/op/writeacltags.go`), their specs;
  `docs/differences.md`. **Cluster:** yes, both releases.
- **Security boundary:** request authorization; adversarial review applies (PP-14).
- **Why,** mechanism only:
  - `opKeys` gives an s3:PutObjectTagging check the `s3:RequestObjectTag/<key>` keys of the
    `x-amz-tagging` header only when the query has no `tagging` key
    (`internal/authz/env.go:616-625`). The test is meant to tell PutObjectTagging's own op,
    whose tags are in its body, from a write's check of its header.
  - The query does not say which op a request is. A POST of an object dispatches on `uploadId`
    and then `uploads`, and `tagging` is no row of that method
    (`internal/s3/dispatch.go:296-304`), so a CreateMultipartUpload may carry the key.
  - CreateMultipartUpload checks s3:PutObjectTagging for its header through
    `verifyWriteHeaders` (`internal/op/initmultipart.go:81-86`,
    `internal/op/writeacltags.go:103-127`) and stores the header's tags on the upload
    (`internal/op/initmultipart.go:146-148`). With the key in its query that check is evaluated
    without the request-tag keys, while the same request's s3:PutObject check carries them
    (`writeKeys`, `internal/authz/env.go:101-119`).
  - The check is rgw-go's own (S12): radosgw's CreateMultipartUpload is chosen the same way
    ([rgw_rest_s3.cc:4894-4900](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_rest_s3.cc#L4894-L4900),
    [rgw_rest_s3.cc:5421-5427](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_rest_s3.cc#L5421-L5427)) and checks s3:PutObject alone
    ([rgw_op.cc:6274-6289](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_op.cc#L6274-L6289), [rgw_op.cc:6941-6956](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_op.cc#L6941-L6956)).
- **Decision:** a check's keys are chosen by the op it is made for, which its caller knows, and
  never by a query key the dispatch of that method does not read. Reason: the query is the
  requester's to write, and the op is dispatch's to choose.
- **Behaviour:**
  1. A write's s3:PutObjectTagging check carries the `s3:RequestObjectTag/<key>` keys of the
     tags the write stores, whatever its query holds: PutObject, CreateMultipartUpload,
     CopyObject under its tagging directive, and the POST upload.
  2. The tagging op's own check is S24's.
  3. No other check changes.
- **Seams:** the caller of the s3:PutObjectTagging check says which check it is, a write's or
  the tagging op's, to the environment's builder; the names are the implementer's.
- **Specs:** per release:
  - under a bucket Deny of s3:PutObjectTagging with a positive operator on a request tag, and
    under an Allow so conditioned as the only grant, with `Null`, an `IfExists` operator and a
    `ForAllValues` one: a CreateMultipartUpload with a `tagging` key in its query and one
    without answer alike, and a refused one leaves no upload;
  - PutObject and CopyObject, unchanged;
  - a walk of every place the environment or the tag rule is chosen from the request's shape
    (`opKeys`, `writeKeys`, `tagRule`, `isCopyObject`, `isCreateMultipartUpload`) against the
    dispatch table: a query key the method's dispatch does not read changes no check's keys.
- **s3-tests (PP-19):** a CreateMultipartUpload whose query also holds `tagging`, under a bucket
  Deny of s3:PutObjectTagging on a request tag its header sets, is refused. radosgw makes no
  such check, so the test is `fails_on_rgw`. The task moves the pin with the known-differences
  lines.
- **Exclusions and registry:** `docs/differences.md`, "A write's ACL and tag headers need
  s3:PutObjectAcl and s3:PutObjectTagging", already promises the keys and needs no change beyond
  a sentence that the query plays no part. No registry entry: the check is not radosgw's.
- F45 uses this task's seam to judge the tags a copy keeps. **PR:** one. **Brief:** about 35 lines.

### Task S20: DeleteObjects judges each key with the key's tags

Found by the authorization sweep of 2026-11-21 (F-B and R-2), on main, and numbered here
(PP-12).

- **Layer:** authz. **Files:** the tag rule (`internal/authz/tagrule.go`) and its specs, the
  DeleteObjects specs; `docs/differences.md`; the rgw-go line of the registry entry the registry
  sweep adds. **Cluster:** no.
- **Security boundary:** request authorization; adversarial review applies (PP-14).
- **Why,** mechanism only:
  - A single DeleteObject adds the object's tags to the environment when a policy names
    `s3:ExistingObjectTag` or `s3:ResourceTag` (`internal/authz/tagrule.go:72-80`).
  - DeleteObjects' check of each key (`VerifyBucketPermissionIn`,
    `internal/op/deleteobjects.go:417-425`) is the explicit-bucket form, for which `tagRule`
    adds an object's tags only to a read's actions (`internal/authz/tagrule.go:45-54`).
  - So each key's s3:DeleteObject or s3:DeleteObjectVersion is judged with no existing-tag key.
    A Deny under a positive operator on such a key does not hold where DeleteObject's holds. A
    Deny under a negated operator holds for every key, by S9's absent-key rule, where
    DeleteObject's holds only for the keys whose tag fails it.
  - radosgw is the same on the positive side at both tags:
    `RGWDeleteMultiObj::verify_permission` adds the tags of the request's object, which a
    multi-object delete does not name ([rgw_op.cc:6774-6786](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_op.cc#L6774-L6786),
    [rgw_op.cc:7707-7719](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_op.cc#L7707-L7719)), and each key is evaluated on that environment
    ([rgw_op.cc:6837-6847](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_op.cc#L6837-L6847), [rgw_op.cc:7765-7775](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_op.cc#L7765-L7775)),
    where `RGWDeleteObj::verify_permission` adds the object's
    ([rgw_op.cc:5138-5156](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_op.cc#L5138-L5156), [rgw_op.cc:5528-5546](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_op.cc#L5528-L5546)).
- **Decision:** each key of a DeleteObjects is judged as a DeleteObject of that key is. Reason:
  one policy gives one answer whichever op deletes, and the tags are read only when a policy
  names one.
- **Behaviour:**
  1. For the explicit-bucket form, s3:DeleteObject and s3:DeleteObjectVersion take the key's
     tags as needed: the key's head is read only when the bucket's policy or one of the
     identity's names an existing-object or resource tag, as `tagAdder` decides for the single
     delete (`internal/authz/tagrule.go:215-260`).
  2. A key named with a version reads that version's tags, and one named without reads the
     current version's, as `objectFor` reads them (`internal/authz/tagrule.go:262-286`).
  3. A key whose tags a policy needs and that cannot be read is refused, never deleted, and its
     entry answers as a refused key does.
  4. A missing key adds no tag and is answered as today.
  5. A bucket whose policies name no tag reads nothing more than today.
- **Seams:** none new: `tagRule`'s explicit-bucket case.
- **Specs:** per release, through the handler and the evaluator:
  - under a bucket Deny of s3:DeleteObject with a positive operator on an existing tag: a key
    that carries the tag answers AccessDenied in the result and stays; a key that does not is
    deleted; DeleteObject of each answers the same;
  - under a Deny with a negated operator: a key whose tag satisfies the policy is deleted, and
    one that does not is refused;
  - under an Allow so conditioned as the only grant; with a version named;
  - a bucket with no tag-naming policy: no head read for the check, counted on the store;
  - tags that cannot be read: the key refused and kept.
- **s3-tests (PP-19):** a DeleteObjects under a bucket Deny of s3:DeleteObject on an existing
  tag answers AccessDenied for the tagged key and leaves it. radosgw deletes it, so the test is
  `fails_on_rgw`. The task moves the pin with the known-differences lines.
- **Exclusions and registry:** a `docs/differences.md` entry beside "DeleteObjects checks
  s3:BypassGovernanceRetention for each key, on the key's ARN"; the rgw-go line of the registry
  entry.
- **PR:** one. **Brief:** about 35 lines.

### Task S21: a request decodes its bucket's ACL and public-access block once

**Part of S28** (the owner, 2026-12-25), whose section binds the group.

What is left of this task is the bucket's ACL and its public-access block. Every check of a request still
decodes both, so a DeleteObjects decodes them once a key. It is worth doing because one small request chooses
how often the gateway does that work, up to 1000 times, and because the policies beside them are already read
once, which leaves two rules for one set of inputs. The part that cost most is done: 2ee6f7967d8 (S40) parses
the bucket's and the identity's policies once a request.

Found by the authorization sweep of 2026-11-21 (F-C), on main, and numbered here (PP-12).

- **Layer:** authz and op. **Files:** `requestBucket`, `explicitBucket` and `explicitPrelude`
  (`internal/authz/evaluator.go`), `publicAccess` (`internal/authz/load.go`), the parses a request holds
  (`internal/op/parsedpolicies.go`), their specs. **Cluster:** no.
- **Security boundary:** the request path, what an untrusted request can make the gateway compute, and an
  input of every authorization; adversarial review applies (PP-14).
- **Why,** mechanism only:
  - `requestBucket` and `explicitBucket` call `op.BucketACLFor` and `publicAccess` on the bucket's stored
    attrs at each check, and `explicitPrelude` decodes the request bucket's block once more.
  - DeleteObjects checks each key, up to `rgw_delete_multi_obj_max_num` of them, and the governance bypass
    adds an evaluation for each key that exists.
  - An ACL written through S3 holds at most `rgw_acl_grants_max_num` grants, 100 by default, and the block is
    four flags. So the cost is bounded and small beside a policy's, which is why the priority is low.
  - radosgw reads the ACL into `s->bucket_acl` once a request
    ([rgw_op.cc:494-623](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_op.cc#L494-L623),
    [rgw_op.cc:524-653](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_op.cc#L524-L653)).
- **Decision:** both are held as `Request.BucketPolicy` holds a policy: once for a request and a bucket
  record, for as long as those parses are held and no longer. Reason: the lifetime, the locking and the
  release while a client is read or written are settled there. Rejected: a cache across requests, which
  needs the metadata cache's invalidation.
- **Behaviour:**
  1. **First, a measurement:** the processor time of a DeleteObjects of 1000 keys on a bucket with an ACL of
     100 grants and a public-access block, before the change and again after it. The pull request gives both.
  2. Within a request the ACL and the block of a bucket record are decoded once, and every check on that
     record uses them: the request's own bucket check, each key's, and each bypass check.
  3. Every answer is unchanged, and so is which refusal wins and whether it is marked. An undecodable ACL is
     marked in `requestBucket` and unmarked in `explicitBucket`; an undecodable block is joined with the
     policy's error, and is none for an admin.
  4. A decode belongs to the record it was read from. A copy's source is judged by its own bucket's ACL and
     block, and a record read again, as a retried bucket write reads one, is decoded again.
  5. A decode that failed fails every later check of that record in the same way.
- **Seams:** two more kinds of parse beside the policies in `internal/op/parsedpolicies.go`. No check may
  change what it is given, since DeleteObjects' checks run side by side.
- **Specs,** without a store:
  - a DeleteObjects of 1, 10 and 100 keys decodes each of the two once, counted by a hook on the decode, with
    and without the bypass header;
  - a copy between two buckets with different ACLs and blocks, and a retried bucket write whose second record
    differs: each judged by its own;
  - an ACL and a block that do not decode, for an owner, another user and an admin, at the first check and at
    a later one: the answers of today;
  - the checks of many keys at once under the race detector.

  Deliberate breaks: a decode at each check; the source judged by the destination's ACL; a failure forgotten
  at the second check.
- **s3-tests (PP-19):** none: the cost is not something an S3 response shows.
- **Exclusions and registry:** none: radosgw reads them once, and so does rgw-go after this task.
- **PR:** one. **Brief:** about 20 lines.

### Task S22: a policy parse costs time linear in its document

Found by the authorization sweep of 2026-11-21 (F-E), on main, and numbered here (PP-12).

- **Layer:** policy. **Files:** `internal/policy/parse.go` (`addPrincipal`, `addResource`) and
  its specs. **Cluster:** no.
- **Security boundary:** the request path: a bucket's owner writes the document and every
  requester of the bucket makes the gateway parse it; adversarial review applies (PP-14).
- **Why,** mechanism only:
  - The parser adds each principal and each resource to its statement through a scan of what
    the statement already holds (`internal/policy/parse.go:547-571`), so a statement of n
    distinct principals or resources costs about n²/2 comparisons to parse.
  - A stored bucket policy is parsed for each request that reaches its bucket's check (S40),
    and PutBucketPolicy takes a document as large as `rgw_max_put_param_size`
    (`internal/s3/bucketsubres.go:50-66`). The sweep measured seconds for one parse at that
    size. The xml-policy fuzz run (its F2) timed one statement on Tentacle on 2026-11-21, with
    `GOMAXPROCS=4` beside a fuzz run:

    | entries | bytes | parse |
    |---|---|---|
    | 1,000 principals | 8,111 | 7.4 ms |
    | 4,000 principals | 32,111 | 116 ms |
    | 16,000 principals | 128,111 | 1.89 s |
    | 64,000 principals | 512,111 | 29.8 s |
    | 130,000 principals | 1,040,111 | 2 min 3 s |
    | 5,333 resources | 112,091 | 136 ms |
    | 21,333 resources | 448,091 | 1.85 s |
    | 43,333 resources | 910,091 | 7.39 s |
    | 130,000 actions, `s3:Ge*` | 1,170,100 | 1.09 s, linear |
  - radosgw holds a statement's principals and resources in sorted sets, as
    `internal/policy/parse.go:538-546` and `:562-565` say of it; its cost was not measured.
- **Decision:** membership is tested through a set beside each list. Reason: the lists keep
  their order and their contents, which evaluation and the dumps read, so no answer and no byte
  changes.
- **Behaviour:**
  1. A parse takes time linear in the document, up to a logarithmic factor.
  2. What a statement holds is unchanged: the first of the principals radosgw's set treats as
     equal is kept (`docs/ceph-upstream-bugs.md`, "radosgw drops all but the first OIDC
     provider or Service principal in a statement"), and a repeated ARN is held once.
- **Seams:** none: the two adders.
- **Specs:**
  - the parser's existing specs, unchanged;
  - generated statements with repeated and distinct principals and resources parse to what the
    scan gives, the old adders kept in the spec as the reference;
  - a bound on the comparisons a parse makes as its document doubles, counted, not timed.
- **s3-tests (PP-19):** none: a cost.
- **Exclusions and registry:** none.
- **PR:** one. **Brief:** about 20 lines.

### Task S23: a Deny reads aws:SourceIp as an address

**Part of S18** (the owner, 2026-12-25), whose section binds the group.

**Checked on 2026-12-25: the fault stands** (`sourceIP` and `cgiVar`, `internal/authz/env.go`). It takes a
client that connects from a link-local IPv6 address, or an `rgw_remote_addr_param` whose header holds more
than one address. Such a client passes a Deny written as an allow-list, on both gateways. The registry entry
is there: "radosgw takes a peer address as aws:SourceIp unparsed, and NotIpAddress is false for one that does
not parse". Line numbers below are those of the day the section was written; go by the function's name.

The specs need no store. **Deliberate breaks:** the zone cut in an Allow too; a value that is no address left
false under a negated operator; Behaviour 2 given to another key.

Found by the authorization sweep of 2026-11-21 (F-D), on main, and numbered here (PP-12).

- **Layer:** authz and policy. **Files:** S14's Deny-only context (`amazonKeys`,
  `internal/authz/env.go`), a Deny's evaluation of the IP operators
  (`internal/policy/condition.go`), their specs; `docs/differences.md`; the rgw-go line of the
  registry entry the registry sweep adds. **Cluster:** no.
- **Security boundary:** policy evaluation is authorization; adversarial review applies
  (PP-14).
- **Why,** mechanism only:
  - `aws:SourceIp` is the host part of the request's remote address (`sourceIP` and `cgiVar`,
    `internal/authz/env.go:506-539`). net/http writes a link-local IPv6 peer's address with its
    zone, so the key's value carries the zone.
  - `ParseMaskedIP` is glibc's `inet_pton`, which takes no zone
    (`internal/policy/convert.go:209-240`), so that value does not convert, and a typed
    operator is false for a key whose value does not convert, the negated ones too
    (`typedNone`, `internal/policy/condition.go:1307-1318`).
  - So a Deny written as an allow-list, `NotIpAddress` over the ranges that may connect, does
    not hold for such a peer, and neither does a Deny over a range with `IpAddress`.
  - The same holds for any value of the key that is no address, such as the proxy chain a
    header `rgw_remote_addr_param` names can hold (the registry's "radosgw cuts X-Forwarded-For
    only for an rgw_remote_addr_param written in capitals").
  - radosgw, by reading and not run: its REMOTE_ADDR is the endpoint's address as written
    ([rgw_asio_client.cc:92](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_asio_client.cc#L92), [rgw_asio_client.cc:92](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_asio_client.cc#L92)),
    `as_network` hands it to `inet_pton` ([rgw_iam_policy.cc:1008-1068](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_iam_policy.cc#L1008-L1068),
    [rgw_iam_policy.cc:1012-1072](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_iam_policy.cc#L1012-L1072)), and `NotIpAddress` is false for a value
    that does not convert ([rgw_iam_policy.cc:974-992](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_iam_policy.cc#L974-L992),
    [rgw_iam_policy.cc:994-996](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_iam_policy.cc#L994-L996)).
  - Amazon's key is "the requester's IP address"
    ([reference_policies_condition-keys.md:1058](https://github.com/awsdocs/iam-user-guide/blob/e2b8637a825b9f292bb04af61277d067dfcc5676/doc_source/reference_policies_condition-keys.md?plain=1#L1058)):
    an address, never an address and a zone.
- **Decision:** in a Deny, `aws:SourceIp` is an address, or the Deny fails closed. Both rules
  act on a Deny alone, and an Allow keeps radosgw's evaluation, as S9 and S14 keep it. Reason:
  an allow-list Deny must not be passed by a peer whose address the gateway cannot read.
- **Behaviour:**
  1. A Deny reads the peer's address without its zone, through S14's Deny-only context
     (`policy.Env.SetForDeny`, `internal/policy/env.go:197-210`; `amazonKeys`,
     `internal/authz/env.go:258-296`). Radosgw's environment keeps the value as written.
  2. In a Deny, a negated IP operator holds over a value of `aws:SourceIp` that names no
     address, as S9 holds a negated operator over an absent key: a source the gateway cannot
     read is no better than none. A positive IP operator stays false over such a value, since
     no address is in any range; `docs/differences.md` says so.
  3. An Allow is unchanged: an `IpAddress` Allow grants nothing to a peer whose address carries
     a zone, as radosgw's.
- **Seams:** S14's `SetForDeny`, and the Deny reading of `Condition.EvalFor`.
- **Specs:** per release, in a Deny and in an Allow statement, through the evaluator with
  net/http's forms of the remote address:
  - a `NotIpAddress` Deny over two ranges: an IPv4 and an IPv6 peer inside a range served, one
    outside refused, a link-local peer with a zone refused, and served once its range is
    listed;
  - an `IpAddress` Deny over the link-local range: a peer with a zone refused;
  - `rgw_remote_addr_param` naming a header that holds two addresses, written in capitals and
    not: the `NotIpAddress` Deny refuses where the value is no address;
  - every Allow answer unchanged.
- **s3-tests (PP-19):** none: the suite cannot connect from a link-local address with a zone,
  nor set the gateway's `rgw_remote_addr_param`. The report says so.
- **Exclusions and registry:** `docs/differences.md`, "A Deny reads the condition keys Amazon S3
  sets", takes `aws:SourceIp`'s value and Behaviour 2; the rgw-go line of the registry entry.
- **PR:** one. **Brief:** about 35 lines.

### Task S24: PutObjectTagging's check carries the tags its body sets

**Checked on 2026-12-25: the fault stands** (`PutObjectTagging`, `internal/op/objectattrs.go`): the check runs
before the body is read, so a Deny on a request tag does not hold for the op the key is documented for, and
Amazon's own Allow example grants nothing. radosgw is the same. `Execute` refuses a missing object before it reads
the body, and Behaviour 4 keeps that order. Line numbers below are those of the day the section was written; go by
the function's name.

**Deliberate breaks:** the body's tags left out of the check; a body that does not parse answered before the
permission; a repeated key let through.

Found by the authorization sweep of 2026-11-21 (R-1), on main, and numbered here (PP-12). It
overlaps public tracker [#82944](https://tracker.ceph.com/issues/82944), the same keys missing
from other checks.

- **Layer:** op, s3 and authz. **Files:** PutObjectTagging (`internal/op/objectattrs.go`,
  `internal/s3/objectattrs.go`), the environment (`opKeys`, `internal/authz/env.go`), their
  specs; `docs/differences.md`; the rgw-go line of the registry entry the registry sweep adds.
  **Cluster:** yes, both releases.
- **Security boundary:** request authorization, and a client's document parsed before the
  request is authorized; adversarial review applies (PP-14).
- **Why:**
  - PutObjectTagging authorizes before it reads its body: `VerifyPermission`
    (`internal/op/objectattrs.go:204-207`) runs ahead of the `Params` call in `Execute`
    (`:216-221`), and `opKeys` adds no key for the tagging op (`internal/authz/env.go:616-625`).
    So its s3:PutObjectTagging check carries no `s3:RequestObjectTag` key.
  - radosgw is the same at both tags: `RGWPutObjTags::verify_permission` evaluates before
    `execute` reads the body and adds no key ([rgw_op.cc:1076-1097](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_op.cc#L1076-L1097),
    [rgw_op.cc:1275-1296](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_op.cc#L1275-L1296)), and the one line that sets the key is
    `RGWPutObj`'s, for its header ([rgw_op.cc:3970-3972](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_op.cc#L3970-L3972),
    [rgw_op.cc:4179-4181](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_op.cc#L4179-L4181)).
  - Amazon documents the key for this op: it is for "adding tags to objects using the
    PutObjectTagging and PutObject" requests, and its example grants s3:PutObjectTagging under
    `StringEquals` on `s3:RequestObjectTag/Project`
    ([tagging-and-policies.md:12](https://github.com/awsdocs/amazon-s3-userguide/blob/1b918e0a0da664a139aad2ceb5d2ef10187c272f/doc_source/tagging-and-policies.md?plain=1#L12),
    [:72-89](https://github.com/awsdocs/amazon-s3-userguide/blob/1b918e0a0da664a139aad2ceb5d2ef10187c272f/doc_source/tagging-and-policies.md?plain=1#L72-L89)).
  - Since S12 a policy conditioned on a request tag binds rgw-go's writes and not the tagging
    op, the op the key is documented for.
- **Decision:** the tagging op reads and parses its body before it authorizes, and its check
  carries the keys of the tags the body sets, in an Allow as in a Deny, as S13 gave the keys to
  CopyObject and CreateMultipartUpload. Reason: Amazon's own example is an Allow on this key
  for this op. PutObjectRetention is the pattern (`internal/op/objectretention.go:101-158`), as
  it is S17's.
- **Behaviour:**
  1. The op's `Init` reads the body under the bounds `Params` reads it with today, and parses
     it. A body that does not read or parse sets no key, and its error is kept and answered
     where `Params` answers it today, once the request is authorized.
  2. The check carries `s3:RequestObjectTag/<key>` for each tag of the body, for
     s3:PutObjectTagging and s3:PutObjectVersionTagging.
  3. A body that names a key twice is refused before the check, as S16 refuses a header that
     does, so that no check reads one value of the key.
  4. A missing object answers as today, after the check.
  5. A refused requester's body is now read, bounded, before the refusal, as DeleteObjects
     reads its body (`internal/op/deleteobjects.go:116-123`). The differences entry records it.
- **Seams:** the op carries the parsed set, or its error, from `Init` to `Execute`; the request
  carries the set for the environment, as it carries `List` and `Lock`
  (`internal/op/request.go:123-129`), beside the seam S19 gives a write's tags.
- **Specs:** per release:
  - under a bucket Deny of s3:PutObjectTagging with `StringEquals` on a request tag: a body
    that sets it refused 403 with the object's tags unchanged, another value served;
  - under an Allow so conditioned as the only grant: served with the tag, refused without;
  - `Null` and a `ForAllValues` operator; a version named;
  - a malformed body: 403 for a refused requester, 400 MalformedXML for an allowed one; a body
    over the bound; a missing object; a body that repeats a key.
- **s3-tests (PP-19):** PutObjectTagging under a bucket Deny of s3:PutObjectTagging on a request
  tag is refused when its body sets the tag, and Amazon's Allow example grants it. radosgw
  answers both the other way, so the tests are `fails_on_rgw`. The task moves the pin with the
  known-differences lines.
- **Exclusions and registry:** a `docs/differences.md` entry; the rgw-go line of the registry
  entry.
- S16 decided the repeated key. **PR:** one. **Brief:** about 40 lines.

### Task S25: a statement matches an ARN's account by the comparison that grants less

Found by the authorization sweep of 2026-11-21 (R-3), on main, and numbered here (PP-12).

- **Layer:** policy. **Files:** `internal/policy/arn.go` (`ARN.Match`),
  `internal/policy/statement.go` (`Statement.Eval`), their specs; `docs/differences.md`; the
  rgw-go line of the registry entry the registry sweep adds. **Cluster:** no.
- **Security boundary:** policy evaluation is authorization; adversarial review applies
  (PP-14).
- **Why,** mechanism only:
  - `ARN.Match` compares a resource pattern's account with the candidate's without regard to
    ASCII case (`internal/policy/arn.go:336-348`), as radosgw's `ARN::match` does at both tags
    ([rgw_arn.cc:319-344](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_arn.cc#L319-L344), [rgw_arn.cc:319-344](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_arn.cc#L319-L344)).
  - An ARN's account is a tenant here, and a tenant's name is case-sensitive: letters, digits
    and underscores in either case (`validTenantName`, `internal/s3/request.go:420-428`).
  - A resource pattern with no account, or `*`, takes the tenant of the policy's owner at
    parse (`internal/policy/parse.go:410-417`), where the policy is parsed with a tenant. The
    policies of an account's user are parsed with none (`PolicyTenant`,
    `internal/authz/identity.go:168`): their patterns keep the account as written, and may name
    any, wildcards and classes included.
  - So a statement's resource pattern matches a resource whose account differs from the
    pattern's only in case.
- **Decision:** each statement takes, of the exact and the case-insensitive comparison of the
  account, the one that grants less, for each ARN by itself. Reason: tenant names are
  case-sensitive, so the exact comparison is the correct one, and where the wider match only
  refuses more it is kept, as S9 and S10 keep radosgw's reading in a Deny. Neither comparison
  is always the narrower: `[!a]cme` matches `Acme` exactly and not folded, so both are made.
- **Behaviour:**
  1. An Allow's `Resource` and a Deny's `NotResource` match an account where both comparisons
     match.
  2. A Deny's `Resource` and an Allow's `NotResource` match an account where either matches.
  3. The region, the resource and the wildcards compare as today.
  4. Accounts that are equal, or that differ in more than case, give today's answers.
- **Seams:** `ARN.Match` takes the comparison, and `Statement.Eval`
  (`internal/policy/statement.go:92-110`) chooses it by the statement's effect and by which of
  `Resource` and `NotResource` it is matching (`matchesAny`, `:245-247`).
- **Specs:** per release, at the policy and through the evaluator, for an identity policy and
  a bucket policy:
  - a table over the four positions, an Allow's and a Deny's `Resource` and `NotResource`, with
    accounts equal, differing only in case, and different, with and without wildcards: each
    position gives the answer that grants less;
  - every existing ARN spec, unchanged.
- **s3-tests (PP-19):** the case needs an identity policy, which s3-tests sets through IAM
  under the `user_policy` marker, out until phase 3 (`hack/s3tests/excluded-markers.txt:49-55`).
  Its test is written with that marker and `fails_on_rgw`, and runs once phase 3 lifts it, as
  S17's third test does.
- **Exclusions and registry:** a `docs/differences.md` entry, mechanism only; the rgw-go line of
  the registry entry.
- **PR:** one. **Brief:** about 25 lines.

### Task S26: a Deny reads s3:x-amz-copy-source in the form the copy reads its source by

**Checked on 2026-12-25: the fault stands** (`copyKeys`, `internal/authz/env.go`): the key is the header as
sent, so any requester passes a Deny on one source by spelling it another way, on both gateways. The source's
own permissions are still checked. Line numbers below are those of the day the section was written; go by the
function's name.

The policy specs need no store; the copies that are served run on a cluster of each release. **Deliberate
breaks:** each of the two added forms left out; the forms given to an Allow; a decode of the task's own in
place of the copy's.

Found by the authorization sweep of 2026-11-21 (O-1, an observation), on main, and numbered
here (PP-12). The brief asked whether it is a task or a note. It is a task: a Deny that another
spelling of one source escapes is the class S9 to S18 close, and this fix adds holds only, so
it does not wait on Amazon's exact form.

- **Layer:** authz. **Files:** the copy's keys and S14's Deny-only context
  (`internal/authz/env.go`), their specs; `docs/differences.md`; `docs/ceph-upstream-bugs.md`.
  **Cluster:** yes, both releases.
- **Security boundary:** policy evaluation is authorization; adversarial review applies
  (PP-14).
- **Why,** mechanism only:
  - `s3:x-amz-copy-source` is the `x-amz-copy-source` header as sent, in both gateways
    (`copyKeys`, `internal/authz/env.go:693-700`; [rgw_op.cc:5477-5485](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_op.cc#L5477-L5485),
    [rgw_op.cc:6043-6051](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_op.cc#L6043-L6051)).
  - The copy reads its source through a decode: one leading `/` dropped, the name
    percent-decoded, and everything from the first `?` taken as arguments (`parseCopySource`,
    `internal/s3/copyobject.go:194-215`). So one source has many spellings, and a condition
    written for one does not read the others.
  - A Deny under a positive operator on the key therefore does not hold for another spelling
    of the source it names. A Deny under a negated operator holds for every spelling but the
    policy's, and an Allow grants the policy's spelling alone.
  - No pinned Amazon text says which form Amazon S3 compares. Its own example describes the
    header's value with a leading slash and writes the policy's value without one
    ([amazon-s3-policy-keys.md:146](https://github.com/awsdocs/amazon-s3-userguide/blob/1b918e0a0da664a139aad2ceb5d2ef10187c272f/doc_source/amazon-s3-policy-keys.md?plain=1#L146),
    [:171](https://github.com/awsdocs/amazon-s3-userguide/blob/1b918e0a0da664a139aad2ceb5d2ef10187c272f/doc_source/amazon-s3-policy-keys.md?plain=1#L171)),
    which reads as a normal form and not the header as sent.
- **Decision:** in a Deny the key is read as sent and in the forms the copy itself reads, and
  the condition holds where it holds on any of them. An Allow keeps the header as sent, which
  already fails closed. Reason: the request must not choose which of its own spellings a Deny
  judges.
- **Behaviour:**
  1. A Deny's condition on the key holds where it holds on the header as sent, on the decoded
     `<bucket>/<key>` followed by the header's `?` and what follows it, or on the decoded
     `<bucket>/<key>` alone, through S14's second readings (`policy.Env.SetForDenyOr`,
     `internal/policy/env.go:224-230`). The decode is `parseCopySource`'s own, so the forms a
     Deny reads are the forms the copy acts on.
  2. A negated Deny, the form Amazon's example uses, still holds for a spelling other than the
     policy's, as today and as on radosgw: the reading as sent holds it. The differences entry
     records that a client must spell the source as the policy does to pass it.
  3. An Allow is unchanged.
  4. UploadPartCopy carries no such key on either gateway and is not changed here.
- **Seams:** S14's `SetForDenyOr`, set where `copyKeys` sets the key; the decode is shared with
  the handler, not copied.
- **Specs:** per release, in a Deny and in an Allow statement:
  - a Deny with `StringLike` and with `StringEquals` on the key: the source as the policy
    spells it, with a leading slash, percent-encoded in its name and in its separator, and with
    a `?` suffix that names a version and one that names nothing, each refused; another source
    served;
  - the negated Deny and the Allow as the only grant: today's answers for every spelling;
  - a tenant-qualified source.
- **s3-tests (PP-19):** under a bucket Deny of s3:PutObject with `StringLike` on the key, a copy
  whose header spells the denied source with a leading slash, and one that percent-encodes it,
  are refused. radosgw serves them, so the test is `fails_on_rgw`. The task moves the pin with
  the known-differences lines.
- **Exclusions and registry:** a `docs/differences.md` entry beside "A Deny reads the condition
  keys Amazon S3 sets"; a `docs/ceph-upstream-bugs.md` entry for radosgw's side, mechanism only,
  possibly security-relevant and sent to rgw-bug-reproduction (PP-4), unless the registry sweep
  has added it.
- **PR:** one. **Brief:** about 35 lines.

### Task S27: UploadPart and UploadPartCopy take no ACL header

Found by S15's work (its report's concern 2), and numbered here before S15 merged (PP-12).

- **Layer:** s3, op and authz. **Files:** the part's parameters and checks
  (`internal/s3/multipart.go`, `internal/op/uploadpart.go`), the part's keys
  (`putObjectKeys`, `internal/authz/env.go`), their specs; `docs/differences.md`;
  `docs/ceph-upstream-bugs.md`. **Cluster:** no.
- **Security boundary:** request authorization, since the keys a part's check carries change;
  adversarial review applies (PP-14).
- **Why:**
  - Amazon S3's UploadPart and UploadPartCopy have no ACL or grant parameter
    ([service-2.json:14198](https://github.com/boto/botocore/blob/4c688659d4a2ccc0edcdc3357107a534a52e478d/botocore/data/s3/2006-03-01/service-2.json#L14198),
    [:13960](https://github.com/boto/botocore/blob/4c688659d4a2ccc0edcdc3357107a534a52e478d/botocore/data/s3/2006-03-01/service-2.json#L13960)),
    and an AWS CLI maintainer's test of 2015-12-10 got 400 InvalidArgument, "The specified
    header is not valid in this context", for an UploadPart sent with `x-amz-acl`
    ([aws/aws-cli#1674](https://github.com/aws/aws-cli/issues/1674#issuecomment-163717329)).
    That report is first-hand and old; the same thread later says, unconfirmed, that Amazon
    changed something on its side in 2018.
  - Both gateways take the header. rgw-go builds an ACL from a part's headers and stores it on
    the part's head (`uploadPartChecks`, `internal/s3/multipart.go:299-304`;
    `internal/op/uploadpart.go:281-291`, `:308`), as radosgw's `RGWPutObj` does for a part, and
    the part's s3:PutObject check carries `s3:x-amz-acl` from the part's own header
    (`putObjectKeys`, `internal/authz/env.go:706-710`). The completed object takes the upload's
    ACL, not a part's.
  - S13 pins that a part must repeat the canned ACL to pass a Deny for its absence, and S15
    decides what a completion's check reads.
- **Behaviour:**
  1. **Establish Amazon's answer today first,** from the sources S15's step 1 names, for a part
     sent with `x-amz-acl`, for one sent with a grant header, and for one sent with neither
     under a Deny for the ACL's absence. The task records each source read. If one shows that
     Amazon takes the header today, the task stops for the owner's ruling.
  2. Otherwise UploadPart and UploadPartCopy answer 400 InvalidArgument to `x-amz-acl` and to
     each `x-amz-grant-*` header. The refusal reads the request's own headers alone, so it is
     made where the handler makes its other header refusals, before authorization (B16).
  3. A part's head takes the ACL a part sent without a header takes today, and the refusal of
     a public ACL under the bucket's block goes with the header.
  4. The part's s3:PutObject check carries no ACL key of the part's own. What it carries
     follows S15's ruling: under its outcome (a) none, so a Deny for the ACL's absence refuses
     every part as it refuses every completion; under (b) the upload's recorded keys, so the
     parts of an upload created with the ACL pass. S13's spec and its differences sentence
     change with it.
- **Seams:** under S15's outcome (b), the part's check reads the record S15 gives the upload;
  under (a), none.
- **Specs:** per release, for UploadPart and UploadPartCopy:
  - a part sent with `x-amz-acl` and with each grant header: 400 InvalidArgument and no part
    stored, for an allowed and for a refused requester;
  - a part sent with neither: stored, its head's ACL as today;
  - under the Deny for the ACL's absence and under the Allow form as the only grant: the
    answers S15's ruling gives;
  - CreateMultipartUpload's ACL and the completed object's, unchanged.
- **s3-tests (PP-19):** an UploadPart sent with `x-amz-acl` answers 400 InvalidArgument.
  radosgw serves it, so the test is `fails_on_rgw`, and step 1 decides whether it is also
  `fails_on_aws`. The task moves the pin with the known-differences lines.
- **Exclusions and registry:** a `docs/differences.md` entry; a `docs/ceph-upstream-bugs.md`
  entry for radosgw taking an ACL header on a part, S3-correctness.
- It uses S15's ruling, and S15's record of an upload's keys.
- **PRs:** two (PP-13). S27's review found that on Squid, whose `Null` ignores its value, an
  Allow on `"Null": {"s3:x-amz-acl": "false"}` holds on the absent key a part's check now
  has, and so grants a whole upload that names no ACL. The first PR, merged first, has an
  Allow's `Null` on Squid hold only where radosgw's reading and the value's own meaning both
  hold, for every key; the second is the task as above.
- **Brief:** about 40 lines.

### Task S28: an ACL's owner and grantees are parsed once, as radosgw parses them

**With S21** (the owner, 2026-12-25), in one pull request. Commits: S28, which ships alone if S21 is held up, then
S21. Each keeps its own specs and deliberate breaks. One that review stops leaves the branch and becomes a task of
its own before the merge. Joined, beyond the specs of each: S21's timing before the change is taken after S28's
commit.

**Checked on 2026-12-25: the fault stands** (`DecodeGrant` and `Owner`, `internal/acl`). It needs a stored id
that holds `$` where a tenant would, which no S3 request makes, so it is a matter of the bytes and of rare
users and not of what a client can do. The specs need no store: the goldens are recorded, and the owner check
is the evaluator's. Line numbers below are those of the day the section was written; go by the function's
name. **Deliberate breaks:** the id parsed again on encode, and in the owner check.

Found by the rados-formats fuzz run of 2026-11-21 to 2026-11-28 (its F2), on main, and numbered
here (PP-12). Mechanism only.

- **Layer:** acl and authz, and the ops that read an ACL's ids. **Files:** `acl.Grant` and
  `acl.Owner` (`internal/acl/grant.go`, `internal/acl/policy.go`) and every reader of their ids:
  `internal/acl/eval.go`, `internal/acl/s3xml.go`, `internal/authz/identity.go`,
  `internal/authz/write.go`, the ops that parse an ACL's owner id (`internal/op/bucketsubres.go`,
  `internal/op/ownership.go`, `internal/op/objectread.go`, `internal/op/bucketops.go`); their specs; `docs/ceph-upstream-bugs.md`.
  **Cluster:** no.
- **Security boundary:** authorization: which user an ACL's owner and grantees name; adversarial
  review applies (PP-14).
- **Why,** mechanism only:
  - A user's string form and its parse are not inverses. `to_str` leaves out an empty tenant and
    an empty namespace, and `from_str` splits at the first two `$`
    ([rgw_user_types.h:77-89](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_user_types.h#L77-L89) and
    [rgw_user_types.h:107-126](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_user_types.h#L107-L126),
    [rgw_user_types.h:77-89](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_user_types.h#L77-L89) and
    [rgw_user_types.h:107-126](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_user_types.h#L107-L126);
    rgw-go's `ParseUserID` and `UserID.String`, `internal/meta/user_id.go:19-44`). So the string
    form of a user with no tenant and no namespace whose id holds `$` parses as another user, and
    so does a stored id that begins with two `$`.
  - radosgw parses an ACL's stored owner id and each grantee id once, on decode, and writes the
    held owner's string form once, on encode
    ([rgw_acl.h:87-93](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_acl.h#L87-L93),
    [rgw_acl.h:128-136](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_acl.h#L128-L136) and
    [rgw_acl.h:360-374](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_acl.h#L360-L374),
    [rgw_acl.h:87-93](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_acl.h#L87-L93),
    [rgw_acl.h:128-136](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_acl.h#L128-L136) and
    [rgw_acl.h:360-374](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_acl.h#L360-L374)).
  - rgw-go holds the string form instead. `Grant.ID` and `Owner.ID` are the string form of the
    decode's parse (`internal/acl/grant.go:175`, `internal/acl/policy.go:197`), and both encoders
    parse that string again before they write it (`internal/acl/grant.go:127`,
    `internal/acl/policy.go:188`), as do the owner check (`internal/authz/identity.go:30`) and the
    other callers of `meta.ParseOwner` on an ACL's id. So for such an id rgw-go's decode names
    another user than radosgw's does, and its re-encoding of a grantee writes other bytes than
    radosgw's: the fuzz run's specs, and its ceph-dencoder pass at v19.2.7 over five inputs.
  - radosgw's own rewrite stores the string form, which its next read parses as the other user.
    That root is radosgw's, reproduced with ceph-dencoder alone.
- **Decision:** an ACL holds its owner and its grantees as the decode's parse gave them, and every
  reader uses that value; the encoders write its string form once. Reason: radosgw parses once and
  formats once, so rgw-go then names the user radosgw names and writes the bytes radosgw writes,
  before a rewrite and after one. Rejected: making the parse and the string form inverses, which
  would read every stored id differently from radosgw.
- **Behaviour:**
  1. A stored owner or grantee id is parsed once, on decode. The owner check, the grant maps the
     evaluation reads and every op that compares an ACL's owner use the parsed value.
  2. Encode writes the string form of the held value, so an ACL decoded and written back is,
     byte for byte, what radosgw writes back.
  3. An ACL built from a request, its XML, a canned ACL or the grant headers, parses each id the
     request names once, as today, and holds the result.
  4. The JSON dumps and the S3 XML write the string form, as today.
  5. Every id whose string form parses back to itself is read and written as today.
- **Seams:** the type of the two id fields, and each reader listed under Files.
- **Specs:** per release:
  - the fuzz run's ids, a grant to `$$t$$u` and an owner `$$a$b`, and the form `t$$$u` its
    differential pass met: decoded and re-encoded to the bytes ceph-dencoder writes at each
    floor, recorded as goldens;
  - for ACLs holding those ids, the owner check and the permission each requester gets: the
    requester the radosgw decode names is the owner or the grantee, and the user the string form
    parses as is not;
  - ACLs read from S3 XML and canned ACLs, and the existing ACL and authorization specs,
    unchanged.
- **s3-tests (PP-19):** none: the ids that part need a user with no tenant whose id holds `$`, or
  a stored id that begins with two `$`, and no S3 request makes either.
- **Exclusions and registry:** a `docs/ceph-upstream-bugs.md` entry for radosgw's ACL rewrite
  naming another user for an id whose string form does not parse back, mechanism only,
  reproduced with ceph-dencoder alone; its rgw-go line. It is possibly security-relevant, so it
  goes to the rgw-bug-reproduction session too.
- It changes two fields that every ACL reader touches. **PR:** one. **Brief:** about 40 lines.

### Task S29: a delete on a suspended bucket reads the tags of the null version it removes

Found by S20's review on 2026-12-22, on main, and numbered here (PP-12).

- **Layer:** op and authz. **Files:** the tag read of DeleteObject's and DeleteObjects' checks
  (`internal/op`, `internal/authz/evaluator.go`), beside `lockTarget`
  (`internal/op/objectlock.go`), which already names the version; their specs;
  `docs/differences.md`; `docs/ceph-upstream-bugs.md`. **Cluster:** for the s3-tests run.
- **Security boundary:** authorization; adversarial review applies (PP-14).
- **Why.** A delete that names no version, on a versioning-suspended bucket, removes the key's
  null version for good. Its permission check reads the tags of the current version, which may be
  another. So a Deny on `s3:ExistingObjectTag` that covers the null version does not stop the
  delete when a later version without the tag is current; the review ran it on the emulator, in
  the Tentacle format, for both ops. radosgw's check reads the current version too, and v20.2.6
  was seen on 2026-12-22 to refuse the delete of `null` and to serve the plain one
  ([rgw_op.cc:5138-5151](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_op.cc#L5138-L5151) and
  [rgw_op.cc:727-738](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_op.cc#L727-L738),
  [rgw_op.cc:5528-5541](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_op.cc#L5528-L5541) and
  [rgw_op.cc:757-768](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_op.cc#L757-L768)).
- **Decision:** such a delete does two things, removes the null version and hides the current one,
  so a policy that reads a tag must allow it with the tags of each. Reading the null version's
  alone would let a delete past a Deny that covers the current one, which refuses it today.
- **Behaviour:**
  1. On a suspended bucket, a delete naming no version is refused when the policies refuse it with
     the current version's tags or with the null version's. DeleteObjects decides so per key.
  2. A key with no null version, or whose null version is current, is checked as today. A null
     version whose tags cannot be read refuses, as S20 has it for the current one.
  3. The second read happens only on a suspended bucket whose policies name an object tag.
  4. The version removed is the one whose tags were checked, or the check runs again, as
     `deleteUnderLock` does for the lock. This holds for every DeleteObject and DeleteObjects key
     whose policies name an object tag, on any bucket: S20's second review replaced an object, or
     a version under its own id, by a tagged one between the check and the delete, on the
     emulator, and both ops removed it. A change of the tags alone in that window counts too.
     Severity low: who may replace a plain object can already destroy it.
     One exception, ruled on 2026-12-23 after the task's review: on a versioned bucket, tags set
     once the delete has unlinked the version in the index are not seen when another request, a GET
     among them, replays the key's OLH log before the delete does. The tagging answers 200, the
     delete 204, and the version is gone. The delete was allowed when it was judged, and the
     replaying request cannot judge its policies.
  5. Every other delete is unchanged, one naming `null` included, and one whose policies name no
     tag sends the ops it sends today.
- **Specs:** each op, on both releases: tags on the null version alone, on the current one alone,
  on both and on neither, under a Deny, an Allow and a negated operator; the null version
  replaced between check and removal; a plain object and a version replaced, or tagged, between
  them; the count of reads for each bucket state. On an enabled bucket, a plain delete under a
  policy that names a tag writes a delete marker and keeps the version, which later radosgw
  releases get wrong ([#83175](https://tracker.ceph.com/issues/83175)). Deliberate breaks: either
  of the two checks skipped, and the compare of Behaviour 4.
- **s3-tests (PP-19):** a tagged null version under an untagged current one, on a suspended bucket
  with the Deny: DeleteObject and DeleteObjects are refused and `null` still reads. radosgw's
  answer, from the run, decides its known-differences line.
- **Exclusions and registry:** a `docs/differences.md` entry, and a `docs/ceph-upstream-bugs.md`
  entry, its evidence what the radosgw run shows.
- **PR:** one. **Brief:** about 25 lines.

### Task S30: a policy parse costs little for each byte of its document

Found by S22's measurements on 2026-12-22, on main, and numbered here (PP-12).

- **Layer:** policy. **Files:** `MatchAction` (`internal/policy/match.go`), the statement stack
  and the dropped principal's log line (`internal/policy/parse.go`), and their specs.
  **Cluster:** no.
- **Security boundary:** the request path, as S22; adversarial review applies (PP-14).
- **Why:** S22 makes a parse linear in its document. Three costs stay linear and are large for
  each byte of the document:
  - each action pattern is matched against the name of every action the release knows. One
    1 MiB Action, `s3:*[xxx...t]*`, takes 0.9 s to parse, and 1 MiB of `"s3:Ge*"` entries
    0.7 s; PutBucketPolicy takes both, and later requests parse them again. The worst
    measured, `s3:*[` and then `[.` repeated to 1 MiB, takes 1.7 s; it is refused, so only
    the PUT pays;
  - 1 MiB of `{},` statements allocates 374 MB and takes 0.15 s;
  - each principal that is dropped logs a warning on each parse, and an entry can be 3 bytes
    of the document, so one request can write many times its document's size to the log. PutBucketPolicy
    refuses such a document unless `rgw_policy_reject_invalid_principals` is false, and its
    default is true; a stored policy is parsed with such principals dropped whatever the
    option says.
- **Behaviour:**
  1. What a document parses to, and which documents are refused with which text, is unchanged.
  2. A pattern a statement repeats is matched once. A pattern longer than any action name is
     decided without a walk of the pattern for each name, where the matcher's rules allow it;
     the task says which patterns that leaves.
  3. An empty statement holds no more than the parsed policy needs of it.
  4. A parse logs a bounded number of dropped principals and then how many more there were.
- **Seams:** none.
- **Specs:**
  - S22's comparison of generated documents, extended to actions: the parsed policy, the error
    text and its offset are the ones main gives, on both releases;
  - counted, not timed: the matches a repeated pattern makes, and the log lines of a document
    of dropped principals;
  - the task measures each of the three before and after, and records it.
- **s3-tests (PP-19):** none: a cost.
- **Exclusions and registry:** a `docs/differences.md` line if the bounded log differs from what
  radosgw logs.
- **PR:** one. **Brief:** about 25 lines.

### Task S31: an Allow reads a key's presence and its spelling as Amazon S3 does too

Found by S27's review on 2026-12-22, on main, and numbered here (PP-12). Mechanism only.

- **Layer:** policy and authz. **Files:** an Allow's evaluation (`internal/policy/condition.go`,
  `internal/policy/statement.go`), the mark of a key radosgw adds empty (`internal/policy/env.go`,
  `internal/authz/env.go`); their specs; `docs/differences.md`; `docs/ceph-upstream-bugs.md`.
  **Cluster:** for the s3-tests run.
- **Security boundary:** authorization; adversarial review applies (PP-14).
- **Why.** An Allow keeps radosgw's evaluation, which grants two kinds of request its condition
  leaves out. A Deny already reads both kinds as Amazon S3 does; S27 did so for an Allow's `Null`
  value on Squid alone.
  - The empty key. radosgw adds `s3:x-amz-acl` empty to the check of a PutObject that sends no ACL.
    An Allow on the key's presence then holds: `Null` `false` on Tentacle, run on memstore, and by
    the same reading `StringLike` `*` on both releases. The object gets the private ACL.
  - The key's case. An Allow finds a key only as the policy spells it, so on both releases one on
    `S3:X-Amz-Acl` under `Null` `true`, `StringEqualsIfExists` or `ForAllValues:StringEquals`
    `private` holds for a PutObject and a CreateMultipartUpload that send `x-amz-acl: public-read`.
    On memstore, with that Allow as the only grant, the object is stored public. The same holds for
    any key a request carries.
- **Decision:** both are refused, though a radosgw in the same zone serves them. Reason: where the two
  readings of a policy differ, rgw-go takes the one that grants less, as in S25 and S27. The two parts
  are separate PRs (PP-13).
- **Behaviour:**
  1. An Allow's conditions hold only where they hold on radosgw's environment and also with each
     key `MarkUnsent` names absent, read as Amazon S3 reads an absent key: a negated operator holds
     there. Reading it as radosgw does would refuse the plain PutObject under `StringNotEquals`
     `public-read`, which both serve.
  2. An Allow's condition on a key the request holds only in another case holds only where Amazon
     S3's answer over that key's values holds too; where the IAM User Guide gives none, it does not.
     Several spellings must each hold.
  3. No request radosgw refuses is granted, and a Deny, `Pass` and `IsPublic` do not change.
- **Specs:** per release, through the handler: each operator family on the empty key and on the key in
  another case, for PutObject, CopyObject, CreateMultipartUpload, UploadPart, CompleteMultipartUpload
  and the ACL operations; bucket and identity policies; a PutObject with no ACL under `StringNotEquals`
  `public-read`, still served; a comparison of generated policies with main in which no answer grants
  more. Deliberate breaks: either reading skipped, and radosgw's absent-key rule used in Behaviour 1.
- **s3-tests (PP-19):** an Allow under `Null` `s3:x-amz-acl` `false` refuses a PutObject that sends no
  ACL (Tentacle's radosgw serves it), and one under `S3:X-Amz-Acl` `Null` `true` refuses one that sends
  `public-read` (both serve it). The runs decide the known-differences lines.
- **Exclusions and registry:** `docs/differences.md`, the entries on a Deny's condition and on key
  case; `docs/ceph-upstream-bugs.md`, the Allow's side of the empty-key and case entries.
- **PRs:** two. **Brief:** about 45 lines.

### Task S32: evaluating a policy costs little for each byte of it and of the request

Found by the reviews of S30 and S31 on 2026-12-22, on main, and numbered here (PP-12). Mechanism only.

- **Layer:** policy. **Files:** `MatchWildcards` and the matcher behind it (`internal/policy/match.go`),
  its callers (`ARN.Match`, `internal/policy/arn.go`; `stringLike`, `internal/policy/condition.go`); the
  second matcher, `amazonLike`, `amazonLikeUnits` and `amazonARNLike`, with `substituteVariables` and
  its two callers and `valuesByFoldedKey` (all `internal/policy/condition.go`); and what S30 left
  (`internal/policy/actionmatch.go`); their specs. **Cluster:** no.
- **Security boundary:** the request path; adversarial review applies (PP-14).
- **Why: memory, the most urgent.** `substituteVariables` builds each condition value whole, so a value
  that names a variable many times is as long as the policy's text times the request's value, and all
  the values of a condition are held at once. One `Policy.Eval` of a Deny whose `StringEquals` on
  `aws:UserAgent` is `${aws:Referer}` over and over, measured on 2026-12-23 on both releases, which
  allocate the same:

  | Policy | Referer | Allocated | Peak resident | Processor time |
  |---|---|---|---|---|
  | 128 KiB | 8000 bytes | 423 MB | 0.3 GB | 0.1 to 0.4 s |
  | 1 MiB | 800 bytes | 315 MB | 0.3 GB or less | 0.1 to 0.2 s |
  | 1 MiB | 8000 bytes | 3158 MB | 1.5 GB | 0.8 to 1.7 s |
  | 1 MiB | 15,000 bytes | 5736 MB | 4.2 GB | 1.5 to 2.8 s |

  The frontend takes 16 KiB of headers by default and 64 KiB at most. A few such requests at once,
  without credentials, can take the gateway's memory. On main only a Deny reaches it, and the same
  condition in an Allow allocates nothing; by S31's behaviour an Allow whose key the request holds in
  another case reaches it too (not run). It is rgw-go's own: radosgw reads a variable only where it is
  the whole value, and copies the request's values for its key, once for each condition
  ([rgw_iam_policy.cc:871-879](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_iam_policy.cc#L871-L879),
  [rgw_iam_policy.cc:891-899](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_iam_policy.cc#L891-L899)).
- **Why: matching.** After a `*`, each matcher tries each place in the request's value, and walks what
  follows, up to the next `*`, again at each. So one evaluation costs the length of the pattern times
  the length of the value, on every request, and again for each key of a DeleteObjects. A public
  bucket's owner, or anybody they let set a policy, can so make a cheap request without credentials
  load the gateway. S30's reviews measured one `Policy.Eval`, in processor time, of a 1 MiB policy:
  - 3.5 s for a GET of a 1024-byte key under the resource `*[xxx...]`;
  - 33 s for `StringLike` with that pattern on a header of 8000 bytes;
  - 2.2 s for many resources `*aaa...N`, a hundred `a` each, which hold no bracket, on a key of `a`.

  And of 128 KiB of patterns that hold no long bracket; 1 MiB of them costs about eight times more:
  - 4.4 s for `StringLike` with many `*aaa...N`, 4000 `a` each, on a Referer of 8000 bytes of `a`;
  - 3.2 s for the same with 4000 `?` after the first `a`;
  - 416 ms for many resources `*[a][a]...N`, 300 `[a]` each, on a key of 1024 bytes of `a`.

  The worst is a bracket expression that repeats a variable, found by the memory commit's review: its
  length is the policy's times the request's, and it was walked at each place of another header.
  `StringLike` on `aws:UserAgent` with one value, `*[${aws:Referer}${aws:Referer}...]`, one evaluation
  of a Deny:

  | Policy value | Referer | User-Agent | Processor time |
  |---|---|---|---|
  | 1 KiB | 4000 bytes | 500 bytes | 0.45 s |
  | 4 KiB | 8000 bytes | 1000 bytes | 7.0 s |

  The time grows with the product of the three lengths, which gives about four hours for 1 MiB with two
  headers of 8000 bytes (extrapolated).

  S31's review measured a 1 MiB policy of one condition, 45,000 `StringNotLikeIfExists` values
  `*aaa...b`, on a request that holds the key in ten spellings of 250 `a` each: 4.3 s for a Deny on
  main, and with S31 1.9 s for an Allow, 110 ns on main. That is `amazonLike` and `stringLike`, for
  each value and each spelling, and not the folded values, which are built about once a spelling there.
- **Left by the matching's first PR**, measured on 2026-12-23. That PR bounds one long pattern against a
  value the headers or the URL hold, with repeated variables in one bracket expression or in many: such a
  document of 1 MiB takes 0.1 to 0.4 s against one value of the key, and an evaluation holds about 10 MB at
  once. It does not bound one against a key of a DeleteObjects, which the request's body holds and nothing
  limits to 1024 bytes. One check of one `Resource` pattern, `*`, then `a?` or `[a]` repeated, then `N*`, on
  a key of `a`, in processor time:

  | Pattern | Key | `a?` | `[a]` |
  |---|---|---|---|
  | 128 KiB | 250 KB | 1.7 s | 1.0 s |
  | 500 KB | 1 MB | 26 s | 17 s |
  | 1 MB | 1.04 MB | 57 s | 31 s |

  The limit below bounds it. A list of many short patterns that hold a `?` or a bracket expression between two
  stars still costs each pattern a pass over the request's value. One condition of a Deny of 1 MiB,
  evaluated once for a request without credentials and with 16,000 bytes of headers, about the frontend's
  default limit, in processor time on a busy host:

  | Each value of the list | Headers | Time |
  |---|---|---|
  | `*${aws:Referer}?N*`, the key as the policy spells it or in another case | Referer 5333, key 10,667 bytes | about 370 s (23 s at 64 KiB, extrapolated) |
  | `*a?N*`, the key in another case, with an emoji in the value | key 16,000 bytes | about 105 s (6.6 s at 64 KiB, extrapolated) |
  | `*[a]N*` | key 16,000 bytes | 46 s |
  | `*a?N*`, the key in another case | key 16,000 bytes | 25 s |
  | `*a?N*` | key 16,000 bytes | 44 s |
  | `*[${aws:Referer}` | 8000 bytes each | 11 s |
  | `*[${aws:Referer}]N*` | 8000 bytes each | 19 s |
  | seven `*[${aws:Referer}]`, then `N*` | 8000 bytes each | 5.6 s |

  One long bracket expression that repeats a variable takes 16.6 s and allocates 400 MB in all against
  100 values of the key, since each value reads the expression again. One request can cost several times
  these figures. A Deny can be judged twice because a header radosgw adds was not sent, and once more
  for each other spelling of the key. With S34 an anonymous request has a second reading, on which a
  condition is judged where one of its values names `aws:username`: that took the first list, at 16 KiB,
  from 8.0 s for the whole request to 15.0 s. The long documents stay under 0.4 s with it.

  At 64 KiB each of these lists costs about what it did before that PR, or less. The PR tries a pattern
  at each place for longer than it needs to, so that no document costs much more than before.
- **The limit**, which bounds both. The matching for one request may take 2^27 steps of about one byte
  compared, 1 to 9 ns each, and each evaluation 16 steps for each byte of its policy before it draws on
  those, of which the evaluations have 3 × 2^30 between them. Every evaluation for the request shares both:
  the identity policies', and those of a DeleteObjects's keys and of its governance bypass. An evaluation
  that needs more is a Deny. Whatever reads bytes of the policy or of the request takes steps for them,
  whether it matches, converts or only looks. What nothing stops once it runs, a pass that matches a
  segment at every place of a value at once, is priced first and not made where it costs more than is left.
  Measured on 2026-12-23, one evaluation, processor time:
  - 1 MiB of each list above, with 16,000 bytes of headers: 0.4 to 1.0 s, refused, at most 9 MB
    allocated. That is 0.6 s for the list that took about 370 s. Lists of `*aN*` take 0.7 s, refused,
    and of `*`, a hundred `a` and `N*` 0.5 s, answered.
  - One pattern of 1 MB against a DeleteObjects key of 1.04 MB: 0.5 s for `a?` and 0.9 s for `[a]`,
    refused.
  - Equality without regard to case that repeats a variable outside ASCII, 1 MiB: 0.7 s, refused; it took
    8.5 s.

  An ordinary policy is answered as before, but for 1 MiB of patterns that begin with a wildcard, on a
  header of 16,000 bytes that holds many starts of what follows it. These are the least and the most that
  eight ordinary lists take, such as `https://www.example.com/some/path/*`, `*.example.com/*`,
  `home/${aws:username}/x` and resources `*/logs/00001/*.gz`, on values that repeat one URL and on one URL
  with a long query. Most lists cost within a fifth of what they did, in either direction:

  | Policy | Value | Before | With the limit |
  |---|---|---|---|
  | 20 KB | 1000 bytes | 0.04 to 0.99 ms | 0.04 to 0.97 ms |
  | 20 KB | 16,000 bytes | 0.14 to 10 ms | 0.12 to 8.7 ms |
  | 1 MiB | 1000 bytes | 2.1 to 52 ms | 2.2 to 53 ms |
  | 1 MiB | 16,000 bytes | 6.2 to 440 ms | 6.5 to 410 ms |
  | 1 MiB of `*.example.com/*` | 16,000 bytes, many dots | 510 ms | refused |

  A DeleteObjects judges the policy again for each key. Its 1000 keys are all answered under 20 KB of any of
  these lists with headers of 1000 bytes, and under 500 KB with headers of 200 bytes. Under 1 MiB its later
  keys are refused: from about the 500th on with headers of 200 bytes, and from the 40th to the 800th on
  with 1000 bytes, by the list. A request takes at most 2^27 + 3 × 2^30 steps in all, whatever its policies
  and keys: 3 to 28 s of processor time for the slowest policies known at 1 MiB, on 1000 keys and 16,000
  bytes of headers, on either release. Without a bound on the evaluations' own steps together it would be
  five times that. Each key's check also parses the bucket's policy again, which the limit does not count.
- **Why: the folded values.** `valuesByFoldedKey` is built again for each condition, and for each
  spelling of its key. S31's review measured a 1 MiB policy of 5500 statements on another spelling of a
  key, with a policy variable, and a request with ten tags: 205 ms for a Deny on main; with S31 an
  Allow, 1 ms on main, takes 117 ms and allocates 131 MB.
- **Why: what S30 left.** S30 bounded the matching of a policy's actions alone, which are matched as the
  policy is parsed. It leaves 1 MiB of short action patterns that all differ at up to 1.5 s for each
  parse, since each is matched against each name by itself.
- **Decision** (owner, 2026-12-23): a stored policy that radosgw accepts is evaluated whole, up to the
  limit above on what the matching for one request may cost. A request that passes it is refused, never
  allowed. A limit on the document, or on a pattern, is not an answer.
- **PRs:** five, in this order.
  1. The memory of a variable's replacement: behaviour 1.
  2. The matching of one long pattern: behaviours 2, 3 and 8, and 4 but for the lists above.
  3. The limit: behaviours 4, 5 and 8.
  4. The parse of action patterns: behaviours 6 and 8.
  5. The folded values: behaviours 7 and 8. It needs S31, which changes the same conditions.
- **Behaviour:**
  1. A condition value that names variables is compared without being built whole, or its memory is
     bounded some other way, with the answers main gives: for equality, for equality without regard to
     case in every reading `amazonAnswer` takes of it, for both Like matchers and for the ARN
     operators; and with a default, a variable of no value or of several, and a `${` that nothing
     closes. A wildcard, a bracket or a colon in the request's value counts as it does on main, where
     the value is part of the pattern.
  2. Every answer of `MatchWildcards` is the one main's gives, which is fnmatch(3)'s, with and without
     regard to case, for every byte: a bracket expression that never closes, one that goes on at a
     place that depends on the byte that matched, and glibc's choice of the first start that reaches
     the next star included. Every answer of `amazonLike`, `amazonLikeUnits` and `amazonARNLike` is the
     one main's give, which is not fnmatch's: they take no bracket and no escape, and read a `?` as one
     character or as one UTF-16 unit.
  3. A bracket expression is decided once for each byte value, however long the value it is tested on.
  4. What stands between two stars, literals, `?` and brackets alike, does not cost its length at each
     place of the value, in either matcher. What many such patterns in one policy cost, the limit
     bounds.
  5. The time and the memory of evaluating the largest policy PutBucketPolicy accepts, on the longest
     key and headers the frontend takes, are bounded for a request made without credentials, and for
     each key of a DeleteObjects. The task states both bounds and measures them. The limit is one for
     all that is evaluated for a request, never lets one through, and leaves every ordinary policy its
     answer. The log says once for a request that it was refused for this.
  6. A parse of short action patterns that all differ costs less, or the task shows what stands in the
     way. Matching all the names at once is wrong where an expression goes on at a place that depends
     on the byte, and leaving those to a match of each name leaves their cost.
  7. The request's values by folded key are built once for an evaluation, at the first condition that
     needs them, and every statement, condition and spelling reads the same ones.
  8. An ordinary policy costs no more to evaluate, and allocates nothing more.
- **Specs:** a comparison with main's two matchers and with main's replaced values, kept in a test, on
  generated and fuzzed patterns and values over all bytes, both cases; whole policies compared through
  `Policy.Eval` on both releases; the bytes walked, the bytes allocated, and the times the folded
  values are built, counted, not timed, for each document above. The task measures each before and
  after. Deliberate breaks: a class remembered for another place, or for the folded byte, the start
  after the first one chosen, a match that spans the end of a variable's value lost, the value of one
  variable read for another, and the folded values built for each condition.
- **s3-tests (PP-19):** none: a cost.
- **Exclusions and registry:** the `docs/differences.md` entries on the cost of a parse and on the limit;
  `docs/ceph-upstream-bugs.md`, "radosgw matches a bucket policy's patterns however long that takes". The
  registry already says that radosgw does not replace a variable inside a value.
- **Brief:** about 75 lines.

### Task S33: a Deny reads the object tags its policy variables name

Found by S31's review on 2026-12-23, on main, and numbered here (PP-12). Mechanism only.

- **Layer:** authz. **Files:** the test for tags (`needsTags`, `internal/authz/load.go`), the tags'
  way into the environment (`internal/authz/tagrule.go`, `internal/authz/env.go`), the environment a
  Deny reads (`internal/policy/env.go`); their specs. **Cluster:** yes, for the specs on both
  releases and the s3-tests run.
- **Security boundary:** authorization; adversarial review applies (PP-14).
- **Why.** An object's tags are read only when a condition's key starts with `s3:ExistingObjectTag`.
  A condition's value is searched for `${s3:ResourceTag` alone. So under a Deny of s3:GetObject on
  `StringEquals` `aws:username` `${s3:ExistingObjectTag/owner}`, bob's GET of an object tagged
  `owner=bob` answers 200 on both releases, on the emulator. With a condition on any
  `s3:ExistingObjectTag/` key beside it, it answers 403. radosgw does the same by its source
  (`docs/ceph-upstream-bugs.md`, "radosgw does not load an object's tags for a policy variable that
  names one").
- **Decision:** the tags are loaded, for a Deny alone. In an Allow they would let `StringEquals` grant
  what a radosgw in the same zone refuses. Ceph has merged no fix: main at 95c0b26c378 (2026-12-24)
  still looks for `s3:ResourceTag` alone in a value (`rgw_check_policy_condition`).
- **Behaviour:**
  1. Where a Deny of the bucket policy or of an identity policy names a variable
     `${s3:ExistingObjectTag/<key>}` in a condition's value, its name in any case and at any place of
     the value a Deny reads variables at, that Deny is judged with the object's tags.
  2. An Allow's environment does not change: the tags reach it only where radosgw loads them.
  3. Every operation whose Deny reads `s3:ExistingObjectTag` as a condition's key today reads it as a
     variable too, each key of a DeleteObjects by its own tags, and the version the request reaches.
     An operation that does not check existing tags still does not.
  4. Tags that cannot be read or decoded refuse the request, as they do for a condition's key.
  5. A Deny that holds for an absent variable today, a negated operator, is judged by the tag's value
     where the object has one. It still refuses where radosgw's own evaluation holds.
  6. A policy that names no such variable costs no read more.
  7. The same holds of a variable `${s3:ResourceTag/<key>}` that a Deny's value names after other text,
     such as `al${s3:ResourceTag/k}`. `needsTags` finds that variable only where the value starts with
     it, as radosgw does, so where no other condition names the key no tags are loaded, and a Deny on
     `StringEquals` `aws:username` `al${s3:ResourceTag/k}` refuses alice nothing in a bucket tagged
     `k=ice`, a PutObject included (S39's review, 2026-12-25). Each operation loads for it the tags its
     rule gives `s3:ResourceTag`: the bucket's for a PutObject, both for an upload's creation and
     completion. An Allow's environment does not change here either.
- **Specs:** per release, through the handler: the Deny above with bob and with alice; behaviour 7's
  Deny with alice and with bob, for a PutObject, an upload's creation and completion, and a GetObject;
  the variable in
  another case and in the middle of a value; a negated operator; bucket and identity policies; each
  operation's row of the tag rules; a DeleteObjects of keys tagged differently; an undecodable tag set;
  an Allow on the same variable, answered as on main; a comparison of generated policies with main in
  which no answer grants more. Deliberate breaks: the tags given to an Allow, and the search made with
  regard to case.
- **s3-tests (PP-19):** the Deny above refuses the tagged object to the user its tag names and serves
  it to another. The runs decide the known-differences lines.
- **Exclusions and registry:** `docs/differences.md`, the entry on an Allow's key in another case,
  whose exception for this variable stays, and a new entry for the Deny; `docs/ceph-upstream-bugs.md`,
  the entry named above.
- **PR:** one. **Brief:** about 40 lines.

### Task S34: an anonymous request holds no aws:username

Found by S31's review on 2026-12-23, on main, and numbered here (PP-12). Mechanism only.

- **Layer:** authz. **Files:** `baseKeys` and `amazonKeys` (`internal/authz/env.go`); their specs.
  **Cluster:** for the s3-tests run.
- **Security boundary:** authorization; adversarial review applies (PP-14).
- **Why.** An anonymous request's environment holds `aws:username` `anonymous` and `aws:PrincipalType`
  `User`, as radosgw's does by its source. Amazon's
  [principal key values](https://docs.aws.amazon.com/IAM/latest/UserGuide/reference_policies_variables.html#principaltable),
  read on 2026-12-23, give an anonymous caller of Amazon S3 no `aws:username`, and the
  `aws:PrincipalType` `Anonymous`. On the emulator, on both releases:
  - a Deny on `Null` `aws:username` `true`, or on `StringNotLike` `aws:username` `*`, does not refuse
    an anonymous GET; one on `Null` `aws:PrincipalArn` `true` does;
  - a Deny on `StringEquals` `aws:PrincipalType` `Anonymous` does not refuse one either;
  - an Allow on `StringLike` `aws:username` `*`, written for signed requests, grants an anonymous
    PutObject.
- **Decision:** an anonymous request does not send the key, and each effect takes the reading that
  grants less, as in S25, S27 and S31.
  - A Deny refuses where it holds with the key absent or with radosgw's `anonymous`.
  - An Allow grants only where it holds both ways. That is never more than radosgw grants.
  - So a policy that names `anonymous` on purpose keeps its Deny: `StringEquals` `aws:username`
    `anonymous` still refuses the anonymous requests. Its Allow on the same condition no longer
    grants. Amazon S3 grants nobody but an IAM user of that name by it, and a policy that means
    everyone says so with `"Principal": "*"` and without the condition.
- **Behaviour:**
  1. On an anonymous request, `aws:username` is read as the decision says, as a condition's key and as
     the variable `${aws:username}`, in bucket policies. An Allow under a negated operator, such as
     `StringNotEquals` `aws:username` `bob`, still grants it, since that holds both ways.
  2. A Deny also reads the `aws:PrincipalType` of an anonymous request as `Anonymous`, and still
     refuses where it holds on radosgw's `User`. An Allow grants only where it holds on both.
  3. No request radosgw refuses is granted. A signed request's answers, `Pass` and `IsPublic` do not
     change. The task states what an account's root user keeps, for which Amazon's table gives no
     `aws:username` either.
- **Specs:** per release, through the handler, anonymous and signed: `Null` with each value, each
  string operator family with its `IfExists` form, and the variable, under a Deny and under an Allow;
  `anonymous` named on purpose under each effect; both keys in another case; a comparison of generated
  policies with main in which no answer grants more. Deliberate breaks: radosgw's value dropped from a
  Deny, the absent key dropped from an Allow, and the rule applied to a signed request.
- **s3-tests (PP-19):** an anonymous GetObject is refused under a Deny on `Null` `aws:username` `true`
  that serves a signed one, and an Allow on `StringLike` `aws:username` `*` grants a signed GetObject
  and not an anonymous one. The runs decide the known-differences lines.
- **Exclusions and registry:** `docs/differences.md`, a new entry, and the one on the condition keys
  Amazon S3 sets; `docs/ceph-upstream-bugs.md`, "radosgw gives an anonymous request the aws:username
  anonymous and the aws:PrincipalType User".
- **PR:** one. **Brief:** about 45 lines.

### Task S35: an Allow does not take a key the request did not send for one it sent

Found by S31's review on 2026-12-23, on main, and numbered here (PP-12). Mechanism only.

- **Layer:** authz and policy. **Files:** the marks of keys not sent (`internal/authz/env.go`), an
  Allow's second reading (`internal/policy/condition.go`); their specs. **Cluster:** yes, for the specs on both
  releases and the s3-tests run.
- **Security boundary:** authorization; adversarial review applies (PP-14).
- **Why.** S31 reads the ACL keys of a request that sends no ACL as absent. The environment holds
  others for something not sent, which an Allow on their presence still accepts:
  - `rgw:subuser`, empty for a request no subuser makes;
  - `s3:max-keys`, 1000 for a listing that names no `max-keys`;
  - `aws:Referer`, empty for a `Referer` header sent empty.

  The reverse also grants. A request over plain HTTP holds no `aws:SecureTransport` in an Allow's
  environment, so `BoolIfExists` `aws:SecureTransport` `true` grants it. Amazon S3 always sets that key,
  to `false` there.
- **Decision:** as in S31, an Allow holds only where radosgw's reading and Amazon S3's both do, and
  where Amazon's texts give no reading of a key, the task states its choice. `s3:max-keys` is settled
  first: an Allow on `NumericLessThanEquals` `s3:max-keys` `1000` grants a listing that names no
  `max-keys` today, and the
  [S3 User Guide](https://github.com/awsdocs/amazon-s3-userguide/blob/1b918e0a0da664a139aad2ceb5d2ef10187c272f/doc_source/amazon-s3-policy-keys.md?plain=1#L518)
  says "By default, the API returns up to 1,000 keys" and not whether the key is then set. Unless the
  task finds a text that says, that key keeps its answer.
- **Behaviour:**
  1. An Allow on the presence of `rgw:subuser`, or of a `Referer`, does not hold for a request that has
     no subuser, or sends the header empty. A negated operator still holds.
  2. An Allow under an `IfExists` form or `Null` on `aws:SecureTransport` holds over plain HTTP only
     where it holds on `false` too.
  3. No request radosgw refuses is granted, and a Deny, `Pass` and `IsPublic` do not change.
- **Specs:** per release, through the handler: each key under each operator family, sent, sent empty and
  not sent; HTTP, TLS and a trusted proxy's `Forwarded`; a table of common policies with main's answer
  and the new one; the comparison with main. Deliberate breaks: each reading skipped.
- **s3-tests (PP-19):** an Allow on `BoolIfExists` `aws:SecureTransport` `true` refuses a GetObject over
  plain HTTP. The runs decide the known-differences lines.
- **Exclusions and registry:** `docs/differences.md`, the entries on an Allow's condition;
  `docs/ceph-upstream-bugs.md`, an entry for each key the task shows radosgw to grant by.
- **PRs:** two, the keys not sent and `aws:SecureTransport` (PP-13). **Brief:** about 45 lines.

### Task S36: a request holds the aws:userid of its user

Found by S34's review on 2026-12-23, on main, and numbered here (PP-12). Mechanism only.

- **Layer:** authz and policy. **Files:** `baseKeys` and `markAnonymous` (`internal/authz/env.go`); what
  `IsPublic` counts as a limit (`internal/policy`); their specs. **Cluster:** yes, for the specs on both
  releases and the s3-tests run.
- **Security boundary:** authorization; adversarial review applies (PP-14).
- **Why.** Amazon's
  [principal key values](https://docs.aws.amazon.com/IAM/latest/UserGuide/reference_policies_variables.html#principaltable),
  read on 2026-12-23, give an anonymous caller of Amazon S3 the `aws:userid` `anonymous`. radosgw sets
  the key for a role session alone on v19.2.7 and v20.2.4, and rgw-go for no request. On the emulator, on
  both releases, a Deny on `StringEquals` `aws:userid` `anonymous` serves every anonymous read and write.
- **Decision:** Ceph has merged the key for every local user
  ([ceph/ceph#63672](https://github.com/ceph/ceph/pull/63672), 2025-07-19;
  [rgw_auth.cc:1189-1193](https://github.com/ceph/ceph/blob/v21.2.0/src/rgw/rgw_auth.cc#L1189-L1193)), and
  rgw-go sets it on both releases, by the rule on merged fixes, but for one property AWS has and Ceph's
  value lacks (ruled on 2026-12-30): Amazon's `aws:userid` is unique to a principal, and the bare id is the
  same for the `bob` of every tenant, so on Ceph an Allow that names one user grants others. AWS decides
  where a merged fix differs from it. On one resource, no one value of the key lets an Allow hold for two
  users, as a condition's key in any case or as the variable. `aws:username` is not unique on AWS either,
  and stays. The rest of that pull
  request, `GetCallerIdentity`, is not this task's, nor are the users of Keystone and LDAP, which
  `docs/exclusions.md` leaves out.
- **Behaviour,** on both releases, for an Allow and a Deny, in a bucket policy and an identity policy:
  1. `aws:userid`, as a condition's key in any case and as `${aws:userid}`, is the user's id without its
     tenant, `anonymous` for an anonymous request, and the account's id for an account's root user. A
     subuser's is its user's, as on Ceph, and so is that of a user's temporary credentials, which act for
     the user, once STS is served. In an Allow of a bucket's policy a user of another tenant than the
     bucket's holds `tenant$id`, and one of the default tenant `$id`, which no
     policy can list, since a value that begins with `$` is a variable or refused: such a user is allowed
     by its principal. One no form tells from another holds no value an Allow's condition takes. A Deny reads the bare form and the qualified one. The
     requester's own policies read the bare id.
  2. So a Deny on `StringEquals` `aws:userid` `anonymous` refuses anonymous requests, and an Allow on a
     user's id grants that user. The Allow is one that Squid and Tentacle refuse.
  3. A Deny that held only because the key was missing, such as `Null` `true` or `StringNotEquals` on the
     requester's own id, holds no longer. `docs/differences.md` says so, and what to write instead.
  4. An Allow to everyone on `StringEquals` `aws:userid` `anonymous` now grants every anonymous request.
     Today `IsPublic` takes such a policy for a limited one, which is safe only while the key is never set.
     It counts as public from here on, in any case of the key, so that BlockPublicPolicy refuses it and
     RestrictPublicBuckets restricts it. The task checks each other value and operator the anonymous caller
     meets.
  5. S34's readings of `aws:username` and `aws:PrincipalType` stay as they are.
- **Specs,** on a cluster of each release, through the handler, for an anonymous request, a user, a user with
  a tenant, a subuser, an account's user and its root user: `Null` with each value, each string operator
  family with its `IfExists` form, the variable, and the key in another case, under a Deny and under an
  Allow; a condition that names this key beside S34's two; each public access block setting over the Allows
  of behaviour 4; users of one id in two tenants and in the default one, on a bucket of each, under an Allow
  by `StringEquals` and by the variable and under a Deny by `StringNotEquals`. Deliberate breaks: the bare id
  held across tenants, the key left out for each kind of requester, the root user's own id,
  the tenant kept on the bucket's own tenant's users, the key withheld from an Allow, and `IsPublic` as it
  is today.
- **s3-tests (PP-19):** an anonymous GetObject is refused under a Deny on `StringEquals` `aws:userid`
  `anonymous` that serves a signed one. The runs decide the known-differences lines.
- **Exclusions and registry:** `docs/differences.md`, "An anonymous request has no aws:username", the entry
  on the condition keys Amazon S3 sets, and what the public access blocks say of `aws:UserId`; a new entry
  for the key, which Squid and Tentacle do not set, with the difference from Ceph's main; an entry for the id
  two tenants' users share on v21.2.0 and main; `docs/ceph-upstream-bugs.md`, "radosgw gives an
  anonymous request no aws:userid".
- **PR:** one. **Brief:** about 45 lines.

### Task S38: a subuser's access level limits what ownership decides

Added to phase 2 by the owner on 2026-12-23. The weakness is radosgw's and public: tracker
[#63791](https://tracker.ceph.com/issues/63791), registry "radosgw applies a subuser's access level only
where an ACL is evaluated".

- **Layer:** authz and op. **Files:** where `internal/authz` allows a request with no bucket's ACL to
  read, and the usage route; their specs. **Cluster:** for the s3-tests run and one integration spec.
- **Security boundary:** authorization; adversarial review applies (PP-14).
- **Why.** A subuser's level (`read`, `write`, `readwrite`, `full` or none) is a permission mask that
  radosgw reads only where it evaluates an ACL. Where ownership decides, a key of a read-only subuser is
  its user's: on v20.2.4 it creates buckets. rgw-go reads the mask in the same places.
- **Decision** (the owner's): rgw-go applies the level there too, before radosgw does, by the rules of
  [ceph/ceph#75532](https://github.com/ceph/ceph/pull/75532), open when this was written, so that the two
  agree once it merges. Rejected: waiting for it, which leaves a limit an operator set without effect.
- **Behaviour,** on both releases, for a subuser below `full` of a user outside any account, and for a
  session token that carries its mask:
  1. CreateBucket needs `write`. ListBuckets and the usage log's read need `read`.
  2. What phase 2 does not serve takes the same rule when it is: the topic API and the metadata search
     configuration need `full`, and AssumeRole is refused. The task records them where phase 3 finds them.
  3. A policy that allows the request still grants it, one that names the subuser's user included.
  4. An account's users and root, roles, the admin and system flags, and a user's own keys answer as
     today. An action with no mapping to a permission refuses a subuser below `full` alone: a fix of
     radosgw's was reverted for refusing everyone there
     ([ceph/ceph#56838](https://github.com/ceph/ceph/pull/56838)).
  5. The admin API's caps are not this mask, and do not change.
- **Specs:** per release, each level and none, crossed with each op above and with each kind of requester;
  with and without a policy's Allow and Deny; a token. Deliberate breaks: the mask read for an account's
  user, for a user's own key, after the policy's Allow, and left out for each op.
- **s3-tests (PP-19):** a read-only subuser's key is refused CreateBucket and still lists its buckets,
  where radosgw creates the bucket, so `fails_on_rgw`.
- **Exclusions and registry:** a `docs/differences.md` entry, with what an operator does about a key it
  refuses; the registry entry's **rgw-go impact** line, which says "Not yet decided". If the pull request
  changes before it merges, a numbered task follows it. rgw-rs is told.
- **PR:** one. **Brief:** about 35 lines.

### Task S39: a multipart upload is created and completed under the bucket's tags

Found by BC-32's security review on 2026-12-23, on main, and numbered here (PP-12). Mechanism only.
radosgw has the defect too: registry "radosgw judges a POST object without the bucket's tags",
reproduced on v20.2.6.

- **Layer:** authz. **Files:** `internal/authz/tagrule.go` and what adds the tags to a check's
  environment; their specs. **Cluster:** for the specs and the s3-tests run.
- **Security boundary:** authorization; adversarial review applies (PP-14).
- **Why.** A policy that denies s3:PutObject on `s3:ResourceTag` of a bucket refuses a PutObject, a copy, a
  part and a form. CreateMultipartUpload and CompleteMultipartUpload are judged with the tags of the
  object that holds the key, as radosgw judges them
  ([rgw_op.cc:6274-6289](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_op.cc#L6274-L6289) and
  [rgw_op.cc:6348-6363](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_op.cc#L6348-L6363),
  [rgw_op.cc:6941-6956](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_op.cc#L6941-L6956) and
  [rgw_op.cc:7021-7036](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_op.cc#L7021-L7036)).
  So the requester the Deny names completes an upload whose parts were put before the Deny, or by
  another user, and the object is stored.
- **Decision:** both are judged with the bucket's tags, as PutObject is. The object's own tags stay beside
  them for a Deny alone, since a policy may close a tagged object to a new upload today. Ceph has merged no
  fix: main at 95c0b26c378 (2026-12-24) still judges both with the object's tags.
  - The two sets are not put under one key as its values. A Deny's `Null` or `ForAllValues` condition can
    hold on the object's tag alone and not on both.
  - An Allow does not read the object's tags. It would let a requester whom PutObject refuses create or
    complete an upload over the object, and no part of theirs is stored by it: UploadPart reads the
    bucket's tags alone.
- **Behaviour,** on both releases, for s3:PutObject, and for the s3:PutObjectAcl and s3:PutObjectTagging
  that CreateMultipartUpload's headers need:
  1. An Allow, and a Deny, are given the bucket's tags under `s3:ResourceTag`, and answer as for a
     PutObject of the key.
  2. A Deny's condition also holds where the object's tag of the condition's key, read alone, makes it hold.
     A key the object does not hold is read from the bucket alone.
  3. So one kind of Deny that holds today stops: one that holds because the object lacks a key the bucket
     has. A Deny on `Null` `true`, written to refuse buckets without the tag, refuses every upload of a new
     key today, to a tagged bucket too, where PutObject is served.
  4. A set that does not decode, the bucket's or the object's, refuses the request where a policy names the
     key, as today for the object's.
  5. `s3:ExistingObjectTag` and AbortMultipartUpload do not change.
  6. The bucket's tags are in the record already loaded. A policy that names neither key costs no read, and
     one that names `s3:ResourceTag` no read more than today.
- **Specs,** on a cluster of each release by T-12's fixture: Create and Complete, each with the bucket's tag,
  the object's, both with one value, both with two, and neither, under a Deny and under an Allow, for each
  string operator family with its negated, `IfExists`, `ForAnyValue` and `ForAllValues` forms, a typed one,
  `Null` with each value, and a condition value of `${s3:ResourceTag/<key>}`. The bucket's rows are compared
  with a PutObject's answer to the same policy. Also: a completion of parts put before the Deny stores
  nothing; each set undecodable; a versioned key, where the current version's tags are read, as today; and
  the reads of a policy that names no tag, counted. Deliberate breaks: the bucket's tags left out for each
  op, the object's left out, the object's given to an Allow, the two sets under one key, a key the object
  lacks read as absent, and a read for a policy that names no tag.
- **s3-tests (PP-19):** `test_bucket_policy_deny_resource_tag_multipart`, in the form of BC-32's
  `test_post_object_bucket_policy_deny_resource_tag`: on a tagged bucket a user puts a part, the Deny is
  set, and the user is then refused the completion, a new upload and a PutObject, and served all three in
  a bucket of another value. radosgw serves the first two, so `fails_on_rgw`. The runs decide the
  known-differences lines.
- **Exclusions and registry:** a `docs/differences.md` entry beside "A POST object is judged with the bucket's
  tags", with what becomes of the object's tags; the registry entry's **rgw-go** line. rgw-rs is told.
- **PR:** one. **Brief:** about 40 lines.

### Task S40: a request parses each policy once

Found by S32 on 2026-12-24, on main, and numbered here (PP-12). Mechanism only.

- **Layer:** authz, and op where a request's state is kept. **Files:** `internal/authz/evaluator.go`,
  `internal/authz/load.go` and what holds the parsed policies for the request; their specs. **Cluster:**
  no.
- **Security boundary:** authorization, and the cost of an untrusted request; adversarial review applies
  (PP-14).
- **Why.** Each check parses the bucket's stored policy and the identity's policies again
  (`requestPrelude`, `explicitPrelude` and `VerifyUser`). S32 measured 15 to 130 ms for a parse of a
  1 MiB policy, the largest either release takes by default. A DeleteObjects makes a check for each of
  its keys, up to 1000, so by multiplication 15 to 130 s of processor time for one request; "Measured"
  below has it whole. S32's limit counts the steps of an evaluation and not a parse. radosgw parses the
  bucket's policy once for the request
  ([rgw_op.cc:599](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_op.cc#L599),
  [rgw_op.cc:629](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_op.cc#L629)), and the
  identity's when it authenticates.
- **Behaviour,** on both releases:
  1. A request parses the identity's policies at most once, and the policy of each bucket record it
     checks at most once, however many checks it makes. Three cases parse again: a bucket write that is
     made again, at each retry; CreateBucket, once more after its body; and a website's error document,
     which is a second read.
  2. A parsed policy belongs to the record it was read from. A check given another record, a copy's
     source or one read again within the request, never uses it.
  3. Every answer stays as it is: the refusal of a policy that does not parse, for each kind of
     requester, with its marking and its order among the other refusals, at the first check and at each
     later one.
  4. Nothing outlives the request. A policy changed between two requests is seen by the second.
  5. Checks of one request that run side by side are safe, and no check changes a policy another reads.
  6. No request holds a parsed policy while it reads from its client or writes to it, since a parse takes
     up to 12 times its policy's size and a client may be slow. An op holds none from the start of Execute
     unless one table names it, and none past its end. DeleteObjects, which the table names, writes its
     response beside its keys, so that a slow client holds up neither them nor the parses.
  7. The keys of a DeleteObjects that find the bucket's versioning set since the request began share one
     read of its record, and so one parse.
- **Specs:** the count of parses for a DeleteObjects of many keys, for a copy between two buckets and for
  one within a bucket; a record read again with another policy; each refusal at a second check; the race
  detector over checks side by side. Deliberate breaks: a parse for each check, the source judged by the
  destination's policy, a failure to parse forgotten at the second check, and a policy kept for the next
  request. A walk over every op's name shows which hold a parse in Execute.
- **Measured** on 2026-12-24 with four processors: one DeleteObjects of 1000 keys under a policy of
  1 MiB, on v19.2.7 and v20.2.4. The request under an empty policy takes 0.2 to 0.4 s of processor time.

  | 1 MiB of | Release | Before: wall, processor | After: wall, processor |
  | --- | --- | --- | --- |
  | statements | v19.2.7 | 6.4 s, 21.9 s | 0.7 s, 1.0 s |
  | statements | v20.2.4 | 5.2 s, 17.8 s | 0.3 s, 0.8 s |
  | resources | v19.2.7 | 20.0 s, 70.9 s | 0.2 s, 0.2 s |
  | resources | v20.2.4 | 14.0 s, 49.8 s | 0.1 s, 0.2 s |
  | principals | v19.2.7 | 15.3 s, 55.2 s | 0.6 s, 2.2 s |
  | principals | v20.2.4 | 15.6 s, 56.8 s | 0.7 s, 2.3 s |

  With wildcard actions, the slowest to parse, 100 keys took 13.1 s and 12.1 s of processor time before
  and 0.1 s after; 1000 keys were not measured before.

  A PutBucketTagging whose client does not send its body holds 0 MiB of parsed policy, by a measurement of
  40 at once.
- **s3-tests (PP-19):** none; no answer changes.
- **PR:** one. **Brief:** about 40 lines.

### Task S41: on Squid a negated condition with several values holds only when none matches

Found on 2026-12-25 by a comparison of rgw-go with the fixes Ceph has merged, and numbered here (PP-12).

- **Layer:** policy. **Cluster:** yes: Squid for the change, Tentacle to show that nothing moved.
- **Files:** `SemanticsFor` (`internal/policy/semantics.go`), `eval` and the negated operators
  (`internal/policy/condition.go`), their specs; `docs/differences.md`; `docs/ceph-upstream-bugs.md`.
- **Security boundary:** yes: policy evaluation. Adversarial review applies (PP-14).
- **What the fixes do.** v20.2.3 and later have both. v19.2.7 and v19.2.8 have neither; the squid branch has
  both since 2026-12-03.
  - A negated operator holds when no value of the policy matches, where v19.2.7 lets it hold as soon as one
    does not
    ([rgw_iam_policy.cc:905-1008](https://github.com/ceph/ceph/blob/225241d6ae6fc43fd6515910a5450006006d4ce0/src/rgw/rgw_iam_policy.cc#L905-L1008)).
  - `Null` compares its value with whether the key is there, where v19.2.7 takes any value for true
    ([rgw_iam_policy.cc:874-880](https://github.com/ceph/ceph/blob/1d0c8c286ccb39ca1afd809dec7669001853e4b2/src/rgw/rgw_iam_policy.cc#L874-L880)).
- **Why:** on Squid an Allow with `StringNotEquals` of `[alice, bob]` serves a request whose value is bob,
  which the policy means to leave out. An Allow with `Null: false` serves the requests that lack the key,
  and none that has it.
- **Decision:** Tentacle's evaluation on both releases, for an Allow and a Deny. Reason: the owner's rule
  (design spec §8): where Ceph has merged a fix, rgw-go does all of it on both releases, also where it then
  refuses a request that radosgw 19 serves.
- **What a client meets.** On Squid a request whose value the policy lists under a negated operator is
  refused with 403, where only that Allow granted it. Under an Allow with `Null: false`, a request that has
  the key is served and one that lacks it is refused.
- **Behaviour:**
  1. StringNotEquals, StringNotEqualsIgnoreCase, StringNotLike, ArnNotEquals, ArnNotLike, NumericNotEquals,
     DateNotEquals, NotIpAddress and Null evaluate on Squid as on Tentacle, with their `IfExists` forms.
  2. A Deny holds where Amazon S3's evaluation or the fixed radosgw's holds (S9). It no longer holds only
     because v19.2.7's would, so a Deny with several listed values stops refusing those values on Squid.
  3. An absent key, a value that does not convert and a repeated key answer as on Tentacle today.
  4. What differs between the releases for another reason stays: service principals, a feature, and which of
     a key's repeated values is read.
- **Seams:** none new. The two release switches go, and with them the code only they reach.
- **Specs,** for the evaluator, without a store: each operator with one value, with several of which one
  matches, and with several of which none does; an Allow and a Deny; the key absent, repeated and not
  converting. Both releases give one answer. On a cluster of each release: a bucket policy of each effect,
  with a listed and an unlisted value.

  Deliberate breaks: one negated operator left on the old rule; Null read as true whatever its value; the
  change made for an Allow alone.
- **s3-tests (PP-19):** an Allow with StringNotEquals of two values, a request for each listed value refused
  and one for an unlisted value served; the same with a Deny. `fails_on_rgw` on Squid only.
  `test_bucket_policy_deny_null_false_key_present` and `test_bucket_policy_allow_null_false_key_absent`
  exist and stay. The pin moves in the same task.
- **Exclusions and registry:** `docs/differences.md` gains an entry for Squid that says what a client meets.
  The passages of the Deny's entries that give each release its own negated rule change. The registry's
  "Squid's negated condition operators hold when any pair differs, and its Null ignores its values": its
  rgw-go line.
- **PR:** one. **Brief:** about 25 lines.

### Task S42: an Allow reads the request's time as Amazon S3 defines it, and a copy's encryption headers

Found on 2026-12-25 by a comparison of rgw-go with the fixes Ceph has merged, and numbered here (PP-12).

- **Layer:** authz. **Cluster:** yes, both releases.
- **Files:** `baseKeys`, `amazonKeys`, `opKeys`, `copyKeys` and `cryptKeys` (`internal/authz/env.go`), their
  specs; `docs/differences.md`; `docs/ceph-upstream-bugs.md`.
- **Security boundary:** yes: the condition keys of every request. Adversarial review applies (PP-14).
- **What the fixes do.** Both are on main alone, since November 2026.
  - `aws:CurrentTime` is the date and time, and `aws:EpochTime` the seconds, where both floors have them the
    other way round
    ([rgw_op.cc:994-996](https://github.com/ceph/ceph/blob/40ae264f6cd91bbee4cbaaaf28178bd610635f58/src/rgw/rgw_op.cc#L994-L996)).
  - A copy adds the `s3:x-amz-server-side-encryption` keys of its request before it checks its source and
    its destination
    ([rgw_op.cc:6469-6475](https://github.com/ceph/ceph/blob/dcb688afe01d61a7119b5d17ee03aa1585ef4227/src/rgw/rgw_op.cc#L6469-L6475)).
- **Why:**
  - An Allow with a Numeric operator on `aws:EpochTime` grants nobody. S14 gave a Deny both forms; an Allow
    still reads radosgw's.
  - A policy that denies `s3:PutObject` unless the encryption header is there refuses every copy, also one
    that asks for encryption. A Deny of a named algorithm or key never meets a copy, whatever the copy asks
    for.
- **Decision:** both fixes, on both releases, for an Allow as for a Deny. Reason: the owner's rule (design
  spec §8).
- **What a client meets.** An Allow written to radosgw's swapped spelling, such as a `StringLike` on seconds
  under `aws:CurrentTime`, grants nothing. The Date operators answer as before. A copy that asks for an
  algorithm or key that a Deny lists is refused with 403.
- **Behaviour:**
  1. An Allow reads `aws:CurrentTime` as an ISO 8601 date and time and `aws:EpochTime` as whole seconds.
  2. A Deny keeps holding where it holds in Amazon S3's forms. It stops holding on radosgw's swapped ones
     alone.
  3. The checks of a copy's source and destination carry the algorithm, the KMS key id and, on Tentacle, the
     customer algorithm, from the request's headers. A copy's query is not read for them.
  4. The destination bucket's default encryption is not among them, since radosgw fills it in for no copy. A
     `Null` condition thus reads what the client sent.
  5. A copy that asks for encryption still ends NotImplemented where rgw-go encrypts nothing. The policy's
     403 comes first.
- **Seams:** none new.
- **Specs,** for the environment, without a store: both time keys under Date, Numeric and String operators
  for each effect. On a cluster of each release: a copy with no header, with AES256 and with a KMS key,
  under a Deny with `Null: true`, a Deny of the value, and an Allow of the value as the only grant; the same
  conditions on the source's `s3:GetObject`.

  Deliberate breaks: one time key left swapped; the encryption keys added to the destination's check alone;
  the bucket's default put in.
- **s3-tests (PP-19):** Ceph's own, unmodified: `test_bucket_policy_condition_current_time`,
  `test_bucket_policy_condition_epoch_time_numeric`, `test_bucket_policy_condition_epoch_time_date` and
  `test_bucket_policy_copy_obj_s3_noenc`. Added: a copy that asks for AES256 under a Deny of AES256 is
  refused, and one without the header served. `fails_on_rgw` on the releases whose radosgw fails them. The
  pin moves in the same task.
- **Exclusions and registry:** `docs/differences.md`, "A Deny reads the condition keys Amazon S3 sets",
  speaks of both effects for these keys and says what a client meets. The registry's "radosgw swaps
  aws:CurrentTime and aws:EpochTime" and "radosgw's CopyObject ignores the destination's default encryption,
  and Squid's every encryption header": their rgw-go lines.
- **PR:** one. **Brief:** about 25 lines.

### Task S43: a policy that allows the account still needs an identity policy that allows

Found on 2026-12-25 by a comparison of rgw-go with the fixes Ceph has merged, and numbered here (PP-12).

- **Layer:** authz and policy. **Cluster:** yes, both releases.
- **Files:** `evaluate`, `permit` and `permitOne` (`internal/authz/evaluator.go`), `Policy.Eval`
  (`internal/policy/policy.go`), `Statement.EvalPrincipal` (`internal/policy/statement.go`), their specs;
  `docs/differences.md`; `docs/ceph-upstream-bugs.md`.
- **Security boundary:** yes: authorization. Adversarial review applies (PP-14).
- **What the fix does,** [ceph/ceph#66999](https://github.com/ceph/ceph/pull/66999), on main since
  2026-09-25 and in no release of the floors' lines. Within one account, an Allow of the bucket's policy
  that matched an account principal (`arn:aws:iam::ID:root` or the bare id) no longer suffices: an identity
  policy must allow too, unless the requester is the account's root. A user principal and `*` suffice as
  before. Across accounts nothing changes
  ([rgw_common.cc:1245-1270](https://github.com/ceph/ceph/blob/20b13596a12ebcd25e3e1269bd7b4cac9e038e1c/src/rgw/rgw_common.cc#L1245-L1270)).
  The policy reports which principal matched
  ([rgw_iam_policy.cc:1999-2030](https://github.com/ceph/ceph/blob/f7c44ac833ed099176edfaab865d0e0e2e023ae4/src/rgw/rgw_iam_policy.cc#L1999-L2030)).
  Main counts two users outside any account as being in one account, and `arn:aws:iam::TENANT:root` as an
  account principal, so a bucket policy's grant to a tenant no longer suffices for the tenant's plain users,
  nor one to `arn:aws:iam:::root` for the empty tenant's and the anonymous requester. The release note, the
  commits and the tests speak of accounts alone. Of several statements that allow, main keeps the principal
  of the last, so the answer depends on their order
  ([rgw_iam_policy.cc:2099-2111](https://github.com/ceph/ceph/blob/e8604705a49fbd2e6559dfd9eef948e7eee22d1f/src/rgw/rgw_iam_policy.cc#L2099-L2111)). Of one statement's
  principals it keeps the first that matches
  ([rgw_iam_policy.cc:1381-1387](https://github.com/ceph/ceph/blob/e8604705a49fbd2e6559dfd9eef948e7eee22d1f/src/rgw/rgw_iam_policy.cc#L1381-L1387)).
- **Why:** a bucket policy that allows the account means that the account may hand the access on. On rgw-go
  it lets in every user of the account at once, also one whom no identity policy allows anything.
- **Decision, the owner's, 2026-12-26:** the fix, on both releases.
  - Users outside any account are treated exactly as Ceph's main treats them. A bucket policy's grant to a
    tenant no longer suffices for that tenant's plain users.
  - Of several statements that allow, the order does not matter, as on AWS: an Allow by the user's own
    principal or by `*` suffices wherever it stands. This differs from main, where a later Allow through
    the account takes the earlier one's effect away.
- **What a client meets.** A user whom only the bucket's policy allows, through the account or the tenant, is
  refused with 403. A user of an account needs an identity policy, or an ARN of their own in the bucket's
  policy. A plain user of a tenant has the same two ways, and keeps what an ACL or the ownership gives.
- **Behaviour:**
  1. For a user of an account the order is: identity Deny, bucket Deny, bucket Allow by the user or `*`,
     identity Allow, account root, refused.
  2. A user outside any account, and the anonymous requester, are judged in the same order without the
     account's root. A bucket Allow through the tenant alone decides nothing: the request goes on to the
     ACLs and the ownership, as if no statement had matched.
  3. The user's own principal or `*` in any Allow that matches counts, whatever stands before or after it,
     in another statement or beside the account in the same one.
  4. Every check that takes a bucket's policy follows it, a copy's source and the keys of DeleteObjects
     among them.
  5. A requester of another account is judged as today: both sides must allow.
  6. ACLs, ownership and the public access block keep their place and their answers.
- **Seams:** the policy's answer says whether any Allow came through the user or `*`, or all of them through
  the account. S21, which
  reads a request's policy once, keeps that answer with it.
- **Specs,** for the evaluator, without a store: the table of principal form, requester and identity policy,
  for users of an account, plain users of a tenant and of the empty one, and the anonymous requester; an
  Allow by the user and one through the account, in both orders and in one statement. On a cluster of each
  release: an account's root, a user with no policy, one with an Allow and one with a Deny; a user of
  another account; a tenant's plain user whom the grant to the tenant alone names, and one whom an ACL lets
  in too; the two statements in both orders.

  Deliberate breaks: the account's root made to need a policy; the rule applied across accounts; a copy's
  source left on the old rule; plain users left on it; the last matching statement made to decide.
- **s3-tests (PP-19):** Ceph's own, unmodified: `test_same_account_bucket_policy_allow_user_arn`,
  `test_same_account_bucket_policy_allow_account_arn` and
  `test_same_account_bucket_policy_allow_account_id`. `fails_on_rgw` on the releases whose radosgw fails
  them. The pin moves in the same task.
- **Exclusions and registry:** `docs/differences.md` gains an entry that says who loses access and how to
  give it back, plain users of a tenant among them, and that the order of the statements does not matter,
  where on main it does. The registry gains an entry for the defect,
  [#74471](https://tracker.ceph.com/issues/74471), which names main's last matching statement too; the two
  that name ceph/ceph#66999 stay.
- **PR:** one. **Brief:** about 30 lines.

### Task S44: on Squid a policy may not allow everyone but those it names

Found on 2026-12-25 by a comparison of rgw-go with the fixes Ceph has merged, and numbered here (PP-12).

- **Layer:** policy, op and authz. **Cluster:** yes, both releases.
- **Files:** `SemanticsFor` (`internal/policy/semantics.go`), the parser (`internal/policy/parse.go`),
  `requestBucket` and `explicitBucket` (`internal/authz/evaluator.go`), their specs; `docs/differences.md`;
  `docs/ceph-upstream-bugs.md`.
- **Security boundary:** yes: authorization. Adversarial review applies (PP-14).
- **What the fix does,** from v20.2.0 on: the parser refuses a statement with Effect Allow and NotPrincipal
  ([rgw_iam_policy.cc:758-763](https://github.com/ceph/ceph/blob/fbb7c3df31e94eeed860e15d2cb563921f10aa9b/src/rgw/rgw_iam_policy.cc#L758-L763)).
  The same parser reads a stored policy. On v19.2.7 such a policy keeps granting. v20.2.4 and main cannot
  read it: every request to the bucket is refused with 403 but an admin's, and the policy's Deny statements
  are not evaluated. A copy that names such a bucket as its source ends radosgw there (registry, "radosgw
  terminates on a copy source or system request whose bucket policy does not parse").
- **Why:** on Squid PutBucketPolicy takes such a policy with 204, and it then grants every requester it does
  not name, the anonymous one too. AWS does not support the pair: "`NotPrincipal` must be used with
  `"Effect":"Deny"`. Using it with `"Effect":"Allow"` is not supported"
  ([IAM user guide](https://docs.aws.amazon.com/IAM/latest/UserGuide/reference_policies_elements_notprincipal.html)).
- **Decision:** PutBucketPolicy refuses it with Tentacle's 400 on both releases. Reason: the owner's rule
  (design spec §8). One that was stored before is treated as Tentacle treats it, on both releases (the
  owner, 2026-12-26).
- **What a client meets.** PutBucketPolicy with Allow and NotPrincipal answers 400 on Squid. An Allow of `*`
  beside a Deny with NotPrincipal says the same and is taken. A Squid bucket that holds such a policy
  answers 403 to everyone but an administrator, its owner too, until an administrator removes or replaces
  the policy.
- **Behaviour:**
  1. The put is refused before anything is stored, and the policy stored before stays.
  2. A Deny with NotPrincipal is taken as today.
  3. Every request to a bucket whose stored policy holds the pair is refused with 403, but an
     administrator's. No statement of that policy is evaluated.
  4. A copy that names such a bucket as its source is refused with 403, and rgw-go serves on, where radosgw
     ends. That holds for an administrator's copy too, as for any source policy that does not parse today
     (`internal/authz/evaluator.go:461`).
- **Seams:** none new.
- **Specs,** for the parser, without a store: the pair alone, beside other statements and beside a
  Principal, for each effect. On a cluster of each release: the put, over no policy and over one that
  stands; a stored policy with the pair, written to RADOS directly: a request by the bucket's owner, by a
  user the policy would let in, by the anonymous requester and by an administrator, who then removes the
  policy; a copy from that bucket, and a request after it.

  Deliberate breaks: the check made on one release; the check made after the store; a stored policy that
  does not parse read as none.
- **s3-tests (PP-19):** the put refused, and a Deny with NotPrincipal still taken. `fails_on_rgw` on Squid.
  The pin moves in the same task.
- **Exclusions and registry:** `docs/differences.md` gains an entry for Squid, with what a client meets and
  how an administrator finds and mends a bucket that holds the pair.
  The registry gains an entry for the defect, with [ceph/ceph#58686](https://github.com/ceph/ceph/pull/58686).
- **PR:** one. **Brief:** about 20 lines.

### Task S45: a policy that names an object tag fails a request whose tags are those of a version with an underscore in its id

Found on 2026-12-26 by T-12's work on the tag lookup's specs, on main, and numbered here (PP-12).

- **Layer:** op and authz. **Cluster:** yes, both releases.
- **Files:** `objectFor` (`internal/authz/tagrule.go`), `statVersion` (`internal/op/deletetags.go`), their
  specs; `docs/differences.md`.
- **Security boundary:** yes: authorization, on the request path. Adversarial review applies (PP-14).
- **Why.** A version's head is named from its id and its key, joined by `_`, so an id that holds a `_` can name
  the head of another key too. rgw-go therefore serves no such version (`docs/differences.md`, "A version id
  holding an underscore names no version"). Where the *current* version of a key is one, `StatObject` of the
  key answers `ErrNoSuchKey` (`headRef`, `internal/driver/readpool.go`). The two reads that fetch an object's
  tags for a policy, `objectFor` and `statVersion`, take that error for an object that is not there. The
  check is then made as if the object had no tags, and a Deny on one of them does not hold.
- **How the state comes about,** through S3 alone, on a radosgw. A request's object takes the query's
  `versionId` as its instance ([rgw_rest_s3.cc:4976-4985](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_rest_s3.cc#L4976-L4985),
  [rgw_rest_s3.cc:5506-5515](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_rest_s3.cc#L5506-L5515)). PutObject replaces it where versioning
  is enabled and nowhere else ([rgw_op.cc:4278-4285](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_op.cc#L4278-L4285),
  [rgw_op.cc:4491-4498](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_op.cc#L4491-L4498)), and the write links
  whatever instance it is left with as the key's current version
  ([rgw_rados.cc:3312-3315](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/driver/rados/rgw_rados.cc#L3312-L3315) and [rgw_rados.cc:3369-3375](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/driver/rados/rgw_rados.cc#L3369-L3375),
  [rgw_rados.cc:3433-3436](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/driver/rados/rgw_rados.cc#L3433-L3436) and [rgw_rados.cc:3490-3496](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/driver/rados/rgw_rados.cc#L3490-L3496)).
  - Run on v19.2.7 and v20.2.4 on 2026-12-26, on a bucket never versioned and on a suspended one:
    `PUT k?versionId=a_b` with a tag answers 200.
  - Run on radosgw v20.2.6 on 2026-12-26, on a bucket never versioned: the GET of `k` then answers 200 with
    `x-amz-version-id: a_b`, and the version listing shows `a_b` as the latest.
  - Ceph's main no longer makes it: [ceph/ceph#73901](https://github.com/ceph/ceph/pull/73901), merged on
    2026-12-24 and in no tag, clears the instance of such a write
    ([rgw_op.cc:4530-4533](https://github.com/ceph/ceph/blob/c163de7e6c1487985f73c98ff0295c381b44670d/src/rgw/rgw_op.cc#L4530-L4533), [rgw_op.cc:5041-5047](https://github.com/ceph/ceph/blob/c163de7e6c1487985f73c98ff0295c381b44670d/src/rgw/rgw_op.cc#L5041-L5047)).
  - A CopyObject onto `k?versionId=a_b` makes it as well.
  - rgw-go ignores a write's `versionId` (D3) and never makes it.

  So any client that may write the key can make it through a radosgw of the floors' lines beside rgw-go, and
  it can be in data a radosgw wrote before rgw-go served the zone.
- **What radosgw's policy check reads there:** the tags on the head the version's name spells.
  `rgw_iam_add_objtags` reads the object's attrs ([rgw_op.cc:727-738](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_op.cc#L727-L738),
  [rgw_op.cc:757-768](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_op.cc#L757-L768)),
  and that read follows the OLH to the head, whatever the id holds
  ([rgw_rados.cc:6238-6258](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/driver/rados/rgw_rados.cc#L6238-L6258), [rgw_rados.cc:6852-6872](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/driver/rados/rgw_rados.cc#L6852-L6872)).
  That is the version's own head until the other key that shares the name writes it. Then it is that key's:
  registry, "radosgw holds a request's versionId to no rule, though its head names rely on version ids without
  an underscore".
- **What a client meets today.** Under a policy that allows a user everything and denies it where
  `s3:ExistingObjectTag/protected` is `true`, on such a key with that tag, run on both releases on
  2026-12-26:

  | Request | radosgw | rgw-go today | rgw-go after S45 |
  |---|---|---|---|
  | CreateMultipartUpload | 403 | 200 | 500 |
  | CompleteMultipartUpload | 403 | 200, and the upload is the key's new current version | 500 |
  | ListParts | 403 | 200 | 500 |
  | AbortMultipartUpload | 403 | 204, and the upload is gone | 500 |
  | DeleteObject | 403 | 204, and with versioning enabled or suspended a delete marker hides the key | 500 |
  | a DeleteObjects entry | deleted: it reads no key's tags | deleted, as DeleteObject | AccessDenied for the key |

  - The last column was run too, with both `ErrNoSuchKey` branches taken out.
  - Each multipart op answers the same when its request names a `versionId`, which their check ignores.
  - These six are all. The other ops that a policy judges by an object's tags answer 404 already: GetObject and
    HeadObject, the tagging, ACL, attributes, retention and legal-hold ops, and the source of a CopyObject or
    an UploadPartCopy. RestoreObject and SelectObjectContent are not served and answer 501, or 400.
  - PutObject reads no object's tag, on either gateway, and stays served.
  - **Today's answers destroy data that radosgw keeps.** Where a null version without tags lies below `a_b`, on a
    bucket never versioned or suspended, rgw-go removes it for a DeleteObject and for a DeleteObjects entry, and
    a CompleteMultipartUpload writes the upload over it. radosgw answers the DeleteObject and the
    CompleteMultipartUpload 403 and the null version stays; for the DeleteObjects entry it removes it as rgw-go
    does. Where versioning was enabled after the write, both gateways leave it. With both branches out it stays,
    unchanged, after each of the six ops. All of it was run on both releases on 2026-12-26. The version `a_b`
    itself is removed by none of rgw-go's answers.
  - An Allow on the tag errs the other way and refuses what radosgw serves.
- **Decision:** a check that needs the tags of such a version fails the request, as for any tags that cannot be
  read (`docs/differences.md`, "Tags that cannot be read refuse the request"). It never passes as "no tags"; a
  delete that names `a_b` is apart, below.
  Reason: the project's rule, "An answer rgw-go does not expect or cannot read fails the request; it is never
  read as empty or as success". The tags are in the head alone, the head may be another key's, and no sound
  proof of whose it is is known (below).
  - So both `ErrNoSuchKey` branches go. `StatObject` keeps its refusal of such a version, which is what then
    fails the request, and no read is added to the driver.
  - The other paths to the error fail the request too: a bucket removed since the request loaded it, for a
    named version, and for a key whose OLH head has a pending entry (`refreshIndexOp`,
    `internal/driver/indexop.go`). Nothing is left there to serve.
- **What a client then meets.** The table's last column, for every requester, the bucket's owner and an
  administrator too, as long as a policy in play names an object's tag. Where no policy names a tag nothing
  changes. The key is freed by a PutObject of it through rgw-go, whose version is then the current one: run with
  both branches out, on all three kinds of bucket and both releases, a CreateMultipartUpload is 500 before it and
  200 after, and a DeleteObject then 204. A PutObject through a radosgw frees it too, and so does a DeleteObject
  through one, but not on a bucket never versioned, where `a_b` stays current. So does taking the tag out of the
  policy. So whoever may write the key through a radosgw can block these ops on it, and its owner
  undoes that with one PutObject.
- **Behaviour:**
  1. The six ops over such a key, but for a delete that names `a_b`, are refused where a policy of the bucket or
     of the requester names `s3:ExistingObjectTag` or `s3:ResourceTag`, whatever its effect and operator, and
     store, remove and show nothing.
  2. The refusal is 500 InternalError, but for what is settled below on a caller with no right, and AccessDenied
     for a DeleteObjects entry. It does not match `ErrNoSuchKey`, which a DeleteObject answers as a success.
  3. The same holds in a bucket removed since the request loaded it.
  4. A missing object, a missing version and a delete marker have no tags, as today: the store answers a state
     for each, and no error.
  5. A policy that names no tag costs no read and changes no answer.
- **Seams:** none new.
- **To settle in the brief: `DELETE ?versionId=a_b`,** a request that names the version. radosgw answers 403
  under the Deny. rgw-go answers 204 and removes nothing, since `StatObject` answers a version named so as one
  that does not exist (`noVersion`, `internal/driver/stat.go`), and so for a DeleteObjects entry, which
  radosgw deletes. Recommended: leave it. rgw-go serves no request that names such a version, S3 answers 204
  for a version that is not there, and nothing is removed or told.
- **To settle in the brief: what a caller with no right is answered.** With both branches out, where a policy
  names a tag, an anonymous DeleteObject or CreateMultipartUpload is 500 for such a key and 403 for a missing key
  and for an ordinary one (run on both releases). So anyone learns that the key exists and is in this state;
  today, and on radosgw, the answer is 403. Tags that do not decode tell as much already (`docs/differences.md`,
  "Tags that cannot be read refuse the request"). Recommended: when the tags cannot be read, judge the request
  without them, to choose the refusal and never to let it through. A request refused even so gets that refusal,
  403, and one that would pass gets the 500. An administrator always gets the 500, since op.Run passes an
  administrator over a policy's 403. The same then holds for tags that do not decode.
- **Open: reading the tags behind a proof.** radosgw refuses with 403, or serves, by tags that rgw-go does not
  read. To answer as it does, the head must be proved to be the version's own. Take this up only with a proof
  that stands against all of this, run on both releases on 2026-12-26 except where it says otherwise:
  - **The write tag,** which a write puts in the head's `user.rgw.idtag` and in the version's index entry. It
    holds after each write tried, by PutObject, CopyObject, PutObjectTagging and PutObjectAcl, once the NUL at
    the end of the head's is left out. It matches falsely after a lost completion: `k` is overwritten at `x_y`
    by a radosgw that ends before its index completion, and again by another; `y_k` is written at `x`, over
    the same head; two minutes later a radosgw lists the versions. The listing repairs `k`'s entry from the
    head its name spells, `y_k`'s write tag included, and `k` would be judged by `y_k`'s tags.
  - **The object the head's manifest names,** as stored: `decodeState` puts the key asked for in its place. It
    names `y_k` in that state. It matches falsely after `DELETE y_k?tagging&versionId=x`, which changes the
    tags on `k`'s head and leaves the manifest.
  - **Both together** pass, by source and not run, when a lost completion and a tag change through `y_k` meet.
  - **The ETag and the size** prove nothing: two keys may hold the same bytes.
- **Specs,** on a cluster of each release:
  - The six ops, and the four multipart ones with a `versionId` too, on a bucket never versioned, a suspended one
    and one whose versioning was enabled after the write, beside a radosgw that answers the same requests. A real
    radosgw makes the state, by `PUT ?versionId=a_b` or a CopyObject onto it (`internal/testutil/rgwpause`), so
    that nothing rests on our reading of the format. The core of this spec is written and fails on main; its
    author has it. The upload, the key's versions and its listing are unchanged after each refusal.
  - The same with a null version without tags below `a_b`: after each refused op it is still there and reads as it
    was written. The written spec has this case.
  - A DeleteObject and a DeleteObjects entry that name `a_b`: as the brief settles, 204 and deleted as
    recommended, with nothing removed.
  - An anonymous caller, over such a key, a missing one and an ordinary one: as the brief settles, 403 for all
    three as recommended.
  - A PutObject through rgw-go frees the key.
  - An Allow on the tag, a Deny on its absence, each condition key, an identity's policy, an administrator, and
    a policy that names no tag, whose reads are counted.
  - A key that names no version, in a bucket removed since the request loaded it, whose OLH head has a pending
    entry: no spec covers the branch for an unnamed key today. The bucket is removed by a purge, and the head
    put back with a pending entry by a direct write, which no request makes. The check of a
    CreateMultipartUpload is refused.
  - The specs of the named version in such a bucket (`removedUnder`, `internal/authz/site_integration_test.go`)
    and "take a current version whose id holds an underscore for none"
    (`internal/op/deletetags_test.go`) hold today's behaviour, and change with this task.

  Deliberate breaks: each `ErrNoSuchKey` branch put back alone; the refusal answered as `ErrNoSuchKey`; the
  branch kept for a key that names no version; the 403 of a caller with no right given to an administrator.
- **s3-tests (PP-19):** none is reasonable. A client of rgw-go alone cannot make the state, and a suite that
  runs against one gateway has no second one to make it with.
- **Exclusions and registry:** the passage in `docs/differences.md`, "A version id holding an underscore names no
  version", that names this task then says that these requests fail. rgw-rs is told.
- **PR:** one. **Brief:** about 25 lines.

### Task S46: a presigned signature is not taken on the header route

Found on 2026-12-26 by S17's review, on main, and numbered here (PP-12).

- **Layer:** auth. **Cluster:** yes, both releases.
- **Files:** `presignedForm` and `Authenticate` (`internal/auth/verifier.go`), their specs;
  `docs/differences.md`, `docs/ceph-upstream-bugs.md`.
- **Security boundary:** yes: authentication, on the request path. Adversarial review applies (PP-14).
- **Why.** A SigV4 presigned URL and a header-signed request sign the same string, but for `X-Amz-Signature`. So
  one who holds a URL and not the secret can take that parameter out and send its value in an Authorization
  header, with the URL's credential and signed headers and its `X-Amz-Date` as `Date`, and it verifies. On that
  route nothing reads `X-Amz-Expires`, and the request is not known for a presigned one. Run on both releases on
  2026-12-26:

  | Request, moved to the header | radosgw | rgw-go before S46 | rgw-go after S46 |
  |---|---|---|---|
  | an `X-Amz-Expires` of 10, dated 5 or 14 minutes ago (403 as presigned) | 200 | 200 | 400 |
  | the same, dated 16 minutes ago | 403 RequestTimeTooSkewed | 403 RequestTimeTooSkewed | 400 |
  | under a Deny on `s3:authType` `REST-QUERY-STRING` | 200, and as presigned | 200, and 403 as presigned | 400 |

  radosgw sets no `s3:authType`, so its side is the expiry alone.
- **Decision:** a request with an Authorization header whose query holds any of the six parameters of a SigV4
  presigned URL is 400 InvalidArgument, with Amazon S3's message for a request that uses two mechanisms.
  Reason: such a request carries two credentials or one moved, and to judge it as either is a guess.
  - The test is the one `rgw_s3_auth_disable_signature_url` uses, in one place. With the option on, its 403 goes
    first.
  - Any of the six is enough, in any letter case: a moved signature is over the other five as the URL had them.
  - The access key is not looked up, so the refusal tells nothing of it.
  - The names are taken from the pairs the string to sign is built from, in one walk of the raw query
    (`signedQueryV4`), and from the parsed arguments beside them. The two readings part: for
    `X-Amz-Algorithm%=...` the signature reads the name whole, and the arguments lose it. A test on the arguments
    alone, as [#982](https://github.com/jhoblitt/rgw-go/pull/982) made for `rgw_s3_auth_disable_signature_url`,
    is blind to a moved signature whose names all end so. The router refuses such a query before the verifier
    (`s3.AmbiguousQuery`), so no served request passed either test; the verifier now holds without it.
- **Behaviour:**
  1. The refusal holds for every op, the admin API's too, for every scheme of the header, and for a parameter
     sent twice, percent-encoded or without a value.
  2. A header-signed request with any other `x-amz-` parameter is served as before.
  3. No other move verifies, before or after: a header's signature in a URL, a SigV2 signature either way, a
     form's in a header or a URL. Specs hold each, beside a radosgw.
- **Seams:** none new.
- **Specs,** on a cluster of each release, each request sent to rgw-go and to a radosgw: the table; an upload, a
  session token in the query, the admin API and a form beside the moved signature; each of the six names and ten
  others beside a header; the other moves; and rewritings of a moved request's query, none served: a malformed
  escape in each name and in all, in every value, an escaped `=`, white space, a repeated name and others,
  with `rgw_s3_auth_disable_signature_url` off and on, and to the admin API. Without a store: random spellings
  of the six names, and random queries that keep the canonical query.

  Deliberate breaks: the refusal taken out; `X-Amz-Algorithm` alone looked for; the names compared with their
  case; the refusal kept for a SigV4 header only; every `x-amz-` parameter refused; the names taken from the
  arguments alone; the names taken from the signed pairs alone.
- **s3-tests (PP-19):** one test, for the expiry and the Deny. The pin moves with it.
- **Exclusions and registry:** a differences entry and a registry entry; the registry's entry on the condition
  keys radosgw does not set says that `s3:authType` was run. rgw-rs is told.
- **PR:** one. **Brief:** about 15 lines.

### Task S47: an Allow whose condition lists a policy variable beside other values holds only where Amazon S3 reads it so

Found on 2026-12-30 while S41 was built, on main, and numbered here (PP-12). In one pull request with S41, S44,
S35, S36, S18, S43 and S28, its commit after S41's.

- **Layer:** policy. **Cluster:** yes, both releases.
- **Files:** `Condition.EvalFor` and what it asks for an Allow (`internal/policy/condition.go`), its specs;
  `docs/differences.md`; `docs/ceph-upstream-bugs.md`.
- **Security boundary:** yes: policy evaluation. Adversarial review applies (PP-14).
- **Why.** radosgw takes a runtime condition's key from its last value, and compares with that key's values in
  place of all the condition lists
  ([rgw_iam_policy.cc:871-879](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_iam_policy.cc#L871-L879),
  [rgw_iam_policy.cc:891-899](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_iam_policy.cc#L891-L899)).
  rgw-go did the same for an Allow, but for `s3:RequestObjectTagKeys`. So an Allow on
  `{"StringNotEquals": {"aws:username": ["admin", "${aws:PrincipalTag/x}"]}}` serves the user `admin`, and once
  S41 is in, everyone where the variable has no value.
- **Decision:** an Allow's condition one of whose values names a policy variable holds only where radosgw's
  evaluation holds and Amazon S3's answer is defined and holds too, whatever the key, on both releases.
  - A negated operator with a variable that has neither a value nor a default does not hold in an Allow. Amazon
    S3 holds it: "Inverted condition operators like `StringNotEquals` or `StringNotLike` do match against a null
    value"
    ([reference_policies_variables.md:249](https://github.com/awsdocs/iam-user-guide/blob/e2b8637a825b9f292bb04af61277d067dfcc5676/doc_source/reference_policies_variables.md?plain=1#L249)).
    Reason: rgw-go has no value for keys Amazon S3 has one for, so that a variable is empty here does not say
    that it is there.
  - A default is no value either, for a variable whose key Amazon S3 may have a value for and rgw-go does not, such as
    `aws:PrincipalAccount` (the review, 2026-12-30). It counts for the keys whose absence is known, which
    `docs/differences.md` lists.
  - A typed operator or `Null` that names a variable does not hold in an Allow: the guide gives variables to the
    String and ARN operators alone.
  - A Deny is not touched. It holds by either reading already.
- **What a client meets.** Nothing is newly served. Refused with 403, where only that Allow granted it: a value
  listed beside the variable under a negated operator; a variable's default, or a variable inside a longer value,
  under one; a variable without a value under one; a Like or ARN operator whose variable's value is a pattern.
- **Behaviour:**
  1. The rule holds for a variable at any place in the list, with a default, inside a longer value, several in
     one value, and for the `IfExists` and set forms.
  2. A condition on a key the request lacks is settled without its values, as before, but for `Null`.
  3. A condition without a variable does not change.
- **Seams:** none new.
- **Specs,** for the evaluator, without a store: ordinary keys beside those there are for
  `s3:RequestObjectTagKeys`, in both effects and on both releases: each form above. On a cluster of each release:
  a bucket policy and a user policy of that shape, a request for a listed value refused and one for another
  served. The fuzz target holds that an Allow never grants where radosgw's evaluation does not.

  Deliberate breaks: the guard left on the one key; a variable without a value taken for holding; the default
  form skipped.
- **s3-tests (PP-19):** an Allow with StringNotEquals of a literal and `${aws:username}`: the request whose value
  is the literal is refused, one for a third value served. `fails_on_rgw` on both releases. The pin moves in the
  same task.
- **Exclusions and registry:** `docs/differences.md` gains an entry. The registry's "radosgw reads a runtime
  condition's key from its last value, and terminates when that value is short": its rgw-go line.
- **PR:** the bundle's. **Brief:** about 25 lines.

## The phase 2 gate

Spec §9: "Every phase gate includes writing with one gateway and reading with the other on a shared zone, s3-tests parity with radosgw for the phase's ops, and a benchmark run." For phase 2 that is:
- s3-tests parity on both releases for the phase 1 set plus phase 2's: the deselect-phase2 lines lifted, the markers phase 2 serves, the include list, and P1's time-driven tests;
- the go-ceph rgw/admin suite with its phase 2 deselects lifted;
- the Rook suite;
- each unit's cross-gateway cases;
- zero open findings;
- a benchmark run of the phase 2 paths.

## Deferred past phase 2

By the owner on 2026-12-23: a task for the first phase that works on performance. That phase's planning
reads this list.

- **S37, an ordinary policy's evaluation costs what it did before S34.** S34 prepares its second readings
  at the start of every evaluation, asked for or not. One `Policy.Eval` of a Deny with one `StringLike`
  and an Allow, on an environment of two keys, went from about 560 to 1,320 ns and from 3 to 17
  allocations; 13 of the 14 are `newReadings`' (`internal/policy/env.go`), in 36% of the time. No answer
  is wrong. A reading would be built only once a condition asks for it, and still at most once for an
  evaluation. Target: 3 allocations and within 5% of the earlier time, with no answer changed. It touches
  what a Deny refuses, so it gets adversarial review (PP-14).

## Deferred to phase 3

Work a phase 2 task leaves to phase 3. Phase 3's planning reads this list and turns each item
into a task.

1. **A subuser's access level where phase 3's operations are decided by ownership (S38).** S38 limits
   ListBuckets and CreateBucket. Each operation below takes the same rule in the change that first serves
   it: it limits a subuser of a user outside any account, not the user's own keys, an account's users or
   root, a role, or a user with the admin or system flag. A policy that decides comes first, but for
   AssumeRole. The rules are those of [ceph/ceph#75532](https://github.com/ceph/ceph/pull/75532) at
   f9d271df71c3; read its state again before the task.
   - GetUsage, S3's `GET /?usage`, needs `read`. `/admin/usage` asks for the caps and does not change.
   - The topic API: GetTopicAttributes, GetTopic and ListTopics need READ_ACP, and CreateTopic,
     SetTopicAttributes and DeleteTopic need WRITE_ACP, which only `full` holds. A bucket notification
     that names a topic needs `write` where no topic policy allows sns:Publish. `acl.PermFor` gives no SNS
     action a permission today, so it refuses each to any level below `full`.
   - The metadata search configuration: its GET needs READ_ACP, its POST and DELETE need WRITE_ACP.
   - AssumeRole is refused to a subuser below `full` before the role's trust policy is read, whatever that
     policy allows: the role's session would hold no level.
   - A session token carries the level of the key that asked for it, and the check reads the token's, not
     the subuser's record. S38's specs hold no token, since phase 2 authenticates none: the change that
     does crosses each level with ListBuckets, CreateBucket and each operation above.

2. **Whether Squid stays supported.** The owner, 2026-12-26: "Squid compatibility is still a goal, at least for
   being able to upgrade from squid to tentacle but it might be dropped as part of phase 3 planning". So the
   upgrade from Squid to Tentacle is the least that stays.
3. **S3 answers in JSON for the Ceph dashboard.** It asks for them with `Accept: application/json`
   ([rest_client.py:347](https://github.com/ceph/ceph/blob/v19.2.7/src/pybind/mgr/dashboard/rest_client.py#L347),
   [rest_client.py:347](https://github.com/ceph/ceph/blob/v20.2.4/src/pybind/mgr/dashboard/rest_client.py#L347)),
   and rgw-go writes XML alone. Found on 2026-12-24: by reading, none of its bucket pages works against rgw-go
   (`docs/exclusions.md`, "Costs accepted, collected"). The work starts with a test against a real dashboard.
4. **`max_buckets`.** Whether a Tentacle release has taken main's swap of 0 and a negative value by then. rgw-go
   follows the release, and then the values stored under the old meaning need an answer, which main does not
   give (the owner's decisions, 2026-12-26).

## Deferred to phase 4

Work a phase 2 task leaves to phase 4. Phase 4's planning reads this list and turns each item
into a task.

1. **A CompleteMultipartUpload of an SSE-C upload takes its SSE-C names (WP-32).** WP-32
   answers 501 to a completion that sends any encryption name with a value, the SSE-C names
   included, so over the S3 API an SSE-C upload with a checksum type cannot be completed until
   phase 4, where radosgw and Amazon S3 complete it for the holder of its key. Phase 4, which
   serves SSE-C:
   - lets the SSE-C names through on the completion of an SSE-C upload. The SSE-S3 and SSE-KMS
     names keep their 501 (BC-26 item 5). On an upload without a crypt mode the SSE-C names
     keep it too, unless phase 4 shows that letting them through cannot let a valued SSE-C
     algorithm satisfy Tentacle's `Null` condition on
     `s3:x-amz-server-side-encryption-customer-algorithm` and complete an upload stored in the
     clear;
   - restores the WP-26 handler specs that WP-32 deleted or turned into 501 pins, as they stand
     in `internal/s3/completemultipart_crypt_test.go` at 5865b07:
     - "answers a Tentacle SSE-C upload's combined checksum to the holder of its key, as for
       any upload";
     - "echoes the key MD5 as the request sent it, white space the decode skips included";
     - "sends the key's headers on an error after the decision passed, as radosgw does", which
       WP-32 moved to an SSE-KMS upload; the SSE-C case returns beside it;
     - "answers the key holder's retry with the combined checksum and no SSE-C pair, as no
       radosgw echoes one there, on Tentacle";
     - "reads the last of a repeated SSE-C header, as radosgw's environment keeps it";
     - "completes an upload without a crypt mode whatever SSE-C headers the request sends,
       echoing none, on both releases", only if the first bullet lets those names through;
     - the SSE-C entries of the table "answers an SSE-C upload's completion as Amazon S3 does,
       echoing the key's headers on Tentacle" and of the retry table's "SSE-C, its own id,
       another key", back to the decision's own answers (200 with the echo, 400
       InvalidArgument, 400 InvalidRequest, 400 InvalidEncryptionAlgorithmError), and, in
       `internal/s3/emptyencryption_test.go`, the KMS key id sent empty beside the right SSE-C
       key;
   - accounts for the s3-tests that send SSE-C on a completion and are out under the
     `encryption` marker until then, among them test_encryption_sse_c_multipart_upload,
     test_encryption_sse_c_unaligned_multipart_upload and
     test_encryption_sse_c_multipart_bad_download.
2. **A write that names encryption in a query its signature does not cover, or that radosgw does
   not read, is still refused (BC-26, BC-32).** Phase 4, which encrypts SSE-C, keeps two refusals:
   - on SigV2, on the header route and presigned, a write whose query names encryption with a
     value. The signature does not cover it, so no setting and no condition key is taken from it,
     and ignoring it would store in the clear what it asked for. Phase 4 decides what SSE-C's
     names there answer in place of phase 2's 501;
   - on every route, a CreateMultipartUpload, CopyObject or POST object whose query names it, which
     radosgw ignores. BC-27a recorded that but for an anonymous CopyObject, which it has from
     radosgw's source.

   On SigV4 and for an anonymous requester, PutObject and UploadPart take SSE-C's settings from
   the query, as radosgw does.
3. **A CopyObject that sends SSE-C's names beside another encryption name (BC-26 item 4).** Phase 2
   answers it 501, as it does SSE-C on any write, and phase 4 decides what it gets. Over TLS a
   v20.2.4 radosgw answers 200 and encrypts the copy with the customer's key, though it refuses a
   PutObject of the same names 400. A v19.2.7 one stores the copy in the clear
   (`docs/exclusions.md`, "What radosgw answers without a key server").
