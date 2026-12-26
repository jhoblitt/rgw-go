# Phase 2 unit C: lifecycle

Threat model: a client adversary at the configuration ops' parser boundary (the
LifecycleConfiguration grammar, its limits and Content-MD5), which gets adversarial review
(PP-14); the worker acts only on stored configurations and defends against honest mistakes and
races (radosgw's worker, client writes during a pass, a worker that dies or stalls), its lock
check judged as L's enforcement is.

## Scope

Spec §9, phase 2: "lifecycle with the worker for expiration, noncurrent expiration, multipart
abort and in-cluster storage-class transition"; spec §7: "phase 2 adds lifecycle" to the
workers. In this unit that is:
- **Configuration ops:** PutBucketLifecycleConfiguration, GetBucketLifecycleConfiguration and
  DeleteBucketLifecycle (`?lifecycle`), with the rule grammar of ID, Status, Filter (Prefix,
  Tag, And, ObjectSizeGreaterThan and LessThan, ArchiveZone) or the legacy Prefix,
  Expiration, NoncurrentVersionExpiration, AbortIncompleteMultipartUpload, Transition and
  NoncurrentVersionTransition.
- **The lc index:** the `lc.<i>` shards, their entries and heads, and the side effects of
  bucket deletion and `bucket.instance` metadata puts.
- **Headers:** `x-amz-expiration` on GET, HEAD and PutObject; `x-amz-abort-date` and
  `x-amz-abort-rule-id` on CreateMultipartUpload.
- **The worker:** current and delete-marker expiration, noncurrent expiration, abort of
  incomplete multipart uploads, and transition to a storage class of the bucket's placement,
  under radosgw's shard lock and claim protocol, beside radosgw's own worker.
- **The parity set:** the lifecycle and object-lock s3-tests, the admin subtest and the Rook
  sub-test, recorded on both releases (C12), and the cross-gateway gates (C13).

Not in this unit: cloud-s3 transition, restore, and v20.2.4's restore expirer, which
`docs/differences.md` keeps out ("Storage-class transitions inside the cluster are not
excluded"); the s3-tests harness and selection, which the T unit owns; no admin REST route
reads or writes lifecycle at either tag, so no admin op is added.

Exclusions this unit retires:
- "A stored lifecycle configuration answers 501 until phase 2" (C6);
- "No x-amz-expiration" and "No x-amz-expiration on a write" (C8);
- the lifecycle half of "The instance's lifecycle configuration and topic mappings, which
  radosgw updates after the write, are not kept by rgw-go yet" (C7).

## Decisions

The index's rulings this unit carries are D10, D11 and D14, the pending-owner default P1, and
the controller's ruling that splits C10 (C-D16).

| Id | Decision | Reason |
|---|---|---|
| C-D1 (D10) | rgw-go honours `rgw_enable_lc_threads`, default true, and runs radosgw's shard-lock and claim protocol, so either or both workers may run on a zone. It departs from the protocol in two places only: the head rule for an entry it leaves unclaimed (C-D4, C-D16), and the claim re-read, which before a bucket, at every listing page and before the post-state stops a pass whose claim is no longer its own. | radosgw documents several LC threads per zone as supported ([rgw.yaml.in:244-260](https://github.com/ceph/ceph/blob/v19.2.7/src/common/options/rgw.yaml.in#L244-L260), [rgw.yaml.in:252-268](https://github.com/ceph/ceph/blob/v20.2.4/src/common/options/rgw.yaml.in#L252-L268)), its lock and claim arbitrate, and deferring to it would leave lifecycle undone in an rgw-go-only zone. |
| C-D2 (D11) | Current expiration on a versioning-suspended bucket writes the null delete marker, as S3 does: a null current version is replaced and so removed, and a non-null current version is kept as noncurrent. | radosgw deletes the current version permanently there, and an older version resurfaces (defect LL-2). The marker is the one radosgw's own DeleteObject writes on such a bucket, so the RADOS state stays compatible. AWS's table "Lifecycle actions and bucket versioning state" (S3 User Guide, "Lifecycle configuration elements") states the S3 rule. |
| C-D3 | Every permanent removal the worker makes runs the lock predicate noncurrent expiration has: a retention date after now, a legal hold ON, or a lock attr that does not decode keeps the object. A delete marker over a locked version is allowed. | radosgw's current expiration never checks the lock, so a permanent removal there deletes a retained object (defect LL-3). |
| C-D4 (D14) | A bucket whose rules name a storage class with a cloud-s3 tier is left unclaimed, logged once per pass. rgw-go never moves the shard's head past an entry it leaves unclaimed. From there it walks the shard with a private marker, claiming as usual and writing no head: to the shard's end, then from the shard's first entry back to the head's entry, so every claimable entry is reached on every pass (review F2). | A claim, or a head moved past the entry, would hide the bucket from radosgw's worker for the day, and cloud transitions would stall on a mixed fleet. Leaving the head in place lets radosgw's worker reach it. radosgw's own walk wraps only when its head reaches the shard's end ([rgw_lc.cc:2252-2465](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_lc.cc#L2252-L2465)), so the private walk must wrap itself, or the entries sorted before a refused one would never be processed again in an rgw-go-only zone. An rgw-go-only zone never processes the refused bucket itself, and the exclusion says so. |
| C-D5 (P1, the owner, 2026-10-13) | The time-driven worker s3-tests (markers `lifecycle_expiration` and `lifecycle_transition`, about 1,100 s of sleeps) run at the phase gate and on demand. The configuration and header tests join the per-PR set. | The per-PR set runs in about 130 s (spec §9). This amends spec §9's per-PR rule. |
| C-D6 | The worker uses v20.2.4's page-boundary rule on both releases: a current delete marker at the end of a truncated page is kept. | v19.2.6 removes it, and an older version becomes current again (defect LL-1). |
| C-D7 | `x-amz-expiration` takes the fixed form on both releases: the current Expiration rule only, and no header for a request that names a version. | radosgw reports a NoncurrentVersionExpiration rule for a current object (defect LL-6). |
| C-D8 | PutBucketLifecycleConfiguration on an indexless bucket is 405 MethodNotAllowed on both releases. | v19.2.6 stores a configuration the worker cannot list (defect LL-7). |
| C-D9 | The lifecycle attr's write and erase go through `op.RetryRacedBucketWrite`, re-authorized on each try. | radosgw makes one objv-guarded attempt, so a racing bucket write fails the request (defect LL-9). |
| C-D10 | A Content-MD5 whose decoded length is not 16 is BadDigest. | radosgw compares 16 bytes whatever the length (defect LL-10). The answer is BadDigest either way, so there is no exclusion. |
| C-D11 | "Today", the work window and an object's age are in the gateway's local time zone, `time.Local`, as radosgw's `localtime_r` and `round_to_day` make them. The location is a parameter, so specs run in a non-UTC zone without touching `time.Local`. | radosgw's behaviour ([utime.h:218-227](https://github.com/ceph/ceph/blob/v19.2.7/src/include/utime.h#L218-L227)). Gateways in different zones each run a bucket once per their own day: duplicate passes, not corruption. The exclusion states the deployment obligation; under Rook every daemon runs with TZ unset. |
| C-D12 | The shard lock is held only around shard bookkeeping, never across a bucket's processing. | A longer hold would starve radosgw's PutBucketLifecycle, whose `guard_lc_modify` gives up after 500 tries 100 ms apart. |
| C-D13 | Before each action the worker re-reads the target's state, and acts only when it is still the version it listed (instance, mtime and ETag). It runs the lock predicate on that state, and removes with the listed entry's conditions (`UnmodifiedSince`, `IfMatch`, `IfMatchLastModified`), plus V8a's `Expect` = the re-read state on a version's removal. On the unversioned path (C10a) the gap phase 1's delete would leave, an attr-only write between the re-read and the removal, is closed: the removal's write op asserts the head's RADOS version as the re-read returned it (librados assert_version, through `DeleteParams.AssertEpoch`), so any write since fails the removal, and the object is re-evaluated on the next pass. On the versioned path V8c's `Expect` refuses a removal of a version written since the re-read, and re-links it, so the version stays listed as before and the next pass decides it afresh. The one window V8c leaves, another reader replaying the unlink's log entry first, is radosgw's own behaviour (L-D11). | radosgw's marker write ignores `unmod_since` for a new marker, and its version removal takes no condition, so a stale pass can hide a newer version or remove a rewritten null version (defects LL-11, LL-12). The re-read and the conditions keep each action to the object it was decided for (Review Focus 3). |
| C-D14 | The per-entry workpool is goroutines bounded by `rgw_lc_max_wp_worker`; every entry of a rule finishes before the next rule starts. | radosgw's WorkPool drains at the rule's end ([rgw_lc.cc:734-871](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_lc.cc#L734-L871), [rgw_lc.cc:755-892](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_lc.cc#L755-L892)). |
| C-D15 | The worker calls a no-op `lifecycle.Notifier` where radosgw publishes a notification. | Phase 3 fills it. |
| C-D16 (controller) | Until C10b lands, the worker claims only a bucket whose every rule it applies, and leaves the rest unclaimed under C-D4's head rule, whose wrapping walk still reaches every other bucket of the shard on every pass. Before C10b that is a bucket that was never versioned; before C11, also one whose rules have no transition. Each task that serves an action widens the claim predicate in the same PR. | Lifecycle ships early (the owner) without a claimed bucket half processed: a claim marks the bucket done for the day, so radosgw's worker would skip the rules rgw-go cannot yet apply. |

## Seams

**Consumed from other units** (versioning's ids are V-versioning.md's):
- **S1:** the empty method-table file `internal/testutil/fakerados/cls_rgw_lc.go`.
- **S2:** the lifecycle route-set file it stubs, and the `op.Env.Lifecycle` field, of the
  `op.LifecycleStore` interface S2 declares with C5's signature.
- **L1 (c):** `objectlock.VerifyDelete` with both bypass flags false, the lock predicate;
  `meta.BucketInfo.ObjectLock`.
- **L5a:** the default retention, which C11's rewrite receives as a create write.
- **V2:** `meta.BucketInfo.VersioningEnabled()` and `Versioned()`.
- **V6:** `StatObject` follows the OLH; after a follow `ObjectState.Key` is the resolved
  version's key (`Key.Instance` the version id), with `ObjectState.DeleteMarker`; a named
  instance reads that version.
- **V7a:** the head write's OLH epoch: 0 lets the class assign it, a nonzero one links at that
  epoch, non-current when older (C11).
- **V8a:** `DeleteObject(ctx, rec *BucketRecord, key meta.ObjKey, p DeleteParams) (*DeleteResult, error)`
  with `DeleteParams.MarkerOwner`, `Expect` and `SkipOLHUpdate`, beside phase 1's
  `UnmodifiedSince`, `IfMatch` and `IfMatchLastModified`. On the marker path the conditions are
  checked against the current version and go into `setOLH`'s condition, atomic under D1; on the
  instance path they are checked against the entry's meta, and `Expect` guards the unlink and
  the head's removal (C10b).
- **V9:** `ListObjectsParams.MarkerInstance`, versions on the unordered listing, and
  `ObjectEntry.VersionedEpoch` and `ObjectEntry.Category` beside `IsLatest`, `DeleteMarker`,
  `Mtime` and `Key.Instance` (C10b, C11).
- **V15a:** lifts the `versioning` marker, which 12 lifecycle tests and one lock test also
  carry (C12).
- **WP-11:** `copyData`'s `raw bool` parameter (`internal/driver/copy.go:431`), true for the
  transition.
- **WP-22 and the T unit:** the s3-tests selection in Go, the include list, and the lifecycle
  harness task that carries C12's former harness parts.
- **Phase 1, for C10a:** the unordered listing without versions, `DeleteObject` on a bucket
  that was never versioned, with `UnmodifiedSince`, `IfMatch` and `IfMatchLastModified`
  (`internal/op/object.go:89-115`), and `MultipartStore.GetUpload` and `Abort`
  (`internal/op/multipart.go:196-207`). Also the version assert on a write op,
  `func (o *WriteOp) AssertVersion(ver uint64)` (`internal/radosclient/ops.go:126`), which
  goceph translates to go-ceph's `WriteOp.AssertVersion`
  (`internal/radosclient/goceph/translate.go:356-357`) and fakerados emulates as ASSERT_VER,
  ERANGE when the object is newer and EOVERFLOW when older
  (`internal/testutil/fakerados/steps.go:521-537`). The version to assert is
  `ObjectState.Epoch`, the version the head read returns (`internal/driver/stat.go:71`). No
  go-ceph change is needed.
- **Existing:** `meta.StrHashLinux` (`internal/meta/bucket_layout.go:450`), `lcMaxObjs` and
  `lcHashPrime` (`internal/driver/options.go:17,35,99`), `ZoneParams.LCPool`
  (`internal/meta/zone_params.go:22,150`), `Pool.LockExclusive` and `Unlock`
  (`internal/radosclient/cluster.go:112-119`), `Store.AddWorker`
  (`internal/driver/run.go:21`), `ZoneInfo.Placement` (`internal/op/zone.go:39`),
  `op.ReadParamBody`, `op.RetryRacedBucketWrite`, `op.AttrLC`, `xmltext.Parse`.

**Produced:**
- Package `internal/lifecycle` (pure): the encodings, `Parse(body []byte, maxRules int)` and
  `Marshal`, the prefix map, `Expired`, the per-entry decision, `ExpirationHeader` and
  `AbortHeader`, and `type Notifier interface`.
- Package `internal/cls/rgw` (`ops_lc.go`, `types_lc.go`): `LCEntry`, `LCHead`, and the seven
  calls over `radosclient.Execer`, such as `LCSetEntry(op radosclient.Execer, e LCEntry)` and
  `LCGetEntry(op *radosclient.ReadOp, marker string) *LCEntryResult`.
- `op.LifecycleStore`, in `internal/op/lifecyclestore.go`:
  `SetEntry(ctx context.Context, rec *BucketRecord) error` and
  `RemoveEntry(ctx context.Context, rec *BucketRecord) error`, each under `guard_lc_modify`.
- `op.DeleteParams.AssertEpoch uint64` (C10a): when nonzero, the unversioned removal's write
  op asserts the head is at that RADOS version.
- Driver-internal, for C10a, C10b and C11: the bucket-pass interface C9 calls, with its claim
  predicate (C-D4, C-D16), and C9's claim re-read.

## Hot files

| File | Tasks | Owner and rule |
|---|---|---|
| `internal/testutil/fakerados/cls_rgw_lc.go` | S1, C4 | S1 creates it empty; C4 fills it |
| `internal/cls/rgw/const.go` | none here | not edited: the method names live in `ops_lc.go` |
| `internal/op/bucketsubres.go` (holds `GetBucketLifecycle`, `AttrLC`) | BC tasks, C6 (b) | C6 (b) moves the lifecycle op out and edits nothing else |
| `internal/s3/bucket.go` (the `get_lifecycle` binding) | S2, BC tasks, C6 (b) | C6 (b) removes that one binding when its route set takes it |
| `internal/driver/options.go` | C5, writepath | line-local additions |
| `internal/driver/store.go` (`Env`) | C5 | one binding line |
| `internal/driver/bucket.go`, `internal/driver/metadata_instance.go` | C7, V8b | C7's additions are line-local calls |
| `internal/driver/lc_bucket.go`, `lc_actions.go` (the claim predicate) | C10a, C10b, C11 | C10a creates them; C10b and C11 each widen the predicate in their own PR |
| `internal/op/object.go` (`DeleteParams`), `internal/driver/delete.go`, `internal/memstore/object.go` | V6, V8a; C10a | C10a adds one line-local field and its use in the unversioned path; V8a changes the signature around it. Whichever lands first, the later rebases (index Order, hot-file rule) |
| `internal/s3/getobject.go`, `putobject.go`, `multipart.go` | V, WP-7, WP-13, L5b, C8 | each task adds its headers in its own helper, one call line per site; whichever lands first, the later rebases |
| `internal/driver/run.go` or the worker setup | C9 | one `AddWorker` call |
| the s3-tests selection, `hack/s3tests/deselect-phase2.txt`, `hack/admin/deselect-phase2.txt`, the ledgers | WP-22, every area's recording task | each area edits only its own lines; the controller lands recordings one at a time |
| `docs/differences.md`, `docs/ceph-upstream-bugs.md` | every task | each PR edits only its own entries |

## Tasks

### Task C1: lifecycle types, encodings and XML

- **Layer:** pure library (`internal/lifecycle`). **Cluster:** no.
- **Files:** create `internal/lifecycle/{doc.go,types.go,encode.go,xml.go,prefixmap.go}` and
  the suite.
- **Consumes:** `internal/tags`' RGWObjTags encoding, `xmltext.Parse`, `denc`. **Produces:**
  the configuration types, their encoders and decoders, `Parse(body []byte, maxRules int)`,
  `Marshal`, and the prefix map.
- **Behaviour:**
  1. **Encodings,** each at the same lines at both tags, decoders taking every version the C++
     accepts:
     - `LCExpiration` v4, compat 2, legacy compat length: days, date and newer_noncurrent,
       all strings, date from v3 and newer_noncurrent from v4
       ([rgw_lc.h:41-104](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_lc.h#L41-L104), [rgw_lc.h:41-104](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_lc.h#L41-L104));
     - `LCTransition` v1: days, date and storage_class, all strings
       ([rgw_lc.h:107-169](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_lc.h#L107-L169), [rgw_lc.h:107-169](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_lc.h#L107-L169));
     - `LCFilter` v4, compat 1: prefix, RGWObjTags, flags u32 (ArchiveZone is bit 0), size_gt
       and size_lt as strings. The decoder is `DECODE_START(3)` at v19.2.6 and `(4)` at
       v20.2.4; with compat 1 both read v4, so v4 is written on both
       ([rgw_lc.h:187-313](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_lc.h#L187-L313), [rgw_lc.h:187-313](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_lc.h#L187-L313));
     - `LCRule` v6, legacy compat: id, prefix, status, expiration, noncur_expiration,
       mp_expiration, dm_expiration, filter, transitions and noncur_transitions, each map keyed
       by storage class ([rgw_lc.h:316-464](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_lc.h#L316-L464), [rgw_lc.h:316-464](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_lc.h#L316-L464));
     - `RGWLifecycleConfiguration` v1: the multimap of id to rule, in key order
       ([rgw_lc.h:510-562](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_lc.h#L510-L562),
       [rgw_lc.h:510-562](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_lc.h#L510-L562)).
  2. **Grammar** ([rgw_lc_s3.cc:19-308](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_lc_s3.cc#L19-L308), the same blob as
     [rgw_lc_s3.cc:19-308](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_lc_s3.cc#L19-L308)); every error is the package's malformed-XML error:
     - a root other than an unprefixed `LifecycleConfiguration` is refused as malformed XML,
       where radosgw, whose root is not mandatory, stores an empty configuration; the `Rule`
       array is mandatory;
     - a rule needs `Status` Enabled or Disabled, and a `Filter` or else a top-level `Prefix`,
       and at least one action; an empty `ID` gets 48 random lowercase alphanumerics;
     - `Expiration` takes exactly one of `Days`, `Date` and `ExpiredObjectDeleteMarker`; a
       `Date` is ISO 8601 at exact midnight UTC ([rgw_lc_s3.cc:19-30](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_lc_s3.cc#L19-L30));
     - `NoncurrentDays` and `DaysAfterInitiation` are mandatory; a `Transition` takes exactly
       one of `Days` and `Date`, and a `StorageClass`; a repeated storage class is an error;
     - `ObjectSizeLessThan` at or below `ObjectSizeGreaterThan` is an error;
     - more rules than `maxRules` (`rgw_lc_max_rules`) is an error;
     - integers are read as `decode_xml_obj` reads them ([rgw_xml.cc:282-377](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_xml.cc#L282-L377),
       [rgw_xml.cc:282-377](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_xml.cc#L282-L377)).
  3. **Validation,** `rebuild` and `check_and_add_rule`
     ([rgw_lc_s3.cc:346-360](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_lc_s3.cc#L346-L360);
     [rgw_lc.cc:173-192](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_lc.cc#L173-L192),
     [rgw_lc.cc:173-192](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_lc.cc#L173-L192)), in
     rule order:
     - a rule `LCRule::valid` refuses is the invalid-argument error: an ID over 255, no
       action, an expiration with both or Days of 0 or less, a negative transition day, or
       Days and Date mixed across the expiration and the current transitions
       ([rgw_lc.cc:60-95](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_lc.cc#L60-L95), [rgw_lc.cc:60-95](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_lc.cc#L60-L95));
     - a duplicate ID is the invalid-argument error;
     - tags with `ExpiredObjectDeleteMarker` or `AbortIncompleteMultipartUpload` is the
       invalid-request error.
  4. **Dump** ([rgw_lc_s3.cc:310-344](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_lc_s3.cc#L310-L344),
     [rgw_lc_s3.cc:310-344](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_lc_s3.cc#L310-L344)): rules in rule-map order;
     each with ID, then `Filter` when not empty or else `Prefix`, Status, Expiration,
     NoncurrentVersionExpiration, AbortIncompleteMultipartUpload, the Transitions and the
     NoncurrentVersionTransitions; `And` when the filter has more than one condition.
  5. **Prefix map** ([rgw_lc.cc:114-171](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_lc.cc#L114-L171),
     [rgw_lc.cc:114-171](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_lc.cc#L114-L171)): one op per
     rule, holding the expiration days or date, the noncurrent days and newer count, the abort
     days, the delete-marker flag, the transitions keyed by canonical storage class, the
     filter's prefix or else the rule's, the tags, the sizes and the flags; ordered by prefix.
- **Specs:**
  - corpus goldens for `RGWLifecycleConfiguration`, `LCRule`, `LCExpiration` and `LCFilter`
    (from 15.0.0) in the ceph checkout's `ceph-object-corpus`; generated vectors for
    `LCTransition`, which the corpus lacks; decoding an `LCExpiration` v2 and v3;
  - grammar and validation tables, error by error in radosgw's order; a wrong root; 1001
    rules under the default limit; a 48-character ID from the right alphabet;
  - dump tables byte for byte, with Filter or Prefix and with And;
  - the prefix map's order and its canonical class (`""` is STANDARD);
  - Rook's `bucket/lifecycle` documents (Prefix `""` outside Filter, Abort, Expiration Days)
    parsed and dumped as Rook's comparison expects.
- **Exclusions and registry:** the exclusions "PutBucketLifecycleConfiguration refuses a
  document whose root is not LifecycleConfiguration", "PutBucketLifecycleConfiguration holds a
  rule's numbers to S3's types", "PutBucketLifecycleConfiguration holds a Date and
  ExpiredObjectDeleteMarker to S3's types" and "The lifecycle prefix map reads a stored
  negative object size by its sign, and no Date past real_time"; the registry entries
  "radosgw stores an empty lifecycle configuration for a body whose root is not
  LifecycleConfiguration", "radosgw's lifecycle grammar reads its numbers as text" and
  "radosgw's lifecycle Date wraps past 2554 and expires at once".
- **Depends on:** nothing. **PR split:** (a) the encodings; (b) the XML and validation.
  **Brief:** about 230 lines.

### Task C2: lifecycle evaluation

- **Layer:** pure library (`internal/lifecycle`). **Cluster:** no.
- **Files:** create `internal/lifecycle/{expire.go,decide.go,headers.go}` and their specs.
- **Consumes:** C1; L1 (c)'s `objectlock.VerifyDelete`, which decodes with the strict
  `DecodeRetention` and `DecodeLegalHold` (only GetObjectRetention and GetObjectLegalHold use
  the lenient decode). **Produces:**
  `Expired(mtime time.Time, days int, now time.Time, debug time.Duration, loc *time.Location) bool`;
  the per-entry decision, `Decide`, over a listed entry and the lister's state, with the
  size, tags and lock predicate injected; `ExpirationHeader` and `AbortHeader`.
- **Behaviour:**
  1. **Age** ([rgw_lc.cc:272-302](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_lc.cc#L272-L302),
     [rgw_lc.cc:272-302](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_lc.cc#L272-L302)): due when local midnight of now
     minus the mtime's seconds is at least days × 86400 s (`round_to_day`,
     [utime.h:218-227](https://github.com/ceph/ceph/blob/v19.2.7/src/include/utime.h#L218-L227), [utime.h:218-227](https://github.com/ceph/ceph/blob/v20.2.4/src/include/utime.h#L218-L227);
     C-D11). With a positive debug interval, due when now minus the mtime is at least days ×
     the interval. A date is due once now reaches it.
  2. **The rule's actions,** built in `LCOpRule::build`'s order
     ([rgw_lc.cc:1582-1608](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_lc.cc#L1582-L1608), [rgw_lc.cc:1638-1664](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_lc.cc#L1638-L1664)):
     current expiration when Days is positive or the op holds a date, delete-marker expiration,
     noncurrent expiration, a current transition per class, a noncurrent transition per class.
     A rule that is disabled, has no object action, or fails the ArchiveZone check is skipped
     ([rgw_lc.cc:1009-1028](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_lc.cc#L1009-L1028), [rgw_lc.cc:1029-1048](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_lc.cc#L1029-L1048)).
     A date C1's prefix map holds as nil is no date: an op whose only action is one has no
     object action and is skipped (`is_valid_op` and `LCOpRule::build`,
     [rgw_lc.cc:1009-1018](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_lc.cc#L1009-L1018),
     [rgw_lc.cc:1588-1591](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_lc.cc#L1588-L1591);
     [rgw_lc.cc:1029-1038](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_lc.cc#L1029-L1038),
     [rgw_lc.cc:1644-1647](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_lc.cc#L1644-L1647)).
  3. **Selection** ([rgw_lc.cc:1617-1677](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_lc.cc#L1617-L1677),
     [rgw_lc.cc:1673-1733](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_lc.cc#L1673-L1733)): of the actions whose check
     holds, the one whose due time is strictly latest, so an earlier action wins a tie; a
     transition to the entry's own canonical class is dropped; then the tag filter, which
     reads the object's tags (none is a skip, an undecodable set an error) and which a delete
     marker passes ([rgw_lc.cc:1030-1114](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_lc.cc#L1030-L1114), [rgw_lc.cc:1050-1134](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_lc.cc#L1050-L1134)).
  4. **The lister's state** ([rgw_lc.cc:1610-1615](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_lc.cc#L1610-L1615),
     [rgw_lc.cc:1666-1671](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_lc.cc#L1666-L1671)): the next entry's name, by
     v20.2.4's rule on both releases, so the last entry of a truncated page sees its own name
     ([rgw_lc.cc:434-451](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_lc.cc#L434-L451); C-D6); the count of earlier entries
     of the same name; the previous entry's mtime, the effective mtime of a noncurrent entry;
     an empty-instance noncurrent entry named `null`
     ([rgw_lc.cc:467-513](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_lc.cc#L467-L513), [rgw_lc.cc:475-521](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_lc.cc#L475-L521)).
  5. **The checks.** The size filter is size > gt and size < lt from the head stat
     (`pass_size_limit_checks`, [rgw_lc.cc:516-545](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_lc.cc#L516-L545),
     [rgw_lc.cc:524-552](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_lc.cc#L524-L552)), through C1's
     `Op.SizeMatches`, which reads a stored negative size by its sign: an ObjectSizeLessThan of 0
     or less matches no object and a negative ObjectSizeGreaterThan every object, where
     radosgw's stoull reads -1 as 2^64 - 1 (`docs/differences.md`, "The lifecycle prefix map
     reads a stored negative object size by its sign, and no Date past real_time"). A nil date,
     which C1's prefix map holds where `from_iso_8601` refuses the stored text or real_time
     cannot hold it, never counts as now or as the zero time: current expiration with
     Expiration of 0 or less and a nil `ExpirationDate` skips the object, and so does a
     transition with Days -1 and a nil Date (`LCOpAction_CurrentExpiration::check`,
     [rgw_lc.cc:1145-1150](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_lc.cc#L1145-L1150),
     [rgw_lc.cc:1165-1170](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_lc.cc#L1165-L1170); `LCOpAction_Transition::check`,
     [rgw_lc.cc:1334-1339](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_lc.cc#L1334-L1339),
     [rgw_lc.cc:1356-1361](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_lc.cc#L1356-L1361)). Then:
     - **Current expiration** ([rgw_lc.cc:1116-1207](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_lc.cc#L1116-L1207),
       [rgw_lc.cc:1136-1227](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_lc.cc#L1136-L1227)): current entries
       only; a current delete marker followed by an entry of its name is skipped, otherwise
       due like an object and removed. Otherwise the decision follows the bucket: Enabled
       writes a marker; Suspended writes the null marker (C-D2), which removes a null current
       version; unversioned removes. Each removal goes through the lock predicate (C-D3).
     - **Delete-marker expiration** ([rgw_lc.cc:1263-1308](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_lc.cc#L1263-L1308),
       [rgw_lc.cc:1284-1330](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_lc.cc#L1284-L1330)): a delete marker with
       no following entry of its name, due at once; removed.
     - **Noncurrent expiration** ([rgw_lc.cc:1209-1261](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_lc.cc#L1209-L1261),
       [rgw_lc.cc:1229-1282](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_lc.cc#L1229-L1282)): due by the
       effective mtime; more earlier entries of the name than NewerNoncurrentVersions; the
       lock predicate ([rgw_lc.cc:304-349](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_lc.cc#L304-L349),
       [rgw_lc.cc:304-349](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_lc.cc#L304-L349)); the version removed.
     - **Transition** ([rgw_lc.cc:1310-1580](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_lc.cc#L1310-L1580), [rgw_lc.cc:1332-1636](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_lc.cc#L1332-L1636)):
       never a delete marker; current or noncurrent as the action says, a noncurrent one due
       by the effective mtime; the target class.
  6. **`ExpirationHeader`** in C-D7's form, which is v19.2.7's
     ([rgw_lc.cc:2750-2888](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_lc.cc#L2750-L2888); v20.2.4's still takes the
     noncurrent rule, [rgw_lc.cc:2817-2952](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_lc.cc#L2817-L2952), so the
     exclusion is Tentacle's only, P5): over enabled rules matching
     the key's prefix and the object's tags, the current Expiration only; Days count from
     midnight UTC after the mtime; a Date read as C1's prefix map reads it, so a nil one gives
     no date for its rule (C8's exclusion); the earliest wins;
     `expiry-date="<RFC 1123 in GMT>", rule-id="<id>"`; nothing when the request names a
     version.
  7. **`AbortHeader`** ([rgw_lc.cc:2890-2954](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_lc.cc#L2890-L2954),
     [rgw_lc.cc:2954-3018](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_lc.cc#L2954-L3018)): enabled rules matching
     the prefix only, with DaysAfterInitiation, by the same midnight rule; the earliest date and
     its rule ID.
- **Specs** (table-driven over entry sequences):
  - a current delete marker at the end of a truncated page, older versions on the next: kept
    under both releases' `Semantics`;
  - a suspended bucket with a null current version and with a non-null one;
  - a lock bucket whose flags lack `BUCKET_VERSIONED`: a retained current object is kept;
  - NewerNoncurrentVersions 0, 1 and 2; size and tag filters; a tie of due times; a
    same-class transition dropped;
  - a stored ObjectSizeLessThan of -1, which matches no object, and an ObjectSizeGreaterThan of
    -1, which matches every object;
  - a nil date: Expiration 0 with a nil `ExpirationDate` skips the object, a transition of Days
    -1 with a nil Date skips it, an op whose only action is a nil date is skipped, and no
    object, however old, is acted on by a nil date;
  - `Expired` around local midnight in a non-UTC location, and in debug mode;
  - the header around midnight UTC; a noncurrent-only rule gives no header for a current
    object; a versioned request gives none; the abort header ignores tags.
- **Exclusions and registry:** the exclusions for C-D2, C-D3, C-D6 and C-D7, and the registry
  entries for defects LL-1 (prior art upstream, nothing to file), LL-2, LL-3 and LL-6
  (fixed in v19.2.7, so its exclusion is Tentacle's only), each unreproduced; reproductions in C13 (c).
- **Depends on:** C1, L1 (c). **PR:** one. **Brief:** about 230 lines.

### Task C3: the cls_rgw lc client

- **Layer:** class client (`internal/cls/rgw`). **Cluster:** no.
- **Files:** create `internal/cls/rgw/ops_lc.go`, `types_lc.go` and their specs, with the
  method names as constants in `ops_lc.go`.
- **Produces:** `LCEntry{Bucket string; StartTime uint64; Status uint32}`,
  `LCHead{StartDate uint64; Marker string; ShardRolloverDate uint64}`, the status constants,
  and the seven calls (Seams).
- **Behaviour:**
  1. The methods `lc_get_entry`, `lc_set_entry`, `lc_rm_entry`, `lc_get_next_entry`,
     `lc_put_head`, `lc_get_head` and `lc_list_entries`
     ([cls_rgw_const.h:59-65](https://github.com/ceph/ceph/blob/v19.2.7/src/cls/rgw/cls_rgw_const.h#L59-L65), [cls_rgw_const.h:62-68](https://github.com/ceph/ceph/blob/v20.2.4/src/cls/rgw/cls_rgw_const.h#L62-L68)).
  2. `cls_rgw_lc_entry` v1 ([cls_rgw_types.h:1301-1333](https://github.com/ceph/ceph/blob/v19.2.7/src/cls/rgw/cls_rgw_types.h#L1301-L1333),
     [cls_rgw_types.h:1338-1370](https://github.com/ceph/ceph/blob/v20.2.4/src/cls/rgw/cls_rgw_types.h#L1338-L1370)), with statuses 0
     uninitial, 1 processing, 2 failed, 3 complete ([rgw_lc.h:34-39](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_lc.h#L34-L39),
     [rgw_lc.h:34-39](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_lc.h#L34-L39)); `cls_rgw_lc_obj_head` v2, compat 2, each time 8 bytes
     ([cls_rgw_types.h:1264-1299](https://github.com/ceph/ceph/blob/v19.2.7/src/cls/rgw/cls_rgw_types.h#L1264-L1299),
     [cls_rgw_types.h:1301-1336](https://github.com/ceph/ceph/blob/v20.2.4/src/cls/rgw/cls_rgw_types.h#L1301-L1336)).
  3. The op and reply structs ([cls_rgw_ops.h:1183-1456](https://github.com/ceph/ceph/blob/v19.2.7/src/cls/rgw/cls_rgw_ops.h#L1183-L1456),
     [cls_rgw_ops.h:1221-1494](https://github.com/ceph/ceph/blob/v20.2.4/src/cls/rgw/cls_rgw_ops.h#L1221-L1494)): v2 for every entry carrier, v1 for the
     rest; `list_entries` sent at struct_v 3, its reply a `map<string,int>` at struct_v 2 or
     below and a vector of entries above, then `is_truncated`.
  4. Reads go in a `ReadOp`, writes in a `WriteOp`, one exec each, as the client builds them
     ([cls_rgw_client.cc:943-1067](https://github.com/ceph/ceph/blob/v19.2.7/src/cls/rgw/cls_rgw_client.cc#L943-L1067), [cls_rgw_client.cc:755-880](https://github.com/ceph/ceph/blob/v20.2.4/src/cls/rgw/cls_rgw_client.cc#L755-L880));
     a list reply's entries come sorted by bucket.
- **Specs:** corpus goldens for `cls_rgw_lc_entry` (from 16.2.0), `cls_rgw_lc_get_entry_ret`,
  `cls_rgw_lc_set_entry_op` and `cls_rgw_lc_rm_entry_op`; generated vectors for the head, the
  get_next_entry, list_entries, put_head and get_head structs; a legacy list reply decoded;
  every call's bytes against a recording `Execer`.
- **Exclusions and registry:** none.
- **Depends on:** nothing. **PR:** one. **Brief:** about 150 lines.

### Task C4: the fakerados lc methods

- **Layer:** emulator. **Cluster:** no.
- **Files:** fill `internal/testutil/fakerados/cls_rgw_lc.go` (S1's table file) and add its
  spec.
- **Consumes:** S1's table type; C3's types. **Produces:** the seven methods in the emulator.
- **Behaviour** ([cls_rgw.cc:4175-4359](https://github.com/ceph/ceph/blob/v19.2.7/src/cls/rgw/cls_rgw.cc#L4175-L4359), [cls_rgw.cc:4577-4761](https://github.com/ceph/ceph/blob/v20.2.4/src/cls/rgw/cls_rgw.cc#L4577-L4761);
  registered at [cls_rgw.cc:4734-4740](https://github.com/ceph/ceph/blob/v19.2.7/src/cls/rgw/cls_rgw.cc#L4734-L4740) and
  [cls_rgw.cc:5153-5159](https://github.com/ceph/ceph/blob/v20.2.4/src/cls/rgw/cls_rgw.cc#L5153-L5159)):
  1. `lc_get_entry` returns the omap value under the marker, ENOENT when absent, and EIO when
     the value does not decode as `cls_rgw_lc_entry`, the legacy pair included:
     `read_omap_entry` reads no pair ([cls_rgw.cc:915-932](https://github.com/ceph/ceph/blob/v19.2.7/src/cls/rgw/cls_rgw.cc#L915-L932),
     [cls_rgw.cc:1045-1062](https://github.com/ceph/ceph/blob/v20.2.4/src/cls/rgw/cls_rgw.cc#L1045-L1062)).
  2. `lc_set_entry` sets the omap value under the entry's bucket, creating the object;
     `lc_rm_entry` removes it.
  3. `lc_get_next_entry` returns the first key after the marker, or an empty entry at the end;
     a value that does not decode, the legacy pair included, is EIO
     ([cls_rgw.cc:4255-4265](https://github.com/ceph/ceph/blob/v19.2.7/src/cls/rgw/cls_rgw.cc#L4255-L4265),
     [cls_rgw.cc:4657-4667](https://github.com/ceph/ceph/blob/v20.2.4/src/cls/rgw/cls_rgw.cc#L4657-L4667)).
  4. `lc_list_entries` returns the keys strictly after the marker, at most the maximum,
     truncated while a key remains, so a maximum of 0 answers no entries, truncated
     ([PrimaryLogPG.cc:7702-7763](https://github.com/ceph/ceph/blob/v19.2.7/src/osd/PrimaryLogPG.cc#L7702-L7763),
     [PrimaryLogPG.cc:7779-7840](https://github.com/ceph/ceph/blob/v20.2.4/src/osd/PrimaryLogPG.cc#L7779-L7840));
     each value read as an entry, else as the legacy pair, else EIO; replies at the request's
     struct_v.
  5. `lc_put_head` writes the omap header; `lc_get_head` of an empty header is a zero head,
     and one that does not decode is EINVAL.
  6. A read of a missing shard object is ENOENT. The write flag is set for `lc_set_entry`,
     `lc_rm_entry` and `lc_put_head` only.
- **Specs:** each method through C3's client on the emulator; ENOENT on a missing shard;
  `lc_set_entry` creating it; `lc_get_next_entry` order and end; list paging, truncation, a
  legacy value and a struct_v 2 reply; the write flags in the derived write list; a value
  stored in the legacy pair form: EIO from `lc_get_entry` and `lc_get_next_entry`, and the
  pair's bucket and status with start 0 from `lc_list_entries` (`docs/ceph-upstream-bugs.md`,
  "cls_rgw's lc_get_entry and lc_get_next_entry refuse an lc entry stored in its old pair
  form, which stalls the shard"); a maximum of 0.
- **Exclusions and registry:** none.
- **Depends on:** S1, C3. **PR:** one. **Brief:** about 120 lines.

### Task C5: the lc shard store and the options

- **Layer:** driver. **Cluster:** no.
- **Files:** create `internal/driver/lc_shards.go`, `internal/op/lifecyclestore.go` and their
  specs; modify `internal/driver/options.go` (line-local), `driver.Store.Env` and memstore's
  Env (one binding each).
- **Consumes:** C3, C4; S2's `Env.Lifecycle` field. **Produces:** the implementation of S2's `op.LifecycleStore`; the
  shard naming, key and index; driver-internal head and entry helpers for C9.
- **Behaviour:**
  1. **Shards:** `lc.0` to `lc.<n-1>`, n being phase 1's `lcMaxObjs`, in
     `ZoneParams.LCPool`, by default the log pool in namespace `lc`
     ([rgw_lc.cc:233-254](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_lc.cc#L233-L254),
     [rgw_lc.cc:233-254](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_lc.cc#L233-L254); [rgw_zone.cc:582](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_zone.cc#L582),
     [rgw_zone.cc:590](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_zone.cc#L590)).
  2. **Key and index:** `tenant:name:marker`, and `StrHashLinux(key) % 7877 % n`
     ([rgw_lc.cc:1966-1992](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_lc.cc#L1966-L1992), [rgw_lc.cc:2023-2049](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_lc.cc#L2023-L2049)).
  3. **`SetEntry` and `RemoveEntry`** are `guard_lc_modify`
     ([rgw_lc.cc:2584-2634](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_lc.cc#L2584-L2634),
     [rgw_lc.cc:2651-2701](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_lc.cc#L2651-L2701)):
     - the `lc_process` exclusive lock on the bucket's shard, for `rgw_lc_lock_max_time`,
       under one random 16-character cookie per process;
     - EBUSY and EEXIST retried every 100 ms, up to 500 times, then the error;
     - then the entry {key, 0, uninitial} written, or the key's entry removed; then unlock.
  4. **Options** ([rgw.yaml.in:374-459](https://github.com/ceph/ceph/blob/v19.2.7/src/common/options/rgw.yaml.in#L374-L459),
     [rgw.yaml.in:400-485](https://github.com/ceph/ceph/blob/v20.2.4/src/common/options/rgw.yaml.in#L400-L485);
     [rgw.yaml.in:3886-3901](https://github.com/ceph/ceph/blob/v19.2.7/src/common/options/rgw.yaml.in#L3886-L3901),
     [rgw.yaml.in:4172-4187](https://github.com/ceph/ceph/blob/v20.2.4/src/common/options/rgw.yaml.in#L4172-L4187)), read as phase 1's options are:
     - `rgw_enable_lc_threads` true; `rgw_lc_max_worker` 3; `rgw_lc_max_wp_worker` 3;
     - `rgw_lc_lock_max_time` 90 s; `rgw_lc_thread_delay` 0 ms; `rgw_lc_debug_interval` -1;
     - `rgw_lifecycle_work_time` "00:00-06:00", read as `%d:%d-%d:%d`;
     - `rgw_lc_max_rules` 1000; `rgwlc_auto_session_clear` true; `rgwlc_skip_bucket_step`
       false.
- **Specs**, on fakerados:
  - the shard of known keys, the vectors computed through `meta.StrHashLinux`;
  - `SetEntry` and `RemoveEntry` bytes; EBUSY and EEXIST retried under a fake sleeper, and
    the error after the 500th;
  - every option at its default, set, and set to garbage; the work-time forms.
- **Exclusions and registry:** none.
- **Depends on:** C3, C4, S2. **PR:** one. **Brief:** about 180 lines.

### Task C6: the lifecycle configuration ops

- **Layer:** op and S3 handler. **Cluster:** no.
- **Files:** create `internal/op/lifecycle.go`, `internal/s3/lifecycle.go` and their specs;
  modify the lifecycle route-set file; move `GetBucketLifecycle` out of
  `internal/op/bucketsubres.go:536-576` and its binding out of `internal/s3/bucket.go`.
- **Consumes:** C1, C5; `ReadParamBody`; `RetryRacedBucketWrite`; phase 1's Content-MD5
  decoder. **Produces:** the three ops.
- **Behaviour:**
  1. **PUT** ([rgw_op.cc:5933-6028](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_op.cc#L5933-L6028),
     [rgw_op.cc:6592-6695](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_op.cc#L6592-L6695)), after
     s3:PutLifecycleConfiguration ([rgw_op.cc:5762-5802](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_op.cc#L5762-L5802),
     [rgw_op.cc:6405-6445](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_op.cc#L6405-L6445)), in order:
     1. an indexless bucket is 405 MethodNotAllowed, "Indexless buckets do not support
        lifecycle policy", on both releases (C-D8);
     2. a `Content-MD5` that does not decode, or decodes to other than 16 bytes, is 400
        BadDigest (C-D10);
     3. the body through `ReadParamBody`;
     4. a body whose MD5 differs is BadDigest;
     5. a parse failure or a grammar error is 400 MalformedXML; C1's invalid-argument and
        invalid-request errors are 400 InvalidArgument and 400 InvalidRequest;
     6. radosgw's forward is a no-op here;
     7. `user.rgw.lc` written through `RetryRacedBucketWrite`, re-authorized (C-D9;
        [rgw_lc.cc:2636-2666](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_lc.cc#L2636-L2666),
        [rgw_lc.cc:2703-2733](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_lc.cc#L2703-L2733));
     8. `Env.Lifecycle.SetEntry`. When it fails the attr stays, as in radosgw, and the
        request fails with the lock's error.
     - The answer is send_response's status with dump_start
       ([rgw_rest_s3.cc:3728-3735](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_rest_s3.cc#L3728-L3735),
       [rgw_rest_s3.cc:4179-4186](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_rest_s3.cc#L4179-L4186)).
  2. **GET:** s3:GetLifecycleConfiguration; no attr is 404 NoSuchLifecycleConfiguration, and so
     is an attr holding no rules, which radosgw's PUT stores for a body whose root is not
     LifecycleConfiguration and its GET renders as a LifecycleConfiguration with no Rule
     (`docs/ceph-upstream-bugs.md`, "radosgw stores an empty lifecycle configuration for a body
     whose root is not LifecycleConfiguration"). S3 never holds a configuration without a Rule
     ([api.go:13051-13057](https://github.com/aws/aws-sdk-go/blob/v1.55.8/service/s3/api.go#L13051-L13057)),
     and the design's compatibility rule asks for the correct reading of what the defect
     leaves (spec §8). An attr that does not decode is 500; otherwise C1's dump under
     `<LifecycleConfiguration xmlns="http://s3.amazonaws.com/doc/2006-03-01/">`
     ([rgw_rest_s3.cc:3688-3726](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_rest_s3.cc#L3688-L3726), [rgw_rest_s3.cc:4139-4177](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_rest_s3.cc#L4139-L4177)).
     Phase 1's 501 goes.
  3. **DELETE** ([rgw_op.cc:6030-6047](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_op.cc#L6030-L6047),
     [rgw_op.cc:6697-6714](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_op.cc#L6697-L6714);
     [rgw_lc.cc:2668-2693](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_lc.cc#L2668-L2693),
     [rgw_lc.cc:2735-2760](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_lc.cc#L2735-L2760)): checked as
     s3:PutLifecycleConfiguration, as radosgw checks it; the attr erased when present,
     through `RetryRacedBucketWrite`; then `RemoveEntry`; 204 whether or not there was one
     ([rgw_rest_s3.cc:3737-3747](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_rest_s3.cc#L3737-L3747),
     [rgw_rest_s3.cc:4188-4198](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_rest_s3.cc#L4188-L4198)).
- **Specs:**
  - on counterfeiter fakes, each error in order, the 405 under both releases' `Semantics`;
  - Content-MD5 absent, right, wrong, decoding short, and all `=` (registry, "radosgw's
    from_base64 reads before an all-'=' input");
  - a wrong root is 400 MalformedXML and stores nothing; an attr holding no rules, as
    radosgw's PUT stores for a wrong root, is 404 NoSuchLifecycleConfiguration on GET;
  - the attr written before the entry, and kept when the entry's lock fails;
  - a racing bucket write retried, and a permission revoked between attempts refused;
  - DELETE's 204 without a configuration; a body over `rgw_max_put_param_size`;
  - Rook's `bucket/lifecycle` sequence: put, read back, update, delete.
- **s3-tests,** in C6 (a): tests for C1's refusals, merged into jhoblitt/ceph's `rgw-go-s3tests`
  branch by PR, with C6 (a) moving the s3-tests pin itself in its own rgw-go PR, with every
  known-differences and deselect line the move needs, and a full record on both releases
  where `make s3tests-pin` finds the move not additive (PP-19):
  - a negative ObjectSizeGreaterThan and a negative ObjectSizeLessThan, 400 InvalidArgument;
  - NewerNoncurrentVersions 0 and 101, 400 InvalidArgument;
  - ExpiredObjectDeleteMarker `1`, taken as true, and `yes`, 400 MalformedXML;
  - a Date not at midnight, one that is not a calendar date (`2026-04-31T00:00:00Z`), and a
    bare date (`2026-01-01`), 400 MalformedXML.
- **Exclusions and registry:** retires "A stored lifecycle configuration answers 501 until
  phase 2". The exclusions for C-D8 and C-D9, and the registry entries for defects LL-7 and
  LL-9, unreproduced (reproductions in C13 (b)); LL-10's entry with no exclusion. C6 (b)'s
  exclusion for an attr holding no rules, 404 where radosgw answers 200, and the rgw-go line
  of the registry's "radosgw stores an empty lifecycle configuration for a body whose root is
  not LifecycleConfiguration" updated to it.
- **Depends on:** C1, C5, S2. **PR split:** (a) PUT and DELETE; (b) GET and the move.
  **Brief:** about 200 lines.

### Task C7: the lc entry's side effects

- **Layer:** driver. **Cluster:** no.
- **Files:** modify `internal/driver/bucket.go` (bucket removal) and
  `internal/driver/metadata_instance.go`, which holds the bucket instance section since WP-18
  (the instance put, `putInstance`: its doc and debug log,
  `internal/driver/metadata_instance.go:181-182,294`).
- **Consumes:** C5's `SetEntry` and `RemoveEntry`. **Produces:** no new seam.
- **Behaviour:**
  1. **Bucket removal** drops the entry when the bucket carried `user.rgw.lc`, after the
     multipart abort, ignoring the result ([rgw_sal_rados.cc:402-407](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/driver/rados/rgw_sal_rados.cc#L402-L407),
     [rgw_sal_rados.cc:419-424](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/driver/rados/rgw_sal_rados.cc#L419-L424)).
  2. **A `bucket.instance` metadata put,** after the index init, sets the entry when the new
     attrs carry `user.rgw.lc`, and drops it when only the old instance's did. That is
     v20.2.4's condition, used on both releases: v19.2.6 also drops it when neither did,
     which removes only an entry the old record never implied
     ([rgw_bucket.cc:2900-2928](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/driver/rados/rgw_bucket.cc#L2900-L2928),
     [rgw_bucket.cc:3010-3040](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/driver/rados/rgw_bucket.cc#L3010-L3040)).
- **Specs** on fakerados: a removed bucket with a configuration leaves no entry, one without
  makes no lc call, and a failed removal of the entry does not fail the bucket removal; an
  instance put with the attr on neither, old, new and both, against the entry; the topic half
  of the exclusion untouched.
- **Exclusions and registry:** retires the lifecycle half of "The instance's lifecycle
  configuration and topic mappings ... are not kept by rgw-go yet".
- **Depends on:** C5. **PR:** one. **Brief:** about 100 lines.

### Task C8: the lifecycle response headers

- **Layer:** S3 handler. **Cluster:** no.
- **Files:** create `internal/s3/lifecycleheaders.go` and its spec; one call line each in
  `internal/s3/getobject.go`, `putobject.go` and `multipart.go`.
- **Consumes:** C2's `ExpirationHeader` and `AbortHeader`; C1's decoder.
- **Behaviour:**
  1. `x-amz-expiration` on GET, HEAD and PutObject, from the bucket's configuration, the key,
     the object's stored tags as `rgw_cond_decode_objtags` takes them
     ([rgw_op.cc:2198-2212](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_op.cc#L2198-L2212), [rgw_op.cc:2433-2447](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_op.cc#L2433-L2447)) and its
     mtime; none when the request names a version, or the configuration does not decode
     (C-D7). The call sites are radosgw's
     ([rgw_rest_s3.cc:397](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_rest_s3.cc#L397), [rgw_rest_s3.cc:470](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_rest_s3.cc#L470),
     [rgw_rest_s3.cc:2750](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_rest_s3.cc#L2750); [rgw_rest_s3.cc:400](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_rest_s3.cc#L400),
     [rgw_rest_s3.cc:498](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_rest_s3.cc#L498), [rgw_rest_s3.cc:2903](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_rest_s3.cc#L2903)).
  2. `x-amz-abort-date`, in the time-header format, and `x-amz-abort-rule-id` on
     CreateMultipartUpload ([rgw_rest_s3.cc:4068-4071](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_rest_s3.cc#L4068-L4071),
     [rgw_rest_s3.cc:4535-4538](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_rest_s3.cc#L4535-L4538)).
- **Specs:** s3-tests' `test_lifecycle_expiration_header_put`, `_head`, `_tags_head` and
  `_and_tags_head` as unit cases; a versioned GET with no header; a noncurrent-only rule with
  no header on a current object; the abort headers by prefix, tags ignored; a rule whose
  stored Date is `2600-01-01T23:34:33.709551616Z` gives no header, and a second rule's Days
  then give it.
- **Exclusions and registry:** retires "No x-amz-expiration" and "No x-amz-expiration on a
  write"; C-D7's exclusion is C2's. The wrapped date's exclusion: a stored Date real_time
  cannot hold gives its rule no `x-amz-expiration`, where radosgw's `from_iso_8601` wraps it,
  `2600-01-01T23:34:33.709551616Z` to 2015-06-14, and names that instant
  ([rgw_lc.cc:2854-2857](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_lc.cc#L2854-L2857),
  [rgw_lc.cc:2918-2921](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_lc.cc#L2918-L2921); `docs/ceph-upstream-bugs.md`,
  "radosgw's lifecycle Date wraps past 2554 and expires at once").
- **Depends on:** C2, C6 and L5b; L5b and writepath's header tasks are the hot files it goes
  after. **PR:** one. **Brief:** about 140 lines.

### Task C9: the worker, the shard protocol

- **Layer:** driver. **Cluster:** no.
- **Files:** create `internal/driver/lc_worker.go` and its spec; one `AddWorker` call.
- **Consumes:** C5; the bucket pass C10a implements, behind an interface C9 declares, with a
  stub until C10a lands. **Produces:** the bucket-pass interface, which has a claim predicate
  (may this worker claim the bucket under this key) and the pass itself; a claim value
  {shard, entry}; and the claim re-read for C10a and C10b.
- **Behaviour:**
  1. **Startup:** with `rgw_enable_lc_threads`, `rgw_lc_max_worker` workers, worker ix's
     cookie `lc_thrd: <ix>` ([rgw_appmain.cc:231-233](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_appmain.cc#L231-L233),
     [rgw_appmain.cc:233-235](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_appmain.cc#L233-L235); [rgw_lc.cc:2467-2477](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_lc.cc#L2467-L2477),
     [rgw_lc.cc:2534-2544](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_lc.cc#L2534-L2544);
     [rgw_lc.h:601-603](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_lc.h#L601-L603), [rgw_lc.h:602-604](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_lc.h#L602-L604)). The root
     context stops them.
  2. **Schedule** ([rgw_lc.cc:201-231](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_lc.cc#L201-L231),
     [rgw_lc.cc:201-231](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_lc.cc#L201-L231)): when the local work window
     holds, or always in debug mode ([rgw_lc.cc:2510-2539](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_lc.cc#L2510-L2539),
     [rgw_lc.cc:2577-2606](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_lc.cc#L2577-L2606)), one pass over every
     shard in a fresh random order ([rgw_lc.cc:1953-2023](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_lc.cc#L1953-L2023),
     [rgw_lc.cc:2010-2086](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_lc.cc#L2010-L2086)); then sleep to the next local window start or one
     debug interval ([rgw_lc.cc:2541-2570](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_lc.cc#L2541-L2570),
     [rgw_lc.cc:2608-2637](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_lc.cc#L2608-L2637)).
     v20.2.4's restore expirer after the pass is excluded ([rgw_lc.cc:2079-2083](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_lc.cc#L2079-L2083)).
  3. **The shard pass** ([rgw_lc.cc:2252-2465](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_lc.cc#L2252-L2465),
     [rgw_lc.cc:2317-2532](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_lc.cc#L2317-L2532)), in order:
     1. Lock `lc_process` on `lc.<i>` for `rgw_lc_lock_max_time`, five tries sleeping 0, 100,
        200, 300 and 400 ms ([rgw_lc.cc:1832-1863](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_lc.cc#L1832-L1863),
        [rgw_lc.cc:1888-1919](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_lc.cc#L1888-L1919)); a shard still held is skipped.
     2. Read the head; a shard that does not exist is skipped.
     3. An empty marker with rollover allowed takes the first entry, sets the marker, stamps
        the start date and clears the rollover date ([rgw_lc.cc:2134-2147](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_lc.cc#L2134-L2147),
        [rgw_lc.cc:2198-2211](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_lc.cc#L2198-L2211)); otherwise the marker's entry, where ENOENT
        advances the head and loops ([rgw_lc.cc:2226-2250](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_lc.cc#L2226-L2250),
        [rgw_lc.cc:2291-2315](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_lc.cc#L2291-L2315)).
     4. An entry processing in a live session is skipped, and so is one completed today
        ([rgw_lc.cc:2025-2043](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_lc.cc#L2025-L2043),
        [rgw_lc.cc:2088-2106](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_lc.cc#L2088-L2106);
        [rgw_lc.cc:2149-2171](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_lc.cc#L2149-L2171), [rgw_lc.cc:2213-2235](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_lc.cc#L2213-L2235)).
     5. **The head rule (C-D4, C-D16):** an entry the claim predicate refuses is not claimed,
        and the head is not moved past it. The pass then walks the shard with a private
        marker, skipping as item 4 does and claiming as item 6 does but without its head
        advance, so it never writes the head. It runs from the refused entry to the shard's
        end, then from the shard's first entry back to the head's entry, so every claimable
        entry is reached on every pass. No rollover date is stamped on such a pass, since the
        head never reaches the end.
     6. **The claim:** the entry set processing with start time now, then the head advanced
        to the next entry ([rgw_lc.cc:2173-2201](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_lc.cc#L2173-L2201),
        [rgw_lc.cc:2237-2266](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_lc.cc#L2237-L2266)). rgw-go re-reads the entry and finds its own
        claim before unlocking (C-D1).
     7. Unlock, then the bucket pass with `thread_stop_at`, now plus the interval
        ([rgw_lc.cc:2045-2051](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_lc.cc#L2045-L2051),
        [rgw_lc.cc:2108-2114](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_lc.cc#L2108-L2114); C-D12).
     8. Lock again with the backoff; a failure ends the pass, leaving the entry processing.
        rgw-go re-reads the entry and writes no post-state over a claim not its own.
     9. Post-state: ENOENT removes the entry, an error marks it failed, success marks it
        complete.
     10. An empty marker stamps the rollover date and ends the pass
         ([rgw_lc.cc:2203-2224](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_lc.cc#L2203-L2224), [rgw_lc.cc:2268-2289](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_lc.cc#L2268-L2289));
         otherwise it loops.
     11. **A pair-form entry** (`docs/ceph-upstream-bugs.md`, "cls_rgw's lc_get_entry and
         lc_get_next_entry refuse an lc entry stored in its old pair form, which stalls the
         shard"): rgw-go rewrites the entry rather than stalling the shard as radosgw does
         (spec §8). Where `lc_get_entry` or `lc_get_next_entry` answers EIO (a
         `*radosclient.Error`, Errno EIO), the pass reads the entry as `lc_list_entries` does,
         entry else pair: the next entry through `lc_list_entries` from the current key with a
         maximum of 1, and the head's own entry through an omap read of its key. It rewrites
         the entry with `lc_set_entry` as {bucket, 0, status} under the shard lock, and goes
         on. A value that is neither ends this shard's pass with the head unmoved, and the pass
         moves to the next shard. The rewrite is the form radosgw itself stores from v15.2.5,
         so it stays RADOS-compatible and radosgw's worker reads the shard afterwards.
     12. Every `lc_list_entries` call carries a maximum of at least 1, and a page loop also
         stops on an empty page: a maximum of 0 answers no entries with is_truncated true while
         a key remains.
- **Specs**, on fakerados with a fake clock and the injected location:
  - the shard order random per pass; a held shard skipped after the five tries;
  - the claim, then the head, under the lock, and the unlock before the bucket pass (a
    second client locks the shard during it);
  - each post-state; rollover only after 24 h or in debug mode; already-run-today in a
    non-UTC location; an expired session reclaimed, and not with auto-clear off;
  - the work window, the next start and the debug interval in a non-UTC location;
  - two workers on two RADOS clients over many buckets and shards: every bucket processed
    once per day;
  - the head rule, with a stub predicate refusing one bucket:
    - **a refused entry in the middle of a shard** holding A < E < Z, E refused, over three
      debug days: each day A and Z are each processed once, E is never claimed, and the head
      stays at E with no head write after the first day;
    - **an rgw-go-only zone:** many buckets over many shards, one refused entry on several
      shards. Every other bucket is processed on every pass, once per pass, for several
      passes;
    - the mixed case: a second client running radosgw's protocol unchanged claims E,
      advances the head to the end and wraps, and rgw-go's next pass follows the head;
  - **a pair-form entry:** a shard holding A < P < Z with P stored as a pair: one pass
    processes A, P and Z, P ends in the entry form, and a radosgw-protocol client's next pass
    does not stall; a head left at a pair key: the pass rewrites it and goes on;
  - **Review Focus 3, a worker that dies holding a claim:** worker A claims a bucket and is
    cancelled before its post-state. Worker B skips the bucket until A's session expires,
    then claims and processes it, and it ends complete under B's start time. A worker
    restarted before the expiry does not process it.
  - **Review Focus 3, a stalled worker:** A stalls past its session and B reclaims. When A
    resumes, its claim re-read fails, so it stops and writes no post-state.
- **Exclusions and registry:** C-D11's exclusion (the deployment's time zone); the pair-form
  rewrite's exclusion in `docs/differences.md`, and the registry entry's rgw-go line updated to
  it. The reproduced-alike behaviours stay without entries: an entry left processing for two
  days after a failed re-lock, and the local day boundary.
- **Depends on:** C5. **PR:** one. **Brief:** about 250 lines.

### Task C10a: the worker on unversioned buckets, and the multipart abort

- **Layer:** driver. **Cluster:** no.
- **Files:** create `internal/driver/lc_bucket.go`, `lc_actions.go` and their specs; modify
  `internal/op/object.go` (one `DeleteParams` field), `internal/driver/delete.go` (its use in
  the unversioned removal) and `internal/memstore/object.go` (the same, and the epoch an attr
  write advances).
- **Consumes:** C9's interface and claim re-read; C2's `Decide`; L1 (c)'s lock predicate;
  phase 1's unordered listing, `StatObject`, `DeleteObject`, `MultipartStore.GetUpload` and
  `Abort`; `radosclient.WriteOp.AssertVersion`. **Produces:** the bucket pass and its claim
  predicate; `DeleteParams.AssertEpoch`; the action executor C10b extends; the transition
  interface C11 fills.
- **Behaviour:**
  1. **The bucket** ([rgw_lc.cc:1679-1830](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_lc.cc#L1679-L1830),
     [rgw_lc.cc:1735-1886](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_lc.cc#L1735-L1886)):
     - `rgwlc_skip_bucket_step` succeeds before anything is read
       ([rgw_lc.cc:1693](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_lc.cc#L1693), [rgw_lc.cc:1749](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_lc.cc#L1749));
     - the key splits into tenant, name and marker; a marker that is not the bucket's is
       ENOENT;
     - no `user.rgw.lc` is success, and a configuration that does not decode is a failure.
  2. **The claim predicate** refuses, logged once per pass:
     - a bucket whose rules name a class with a cloud-s3 tier in the zonegroup's placement,
       always (C-D4; the tier test is the transition's,
       [rgw_lc.cc:1310-1532](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_lc.cc#L1310-L1532),
       [rgw_lc.cc:1332-1588](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_lc.cc#L1332-L1588));
     - a bucket that was ever versioned, until C10b;
     - a bucket with a transition rule, until C11 (C-D16).
     It reads one bucket record and its attr, under C9's shard lock.
  3. **Per rule** of the prefix map, in order ([rgw_lc.cc:351-446](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_lc.cc#L351-L446),
     [rgw_lc.cc:351-454](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_lc.cc#L351-L454)):
     - an unordered listing under the rule's prefix, in pages of 1000, sleeping
       `rgw_lc_thread_delay` between pages;
     - each entry handed to the workpool with the lister's state (C-D14);
     - at each page, the claim re-read, which stops the bucket on a lost claim, and
       `thread_stop_at`, which stops it when due ([rgw_lc.cc:881-884](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_lc.cc#L881-L884),
       [rgw_lc.cc:902-905](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_lc.cc#L902-L905)).
  4. **Current expiration on an unversioned bucket** removes the object, once C2 decides it
     (C-D13):
     1. Re-read the key with `StatObject`. Skip, not counted as an error, unless it still
        exists with the listed mtime and ETag.
     2. Run the lock predicate on that state (C-D3): a bucket whose flags carry lock without
        `BUCKET_VERSIONED` is this path (LL-3).
     3. Delete as `remove_expired_obj` does ([rgw_lc.cc:601-658](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_lc.cc#L601-L658),
        [rgw_lc.cc:608-679](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_lc.cc#L608-L679)), with `UnmodifiedSince`,
        `IfMatch` and `IfMatchLastModified` from the listed entry, and `AssertEpoch` = the
        re-read state's `Epoch`; a failed condition, a failed assert, or ENOENT is a skip.
     4. **The version assert** closes the window between the re-read and the removal (C-D13):
        - the driver's unversioned `DeleteObject` puts `AssertVersion(AssertEpoch)` first on
          the write op that carries its conditions, its write-tag guard and `obj_remove`, so
          the OSD checks it in the same op as the removal;
        - a mismatch, ERANGE or EOVERFLOW, means the head was written since the re-read. The
          driver cancels the index prepare, as for any failed removal, and returns
          `op.ErrConcurrentModification`, not `FromRADOS`'s InvalidRange for ERANGE;
        - the worker drops the action for this pass, and the object is decided afresh on the
          next;
        - zero leaves the op unchanged, so S3 deletes are untouched;
        - memstore checks its own epoch, and its `SetObjectAttrs` advances it, as every RADOS
          write advances the user version.
     5. Call the Notifier on success (C-D15).
  5. **Multipart abort,** after the rules ([rgw_lc.cc:886-1000](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_lc.cc#L886-L1000),
     [rgw_lc.cc:907-1020](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_lc.cc#L907-L1020)):
     - namespace `multipart`, the meta-object filter, unordered and without versions, under
       each enabled rule's prefix that has DaysAfterInitiation;
     - an entry whose meta mtime has expired is aborted through `GetUpload` and `Abort`,
       AbortMultipartUpload's path; NoSuchUpload is logged;
     - tags and size are not filtered. Abort-only rules apply to any bucket the predicate
       admits.
- **Specs**, on fakerados and memstore:
  - an expired object removed; one rewritten after the listing kept;
  - kept: a retained or held object on a lock bucket without `BUCKET_VERSIONED`; one whose
    retention was placed after the listing and before the re-read;
  - **an attr-only write between the re-read and the removal:** a hook writes a retention, a
    legal hold, and then a tag set alone through `SetObjectAttrs` after the re-read. Each time
    the removal fails its version assert, the object survives the pass with its index entry
    and quota intact, and the next pass decides it again (kept while retained or held,
    removed after the tag write);
  - `AssertEpoch` zero on an S3 delete changes no op step (a recording pool);
  - an upload aborted; an upload with a completion record leaves its parts (#80896);
  - pages of 1000 with the delay; the workpool bound; the skip option;
  - a stored Expiration Date of `2600-01-01T23:34:33.709551616Z`, which radosgw wraps to
    2015-06-14 and expires at once: the object is kept;
  - a pass whose claim was reclaimed stops at its next page;
  - **the interim claim rule (C-D16):** on two workers on two RADOS clients, one running
    radosgw's protocol unchanged:
    - a versioned bucket and a bucket with a transition rule are left unclaimed by rgw-go and
      claimed by the other worker, whose bucket pass is a recording stub;
    - an rgw-go-only zone leaves them unprocessed, and processes every other bucket of their
      shards on every pass (C9's wrapping walk);
    - a cloud-tier bucket is likewise left (C-D4).
- **Exclusions and registry:**
  - C-D4's exclusion: an rgw-go-only zone never processes a bucket with cloud-tier rules;
  - C-D16's interim exclusion, rewritten by C10b and C11 and retired when C11 lands;
  - the wrapped date's exclusion: current expiration never acts on a stored Date real_time
    cannot hold, which C1's prefix map holds as nil, where radosgw's worker acts at the
    wrapped instant (`docs/ceph-upstream-bugs.md`, "radosgw's lifecycle Date wraps past 2554
    and expires at once").
  The unversioned path's window needs none: the version assert closes it.
- **Depends on:** C9, C2, L1 (c). **PR split:** (a) the bucket pass, the predicate and current
  expiration; (b) the multipart abort. **Brief:** about 210 lines.

### Task C10b: the worker on versioned buckets

- **Layer:** driver. **Cluster:** no.
- **Files:** modify `internal/driver/lc_bucket.go` (the listing with versions, and the
  predicate) and `lc_actions.go`, with their specs.
- **Consumes:** C10a; C2's decisions for versioned entries; V6's `StatObject`; V8a's
  `DeleteObject` with `MarkerOwner`, and V8c's `Expect` with its re-link; V9's versioned
  listing.
- **Produces:** the claim predicate widened to versioned buckets.
- **Behaviour:**
  1. **The listing** of a versioned bucket lists versions, unordered, through V9, and feeds C2
     the lister's state from the entries in the order V9 returns them.
  2. **The actions,** each after C-D13's re-read of its target: the current version for a
     marker, the listed instance (`null` for an empty one) for a removal. The delete follows
     `remove_expired_obj` ([rgw_lc.cc:601-658](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_lc.cc#L601-L658),
     [rgw_lc.cc:608-679](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_lc.cc#L608-L679)), with `MarkerOwner` set to the
     entry's owner:
     - **current expiration, Enabled:** a marker, with no instance and the listed entry's
       `UnmodifiedSince`, `IfMatch` and `IfMatchLastModified`, which V8a checks against the
       current version under D1, closing LL-11;
     - **current expiration, Suspended:** the null marker (C-D2). The marker removes the null
       version wherever it sits, current or not ([cls_rgw.cc:1705-1734](https://github.com/ceph/ceph/blob/v19.2.7/src/cls/rgw/cls_rgw.cc#L1705-L1734),
       [cls_rgw.cc:1846-1875](https://github.com/ceph/ceph/blob/v20.2.4/src/cls/rgw/cls_rgw.cc#L1846-L1875)), so whenever a null version exists the
       worker re-reads it and runs the lock predicate on it first (C-D3, review F8): a locked
       null version skips the action. The delete passes `Expect` = the re-read null version,
       which V8c checks in the marker's init op;
     - **a current delete marker** with no following entry, by current or delete-marker
       expiration: its instance removed, with the conditions but `IfMatch`;
     - **noncurrent expiration:** the version removed by its instance, with the lock
       predicate, the conditions and `Expect` = the re-read state, so a null version rewritten
       since is refused, closing LL-12.
     - A failed condition, a failed `Expect`, or ENOENT is a skip. After a refused `Expect`,
       V8c has re-linked the version as it was, so the next pass decides it afresh.
  3. **The predicate** admits a bucket that was ever versioned (C-D16), in this PR.
- **Specs**, on fakerados:
  - a marker on an Enabled bucket; the null marker on a Suspended one, replacing a null
    current version and keeping a non-null one noncurrent; a delete marker's removal;
    noncurrent removal under NewerNoncurrentVersions 0, 1 and 2;
  - kept: a held noncurrent version; a retained null version under Suspended;
  - **Review Focus 3, a stale pass:**
    - a PUT after the listing leaves no marker over the newer version (LL-11);
    - a suspended bucket's null version rewritten after the listing is kept (LL-12);
    - a retention placed after the listing keeps the version;
    - an attr-only write between the re-read and the null marker that replaces a null
      current version: the null version survives the pass;
    - **after a refused removal** (a hook between the unlink and the removal, as V8c's specs
      use): a retention written there leaves the noncurrent version with its head, instance
      entry and list entry, at its own epoch, in the next pass's listing. The next pass keeps
      it while it is retained and removes it once the retention lapses;
  - **a retained noncurrent null version** under a non-null current, on a bucket whose flags
    carry lock and suspension (an admin metadata put): no null marker is written, and the null
    version is kept (review F8);
    - two passes over one bucket write one marker per expired key;
  - the interim rule's spec, now claiming versioned buckets.
- **Exclusions and registry:** C-D13's exclusion for the versioned path; the registry entries
  for defects LL-11 and LL-12, data corruption, unreproduced, with prior art searched before
  any filing (reproductions in C13 (c)); C-D16's interim exclusion rewritten.
- **Depends on:** C10a, V6, V8a, V8c, V9. **PR split:** (a) current and delete-marker expiration on
  versioned and suspended buckets; (b) noncurrent expiration. **Brief:** about 200 lines.

### Task C11: in-cluster transition

- **Layer:** driver. **Cluster:** no.
- **Files:** create `internal/driver/lc_transition.go` and its spec.
- **Consumes:** C10a's transition interface and claim predicate; `ZoneInfo.Placement`;
  WP-11's raw `copyData`; V7a's head-write OLH epoch; V9's `ObjectEntry.VersionedEpoch` and
  `Category`; L5a's default retention. **Produces:** the claim predicate widened to buckets
  with transition rules, which retires C-D16's interim exclusion.
- **Behaviour** ([rgw_lc.cc:1310-1532](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_lc.cc#L1310-L1532),
  [rgw_lc.cc:1332-1588](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_lc.cc#L1332-L1588);
  [rgw_rados.cc:5184-5257](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/driver/rados/rgw_rados.cc#L5184-L5257),
  [rgw_rados.cc:5417-5490](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/driver/rados/rgw_rados.cc#L5417-L5490)):
  1. A CloudTiered entry (`ObjectEntry.Category`) is skipped. The target is the bucket's placement with the target
     class; a cloud-s3 tier is never transitioned (C-D4); otherwise `Placement` must accept
     it, or the action fails.
  2. The head, attrs and size are read; an mtime other than the listed one is a skip
     (ECANCELED).
  3. `null` is cleared as an instance; `user.rgw.idtag` and `user.rgw.tail_tag` are dropped;
     the owner comes from the ACL.
  4. The stored bytes are rewritten into the target class through `copyData` with `raw` set
     ([rgw_rados.cc:5066-5153](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/driver/rados/rgw_rados.cc#L5066-L5153),
     [rgw_rados.cc:5294-5386](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/driver/rados/rgw_rados.cc#L5294-L5386)):
     - a new 32-character tag, the same mtime and attrs, compression kept and not redone;
     - an encrypted source (`user.rgw.crypt.mode`) without `user.rgw.crypt.part-lengths` first
       gets that attr from its manifest, as both floors do before the rewrite
       ([rgw_rados.cc:5155-5182](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/driver/rados/rgw_rados.cc#L5155-L5182),
       called at [rgw_rados.cc:5211](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/driver/rados/rgw_rados.cc#L5211) and
       [rgw_rados.cc:5444](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/driver/rados/rgw_rados.cc#L5444)): one length per part, a part starting
       at each stripe 0, encoded as a `vector<size_t>`; a manifest that does not decode fails
       the action. Without it the rewritten object cannot be decrypted (b9b65194f64);
     - for a version, the entry's versioned epoch as V7a's head-write epoch. A newer version
       makes it a link below the OLH entry's epoch, which writes it non-current and logs
       nothing, so V5b's `setOLH` removes the writer's own pending attr itself; C11 relies on
       that, and on the current version linking at its own epoch and staying current
       ([rgw_rados.cc:3369-3375](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/driver/rados/rgw_rados.cc#L3369-L3375),
       [rgw_rados.cc:3433-3439](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/driver/rados/rgw_rados.cc#L3433-L3439));
     - the head write guarded on the idtag read, so a racing overwrite or attr write fails
       it, which is a skip;
     - old tails to the GC through the atomic write; L5a's default retention when the
       object had none.
  5. The Notifier on success.
  6. The claim predicate admits a bucket with transition rules, in this PR; on a versioned
     bucket that needs C10b's widening too.
- **Specs** on fakerados: the head and manifest in the new class's pools, and the index
  entry's class; an encrypted multipart source keeps its `user.rgw.crypt.part-lengths`
  through the rewrite (b9b65194f64); compression attrs kept and the bytes unchanged; a noncurrent version
  transitioned stays noncurrent, with `olh.info` unchanged and no `user.rgw.olh.pending.*`
  attr left on the OLH head, so an `If-None-Match: *` PUT straight after does not wait; the
  current version transitioned stays current; a racing overwrite and a racing retention write each leave
  the object untouched; a class the placement lacks fails the action; the default retention
  added when absent; a stored Transition Date of `2600-01-01T23:34:33.709551616Z`, which
  radosgw wraps to 2015-06-14 and transitions at once: the object stays in its class.
- **Exclusions and registry:** the wrapped date's exclusion: a transition never acts on a
  stored Date real_time cannot hold, which C1's prefix map holds as nil, where radosgw's worker
  acts at the wrapped instant (`docs/ceph-upstream-bugs.md`, "radosgw's lifecycle Date wraps
  past 2554 and expires at once"). Cloud transition stays under "Cloud transition and
  restore".
- **Depends on:** C10a, C10b, V5b, V7a, V9, WP-11 and L5a; C10b is what the versioned
  transitions need. **PR:** one.
  **Brief:** about 190 lines.

### Task C12: the lifecycle and object-lock parity set

- **Layer:** tests (parity ledgers). **Cluster:** yes.
- **Files:** this unit's lines in the s3-tests selection that WP-22 moves into Go, in
  `hack/s3tests/deselect-phase2.txt` and `hack/admin/deselect-phase2.txt`; the s3-tests and
  admin ledgers; `test/s3tests/known-differences-*.txt`; the Rook workflow's patch.
- **Consumes:** WP-22's selection, T-2 (the debug interval,
  LC threads on for the gateway under test with radosgw restarted between modes, two plain
  storage classes, and `storage_classes` in the conf), and C-D5's gate-only class.
- **Behaviour:**
  1. The markers `lifecycle`, `lifecycle_expiration`, `lifecycle_transition` and
     `object_lock` leave the excluded set. `cloud_transition`, `cloud_restore` and
     `target_by_bucket` stay, under "Cloud transition and restore", 21 tests.
  2. Every line under "# object lock" leaves `deselect-phase2.txt`, with
     `test_object_lock_put_obj_lock_enable_after_create`, wherever V15a left it. They include
     the two T-6 added for L4's tests, `test_object_lock_multi_delete_bypass_denied` and
     `test_object_lock_delete_bypass_by_bucket_write_grantee`.
  3. The worker-marker tests go to the gate-only class (C-D5); the configuration and header
     tests join the per-PR set.
  4. radosgw's outcome for every freed test is recorded on both releases with
     `make s3tests-record-tests`, a time-driven test as unstable where two runs disagree. The
     controller lands each recording alone.
  5. `TestRadosGWTestSuite/TestBucket/enable_bucket_object_lock` leaves the admin deselect
     list, and the admin ledgers are re-recorded.
  6. Rook's `bucket/lifecycle` sub-test leaves the workflow's patch.
  7. A known difference is added only where a recorded test touches an exclusion or a
     difference of L or C, each line naming it. L4's two tests are two such: radosgw fails both
     (`fails_on_rgw`), and rgw-go passes them once L5b serves lock-bucket writes, so each gets a
     line in both known-differences files under the differences entries L4 added.
- **Specs:** the ledger checks pass on both releases; the per-PR run's set and time unchanged
  but for the configuration and header tests.
- **Exclusions and registry:** none new; each known difference cites its exclusion.
- **Depends on:** WP-22, T-2, V15a for the 12 lifecycle tests
  and the lock test that also carry `versioning`. **PR split:** (a) object lock, after L2 to
  L5b; (b) the lifecycle configuration and header tests, after C6 and C8; (c) the worker
  tests, after C10a, C10b and C11. **Brief:** about 120 lines.

### Task C13: the cross-gateway and mixed-worker gates

- **Layer:** integration (`//go:build integration`). **Cluster:** yes.
- **Files:** create `test/integration/objectlock_test.go` and `test/integration/lc_test.go`.
- **Consumes:** the disposable rooket cluster per release, both gateways' own LC threads off
  (`make lc-mode LC=off`), and lifecycle workers the specs start themselves with
  `rgw_enable_lc_threads` and `rgw_lc_debug_interval` set: an rgw-go built from the tree on the
  host, and the release's own radosgw in the Rook toolbox. Each takes the deployed gateway's
  options and arguments. The cases stop, resume and kill a worker, and a deployed gateway cannot
  be held in either state: the kubelet restarts a radosgw container whose radosgw is killed, and
  a stopped one serves no request. (This plan first said both gateways' LC threads on, T-2's
  `LC=both`.)
- **Behaviour:** each case runs one way and then the other, on one zone, on both releases:
  1. a lifecycle configuration with Filter, And of tags, sizes, Noncurrent and Newer, Abort
     and Transition, PUT through one gateway: GET through the other is byte-identical XML,
     `user.rgw.lc` is byte-identical, `radosgw-admin lc list` shows the entry, and the entry
     is on the same shard, read from the `lc.N` index objects: v19.2.7's `lc list` names the
     shard ([rgw_admin.cc:8853-8868](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_admin.cc#L8853-L8868)),
     v20.2.4's does not ([radosgw-admin.cc:9372-9385](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/radosgw-admin/radosgw-admin.cc#L9372-L9385));
     DELETE through the other removes both;
  2. PutObjectLockConfiguration through one and GetObjectLockConfiguration through the other,
     with identical `obj_lock` bytes; a CreateBucket with lock through either reads as
     versioned with lock through the other;
  3. a version locked through one (GOVERNANCE, COMPLIANCE, legal hold) is refused by
     DeleteObject and DeleteObjects through the other; a bypass with the permission
     succeeds; a mode change and a shortening are refused alike;
  4. a default retention set through one and a PUT, copy or completion through the other
     decode to the same {mode, mtime + period}, Years as 365.2425 days;
  5. one gateway's worker over the other's objects: expiration, noncurrent expiration with
     NewerNoncurrentVersions, delete-marker expiration, an upload's abort, and transition,
     read back from the new class's pool with `radosgw-admin bucket check` clean;
  6. **mixed workers:** both on over buckets across shards for several debug days. Each entry
     completes once per day; one marker per expired key; no locked version removed; the head
     cycles;
  7. **a worker crash:** one gateway killed mid-bucket; the other skips the entry until the
     session expires, then reclaims it;
  8. **side effects:** a bucket with lifecycle deleted leaves no entry; an instance put through
     rgw-go's admin API with and without `user.rgw.lc` sets and drops the entry.
  9. **Review Focus 3, both workers across a crash mid-bucket:**
     - The population mixes versioned keys, retained and held versions, and a client
       writing new versions while the passes run.
     - rgw-go is killed mid-bucket once and stalled past its session once (stopped, then
       resumed), and radosgw is then killed mid-bucket.
     - After several debug days:
       - no key has two markers from one expiry;
       - no retained or held version is gone;
       - no version written after rgw-go's listing sits under a marker rgw-go wrote.
     - The same staging against radosgw's stalled worker is the reproduction attempt for
       LL-11 and LL-12. It is recorded, not asserted.
  - Each new defect of this unit and of L is reproduced on the floor it names where a case
    reaches it, and its registry entry updated to reproduced or not.
- **Specs:** the cases above, labelled `integration, rgw-go, phase2, lifecycle` and
  `objectlock`.
- **Exclusions and registry:** the reproduction status of LL-1 to LL-12; a security entry that
  reproduces goes to the private channel (code-conventions `bug-reports.md`).
- **Depends on:** L2, L3, L4, L5a, L5b, C6, C7, C10a, C10b, C11 and T-2.
  **PR split:** (a) the lock cases 2 to 4; (b) the configuration and side-effect cases 1 and
  8; (c) the worker cases 5 to 7 and 9, of which 5 and 7 run in `make admin-gate` and 6 and 9 in
  `make lc-gate`, which CI runs for a change to lifecycle code. **Brief:** about 200 lines.

### Task C14: x-amz-expiration's rule-id URL-encoded

Found by C8's task review, and numbered here before C8 merged (PP-12). C8's adversarial review
added the forged `expiry-date` spec and `x-amz-abort-rule-id`.

- **Layer:** lifecycle library (`internal/lifecycle/headers.go`, `ExpirationHeader`) and its
  specs; `docs/differences.md`. **Cluster:** no.
- **Behaviour:** the `rule-id` in `x-amz-expiration` is URL-encoded, as Amazon S3's PutObject
  reference says of the header ("The value of the rule-id is URL-encoded"; aws-sdk-go-v2
  `service/s3` v1.99.0 `api_op_PutObject.go:773`). radosgw writes the ID raw
  ([rgw_rest_s3.cc:112-126](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_rest_s3.cc#L112-L126),
  [rgw_rest_s3.cc:117-123](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_rest_s3.cc#L117-L123)),
  as C2's `ExpirationHeader` does today. The encoding (which bytes, which form) is verified
  against Amazon S3's documentation and SDKs at implementation, and the difference is recorded.
- **`x-amz-abort-rule-id`:** the rule ID in CreateMultipartUpload's abort header (and in ListParts'
  once C15 sends it there) goes out raw too, on radosgw's CreateMultipartUpload
  ([rgw_rest_s3.cc:4071](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_rest_s3.cc#L4071),
  [rgw_rest_s3.cc:4538](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_rest_s3.cc#L4538))
  and on rgw-go. Amazon S3's references state no encoding for it (aws-sdk-go-v2 `service/s3`
  v1.114.9 `api_op_CreateMultipartUpload.go:803-808`). This task decides its form from S3's
  documentation and SDKs, and records the ruling; whatever the form, no control byte in a stored
  ID reaches the header raw, since a strict HTTP parser refuses a field value holding one.
- **Specs:** a rule ID with spaces, quotes, commas, `=`, `%`, non-ASCII and control bytes (DEL
  among them), on every response that carries either header; a plain ID unchanged; and an ID of
  `x", expiry-date="Fri, 01 Jan 2100 00:00:00 GMT`, whose `x-amz-expiration` holds one
  `expiry-date`, the rule's own.
- **Exclusions and registry:** a `docs/differences.md` entry.
- **Depends on:** C8. **PR:** one. **Brief:** about 40 lines.

### Task C15: the lifecycle headers on CopyObject, CompleteMultipartUpload and ListParts

Found by C8's task review, and numbered here before C8 merged (PP-12).

- **Layer:** S3 handler. **Files:** one call line each in the CopyObject, CompleteMultipartUpload
  and ListParts handlers, through C8's `internal/s3/lifecycleheaders.go`; their specs;
  `docs/differences.md`. **Cluster:** no.
- **Behaviour:** Amazon S3 answers CopyObject and CompleteMultipartUpload with
  `x-amz-expiration` and ListParts with `x-amz-abort-date` and `x-amz-abort-rule-id` (the
  `Expiration` fields of `CopyObjectOutput` and `CompleteMultipartUploadOutput` and the
  `AbortDate` and `AbortRuleId` fields of `ListPartsOutput`, aws-sdk-go-v2 `service/s3`
  v1.99.0). radosgw sends none of them at those sites at either floor, as C8's review found;
  the implementation verifies it at both tags. rgw-go
  sends each as C8 computes it for the object or upload the response names, and records the
  differences.
- **Specs:** per release, each response with a matching rule, without one, and for a named
  version where C8 sends none.
- **Exclusions and registry:** `docs/differences.md` entries.
- **Depends on:** C8. **PR:** one. **Brief:** about 40 lines.

### Task C16: the worker knows a version by what a write changes, not by its mtime

Found by the versioning and lifecycle sweep of 2026-11-21 (F2), reproduced on the emulator at
both releases, and numbered here (PP-12).

- **Layer:** driver. **Files:** the worker's actions (`internal/driver/lc_actions.go`,
  `internal/driver/lc_transition.go`), their specs (`internal/driver/lc_bucket_test.go`,
  `internal/driver/lc_transition_test.go`); `docs/differences.md`; the rgw-go line of the
  registry entry the registry sweep adds. **Cluster:** no; C13's gate runs it on a cluster.
- **Security boundary:** none, so the standard review applies. The comparison this task changes
  is what keeps a pass from removing an object written since its listing, and the specs pin
  that first.
- **Why:**
  - On a bucket ever versioned, every lifecycle action reads the version again and goes on only
    while it is the one listed. `lcBucket.listedAs` requires a named version's head to carry the
    listed mtime exactly, and the null version's instance entry to carry it
    (`internal/driver/lc_actions.go:330-345`); `markCurrent`, `removeVersion` and
    `transitionListed` call it (`internal/driver/lc_actions.go:262`, `:400`;
    `internal/driver/lc_transition.go:177-182`). The removals then send the listed mtime again
    as their own conditions (`internal/driver/lc_actions.go:294-302`, `:424-429`).
  - An attr write stamps the head one nanosecond past the mtime it read and completes the index
    entry with that mtime (`SetObjectAttrs`, `internal/driver/attrs.go:90-100`), as radosgw's
    does ([rgw_sal_rados.cc:2383-2385](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/driver/rados/rgw_sal_rados.cc#L2383-L2385),
    [rgw_sal_rados.cc:2975-2977](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/driver/rados/rgw_sal_rados.cc#L2975-L2977)). The completion writes the
    one index entry it read, the version's instance entry
    ([cls_rgw.cc:1047](https://github.com/ceph/ceph/blob/v19.2.7/src/cls/rgw/cls_rgw.cc#L1047) and
    [cls_rgw.cc:1168-1198](https://github.com/ceph/ceph/blob/v19.2.7/src/cls/rgw/cls_rgw.cc#L1168-L1198), [cls_rgw.cc:1182](https://github.com/ceph/ceph/blob/v20.2.4/src/cls/rgw/cls_rgw.cc#L1182)
    and [cls_rgw.cc:1301-1329](https://github.com/ceph/ceph/blob/v20.2.4/src/cls/rgw/cls_rgw.cc#L1301-L1329)). The version's list entry, which a
    versions listing reads, keeps the mtime it was linked with.
  - So after PutObjectTagging, DeleteObjectTagging, PutObjectAcl, PutObjectRetention or
    PutObjectLegalHold on a version, the listed mtime and the head's differ by a nanosecond at
    every pass, and every pass skips the version as changed since its listing: no delete marker
    for a current version, no removal of a noncurrent one, no transition. Only a later link that
    rewrites the list entry ends it. A version whose retention has lapsed, or whose legal hold
    was lifted, is never expired.
  - `docs/differences.md`, "Lifecycle removes an object only as it was listed", says the skip is
    decided afresh at the next pass. That holds only on a bucket never versioned, where the
    entry listed is the one the attr write completed.
  - radosgw expires these versions: its removal sends the listed mtime as `unmod_since` alone
    and compares no head mtime ([rgw_lc.cc:601-658](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_lc.cc#L601-L658),
    [rgw_lc.cc:608-679](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_lc.cc#L608-L679)). Its transition has the same defect as rgw-go's:
    it passes the listed mtime ([rgw_lc.cc:1515](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_lc.cc#L1515),
    [rgw_lc.cc:1561](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_lc.cc#L1561)) and `transition_obj` answers ECANCELED unless the
    head's equals it ([rgw_rados.cc:5216-5220](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/driver/rados/rgw_rados.cc#L5216-L5220),
    [rgw_rados.cc:5449-5453](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/driver/rados/rgw_rados.cc#L5449-L5453)).
- **Decision:** on a bucket ever versioned, a version is the one listed when it is the same
  write, and the mtime is not what says so. A named version's data is written once under its
  id, so its ETag says it; the null version can be written again in place, so its instance
  entry's ETag and versioned epoch say it. Reason: an attr write makes no new object, and the
  action is already held to the head it judged by its own guards. Rejected: comparing mtimes to
  the second, which still skips a version whose attr write crossed a second and still passes a
  rewrite within one.
- **Behaviour:**
  1. `listedAs` takes a named version for the one listed when it exists at the listed ETag, and
     the null version when its instance entry, read again, carries the listed ETag and versioned
     epoch. Neither compares an mtime.
  2. The removals of a bucket ever versioned carry no condition on the listed mtime. They stay
     held to the head the action read, by `Expect` and the listed ETag, and to the lock check
     on that head, so a write or a lock that lands after the read still refuses the action for
     this pass, and the next pass decides afresh and now acts.
  3. A transition of a bucket ever versioned follows the same rule, and still lands only on the
     version it read.
  4. A rule's filter is judged on the head as the action reads it, as today, so an attr write
     that takes a version out of a rule's tags is honoured.
  5. A bucket never versioned is unchanged: its listed entry is the one a write completed, and
     its mtime and ETag are compared as today.
  6. The transition of a current version an attr write touched. `keepCurrent` reads the current
     flag off the version's instance entry (`internal/driver/lc_transition.go:245-276`), which
     the class clears on every completion ([cls_rgw.cc:1062-1064](https://github.com/ceph/ceph/blob/v19.2.7/src/cls/rgw/cls_rgw.cc#L1062-L1064),
     [cls_rgw.cc:1197-1199](https://github.com/ceph/ceph/blob/v20.2.4/src/cls/rgw/cls_rgw.cc#L1197-L1199)) while the list entry keeps it; the sweep
     read this and did not run it. The task reads the flag where a listing reads it, or shows
     the extra link harmless and pins it.
- **Seams:** none new: `listedAs`, `transitionListed` and the two removals' params.
- **Specs:** on both releases, against the emulator, each attr write one `SetObjectAttrs` and,
  through the op layer, each of the five attr ops:
  - Expiration over a current version with an attr write: a delete marker, where today there is
    none; NoncurrentVersionExpiration over an attr-written noncurrent version: removed; the same
    for an attr-written null version beside a newer version;
  - Transition: an attr-written version and an untouched one both reach the target class;
  - an object-lock bucket: a version whose GOVERNANCE retention lapsed, and one whose legal hold
    was set and lifted, each expire; one still under a lock is kept;
  - safety: the null version written again between its listing and the action is not removed,
    by its ETag and by its epoch for a rewrite of the same bytes; a lock or an attr write that
    lands between the action's read and its write skips the action for this pass;
  - a rule filtered on a tag the attr write removed: the version stays;
  - a bucket never versioned: the specs of `internal/driver/lc_bucket_test.go:379-403`,
    unchanged;
  - Behaviour 6, as the task settles it.
- **s3-tests (PP-19):** time-driven, so at the gate and on demand (P1): on a versioned bucket, a
  version tagged after its PUT is expired by an Expiration rule, which radosgw passes too, and
  is transitioned by a Transition rule, which radosgw fails by reading, so that half is
  `fails_on_rgw`. The task moves the pin with the known-differences lines.
- **Exclusions and registry:** `docs/differences.md`: "Lifecycle removes an object only as it
  was listed" and "A lifecycle transition lands only on the version it read" say what "as
  listed" means on a bucket ever versioned, and that rgw-go transitions a version radosgw never
  does. The rgw-go line of the registry entry for radosgw's transition.
- **Depends on:** C10b and C11, which are on main. **Merge order:** it shares
  `internal/driver/lc_actions.go` with V27 and V28, which change `removeVersion` too, so the
  three merge one after the other, never in parallel. **PR:** one. **Brief:** about 40 lines.

### Task C17: lifecycle removes a noncurrent version only while it is still noncurrent

Found by the review of C13's uncached recheck on 2026-12-21 (I1), reproduced on the emulator, and
numbered before that recheck merged (PP-12). It is on main since C10b, and it goes ahead of every
other lifecycle task: it loses acknowledged data with no fault and no stall.

- **Layer:** driver. **Cluster:** one driver integration spec, on both releases.
- **Files:** `internal/driver/lc_actions.go` (`removeVersion`), `internal/driver/lc_transition.go`,
  `internal/driver/delete_versioned.go`, `internal/driver/olh.go` and
  `internal/driver/olh_index.go` (the unlink and what its op compares), `internal/driver/lc_order.go`
  (new: the reads of the key's order), `internal/lifecycle/decide.go` (`State.First`),
  `internal/driver/lc_policy_test.go`, `internal/driver/lc_order_integration_test.go` (new);
  `docs/differences.md`;
  `docs/ceph-upstream-bugs.md`.
- **Security boundary:** no new input is parsed, but the change decides whether stored data is
  removed, on state a client's delete and write reach. Adversarial review applies (PP-14).
- **Why:**
  - **The schedule.** A bucket with versioning enabled and a NoncurrentVersionExpiration rule. Key
    `k` has `v1`, noncurrent and due, and `v2`, current. The worker lists the page. A client
    deletes `v2` by its id, to go back to `v1`, and reads `v1` as the current version. The worker
    comes to `v1`'s entry and removes it: `k` has no version left.
  - **The cause.** `noncurrentExpiration` (`internal/lifecycle/decide.go`) decides on the listed
    entry's current flag, on the count of the entries of its name listed before it and on the
    mtime of the entry before it. `lcBucket.removeVersion` reads again the version, by its instance,
    mtime, ETag and RADOS version, and the bucket's record, but not whether the version is still
    noncurrent. `DeleteParams.Expect` holds the unlink to the version's write tag, which the delete
    of another version does not change.
  - **The same cause, in the count.** With NewerNoncurrentVersions 1 over `v1`, `v2` and `v3`, a
    client deletes `v2` after the listing: `v1`, which the rule now keeps, is removed.
  - **How far it reaches.** Every entry left of the listing's page, up to 1000, at whatever point
    of the action the client's delete lands: before the decision, before the read again and after
    it all end with no version. The recheck of the bucket's record neither causes nor narrows it.
  - radosgw does the same, by source (`docs/ceph-upstream-bugs.md`, "radosgw's lifecycle removes a
    noncurrent version that a delete made current after its listing").
- **Decision:** the action reads the version's place among its key's versions again, and the
  removal's own index op is held to that answer. Reason: a read followed by a delete leaves the
  window open, only shorter, and what is lost in it cannot be restored. The class's unlink
  compares nothing of the key's order: its epoch does not refuse the removal, and it does not
  compare its OLH tag ([cls_rgw.cc:1917-1929](https://github.com/ceph/ceph/blob/v19.2.7/src/cls/rgw/cls_rgw.cc#L1917-L1929),
  [cls_rgw.cc:2064-2076](https://github.com/ceph/ceph/blob/v20.2.4/src/cls/rgw/cls_rgw.cc#L2064-L2076)). So the guard is a compare in the unlink's write op, as the null delete
  marker's is (`olhMarkerCmp`). rgw-go keeps radosgw's formats and adds no class method.
- **Behaviour:**
  1. A version that is its key's current version when the unlink takes effect is never removed by
     the noncurrent expiration, wherever in the action the change landed. A client's delete that
     lands after the unlink finds `v1` already gone, which is the order the two took effect in.
  2. NewerNoncurrentVersions counts the versions the key has when the unlink takes effect.
  3. A version that was made current after the listing, and noncurrent again by a later write, is
     kept: its NoncurrentDays run from that write. The test is that the version listed first of
     its name, current at the listing, is still listed above it. The versioned_epoch of its own
     entry does not say it: the class promotes a version at the epoch it has
     (`docs/ceph-upstream-bugs.md`, "cls_rgw's bucket_unlink_instance promotes the next version at
     its own epoch, discarding the epoch it passes"). When it became noncurrent is not read again: a
     version noncurrent throughout became so when the version listed before it was written, whether or not
     that one is still there, and reading it again would stop one pass removing a chain of due
     versions, each the successor the next is dated by.
  4. A removal refused because the key's versions changed reads them and decides again, a bounded
     number of times, and is then left for the next pass. Each try runs the rule's decision on the
     version as that try reads it, not only a compare with the first decision's read: the null
     version's head is the key's OLH head, which the removal of every other version of the key writes,
     so such a compare leaves a due null version behind. A transition and a delete marker's write
     decide again the same way. So the removals of several versions of one
     key by one pass, in parallel slots, still all complete in that pass.
  5. The null version is held to the same, by its index entry.
  6. A delete marker that expired because no version followed it is removed only while none does,
     since its removal would make an older version current. rgw-go itself can list one there without
     moving the OLH entry: the relist of a version whose removal was refused links it at its own
     epoch. So a version of the key still in the OLH's log or in the bucket's record of unlisted
     versions, stored and unlisted, keeps the marker too. Multisite sync's links and unlinks below
     the entry's epoch are the one case left, recorded in `docs/differences.md`.
  7. A noncurrent transition reads the same answer before its copy, and skips a version that is
     current. That window may stay: it moves a version to another class and loses none. No
     transition makes its version current over another: a current one goes on only while the key's
     OLH entry names its version, and the link compares the entry and links below it when it names
     another. A key with no entry, or with one behind its versions, is left with a warning.
  8. An answer that cannot be read keeps the version, and is logged as that read's failure.
  9. A key with versions and no OLH entry keeps them, with one warning for the key at each pass: the
     class's unlink would take any version there for the current one. Its repair is C18.
- **Seams:** `olhUnlink` gains the compare (`OLH`) beside `MarkerCmp`, given through the driver's
  own `deleteObject`, so `op.DeleteParams`, which other callers fill, does not carry index bytes;
  `lifecycle.State` gains the first listed entry of the name. The rules' decision stays in `internal/lifecycle`.
- **Specs:** on both releases, against the emulator:
  - the schedule, with the delete before the decision, before the read again, after it, and between
    the last read and the unlink; NewerNoncurrentVersions with the same four points. The first
    three of each fail on main;
  - `v2` deleted and `v3` written after the listing (Behaviour 3);
  - ten due versions of one key with three slots, all removed in one pass (Behaviour 4);
  - the null version noncurrent under `v2` on a suspended bucket, and the delete marker of
    Behaviour 6 with an older version linked under it after the listing;
  - a key whose versions change at every try: a bounded number of tries, the version kept, and the
    pass goes on;
  - a failed read of the order (Behaviour 8);
  - the RADOS ops one removal costs, asserted, with and without NewerNoncurrentVersions.
- **s3-tests (PP-19):** none: the schedule needs a delete between the worker's listing and its
  removal, which no client can time.
- **Exclusions and registry:** `docs/differences.md`: the known gap in "Lifecycle removes an object
  only as it was listed" is replaced by what this task does, its cost, and any window left; the
  rgw-go line of the registry entry.
- **Depends on:** C10b, on main, and C13's uncached recheck, merged, whose record read it follows.
  **Merge order:** it shares `internal/driver/lc_actions.go` with C16, V27 and V28, and goes before
  any of them still open. **PR:** one. **Brief:** about 45 lines.

### Task C18: a key whose OLH entry a failed clear took is repaired

Found by the second review of C17 on 2026-12-21 (I3), built on the emulator, and numbered before C17
merged (PP-12). C17 tried a repair, which did not work on this state, and took it out.

- **Layer:** driver. **Cluster:** one driver integration spec, on both releases, if a repair is
  written.
- **Files:** `internal/driver/lc_order.go` (`leaveKey`) and `internal/driver/olh.go`
  (`olhRelink`), or wherever the repair is found to belong; a driver spec; `docs/differences.md`;
  `docs/ceph-upstream-bugs.md`.
- **Security boundary:** the repair writes a key's index on state that clients' writes reach.
  Adversarial review applies (PP-14).
- **Why:**
  - **The state.** A delete takes a key's last version, and its removal of the OLH head fails with
    neither ECANCELED nor success. `clear_olh` clears the key's OLH entry and version marker from
    the index all the same (`docs/ceph-upstream-bugs.md`, "radosgw's clear_olh clears the index's
    OLH entry after a failed head removal"). A writer that inited on that head and linked before the
    clear loses its link. Its replay finds no entry, which reads as ECANCELED, taken for success, so
    the write answers success and its `user.rgw.olh.pending.*` attr stays on the head.
  - **What is left.** The version is stored and listed, flagged current; the index has no OLH entry
    and no version marker; the head never followed the link, so a GET of the key finds nothing.
    rgw-go's `clearOLHHead` reproduces it. Lifecycle removes and transitions none of the
    key's versions, with a warning at each pass.
  - **What a refused transition leaves.** Where the entry goes, or is made again behind the version,
    between a transition's read and its link, C17 refuses the link after the head write has landed.
    The version is then readable in the new class and listed in the old one, and no later pass
    finishes it: each warns about the key and leaves it. The repair ends that too.
  - **The probe** (C17's review, round 2, "honest"): on the emulator, `v1`, then a PUT of `v2` whose
    entry and marker are taken between its link and its replay's read of the log. After four daily
    passes on either release the attr was still there, the entry still missing, both versions still
    listed, and the key read as absent. C17's specs keep that state ("the last writer's link
    taken").
- **Known and not known of how often:** it takes an OSD failure of one op, which no client can
  cause, and a writer of the same key inside that one delete. It has not been seen on a real
  cluster, and the failure and the race together have not been run. By reading, the race leaves the
  key the versions linked before the clear, normally one, and any later link or unlink of the key
  makes an entry again, so an entry missing over several versions would need another cause, and none
  is known. Such an entry starts again at epoch 2, below the older version's. The older version is
  then still listed first and flagged current though the client's newer one is what the key reads
  as. C17 keeps lifecycle's transition from making the older one current there, after which the
  newer one was expired; the older one stays, with a warning. Its review also saw a delete marker
  expire there while a version was listed above it, which left the key with no entry again; that was
  not traced, and belongs to this task.
- **Why the obvious repair fails:** C17 linked the version listed current again at its own epoch, on
  the condition that the entry was still missing. `olhRelink` refuses a head that carries any
  pending attr, of any age, and nothing on that path expires one, so the writer's own stale attr
  refused the repair every time. Letting it past any pending attr is no answer: the refusal protects
  a writer between its init and its link.
- **What a repair has to settle:**
  1. The stale pending attr: when it counts as abandoned, by a rule of its own or
     `rgw_olh_pending_timeout_sec`, and who removes it.
  2. The replay behind it: the log went with the entry, and a replay reads only the log past the
     head's olh.ver, so a link at an epoch the head has already passed is never applied.
  3. radosgw at work on the same key: its writers and its own `clear_olh` compare nothing the repair
     could set, so the repair must be safe against each landing before, between and after its ops.
  4. Null data as the current version, without the version marker, which the class cannot find to
     link; and a delete marker, which the class writes again when a client has just removed it.
  5. Where it runs: the lifecycle pass, a read or write that meets the state, or an operator's
     command. Lifecycle sees only buckets with a rule, and the unreadable write matters more than
     the version that stays.
- **First step:** check whether `radosgw-admin bucket check olh --fix` already repairs it, by
  running it on the built state on both releases. By reading it does not: it walks the OLH entries
  the index holds and acts on those pending removal
  ([rgw_bucket.cc:480-564](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/driver/rados/rgw_bucket.cc#L480-L564),
  [rgw_bucket.cc:617-701](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/driver/rados/rgw_bucket.cc#L617-L701)),
  and here there is none. If it does, the task is a sentence in `docs/differences.md` and in the
  warning.
- **Specs:** on both releases:
  - the state built through the calls that cause it, with nothing taken from the index by hand: a
    delete of the key's last version whose head removal fails with EIO, and a PUT that inits before
    that removal and links before the clear;
  - after the repair the key reads as the version whose write answered success, the pending attr is
    gone, and lifecycle acts on the key again;
  - a version whose transition was refused after its head write is listed in the class it is in;
  - a live writer between its init and its link is not disturbed, and a write or a delete landing at
    each step of the repair keeps its effect.
- **Settled in the build** (docs/differences.md, "A key whose OLH entry a failed clear took is
  repaired where that is provably safe"):
  1. rgw-go's own clear no longer causes the state. What is left is radosgw's clear taking a link.
  2. The index does not show whether a version was deleted: an unlink that finds no OLH entry leaves
     the version's entries as they were. The proof is the head's pending attrs, which hold for
     `rgw_olh_pending_timeout_sec`, so only a version younger than a quarter of it is repaired, on a
     key that lists it alone. Where the head never followed the version's link, the one attr on it
     must also be the writer's by its time: a radosgw may have canceled the writer's and left a
     delete's.
  3. The repair links under the op tag of the attr already there, so its replay removes the attr, and
     asserts the shard's version, so nothing lands between its reads and its link.
  4. Null versions, null delete markers and keys that list two versions are not repaired. Nor is a
     key whose only traffic is lifecycle's, since a pass decides nothing a request has not proved.
  5. `bucket check olh --fix` does not repair it, run on both releases.
  6. A delete by version id of the one version listed links it again with no proof, then unlinks it.
     Without the link it left a list entry that made a later version undeletable.
- **Corrected in the build:** a later write does not end the state; its version is listed behind the
  older one. The specs above that ask for a transition's version listed in its class, and lifecycle
  acting again, hold only once a request has repaired the key.
- **s3-tests (PP-19):** none: no client can cause the state.
- **Exclusions and registry:** the line of `docs/differences.md`, "Lifecycle removes an object only
  as it was listed", that says such versions stay; the registry entry's impact and rgw-go lines.
- **Depends on:** C17, merged. **PR:** one. **Brief:** about 45 lines.

### Task C19: a null version deleted during its transition's replay leaves no empty object

**Part of V52** (the owner, 2026-12-25), whose section gives the order, the dependencies and what it is not beside.

Found by the fourth review of C17 on 2026-12-22 (M7), reproduced on the emulator on both releases,
and numbered before C17 merged (PP-12). C17 did not cause it: main's code does the same.

- **Layer:** driver. **Cluster:** yes, both releases.
- **Files:** `internal/driver/olh.go` and `internal/driver/olh_head.go` (the replay and the clear),
  `internal/driver/put_versioned.go` (`linkTransition`) and `internal/driver/lc_transition.go`, or
  wherever the cause is found to be; `internal/driver/lc_transition_test.go`; `docs/differences.md`;
  `docs/ceph-upstream-bugs.md`.
- **Security boundary:** no new input is parsed, but a client's delete reaches the change, which
  decides when a key's OLH head is removed. Adversarial review applies (PP-14).
- **Why:**
  - **The schedule.** A client PUTs `k` on a bucket never versioned, versioning is enabled, and a
    current transition of `k` comes due. The transition rewrites the head and links it. After the
    second write to the key's head, a client deletes `k` with `versionId=null`, and the delete
    succeeds.
  - **What is left.** No version is listed and the data is gone, but the OLH head stays, its
    `olh.info` naming the null version. The OLH entry stays too, its removal pending and its log
    untrimmed. A stat of the key answers an existing object of size 0 with no ETag. By reading, a
    GET then answers 200 with an empty body; nobody has sent one. It lasted through the next pass,
    and the next PUT of the key clears it.
  - **The probe** is C17's review, round 4, "bare head". It tried the same delete at two points of
    a null PUT on a suspended bucket, which left nothing.
  - **How far it reaches.** The window is one replay, and it takes no fault. Nothing the client
    wanted is lost: the key it deleted reads as an empty object in place of absent. It has been run
    on the emulator alone.
- **To settle first:**
  1. The cause: which of the two replays leaves the entry's log and the head, and why the other does
     not finish it.
  2. Whether radosgw does the same, by reading at v19.2.7 and v20.2.4. If it does, it gets an entry
     in `docs/ceph-upstream-bugs.md`, unreproduced, and rgw-go's fix a line in `docs/differences.md`.
  3. Whether a null PUT's own replay can do it too, at every one of its ops and not only the two
     tried, and any other link of the null version: a completion, a copy, a relist.
- **Behaviour:** after the delete has succeeded and both have finished, whichever finishes last:
  1. the key reads as absent, by GET, HEAD and both listings;
  2. the OLH entry is settled: gone with the head when the key has no version left, or naming the
     version that is current, its log trimmed and no pending attr of either left on the head;
  3. nothing a client wrote is lost: a version put before, during or after the two stays, and is
     current when it is the newest.
- **Specs:** on a cluster of each release:
  - the schedule, with the delete before and after each op of the transition's replay, on a bucket
    never versioned before versioning was enabled, and on a suspended one. The point the review
    found fails on main;
  - a GET of the key after each, answering NoSuchKey;
  - the same with another version under the null one, which is then current, and with a client's PUT
    after the delete;
  - the null PUT, if the third point above finds that it can.
- **s3-tests (PP-19):** none: the schedule needs a delete inside the worker's replay, which no
  client can time.
- **Exclusions and registry:** as the second point above settles.
- **V52 may end it:** its read follows again an OLH head that names a null version without data. Run this schedule with
  V52 in before anything is changed here.
- **Depends on:** C17, merged, whose `linkTransition` it follows; V52, for that reason. **Merge order:** apart from C18,
  which may change the same replay. **PR:** one. **Brief:** about 40 lines.

### Task C20: a write to a key whose OLH entry is gone reads as written

Found by C18's build and its second review on 2026-12-22 (R3, R4), on the emulator and on main's
code, and numbered before C18 merged (PP-12).

- **Layer:** driver. **Cluster:** one driver integration spec, on both releases.
- **Files:** `internal/driver/olh.go` (`setOLH`), `internal/driver/olh_heal.go` (`readLost`) and
  their specs; `docs/differences.md`; `docs/ceph-upstream-bugs.md`.
- **Security boundary:** the link of every versioned write. Adversarial review applies (PP-14).
- **Why:** a radosgw's failed clear leaves the key's OLH head with its `olh.ver` and no OLH entry.
  The class starts the next link's entry at epoch 2, at or below that `olh.ver`, and the replay
  then passes the link over (`docs/ceph-upstream-bugs.md`, "radosgw's versioned PUT reads 404 after
  a failed removal of the key's OLH head"). It takes one failure and no race.
  - The key's version is deleted, and the next PUT's id sorts after the deleted one's: the PUT
    answers success and reads 404 until the next write.
  - The key still lists a version, and two PUTs meet it at once: both answer success, and the key
    keeps serving the older version.
- **Behaviour, named versions only:** a data version's or a named delete marker's link that finds
  no OLH entry carries an epoch above the head's `olh.ver` and above every version the key lists,
  in an op that requires the entry still absent (`olhLinkFields.cmps`, a key with no value). A
  refusal starts the attempt again. The key then reads as the last write that answered success.
  A link the caller gave an epoch, a relist's or a transition's is unchanged.
- **Out of scope:** the null version and the null delete marker. With a lost null version still
  listed, deleting a null version linked above it makes the lost one current again: the prototype
  failed the spec "deletes the null version for good though a null write followed the loss". They
  may follow C21.
- **To settle first:**
  1. How the highest listed epoch is read. A name's list entries sort highest epoch first only
     below 2^32 (`DecreasingStr`, `internal/cls/rgw/indexkey.go`); above it, where multisite's
     epochs may be, they sort the other way, so the first entry is not enough.
  2. What a radosgw does with an entry that starts at a chosen epoch, on both releases.
  3. Lifecycle: the spec "transitions no noncurrent version over the one a client wrote after the
     key's olh entry was lost" (`internal/driver/lc_policy_test.go`) pins the order main leaves.
- **Prototype:** the review's, a compare of the absent entry and an epoch above both, ended both
  cases above on the emulator.
- **Specs:** on both releases: new ids sorting before and after the old one; two writers at once; a
  radosgw writer making the entry between the look and the link, at every step; a delete marker; the
  ops a whole key's PUT sends, unchanged.
- **s3-tests (PP-19):** none: no client can cause the state.
- **Exclusions and registry:** the differences entry of C18 and the rgw-go line of the registry entry.
- **Depends on:** C18. **PR:** one. **Brief:** about 35 lines.

### Task C21: a list entry with no version behind it is removed

**With V58** (the owner, 2026-12-25), in one pull request. Commits: C21, then V58, which calls its removal. Each
keeps its own specs and deliberate breaks. One that review stops leaves the branch and becomes a task of its own
before the merge. Joined, beyond the specs of each: one function removes the entry for both, and a write that meets
no dead entry sends no op more.

Found by C18's second review on 2026-12-22 (F1), on the emulator, and numbered before C18 merged
(PP-12).

- **Layer:** driver. **Cluster:** yes, both releases.
- **Files:** `internal/driver/olh.go` (`unlinkVersion`, `staleListing`), `internal/driver/olh_index.go`
  and their specs; `docs/differences.md`; `docs/ceph-upstream-bugs.md`.
- **Security boundary:** a raw removal from the bucket index, on a client's delete. Adversarial
  review applies (PP-14).
- **Why:** an unlink that finds no OLH entry leaves the version's list entry with nothing behind
  it. The class then fails the unlink of the version listed above it, which S3 answers 204
  (`docs/ceph-upstream-bugs.md`, "cls_rgw's unlink of a version fails when the next one listed has
  no instance entry"), and DeleteBucket answers BucketNotEmpty (`checkBucketEmpty`). C18's delete
  leaves none where the key lists one version. What is left: radosgw's deletes, before C18 and
  after it, and C18's own on a key that lists two versions or whose version has an index op pending.
  C20's review found on 2026-12-23 what it does to a new version (F1): a PUT linked above such an
  entry succeeds, and the delete of that version then answers 204 and leaves it stored, readable and
  listed. C20's link takes the dead entries listed first off the list when it finds no OLH entry, 16
  at most. It keeps the 17th as one stored and writes its instance entry again. If that one is dead
  too, it is the key's latest version once the new one is deleted, and the key reads 404. Deleting
  the 17th then takes it off the list, but its instance entry stays for good, marked as existing,
  with no list entry and no data (C20's third review, R3-2). The header's count is right; by
  reading, a reshard or a recount would count the entry. C20 does not remove a dead entry where the
  OLH entry is there, as after a radosgw's first write, or where a reshard brings an entry back.
  There a conditional write that another writer's version refuses cannot be unlinked either, and
  answers 500.
  A null write that cancels leaves such an entry too, where the key stores no null version: it
  prepared on the plain entry, the first versioned link listed the null version, and the cancel took
  its instance entry. The key's oldest version cannot be deleted then. It needs no lost OLH entry,
  only a bucket whose versioning was set between the two writes (C20's fourth round, on the emulator,
  both releases). C20's link leaves none where a null version is stored.
- **Behaviour:** one op on the shard, behind the reshard guard, removes the list entry. No op takes
  a version off the list whose data is still stored, or whose data could not be looked for: the
  version's own object is read first, and only ENOENT lets the entry go. A version found stored has
  its instance entry written again instead, as C20's link does. The op compares
  the list entry's bytes as read, the version's instance entry as absent, and the OLH entry as read,
  absent or not naming the version, and asserts the version the shard was read at. It runs:
  1. after a delete by version id whose replay removed a version over a stale listing;
  2. when an unlink answers ENOENT for a version whose instance entry exists: the entry listed next
     below it is looked at, removed where it qualifies, and the unlink sent again, a bounded number
     of times.
- **To prove first:**
  1. No writer has a list entry before its instance entry, at either release, reshard's copy
     included: the class writes both in one call (`write_obj_entries`).
  2. No index op is pending on the version, which the instance entry's absence should show.
  3. The bucket's stats do not count list entries.
  4. On Tentacle a raw omap removal is not in the reshard log, so a reshard under way can bring the
     entry back: that must be harmless, and the entry removable again. By reading, it is not harmless
     after C20's link: the entry is back below the new version, whose delete then answers 204 and
     removes nothing, where a first link at epoch 2 can go below it. The restored entry is lost the
     same way.
  5. The null version and the null delete marker, whose instance keys differ from a named one's. C20
     removes a null version's list entry only where the null version is listed elsewhere, and never
     calls a null dead: a write of one may be prepared on the plain entry, which a compare of the
     instance entry does not see. C20's link now compares the plain entry too, so a null could be
     judged as a named version is. Without that, a null write and the null's delete that both overlap
     the first write after the loss leave the new version undeletable in 18 of 1,200 random
     schedules, against 9 on main, where another version at the top is so in 380 (239 with C20).
  6. A write whose prepared entry a listing has expired and whose object lands after the look. No
     compare in the op sees it. Only a write that names an existing version id does it, and one that
     then links is listed again. By reading, only one that dies between its object and its link stays
     stored and unlisted, and before C20 that one stayed listed.
  7. The instance entry C20's link wrote for a dead 17th entry goes with its list entry.
- **Prior art:** `radosgw-admin bucket check orphan`, on Ceph's main since 2026-12-03
  ([ceph/ceph#67864](https://github.com/ceph/ceph/pull/67864)), removes such entries for an
  operator, and [ceph/ceph#73216](https://github.com/ceph/ceph/pull/73216), open, does it in the
  class. Read how each proves an entry orphaned.
- **Reuse:** C20's `versionDead`, `readTop` and `anyLive` (`internal/driver/olh_heal.go`), which tell
  a dead entry, with their limit of 16 objects looked for (`deadLooks`): one not looked for is not
  dead. Its link removes and restores entries in this op's way, before the class's call, whose own
  writes must stand.
- **Specs:** on both releases: C18's spec "deletes a version it cannot repair, off the list too, and
  every later version after it", after radosgw's delete and on a key that listed two versions;
  the delete of a version a PUT linked above a dead entry, the OLH entry there; C20's spec "never
  answers a conditional write refused while its version stays listed", which then answers 412 with
  nothing left;
  DeleteBucket after it; a PUT, a delete and a reshard at every step; an entry whose version is
  being linked is never removed.
- **s3-tests (PP-19):** none: no client can cause the state.
- **Exclusions and registry:** `docs/differences.md`, as radosgw removes no such entry; the rgw-go
  line of the registry entry.
- **Who else needs the removal:** V58, where a link is refused for the dead entry of the current version; V62, on a bucket
  never versioned; V59, for the null version's. Give it one function that each can call.
- **Depends on:** C18, C20, V42 and V45, merged. Not beside C28, V56, V57, V59, V62, V75 or WP-49. **PR:** one. **Brief:** about 35 lines.

### Task C22: a DELETE that leaves its version stored does not answer 204

**Part of V55** (the owner, 2026-12-25), whose section gives the order, the dependencies and what it is not beside.

Found by C18's reviews on 2026-12-22 (P4, R5), on the emulator, and numbered before C18 merged
(PP-12).

- **Layer:** driver and op. **Cluster:** yes, both releases.
- **Files:** `internal/driver/delete_versioned.go` (`removeVersionOnce`), `internal/op/deleteobject.go`, `internal/op/deleteobjects.go` and their
  specs; `docs/differences.md`.
- **Security boundary:** the answer of a client's delete. Adversarial review applies (PP-14).
- **Why:**
  - `DELETE versionId=null` of a null version whose version marker the clear took finds no entry
    (`getInstanceEntryBI`), so it answers NoSuchKey, which both ops answer as success, and the
    version stays stored. V55 keeps the marker where a PUT or a DELETE without a version meets a late listing repair, and
    puts back a lost one, so what is left to this task is the DELETE that comes before such a PUT or DELETE.
  - T-12's work on V76 ran that DELETE on 2026-12-25, on v19.2.7 and v20.2.4 alike, through a radosgw and through rgw-go.
    It takes no clear: a listing's repair lands over the marker, and the next DELETE of `null`, a radosgw's too, takes
    the entry with it (V55, "The marker is gone"). After one more PUT the key reads as that PUT, and every
    `DELETE versionId=null` answers 204 and removes nothing. DeleteObjects does the same by reading only: it takes the
    driver's NoSuchKey for success.
- **In V71, not here:** a DELETE that the driver refused because the version is still stored (`errKeptStored`), which
  DeleteObject answers 204.
- **Behaviour:**
  1. For `versionId=null` that finds no entry, the delete looks for the null version's instance
     entry behind the marker. If it is there, the delete removes the version or answers the
     retryable error, never 204. The look costs nothing to a delete that finds its version.
  2. DeleteObjects reports that error as the key's. A null version that is not there is still 204.
- **To settle first:**
  1. Which answer where it cannot be removed: SlowDown, as V71 gives past its rounds, unless a retry cannot help.
  2. How the null version is removed: the class finds it only behind the version marker, which it
     writes only with a link, so this takes a raw omap write behind the reshard guard, with C21's
     question about Tentacle's reshard log.
- **Specs:** on a cluster of each release: the lost null version, deleted for
  good or answered with the error, through DeleteObject and DeleteObjects, its marker taken by the clear and by a
  radosgw's DELETE after a listing's repair; an absent null version still 204; an ordinary lost race still 204.
- **s3-tests (PP-19):** none: the state needs steps held apart.
- **Exclusions and registry:** `docs/differences.md`, as radosgw answers 204 to both.
- **Depends on:** V55. C18, V42 and V43 are merged. V71 goes before, and changes the same ops. **PR:** one.
  **Brief:** about 25 lines.

### Task C23: lifecycle acts on a version linked before its index completion that C16 skips

Found by C16's second and third reviews (R2-2, R3-2) on 2026-12-22, and numbered before C16
merged (PP-12).

- **Layer:** driver. **Cluster:** yes, both releases.
- **Files:** `internal/driver/lc_actions.go`, `internal/driver/lc_same_write_test.go`,
  `docs/differences.md`.
- **Security boundary:** the pass that removes data. A wrong removal is final, so adversarial
  review applies (PP-14).
- **Why:** a radosgw gateway's versioned write whose completion a reshard refuses links first. The
  version's list entry then holds nothing of the write, or for a null version the values of the
  write before, under one pending op, until another link of the key lists the version again. C16
  acts on a named version in this state while its head carries that op's tag, since only the
  version's own link lists it. Two others it skips at every pass and logs, where radosgw expires
  them:
  - **a null version**, the key's first or one written again;
  - **a named version whose attrs were written since**, by PutObjectTagging for one. The attr write
    gave the head and the instance entry its own tag, so nothing carries the listed op's.
- **What stands in the way:**
  - For a null version, two states of a null write T in flight leave the same list entry, instance
    entry and head as one that linked, once T's completion has landed and its link has not:
    1. the first link of a key put before it had versions copies the plain entry, T's op on it, to
       the list at epoch 1 (`convert_plain_entry_to_versioned`);
    2. the link of a newer version copies the current null version's entry, T's op on it, to the
       list (`demote_current`), at the epoch the instance entry keeps until T links.
  - For the named version, the listed op's tag was the only proof that the head holds the write
    linked. An attr write and a later write of the version's data, as a system request naming its
    version id makes, both replace it.
- **Decisions to make first**, each with its proof or its counterexample:
  1. A null version's list entry that does not exist, at an epoch above 1, under one op the head
     carries, which state 1 cannot make: whether any relist of rgw-go's (`relistNull`) lists T
     early either.
  2. For a rewritten null version nothing on the index tells state 2 apart, so only a repair does:
     a pass writes the version's list entry again from its instance entry, by a link that is
     harmless to a write in flight, and acts at the next pass. What T's own link then does.
  3. For the named version, whether that repair serves it too, or whether its instance entry,
     completed by the head's tag at the listed epoch with no op pending, is proof enough: what a
     later write of the same version id leaves there before its own link.

  Early removal is worse than late: without a proof the version stays skipped.
- **Behaviour:** each of the two versions is acted on at the next pass, or at the one after a
  repair, by its own age. A write in flight, T in state 1 or 2 or a later write of a named version,
  is never removed, marked over or transitioned.
- **Specs, on a cluster of each release:**
  - the null shapes that "a version linked before its index completion" leaves turn to acted on;
  - its entry "its attrs written since" for the named version turns to acted on, for a removal and
    a transition, and "its instance entry of another write" stays as it is;
  - states 1 and 2, with T by radosgw's steps and by rgw-go, stopped before its link, keep T's data;
  - every spec of "keeps a write the listing did not show" passes unchanged.
- **s3-tests (PP-19):** none: the state needs a reshard that refuses a gateway's completion, which
  no client can time.
- **Depends on:** C16, V43, which lists null versions again, and V44, all merged. Not beside C28 or V28. **PR:** one. **Brief:** about 40
  lines.

### Task C24: a lock that times out and lands is released by the lifecycle put and the gc pass

**Part of C29** (the owner, 2026-12-25), whose section gives the order, the dependencies and what it is not beside.

Found by the review of the lifecycle worker's own shard lock fix on 2026-12-22, and numbered
before that fix merged (PP-12).

- **Layer:** driver. **Cluster:** yes, both releases.
- **Files:** `internal/driver/lc_shards.go`, `internal/driver/gc.go`, their specs,
  `docs/differences.md`.
- **Why:** with `rados_osd_op_timeout` set, which it is not by default, a lock can answer ETIMEDOUT
  and still land. The lifecycle worker now unlocks after a lock whose outcome it does not learn.
  Two other locks still return the error and leave the shard locked, by reading:
  - the lifecycle configuration put and delete (`guardLCModify`), for `rgw_lc_lock_max_time`, 90 s
    by default, where radosgw's `guard_lc_modify` unlocks;
  - the gc pass (`processShard`), for as long as the pass asked for, up to an hour by default.
- **radosgw's gc** leaves such a lock too: it returns on every lock error but EBUSY and unlocks only after its work
  ([rgw_gc.cc:572-579](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/driver/rados/rgw_gc.cc#L572-L579),
  [rgw_gc.cc:586-593](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/driver/rados/rgw_gc.cc#L586-L593)). rgw-go unlocks:
  a difference, and a registry entry, unreproduced.
- **Behaviour:** each of the two unlocks under its own cookie when the lock's outcome is unknown
  (`outcomeUnknown`), and not when the OSD refused the lock. The caller's error stays the lock's.
  The unlock is bounded as the one that ends the work is.
- **Take care:** the gc lock's cookie is empty, so the unlock must not release a lock that another
  pass of the same gateway holds on that shard.
- **Specs, on a cluster of each release,** the lock's answer replaced by T-12's wrapper: for each lock, one that lands and answers ETIMEDOUT leaves the shard
  free for the next try; EBUSY and EEXIST send no unlock; two gc passes of one gateway on a shard.

### Task C25: a write after a radosgw's first write to a key whose OLH entry was lost reads as written

Found by C20's build and its review on 2026-12-23, on the emulator and on main's code, and
numbered before C20 merged (PP-12). It loses the read of an acknowledged write, so it goes before
C26 and other new work.

- **Layer:** driver. **Cluster:** one driver integration spec, on both releases.
- **Files:** `internal/driver/olh.go` (`setOLH`), `internal/driver/olh_heal.go` (`aboveLost`) and
  their specs; `docs/differences.md`; `docs/ceph-upstream-bugs.md`.
- **Security boundary:** the link of every versioned write. Adversarial review applies (PP-14).
- **Why:** after a radosgw's failed clear the key has its OLH head, with its `olh.ver`, and no OLH
  entry. When a radosgw writes the key first, the class makes the entry again at epoch 2, below
  `olh.ver`. rgw-go's next link requires only that an entry is there, so it takes the class's next
  epoch, 3, and the replay passes it over: the PUT answers success and the key reads 404, or an
  older version. It took no race. On the emulator every state C20 covers but a delete marker's
  write did it, on both releases, and the write after it read as written.
- **Behaviour:** a named version's or named delete marker's link that leaves the entry at or below
  the `olh.ver` the attempt read, or behind a version the key lists, still leaves the key reading as
  the last write that answered success. A link whose epoch the caller gave is unchanged. A write to
  a key whose entry is not behind sends the ops it sends today.
- **To settle first:**
  1. How a link learns that the entry is behind without a read on every PUT. The replay already
     reads the entry's log, whose last epoch against the head's `olh.ver` shows it: the usual case is
     3 against 3. The log does not show an entry behind only a version the key lists.
  2. What is safe once the first link has landed: a second link of the same version above the
     others, as `aboveLost` picks it, or a compare in the first link's op, which then lands once.
  3. A radosgw whose first write is under way: its own replay, before and after rgw-go's link.
  4. A conditional write, whose check compares its own epoch with the others listed.
- **Prototype:** the review's, a second link at `aboveLost`'s epoch after one that landed, read as
  written in every state on the emulator, but failed six specs on each release, the op count of a
  whole key's PUT and four of lifecycle's among them; it is a direction, not the fix.
- **Specs:** on both releases: a radosgw's first write, then rgw-go's, ids sorting before and
  after, a data version and a delete marker; the radosgw's write stopped at every step; two rgw-go
  writers at once; the ops of a whole key's PUT, unchanged.
- **s3-tests (PP-19):** none: no client can cause the state.
- **Exclusions and registry:** the differences entry of C20 and the rgw-go line of the registry
  entry.
- **Depends on:** C20. **PR:** one. **Brief:** about 35 lines.

### Task C26: a key whose OLH entry was lost lists one latest version

Found by C20's build and its review on 2026-12-23, on the emulator and on main's code, and
numbered before C20 merged (PP-12).

- **Layer:** driver. **Cluster:** yes, both releases.
- **Files:** `internal/driver/olh_heal.go`, `internal/driver/olh.go` (`setOLH`) and their specs;
  `docs/differences.md`; `docs/ceph-upstream-bugs.md`.
- **Security boundary:** the link of every versioned write. Adversarial review applies (PP-14).
- **Why:** the class demotes the old current version only through the OLH entry. Once a clear has
  taken the entry, the next link leaves the old version flagged current beside the new one, and
  later writes do not correct it.
  - **A named version.** ListObjects lists the key twice, and ListObjectVersions shows two latest
    versions. After a delete marker the old version keeps its flag, so by reading the key still
    lists as an object.
  - **A null version or null delete marker** on a suspended bucket. Its link starts at epoch 2,
    which C20 left as it was. The key reads as written, but the older version, at epoch 3 or 4, is
    listed above it, and both are flagged current.
  - **A key that lost its OLH head as well**, which C20 does not reach (its third review, R3-3; the
    same on main). A key lists v2 and v1, its entry is gone, and either gateway deletes v2: the head
    goes too, and the key reads 404 with v1 stored. The next PUT reads as written, but is listed at
    epoch 2, below what is left of v2 at 3, and its delete returns the key to 404.
- **Behaviour:** after a write that finds no OLH entry, whether the key has its OLH head or not, and
  after the next write to a key already left so, one version is flagged current, it is listed first,
  and it is the one the key reads as. No version is lost, and none that was deleted comes back. The
  delete of the latest version leaves the key reading as the next one stored.
- **To settle first:**
  1. How the flag is cleared. The class has no call for it, and a link of the old version at its own
     epoch resets no flag at either release, so what is left is a raw write of its instance and list
     entries in the link's op, each compared as read. What Tentacle's reshard log misses of a raw
     write (C21's question).
  2. The null version's epoch. A null version linked above a lost null version makes the lost one
     current again once it is deleted: C18's prototype failed the spec "deletes the null
     version for good though a null write followed the loss", which stays as it is.
  3. Whether a key left so by an earlier write is corrected at the next write, or only listed right.
- **Specs:** on a cluster of each release: ListObjects and ListObjectVersions after a named version, a named
  delete marker, a null version and a null delete marker, over one and over two versions listed,
  then after the next write and after the delete of each; the same after the delete of the latest
  version took the OLH head; a radosgw writing at every step.
- **s3-tests (PP-19):** none: no client can cause the state.
- **Exclusions and registry:** the differences entry of C20 and the rgw-go line of the registry
  entry.
- **To settle with V73 and V74 in view:** both fail because a link or a promotion goes by a list whose order is not the
  order of the writes. Say what of each is left once this is in.
- **Depends on:** C20 and C25, merged. After C27, which loses more, and V75. Not beside V73 or V74. **PR:** one, or one for the named
  versions and one for the null ones. **Brief:** about 35 lines.

### Task C27: a write whose OLH entry a radosgw's clear takes before its replay reads as written

Found by C20's third review on 2026-12-23, on the emulator and on main's code, and numbered before
C20 merged (PP-12). It loses the read of an acknowledged write, so it goes before C26, as C25 does.

- **Layer:** driver. **Cluster:** yes, both releases.
- **Files:** `internal/driver/olh.go` (`finishOLHModification`), `internal/driver/olh_heal.go`
  (`healOLH`, `aboveLost`) and their specs; `docs/differences.md`; `docs/ceph-upstream-bugs.md`.
- **Security boundary:** the link of every versioned write. Adversarial review applies (PP-14).
- **Why:** a radosgw whose removal of the key's OLH head failed clears the key's OLH entry whatever
  was linked since. When that clear lands between a write's link and its replay, the link's log is
  gone with the entry, so the replay finds nothing and the write answers success. The OLH head still
  names what it named before, and the key reads 404 or an older version.
  - C18 repairs this only where the key lists the new version alone. With any other version listed,
    the null one included, nothing is repaired. The key lists others when a second write landed
    before the clear, or when an earlier clear left them.
  - In 4,000 random schedules of a PUT beside a second such clear, on the emulator, the key read 404
    after 267 PUTs that answered success before C20 and after 16 with it. With a null write beside
    them it was 16 and 10. In 24 of the 26 left the new version could not be deleted by its id either.
  - V49's guard does not reach it: it guards rgw-go's own clear, and this one is a radosgw's. With
    V49 merged as it stood on 2026-12-23 every schedule ended as it did without.
  - C25's second link has the same window, and a longer one: on a key whose entry is behind, a clear
    that lands before any of the 9 requests from the first link to the last replay, where a whole key
    has 3, leaves the key reading 404 after a write that answered success (C25's review, on clusters
    of both releases). Before C25 such a write was not read either.
  - The retry of a CompleteMultipartUpload that makes that second link (`showLinked`) has the window too, and
    there leaves less than before C25: after its link the entry is lost, a radosgw PUTs, and a radosgw
    deletes that version by id. Where the class finds nothing listed below the deleted version it logs an
    unlink, and the retry's replay takes it: the key read 404 with its versions listed in 14 of 24 runs on
    Tentacle, by the order of radosgw's random ids. Without the retry's replay it kept its older version.
- **Behaviour:** a named version's or named delete marker's write that answers success after its
  replay found the log gone leaves the key reading as that write, or as one that was linked after it.
  A version a delete removed in between is not linked again.
- **To settle first:**
  1. What proves that the writer's own version is still the one to link. `healOLH` decides for any
     request, from the index and the head alone. The writer knows more: its version, its op tag,
     whose attr is still on the head, and that its link landed.
  2. Whether C25's second link above a link that landed is the same op. If it is, the two are one task.
  3. A third clear, after the second link.
- **Specs:** on a cluster of each release, the clear held between the link and the replay: over one version, over
  two, over a null version, after an earlier loss, before each request of C25's second link, for a delete marker and for a completion under a
  condition; a delete of the new version, and another write, between the clear and the replay; the same
  for the second link of a completion's retry, with a radosgw's PUT and its delete by id of that version
  between the clear and the replay; the ops of a write nothing races, unchanged.
- **s3-tests (PP-19):** none: no client can cause the state.
- **Exclusions and registry:** the differences entries of C18 and C20, and the rgw-go line of the
  registry entry of radosgw's clear.
- **C25 does not do it:** its second link ends at a key without an OLH entry (`liftLink`,
  `internal/driver/olh_behind.go`).
- **Depends on:** C20, C25 and V49, merged; V75, which acts at the same point, a replay that finds its log gone
  (`replayAndCheck`, `internal/driver/olh.go`). Not beside C26, C28, V72, V73 or V74.
  **PR:** one. **Brief:** about 35 lines.

### Task C28: lifecycle leaves a key alone whose index entries contradict each other

Found on 2026-12-25 by a comparison of rgw-go with the fixes Ceph has merged, and numbered here (PP-12).

- **Layer:** lifecycle and driver. **Cluster:** yes, both releases.
- **Files:** `Lister.Page` (`internal/lifecycle/decide.go`), the walk of a versions listing (`rule`,
  `lcStates`, `lcVersionPager`, `internal/driver/lc_bucket.go`), their specs; `docs/differences.md`;
  `docs/ceph-upstream-bugs.md`.
- **Security boundary:** no request reaches it. It decides removals, so it gets adversarial review.
- **What the fix does,** [ceph/ceph#68481](https://github.com/ceph/ceph/pull/68481), on main since
  2026-12-17. A key's versions are listed newest first, and the first must be the current one. The lister
  skips every version of a key whose first entry is not current, and the rest of a key at its second current
  entry, and warns
  ([rgw_lc.cc:1955-2003](https://github.com/ceph/ceph/blob/95c0b26c378635df3fa308071382a73335e4fd2c/src/rgw/rgw_lc.cc#L1955-L2003),
  [rgw_lc.cc:2017-2063](https://github.com/ceph/ceph/blob/95c0b26c378635df3fa308071382a73335e4fd2c/src/rgw/rgw_lc.cc#L2017-L2063)).
  The versions queued before the second current entry are dropped, and so are those of a key whose listing
  stopped halfway. A key is acted on every 1000 versions, so a contradiction found after that comes too late
  for the ones before
  ([rgw_lc.cc:2431-2506](https://github.com/ceph/ceph/blob/95c0b26c378635df3fa308071382a73335e4fd2c/src/rgw/rgw_lc.cc#L2431-L2506)).
- **Why:** a version listed above the current one may be a client's newest write. Lifecycle takes it for
  noncurrent and removes it for good. [#75991](https://tracker.ceph.com/issues/75991) is about data lost so.
  rgw-go's `stillNoncurrent` keeps the first such version, not the second.
- **Decision:** the fix, on both releases. Reason: the owner's rule (design spec §8). A version kept too
  long costs space, and one removed too early is gone.
- **What an operator meets.** The versions of such a key are neither expired nor moved until its index is
  mended. The log names the first ten keys of a rule's pass and gives the count at its end.
- **Behaviour:**
  1. On a bucket that was ever versioned, no action of any rule runs on a key whose first listed entry is
     not current, or that has a second current entry: expiration, noncurrent expiration, delete markers and
     transitions.
  2. A key is judged once its last version is listed, across pages, or at 1000 versions, whichever comes
     first. A pass that stops halfway through a key, for its time, an error or a lost claim, does nothing to
     the part it holds.
  3. The first entry is the listing's own, before the walk takes out entries it has seen already. A key
     whose current entry is taken out so is no contradiction.
  4. Memory stays bounded by a page and those 1000 versions. A bucket without contradictions costs no
     operation more.
  5. The checks made before each removal (`orderHolds`) stay. The abort of old uploads is untouched.
- **Seams:** the lister hands out a key's versions together, where it hands out single entries today.
- **Specs,** for the lister, without a store: Ceph's own cases of `src/test/rgw/test_rgw_lc.cc` carried
  over, among them a key across a page's end, a second current entry on the next page, a listing that ends
  early, and a bucket never versioned. On a cluster of each release: index entries written so that one key
  reads noncurrent, noncurrent, current and another current, current, beside a sound key, under each rule.
  The two keep every version, and the sound one is expired.

  Deliberate breaks: a key judged at its page's end; the versions before the second current entry acted on;
  the first entry read after some are taken out; the part of a cut listing acted on.
- **s3-tests (PP-19):** none: no S3 request makes such entries.
- **Exclusions and registry:** `docs/differences.md`, "Lifecycle removes an object only as it was listed",
  gains the rule. The registry gains an entry for the defect, with #75991 and its fix.
- **Depends on:** C26, which changes which version of a key is listed as current. **Not
  beside:** C21, C23, C27 and C29, which change the same walk or worker. **PR:** one. **Brief:** about 30
  lines.

### Task C29: the background workers get past what a dead worker or a removed pool left

**With C24** (the owner, 2026-12-25), in C29's two pull requests: the gc pass with C24's gc lock, then the
lifecycle worker with C24's lock of a configuration put or delete. Each keeps its own specs and deliberate breaks.
One that review stops leaves the branch and becomes a task of its own before the merge.

Found on 2026-12-25 by a comparison of rgw-go with the fixes Ceph has merged, and numbered here (PP-12). Two
pull requests: the gc pass first, since the space it leaves grows without bound.

- **Layer:** driver. **Cluster:** yes, both releases.
- **Files:** `freeEntries` (`internal/driver/gc.go`); `expiredSession`, `nextStart`, `alreadyRunToday` and
  the shard's `lock` (`internal/driver/lc_worker.go`); their specs; `docs/differences.md`;
  `docs/ceph-upstream-bugs.md`.
- **Security boundary:** no.
- **What the fixes do:**
  - The gc skips a chain object whose pool does not exist, and the entry goes
    ([rgw_gc.cc:588-602](https://github.com/ceph/ceph/blob/73535b105de850f2b9b728e1c54fda113b37fafb/src/rgw/driver/rados/rgw_gc.cc#L588-L602)).
    In v21.1.1 and later.
  - Outside debug mode a bucket's claim has lapsed when it was made before the present pass began, where the
    floors wait two days
    ([rgw_lc.cc:2108-2120](https://github.com/ceph/ceph/blob/541d13a6305bac9255348eeeef61d0c5096bf5bf/src/rgw/rgw_lc.cc#L2108-L2120)).
  - A worker tries a busy shard 50 times, at least for `rgw_lc_lock_max_time`, where the floors try five
    times in about a second
    ([rgw_lc.cc:2384-2392](https://github.com/ceph/ceph/blob/937ac626afd3bf443edf96aa177854e8eb291af5/src/rgw/rgw_lc.cc#L2384-L2392)).
  - Under `rgw_lc_debug_interval` all workers count the same intervals, from the epoch
    ([rgw_lc.cc:2253-2258](https://github.com/ceph/ceph/blob/e2b43be0f9f4aa2e2e1a14c73353cbee2cecf6ff/src/rgw/rgw_lc.cc#L2253-L2258),
    [rgw_lc.cc:2645-2652](https://github.com/ceph/ceph/blob/e2b43be0f9f4aa2e2e1a14c73353cbee2cecf6ff/src/rgw/rgw_lc.cc#L2645-L2652)).
    The last three are in v21.0.0 and later.
- **Why:** once a data pool is removed, a converted gc shard with an entry of it never gets past that entry,
  and everything behind it stays stored. A bucket whose lifecycle worker died is not expired for two days,
  and one whose shard was busy for a second is skipped in that pass.
- **Decision:** all four, on both releases. Reason: the owner's rule (design spec §8).
- **Behaviour:**
  1. An object whose pool does not exist, or that names none, is skipped with an error in the log, and the
     entry goes when the rest of its chain is done. Any other failure to open a pool still stops a converted
     shard.
  2. A claim older than this worker's pass is taken over. The rgw-go worker that made it, if it lives, finds
     at its next page that the claim is no longer its own and stops, as today. A radosgw does not look, so
     both may work on the bucket until it is done; rgw-go checks each removal on its own.
  3. The shard is tried for as long as the fix tries it, before a claim and for the result. A worker told to
     stop gives up at once, or within the bound that shutdown sets today.
  4. The debug intervals are counted from the epoch, for the next start and for whether a bucket ran
     already.
- **Seams:** the claim's test takes the start of the worker's pass.
- **Specs,** for the clock's functions, without a store. On a cluster of each release: a removed pool, with
  an entry before and one behind it on a converted shard; a claim left by a stopped worker, taken in the
  next pass; a shard held for some seconds; a stop during the wait.

  Deliberate breaks: every pool error skipped; the entry kept after its pool is gone; a claim of this very
  pass taken over; a stop that waits out the tries.
- **s3-tests (PP-19):** none: no request reaches either worker.
- **Exclusions and registry:** `docs/differences.md`, the entry on the lifecycle worker's shard protocol,
  gains the claim's age and the longer wait. The registry's "radosgw's gc stalls a converted shard behind an
  entry it cannot free" and the entry that describes 541d13a6305: their rgw-go lines.
- **Depends on:** nothing. **Not beside:** C28.
  **PR:** two. **Brief:** about 25 lines.

### Task C30: a noncurrent version whose head read fails while lifecycle expires it is not left stored and unlisted

Found on 2026-12-25 by the adversarial review of T-12's owner rows for the driver (its F5), and numbered here before
that pull request merged (PP-12).

- **Layer:** driver. **Cluster:** yes, both releases.
- **Files:** the replay of a key's log (`applyOLHLog`, `internal/driver/olh_head.go`); lifecycle's removal
  (`removeVersion`, `internal/driver/lc_actions.go`); the record of unlisted versions and its readers
  (`internal/driver/unlisted.go`); their specs; `docs/differences.md`; `docs/ceph-upstream-bugs.md`.
- **Security boundary:** no request reaches lifecycle's side of it. It removes data for good, so adversarial review
  applies all the same.
- **Why.** Run on both releases, with one read refused by EIO:
  1. A key is written before its bucket has versions, then once more with versioning enabled, so its null version is
     noncurrent. A NoncurrentVersionExpiration rule falls due.
  2. The pass unlinks the null version. That takes its list entry and logs its removal in the key's OLH log.
  3. The replay reads the head of the version it is to remove, and that one read fails. The replay stops before its
     head op, the pass logs "lifecycle could not remove an expired version", and the removal stays in the log.
  4. The version is stored and answers a GET with `versionId=null`, and no listing shows it. Lifecycle finds versions
     by the listing, so no later pass takes it: three did not, up to four hours on.
  - It is not the null version alone, as the review had it. A named noncurrent version, the only one due of its key, is
    left in the same way when the read of its own head fails.
  - With two versions of a key due, the second one's replay carries out the first one's removal too. Only the last
    removal of a key in a pass is left.
  - A client's DELETE of the version, whose replay meets the same failed read, leaves the same state. It is answered
    500, and sent again it removes the version.
  - What ends it: a read of the key without a version id while the unlink's pending attr is young
    (`rgw_olh_pending_timeout_sec`, an hour), since that replays the log; later a write of the key or a delete of any
    version of it, but no read; and a purge of the bucket. The purge is the reviewer's run, the rest were run here.
  - So a client that deletes the versions it sees frees the bucket too, where lifecycle left the version. Where a
    DELETE left it and it was the key's only one, the listing is empty and an S3 delete of the bucket answers 409
    BucketNotEmpty, with a line in the log, until the DELETE is sent again.
  - By source radosgw does the same: its replay ends at a removal that fails
    ([rgw_rados.cc:8530-8541](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/driver/rados/rgw_rados.cc#L8530-L8541),
    [rgw_rados.cc:9275-9287](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/driver/rados/rgw_rados.cc#L9275-L9287)),
    and its lifecycle finds versions by the listing too
    ([rgw_lc.cc:365-380](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_lc.cc#L365-L380),
    [rgw_lc.cc:365-380](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_lc.cc#L365-L380)). Not run.
- **Behaviour:**
  1. A removal that lifecycle unlinked and whose replay failed is carried out by a later pass, with no request of the
     key: at the latest by the first one after the record of the version has settled (512 s).
  2. The same holds for the removal of a DELETE that was answered 500 and never sent again, once the bucket has a
     lifecycle rule or is being deleted.
  3. The version is removed, not listed again. Only what makes a replay keep one keeps it: a lock no delete passes, a
     write tag that is no longer the one its removal was held to, null data written since.
  4. A gateway that dies between the unlink and its replay is no part of this: nothing is written that could tell a
     later pass. `docs/differences.md` says so today and goes on saying so.
  5. A removal that succeeds costs no RADOS operation more.
- **Decision to make first:** whether the replay that fails records the version, as it records one it refuses, or the
  pass tries the replay again and records only what still fails. The record's reader replays the log before it lists
  anything (`settleLogged`), so it may need no change; the task shows that on a cluster before it builds on it. The
  record is one write more on a cluster that is failing, and it can fail too.
- **Specs,** on a cluster of each release, with `cephtap`'s EIO on the reads of the version's head, one spec a read:
  - the null version and a named one, each the only one due: gone after the pass that follows the settle, with no
    request between;
  - both due in one pass, the failed read the last removal's, and the first one's;
  - a DELETE answered 500 and not sent again;
  - EIO at every read of the head in the first pass and in the next one, then none: gone;
  - an object lock put on the version after its unlink, and a null write that lands between the passes: the data stays,
    and the version is listed again;
  - an S3 delete of the bucket whose one version such a DELETE left: 409 while the version is stored, and success once
    the later pass, or the bucket delete's own reading of the record, has taken it;
  - the operations of a removal that meets no failure: as many as before.

  Deliberate breaks: the record left out; the version listed again in place of removed; a removal carried out over
  null data written since; the record kept once the version is gone.
- **s3-tests (PP-19):** none: no S3 request makes a read fail.
- **Exclusions and registry:** `docs/differences.md`, "Lifecycle and a bucket delete list again a version a replay left
  unlisted", gains the case. The registry gains radosgw's own form once it has been run, or as unreproduced.
- **PR:** one. **Brief:** about 25 lines.

## Order

The owner asked for lifecycle early, so C6, C9 and C10a sit in the earliest waves their
dependencies allow; none of them waits on versioning.

| Wave | Tasks, in parallel | Waits for |
|---|---|---|
| 1 | C1 (a), C3 | nothing |
| 2 | C1 (b), C4 | C1 (a); S1 and C3 for C4 |
| 3 | C2, C5 | C1 and L1 (c) for C2; C3, C4 and S2 for C5 |
| 4 | C6 (a), C6 (b), C7, C9 | C1 and C5 |
| 5 | C10a (a), then C10a (b) | C9, C2, L1 (c) |
| 6 | C10b (a), then (b) | C10a, V6, V8a, V8c and V9 (V's wave 8; V9 is in V's wave 5) |
| 7 | C11; C8 | C10a, V7a, V9, WP-11 and L5a for C11, and C10b for versioned transitions; C2, C6, L5b and WP-13 for C8 (L's wave 6) |
| 8, one at a time | C12 (a), (b), (c); C13 (a), (b), (c) | each PR's own dependencies; T-2 |
| after C8 | C14, C15 | C8 |
| next, ahead of every other lifecycle task | C17 | C13's uncached recheck merged. It loses acknowledged data with no fault and no stall |
| sweep | C18 | C17, whose warning names the state |
| with V52 | C19 | C17, merged, and V52, whose part it is |
| sweep | C20 | C18 |
| sweep | C21 with V58 | C18 |
| with V55 | C22 | V55, whose part it is, and V71 before it; it takes C21's answer on Tentacle's reshard log |
| sweep | C16 | C17, which changes the same file; C10b and C11 are on main. It merges apart from V27 and V28, which change it too |
| sweep | C23 | C16, V43 and V44 |
| sweep | C29 with C24 | nothing open |
| sweep, ahead of C26 and other new work | C25 | C20. It loses the read of an acknowledged write |
| sweep, beside C25 but not at once | C27 | C20, V49 and V75. It loses the read of an acknowledged write too |
| sweep | C26 | C25, which changes the same link, and V75 and C27, which lose more |

- C12 and C13 are this unit's cluster tasks. They run one at a time with every other unit's
  cluster tasks, and C12's recordings land one at a time through the controller. C12 (b) can
  run as soon as C6 and C8 are in.
- From wave 5 an rgw-go-only zone runs lifecycle on unversioned buckets, and a mixed zone
  leaves the rest to radosgw's worker (C-D16).
- The critical path is C3, C4, C5, C9, C10a, then C10b once V8c is in, C11, and C12
  (c) and C13 (c).

## Defects

The research report's defect table, the rows this unit owns, carried with class and status,
and two defects found while drafting (LL-11, LL-12). Every new entry starts unreproduced,
derived from the source at both tags; C13 budgets the reproductions (PP-11).

| Id | Defect | Releases | Class | Status | rgw-go's choice | Task |
|---|---|---|---|---|---|---|
| LL-1 | A current delete marker at the end of a 1000-entry listing page is removed although older versions follow on the next page, and the newest of them becomes current again ([rgw_lc.cc:434-443](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_lc.cc#L434-L443)). | v19.2.6; fixed in v20.2.4 (tracker #73539, commit 874d2403f5e), no squid backport | data corruption | unreproduced; prior art upstream, nothing to file | C-D6: v20.2.4's rule on both. Exclusion for Squid. | C2 |
| LL-2 | Current expiration on a versioning-suspended bucket deletes the current version permanently, and an older version may resurface; S3 writes a null delete marker ([rgw_lc.cc:1116-1207](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_lc.cc#L1116-L1207), [rgw_lc.cc:1136-1227](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_lc.cc#L1136-L1227)). | both | data corruption | unreproduced; filed once reproduced | C-D2: the null marker. Exclusion. | C2 |
| LL-3 | Current expiration never checks object lock, so a permanent removal deletes a retained or held object: on a bucket whose flags carry lock without `BUCKET_VERSIONED`, which a `bucket.instance` metadata put can write, and under LL-2. | both | data corruption | unreproduced | C-D3: the lock predicate on every permanent removal. Exclusion. | C2, C10a, C10b |
| LL-6 | `x-amz-expiration` reports a NoncurrentVersionExpiration rule for a current object, with that rule's date read from the current Expiration ([rgw_lc.cc:2913-2928](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_lc.cc#L2913-L2928), in [rgw_lc.cc:2817-2952](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_lc.cc#L2817-L2952); v19.2.7 takes the current Expiration only, [rgw_lc.cc:2850-2864](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_lc.cc#L2850-L2864)). | v20.2.4 (and v19.2.6); fixed in v19.2.7 (squid 4dac1850993, tracker #77564); tentacle 30daa120099, in no tag | S3-correctness | unreproduced | C-D7: the fixed form, v19.2.7's. Exclusion for Tentacle (P5). | C2 |
| LL-7 | v19.2.6 stores a lifecycle configuration on an indexless bucket, which the worker cannot list; v20.2.4 answers 405. | v19.2.6 | S3-correctness | unreproduced | C-D8: the 405 on both. Exclusion for Squid. | C6 |
| LL-9 | PutBucketLifecycle's attr write is one objv-guarded attempt, so a racing bucket write fails it with 409 ([rgw_lc.cc:2636-2666](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_lc.cc#L2636-L2666), [rgw_lc.cc:2703-2733](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_lc.cc#L2703-L2733)). | both | cosmetic | unreproduced | C-D9: retried, re-authorized. Exclusion. | C6 |
| LL-10 | PutBucketLifecycle compares 16 bytes of the decoded Content-MD5 whatever its length, reading past a short value ([rgw_op.cc:5933-6028](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_op.cc#L5933-L6028), [rgw_op.cc:6592-6695](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_op.cc#L6592-L6695)). | both | cosmetic: BadDigest either way | unreproduced | C-D10. No exclusion. | C6 |
| LL-11 | Current expiration on a versioning-enabled bucket writes a delete marker over a version written after its listing: `unmod_since` reaches `bucket_link_olh`, which applies it only to an instance entry that already exists, and a new marker's does not ([rgw_rados.cc:5900](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/driver/rados/rgw_rados.cc#L5900), [rgw_rados.cc:6512](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/driver/rados/rgw_rados.cc#L6512); [cls_rgw.cc:1690-1701](https://github.com/ceph/ceph/blob/v19.2.7/src/cls/rgw/cls_rgw.cc#L1690-L1701), [cls_rgw.cc:1831-1842](https://github.com/ceph/ceph/blob/v20.2.4/src/cls/rgw/cls_rgw.cc#L1831-L1842)). A noncurrent rule may then delete the newer version. | both | data corruption | unreproduced; prior art not yet searched | C-D13: re-read, then the listed entry's conditions. Exclusion. | C10b |
| LL-12 | Noncurrent expiration removes a null version that a PUT on a suspended bucket rewrote as current after the listing: the worker passes only `unmod_since`, which the instance path never checks; it checks only If-Match, size and last-modified conditions, which the worker does not set ([rgw_rados.cc:5833-5968](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/driver/rados/rgw_rados.cc#L5833-L5968), [rgw_lc.cc:608-679](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_lc.cc#L608-L679)). | both | data corruption | unreproduced; prior art not yet searched | C-D13: re-read, then `Expect`. Exclusion. | C10b |

Reproduced as radosgw does, with no difference and no entry: the attr kept when
`guard_lc_modify` then fails to lock; an lc entry left processing for two days after a failed
re-lock; the day boundary in local time.

Existing registry entries this unit meets:
- "radosgw faults on a zero rgw_gc_max_objs, rgw_lc_max_objs or rgw_usage_max_shards"
  (#80991): phase 1's `floorShards` handles it.
- "radosgw's from_base64 reads before an all-'=' input" (security): PutBucketLifecycle's
  Content-MD5 is a caller; rgw-go answers BadDigest through its own decoder.
- "radosgw ignores a payload-hash mismatch on bodies read by read_all_input" (security): the
  body goes through `ReadParamBody`.
- "Squid's DeleteObjectTagging stamps the object with the epoch plus one nanosecond": a Squid
  radosgw's stamped object expires as decades old under rgw-go's worker too, since it is the
  stored mtime.
- "Squid labels a copy to another storage class with its source's class": the worker reads
  the index entry's class; rgw-go's copies are labelled right.
- "A multipart completion whose meta object outlives its head write..." (#80896): the abort
  goes through rgw-go's `Abort`, which leaves a completed upload's parts alone.
