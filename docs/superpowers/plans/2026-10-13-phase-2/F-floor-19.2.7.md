# Phase 2 unit F: the Squid floor at v19.2.7

Threat model: F4 sits at the spec's authentication boundary and defends against a client
adversary: which headers a SigV4 signature must cover, the CVE-2026-54330 hardening. It gets
adversarial review (PP-14). Every other task defends against honest mistakes: a bucket instance
document that loses an object lock rule (F8, F9), an index write that meets a reshard (F7), a
stale ledger, pin or registry fact (F1 to F3, F10, F11). F21 to F26, numbered from the
authentication sweep of 2026-11-21, sit at the same boundary: what a signature covers of the
query, the admin API's arguments and the body. F27 defends an administrator's tools against
bytes a bucket's tagger chose. Each of the seven gets adversarial review. F28 and F29 bound what
a holder of an admin cap can make the gateway allocate, and get the standard review. F30 and
F31, numbered from the frontend sweep of 2026-11-28, sit at the frontend, the first code an
untrusted byte reaches: the requests net/http answers or frames before any rgw-go handler runs.
Both get adversarial review. F32 changes no behaviour and gets the standard review. F33, numbered
from the xml-policy fuzz run of 2026-11-28, changes how CreateBucket reads values a client sends,
and gets adversarial review. F34 and F35, from the rados-formats fuzz run of 2026-11-28, read
stored metadata a gateway or an admin writes, and get the standard review.

Source: `research/research-floor-19.2.7.md`, with
task ids F1 to F11 kept. rgw-go paths are at origin/main 0239625. Line numbers in
`docs/ceph-upstream-bugs.md` and `docs/exclusions.md` are at that commit too. Where this file
departs from the report, the drafting notes says why.

## Scope

The owner approved on 2026-10-13 moving the Squid floor of spec §3 ("Ceph floor Squid 19.2.6 or
Tentacle 20.2.4") from v19.2.6 to v19.2.7 ([CMakeLists.txt:3-4](https://github.com/ceph/ceph/blob/v19.2.7/CMakeLists.txt#L3-L4), the version commit
9ec952b9f96, tagged 2026-10-08). Tentacle stays at v20.2.4 ([CMakeLists.txt:3-4](https://github.com/ceph/ceph/blob/v20.2.4/CMakeLists.txt#L3-L4)).
v19.2.6 is an ancestor of v19.2.7, so the move adds only what the squid branch gained.
Compatibility is spec §8's rule: RADOS state in both directions, not radosgw's defects.

**F tasks are phase 1 maintenance.** All of them land before any phase 2 task, S1 to S3
included, and before spec §9's deferred benchmark run, so the benchmarks measure rgw-go and
radosgw at the v19.2.7 floor (index, "Before phase 2's tasks start").

| Item | Tasks |
|---|---|
| The spec's cluster floor and librados support policy at 19.2.7 | F1 |
| The registry's facts at v19.2.7, with three new entries | F2 |
| The exclusions' facts at v19.2.7 | F3 |
| SigV4: an unsigned Content-Type and x-amz-content-sha256 accepted, once shown safe | F4 |
| A re-sent CompleteMultipartUpload answers the stored ETag, driver and memstore | F5, F6 |
| A reshard guard that meets a missing shard re-reads the bucket and retries | F7 |
| `obj_lock` in the bucket instance JSON: the dump and decode, then the put | F8, F9 |
| The golden generator's image | F10 |
| Squid's cluster pin, and radosgw's Squid ledgers re-recorded at 19.2.7 | F11 |
| What a signature covers: the query SigV4 signs and dispatch reads, the keys and arguments SigV2 leaves out, the order of an admin query, the body under a Content-MD5 (the sweeps of 2026-11-21) | F21 to F26 |
| The admin API's output and bounds: a tag key in bucket stats, a new instance's shard count, the usage listing (the sweeps of 2026-11-21) | F27 to F29 |
| The frontend, before any handler: the reads net/http makes with no deadline and `OPTIONS *`, a request that names two framings, and the answers and rewrites that are recorded (the frontend sweep of 2026-11-28) | F30 to F32 |
| Values compared in ASCII, a FIFO log layout written as its type, and a legacy creation time past 2554 (the fuzz runs of 2026-11-28) | F33 to F35 |

Not in this unit:
- x-amz-expiration in v19.2.7's form is C2's and C8's (C-D7). The part lengths of an encrypted
  multipart object on transition are C11's. Both were amended in their units with this retag.
- The commits that change nothing rgw-go does: the GC enqueue repair f6877f01fe4, radosgw's
  outgoing signer (148e1d182a0, 7b8039bb2a8), copy_obj_data's accounted size 8001a4d4fd8,
  DeleteObjects' per-key error code 41984610868, the `rgw_gc_max_objs` startup flag 88c57354a9f,
  and the internals (report §2).
- Whether the registry's Squid-rule "rgw-go:" lines should still reproduce Squid under the
  2026-10-13 rule is the separate compatibility sweep.

## Decisions

The unit carries the owner's decisions P5 and FD-10. The unit's own decisions are FD-1 to FD-9.

| Id | Decision | Reason | Tasks |
|---|---|---|---|
| P5 (the owner, 2026-10-13) | Every v19.2.7 fix that v20.2.4 lacks applies on Tentacle too, each recorded as a Tentacle exclusion: the reshard guard's missing-shard retry (F7), `obj_lock` in the instance JSON (F8, F9), x-amz-expiration's current-version rule (C2, phase 2), and the SigV4 relaxation (F4). The SigV4 relaxation carries a precondition: F4 first shows that it does not reopen CVE-2026-54330 and quotes AWS's own rule. If either check fails, F4 keeps Tentacle's stricter check and records why, and the owner sees that outcome before the merge. | Each fix changes no RADOS state and removes a defect upstream has fixed (the report's Q1). The SigV4 relaxation loosens a check that came with the CVE-2026-54330 hardening and that a released Tentacle still enforces, so it is proved, not assumed. | F4, F7, F8, F9 |
| FD-1 | The F tasks land before phase 2 and before the deferred benchmark run (Scope). F8 and F9 land here too, not folded into the L unit as the report allowed. | The benchmarks then measure the v19.2.7 floor. A get from rgw-go and a put into a v19.2.7 radosgw resets a rule as soon as the floor moves, so the JSON cannot wait for phase 2. | all |
| FD-2 | F2 and F3 make every fact edit in the registry and the exclusions and land first. After them each behaviour task edits only its own entry's "rgw-go:" line and exclusion bullet. | Both files are hot (PP-5) and shared with rgw-rs; facts true of v19.2.7 whatever rgw-go does belong in one review each. | F2 to F9 |
| FD-3 | The pin bump and the Squid re-record are one PR (F11). | hack/parity counts a baseline entry only when its `ceph_version` is the candidate's (hack/parity/main.go:194-205), and CI passes no `--allow-meta-drift` (Makefile:243, :257). The moment the cluster runs 19.2.7 every Squid entry reads stale. | F11 |
| FD-4 | F4 adds no release to `auth.Config`: under P5 the signed-header rule is the same on both releases. Only if F4's precondition ends with the releases split does `auth.Config` gain `Release denc.Release`, as `authz.Config` carries it (internal/authz/config.go:20), with `DefaultConfig` and `ConfigFrom` taking the release so no caller gets the relaxed rule by default. | `auth.Config` has no release today (internal/auth/config.go:13-38); a seam nobody needs is not added. | F4 |
| FD-5 | F4's three s3-tests go into both known-differences files. On Tentacle they stay, under F4's exclusion. On Squid they are transitional: their comment names the two registry entries, not an exclusion, since rgw-go then matches the floor and the difference is with a v19.2.6 ledger that F11 retires and removes them from. | A known difference that agrees fails as stale (hack/parity/main.go:207-218), so each line lands with the change that makes it differ. | F4, F11 |
| FD-6 | The reshard retry goes further than radosgw's: it re-reads the instance from RADOS, and retries only when the re-read names another shard object. The same shard returns at once. | v19.2.7 retries blindly up to ten times, and its re-read can meet a cache the reshard's notify has not reached. | F7 |
| FD-7 | F8 builds the typed RGWObjectLock in `internal/meta/objectlock.go` under the names L1 gives it (L-D5), so L1 consumes it instead of creating it. `BucketInfo.ObjLock` stays a RawStruct. | One owner for one type; L-D5 keeps the lock out of the hot `bucket_info.go`, which F8 edits only for the dump. | F8, L1 |
| FD-8 | A bucket instance put without `obj_lock` keeps the stored configuration, where v19.2.7 resets it to RGWObjectLock(). | The compatibility rule: prevent corruption of shared data even where radosgw allows it. The reset drops a WORM bucket's default retention. Exclusion. | F9 |
| FD-9 | F5 adds an s3-test for a re-sent completion's ETag to jhoblitt/ceph's `rgw-go-s3tests` branch; the pin bump is its own change. F7, F8 and F9 add none. | The index's s3-tests rule. No s3-test can make a reshard land between a request's read and its prepare, and the metadata API is not S3. | F5 |
| FD-10 (the owner's, 2026-12-23) | SigV2 requests are served as radosgw serves them, on both routes: one whose signature leaves out the query key that chooses its op (F22), or the arguments of an admin request (F23), is not refused. The registry and `docs/differences.md` say that rgw-go reproduces the weakness. | The Ceph dashboard signs its S3 and admin calls with SigV2 and names such keys ([awsauth.py:43-82](https://github.com/ceph/ceph/blob/v19.2.7/src/pybind/mgr/dashboard/awsauth.py#L43-L82), [awsauth.py:43-82](https://github.com/ceph/ceph/blob/v20.2.4/src/pybind/mgr/dashboard/awsauth.py#L43-L82)). No fix makes SigV2 cover what it leaves out without refusing a client that signs as the dashboard does. Trackers [#23182](https://tracker.ceph.com/issues/23182) and [#82418](https://tracker.ceph.com/issues/82418) stay open on rgw-go. | F22, F23 |

## Seams

**Consumed**
- hack/parity's ledgers: `record`, `diff`, `check`, the stale-baseline rule and the stale
  known-difference rule (FD-3, FD-5).
- Phase 1's `indexOp.guardReshard`, `blockWhileResharding` and `refreshIndexOp`
  (internal/driver/indexop.go:221-321) (F7).
- Phase 1's `meta.BucketInfo`, its `MarshalJSON` (internal/meta/bucket_info.go:326-385) and
  `UnmarshalJSON` (internal/meta/bucket_json.go:92-160) (F8); `keepInstance` and `newInstance`
  (internal/driver/metadata.go:580-630) (F9).
- Phase 1's `canonicalHeadersV4` (internal/auth/sigv4.go:278-327) and `auth.Config` (F4).

**Produced**

| Seam | Task | Consumers |
|---|---|---|
| Only on FD-4's fallback: `auth.Config.Release denc.Release`; `func DefaultConfig(r denc.Release) Config`; `func ConfigFrom(o *cephconf.Options, dnsNames []string, r denc.Release) (Config, error)` | F4 | `internal/cli/serve.go` (from `store.Release()`), every auth spec |
| `indexOp.guardReshard` retrying a missing shard, for every index call | F7 | V5a and V5b (the OLH ops) |
| `type DefaultRetention struct{ Mode string; Days, Years int32 }`, `type ObjectLockRule struct{ DefaultRetention DefaultRetention }`, `type ObjectLock struct{ Enabled bool; Rule *ObjectLockRule }` in `internal/meta/objectlock.go` | F8 | F9, L1 (which then adds only its XML and evaluation) |
| `func (b *BucketInfo) ObjectLock() (ObjectLock, error)`, `func (b *BucketInfo) SetObjectLock(ObjectLock)` | F8 | F9, L1, L2 |
| `BucketInfo.UnmarshalJSON` leaves `ObjLock` nil exactly when the document carries no `obj_lock` under the flag | F8 | F9 |
| Squid's s3-tests and admin ledgers at `ceph_version` 19.2.7 | F11 | every phase 2 recording task |

## Hot files

| File | Tasks | Rule |
|---|---|---|
| `docs/ceph-upstream-bugs.md` | F2, F4, F5, F6, F7, F8, F9 | F2 edits every fact, and each later task only its entry's "rgw-go:" paragraph (FD-2). Shared with rgw-rs. |
| `docs/differences.md` | F3, F4, F7, F8, F9 | F3 edits every fact, and each later task only its own bullet. Announced to the rgw-rs session. |
| `test/s3tests/known-differences-squid.txt` | F3 (comments, if a heading changes), F4, F11 | F4 adds three lines; F11 removes them with the eight condition lines. |
| `test/s3tests/known-differences-tentacle.txt` | F4 | single owner here; F4's three lines stay. |
| `test/integration/write_test.go` | F7 (:403-412), F11 (:273-291) | separate hunks. |
| `internal/meta/objectlock.go` | F8, then L1 | F8 adds the lock types, and L1 adds to them. |
| `internal/meta/bucket_info.go`, `bucket_json.go` | F8 | single owner. |
| `internal/driver/metadata.go` | F9 | single owner here. |

## Tasks

### Task F1: docs, the spec's Squid floor is v19.2.7

- **Layer:** docs. **Cluster:** no.
- **Files:** modify docs/superpowers/specs/2026-09-25-rgw-go-design.md §3 (:57-59) and §12
  (:501-512); docs/cgo-limitations.md:553-554.
- **Behaviour:**
  1. §3's floor reads "Squid 19.2.7 or Tentacle 20.2.4", and "runs 19.2.7 or later on Squid"
     ([CMakeLists.txt:3-4](https://github.com/ceph/ceph/blob/v19.2.7/CMakeLists.txt#L3-L4)).
  2. §12's support policy reads "librados 19.2.7 or later on Squid". It keeps the technical
     fact that does not move: AES256KRB5 keys parse from librados 19.2.6 and 20.2.4. "The cluster
     floor in section 3 is the same releases" stays true.
  3. docs/cgo-limitations.md's support-policy line changes the same way; its benchmark table
     (:44-46) is a record and stays.
  4. Unchanged, by decision: `libradosFloors` (internal/radosclient/goceph/libversion.go:45-50)
     and its message (:87-88) are the AES256KRB5 parse floor, a capability; rgw-go enforces no
     support floor at run time. docs/porting-process.md:50 and :62 record phase 1's history.
- **Specs:** none; the s3-tests check skips docs.
- **Exclusions and registry:** none.
- **PR:** its own. **Brief:** about 40 lines.

### Task F2: docs, the registry at v19.2.7

- **Layer:** docs. **Cluster:** no.
- **Files:** modify docs/ceph-upstream-bugs.md.
- **Behaviour** (report §4; every fact cites v19.2.7 in the checked form):
  1. **Fixed in v19.2.7**, the Kind, Evidence, Releases and Upstream lines:
     - "radosgw 19.2.6 and 20.2.4 reject a SigV4 request whose Content-Type is unsigned" (:927,
       index :41): fixed by eb63ba5d7de (squid ceph/ceph#71296, merge 18d35e32770); Tentacle
       unfixed through v20.2.4, the tentacle branch carries it. The title stays true.
     - "Squid's PUT refuses a quoted If-Match ..." (:6321): the quoted rejection and the 412 on a
       missing key are fixed by ce98cebb815; the prefix comparison is unfixed at both floors;
       ceph/ceph#65932 is first tagged in v19.2.7.
     - "Squid's write conditions fail an If-None-Match ETag on a missing key ..." (:6390):
       Releases v19.2.6 only.
     - "Squid answers a re-sent CompleteMultipartUpload ... with an empty ETag" (:9103): fixed by
       4b567265365.
     - "radosgw fails a write whose bucket was resharded since the request read it" (:11770,
       index :257): fixed by 596eaf34725 (squid ceph/ceph#70498; main e34067f8cea through
       ceph/ceph#66553, first tagged in v21.0.0; tentacle 183829b915c, in no tag); Releases
       v19.2.6 and v20.2.4; Upstream no longer "pending".
     - "radosgw's bucket instance metadata put drops the bucket's object lock rule" (:11384): it
       already says fixed in v19.2.7. Add the residual: v19.2.7 still resets the rule for a
       document without `obj_lock`, since a missing member decodes as `T()`
       ([ceph_json.h:334-346](https://github.com/ceph/ceph/blob/v19.2.7/src/common/ceph_json.h#L334-L346)).
     - "radosgw faults on a zero rgw_gc_max_objs ..." (:550): the runtime-change crash is kept
       from happening by the `startup` flag at both floors
       ([rgw.yaml.in:1713-1714](https://github.com/ceph/ceph/blob/v19.2.7/src/common/options/rgw.yaml.in#L1713-L1714),
       [rgw.yaml.in:1795-1796](https://github.com/ceph/ceph/blob/v20.2.4/src/common/options/rgw.yaml.in#L1795-L1796)). #75958 is not asserted closed.
  2. **Carried by v19.2.7 too**, retitled away from "Tentacle's", with their index rows and the
     anchors `docs/differences.md` and the known-differences comments use:
     - "Tentacle's DeleteObject removes the head without checking its write tag" (:7067):
       Releases v19.2.7, v20.2.4 and main
       ([rgw_rados.cc:6049-6057](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/driver/rados/rgw_rados.cc#L6049-L6057)).
     - "Tentacle's DeleteObjects asks for MFA for the keys that need none ..." (:8557, index
       :192): Releases v19.2.7 and v20.2.1 to v20.2.4 ([rgw_op.cc:7067-7081](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_op.cc#L7067-L7081),
       [rgw_op.cc:7969-7983](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_op.cc#L7969-L7983)); drop "No v19.2.x tag contains ce98cebb815".
     - "Tentacle fails an UploadPart that sends If-None-Match: * ..." (:7231): Releases v20.2.4;
       v19.2.7 still ignores the conditions.
  3. **The nine entries v19.2.7 still carries** gain v19.2.7 in their Releases lines (report §2,
     "Registry entries v19.2.7 still carries"; their code is unchanged between the tags).
  4. **New entries**, each unreproduced and derived from the source:
     - "radosgw 19.2.6 and 20.2.4 reject a SigV4 request whose x-amz-content-sha256 is
       unsigned": S3-correctness, fails closed; fixed in v19.2.7 by 1db3ab3b185
       ([rgw_auth_s3.cc:788-842](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_auth_s3.cc#L788-L842), [rgw_auth_s3.cc:765-797](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_auth_s3.cc#L765-L797));
       trackers #79803 and #79873; ceph/ceph#71292 (main) and ceph/ceph#71360 (squid);
       the tentacle branch carries it too, through ceph/ceph#71364 (merge 7e2e2072822, a1dd71be880), in no Tentacle tag yet.
     - "radosgw's x-amz-expiration reports a NoncurrentVersionExpiration rule": S3-correctness;
       v19.2.6 and v20.2.4 ([rgw_lc.cc:2913-2928](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_lc.cc#L2913-L2928)); fixed in v19.2.7 by
       4dac1850993 ([rgw_lc.cc:2750-2888](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_lc.cc#L2750-L2888)); tentacle
       30daa120099; tracker #77564.
     - "Squid's lifecycle transition of an encrypted multipart object drops its part lengths":
       data corruption, the object cannot be decrypted; v19.2.6, v20.2.0 and v20.2.1; fixed in
       v19.2.7 by b9b65194f64
       ([rgw_rados.cc:5155-5182](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/driver/rados/rgw_rados.cc#L5155-L5182)) and
       in v20.2.2; tracker #23264.
     - The fourth, "Squid's DeleteObjects reports another key's result" (41984610868, tracker
       #76960), waits for F11 and is added only if the re-record shows a flip it explains.
  5. "rgw-go:" lines are left to F4 to F9, each of which owns its entry's.
- **Specs:** citecheck over the file with 0 failures; a grep for every changed title in
  `docs/differences.md`, the known-differences files and the registry index.
- **Exclusions and registry:** this task is the registry's facts.
- **PR:** its own; shared with the rgw-rs session. **Brief:** about 120 lines.

### Task F3: docs, the exclusions at v19.2.7

- **Layer:** docs. **Cluster:** no.
- **Files:** modify docs/differences.md; `test/s3tests/known-differences-squid.txt`'s comments
  only if a heading they name changes.
- **Behaviour** (report §4's rows marked F3; no rgw-go behaviour changes):
  1. "Write conditions are Tentacle's on Squid too" (:4225-4256) shrinks to its
     CompleteMultipartUpload bullet, a Squid difference against v19.2.7, which still reads
     neither condition
     ([rgw_rest_s3.cc:4094-4104](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_rest_s3.cc#L4094-L4104);
     Tentacle's takes both, [rgw_rest_s3.cc:4565](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_rest_s3.cc#L4565)).
     Its "merged after v19.2.6" becomes "first tagged in v19.2.7". The heading stays, since
     `known-differences-squid.txt` names it, or both change together.
  2. "Delete conditions are Tentacle's, and a delete is guarded, on both releases"
     (:4257-4296) loses its two Squid-zone bullets: v19.2.7 checks the conditions as v20.2.4
     does ([rgw_rest_s3.cc:3435-3483](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_rest_s3.cc#L3435-L3483),
     [rgw_rest_s3.cc:3685-3733](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_rest_s3.cc#L3685-L3733)). Its
     guard bullet covers both releases: both remove a replaced head unguarded.
  3. "Deletes that need MFA are refused" (:3610-3627): the inverted DeleteObjects check is on
     Squid 19.2.7 zones too.
  4. "UploadPart ignores If-Match and If-None-Match" (:4673): its Squid side is v19.2.7, which
     still passes none.
  5. "The metadata sections write only what keeps a user or bucket whole" (:1548-1559): "which
     neither release's JSON carries" becomes v19.2.7's form, with `obj_lock` in the document
     ([rgw_common.cc:2542-2544](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_common.cc#L2542-L2544)). F8 and F9 then edit the same bullet for
     rgw-go's side.
  6. The anchors follow F2's retitles.
- **Specs:** none; a grep that every heading `known-differences-*.txt` names still exists.
- **Exclusions and registry:** this task is the exclusions' facts.
- **PR:** its own; announced to the rgw-rs session. **Brief:** about 90 lines.

### Task F4: auth, an unsigned Content-Type and x-amz-content-sha256, once shown safe

- **Layer:** auth. **Cluster:** no.
- **Files:** modify internal/auth/sigv4.go (`canonicalHeadersV4`), the `Insecure` comment in
  internal/auth/config.go (:25-29), the auth specs and vectors under internal/auth/testdata/v4/,
  both `test/s3tests/known-differences-*.txt`, the new exclusion, and the two registry entries'
  "rgw-go:" lines. On FD-4's fallback only: internal/auth/config.go's release,
  internal/cli/serve.go (one argument) and the test callers of `DefaultConfig`.
- **Consumes:** phase 1's verifier. **Produces:** the relaxed rule; FD-4's seam only on its
  fallback.
- **Behaviour:**
  1. **Precondition, the task's first step** (the owner, 2026-10-13, P5). Nothing else in the
     task starts until the task's notes hold all three:
     - (a) **The attack.** Read v20.2.4's CVE-2026-54330 hardening: 683fad73231, "rgw: Follow
       guidelines when verifying SigV4 signatures" (squid d8ba9d0cb06), and its companion
       3138362dbca, which adds `rgw_sigv4_insecure`, both merged into tentacle by 5978c866d4a
       from the advisory branch ceph-ghsa-rmjq-ffrm-j6vj. The check they add is
       [rgw_auth_s3.cc:765-797](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_auth_s3.cc#L765-L797). State the attack that requiring a signed
       Content-Type and a signed x-amz-content-sha256 closes, citing the commit and the code.
       Upstream's own reading is that the escalation comes from unsigned `x-amz-*` headers,
       which v19.2.7 still refuses ([rgw_auth_s3.cc:816-817](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_auth_s3.cc#L816-L817)); the task
       verifies that reading against the advisory and the commits, and does not assume it.
     - (b) **rgw-go stays safe without the two requirements.** Show from rgw-go's code that
       whatever (a) found the CVE needs still holds. At least: the payload hash the body is held
       to is the one the signature covers, since `authDataV4` takes it once from
       `expectedPayloadHash` and uses it both as the canonical request's HashedPayload and for
       the body check (internal/auth/sigv4.go:423-429, internal/auth/payload.go:56), as radosgw
       does ([rgw_auth_s3.h:638-660](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_auth_s3.h#L638-L660),
       [rgw_auth_s3.h:641-664](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_auth_s3.h#L641-L664), used at
       [rgw_rest_s3.cc:5858](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_rest_s3.cc#L5858)); and every other `x-amz-*` header is still
       refused unsigned.
     - (c) **AWS's rule.** Read and quote, from AWS's documentation and not from memory, its
       SigV4 rule on which headers must be signed, with the URL. Both upstream commits name the
       page, `https://docs.aws.amazon.com/IAM/latest/UserGuide/reference_sigv-create-signed-request.html`
       ([rgw_auth_s3.cc:789](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_auth_s3.cc#L789)), and v19.2.7's comment records that the page
       contradicts itself on Content-Type ([rgw_auth_s3.cc:797-815](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_auth_s3.cc#L797-L815)), so the
       quotation gives every passage on Content-Type, `x-amz-*` headers and
       x-amz-content-sha256. Where the passages disagree, the record adds behavioural
       evidence: whether the AWS SDKs' own signers (botocore's and the Go SDK's, each cited at a
       release) sign the two headers, and what AWS S3 itself accepts. (c) is evidence for the
       owner. It does not decide the outcome.
     - (d) **If (a) and (b) show the relaxation reopens the attack,** the task keeps Tentacle's stricter check, v20.2.4's, and
       records why in its notes, the registry entries and, for any release where rgw-go then
       differs from its floor, an exclusion. Whether Squid then follows v19.2.7, which needs
       FD-4's release seam, or keeps the stricter check too is part of what the owner sees. The
       owner sees that outcome before the merge.
  2. **The rule, on both releases** (P5): v19.2.7's `get_v4_canonical_headers`
     ([rgw_auth_s3.cc:788-842](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_auth_s3.cc#L788-L842)). Unless `rgw_sigv4_insecure`, `host` and every
     `x-amz-*` header the request carries must be signed, except `x-amz-content-sha256`; a
     present Content-Type need not be. Every refusal is still AccessDenied.
  3. **Tentacle differs:** v20.2.4 also refuses an unsigned Content-Type and an unsigned
     x-amz-content-sha256 ([rgw_auth_s3.cc:765-797](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_auth_s3.cc#L765-L797)). rgw-go accepts them on
     Tentacle too, as an exclusion (P5). The tentacle branch carries both fixes
     through ceph/ceph#71364 (merge 7e2e2072822: a25fdb5267c and a1dd71be880), in no Tentacle tag yet.
  4. Both the header route and the presigned route take the rule, and so does the boto2
     fallback's second canonicalization.
- **Specs:**
  - **The precondition gate,** first and on its own: the task's notes hold (a), (b) and (c),
    each cited; the reviewer judges them before any other part of the PR, and the PR does not
    merge without them, or, on (d), without the owner having seen the outcome;
  - an unsigned `x-amz-content-sha256`, header-signed and presigned, is accepted, and a body or
    a header value that differs from the payload hash the signature covers is refused, which
    pins (b);
  - an unsigned Content-Type beside an unsigned `x-amz-acl` is refused (upstream's invariant,
    [test_rgw_auth_sigv4.cc:219](https://github.com/ceph/ceph/blob/v19.2.7/src/test/rgw/test_rgw_auth_sigv4.cc#L219)), and any other unsigned `x-amz-*`
    header is refused;
  - the vector `unsigned-content-type-rejected` becomes `unsigned-content-type-accepted`, with
    its canonical request; a presigned request with an unsigned Content-Type is accepted;
  - `unsigned-x-amz-header-rejected`, `unsigned-host-rejected` and
    `insecure-allows-unsigned-x-amz` keep their outcomes;
  - on (d) only: the vectors run under the release each names, and the stricter release keeps
    today's refusals.
- **s3-tests:** test_sigv4_contenttype_unsigned, test_sigv4_presigned_contenttype_unsigned and
  test_sigv4_without_signed_content_sha256 now pass on rgw-go on both releases (FD-5):
  - `known-differences-tentacle.txt` gains the three, under the new exclusion, since v20.2.4's
    radosgw fails them;
  - `known-differences-squid.txt` gains them until F11, since the v19.2.6 ledger records
    radosgw failing them.
- **Exclusions and registry:** a new exclusion, "SigV4 accepts an unsigned Content-Type and
  x-amz-content-sha256 on Tentacle too", citing the precondition's findings. The "rgw-go:"
  lines of F2's two SigV4 entries: accepted on both releases, as v19.2.7 does.
- **PR:** its own. **Brief:** about 170 lines. Adversarial review: the authentication boundary
  (threat model), with the precondition gate checked first.

### Task F5: driver, a re-sent completion answers the stored ETag on both releases

- **Layer:** driver. **Cluster:** no.
- **Files:** modify internal/driver/mp_complete.go (:286-293) and
  internal/driver/mp_complete_test.go (:461-478); the registry entry's "rgw-go:" line; the
  s3-test on the `rgw-go-s3tests` branch (FD-9).
- **Behaviour:**
  1. `check_previously_completed` sets `etag = oetag` at both floors
     ([rgw_op.cc:6584](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_op.cc#L6584), [rgw_op.cc:7472](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_op.cc#L7472)), so a retried
     completion of a finished upload answers the object's ETag. The release split goes.
  2. Size, mtime, the epoch and the unknown-id path are unchanged.
- **Specs:** the spec at mp_complete_test.go:461 expects the stored ETag on Squid and Tentacle
  alike.
- **s3-tests:** a new test on jhoblitt/ceph's `rgw-go-s3tests` branch: complete an upload, send
  the same CompleteMultipartUpload again, and expect 200 with the object's ETag. It enters the
  ledgers at a later pin bump; F11 does not move the pin.
- **Exclusions and registry:** none; the entry's "rgw-go:" line says rgw-go answers the stored
  ETag on both, as both floors do.
- **PR:** shared with F6, the same behaviour; two commits. **Brief:** about 50 lines.

### Task F6: memstore, the same for the in-memory store

- **Layer:** memstore. **Cluster:** no.
- **Files:** modify internal/memstore/multipart.go (`previouslyCompleted`, :245-272, and its
  comment) and its spec (:347); internal/s3/multipart_test.go:889-913, whose Squid entry
  expects "".
- **Behaviour:** as F5. `previouslyCompleted` keeps the stored ETag below Tentacle too.
- **Specs:** both table entries expect the stored ETag; the memstore spec at :347 likewise.
- **Exclusions and registry:** none beyond F5's line.
- **PR:** with F5. **Brief:** about 35 lines.

### Task F7: driver, a reshard guard that meets a missing shard re-reads the bucket and retries

- **Layer:** driver. **Cluster:** no; its integration spec runs in the nightly workflow and in
  F11's cluster run.
- **Files:** modify internal/driver/indexop.go (`guardReshard`, :221-252, and
  `refreshIndexOp`), internal/driver/indexop_test.go, test/integration/write_test.go:403-412,
  and the registry and exclusions paragraphs for this behaviour.
- **Consumes:** phase 1's `refreshIndexOp`. **Produces:** the retry, for every index call.
- **Behaviour:**
  1. **v19.2.7's guards** retry an `-ENOENT` within NUM_RESHARD_RETRIES, ten
     ([rgw_rados.cc:7225-7230](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/driver/rados/rgw_rados.cc#L7225-L7230), the bound at
     [rgw_rados.cc:7216](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/driver/rados/rgw_rados.cc#L7216); `RGWRados::guard_reshard` at
     [rgw_rados.cc:7929-7933](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/driver/rados/rgw_rados.cc#L7929-L7933)). The retry re-reads the bucket:
     `init_bs` passes the target's bucket info
     ([rgw_rados.h:947-955](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/driver/rados/rgw_rados.h#L947-L955)), and that `BucketShard::init`
     overload reads the instance into it
     ([rgw_rados.cc:2804-2830](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/driver/rados/rgw_rados.cc#L2804-L2830)). **v20.2.4 differs:** its guard
     breaks on any answer but busy-resharding
     ([rgw_rados.cc:7888-7891](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/driver/rados/rgw_rados.cc#L7888-L7891)).
  2. **rgw-go:** an index call answering ErrNotFound calls `refreshIndexOp`, which reads the
     instance from RADOS (FD-6). When the re-read instance puts the key on another shard object,
     the call is retried on it, within the same ten calls that busy-resharding retries count.
     When it names the same shard object, the ErrNotFound is returned at once: a write that
     meets it answers 404 NoSuchKey, as now.
  3. A bucket removed meanwhile answers 404 NoSuchKey, as `refreshIndexOp` already maps it.
  4. **Who takes it:** the prepare ([rgw_rados.cc:7289-7291](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/driver/rados/rgw_rados.cc#L7289-L7291)), the
     cancel ([rgw_rados.cc:7395-7397](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/driver/rados/rgw_rados.cc#L7395-L7397)) and the completion
     manager's retry ([rgw_rados.cc:905](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/driver/rados/rgw_rados.cc#L905)), and phase 2's OLH ops
     ([rgw_rados.cc:8153](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/driver/rados/rgw_rados.cc#L8153),
     [rgw_rados.cc:8207](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/driver/rados/rgw_rados.cc#L8207)), which V5 puts on `guardReshard`.
  5. **On Tentacle too** (P5), as an exclusion against v20.2.4's 404.
- **Specs** (fakerados; a BeforeWrite hook on the old shard commits a reshard):
  - a prepare whose shard a committed reshard removed lands on the new shard, and the write
    succeeds;
  - a completion retry does the same;
  - ENOENT with the same layout returns ErrNotFound after one call;
  - a bucket deleted before the retry answers NoSuchKey;
  - busy-resharding and ENOENT retries share the ten-call bound;
  - write_test.go:403-412 expects no stale-shard failure, with its tolerance and re-send
    removed.
- **Exclusions and registry:** "Dynamic resharding worker" (docs/exclusions.md:262-318) gains
  the missing-shard retry, a Tentacle difference from v20.2.4 (P5). The registry entry's
  "rgw-go:" line: no longer reproduced, on either release.
- **PR:** its own. **Brief:** about 140 lines.

### Task F8: meta, RGWObjectLock typed, and the bucket instance JSON carries obj_lock

- **Layer:** meta. **Cluster:** no.
- **Files:** modify internal/meta/objectlock.go (the lock types, FD-7),
  internal/meta/bucket_info.go (`MarshalJSON`, :326-385), internal/meta/bucket_json.go
  (`UnmarshalJSON`), and their specs; the exclusions bullet for the Tentacle difference.
- **Produces:** the lock types, `ObjectLock()`, `SetObjectLock()`, and `UnmarshalJSON`'s
  presence rule (Seams).
- **Behaviour:**
  1. **The encoding:** RGWObjectLock is `ENCODE_START(1, 1)` of `enabled`, `rule_exist` and,
     when the rule exists, ObjectLockRule wrapping DefaultRetention (`mode`, `days`, `years`),
     each `ENCODE_START(1, 1)` ([rgw_object_lock.h:34-40](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_object_lock.h#L34-L40),
     [rgw_object_lock.h:127-135](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_object_lock.h#L127-L135); the same at
     [rgw_object_lock.h:33-39](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_object_lock.h#L33-L39), [rgw_object_lock.h:123-131](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_object_lock.h#L123-L131)).
  2. **`ObjectLock()`** decodes `ObjLock` when the flags carry BUCKET_OBJ_LOCK_ENABLED: nil is
     RGWObjectLock's default, enabled with no rule; without the flag it is the disabled zero
     value. **`SetObjectLock`** encodes into `ObjLock` and leaves the flags to the caller. An
     `ObjLock` nobody sets keeps its bytes, so a stored rule re-encodes exactly.
  3. **The dump:** with the flag, `obj_lock` follows `sync_policy`
     ([rgw_common.cc:2538-2544](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_common.cc#L2538-L2544)), in v19.2.7's form:
     `enabled` only when true, then `rule_exist`, then `rule` when it exists, holding
     `defaultRetention` with `mode` and `days` when positive, else `years`
     ([rgw_object_lock.cc:93-101](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_object_lock.cc#L93-L101),
     [rgw_object_lock.cc:56-58](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_object_lock.cc#L56-L58),
     [rgw_object_lock.cc:26-33](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_object_lock.cc#L26-L33)). An `ObjLock` that
     does not decode fails `MarshalJSON` with its error.
  4. **The decode:** `obj_lock` is read only under the document's flag
     ([rgw_common.cc:2588-2590](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_common.cc#L2588-L2590)), by v19.2.7's decoders
     ([rgw_object_lock.cc:65-71](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_object_lock.cc#L65-L71),
     [rgw_object_lock.cc:44-46](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_object_lock.cc#L44-L46),
     [rgw_object_lock.cc:8-12](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_object_lock.cc#L8-L12)): `rule` only when
     `rule_exist`, and a missing member reads as its zero value, as `T()`
     ([ceph_json.h:334-346](https://github.com/ceph/ceph/blob/v19.2.7/src/common/ceph_json.h#L334-L346)). A present `obj_lock` sets `ObjLock` to its
     encoding, the default included; an absent one leaves it nil, which F9 reads.
  5. **v20.2.4 differs:** its dump and decode carry no `obj_lock`
     ([rgw_common.cc:2577-2604](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_common.cc#L2577-L2604),
     [rgw_common.cc:2606-2647](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_common.cc#L2606-L2647)), and its
     RGWObjectLock dump keeps the old form ([rgw_object_lock.cc:77](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_object_lock.cc#L77)).
     rgw-go writes and reads v19.2.7's form on Tentacle too (P5): a v20.2.4 radosgw ignores
     the key.
  6. Nothing changes a put yet: `keepInstance` and `newInstance` still overwrite `ObjLock`
     until F9.
- **Specs:**
  - round trips, byte-identical, of the default, a GOVERNANCE days rule and a COMPLIANCE years
    rule;
  - `ObjectLock()` without the flag, with the flag and nil, and with a rule;
  - the dump with and without the flag, against expected JSON built by hand from the v19.2.7
    functions above, since no corpus instance has the flag;
  - the decode with `obj_lock` absent (nil), present as the default (non-nil), present with a
    rule, and present without the flag (ignored);
  - the corpus goldens unchanged.
- **Exclusions and registry:** a new bullet, "The bucket instance document carries `obj_lock` on
  Tentacle too" (P5); the registry entry's "rgw-go:" line names the JSON form.
- **PR:** its own. **Brief:** about 130 lines.

### Task F9: driver, a bucket instance put takes a document's obj_lock

- **Layer:** driver. **Cluster:** no.
- **Files:** modify internal/driver/metadata.go (`keepInstance` :582-605, `newInstance`
  :609-630) and its specs; the memstore's metadata put where it mirrors the driver's; the
  exclusions bullet and the registry's "rgw-go:" line.
- **Consumes:** F8's presence rule and `SetObjectLock`.
- **Behaviour:**
  1. With BUCKET_OBJ_LOCK_ENABLED set and an `obj_lock` in the document, the document's
     configuration is stored, for a new instance and an existing one, as v19.2.7's decode
     yields it ([rgw_common.cc:2588-2590](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_common.cc#L2588-L2590)) and its put stores the decoded
     instance whole
     ([rgw_bucket.cc:2866-2887](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/driver/rados/rgw_bucket.cc#L2866-L2887)).
  2. With no `obj_lock`, an existing instance keeps its stored configuration, where v19.2.7
     resets it to RGWObjectLock() ([ceph_json.h:334-346](https://github.com/ceph/ceph/blob/v19.2.7/src/common/ceph_json.h#L334-L346)) (FD-8). A new
     instance gets the default, as now.
  3. The refusal to turn object lock off stays.
  4. **v20.2.4 differs:** it never reads `obj_lock`, so its put always drops the rule (the
     registry's #71157). rgw-go takes the document's on Tentacle too (P5).
- **Specs:** a put with a changed rule stores it; a put without `obj_lock` over a ruled
  instance keeps the rule; a new instance with a rule; the refusal unchanged; the memstore
  likewise where it mirrors.
- **Exclusions and registry:** "The metadata sections write only what keeps a user or bucket
  whole" (:1548-1559): the document's `obj_lock` when present, the stored one when absent, a
  difference from both floors. The registry entry's "rgw-go:" line follows.
- **PR:** its own. **Brief:** about 90 lines.

### Task F10: hack/goldens, v19.2.7's ceph-dencoder by default

- **Layer:** hack. **Cluster:** no; it needs podman and the image.
- **Files:** modify hack/goldens/gen.sh (:5, :15).
- **Behaviour:**
  1. The default image becomes `quay.io/ceph/ceph:v19.2.7`.
  2. A regeneration over hack/goldens/types.txt changes no golden. No encoding changed between
     the tags; the only dump change, RGWBucketInfo's `obj_lock`, needs BUCKET_OBJ_LOCK_ENABLED,
     which no corpus instance has (flags 0, 1 and 2); RGWObjectLock is not in types.txt.
- **Specs:** `git diff --exit-code` over the testdata/goldens trees after `hack/goldens/gen.sh`.
  A diff stops the task: it is a finding against the report.
- **Exclusions and registry:** none.
- **PR:** its own. **Brief:** about 25 lines.

### Task F11: ops and parity, Squid's pin bumped and radosgw's Squid ledgers re-recorded

- **Layer:** ops and parity records. **Cluster:** yes, Squid, one at a time.
- **Files:**
  - the pin: hack/rooket/squid/values/rook-ceph-cluster.yaml:5 (`tag: v19.2.7`, the one home of
    Squid's image), .goreleaser.yaml:13 (`SQUID_CEPH_TAG`), the comment at
    .github/actions/rooket-cluster/action.yml:48-50, the help example at Makefile:219,
    hack/rooket/README.md:11;
  - the fixture: test/integration/write_test.go:273-291;
  - the records: test/s3tests/baseline/squid.json, test/admin/baseline/squid.json,
    test/s3tests/known-differences-squid.txt.
- **Behaviour:**
  1. **First,** check that `quay.io/ceph/ceph:v19.2.7` is published; the sandbox could not
     reach quay.io, so the report leaves it unverified. hack/rooket/lib.sh needs no change: it
     derives the version from the tag (hack/rooket/lib.sh:61-69).
  2. `make cluster-up RELEASE=squid`, `make populate`, `make gate RELEASE=squid`, `make
     rgw-go-up`.
  3. **Record both ledgers in full** at `ceph_version` 19.2.7, `make s3tests-record
     RELEASE=squid` and `make admin-record RELEASE=squid`, appended, editing no entry. A
     version bump records every test again; neither is a subset record.
  4. **Each changed outcome** carries a REASONS line naming its v19.2.7 commit: ce98cebb815 for
     the eight condition tests, eb63ba5d7de and 1db3ab3b185 for the three SigV4 tests. Any
     other flip is investigated before it is reasoned; an unexplained one stops the task. A
     flip that 41984610868 explains gets F2's conditional registry entry in a follow-up docs PR.
  5. **known-differences-squid.txt** loses the eight condition lines and F4's three SigV4
     lines. It keeps test_multipart_put_object_if_match, the four GetObjectAttributes tests and
     test_expected_bucket_owner; any of them that now agrees is investigated.
  6. **The fixture:** write_test.go's Squid branch of "answers the write conditions as radosgw
     does" asserted v19.2.6's 412, 412, 412; at v19.2.7 radosgw answers v20.2.4's 404, 200,
     200, so it collapses into the Tentacle branch. It changes here because each expectation
     fails against the other release's cluster.
- **Checks:** `make ledger-check`; `make s3tests-parity RELEASE=squid` and `make admin-parity
  RELEASE=squid`, both clean; `make integration RELEASE=squid`, with the collapsed conditions
  and F7's tightened reshard spec; `make release-pins-check` (hack/image/release-pins-check.sh
  fails when the values file and .goreleaser.yaml disagree). Watch the PR's s3-tests check.
- **Exclusions and registry:** none of its own; F2's conditional entry, if any, follows.
- Its integration run covers F5 to F7. It is the first ledger append after the floor moves.
- **PR split:** one PR (FD-3), two commits: (1) the pin, the CI comment, the Makefile, the
  README and the fixture; (2) the two ledgers and known-differences-squid.txt. **Brief:** about
  150 lines.

### Task F12: driver, guardHead's instance exemption on both releases

Found by F3's task review (Important 1), and numbered here before F3 merged (PP-12).

- **Layer:** driver. **Cluster:** no.
- **Files:** modify internal/driver/headwrite.go (`guardHead`, its release test) and its specs.
- **Behaviour:**
  1. radosgw sets the head write's id-tag guard only for a key with no instance and a request
     without `If-None-Match: *`, the same at both tags
     ([rgw_rados.cc:3202](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/driver/rados/rgw_rados.cc#L3202), [rgw_rados.cc:3299](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/driver/rados/rgw_rados.cc#L3299)).
  2. rgw-go keeps v19.2.6's Squid guard for a versioned instance: `guardHead` exempts an
     instance only when the release is Tentacle. F12 drops that release test, so an instance's
     head write takes no id-tag cmpxattr on either release.
  3. Today the branch is unreachable, since versioned writes answer 501 until V11. V7a is the task
     that writes versioned instances.
- **Specs:** the guard table on both releases. A key with no instance is guarded; an instance is
  not; `If-None-Match: *` is not.
- **Exclusions and registry:** none. The split was an unrecorded difference, and F12 removes it.
- **PR:** its own. **Brief:** about 40 lines.

### Task F13: auth, every prefix init_meta_info renames must be signed

Found in F4's work, and numbered here before F4 merged (PP-12).

- **Layer:** auth. **Cluster:** no; its s3-test runs in CI.
- **Files:** modify internal/auth/sigv4.go (`canonicalHeadersV4`) and its specs; docs/differences.md;
  docs/ceph-upstream-bugs.md (the entry's "rgw-go:" line).
- **Behaviour:**
  1. radosgw's CVE-2026-54330 check refuses an unsigned header only under `HTTP_X_AMZ_`
     ([rgw_auth_s3.cc:819-841](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_auth_s3.cc#L819-L841), [rgw_auth_s3.cc:780-796](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_auth_s3.cc#L780-L796)).
     `init_meta_info` then renames six more prefixes onto `x-amz-*` names, into `x_meta_map` and
     `crypt_attribute_map` ([rgw_common.cc:413-464](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_common.cc#L413-L464),
     [rgw_common.cc:426-477](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_common.cc#L426-L477)). So an unsigned `X-Goog-Meta-*` is stored as user
     metadata, and an unsigned `X-Goog-Server-Side-Encryption-*` reaches the SSE attributes.
  2. rgw-go maps the same prefixes, and has the same gap. Unless insecure, it refuses an unsigned header
     under any prefix that init_meta_info renames, exactly as it refuses an unsigned `x-amz-*`, on both
     releases. That closes the class the CVE fixed. The x-amz-content-sha256 exemption (F4) stays
     limited to that one header name.
  3. The check's prefix set is init_meta_info's. A spec pins it to the tables rgw-go already keeps,
     so the three cannot drift.
  4. SigV2 is unchanged: its string to sign already covers `x_meta_map`
     ([rgw_auth_s3.cc:248](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_auth_s3.cc#L248)).
- **Specs:** each of the six prefixes, unsigned, is refused, on the header route and the presigned route;
  each one signed is accepted; an unsigned `x-amz-*` is still refused, and x-amz-content-sha256 still
  passes; insecure accepts all of them.
- **s3-tests:** a presigned PUT with an unsigned `X-Goog-Meta-Foo` answers 403, merged into
  jhoblitt/ceph's `rgw-go-s3tests` branch, with the known-differences lines that radosgw's answer needs.
- **Exclusions and registry:** a new exclusion, "rgw-go refuses an unsigned header that radosgw renames
  to x-amz-*", on both releases. The registry entry's "rgw-go:" line names the fix.
- **PR:** its own. **Brief:** about 50 lines.

### Task F14: op, a CompleteMultipartUpload naming a version answers 501

Found by F12's task review (Important 1), and numbered here before F12 merged (PP-12).

- **Layer:** op. **Cluster:** no.
- **Files:** modify internal/op/completemultipart.go and its specs; docs/ceph-upstream-bugs.md (the
  entry for `versionId` honoured on a bucket not versioning-enabled).
- **Behaviour:**
  1. rgw-go reads `?versionId` into the object's instance for every op
     (internal/s3/request.go:100). PutObject and CopyObject refuse a write that names a version with
     501 (`newHeadVersioningUnserved`, internal/op/putobject.go:147, internal/op/copyobject.go:203);
     CompleteMultipartUpload has no such gate (internal/op/completemultipart.go:66-95). So on a bucket
     never versioned, a completion naming `null` indexes the plain head under the null instance, and
     one naming another id writes that instance without radosgw's versioned op.
  2. CompleteMultipartUpload calls `newHeadVersioningUnserved` with the request's key before it
     touches the store, as PutObject does, and answers the same 501. The upload stays in place.
  3. radosgw takes the URL's instance unless versioning is enabled
     ([rgw_op.cc:6462-6469](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_op.cc#L6462-L6469),
     [rgw_op.cc:7284-7291](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_op.cc#L7284-L7291)),
     so the registry entry for PutObject's `versionId` covers the completion too; its "rgw-go:" line
     names F14's refusal. Phase 2 replaces the 501 with D3, which now names the completion (V11).
- **Specs:** on an unversioned bucket, a completion naming `null` and one naming another id answer
  501 and leave the upload listable; one without `versionId` completes as before.
- **s3-tests:** none. The 501 is phase 1's refusal, which V11 replaces with D3, and V11's s3-tests
  cover D3.
- **Exclusions and registry:** the registry entry's text and "rgw-go:" line; differences.md's
  versioned-write refusal already says rgw-go answers 501, which F14 makes true for the completion.
- **PR:** its own. **Brief:** about 35 lines.

### Task F15: auth, SigV2 refuses a renamed header carrying an x-amz directive

Found by F13's adversarial review (Minor 5), and numbered here before F13 merged (PP-12).

- **Layer:** auth. **Cluster:** no.
- **Files:** modify internal/auth/sigv2.go and its specs; docs/differences.md; the "rgw-go:" line of
  F13's registry entry for the SigV2 relabelling.
- **Behaviour:**
  1. SigV2's string to sign builds its canonical amz headers from `x_meta_map`
     ([rgw_auth_s3.cc:246](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_auth_s3.cc#L246)), where `init_meta_info` has renamed
     X-Goog-, X-Dho-, X-Rgw-, X-Object-, X-Container- and X-Account- onto `x-amz-*` names, while
     radosgw reads its directives from the raw headers: tagging
     ([rgw_rest_s3.cc:2634](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_rest_s3.cc#L2634)), object lock
     ([rgw_rest_s3.cc:2648](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_rest_s3.cc#L2648)) and copy source
     ([rgw_rest_s3.cc:5056](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_rest_s3.cc#L5056)). So a signed `X-Amz-Copy-Source` resent as
     `X-Goog-Copy-Source` keeps the signature and drops the directive. rgw-go copies the
     construction.
  2. Under SigV2, rgw-go refuses with AccessDenied, on both releases, a header under a renamed prefix
     whose `x-amz-*` name rgw-go reads only from the raw header: every name but the meta and the
     server-side-encryption ones that the renamed maps carry. A spec pins the refused set to every
     raw `x-amz-*` read in rgw-go's handlers, so a new read cannot be missed.
  3. Meta under a renamed prefix still works under SigV2.
- **Specs:** copy source, the object lock headers and tagging under X-Goog-, each refused;
  X-Goog-Meta-* accepted; the raw X-Amz-* forms unchanged; every prefix.
- **s3-tests:** a SigV2 request resending a signed `X-Amz-Copy-Source` as `X-Goog-Copy-Source`
  answers 403, if s3-tests can sign SigV2 that way; otherwise the report says why not.
- **Exclusions and registry:** a new exclusion (rgw-go refuses where radosgw drops the directive);
  the registry entry's "rgw-go:" line.
- **PR:** its own. **Brief:** about 45 lines.

### Task F16: s3, CreateBucket reads its object lock header from the renamed map

Superseded by F18 (the owner, 2026-10-14). rgw-go no longer reproduces the renamed map, so CreateBucket
keeps reading the `X-Amz-` header alone, as it does today.

- The task is superseded, and no work remains.

### Task F17: auth, a SigV2 presigned request means the same wherever its header/query split falls

Found by F15's work (its report's concern 5), and numbered here before F15 merged (PP-12).

- **Layer:** auth, op. **Cluster:** no.
- **Files:** modify internal/auth/sigv2.go and its specs, and the read sites the task finds;
  docs/ceph-upstream-bugs.md (a new entry); docs/differences.md.
- **Behaviour:**
  1. On the presigned route, SigV2's string to sign is the canonical header map followed by the
     canonical query map with nothing between them
     ([rgw_auth_s3.cc:164-165](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_auth_s3.cc#L164-L165),
     [rgw_auth_s3.cc:165-166](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_auth_s3.cc#L165-L166)), and the query map holds only
     `x-amz-meta-*` and `x-amz-security-token`
     ([rgw_auth_s3.cc:175-187](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_auth_s3.cc#L175-L187)). Each map is sorted on its own, so
     a run of those names at the end of the headers can move to the front of the query, or back,
     with the string unchanged. radosgw then gives the two forms different meanings: only
     PutObject, PostObject and CompleteMultipartUpload map a query's metadata into the attributes
     (`map_qs_metadata`, [rgw_rest_s3.cc:2619](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_rest_s3.cc#L2619),
     [rgw_rest_s3.cc:2921](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_rest_s3.cc#L2921),
     [rgw_rest_s3.cc:4101](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_rest_s3.cc#L4101)), and `sts:authentication` reads the session
     token from the header alone ([rgw_op.cc:904-909](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_op.cc#L904-L909)). rgw-go builds
     the same string (F15's report).
  2. The registry gains the entry, with evidence at both tags, unreproduced (PP-11). It went to
     the rgw-bug-reproduction session on 2026-10-14 as F15-2.
  3. Decision: rgw-go makes the meaning independent of the split rather than refusing either side,
     because a legitimate signer puts these names on both: a presigned PUT's signed `x-amz-meta-*`
     headers, and an STS client's token in the query. On the SigV2 presigned route every read of an
     `x-amz-meta-*` name or the session token sees the header and query forms as one set, and a name
     on both sides is refused with AccessDenied. Each difference this makes from radosgw goes into
     docs/differences.md.
- **Specs:** the header, query and split forms of the same metadata store the same attributes on
  PutObject and CopyObject; the token in the query or the header gives the same
  `sts:authentication`; a name on both sides refused; SigV4 and the SigV2 header route unchanged.
- **s3-tests:** a presigned SigV2 CopyObject whose signed metadata header is moved into the query
  stores that metadata, if s3-tests can presign SigV2 that way; otherwise the report says why not.
- **PR:** its own. **Brief:** about 40 lines.

### Task F18: auth, authz and s3, the S3 API reads X-Amz- headers only

Decided by the owner on 2026-10-14, in place of F16: rgw-go does not reproduce radosgw's renaming of
six other header prefixes onto `x-amz-`.

- **Layer:** auth, authz, s3. **Cluster:** for the s3-tests run only.
- **Files:** internal/auth (request.go, sigv2.go, sigv4.go, the verifier, their specs, the v2
  vectors, rawdirectives_test.go), internal/authz/env.go and internal/s3/requestattrs.go, with their
  specs; docs/differences.md; the "rgw-go:" lines of docs/ceph-upstream-bugs.md; F13's s3-test on
  jhoblitt/ceph's `rgw-go-s3tests`.
- **Behaviour:**
  1. radosgw's `init_meta_info` files every header under `X-Amz-`, `X-Goog-`, `X-Dho-`, `X-Rgw-`,
     `X-Object-`, `X-Container-` and `X-Account-` into `x_meta_map` under its `x-amz-` name
     ([rgw_common.cc:413-464](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_common.cc#L413-L464),
     [rgw_common.cc:426-477](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_common.cc#L426-L477)). SigV2's string to sign, the stored
     metadata and attrs, and the encryption settings read that map, while most directives read the
     raw header. F13 and F15 closed the gaps this opens, by requiring signatures and by refusing
     relabels.
  2. Decision (the owner, 2026-10-14): rgw-go does not rename. On the S3 API a header under the six
     other prefixes is an ordinary header, as on AWS. The prefixes serve GCS interop, DreamHost and
     Swift's namespace, none of which rgw-go's S3 API offers, and the renaming is what makes a signed
     directive movable.
  3. rgw-go reads, signs and stores `X-Amz-` names alone:
     - SigV2's amz lines name `x-amz-` headers only;
     - SigV4's must-sign rule covers `x-amz-` alone, as radosgw's own check does;
     - stored metadata and attrs come from `X-Amz-` headers only;
     - the authorizer's encryption settings read `X-Amz-` only.

     A header under the six prefixes is never read or stored, signed or not.
  4. Nothing reads those headers any more, so F15's refusal, its refused set and its pin spec go,
     as does F13's six-prefix rule with its `x-rgw-auth` exemption. A relabelled SigV2 request then
     fails its signature with 403 SignatureDoesNotMatch, as on AWS, and an unsigned `X-Goog-Meta-*` is
     ignored.
  5. A Swift API, if one is added later, maps its own namespace (`X-Object-Meta-*`,
     `X-Container-Meta-*`, `X-Account-Meta-*`) explicitly into the same stored attributes. radosgw
     instead files them through the same renaming, with a Swift-specific name normalisation
     ([rgw_common.cc:442-443](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_common.cc#L442-L443)); its Swift handlers read those headers by
     name only to remove metadata ([rgw_rest_swift.cc:748-785](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_rest_swift.cc#L748-L785)).
     This task builds none of it.
- **Specs:** each of the six prefixes:
  - an unsigned header ignored under SigV4 and SigV2;
  - a signed SigV2 relabel of the copy source, the ACL and the tagging failing its signature;
  - `X-Goog-Meta-*` storing no metadata;
  - `X-Amz-` behaviour unchanged, with F13's and F15's `X-Amz-` specs kept.
- **Exclusions,** complete, as the owner asked:
  - one entry, "The S3 API reads X-Amz- headers only", saying what radosgw does with the six
    prefixes, what rgw-go does instead (ignores them: no metadata, attr, signature or directive),
    and the cost: a client that relied on radosgw storing `X-Goog-Meta-*` loses that metadata;
  - it replaces F13's "SigV4 refuses an unsigned header that radosgw renames to `x-amz-*`" and
    F15's "SigV2 refuses a directive under another meta prefix";
  - every other entry that describes the renaming as rgw-go's behaviour changes to match. Today
    that is the SSE 501 entry and "Request headers stored as attrs". The task greps for the rest
    (meta prefix, `x_meta_map`, `X-Goog-`, `init_meta_info`, `X-Rgw-`) and lists each entry it
    changes in its report.
- **Registry:** the "rgw-go:" lines of F13's and F15's entries say rgw-go does not rename.
- **s3-tests:**
  - F15's `test_sigv2_signed_copy_source_moved_to_xgoog` passes unchanged, with 403.
  - F13's `test_sigv4_presigned_put_xgoog_meta_unsigned` asserts a refusal. It is revised to assert
    the property instead, that the presigned PUT stores no metadata from the unsigned header.
  - The next pin bump's known-differences note for that test follows.
- **PR:** its own. **Brief:** about 50 lines.
### Task F19: auth and s3, a header-signed SigV2 request takes no unsigned query metadata or encryption

Found in F17's work (its report's concern 2), and numbered here before F17 merged (PP-12).

- **Layer:** auth, authz, s3. **Cluster:** for the s3-tests run only.
- **Files:** internal/s3/requestattrs.go, internal/authz/env.go (`cryptAttr`'s query read), the auth
  result they read, and their specs; docs/ceph-upstream-bugs.md (a new entry, F17-2);
  docs/differences.md.
- **Behaviour:**
  1. radosgw's PutObject merges the query's `x-amz-meta-*` into `x_meta_map`, and its
     `x-amz-server-side-encryption*` into the encryption settings, overwriting a header's
     ([rgw_rest_s3.cc:2589-2603](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_rest_s3.cc#L2589-L2603), called at
     [rgw_rest_s3.cc:2619](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_rest_s3.cc#L2619);
     [rgw_rest_s3.cc:2742](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_rest_s3.cc#L2742) and
     [rgw_rest_s3.cc:2772](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_rest_s3.cc#L2772)). CompleteMultipartUpload and PostObject merge
     too. It merges on every route, but SigV2's header route does not sign the query: the query
     map joins the string to sign only on the presigned route
     ([rgw_auth_s3.cc:215-216](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_auth_s3.cc#L215-L216),
     [rgw_auth_s3.cc:217-218](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_auth_s3.cc#L217-L218)). So a header-signed SigV2 request,
     replayed within its skew window, can gain metadata, or have its signed encryption replaced,
     through query parameters nothing signs. SigV4 signs the canonical query, and the SigV2 presigned
     route signs these names (F17).
  2. rgw-go stores the metadata the same way (F17's report), and `cryptAttr` reads query encryption
     settings. On a header-signed SigV2 request rgw-go reads neither: query `x-amz-meta-*` are not
     stored, and query encryption settings are not read. That matches F18's rule, that rgw-go reads
     nothing a request's signature does not cover. SigV4, the SigV2 presigned route and anonymous
     requests are unchanged, since an anonymous request signs nothing and may send the same names as
     headers.
  3. Each difference from radosgw goes into docs/differences.md. The registry gains the F17-2 entry,
     with evidence at both tags, and the Upstream line in the registry's "pending:
     rgw-bug-reproduction ..." form; it went there on 2026-10-14.
- **Specs:**
  - a header-signed SigV2 PutObject and CompleteMultipartUpload with a query `x-amz-meta-x` stores
    no `x`;
  - one with query encryption settings beside signed header ones uses the header's;
  - presigned SigV2, SigV4 and anonymous requests unchanged.
- **s3-tests:** a header-signed SigV2 PutObject resent with `?x-amz-meta-x=1` stores no `x`, if
  s3-tests can sign SigV2 that way (F15's test shows how).
- **PR:** its own. **Brief:** about 35 lines.
### Task F20: s3, PutObject parses partNumber as radosgw does

Found in F17's work (its report's second round), and numbered here before F17 merged (PP-12).

- **Layer:** s3. **Cluster:** for the s3-tests run only.
- **Files:** modify internal/s3/putobject.go and its specs; docs/differences.md, if any difference
  stays.
- **Behaviour:**
  1. radosgw's PutObject reads `partNumber` whenever the query carries one. It answers EINVAL to one
     that `strict_strtol` cannot parse, and to an `uploadId` without a `partNumber`
     ([rgw_rest_s3.cc:2682-2694](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_rest_s3.cc#L2682-L2694),
     [rgw_rest_s3.cc:2835-2847](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_rest_s3.cc#L2835-L2847);
     [strtol.cc:42-73](https://github.com/ceph/ceph/blob/v19.2.7/src/common/strtol.cc#L42-L73)).
  2. rgw-go reads `partNumber` only beside an `uploadId` (internal/s3/putobject.go). So a PutObject
     carrying an unparseable `partNumber` and no `uploadId` stores an object where radosgw answers
     400. That gap is what let F17's packed sub-resource turn a presigned UploadPart into a
     PutObject in rgw-go, before F17 refused the packing.
  3. rgw-go parses `partNumber` as `strict_strtol` does, on both releases, whenever the query
     carries one. It answers radosgw's status and error code for one that does not parse, and for an
     `uploadId` without one. A `partNumber` that parses but has no `uploadId` behaves as radosgw's
     does; the task reads what that is at both tags.
- **Specs:** `partNumber` of `x`, `1x`, an empty value, a sign, leading spaces and an overflow; with
  and without an `uploadId`; each answered as radosgw answers.
- **s3-tests:** a PutObject with `?partNumber=x` answers 400, unless s3-tests already has one.
- **PR:** its own. **Brief:** about 25 lines.

### Task F21: auth, the signature and dispatch read one query

Found by the authentication sweep of 2026-11-21 (F1), on main, and numbered here (PP-12). The
auth-wire fuzz run of 2026-11-21 to 2026-11-28 found the same malformed escape (its F1) and three
more forms of the same split (its F2 to F4), each on main, added here on 2026-11-28.

- **Layer:** the router, auth, s3 and admin. **Cluster:** for the s3-tests run only.
- **Files:** the request gate (`router.ServeHTTP`, `internal/cli/serve.go`) and its check beside
  `s3.MalformedPath` (`internal/s3/request.go`); SigV4's canonical query (`internal/auth/sigv4.go`)
  and the three argument parsers (`internal/auth/request.go`, `internal/s3/request.go`,
  `internal/admin/request.go`), for the property spec; `docs/differences.md`; the rgw-go line of
  the registry entry the registry sweep adds.
- **Security boundary:** authentication, what a signature covers of the request that is served;
  adversarial review applies (PP-14).
- **Why,** mechanism only:
  - SigV4's canonical query splits each `&` token at its first raw `=` and url-decodes the name
    and the value apart (`canonicalQueryV4`, `internal/auth/sigv4.go:275-304`; `aws4Recode`,
    `internal/auth/encoding.go:66-68`).
  - The argument parser url-decodes the token whole and then splits it. There are three copies,
    one for each reader of the arguments: the verifier's (`parseQuery`,
    `internal/auth/request.go:74-97`), the S3 handler's (`argPairs`,
    `internal/s3/request.go:456-471`) and the admin handler's (`ParseArgs`,
    `internal/admin/request.go:44-64`).
  - `rgwtext.URLDecode` ends its result at a `%` with fewer than two bytes after it and empties
    it at a bad hex digit (`internal/rgwtext/urldecode.go:14-44`). So for a token holding a
    malformed percent-escape the two readers decode different text, and the signature covers a
    query parameter that the argument parser drops.
  - radosgw has the same two readers at both tags: `get_v4_canonical_qs`
    ([rgw_auth_s3.cc:604-660](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_auth_s3.cc#L604-L660),
    [rgw_auth_s3.cc:610-666](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_auth_s3.cc#L610-L666)), and `RGWHTTPArgs::parse`
    ([rgw_common.cc:848-898](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_common.cc#L848-L898),
    [rgw_common.cc:861-911](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_common.cc#L861-L911)) over `url_decode`
    ([rgw_common.cc:1701-1734](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_common.cc#L1701-L1734),
    [rgw_common.cc:1764-1797](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_common.cc#L1764-L1797)).
  - The request gate refuses a malformed escape in the path and in the Host's bucket before
    either handler (`internal/cli/serve.go:774-778`; `s3.MalformedPath`,
    `internal/s3/request.go:167-170`; `docs/differences.md`, "Malformed percent-escapes in the
    path"). It does not read the query.
  - Three more forms part the two readers in the same way, each with no malformed escape, at the
    lines of the three parsers above (`internal/auth/request.go:79-88`,
    `internal/s3/request.go:443-449` and `:461-465`, `internal/admin/request.go:49-58`) and of
    the canonical query (`internal/auth/sigv4.go:281-294`). radosgw has each at both tags, in
    the functions cited above.
    - The parsers fold an `X-Amz-` name and keep the last value. A decoded name holding
      `X-Amz-` has its ASCII letters lowered, so two spellings of one such name are one
      argument, and a repeated name keeps its last value. The canonical query keeps each key as
      sent and orders the pairs by it, so the two spellings are two keys whose order the query
      does not set
      ([rgw_common.cc:870-878](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_common.cc#L870-L878),
      [rgw_common.cc:883-891](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_common.cc#L883-L891);
      the multimap at
      [rgw_auth_s3.cc:620](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_auth_s3.cc#L620),
      [rgw_auth_s3.cc:626](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_auth_s3.cc#L626)).
      So the order of the tokens decides which value the argument holds, and the signature does
      not cover that order.
    - The parsers drop a `?` that begins the query. The canonical query takes it into its first
      key, recoded as an escape
      ([rgw_common.cc:856-857](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_common.cc#L856-L857),
      [rgw_common.cc:869-870](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_common.cc#L869-L870)).
      So a leading `?` and a first key that begins with an escaped `?` have one canonical query,
      and the parsers read two different names from them.
    - The parsers split a pair at an escaped `=`: they decode the token before they split it.
      The canonical query splits at a raw `=` alone and takes a token without one for a key
      with an empty value
      ([rgw_auth_s3.cc:626-631](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_auth_s3.cc#L626-L631),
      [rgw_auth_s3.cc:632-637](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_auth_s3.cc#L632-L637);
      `NameVal::parse` over the decoded token,
      [rgw_common.cc:831-846](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_common.cc#L831-L846) and
      [rgw_common.cc:865-867](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_common.cc#L865-L867),
      [rgw_common.cc:844-859](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_common.cc#L844-L859) and
      [rgw_common.cc:878-880](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_common.cc#L878-L880)).
      So a token whose key part holds an escaped `=` is one key to the canonical query and a
      name and a value to the parsers, and such a token without a raw `=` canonicalizes as the
      same token with an empty value after one.
- **Decision:** dispatch and the signature read the same query. A query on which the two readers
  can differ is refused before either reads it, and neither reader is changed. Reason: a
  signature must bind the request that is served, and one refusal ahead of both readers holds
  for every signature version and both handlers. Rejected:
  - building the canonical query from the parsed arguments, which changes the string a
    well-formed request must sign;
  - having the parser split before it decodes, which changes how the parsers read every
    argument, where radosgw's decodes first: the gate refuses instead the tokens on which the
    order of the two steps matters (Behaviour 1).
- **Behaviour:**
  1. The request gate answers net/http's 400 (`badRequest`, `internal/cli/serve.go:802`), before
     either handler and before authentication, to a query of any of four forms, each a test of
     the raw query and its `&`-separated tokens. It holds on both releases, for every signature
     version and route, and for an anonymous request.
     - A token in which a `%` is not followed by two hex digits: the test `s3.MalformedPath`
       makes of the path, made of each token.
     - A token whose part before its first raw `=`, the whole token when it has none, holds an
       escaped `=` (`%3D` or `%3d`). The parsers split such a token at the escaped `=`, and the
       canonical query does not. An escaped `=` after a token's first raw `=` is admitted: both
       readers take it into the value, the parsers because the first `=` of the decoded token
       is then the raw one.
     - A query whose first byte is `?`. The parsers drop it, and the canonical query keeps it in
       the first key. A first key that begins with an escaped `?` is admitted: both readers
       read the `?` into the name.
     - Two tokens whose decoded names differ and which the parsers fold to one name, which is
       the `X-Amz-` fold. The parsers keep the value of whichever comes last, and the canonical
       query orders the two by spelling. Two tokens spelled alike are admitted: the canonical
       query keeps them in the order the query sends them, and the parsers keep the last.

     Once the second form is refused, a token's name is its part before its first raw `=`,
     decoded, in both readers, and the canonical query writes each distinct decoded name as a
     distinct key. So the fold is the only way left for the parsers to read two keys as one
     name; the task shows this, for Behaviour 2, rather than assuming it.
  2. The invariant, which the task proves and does not assume: among the queries the gate
     admits, two with one SigV4 canonical query have the same arguments, name for name and value
     for value, in each of the three parsers. A property spec generates queries against it. Any
     other form it finds on which the readers part is refused by the gate too, and the
     differences entry lists it.
  3. Every query the gate admits is parsed and signed as today.
- **Seams:** the check is a function of the raw query alone, exported beside `s3.MalformedPath`,
  so that the router calls both and a handler mounted without the router can call it. The raw
  query is `vhost.RequestTarget`'s, the one all three parsers and the canonical query read.
- **Specs:** on both releases:
  - a token with a `%` and nothing after it, with one hex digit after it, and with a byte that
    is no hex digit, in a name and in a value: 400 from the gate, with nothing authenticated or
    dispatched, on a SigV4 header-signed request, a SigV4 presigned one, a SigV2 one of each
    route and an anonymous one, through the router to the S3 handler and to the admin handler;
  - a well-formed escape, an escaped `=` after a token's first raw `=`, an escaped `&`, a `+`, an
    empty token, a name with no `=`, a first key that begins with an escaped `?`, and a name
    holding `X-Amz-` sent twice in one spelling: served as today;
  - each of the three further forms of Behaviour 1, on the same requests and routes as the
    malformed escape: an escaped `=` before a token's first raw `=`, and in a token with no raw
    `=`; a query that begins with `?`; and two spellings of one `X-Amz-` name, in either order
    and with other tokens between them. Each is 400 from the gate, with nothing authenticated
    or dispatched;
  - the property spec of Behaviour 2, through `canonicalQueryV4` and each parser, generating
    all four forms and the admitted neighbours above;
  - the path's refusal, unchanged.
- **s3-tests (PP-19):** a request whose query holds a malformed escape answers 400, signed and
  anonymous, and so does a request of each further form. radosgw's parser refuses none of
  them, by reading, so the tests are `fails_on_rgw`. The task moves the pin with the
  known-differences lines.
- **Exclusions and registry:** `docs/differences.md`, beside "Malformed percent-escapes in the
  path": the query's refusal in each of Behaviour 1's four forms, and each further form
  Behaviour 2 finds. The registry entry
  "radosgw's SigV4 canonical query and its argument parser split and decode a query token in
  opposite orders" names the malformed escape alone today; the task adds the three further
  forms to it, mechanism only, and writes its rgw-go line.
- **PR:** one. **Brief:** about 60 lines.

### Task F22: docs, what a SigV2 signature leaves out of an S3 request

Found by the authentication sweep of 2026-11-21 (F2), on main, and numbered here (PP-12). The
defect is public upstream: tracker [#23182](https://tracker.ceph.com/issues/23182) and
[#82418](https://tracker.ceph.com/issues/82418).

- **Layer:** docs, and one spec in s3. **Cluster:** no.
- **Files:** `docs/ceph-upstream-bugs.md`; `docs/differences.md`; a spec of `internal/s3/`.
- **Security boundary:** authentication. No answer changes, so the standard review applies.
- **Why:**
  - SigV2's string to sign names the query only through the canonical resource, which writes
    the sub-resources that are both in `signedSubresourcesV2` and filed by the verifier's parser
    (`internal/auth/sigv2.go:28-34`, `:370-395`; `internal/auth/request.go:24-40`, `:89-95`),
    and, on the presigned route, through the query's `x-amz-meta-*` and `x-amz-security-token`
    (`qsMetaV2`, `internal/auth/sigv2.go:217-229`).
  - S3 dispatch chooses the op by which query keys are present (`method.walk`,
    `internal/s3/dispatch.go:96-105`, over `table`, `:150-306`). The canonical resource never
    writes many of them: the table's rows outside the signed list, `legal-hold`, `retention`,
    `attributes`, `layout`, `replication` and `ownershipControls` among them, the service's
    `usage`, and `encryption` and `object-lock`, which are in the signed list and never filed
    (the registry's "radosgw's SigV2 resource lists encryption and object-lock but never signs
    them").
  - So a SigV2 signature is the same with such a key and without it, while the key chooses the
    op.
  - radosgw is the same at both tags: `op_put` picks `RGWPutObjRetention` and
    `RGWPutObjLegalHold` by a key's presence
    ([rgw_rest_s3.cc:4863-4879](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_rest_s3.cc#L4863-L4879),
    [rgw_rest_s3.cc:5390-5406](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_rest_s3.cc#L5390-L5406)), and `signed_subresources` names neither
    key ([rgw_auth_s3.cc:31-60](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_auth_s3.cc#L31-L60),
    [rgw_auth_s3.cc:32-61](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_auth_s3.cc#L32-L61); `get_canon_resource`,
    [rgw_auth_s3.cc:91-124](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_auth_s3.cc#L91-L124), [rgw_auth_s3.cc:92-125](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_auth_s3.cc#L92-L125)).
    Tracker #82418 reports the `object-lock` half, and #23182 the admin API's (F23).
  - rgw-go already reads nothing else that a SigV2 signature leaves out: the query's metadata and
    encryption settings (F19; `op.AuthRoute.ReadsQueryMeta` and `ReadsQueryEncryption`,
    `internal/op/identity.go:203-224`) and a system request's `rgwx-` parameters
    (`internal/auth/verifier.go:132-137`).
- **Decision:** FD-10, the owner's: rgw-go serves such a request, on the header route and on the
  presigned one, as radosgw does.
- **Behaviour:**
  1. No answer changes.
  2. The registry entries for #82418 and #23182 say that rgw-go reproduces the defect by decision, and
     no longer that a numbered task will change it.
  3. `docs/differences.md` says what a holder of a SigV2 presigned URL can turn it into, so that an
     operator can choose SigV4.
- **Specs:** a table over the dispatch table's rows, per release: which rows a SigV2 signature made
  without the row's key reaches. A row added later is then recorded or fails the spec.
- **s3-tests (PP-19):** none: rgw-go answers as radosgw.
- **Exclusions and registry:** as above; rgw-rs is told.
- **PR:** one, with F23. **Brief:** about 15 lines.

### Task F23: docs, what a SigV2 signature leaves out of an admin request

Found by the authentication sweep of 2026-11-21 (F3), on main, and numbered here (PP-12). The
defect is public upstream: tracker [#23182](https://tracker.ceph.com/issues/23182) reports
exactly this, and [#82418](https://tracker.ceph.com/issues/82418) is its class on the S3 API.

- **Layer:** docs. **Cluster:** no.
- **Files:** `docs/ceph-upstream-bugs.md`; `docs/differences.md`.
- **Security boundary:** authentication of the admin API. No answer changes, so the standard review
  applies.
- **Why:**
  - The admin handler authenticates with the S3 verifier (`internal/admin/handler.go:265`),
    which takes SigV2 on both routes.
  - An admin request's op is chosen by its method, its path and an admin sub-resource of its
    query, and every argument it acts on is a query argument (`ParseArgs`,
    `internal/admin/request.go:44-64`; `opName`, `internal/admin/dispatch.go:155-192`).
  - SigV2's string to sign holds the method, Content-MD5, Content-Type, the date, the `x-amz-*`
    headers and the canonical resource (`canonicalStringV2`, `internal/auth/sigv2.go:107-145`).
    Of the admin sub-resources only `policy` is in the signed list (`:28-34`), and no argument
    is. So one signature covers every admin request of its method and path, whatever its
    sub-resource and arguments, for as long as its date passes the skew check
    (`internal/auth/sigv2.go:77-79`; `authGrace`, `internal/auth/sigv4.go:23-26`), and a
    presigned one until its `Expires`.
  - radosgw is the same at both tags: its admin handlers authenticate through
    `RGW_Auth_S3::authorize` ([rgw_rest_s3.h:643-645](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_rest_s3.h#L643-L645),
    [rgw_rest_s3.h:667-669](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_rest_s3.h#L667-L669)), `RGWHandler_User` picks its op by
    `sub_resource_exists` ([rgw_rest_user.cc:1129-1177](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/driver/rados/rgw_rest_user.cc#L1129-L1177),
    [rgw_rest_user.cc:1139-1187](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/driver/rados/rgw_rest_user.cc#L1139-L1187)), and `signed_subresources`
    names `policy` alone of the admin sub-resources
    ([rgw_auth_s3.cc:31-60](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_auth_s3.cc#L31-L60), [rgw_auth_s3.cc:32-61](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_auth_s3.cc#L32-L61)).
  - Who signs the admin API with SigV2: the Ceph dashboard. Its `S3Auth` sends
    `Authorization: AWS <key>:<signature>` over HMAC-SHA1
    ([awsauth.py:43-82](https://github.com/ceph/ceph/blob/v19.2.7/src/pybind/mgr/dashboard/awsauth.py#L43-L82),
    [awsauth.py:43-82](https://github.com/ceph/ceph/blob/v20.2.4/src/pybind/mgr/dashboard/awsauth.py#L43-L82)), and its `RgwClient` calls the admin
    paths with it ([rgw_client.py:459](https://github.com/ceph/ceph/blob/v19.2.7/src/pybind/mgr/dashboard/services/rgw_client.py#L459),
    [rgw_client.py:404](https://github.com/ceph/ceph/blob/v20.2.4/src/pybind/mgr/dashboard/services/rgw_client.py#L404)). go-ceph's admin client,
    which Rook uses, signs SigV4 (`rgw/admin/radosgw.go:88-95` in the fork go.mod pins), so it
    is not affected.
- **Decision:** FD-10, the owner's: the admin API takes SigV2 as radosgw's does.
- **Behaviour:** no answer changes. The registry entry says that rgw-go reproduces the defect by
  decision, and `docs/differences.md`, which says that the ruling is awaited, says what was ruled.
- **Specs:** none.
- **s3-tests (PP-19):** none: the admin API is not S3's (FD-9's reason).
- **Exclusions and registry:** as above; rgw-rs is told.
- **PR:** F22's. **Brief:** about 5 lines.

### Task F24: admin, an admin request's op does not depend on the order of its query

Found by the authentication sweep of 2026-11-21 (F4), on main, and numbered here (PP-12).
rgw-bug-reproduction's triage rates it new and low.

- **Layer:** admin. **Cluster:** no.
- **Files:** `internal/admin/request.go` (`Args`), `internal/admin/dispatch.go` (`opName` and
  its helpers), their specs; `docs/differences.md`; the rgw-go line of the registry entry the
  registry sweep adds.
- **Security boundary:** authentication, what a signature covers of an admin request;
  adversarial review applies (PP-14).
- **Why,** mechanism only:
  - The admin op is chosen by the first admin sub-resource name in the query's order
    (`ParseArgs`, `internal/admin/request.go:59-61`; `opName` and `pick`,
    `internal/admin/dispatch.go:155-284`), as radosgw files only the first
    ([rgw_common.cc:962-975](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_common.cc#L962-L975), [rgw_common.cc:975-988](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_common.cc#L975-L988))
    and tests it ([rgw_rest_user.cc:1129-1177](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/driver/rados/rgw_rest_user.cc#L1129-L1177),
    [rgw_rest_user.cc:1139-1187](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/driver/rados/rgw_rest_user.cc#L1139-L1187)).
  - SigV4's canonical query is sorted by name (`internal/auth/sigv4.go:294`;
    [rgw_auth_s3.cc:620-641](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_auth_s3.cc#L620-L641), [rgw_auth_s3.cc:626-647](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_auth_s3.cc#L626-L647)),
    so one signature covers every order of one set of parameters.
  - Several of the nine names are also ordinary arguments of other ops. The Admin Ops API gives
    the key ops a `subuser` parameter ([adminops.rst:1118-1137](https://github.com/ceph/ceph/blob/v19.2.7/doc/radosgw/adminops.rst#L1118-L1137),
    [adminops.rst:1242-1268](https://github.com/ceph/ceph/blob/v19.2.7/doc/radosgw/adminops.rst#L1242-L1268);
    [adminops.rst:1839-1858](https://github.com/ceph/ceph/blob/v20.2.4/doc/radosgw/adminops.rst#L1839-L1858),
    [adminops.rst:1963-1989](https://github.com/ceph/ceph/blob/v20.2.4/doc/radosgw/adminops.rst#L1963-L1989)), so a documented request names two of
    them. For such a query the order, which nothing signs, chooses the op.
- **Decision:** the op is chosen from the set of names a query holds, by the request's resource
  and method, and never by their order. Reason: a set is what the signature covers. Rejected:
  refusing every query that names two of the nine, which refuses the documented key ops that
  name a subuser.
- **Behaviour:**
  1. For a resource and method, the selecting names are the ones its helper tests (`userOp`,
     `bucketOp`, `accountOp`, `realmOp`, `internal/admin/dispatch.go:194-277`). A query holding
     none of them is the default op; one holding exactly one is that op, wherever the name
     stands.
  2. A query holding two of a method's selecting names:
     - `key` beside `subuser` on a user PUT or DELETE is the key op, in either order, as the
       Admin Ops API documents the request;
     - every other pair is refused 400 InvalidArgument at dispatch, so before authentication,
       as an unknown method is refused there.
  3. A name that selects nothing for the method no longer hides one that does, where radosgw
     files whichever comes first and serves the default op.
  4. `metadataOp` already tests the arguments themselves (`internal/admin/dispatch.go:230-246`)
     and is unchanged.
  5. The verifier's own parser, which files the first admin sub-resource for SigV2's canonical
     resource (`internal/auth/request.go:92-94`), is F25's.
- **Seams:** `admin.Args` answers which admin sub-resource names the query holds, in place of
  `SubResource`'s first (`internal/admin/request.go:189`), and `opName` picks from that set.
- **Specs:** per release:
  - every documented request of the Admin Ops API that the route table serves selects the op it
    selects today;
  - a property over the route table: for every resource, method and subset of the nine names,
    every order of the query selects one op or is refused;
  - `key` with `subuser` on PUT and DELETE in both orders; every other pair of selecting names
    400, with no op run; a non-selecting name ahead of a selecting one;
  - a SigV4 request signed in one order and sent in another: the same op.
- **s3-tests (PP-19):** none: the admin API is not S3's. The go-ceph admin suite passes
  unchanged, and an integration spec asserts one reordered request on both releases.
- **Exclusions and registry:** a `docs/differences.md` entry: the pair's rule, the 400, and
  Behaviour 3. The rgw-go line of the registry entry.
- **PR:** one. **Brief:** about 40 lines.

### Task F25: auth, SigV2's canonical resource writes `policy` wherever the query names it

Found by the authentication sweep of 2026-11-21 (F5), on main, and numbered here (PP-12).

- **Layer:** auth. **Cluster:** for the s3-tests run only.
- **Files:** the verifier's parser (`internal/auth/request.go`), the canonical resource
  (`internal/auth/sigv2.go`), their specs and the SigV2 vectors; `docs/differences.md`; the
  rgw-go line of the registry entry the registry sweep adds.
- **Security boundary:** authentication; adversarial review applies (PP-14).
- **Why,** mechanism only:
  - `policy` is in `signedSubresourcesV2` (`internal/auth/sigv2.go:28-34`), and the canonical
    resource writes a name of that list only when the verifier's parser filed it
    (`internal/auth/sigv2.go:381-393`).
  - The parser files `policy` only when it is the first of the nine admin sub-resource names
    the query holds (`internal/auth/request.go:37-40`, `:92-94`). The other eight are not in
    the signed list.
  - S3 dispatch tests the argument itself, wherever it stands (`method.walk`,
    `internal/s3/dispatch.go:96-105`; the `policy` rows at `:169`, `:205` and `:227`).
  - So the canonical resource and dispatch read the query differently: a query can hold a
    `policy` that dispatch reads and the signature does not cover.
  - radosgw is the same at both tags: `is_policy_op` tests the argument
    ([rgw_rest_s3.h:704-706](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_rest_s3.h#L704-L706), [rgw_rest_s3.h:731-733](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_rest_s3.h#L731-L733)),
    `RGWHTTPArgs::append` files `policy` as a sub-resource only when no admin sub-resource came
    before it ([rgw_common.cc:962-975](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_common.cc#L962-L975),
    [rgw_common.cc:975-988](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_common.cc#L975-L988)), and `get_canon_resource` reads the filed ones
    ([rgw_auth_s3.cc:91-124](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_auth_s3.cc#L91-L124), [rgw_auth_s3.cc:92-125](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_auth_s3.cc#L92-L125)).
- **Decision:** the canonical resource and dispatch read the same query: the verifier's parser
  files `policy` whenever the query names it, so the canonical resource always writes it and the
  signature compare decides. Reason: `policy` is a name SigV2 does sign, so the fix is to sign
  it everywhere. It refuses a signature radosgw takes, which the owner agreed to on 2026-12-23 as the
  one exception to FD-10.
  No client of the S3 API or of the Admin Ops API sends `policy` behind another of the nine
  names, so the string a documented request signs is unchanged.
- **Behaviour:**
  1. The verifier's parser files `policy`, with an empty value, for every query that holds the
     name, whatever precedes it. A request whose signature was made without `policy` in the
     canonical resource then fails with SignatureDoesNotMatch.
  2. A query whose first admin sub-resource is `policy`, and one that holds none of the nine,
     sign the string they sign today.
  3. Which of the other eight names is filed is unchanged, and none of them is signed.
- **Seams:** none new: `parseQuery`'s filing (`internal/auth/request.go:89-95`).
- **Specs:** on both releases:
  - on both SigV2 routes, `policy` alone, first, and behind each of the other eight names: the
    canonical resource holds `?policy` in every case; a signature made without it fails;
  - the SigV2 vectors for `?policy` first, unchanged;
  - SigV4, unchanged.
- **s3-tests (PP-19):** a SigV2 request whose query holds `policy` behind another of the nine
  names, signed without `policy` in its canonical resource, answers 403 SignatureDoesNotMatch.
  radosgw's answer differs, so the test is `fails_on_rgw`. The task moves the pin with the
  known-differences lines.
- **Exclusions and registry:** a `docs/differences.md` entry; the rgw-go line of the registry
  entry.
- **PR:** one. **Brief:** about 30 lines.

### Task F26: op and s3, a Content-MD5 binds the body of a parameter document

Found by the authentication sweep of 2026-11-21 (F6), on main, and numbered here (PP-12).
Compare tracker [#81230](https://tracker.ceph.com/issues/81230), which reports the payload hash
of the same bodies.

- **Layer:** op, s3 and admin. **Cluster:** for the s3-tests run only.
- **Files:** the two whole-body readers, `op.ReadParamBody` (`internal/op/parambody.go`) and
  `readParamBody` (`internal/s3/bucket.go`); the admin metadata put's reader
  (`internal/admin/metadata.go`); PutBucketLifecycle's own check (`internal/op/lifecycle.go`);
  their specs; `docs/differences.md`; the rgw-go line of the registry entry.
- **Security boundary:** authentication, what a signature covers of the body; adversarial
  review applies (PP-14).
- **Why:**
  - A SigV2 string to sign names the body only through `Content-MD5`
    (`internal/auth/sigv2.go:108-112`, `:137`), and a SigV4 request over `UNSIGNED-PAYLOAD`
    names it only through a signed `content-md5` header.
  - Three ops hold the body to that digest: PutObject (`internal/s3/putobject.go:126-132`),
    UploadPart (`internal/s3/multipart.go:308-313`) and PutBucketLifecycle
    (`internal/op/lifecycle.go:161-172`).
  - Every other op that reads a parameter document reads it through `readParamBody`
    (`internal/s3/bucket.go:149-174`) or `op.ReadParamBody` (`internal/op/parambody.go:34-56`),
    and neither reads the header: the bucket policy, ACLs, tagging, CORS, versioning, website,
    encryption, public access block, object lock, retention, legal hold, DeleteObjects,
    CompleteMultipartUpload, CreateBucket, and the admin API's quota documents. So such an op
    acts on whatever body arrives under the signed digest.
  - rgw-go already holds such a body to a signed `x-amz-content-sha256` (`docs/differences.md`,
    "A body read whole is checked against its signed hash"), where radosgw drops that verdict
    (tracker #81230). The Content-MD5 is the binding left open.
  - radosgw reads `HTTP_CONTENT_MD5` in three places alone at both tags, PutObject's
    `get_params`, the POST object op and `RGWPutLC::execute`
    ([rgw_rest.cc:1068](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_rest.cc#L1068), [rgw_rest.cc:1426](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_rest.cc#L1426),
    [rgw_op.cc:5945-5984](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_op.cc#L5945-L5984); [rgw_rest.cc:1068](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_rest.cc#L1068),
    [rgw_rest.cc:1426](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_rest.cc#L1426), [rgw_op.cc:6611-6650](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_op.cc#L6611-L6650)).
  - Amazon S3 uses the header "to ensure that your request body has not been altered in
    transit", and requires it of DeleteObjects
    ([service-2.json:374](https://github.com/boto/botocore/blob/4c688659d4a2ccc0edcdc3357107a534a52e478d/botocore/data/s3/2006-03-01/service-2.json#L374)).
- **Decision:** the two readers make the comparison, not each op. Reason: one seam covers every
  op that reads a parameter document, one added later included, and it is where the signed
  payload hash is already enforced.
- **Behaviour:**
  1. When the request carries `Content-MD5`, a whole-body reader answers 400 InvalidDigest for
     one that does not decode to 16 bytes, decoded as PutObject decodes it
     (`internal/s3/putobject.go:126-132`), and 400 BadDigest for a body whose MD5 differs, before
     the document is parsed and before anything is written.
  2. The body is read to its end first, so the payload's own verdict, the signed hash's among
     them, is answered ahead of the digest's, as PutBucketLifecycle orders them today.
  3. PutBucketLifecycle keeps its answers and messages; it makes one comparison, not two.
  4. The admin metadata put's body (`readMetadataBody`, `internal/admin/metadata.go:206-227`) is
     held the same way.
  5. A request without the header is unchanged. The header is never required, where Amazon S3
     requires it of DeleteObjects; `docs/differences.md` says so.
- **Seams:** `op.ReadParamBody` and `readParamBody` read `Content-MD5` from the request they are
  given; no caller changes.
- **Specs:** per release:
  - a table over every route whose op reads a parameter document: a digest of another body 400
    BadDigest with nothing stored, one that does not decode 400 InvalidDigest, the body's own
    digest served, none served;
  - the table is checked against the callers of the two readers, so an op added later is
    covered or the spec fails;
  - a body whose signed `x-amz-content-sha256` and `Content-MD5` both fail: the payload's
    answer;
  - PutObject, UploadPart and PutBucketLifecycle, unchanged.
- **s3-tests (PP-19):** PutBucketPolicy, PutBucketTagging and DeleteObjects sent with the
  `Content-MD5` of another body answer 400 BadDigest, where radosgw serves them, so
  `fails_on_rgw`. The task moves the pin with the known-differences lines.
- **Exclusions and registry:** a `docs/differences.md` entry beside "A body read whole is
  checked against its signed hash". The rgw-go line of the registry entry, which today is an
  aside of "radosgw ignores a payload-hash mismatch on bodies read by read_all_input".
- **PR:** one. **Brief:** about 40 lines.

### Task F27: formatter and admin, a tag's key is never written as markup

Found by the multipart and admin sweep of 2026-11-21 (F2), on main, and numbered here (PP-12).

- **Layer:** formatter and admin. **Cluster:** no.
- **Files:** `internal/formatter/json.go`, `internal/formatter/xml.go`, `internal/admin/bucket.go`
  (`dumpBucketStats`), their specs; `docs/differences.md`; the rgw-go line of the registry entry
  the registry sweep adds.
- **Security boundary:** the admin API's response, read by an administrator's tools, carries
  bytes a bucket's tagger chose; adversarial review applies (PP-14).
- **Why,** mechanism only:
  - `GET /admin/bucket?bucket=<b>` renders the bucket's tag set with each tag's key as a
    member's name (`dumpBucketStats`, `internal/admin/bucket.go:175-184`).
  - The JSON formatter writes a name raw between two quotes (`printName`,
    `internal/formatter/json.go:55-75`), and the XML formatter writes it raw as the element's
    name (`element`, `internal/formatter/xml.go:98-103`; `elementName`, `:42-53`).
  - A tag key is any bytes up to 128 (`Set.Add`, `internal/tags/tags.go:58-71`), and
    PutBucketTagging checks nothing more (`internal/s3/bucketsubres.go:105-117`). So a key's
    bytes are written into the document's structure, not into a string.
  - radosgw is the same at both tags: `RGWObjTags::dump` passes the key as the name
    ([rgw_tag.cc:59-66](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_tag.cc#L59-L66), [rgw_tag.cc:59-66](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_tag.cc#L59-L66)), bucket
    stats calls it ([rgw_bucket.cc:1419-1425](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/driver/rados/rgw_bucket.cc#L1419-L1425),
    [rgw_bucket.cc:1584-1590](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/driver/rados/rgw_bucket.cc#L1584-L1590)), and `JSONFormatter::print_name`
    writes the name unescaped ([Formatter.cc:199-218](https://github.com/ceph/ceph/blob/v19.2.7/src/common/Formatter.cc#L199-L218),
    [Formatter.cc:207-226](https://github.com/ceph/ceph/blob/v20.2.4/src/common/Formatter.cc#L207-L226)).
- **Decision:** the formatters escape a name; the admin route is not special-cased. Reason:
  every caller that passes a computed name is covered, one added later included, and a name
  that needs no escaping keeps radosgw's bytes, so the documents radosgw's own tags produce do
  not change.
- **Behaviour:**
  1. The JSON formatter writes a member's name as a JSON string, escaped as it escapes a string
     value.
  2. The XML formatter writes as an element's name only a name that is an XML name. For any
     other, the name's bytes are written as escaped text and never as markup, in a shape the
     task chooses and `docs/differences.md` records; two distinct keys must stay distinct in it.
  3. The tag set's shape, a `tagset` object with a member for each tag, is unchanged for every
     key that needs no escaping.
- **Seams:** `printName` and `elementName`; no caller changes.
- **Specs:** per release, in JSON and in XML:
  - bucket stats of a bucket whose tag keys hold a quote, a backslash, a control byte, `<`,
    `>`, `&`, a space and a NUL: the document parses, holds each key once as a key, and holds
    no member or element the tag set did not name;
  - keys that need no escaping: radosgw's bytes;
  - every other formatter call with a computed name, listed by the task: unchanged bytes.
- **s3-tests (PP-19):** none: the admin API is not S3's. A go-ceph admin suite case, or an
  integration spec on both releases, reads the stats of a bucket with such a key.
- **Exclusions and registry:** a `docs/differences.md` entry; the rgw-go line of the registry
  entry.
- **PR:** one. **Brief:** about 30 lines.

### Task F28: driver, a bucket instance put bounds a new instance's shard count

Found by the multipart and admin sweep of 2026-11-21 (F4), by reading and not run, and numbered
here (PP-12).

- **Layer:** driver. **Cluster:** no.
- **Files:** `internal/driver/metadata_instance.go` (`newInstance`) and its specs;
  `docs/differences.md`; the rgw-go line of the registry entry the registry sweep adds.
- **Security boundary:** none: the put needs the `metadata=write` cap, so the standard review
  applies. The check keeps a careless or hostile document from ending the process.
- **Why:**
  - `BucketInfo.UnmarshalJSON` reads `num_shards` as any 32-bit count
    (`internal/meta/bucket_json.go:131`).
  - `newInstance` checks a new instance's marker, placement and id, not its shard count
    (`internal/driver/metadata_instance.go:374-394`). The put then writes the instance (`:277`)
    and only then builds the index (`:291`), whose first step allocates a name for every shard
    (`shardOIDs`, `internal/driver/index.go:57-67`). An allocation the host cannot back ends the
    process, and the stored instance makes every later walk of its shards allocate the same.
  - An existing instance cannot change its shard count (`keepInstance`,
    `internal/driver/metadata_instance.go:345-370`), so only a new instance is exposed.
  - radosgw has the same shape at both tags: `init_index` builds a map of every shard before it
    writes one ([svc_bi_rados.cc:366-367](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/services/svc_bi_rados.cc#L366-L367),
    [svc_bi_rados.cc:470-471](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/services/svc_bi_rados.cc#L470-L471)). Whether radosgw bounds the count
    elsewhere on this path was not checked.
- **Decision:** a new instance whose shard count is above `meta.ShardsMax`, 65521
  (`internal/meta/bucket_layout.go:430-434`), is refused before anything is written. Reason: no
  key hashes to a shard past it, so such a count is never a working index, and it is the bound
  rgw-go already gives `rgw_gc_max_objs`.
- **Behaviour:**
  1. `newInstance` answers 400 InvalidArgument for a document whose `num_shards` exceeds
     `meta.ShardsMax`, with no instance object, claim or index object written.
  2. A count at or below the bound, 0 included, is taken as today.
  3. An instance a radosgw stored with a larger count is read as today; the task says in
     `docs/differences.md` what rgw-go does on meeting one.
- **Seams:** none new.
- **Specs:** per release, on fakerados:
  - a put of a new instance with `num_shards` of 65521, 65522 and 4294967295: the first stored,
    the others 400 with nothing written;
  - the first spec the sweep could not run: a count of 2000000 refused without the allocation;
  - a put over an existing instance, unchanged.
- **s3-tests (PP-19):** none: the metadata API is not S3 (FD-9).
- **Exclusions and registry:** a `docs/differences.md` entry beside "Counts too large for
  radosgw's integers"; the rgw-go line of the registry entry.
- **PR:** one. **Brief:** about 25 lines.

### Task F29: op and admin, the usage listing renders as it reads

Found by the multipart and admin sweep of 2026-11-21 (F5), by reading and not run, and numbered
here (PP-12).

- **Layer:** op and admin. **Cluster:** no.
- **Files:** `internal/op/adminusage.go` (`ShowUsage`), `internal/admin/usage.go` (`getUsage`,
  `dumpUsage`), their specs; `docs/memory.md`.
- **Security boundary:** none: the route needs the `usage=read` cap, so the standard review
  applies.
- **Why:**
  - `ShowUsage.Execute` appends every record of every page to its result and the route renders
    only after the last page (`internal/op/adminusage.go:105-147`;
    `internal/admin/usage.go:46-64`), so a request over the whole usage log holds all of it in
    memory, outside any budget.
  - radosgw flushes its formatter after each bucket record and keeps only the per-user summary
    ([rgw_usage.cc:119](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_usage.cc#L119), [rgw_usage.cc:119](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_usage.cc#L119)).
- **Decision:** the entries are rendered page by page, as radosgw renders them, and the op holds
  the summary alone. Reason: the memory a request takes must not grow with the log. Rejected:
  recording the bound, which leaves an operator's whole-log request able to exhaust the gateway.
- **Behaviour:**
  1. With `show-entries`, each page's records are written to the response as the page is read,
     in the document radosgw writes, byte for byte.
  2. The summary is written after the last page, as today.
  3. An error after the first page has been written ends the response there and is logged, as
     the admin handler logs a route that fails after its response started
     (`internal/admin/handler.go:288-299`), where radosgw's stream ends the same way. An error
     before any page is written answers as today.
  4. A client that goes away ends the listing, as today (`internal/op/adminusage.go:113-118`).
- **Seams:** `ShowUsage` hands each page to a sink the route gives it, in place of collecting
  `Entries`; the route renders through the formatter it holds.
- **Specs:** per release:
  - a listing over several pages: the document's bytes equal today's, and the op holds no more
    than one page of records at a time, shown by a store that fails the spec if a page is kept;
  - `show-entries=false`, `show-summary=false`, the category filter and a user's or a bucket's
    scope: unchanged bytes;
  - an error on the first page and on a later one.
- **s3-tests (PP-19):** none: the admin API is not S3's. The go-ceph admin suite's usage cases
  pass unchanged.
- **Exclusions and registry:** none: the bytes are radosgw's. `docs/memory.md` drops the route
  from what it lists as unbounded, if it lists it.
- **PR:** one. **Brief:** about 25 lines.

### Task F30: frontend, a read no handler makes has a deadline, and `OPTIONS *` reaches the handler

Found by the frontend sweep of 2026-11-28 (F1), reproduced on both releases against the
product's own `frontend.Server`, and numbered here (PP-12).

- **Layer:** frontend. **Cluster:** for the s3-tests run only.
- **Files:** `internal/frontend/server.go`, `internal/frontend/deadline.go`, their specs; the
  call that wraps the router (`internal/cli/serve.go`) and a gateway spec served through
  `frontend.Server`; `docs/differences.md`.
- **Security boundary:** the frontend, the first code an untrusted byte reaches; adversarial
  review applies (PP-14).
- **Why,** mechanism only:
  - The http.Server has no read timeout (`internal/frontend/server.go:228-246`). net/http
    therefore clears the connection's read deadline once a request's header is read
    ([server.go:1036-1040](https://github.com/golang/go/blob/go1.27.3/src/net/http/server.go#L1036-L1040), [server.go:1103](https://github.com/golang/go/blob/go1.27.3/src/net/http/server.go#L1103)), and every later read is
    timed by `frontend.Deadlines`, which wraps the handler
    (`internal/frontend/deadline.go:37-61`; `internal/cli/serve.go:346`).
  - net/http answers two kinds of request itself, and neither reaches that handler:
    - `OPTIONS *`, which it serves with its own handler unless `DisableGeneralOptionsHandler`
      is set ([server.go:3432-3434](https://github.com/golang/go/blob/go1.27.3/src/net/http/server.go#L3432-L3434)), and rgw-go does not set it. That handler
      answers 200 with `Content-Length: 0`, after it reads up to 4 KiB of a declared body
      ([server.go:4187-4198](https://github.com/golang/go/blob/go1.27.3/src/net/http/server.go#L4187-L4198));
    - a request whose `Expect` is not `100-continue`: net/http writes the 417 and finishes the
      request ([server.go:2133-2136](https://github.com/golang/go/blob/go1.27.3/src/net/http/server.go#L2133-L2136), [server.go:2280-2296](https://github.com/golang/go/blob/go1.27.3/src/net/http/server.go#L2280-L2296)), which
      closes the body ([server.go:1737](https://github.com/golang/go/blob/go1.27.3/src/net/http/server.go#L1737)), and the close reads what a declared body
      still owes, up to 256 KiB ([transfer.go:1019-1035](https://github.com/golang/go/blob/go1.27.3/src/net/http/transfer.go#L1019-L1035)).
  - Neither of those reads has a deadline, so `request_timeout_ms` does not bound it.
  - radosgw, by reading and not run: it answers `OPTIONS *` with 405 MethodNotAllowed, since a
    target with no leading slash names no bucket
    ([rgw_rest_s3.cc:4938-4939](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_rest_s3.cc#L4938-L4939), [rgw_rest_s3.cc:5468-5469](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_rest_s3.cc#L5468-L5469)),
    the service handler has no OPTIONS op ([rgw_rest.h:549](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_rest.h#L549),
    [rgw_rest.h:561](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_rest.h#L561)) and an op that is null is refused
    ([rgw_process.cc:325-329](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_process.cc#L325-L329), [rgw_process.cc:327-331](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_process.cc#L327-L331)).
    It times every read it makes, the discard of an unread body among them
    ([rgw_asio_frontend.cc:365-388](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_asio_frontend.cc#L365-L388),
    [rgw_asio_frontend.cc:376-399](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_asio_frontend.cc#L376-L399)), and reads `Expect` only to note a
    `100-continue` ([rgw_asio_frontend.cc:290](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_asio_frontend.cc#L290),
    [rgw_asio_frontend.cc:291](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_asio_frontend.cc#L291)).
- **Decision:** one change for each way a request misses the handler.
  - `OPTIONS *` is passed to the handler, so it is routed, timed and answered as any request.
  - A read that no handler makes is bounded by the server: the http.Server takes
    `request_timeout_ms` as its read timeout, and the handler's wrapper clears that deadline as
    it starts and times each read itself, as today. Reason: net/http has no hook around the
    answers it makes itself, and its read timeout covers the reads it makes outside a handler.
  - Rejected: a deadline armed around every read in a wrapper of the connection. net/http's
    background read, which waits for the client to go away while a handler runs, must have none
    (`deadlineBody.Read`, `internal/frontend/deadline.go:136-141`), and a wrapper of the
    connection cannot tell that read from another.
- **Behaviour:**
  1. `OPTIONS *` reaches the router behind the deadlines. A target with no leading slash names
     no bucket (`splitURI`, `internal/s3/request.go:406-416`) unless the Host names one
     (`hostedURI`, `:180-186`), so it gets the S3 handler's answer to a service OPTIONS, 405
     MethodNotAllowed (`internal/s3/dispatch.go:114-115`), with a request id. With S3 off it
     gets the answer `OPTIONS /` gets.
  2. A request net/http answers itself has `request_timeout_ms`, counted from the start of the
     request, for every read net/http still makes of it. A read past that fails and the
     connection ends. The 417's read of a declared body is the one the sweep found; the bound
     holds for any other.
  3. A request a handler serves is timed as today: each read and each write within
     `request_timeout_ms`, and no bound on the whole. An upload or a download that takes many
     timeouts in all still completes, and so does a request with no body whose handler runs
     longer than the timeout.
  4. `request_timeout_ms=0` sets no deadline anywhere, as today.
  5. The 417 itself stays (`docs/differences.md`, "Expectations other than 100-continue").
- **Seams:** the server's read timeout and the handler's deadlines are set together, by one
  constructor in `internal/frontend`, from the one `request_timeout_ms`. A handler served with
  the first and without the second would have every upload longer than the timeout cut, so
  `frontend.New` (`internal/frontend/server.go:46-57`) takes the bare handler and wraps it, and
  `internal/cli/serve.go:346` passes the router alone.
- **Specs:** through `frontend.Server` on a loopback port, as the sweep ran its own, and the
  gateway ones on both releases. The sweep's failing specs are untracked files in its worktree
  and are not fit to merge as they stand:
  - `OPTIONS *`: 405 MethodNotAllowed with `x-amz-request-id`; with a Host that names a bucket,
    the answer that routing gives, pinned; `GET *`, unchanged;
  - `OPTIONS *` that declares a body and sends none, by a Content-Length, by an unfinished
    chunk and as HTTP/1.0: the connection is ended one timeout after the last byte;
  - a PUT with `Expect: 200` that declares a body and sends none: the 417 at once, and the
    connection ended within one timeout; with its body sent: the 417 and the close, as today;
  - a body sent in pieces, each inside the timeout, over several timeouts in all: stored whole;
    a response read as slowly: delivered whole; a request with no body whose handler outlasts
    the timeout: answered; each on a plain and on a TLS listener;
  - a second request on a kept connection, and the header and idle timeouts: the existing specs
    of `internal/frontend/deadline_test.go` and `internal/frontend/server_test.go`, unchanged;
  - `request_timeout_ms=0`: no deadline.
- **s3-tests (PP-19):** a raw `OPTIONS *` answers 405 MethodNotAllowed. radosgw's answer is read
  from source and not run, so the task's cluster run decides whether the test carries
  `fails_on_rgw`. The stalled reads have no test: each takes `request_timeout_ms` of silence.
- **Exclusions and registry:** `docs/differences.md`: "Timeouts per operation" says a read
  net/http makes outside a handler has one timeout for the whole of it, where beast times each
  read; "Expectations other than 100-continue" says when the 417's connection ends. No registry
  entry: radosgw is not at fault.
- **PR:** one. **Brief:** about 35 lines.

### Task F31: frontend, the connection of a request that names two framings is not reused

Found by the frontend sweep of 2026-11-28 (F4), reproduced on both releases against the
product's own `frontend.Server`, and numbered here (PP-12).

- **Layer:** frontend. **Cluster:** for the s3-tests run only.
- **Files:** `internal/frontend/server.go`, a wrapper of the accepted connection beside
  `noDelayOff`, the handler's wrapper (`internal/frontend/deadline.go`), their specs;
  `docs/differences.md`.
- **Security boundary:** the frontend, and where a request ends on its connection; adversarial
  review applies (PP-14).
- **Why,** mechanism only:
  - net/http serves a request that carries both a Content-Length and
    `Transfer-Encoding: chunked`. It deletes the Content-Length, reads the body by its chunks,
    and keeps the connection for the next request ([transfer.go:713-729](https://github.com/golang/go/blob/go1.27.3/src/net/http/transfer.go#L713-L729)). The
    comment there quotes RFC 9112: such a message "ought to be handled as an error".
  - The field is deleted before any handler runs, so no handler can tell that it was sent, and
    rgw-go makes no check of its own.
  - Read from net/http and not run: on an HTTP/1.0 request it deletes the Transfer-Encoding
    instead and frames the request by its Content-Length, or as having no body
    ([transfer.go:644-649](https://github.com/golang/go/blob/go1.27.3/src/net/http/transfer.go#L644-L649)), and a kept HTTP/1.0 connection is read on.
  - radosgw refuses the request whichever field comes first, and ends the connection. beast
    reports a Content-Length after a chunked Transfer-Encoding ([basic_parser.ipp:819-821](https://github.com/boostorg/beast/blob/boost-1.82.0/include/boost/beast/http/impl/basic_parser.ipp#L819-L821),
    [basic_parser.ipp:725-727](https://github.com/boostorg/beast/blob/boost-1.87.0/include/boost/beast/http/impl/basic_parser.ipp#L725-L727)) and a Transfer-Encoding after a Content-Length
    ([basic_parser.ipp:870-875](https://github.com/boostorg/beast/blob/boost-1.82.0/include/boost/beast/http/impl/basic_parser.ipp#L870-L875), [basic_parser.ipp:776-781](https://github.com/boostorg/beast/blob/boost-1.87.0/include/boost/beast/http/impl/basic_parser.ipp#L776-L781)), at the Boost release each tag builds
    ([BuildBoost.cmake:162](https://github.com/ceph/ceph/blob/v19.2.7/cmake/modules/BuildBoost.cmake#L162),
    [BuildBoost.cmake:166](https://github.com/ceph/ceph/blob/v20.2.4/cmake/modules/BuildBoost.cmake#L166)), and radosgw answers a header beast
    cannot parse with 400 and returns ([rgw_asio_frontend.cc:274-288](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_asio_frontend.cc#L274-L288),
    [rgw_asio_frontend.cc:275-289](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_asio_frontend.cc#L275-L289)). Read from source, not run.
  - So rgw-go goes on reading a connection on which it and another reader of the same bytes
    may have placed the end of a request differently.
- **Decision:** rgw-go does not reuse the connection. The response to such a request carries
  `Connection: close`, and the connection ends after it. The request itself is still served on
  its chunked framing, where radosgw answers 400, and that is recorded. Reason: the end of the
  request is what the two readers may disagree on, and a connection that is closed carries no
  next request. Rejected:
  - answering 400, as radosgw does. The field can be seen only before net/http parses the
    header, so by a second reader, which must follow every request's framing to find the next
    header. `docs/differences.md`, "Expectations other than 100-continue", keeps the 417 for
    that reason: "a second HTTP parser in front of net/http's whose framing could disagree with
    it" (`docs/differences.md:3524-3528`). The same reason holds here;
  - closing after every chunked request. botocore sends an upload whose checksum travels in a
    trailer with `Transfer-Encoding: chunked`
    ([httpchecksum.py:471](https://github.com/boto/botocore/blob/4c688659d4a2ccc0edcdc3357107a534a52e478d/botocore/httpchecksum.py#L471)),
    so each such PutObject and UploadPart would open a connection, and under TLS make a
    handshake;
  - recording the difference alone, which leaves the connection in use.
- **Behaviour:**
  1. A request whose header held a framing field that net/http deleted, a Content-Length beside
     a chunked Transfer-Encoding or an HTTP/1.0 request's Transfer-Encoding, is answered with
     `Connection: close`, and its connection is closed after the response: on a plain and on a
     TLS listener, whatever the order and the case of the fields, and wherever the request
     stands on its connection, a pipelined one included.
  2. The detection reads no framing. **Sketch, not run:** for each connection the frontend
     counts two things per field. One is the lines that begin `Content-Length:` or
     `Transfer-Encoding:`, in any case, in the bytes it hands net/http. The other is the
     requests its handler serves that still report the field: a Content-Length left in the
     header map, not the request's length, which is 0 for a request that sent none, and a
     transfer encoding net/http recorded. A request served while the lines of either field are
     ahead of the requests that reported it is one the rule closes. A body that holds such a
     line, a field sent twice and a trailer of that name each raise the lines alone. So the
     rule may close a connection it need not, and never keeps one it must close.
  3. The task proves 2 before it relies on it, by the property spec below. If the property
     cannot be made to hold without reading framing, the task stops, and the owner rules
     between closing after every chunked request and recording the difference.
  4. Every other request is served, and its connection kept, as today, but for those that 2
     says the rule closes needlessly, and but for pipelining. net/http reads ahead up to its
     4 KiB buffer, so the header of a request pipelined behind the one being served may have
     been counted. If it names either field, the request being served is answered with
     `Connection: close`, and the one behind it is not served: its client sends it again on
     another connection, as RFC 9112 section 9.3.2 has a pipelining client do. Requests
     pipelined without either field are all served. A connection the rule ends delivers its
     last response whole while the client still sends, within a bound in bytes and in time.
  5. The scan reads every byte that can be a header's, and leaves out a read into a slice longer
     than net/http's header buffer, which holds bytes of a body alone. The task measures it on
     the PutObject benchmark and records the cost, and records how often a body of text that
     holds such lines costs its client a connection. A cost the owner would not take is his to
     rule on.
- **Seams:** the count sits where the frontend sees the bytes net/http reads: a wrapper of each
  accepted connection, above TLS, which passes on what net/http asks of a connection, the TLS
  handshake and state among them. The handler's half sits with the deadlines. F30 changes the same
  server and the same wrapper.
- **Specs:** through `frontend.Server` on a loopback port, on a plain and on a TLS listener:
  - a PUT with `Content-Length: 3` and `Transfer-Encoding: chunked`, in both orders and in
    mixed case: the response carries `Connection: close`, and a request written behind it on
    the connection gets no answer. Today it is answered 200 and the connection kept;
  - the same request as the second and as the tenth on a kept connection, and pipelined behind
    another in one write;
  - an HTTP/1.0 request with `Connection: keep-alive` and a Transfer-Encoding, with and without
    a Content-Length: closed the same way, which also runs what Why only read;
  - kept open: a chunked PUT alone, a PUT with a Content-Length alone, and fifty of the two in
    turn on one connection;
  - closed and not refused: a request after a body that holds such a line, and after a request
    that sent Content-Length twice;
  - the property: over generated sequences of requests on one connection, delivered in reads
    split at any byte, every request whose header held a framing field net/http deleted has its
    connection closed;
  - the line matcher alone: a stream split at any byte counts the lines the whole stream
    counts, as a fuzz target.
- **s3-tests (PP-19):** a raw request that carries both fields has its connection closed after
  the response. Both gateways close it, radosgw after its 400 by reading, so the test asserts
  the close and not the status, and carries no marker. The task moves the pin.
- **Exclusions and registry:** a `docs/differences.md` entry beside "A chunked request's
  Transfer-Encoding reads as `chunked`": the request is served where radosgw answers 400, its
  connection is closed, and which other connections the rule closes. No registry entry: radosgw
  is not at fault.
- **PR:** one. **Brief:** about 40 lines.

### Task F32: frontend, what net/http answers or rewrites before a handler is recorded and pinned

Found by the frontend sweep of 2026-11-28 (F2, F3, and its list of differences that
`docs/differences.md` does not record), reproduced on both releases, and numbered here (PP-12).

- **Layer:** docs and specs; no behaviour changes. **Cluster:** for the stored attr's specs.
- **Files:** `docs/differences.md`; `docs/ceph-upstream-bugs.md`;
  `internal/frontend/nethttp_test.go` for what net/http answers and takes; and
  `internal/s3/pragma_integration_test.go`, cluster specs of the stored attr, served through
  `frontend.Server` beside a radosgw.
- **As run (2026-12-24):** each request was sent to a radosgw v19.2.7 and v20.2.4 over TCP, and
  the text below is corrected by what they answered. The Go citations are go1.27.5's, which CI
  builds with.
- **Security boundary:** none: nothing on the request path changes, so the standard review
  applies.
- **Why:**
  - The sweep's F2. net/http's request reader adds `Cache-Control: no-cache` to the header map
    of a request that carries `Pragma: no-cache` and no Cache-Control
    ([request.go:1180](https://github.com/golang/go/blob/go1.27.5/src/net/http/request.go#L1180), [response.go:218-224](https://github.com/golang/go/blob/go1.27.5/src/net/http/response.go#L218-L224)). rgw-go builds a write's generic attrs from that map
    (`requestEnv`, `internal/s3/requestattrs.go:137-145`; `requestAttrs`, `:272-279`; the
    table's row, `:62`), so the header becomes the object's `user.rgw.cache_control`, and every
    later GET and HEAD sends it. PutObject, CopyObject that replaces the metadata,
    CreateMultipartUpload, UploadPart and UploadPartCopy build their attrs so
    (`internal/s3/putobject.go:127`, `internal/s3/copyobject.go:140`,
    `internal/s3/multipart.go:83`, `:387`), and each was run; a part's attr reaches no answer. No
    other op stores it: a POST object's metadata is its form's (`internal/op/postobject.go`,
    `readAttrs`), whichever way BC-33 routes it.
  - radosgw stores the headers the request itself carries
    ([rgw_rest.cc:123-131](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_rest.cc#L123-L131), [rgw_rest.cc:123-131](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_rest.cc#L123-L131);
    [rgw_rest.cc:2263-2270](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_rest.cc#L2263-L2270), [rgw_rest.cc:2280-2287](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_rest.cc#L2280-L2287)),
    so it stores no Cache-Control for that request.
  - The sweep's F3. net/http answers a request line whose version is not 1.x with 505
    ([server.go:1058-1060](https://github.com/golang/go/blob/go1.27.5/src/net/http/server.go#L1058-L1060), [server.go:1125-1138](https://github.com/golang/go/blob/go1.27.5/src/net/http/server.go#L1125-L1138)), and a
    `Transfer-Encoding: chunked` sent as two fields with 501
    ([transfer.go:639-664](https://github.com/golang/go/blob/go1.27.5/src/net/http/transfer.go#L639-L664), [server.go:2102-2111](https://github.com/golang/go/blob/go1.27.5/src/net/http/server.go#L2102-L2111)): before any
    handler, so with no request id and in no metric. radosgw answers 400 to both, as run:
    beast refuses a version other than 1.0 and 1.1 ([basic_parser.ipp:321-325](https://github.com/boostorg/beast/blob/boost-1.82.0/include/boost/beast/http/impl/basic_parser.ipp#L321-L325), [basic_parser.ipp:253-257](https://github.com/boostorg/beast/blob/boost-1.87.0/include/boost/beast/http/impl/basic_parser.ipp#L253-L257))
    and a second chunked Transfer-Encoding ([basic_parser.ipp:863-868](https://github.com/boostorg/beast/blob/boost-1.82.0/include/boost/beast/http/impl/basic_parser.ipp#L863-L868), [basic_parser.ipp:769-774](https://github.com/boostorg/beast/blob/boost-1.87.0/include/boost/beast/http/impl/basic_parser.ipp#L769-L774)), and
    radosgw answers what beast cannot parse with an empty 400
    ([rgw_asio_frontend.cc:274-288](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_asio_frontend.cc#L274-L288),
    [rgw_asio_frontend.cc:275-289](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_asio_frontend.cc#L275-L289)).
  - The sweep lists three more that it does not class as defects, and that
    `docs/differences.md` does not record either:
    - a Transfer-Encoding other than one `chunked`, such as `gzip`, `identity` or
      `gzip, chunked`, is 501, where beast reports no error for it and radosgw serves the request ([basic_parser.ipp:877-890](https://github.com/boostorg/beast/blob/boost-1.82.0/include/boost/beast/http/impl/basic_parser.ipp#L877-L890),
      [basic_parser.ipp:783-796](https://github.com/boostorg/beast/blob/boost-1.87.0/include/boost/beast/http/impl/basic_parser.ipp#L783-L796)); unless
      `chunked` stands once, and last, it takes the body for the next request, a defect the registry
      now records;
    - a version 1.x other than 1.0 and 1.1 is served ([server.go:1125-1128](https://github.com/golang/go/blob/go1.27.5/src/net/http/server.go#L1125-L1128)),
      where beast refuses it, as it does the `PRI * HTTP/2.0` that net/http hands to the router;
    - bare LF line endings are served, where radosgw answers 400, or waits for the rest of the
      header when only the blank line ends so. A folded header line is served by both alike, but
      for what `docs/differences.md` records already ("A header value sent on more than one
      line"), so it is no difference.
- **Decision:** each is recorded and pinned by a spec, and none is changed. Reasons:
  - net/http writes the 505 and the 501 itself, with no hook before them;
  - the Pragma rewrite leaves no trace. The header map of a request that sent
    `Pragma: no-cache` alone is the map of one that sent both headers, so a handler that
    dropped the Cache-Control would drop it from a client that sent it;
  - undoing any of them takes a reader in front of net/http, which `docs/differences.md`,
    "Expectations other than 100-continue", declines for the 417,
    for a reason that holds for these too;
  - a spec makes a Go release that changes one of these answers fail, where today it would
    pass unseen.
- **Behaviour:** `docs/differences.md` gains:
  1. an entry for the Pragma rewrite, beside "A chunked request's Transfer-Encoding reads as
     `chunked`": what is stored, by which ops, and what radosgw stores;
  2. the 505 and the 501 in "Header limit and malformed requests", beside the 431;
  3. the 501 for another transfer coding, and the other 1.x versions that are served;
  4. bare LF line endings.
- **Seams:** none.
- **Specs:** those of the stored attr on both releases, against both gateways:
  - PutObject with `Pragma: no-cache` alone: the HEAD carries `Cache-Control: no-cache`, the
    difference, pinned; with both headers; with Pragma and another Cache-Control; with neither;
  - CopyObject under `x-amz-metadata-directive: REPLACE`, and CreateMultipartUpload through to
    the completed object: the same, so that what was read is run; and a part's own attr;
  - a request line naming `HTTP/2.0`, `HTTP/3.0` and `HTTP/0.9`: 505; `HTTP/1.2` and
    `PRI * HTTP/2.0`: served;
  - `Transfer-Encoding: chunked` as two fields, and `gzip`, `identity` and `gzip, chunked`: 501;
  - bare LF line endings: served. A folded line has its specs
    (`internal/frontend/headerend_test.go`).
- **s3-tests (PP-19):** none: nothing is fixed, and a test of any of these would assert a
  difference from radosgw.
- **Exclusions and registry:** `docs/differences.md`, as Behaviour lists. One registry
  entry, "radosgw reads the body of a request as the next request unless its
  Transfer-Encoding holds chunked once, and last"; the rest is no fault of radosgw's.
- **PR:** one. **Brief:** about 20 lines.

### Task F33: s3, op and authz, a value radosgw compares in ASCII folds ASCII letters alone

Found by the xml-policy fuzz run of 2026-11-21 to 2026-11-28 (its F1, found by reading while its
oracle was written, and the twin it names), on main, and numbered here (PP-12).

- **Layer:** s3, op and authz. **Cluster:** no.
- **Files:** `checkBucketIndex` (`internal/s3/bucket.go`), CreateBucket's object-lock header
  (`internal/op/bucketops.go`), `cgiVar` (`internal/authz/env.go`), their specs;
  `docs/differences.md`.
- **Security boundary:** the request path: two of the three values are a client's request bytes
  (the owner's rule of 2026-10-31), so adversarial review applies (PP-14). No fold here grants
  anything: each takes a value radosgw refuses.
- **Why:**
  - `strings.EqualFold` folds by Unicode's simple case folding, under which two ASCII letters
    have a partner outside ASCII: `k`, U+212A KELVIN SIGN, and `s`, U+017F LATIN SMALL LETTER
    LONG S. `strings.ToUpper` also maps U+017F to `S` and U+0131 LATIN SMALL LETTER DOTLESS I to
    `I`, and `strings.ToLower` maps U+0130 to `i` and U+212A to `k`. Checked over every rune
    with Go 1.27.3.
  - `checkBucketIndex` compares a BucketIndex `Type` with `Normal` and `Indexless` so
    (`internal/s3/bucket.go:279-280`), on Tentacle alone (`:243-262`). A `Type` that spells
    `Indexless` with a long s reads as Indexless: the op answers NotImplemented for a new bucket
    and goes on to its answer for an existing one (`internal/op/bucketops.go:314-319`), and with
    a NumShards the check answers that NumShards needs Type Normal. radosgw v20.2.4 answers 400
    InvalidArgument, "Unknown Type in BucketIndex"
    ([rgw_rest_s3.cc:2656-2660](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_rest_s3.cc#L2656-L2660)):
    its `parse` is `boost::iequals`
    ([rgw_bucket_layout.cc:31-42](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_bucket_layout.cc#L31-L42)),
    which compares byte by byte in the C locale, ASCII letters alone. v19.2.7 reads no
    BucketIndex.
  - CreateBucket compares `x-amz-bucket-object-lock-enabled` with `true` and `false` the same
    way (`internal/op/bucketops.go:277-279`; the header read at `internal/s3/bucket.go:127`).
    `false` spelled with a long s reads as false and the bucket is created without object lock,
    where radosgw answers 400 InvalidArgument at both tags
    ([rgw_rest_s3.cc:2544-2547](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_rest_s3.cc#L2544-L2547),
    [rgw_rest_s3.cc:2697-2700](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_rest_s3.cc#L2697-L2700)).
    `true` holds neither letter.
  - `cgiVar` upper-cases a CGI variable's name with `strings.ToUpper`
    (`internal/authz/env.go:529-552`). Its one caller passes the operator's
    `rgw_remote_addr_param` (`sourceIP`, `:506-516`), so a name holding U+017F or U+0131 reads a
    header radosgw never finds: RGWEnv compares names with `strcasecmp`
    ([rgw_string.h:15-21](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_string.h#L15-L21),
    [rgw_string.h:15-21](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_string.h#L15-L21);
    the map at
    [rgw_common.h:470](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_common.h#L470),
    [rgw_common.h:494](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_common.h#L494)).
  - How the rest were searched: every call outside tests in `internal/` and `cmd/` of
    `strings.EqualFold`, `bytes.EqualFold`, `strings.ToLower`, `strings.ToUpper`,
    `strings.ToTitle`, `bytes.ToLower`, `bytes.ToUpper`, `unicode.ToLower`, `unicode.ToUpper`,
    `unicode.SimpleFold` and a `(?i)` regular expression, each read for where its input comes
    from and what it is compared with. A Unicode fold can part from an ASCII one only where its
    literal holds `k` or `s`, or the mapped text can hold one of the four runes above. The three
    uses above are every such use on a value radosgw compares in ASCII. The rest compare
    literals that hold neither letter (`internal/meta/caps.go:173-179`,
    `internal/op/objectretention.go:64-66`, `internal/op/writeacltags.go:24`,
    `internal/s3/requestattrs.go:112-114`, `internal/s3/copyobject.go:111-112`,
    `internal/s3/deleteobjects.go:187`, `internal/s3/listobjects.go:212` and `:494`,
    `internal/s3/multipart.go:730`, `internal/authz/env.go:126`); fold in ASCII already
    (`asciiEqualFold`, `internal/policy/condition.go:1349-1351`; `cStringEqualFold`,
    `internal/postpolicy/policy.go:223-225`); fold in Unicode on purpose, for Amazon's reading
    of a Deny (`internal/policy/condition.go:441`, `:504-505`); lower a Host that no product
    code reads after (`op.Request.Host`, set at `internal/s3/request.go:96` and
    `internal/admin/handler.go:161`); change the case of names rgw-go writes itself; or belong to
    `AnonymousOnly`, which serves the handler specs alone (`internal/s3/auth.go:11-12`,
    `:66-71`).
- **Decision:** a value radosgw compares in ASCII is compared in ASCII, through one ASCII-only
  fold the three packages share, as the policy package's `asciiEqualFold` folds. Reason:
  `boost::iequals` and `strcasecmp` run in the C locale, and a value one gateway refuses must not
  be one the other serves. Rejected: refusing non-ASCII bytes in each value, which answers a
  different message where radosgw answers the one above.
- **Behaviour:**
  1. On Tentacle, a BucketIndex `Type` is Normal or Indexless under ASCII folding alone; any other
     spelling answers 400 InvalidArgument, "Unknown Type in BucketIndex", before NumShards is
     read.
  2. `x-amz-bucket-object-lock-enabled` is `true` or `false` under ASCII folding alone; any other
     value answers 400 InvalidArgument, with nothing created.
  3. `cgiVar` upper-cases a name's ASCII letters alone.
  4. Every ASCII spelling of each value is read as today.
- **Seams:** the ASCII fold, exported where the three packages reach it.
- **Specs:** per release:
  - CreateBucket on Tentacle with a `Type` of `Indexleſſ` and of `INDEXLESſ`: 400 "Unknown Type
    in BucketIndex", with and without a NumShards; `normal`, `INDEXLESS` and the other ASCII
    spellings as today;
  - CreateBucket with `x-amz-bucket-object-lock-enabled: falſe`: 400 InvalidArgument and no
    bucket; `FALSE`, `true` and `True` as today;
  - `sourceIP` with an `rgw_remote_addr_param` holding U+017F or U+0131: no value, as radosgw
    finds none; its ASCII spellings in any case as today.
- **s3-tests (PP-19):** a CreateBucket whose `x-amz-bucket-object-lock-enabled` is `false` with
  a long s answers 400 InvalidArgument. radosgw answers so at both tags, by reading, so the test
  carries no marker; the task moves the pin. The BucketIndex case reaches Tentacle alone, and the
  task adds it only beside a BucketIndex test the pinned suite already has, with that test's
  markers.
- **Exclusions and registry:** none: rgw-go then answers as radosgw does. `docs/differences.md`
  names no difference for these values, and the task confirms it.
- **PR:** one. **Brief:** about 30 lines.

### Task F34: meta, a FIFO log layout written as its type alone decodes

Found by the rados-formats fuzz run of 2026-11-21 to 2026-11-28 (its F1, found by reading while
its rules were written), on main, and numbered here (PP-12).

- **Layer:** meta. **Cluster:** no.
- **Files:** `DecodeLogLayout` (`internal/meta/bucket_layout.go`) and its specs.
- **Security boundary:** none: a bucket instance's layout is metadata a gateway or an admin
  with `metadata=write` writes, so the standard review applies.
- **Why:**
  - `LogLayout.Encode` writes a log of any type but InIndex as its type alone, as Squid and
    Tentacle write it (`internal/meta/bucket_layout.go:279-290`). `DecodeLogLayout` reads main's
    FIFO payload after a type of 2 (`:292-306`). So the bytes rgw-go writes for a FIFO log do not
    decode: alone the read runs short, and inside a bucket instance it reads past the layout's
    struct end, which fails the instance's decode. The spec that pins the write
    (`internal/meta/bucket_test.go:308-321`) never reads it back.
  - radosgw at both floors reads and writes a log of any type but InIndex as its type alone
    ([rgw_bucket_layout.cc:232-253](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_bucket_layout.cc#L232-L253),
    [rgw_bucket_layout.cc:246-271](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_bucket_layout.cc#L246-L271)),
    and its struct end skips a payload main wrote. So a bucket instance main wrote with a FIFO
    log decodes in rgw-go only until rgw-go, or a radosgw at either floor, writes it back.
  - A log of type 2 comes only from a gateway newer than both floors, or from damaged bytes.
- **Decision:** a FIFO log's payload is read when the layout's struct holds bytes after the type,
  and the type alone otherwise. Reason: main's bytes read as today, the floors' re-encoding reads
  as both floors read it, and nothing rgw-go writes changes. Rejected: reading the type alone
  always, which drops a payload main wrote that a later reader may want.
- **Behaviour:**
  1. A log layout of type 2 whose struct ends at its type decodes to a FIFO log with the member
     initializers' FIFO layout, 7 shards.
  2. One with a payload decodes as today, and a payload that is there and does not decode still
     fails.
  3. A bucket instance holding either decodes whole and is written back as today.
- **Seams:** none.
- **Specs:** per release: the fuzz run's minimal input, `01 01 01 00 00 00 02`, decodes whole; a
  bucket instance holding it decodes and re-encodes to the same bytes; main's encoding, the spec
  at `internal/meta/bucket_test.go:308-321`, read back after its write; a Deleted log and an
  InIndex log as today; a truncated FIFO payload refused.
- **s3-tests (PP-19):** none: no S3 request writes a bucket instance's log layout.
- **Exclusions and registry:** none: radosgw reads these bytes at both floors, and the defect is
  rgw-go's.
- **PR:** one. **Brief:** about 20 lines.

### Task F35: meta, a legacy creation time wraps as real_clock does

Found by the rados-formats fuzz run of 2026-11-21 to 2026-11-28 (its F4, met by its differential
pass against ceph-dencoder), on main, and numbered here (PP-12).

- **Layer:** meta. **Cluster:** no.
- **Files:** `fromUnixSeconds` (`internal/meta/bucket_info.go`) and the specs of its callers;
  `docs/ceph-upstream-bugs.md`.
- **Security boundary:** none: the field is in metadata a gateway or an admin writes, so the
  standard review applies.
- **Why:**
  - Below struct version 17 a bucket instance, and below version 10 an entry point, keep the
    creation time as a u64 of whole seconds, which rgw-go reads through `fromUnixSeconds`
    (`internal/meta/bucket_info.go:155-161`; its callers at `:250-255` and
    `internal/meta/bucket_entrypoint.go:61-64`). It keeps the seconds as they are, and the
    re-encoding writes them back unchanged.
  - radosgw reads them through `real_clock::from_time_t`
    ([ceph_time.h:149-151](https://github.com/ceph/ceph/blob/v19.2.7/src/common/ceph_time.h#L149-L151),
    [ceph_time.h:146-148](https://github.com/ceph/ceph/blob/v20.2.4/src/common/ceph_time.h#L146-L148)),
    whose time point counts nanoseconds in a `uint64_t`
    ([ceph_time.h:66-74](https://github.com/ceph/ceph/blob/v19.2.7/src/common/ceph_time.h#L66-L74),
    [ceph_time.h:63-71](https://github.com/ceph/ceph/blob/v20.2.4/src/common/ceph_time.h#L63-L71));
    the callers are
    [rgw_common.h:1150-1152](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_common.h#L1150-L1152),
    [rgw_common.h:1193-1195](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_common.h#L1193-L1195),
    [rgw_common.cc:2335-2336](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_common.cc#L2335-L2336) and
    [rgw_common.cc:2397-2398](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_common.cc#L2397-L2398).
    A count of 18446744074 seconds or more, the first whose nanoseconds pass 64 bits, in the
    year 2554, wraps there. The run's ceph-dencoder pass at v19.2.7 wrote 18446744073 s back as
    itself and 18446744074 s back as 0 s with a real_time of 290448384 ns.
  - An old bucket list entry's u32 creation time (`internal/meta/bucket_ent.go:41-44`) cannot
    reach the wrap.
  - Only damaged or hostile metadata holds such a time in a legacy field.
- **Decision:** `fromUnixSeconds` is `from_time_t`: the stored count of seconds times 10^9,
  modulo 2^64, as nanoseconds since the epoch. Reason: rgw-go writes back what radosgw writes
  back. Rejected: refusing such a time, where radosgw reads it.
- **Behaviour:**
  1. A legacy creation time below 18446744074 s reads as today.
  2. One at or above it reads as the wrapped instant, and is written back as radosgw writes it.
  3. A count of 2^63 or more, which C++ casts to a negative `time_t` first, is checked against
     ceph-dencoder at both floors and pinned.
- **Seams:** none.
- **Specs:** per release, for an entry point at version 8 and a bucket instance below version
  17: 18446744073 s, 18446744074 s, 2^63 s and 2^64-1 s, each decoded and re-encoded to the bytes
  ceph-dencoder writes at the floor, recorded as goldens.
- **s3-tests (PP-19):** none: no S3 request writes a legacy struct version.
- **Exclusions and registry:** a `docs/ceph-upstream-bugs.md` entry for radosgw reading a legacy
  bucket creation time past 2554 as one in 1970, beside "radosgw's date conditions wrap past 2554
  and before 1970", reproduced with ceph-dencoder alone; its rgw-go line.
- **PR:** one. **Brief:** about 20 lines.

### Task F36: meta, a legacy `rgw_raw_obj` is refused where radosgw refuses it

Found by the rados-formats fuzz run of 2026-11-21 to 2026-11-28 (its F5, met by its second
differential pass against ceph-dencoder), on main, and numbered here (PP-12).

- **Layer:** meta. **Cluster:** no.
- **Files:** `DecodeRawObj` (`internal/meta/rawobj.go`) and its specs; the gated spec in
  `internal/meta/fuzz_findings_test.go`; `docs/ceph-upstream-bugs.md`.
- **Security boundary:** none, and the reason is the reach: the only bytes that arrive here are a
  cache notification on the control pool, read by `notifier.onNotify`
  (`internal/driver/notify.go:248-256`) through `DecodeCacheNotifyInfo`
  (`internal/meta/cachenotify.go:58`), so no request writes them. The standard review applies.
- **Why:**
  - `rgw_raw_obj::decode` reads a whole `DECODE_START(6)` header — version, compat and length —
    before the version tells it the bytes are a legacy `rgw_obj`, and seeks back only then
    ([rgw_obj_types.h:444-460](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_obj_types.h#L444-L460)
    at v19.2.7,
    [rgw_obj_types.h:444-460](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_obj_types.h#L444-L460)
    at v20.2.4). `DECODE_START` refuses a length past the buffer before any of that
    ([encoding.h:1519-1520](https://github.com/ceph/ceph/blob/v19.2.7/src/include/encoding.h#L1519-L1520)
    at v19.2.7,
    [encoding.h:1521-1522](https://github.com/ceph/ceph/blob/v20.2.4/src/include/encoding.h#L1521-L1522)
    at v20.2.4). So four bytes of a legacy body are read as a length and checked against the
    buffer, and an encoding whose body reads large there is refused.
  - `DecodeRawObj` reads the legacy header alone (`internal/meta/rawobj.go:31`), which below
    version 3 carries neither compat nor length, so the check never runs and the body decodes.
  - The run's minimal input, 18 bytes, is `00` `00000000` `01000000` `30` `00000000` `00000000`:
    a legacy `rgw_obj` at version 0, empty bucket name, one-byte locator, empty namespace and
    empty name. Its bytes 5 to 8 read 0x01000000 where twelve remain, and ceph-dencoder at both
    floors exits 1 with "decode past end of struct encoding: Malformed input".
- **Decision:** `DecodeRawObj` applies `DECODE_START`'s length check before it dispatches on the
  version, so it refuses what radosgw refuses, byte for byte. Reason: the formats stay identical,
  and rgw-go is the permissive side of a decode that another gateway's bytes reach. Rejected:
  recording the deviation in `docs/differences.md` and keeping the permissive read — rgw-go would
  act on a notification radosgw drops, and the drop is the behaviour a cluster is built on.
  The deviation comment at `internal/meta/rawobj.go:25-29` goes in the same change that removes
  the deviation.
- **Behaviour:**
  1. A legacy encoding (version below 3) whose bytes 5 to 8, read as a u32, exceed what remains
     after them is refused, as a malformed struct is.
  2. One whose those bytes read within the buffer decodes exactly as today.
  3. Version 3 and later are unchanged, as is every encoding the existing specs cover.
- **Seams:** none.
- **Specs:** per release: the run's 18-byte input refused; the same input with its locator grown
  so the length word reads within the buffer, accepted and re-encoded to its own bytes; the gated
  spec in `internal/meta/fuzz_findings_test.go` turned on; every existing `DecodeRawObj` spec
  unchanged; a cache notification carrying each, through `DecodeCacheNotifyInfo`.
- **s3-tests (PP-19):** none: no S3 request writes a cache notification.
- **Exclusions and registry:** a `docs/ceph-upstream-bugs.md` entry for radosgw refusing a
  well-formed legacy `rgw_raw_obj` whose body reads as a length past the buffer — a quirk of
  `DECODE_START` running before the version dispatch — reproduced with ceph-dencoder alone at
  both floors, with its rgw-go line.
- **PR:** one. **Brief:** about 20 lines.

### Task F37: meta, a field an older zone params does not carry takes its member initializer

Found by the rados-formats fuzz run of 2026-11-21 to 2026-11-28 (its F6, met by its second
differential pass against ceph-dencoder), on main, and numbered here (PP-12).

- **Layer:** meta. **Cluster:** no.
- **Files:** `DecodeZoneParams` (`internal/meta/zone_params.go`) and its specs.
- **Security boundary:** none: a zone params record is metadata a gateway or an admin with
  `zone=write` writes, so the standard review applies.
- **Why:**
  - `RGWAccessKey` initialises its active flag true
    ([rgw_acl_types.h:44-49](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_acl_types.h#L44-L49),
    the same lines at v20.2.4) and its encode writes the flag
    ([rgw_acl_types.h:55-63](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_acl_types.h#L55-L63)),
    while `RGWZoneParams::decode` reads the system key only from version 3
    ([rgw_zone.h:206-207](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/driver/rados/rgw_zone.h#L206-L207)
    at v19.2.7,
    [rgw_zone.h:213-214](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/driver/rados/rgw_zone.h#L213-L214)
    at v20.2.4). A zone stored below version 3 therefore keeps an ACTIVE system key, and
    ceph-dencoder writes it back active.
  - `DecodeZoneParams` starts from `var z ZoneParams` (`internal/meta/zone_params.go:124`) and
    reads the key only from version 3 (`:138-140`), so an absent key keeps Go's zero
    `AccessKey`, whose `Active` is false (`internal/meta/user.go:16-26`), and `AccessKey.Encode`
    writes that bool (`internal/meta/user.go:34`). The two re-encodings differ in that one byte
    and in nothing else; ceph-dencoder's JSON of each is identical, since
    `RGWAccessKey::dump_plain` renders only the two key strings, which is why no fuzz target
    saw it.
  - rgw-go already has the constructor this needs, `meta.NewAccessKey`, and uses it for the
    analogous default in `NewZoneGroupPlacementTierS3` (`internal/meta/zonegroup.go:424-432`).
- **Decision:** a zone params below version 3 decodes with `meta.NewAccessKey`'s default system
  key, so the re-encoding is radosgw's byte for byte. Reason: the member initializer is part of
  the format, not of the struct that happens to express it. Rejected: writing the zero value
  back, which changes a byte radosgw does not.
- **Behaviour:**
  1. A zone params at version 2 decodes with a system key whose active flag is set, and
     re-encodes to ceph-dencoder's bytes.
  2. Version 3 and later are unchanged.
- **Seams:** none.
- **Specs:** per release: the run's 61-byte input, an `RGWZoneParams` at version 2 whose ten
  pools and name are empty, decoded and re-encoded to the bytes ceph-dencoder writes at the
  floor, recorded as a golden; an existing version 3 record unchanged.
- **s3-tests (PP-19):** none: no S3 request writes a zone params record.
- **Exclusions and registry:** none: the defect is rgw-go's.
- **PR:** one. **Brief:** about 15 lines.

### Task F38: an audit of every field a decoder skips for an older struct version

The class F37 belongs to, named by the rados-formats fuzz run of 2026-11-21 to 2026-11-28 as an
audit worth its own task, and numbered here (PP-12). It exists because the fuzz targets cannot
find this class: rgw-go's own decode, encode and re-decode agree, and ceph-dencoder's JSON of
each side can be identical, so only a comparison against the C++ struct finds it.

- **Layer:** meta, cls and denc. **Cluster:** no.
- **Files:** every decoder that reads a field conditionally on a struct version — `internal/meta`,
  `internal/cls/*` and anything else `internal/denc` serves — and the specs of the ones that
  change.
- **Security boundary:** none in itself; a field that decides an authorization or a key's
  validity is reported as found, and if one is, its fix is its own task with its own review.
- **Why:** a field absent from an older struct version must take the C++ member initializer's
  value, not Go's zero value. Where the two differ, rgw-go writes a byte radosgw does not, and
  a bool is the dangerous case: C++ initialises several to true.
- **Decision:** audit, then fix. The audit's table is the deliverable even where nothing is
  wrong; each field it finds wrong is fixed with a golden spec per release. Reason: the class is
  invisible to the differential pass that found its first member, so it has to be read for.
- **Behaviour:**
  1. Every conditional field read in those packages is listed with its struct, its version
     threshold, Go's zero value, the C++ member initializer at both floors with a pinned
     citation, and a verdict: agrees, differs, or not applicable because the field is always
     written.
  2. Every field that differs decodes to the member initializer's value and re-encodes to
     ceph-dencoder's bytes.
  3. A field whose C++ initializer cannot be read from the struct — one set in a constructor or
     by a caller — is listed as such, not guessed.
- **Seams:** none.
- **Specs:** per release, a golden per fixed field: the minimal record at the version that omits
  it, decoded and re-encoded to ceph-dencoder's bytes.
- **s3-tests (PP-19):** none unless a fixed field is reachable from an S3 request, in which case
  that field's fix carries one.
- **Exclusions and registry:** a `docs/differences.md` line for any field deliberately left
  differing, with its reason; nothing otherwise.
- F37's fix is the pattern this follows. **PR:** one per package, since the packages are unrelated
  (PP-13). **Brief:** about 30 lines, with the audit table's columns.
- **Outcome (2026-12-25).** Three values differed:
  - `RGWZoneParams`' system key below version 3, which F37 fixes.
  - The checksum in `RGWUploadPartInfo`, which `decodeCksum` kept at the version it read; radosgw
    writes version 2, with the flags 0 for a version 1 record
    ([rgw_cksum.h:258-281](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_cksum.h#L258-L281)). F38
    fixes it, with a golden per release. No answer and no stored byte changed with it: rgw-go writes back
    no part record it read, and Squid's has no checksum.
  - The `rgw_user` in a pipe of a sync policy, which rgw-go carries as bytes. It is left differing until
    a phase models the policy (`docs/differences.md`, "Some bucket sub-records are carried opaque").

  The last two have no version condition in our decoder, which stores the bytes with their version, so the
  search for conditions missed them. Every other value kept that way was then looked at, and agrees: the
  object lock configuration, a locker's address as every release writes it, the two `compat_v` of the lifecycle listing, and what
  Ceph keeps as bytes too.

  All 220 conditional reads in the 214 decoders outside the two
  test packages about to be deleted were read against the C++ struct at v19.2.7 and v20.2.4: member
  initializers, constructors, `else` branches and thresholds. Beside the reading, ceph-dencoder at both
  floors and rgw-go re-encoded 4014 goldens with a struct's version lowered: 1559 gave the same bytes,
  nearly all the others both refuse, and the 9 that one side alone decodes at v19.2.7, 7 at v20.2.4,
  are no record a release writes or an artefact of the tool. So did 55 lifecycle configurations written
  field by field as each older version of the rule, filter and expiration wrote them, all the same
  bytes. In all, 56 of the 71 structs with such a field were compared; the other 15, which
  ceph-dencoder does not know or no golden covers, rest on reading, except where a compared struct
  holds them. A read on a condition in the body, a flag, a type, a length or a presence byte, is not among
  the 220. Those are 34, looked at apart in our decoders and Ceph's, and two differ, on records no gateway
  writes: an upload info whose retention or legal hold has a value under a flag that is off, and a
  locker's address of length 0. Both are left (`docs/differences.md`, "Two records no gateway writes
  re-encode differently"). What a decoder does with a map that repeats a key also differs, in 12 of 37
  maps, which is F83.
  Not looked at: every Ceph caller. A search for one that decodes twice into one object found the reload
  of a user after a lost race, `retry_raced_user_write`
  ([rgw_rest_iam.h:42-54](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_rest_iam.h#L42-L54)), where
  a field the second record's version omits keeps the first's; both floors write the newest version, so
  it takes an older release's write in between, and rgw-go decodes afresh.

### Task F39: admin, a tag key's rendering is checked against radosgw's on a cluster

F27's task review found that F27's brief asked for a go-ceph admin case or an integration spec on
both releases and neither exists, and that neither is reachable from a `Cluster: no` task, since
`hack/admin/run.sh` needs a cluster. Numbered here before F27's PR merges (PP-12).

- **Layer:** admin. **Cluster:** yes.
- **Files:** `hack/admin/` and the integration suite it drives; no production file.
- **Security boundary:** yes — the value is a tag key an untrusted client chose, and the check is
  whether rgw-go's rendered document and radosgw's agree on it. Adversarial review applies.
- **Why:**
  - F27 made a tag's key safe to render in all three formats, pinned by unit specs over a fake
    store. What no spec covers is the whole path on a cluster: a client sets the tag through S3,
    the admin API renders the bucket's stats, and the two gateways' documents are compared.
  - The unit specs take the key as rgw-go stores it. A cluster run is the only thing that shows
    radosgw and rgw-go agree on what is stored for a key that needs escaping, and that radosgw's
    own admin API renders the same bytes rgw-go does — the parity the project's contract rests on.
- **Decision:** one integration case per release, driven from `hack/admin/`, that sets a tag whose
  key needs escaping in every format, reads the bucket's stats from both gateways in JSON, XML and
  HTML, and compares. Reason: the escaping is rgw-go's choice where radosgw writes the bytes raw,
  so the comparison records the difference rather than asserting equality — the case pins which
  bytes each writes, and fails when either changes. Rejected: asserting the documents equal, which
  would fail by design.
- **Behaviour:**
  1. A tag key containing `<`, `&`, a quote, a byte below 0x20 and invalid UTF-8 is set through S3
     on both gateways, and each gateway's admin bucket stats are read in all three formats.
  2. Each document is recorded: rgw-go's escaped form and radosgw's raw form, per format, per
     release. A document that does not parse is a failure for the gateway that wrote it.
  3. The case fails when either gateway's bytes change: radosgw's do only with a move of its pin.
- **Seams:** the integration suite's existing fixture for a bucket with tags.
- **Specs:** the case itself, per release, in the cluster suite; no unit spec, which F27 covers.
- **s3-tests (PP-19):** the tagging test F27 carries already sets such a key; this task adds no
  s3-tests change and moves no pin.
- **Exclusions and registry:** the registry entry for radosgw writing these bytes unescaped is
  F27's, not this task's; this task cites it.
- **PR:** one. **Brief:** about 20 lines.

### Task F40: op, the admin bucket listing renders as it reads

**With F75** (the owner, 2026-12-25), in one pull request: both listings here take their errors from `Store.List`
and `ListUserBuckets`, two of the six methods F75 mends, and the other four lack the same mapping, so F75 is not
split. Commits: F75 whole, which ships alone if F40 is held up, then F40. Each keeps its own specs and deliberate
breaks. One that review stops leaves the branch and becomes a task of its own before the merge. Joined, beyond the
specs of each: for each of the two listings a first page that fails with EIO and with ETIMEDOUT answers F75's code,
and a later one ends the document under its 200.

**Checked on 2026-12-25: the fault stands,** in `BucketInfo.listOwner` and `BucketInfo.listAll`
(`internal/op/adminbucket.go`), which `dumpBucketInfo` (`internal/admin/bucket.go`) renders at the end. Only
an admin with the `buckets` cap reaches it, and what it costs is memory. The usage route's `Page`
(`ShowUsage`, `internal/op/adminusage.go`) is the pattern. `truncated`, `count` and `marker` come after the
array, so they need nothing kept. A failure on the first page stays an error answer, whose code F75 mends. Line numbers below are
those of the day the section was written; go by the function's name.

F27 and F29's task review found, outside both briefs, that `internal/op/adminbucket.go:295-409`
has the same unbounded collect-then-render shape F29 removed from the usage route. Pre-existing,
and numbered here (PP-12).

- **Layer:** op and admin. **Cluster:** yes, both releases.
- **Files:** `internal/op/adminbucket.go:295-409` and its specs; `docs/differences.md` if the
  framing changes as F29's did.
- **Security boundary:** none beyond the standard review: the route is an admin route, and what it
  holds is bounded by the number of buckets it lists, not by a value a request carries. The
  standard review applies, as it did to F29.
- **Why:**
  - The route accumulates every bucket of a listing and renders once at the end, so the gateway
    holds the whole document and every record it was built from. F29 made the usage route render
    inside its paging loop, keeping one page, and added the `Formatter.Flush` that makes that
    possible; the mechanism is in place and this route does not use it.
  - F29's own entry records that radosgw buffers the whole document and sends it with a
    Content-Length, so a route that renders as it reads frames a long listing chunked. Whatever
    this task finds, it inherits that reasoning rather than re-deriving it.
- **Decision:** the route renders each page inside the paging loop, as the usage route now does,
  and holds only what it must across pages. Reason: one shape for both admin listings, and the
  cost of the old one grows with the cluster. Rejected: a cap on the number of buckets held, which
  changes what the route answers.
- **Behaviour:**
  1. A listing of many buckets holds one page, whatever the page count, and the handover happens
     inside the loop.
  2. The document is byte-identical to today's for a listing that fits one page.
  3. A failure part-way leaves the document as F29's route leaves one, and the error is reported
     the same way.
- **Seams:** `Formatter.Flush` and the page sink F29 introduced; this task consumes them, and
  changes neither.
- **Specs:** one page held over a listing of many, bitten by moving the handover out of the loop;
  the single-page document unchanged; the error part-way through. They run on a cluster of each
  release. A user's listing takes its page from `rgw_list_buckets_max_chunk`; the page of the listing of
  every bucket becomes a value a spec may lower. The page that fails does so through `cephtap`.
- **s3-tests (PP-19):** none: no S3 request reaches an admin bucket listing.
- **Exclusions and registry:** a `docs/differences.md` line only if this route's framing changes,
  beside F29's.
- F75 changes a spec of T-12's group 15. **PR:** one. **Brief:** about 15 lines.

### Task F41: cli, the metrics listener bounds the reads net/http makes for it

F30's task review found that the `--metrics-addr` listener has the same unbounded read F30 closed on
the frontend, one listener over. Numbered here before F30's PR merges (PP-12).

- **Layer:** cli. **Cluster:** no.
- **Files:** `serveMetrics` (`internal/cli/serve.go`) and its specs; `docs/differences.md` only if the
  listener's behaviour becomes something radosgw can be compared against.
- **Security boundary:** yes. The listener takes connections from whoever can reach its address, and
  it serves pprof, so an unbounded read there holds a goroutine and a connection for as long as the
  peer stays silent. Adversarial review applies, with the same attacks F30's had.
- **Why:**
  - `serveMetrics` builds `&http.Server{Handler: mux, ReadHeaderTimeout: 10 * time.Second}`
    (`internal/cli/serve.go:893`): no `ReadTimeout`, no `WriteTimeout`, no `IdleTimeout`, and no
    wrapper of the kind F30 added to the frontend.
  - No handler on that mux reads a request body, so a request with a declared body that never
    arrives reaches net/http's own drain in `finishRequest` with no deadline at all — the exact
    mechanism F30 fixed, reached by the same request shape.
  - The frontend's fix is a per-request deadline armed around the handler. The metrics listener does
    not need that machinery: it has no handler that reads a body and none that streams, so the
    server's own fields suffice.
- **Decision:** set `ReadTimeout` and `IdleTimeout` on the metrics server, keeping
  `ReadHeaderTimeout`, and decide `WriteTimeout` deliberately rather than by omission. Reason: the
  smallest change that bounds every read, with no wrapper to maintain on a listener whose handlers
  are fixed and few. Rejected: reusing the frontend's wrapper, which would make the metrics
  listener depend on `internal/frontend` for a guarantee three fields give.
  - **The open question the task must settle, not assume:** whether a pprof profile that legitimately
    takes longer than the write timeout is cut off by it. F30's implementer judged the deliberate
    absence of a write timeout here sound for exactly that reason, and the reviewer agreed. So either
    set no write timeout and say why in a comment, or set one above the longest profile the
    endpoints can produce and show the number. Do not set a round number and hope.
- **Behaviour:**
  1. A request to the metrics listener declaring a body that never arrives has its connection ended
     within the read timeout, with no handler having run.
  2. A request whose headers never finish is ended by `ReadHeaderTimeout`, as today.
  3. An idle kept-alive connection is closed by the idle timeout.
  4. A pprof endpoint that legitimately runs long is not cut off — whatever the write-timeout
     decision, a spec pins it.
- **Seams:** none. The frontend's wrapper is deliberately not reused.
- **Specs:** per release is unnecessary — this listener has no release branch — but say so rather
  than leaving it unstated. A spec per Behaviour, each driving a real connection to a real
  `serveMetrics` listener as F30's `internal/cli` specs do, not a unit test of the struct's fields:
  a field assertion passes on a server nobody serves with.
- **s3-tests (PP-19):** none: the metrics listener is not S3 and no S3 client reaches it.
- **Exclusions and registry:** none. radosgw's own admin and metrics surfaces are not this listener,
  so there is no parity claim to record; if the task finds one, it records it then.
- It is the same mechanism as F30's, and F30's specs are the pattern. **PR:** one. **Brief:** about
  20 lines.

### Task F42: dropped

Whether an upload's owner is decoded at all. Dropped by the owner on 2026-12-23: the value is right and
nothing reads it, so no answer depends on it.

### Task F43: frontend, the timeouts F30 left

F30's adversarial review found two gaps beside the one F30 closed: the post-handler arm reaches a
hijacked connection, and no `WriteTimeout` bounds the responses net/http writes without a handler.
Numbered here (PP-12).

- **Layer:** frontend. **Cluster:** no.
- **Files:** `internal/frontend/deadline.go` and `server.go`, their specs, and
  `docs/differences.md`'s "Timeouts per operation" and 417 entries.
- **Security boundary:** yes, the same one F30 had: the frontend is where untrusted bytes arrive.
  Adversarial review applies, and F30's 21-row attack table is the pattern to extend.
- **Why:**
  - **The hijack.** The deferred `c.arm` runs whatever the handler did, and net/http tests for a
    hijack only after the handler returns (`server.go:2159-2162`), so a hijacked connection carries
    read and write deadlines of `now + request_timeout_ms` — deadlines `hijackLocked` had cleared
    for the hijacker. `(*http.response).SetReadDeadline` and `SetWriteDeadline`
    (`server.go:501-507`) have no hijack guard. Measured by the review: the hijacker's own write
    failed `i/o timeout`, and its read too when the body was unread. No rgw-go handler hijacks
    today, and the non-panic half of this predates F30.
  - **The write.** There is no `WriteTimeout`, so the 417, the 400, the 431 and the 501 that
    net/http writes without a handler go out under no deadline, where beast times each
    `async_write` including the 400 after a failed header read. This is the one place rgw-go is
    looser than radosgw, recorded by F30 as UNREPRODUCED — each such response is under ~200 bytes.
- **Decision:** both are decided by this task, and neither answer is assumed. For the hijack, either
  wrap the `Hijacker` interface so the arm can skip a hijacked connection, or record that rgw-go
  serves no hijacking handler and that a future one must handle its own deadlines — and if the
  latter, say what would catch a handler that forgets. For the write, either set a `WriteTimeout`
  and show it does not cut off a legitimate slow response, or state why per-response bounding is not
  needed given the sizes. Reason: F30's reviewer could not make either stall, so the cost of being
  wrong is low and the cost of guessing in code is a wrapper nobody needs.
- **Behaviour:**
  1. A handler that hijacks gets a connection whose deadlines are whatever the decision says, pinned
     by a spec that hijacks.
  2. The responses net/http writes without a handler are bounded as the decision says, pinned.
  3. Every row of F30's attack table still ends as it ends today.
- **Seams:** F30's `connDeadlines` and the wrapper. This task may change both; it does not change
  what F30 pinned.
- **Specs:** per the decision, plus a re-run of F30's own frontend and cli suites unchanged. A
  timing spec states its margin, as F30's do.
- **s3-tests (PP-19):** none: no S3 client hijacks, and the no-handler responses are not S3.
- **Exclusions and registry:** the `docs/differences.md` lines F30 added are rewritten by whichever
  way this task decides; the looser-than-beast line goes if a `WriteTimeout` lands.
- **PR:** one. **Brief:** about 25 lines.

### Task F44: frontend, a target of `*` with bytes after it is a recorded difference

F30's adversarial review found that `*` with any byte after it answers net/http's 400 with no request id, where
radosgw answers 405 with one. Settled on 2026-12-25: rgw-go records the difference and keeps it.

- **Layer:** frontend. **Cluster:** for the first step alone.
- **Files:** `internal/frontend/nethttp_test.go`; `docs/differences.md`.
- **Security boundary:** none: no code changes. The standard review applies.
- **Why:** net/http parses the target before any handler. It passes a target of `*` alone, and refuses any other
  that does not start with `/` and has no scheme (`parse`, `net/url/url.go`). radosgw's `req_info` splits the
  target at the `?` and answers 405.
- **Decision:** a recorded difference, as F32 settled for the rest of what net/http refuses: only a second HTTP
  parser in front of it would change the answer. No data and no permission is involved, and no known client sends
  such a target.
- **Behaviour:** unchanged. `*` alone still reaches the router (F30).
- **Specs,** over a real connection and with no store: `*?acl` and `*x` answer 400, and `*` alone is served as
  today, in the table of `internal/frontend/nethttp_test.go`.
- **s3-tests (PP-19):** none: botocore cannot send such a target.
- **Exclusions and registry:** one bullet beside F32's in `docs/differences.md`, with radosgw's answer from a run
  on each release, which is the task's first step.
- **PR:** one. **Brief:** about 10 lines.

### Task F45: a copy asks for the tag permission as radosgw's own fix does

WP-31's task review found that rgw-go's copy differs in three places from ceph/ceph#70051, radosgw's fix of the
tagging directive. The owner decided on 2026-12-25: rgw-go does what the fix does, in full and on both
releases, and does not copy what v19 and v20 do without it. One difference is kept, the refusal of a tag
header that no reader could decode.

- **Layer:** op, authz and s3. **Cluster:** yes, both releases.
- **Files:** `CopyObject.VerifyPermission` (`internal/op/copyobject.go`), `verifyWriteHeaders`
  (`internal/op/writeacltags.go`), `writeKeys` and `opKeys` (`internal/authz/env.go`), their specs;
  `docs/differences.md`; `docs/ceph-upstream-bugs.md`'s tagging-directive entry.
- **Security boundary:** yes: authorization, which permission a copy's tags need. Adversarial review applies.
- **What the fix does,** read at its merge commit and at v21.1.2, where the functions are the same. Neither
  v19.2.7 nor v20.2.4 has it.
  - `get_params` holds the request's set under REPLACE, an empty one when the header is absent, and otherwise
    marks the source's tags to be copied
    ([rgw_rest_s3.cc:3977-4001](https://github.com/ceph/ceph/blob/e82ccd0873677ffd0cac1d081ecdea512dbc05bd/src/rgw/rgw_rest_s3.cc#L3977-L4001)).
  - `verify_permission` reads the source and checks `s3:GetObject` on it, or `s3:GetObjectVersion` when the source
    names a version. It then takes the tags the destination will have, the request's or the source's, adds each
    to the environment as `s3:RequestObjectTag/<key>`, checks `s3:PutObject`, and checks `s3:PutObjectTagging`
    when there is a set
    ([rgw_op.cc:6247-6379](https://github.com/ceph/ceph/blob/e82ccd0873677ffd0cac1d081ecdea512dbc05bd/src/rgw/rgw_op.cc#L6247-L6379)).
- **What it means case by case,** which this task follows:

  | copy | keys on both checks | `s3:PutObjectTagging` |
  |---|---|---|
  | COPY or no directive, source without a tag attr | none | not asked |
  | COPY or no directive, source with a tag attr, an empty set too | the source's tags | asked |
  | REPLACE with tags | the request's | asked |
  | REPLACE with an empty header or none | none | asked |

  - A source named with a version gives that version's tags. The destination's permission is
    `s3:PutObjectTagging` all the same, never the version form.
  - A copy onto itself has no exemption: it is judged by the table. One that replaces its tags alone stays 400
    InvalidRequest, which comes before these checks, as today.
  - No permission to read the source's tags is asked. Whoever may read the source and tag the destination gets
    the tags with the copy. radosgw does the same with and without the fix.
  - A refusal is 403 AccessDenied. A source's tag set that does not decode fails the copy under COPY with the
    fix's -EIO, 500 UnknownError, whether or not a policy names a tag. An unknown directive stays 400.
- **Decision:** the fix, for an Allow as for a Deny, with no switch and no wait for rgw-go's floor. Reason: v19
  and v20 let a user whom a policy keeps from tagging write any tag by copying an object that has it, and clear
  tags by a REPLACE without a header. That is a defect their maintainers mended, not a behaviour to match.
- **What a client meets.** One that is allowed `s3:PutObject` alone, and copies tagged objects through radosgw 19
  or 20, is refused by rgw-go with 403. It needs `s3:PutObjectTagging` on the destination. REPLACE, with new
  tags or with none, needs that permission too, so it is no way round. A copy of an object without tags needs
  nothing new.
- **Where rgw-go does otherwise:**
  1. **The one difference kept:** a tag header with a control character or with bytes that are not UTF-8 answers
     400 under REPLACE, where the fix stores it. Storing tags that no reader can decode is no fix.
  2. **The order,** which rgw-go has already and keeps: a requester the destination refuses is told so whatever
     the source is (`docs/differences.md`, "PutObject and CopyObject authorize a request before they read what
     the store holds for it"). The fix judges the destination after the source. Behaviour 3 joins the two.
  3. rgw-go's own checks of the source object's ACL and of the request's lock and ACL headers stay.
- **Behaviour:**
  1. The table above, on both releases, for policies of the bucket and of the identity.
  2. The tags come from the source head the copy has read already, so no copy costs another read, and the set
     judged is the set stored.
  3. The destination is still checked first, without the source's tags. A refusal that no request tag can change
     is answered at once, with the source unread. Under COPY, where a policy that applies names
     `s3:RequestObjectTag`, a refusal waits: the source is read and its own permission checked, and the
     destination is then judged with the tags. If anything about the source fails meanwhile, that requester gets
     the destination's 403 and not the source's error. A first check that allows decides nothing about tags: the
     check with the tags follows the source's.
  4. A malformed tag header under COPY is ignored, as today.
- **Seams:** the set a copy will store goes from `VerifyPermission` to the environment's builder, by the seam S19
  gives a write's tag check.
- **Specs,** on a cluster of each release, and for the evaluator without a store:
  - each row of the table with `s3:PutObject` as the only grant, with `s3:PutObjectTagging` beside it, and under a
    Deny of it; each through a bucket policy and an identity's;
  - a Deny and an Allow of each of the two actions, conditioned on a tag's value: met and not met by the source's
    tags, and by the request's;
  - a source version whose tags differ from the current version's; a copy onto itself with replaced metadata; a
    copy with replaced metadata and kept tags;
  - a source tag set that does not decode: 500 under COPY with nothing written, served under REPLACE;
  - a requester the destination refuses, with a missing source, a missing source bucket and one they may not
    read, with and without a policy on request tags: 403 each time, and the source unread where the refusal
    could not change;
  - a refused copy leaves the destination as it was; malformed headers under each directive.

  Deliberate breaks: the source's tags left out of either check; the permission asked under a Deny alone; an
  empty stored set taken for none; REPLACE without a header not judged; the current version's tags read for a
  named one; the source's error answered to a requester the destination refused.
- **s3-tests (PP-19):** one test for a COPY of a tagged source, one for a REPLACE without a header, one for a
  condition on a tag of the source. Each holds the refused form and the allowed one, so that each fails on
  radosgw 19 and 20: `fails_on_rgw` on both releases. The pin moves in the same task.
  `test_copy_object_replace_tagging_control_character` keeps its 400.
- **Exclusions and registry:** `docs/differences.md` gains an entry of its own that says what a client meets, as
  above. The passages of "A write's ACL and tag headers need s3:PutObjectAcl and s3:PutObjectTagging",
  "CopyObject and CreateMultipartUpload evaluate s3:PutObject with the keys of the ACL and the tags they set" and
  "CopyObject honours x-amz-tagging-directive" that say otherwise change with it. The comments of
  `VerifyPermission` and `writeKeys` too. The registry's tagging-directive entry: its rgw-go line.
- S19 gives the check the seam used here. **PR:** one. **Brief:** about 40 lines.

### Task F46: dropped

memstore applies every request attr over the source's under metadata COPY. Dropped by the owner on
2026-12-23: task T-12 removes memstore.

### Task F47: driver, bucket creation's shard count and upstream's draft clamp

**Part of F86** (the owner, 2026-12-25), whose section binds the group.

**Checked on 2026-12-25: nothing is broken.** `defaultLayout` bounds neither count, as released radosgw's
does, and `ShardsMod` (`internal/meta/bucket_layout.go`) reduces the hash by 65521 before the count, so a
shard it picks always exists and those past 65520 stay empty. The registry entry records that and #72256,
still a draft when last read. What is left is the spec that pins it and one sentence on rgw-go's position.
Only a zone's configuration brings the state.

F28's adversarial review found it. Outside F28's change, and numbered here because PP-12 forbids a
ledger line being a finding's only record.

- **Layer:** driver. **Cluster:** no.
- **Files:** `defaultLayout` (`internal/driver/bucketops.go`) and its specs;
  `docs/ceph-upstream-bugs.md`; `docs/differences.md` only if the decision creates a difference.
- **Security boundary:** none by itself — the shard count comes from the zone's configuration, not
  from a request. The standard review applies. If the task finds a request-reachable route to the
  count, it becomes one and says so.
- **Why:**
  - F28 bounded the shard count a bucket *instance put* carries at `meta.ShardsMax`
    (`internal/driver/metadata_instance.go:406`), and that bound is radosgw's own: `rgw_shards_max()`.
  - Bucket *creation* takes its count from the zone's `bucket_index_max_shards`, or
    `rgw_override_bucket_index_max_shards` when set, and bounds neither — `internal/driver/bucketops.go`
    says so in `defaultLayout`'s comment and cites the registry entry "radosgw clamps a copy of
    `rgw_override_bucket_index_max_shards` that bucket creation never reads".
  - So rgw-go has a bound on one path and none on the other, and **both are parity**: released
    radosgw bounds the instance put and not creation. The asymmetry is radosgw's, reproduced
    faithfully. ceph/ceph#72256 is an unmerged draft that would clamp creation too.
- **Decision:** rgw-go keeps released radosgw's behaviour and does **not** clamp creation. Reason:
  rgw-go's contract is parity with the release floors, not with an unmerged draft; clamping would
  make rgw-go refuse a configuration radosgw accepts, which is a difference a user meets as a
  broken deployment. Rejected: following the draft, which bets on a patch that may change shape or
  never merge. The task's work is therefore to **prove the unbounded count is safe in rgw-go's own
  index arithmetic**, not to add a bound.
- **Behaviour:**
  1. A zone configured with a shard count above `meta.ShardsMax` creates a bucket, as radosgw does.
  2. Every shard computation on that layout stays in range and selects a shard object that exists —
     index writes, reads, listing, and the in-index log. The task states what it checked.
  3. If any arithmetic cannot be made safe without a bound, the decision above is reversed, and the
     reversal is recorded with the arithmetic that forced it.
- **Seams:** `defaultLayout`'s returned layout, consumed by every index path.
- **Specs:** with no store: the layout a new bucket gets at a count above `meta.ShardsMax`, on each release;
  and over that layout, `ShardsMod` at the extremes of the hash, always below `meta.ShardsMax`, with the
  shard objects a listing, a removal and the in-index log name. No spec creates such a bucket on a cluster:
  it would make more than 65,521 objects.
- **s3-tests (PP-19):** none unless the task reverses the decision — the count is zone
  configuration, which s3-tests does not set.
- **Exclusions and registry:** the registry entry gains rgw-go's position on #72256, so a later
  reader does not re-litigate it. Track the PR; a merge in a release rgw-go floors on makes
  clamping parity and reopens this task.
- **PR:** one. **Brief:** about 20 lines.

### Task F48: formatter and admin, a JSON value is never written as invalid UTF-8

F27's round-3 re-review found it (its JSON residual). Deferred out of F27 deliberately: the right
fix depends on the admin-only mechanism F27 introduced, and stacking another escaping change on a
scoping bug was the wrong order. Numbered here because PP-12 forbids a ledger line being a
finding's only record.

- **Layer:** formatter and admin. **Cluster:** no.
- **Files:** `internal/formatter/json.go` and its specs; `docs/differences.md`.
- **Security boundary:** yes. The admin API's JSON is reachable by an untrusted key name — F27
  measured that `validObjectName` admits a NUL and U+FFFF, so `/admin/bucket?index&check-objects`
  carries attacker-chosen bytes into a response document. Every rule for a request-path boundary
  applies, adversarial review included.
- **Why:**
  - F27 closed the XML side: an admin document's character data is written through a predicate
    restated as XML 1.0's `Char` production over runes, so the class is closed rather than an
    accumulating set of byte patterns. That shape change is the lesson the JSON side inherits.
  - The JSON side still writes values through `rgwtext.CString`, which reproduces radosgw's
    escaping byte for byte — and radosgw's output for these inputs is not valid UTF-8, so a strict
    JSON parser rejects the document.
  - The question is therefore the same one F27 answered for XML, and the answer must be the same
    kind: a closed definition, not a patch per character class found.
- **Decision:** the admin API's JSON values are written so the document parses, through the
  admin-only seam F27 established — the formatter carries an unexported `admin` field that only the
  admin constructors set, so S3 responses keep radosgw's bytes untouched. Reason: F27 settled that
  this split is the right one and that it is structurally safe, because `internal/admin` imports
  `internal/s3`, so `internal/s3` cannot import `internal/admin` and cannot reach the admin form.
  Rejected: changing the escaping for every caller, which would break S3 byte parity.
- **Behaviour:**
  1. An admin JSON document whose values hold invalid UTF-8, a NUL, or a non-character parses.
  2. An S3 JSON response, if any path writes one, is byte-identical to radosgw's as before.
  3. The rule is stated as a closed definition over runes, so a character of a kind nobody enumerated
     is handled by the definition rather than by a later round.
- **Seams:** the formatter's admin field and the admin constructors, as F27 left them.
- **Specs:** the invalid sequences through the admin route, asserting the document parses; an S3
  route asserting byte identity; a fuzz target over the value writer if one does not already cover it.
- **s3-tests (PP-19):** none — s3-tests does not exercise the admin API.
- **Exclusions and registry:** `docs/differences.md` records that the admin API's JSON parses where
  radosgw's does not, beside F27's entry for the XML; `docs/ceph-upstream-bugs.md` gains or extends
  the entry for radosgw's unparsable admin output.
- **PR:** one. **Brief:** about 20 lines.

### Task F49: cli, a profile that asks for too long is refused

F41's review found it: F41 added the bounds net/http can apply to the metrics listener, and this is the one it
cannot. The listener is off unless an operator gives `--metrics-addr`, which has had no default since
61e70cc8285, so nobody meets it on a gateway started without the flag.

- **Layer:** cli. **Cluster:** no.
- **Files:** `serveMetrics` and its mux (`internal/cli/serve.go`) and its specs; `docs/differences.md`.
- **Security boundary:** yes: the listener has no authentication, so whoever can route to it chooses the
  duration. Adversarial review applies.
- **Why:** `net/http/pprof` extends the write deadline by the caller's own `seconds`, so `profile?seconds=86400`
  holds a goroutine and the process's one CPU profiler for a day, and `trace` writes all that time. No timeout
  closes it, since the deadline moves with the parameter.
- **Decision:** a `seconds` over 300 is refused. The bound is a constant. Reason: a profile cut short without a
  word misleads whoever asked for it, and a flag would be one more to document for a diagnostic. Rejected: a
  clamp, and leaving out the endpoints that take a duration. radosgw has no such listener to compare with.
- **Behaviour:**
  1. A `seconds` over 300 answers 400 with a text that gives the bound, on `profile`, on `trace` and on every
     other pprof endpoint that takes it.
  2. One at or under it is served as today, the longer write deadline of F41 among it.
  3. A second CPU profile beside a running one gets net/http/pprof's own error, as today.
- **Seams:** the mux's registration in `serveMetrics`.
- **Specs,** over a real connection to `serveMetrics` and with no store: each endpoint over the bound; the bound
  itself accepted, judged without waiting for it; a short profile; a second profile beside one; F41's specs.
  Deliberate break: the bound left off one endpoint.
- **s3-tests (PP-19):** none: this listener serves no S3 request.
- **Exclusions and registry:** a `docs/differences.md` entry: the bound, what the listener shows to whoever
  reaches it, the arguments of the process among it, and that it should be bound to loopback.
- **PR:** one. **Brief:** about 15 lines.

### Task F51: auth, a signed header has one value for the signature and the handlers

F21's review found it, reading every pair of readers that a signature joins. Outside F21's change,
which is about the query, and numbered here because PP-12 forbids a ledger line being a finding's
only record.

- **Layer:** auth. **Cluster:** for the s3-tests run only.
- **Files:** `canonicalHeadersV4` (`internal/auth/sigv4.go`) and its specs; the property spec that
  holds one signature to one reading (`internal/auth/queryagreement_test.go`, F21's);
  `docs/differences.md`; the rgw-go line of the registry entry.
- **Security boundary:** yes, authentication: what a signature covers of the request that is
  served. Adversarial review applies (PP-14).
- **Why,** mechanism only:
  - `canonicalHeadersV4` writes a signed value through `collapseSpace`
    (`internal/auth/encoding.go:81-97`), which shortens each inner run of white space to its first
    character, as SigV4 asks and as radosgw does. The handlers read the header as sent
    (`op.HeaderValue`, `internal/op/request.go:190`). Two values that differ only in the length of
    a run have one signature and are two values to the handler. The registry has radosgw's side:
    "radosgw's SigV4 canonical headers fold runs of spaces the handlers read as sent".
  - A client cannot notice. aws-sdk-go-v2 and botocore shorten the runs in the text they sign and
    send the header as the caller wrote it.
  - **Headers whose answer the run can change,** from the code:
    - `x-amz-copy-source` chooses the object a copy reads (`parseCopySource`,
      `internal/s3/copyobject.go:207`; `partCopySource`, `internal/s3/multipart.go:358`) and is the
      policy key `s3:x-amz-copy-source`, as sent (`copyKeys`, `internal/authz/env.go`).
    - `x-amz-tagging` is the tag set stored, and the `s3:RequestObjectTag/` keys a policy judges
      (`requestTagKeys`, `internal/authz/env.go`).
    - `x-amz-grant-*` name grantees by id or email address (`parseGrantee`,
      `internal/acl/s3xml.go`), and each is a policy key as sent.
    - `x-amz-expected-bucket-owner` and `x-amz-storage-class` are compared whole with a stored name.
    - `x-amz-server-side-encryption-aws-kms-key-id` is a policy key as sent. rgw-go refuses the
      write today, so it matters from the day encryption is served.
    - `x-amz-meta-*`, and any other `x-amz-` header rgw-go stores without reading it, is stored as
      sent (`requestAttrs`, `internal/s3/requestattrs.go`). It chooses nothing.
  - **Headers whose answer it cannot change:** those compared with a fixed word (`x-amz-acl`, the
    directives, the object-lock mode and hold, the SSE-C algorithm), since no such word holds a
    space; `x-amz-copy-source-range`, digits only; the SSE-C keys, whose base64 reader skips white
    space; the copy source's ETag conditions, compared with a stored ETag, which holds no space; its
    date conditions, whose parser takes any run for one; and `x-amz-trailer`, whose reader proves the
    point in its comment (`internal/op/checksumreq.go:109-138`).
- **Decision:** refuse, confirmed by the review. A SigV4 request, by header or presigned, that signs
  an `x-amz-` header whose canonical form is another value, for a run of white space inside it or
  white space at its end, answers 400 InvalidArgument, naming the header and not its value. Every
  signed `x-amz-` header is held to it except a short list, each with its reason beside it:
  `x-amz-meta-*`, `x-amz-trailer`, and the dates that begin with a day's name. Outside `x-amz-` a
  list of headers is held to it, those whose value decides something: the four conditionals (the same
  dates exempt), `Range`, `Origin`, `Access-Control-Request-Method`, `X-Forwarded-Proto`,
  `X-Forwarded-For` and `Referer`. This was first drawn at `x-amz-`; the review's follow-up showed a signed
  `If-None-Match: *` that one added space turned into an overwrite (2026-12-22). That was rgw-go's
  alone: radosgw's frontend drops a space at a value's end, and a probe of both releases was
  answered 412. Reasons:
  - It fails loudly. A copy source and a tag set have a correct spelling, the space percent-encoded.
    A grantee id does not, since the header is not decoded, but an ACL document in the body can name
    it.
  - A list of exemptions covers a header added later without anyone remembering to add it. A list of
    guarded headers would not.
  - The dates are exempt because asctime's form puts two spaces before a one-digit day. One in
    ISO 8601 form is not: its parser scales a fraction by its length, white space included.
  - Outside `x-amz-` the guarded headers are listed instead, since a client may sign any header and a
    run in one that decides nothing is no reason to refuse it. A spec fails when the code reads a
    header by name that neither list holds.
  - `Referer` and `User-Agent` are policy keys whose answer a run can change. `Referer` is held: a URI
    holds no raw space. `User-Agent` is served and documented: it is free text, and the AWS SDK for
    Java v1 signs it.
  - `x-amz-meta-*` is exempt because a run there is ordinary text a client means to keep. What stays
    open is the length of a run in a stored value, as on radosgw, and `docs/differences.md` says so.
- **What each choice costs:**

  | | Refuse (recommended) | Use the collapsed value |
  |---|---|---|
  | A copy source with its spaces percent-encoded, as Amazon documents and botocore always sends | served, runs and all | served, runs and all |
  | A copy source sent raw whose key has a double space; aws-sdk-go-v2 sends what its caller wrote | 400; radosgw copies it | reads the key with one space: 404, or, where that key exists, a copy of the wrong object answered 200 |
  | A raw source with single spaces | served | served |
  | Tags and grants with an unencoded run | 400 | stored, or granted, under another name than the one sent |
  | `x-amz-meta-*` with a run | stored as sent, as radosgw does (exempt) | stored altered, unlike radosgw on the same zone, unless exempt too |

  An object whose name holds a double space stays reachable under both by every other request, since
  its name is then in the path, and by a copy that encodes it. Rejected: the collapsed value, because
  its failure is silent and can be a wrong object. Rejected: refusing at the router, as F21 does for
  the query, because SigV2 signs the raw value and an anonymous request signs nothing, so neither has
  the defect.
- **Behaviour:**
  1. The check is in the verifier, where the header is known to be signed and both of its forms are
     at hand, so the S3 and admin handlers get it from one place, on both releases.
  2. White space is `isSpace`'s set, as `collapseSpace` has it, so a run of a space and a tab counts
     and a lone tab does not. The value judged is the header's last, the one both readers take.
  3. A request the check refuses reaches no op. A malformed copy source keeps the 400 it gets before
     authentication.
  4. SigV2 requests, anonymous requests, browser uploads and unsigned headers outside `x-amz-` answer
     as today. A signed header outside `x-amz-` is held to the check where its value decides
     something, as the Decision lists. One that is only stored and returned (`Content-Type`,
     `Cache-Control`, `Content-Disposition`, `Content-Encoding`, `Content-Language`, `Expires`) is
     served as sent, as `x-amz-meta-*` is.
- **Seams:** none new; one predicate beside `collapseSpace`, and the exemption list beside it.
- **Specs:** on both releases:
  - for each header the first list names, two spaces signed by header and presigned: 400, no op run;
    the same value with one space: served; a copy source and a tag set with their spaces
    percent-encoded: served, and the key and the tags read are the ones encoded;
  - each exempt header with a run: served, a metadata value stored with its run, and an asctime date
    condition honoured;
  - a property spec: for two header sets with one canonical text that the verifier both admits, the
    copy source, tags, grants and policy keys read are equal. It fails with the check removed, and
    with any of those headers added to the exemptions;
  - for each exempt header but `x-amz-meta-*`, its reader gives one answer for a value and its
    collapsed form, over generated values;
  - SigV2 and anonymous requests with a run: served as before.
- **s3-tests (PP-19):** one test: a CopyObject whose source is rewritten, before it is signed, to hold
  a raw double space answers 400, and the percent-encoded source copies the object with the
  double-spaced name. radosgw is expected to serve the first, unless its frontend shortens the run,
  so it takes a known-differences line, and that run settles the registry entry's open question.
- **Exclusions and registry:** `docs/differences.md` records the refusal, its exemptions and what
  `x-amz-meta-*` leaves open; the registry entry's rgw-go line changes, and its status with it if the
  s3-tests run shows radosgw's behaviour.
- **PR:** one. **Brief:** about 35 lines.

### Task F52: op and driver, admin removals decide on the record RADOS holds

Found by C13 on 2026-12-21, while answering which irreversible decisions rest on a cached bucket
record once lifecycle's no longer did ("decide lifecycle's actions on the bucket record RADOS
holds"). The first by reading, not run; the second run on the emulator; the third by reading.

- **Layer:** op and driver. **Cluster:** no.
- **Files:** `removeBuckets` (`internal/op/adminuser.go`); `RemoveBucketAdmin`
  (`internal/op/adminbucket.go`); `PurgeBucket`, `PurgeObjects` and `RemoveBucketBypassGC`
  (`internal/op/adminpurge.go`); a bucket read past the metadata cache, and the purge's claim, on
  the stores of `internal/op/bucket.go`, with opfakes and memstore; `deleteBucket`
  (`internal/driver/bucketops.go`); `PurgeBypassGC` (`internal/driver/purge.go`);
  `ChangeBucketOwner`, `ChownBucket`, `claimRemoval` and `RemoveDanglingEntryPoint`
  (`internal/driver/bucketadmin.go`); `removeEntryPointEntry`
  (`internal/driver/metadata_bucket.go`); their specs; `docs/differences.md`.
- **Security boundary:** yes: whose data an admin request destroys. Adversarial review applies
  (PP-14).
- **Why,** mechanism only. A gateway that was stopped, or that missed a cache notify, holds the old
  record for up to `rgw_cache_expiry_interval`, 900 s by default:
  1. **It destroys another owner's data.** `DELETE /admin/user` with `purge-data` reads each bucket
     in the user's list through the cache, compares the record's owner with the user, and purges
     the bucket. The list still names the bucket when a link to its new owner has not removed the
     entry yet, or failed to. With the old owner in the cached record, the new owner's objects and
     bucket go. `docs/differences.md` promises the bucket is left. The listing is read from RADOS;
     only the owner check is not.
  2. **It destroys data and leaves a bucket nothing removes.** `PurgeObjects` chooses how to delete
     from the record's versioning flag. With a record from before versioning was enabled it removes
     each version's head as a plain object and never touches the key's OLH. On the emulator:
     - every version's data is gone, and the OLH heads and the list entries stay;
     - the removal does not report success: it answers 501 NotImplemented where a key was written
       before versioning was enabled, whose head is now an OLH head, and 409 BucketNotEmpty where
       every key is newer;
     - the bucket stays, and a second purge, on a current record, answers 409 BucketNotEmpty too. No
       request is known to finish it.
  3. **It takes a live bucket's name.** `RemoveDanglingEntryPoint` and `removeEntryPointEntry`
     remove an entry point whose instance the cache says is missing. That takes a cached miss from
     before the instance was stored, as by a metadata put that restores it. The removal is guarded
     by the entry point's version, which the instance's return does not change. The data stays, and
     an admin link restores the name.
- **What closes a link landing after the read:** a read past the cache closes the lost notify, not a
  link between that read and the purge.
  - rgw-go's own links are closed by the removal's claim. `claimRemoval` writes
    `op.RemovingAttr` to the instance under the version read, but only after the purge. Taken before
    it, on the record the owner was judged on, the claim fails when an owner change landed first,
    and every later owner change finds it. `ChangeBucketOwner` without a rename and `ChownBucket` do
    not look at it today; both must refuse it.
  - radosgw's and radosgw-admin's links know no claim and go on. RADOS has no condition across the
    instance and an object, so this is bounded, not closed: the purge reads the entry point and
    the instance again past the cache before each listing page and stops when either names another
    owner, so at most one page of objects, `purgePage`, goes after the link. The instance alone does
    not bound radosgw's chown, which writes the entry point first and the instance last, under the
    version it loaded ([v19.2.7](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/driver/rados/rgw_sal_rados.cc#L704-L750),
    [v20.2.4](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/driver/rados/rgw_sal_rados.cc#L722-L768)):
    the claim can defeat the second write, and the instance then names the old owner to the end.
- **Behaviour:**
  1. Every admin removal that purges, by user or by bucket, with `purge-objects` or `bypass-gc`,
     loads its bucket past the cache and decides on that record: owner, versioning, zonegroup and
     index layout.
  2. The user removal judges the owner on the entry point and on the instance, and leaves the bucket
     when either names another owner: `chownRound` writes the entry point first and the instance
     last.
  3. A purge claims the bucket before it deletes anything. A lost claim judges the bucket again on
     the record as it is now. The entry point is read again after the claim, for a chown between its
     two writes. A purge that stops clears its claim and leaves what it has not deleted; one that
     dies leaves the claim, and the removal's retry takes it over, as today's does.
  4. `ChangeBucketOwner` and each round of `ChownBucket` answer ConcurrentModification on a claimed
     bucket before they write anything. Neither may leave an entry point or an owner's list naming
     an owner the instance does not have.
  5. Before each listing page the purge reads the entry point and the instance again past the cache.
     Another owner in either stops a user removal's purge, which leaves the bucket, warns, and goes on to the next one. A changed
     versioning state goes on with the record as read, so no version is deleted as a plain object.
     A removal by bucket name does not judge the owner.
  6. A bucket that an earlier purge damaged as in Why 2 can be removed: a purge on a current record
     removes a listed version whose data is gone, its index entries and its OLH included.
  7. The two entry point removals read the entry point and the instance past the cache.
  8. The common path pays two reads a bucket, one write moved earlier, and two reads a
     page.
- **Seams:** a method on `op.BucketStore` that loads a bucket by name past the metadata cache, over
  the driver's `getBucketFrom`; memstore answers it as `GetBucket`. V28 needs the instance read past
  the cache on the same store: whichever lands second uses the first's. The claim becomes a step the
  op layer takes before `PurgeObjects`, which `DeleteBucketPurged` then continues.
- **Specs:** on both releases, against the emulator, with two stores on one cluster and the change's
  notify failed (`FailNotify`), the first store's cache shown to hold the old record:
  - a bucket linked to another owner, its entry left in the old owner's list: the user removal
    leaves the bucket and every object;
  - a chown stopped between its entry point and its instance: the same;
  - versioning enabled, with keys from before and after it: both purges leave no data, index or
    bucket;
  - the damage of Why 2, made with the old code's calls: a purge removes the bucket;
  - a link and a chown at each step from the owner's read to the removal, through a hook: rgw-go's
    either lands first, and the bucket stays whole, or is refused having written nothing;
  - a radosgw-style link, a guarded write of the instance that keeps the claim, between two pages:
    no more than the page in hand is deleted;
  - a radosgw-style chown between two pages, which writes the entry point and loses its instance
    write to the claim: the same;
  - a purge that fails partway: its claim is gone, and a link succeeds;
  - an instance stored again after its miss was cached: both entry point removals refuse.
  Deliberate breaks: the cached read put back, the claim taken after the purge, the owner not judged
  again at a page. Each fails its spec.
- **s3-tests (PP-19):** none: the defect needs a second gateway and a lost notify, which s3-tests
  cannot make.
- **Exclusions and registry:** `docs/differences.md`: "Removing a user with purge-data leaves a
  bucket...", whose known gap this closes, stating the one-page bound; the two purge entries and the
  dangling entry point's. Look for radosgw's own form of Why 2 and register it if its purge has it.
- The uncached read is the one that "decide lifecycle's actions on the bucket record RADOS holds"
  added. **PR:** one, or two with Behaviour 6 apart. **Brief:** about 40 lines.

### Task F53: driver, a purge retried after a death mid-removal leaves no object

Found by F52's adversarial review on 2026-12-22, run on the emulator on both releases, on main as
well as on F52's branch.

- **Layer:** driver. **Cluster:** no.
- **Files:** `deleteBucket` (`internal/driver/bucketops.go`); the version removal and its replay
  (`internal/driver/olh.go`, `internal/driver/delete_versioned.go`); `PurgeObjects` and
  `purgeEntries` (`internal/op/adminpurge.go`); `RemoveDamagedVersions`
  (`internal/driver/damaged_version.go`); their specs; `docs/differences.md`.
- **Security boundary:** no: it leaks the space of data the admin asked to destroy. A review
  rereads the OLH steps.
- **Why,** mechanism only. Removing a version takes several writes across the index and the data
  pool. A purge that dies between two of them leaves a version's head, or the key's OLH head, that
  no listing shows any more. The retry lists nothing for it, `DeleteBucketPurged` skips the index
  check by design, and the index that still knew of it goes with the bucket. One or two objects
  stay in the data pool, which no request reaches.
  - Two versions of one key, the purge ended at each of its writes: three of them leave objects, the
    6th to the 8th of the writes F52's review counted (the 5th to the 7th on main).
  - `RemoveDamagedVersions` ended after its first write leaves the same.
- **Behaviour:**
  1. A purge retried after a death at any write of a version's removal leaves no data object of the
     bucket, or answers an error that keeps the bucket.
  2. What finds the leftovers is the index the purge is about to drop: a pending OLH log, a
     pending removal, an instance entry no listing shows. No pass over the data pool.
  3. An entry no request can finish still does not keep the bucket from being removed ("A bucket
     delete refuses a bucket whose index counts an entry no listing shows"); it is logged with the
     object it names.
  4. A purge of a bucket without leftovers pays at most one index read a shard more.
- **Seams:** none new; the finish belongs before `DeleteBucketPurged` drops the index, under the
  purge's hold.
- **Specs:** on both releases, against the emulator:
  - a purge of a key with two versions ended at each write to the index and to the data pool, then
    retried by name and by user: no data, index or bucket left;
  - the same for a delete marker, for a null version under an OLH head, and with `bypass-gc`;
  - `RemoveDamagedVersions` ended at each index write, then a purge: the same.
  Deliberate breaks: the finish skipped; the finish run after the index goes. Each fails its spec.
- **s3-tests (PP-19):** none: the defect needs a gateway that dies between two RADOS writes.
- **Exclusions and registry:** `docs/differences.md`, the admin purge entries. Look for radosgw's
  own form of it and register it if its purge has it.
- **PR:** one. **Brief:** about 25 lines.

### Task F54: op and driver, a purge leaves a bucket another name loads

Found on 2026-12-22 while F52's second review was fixed, and run on the emulator on both releases,
on main as well as on F52's branch.

- **Layer:** op and driver. **Cluster:** no.
- **Files:** `removePurged` (`internal/op/adminpurge.go`); `refuseNamedElsewhere`
  (`internal/op/adminbucket.go`); `deleteBucket` (`internal/driver/bucketops.go`); their specs;
  `docs/differences.md`.
- **Security boundary:** yes: it destroys another owner's bucket.
- **Why,** mechanism only. radosgw's rename writes the bucket's instance and entry point under the
  new name before it removes the old ones, all with one bucket id
  ([v19.2.7](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/driver/rados/rgw_bucket.cc#L1137-L1183),
  [v20.2.4](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/driver/rados/rgw_bucket.cc#L1288-L1334)).
  One that stops between leaves both names loading one index. Neither old record changed, so a
  purge by the old name judges them its own and removes the objects and the index that the new
  name's owner holds. A removal of an empty bucket by the old name takes the new name's index.
- **Behaviour:**
  1. A purge, and a removal of an empty bucket, whose id another entry point loads answers 409
     ConcurrentModification with nothing deleted, and so does one that cannot tell.
  2. After the claim, one read of the instance owner's bucket list and the instance's ACL tell
     whether a rename may have begun, since radosgw's first removes the bucket from the list of the
     ACL's owner
     ([v19.2.7](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/driver/rados/rgw_bucket.cc#L1117-L1122),
     [v20.2.4](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/driver/rados/rgw_bucket.cc#L1268-L1273)).
     When the list names the bucket by this id and the ACL's owner is the instance's, none has, and
     the removal goes on. Only when the list lacks it, or the two owners differ, does the check
     read every entry point of the zone, as a link by id does. The S3 bucket delete can then
     afford it too; the scan's cost is measured on a zone of many buckets.
     It misses a rename whose removal of the list entry failed, by reading: `docs/differences.md`
     states that.
  3. A rename that starts after the check still costs no more than the page in hand once it takes
     the old name; one that stops before that is the window left, which the docs state.
- **Seams:** `refuseNamedElsewhere` serves the link and the purge.
- **Specs:** on both releases, against the emulator: radosgw's rename stopped after each of its
  writes, then the purge by the old name, with `bypass-gc`, and by the old owner's removal: every
  object and the index left, and the new name listing them; a listing that fails: refused.
  Also: no scan for a bucket its owner's list names under the ACL's owner, and one when the list
  lacks it and when the ACL's owner differs. Deliberate breaks: the check skipped; each of the two
  conditions for the scan dropped.
- **s3-tests (PP-19):** none: the state needs a stopped radosgw-admin.
- **Exclusions and registry:** the known gap in `docs/differences.md` goes; the registry's entry on
  radosgw's failed rename gets the purge by the old name.
- **PR:** one. **Brief:** about 25 lines.

### Task F55: driver, a link that finishes radosgw's rename keeps the new name's configuration

Found on 2026-12-22 while F54 was written, and run on the emulator on main.

- **Layer:** driver. **Cluster:** no.
- **Files:** `moveBucket` and `retryable` (`internal/driver/bucketadmin.go`); their specs;
  `docs/differences.md`.
- **Security boundary:** no: only an admin's link reaches it.
- **Why.** radosgw's rename that stops after it wrote the new entry point leaves an instance under
  each name, and clients of both names go on writing
  ([v19.2.7](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/driver/rados/rgw_bucket.cc#L1137-L1183),
  [v20.2.4](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/driver/rados/rgw_bucket.cc#L1288-L1334)).
  A link through rgw-go that finishes it takes the instance under the old name as the content and
  writes it over the one under the new name. Versioning enabled through the new name since is lost.
  After a reshard through the new name, so is the new index layout: F54's review ran it on both
  releases, and the bucket was left on an index that is gone, listing none of its objects. By
  reading, every other setting goes the same way. A retry of rgw-go's own rename compares the two
  instances first (`retryable`, `sameConfig`); this path does not.
- **Behaviour:**
  1. A rename that is no retry and finds an instance under both names compares them before anything
     is written. The owner, the ACL, the bucket's own name and the versions may differ, as radosgw's
     rename changes those. Any other difference, the index layout included, answers 409
     ConcurrentModification with nothing written, as a retry's does.
  2. When they agree, the rename goes on. The bucket keeps the ACL of the instance under the new
     name when that name's entry point already loads it for the new owner; it gets the default ACL
     otherwise.
  3. A bucket whose layouts differ is common, as a reshard needs no operator, so a refusal alone
     would leave the rename unfinished for good. When the new name's entry point already loads its
     instance for the new owner, and the old instance holds no change since the rename copied it,
     the link keeps the new instance and only removes the old name. The task shows how it tells
     that; where it cannot, it refuses.
  4. `docs/differences.md` states the refusal and the way out: the same configuration set through
     both names, then the link again.
- **Specs:** on both releases, against the emulator: radosgw's rename stopped after each of its
  writes, then the link by rgw-go. With versioning, a policy, or the ACL changed through the new
  name; versioning changed through the old; a reshard through the new name; nothing changed.
  Deliberate breaks: the comparison skipped; the layout left out of it; the default ACL always.
- **s3-tests (PP-19):** none: the state needs a stopped radosgw-admin.
- **PR:** one. **Brief:** about 25 lines.

### Task F56: frontend, a header value ends where its last character does

Found on 2026-12-22 by F51's second review, and run against rgw-go; older than F51.

- **Layer:** frontend. **Cluster:** for the s3-tests run and one probe.
- **Files:** `internal/frontend`, where a request reaches the handlers; its specs;
  `docs/differences.md`.
- **Security boundary:** the frontend; adversarial review applies (PP-14).
- **Why.** net/http joins a continuation line to its value with a space, a blank one included, so a
  value followed by a blank continuation line reaches the handlers with a space at its end. A PUT
  with `If-None-Match: *` sent so answers 200 and replaces the object, where `*` alone answers 412.
  radosgw at v19.2.7 and v20.2.4 answered 412 to the SigV4 form on a cluster. The SigV2 and unsigned
  forms were not run there. F51 refuses the form when the header is signed.
- **Behaviour:**
  1. A handler sees every header value without spaces or tabs at either end, however the request
     spelled it. White space inside a value stays as it is.
  2. The trim comes before the signature is checked. A signed value that differs from its canonical
     form at its ends alone is then served by its trimmed value, as radosgw serves it, and F51's
     refusal is left for the runs inside a value. F51's specs, its `docs/differences.md` entry and
     the registry text change with it.
  3. A request without a continuation line costs no allocation more.
  4. Trailers of an aws-chunked body are not this task's: F51's specs pin them.
- **Specs:** through the frontend on a loopback port: `If-None-Match: *`, `If-Match`, `Range` and a
  copy source, each with a blank continuation line of spaces and of tabs, under SigV4, SigV2 and
  no signature; a repeated header; a value of white space alone. Deliberate breaks: the trim
  skipped, limited to spaces, and moved behind the signature check.
- **s3-tests (PP-19):** a raw PUT over an object with `If-None-Match: *` and a blank continuation
  line answers 412 and leaves the object. The probe on radosgw decides whether it needs a marker.
- **PR:** one. **Brief:** about 20 lines.

### Task F57: driver, a retry of rgw-go's own rename settles a reshard made since

Found on 2026-12-22 by F55's author, and run by its adversarial review on the emulator on both
releases, on main as well as on F55's branch.

- **Layer:** driver. **Cluster:** no.
- **Files:** `retryable`, `reconcile`, `keepCopy` and `whyLayouts`
  (`internal/driver/bucketadmin.go`); their specs; `docs/differences.md`.
- **Security boundary:** yes, for the ACL of Behaviour 7, though only an admin's link reaches it. The
  review also rereads which index is taken, since a wrong choice leaves the bucket listing nothing.
- **Why.** A rename of rgw-go's that stops once both instances carry its record, and before the old
  one is removed, is refused for good when either name is resharded before the retry. The versions no
  longer match the record, and `sameConfig` compares the layouts, which nothing an administrator
  writes makes equal. One name lists nothing meanwhile, and the bucket cannot be unlinked, given
  away or removed. Reshards start on their own.
  - After a reshard through the new name, radosgw's retry and then `bucket=<new name>` through
    rgw-go finish it. After one through the old name nothing does, and radosgw's retry leaves the
    bucket on an index that is gone.
  - The same refusal meets a rename that finishes one of radosgw's for another user than the new
    name's, stops after it marked the old instance, and then finds any setting written through the
    new name. The two instances have different owners, which no setting changes.
  - And it meets one that finishes radosgw's for the same user after a reshard through the old name,
    stopped after that mark, once an ACL is set through the new name.
  - A link that finishes a rename keeps the ACL it finds. When radosgw linked the new name to another
    user in between, the bucket becomes the intended user's and the other keeps the owner's grant,
    until a second link of the new name writes the default ACL. F55's author ran it on the emulator.
- **Behaviour:**
  1. A retry whose record does not match both instances compares them as F55's link does. The index
     layout may differ, and is settled by the index objects (`spentLayout`): the later one is taken,
     whichever name was resharded. Neither or both answers 409 with nothing written.
  2. The owner may differ only when the instance under the new name is not yet the rename's owner's.
     The ACL of the instance under the old name, which the rename wrote, then stands. When both are
     that owner's, two different ACLs are two acknowledged writes and answer 409, as now.
  3. Any other difference answers 409 with nothing written, as now.
  4. When the instance under the new name is taken, the old one is only removed, under the version
     compared, and is never written with the new layout. A retry that stops there and meets another
     reshard still goes on.
  5. The 409 tells the administrator in its message and in one warning in the log whether the
     settings or the layouts differ, which settings by name, and the way out (`refuseLink`), as F55
     does for its own refusals. Every refusal of the link that comes before F55's comparison answers
     an empty message today, and each gets one: `retryable`'s, `refuseSecondName`'s (a third name),
     `refuseClaimed`'s for the bucket the request loaded (a removal under way), and the one of a link
     that is not the live rename's own retry (`ChangeBucketOwner`).
  6. A retry whose record matches, and an ordinary rename, cost no read more.
  7. A link that finishes a rename never leaves an ACL whose owner is not the link's user: it writes
     that user's default ACL in the same link, as an ordinary change of owner does. An ACL that names
     the link's user as its owner stands.
- **Seams:** none new; `spentLayout`, `sameSettings` and `refuseLink` serve both paths. A retry's old
  instance carries the rename's record and owner, where the one `keepCopy` removes is untouched.
- **Specs:** on both releases, against the emulator:
  - rgw-go's rename stopped after each of its writes, then a reshard through each name that loads,
    then the retry by the old name and by the new: every object listed, one name left;
  - the same with the retry stopped after each of its writes, a second reshard, and a retry;
  - F55's link that kept the new instance, stopped, run by the new name and stopped, then a reshard;
  - radosgw's rename for another user, the link stopped after its mark, a policy through the new
    name: refused, then done once the policy is set through both;
  - radosgw's rename, a reshard through the old name, the link for the same user stopped after its
    mark, an ACL through the new name: refused, saying why, with a way out run to its end;
  - radosgw's link of the new name to another user before the retry: after one link the ACL is the
    intended user's default, and the other user's GET answers 403;
  - a reshard under way, an old shard left, and a later shard missing: refused, nothing written.
  Deliberate breaks: the layouts compared as settings; the older layout taken; the old instance
  written with the new layout; the owners compared; the ACL found kept.
- **s3-tests (PP-19):** none: the state needs a gateway that dies between two RADOS writes.
- **Exclusions and registry:** `docs/differences.md`: the retry's paragraphs under "Bucket link and
  unlink write differently from radosgw", which say the same configuration through both names always
  settles a refusal; and what is left to refuse, with its way out.
- It reuses F55's comparison. **PR:** one. **Brief:** about 25 lines.

### Task F58: driver, a purge that dies between a head and its tails leaves no tails

Found on 2026-12-22 by F53's author and its adversarial review, and run on the emulator on both
releases, on F53's branch.

- **Layer:** driver. **Cluster:** yes, both releases.
- **Files:** `removeHeadFlagged` (`internal/driver/delete.go`); the finish of a purge
  (`internal/driver/purge_finish.go`); `completeAtomicModification`
  (`internal/driver/headwrite.go`); the bucket's unlisted-version object
  (`internal/driver/unlisted.go`), whose shape the record may take; their specs;
  `docs/differences.md`; `docs/ceph-upstream-bugs.md`.
- **Security boundary:** no: it leaks the space of data the admin asked to destroy. Adversarial review
  applies all the same, since a wrong record would queue live data.
- **Why,** mechanism only. Only the head's manifest names an object's tails. A removal takes the head and
  then queues the tails, so a gateway that dies in between leaves tails that nothing names, and a
  purge asked for again cannot find them.
  - One version of 9 MiB, the purge ended at each write to the index, the data pool and the GC's:
    two deaths leave its two tails, at the index completion and at the GC enqueue after the head's
    removal. F53's finish has one such death, at the enqueue.
  - A head removal that lands and answers a timeout does the same with no death: the purge answers an
    error, and the retry finds no head.
  - radosgw's removal has the same order, by source
    ([v19.2.7](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/driver/rados/rgw_rados.cc#L6085-L6103),
    [v20.2.4](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/driver/rados/rgw_rados.cc#L6699-L6717)).
- **Behaviour:**
  1. A purge retried after a death at any write or after a removal whose outcome was unknown
     leaves no tail that is neither removed nor queued. The data pass of `bypass-gc`
     (`internal/driver/purge.go`) releases an object's tails before its head goes, so it needs no
     record. The ordinary `PurgeObjects` that follows it takes what the pass skips, such as a null
     version on an OLH head, head first, and needs the record under `bypass-gc` too; so does the finish.
  2. What finds them is a record in rgw-go's own object of the bucket, written before the heads go: the
     tails' chain, the GC tag, and the head's name and write tag. The formats radosgw reads stay as they are.
  3. A record is acted on only when its head is gone or carries another write tag. A head still there
     with that tag keeps its tails: the bucket may have been given to another owner since.
  4. Queueing a chain twice under one tag is harmless, a copy's shared tails included. The task shows it.
  5. An object without tails costs no RADOS operation more. For the rest the records of a page go in one
     write, and the task measures it.
  6. The records go with the bucket, after its index. A bucket that is kept drops those it has settled.
  7. A DELETE or an overwrite outside a purge keeps radosgw's order, since a record for each would cost
     every such request a write. `docs/differences.md` says so.
- **Specs:** on a cluster of each release, through `internal/testutil/cephsite`, each write refused, held or
  ended by `internal/testutil/cephtap`, the GC pool's counted too: a version, a null
  version, a multipart and a compressed object over 4 MiB, and a copy sharing its tails, purged with and
  without `bypass-gc` and by user, ended at each write, then retried; the same in F53's finish; the
  removal that lands and times out; a purge that dies, then a link to another owner, whose objects all
  stay readable once the GC has run. Deliberate breaks: the record skipped; written after the head's
  removal; acted on while the head stands.
- **s3-tests (PP-19):** none: the defect needs a gateway that dies between two RADOS writes.
- **Exclusions and registry:** the "Not found" line of "An admin purge finishes the removals an earlier
  gateway left" goes. Register radosgw's own form, unreproduced.
- **PR:** one. **Brief:** about 30 lines.

### Task F61: lint, every case fold under internal/ is the ASCII one

Found on 2026-12-22 by F33's adversarial review (its L2).

- **Layer:** meta, op, s3 and the lint configuration. **Cluster:** no.
- **Files:** `internal/meta/caps.go`, `internal/op/{encryption,objectretention,request,writeacltags}.go`,
  `internal/s3/{askedencryption,auth,copyobject,deleteobjects,listobjects,multipart,requestattrs}.go`;
  `.golangci.yml`; `CLAUDE.md`.
- **Security boundary:** none moves: no request is answered differently. Standard review.
- **Why.** F33 left the calls of `strings.EqualFold` whose literal holds neither `k` nor `s`, since a
  Unicode fold and an ASCII one agree there. On 2026-12-25 there are 19 calls: 18 on request and admin
  paths, and one in `AnonymousOnly`, which serves the specs alone. Each is right only because of its
  operands. A new one with either letter repeats F33's fault, and nothing would flag it.
  - One came since and does hold an `s`: `hasPrefixFold` (`internal/s3/askedencryption.go`), whose
    prefixes start with `x-amz-server-side-` or hold it. It is right because it first cuts the name to the
    prefix's length in bytes: a letter such as U+017F takes two, so the cut name has fewer letters than the
    prefix and never matches.
- **Behaviour:**
  1. Each of those calls is `rgwtext.EqualFold`, with its operands, and any `rgwtext.CString` around
     them, as they are. `AnonymousOnly` compares names that hold an `s`, so it stops refusing a name
     spelled with U+017F; no production handler uses it.
  2. The linter refuses `strings.EqualFold` and `bytes.EqualFold` in `internal/` outside tests, with
     a message that names `rgwtext.EqualFold`. It matches the function, not its text, so a renamed
     import and a function value are refused too.
  3. The rule has no exception outside tests. `internal/policy`, which folds by Unicode on purpose for
     Amazon's reading of a Deny, has had a fold of its own since S32 and calls neither function.
- **How the rule lives beside the managed file.** go-conventions owns `.golangci.yml`, and a converge
  writes its template over the file. golangci-lint reads one configuration and the template has no
  place for a repository's own rules, so the rule goes in that file, as the `wire-suites` rule of
  `depguard` and the `go-ceph` entry of `gomoddirectives` do: `forbidigo` enabled, its pattern and
  its exclusion of tests, each with a comment saying why, as go-conventions asks of a config-level change.
  Every such addition is lost to a converge accepted without reading its diff, so `CLAUDE.md` gains
  a line that names them all and says a converge keeps them. Rejected: a second configuration file,
  which means a second lint run in `make check` and in CI; a change to the plugin's template, since
  the rule is about radosgw and no other repository wants it.
- **Seams:** none new.
- **Specs:** the packages' own suites pass unchanged. Deliberate breaks, each refused by `make lint`:
  a `strings.EqualFold` call in `internal/s3`, one under a renamed import, one passed as a value, and
  a `bytes.EqualFold`; and one in a `_test.go` file, let through. A query name of
  `x-amz-server-side-encryption` spelled with U+017F is not taken for it, before and after.
- **s3-tests (PP-19):** none: no answer changes.
- **Exclusions and registry:** none.
- **PR:** one. **Brief:** about 15 lines.

### Task F62: formatter and admin, XML and HTML text marks the bytes it cannot carry

F48's adversarial review asked for it. F48 gave the admin API's JSON a mark for each byte that is not
UTF-8, and the XML and HTML documents still write one U+FFFD in its place.

- **Layer:** formatter and admin. **Cluster:** no. **Priority:** low.
- **Files:** `xmlCharData` and `needsReplacement` (`internal/formatter/name.go`), which the XML and the
  HTML formatter share; their specs and fuzz target; `docs/differences.md`.
- **Security boundary:** yes: a key name and a tag value reach these documents. Adversarial review.
- **Why:** two names that differ only in such a byte are one name in XML and HTML, where F48's JSON
  tells them apart, and a client that reads XML cannot tell which bytes to send back.
- **Decision:** the mark is F48's, U+FFFD and the byte's two hex digits, upper case. Percent-encoding
  is ruled out for F48's reason: the admin API's arguments decode it.
- **Behaviour:**
  1. In an admin XML or HTML document's text, each byte that is not part of valid UTF-8 is written as
     the mark. So is each byte of the UTF-8 form of a character XML 1.0's `Char` production leaves
     out, a NUL and U+FFFF among them.
  2. Every other character keeps the bytes it has now, a U+FFFD the string holds included.
  3. `<_escaped name="...">` is unchanged: its attribute holds the whole name percent-encoded, and is
     read as a name, never sent back.
  4. The marker of a user's bucket listing is unchanged: F48 writes it percent-encoded in every form.
  5. The S3 API's XML is unchanged, byte for byte.
- **Seams:** none new; the `admin` field F27 and F48 left.
- **Specs:** F48's table of byte strings through both formatters; a control character and a
  noncharacter; the listing routes on both releases, parsed strictly; the fuzz target checks that the
  document parses and that undoing the marks gives the string back, but for a string that holds
  U+FFFD already, which `FuzzAdminJSON` leaves out of that check too.
- **s3-tests (PP-19):** none: s3-tests does not exercise the admin API's XML.
- **Exclusions and registry:** `docs/differences.md`, F27's entry for the text of an XML document, and
  F48's, which says that JSON alone is marked.
- **PR:** one. **Brief:** about 15 lines.

### Task F63: admin, an argument that decodes to nothing is refused

F48's adversarial review found it, and ran it on rgw-go; radosgw does the same by its source at both
tags (`docs/ceph-upstream-bugs.md`, "An admin argument the second decoding empties counts as
absent"). It loses other users' records.

- **Layer:** admin and op. **Cluster:** no.
- **Files:** `ParseArgs`, `Args.String` and the readers beside it (`internal/admin/request.go`); the
  handlers that read a name or a flag that deletes; `usageScope` and `TrimUsage` (`internal/op/adminusage.go`);
  `SetBucketQuota` (`internal/op/adminbucket.go`); the key and subuser ops
  (`internal/op/adminuser_sub.go`); their specs; `docs/differences.md`.
- **Security boundary:** yes, the admin API's arguments. Adversarial review.
- **Why:** a `%` that two hex digits do not follow empties the text it stands in, and one at the end
  is cut off with what follows it. That happens in the query's decoding, which loses the argument's
  name with its value (`uid=%zz`), and in the second decoding `get_string` does (`uid=h%25zz`). The op
  then sees no `uid`, or a shorter one. And `uid=$` and `uid=$$` decode, but parse to a user whose
  tenant, namespace and id are empty, so its string form is empty too. The usage trim reads an empty
  string form as every user and trims every user's records when a `start` or an `end` is given; the
  bucket quota loads its bucket without a tenant, whatever the `uid` said.
- **Decision:** rgw-go differs from radosgw here and refuses. Reading the bytes as they stand was the
  alternative, and it would name a user the client may not have meant. Upstream's fix of the second
  decoding (ceph/ceph#74090) leaves both the first and an argument sent empty, so following it is not
  enough.
- **Behaviour:**
  1. An admin request with an argument that does not decode, in either decoding, answers 400
     InvalidArgument and does nothing. A `%` cut off at the end does not decode. A pair whose name is
     lost is refused too, since which argument it was cannot be told.
  2. An argument that is present and empty once decoded answers 400 wherever an absent one means every
     user, every bucket or no filter. It is never read as absent. For a `uid` the test is on the user it
     parses to, not on its text: one whose string form is empty, as for `uid=`, `uid=$` and `uid=$$`,
     is refused. One that names a tenant or a namespace and no user, `uid=acme$`, is refused on the
     usage show, the usage trim and the bucket info when no `bucket` is given.
  3. The bucket quota refuses a `uid` whose string form is empty too, `uid=` included. An absent one is
     refused there already. `uid=acme$` gives the bucket's tenant there, and on a bucket info that names
     a bucket.
  4. `remove-all` and `purge-data`, empty or bare, answer 400, as `purge-objects`, `bypass-gc` and `fix`
     do now (`destructive`, `internal/admin/bucket.go`): radosgw reads such a flag as true, and a flag
     that deletes says true in words.
  5. An argument whose empty value has a meaning of its own keeps it. The task lists every argument of
     every admin route with what empty means for it, and the list goes to the review. It holds at least:
     - `marker=`, which starts a listing at its beginning, and `email=`, which clears a user's email;
     - `tenant=`, which names no tenant, but for a bucket removal's and a usage request's, which are
       refused;
     - `quota-type=` on a user's quota, which means both quotas; the account quota refuses it already;
     - `access=`, which gives a subuser no permission;
     - every other boolean, which reads as true when it is empty or bare, but for the rate limit's
       `global` and `enabled`, which refuse both already;
     - the names whose presence selects an operation, whatever their value: `subuser`, `key`, `caps`,
       `index`, `policy`, `quota`, `list`, `object` and `sync`, and the metadata API's `key` and
       `myself`.

     An empty value is refused where radosgw reads it as 0, or as an argument that is not there, and so
     acts on more than was asked: the rate limit's four limits, a user's `max-buckets`, the limits of a
     user's and a bucket's quota, a bucket link's `bucket-id`, a bucket removal's and a usage request's
     `tenant`, and a `categories` that parses to none. A value that starts with a NUL is empty. The
     dashboard's own pages, go-ceph's `rgw/admin` and radosgw-admin send none of these empty at either tag.
  6. The order of the work is the usage trim, the bucket quota, the usage show, then every other admin
     route, the metadata API's `key` and the account and realm routes included.
  7. The cap check comes first, so a caller without the cap learns nothing new. The 400's message
     names the argument.
  8. A usage request acts on what it names and no more:
     - a trim that names neither a `uid` nor a `bucket` needs a `remove-all` that is true, dated or not,
       as Ceph's documentation of the trim says at both tags
       ([adminops.rst:261-266](https://github.com/ceph/ceph/blob/v19.2.7/doc/radosgw/adminops.rst#L261-L266),
       [adminops.rst:261-266](https://github.com/ceph/ceph/blob/v20.2.4/doc/radosgw/adminops.rst#L261-L266));
       the 400 tells the operator to add it;
     - a show or a trim that names both answers 400 unless the user owns the bucket, and touches
       nothing;
     - a `tenant` without a `bucket` is refused.
  9. The key and subuser routes answer 400 and change nothing when a `uid` is given and is not the user
     found, by the access key or by a `subuser` of `<uid>:<name>`. With no `uid` both still find the user,
     but the access key does not where such a `subuser` names somebody who does not exist.
  10. Elsewhere an absent `uid` means what it does today, and every argument the rules above do not refuse
      is read as today, a second time where `get_string` does.
- **Seams:** one reader that tells absent, empty and undecodable apart, which every admin route uses,
  so that no handler can drop the difference.
- **Specs:** on both releases, over a table of every admin route and each argument it reads: the two
  undecodable forms in each decoding, `%` at the end, the empty value and the bare name; for each `uid`,
  `$` and `$$` as well; the store and the usage log
  compared before and after. The usage trim with a `start`, an `end`, both and neither. A fuzz target
  over the query: a trim never removes a record of a user the query does not name, of a bucket whose
  owner is not the `uid` it names, or of everyone without a `remove-all` that is true.
  Deliberate breaks: the undecodable value read as empty; the lost pair skipped; the empty `uid` read
  as absent; the `uid`'s text tested and not the user it parses to; `remove-all=` read as true; one
  route left on the old reader.
- **s3-tests (PP-19):** none: s3-tests does not exercise the admin API's query decoding.
- **Exclusions and registry:** a `docs/differences.md` entry, with F48's bullet on a stray `%` reduced
  to a pointer to it; the registry entry's rgw-go line.
- **PR:** one, or two with the usage trim and the bucket quota first. **Brief:** about 25 lines.

### Task F64: op and driver, an unlink and an adoption decide on the record RADOS holds

Found on 2026-12-23 by F57's second review. The unlink was run on the emulator on both releases, on
main; of the adoption only the stale read it rests on was run.

- **Layer:** op, driver. **Cluster:** no.
- **Files:** `UnlinkBucketOwner` and `liveRename` (`internal/driver/bucketadmin.go`); `adoptBuckets`
  and `loadListedBucket` (`internal/op/adminuser.go`); what Behaviour 1 finds; their specs;
  `docs/differences.md`.
- **Security boundary:** no: only an admin's request reaches these. The review rereads each decision
  the search lists all the same.
- **Why.** F52's rule: nothing that is decided for good rests on a cached record. A gateway keeps a
  bucket's record from before another gateway's link until that gateway's notify arrives, and
  indefinitely when it is lost.
  - The cache names alice, and bob has the bucket. An unlink of bob takes it off his list and then
    answers 400, as the cached entry point names alice. The entry point stays bob's and linked, on
    every retry.
  - The cache holds the entry point as unlinked. The same unlink answers success and leaves the same state.
  - `liveRename` judges the record the caller loaded. An unlink during a rename the cache has not seen
    passes the refusal that keeps every other change off the bucket.
  - `loadListedBucket` reads the listed instance through the cache, and `adoptBuckets`' second loop the
    bucket. A bucket just given to the moving user looks like another owner's and is skipped, so the
    move answers success and leaves it out of the account.
- **Behaviour:**
  1. First, a search of `internal/op` and `internal/driver` for every other place that breaks the rule:
     a skip, a refusal that is not retried, an unlink, a removal or an answer of success that rests on
     `GetBucket`, `GetBucketInstance`, `readEntryPoint`, `readInstance` or a record passed in from one
     of them. The PR lists each with its verdict. A write guarded by the version of the record it was
     decided on is within the rule. What is small is fixed here, and the rest gets a numbered task.
     It found six more, fixed here: an unlink of a bucket the cache lacks; an admin's removal of an empty
     bucket the cache lacks or mistakes for an earlier one; a create that meets the creator's former
     bucket; a metadata put's owner and id checks; a usage trim by bucket; an index check with `fix`. What
     rests on a cached user or account is F66 and F67.
  2. A request let through on a cached record that loses a guarded write, or finds the bucket changed, is
     authorized again on the record it goes on with. F64's review found the one that was not: a former owner's
     DeleteBucket removed the new owner's empty bucket.
  3. An unlink reads the entry point past the cache, before it writes the list. One of a user the entry
     point names takes both, whatever the cache holds. One of another user takes the entry off that
     user's list, answers 400, and leaves the entry point alone, as now.
  4. An unlink during a rename answers 409 with nothing written, whatever the cache holds.
  5. An adoption skips a bucket only on a record read past the cache. A read that fails, other than a
     bucket that is gone, fails the move.
  6. A request whose cached record is current pays at most one read more for the entry point and one for
     the instance.
- **Specs:** on both releases, two gateways, the first with its cache on and the second's notifies lost:
  the unlink with alice cached, with the entry point cached as unlinked, and during a rename; the move
  of a user into an account after a link to that user, by an entry with an id and by one without, and
  the second loop after a chown that stopped; each with the uncached read failing.
  Deliberate breaks: each uncached read made a cached one. The review's reproducer prints these states.
- **s3-tests (PP-19):** none: the state needs a second gateway whose notify is lost.
- **Exclusions and registry:** `docs/differences.md`, where the way out of a stale list entry rests on the
  unlink. radosgw reads through its cache by design; register it only if a search finds it decides for good.
- **PR:** one. **Brief:** about 25 lines.

### Task F65: op, a listed bucket that loads nothing does not keep its user from being suspended

Found on 2026-12-23 by F57's second review, and run on the emulator on both releases.

- **Layer:** op. **Cluster:** no.
- **Files:** `ModifyUser` and `suspendBuckets` (`internal/op/adminuser.go`); `UnlinkBucket`
  (`internal/op/adminbucket.go`) and the store method under it (`internal/driver/bucketadmin.go`); their specs; `docs/differences.md`; `docs/ceph-upstream-bugs.md`.
- **Security boundary:** yes: a user whom an administrator cannot suspend goes on being served, and with a
  radosgw beside rgw-go a user's own requests can leave the entry. It gets adversarial review.
- **Why.** A list can name a bucket whose name loads nothing: radosgw's rename stopped before the new
  entry point, or its bucket delete stopped, or lost a race, before the unlink. Suspending the user
  answers 404 NoSuchBucket and stores nothing on the user, whose keys still work. An unlink of the entry
  answers 404 NoSuchKey and clears nothing. After a rename, running it again clears the entry; after a
  delete, only a bucket created again under the name does. rgw-go alone leaves one too: a create whose bucket
  another gateway deletes before the create writes the list, with both notifies lost, keeps the entry
  (`unlinkIfRemoved`, `internal/driver/bucketops.go`, reads the entry point through the cache; a read past it
  would cost every create one).
- **Behaviour:**
  1. Suspending or enabling a user skips, with a warning that names the bucket, a listed bucket whose name
     loads nothing when read past the cache, and changes the user. Any other failure to read or write a
     bucket fails it, as now, once the walk has gone on over the rest of the list: a failure that ended the
     walk at its page would leave the later pages' buckets served for as long as that bucket fails.
  2. Suspending a user writes the user before the buckets. With the skip alone, a user still keeps themselves
     served by changing a bucket at the moment of its write (409), by a list too long to walk within the
     request, or with a record that does not decode. It costs one write of the user for each user newly
     suspended, and a request that fails later leaves the user suspended, to be sent again. Enabling keeps
     the buckets first, so a failure leaves the user suspended.
  3. An unlink of a user from a name that loads nothing takes the entry of that name off the user's list,
     whatever bucket id it holds, and answers as an unlink does. Where the list has no such entry it answers
     404 as now. It writes nothing else: an entry point, or an instance the entry's id names, stays, and the
     log names an instance that is left, since the entry is then the last thing that points to it.
     With `gone-only=true`, an argument of rgw-go's own, an unlink takes off only such a name, and answers 409
     BucketAlreadyExists for one that loads a bucket. An unlink without it takes a live bucket off its owner's
     list with a 200, so the documented command carries it.
  4. A user whose listed buckets all load costs no read more.
- **Specs:** on both releases: radosgw's rename stopped after the list, then a link of the old name; its
  delete stopped after the entry point; a create whose bucket was deleted before its link, the notifies lost;
  each then suspended, enabled, unlinked, and suspended through a
  gateway whose cache lacks the bucket though RADOS has it; a list of two pages with the entry on the first;
  the uncached read failing. Deliberate breaks: the skip on the cached miss; every read failure skipped; the buckets first; the walk
  ended at a failing page.
- **s3-tests (PP-19):** none: the entry needs a radosgw that stops between two RADOS writes.
- **Exclusions and registry:** `docs/differences.md`, the suspension's entry and the way out under "Bucket
  link and unlink write differently from radosgw"; the registry's "radosgw cannot suspend a user whose bucket
  list names a bucket that is gone".
- **PR:** one. **Brief:** about 20 lines.

### Task F66: driver, a user's removal takes only that user's keys

Found on 2026-12-23 by F64's search. Both cases were run on the emulator on both releases, with two gateways and
the second's notifies lost; F64's review ran them again.

- **Layer:** driver. **Cluster:** no.
- **Files:** `RemoveUser`, the releases and `keyHolderOutsideIndex` (`internal/driver/user.go`); a delete at a
  RADOS version (`internal/driver/sysobj.go`); the memstore's `RemoveUser` and the conformance suite; their specs;
  `docs/differences.md`; `docs/ceph-upstream-bugs.md`.
- **Security boundary:** yes: which user an access key id belongs to. Adversarial review applies.
- **Why.** F52's rule: nothing that is decided for good rests on a cached record. With a stale cache:
  - A user's removal deletes the key index of each access key the cached record holds, before the guarded
    removal of the user. A key id that user gave up and another holds by now loses its index. The removal
    then answers 409, and the other user's requests no longer authenticate.
  - A key holder entry cached as missing is not released with its user. No other user can have the key id
    from then on: the entry names a user that is gone, and nothing takes it from one.
- **Behaviour:**
  1. A removal deletes a key index, S3 or Swift, and an email's only while it names the user, compared in the op
     that deletes it. `releaseEmail` compared a version the index of a radosgw write does not have.
  2. A key holder entry is released by what RADOS holds.
  3. A removal the user's version refuses leaves every key working, that user's and the others'.
- **Added by its first review:**
  4. What a write of the user claims while a removal runs is released once the user is gone, by the removal or by
     the write, on a read of the user past the cache. A user made again keeps its keys.
  5. The walk for a key id's holder reads each user past the cache. This was in F67.
  6. An index that does not decode does not keep the removal from the rest.
  7. A bucket list that names a bucket whose instance or entry point names the user refuses the removal.
- **Added by its second review:**
  8. A write of a user releases what it claimed for one that is gone however it ends. Once it writes the user, its
     client can no longer stop the rest of it.
  9. The end of a removal does not cost a user made again the email.
  10. 7 holds for a user in an account, and for a bucket whose name a delete has taken.
- **Specs:** on both releases, two gateways, notifies lost: each case; a key given away between the index's read
  and its removal; each read failing. Deliberate breaks: the index removed whoever it names; the entry read
  through the cache.
- **s3-tests (PP-19):** none: the state needs a second gateway whose notify is lost.
- **Exclusions and registry:** `docs/differences.md`; the registry, where radosgw removes a key index
  whoever it names.
- **PR:** one. **Brief:** about 15 lines.

### Task F67: op and driver, what is done to an account or with a user's record rests on the record RADOS holds

Found with F66 and by its reviews. The first two cases were run on the emulator on both releases, not on a cluster:
the task's first step is to run them there.

- **Layer:** op, driver. **Cluster:** yes, for its specs, which T-12's fixture gives a cluster.
- **Files:** `PutAccount` and `RemoveAccount` (`internal/driver/account.go`); the releases of `PutUser`
  (`internal/driver/user.go`); `joinAccount` and `accountNameTaken` (`internal/op/adminuser.go`); `RemoveAccount`
  (`internal/op/adminaccount.go`); `LinkBucket`
  (`internal/op/adminbucket.go`); reads of a user and an account past the cache on `op.UserStore` and
  `op.AccountStore`, with opfakes; their specs; `docs/differences.md`.
- **Security boundary:** yes: which account and user a bucket or a key id belongs to. Adversarial review applies.
- **Why.** F52's rule, for the rest of what F64's search found. With a stale cache:
  - An account is removed while a user made since is in it: `accountHasUser` skips a user the cache lacks.
    The user stays, and names an account that is gone.
  - A bucket is linked to a user another gateway has removed.
  - A change of an account's email decides on the cached redirect (`PutAccount`, `internal/driver/account.go:211`
    and `:220`). A gateway that holds the redirect as missing drops the email and leaves its index naming the
    account, past the account's removal, and the email is refused to everybody from then on. F66's review ran it on
    the emulator. By reading, a change of the name does the same.
  - Not run: a user joins an account that is gone; two users of an account get one name.
- **Why, a write takes what a later one has again** (F66's reviews; no stale cache needed). A user write ends by
  removing the index of each thing it gave up while that names the user, and does not ask whether the user holds
  it by now. Run on the emulator on both releases:
  - Write A gives up an email, and before its release write B of the same user takes it back. Both answer 200. The
    user holds the email without an index, and another user can then take it: two users, one email.
  - The same with a key's holder entry, which is gone though the key is held. The walk still refuses the id to
    others.
  - The user is removed and made again with the key between A's write of the user and its releases. The new user's
    key has no index and does not authenticate.
  - A key deactivated while another request activates it stays active without an index, until it is deactivated and
    activated again.
- **Why, one more, by reading:** `RemoveAccount` removes an email redirect that carries no version unchecked, whoever
  it names.
- **Behaviour:**
  1. An account's removal takes a listed user for gone only on a read past the cache.
  2. A link reads its new owner, and a join its account, past the cache before anything is written.
  3. An account's email and name redirects are released by what RADOS holds, each only while it names the account
     and is as it was read, one without a version included.
  4. A walk that finds no holder of a name in an account has read each user past the cache.
  5. What a write gives up, an S3 key's index, a Swift key's, an email's or a key's holder entry, goes only while the
     stored user does not hold it, a user made again included. The release reads the user past the cache after it has
     read the index, as it does today for a user who is gone, and keeps what the user holds. A write that has claimed
     and not yet stored looks at its claim again once it has, as F66 left it. So of two writes that switch one key,
     the index ends as the stored user says.
  6. A request pays at most one read more for each record decided on, and one of the user for each thing given up. No
     S3 request pays any.
- **Specs:** on a cluster of each release, two gateways, notifies lost: each case above, and each uncached read
  failing; a deactivation and an activation of one key landing at each step of the other; each of the four things
  given up, taken back by a write and by a user made again, at each step of the release. Deliberate breaks: each
  uncached read made a cached one; a redirect removed whoever it names; the user read before the index.
- **Specs that F66 left,** each for a break of its code that no spec there catches:
  - A user made again between a release's read of the user and its delete gets the index or the entry back. The break:
    a write that finds the user gone releases once and does not settle.
  - An email with capitals keeps its index when it is looked at again after the user's write. The break: compared with
    its case.
  - A write whose client leaves before the user is written ends whole. With T-12's wrapper:
    `tap.On(cephtap.Writes, cephtap.Object("alice")).Before(leave).Send()`, `leave` cancelling the request, and the
    write succeeds. The break: the write is kept from its client only once the user is stored.
- **s3-tests (PP-19):** none: the state needs a second gateway whose notify is lost.
- **Exclusions and registry:** `docs/differences.md`.
- **PR:** one. **Brief:** about 25 lines.

### Task F68: op, a bucket created as its user is suspended is suspended too

Found on 2026-12-23 by F65's review, and run on the emulator on both releases.

- **Layer:** op, driver. **Cluster:** yes, both releases.
- **Files:** the driver's `CreateBucket` (`internal/driver/bucketops.go`); the op's (`internal/op/bucketops.go`); a
  read of a user past the cache on `op.UserStore`, with opfakes; `UnlinkGoneBucket`
  (`internal/driver/bucketadmin.go`); their specs; `docs/differences.md`; `docs/ceph-upstream-bugs.md`.
- **Security boundary:** yes: what a suspended user leaves for others to use. Adversarial review applies.
- **Why.** A user is judged at authentication, and a CreateBucket reads its body after it. A create whose body
  ends after the suspension has answered makes a bucket that is not suspended. With a public ACL anyone writes
  and reads it, the user without a key included, until the suspension is sent again.
- **Other requests that outlive a suspension the same way** (run on Squid, the body held until the suspension had
  answered):
  - a PUT of an object, a PUT of an object's tags and a DeleteObjects are done, in the user's own bucket and in
    another owner's. Each is one request's worth, on a bucket that is then closed or not the user's;
  - a change of settings (tags, ACL, policy) is refused in the user's own bucket, 403 UserSuspended, as the bucket
    is judged after the body. In another owner's bucket that lets the user in, an account's included, it is done:
    a policy written so opens that bucket to others and stays.
  - By reading: a CompleteMultipartUpload and an UploadPart as the object PUT; an admin API metadata put of a
    user with that cap, whose body is read after the same check.
- **Behaviour:**
  1. After a create has written the owner's list, it reads its user past the cache, and suspends the new bucket
     when the user is suspended. F65 writes the user before it walks the list, so either the walk finds the
     bucket or the create finds the suspension. The order in the create binds: list first, then the user.
  2. The create then answers 403 UserSuspended. The bucket stays, suspended, and an enable of the user reaches it.
     What a create does that finds the user gone is F70's.
  3. A user who cannot be read leaves the bucket suspended and fails the create.
  4. An account's bucket is left alone, as a suspension leaves it.
  5. A change of settings judges the user again, from the cache, after its body is read. An object write does
     not: it would cost each one a look, and leaves nothing open.
  6. A create costs one read more, of the user. The read and the suspending write run past the client's disconnect,
     as F72 has the rest of a create do.
  7. The suspending write can lose to the suspension's walk, which writes the same bucket. The create then reads
     the bucket again and retries, and leaves one that is already suspended, or no longer the user's, as it is.
  8. An enable that has passed the bucket's place in the list, or read the list before the create wrote it, and has
     not yet written the user, leaves the new bucket suspended under an enabled user. It fails closed; the enable
     sent again clears it. `docs/differences.md` says so.
  9. A create of a bucket the user already has is judged when it writes the list, as it does for a bucket the list
     lacks, which no walk has reached. One that finds the entry there writes nothing, and is not judged: the walk
     finds that bucket.
  10. `UnlinkGoneBucket` looks at the name once more, past the cache, after it has taken the entry off. A bucket
      that loads and is the owner's gets its entry back, and the unlink answers as for a bucket that is there. That
      covers a rename or a failed delete that ran meanwhile and has ended. One still running is not covered, and
      the text on it in `docs/differences.md` stays. Drop this one if it takes more than a few lines and a spec.
- **Specs:** on a cluster of each release: the create's body held over a suspension; the suspension landing at
  each read and write of the create; one of an account's user; the user's read failing; a suspended and enabled
  user; a policy of another owner's bucket held over the suspension; the read counts; the client gone at the
  user's read and at the suspending write; the suspending write losing to the walk's; an enable at each step of
  the create; a create of the user's own bucket, listed and unlisted; a rename and a failed delete between
  `UnlinkGoneBucket`'s read of the name and its write. Deliberate breaks: the user read before the list is
  written; read through the cache; no retry of the suspending write.
- **s3-tests (PP-19):** none: the state needs an administrator's request inside the client's.
- **Exclusions and registry:** `docs/differences.md`, "A user is suspended whatever the user's bucket list names";
  the registry's "radosgw lets a CreateBucket under way outlive its user's suspension".
- F70 settles what follows the list's write in a create, and F72 lets a create outlive its client. It rests on
  F65's order. **PR:** one. **Brief:** about 25 lines.

### Task F69: driver, a user create writes the user exclusively

**With F74** (the owner, 2026-12-25), in one pull request. Commits: F69, then F74. Each keeps its own specs and
deliberate breaks. One that review stops leaves the branch and becomes a task of its own before the merge. Joined,
beyond the specs of each: a create refused at each of its steps, then its key claimed again.

Found on 2026-12-23 by F66's review, and run on the emulator on both releases.

- **Layer:** op, driver. **Cluster:** yes, for its specs, which T-12's fixture gives a cluster.
- **Files:** `CreateUser` and `writeUser` (`internal/op/adminuser.go`); `PutUser` (`internal/driver/user.go`);
  their specs; `docs/differences.md`; `docs/ceph-upstream-bugs.md`.
- **Security boundary:** yes: which keys a user has, and which user an access key id belongs to. Adversarial review
  applies.
- **Why.** `PUT /admin/user` looks for the user, finds none and stores its record without a condition, as
  `RGWUser::update` does. Two triggers: a gateway whose cache holds the user as missing, since another made it and
  the notify was lost; and two creates of one uid at once. The second answers 200 and replaces the user: its keys,
  email, caps, quotas and account are gone, its key indexes still name it, and the key ids of the record that lost
  stay claimed for a user that does not hold them, so nobody else can have them.
- **Behaviour:**
  1. A create stores the user only when no user object is there, compared in the op that writes it. One that finds
     a user answers 409 UserAlreadyExists, with the user as it was.
  2. A create that lost, or that was refused before it wrote the user, releases what it claimed, each only while the
     user as it now stands does not hold it. The keys and the email of the user that is there keep working. Today a
     create of erin with a key id of her own and an email claimed for another user answers 409 EmailExists, and
     nobody else can have that key id though she was never made (run on the emulator on both releases). Another
     create of the uid may rest on the same claim; it looks at its claims again once it has stored the user, as F66
     left it. One that failed at the user's write any other way keeps its claims, as the user may be there.
     The entry in the account's list of users is claimed too: `writeUserWith` (`internal/op/adminuser.go`) writes it
     before the user, so a refused create leaves it, and it goes unless the user that is there is in that account.
  3. The exclusive condition is the user object's alone. An index left naming a user of this uid that is gone must
     not fail a create once the user is written, and one naming another user refuses it before.
  4. A modify, a key or subuser create and a metadata put write as they do now, a create through a metadata put
     included, which radosgw means as an overwrite.
  5. A create that succeeds costs no read more.
- **Specs:** on a cluster of each release: two creates, one landing at each step of the other, with the same and
  with other keys and emails; a create on a gateway that holds the user as missing; a create after a removal that
  left an index; the client gone at each write; a create refused for its email, whose key id another user can then
  have, also with a second create of the uid at each step of its release; a refused create into an account, whose list
  is then as it was. The spec "stores a new user
  non-exclusively, as RGWUser::update does" goes. Deliberate breaks: the write unconditional; no release after a
  lost create; a release that does not look at the user.
- **s3-tests (PP-19):** none: the state needs two requests at once or a lost notify.
- **Exclusions and registry:** `docs/differences.md`; the registry's "radosgw's admin user create writes over a user
  made since it looked".
- It uses F66's release. **PR:** one. **Brief:** about 15 lines.

### Task F70: driver and op, a change of a bucket's owner and the removal of that owner each see the other

Found on 2026-12-23 by F66's second review, and run on the emulator on both releases.

- **Layer:** driver, op. **Cluster:** yes, for its specs, which T-12's fixture gives a cluster.
- **Files:** the link, the chown and the rename (`internal/driver/bucketadmin.go`); `CreateBucket`
  (`internal/driver/bucketops.go`); `RemoveUser` (`internal/driver/user.go`); `LinkBucket`, `adoptBuckets` and
  the user's removal (`internal/op`); their specs; `docs/differences.md`.
- **Security boundary:** yes: who owns a bucket. A user made later with the uid of one that is gone owns what still
  names it. Adversarial review applies.
- **Why, a change that stopped.** A user's removal asks the user's own bucket list for the buckets whose records it
  reads. A change of owner writes the two lists and the two records apart, and one that stops, as its client leaves or
  its gateway dies, can leave a record naming a user whose list lacks the bucket. That user's removal answers 200 at
  any time later. The writes after which it does:

  | Change | The new owner goes | The old owner goes |
  |---|---|---|
  | link to bob | 1, 2 | 2, 3 |
  | chown to bob | 1 | 3 |
  | rename to bob | 3 to 5 | 4 to 6 |
  | rename, same owner | | 4, 5 |
  | adoption into an account | | 3 |

  After a link that stopped at 2 and both removals, a bob made again deleted the bucket.
- **Why, a change that runs.** A whole create, link or chown to bob between the removal's delete of bob's list and
  its delete of bob ends well, and so does the removal. Bob, read past the cache at the end of the change, is still
  there.
- **Why, no way out.** After a rename to bob that stopped at 3, and bob's removal, alice cannot be removed. Every
  link, unlink and metadata put of the bucket answers 409, and the rename 404 as bob is gone. Only making bob again
  helps.
- **Behaviour:**
  1. From its first write on, a link, a chown, a rename or an adoption runs past its client's disconnect.
  2. The new owner's list names the bucket before any record names that owner, and the old owner's list names it
     until no record names the old one. A change that stops at any write then leaves each user a record names with a
     list that has the bucket. An entry for a bucket another user holds grants nothing.
  3. A change that ends and a removal that ends cannot both succeed: one of them writes what the other's conditional
     write checks. A re-read alone does not close it: the user is still there when the change ends. Which side
     writes is the task's choice, under two constraints: the stored formats stay radosgw's, and an S3 request pays
     nothing. A create is a change too, so its part has to come from the writes it makes already, or from the
     removal.
  4. A rename that stopped and whose new owner is gone has a way out that does not need that user.
- **Outside it:** an unlink that has ended. Nothing stopped or raced there, and the bucket still names a user whose list
  lacks it: F76.
- **What a radosgw beside it does, by source.** Its link and chown load the user once, at the start, and set the list
  entry without a condition, which makes a deleted list again ([buckets.cc:27-43](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/driver/rados/buckets.cc#L27-L43),
  [buckets.cc:27-43](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/driver/rados/buckets.cc#L27-L43)). They never look
  at the user again, so nothing rgw-go writes on the user stops them. Its user's removal deletes the list
  whatever it names and then the user at the version it loaded, and takes a failed check of that version for success
  ([svc_user_rados.cc:592-645](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/services/svc_user_rados.cc#L592-L645),
  [svc_user_rados.cc:566-616](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/services/svc_user_rados.cc#L566-L616)).
  So a change that writes the user keeps the user from a radosgw's removal, but not the indexes and the list
  (registry, "radosgw's user removal reports success over a lost version race, leaving the user without its
  indexes"). `docs/differences.md` says what is left beside one.
- **Specs:** on a cluster of each release: each change stopped after each of its writes, and with the client gone at
  each, then each user's removal, in both orders; each change and a create whole at each step of a removal, and a
  removal whole at each step of each; the stopped rename without its new owner; radosgw's own link and chown beside
  a removal; the read and write counts of a create. Deliberate breaks: the records before the list; the old owner's
  entry taken before the last record; the conditional write made unconditional; the request's own context.
- **s3-tests (PP-19):** none: the state needs an administrator's requests, two at once or one cut off.
- **Exclusions and registry:** `docs/differences.md`, "The admin user routes answer store failures, and keep the
  account users index clean where radosgw leaves entries behind", whose list of what a removal passes loses the
  entries that name this task.
- F72 lets a create outlive its client. This task completes F66's check. **PR:** one, or two with 4 on its own.
  **Brief:** about 30 lines.

### Task F71: driver, a read under way when its record is invalidated is not cached

Found on 2026-12-23 while a flaky spec of the metadata cache was traced for T-12. Seen on the emulator, on
Squid, with the order forced; not run on a cluster.

- **Layer:** driver. **Cluster:** yes.
- **Files:** the metadata cache (`internal/driver/cache.go`); its reads and the gateway's own writes
  (`internal/driver/sysobj.go`); their specs; `docs/differences.md`; `docs/ceph-upstream-bugs.md`.
- **Security boundary:** yes. A request reads an access key's index, the user, the account, the bucket's entry
  point and its instance through this cache (`readIndex`, `GetUser`, `GetAccount`, `readEntryPointFrom`,
  `readInstanceFrom`): whose key it is, whether the user is suspended, who owns the bucket, its ACL, its policy
  and its public access block. Adversarial review applies.
- **Why.** A miss reads the record from RADOS and puts what came back into the cache, whatever happened since the
  read was sent.
  - Another gateway writes the record after the OSD has answered, and this one handles the notify before its
    put. The notify finds no entry to drop, and the put then stores the old record. Nothing drops that until the
    next notify for the record, a lost watch or the end of `rgw_cache_expiry_interval`, 900 s by default.
  - A read sent while the cache is off, at the start or after a lost watch, does the same when the cache comes on
    before its put. The notify of a write in between reached no watch of this gateway.
  - On that gateway a suspended user is then still served, a key whose secret was changed still signs with the old
    one, and a new Deny in a bucket's policy is not applied, though every notify was delivered and acknowledged. A
    deleted key goes on working only when it happens twice, to the key's index and to its user, since each is an
    entry of its own.
- **Behaviour:**
  1. What a read returns answers the request that sent it, whatever was invalidated meanwhile.
  2. It is kept for later requests only when, since the read was sent, no invalidation of its record was handled
     and the cache neither went off nor came on. That holds for a record RADOS does not have as for one it has.
     A read that takes more than one op counts from its first.
  3. An invalidation is whatever drops an entry today: a notify of either op, the gateway's own removal or failed
     write, a drop by name. It counts whether or not there was an entry to drop. The drop of the whole cache, when
     a watch is lost, counts for every read under way.
  4. The gateway's own write counts too, from the moment it changes the cache, so the gap does not open again
     when its own notify fails, which is only logged. What the write leaves in the cache follows rule 2 from the
     sending of the write. A write that may not leave its record drops the entry that is there, since either of
     two writes that cross may be the later one.
  5. No read is shared today: each miss sends its own. Should requests ever join a read under way, one that
     arrives after an invalidation does not take the answer of a read sent before it.
  6. Cost: a hit does what it does today, a miss sends the one read it sends today, and a write sends nothing
     more. A read that is not kept costs the next request for that record one read, as every invalidation does.
     An invalidation of one record keeps no other record's read out, so a site that changes much metadata keeps
     its cache. What is remembered of invalidations goes with the last read or write it concerns, so notifies for
     records nobody is reading or writing leave nothing behind.
  7. Ceph's merged fix for a part of this comes in with it, on both releases:
     [ceph/ceph#69748](https://github.com/ceph/ceph/pull/69748), backported by
     [ceph/ceph#71060](https://github.com/ceph/ceph/pull/71060). A put whose record and the entry that is there both
     carry a version of one tag, the entry's the higher, does not replace it. It drops the entry, where Ceph's fix
     keeps it, since a metadata document put back lowers the record's version. Rule 2 does not cover it: of two reads
     under way, the one sent first may be put last, before the notify of the write between them has come. That fix
     alone would not do for this task: it compares nothing once an entry is erased, for a record that is gone, or
     for one made again under another tag.
- **Seam:** the cache knows of a read before it is sent, and decides and stores in one step under its lock. An
  invalidation between the two would be this defect again.
- **Specs, on a cluster of each release:** two gateways on one site. T-12's wrapper of the real client lets the
  first gateway's read land, runs the spec's own function, and only then gives the gateway the answer. The second
  gateway's write returns once the first has handled its notify.
  - The two orders forced on the emulator before, now here: the write and its notify before the put; the write, then the cache
    coming on, before the put. Each time the held read answers the old record and the next one the new.
  - The first of them with a removal, and with a record made while a read that found none is held.
  - A control object removed while a read is held, which costs the gateway a watch; then the write; then the watch
    back.
  - The gateway's own write while its read is held, its notify and the retries refused; two own writes that
    cross, either landing last; another gateway's write handled between an own write's landing and its put.
  - Two reads of one record held, a write between them, its notify held too, and the older read's answer put last: the
    entry stays the newer one.
  - Another record invalidated while the read is held: the read is kept, and the next request sends nothing.
  - Through the S3 handler: a user suspended, a key's secret changed and a policy's Deny put on the second gateway,
    each while the first holds its read of that record; a key removed while the first holds its reads of the index
    and of the user. The next request is refused.
  - The ops a hit, a miss and a write send, counted.
- **Specs of the cache alone,** which needs no storage: reads and invalidations in random order under `-race`,
  where no entry comes from a read sent before the last invalidation of its record, and none is replaced by an older
  version of its tag; nothing remembered once
  nothing is under way; a benchmark of a hit before and after.
- **Deliberate breaks:** every read kept; an invalidation counted only when it finds an entry; the gateway's own
  write not counted; the cache's coming on not counted, and its going off; the read known to the cache only once
  it has answered; the end of one of two reads of a record forgetting the invalidation for the other; the decision
  and the put taken apart; every record's invalidation counted for all; the versions not compared; those of two tags
  compared.
- **s3-tests (PP-19):** none: the state needs a second gateway and a read held on its way back from RADOS.
- **Exclusions and registry:** the exception in `docs/differences.md`, "Metadata cache invalidation, both
  directions", goes, and the rgw-go line of the registry's "radosgw caches a record that a read fetched before its
  invalidation" says so. rgw-go cannot mend the cache of a radosgw beside it.
- The specs on a cluster are a file of their own. **PR:** one. **Brief:** about 25 lines.

### Task F107: driver, an entry that goes takes with it what is under way for its record

Found on 2026-12-29, when F71's random-order spec failed once in CI. Reproduced on the cache alone: 72 of 4,000 runs
under `-race` failed.

- **Layer:** driver. **Cluster:** no: the order is the cache's own.
- **Files:** `erase` and its callers (`internal/driver/cache.go`), their specs; `docs/differences.md`;
  `docs/ceph-upstream-bugs.md`.
- **Security boundary:** yes, as F71's. Adversarial review applies (PP-14).
- **Why.** F71 compares the version of a put with the entry's, so it compares nothing once the entry is gone.
  1. Two reads fetch version 1556. Version 1557 lands, its notify still to come. A third read fetches 1557 and is
     kept.
  2. The first read is put. It is older, so the entry goes.
  3. The second is put. There is no entry, so 1556 is stored, and served until 1557's notify is handled, or until
     the entry expires when the writer died before it sent one.

  A client can see a suspension or a Deny in effect and then not. An eviction or an expiry between 1 and 3 does the
  same, and so does V28's drop of an entry that a read past the cache found old.
- **Behaviour:**
  1. When an entry goes, whatever took it, no read or write of its record that is under way is kept.
  2. The loss of the whole cache with a watch keeps F71's rule, which counts for every read under way.
  3. Cost: a hit does what it did. The next request for the record sends one read when the only ones that could have
     filled the entry were under way as it went. No other record's read is kept out.
- **Seam:** the one function that removes an entry notes it, so no caller can leave it out.
- **Specs of the cache alone:** the order above, with the older put, an eviction and an expiry in step 2; an eviction
  that keeps no other record's read out; F71's random order, 4,000 runs under `-race`; the benchmarks of a hit and a
  miss before and after.
- **Deliberate breaks:** the entry removed without the note; the note made only by an older put, and only by an
  eviction.
- **s3-tests (PP-19):** none: the state needs reads held on their way back from RADOS.
- **Exclusions and registry:** `docs/differences.md`, "Metadata cache invalidation, both directions", and the rgw-go
  line of the registry's "radosgw caches a record that a read fetched before its invalidation".
- **PR:** one, with V28. **Brief:** about 15 lines.

### Task F72: driver, a bucket creation that fails leaves no index shard behind

**With what was F68's first pull request** (the owner, 2026-12-25), in one pull request. Commits: the create that
outlives its client, which ships alone if the rest is held up, then the index shards. Each keeps its own specs and
deliberate breaks. One that review stops leaves the branch and becomes a task of its own before the merge. Joined,
beyond the specs of each: the client gone at each step of a create from the entry point's write on, the undoing of
a failed link included.

Found on 2026-12-24 by T-12, the first time the spec of a failed creation ran on a real cluster, on both
releases. The in-memory cluster hid it, because its write ends before its caller can give up.

- **Layer:** driver. **Cluster:** yes.
- **Files:** `initIndex`, `CreateBucket` and `discardInstance` (`internal/driver/bucketops.go`); the metadata put
  that calls `initIndex` (`internal/driver/metadata_instance.go`); their specs.
- **Security boundary:** yes: it removes index shards, and a metadata put runs it over a bucket that has entries.
- **Why.** `initIndex` makes the shards side by side under a context that ends at the first failure. A write that
  was with the OSD then returns the context's error, and the OSD carries it out all the same. The shard is not
  counted as created, so nothing removes it. One refused shard of 11 left 6 behind on Squid and 3 on Tentacle,
  one run each. No bucket names them, so nothing ever takes them away. The removal of the others runs under the caller's own
  context, by reading, so a client that leaves during a creation gets no removal at all; `discardInstance` has the
  same, and then the instance stays too.
- **Why, the unlisted bucket** (F68). A client that disconnects between CreateBucket's write of the entry point and its
  write of the owner's list leaves a live bucket in no list. No suspension reaches it, sent before or after, and
  ListBuckets does not show it. With a public ACL an anonymous PUT still answers 200 after two suspensions that
  answered 200. This is rgw-go's own and older than F65; F65's second review reproduced it on the emulator on both
  releases, over a real HTTP server with the gap held open. By reading, radosgw does not stop on a disconnect,
  only when the process dies.
- **Behaviour, the create that outlives its client:** from the write of the entry point on, that write included, a create runs
  past its client's disconnect: the list's write, the look at the entry point after it and the undoing of a failed
  link. A gateway that dies there still leaves the bucket unlisted, as radosgw does.
- **Behaviour, the index shards:**
  1. After a failure no further shard is sent, and the answer of each one already sent is waited for. Then every
     shard this call made is removed, and only then does the caller get the first error.
  2. A shard that was there before the call is never removed, whatever the others answered. radosgw removes it, with
     its entries (`docs/ceph-upstream-bugs.md`, "radosgw removes a bucket's index when a metadata put fails to
     initialize one shard"); rgw-go does not today, and a spec says so.
  3. A shard whose write timed out may have been made or may have been there. For a new bucket, whose id nobody else
     has, it is removed like the rest. For a put over a stored instance it is left and logged with its name.
  4. A caller that leaves changes none of this: the wait and the removals go on without it, within a bound, as the
     claims' clean-up does. The same holds for `discardInstance` and for the removal of the owner's link after a
     failed one.
  5. A creation that made its index and then could not write its instance removes the index when it knows that the
     instance was not stored. Today it returns and leaves all shards, as radosgw does. When it cannot know, it leaves
     them and logs their bucket's id.
  6. A creation that succeeds sends what it sends today.
- **Look for the same shape** in the driver's other groups of writes: a write already sent whose group ended early,
  where what it did matters afterwards. `cleanIndex` is safe, since its removals may land at any time.
- **Specs, the create that outlives its client:** on a cluster of each release, each step held by `internal/testutil/cephtap`, the client gone at the entry point's write and at each step
  after it, over a real HTTP server for the first: the bucket is in the owner's list, a suspension reaches it, and
  an anonymous PUT under a public ACL is then refused. Deliberate break: the request's own context at the list's
  write.
- **Specs, the index shards,** on a cluster of each release, with T-12's wrapper: one shard refused while others are held at the OSD's
  answer; the client gone at the same moment, and gone during the removals; one timed out that landed and one that
  did not, for a new bucket and for a put over a stored one; a put over a bucket with entries, one shard refused:
  every entry stays and the listing is unchanged; the instance's write refused, and timed out. Each looks at the index
  pool itself. T-12's group 7 has the text of the first.
- **Deliberate breaks:** the shards waited for under the group's context; the removals under the caller's; a shard
  that was there removed; a timed out one removed in a put.
- **s3-tests (PP-19):** none: the state needs a failing OSD request, and no S3 request shows the index pool.
- **Exclusions and registry:** the registry's entry on radosgw names this task's second behaviour. An entry in
  `docs/differences.md` for the fifth, and "A user is suspended whatever the user's bucket list names" there no longer
  has the unlisted bucket.
- **PR:** one. **Brief:** about 25 lines.

### Task F73: driver, a system request's upload is held to no quota

**Part of WP-58** (the owner, 2026-12-25), whose section binds the group.

Found on 2026-12-24 by T-12, on a cluster of each release, by a spec that no longer counts the calls of a fake.

- **Layer:** op, driver. **Cluster:** yes.
- **Files:** `PutObject` (`internal/op/putobject.go`, `internal/driver/put.go`); `UploadPart`
  (`internal/op/uploadpart.go`, `internal/driver/mp_part.go`); the parameters between them; their specs.
- **Security boundary:** yes: it decides who is held to a quota. Adversarial review applies.
- **Why.** The op leaves its check out for a system request, and the driver checks again on the bytes it received,
  knowing of no system request. The write answers 403 QuotaExceeded once the bucket or its owner is full. radosgw loads no
  quota for such a request, so neither of its checks refuses it
  ([rgw_op.cc:1411-1415](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_op.cc#L1411-L1415),
  [rgw_op.cc:1648-1652](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_op.cc#L1648-L1652)). It fails closed:
  a multisite peer or another system user is refused, and nobody gets more than their quota.
- **Behaviour:** the op tells the driver that the request is exempt, as a value of the write and not by the identity.
  A client's own request is checked twice, as now. Every other caller of the two driver functions says what it is.
- **Specs, on a cluster of each release:** a system request's object and part over a full bucket quota and over a full
  user quota, with and without a known length; the same four by the bucket's owner, refused; a CopyObject and a
  completion by a system request as they are now. T-12's group 6 has the text of the first. Deliberate breaks: the
  driver's check left out for everybody; the exemption given to an admin who is no system user.
- **s3-tests (PP-19):** none: the suite has no system user.
- **Exclusions and registry:** none; rgw-go then does as radosgw.
- WP-58 mends the same fault and lists two writes more, the POST object and the UploadPartCopy. **PR:** one.
  **Brief:** about 8 lines.

### Task F74: driver, a key named by a user write is indexed even when the stored user has it already

**Part of F69** (the owner, 2026-12-25), whose section binds the group.

Found on 2026-12-24 by T-12, on a cluster of each release.

- **Layer:** driver. **Cluster:** yes.
- **Files:** `PutUser` (`internal/driver/user.go`) and the ops that name a key (`internal/op/adminuser.go`); their
  specs; `docs/differences.md`; `docs/ceph-upstream-bugs.md`.
- **Security boundary:** yes: which user an access key belongs to. Adversarial review applies.
- **Why.** A user write stores the user and then writes the index of each key the stored user did not have. When that
  index write fails, the create answers 500 and the user holds the key. The same request again finds the key in the
  stored user, writes no index and answers 200. The key then belongs to nobody, and every request signed with it is
  refused until the key is removed and made again. radosgw does the same, by source (registry, "radosgw's key create
  answers success on a retry though the key was never indexed").
- **Behaviour:**
  1. A request that names a key, S3 or Swift, and leaves it active writes that key's index, whatever the stored user
     holds. A user write that names none sends what it sends now.
  2. An index that names another user refuses the request, before the user is written, as for a new key.
  3. The email's index stays as it is: it is claimed before the user is stored, so it has no such gap.
- **Specs, on a cluster of each release:** the key's index write refused once and the request sent again, for a user create, a
  key create, a subuser's key and a Swift key: the key signs a request; the index of the retried key naming another
  user: refused; the ops of an ordinary modify, counted. Deliberate break: the index written only for a key
  the stored user lacks.
- **s3-tests (PP-19):** none: the state needs a failing OSD request.
- **Exclusions and registry:** an entry in `docs/differences.md`, as radosgw keeps the dead key; the registry's
  rgw-go line.
- **PR:** one. **Brief:** about 10 lines.

### Task F75: driver, a failed read of the admin API answers with the code of its error

**Part of F40** (the owner, 2026-12-25), whose section binds the group.

Found by T-12 on a cluster of each release: the listings on 2026-12-24, the rest on 2026-12-25 by its group
15. A request that should fail does fail, with the wrong code.

- **Layer:** driver. **Cluster:** yes, both releases.
- **Files:** `Store.List` and `listErr` (`internal/driver/metadata.go`), `ReadUsage` and `TrimUsage`
  (`internal/driver/usageadmin.go`), `IndexStats` and `SyncOwnerStats` (`internal/driver/bucketadmin.go`),
  `ListUserBuckets` (`internal/driver/ownerbuckets.go`), their specs; `internal/admin/usage_test.go`; an
  integration spec in `internal/admin`; `docs/differences.md`.
- **Security boundary:** no. Standard review.
- **Why:** these hand on the client's error, where the reads beside them map it (`op.FromRADOS`), so each is
  answered 500 InternalError whatever its errno. Run on both releases, with `cephtap` refusing the reads:

  | Method | Routes |
  |---|---|
  | `Store.List` | `GET /admin/metadata/<section>` without a key, `GET /admin/bucket` for all buckets, `GET /admin/user?list` |
  | `ReadUsage`, `TrimUsage` | `GET` and `DELETE /admin/usage` |
  | `IndexStats` | `GET /admin/bucket?bucket=` |
  | `ListUserBuckets` | `GET /admin/bucket?uid=`; S3's ListBuckets maps the error itself |
  | `SyncOwnerStats` | `GET /admin/user?uid=&stats=true&sync=true` |

  The other admin reads have no such gap. Not looked at: the admin writes but the trim, and an account on
  Squid.
- **What radosgw answers:**
  - The trim, the metadata listings and the stats sync answer from its error table. For these errors this is
    read from the source:

  | Error | Answer | v19.2.7 | v20.2.4 |
  |---|---|---|---|
  | EIO, not in the table | 500 UnknownError | [rgw_common.cc:352-353](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_common.cc#L352-L353) | [rgw_common.cc:365-366](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_common.cc#L365-L366) |
  | ETIMEDOUT | 408 RequestTimeout | [rgw_common.cc:112](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_common.cc#L112) | [rgw_common.cc:113](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_common.cc#L113) |
  | EPERM | 403 AccessDenied | [rgw_common.cc:89](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_common.cc#L89) | [rgw_common.cc:90](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_common.cc#L90) |

  - The usage, bucket and user listings and one bucket's stats have sent a 200 before such a read
    ([rgw_usage.cc:48](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_usage.cc#L48),
    [rgw_usage.cc:48](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_usage.cc#L48);
    [rgw_bucket.cc:1650](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/driver/rados/rgw_bucket.cc#L1650),
    [rgw_bucket.cc:1816](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/driver/rados/rgw_bucket.cc#L1816);
    [rgw_user.cc:2293](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/driver/rados/rgw_user.cc#L2293),
    [rgw_user.cc:2299](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/driver/rados/rgw_user.cc#L2299)).
    rgw-go answers these with an error document on purpose (`docs/differences.md`, "Admin responses carry a
    Content-Type on every body"). Only its code is wrong.
- **First step:** the spec that asks rgw-go and a radosgw on one site (`rgwpause`, as
  `internal/admin/tagkey_integration_test.go` does) over a usage record that does not decode, for which the
  class answers EINVAL. Run on both releases: the trim answers 500 InternalError here and 400
  InvalidArgument there; radosgw's `GET` answers 200 with a body that ends at `{"entries":[`.
- **Behaviour,** on both releases:
  1. Each method maps its error, so every route above answers with the table's code, for its first read, a
     later one and the trim's removal.
  2. Once a page of the usage listing has been sent, the status stays 200 and the document ends there,
     unclosed, as today. The same holds for the bucket listing once F40 has landed.
  3. A usage object that does not exist holds no records, as today. A usage pool that does not exist stays a
     500 InternalError with the pool's name in the log: the mapping must not make it a 404.
  4. As today: a marker this gateway did not issue is 400 InvalidArgument (`listErr`); a listing with stats
     leaves out a bucket whose stats fail; a missing index shard answers what it does, unless radosgw's
     answer is found to be another.
- **Specs, on a cluster of each release:** the first step's; each method refused with EIO, ETIMEDOUT and
  EPERM, through a route that reaches it; the trim's removal and the read after it; a usage listing's second
  page; a usage object, a usage pool and an index shard that do not exist; a marker from elsewhere. "answers
  the error document when the first page fails" (`internal/admin/usage_test.go`) changes to UnknownError.
  Deliberate breaks: the error handed on, in each method; the missing pool answered 404.
- **s3-tests (PP-19):** none: the state needs a failing OSD request.
- **Exclusions and registry:** the entry "A failed read of the admin API can answer 500 InternalError whatever
  the error" leaves `docs/differences.md`.
- It changes a spec of T-12's group 15. **PR:** one. **Brief:** about 10 lines.

### Task F76: op and driver, a user's removal and a bucket an unlink took off the user's list

Found on 2026-12-23 by F66's second review, and run on the emulator on both releases.

- **Layer:** op, driver. **Cluster:** yes.
- **Files:** the two routes that remove a user (`internal/op/adminuser.go`, `internal/op/metadata.go`); the driver's
  `RemoveUser` (`internal/driver/user.go`), and its walk of the zone's entry points (`refuseNamedElsewhere`,
  `internal/driver/metadata_bucket.go`), if it comes to a walk; their specs; `docs/differences.md`;
  `docs/ceph-upstream-bugs.md`.
- **Security boundary:** yes: who owns a bucket. Adversarial review applies.
- **Why.** `POST /admin/bucket` unlinks alice's bucket: it goes off her list, and its instance and its entry point
  still name her. `DELETE /admin/user` of alice then answers 200, with purge-data too, and the bucket and its objects
  stay. A user made again with her uid owns them. No step fails, stops or races. radosgw does the same (registry,
  "radosgw's user removal with purge-data leaves a bucket an unlink took off the user's list").
- **The same after a chown that stopped.** radosgw's chown takes the bucket off its owner's list first. One that stops
  before it has written both of the bucket's records leaves one that names the removed user: run on both releases by
  the review of T-12's driver specs, 2026-12-24.
- **Decision, the owner's, 2026-12-26:** the removal is refused with 409 naming the bucket, purge-data or not, and never
  deletes it. Somebody unlinked the bucket on purpose, so a purge is no leave to delete it.
- **Cost, and the first question.** The list is what an unlink takes the bucket from, so finding it takes a walk of
  the zone's buckets, a read for each, on every removal of a user. That is an admin request; an S3 request pays
  nothing. The task first settles whether a cheaper way exists. A mark that rgw-go's own unlink leaves would miss the
  buckets radosgw unlinked, and the stored formats stay radosgw's.
- **Behaviour:**
  1. Both routes answer 409 BucketAlreadyExists with the bucket's name, purge-data or not, before anything of the user
     or of a listed bucket is removed. An entry point or an instance that names the user is enough: an unlink leaves the
     user in both records, and a chown that stopped may leave it in one.
  2. A bucket that cannot be read refuses the removal with the store's error.
  3. The way out is a link of the bucket to another user, which works today.
- **Specs, on a cluster of each release:** the sequence above by both routes, purge-data or not, with an unlink by
  rgw-go and one by radosgw-admin: refused, everything as it was; the link to another user, then the removal; a chown by
  radosgw-admin that stopped after its unlisting, and one that stopped between the two records; another user's unlinked
  bucket; a bucket that cannot be read; the reads of a removal, counted. Deliberate breaks: the walk
  left out with purge-data; an unreadable bucket passed; the check after the purge.
- **s3-tests (PP-19):** none: the unlink and the removal are an administrator's requests, and no S3 request shows
  what the removal answers.
- **Exclusions and registry:** `docs/differences.md`, "The admin user routes answer store failures, and keep the
  account users index clean where radosgw leaves entries behind"; the registry entry's rgw-go line.
- It adds to F66's check. **PR:** one. **Brief:** about 12 lines.

### Task F77: driver, a bypass-gc purge stops at its first failed delete

Found on 2026-12-24 by T-12, on a cluster of each release.

- **Layer:** driver. **Cluster:** yes.
- **Files:** `bypassPurge` and `PurgeBypassGC` (`internal/driver/purge.go`); their specs; `docs/differences.md`.
- **Security boundary:** no: what goes is what an administrator asked to have purged. Standard review.
- **Why.** The purge keeps at most `rgw_gc_max_concurrent_io` deletes in flight and says that the first failed one stops new
  ones. It looks for a failure before it waits for room and not after. Each object's head waits in a goroutine of its own, up
  to a listing page of 1000 keys, and every one that waits when a delete fails is sent. With room for one, and the first of
  20 removals refused, the other 19 were sent, on both releases. The purge then answers the failure,
  and the bucket stays without them.
- **radosgw** collects failures only where it waits for everything in flight, once its budget is spent and at the end.
  `radosgw-admin` has a budget, 32 by default
  ([rgw_admin.cc:3519](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_admin.cc#L3519),
  [radosgw-admin.cc:3725](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/radosgw-admin/radosgw-admin.cc#L3725)), so it
  stops at the next wait
  ([rgw_sal_rados.cc:573-580](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/driver/rados/rgw_sal_rados.cc#L573-L580),
  [rgw_sal_rados.cc:594-601](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/driver/rados/rgw_sal_rados.cc#L594-L601)).
  The admin API leaves the budget at 0, so nothing is waited for before the end, every object goes, and only then does it
  answer the failure
  ([rgw_sal_rados.cc:585-589](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/driver/rados/rgw_sal_rados.cc#L585-L589),
  [rgw_sal_rados.cc:606-610](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/driver/rados/rgw_sal_rados.cc#L606-L610);
  registry, "radosgw's admin API bypass-gc removal leaks a tail and runs unbounded"). By source.
- **Behaviour:**
  1. A delete that has waited for room looks for a failure again before it is sent. If there is one it gives the room back and
     is not sent.
  2. The pass looks before it reads the next object's head, so the rest of a page is not read for nothing.
  3. What is in flight when a delete fails runs to its end and is waited for: at most `rgw_gc_max_concurrent_io` deletes, the
     failed one among them. The purge then returns the first failure recorded, as now.
  4. An object whose tails went in part keeps its head and its entry, as now, and a retry finishes it. The bucket stays
     and its claim is given back, as now.
  5. A purge in which nothing fails sends what it sends today.
- **Specs, on a cluster of each release,** with T-12's wrapper: room for one and the first of 20 removals refused once every
  head is read: one removal sent, the other objects served, and a retry removes the bucket (T-12's group 6 has the text of its
  first half); room for three, one refused while two are held: the two end and no fourth is sent; an object of more tails
  than there is room for, its first release refused: no other tail after those in flight, the head stays; the heads read
  after a failure, counted. Deliberate breaks: the second look left out; the room kept, with which the purge never returns; the
  look before the next head left out.
- **s3-tests (PP-19):** none: the state needs a failing OSD request, and the purge is an administrator's.
- **Exclusions and registry:** `docs/differences.md`, "The admin bucket removal with bypass-gc deletes every tail, and with a
  bound", gains that a failed delete stops the removal, and what radosgw's two callers do. The registry's entry stays.
- **PR:** one. **Brief:** about 6 lines.

### Task F78: op, an S3 DeleteBucket whose upload's abort loses every race answers 409

Found on 2026-12-24 by T-12, on a cluster of each release.

- **Layer:** op, driver. **Cluster:** yes.
- **Files:** `DeleteBucket.Execute` (`internal/op/bucketops.go`); `abortMultiparts` (`internal/driver/mp_abort.go`); their
  specs; `docs/differences.md`; the registry entry's **rgw-go** line.
- **Security boundary:** yes, the request path. Adversarial review applies (PP-14).
- **Why.** A DeleteBucket aborts the bucket's uploads before it claims the bucket. The abort of one removes the upload's
  record under the version it read, and gives up with a plain ConcurrentModification once parts that arrive meanwhile have
  overtaken 15 removals. `Execute` takes every plain ConcurrentModification for a lost race that another delete won, and
  answers 204. The bucket stays whole. In the run, one part arrived before each of the 15 removals. The driver answers every
  other race a removal of a bucket loses with a refusal of its own, by reading.
- **radosgw** does the same, by source: its abort gives up with ECANCELED after 15 tries, the bucket's removal hands that on,
  and the op makes it a success (registry, "radosgw's bucket delete answers success when the abort of an upload loses every
  race").
- **Behaviour:**
  1. Such a DeleteBucket answers 409 ConcurrentModification, and the bucket, its entry in the owner's list and the upload
     that was not aborted stay. Sent again once the parts have stopped, it answers 204 and the bucket is gone.
  2. No plain ConcurrentModification from the store is a success of DeleteBucket any more. The task first lists every answer
     the driver's removal can give and shows that none stands for a bucket that is gone; one that does gets an answer of its
     own, and stays a success.
  3. The admin API's removals and an AbortMultipartUpload answer what they answer now.
- **Specs, on a cluster of each release,** with T-12's wrapper: a part before each of the 15 removals, through the op and
  through S3: 409, the bucket loads, and a retry removes it (T-12's group 6 has the text of the first half); a part before 14
  of them: 204, and the bucket is gone; two DeleteBuckets at once: one answers 204 and the bucket is gone. The spec on a fake,
  "answers success when the store lost an entry-point race", goes: no store answers so. Deliberate breaks: the mapping to a
  success put back; the abort's answer dropped by the driver.
- **s3-tests (PP-19):** none: the state needs 15 parts, each between two requests of one abort.
- **Exclusions and registry:** `docs/differences.md`, "A bucket delete aborts its multipart uploads under their completion
  lock": its last item goes and the 409 is a difference; the registry entry's **rgw-go** line.
- **PR:** one. **Brief:** about 5 lines.

### Task F79: what only multisite uses is removed

The review of WP-56 found on 2026-12-24 that rgw-go serves `rgwx-uid` by half. The owner decided the same day to remove
it, since multisite is excluded, then had the code searched for more of the kind and added what was found.

- **Layer:** auth, op, admin, s3, driver. **Cluster:** yes, for item 3.
- **Security boundary:** yes: items 1, 2, 4 and 5 decide who a request acts as, what secrets it is shown and which buckets
  it reaches. Adversarial review applies (PP-14).
- **Why.** Multisite came in with code ported whole. It is served by half, tested by nothing real, and in part it widens what
  a system user may do.
- **Behaviour,** on both releases:
  1. **`rgwx-uid`** (`internal/auth/identity.go`, `verifier.go`, `browserupload.go`). A system user's request that names in
     it the user or account it acts for is refused with 501 NotImplemented, on the S3 and the admin API, header-signed,
     presigned and by form, for SigV4 and SigV2. Only radosgw's connection to another zone sends it
     ([rgw_rest_conn.h:226](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_rest_conn.h#L226),
     [rgw_rest_conn.h:236](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_rest_conn.h#L236)).
     - The refusal comes after the signature is verified, so it tells nobody else that a key is a system user's. A signed
       CORS preflight, whose signature is not compared, ignores the parameter, as today.
     - Another user's, and an empty one, are ignored, as in radosgw.
     - A request's owner is then always its own user or account. Rejected: ignoring it for a system user, which would store
       the named user's data as the system user's and say nothing.
  2. **`GET /admin/realm/period`** (`internal/admin/realm.go`) goes, and answers as its excluded POST does. Zones and
     `radosgw-admin` pull a period with it
     ([rgw_period_puller.cc:35](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_period_puller.cc#L35),
     [rgw_period_puller.cc:36](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_period_puller.cc#L36)), and
     for them it hands a system user the cloud tiers' secrets unmasked. The dashboard does not call it. It calls the realm
     getters and `/admin/config?type=zone`, which stay.
  3. **The bucket index log** (`logData` and `logOp`, `internal/driver`). No index operation asks for an entry, whatever the
     zone's `log_data` says. rgw-go trims no such log.
  4. **A bucket for another zonegroup** (`bucketZoneGroup` and `checkExisting`, `internal/op/bucketops.go`). A system user's
     CreateBucket is held to this zonegroup as any other user's.
  5. **Another zonegroup's bucket** (`redirectForeignBucket`, `internal/op/bucketops.go`) is 301 PermanentRedirect for every
     request but GetBucketLocation: for a system user on the master zonegroup, and for a copy whose source is here.
  6. **`update-type`** on `PUT /admin/metadata` (`internal/op/adminmetadata.go`): `update-by-version` and
     `update-by-timestamp` are 501 NotImplemented, and nothing is stored. Rejected: ignoring them, which would overwrite a
     newer entry. `always` and no `update-type` store as today, and any other value is still refused. The reply headers
     `RGWX_UPDATE_VERSION` and `RGWX_UPDATE_STATUS` go. Its status codes stay.
  7. **`Rgwx-Mtime`** (`setSystemMtime`, `internal/s3/putobject.go`) goes from the replies to a system user's writes.
  8. **`x-amz-replication-status`, `x-rgw-replicated-from` and `x-rgw-replicated-at`** (`setReplicationHeaders`,
     `internal/s3/getobject.go`) go from GetObject's and HeadObject's replies. A copy still drops the attributes behind them.
- **Stays,** since a single zone needs it: reading the realm, zonegroup, zone and period at startup; every stored field and
  class argument, zone traces included, which the formats shared with radosgw hold; a system user's exemption from quotas,
  the usage log, bucket name rules and a read-only zone, since the dashboard's own user is one; the replication actions in
  policies, which must still load.
- **Specs:** each item on both releases, and what it leaves alone. For item 1 also a bad signature with the parameter, still
  403 for a system user's key and another's alike. Item 3 on a cluster whose zone has `log_data` set: writes, deletes,
  versions and uploads leave no log entry, and a radosgw reads the bucket. Deliberate breaks: each removal undone; in item
  1 the parameter ignored, the refusal before the signature's verdict, and the preflight refused.
- **s3-tests (PP-19):** none: its clients send none of these, and it has one zonegroup.
- **Exclusions and registry:** `docs/exclusions.md`, "Multisite", lists all eight, and no longer says that the dashboard
  calls the period getter. Each `docs/differences.md` entry that describes one is rewritten or removed, and so are the
  registry's **rgw-go** lines on them. Announce it to rgw-rs.
- **PR:** three: item 1; items 2, 4 and 5; items 3, 6, 7 and 8. **Brief:** about 25 lines.

### Task F80: s3, GET ?replication says that a bucket has no replication

Found on 2026-12-24 in the search for what only multisite uses. `docs/exclusions.md`, "Multisite", says that the subresource
answers the not-found error radosgw returns for a bucket without a configuration. rgw-go has no handler for it and
answers 501 NotImplemented, and radosgw has no such error: it answers 200 with an empty document
([rgw_op.cc:1263-1266](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_op.cc#L1263-L1266), [rgw_op.cc:1500-1503](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_op.cc#L1500-L1503)).

- **Layer:** s3, op. **Cluster:** no. **Security boundary:** no.
- **Why.** The Ceph dashboard asks for it whenever it shows a bucket
  ([rgw.py:524](https://github.com/ceph/ceph/blob/v19.2.7/src/pybind/mgr/dashboard/controllers/rgw.py#L524), [rgw.py:638](https://github.com/ceph/ceph/blob/v20.2.4/src/pybind/mgr/dashboard/controllers/rgw.py#L638)), and any error but ReplicationConfigurationNotFoundError fails the
  whole request ([rgw_client.py:1164-1169](https://github.com/ceph/ceph/blob/v19.2.7/src/pybind/mgr/dashboard/services/rgw_client.py#L1164-L1169), [rgw_client.py:1181-1186](https://github.com/ceph/ceph/blob/v20.2.4/src/pybind/mgr/dashboard/services/rgw_client.py#L1181-L1186)). Corrected on 2026-12-24 by the
  build: this alone opens no bucket's page. The dashboard asks the S3 API for JSON, and rgw-go writes XML, so the page fails
  at an earlier request (`docs/exclusions.md`, "Costs accepted, collected"). By reading, not run on a dashboard.
- **Behaviour,** on both releases: `GET /bucket?replication` is 404 ReplicationConfigurationNotFoundError, as AWS answers
  and as the dashboard takes for "none", for whoever `s3:GetReplicationConfiguration` lets read it. Anyone else is refused as
  for the other bucket subresources, and a missing bucket is NoSuchBucket.
  - A bucket whose record holds a sync policy, from a former multisite setup, answers the same: rgw-go replicates nothing.
  - Rejected: radosgw's 200 with an empty document, which AWS's clients never see.
  - PUT and DELETE stay 501 NotImplemented.
- **Specs:** the answer; a requester without the permission; a missing bucket; a record with a sync policy; PUT and DELETE. Deliberate
  breaks: the route unbound, the permission not asked.
- **s3-tests (PP-19):** one test merged into `jhoblitt/ceph`'s `rgw-go-s3tests`: a new bucket's replication is not found.
- **Registry:** a `docs/differences.md` entry, for radosgw answers 200. `docs/exclusions.md`, "Multisite", gives rgw-go's
  answer as its own, and its line on the dashboard's replication tab is checked again. Announce it to rgw-rs.
- **PR:** one. **Brief:** about 15 lines.

### Task F81: frontend, a connection ends with a chunked body that ends in a trailer or an error

Found on 2026-12-24 by F32's runs of malformed chunked bodies, and run on Go 1.27.3 and 1.27.5
alike. F32's review ran a prototype of the rule in the frontend and found the timeout of 0 and the
drain below.

- **Layer:** frontend. **Cluster:** for the specs through the S3 handler.
- **Files:** the handler's wrapper and its body (`internal/frontend/deadline.go`), the connection's
  wrapper (`internal/frontend/framing.go`), the server's hooks (`internal/frontend/server.go`), their
  specs; one cluster spec in `internal/s3`; `docs/differences.md`.
- **Security boundary:** the frontend, and where a request ends on its connection. Adversarial
  review (PP-14).
- **Why,** mechanism only:
  - When net/http refuses the trailer of a chunked body, rgw-go keeps the connection and serves what
    stands behind the refused line as the next request. Run: a GET behind a trailer line without a
    colon, and one that is itself a trailer section too long for net/http, each reached a handler and
    was answered. A proxy that takes those bytes for a trailer never saw that request.
  - It happens when the handler reads the body to its error. net/http then marks the body closed
    without its end ([transfer.go:866-879](https://github.com/golang/go/blob/go1.27.5/src/net/http/transfer.go#L866-L879)).
    In the plain case `writeHeader` sees that and ends the connection
    ([server.go:1456-1464](https://github.com/golang/go/blob/go1.27.5/src/net/http/server.go#L1456-L1464)).
    `EnableFullDuplex` (`internal/frontend/deadline.go:47`) skips that block, and the close that
    follows returns early on a closed body
    ([transfer.go:1003-1011](https://github.com/golang/go/blob/go1.27.5/src/net/http/transfer.go#L1003-L1011)),
    so nothing ends the connection. A plain net/http server closes it.
  - Go knows it: [golang/go#81143](https://github.com/golang/go/issues/81143), which it classes as
    hardening, fixed on its master by [CL 822644](https://go.dev/cl/822644) on 2026-08-28. Go 1.27.5
    does not have the fix, by the runs.
  - net/http, plain or not, takes for valid a trailer line, or the end of the trailer, with a bare LF,
    and a name with a space in it. The bytes behind are then an ordinary next request to it, and may
    be part of the trailer to a stricter reader.
- **Decision:** the connection ends after a request whose chunked body ended in an error, or in
  anything but the CRLF of an empty trailer section. Reason: what two readers may place differently is
  where the request ends, and a closed connection carries no next request, which is F31's reason too.
  It needs no parsing of ours. Rejected:
  - judging the trailer's lines, which is a second parser whose reading could differ from net/http's;
  - leaving full duplex off, which brings back what it is there for (below);
  - waiting for Go's fix, which covers the refused trailer and the bare LF and not the name.
- **What shows it.** Run as a prototype outside the product, over a handler that reads all, part and
  none of the body:
  - `Trailer` of net/http's own request is not nil once its body has ended in anything but that CRLF.
    It must be compared with nil and not by its length: a bare LF alone gives an empty map.
  - The wrapper serves a copy of the request, whose `Trailer` stays nil, so it is the original that
    is read.
  - A refused trailer leaves `Trailer` nil. The body's read then returned an error that is not
    `io.EOF`, which the wrapper sees.
  - A body the handler left unread is read by net/http after the handler has returned, so `Trailer` is
    known only once net/http is done with the request. The prototype judged it when the connection
    became idle (`http.StateIdle`), which is too late for a drain (below). An error in that read ends
    the connection today.
  - It is judged where a read of the body returns, and once more when the request is done, and never
    where the answer is written: a handler may read in one goroutine and write in another.
  - A request that announces a trailer in its header and sends none has a `Trailer` as well, and its
    connection ends needlessly. Accepted.
- **Behaviour:**
  1. After such a request no byte behind its body reaches a handler or is answered, net/http's own
     `400 Bad Request` included, whatever the answer was and whether or not it was already written.
     Closing the connection is not enough: net/http may hold the next request in its buffer, and runs
     its handler on a closed connection.
  2. The rule holds whatever the timeouts are. With `request_timeout_ms=0`, which the frontend accepts,
     the wrapper returns before it wraps the body (`internal/frontend/deadline.go:48`), and in the
     review's prototype hidden requests still ran. So the body is wrapped always, and the timeout
     decides only whether a deadline is armed.
  3. The answer itself is delivered whole, as F31's is, and a drain does not change that.
  4. When the body's end is known before the answer's header is written, the answer carries
     `Connection: close`. Otherwise the connection ends without it.
  5. A chunked body that ends in the CRLF of an empty trailer section keeps its connection, a request
     pipelined behind it included. So does every other request that keeps it today.
- **Seam: the close and a drain.** F31's close waits for the client to take the answer, and rests on
  no connection that ended being idle (`framing.close`, its comment). One judged at `http.StateIdle`
  is: net/http stores the state before it runs the hook
  ([server.go:1889-1908](https://github.com/golang/go/blob/go1.27.5/src/net/http/server.go#L1889-L1908)).
  `Shutdown` closes idle connections under the server's lock, and a second Close cuts the first one's
  wait. The review's prototype lost the end of an answer so: 3.2 of 6.3 MB arrived behind a valid
  trailer, where behind F31's two framings all of it did.
  - What must hold: only the connection's own goroutine waits, never one that holds the server's lock,
    and no Close of `Shutdown`'s cuts that wait. `Close`, when the drain expires, still does.
  - `Shutdown` forgets an idle connection once it has called its Close
    ([server.go:3340-3352](https://github.com/golang/go/blob/go1.27.5/src/net/http/server.go#L3340-L3352)),
    and `Close` then cannot reach it. So a Close of `Shutdown`'s must not be noted and left for later:
    a client that never reads its answer would hold the process past the drain.
  - What was built, and run: the connection is judged and closed before it is idle, where net/http
    clears the write deadline behind `finishRequest`
    ([server.go:2168-2176](https://github.com/golang/go/blob/go1.27.5/src/net/http/server.go#L2168-L2176)).
    `Shutdown` waits for it as for a request in flight, and `Close` ends it when the drain expires.
- **The other listeners.** The admin API is served by this frontend, so the rule covers it. The metrics
  listener (`internal/cli/serve.go`) is a plain net/http server without full duplex: it ends the
  connection after a refused trailer, and serves what stands behind one that net/http takes, a bare LF
  or a name with a space among them. It serves metrics and pprof, and no S3 or admin request, so the
  rule leaves it out, and `docs/differences.md` says so.
- **What full duplex buys, and what goes with it:**
  - It has the answer sent before net/http reads what the handler left of the body, as beast does.
    Without it that read comes first, and a client that sends slowly holds its answer back.
  - The block it skips does two things more. It refuses to drain more than 256 KiB, which
    `finishRequest` still does: with 300 KB unread the connection ends in both. And it puts
    `Connection: close` in that answer, which rgw-go's lacks. The task adds it where the handler has
    returned before the header is written, or records the difference.
  - `Expect: 100-continue` with the body unread, and HTTP/1.0 with and without keep-alive, were run and
    end or keep the connection as plain net/http does. An HTTP/1.0 request with a Transfer-Encoding
    ends it here and not in plain net/http: that is F31's rule.
- **Cost:** a client that sends HTTP trailers opens a connection for each such request. The SDKs'
  checksum trailers are not HTTP trailers: they stand in the aws-chunked body, before the end of the
  HTTP body
  ([httpchecksum.py:225](https://github.com/boto/botocore/blob/1.40.0/botocore/httpchecksum.py#L225);
  aws-sdk-go-v2 writes them in its body's reader too, by reading). Run: botocore 1.44.3's uploads with
  a checksum trailer and `Transfer-Encoding: chunked` kept their connection.
- **When Go's fix arrives** the rule stays, for the name and for a trailer that Go takes and another
  reader does not. A Go bump reruns the specs; nothing is removed for it.
- **Specs,** over raw TCP. The hidden request's path is one that nothing else asks for.
  - On the frontend with a handler that reads all, part and none of the body, on a plain and a TLS
    listener: behind a line without a colon, a trailer section over 4 KiB that is itself the request, a
    bare LF for the whole trailer, a bare LF in a trailer line, a name with a space, a valid trailer and
    a chunk error, the hidden request's handler never runs, and after the answer come no bytes but the
    end of the connection.
  - All of those with a request timeout of 0 too.
  - A drain that begins while the client has read half of an answer of several MiB behind a valid
    trailer: the whole answer arrives, on a plain and a TLS listener, and `Serve` returns.
  - Through the S3 handler, on a cluster, on both releases: a PutObject, which streams its body, and a
    PutBucketPolicy, which buffers it, each with a hidden DELETE of an object that is there afterwards.
  - Kept: a well-formed chunked upload, two on one connection, one pipelined behind another, and an
    aws-chunked upload with a checksum trailer.
  - Deliberate breaks: the refused trailer not judged; `Trailer` judged by its length; the copy's
    `Trailer` judged; `Trailer` judged only when the handler returns; the connection closed without
    the next handler being stopped; the body not wrapped at a timeout of 0; `Shutdown`'s Close cutting
    the wait; `Connection: close` alone, set after the answer was written.
- **s3-tests (PP-19):** none: its client cannot send a malformed trailer.
- **Registry:** `docs/differences.md`: the connection ends after an HTTP trailer, where radosgw keeps
  it after a valid one, as run on both releases. `docs/exclusions.md`: nothing. Announce it to
  rgw-rs.
- **PR:** one.

### Task F82: op, a client's malformed chunked body is a 4xx

Found on 2026-12-24 by the same runs, on both releases beside radosgw.

- **Layer:** s3, op, driver, admin. **Cluster:** yes.
- **Files:** the frontend's wrapper of the request's body (`internal/frontend/deadline.go`) and of its
  connection (`internal/frontend/framing.go`), below every handler; specs there, in `internal/s3` and
  in `internal/admin`; `docs/differences.md`. The mappers of the body's errors need no change
  (`internal/op/parambody.go`, `internal/s3/bucket.go`, `internal/admin/metadata.go`,
  `internal/driver/stripe.go`): each passes an S3 error through as it is.
- **Security boundary:** yes: it is what an untrusted client's body reaches. Adversarial review.
- **Why.** Each mapper knows only `io.ErrUnexpectedEOF`, a body cut short. Any other error of
  net/http's chunked reader passes up unmapped and is answered 500 InternalError, which counts as a
  failure of the server's, and which SDKs retry. A PutObject and a PutBucketPolicy were run with each:

  | The body | rgw-go | radosgw, both releases but where said |
  |---|---|---|
  | a bare LF behind a chunk size; the size `0x4` | 500 | 400 InvalidArgument |
  | a size that is no hex number, is empty, is `-1` or is over 64 bits | 500 | 500 UnknownError |
  | chunk data without its CRLF; a CR inside a chunk line | 500 | 500 UnknownError |
  | a bare LF behind the last chunk's size | 500 | 400 InvalidArgument on v20.2.4; no answer in 4 s on v19.2.7 |
  | a size of 17 digits with leading zeros; an extension of 5000 bytes; 20 of 1000 bytes | 500 | read as a valid body |
  | a trailer line without a colon | 500 | 409 BucketAlreadyExists |
  | a trailer name with a space | stored, 200 | 409 BucketAlreadyExists |
  | a trailer line ended by a bare LF, then a stall | 500 at the timeout | 500 UnknownError on v20.2.4; no answer in 4 s on v19.2.7 |
  | a body cut off inside or behind a chunk | 400 RequestTimeout | 404 NoSuchKey |

  No failed write stored an object, or left one in the data pool, 9 MiB bodies included. The two rows
  that differ by release do so however the bytes are split into packets, run three times for each of
  five ways: v19.2.7 answers them only when more bytes follow the body, and then as v20.2.4 does.
- **Decision:** 400 InvalidArgument for every one that is 500 today. radosgw's answers are no model:
  they are Boost error codes read as errnos (`docs/ceph-upstream-bugs.md`, "radosgw's beast frontend
  passes Boost error codes off as errno"). Amazon S3 documents no error for a malformed chunked
  Transfer-Encoding, and what it answers was not run. Of the codes it documents
  ([Error responses](https://docs.aws.amazon.com/AmazonS3/latest/API/API_Error.html)),
  InvalidArgument is general and 400, and it is what rgw-go answers a malformed aws-chunked body
  (`internal/auth/chunked.go`) and radosgw the first row. Rejected: IncompleteBody, which S3 defines by
  the Content-Length; RequestTimeout, which SDKs retry, and the same bytes fail again.
- **Behaviour:**
  1. An error of the request's own body that is net/http's verdict on its framing is 400
     InvalidArgument, on every route that reads a body: streamed, buffered, a form and the admin API.
  2. The error is told apart where the body is taken, before any other reader wraps it, and not by its
     text: net/http's errors have no type. A store's failure never passes there, stays 5xx, and is
     never relabelled, one that wraps the same text included.
  3. As today: a body cut short is 400 RequestTimeout; a read that times out ends the connection
     without an answer; a canceled request and a failed connection keep their errors; the verdicts of
     the reader that checks signatures and checksums pass through. `http.ErrBodyReadAfterClose` is our
     own fault and stays 5xx.
  4. The same holds inside the trailer. There net/http hides all three: a timeout, a cut and a failed
     connection come back as the untyped errors of a malformed trailer
     ([transfer.go:930-961](https://github.com/golang/go/blob/go1.27.5/src/net/http/transfer.go#L930-L961)),
     so today the first is a 500 at the timeout, and by 1 it would be a 400. The body's error does not
     tell them apart, but the connection does: its wrapper sees every read (`framingConn.Read`). So when
     a read of the connection failed during the read of the body, that failure is the verdict: a timeout
     ends the connection, an end of the stream is 400 RequestTimeout, and anything else is the failed
     connection's. Run: it holds, plain and under TLS. A read that returns bytes and an error together
     has the error left out, which the next read returns again, so that a body that is whole and
     malformed stays malformed when the client's end comes with its last bytes. The connection must end
     behind a trailer that timed out, by F81's rule: net/http holds its bytes, sets the idle connection
     a new deadline and would serve them as a request.
  5. Nothing is stored, as today. What the connection does is F81's.
- **To settle in the task:** the trailer name with a space. rgw-go stores the object, since net/http
  takes the line for valid; radosgw refuses it. Proposal: keep serving it and record it, since F81 ends
  the connection and the body itself was whole.
- **Specs:** on both releases: each row of the table on a PutObject and a PutBucketPolicy, with the
  answer and nothing stored, and on a POST object's form, malformed among its fields, since a chunked
  form is 411 behind them; one row on an upload's part, a DeleteObjects and an admin metadata PUT; a
  trailer that stalls, one that is cut off and one whose connection is reset; a store failure during a
  chunked PutObject stays 5xx. Deliberate breaks: the mapping put where a store's error passes; a body
  cut short mapped with the rest; a timeout inside the trailer answered.
- **s3-tests (PP-19):** none: its client frames its own chunks.
- **Registry:** `docs/differences.md`: the answers above, and what rgw-go refuses and radosgw stores,
  the leading zeros and the long extensions, which net/http bounds. `docs/exclusions.md`: nothing.
- **PR:** one.

### Task F83: denc, a map that repeats a key decodes as Ceph's does

Found by F38's audit on 2026-12-25, on main, and numbered here (PP-12). Nothing is known to store such
a record.

- **Layer:** denc and meta. **Cluster:** no.
- **Files:** `internal/denc/containers.go`; `DecodeManifest` (`internal/meta/manifest.go`); the decoders
  of the maps in the table and their specs.
- **Security boundary:** none while no client and no admin can store such a record. The values decide a
  key's validity and an object's layout, so a path that stores one raises the task's rank and its review.
- **Why:**
  - Ceph decodes a `std::map` or a `flat_map` whose key or value lacks denc traits with
    `decode(m[k], p)`
    ([encoding.h:1102-1112](https://github.com/ceph/ceph/blob/v19.2.7/src/include/encoding.h#L1102-L1112)
    at v19.2.7,
    [encoding.h:1103-1113](https://github.com/ceph/ceph/blob/v20.2.4/src/include/encoding.h#L1103-L1113)
    at v20.2.4): the last value wins, decoded into the earlier one, so a field that it omits, for its
    struct version or for a flag in its body, keeps the earlier value.
  - `denc.DecodeMapLast` replaces the value whole. Run: a user info that holds one access key id first at
    version 4, inactive, and then at version 2 is inactive to ceph-dencoder at both floors and active to
    rgw-go.
  - `DecodeManifest` reads both its maps with `denc.DecodeMap`, which keeps the first value. Run: of two
    parts at one offset ceph-dencoder keeps the second and rgw-go the first. The second also keeps the
    first's explicit pools when it has none, at current versions: `rgw_bucket` reads them only under a flag
    ([rgw_bucket_types.h:130-138](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_bucket_types.h#L130-L138) at v19.2.7,
    [rgw_bucket_types.h:130-138](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_bucket_types.h#L130-L138) at v20.2.4).
  - 12 of the 37 maps in the records our decoders read differ. The rest agree: they have denc traits,
    omit no field on any condition or are multimaps; one is carried whole, undecoded. The access keys, the
    manifest's two rows and the lockers were run; the others are read from `encoding.h` and the values'
    decoders.

  | Map | rgw-go keeps | Ceph also keeps from the earlier value |
  |---|---|---|
  | `RGWUserInfo` access keys | the last | the active flag, the creation date |
  | `RGWUserInfo` Swift keys | the last | the same; Swift is not served |
  | `RGWObjManifest` objs | the first, where Ceph keeps the last | the bucket's explicit pools, when the later one's flag is off, and what older versions of the bucket and the object omit |
  | `RGWObjManifest` rules | the first, where Ceph keeps the last | the override prefix |
  | `RGWZoneParams` placement pools | the last | the extra data pool, the index type, the storage classes, the standard class's compression type when the later one names none below version 7, the inline data flag |
  | `RGWZoneGroup` zones | the last | what versions 2 to 8 added, but the id |
  | `RGWZoneGroup` placement targets | the last | the storage classes, the tier targets |
  | `RGWZoneGroupPlacementTarget` tier targets | the last | the S3 or Glacier configuration, when the later one's type has none, and what later versions added |
  | `RGWPeriodMap` zonegroups | the last | what versions 2 to 6 added, but the id |
  | `rgw_bucket_dir` entries | the last | what later versions added; the OSD builds the reply from a map |
  | `rgw_cls_usage_log_read_ret` usage | the last | the payer, the S3 Select usage, the usage map under a version 1 entry; the OSD builds the reply from a map |
  | `cls_lock_get_info_reply` lockers | the last | the socket address, when the later one's length is 0; the OSD builds the reply from a map |

  - By reading, nothing stores such a record. Both gateways encode from maps, which hold a key once. JSON
    that repeats an access key id, a `metadata put` of a user included, becomes one key, the last, in
    `decode_access_keys`
    ([rgw_common.cc:2638-2643](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_common.cc#L2638-L2643)
    at v19.2.7,
    [rgw_common.cc:2694-2699](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_common.cc#L2694-L2699)
    at v20.2.4). A manifest is built in a map by every write. A `metadata put` takes attrs as raw bytes,
    so an admin can store an ACL, a lifecycle configuration or user policies that repeat a key, but
    those maps agree. What remains is a write to RADOS itself.
- **Decision:** a repeated key decodes into the value already held, and the manifest's two maps decode
  that way too. Reason: the rule is part of the format, and one helper carries it for every map.
  Rejected: refusing the record, since radosgw reads it; recording the difference instead, since it
  decides a key's validity.
- **Behaviour:**
  1. In every map whose key or value lacks denc traits the last value of a repeated key wins, the
     manifest's two included.
  2. A field that the later value omits for any reason, its struct version or a flag, a type or a length
     in its body, keeps the earlier value's, in nested structs too. The lockers are left out: we carry the
     address as bytes, and no reply repeats a locker.
  3. A map whose key and value both have denc traits, and an unordered map, keep the first value, as now.
  4. A record that repeats no key decodes and re-encodes as before.
- **Seams:** a value decoder that starts from a given value, beside the one that starts from the default.
- **Specs:** per release, goldens of ceph-dencoder's re-encoding: a user info with one access key id at
  version 4, inactive, then at version 2; a manifest that repeats an offset among its objs, the first part
  with explicit pools and the second without, both at current versions, and one among its rules, the
  second rule at version 1; a zone group that repeats a zone, the second at an older
  version.
- **s3-tests (PP-19):** none: no S3 request stores such a record.
- **Exclusions and registry:** none. `DecodeMapLast`'s comment states the difference today and
  `docs/differences.md` has no line for it; the fix ends the difference, and the comment's sentence goes
  with it.
- **PR:** one, since the helper and its users change together. **Brief:** about 25 lines.

### Task F59: driver, an S3 bucket delete takes the OLH heads its index still names

Found by V42's adversarial review on 2026-12-22, and in a second form by V24's lifecycle-and-listing work. An
admin purge has removed these heads since 6183983141e (`finishPurge` and `removeKeptHeads`,
`internal/driver/purge_finish.go`). The S3 bucket delete runs neither, and leaves them.

- **Layer:** driver. **Cluster:** yes, both releases.
- **Files:** `deleteBucket` (`internal/driver/bucketops.go`); `removeKeptHeads` and what it calls
  (`internal/driver/purge_finish.go`); their specs; `docs/differences.md`; `docs/ceph-upstream-bugs.md`.
- **Security boundary:** yes: it removes data-pool objects by names read from an index, and radosgw's
  rename can leave that index another bucket's too. The quota side is untouched: such a head holds no data and
  no count includes it.
- **Why,** mechanism only. An OLH head holds a key's `user.rgw.olh.` attrs and, when the null version is
  there, its data. Two ways leave one without a version:
  - V42's DELETE on a bucket never versioned keeps the head, an OLH entry that holds no version and the version
    marker, since removing any of them loses or hides a write that follows.
  - The delete of a key's last version cannot clear the head while a pending attr is on it, and nothing comes
    back for it (`clearOLHHead`, and `clearVersionlessOLH` for `checkRemoval`). Such an attr is left by a relist
    whose init was cut by its backstop or by a stalled call, by a link or unlink of unknown outcome that never
    landed, and by a gateway, rgw-go or radosgw, that stopped between an init and its link. radosgw's own last
    delete leaves the head in the same way.

  No listing shows either and no count holds them, so the S3 delete succeeds, drops the index and leaves one
  object a key in the data pool, named by nothing. radosgw's does the same.
- **Decision:** the S3 delete runs the purge's last pass, `removeKeptHeads`, for the OLH heads alone, once the
  bucket's instance is gone and before its index goes. Reasons: the index names every such head, whoever left
  it, so nothing needs to be recorded when a clear is refused; and after the instance has gone no request
  reaches a key, so a pending attr protects nobody. Before it, the removal can still be refused and the bucket
  put back, and a write of a key whose OLH entry stands without its head is acknowledged and never listed.
  Rejected: a removal by the DELETE; a pass over live buckets, which races every writer the head is kept for; a
  wait for the attr to expire, an hour by default.
- **Behaviour:**
  1. After an S3 bucket delete no OLH head without a null version's data is left of a key whose OLH entry the
     index held, whatever pending attrs the head has and however old they are. An admin removal leaves none
     either, as today.
  2. A delete of the last version inside `rgw_olh_pending_timeout_sec` of a cut init, then the bucket's, leaves
     what the same two leave once the attr has expired: nothing.
  3. Each removal is guarded on the head as read. One that changed is read again, a bounded number of times. A
     head that is gone is passed over.
  4. A head that holds a null version's data is kept and logged with its key, since an S3 delete promises to
     remove an empty bucket and no more. A head that does not decode, an entry that does not decode and a
     failed removal are logged too, and stop nothing: the bucket is gone by then.
  5. Until the instance goes nothing is removed. A writer whose link lands before the count leaves its key
     listed and the delete answers 409, and a delete refused for any reason leaves every head as it was.
  6. A gateway that dies in the pass leaves the heads it had not reached, as it leaves the index and as a
     purge's does.
  7. The pass costs one index read a shard for a bucket whose index holds no more than a page.
  8. A head whose read fails once the bucket has gone is read again, a bounded number of times, by both removals. A
     failure that outlasts them leaves the head, and the log names its pool and object, since no retry finds it.

     Found on 2026-12-25 by the adversarial review of T-12's owner rows for the driver (its F2), and run again with EIO
     on both releases. A versioned key `k` whose one version a removal cut short left in no listing; `purge-objects`;
     the second read of `k`'s OLH head, `removeKept`'s, refused with EIO once. The purge answers success, the bucket and
     its index are gone, and the head stays: 0 bytes and four attrs. The one line it logs names bucket and key.
- **Seams:** `removeKeptHeads` serves both removals. The purge's also takes what the index names of versions and
  a null version's data; the S3 delete's does not.
- **Specs,** on a cluster of each release, through `internal/testutil/cephsite` and `cephtap`:
  - a key deleted at `null`, at no instance and at both on a bucket never versioned, then the bucket deleted by
    S3 and by the admin API with and without `bypass-gc`: no data, index or bucket object left;
  - a last version deleted while a pending attr stands, left by a relist cut by its backstop, by a stalled init
    and by a gateway stopped before its link, rgw-go's and radosgw's: the head gone after the bucket delete,
    with the attr young and with it expired; the same with the clear of `checkRemoval`;
  - a live writer's init that stands at the clear and whose link lands after: the key listed, 409, and after
    its delete the bucket goes;
  - an init that lands between the pass's read of a head and its removal: read again, and removed; a null
    write's head write there: kept and logged;
  - more keys than a page, over several shards; a head already gone; one that does not decode;
  - a delete refused after its claim, then a write of the key by either gateway: listed and served;
  - a bucket another name loads: refused, every head left (F54);
  - the index reads of a bucket without OLH entries: one a shard;
  - a read of the head that EIO refuses after the instance went, once and every time, under each removal: nothing
    left, and the head left with its object in the log.

  Deliberate breaks: a failed read passed over; the pass before the instance goes; the index dropped before the
  pass; a pending attr that keeps the head; the guard on the head left out; a head with data removed.
- **s3-tests (PP-19):** none: no S3 request shows the data pool.
- **Exclusions and registry:** `docs/differences.md`: "An S3 delete of the bucket leaves the empty head in the
  data pool, as radosgw's does" in V42's entry goes, and so does "A bucket delete leaves the OLH head of a key
  whose last delete could not clear it". `docs/ceph-upstream-bugs.md`: the rgw-go line of "radosgw's bucket
  delete leaves the OLH head of a key whose last delete could not clear it". radosgw's own defects stay.
- **PR:** one. **Brief:** about 25 lines.

### Task F84: a tagging body or a copy source that says nothing is refused, not stored as empty

Found on 2026-12-25 by a comparison of rgw-go with the fixes Ceph has merged, and numbered here (PP-12). Two
pull requests, one per fix.

- **Layer:** tags, s3 and op. **Cluster:** yes, both releases.
- **Files:** `ParseXML` (`internal/tags/xml.go`) and its callers (`internal/s3/objectattrs.go`,
  `internal/s3/bucketsubres.go`, `internal/op/postobject.go`); `uploadPart` (`internal/s3/multipart.go`);
  their specs; `docs/differences.md`; `docs/ceph-upstream-bugs.md`.
- **Security boundary:** yes: a request's body and headers. Adversarial review applies (PP-14).
- **What the fixes do.** Both are on main alone, merged on 2026-12-23 and 2026-12-24.
  - A tagging document must have the root `Tagging`: PutObjectTagging and PutBucketTagging answer 400
    MalformedXML
    ([rgw_rest_s3.cc:1026-1033](https://github.com/ceph/ceph/blob/2eb25b53f82b1e2b3d0840ff48cfc9a88fcec0fa/src/rgw/rgw_rest_s3.cc#L1026-L1033),
    [rgw_rest_s3.cc:1118-1125](https://github.com/ceph/ceph/blob/2eb25b53f82b1e2b3d0840ff48cfc9a88fcec0fa/src/rgw/rgw_rest_s3.cc#L1118-L1125)),
    and a POST object 400 InvalidArgument
    ([rgw_rest_s3.cc:3518-3525](https://github.com/ceph/ceph/blob/2eb25b53f82b1e2b3d0840ff48cfc9a88fcec0fa/src/rgw/rgw_rest_s3.cc#L3518-L3525)).
  - A part whose request has an `x-amz-copy-source` header is a copy, whatever the header's value, and one
    that names no source is 400 InvalidArgument
    ([rgw_op.cc:4531-4543](https://github.com/ceph/ceph/blob/ae5b0216e4d5bb62b87b2e76333f75fe9ec8774d/src/rgw/rgw_op.cc#L4531-L4543)).
- **Why:**
  - A document under another root, such as a misspelt `Taging` or a bare `TagSet`, is answered 200, and
    every tag of the object or bucket is gone. Policies and lifecycle rules that read tags then decide
    otherwise.
  - An UploadPart with an empty copy source is answered 200 and stores the request's body, mostly nothing,
    as the part. The completed object lacks that data.
- **Decision:** both fixes, on both releases. Reason: the owner's rule (design spec §8): where Ceph has
  merged a fix, rgw-go does all of it on both releases, also where it then refuses a request that they
  serve.
- **What a client meets.** The three tagging forms and the empty copy source are 400, where radosgw 19 and
  20 answer 200 or 204 and lose data. An empty tag set under the right root still clears the tags.
- **Behaviour:**
  1. A root other than `Tagging`, a prefixed `s3:Tagging` among them, is refused before anything is written.
     The tags stored before stay.
  2. A POST object with such a field stores no object.
  3. An `x-amz-copy-source` that is there and does not parse is refused on UploadPart, in the place where
     one with a value is refused today, and no part is stored. A request without the header is an UploadPart
     as before.
  4. The reader of stored tags is untouched.
- **Seams:** none new.
- **Specs,** for the parser, without a store: the roots above, an empty set, a `Tagging` without `TagSet`.
  On a cluster of each release: each request refused with the tags, the object and the upload's parts as
  they were; an empty copy source with a body, without one and with a range header.

  Deliberate breaks: the root checked for objects alone; the POST's refusal after its object is stored; the
  header's value read in place of its presence.
- **s3-tests (PP-19):** Ceph's own, unmodified: `test_put_obj_tagging_misspelled_root`,
  `test_put_bucket_tagging_misspelled_root` and `test_post_object_tags_misspelled_root`. Added: a part with
  an empty copy source is refused, and the same part without the header taken. `fails_on_rgw` on both
  releases. The pin moves in the same task.
- **Exclusions and registry:** `docs/differences.md` gains an entry for each, with what a client meets. The
  registry's "radosgw reads a tagging body whose root is not Tagging as an empty tag set": its rgw-go line.
  It gains an entry for the copy source, with [#83150](https://tracker.ceph.com/issues/83150) and
  [ceph/ceph#73868](https://github.com/ceph/ceph/pull/73868).
- **PR:** two. **Brief:** about 25 lines.

### Task F85: on Squid a listing's repair of the index stops at a reshard

Found on 2026-12-25 by a comparison of rgw-go with the fixes Ceph has merged, and numbered here (PP-12).

- **Layer:** driver. **Cluster:** yes, Squid for the change.
- **Files:** `sendSuggestions` (`internal/driver/list.go`), its specs; `docs/differences.md`;
  `docs/exclusions.md`; `docs/ceph-upstream-bugs.md`.
- **Security boundary:** no: a client's listing sets it off, and none of its bytes choose what is written.
- **What the fix does,** in v20.2.0 and later: the op that suggests changes to an index shard first asserts
  that the shard exists and that its bucket is not being resharded
  ([rgw_rados.cc:9757-9768](https://github.com/ceph/ceph/blob/461be1cd3d504af07dbd059e1a32255843ea572f/src/rgw/driver/rados/rgw_rados.cc#L9757-L9768),
  [rgw_rados.cc:9995-10003](https://github.com/ceph/ceph/blob/461be1cd3d504af07dbd059e1a32255843ea572f/src/rgw/driver/rados/rgw_rados.cc#L9995-L10003)).
  The squid branch has it since 2026-11-05; v19.2.8 does not.
- **Why:** a listing on Squid that meets a pending entry repairs it on the shard it read, also while a
  reshard copies that shard. The change then misses the new shard, which keeps an entry of a deleted object
  or lacks one of a stored object.
- **Decision:** the fix, on both releases, so the gate on Tentacle goes. Reason: the owner's rule (design
  spec §8).
- **Behaviour:**
  1. Every suggestion is one op that carries both guards, on both releases.
  2. A refused suggestion is dropped: the listing's answer is what it was, and the next listing suggests
     again.
  3. A radosgw 19 beside rgw-go still sends its own unguarded. rgw-go cannot mend that.
- **Seams:** none new.
- **Specs,** on a cluster of Squid: a listing that meets a pending entry on a shard marked as resharding
  leaves the shard as it was and answers the client; after the reshard the entry is repaired by a listing; a
  shard that is gone; no reshard, where the entry is repaired as today. The same on Tentacle, unchanged.

  Deliberate breaks: either guard left out; the refusal answered to the client.
- **s3-tests (PP-19):** none: no S3 request reshards a bucket.
- **Exclusions and registry:** the passage of `docs/exclusions.md` that gives the guard to Tentacle alone
  goes. The registry's "Squid does not guard listing-time index suggestions against resharding": its rgw-go
  line.
- **PR:** one. **Brief:** about 12 lines.

### Task F86: creating a bucket that exists says so when the request asks for another bucket

**With F47** (the owner, 2026-12-25), in one pull request. Commits: F47's specs, then F86 with its pin move. Each
keeps its own specs and deliberate breaks. One that review stops leaves the branch and becomes a task of its own
before the merge.

Found on 2026-12-25 by a comparison of rgw-go with the fixes Ceph has merged, and numbered here (PP-12).

- **Layer:** op, s3 and driver. **Cluster:** yes, both releases.
- **Files:** `CreateBucket.Execute` and `checkExisting` (`internal/op/bucketops.go`), `CreateBucket` and
  `existingBucket` (`internal/driver/bucketops.go`), `parseCreateBucketConfiguration`
  (`internal/s3/bucket.go`), their specs; `docs/differences.md`; `docs/ceph-upstream-bugs.md`.
- **Security boundary:** yes: the request path, and a protection the client is told it has. Adversarial
  review applies.
- **What the fixes do:**
  - CreateBucket on the requester's own bucket is 409 when the request asks for another index type or shard
    count, or differs from the bucket in object lock, beside the checks of zone group, placement and ACL
    that both floors make. One that passes them all is answered at once, and nothing is created
    ([rgw_op.cc:3801-3836](https://github.com/ceph/ceph/blob/e61bfe0d30a0c2ad687f0cdfc96f12e043decfae/src/rgw/rgw_op.cc#L3801-L3836)).
    In v21.0.0 and later.
  - `LocationConstraint` is optional in a CreateBucketConfiguration
    ([rgw_rest_s3.cc:2552-2564](https://github.com/ceph/ceph/blob/184da0a83bcd2051469101769c89ced78d834326/src/rgw/rgw_rest_s3.cc#L2552-L2564)).
    In v20.2.0 and later.
- **Why:** a client that creates its bucket with object lock, and had it already without, is answered 200
  and takes its data to be locked. On Squid a CreateBucketConfiguration without the element is 400.
- **Decision:** both fixes, on both releases. Reason: the owner's rule (design spec §8).
- **What a client meets.** A repeated CreateBucket that differs in object lock, with the header or without
  it on a bucket that locks, is 409 BucketAlreadyExists, "Cannot modify existing bucket's object lock". A
  tool that creates its bucket on every start and leaves the header out must send it, or not create.
- **Behaviour:**
  1. The checks run in the fix's order: zone group, placement, index type and shard count, object lock, ACL.
     The first that fails names itself in the message.
  2. The index type and shard count are compared only when the request gives them, with the bucket's present
     ones.
  3. A request that differs in nothing is answered as today. It creates no index and no instance first. A
     bucket that its owner's list lacks is still put back on it, as today: a creation that died halfway is
     finished so.
  4. A bucket created by another request meanwhile is compared too.
  5. On Squid a CreateBucketConfiguration without the element creates the bucket in the default zone group.
     One with another root is 400 with Tentacle's message.
- **Seams:** the comparison is one function, for the bucket read before and for the one a race brings.
- **Specs,** on a cluster of each release: each difference alone, and two at once; object lock asked for and
  not, on a bucket with and without it; the same request again, with the pool's objects counted before and
  after; two creations at once that differ in object lock; the entry missing from the owner's list. For the
  document, without a store: the element absent, empty and given, and another root.

  Deliberate breaks: object lock compared one way only; the compare left out of the race; an index made
  before the answer.
- **s3-tests (PP-19):** a bucket created again with object lock added and with it left out is refused;
  created again alike it is taken; a configuration without the element is taken. `fails_on_rgw` where the
  release's radosgw fails them. The pin moves in the same task.
- **Exclusions and registry:** `docs/differences.md` gains an entry with what a client meets. The registry
  gains an entry for each, with [ceph/ceph#65415](https://github.com/ceph/ceph/pull/65415) and
  [ceph/ceph#61269](https://github.com/ceph/ceph/pull/61269).
- **PR:** one. **Brief:** about 25 lines.

### Task F87: signed requests that Amazon S3 takes are taken, and the presigned switch refuses presigned URLs alone

Found on 2026-12-25 by a comparison of rgw-go with the fixes Ceph has merged, and numbered here (PP-12). Two
pull requests: uploads without a length, then the other two.

- **Layer:** auth, s3 and op. **Cluster:** yes, both releases.
- **Files:** `completer` (`internal/auth/payload.go`), `internal/auth/chunked.go`, `Authenticate`
  (`internal/auth/verifier.go`), `payloadTable` (`internal/s3/dispatch.go`), the DeleteObject handler, their
  specs; `docs/differences.md`; `docs/ceph-upstream-bugs.md`.
- **Security boundary:** yes: authentication, and the reader of an untrusted body. Adversarial review
  applies (PP-14).
- **What the fixes do:**
  - An aws-chunked upload need not send `x-amz-decoded-content-length`
    ([rgw_auth_s3.cc:1478-1492](https://github.com/ceph/ceph/blob/0624dbbc3bd10f816262d5e096fa7b147231b2fb/src/rgw/rgw_auth_s3.cc#L1478-L1492)).
    In v21.0.0 and later. Read further, this serves an upload that has `Transfer-Encoding: chunked`: one
    with a Content-Length and no decoded length still fails, with 400 RequestTimeout, since the bytes
    decoded are fewer than that length
    ([rgw_op.cc:5296-5299](https://github.com/ceph/ceph/blob/95c0b26c378635df3fa308071382a73335e4fd2c/src/rgw/rgw_op.cc#L5296-L5299)).
  - A DeleteObject signed over its payload may be sent with `Transfer-Encoding: chunked`. Its body is not
    read, so the signed hash must be the empty body's
    ([rgw_rest_s3.cc:3744-3746](https://github.com/ceph/ceph/blob/b9a03d195290763bf5754c15a7cfd2bf7cb52cdf/src/rgw/rgw_rest_s3.cc#L3744-L3746)).
    In v21.0.0 and later.
  - `rgw_s3_auth_disable_signature_url` refuses a request whose signature is in the query, or whose query
    holds `x-amz-algorithm`, and no other
    ([rgw_rest_s3.cc:6659-6665](https://github.com/ceph/ceph/blob/e5628856b9babe004dff7892bf60f6915fee0174/src/rgw/rgw_rest_s3.cc#L6659-L6665)).
    On main alone, since 2026-11-26.
- **Why:** aws-sdk-go-v2 sends a body it cannot seek in the first form, and rgw-go answers 400. The second
  is 501. An operator who turns presigned URLs off turns every signed request off.
- **Decision:** all three, on both releases. Reason: the owner's rule (design spec §8).
- **Behaviour:**
  1. An aws-chunked body with `Transfer-Encoding: chunked` and no decoded length is as long as its chunks.
     It must end with its last chunk, of length zero, and the trailers its form asks for. A body that ends
     before is refused and stores nothing: the last chunk alone tells a whole upload from a cut one.
  2. A request that sends the decoded length is held to it as today. One with a Content-Length and no
     decoded length stays 400 InvalidArgument, before the body is read.
  3. `rgw_max_put_size` and the quota hold on the bytes as they arrive, for PutObject and UploadPart, since
     no length is known at the start.
  4. The chunks' signatures and the trailers are checked as today.
  5. A DeleteObject so sent is served when its hash is the empty body's and otherwise refused with
     XAmzContentSHA256Mismatch before anything is deleted. The body is not read.
  6. With the option on, a header-signed request is served, unless its query holds `x-amz-algorithm`; the
     name is read as the choice of the route reads it. SigV2's query form is refused too. The admin API
     follows the same rule.
- **Seams:** the reader's length is known or not known; no number stands for the second.
- **Specs,** for the reader, without a store: signed and unsigned chunks, with and without a trailer; a body
  cut at every boundary; bytes after the last chunk; a length past the size limit; memory bounded. On a
  cluster of each release: an upload and a part from aws-sdk-go-v2 with a body it cannot seek; one cut
  halfway, with nothing left behind; a full quota; the delete with the empty hash and with another; the
  option on, with each route of both signature versions.

  Deliberate breaks: a cut body stored; the size limit left to the header; the delete done before its hash
  is judged; the option read for the route alone.
- **s3-tests (PP-19):** an upload without the decoded length taken, and one cut short refused; the delete in
  both forms. `fails_on_rgw` on both releases. The option has no s3-test, since the suite's radosgw runs
  without it. The pin moves in the same task.
- **Exclusions and registry:** `docs/differences.md`: the passage on the decoded length; the entry that says
  the option refuses every signed request goes. The registry's "rgw_s3_auth_disable_signature_url denies
  header-signed requests too": its rgw-go line; new entries for the other two, with
  [ceph/ceph#63326](https://github.com/ceph/ceph/pull/63326) and
  [ceph/ceph#64569](https://github.com/ceph/ceph/pull/64569).
- **PR:** two. **Brief:** about 30 lines.

### Task F88: the admin API reads an argument once and answers for accounts as radosgw's fixes do

Found on 2026-12-25 by a comparison of rgw-go with the fixes Ceph has merged, and numbered here (PP-12). Two
pull requests: the arguments, then the accounts.

- **Layer:** admin and op. **Cluster:** yes, both releases.
- **Files:** `Args.String` (`internal/admin/request.go`), `listedMarker` (`internal/admin/bucket.go`),
  `accountCaps` (`internal/admin/dispatch.go`), `accountCapType`, `CreateAccount.Execute` and
  `ModifyAccount.Execute` (`internal/op/adminaccount.go`), their specs; `docs/differences.md`;
  `docs/ceph-upstream-bugs.md`.
- **Security boundary:** yes: which user, bucket or key an admin request acts on, and who may. Adversarial
  review applies (PP-14).
- **What the fixes do:**
  - The value of an argument is not url-decoded a second time
    ([rgw_rest.cc:824-841](https://github.com/ceph/ceph/blob/428f1842ccf777a0e2b68b234f9dc4c20cd87eae/src/rgw/rgw_rest.cc#L824-L841)).
    On main alone, since 2026-12-09.
  - GET and DELETE of an account ask for the cap `accounts`
    ([rgw_rest_account.cc:173-175](https://github.com/ceph/ceph/blob/187573e9e7d4e151b7f99779450e29eaa004a0bb/src/rgw/rgw_rest_account.cc#L173-L175),
    [rgw_rest_account.cc:195-197](https://github.com/ceph/ceph/blob/187573e9e7d4e151b7f99779450e29eaa004a0bb/src/rgw/rgw_rest_account.cc#L195-L197)).
    In v20.2.2 and later.
  - Renaming an account to a name or email that another has is 409 AccountAlreadyExists
    ([rgw_rest_account.cc:166-171](https://github.com/ceph/ceph/blob/04e1b584f6a43f9af7312ba0e1d627cfaa2ac68c/src/rgw/rgw_rest_account.cc#L166-L171)),
    and an account whose tenant holds anything but letters, digits and `_` is not created
    ([rgw_account.cc:125-130](https://github.com/ceph/ceph/blob/9598ff3fc1ef708b96811d39ae8c00a52c361049/src/rgw/rgw_account.cc#L125-L130)).
    On main, and the first of the two on the tentacle branch.
- **Why:** `uid=a%2Bb` names the user `a b`, so an operator who removes or reads a user whose name holds `+`
  or `%` reaches another user or none. On Squid no cap that can be granted lets a user read or delete an
  account. An account with such a tenant can hold no user, and its tenant cannot be changed.
- **Decision:** all four, on both releases. Reason: the owner's rule (design spec §8).
- **What a client meets.** A client that encodes its arguments twice to get round the defect now names
  another user: it must encode once. On Squid a user with `accounts` caps may read and delete accounts.
  Nobody loses a cap, since no command grants the misspelt one.
- **Behaviour:**
  1. Every argument means what one decoding gives, in the ops and in the signature alike. A name with `+`,
     `%`, a space and bytes that are not UTF-8 can be given. What F63 refuses stays refused where one
     decoding shows it.
  2. The marker that a bucket listing answers for a name that is not UTF-8 comes back as that name. It is
     answered in a form that no bucket's name has, and only that form is decoded.
  3. The three account answers above, with radosgw's codes and messages, before anything is written.
- **Seams:** none new.
- **Specs,** for the arguments, without a store: each kind of value, encoded once and twice. On a cluster of
  each release: users `a+b`, `a b` and `a%2Bb` side by side, each read, changed and removed by its own name;
  a listing paged across a name that is not UTF-8; the caps `accounts=read`, `accounts=write` and none; an
  account renamed to a taken name and to a taken email; tenants with `-` and `.`.

  Deliberate breaks: one op left on the second decoding; the marker answered as plain text; the account
  written before its tenant is judged.
- **s3-tests (PP-19):** none: the admin API has none. The admin suite's ledgers (`test/admin/baseline`)
  change where an answer does: Squid's account reads and deletes go from skipped to passed.
- **Exclusions and registry:** `docs/differences.md` gains an entry for the arguments and one for the
  accounts; "An admin JSON document is always UTF-8" changes its passage on the marker. The registry's
  "RESTArgs::get_string url-decodes an admin argument a second time", "Squid's account admin API checks a
  cap type that does not exist for get and delete" and "radosgw's account modify answers BucketAlreadyExists
  for a taken name or email": their rgw-go lines; an entry for the tenant, with
  [ceph/ceph#74088](https://github.com/ceph/ceph/pull/74088).
- **PR:** two. **Brief:** about 25 lines.

### Task F89: small S3 answers that Ceph has mended

Found on 2026-12-25 by a comparison of rgw-go with the fixes Ceph has merged, and numbered here (PP-12). Two
pull requests: the refusals and the ACL, then the answers of Squid.

- **Layer:** op, s3 and cors. **Cluster:** yes, both releases.
- **Files:** `aclOwnerChanged` (`internal/op/bucketsubres.go`), `ContentMD5` (`internal/op/contentmd5.go`),
  `match` (`internal/cors/match.go`), `parseDelete` (`internal/s3/deleteobjects.go`) and `checkRequest`
  (`internal/op/deleteobjects.go`), `ListObjects.Execute` (`internal/op/listobjects.go`), `statBucket` and
  `getBucketLocation` (`internal/s3/bucket.go`), `internal/op/encryption.go`, `internal/op/crypt.go`, the
  LastModified of listings, ListParts and CopyObject (`internal/s3`); their specs; `docs/differences.md`;
  `docs/ceph-upstream-bugs.md`.
- **Security boundary:** yes for the first pull request, which changes who may set an ACL.
- **What the fixes do, on both floors:**
  1. A user who was moved into an account may put an ACL that names the account on what names the user as
     owner, and the reverse: the owner may change when the requester owns under both names
     ([rgw_op.cc:6694-6703](https://github.com/ceph/ceph/blob/55b9bc87d000b95acb870a18d3e74ca6df021ff7/src/rgw/rgw_op.cc#L6694-L6703)).
     In v21.0.1 and later.
  2. A Content-MD5 that is not the canonical base64 of 16 bytes is 400 InvalidDigest, for PutObject and POST
     object
     ([rgw_op.cc:4868-4887](https://github.com/ceph/ceph/blob/29484a4f954f9cc6bee15f878f88743b94f6e62c/src/rgw/rgw_op.cc#L4868-L4887)).
     On main alone.
  3. A CORS rule that names all six methods allows a request by any method's name
     ([rgw_cors.cc:248-251](https://github.com/ceph/ceph/blob/b5624b63f2245058acee9045386bb9f81e06fae2/src/rgw/rgw_cors.cc#L248-L251)).
     In v20.2.5 and v21.1.1 and later, and on
     the squid branch since 2026-10-20.
- **What the fixes do, on Squid, where Tentacle has them:**
  4. DeleteObjects with no `Object`, and one that does not parse or has another root, is 400 MalformedXML
     ([rgw_op.cc:7309-7326](https://github.com/ceph/ceph/blob/e4164273cf3bf91b5d431938736739cd132678fb/src/rgw/rgw_op.cc#L7309-L7326)).
  5. ListObjects of a bucket without an index is 405
     ([rgw_op.cc:3199-3204](https://github.com/ceph/ceph/blob/fa4c5cebd2b611c20b0fc9da122b138900cb571b/src/rgw/rgw_op.cc#L3199-L3204)).
  6. HEAD bucket sends a quota's headers only when that quota is enabled
     ([rgw_rest_s3.cc:2403-2411](https://github.com/ceph/ceph/blob/263a10615c34d925b19b5ff9760df606ce38877e/src/rgw/rgw_rest_s3.cc#L2403-L2411)).
  7. GetBucketLocation sends a Content-Type
     ([rgw_rest_s3.cc:2131](https://github.com/ceph/ceph/blob/bc7d75a44636732a3e9ae6f995052ce61f0ea9c3/src/rgw/rgw_rest_s3.cc#L2131)).
  8. SSE-S3 needs no TLS; SSE-KMS and SSE-C do
     ([rgw_crypt.cc:1150-1157](https://github.com/ceph/ceph/blob/8315b7d4b782127a844693a53801d2115af204f6/src/rgw/rgw_crypt.cc#L1150-L1157)).
  9. LastModified is cut to whole seconds in listings, ListParts and CopyObject
     ([rgw_rest.cc:506-509](https://github.com/ceph/ceph/blob/a37ebbd5547a15821435873443c5b7692981058f/src/rgw/rgw_rest.cc#L506-L509)).
- **Decision:** all nine, on both releases. Reason: the owner's rule (design spec §8).
- **What a client meets.** A Content-MD5 with text after its padding, or with `-` and `_`, is 400. An empty
  Delete document is 400 on Squid. The rest serves more, or changes a header or a digit.
- **Behaviour:** as listed. For 1, whoever owns under one name alone is refused as today, "Cannot modify ACL
  Owner", for a bucket's ACL and an object's. For 2, the header is read so on every op that holds a body to
  it, so that one header has one meaning. For 9, what is stored and what conditions compare keep their full
  time.
- **Seams:** none new. Each release switch goes with its branch.
- **Specs,** without a store: the digests, the CORS methods, the Delete documents. On a cluster of each
  release: a user's bucket and object, the user moved into an account, and an ACL put by that user, by
  another of the account and by a stranger; the headers and times of 5 to 9.

  Deliberate breaks: the owner's change allowed to whoever owns one of the names; a digest cut at its
  padding; one of the Squid branches kept.
- **s3-tests (PP-19):** Ceph's own, unmodified: `test_object_create_bad_md5_trailing_data`,
  `test_object_create_bad_md5_noncanonical_bits` and `test_object_create_bad_md5_urlsafe_alphabet`. Added:
  an empty Delete document refused and one with a key taken. `fails_on_rgw` on the releases whose radosgw
  fails them. The pin moves in the same task.
- **Exclusions and registry:** `docs/differences.md` gains one entry for Squid's six and one each for 1, 2
  and 3; passages that give each release its own answer go. The registry gains the entries it lacks.
- **PR:** two. **Brief:** about 25 lines.

### Task F90: a tag on an object moved to a cloud does not let lifecycle overwrite it

Found on 2026-12-25 by a comparison of rgw-go with the fixes Ceph has merged, and numbered here (PP-12).

- **Layer:** driver and op. **Cluster:** yes, both releases.
- **Files:** `attrsEntry` and `restoreCategory` (`internal/driver/attrs.go`), `transition`
  (`internal/driver/lc_transition.go`), `UploadPart.checkCloudTier` (`internal/op/uploadpart.go`), their
  specs; `docs/differences.md`; `docs/ceph-upstream-bugs.md`.
- **Security boundary:** yes: the request path. Adversarial review applies (PP-14).
- **What the fixes do.** All three are on main since 2026-12-23 or 2026-12-24, with their backports open.
  - A change of an object's attrs keeps its index entry in the category of cloud-tiered objects when its
    manifest says that its data is in a cloud
    ([rgw_rados.cc:8253-8259](https://github.com/ceph/ceph/blob/c9e83d0445b04c3ddf9f271c273f108499b99455/src/rgw/driver/rados/rgw_rados.cc#L8253-L8259)).
    The restore's state is read from the stored attrs when the change does not set it
    ([rgw_rados.cc:8260-8304](https://github.com/ceph/ceph/blob/c9e83d0445b04c3ddf9f271c273f108499b99455/src/rgw/driver/rados/rgw_rados.cc#L8260-L8304)).
  - A transition reads the head again and leaves an object whose data is in a cloud, or that was restored
    for a time
    ([rgw_lc.cc:1600-1616](https://github.com/ceph/ceph/blob/eb60062d1dba8f92e67c7a13d1d1037073603530/src/rgw/rgw_lc.cc#L1600-L1616)).
  - UploadPartCopy, with a range and without, refuses only a source without data, and takes one restored for
    a time
    ([rgw_op.cc:5050-5078](https://github.com/ceph/ceph/blob/67386b38d9720a41263b737443f1db1cecf5fe7d/src/rgw/rgw_op.cc#L5050-L5078)).
- **Why:** rgw-go moves nothing to a cloud (`docs/exclusions.md`), but a radosgw on the zone does, and
  leaves an empty head that names the object there. PutObjectTagging, an ACL or a retention through rgw-go
  lists that head as an ordinary object. A lifecycle rule that moves the bucket's objects between storage
  classes then rewrites it as an empty object, and nothing names the data in the cloud any more. rgw-go
  leaves a bucket alone while a rule of it names a cloud class, so it does this once that rule is gone.
- **Decision:** all three, on both releases. Reason: the owner's rule (design spec §8), and lost data.
- **Behaviour:**
  1. Every op that changes an object's attrs keeps the entry's category, by the manifest first and then by
     the restore's state, from the change or from what is stored. A temporary restore keeps the cloud's
     storage class in its entry.
  2. Lifecycle's transition decides by the head it has read, not by the entry alone. An entry that rgw-go
     wrote before thus does no harm, and the next change of the attrs mends it.
  3. A CopyObject and an UploadPartCopy take the same sources, on both releases.
  4. Squid knows no restore and one kind of cloud tier. The manifest is judged there by the kinds that
     Tentacle knows.
- **Seams:** one predicate for "the data is in a cloud", for the three places and for GET.
- **Specs,** on a cluster of each release, with heads and entries stored as a radosgw leaves them: tags, an
  ACL and a retention put on an object in the cloud, on a failed, a running and a temporary restore and on a
  permanent one, and the entry read; a pass with a rule that moves everything, over a sound entry and over
  one that names an ordinary object; a part copied from each, with a range and without.

  Deliberate breaks: the category read from the change alone; the transition that trusts the entry; a
  restored source refused.
- **s3-tests (PP-19):** none: the suite's cluster has no cloud tier.
- **Exclusions and registry:** `docs/exclusions.md`, "Cloud transition and restore", names the entry's
  category under what is still required. `docs/differences.md`: "UploadPartCopy refuses a cloud-tiered
  source with a range too" changes. The registry gains entries with
  [#83177](https://tracker.ceph.com/issues/83177), [#84403](https://tracker.ceph.com/issues/84403) and
  [#83193](https://tracker.ceph.com/issues/83193).
- **PR:** one. **Brief:** about 20 lines.

### Task F91: a write that met a finished reshard goes to the new index at once

Found on 2026-12-25 by WP-59's spec of a bucket resharded in a zone that logs data, and numbered here (PP-12).

- **Layer:** driver. **Cluster:** yes, both releases.
- **Files:** `guardReshard` and `blockWhileResharding` (`internal/driver/indexop.go`), their specs;
  `docs/exclusions.md`.
- **Security boundary:** yes: the request path. Adversarial review applies (PP-14).
- **Why:** where the zone has `log_data`, a reshard keeps the old index shards, because the bucket's log is in
  them
  ([rgw_reshard.cc:669-677](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/driver/rados/rgw_reshard.cc#L669-L677),
  [rgw_reshard.cc:896-904](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/driver/rados/rgw_reshard.cc#L896-L904)).
  Nothing sets their status back, so they refuse guarded writes until the log's generation is trimmed.
  rgw-go polls the shard that refused, and reads the bucket again only when that shard is gone or no longer
  reads as resharding. Neither happens here. The write waits 10 times 45 s and is answered 500 UnknownError,
  though the reshard is long done.
- **Who meets it:**
  - A request that read the bucket before the reshard committed, however much later its index write comes: a
    PUT whose body arrives slowly, a long CompleteMultipartUpload.
  - A request that began after it, on a gateway whose cached record is old: its watch missed the notify, or
    F71's race kept the old record. That lasts until the next notify for the record, or the end of
    `rgw_cache_expiry_interval`, 900 s by default.
  - The completion worker, which reads the record through the same cache. The bucket's other refused
    completions wait behind it.

  Without `log_data` the old shards are removed, and the write moves on at its next read of the status.
- **What radosgw does,** on both releases: after the first busy status it tries the bucket's reshard lock,
  and reads the bucket again whether it gets the lock or not
  ([rgw_rados.cc:8054-8115](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/driver/rados/rgw_rados.cc#L8054-L8115),
  [rgw_rados.cc:8800-8861](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/driver/rados/rgw_rados.cc#L8800-L8861)).
  After a finished reshard the lock is free, and it goes to the new shard without a wait. So this is rgw-go's
  defect alone.
- **Decision:** the bucket is read again in every round of the wait. rgw-go still takes no reshard lock and
  clears no flag.
- **Behaviour:**
  1. When the shard's status reads as busy, the bucket instance is read past the metadata cache before the
     pause. When it puts the object on another shard, the call goes there at once, and the count of calls
     starts over, as after a wait today.
  2. When it names the same shard, the reshard is under way or was interrupted: the wait, its length and its
     answer stay as they are. Each round costs one read of the instance more.
  3. A bucket that is gone answers as `refreshIndexOp` does today.
  4. The record read is the one the rest of the operation uses, and it replaces the cached one.
  5. A write that no shard refuses sends no op more than today.
- **Not in it:** a read has no guard, so one with an old record reads the old index, as radosgw's does. A
  radosgw whose cached record is old can clear the old shards' refusal (the registry, "radosgw with an old
  cached bucket record reopens the index a reshard left behind"); a write with an old record then goes to
  the old index, and rgw-go cannot tell.
- **Seams:** none new.
- **Specs,** on a cluster of each release, in a zone with `log_data`, the reshard by `radosgw-admin`:
  - A PUT, a versioned PUT, a DELETE and a CompleteMultipartUpload held before their index write while the
    bucket is resharded: each succeeds without a pause, and the new index lists what it wrote.
  - The same PUT begun after the reshard on a gateway that still has the old record cached.
  - A completion the old shard refused, sent again by the worker from an old cached record.
  - A reshard under way, committed during the pause: the write goes on after that pause.
  - An interrupted reshard: the reads of the status, the pauses and the 500 as today.
  - A zone without `log_data`, and the ops of a write no reshard touches: as today.

  Deliberate breaks: the read taken from the cache; the read made only once the rounds are used up; the pause
  before the read; the count not started over.
- **s3-tests (PP-19):** none: no S3 request reshards a bucket.
- **Exclusions and registry:** `docs/exclusions.md`, "Dynamic resharding worker": the passage that says
  rgw-go polls the shard that refused until it is gone changes. What stays excluded is the lock and the
  clearing of the flag.
- F71 makes an old cached record rarer and replaces no part of this. **PR:** one. **Brief:** about
  12 lines.

### Task F92: driver, two removals of one bucket that meet remove it, and a name written back is right

Found on 2026-12-25 by F78's work, on a cluster of each release, and numbered here (PP-12).

- **Layer:** driver. **Cluster:** yes, both releases.
- **Files:** `deleteBucket`, `removalStill`, `restoreRemoval`, `checkIndexCount` and `unlinkIfRemoved`
  (`internal/driver/bucketops.go`); `releaseRemoval` and `UnlinkGoneBucket` (`internal/driver/bucketadmin.go`);
  `refuseOtherNames` (`internal/driver/othername.go`); their specs; `docs/differences.md`.
- **Security boundary:** yes: the request path. Adversarial review applies (PP-14).
- **Why, two 409s.** Two DeleteBuckets of one empty bucket can both answer 409 and leave it whole. In the order run, A
  and B each claim the bucket and read its entry point; then:

  | | Request | Code |
  |---|---|---|
  | 1 | A claims the bucket and reads its entry point | `internal/driver/bucketops.go:827`, `:861` |
  | 2 | B claims it over A and reads the entry point too | the same |
  | 3 | A removes the entry point | `internal/driver/bucketops.go:872` |
  | 4 | B's removal of it is refused, as nothing is there at the version B read. B takes that for a bucket somebody rewrote, clears its claim and answers 409 | `internal/driver/bucketadmin.go:1595` |
  | 5 | A's removal of the instance is refused, as B wrote the instance twice. A reads it again, finds no claim at all, and takes the bucket for a link's | `internal/driver/bucketops.go:760` |
  | 6 | A writes the entry point back and answers 409 | `internal/driver/bucketops.go:883`, `:728` |

  A third delete removes the bucket. An S3 client that sends a slow DeleteBucket again is enough to bring it.
- **Why, a 409 for a bucket that is gone.** When a second DeleteBucket runs whole between two requests of the first and
  answers 204, the first still answers 409 at three of its steps, on both releases alike: as it looks for the bucket's
  other names and the listing of the instances lacks the bucket (`internal/driver/bucketops.go:801`, `:832`), as it
  counts the entries of an index shard that is gone (`:836`), and as it removes the entry point (`:873`). At every
  other request it answers success or a 404. Main does so before F78 too, and F78's sweep counts these answers.
- **Why, what step 6 writes.** The entry point goes back exclusively, as it was, and nothing is looked at after it.
  The instance was read before, and the owner's list is not read at all. What was run in the gap before that write, on
  both releases alike:

  | In the gap | What is left |
  |---|---|
  | nothing | the bucket, whole; the next delete removes it |
  | a third DeleteBucket, sent before the first took the entry point: 204 | an entry point that names an instance that is gone. The name answers 404, and a CreateBucket of it NoSuchKey, until an administrator removes the name |
  | the owner creates the name, and deletes it | the old bucket is back under its name, and its owner's list lacks it |
  | the owner creates the name | the new bucket, listed; the old instance and index stay, and no name loads them |
  | another user creates the name | the same, and the first owner's list still has the name, which now loads the other user's bucket. A DeleteBucket of it is refused, so the first owner cannot get rid of the entry |
  | another user creates the name, and deletes it | the bucket, whole and listed |
  | the CreateBucket that made the bucket, having linked it, looks at the name (`unlinkIfRemoved`, `internal/driver/bucketops.go:350`) | it answers 200, and as it found no name it took the bucket off its owner's list: a live bucket in no list |

  A purge needs no third request. An admin removal with `purge-objects` that has taken the entry point, and one S3
  DeleteBucket that had loaded the bucket before: the DeleteBucket claims over the purge, finds no entry point,
  removes the bucket and answers 204; the purge finds another claim than its own, writes the entry point back and
  answers 409. The name is then dead in the same way. Without
  `purge-objects` both answered success and the bucket was gone.

  By reading alone, not run:
  - A user removal with `purge-data` purges each bucket as the admin removal does (`removeListed`,
    `internal/op/adminuser.go:1142`), so one S3 delete beside it leaves the same dead name.
  - An admin unlink of the name in the gap finds no bucket and takes the entry off the list (`UnlinkGoneBucket`,
    `internal/driver/bucketadmin.go:1708`): again a live bucket in no list.
  - The entry point goes back with the owner it had, so a link of radosgw's in the gap, which heeds no claim, leaves an
    entry point and an instance that name different owners.
- **What radosgw does** in the order above, by source: it writes no claim and writes no entry point back. B's refused
  removal of the entry point ends B there
  ([rgw_rados.cc:5352-5358](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/driver/rados/rgw_rados.cc#L5352-L5358),
  [rgw_rados.cc:5993-5999](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/driver/rados/rgw_rados.cc#L5993-L5999)),
  and the op makes its ECANCELED a 204
  ([rgw_op.cc:3792-3797](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_op.cc#L3792-L3797),
  [rgw_op.cc:4001-4006](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_op.cc#L4001-L4006)).
  Nothing B did stops A, which removes the bucket. Not run with two radosgws.
- **Behaviour:**
  1. Of any number of removals at once of a bucket that is empty and stays so, at least one removes it: the entry
     point, the instance, the index and the entry in the owner's list. S3's DeleteBucket and the admin removals, with
     and without a purge, count alike.
  2. None of them answers success while the bucket is there, and none refuses for a bucket that is gone: one that finds
     at any of its steps that the instance is gone answers success or a 404. An index shard that is gone while the
     instance stands, as after a reshard, is refused as today.
  3. A removal that finds its entry point gone goes on as one that never found it does. Only an entry point written
     anew ends it with today's 409.
  4. An entry point is written back only for a bucket that stands and that no other removal holds. No removal that saw
     the name free before the write back removes the instance after it without looking at the name again. Two objects
     cannot be checked in one request, so a look before the write back is not enough by itself.
  5. A removal that goes on after another took the entry point owes the bucket its name as well: when it stops, the
     entry point is written back, though it never read one.
  6. After a write back the bucket is whole: the entry point names the owner that the instance names, and that owner's
     list has the bucket, though a bucket of the name came and went meanwhile, or a create or an admin unlink found no
     name and took the bucket off the list. The name and the list are two objects, so each side looks again after its
     own write: the write back at the list, and whoever took an entry off for want of a name at the name.
  7. A name that another bucket has taken meanwhile is left alone, as today. The removal then goes on with the instance
     while the bucket is still its to remove and still counts nothing, so that no owner's list keeps a name that loads
     somebody else's bucket. A bucket that did get an object stays as `docs/differences.md` says.
  8. A reshard that overtakes a removal, and a removal of the instance that fails, answer as today. Their write back
     holds to 4 to 7 too.
  9. A removal that meets no other sends what it sends today.
- **Seams:** none new.
- **Specs,** on a cluster of each release, with `internal/testutil/cephtap` and two or three gateways, in
  `internal/op/deletebucketraces_integration_test.go`:
  - The order of the table: one 204 at least, and the bucket is gone.
  - F78's sweep, which runs a whole second delete before each request of the first: the 409s it counts are none any
    more. The same with the second held at each of its own requests, and with an admin removal, a purge and a user
    removal with `purge-data` as either of the two.
  - Before the write back, forced by a reshard or by a refused removal of the instance: the name created by the owner;
    created and deleted by the owner; created by another user, and created and deleted; a third delete, whole and held
    at each of its requests; the bucket's own create at its look at the name, and at the write that takes the entry off;
    an admin unlink at the same two. After each: the name loads a bucket that is there or can be created, and each
    owner's list names what the name loads.
  - The requests a lone removal sends.

  Deliberate breaks: the refused removal of the entry point answered as today; the write back without the look after
  it; the write back under another removal's claim; the owner's entry not put back; the create's look at the
  name not made again; the removal that found no entry point and stops, leaving the bucket without a name; a shard that is
  gone taken for a bucket that is gone.
- **s3-tests (PP-19):** none: the state needs two requests held against each other.
- **Exclusions and registry:** `docs/differences.md`, "A bucket delete refuses a bucket whose index counts an entry no
  listing shows": the item on the entry point written back loses the states this task ends.
- **PR:** one. **Brief:** about 35 lines.

### Task F93: two CreateBuckets at once do not both pass a limit that has room for one

Found on 2026-12-26 by the review of [#967](https://github.com/jhoblitt/rgw-go/pull/967), run on both releases,
and numbered here (PP-12).

- **Layer:** op and driver. **Cluster:** yes, both releases.
- **Files:** `VerifyPermission`, `checkOwnerMaxBuckets` and `Execute` of `CreateBucket` (`internal/op/bucketops.go`),
  the driver's `CreateBucket` (`internal/driver/bucketops.go`), their specs; `docs/differences.md`;
  `docs/ceph-upstream-bugs.md`.
- **Security boundary:** yes: the request path, and a limit an administrator sets. Adversarial review applies
  (PP-14).
- **Why.** The count and the create are two steps. `CreateBucket.VerifyPermission` ends with
  `checkOwnerMaxBuckets` (`internal/op/bucketops.go:154`), which lists the owner's buckets and compares their
  number with `max_buckets`. The new bucket joins that list only at the end of the driver's `CreateBucket`
  (`internal/driver/bucketops.go:281`), after the request's body was read and the bucket's index, instance and
  entry point were written. Nothing counts again. So two requests that both list before either has linked its
  bucket both pass, and the owner has one bucket too many. More requests at once go over by more. The code
  before #967 has the same window.
- **What radosgw does,** by reading: the same. `RGWCreateBucket::verify_permission` ends with the count
  ([rgw_op.cc:3243](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_op.cc#L3243),
  [rgw_op.cc:3471](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_op.cc#L3471)),
  and `execute` creates the bucket without another
  ([rgw_op.cc:3640](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_op.cc#L3640),
  [rgw_op.cc:3868](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_op.cc#L3868)).
- **What it costs.** An owner goes over the limit by as many buckets as creations overlap. No data is lost, and
  the next creation is refused.
- **Decision:** the task's, how the limit holds. It has to hold between gateways, so a lock or a count in one
  gateway's memory is no fix; the owner's list in RADOS is all they share. A radosgw beside rgw-go takes no part
  in it, and can still go over.
- **Behaviour:**
  1. Of the creations that rgw-go serves at once, on one gateway or several, no more succeed than the limit has
     room for. The others answer 400 TooManyBuckets.
  2. Where there is room for one, one succeeds: two that race do not refuse each other.
  3. A refused creation leaves no bucket, no index, no instance and no entry in the owner's list, and a gateway
     that stops in the middle leaves nothing that refuses the owner's later creations.
  4. A creation of a bucket the owner already has answers as today.
  5. An owner without a limit pays no op more than today. What the others pay is counted and stated in the pull
     request.
- **Seams:** none known; the driver may take the limit with the create.
- **Specs,** on a cluster of each release: a user and an account with room for one, and two creations of
  different names held after their count, on one gateway and on two; twenty at once with room for five; the same
  name twice; a creation refused, and the pools read for what it left; a gateway stopped at each step. The ops of
  a creation, counted, with a limit and without.

  Deliberate breaks: the second count left out; the lock kept in memory; the refused bucket left linked.
- **s3-tests (PP-19):** none: a test cannot hold two requests between the count and the create.
- **Exclusions and registry:** `docs/differences.md` gains an entry. The registry gains one for radosgw's window,
  unreproduced unless the task runs it.
- **PR:** one. **Brief:** about 20 lines.

### Task F94: ListBuckets pages its answer, as AWS does

Added on 2026-12-26 by the owner, who chose AWS's semantics. The registry has had the fault since phase 1 ("radosgw's
S3 ListBuckets reads neither max-buckets nor continuation-token").

- **Layer:** s3 and op. **Cluster:** yes, both releases.
- **Files:** `listBuckets` (`internal/s3/listbuckets.go`), `ListBuckets` (`internal/op/listbuckets.go`), their specs;
  `docs/differences.md`; `docs/ceph-upstream-bugs.md`.
- **Security boundary:** yes: the request path. Adversarial review applies (PP-14).
- **Why:** `listBuckets` sets no limit and reads no parameter (`internal/s3/listbuckets.go:51`). A client that asks for
  10 buckets gets all of them, and no `ContinuationToken`. Both releases of radosgw do the same.
- **What Ceph does,** [ceph/ceph#64742](https://github.com/ceph/ceph/pull/64742), in v21.0.0 and later
  (e0d797da790). It reads `max-buckets`, 1 to 10,000, and `continuation-token`, which is the last bucket's name, and
  answers 400 InvalidArgument to any other `max-buckets`
  ([rgw_rest_s3.cc:1789-1818](https://github.com/ceph/ceph/blob/e8604705a49fbd2e6559dfd9eef948e7eee22d1f/src/rgw/rgw_rest_s3.cc#L1789-L1818)).
  It writes `ContinuationToken` when more remain
  ([rgw_rest_s3.cc:1849-1859](https://github.com/ceph/ceph/blob/e8604705a49fbd2e6559dfd9eef948e7eee22d1f/src/rgw/rgw_rest_s3.cc#L1849-L1859)).
- **What AWS has beyond it** ([ListBuckets](https://docs.aws.amazon.com/AmazonS3/latest/API/API_ListBuckets.html)):
  - `prefix`, echoed as `Prefix`. Ceph's pull request for it,
    [ceph/ceph#67920](https://github.com/ceph/ceph/pull/67920), was closed unmerged.
  - `bucket-region`, and a `BucketRegion` for each bucket of a paged answer.
  - A page of 10,000 when a request names any of the other parameters without `max-buckets`.
- **Decision:** AWS's semantics, on both releases (the owner, 2026-12-26).
- **Behaviour:**
  1. `max-buckets` is a whole number from 1 to 10,000. Anything else, an empty value too, is 400 InvalidArgument
     before anything is listed.
  2. An answer that leaves buckets out has a `ContinuationToken`, and the request that sends it back goes on after the
     last bucket of that answer. The last page has none. A bucket made or deleted between two pages moves no other
     bucket out of the listing or into it twice.
  3. The token is the client's to send back and nothing more: it widens nobody's listing, and one that rgw-go
     cannot read, or longer than AWS's 1,024 characters, is 400 InvalidArgument. AWS calls its token obfuscated; the
     task says what rgw-go's holds.
  4. `prefix` lists the names that begin with it, one that equals it among them, and only those count against
     `max-buckets`. The listing begins at the prefix and ends behind it, so that it does not read the owner's whole
     list.
  5. `bucket-region` with the zonegroup's `api_name` lists as without it. For another region AWS's page says only that
     requests to an endpoint of a region other than the parameter's "are not supported"
     ([ListBuckets](https://docs.aws.amazon.com/AmazonS3/latest/API/API_ListBuckets.html)), and names no status or code.
     The task settles the answer.
  6. A request with none of the four parameters is answered as today, byte for byte, with every bucket.
- **Seams:** `op.ListBuckets` has `Marker` and `Limit` already. It takes the prefix too, and tells its caller where
  the next page begins, which it drops today when it stops at the limit.
- **Specs,** for the parameters, without a store: each at its bounds, empty, repeated and malformed. On a cluster of
  each release, for a user and an account: 25 buckets by pages of 10, of 1 and of 25; more buckets than
  `rgw_list_buckets_max_chunk` in one page; a bucket made and one deleted between two pages; the token's own bucket
  deleted; a prefix that is a whole name, that matches none, and that spans pages; both regions; the paginator of
  aws-sdk-go-v2. The answer without a parameter compared with today's.

  Deliberate breaks: a token written on a last page that is full; the limit counted before the prefix; the token's
  bucket listed twice.
- **s3-tests (PP-19):** `test_list_buckets_paginated` is in the branch, and radosgw fails it on both releases. Added:
  `max-buckets` out of range, and `prefix` across pages. `fails_on_rgw` on the releases. The pin moves in the same
  task.
- **Exclusions and registry:** `docs/differences.md` gains an entry for both releases, with what goes beyond Ceph's
  main. The registry entry's rgw-go line, which leaves the question open, gets the answer.
- **PR:** one. **Brief:** about 25 lines.

### Task F95: GetObjectAttributes fails when the head of a part cannot be read

Found on 2026-12-25 by the review of T-12's owner rows for the driver (#966), older than they are, and numbered here
before that pull request merged (PP-12).

- **Layer:** op. **Cluster:** yes, both releases.
- **Files:** `listParts`, which `GetObjectAttributes.Execute` calls last (`internal/op/objectread.go`), its specs
  (`internal/op/objectattrs_stored_test.go`), `docs/differences.md`, `docs/ceph-upstream-bugs.md`.
- **Security boundary:** yes: the request path. Adversarial review applies (PP-14).
- **Why.** `ObjectParts` takes one read of a head for each part it lists. `listParts` logs a read that fails and ends
  the list there, without an error. Run over HTTP on both releases, on an object of three parts with one read refused
  by EIO:

  | Refused read | Status | Parts listed | `PartsCount`, `TotalPartsCount` | `IsTruncated` |
  |---|---|---|---|---|
  | part 1's head | 200 | none | 3 | false |
  | part 2's head | 200 | 1 | 3 | false |
  | part 3's head | 200 | 1 and 2 | 3 | false |
  | the object's own head | 500 | | | |

  `IsTruncated` false tells the client that it has the whole list. One that reads the parts' sizes or checksums to fetch
  or to verify the object gets too few, and only the count shows it.
- **What radosgw does,** by source. v20.2.4: `list_parts` leaves its loop at a part whose state it cannot read, with
  `truncated` as it was
  ([rgw_sal_rados.cc:2898-2907](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/driver/rados/rgw_sal_rados.cc#L2898-L2907)),
  and `send_response` logs the error it returns and goes on to write the counts and `IsTruncated`
  ([rgw_rest_s3.cc:4081-4112](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_rest_s3.cc#L4081-L4112)).
  v19.2.7 has no GetObjectAttributes, which rgw-go serves on Squid as on Tentacle.
- **Behaviour:**
  1. A part's head that cannot be read fails the request with that failure's own answer, 500 for EIO, as the object's
     own head does. No part of the document is sent.
  2. Only a part that the page lists is read. A page that `max-parts` or `part-number-marker` keeps from the part
     answers as today.
  3. A part whose head is not there is no failed read, and is listed as today.
  4. A request that does not ask for `ObjectParts` reads no part's head, and one that meets no failure costs the reads
     it costs today.
- **Specs,** on a cluster of each release, with `cephtap`'s EIO on the read of a part's head:
  - the first, the second and the last part of three: 500 each, and no later part read;
  - the same object by pages of one part: the pages before the part and after it answer, and the part's own fails;
  - the object's own head: as before; a part whose head was removed: as before;
  - every other attribute asked for, without `ObjectParts`: answered, and no part's head read;
  - one over HTTP: the status, and a body that is the error document alone.

  "stops at a part head it cannot read, keeping the parts listed so far" holds today's behaviour and changes with it.
  "returns a canceled request's error rather than ending the list as a failed part head does" keeps its behaviour and
  loses its comparison.

  Deliberate breaks: the failure logged and the list ended; the failure answered with `IsTruncated` true; the part
  listed with its extent.
- **s3-tests (PP-19):** none: no S3 request makes a read fail.
- **Exclusions and registry:** `docs/differences.md` gains an entry, and "A version reply that does not decode fails the
  read" no longer names GetObjectAttributes as one that goes on. The registry gains radosgw's form, unreproduced unless
  the task runs it.
- **PR:** one. **Brief:** about 15 lines.

### Task F96: a metadata listing gets past objects stored under a locator

Found on 2026-12-26 by the review of [#970](https://github.com/jhoblitt/rgw-go/pull/970), run on both releases, and
numbered here (PP-12).

- **Layer:** radosclient and driver. **Cluster:** yes, both releases.
- **Files:** `ListPage` (`internal/radosclient/listpage.go`), the list token and `ListAfter`
  (`internal/radosclient/listtoken.go`), the contract of `ListObjectsFrom` (`internal/radosclient/cluster.go`), their
  specs; `docs/differences.md`, "Admin listing markers are rgw-go's own".
- **Security boundary:** yes: the token comes back from a client. Adversarial review applies (PP-14).
- **Why.** A page's token holds the name of its last object. The next page starts at the hash of that name, and skips
  whatever sorts at or before it (`internal/radosclient/listpage.go:46`). RADOS places an object that has a locator by
  the locator's hash
  ([OSDMap.cc:2685-2695](https://github.com/ceph/ceph/blob/v19.2.7/src/osd/OSDMap.cc#L2685-L2695),
  [OSDMap.cc:2711-2721](https://github.com/ceph/ceph/blob/v20.2.4/src/osd/OSDMap.cc#L2711-L2721)),
  and orders it by the locator before the name
  ([hobject.cc:335-370](https://github.com/ceph/ceph/blob/v19.2.7/src/common/hobject.cc#L335-L370),
  [hobject.cc:331-366](https://github.com/ceph/ceph/blob/v20.2.4/src/common/hobject.cc#L331-L366)).
  So after such an object the listing resumes at an unrelated place: behind it, and pages repeat, or ahead of it, and
  keys are skipped. The contract of `ListObjectsFrom` says that a token fits only objects without a locator, and
  nothing holds a namespace to that.
- **What was seen,** with objects put under a locator in `users.uid` of a throwaway site:

  | Objects | Squid | Tentacle |
  |---|---|---|
  | 30 users, a locator each, 3 a page | the same pages for ever: stopped after 200, with 11 of the 30 | ended after 4 of the 30 |
  | 30 ordinary users and one under a locator, 3 a page | ended after 27 of the 31 | ended after 30 of the 31 |
  | 8 ordinary users and 60 objects under locators that are no user, 7 a page | no answer in 5 s | no answer in 5 s |

  The same objects in one page of 1,000 are all listed. In the last row `Store.List` itself does not end, as it goes
  on until its page is full: one `GET /admin/user?list` runs until its client leaves. Which keys are missed
  depends on the hashes and on the placement groups.
- **What radosgw does,** by reading: its marker is a librados cursor, which holds the hash, the locator and the name, so
  it resumes in the right place. It lists the names of such objects like any other
  ([rgw_tools.cc:354-394](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/driver/rados/rgw_tools.cc#L354-L394),
  [rgw_tools.cc:370-410](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/driver/rados/rgw_tools.cc#L370-L410)).
- **Who meets it:** nobody through a gateway. Neither radosgw nor rgw-go writes an object under a locator in a metadata
  pool, so it takes a write by hand from someone with access to the pool. One such object is enough.
- **What it costs then:**
  - An administrator's list of users, buckets or metadata leaves some out, or never ends.
  - The walks of a whole section, in pages of 1,000, can miss a key too. They look for another holder of an access key,
    for another bucket or instance with the same id, and list every bucket for the admin API. A missed key lets two
    users hold one access key, or two buckets one id.
- **Not made worse by #970.** Of its four loops only the user list reads such a listing. The code before it gave the
  same answers to the same objects, and did not end where the new one does not: the endless loop is in `Store.List`,
  below the guard against an empty page. The other three read an owner's bucket list, which is the omap of one object.
- **Decision:** the token holds the last object's locator beside its name, and the page resumes by the hash and in the
  order RADOS uses. Refusing a namespace that holds such an object would let one stray object stop every listing.
- **Behaviour:**
  1. A listing by pages of any size ends, and gives each object's key once, whatever locators the objects have.
     Objects made or removed between two pages move no other object out of the listing or into it twice.
  2. A page that leaves no object behind it says so, also where the last object has a locator.
  3. The token of an object without a locator stays as it is today, byte for byte, and one given out before the change
     still resumes.
  4. A token that rgw-go cannot read, one with a damaged locator too, is refused as today. Name and locator may hold any
     byte, and no pair of them reads as another pair.
  5. A name stored both with a locator and without is two objects, and is listed twice, as radosgw lists it. A read of a
     key goes to the object without a locator, as today.
  6. A listing without locators sends the operations it sends today.
- **Seams:** none new. `ListObjectsFrom` hands on the locator already.
- **Specs.**
  - Without a cluster, over the listing source of `listpage_test.go`: locators that hash before and after the name, two
    objects with one locator, a locator equal to a name, the token's object gone, and the token's round trip with every
    kind of byte.
  - On a cluster of each release, for the sections user, bucket and bucket.instance, by pages of 1, 3, 7 and 1,000, each
    under a bound on its time and on its pages: the three rows above, objects of one hash, and each listing compared
    with the same one in a single page.
  - An access key held only by a user behind an object with a locator, with the walk in small pages: a second user is
    refused it.
  - The operations of a listing without locators, counted.

  Deliberate breaks: the hash taken from the name; the locator left out of the comparison; the locator compared after
  the name; the locator left out of the token.
- **s3-tests (PP-19):** none: no S3 request lists a metadata section.
- **Exclusions and registry:** the entry in `docs/differences.md` says what the token holds. The registry gains nothing.
- **PR:** one. **Brief:** about 15 lines.

### Task F97: a tagging document with an element S3 does not define is refused, not stored as an empty tag set

Found on 2026-12-26 by the review of F84, run on both gateways and both releases, and numbered here (PP-12).

- **Layer:** tags. **Cluster:** yes, both releases.
- **Files:** `ParseXML` (`internal/tags/xml.go`), read by `internal/s3/objectattrs.go`,
  `internal/s3/bucketsubres.go` and `internal/op/postobject.go`; their specs; `docs/differences.md`;
  `docs/ceph-upstream-bugs.md`.
- **Security boundary:** yes: a request's body. Adversarial review applies (PP-14).
- **Why.** F84 refuses another root. Below the root, `Tag` is looked up as an optional element and nothing looks at
  what the lookup did not find
  ([rgw_tag_s3.cc:32-43](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_tag_s3.cc#L32-L43),
  [rgw_tag_s3.cc:32-43](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_tag_s3.cc#L32-L43),
  main [rgw_tag_s3.cc:32-43](https://github.com/ceph/ceph/blob/2eb25b53f82b1e2b3d0840ff48cfc9a88fcec0fa/src/rgw/rgw_tag_s3.cc#L32-L43)).
  So `<Tagging><TagSet><Tg>...</Tg></TagSet></Tagging>` is answered 200 and clears every tag, as another root did.
  rgw-go reads it as every Ceph does.
- **What is read as nothing,** the same on rgw-go and radosgw, on 19.2.7 and 20.2.4:

  | Where | Document | Today |
  |---|---|---|
  | in `Tagging` | another name for `TagSet`; a `Tag` with no `TagSet` | 400, nothing changes |
  | | a `Tag` or an unknown element beside the `TagSet` | dropped |
  | | a second `TagSet` | dropped, and the first may be empty |
  | in `TagSet` | another name for `Tag`: misspelt, `tag`, `s:Tag`; a `Tag` one level deeper | dropped: every tag is lost when it was the only one |
  | | an unknown element beside a valid `Tag` | dropped, the `Tag` is stored |
  | in `Tag` | another name for `Key` or `Value` | 400, nothing changes |
  | | an unknown element, a second `Key` or `Value` | dropped, the `Tag` is stored |
  | in `Key` or `Value` | an unknown element | dropped, the text around it is stored |
  | in `Tagging` or `TagSet` | text between the elements | dropped |

- **What AWS documents:** MalformedXML, "The XML provided does not match the schema", for both PUTs
  ([api.go:11007](https://github.com/aws/aws-sdk-go/blob/v1.55.8/service/s3/api.go#L11007),
  [api.go:10041](https://github.com/aws/aws-sdk-go/blob/v1.55.8/service/s3/api.go#L10041)).
  [ceph/ceph#23486](https://github.com/ceph/ceph/pull/23486) quotes Amazon S3's 400 MalformedXML of 2018 to an
  unknown element beside a `Tag`. Nothing is documented for a POST object's field.
- **Decision: refuse them all, as AWS** (owner, 2026-12-26). Anything S3's schema does not define is 400
  MalformedXML with nothing changed: an unknown or misspelt element anywhere, a second `TagSet`, a repeated `Key` or
  `Value`, and text other than white space outside `Key` and `Value`. No merged Ceph fix settles it. Ceph's main
  refuses unknown elements so for PutPublicAccessBlock
  ([rgw_public_access.cc:4-18](https://github.com/ceph/ceph/blob/e76c7627c1cbfa3c298f11168a26685add1aa5da/src/rgw/rgw_public_access.cc#L4-L18))
  and PutBucketEncryption, and rgw-go does for both on both releases. A client that sends an unknown element beside
  valid tags, and is served by every radosgw today, is refused; beside a radosgw its answer depends on the gateway it
  meets.
- **Behaviour:**
  1. An element is taken only by its name and in its place: one `TagSet` in `Tagging`, any number of `Tag`s in it, one
     `Key` and one `Value` in each, in any order, and no element in those two. Any other element, a repeated one, or
     text other than whitespace outside `Key` and `Value` is refused.
  2. The PUTs answer 400 MalformedXML and a POST object 400 InvalidArgument, as F84's refusals do, before anything is
     written. The tags, the object and the index stay.
  3. An empty `TagSet` still clears the tags. Attributes, any default namespace, comments and processing instructions
     are read as today, and so are the limits and what they answer: a document wrong in both ways is MalformedXML.
  4. The reader of stored tags is untouched: tags stored today stay readable.
- **Seams:** none new.
- **Specs.** For the parser, without a store: every row of the table, each beside its valid neighbour; the documents of the AWS SDKs; an empty set. On a cluster of each release, for each of the three
  requests: a misspelt `Tag` alone, and one beside a valid `Tag`, refused with the tags, the versions and the index as
  they were.

  Deliberate breaks: the check made in `TagSet` alone; a second `TagSet` taken; an unknown element refused only when
  no valid `Tag` stands beside it; the refusal of a PUT after its write.
- **s3-tests (PP-19):** a misspelt `Tag` on each of the three requests, `fails_on_rgw`, and a known
  difference on both releases.
- **Exclusions and registry:** the registry's "radosgw drops the elements of a tagging document that it does not
  know, and clears the tags": its rgw-go line. `docs/differences.md` gains an entry beside "A tagging document
  whose root is not `Tagging` is refused", with what a client meets.
- **PR:** one. **Brief:** about 12 lines.

### Task F98: an empty aws-chunked upload sent with a chunked Transfer-Encoding and a decoded length of 0 is taken

Found on 2026-12-26 by the review of F87's change ([#978](https://github.com/jhoblitt/rgw-go/pull/978)), older than it,
run on main on both releases, and numbered here (PP-12).

- **Layer:** s3. **Cluster:** yes, both releases.
- **Files:** `putObjectParams` (`internal/s3/putobject.go`), `uploadPartParams` (`internal/s3/multipart.go`), their
  specs; `docs/differences.md`.
- **Security boundary:** yes: the length and the framing of an untrusted body. Adversarial review applies (PP-14).
- **Why.** Both functions refuse a request that names no length: one whose `ContentLength` is 0 and that sent no
  Content-Length header (`internal/s3/putobject.go:96`, `internal/s3/multipart.go:301`). The authenticator has put the
  decoded length in `ContentLength` by then, so a chunked upload that says it decodes to 0 bytes looks like one without
  a length. Any other decoded length, or none, passes.
- **What was seen,** over HTTP on both releases alike, on main at 81594e70f84 and on a radosgw of the release:

  | Request | rgw-go | radosgw |
  |---|---|---|
  | PutObject or UploadPart, `STREAMING-UNSIGNED-PAYLOAD-TRAILER`, decoded length 0, chunked | 411 MissingContentLength | 200, an empty object or part |
  | the same with its CRC32 in the trailer | 411 | 200 |
  | the same as `STREAMING-AWS4-HMAC-SHA256-PAYLOAD` | 411 | 200 |
  | UploadPartCopy, `STREAMING-UNSIGNED-PAYLOAD-TRAILER`, decoded length 0, chunked | 411 | 200, the part copied |
  | PutObject or UploadPart, decoded length 0, with a Content-Length in place of the chunked encoding | 200 | 200 |
  | PutObject or UploadPart, decoded length 0, with neither | 411 | 411 |
  | PutObject or UploadPart, `UNSIGNED-PAYLOAD` or the empty body's hash, an empty chunked body | 200 | 200 |

  Nothing is stored where rgw-go answers 411, so no data is lost: a client that sends an empty file so cannot store it.
- **What radosgw does:** it asks for a length or for a Transfer-Encoding of `chunked`, whatever the length is
  ([rgw_rest_s3.cc:2607-2612](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_rest_s3.cc#L2607-L2612),
  [rgw_rest_s3.cc:2760-2765](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_rest_s3.cc#L2760-L2765)).
- **Behaviour:**
  1. An aws-chunked PutObject, UploadPart or UploadPartCopy sent with `Transfer-Encoding: chunked` and a decoded length
     of 0 gets the answer that the same request gets today with a Content-Length, and stores the same. That holds for
     what is refused too: a wrong checksum or signature in its trailer, and data sent though the length says 0.
  2. A request with neither a Content-Length nor a chunked Transfer-Encoding stays 411, before any of it is read.
  3. Every other request is answered as today.
- **Specs,** on a cluster of each release, for the three operations: each of the three aws-chunked forms with a decoded
  length of 0, chunked and with a Content-Length, the two answers compared; an empty checksum trailer, right and wrong;
  data sent behind a length of 0; neither framing, 411; the next request on the connection answered as itself. The
  condition itself by its values, without a store.

  Deliberate breaks: the check dropped; the check held to the decoded length alone; one of the two functions left as it
  is.
- **s3-tests (PP-19):** an empty upload in the unsigned form, chunked, with a decoded length of 0: stored, and read back
  empty. Both releases of radosgw should pass it, so it needs no mark. The pin moves in the same task.
- **Exclusions and registry:** `docs/differences.md`, "An empty aws-chunked upload of a stated length needs a
  Content-Length", goes. The registry gains nothing: the defect is rgw-go's.
- **PR:** one. **Brief:** about 10 lines.

### Task F99: an op error matches its own sentinel and no other of the same code and status

Found on 2026-12-26 by WP-59's work, whose fourth review named the places.

- **Layer:** op. **Cluster:** no.
- **Files:** `Error.Is`, `WithMessage` (`internal/op/errors.go`), the callers below, their specs.
- **Security boundary:** yes: it decides what a refusal is taken for. Adversarial review applies (PP-14).
- **Why.** `Error.Is` compares the code and the status alone, so `errors.Is(err, S)` is true for every other error
  of S's code and status. Two sentinels of one code are two answers of radosgw's that differ in the errno, which the
  ops log and an admin's override read. These share both, from the source on 2026-12-26:

  | Code, status | Sentinels |
  |---|---|
  | AccessDenied, 403 | `ErrAccessDenied`, `ErrMFARequired` |
  | InvalidRequest, 400 | `ErrInvalidRequest`, `ErrInvalidCORSRules`, `ErrInvalidWebsiteRoutingRules` |
  | NoSuchEntity, 404 | `ErrNoRoleFound`, `ErrNoSuchEntity` |
  | NoSuchCORSConfiguration, 404 | `ErrNoCORSFound`, `ErrNoSuchCORSConfiguration` |
  | UnknownError, 500 | `ErrUnknown`, `ErrMetadataNameTooLong`; `errTopLevel` (`internal/op/adminmetadata.go`), `errAccountUsage` (`internal/op/adminusage.go`) |
  | InternalError, 500 | `ErrInternalError`, `ErrCompletionInProgress` |
  | InvalidArgument, 400 | `ErrInvalidArgument`; `errForm...` (`internal/s3/postform.go`), `errHeaderNotValidHere` (`internal/s3/multipart.go`) |

- **Where it matters.** Each of the first two was run once on 2026-12-26, with an authorizer that refuses with
  `ErrMFARequired`. No client meets either today: that error comes from DeleteObject, DeleteObjects and
  PutBucketVersioning alone, and these two judge reads. They are one new caller away from it.
  - `internal/op/getobject.go:213`, `GetObject.VerifyPermission`. On Tentacle it takes the refusal for a permission
    that is missing: 403 AccessDenied, "missing s3:GetObject permission", where the MFA is. The error has
    `ErrAccessDenied`'s errno, 13 and no longer 2044, and `isAccessDenial` (`internal/op/op.go:198`) lets an admin
    pass on that errno: the object is served to an admin whom radosgw refuses. On Squid the refusal stays as it is.
  - `internal/op/deletemarker.go:67`, `deleteMarkerVersion`. A read of a delete marker's version, refused so before
    its permission is judged, is answered 405 MethodNotAllowed to a requester who may read the version, with the
    marker's Last-Modified on a GET, where the refusal is the answer.
  - `internal/admin/render.go:184`, `internal/s3/errors.go:44`, `internal/s3/website_serve.go:290` and
    `internal/op/deleteobjects.go:607` ask for `ErrInternalError` or `ErrUnknown` to choose what to log as an error,
    and `internal/s3/website_serve.go:194` asks for `ErrUnknown` to find an error that radosgw's table has no row
    for. They mean the code, take the others of it too, and are right to. A stricter `Is` alone would break them: a
    metadata name that is too long would no longer be logged.
  - `ErrNoSuchEntity` is asked for in `internal/op/adminuser.go:521`, `internal/op/adminbucket.go:526`,
    `internal/op/metadata.go:243` and `:262`, `internal/op/adminaccount.go:122` and `:361`,
    `internal/driver/account.go:94` and `internal/authz/write.go:57` and `:80`. Nothing returns `ErrNoRoleFound`
    yet. Once something does, a missing role reads there as a missing account.
  - The specs. `MatchError(op.ErrCompletionInProgress)`, 5 times, passes for any InternalError, so a completion that
    fails in another way passes for one refused. `MatchError(op.ErrMFARequired)`, 12 times, passes for any
    AccessDenied; four of them compare the errno beside it.
- **Behaviour:**
  1. `errors.Is(err, S)` is true where err's error is S, or was made from S with another message (`WithMessage`), at
     any depth. It is false for any other sentinel, whatever its code and status.
  2. `ErrCompletionInProgress` goes on matching `ErrInternalError`, from which it is made, and `ErrInternalError`
     does not match it.
  3. Those that mean the code ask for the code.
  4. No answer, errno or log line that a client or an operator meets today changes.
- **Seams:** `op.Error`'s fields stay as they are for those that build one or read one.
- **Specs,** without a store: every pair of `Errors()` and of the unexported ones above, both ways; a sentinel with
  another message, wrapped, and with a message put on twice. `GetObject.VerifyPermission` on both releases and
  `deleteMarkerVersion`, each under `ErrMFARequired`: the refusal comes back as it was, with its errno, and an admin
  is refused. A metadata name that is too long is logged, and `errorStatus` gives -1 for it. Then the specs that ask
  for one of a pair: one that fails had passed for another error, and the task settles what is right for each, in
  the spec or the code.

  Deliberate breaks: the errno compared in place of the origin, under which `ErrCompletionInProgress` and
  `ErrInternalError` still match both ways; the origin lost by a second `WithMessage`; a log site left on
  `ErrUnknown`.
- **s3-tests (PP-19):** none: no answer changes.
- **Exclusions and registry:** none.
- **PR:** one. **Brief:** about 8 lines.

### Task F100: a failed copy-source condition is 412, and a part read past the last part or with a Range is refused, as on Amazon S3

Found on 2026-12-26 by WP-62 and its review, and decided the same day by the owner, on the review's table of answers:
these four, which every Ceph gives and Amazon S3 does not, follow Amazon S3. The review of this section added the last
two of the table by the same rule.

- **Layer:** op, s3. **Cluster:** yes, both releases.
- **Files:** `readConds.check` (`internal/op/readconds.go`), which CopyObject and UploadPartCopy share;
  `GetObject.prepare`, `redirectToPart` and `checkConditions` (`internal/op/getobject.go`); the codes in
  `internal/op/errors.go`; their specs, with `internal/s3/multipart_test.go`, `internal/s3/getobject_test.go`,
  `internal/driver/partrange_radosgw_test.go` and `test/gate`; `docs/differences.md`; `docs/ceph-upstream-bugs.md`.
- **Security boundary:** yes: the request path. Adversarial review applies (PP-14).
- **What each answers.** Amazon S3's answers are the recordings of aws/aws-emulator-evaluation-suite at f50b34c641b;
  no request went to Amazon. rgw-go answers today as the radosgw column does, and an UploadPartCopy as a CopyObject.

  | Request | radosgw 19.2.7 and 20.2.4 | Amazon S3 |
  |---|---|---|
  | CopyObject, `x-amz-copy-source-if-none-match` names the source's ETag | 304, run on both | 412 PreconditionFailed: [copy-source-and-destination-conditions](https://github.com/aws/aws-emulator-evaluation-suite/blob/f50b34c641b6bf6672ece25e44e6ac269475d276/wire/s3/copy-source-and-destination-conditions.json) step 7 |
  | UploadPartCopy, the same | 200, run on both: it reads no condition | 412: the same file, step 31 |
  | CopyObject, `x-amz-copy-source-if-modified-since` is the source's own date | 304, run on both | 412: [check_s3_conditional_precedence_and_lifecycle_headers_copy](https://github.com/aws/aws-emulator-evaluation-suite/blob/f50b34c641b6bf6672ece25e44e6ac269475d276/behavioral/s3/check_s3_conditional_precedence_and_lifecycle_headers_copy.py), "not 304 as on GET" |
  | UploadPartCopy, the same | 200, run on both | not recorded |
  | either copy, that date in the future | CopyObject 304, UploadPartCopy 200, run on both | 200, the object or part copied: [copy-source-and-destination-conditions](https://github.com/aws/aws-emulator-evaluation-suite/blob/f50b34c641b6bf6672ece25e44e6ac269475d276/wire/s3/copy-source-and-destination-conditions.json) steps 8 and 32 |
  | GET with `partNumber` past the last part | 400 InvalidPart, run on both | 416 InvalidPartNumber, "The requested partnumber is not satisfiable": [read-overrides-part-numbers-and-checksum-mode](https://github.com/aws/aws-emulator-evaluation-suite/blob/f50b34c641b6bf6672ece25e44e6ac269475d276/wire/s3/read-overrides-part-numbers-and-checksum-mode.json) step 12, and step 21 for an object not uploaded in parts |
  | HEAD, the same | 400, run on both | 416 without a body: the same file, step 14 |
  | GET with `Range` and `partNumber` | 206 and that range of the part, run on both | 400 InvalidRequest, "Cannot specify both Range header and partNumber query parameter": the same file, step 10 |
  | HEAD, the same | as GET, run on both | 400 without a body: [batch-keys-tagging-digests-and-part-reads](https://github.com/aws/aws-emulator-evaluation-suite/blob/f50b34c641b6bf6672ece25e44e6ac269475d276/wire/s3/batch-keys-tagging-digests-and-part-reads.json) step 27 |
  | GET with a `partNumber` that is not a number from 1 to 10000 | 400 InvalidPart, run on both | 400 InvalidArgument, "Part number must be an integer between 1 and 10000, inclusive": [read-overrides-part-numbers-and-checksum-mode](https://github.com/aws/aws-emulator-evaluation-suite/blob/f50b34c641b6bf6672ece25e44e6ac269475d276/wire/s3/read-overrides-part-numbers-and-checksum-mode.json) steps 11 (0) and 13 (10001), [csvcols-part-number-reads](https://github.com/aws/aws-emulator-evaluation-suite/blob/f50b34c641b6bf6672ece25e44e6ac269475d276/wire/s3/csvcols-part-number-reads.json) step 7 (`one`) |
  | either copy, `x-amz-copy-source-if-modified-since` that is no date | CopyObject 400 InvalidArgument, UploadPartCopy 200, run on both | 200, the object copied: [copy-source-and-destination-conditions](https://github.com/aws/aws-emulator-evaluation-suite/blob/f50b34c641b6bf6672ece25e44e6ac269475d276/wire/s3/copy-source-and-destination-conditions.json) step 10, a CopyObject |

- **Where radosgw does it.** A copy's conditions are judged by a GET's read, which fails both with 304
  ([rgw_rados.cc:7143-7145](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/driver/rados/rgw_rados.cc#L7143-L7145) and
  [rgw_rados.cc:7169-7174](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/driver/rados/rgw_rados.cc#L7169-L7174);
  [rgw_rados.cc:7805-7807](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/driver/rados/rgw_rados.cc#L7805-L7807) and
  [rgw_rados.cc:7832-7837](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/driver/rados/rgw_rados.cc#L7832-L7837)).
  The same read answers a part that is not there with InvalidPart, before it judges a condition
  ([rgw_rados.cc:7079-7092](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/driver/rados/rgw_rados.cc#L7079-L7092),
  [rgw_rados.cc:7741-7754](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/driver/rados/rgw_rados.cc#L7741-L7754)).
  `partNumber` is parsed alone, and nothing compares it with the Range
  ([rgw_rest_s3.cc:317-328](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_rest_s3.cc#L317-L328),
  [rgw_rest_s3.cc:320-331](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_rest_s3.cc#L320-L331)).
- **What Amazon documents.** Of a copy: "Copies the object if it has been modified since the specified time", and 412 for
  a failed If-None-Match beside an If-Modified-Since that holds, for CopyObject ([api.go:14643](https://github.com/aws/aws-sdk-go/blob/v1.55.8/service/s3/api.go#L14643)) and UploadPartCopy
  ([api.go:42838](https://github.com/aws/aws-sdk-go/blob/v1.55.8/service/s3/api.go#L42838)). Nothing says what answers a failed If-Modified-Since alone. Of `partNumber` it says that it
  "Effectively performs a 'ranged' GET request for the part specified" ([api.go:24156](https://github.com/aws/aws-sdk-go/blob/v1.55.8/service/s3/api.go#L24156)), and nothing of a number out of
  range or of a `Range` beside it: for those two the recordings are the only source.
- **Upstream:** [#40808](https://tracker.ceph.com/issues/40808) and [#82230](https://tracker.ceph.com/issues/82230), with
  [ceph/ceph#73201](https://github.com/ceph/ceph/pull/73201) open, for the copy's 304. That change answers 412 to a date
  in the future too, which Amazon S3 does not.
- **Behaviour:**
  1. A CopyObject or UploadPartCopy whose `x-amz-copy-source-if-none-match` names the source's ETag is 412
     PreconditionFailed, as `*` is since WP-62, and nothing is written.
  2. The same for an `x-amz-copy-source-if-modified-since` that the source has not passed, its own second included. A
     date later than the gateway's clock is no condition, and the source is copied. No recording has the source's own
     date on UploadPartCopy, or a date between the source's and now on either: a spec settles both by the documented
     rule, 412.
  3. A GET or HEAD with a `partNumber` that names no part of the object is 416 InvalidPartNumber, with Amazon's message
     on a GET, whose body also has PartNumberRequested and ActualPartCount. Part 1 of an object not uploaded in parts
     stays the whole object. A part whose head is lost stays 400 InvalidPart: it is not past the last part.
  4. A GET or HEAD with both a `Range` and a `partNumber` is 400 InvalidRequest, with Amazon's message on a GET,
     whatever the range is.
  5. A `partNumber` outside 1 to 10000, or that is not a number, is 400 InvalidArgument, with Amazon's message, ArgumentName
     and ArgumentValue on a GET. No recording has a HEAD: it answers 400 without a body, as it does to a `Range`.
  6. A copy-source date that does not parse is no condition, and the source is copied. The recording has
     If-Modified-Since on CopyObject alone. If-Unmodified-Since and UploadPartCopy follow by RFC 9110, sections 13.1.3
     and 13.1.4, which have such a date ignored.
  7. Nothing else moves: a GET's or HEAD's own failed conditions stay 304 and 412, and its own dates are read as today.
- **The order,** when two of them fail:
  - Two source conditions: 412 whichever is judged first. If-None-Match still turns If-Modified-Since off, and If-Match
    turns If-Unmodified-Since off (steps 11, 12 and 18 of the first file).
  - A source condition and a `x-amz-copy-source-range` past the source's end: no recording has both. The condition first,
    as rgw-go does today. A malformed range is refused as today.
  - A condition of a GET or HEAD and a part past the last: the condition first, where radosgw answers for the part. Two
    recordings show it, both on an object not uploaded in parts: a GET with a failed If-Match is 412, a HEAD with
    `If-None-Match: *` is 304 ([object-reads-combining-ranges-parts-conditions-and-overrides](https://github.com/aws/aws-emulator-evaluation-suite/blob/f50b34c641b6bf6672ece25e44e6ac269475d276/wire/s3/object-reads-combining-ranges-parts-conditions-and-overrides.json) steps 10 and 13). For an
    object uploaded in parts, and for a failed date, it is inferred from them. A date is then judged on the object's own,
    since there is no part.
  - A key that does not exist is 404 with a `partNumber`, a failed condition beside it or not: step 17 of that file has it
    for part 1. For a higher number it is inferred: without an object there is no last part.
  - `Range` with `partNumber`, or a `partNumber` that is no part number, and anything else wrong: no recording has either
    beside a missing key, a refused permission or a failed condition. Both need no more than the request, so they stand
    where a `partNumber` that is no number is refused today: after the permission and the key, before the conditions and
    the part. With both, the number is refused first, as today.
- **Seams:** none new.
- **Specs,** on a cluster of each release:
  - Each row of the table, rgw-go beside the release's radosgw, with the destination or the part absent after a refusal.
  - Both copies with a date a second before the source's, its own, one between it and now, and one in the future.
  - Each pair of the order above.
  - 3 and 4 by GET and HEAD, on an object of one part, of three, not uploaded in parts and of a named version; plain and
    compressed; a `Range` that is malformed, suffixed or past the end; a HEAD's refusal without a body and the next
    request on the connection answered as itself.
  - 5 by GET and HEAD: 0, -1, 10001, a number past 64 bits, `one` and an empty value; 10000 is 416.
  - 6 on both copies, each date alone, and beside an ETag condition that fails.

  Deliberate breaks: 412 for the ETag alone; a GET's 304 changed too; the source's own second taken as passed; a future
  date refused; the part looked for before the condition; 416 for a part whose head is lost; `Range` refused on GET alone;
  10001 answered 416; an unparsable date that fails the copy.
- **s3-tests (PP-19).** `test_copy_object_ifnonematch_good` asks for 412, which rgw-go then answers and neither release's
  radosgw does: a known difference on both. The tests of a part read ask for 400 InvalidPart past the last part. Of Ceph's,
  `test_multipart_get_part` and `test_multipart_single_get_part` are known differences already, and
  `test_non_multipart_get_part`, which both gateways pass today, becomes one. WP-62's three lose that request. Added,
  `fails_on_rgw`: a failed If-Modified-Since at the source's own date on CopyObject; both conditions on UploadPartCopy; a
  part past the last, and a `Range` beside `partNumber`, each by GET and HEAD; a `partNumber` of 0
  and of 10001; a copy with an If-Modified-Since that is no date. The pin moves in the same task.
- **Exclusions and registry:**
  - `docs/differences.md`: "A copy's other failed source conditions answer 304, as radosgw and unlike Amazon S3" goes, and
    "A copy whose If-None-Match is a failed `*` answers 412" takes in both conditions and the date in the future;
    "UploadPartCopy checks the copy-source conditions" names 412 for 304, and no 400 for a date; "A read by partNumber
    answers 206 and where its part lies" loses its sentence on a `Range`, and gains the three refusals and their order.
  - `docs/ceph-upstream-bugs.md`: the rgw-go line of "radosgw's CopyObject answers 304 where a source condition fails"; new
    entries for the 400 InvalidPart past the last part and of a number outside 1 to 10000, for the `Range` served beside
    `partNumber`, and for the 400 of a copy-source date that does not parse, each after a search.
- **PR:** one. **Brief:** about 25 lines.


### Task F105: a metadata write or removal whose notify is early, lost or never sent leaves no old record cached

Found on 2026-12-27 by the review of [#994](https://github.com/jhoblitt/rgw-go/pull/994), run on both releases, and
numbered here (PP-12).

- **Layer:** driver. **Cluster:** yes, both releases.
- **Files:** `run` and its callers (`internal/driver/sysobj.go`), `Store.EndWaits` (`internal/driver/store.go`) and its
  caller (`internal/cli/serve.go`), their specs; `docs/differences.md`; `docs/ceph-upstream-bugs.md`.
- **Security boundary:** yes, as F71's: users, access keys, buckets and their policies are read through the metadata
  cache. Adversarial review applies (PP-14).
- **Why.** F71 keeps a record out of the cache when a notify crossed its read. Three kinds of change have no such
  notify:
  - The request ends while its write or removal is on its way. The client library gives the wait up, the gateway sends
    its invalidation, and RADOS applies the change after that. Every gateway that read the record in between serves the
    old one until the entry expires, 900 s by default.
  - The change lands, and the gateway gets a timeout for an answer. It sends no notify.
  - A removal answered so leaves the entry of its own gateway too.

  A new Deny in a bucket's policy that went so is not applied. A user's write does not end with its request, so a
  suspension meets the last two alone.
- **What was seen,** with two gateways that had the record cached. After a write or a removal that landed late, both
  served the old record. After a write answered with a timeout, the other gateway did, and after a removal answered so,
  both.
- **What radosgw does,** by reading: it does not end an operation when its client leaves, so the first case is not
  its own. It has the other two when `rados_osd_op_timeout` is set.
- **Behaviour:**
  1. The notify of a change follows the change. A request whose client has left stays for the answer, as radosgw's
     does, for 30 s at most (a user's write, which its request does not end, until RADOS answers), and is counted against `rgw_max_concurrent_requests` until its notify is done. So
     what departed requests hold, their records, goroutines and the threads their notifies block, is bounded by
     that cap, and a request past it answers 503 SlowDown before it writes anything. Work that outlived its request
     had no bound: in review, 400 departed requests under a cap of 4 held 183 MiB, and 300 notifies 331 threads.
  2. A change whose outcome is not known, after a timeout or a lost connection, may have landed: the gateway's own
     entry goes and the invalidation is sent, for a removal as for a write.
  3. A change that RADOS refused sends nothing, as today, and so does a request that had ended before its change was
     sent.
  4. A change answered in time sends what it sends today: itself and one notify.
  5. A gateway that stops serves on until these requests are over, their notifies sent, for the drain's 20 s. A
     change that has no answer by then is given up and its invalidation sent, so that the driver's last work still
     fits in the 30 s Kubernetes grants. A user's write, which nothing ends, and a notify that a gateway does not
     answer can outlast that, as before the task and as in radosgw.
- **What stays open:** a change that RADOS applies after it was given up, or after the client library's timeout, follows its
  notify. A gateway that reads the record in between keeps the old one until it expires. Only an entry that is checked
  against RADOS would end that.
- **Seam:** one place sends every change of a metadata object and judges its answer, so no caller can leave the notify
  out.
- **Specs, on a cluster of each release,** for a write, a change of attrs, a removal and a removal at a version, each
  with two gateways that have the record cached:
  - The change held past its request's end, then let go: the request does not answer before the change has its
    answer, both gateways serve the old record while it is held, and both the new one once it has answered.
  - The change landed and its answer lost: both gateways serve the new record at once. With the notify lost as well,
    the gateway that made the change does.
  - The change held for longer than the wait: the invalidation goes when the wait is over, and not before. The same at
    once when the gateway ends its waits, and for a request that ends after that.
  - An access key taken off its user, and its index removed, each with its answer lost: the other gateway refuses the
    key at once.
  - The operations sent: by a change in time, by one RADOS refuses, by one refused after its request ended, and by a
    request that had ended.
  - Through the S3 handler: a Deny put into a bucket's policy on the second gateway by a request that ends before the
    write lands. The first gateway refuses the request it denies once it has.
  - Through the S3 handler, 400 requests that change a bucket's tags and leave, under a cap of 4: no more than 4
    changes are held, the others answer 503 SlowDown, and the goroutines stay level; with a watcher that answers no
    notify, the process's threads do.
  - A frontend stopped while a departed request's change is held: it returns once the change has its answer and its
    notify is sent. `serve` ends the waits when the drain's time is over, and when the frontend has returned.
  - The rgw-go binary, stopped while the answer to a departed client's change is held in it, answer and all RADOS's own:
    another gateway serves the new record once the 20 s are over, and before the 30 s are.
  - The wait a gateway opens with is 30 s.
- **Deliberate breaks:** the change cut off with its request; its request answered before the change is; none sent
  after a lost answer; the gateway's own entry kept then; the wait without a bound; an invalidation for a refused
  change; a gateway that never ends its waits, and one that ends them as the drain begins; `Store.EndWaits` emptied;
  `serve` given a no-op for it, and an hour for the drain; the 30 s changed.
- **s3-tests (PP-19):** none: the state needs a second gateway and a write held on its way to RADOS.
- **Exclusions and registry:** `docs/differences.md`, "Metadata cache invalidation, both directions", says when the
  notify is sent. The registry gains "radosgw tells no gateway of a metadata change that timed out".
- **PR:** one, with F71. **Brief:** about 15 lines.

### Task F106: a metadata put raises the version of its record

Found on 2026-12-27 by the second review of [#994](https://github.com/jhoblitt/rgw-go/pull/994), run on both releases,
and numbered here (PP-12).

- **Layer:** op and driver. **Cluster:** yes, both releases.
- **Files:** `writeVersion` (`internal/driver/metadata.go`), `putOTP` (`internal/driver/metadata_otp.go`),
  `op.PutUserOptions` and `PutMetadataUser` (`internal/op`), their specs; `docs/differences.md`;
  `docs/ceph-upstream-bugs.md`.
- **Security boundary:** yes, as F71's: the put changes users, access keys, buckets and their policies. Adversarial
  review applies (PP-14).
- **Why.** A write is guarded by the version it read. A put stores the version its document names, so a copy that is
  edited and put back takes the record's version down. The next write brings it back to a version the record had with
  another content, and a slow request that read that content passes its check and writes it over the put. In review, a
  suspension made so was lifted.
- **What radosgw does:** the same at v19.2.7 and v20.2.4. [ceph/ceph#71779](https://github.com/ceph/ceph/pull/71779),
  merged on 2026-09-24 and first in v22.0.0, reads the document's `ver` no more
  ([rgw_metadata.cc:318-329](https://github.com/ceph/ceph/blob/a9e3451f5882d4d3f2aa6373297235c6c9f96d83/src/rgw/rgw_metadata.cc#L318-L329)).
- **Behaviour,** on both releases, the records' formats unchanged:
  1. A put of a `user`, a `bucket` or a `bucket.instance` over a stored record writes the version it read plus one,
     under the same tag, whatever version the document names.
  2. A put that makes a record, and every `otp` put, which writes its object anew, gives it a fresh tag. A version of a
     record that was removed does not come back either.
  3. `update-type=update-by-version` compares the document's version as before: it decides whether the put applies, and
     no more.
- **What stays:** F71's rule that the cache drops an entry when an older version of it is put. No put of rgw-go's lowers
  a version now, but one by a radosgw of the releases rgw-go runs beside does.
- **Specs, on a cluster of each release:**
  - For each of the three sections, documents of an older, the same, a higher and another tag's version: each put
    raises the record's version by one.
  - An `otp` document put back, and a user's after its removal: the tag is another.
  - A user's document put back with a suspension, then one more write: a write that read the user before the put is
    refused, and the user stays suspended. A real radosgw on the same site takes the version back, and there the write
    lifts the suspension.
- **Deliberate breaks:** the document's version written for a stored record; for a new one; for an otp object.
- **s3-tests (PP-19):** none: s3-tests does not call the metadata API.
- **Exclusions and registry:** `docs/differences.md`, "The metadata sections write only what keeps a user or bucket
  whole". The registry gains "radosgw's metadata put sets the record's version back".
- **PR:** one, with F71. **Brief:** about 15 lines.

### Task F110: a user id that holds the tenant delimiter is refused at creation or served whole, and never answered 500

Found on 2026-12-30 by the adversarial review of S28, outside its change and older than it, and numbered here (PP-12).

- **Layer:** op and driver. **Cluster:** yes, both releases.
- **Security boundary:** yes: a create decides whose record is written. Adversarial review applies (PP-14).
- **Why.** The user `$$a$b`, the default tenant's `a$b`, has the string form of tenant a's user `b`, and a user's
  record is named by it.
  - rgw-go's admin API creates `$$a$b` where `a$b` is free, 200. Every admin call on `$$a$b` is then 500, where
    radosgw's is 404, so the user can be neither changed nor removed but by `metadata rm user:a$b`.
  - That user's PutObject is 500, since the read of the user for its quota fails (`internal/driver/stats.go`). radosgw
    v19.2.7 answers 200.
  - A create of `$$a$b` over tenant a's user `b` answers 500 and changes nothing. In the other order it is 409.
- **What radosgw does:** at v19.2.7 and v20.2.4 the same create succeeds and overwrites tenant a's user `b`, whose key
  then gets 403, while the new key reads and writes its bucket (`docs/ceph-upstream-bugs.md`, "radosgw lets the creation
  of a user take over another user's record").
- **To decide, before the task starts.** Either rgw-go refuses at creation every id whose string form and parse are not
  inverses, and then says what it does with such a user that a radosgw created, which is stored as the other reading; or
  it serves the user whole.
- **What stays either way:** the RADOS formats are byte-identical with radosgw's, and no create overwrites another
  user's record.
- **Behaviour, specs, deliberate breaks and s3-tests:** written once the decision is made.
- **Exclusions and registry:** the rgw-go line of the registry entry above; `docs/differences.md`, where the decision
  differs from radosgw.
- **PR:** one.

## When the tasks were numbered, and their reviews

The list is closed, and F92, F95 and F96 are not on it: they and every later task say in their own sections where they were
found and which review they get.

F4 gets an adversarial review; no F task is an OLH driver task, so none takes P3's Fable review. F21 to F35
were numbered on 2026-11-28, after phase 2 began: F21 to F29 from the sweeps of 2026-11-21, F30 to F32 from
the frontend sweep of 2026-11-28, and F33 to F35 from the fuzz runs of 2026-11-28; F36 to F38 were numbered on
2026-11-29 from the rados-formats fuzz run, F38 being the audit that run named rather than a defect it found.

F39 and F40 were numbered on 2026-11-29 from F27 and F29's own task and adversarial reviews: F39 is the
cluster case F27's brief asked for and a Cluster: no task cannot carry, F40 the collect-then-render shape F29
removed from the usage route and left in the bucket listing, and F41 the same unbounded read F30 closed on the
frontend, found one listener over on the metrics server. F42 to F46 were numbered on 2026-11-30 from the same
wave's reviews: F42 from WP-37's, F43 and F44 from F30's adversarial pass, F45 and F46 from WP-31's two. They
are maintenance of phase 1 code like the rest of the unit. F21 to F27, F30, F31 and F33 get adversarial
review, and so do F39, whose value a client chooses, F41, whose listener serves pprof, F43, which is F30's own
boundary, and F45, which is an authorization rule; F36 to F38 and F40 do not, since no request writes the
records they decode or chooses what the listing holds. F52 was numbered on 2026-12-21 from C13's sweep of the
decisions that rest on a cached bucket record, and gets adversarial review. F53 and F54 were numbered on
2026-12-22 from F52's adversarial review. F57 was numbered on 2026-12-22 from F55's, and gets adversarial
review. F58 was numbered on 2026-12-22 from F53's, and gets adversarial review. F61 was numbered on 2026-12-22
from F33's, and gets the standard review, since it changes no answer. F62 and F63 were numbered on 2026-12-22
from F48's, and get it too.

F64 and F65 were numbered on 2026-12-23 from F57's second review: F64 gets the standard review, F65
adversarial review. F66 and F67 were numbered the same day from F64's search, F68 from F65's review, and F69
and F70 from F66's; all five get adversarial review. F60 is not used. F71 was numbered on 2026-12-23 from
T-12's work on a flaky spec, and gets adversarial review. F72 to F75 were numbered on 2026-12-24 from specs
that T-12 moved to a real cluster. F72, F73 and F74 get adversarial review, F75 the standard review. F76 was
numbered the same day from F66's, and gets adversarial review. F77 was numbered the same day from a spec that
T-12 moved to a real cluster, and gets the standard review. F78 was numbered the same day from T-12's work on
the op's specs, and gets adversarial review. F79 was numbered the same day from WP-56's review, and gets
adversarial review. F80 was numbered the same day from the search for what only multisite uses.

F81 and F82 were numbered the same day from F32's runs of malformed chunked bodies, and get adversarial
review. F83 was numbered on 2026-12-25 from F38's audit, and gets the standard review. F59 was numbered on
2026-12-22 from V42's, and gets adversarial review. F91 was numbered on 2026-12-25 from WP-59's work, and gets
adversarial review. F93 was numbered on 2026-12-26 from the review of #967, and F94 was added the same day by
the owner. Both get adversarial review. F75 was widened the same day from T-12's group 15.

## Defects

The report's registry changes (§4), with the task that carries each. Status stays unreproduced
until a running release shows the defect (PP-11); F11's re-record shows v19.2.7's fixes on a
running cluster for the tests it reasons.

| # | Defect | Releases | Class | Status | rgw-go's choice | Task |
|---|---|---|---|---|---|---|
| FX-1 | SigV4 refuses an unsigned Content-Type (registry) | v20.2.4 (and v19.2.6); fixed in v19.2.7, eb63ba5d7de | S3-correctness, fails closed | as the registry records it | accepted on both, as v19.2.7, once F4's precondition holds; a Tentacle exclusion (the owner, 2026-10-13, P5) | F2, F4 |
| FX-2 | SigV4 refuses an unsigned x-amz-content-sha256 (new) | v20.2.4 (and v19.2.6); fixed in v19.2.7, 1db3ab3b185; not on the tentacle branch | S3-correctness, fails closed | unreproduced | as FX-1 | F2, F4 |
| FX-3 | A re-sent CompleteMultipartUpload answers an empty ETag (registry) | v19.2.6 only; fixed in v19.2.7, 4b567265365 | S3-correctness | as recorded | the stored ETag on both | F2, F5, F6 |
| FX-4 | x-amz-expiration reports a NoncurrentVersionExpiration rule (new) | v20.2.4 (and v19.2.6); fixed in v19.2.7, 4dac1850993; tentacle 30daa120099, no tag | S3-correctness | unreproduced | C-D7's form on both; a Tentacle exclusion (P5) | F2; C2 |
| FX-5 | A lifecycle transition of an encrypted multipart object drops its part lengths (new) | v19.2.6, v20.2.0, v20.2.1; fixed in v19.2.7, b9b65194f64, and v20.2.2 | data corruption | unreproduced | C11 writes the part lengths as both floors do; objects v19.2.6 transitioned stay damage rgw-go cannot repair | F2; C11 |
| FX-6 | A write whose bucket was resharded since the request read it fails 404 (registry) | v20.2.4 (and v19.2.6); fixed in v19.2.7, 596eaf34725 | S3-correctness | as recorded | retry on both, re-reading from RADOS (FD-6); a Tentacle exclusion (P5) | F2, F7 |
| FX-7 | A bucket instance metadata put drops the object lock rule (registry), with v19.2.7's residual: a document without `obj_lock` still resets it | v20.2.4 (and v19.2.6); the residual at v19.2.7 | as recorded (weakens a WORM bucket) | unreproduced, derived from the source | v19.2.7's JSON on both (F8); the stored rule kept when absent (F9, FD-8); exclusions | F2, F8, F9 |
| FX-8 | PUT refuses a quoted If-Match, and answers 412 for one on a missing key (registry) | quoting and the 412 v19.2.6 only, fixed by ce98cebb815; the prefix comparison at both floors | S3-correctness | as recorded | v20.2.4's conditions on both, phase 1's, unchanged | F2, F3 |
| FX-9 | Write conditions fail an If-None-Match ETag on a missing key and skip a head without a write tag (registry) | v19.2.6 only | S3-correctness | as recorded | unchanged | F2 |
| FX-10 | DeleteObject removes the head without checking its write tag (registry, retitled) | v19.2.7, v20.2.4, main | as recorded | as recorded | the guard kept on both (phase 1's exclusion) | F2, F3 |
| FX-11 | DeleteObjects asks for MFA for the keys that need none and not for the versions (registry, retitled) | v19.2.7, v20.2.1 to v20.2.4 | security (MFA bypass) | unreproduced | main's check on both | F2, F3 |
| FX-12 | UploadPart fails with If-None-Match: * (registry) | v20.2.4; v19.2.7 still ignores the conditions | as recorded | as recorded | unchanged | F2 |
| FX-13 | radosgw faults on a zero `rgw_gc_max_objs` (registry): its runtime-change crash | now kept from happening at both floors by the `startup` flag | as recorded | as recorded | unchanged; #75958 not asserted closed | F2 |
| FX-14 | DeleteObjects reports another key's result (conditional, 41984610868, #76960) | v19.2.6 only | S3-correctness | added only if F11's re-record shows a flip it explains | each key's own result, phase 1's | F11, then a docs PR |
| FX-15 | A SigV2 presigned request's x-amz-meta-* and session token can move between its headers and its query with the signature kept (new, F15-2) | v19.2.7, v20.2.4 | security | unreproduced | one meaning wherever the split falls; a name on both sides refused; exclusions | F17 |
