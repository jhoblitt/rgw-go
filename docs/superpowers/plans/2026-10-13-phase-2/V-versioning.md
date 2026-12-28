# Phase 2 unit V: versioning

Threat model: a client adversary at the spec's security boundaries this unit touches, the
client-facing parsers (the versioning document, `versionId`, the version markers, `x-amz-mfa`,
DeleteObjects' keys) and MFA delete, which is authorization; honest failures everywhere else,
above all the OLH protocol's racing writers from both gateways, crashes mid-protocol and
reshards. Nothing here defends against a malicious RADOS client.

Source: `research/research-versioning.md` (the report), researched at v19.2.6 and v20.2.4. This
file's citations are retargeted to v19.2.7 (unit F). Section numbers (§2.3 and so on) are the report's. Where
this file departs from the report, the drafting notes says why.

## Scope

Spec §9, phase 2: "Versioning with the OLH protocol, ListObjectVersions, … MFA." In the
report's §1 terms:

- `PUT` and `GET /{bucket}?versioning`: PutBucketVersioning (`Status`, `MfaDelete`) and
  GetBucketVersioning. Both routes exist and answer 501 today.
- `GET /{bucket}?versions`: ListObjectVersions with `key-marker`, `version-id-marker`, `prefix`,
  `delimiter`, `max-keys`, `encoding-type` and `allow-unordered`, plus the `list-type=2&versions`
  form phase 1 renders.
- Object ops on a versioned bucket and any op naming `?versionId=`: PutObject, CopyObject (source
  version and a new destination version), CompleteMultipartUpload, DeleteObject (a delete marker
  or one version), DeleteObjects, GET and HEAD, GetObjectAttributes, the object ACL and tagging
  ops on a version, the `null` version and suspended-bucket writes. UploadPartCopy's source
  `?versionId=` resolves through the versioned read.
- MFA delete: `x-amz-mfa` verified through cls_otp, `MfaDelete` on PutBucketVersioning, and the
  refusals of DeleteObject and DeleteObjects.
- Admin: `DELETE /admin/bucket?object` and the purging bucket and user removals on a bucket whose
  versioning was ever enabled.

Not this unit: object lock and lifecycle (L, C), which consume the seams below; POST object (B),
which writes through V11's seam; checksums and the otp metadata section (WP); the s3-tests
selection port and include list (T); multisite, Swift versioning and the `bi_*` repair tooling
(excluded).

## Decisions

The index's rulings (D-ids) and this unit's own (VD-ids). Pending-owner items are written to
their default.

| Id | Decision | Reason | Tasks |
|---|---|---|---|
| D1 | A conditional write to a versioned bucket (PutObject, CopyObject, CompleteMultipartUpload, a conditional delete marker) commits only if its condition held when its link landed. Each attempt evaluates the condition on the OLH head it reads and guards its init op with `cmpxattr(olh.info, EQ, <bytes read, or empty>)`. While other writers' pending attrs remain it also guards init with `obj_check_attrs_prefix(user.rgw.olh.pending., fail if exists)`, which serializes rgw-go's conditional writers, and backs off up to VD-4's bound; past the bound it proceeds without that check. After its link the writer lists the key's versions and voids the write (its instance unlinked, 412) when another version or marker took an epoch between the `olh.ver` it read and its own, or when the version an If-Match matched is gone. That post-link check carries the guarantee; two racing conditional writers may both answer 412. Unconditional writes keep radosgw's guards exactly. | radosgw's check-then-act lets two `If-None-Match: *` writers both win (§2.9, defect 4). The init guard alone misses a writer that skips it (review F1), and a pending attr no writer will remove, which radosgw's own noncurrent-version transition leaves (review N2), must not refuse conditional writes. The state written is radosgw's. | V4, V5c, V7a, V7b, V8a |
| D2 | GET or HEAD naming a delete marker's own version id answers 405 MethodNotAllowed with `x-amz-delete-marker: true`. | S3's answer; one `bi_get` on that 404 path only (defect 6). | V6, V14a |
| D3 | `versionId` on PutObject, on CopyObject's destination and on CompleteMultipartUpload is ignored. | S3 has no such parameter; removes the registry's null-instance anomaly (defect 9). | V11 |
| D4 | CopyObject sends `x-amz-version-id` and `x-amz-copy-source-version-id`. `x-amz-version-id: null` is sent where the bucket is versioned and the instance empty, never on a never-versioned bucket. | S3's headers (defects 5, 8). | V11, V14a |
| D5 | A versioned write awaits its index ADD completion before its link. Unversioned writes keep the unawaited completion. | rgw-go's completions run unordered (`docs/cgo-limitations.md:320-345`); a link that reaches the shard first corrupts the version (§2.3). The round trip is measured in the gateway comparison before any per-shard queue. | V5a, V7a |
| D6 | The 404 of a GET or HEAD whose current version is a delete marker carries `x-amz-delete-marker: true` on Squid too. | Tentacle feature level, and S3 sends it (defect 7). | V14a |
| D7 | The `list-type=2&versions` document stays as phase 1 renders it. | No S3 client sends it; the registry explains it. | V14b |
| D8 | `docs/differences.md`'s two `bi_*` sentences are amended: `bi_get` is in scope for one version's index entry, on the versioned delete and on D2's 404: one read for a named instance, and up to three for `null` (the plain key, then the null delete marker's key, then the null data key, in the class's `read_key_entry` order). `bi_put`, `bi_list` and the repair paths stay out. rgw-rs is told. | The S3 versioned delete needs it at both floors (§2.4), and a converted key's `null` lies behind its version marker (review F4). | V5a, V8a |
| D9 | No upstream u64-mode cmpxattr request now; the C API's missing mode is a `docs/cgo-limitations.md` entry. | VD-1's guard is correct and compatible. | V4 |
| P2 | (the owner, 2026-10-13) The admin object removal and the purges ignore object lock, as radosgw does, with an exclusion. | Rook's bucket deletion relies on the purge; refusing strands lock buckets. | V8b, V12b |
| P3 | (the owner, 2026-10-13) V5b gets a Fable review after its task review, and V5c, split from it for size and carrying D1's races, shares that review; the other OLH tasks get the standard Opus review. | A wrong OLH step corrupts state both gateways share, and V5b and V5c hold the races. | V5b, V5c |
| VD-1 | `apply_olh_log`'s head op is guarded by `cmpxattr(olh.ver, EQ, <bytes read>)` in string mode, not radosgw's numeric GTE. An apply that fails it re-reads the head and the log and applies again, up to a bound; past the bound ECANCELED is success by the protocol, with the pending attrs left for the next reader, the writer's own included (V5b B2). | The librados C API compares xattrs in string mode only ([librados_c.cc:3667-3683](https://github.com/ceph/ceph/blob/v19.2.7/src/librados/librados_c.cc#L3667-L3683)); a string GTE puts "9" above "10". The state written is radosgw's (§2.9) but in one window: when another writer has applied a link at an epoch two links share, a retry from the fresh `olh.ver` keeps the version the class made current, where radosgw's pass writes the link logged last (`docs/ceph-upstream-bugs.md`, "radosgw's apply_olh_log applies a same-epoch link the class did not make current", which V4 adds). The retry keeps the progress GTE keeps (review F5). | V4, V5b |
| VD-2 | Tentacle's condition evaluation, against the current version followed through the OLH, on both releases, for versioned writes and deletes. | Owner decision 1 and PP-3; v19.2.7 already evaluates this way (ce98cebb815), so only v19.2.6, below the floor, differed (defect 3). | V7a, V8a |
| VD-3 | A conditional write whose link-time evaluation fails answers 412 and removes the instance it wrote, through the unversioned delete on the instance key. | Otherwise the instance entry and head stay as an invisible version holding quota. | V5c, V7a |
| VD-4 | A conditional attempt that meets other writers' pending attrs runs `updateOLH` and backs off with jitter, up to a bound the task names as a constant; past it the attempt proceeds without the pending-attr check (D1). Every attempt, conditional or not, keeps radosgw's 100 tries and EIO. | D1's pending-attr guard waits on every in-flight writer, which radosgw's tight loop would exhaust in milliseconds. A pending attr with no log entry, left by a writer that died between its init and its link or by radosgw's own link at an old epoch (review N2), stays until `rgw_olh_pending_timeout_sec` expires it, so the wait must end on its own. | V5c |
| VD-5 | A link or unlink that definitely failed (a class or guard answer) removes the instance the write made, as VD-3 does. An unknown outcome, such as a timeout, never removes anything. | No orphaned instance entry (Review Focus 2); removing after a link that did land would leave a list entry with no head. | V5b |
| VD-6 | S3 writes and deletes on an object-lock bucket stay 501 until L5b and L4 lift them. | Between this unit and L, a version under retention could be deleted, or written without its default retention. The driver serves every bucket, since lifecycle and the admin paths reach it with their own checks; the S3 ops hold the refusal. | V11, V12a |
| VD-7 | `x-amz-mfa` is verified once per request in PostAuthInit, whether or not the op needs it, and never fails the request itself. | radosgw's order (§2.8): the code is consumed the same way from either gateway. | V13d |
| VD-8 | DeleteObjects groups keys by name and skips the OLH update for all but the last of each name. When that last delete fails or finds its version gone, the skipped updates still run (V17). | radosgw's op count, and the same final state (§2.4); the floors leave the updates pending, which Ceph main fixed. | V8a, V12a, V17 |
| VD-9 | The emulator stays Squid's class (no class-side reshard guard, no reshard log), as today. | The guard is the gateway's on both floors (§2.10). | V3a, V3b |
| VD-10 | The OLH and `bi_get` method names live in V1's own files; `internal/cls/rgw/const.go` is not edited. | `ops_mp.go`'s pattern; no hot file. | V1 |
| VD-11 | A read whose follow runs the update for a pending modification resolves the current version again from the head as the update left it, where radosgw's `follow_olh` answers the version current before the update; V6 records it as an exclusion. | The correct S3 answer; the second read writes nothing. radosgw's stale answer is a 404 NoSuchKey while the previous version is current, when the update replays the deletion of the current version (`docs/ceph-upstream-bugs.md`, "radosgw's follow_olh answers the version that was current before the replay it runs", which V4 adds). | V6 |
| VD-12 | `setOLH` retries init's ENOENT on a head its read found, the OLH head removed between that read and its init, from a fresh read within its 100 attempts, where radosgw's `set_olh` returns it ([rgw_rados.cc:8699-8706](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/driver/rados/rgw_rados.cc#L8699-L8706), [rgw_rados.cc:9445-9452](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/driver/rados/rgw_rados.cc#L9445-L9452)); V5b records it as an exclusion. | The correct S3 answer: the version's own write went right, and a fresh read finds no head and creates it (`docs/ceph-upstream-bugs.md`, "radosgw's versioned write fails when the key's OLH head goes between its read and its init", which V4 adds). | V5b |
| VD-13 | `updateOLH` was to read the pending log from the head's `olh.ver`, where radosgw's `update_olh` starts at marker 0 ([rgw_rados.cc:8651](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/driver/rados/rgw_rados.cc#L8651), [rgw_rados.cc:9397](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/driver/rados/rgw_rados.cc#L9397)). | Not built: it reads from marker 0 as radosgw does (`replayPass`, `internal/driver/olh.go`), since the class logs a link that names the OLH entry's own epoch at or below `olh.ver`, and starts a cleared name's entry again at epoch 2. So a removal whose trim failed is met again, and can take a later null write's data: V68. | V5b, V68 |

## Seams

**Consumed**

- S1: the rgw method table. V3a edits handlers already in `cls_rgw.go`; V3b fills
  `cls_rgw_olh.go`, the empty table S1 creates, with the write flag per method.
- S2: the versioning route-set file and the `op.Env` slot `MFA MFAVerifier`, with the interface
  in `internal/op/mfa.go`. V10 binds its two routes there; V13c implements the interface.

  ```go
  type MFAVerifier interface {
      VerifyMFA(ctx context.Context, user *meta.UserInfo, serial, pin string) (bool, error)
  }
  ```

- WP-16: `internal/cls/otp` with `OTPInfo`, `OTPCheck`, the result constants and
  `OTPObject(uid meta.UserID) string`. WP-17: `OTPClassAt(now func() time.Time) ClassFunc`,
  with `OTPClass()` as `OTPClassAt(time.Now)`, assembled with
  `otpCheckMethods(now func() time.Time) methodTable`, an empty table in `cls_otp_check.go`, and
  per-device `last_checks` and `last_success`.
- Phase 1: `indexOp` (`prepare`, `complete`, `completeDel`, `cancel`, `guardReshard`),
  `blockWhileResharding`, `readHead`, `removeHead`, `guardHead`, `completionManager`,
  `checkDiskState`, `PutBucketInfo` under `RetryRacedBucketWrite`.

**Produced for other units**

| Seam | Task | Consumer |
|---|---|---|
| after a follow, `ObjectState.Key` is the resolved version's key (the version id is `Key.Instance`), plus `ObjectState.DeleteMarker bool`; `StatObject`, `PrefetchObject` and `SetObjectAttrs` follow the OLH when no instance is named | V6 | L3 (retention, legal hold), WP `?layout` (D25), C |
| `DeleteObject(ctx, rec *BucketRecord, key meta.ObjKey, p DeleteParams) (*DeleteResult, error)` with `type DeleteResult struct{ VersionID string; DeleteMarker bool }`; a `versionId`, `null` included, always removes that version and never writes a marker | V8a | L4, C10b |
| `DeleteParams.MarkerOwner meta.Owner` (the requester for S3, the entry's owner for lifecycle), `SkipOLHUpdate bool`, `Expect *ObjectState`. `Expect` guards two removals on the head's write tag (`user.rgw.idtag` as `Expect` read it, absent read as empty) and fails with `op.ErrConcurrentModification`: a named version's unlink and head removal, and, on a suspended bucket's delete without a `versionId`, the null version the null delete marker replaces, checked in the marker's init op on the OLH head. A removal the guard refuses after the unlink re-links the version, so it stays listed, unless a newer null write already owns the null key | V8a (fields), V8c (`Expect`'s behaviour) | L4, C10b |
| `ListObjectsParams.MarkerInstance string`, `ListObjectsResult.NextMarkerInstance string`, `ObjectEntry.VersionedEpoch uint64`, `ObjectEntry.Category uint8`; versions on the ordered and the unordered listing | V9 | C10b, C11 |
| the head write's OLH epoch (0: the class assigns it; nonzero: links at that epoch, non-current when older) | V7a | C11's transition |
| one attrs-finalizing call per head write, given the bucket record and the mtime the write stamps; an identity in this unit | V7a | L5a's default retention |
| `func VersionForWrite(r *Request) string` in `internal/op` | V11 | BC-32 (POST object) |
| PutBucketVersioning's object-lock refusal; `meta.BucketInfo.VersioningEnabled()`, `Versioned()`, `MFAEnabled()` | V10, V2 | L2 (PutObjectLockConfiguration) |
| `Request.MFAVerified bool` (the field V10 adds, set by V13d); `(*Store).VerifyMFA` as `op.MFAVerifier` (V13c) | V10, V13c, V13d | V12a, and any later op that needs MFA |

## Hot files

| File | Tasks | Resolution |
|---|---|---|
| `internal/testutil/fakerados/cls_rgw.go` | S1, V3a; C's emulator | V3a alone edits the existing handlers; V3b and C add table files only. |
| `internal/testutil/fakerados/cls_otp*.go` | WP-17, V13b | WP-17 owns `cls_otp.go`; V13b writes only `cls_otp_check.go`. |
| `internal/cls/otp/` | WP-16, WP-19, V13a | WP-16 owns the package and types; WP-19 adds `otp_header`'s encoding to `types.go`; V13a adds `ops_check.go`. |
| `internal/driver/indexop.go` | V5a | V5a alone. |
| `internal/driver/olh_head.go` | V4, V5c | V4 creates it; V5c adds `ExpectTag`'s cmpxattr beside D1's guard. |
| `internal/driver/stat.go` | V5b, V6 | V5b adds the unfollowed head read and leaves `StatObject` and `PrefetchObject` refusing an OLH head; V6 lifts that refusal. |
| `internal/driver/headwrite.go`, `put.go` | V7a; L5a, WP-10, WP-8 | L5a adds one call at V7a's attrs-finalizing point. WP-10 and WP-8 work in `put.go`'s stream stages, not the head write. |
| `internal/driver/copy.go`, `mp_complete.go` | V7b; WP-8, WP-9, WP-10 | V7b changes only the instance and the link call; the checksum work lives in `mp_cksum.go`. |
| `internal/op/object.go`, `internal/driver/delete.go`, `internal/memstore/object.go` | V8a (the DeleteObject signature); V6, WP-5, C10a | Each adds line-local fields, and whichever lands later rebases onto the others. V8a owns the DeleteObject signature change and keeps every field already there (`AssertEpoch` included). The task changing the interface regenerates `opfakes` and `driverfakes` and updates memstore. |
| `internal/op/bucket.go` | V9 | V9 alone. |
| `internal/op/request.go` | V10; BC-13, BC-14 | line-local fields; V10 adds `MFAVerified`. |
| `internal/s3/request.go` | V13d | V13d alone. |
| `internal/op/deleteobject.go`, `deleteobjects.go`, `internal/s3/deleteobject.go`, `deleteobjects.go` | V12a, L4 | L4 adds one helper call and one field each. |
| `internal/s3/putobject.go`, `copyobject.go`, `multipart.go`, `getobject.go`, `getobjattrs.go` | V11, V14a; WP-7, WP-13, L5b, C8 | Each adds its headers in its own helper, one call line per site, and the later one rebases. |
| `internal/op/putobject.go`, `copyobject.go`, `completemultipart.go` | V11; WP-6, BC-26 | the tasks share function bodies. |
| `docs/differences.md`, `docs/ceph-upstream-bugs.md`, `docs/cgo-limitations.md` | most tasks | append-only per PP-5; each PR edits only its own entries. |
| `hack/s3tests/deselect-phase2.txt`, `hack/admin/deselect-phase2.txt`, the ledgers | V10, V15a; L, C, B, WP | each area edits its own lines. |

## Tasks

### Task V0: a failed class call keeps its output

- **Layer:** seam (`internal/radosclient` and its two implementations). **Files:** in the
  jhoblitt/go-ceph fork, `rados/read_op_exec.go` and its spec; in rgw-go,
  `internal/radosclient/results.go`, `internal/radosclient/goceph/translate.go`,
  `internal/testutil/fakerados/steps.go` and `go.mod` (the go-ceph replace). **Cluster:** no
  (the fork's own CI runs its spec against that CI's cluster).
- **Consumes:** nothing. **Produces:**
  - `func (r *ExecResult) Reply() (out []byte, rval int32, err error)`: the method's output and
    return value whatever the sign; `err` is ErrIncomplete before the op ran. `Bytes()` keeps
    its contract.
  - in the fork, a `ceph_preview` accessor on `ReadOpExecStep` returning the out buffer whatever
    `prval`, ErrOperationIncomplete before completion.
- **Behaviour:**
  1. librados hands an exec's out buffer to its completion whatever the method returned
     (`C_out_buffer::finish` ignores `r`, [librados_c.cc:4291-4323](https://github.com/ceph/ceph/blob/v19.2.7/src/librados/librados_c.cc#L4291-L4323),
     [librados_c.cc:4291-4323](https://github.com/ceph/ceph/blob/v20.2.4/src/librados/librados_c.cc#L4291-L4323)). The fork's step drops it on a negative
     `prval` (`canReadOutput = err == nil`); the new accessor does not. The bytes are copied
     before the C buffer is freed, as `Bytes()` copies them.
  2. goceph's read-exec finisher fills `ExecResult` with the output and the negative rval.
  3. fakerados's `exec` keeps a failing method's output in its result, and `failResults` no
     longer overwrites it; steps after the failing one stay without output.
  4. The case this exists for: `bucket_list` encodes its reply, with `marker` set, before
     answering `RGWBIAdvanceAndRetryError` (-EFBIG) when it is truncated with nothing listed
     ([cls_rgw.cc:680-691](https://github.com/ceph/ceph/blob/v19.2.7/src/cls/rgw/cls_rgw.cc#L680-L691), [cls_rgw.cc:730-741](https://github.com/ceph/ceph/blob/v20.2.4/src/cls/rgw/cls_rgw.cc#L730-L741)).
- **Specs:**
  - in the fork (PR a): a read-op exec of a class method that encodes output and returns a
    negative value yields both through the new accessor, while `Bytes()` still refuses; the
    accessor before completion is ErrOperationIncomplete. The implementer picks a method the fork
    CI's cluster loads and records the choice in the PR; cls_rgw's `bucket_list`
    advance-and-retry is the case this exists for;
  - in rgw-go (PR b): `Reply` before the op, after a success, after a negative rval with output;
    the emulator: a probe class returning output with -EFBIG delivers both;
  - a spec on a disposable cluster's index shard is V15b's, not this task's.
- **Exclusions and limitations:** a `docs/cgo-limitations.md` entry: go-ceph's read-op exec step
  dropped a failed call's output, and the fork's accessor fixes it. V9 retires "A shard that
  answers advance-and-retry fails an ordered listing".
- **PR split** (the project CLAUDE.md's go-ceph rule): (a) a PR into the jhoblitt/go-ceph fork's
  `rgw-go` branch that keeps the output when `prval` is negative, with its spec there, merged on
  green fork CI; (b) after (a) merges, the rgw-go PR: the pin bump of go.mod's go-ceph `replace` to
  (a)'s merge commit on `rgw-go`, with the seam change and the emulator change. **Brief:** about 100
  lines.

### Task V1: cls/rgw OLH methods, `bi_get` and the index key encoders

- **Layer:** cls (`internal/cls/rgw`). **Files:** create `ops_olh.go`, `types_olh.go`,
  `ops_bi.go`, `indexkey.go` and their specs and goldens. `const.go` is not edited (VD-10).
  **Cluster:** no.
- **Consumes:** phase 1's `DirEntry`, `DirEntryMeta`, `ObjKey`, the denc encoder.
- **Produces:**

  ```go
  func LinkOLH(op radosclient.Execer, l LinkOLHOp, r denc.Release)
  func UnlinkInstance(op radosclient.Execer, u UnlinkInstanceOp, r denc.Release)
  func ReadOLHLog(op *radosclient.ReadOp, q ReadOLHLogOp, r denc.Release) *ReadOLHLogResult
  func TrimOLHLog(op radosclient.Execer, t TrimOLHLogOp, r denc.Release)
  func ClearOLH(op radosclient.Execer, c ClearOLHOp, r denc.Release)
  func BIGet(op *radosclient.ReadOp, key ObjKey, typ BIIndexType, r denc.Release) *BIGetResult
  ```

  plus `OLHEntry`, `OLHLogEntry`, `OLHLogOp`, and the pure key functions
  `InstanceIndexKey`, `OLHDataKey`, `ListIndexKey`, `DecreasingStr`, `AfterVersions`,
  `DecodeListIndexKey`.
- **Behaviour:**
  1. The five request structs at their versions and field order: link v5 compat 1, unlink v3,
     read-log v1 with its v1 reply, trim v1, clear v1 ([cls_rgw_ops.h:167-380](https://github.com/ceph/ceph/blob/v19.2.7/src/cls/rgw/cls_rgw_ops.h#L167-L380),
     [cls_rgw_ops.h:165-378](https://github.com/ceph/ceph/blob/v20.2.4/src/cls/rgw/cls_rgw_ops.h#L165-L378), unchanged between the tags). Link's `olh_tag` is
     the xattr's bytes as a string; its `unmod_since` goes twice, as `u64 time_t` then `real_time`
     ([cls_rgw_client.cc:513-624](https://github.com/ceph/ceph/blob/v19.2.7/src/cls/rgw/cls_rgw_client.cc#L513-L624),
     [cls_rgw_client.cc:363-487](https://github.com/ceph/ceph/blob/v20.2.4/src/cls/rgw/cls_rgw_client.cc#L363-L487)).
  2. `rgw_bucket_olh_log_entry` v1 and `rgw_bucket_olh_entry` v1, `OLHLogOp` UNKNOWN 0, LINK_OLH 1,
     UNLINK_OLH 2, REMOVE_INSTANCE 3 ([cls_rgw_types.h:513-593](https://github.com/ceph/ceph/blob/v19.2.7/src/cls/rgw/cls_rgw_types.h#L513-L593); the v20.2.4
     types end at [cls_rgw_types.h:592](https://github.com/ceph/ceph/blob/v20.2.4/src/cls/rgw/cls_rgw_types.h#L592), unchanged).
  3. `bi_get` with `BIIndexType` Plain 1, Instance 2 and OLH 3
     ([cls_rgw_types.h:471-476](https://github.com/ceph/ceph/blob/v19.2.7/src/cls/rgw/cls_rgw_types.h#L471-L476), [cls_rgw_types.h:471-477](https://github.com/ceph/ceph/blob/v20.2.4/src/cls/rgw/cls_rgw_types.h#L471-L477)).
     The class reads Plain's name verbatim, Instance through `encode_obj_index_key`, which is the
     plain key for an empty instance, and OLH as the OLH data key. The reply's entry carries the
     stored bytes, which `BIGetResult` decodes with phase 1's dir-entry decoder or `OLHEntry`'s,
     each of which must read every version the class may have stored
     ([rgw_rados.cc:9443-9485](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/driver/rados/rgw_rados.cc#L9443-L9485); callers at
     [rgw_rados.cc:10192](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/driver/rados/rgw_rados.cc#L10192) and
     [rgw_rados.cc:10214](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/driver/rados/rgw_rados.cc#L10214)). ENOENT is the result's error.
  4. Keys ([cls_rgw.cc:272-353](https://github.com/ceph/ceph/blob/v19.2.7/src/cls/rgw/cls_rgw.cc#L272-L353), [cls_rgw.cc:417-462](https://github.com/ceph/ceph/blob/v19.2.7/src/cls/rgw/cls_rgw.cc#L417-L462);
     v20.2.4 from [cls_rgw.cc:322](https://github.com/ceph/ceph/blob/v20.2.4/src/cls/rgw/cls_rgw.cc#L322) to [cls_rgw.cc:467](https://github.com/ceph/ceph/blob/v20.2.4/src/cls/rgw/cls_rgw.cc#L467)):
     instance `0x80 "1000_" name "\0i" instance`, plus `"\0d"` for a null-instance delete
     marker; OLH data `0x80 "1001_" name`; list `name "\0v" decreasing_str(epoch) "\0i"
     instance`; after-versions `name "\1"`; the decoder splits on NUL.
- **Specs:**
  - goldens from `ceph-dencoder` at Squid encoding for each request, `rgw_cls_read_olh_log_ret`,
    `rgw_bucket_olh_entry`, `rgw_bucket_olh_log_entry`, `rgw_cls_bi_get_op` and `_ret` (all
    have `generate_test_instances`);
  - byte-literal key specs, including `decreasing_str` across its magnitude bands and a null
    marker's `"\0d"`;
  - each builder's exec class and method name, and RD or WR shape (read-op or write-op).
- **Exclusions:** none.
- **PR split:** one. **Brief:** about 200 lines.

### Task V2: meta OLH head types and bucket helpers

- **Layer:** meta (`internal/meta`). **Files:** modify `attrs.go`, `bucket_info.go`; create
  `olh.go` and specs. Modify `internal/driver/copy.go` only to call the lifted helper.
  **Cluster:** no.
- **Produces:** `AttrOLHPendingPrefix`; `type OLHInfo struct{ Target Obj; Removed bool }` and
  `type OLHPendingInfo struct{ Time time.Time }` with encode and decode;
  `(*BucketInfo).Versioned()`, `VersioningEnabled()`, `MFAEnabled()`; `NewInstance() string`;
  `NewOLHOpTag(now time.Time) string`; `NewOLHTag() string`.
- **Behaviour:**
  1. `user.rgw.olh.pending.` ([rgw_common.h:131-136](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_common.h#L131-L136),
     [rgw_common.h:150-155](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_common.h#L150-L155)).
  2. `RGWOLHInfo` v1 (`rgw_obj target`, `bool removed`) and `RGWOLHPendingInfo` v1
     (`real_time`) ([rgw_rados.h:94-138](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/driver/rados/rgw_rados.h#L94-L138),
     [rgw_rados.h:96-140](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/driver/rados/rgw_rados.h#L96-L140)).
  3. `versioned()` is `BUCKET_VERSIONED`; `versioning_enabled()` is versioned and not
     suspended; `mfa_enabled()` is `BUCKET_MFA_ENABLED` ([rgw_common.h:1074-1079](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_common.h#L1074-L1079),
     [rgw_common.h:1116-1121](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_common.h#L1116-L1121)). `driver.versioningEnabled`
     (`internal/driver/copy.go:247-250`) is replaced by the meta helper.
  4. The instance: 32 random alphanumerics without `_`
     ([rgw_rados.cc:8868-8877](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/driver/rados/rgw_rados.cc#L8868-L8877),
     [rgw_rados.cc:9614-9623](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/driver/rados/rgw_rados.cc#L9614-L9623)). The op tag: `%016llx` of the
     second, then random lower alphanumerics to 32 bytes, so pending names sort by time; the
     OLH tag and the fresh `idtag`: 32 lower alphanumerics
     ([rgw_rados.cc:7842-7887](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/driver/rados/rgw_rados.cc#L7842-L7887)).
- **Specs:** goldens for both types; the formats (16 hex then 16 lower alnum; 32 alnum without
  `_`); pending names from two seconds sort in time order; the flag table for the three helpers.
- **Exclusions:** none.
- **PR split:** one. **Brief:** about 100 lines.

### Task V3a: emulator, versioned keys in the index methods

- **Layer:** emulator. **Files:** modify `internal/testutil/fakerados/cls_rgw.go` (the existing
  prepare, complete, suggest and list handlers) and its specs. **Cluster:** no.
- **Consumes:** S1's tables; V1's key functions. **Produces:** `Cluster` readers specs use for
  instance, list and OLH-data entries of a shard.
- **Behaviour** (Squid's class, VD-9):
  1. prepare, complete and suggest accept an instance key: the entry lives at the instance key
     (`encode_obj_index_key`, [cls_rgw.cc:339-346](https://github.com/ceph/ceph/blob/v19.2.7/src/cls/rgw/cls_rgw.cc#L339-L346)). The EOPNOTSUPP
     refusals go (`internal/testutil/fakerados/cls_rgw.go:440-441`,
     `internal/testutil/fakerados/cls_rgw.go:480-481`,
     `internal/testutil/fakerados/cls_rgw.go:998-1003`).
  2. complete resets the entry's flags to `FLAG_VER` and writes only the key it resolved: an
     instance key writes the instance entry, never a list entry
     ([cls_rgw.cc:1061-1064](https://github.com/ceph/ceph/blob/v19.2.7/src/cls/rgw/cls_rgw.cc#L1061-L1064), [cls_rgw.cc:1168-1197](https://github.com/ceph/ceph/blob/v19.2.7/src/cls/rgw/cls_rgw.cc#L1168-L1197)).
  3. `bucket_list` skips `FLAG_VER_MARKER` entries; without `list_versions` it skips a
     non-visible entry, or one named like the start key, to `cls_rgw_after_versions(name)`
     ([cls_rgw.cc:604-623](https://github.com/ceph/ceph/blob/v19.2.7/src/cls/rgw/cls_rgw.cc#L604-L623), [cls_rgw.cc:654-673](https://github.com/ceph/ceph/blob/v20.2.4/src/cls/rgw/cls_rgw.cc#L654-L673)).
  4. The start marker resolves through `encode_list_index_key`: no instance, the name; `null`,
     the empty instance; an instance whose instance entry exists, its exact list key; one that
     does not, `name "\x01"` ([cls_rgw.cc:358-390](https://github.com/ceph/ceph/blob/v19.2.7/src/cls/rgw/cls_rgw.cc#L358-L390)). The refusal at
     `internal/testutil/fakerados/cls_rgw.go:1164-1165` goes.
  5. Advance-and-retry after eight omap reads that listed nothing, with the reply encoded
     ([cls_rgw.cc:492](https://github.com/ceph/ceph/blob/v19.2.7/src/cls/rgw/cls_rgw.cc#L492), [cls_rgw.cc:680-691](https://github.com/ceph/ceph/blob/v19.2.7/src/cls/rgw/cls_rgw.cc#L680-L691)).
- **Specs:** each branch, citing its class lines; list with versions on and off over instance, list
  and marker entries; the four marker cases; eight reads of non-visible entries yield -EFBIG with
  the marker (through V0's `Reply`); a complete on an instance key leaves no list entry.
- **Exclusions:** none.
- The advance-and-retry spec rests on V0. **PR split:** one. **Brief:** about 180 lines.

### Task V3b: emulator, the OLH methods, `bi_get` and `obj_check_attrs_prefix`

- **Layer:** emulator. **Files:** fill `internal/testutil/fakerados/cls_rgw_olh.go` (S1's empty
  table); create `cls_rgw_bi.go`, `cls_rgw_attrs.go` and specs. **Cluster:** no.
- **Consumes:** S1, V1. **Produces:** table rows: `bucket_link_olh` RD|WR,
  `bucket_unlink_instance` RD|WR, `bucket_read_olh_log` RD, `bucket_trim_olh_log` RD|WR,
  `bucket_clear_olh` RD|WR, `bi_get` RD, `obj_check_attrs_prefix` RD
  ([cls_rgw.cc:4699-4707](https://github.com/ceph/ceph/blob/v19.2.7/src/cls/rgw/cls_rgw.cc#L4699-L4707), [cls_rgw.cc:5116-5120](https://github.com/ceph/ceph/blob/v20.2.4/src/cls/rgw/cls_rgw.cc#L5116-L5120)).
- **Behaviour** (Squid's class, no class-side reshard guard, VD-9):
  1. Link ([cls_rgw.cc:1652-1865](https://github.com/ceph/ceph/blob/v19.2.7/src/cls/rgw/cls_rgw.cc#L1652-L1865)): the instance entry, ENOENT allowed only
     for a delete marker, which the class creates with tag `delete-marker`; `unmod_since` returns
     0 unchanged; the null data and null marker pair; epoch 0 becomes the next epoch, starting at
     2; a nonzero epoch below the entry's writes the instance non-current and returns
     ([cls_rgw.cc:1503-1517](https://github.com/ceph/ceph/blob/v19.2.7/src/cls/rgw/cls_rgw.cc#L1503-L1517), [cls_rgw.cc:1751-1760](https://github.com/ceph/ceph/blob/v19.2.7/src/cls/rgw/cls_rgw.cc#L1751-L1760));
     promote on a newer epoch, or an equal epoch and a greater-or-equal instance
     ([cls_rgw.cc:1764-1766](https://github.com/ceph/ceph/blob/v19.2.7/src/cls/rgw/cls_rgw.cc#L1764-L1766)); ECANCELED on a tag mismatch unless
     `pending_removal` ([cls_rgw.cc:1768-1777](https://github.com/ceph/ceph/blob/v19.2.7/src/cls/rgw/cls_rgw.cc#L1768-L1777)); demote; convert a plain
     entry when no OLH entry exists ([cls_rgw.cc:1587-1634](https://github.com/ceph/ceph/blob/v19.2.7/src/cls/rgw/cls_rgw.cc#L1587-L1634)); log LINK_OLH and
     REMOVE_INSTANCE; write the OLH entry, then the instance and list entries.
  2. Unlink ([cls_rgw.cc:1867-2018](https://github.com/ceph/ceph/blob/v19.2.7/src/cls/rgw/cls_rgw.cc#L1867-L2018)): ENOENT for a missing instance entry;
     plain conversion; old epoch unlinks the list entry and logs REMOVE_INSTANCE (a marker
     logs nothing); the current head promotes `find_next_key`'s next version or logs UNLINK_OLH
     with `exists=false, pending_removal=true`; a marker's instance entry is removed by the
     class, a data instance's removal is logged; no tag check.
  3. Read-log ([cls_rgw.cc:2020-2072](https://github.com/ceph/ceph/blob/v19.2.7/src/cls/rgw/cls_rgw.cc#L2020-L2072)): EINVAL on an instance; ECANCELED
     on a tag mismatch, a missing entry's tag being ""; entries above the marker, at most 1000,
     with `is_truncated`. Trim ([cls_rgw.cc:2074-2124](https://github.com/ceph/ceph/blob/v19.2.7/src/cls/rgw/cls_rgw.cc#L2074-L2124)) erases epochs at or
     below `ver`. Clear ([cls_rgw.cc:2126-2190](https://github.com/ceph/ceph/blob/v19.2.7/src/cls/rgw/cls_rgw.cc#L2126-L2190)) removes the OLH entry, then
     the plain entry only when it is a `FLAG_VER_MARKER`.
  4. `obj_check_attrs_prefix`: EINVAL on an empty prefix; ECANCELED when "an xattr has the prefix"
     equals `fail_if_exist` ([cls_rgw.cc:2509-2551](https://github.com/ceph/ceph/blob/v19.2.7/src/cls/rgw/cls_rgw.cc#L2509-L2551),
     [cls_rgw.cc:2677-2719](https://github.com/ceph/ceph/blob/v20.2.4/src/cls/rgw/cls_rgw.cc#L2677-L2719)).
  5. `bi_get` exactly as the class resolves its key
     ([cls_rgw.cc:2617-2664](https://github.com/ceph/ceph/blob/v19.2.7/src/cls/rgw/cls_rgw.cc#L2617-L2664),
     [cls_rgw.cc:2785-2832](https://github.com/ceph/ceph/blob/v20.2.4/src/cls/rgw/cls_rgw.cc#L2785-L2832)): Plain reads the name verbatim;
     Instance goes through `encode_obj_index_key`, so an empty instance reads the plain key, which
     is the version marker once the key is converted; OLH reads the OLH data key; ENOENT when
     absent.
- **Specs:** every branch above by name (new OLH, existing, tag mismatch, old epoch,
  promote/demote, null pair, `unmod_since`, plain conversion; unlink current with and without a
  next version, noncurrent, marker, missing, old epoch; read-log marker, truncation at 1000,
  mismatch; trim; clear's VER_MARKER rule; `bi_get` of each type, Instance of an empty instance on
  a converted key returning the version marker; the attrs-prefix truth table); string-mode
  `cmpxattr` `EQ ""` matches an absent xattr. Each spec cites its class lines.
- **Exclusions:** none.
- **PR split:** one. **Brief:** about 245 lines.

### Task V4: driver, the OLH head operations

- **Layer:** driver. **Files:** create `internal/driver/olh_head.go` and specs; append to
  `docs/cgo-limitations.md` and `docs/differences.md`. **Cluster:** no.
- **Review:** task review.
- **Consumes:** V1 (requests), V2 (`OLHInfo`, `OLHPendingInfo`, tags), V3b (the emulated methods),
  phase 1's `readHead` and write ops. **Produces** (driver-internal): `olhInitModification`,
  `olhCancelModification`, `checkPendingOLHEntries`, `removeOLHPendingEntries`, `followOLH`,
  `applyOLHLog`, `clearOLHHead`, `repairOLH`, and the interface V5a implements:

  ```go
  type olhIndex interface {
      readLog(ctx context.Context, head *op.ObjectState, marker uint64) (rgw.ReadOLHLogRet, error)
      trimLog(ctx context.Context, head *op.ObjectState, ver uint64) error
      clear(ctx context.Context, head *op.ObjectState) error
      removeInstance(ctx context.Context, key meta.ObjKey, expectTag []byte) error
  }
  ```

  with a fifth method, `getOLH`, the `bi_get` of the OLH entry that `repairOLH` reads.
  `expectTag`, when non-nil, replaces the write tag the removal reads as its guard (V8c's
  `Expect`); `applyOLHLog` passes it for the REMOVE_INSTANCE entries carrying
  the replaying writer's own op tag, and nil otherwise.
- **Behaviour** (v19.2.7 ranges; each function's v20.2.4 first line in N13 of the notes):
  1. `olhInitModification` ([rgw_rados.cc:7799-7910](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/driver/rados/rgw_rados.cc#L7799-L7910),
     [rgw_rados.cc:8462](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/driver/rados/rgw_rados.cc#L8462)): one
     write op on the OLH head, the key without an instance. A missing head is `create(exclusive)`;
     an existing one `assert_exists` and `mtime2` of the state's mtime, which the OLH ops keep.
     With an OLH tag, `cmpxattr(olh.idtag, EQ, tag)`. Existing without one (a plain object
     becoming versioned): `cmpxattr(olh.idtag, EQ, "")` and `olh.info` set to itself, not
     removed. Without a tag: a fresh `idtag` and `olh.idtag` and an empty `olh.ver`. Always
     `olh.pending.<op_tag>` = `OLHPendingInfo{now}`. EEXIST becomes ECANCELED. It returns the op
     tag and the `olh.ver` bytes of the head it was built on, for V5c.
  2. D1's guard, when the caller passes the `olh.info` bytes it evaluated a condition on (empty
     when absent): `cmpxattr(olh.info, EQ, bytes)` and `obj_check_attrs_prefix(olh.pending.,
     fail if exists)`, both ahead of every set in the op, so they see other writers only. It
     serializes rgw-go's conditional writers; a writer that checks only `olh.idtag` passes it, and
     V5c's post-link check covers that writer (D1, review F1). Past VD-4's bound the caller drops
     the `obj_check_attrs_prefix` half and keeps the `olh.info` half (review N2).
  3. `olhCancelModification` ([rgw_rados.cc:7754-7797](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/driver/rados/rgw_rados.cc#L7754-L7797),
     [rgw_rados.cc:8417](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/driver/rados/rgw_rados.cc#L8417)): remove
     the pending attr under the tag guard; when the head has no `olh.info`, remove the head under
     `cmpxattr(olh.info, EQ, "")` and `obj_check_attrs_prefix(olh.pending., fail if exists)`.
  4. Pending expiry ([rgw_rados.cc:8904-8967](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/driver/rados/rgw_rados.cc#L8904-L8967)): attrs older than
     `rgw_olh_pending_timeout_sec` from `Env.Conf` (default 1 h,
     [rgw.yaml.in:2389-2399](https://github.com/ceph/ceph/blob/v19.2.7/src/common/options/rgw.yaml.in#L2389-L2399),
     [rgw.yaml.in:2483](https://github.com/ceph/ceph/blob/v20.2.4/src/common/options/rgw.yaml.in#L2483)), stopping at the first unexpired (names sort by
     time); removed under the tag guard in batches of 1000, ENOENT and ECANCELED being success.
  5. `followOLH` ([rgw_rados.cc:8969-9021](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/driver/rados/rgw_rados.cc#L8969-L9021),
     [rgw_rados.cc:9715](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/driver/rados/rgw_rados.cc#L9715)): expire; any pending
     attr left runs the injected update (V5b's `updateOLH`), whose ECANCELED is ENOENT; no
     `olh.ver` is EINVAL; no `olh.info` ENOENT; `removed` ENOENT with the delete-marker flag set,
     as v20.2.4 sets `is_dm` ([rgw_rados.cc:9760-9764](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/driver/rados/rgw_rados.cc#L9760-L9764)); else the
     target key.
  6. `applyOLHLog` ([rgw_rados.cc:8409-8566](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/driver/rados/rgw_rados.cc#L8409-L8566),
     [rgw_rados.cc:9155](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/driver/rados/rgw_rados.cc#L9155)): one head op guarded
     by `cmpxattr(olh.idtag, EQ, tag)` and VD-1's `cmpxattr(olh.ver, EQ, <bytes read>)`, setting
     `olh.ver` to the last epoch in decimal and the kept mtime. Replay in epoch order: LINK_OLH
     applies when its epoch is above the head's, the head has no target instance, or the entry's
     instance sorts before the current one ([rgw_rados.cc:8482-8496](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/driver/rados/rgw_rados.cc#L8482-L8496),
     [rgw_rados.cc:9228-9242](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/driver/rados/rgw_rados.cc#L9228-L9242));
     UNLINK_OLH marks removal; REMOVE_INSTANCE collects keys; every entry's pending attr is
     removed; `olh.info` is set when a link won. The collected instances go through
     `removeInstance` before the head op ([rgw_rados.cc:8530-8541](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/driver/rados/rgw_rados.cc#L8530-L8541)).
     Then `clearOLHHead` when removal is marked, else `trimLog(last)`; ECANCELED tolerated. A head
     op that fails VD-1's guard writes nothing and returns ECANCELED to `updateOLH`, which retries
     from a fresh read (V5b).
  7. `clearOLHHead` ([rgw_rados.cc:8583-8634](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/driver/rados/rgw_rados.cc#L8583-L8634)): expire pending
     attrs; remove the head under `olh.idtag EQ`, `olh.ver EQ to_string(ver)` (the same bytes in
     both modes) and no pending attrs; then the index `clear`.
  8. `repairOLH` ([rgw_rados.cc:8275-8324](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/driver/rados/rgw_rados.cc#L8275-L8324),
     [rgw_rados.cc:9021](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/driver/rados/rgw_rados.cc#L9021)): rewrite `olh.idtag`
     and `olh.info` from the index's OLH entry under the old tag's guard.
- **Specs:** each op with its guard failing (tag mismatch, exclusive create lost → ECANCELED); D1's
  guard failing on a changed `olh.info` and on another writer's pending attr, and passing on its
  own; the replay rules (epoch, the instance tie-break, UNLINK then LINK, REMOVE_INSTANCE calling
  `removeInstance`); the EQ guard under a concurrent newer apply: the head op fails ECANCELED and
  writes nothing; expiry with `Cluster.SetClock`; follow's five outcomes; clear's guards; repair
  from a fake OLH entry. The index calls are a fake `olhIndex` here; V5b runs them on the emulator.
- **Exclusions and registry:**
  - `docs/cgo-limitations.md`, "librados' C API has no u64-mode cmpxattr" (D9, a limitation,
    Q10's not-now ruling).
  - `docs/differences.md`, "apply_olh_log's olh.ver guard is EQ on the bytes read, retried from a
    fresh read" (VD-1; the state written is radosgw's but in the same-epoch window, where a retry
    from a fresh `olh.ver` keeps the class's current version and radosgw writes the link logged
    last).
  - `docs/differences.md`, "A replay passes over a version removal that the writer's expected
    write tag refuses": the replay lands, trims the log when another writer refused its clear,
    and reports the refusal; only a refusal returned without an error is final.
  - `docs/ceph-upstream-bugs.md`, five entries: "radosgw's apply_olh_log applies a same-epoch
    link the class did not make current", "cls_rgw's OLH log trim drops an unapplied link at the
    trimmed epoch", "radosgw's clear_olh clears the index's OLH entry after a failed head
    removal", "radosgw's versioned write fails when the key's OLH head goes between its read and
    its init" and "radosgw's follow_olh answers the version that was current before the replay it
    runs".
- **PR split:** one. **Brief:** about 235 lines.

### Task V5a: driver, the OLH index operations and the awaited completion

- **Layer:** driver. **Files:** modify `internal/driver/indexop.go`; create
  `internal/driver/olh_index.go` and specs; edit `docs/differences.md`. **Cluster:** no.
- **Review:** task review.
- **Consumes:** V1, V3a, V3b, V4's `olhIndex`. **Produces:**
  - `func (x *indexOp) guardedWrite(ctx context.Context, call func(w *radosclient.WriteOp)) error`
  - `func (x *indexOp) completeSync(ctx context.Context, ver rgw.EntryVer, m rgw.DirEntryMeta)
    error`
  - `linkOLH` and `unlinkInstance` calls taking the head state, the key, the op tag and the
    request fields; `olhIndex`'s implementation; `getInstanceEntry` for V6, V8a and V9
    (behaviour 5).
- **Behaviour:**
  1. Link, unlink, trim and clear each run `assert_exists`, the reshard guard
     (`-ERR_BUSY_RESHARDING`) and the class call in one write op inside `guardReshard`, which
     re-finds the shard from the bucket each try and, from F7, also retries a shard that is gone
     (ENOENT), as v19.2.7's guard does ([rgw_rados.cc:7929-7933](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/driver/rados/rgw_rados.cc#L7929-L7933))
     and v20.2.4's does not (F7's Tentacle exclusion) (link
     [rgw_rados.cc:8153-8165](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/driver/rados/rgw_rados.cc#L8153-L8165), unlink
     [rgw_rados.cc:8207-8216](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/driver/rados/rgw_rados.cc#L8207-L8216), trim
     [rgw_rados.cc:8349-8356](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/driver/rados/rgw_rados.cc#L8349-L8356), clear
     [rgw_rados.cc:8380-8388](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/driver/rados/rgw_rados.cc#L8380-L8388); v20.2.4
     [rgw_rados.cc:8876-9141](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/driver/rados/rgw_rados.cc#L8876-L9141), the same shape; `guard_reshard`
     [rgw_rados.cc:7912-7966](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/driver/rados/rgw_rados.cc#L7912-L7966),
     [rgw_rados.cc:8575](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/driver/rados/rgw_rados.cc#L8575)). The shard is
     the key's hash shard by index name; the instance is in the key but not in the hash.
  2. The read-log and `bi_get` are unguarded reads on the current shard, the log read with the
     empty-instance key and the head's tag ([rgw_rados.cc:8225-8269](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/driver/rados/rgw_rados.cc#L8225-L8269),
     [rgw_rados.cc:8971](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/driver/rados/rgw_rados.cc#L8971)).
     `getOLH`, the `bi_get` OLH of the name, maps to `radosclient.ErrNotFound` the class's
     ENOENT for a name with no OLH entry, which `cls_cxx_map_get_val` answers
     ([cls_rgw.cc:2655-2659](https://github.com/ceph/ceph/blob/v19.2.7/src/cls/rgw/cls_rgw.cc#L2655-L2659),
     [cls_rgw.cc:2823-2827](https://github.com/ceph/ceph/blob/v20.2.4/src/cls/rgw/cls_rgw.cc#L2823-L2827)):
     V4's settlement of a refused removal reads "absent" from it, and takes the refusal as final
     then. A shard object a reshard removed also answers ENOENT at the OSD, so on ENOENT `getOLH`
     re-finds the shard from the bucket, as `guardReshard` does for the guarded writes
     (behaviour 1), and reads again; only an ENOENT from the shard the bucket now names is not
     found. A stale shard reference would otherwise read as "absent" and settle a refusal as
     final while its entries sit on the new shard.
  3. Request fields: `olh_tag` is the head's `olh.idtag` bytes; epoch 0 unless the caller gives
     one; `log_op` is phase 1's `logOp()`, false in a single zone; `zones_trace` is phase 1's
     `zonesTrace()`; unlink's bilog flags are VERSIONED_OP, plus NULL_VERSION for a request that
     named `null` ([rgw_rados.cc:8814-8818](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/driver/rados/rgw_rados.cc#L8814-L8818)).
  4. `completeSync` (D5) sends phase 1's ADD completion through the same guarded path the
     completion manager uses and returns its answer instead of retrying in the background.
  5. `getInstanceEntry` resolves a version's entry as the class's `read_key_entry` does
     ([cls_rgw.cc:946-978](https://github.com/ceph/ceph/blob/v19.2.7/src/cls/rgw/cls_rgw.cc#L946-L978),
     [cls_rgw.cc:1076-1108](https://github.com/ceph/ceph/blob/v20.2.4/src/cls/rgw/cls_rgw.cc#L1076-L1108)), because `bi_get` of an empty
     instance reads the plain key ([cls_rgw.cc:2617-2664](https://github.com/ceph/ceph/blob/v19.2.7/src/cls/rgw/cls_rgw.cc#L2617-L2664),
     [cls_rgw.cc:2785-2832](https://github.com/ceph/ceph/blob/v20.2.4/src/cls/rgw/cls_rgw.cc#L2785-L2832); review F4). A named instance is one
     `bi_get` Instance. The empty instance is `bi_get` Instance of the plain key; when that entry is
     `FLAG_VER_MARKER`, `bi_get` Plain of the null delete marker's raw key (V1's
     `InstanceIndexKey` with the marker suffix), and when that is absent, of the null data key.
     Plain reads the name verbatim, so it reaches both. ENOENT from the last read is the caller's.
- **Specs:** the request bytes of each call match V1's goldens; a busy shard waits and retries on
  the refreshed shard; ten busy answers are ErrBusyResharding; the read-log carries no guard;
  `getOLH` of a name with no OLH entry answers `radosclient.ErrNotFound` (`errors.Is`), and of a
  re-tagged entry its tag and kept pending log; `getOLH` on a shard a reshard removed re-finds
  the shard and answers the entry from the new one, not not-found; `completeSync` returns the
  class's error; `getInstanceEntry` on a named instance, a never-converted plain entry, a
  converted key with null data, one with a null delete marker, and one with neither (ENOENT).
- **Exclusions and registry:** a new exclusion, "A versioned write awaits its index completion"
  (D5); "OLH epochs differ by OSD release" rewritten to what phase 2 does: epoch 0 in every
  request and no epoch reply decoded on either floor; the registry entry for tracker #80894
  (defect 2; data corruption, both releases, reproduced) gains that it applies to instance
  entries too, with no client workaround.
- **PR split:** one. **Brief:** about 170 lines.

### Task V5b: driver, `setOLH`, `unlinkObjInstance` and the races

- **Layer:** driver. **Files:** create `internal/driver/olh.go` and specs; modify
  `internal/driver/stat.go` (the unfollowed head read, behaviour 8),
  `internal/driver/export_integration.go` (a fault point) and `docs/differences.md`.
  **Cluster:** no.
- **Review:** task review, then a Fable review (P3, the owner, 2026-10-13).
- **Consumes:** V4, V5a, phase 1's `readHead` and `removeHead`. **Produces:**

  ```go
  func (s *Store) setOLH(ctx context.Context, rec *op.BucketRecord, key meta.ObjKey, p olhLink) error
  func (s *Store) unlinkObjInstance(ctx context.Context, rec *op.BucketRecord, key meta.ObjKey, p olhUnlink) error
  func (s *Store) updateOLH(ctx context.Context, rec *op.BucketRecord, head *op.ObjectState) error
  ```

  `olhLink` carries the delete-marker flag and meta, the epoch, `unmod_since` and its
  precision and `SkipUpdate`, plus two hooks V5c fills: an optional condition (D1) and an
  optional `ExpectTag []byte`. `olhUnlink` carries the epoch, the null-version flag,
  `SkipUpdate` and an optional `ExpectTag`. A removal refused by its `ExpectTag` is returned,
  after the protocol completes, as `errRemovalRefused` naming the key. Only a refusal returned
  without an error is final, and only a final one is V8c's to re-link (this task's behaviour 5).
- **Behaviour:**
  1. `setOLH` ([rgw_rados.cc:8669-8762](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/driver/rados/rgw_rados.cc#L8669-L8762),
     [rgw_rados.cc:9415](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/driver/rados/rgw_rados.cc#L9415)), each attempt: read the
     OLH head without following (behaviour 8), afresh after an ECANCELED or a retried ENOENT;
     init; link; on a link failure cancel, then ECANCELED → `repairOLH` and retry, any other
     error → a best-effort `updateOLH` unless skipped, and return. Init's ENOENT on a head the
     read found, the head removed since, as the unlink of the key's last version removes it, is
     retried like its ECANCELED (VD-12), where `set_olh` returns it
     ([rgw_rados.cc:8699-8706](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/driver/rados/rgw_rados.cc#L8699-L8706),
     [rgw_rados.cc:9445-9452](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/driver/rados/rgw_rados.cc#L9445-L9452)).
     After the link, `updateOLH` unless skipped; ECANCELED there is success
     ([rgw_rados.cc:8752-8755](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/driver/rados/rgw_rados.cc#L8752-L8755)). 100 attempts, then EIO. A condition
     or an `ExpectTag` adds V5c's rules to each attempt.
  2. A link at an epoch below the OLH entry's (C11's transition, V8c's re-link) writes the
     instance non-current and logs nothing ([cls_rgw.cc:1751-1760](https://github.com/ceph/ceph/blob/v19.2.7/src/cls/rgw/cls_rgw.cc#L1751-L1760),
     [cls_rgw.cc:1892-1901](https://github.com/ceph/ceph/blob/v20.2.4/src/cls/rgw/cls_rgw.cc#L1892-L1901)), so no replay removes its pending attr. The link's
     reply carries no epoch, so the trigger is the replay (review N3): after its own replay,
     `setOLH` removes its own pending attr under the tag guard, as `olhCancelModification` does,
     only when the log that replay read carried no entry with its op tag. An old-epoch link wrote
     none; a logged entry another gateway applied and trimmed had its attr removed by that apply,
     so the removal finds nothing. A logged entry the replay could not apply (VD-1's bound
     exhausted) keeps its attr, which makes the next `followOLH` apply it. With `SkipUpdate` there
     is no replay, and the attr stays for the next update. radosgw's own `set_olh` never removes
     it, since `apply_olh_log` returns at once on an empty log
     ([rgw_rados.cc:8423-8425](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/driver/rados/rgw_rados.cc#L8423-L8425),
     [rgw_rados.cc:9169-9171](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/driver/rados/rgw_rados.cc#L9169-L9171)): its old-epoch links, such as its
     NoncurrentVersionTransition, leave their pending attr until it expires (VD-4).
  3. `unlinkObjInstance` ([rgw_rados.cc:8764-8866](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/driver/rados/rgw_rados.cc#L8764-L8866),
     [rgw_rados.cc:9510](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/driver/rados/rgw_rados.cc#L9510)): the same
     loop around the unlink; the class's ENOENT is the caller's NoSuchKey.
  4. `updateOLH` ([rgw_rados.cc:8639-8667](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/driver/rados/rgw_rados.cc#L8639-L8667),
     [rgw_rados.cc:9385](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/driver/rados/rgw_rados.cc#L9385)): read the log from
     the head's `olh.ver` (VD-13) and apply it, a page at a time while truncated: the class
     returns up to 1000 epochs above the `ver_marker` a page, setting `is_truncated`
     ([cls_rgw.cc:2057-2066](https://github.com/ceph/ceph/blob/v19.2.7/src/cls/rgw/cls_rgw.cc#L2057-L2066),
     [cls_rgw.cc:2198-2207](https://github.com/ceph/ceph/blob/v20.2.4/src/cls/rgw/cls_rgw.cc#L2198-L2207)).
     - Each page's landed head op wrote its last epoch to `olh.ver`, and `updateOLH` carries that
       epoch forward, as the next page's marker and as the `olh.ver` its apply expects, so every
       later page meets VD-1's EQ guard and a log longer than the bound times 1000 epochs lands.
       The later pages' epochs all lie above both that epoch and the `olh.ver` first read, so the
       replay takes the links radosgw's does, whose `update_olh` hands every page the state it
       first read.
     - An apply that fails its guards with ECANCELED is retried from a fresh head read (`olh.ver`
       and the log read again, then applied), up to a bound the task names as a constant; only
       past the bound is ECANCELED success by the protocol, with the pending attrs left for the
       next reader. This restores the progress radosgw's numeric GTE keeps
       ([rgw_rados.cc:8435](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/driver/rados/rgw_rados.cc#L8435),
       [rgw_rados.cc:9181](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/driver/rados/rgw_rados.cc#L9181)) under VD-1's EQ guard (review F5).
     - An apply whose head op landed and whose tail did not finish is not applied again. V4's
       error names the tail left, the clear or the trim, and `updateOLH` runs that tail again
       through V4's function that clears or trims the log after a replay's head op, within the
       same bound (behaviour 5).

     `updateOLH` leaves `*head` as its caller read it, carrying the expected `olh.ver` in a
     copy of its own, as `update_olh` leaves the caller's state:
     `apply_olh_log` only reads it
     ([rgw_rados.cc:8409-8566](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/driver/rados/rgw_rados.cc#L8409-L8566),
     [rgw_rados.cc:9155-9312](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/driver/rados/rgw_rados.cc#L9155-L9312)).
     Each retry works on its own fresh read, and a caller that needs the head as the update left
     it reads the head again (V6, VD-11). The carried copy's `olh.info` is the first read's, and
     nothing compares against it across pages.
  5. `removeInstance` (V4's call): phase 1's unversioned removal on the instance key: read the
     instance head, guard on its write tag, or on `expectTag` when given, then `removeHead`
     (prepare DEL, obj_remove keeping `user.rgw.olh.`, complete_del, tails to the GC); ENOENT is
     success. A failed `expectTag` guard cancels the index DEL, so the head and the instance entry
     stay while the unlink has already removed the list entry, and the removal answers the refusal
     V4's `olhIndex` seam defines. The replay passes over that version, lands its head op (pending
     attrs, `olh.ver`) and its trim or clear, trimming to its last epoch when another writer's
     pending attr refused the clear, and only then returns the refusal, which reaches the writer
     as the Produces paragraph gives it.
     - Only a refusal returned without an error is final. One joined with a failed trim, index
       clear or clear expiry leaves the entry in the log. V4's error names the tail left, and
       `updateOLH` runs it again through V4's tail function, within its bound (behaviour 4); the
       trim that follows a clear another writer refuses lives in that function alone. It returns
       the refusal alone once the tail finishes. Past the bound it returns the error with the
       refusal, which is not final.
     - V4's third outcome, the refusal joined with its not-final, not-retryable sentinel, means
       the writer's entries are still in the log of an OLH entry another writer's link re-tagged
       (V4's `olhIndex` seam). `updateOLH` does not retry it, since no retry restores the old
       tag, and returns it as it is; that writer's replay may remove the version.
     - Reading from `olh.ver` (VD-13), rgw-go's own later replays skip a refused removal whose
       trim failed, at or below the `olh.ver` the head op wrote, where a radosgw replay, reading
       from 0, meets it and removes the version. A mixed fleet keeps that: it is the second
       window of V8c's behaviour 5.
     - Once the writer's own replay has landed with its trim or clear, no later replay meets the
       entry. Until then the version can still go as radosgw's replay removes it: a replay by
       another reader running alongside the writer's own, or one after the writer's head op
       failed and its retry never landed, meets the entry without `expectTag`. That is the second
       window of V8c's behaviour 5.

     Any other removal failure stops the replay before its head op, as `apply_olh_log`'s does
     ([rgw_rados.cc:8537-8540](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/driver/rados/rgw_rados.cc#L8537-L8540),
     [rgw_rados.cc:9283-9286](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/driver/rados/rgw_rados.cc#L9283-L9286)).
     Phase 1's guard stays where Tentacle removes unguarded (defect 14).
  6. VD-5: a link or unlink that failed with a class or guard answer, and a `completeSync`
     that did, remove the instance the write made through `removeInstance`; a timeout or a lost
     connection removes nothing.
  7. A fault point, compiled only into the integration build, stops a writer after its link
     and before its replay, for V15b's case D.
  8. The unfollowed head read. `readHead` refuses a head that carries `olh.ver` until V6 (the
     refusal is in `decodeState`, which it calls). `setOLH`, `unlinkObjInstance` and `updateOLH`'s
     retries read the head through a variant that decodes it without that refusal and never
     follows, as `set_olh` and `unlink_obj_instance` read theirs
     ([rgw_rados.cc:8694](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/driver/rados/rgw_rados.cc#L8694),
     [rgw_rados.cc:8793](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/driver/rados/rgw_rados.cc#L8793);
     [rgw_rados.cc:9440](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/driver/rados/rgw_rados.cc#L9440),
     [rgw_rados.cc:9539](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/driver/rados/rgw_rados.cc#L9539)).
     `StatObject` and `PrefetchObject` keep refusing until V6.
- **Specs** (on the emulator with V3a and V3b):
  - each §2.9 failure: init EEXIST → retry; link ECANCELED → repair, then success; 100
    ECANCELEDs → EIO; another link error → cancel, best-effort update, VD-5's removal; a
    timeout → nothing removed;
  - **"radosgw and rgw-go write versions of one key at once"** (Review Focus 1): two writers,
    rgw-go's driver and a radosgw-shaped writer built from V1's requests in radosgw's order (its
    ADD completion unawaited but sent before its link on the same shard; its apply taken only
    when its last epoch is at or above the stored `olh.ver`, as the OSD's numeric GTE takes it,
    with nothing scheduled between its read and its write). A schedule table, driven by
    fakerados's `AfterWrite` and `BeforeRead` hooks, interleaves them at every boundary of
    prepare, head write, complete, init, link and apply. Expected once both have returned: both
    versions present (heads, instance and list entries), listed newest epoch first, `olh.info`
    on the version the class linked last, `olh.ver` its epoch, no pending attr, the log trimmed.
    V5c reuses this writer;
  - **"an apply that loses VD-1's guard retries"** (F5): rgw-go's writer reads `olh.ver` empty,
    the other applies epoch 2, rgw-go's apply of epoch 3 fails EQ, re-reads and lands: `olh.info`
    on epoch 3's version, no pending attr;
  - **"a log of many pages lands in one update"** (re-review 2, Minor 2): a pending log of more
    than the bound times 1000 epochs replays in one `updateOLH`, each page's apply meeting the EQ
    guard on the epoch the page before wrote, with no retry spent;
  - **"an unfinished tail runs again"** (re-review 2, Important 1): the head op lands and the trim
    fails once; `updateOLH` runs V4's tail again without a second head op, and the log ends
    trimmed. The same for an index clear that fails once;
  - **"a versioned write meets a reshard in progress"** (Review Focus 2): the shard set
    resharding (a) between the completion and the link, (b) between the link and the trim, the
    reshard then finishing by moving the bucket to a new index generation with its instance,
    list and OLH entries copied: the write completes on the new shard, with no orphaned instance
    entry, no pending attr and no log entry left; (c) a reshard that outlasts the guard's ten
    waits: the write answers ErrBusyResharding, its pending attr is removed and its instance with
    it when the shard allows, or else is left as radosgw leaves it, which (c) asserts and the
    exclusion records;
  - a link at an old epoch: the instance non-current, no pending attr left; the same link by the
    radosgw-shaped writer leaves its pending attr, with no log entry, as radosgw does;
  - **"an apply that exhausts VD-1's bound keeps the pending attr"** (review N3): every retry of
    rgw-go's apply loses the EQ guard; `setOLH` returns, its LINK entry unapplied, its pending
    attr present and `olh.info` on the previous version; the next `followOLH` applies the entry,
    and the stored `olh.info` then names the version the listing shows current. The spec asserts
    the stored `olh.info`, not the follow's answer, which is the version current before its
    update (V4; V6 re-resolves, VD-11);
  - `expectTag` refused: `errRemovalRefused`, the head and the instance entry present, the list
    entry absent (V8c's re-link starts from this state). With another writer's init between the
    head op and the clear, the log is trimmed and that writer's replay leaves the version. With a
    trim that fails once, `updateOLH` retries it and returns the refusal alone; with one that
    keeps failing, the error comes with the refusal and the entry stays in the log;
  - init's ENOENT (VD-12): the key's last version is unlinked and its OLH cleared between
    `setOLH`'s read and its init; the next attempt finds no head, creates it and links, and the
    write succeeds with its version current;
  - a writer stopped after its link: the next writer's update applies both; a pending attr past
    the timeout is expired by the next follow (`Cluster.SetClock`);
  - `SkipUpdate` leaves the pending attrs for the next update; two concurrent unlinks of one
    instance: one success, one NoSuchKey.
- **Exclusions and registry:** a new exclusion, "rgw-go removes the instance a failed versioned
  write made" (VD-3, VD-5; radosgw leaves it for `bucket check`); a new exclusion, "A versioned
  write retries when the key's OLH head goes between its read and its init" (VD-12), citing the
  registry's "radosgw's versioned write fails when the key's OLH head goes between its read and
  its init"; a new exclusion, "A replay reads the pending log above the head's olh.ver"
  (VD-13): the entries at or below it are already applied to the head, so rgw-go's replays
  skip a refused removal whose trim failed, where radosgw's remove the version, the safer side,
  and a mixed fleet still meets radosgw's behaviour there (V8c's behaviour 5); the registry
  entry for defect 14 (data corruption, v20.2.4, unreproduced) gains that `apply_olh_log`
  reaches it.
- **PR split:** one. **Brief:** about 245 lines.

### Task V5c: driver, conditional links (D1) and `ExpectTag`

- **Layer:** driver. **Files:** create `internal/driver/olh_cond.go` and specs; modify
  `internal/driver/olh_head.go` (`ExpectTag`'s cmpxattr in V4's init). **Cluster:** no.
- **Review:** task review, then V5b's Fable review, which V5c shares (P3).
- **Consumes:** V4's D1 init guard, V5b's `setOLH`, `unlinkObjInstance` and `updateOLH` and its
  radosgw-shaped writer, phase 1's `bucket_list` call on a shard. **Produces:** the condition and
  `ExpectTag` rules inside `setOLH` and `unlinkObjInstance`, consumed by V7a, V7b, V8a and V8c.
- **Behaviour:**
  1. With a condition (D1), each attempt resolves the current version from the head it read
     (`olh.info`'s target, or none, or a delete marker counting as none), evaluates the
     condition, and passes the `olh.info` bytes to V4's init guard. It keeps `V0`, the `olh.ver`
     it read, or 1 when the head had none: epoch 1 is the class's converted plain entry
     ([cls_rgw.cc:1503-1517](https://github.com/ceph/ceph/blob/v19.2.7/src/cls/rgw/cls_rgw.cc#L1503-L1517), [cls_rgw.cc:1630-1644](https://github.com/ceph/ceph/blob/v20.2.4/src/cls/rgw/cls_rgw.cc#L1630-L1644)),
     which the condition already saw. A failed condition answers 412 and removes the instance
     (VD-3). An init that fails the guard because pending attrs remain runs `updateOLH`, backs
     off and retries; past VD-4's bound the attempt drops the `obj_check_attrs_prefix` half of
     V4's guard and keeps the `olh.info` half. The post-link check (B2) then carries D1's
     guarantee, so a pending attr no writer will remove delays the write by the bound and never
     refuses it (review N2). An attempt the `olh.info` guard cancels re-evaluates the condition;
     radosgw's 100 attempts, then EIO, bound the whole loop.
  2. The post-link check (review F1). The init guard serializes rgw-go's conditional writers
     only: an unconditional rgw-go writer or a radosgw writer checks just `olh.idtag`
     ([rgw_rados.cc:7799-7910](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/driver/rados/rgw_rados.cc#L7799-L7910)), so it can init and link between a
     conditional write's init and its link. After its link and before its own replay, the
     conditional writer lists the key's versions on its shard (`bucket_list` with versions, the
     name as prefix and start, that name's entries only), newest first, down to the first entry
     at or below `V0`; `E` is its own instance's epoch there. The write is void when another
     version or marker holds an epoch in (`V0`, `E`), or when the condition matched a version
     (If-Match, a size or a last-modified match) that is no longer listed: an unlink of a key's
     only version leaves no list entry at its epoch. A void write is unlinked through
     `unlinkObjInstance`, which promotes the interloper when the void version was current, and
     answers 412. The listing, not the OLH log, is read because another gateway may have applied
     and trimmed the log. Two conditional writers racing may both answer 412.
  3. With an `ExpectTag` (V8c), each attempt compares the head's `user.rgw.idtag` with it, and a
     mismatch is `op.ErrConcurrentModification` with nothing written; init adds
     `cmpxattr(user.rgw.idtag, EQ, ExpectTag)`, whose ECANCELED makes the next attempt re-read
     and re-check. The cmpxattr goes with D1's guard, ahead of every set in the op, so it sees
     other writers only: init itself sets `user.rgw.idtag` on a head without an OLH tag. A missing
     head reads its tag as empty, so a non-empty `ExpectTag` is a mismatch before init, and an
     empty one matches. Init then sends no cmpxattr: on a missing object `getattr_maybe_cache`
     answers ENOENT, which the cmpxattr returns instead of reading the xattr as empty
     ([PrimaryLogPG.cc:6403-6408](https://github.com/ceph/ceph/blob/v19.2.7/src/osd/PrimaryLogPG.cc#L6403-L6408),
     [PrimaryLogPG.cc:6472-6477](https://github.com/ceph/ceph/blob/v20.2.4/src/osd/PrimaryLogPG.cc#L6472-L6477)).
     The exclusive create stands in for it: a head another writer made first fails the create,
     ECANCELED, and the next attempt's compare refuses. The writer's own replay passes it to
     `removeInstance` for the REMOVE_INSTANCE entries carrying its op tag. On `unlinkObjInstance`
     it guards the removal only; the check before the unlink is V8c's.
- **Specs** (on the emulator, with V5b's radosgw-shaped writer):
  - **"a radosgw writer inits between a conditional write's init and its link"**, both
    interleavings: (i) it links first: the conditional write answers 412, its instance is gone,
    the radosgw-shaped version is current, no pending attr; (ii) it links second: the
    conditional write succeeds, both versions are listed, and the radosgw-shaped one is current;
  - the same two with an unconditional rgw-go writer;
  - If-Match on a key's only version, which another writer deletes by version id between the
    init and the link: 412, and the key has no version;
  - two `If-None-Match: *` rgw-go writers of a fresh key: one succeeds, the other answers 412
    with its instance gone; the same two past the bound, both inited without the pending check:
    at most one commits, and every 412 leaves no instance;
  - **"radosgw's noncurrent transition leaves a pending attr"** (review N2, a mixed fleet): the
    radosgw-shaped writer links a noncurrent version at its old epoch and leaves its pending attr
    with no log entry. A correct conditional write right after (If-Match on the current ETag)
    succeeds once the bound passes; an incorrect one (`If-None-Match: *` on the existing key)
    answers 412; neither answers 409;
  - If-Match on a pre-versioning object: the converted entry at epoch 1 does not void the write;
  - `ExpectTag`: a mismatch before init writes nothing; a write landing before init fails the
    init's guard and the retry refuses; the own replay's removal uses it; on a missing head an
    empty `ExpectTag` inits through the exclusive create, a head created first makes the retry
    refuse, and a non-empty one refuses with nothing written.
- **Exclusions:** none of its own: V7a writes D1's, which states this task's guarantee.
- **PR split:** one. **Brief:** about 205 lines.

### Task V6: driver, reads follow the OLH; attrs on a version

- **Layer:** driver. **Files:** modify `internal/driver/stat.go`, `read.go`, `attrs.go` and
  `internal/op/object.go` (`ObjectState`); specs; edit `docs/differences.md`. **Cluster:** no.
- **Consumes:** V4's `followOLH`, V5a's `getInstanceEntry`, V5b's `updateOLH`. **Produces:**
  `ObjectState.DeleteMarker bool`; after a follow `ObjectState.Key` is the resolved version's
  key, so `Key.Instance` is the version id (the report's `ObjectState.Instance`, N20).
- **Behaviour:**
  1. `StatObject` and `PrefetchObject` are `get_obj_state_impl`
     ([rgw_rados.cc:6260-6437](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/driver/rados/rgw_rados.cc#L6260-L6437),
     [rgw_rados.cc:6874](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/driver/rados/rgw_rados.cc#L6874)): the head's
     `olh.idtag` is kept as the OLH tag; a head with `olh.ver` and no instance named follows to
     the target and returns its state ([rgw_rados.cc:6238-6258](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/driver/rados/rgw_rados.cc#L6238-L6258),
     [rgw_rados.cc:6852](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/driver/rados/rgw_rados.cc#L6852)). When the
     follow ran the update for a pending attr, the head is read once more and the target resolved
     from that read, without a second update (VD-11): radosgw resolves from the head as read
     before the update. The refusal of a head carrying `olh.ver`, in `decodeState`, which
     `readHead` calls, goes.
  2. A current delete marker: `Exists` false, `DeleteMarker` true. `versionId=null` on an OLH
     head without a manifest: not found ([rgw_rados.cc:6429-6433](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/driver/rados/rgw_rados.cc#L6429-L6433)).
     A named instance reads `_:<instance>_<name>` without following.
  3. D2's lookup: a named version whose head is missing, `null` included, is looked up through
     `getInstanceEntry`, so a null delete marker is found behind the version marker (review F4);
     a delete marker's entry sets `DeleteMarker`. Only this path pays for it.
  4. `SetObjectAttrs` on the resolved version is `set_attrs`
     ([rgw_rados.cc:6779-6943](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/driver/rados/rgw_rados.cc#L6779-L6943),
     [rgw_rados.cc:7393](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/driver/rados/rgw_rados.cc#L7393)): `null` cleared, a
     null version without a manifest not found, the version head's write-tag guard, a fresh tag,
     prepare and complete ADD on the instance key with the state's size and the attrs' ETag,
     content type and storage class, the mtime kept. The class's complete resets the instance
     entry to `FLAG_VER` while the list entry keeps CURRENT, which is radosgw's state too. The
     resolution follows the OLH as `modify_obj_attrs` does
     ([rgw_sal_rados.cc:2402-2420](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/driver/rados/rgw_sal_rados.cc#L2402-L2420),
     [rgw_sal_rados.cc:2994](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/driver/rados/rgw_sal_rados.cc#L2994)).
- **Specs** (on the emulator, V3a and V3b): follow to the current version; a current marker; a named
  marker (D2) and a named missing version; null present and absent; a pending log entry a stopped
  writer left is applied by `StatObject`; a read racing the deletion of the current version, whose
  writer stopped between its unlink and its replay, answers the next version, not not-found
  (VD-11); attrs on a noncurrent version leave the current untouched;
  the prefetch's head bytes are the target's; `versionId=null` naming a null delete marker sets
  `DeleteMarker` (D2's 405 for it is V14a's).
- **Exclusions:** a new exclusion, "A read that replays a pending modification answers the version
  current after it" (VD-11), citing the registry's "radosgw's follow_olh answers the version that
  was current before the replay it runs".
- **PR split:** one. **Brief:** about 180 lines.

### Task V7a: driver, versioned PutObject

- **Layer:** driver. **Files:** modify `internal/driver/put.go`, `headwrite.go`; create
  `internal/driver/put_versioned.go` and specs; edit `docs/differences.md` and
  `docs/ceph-upstream-bugs.md`. **Cluster:** no.
- **Review:** task review.
- **Consumes:** V2, V5a's `completeSync`, V5b's `setOLH`, V5c's condition rules, V6's follow (the
  current version's state). **Produces:** the head write's OLH epoch (0: the class assigns; nonzero:
  C11's transition) and the attrs-finalizing call, one per head write, given the bucket record, the
  mtime the write stamps and whether the head write creates the object (radosgw's `PUT_OBJ_CREATE`),
  an identity until L5a fills it.
- **Behaviour:**
  1. The key carries the instance the op chose (V11): non-empty on an enabled bucket, empty
     otherwise.
  2. `versioned_op` ([rgw_rados.cc:3312-3319](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/driver/rados/rgw_rados.cc#L3312-L3319),
     [rgw_rados.cc:3433-3439](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/driver/rados/rgw_rados.cc#L3433-L3439)): versioning enabled, the head at the
     key's oid an OLH, an instance, or a nonzero epoch. A versioned op sets VERSIONED_OP on the
     index op.
  3. Conditions (VD-2): on a versioned op `If-Match` and `If-None-Match` are evaluated against the
     current version, followed through the OLH, a current delete marker counting as no object
     ([rgw_rados.cc:7238-7258](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/driver/rados/rgw_rados.cc#L7238-L7258),
     [rgw_rados.cc:7260-7329](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/driver/rados/rgw_rados.cc#L7260-L7329), called at
     [rgw_rados.cc:3282-3297](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/driver/rados/rgw_rados.cc#L3282-L3297)), on both releases. The id-tag guard
     applies only to an instance-less write ([rgw_rados.cc:3298-3300](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/driver/rados/rgw_rados.cc#L3298-L3300)),
     which phase 1's `guardHead` already carries (`internal/driver/headwrite.go:315-349`), now given
     the current version's state. v19.2.7 evaluates and guards the same way
     ([rgw_rados.cc:3185-3205](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/driver/rados/rgw_rados.cc#L3185-L3205), through
     [rgw_rados.cc:6624-6644](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/driver/rados/rgw_rados.cc#L6624-L6644)
     and
     [rgw_rados.cc:6646-6715](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/driver/rados/rgw_rados.cc#L6646-L6715));
     only v19.2.6, below the floor, evaluated against the new instance (defect 3, fixed by
     ce98cebb815).
  4. Prepare ADD on the instance key; the head at the instance oid. On an OLH head the write sets
     `olh.idtag` again ([rgw_rados.cc:3223-3225](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/driver/rados/rgw_rados.cc#L3223-L3225),
     [rgw_rados.cc:3321](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/driver/rados/rgw_rados.cc#L3321)); the reset keeps `user.rgw.olh.*`
     (`internal/driver/headwrite.go:206-216`).
  5. `completeSync` (D5), then `setOLH` with no marker, no meta, the epoch, and the write's
     condition when it has one, under V5c's rules, the post-link check included (D1)
     ([rgw_rados.cc:3369-3375](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/driver/rados/rgw_rados.cc#L3369-L3375),
     [rgw_rados.cc:3492](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/driver/rados/rgw_rados.cc#L3492)). Every S3 write sends epoch 0
     ([rgw_op.h:2117-2143](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_op.h#L2117-L2143)).
  6. A suspended bucket's key with an OLH becomes the null version: instance empty, the link's
     key the null instance, the head the OLH head. One without an OLH is a plain write with no
     link. A failed head write cancels the index op as in phase 1
     ([rgw_rados.cc:3401-3448](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/driver/rados/rgw_rados.cc#L3401-L3448)).
  7. The driver serves every bucket; object-lock buckets stay refused at the op (VD-6).
- **Specs** (on the emulator, V3a and V3b):
  - a new key on an enabled bucket: instance, list and OLH-data entries, the OLH head's xattrs,
    `olh.ver` "2"; an overwrite: epochs 2 and 3, the first demoted;
  - the first versioned write over a pre-versioning object: the plain entry becomes the null
    version at epoch 1 with a version marker at the plain name, its head keeping its data and
    gaining the OLH xattrs;
  - a suspended null version over an OLH head (the old null data's tails to the GC) and a
    suspended write without an OLH;
  - the condition table on versions under both releases' semantics, and D1's PutObject races:
    two `If-None-Match: *` puts interleaved, one 412 with its instance removed; an
    `If-None-Match: *` put with a radosgw-shaped PUT initing between its init and its link, under
    both link orders (412 when the radosgw-shaped one links first, success when it links second);
  - **"a versioned write never links before its completion's reply"**: a hook holds the
    completion's reply; no link reaches the shard until it is released;
  - an explicit epoch below the current links the version non-current;
  - the attrs-finalizing call runs once per head write with the record, the mtime and the create
    flag.
- **Exclusions and registry:** a new exclusion, "A conditional write to a versioned bucket commits
  only if its condition held when it linked", stating D1 exactly: the condition is evaluated on the
  OLH head; rgw-go's conditional writers serialize on the head's pending attrs, up to VD-4's bounded
  backoff, after which they proceed without that wait; after its link the writer lists the key's
  versions and, when another version or marker took an epoch in between or the version an If-Match
  matched is gone, unlinks its own version and answers 412. A reader can see the voided version
  between its link and its removal; two racing conditional writers may both answer 412; a pending
  attr no writer will remove delays the key's conditional writes by the bound. radosgw evaluates
  once and links unconditionally (defect 4); none for VD-2 on Squid, since v19.2.7 evaluates
  conditions against the current version as v20.2.4 does (ce98cebb815); registry entries for defect
  3 (S3-correctness, v19.2.6 only, below the floor, fixed in v19.2.7) and defect 4 (S3-correctness
  race, both, unreproduced, not reproduced by rgw-go under D1).
- **PR split:** one. **Brief:** about 245 lines.

### Task V7b: driver, versioned CopyObject and CompleteMultipartUpload

- **Layer:** driver. **Files:** modify `internal/driver/copy.go`, `mp_complete.go` and specs.
  **Cluster:** no.
- **Review:** task review.
- **Consumes:** V7a's versioned head write and its V5c condition rules, V6's resolved source state.
- **Behaviour:**
  1. CopyObject's destination takes V7a's path with the instance the op chose, for the shared-tail
     and the streamed copy alike ([rgw_op.cc:5658-5679](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_op.cc#L5658-L5679);
     [rgw_sal_rados.cc:2687-2717](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/driver/rados/rgw_sal_rados.cc#L2687-L2717) sets the epoch on the write;
     the destination instance at [rgw_op.cc:6142](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_op.cc#L6142)). The source is the state the op
     read through V6, a named version or the current one. The OLH xattrs stay stripped from a copy
     into a bucket that is not versioning-enabled (`internal/driver/copy.go:149-152`).
  2. CompleteMultipartUpload's assembled head takes V7a's path
     ([rgw_sal_rados.cc:3636](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/driver/rados/rgw_sal_rados.cc#L3636); the instance at
     [rgw_op.cc:6462-6469](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_op.cc#L6462-L6469), [rgw_op.cc:7288](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_op.cc#L7288)), with its
     condition under D1. `attrMPCompletionInstance` carries the instance
     (`internal/driver/mp_complete.go:351`, `internal/driver/mp_complete.go:397`). The
     versioning refusal at `internal/driver/mp_complete.go:269-271` goes. Parts are never
     versioned ([rgw_putobj_processor.cc:372](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/driver/rados/rgw_putobj_processor.cc#L372)).
- **Specs** (on the emulator): a copy with a source version id; a copy into an enabled bucket makes
  a new version; a copy whose source's current is a delete marker is NoSuchKey; a shared-tail copy
  of a version takes references under the new instance's tag; a completion on an enabled bucket
  makes a version and records its instance; a completion with `If-None-Match: *` against a current
  version answers 412 and leaves no instance.
- **Exclusions:** none of its own (V11 retires "CompleteMultipartUpload sends no
  x-amz-version-id").
- **PR split:** one. **Brief:** about 150 lines.

### Task V8a: driver, versioned DeleteObject

- **Layer:** driver. **Files:** modify `internal/driver/delete.go`, `internal/op/object.go`
  (the `DeleteObject` signature, `DeleteParams`, `DeleteResult`), memstore's delete, and the
  regenerated `opfakes` and `driverfakes`; create `internal/driver/delete_versioned.go` and specs;
  edit `docs/differences.md` and `docs/ceph-upstream-bugs.md`. **Cluster:** no.
- **Consumes:** V2, V5a's `getInstanceEntry`, V5b's `setOLH` and `unlinkObjInstance`, V5c's
  condition rules, V6. **Produces:** the Seams table's `DeleteObject`, `DeleteResult` and
  `DeleteParams` fields (`MarkerOwner`, `SkipOLHUpdate`, and the `Expect` field, whose behaviour
  is V8c's).
- **Behaviour:**
  1. The versioned branch runs when the bucket is versioned, enabled or suspended
     ([rgw_rados.cc:5833-5968](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/driver/rados/rgw_rados.cc#L5833-L5968),
     [rgw_rados.cc:6445-6577](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/driver/rados/rgw_rados.cc#L6445-L6577)). A never-versioned bucket keeps
     phase 1's path. The refusals at the top of `DeleteObject` go.
  2. The branch is chosen on the request's instance as it arrived, before any clearing, as radosgw
     tests the original key ([rgw_rados.cc:5841](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/driver/rados/rgw_rados.cc#L5841), tested at
     [rgw_rados.cc:5853](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/driver/rados/rgw_rados.cc#L5853);
     [rgw_rados.cc:6453](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/driver/rados/rgw_rados.cc#L6453),
     [rgw_rados.cc:6465](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/driver/rados/rgw_rados.cc#L6465)). A request without a `versionId` writes a
     delete marker. A request with one, `null` included, removes that version and never writes a
     marker; `null` becomes the empty instance only for the index ops and the head read that follow
     ([rgw_rados.cc:5844-5846](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/driver/rados/rgw_rados.cc#L5844-L5846),
     [rgw_rados.cc:6456-6458](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/driver/rados/rgw_rados.cc#L6456-L6458)).
  3. Without a `versionId`: the marker's instance is random unless the bucket is suspended, where
     it is the null marker ([rgw_rados.cc:5853-5869](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/driver/rados/rgw_rados.cc#L5853-L5869)); the result is
     the instance or `null` with `DeleteMarker` true; the marker's meta carries `MarkerOwner` and
     the delete time ([rgw_rados.cc:5871-5880](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/driver/rados/rgw_rados.cc#L5871-L5880)). The conditions are
     checked against the current version ([rgw_rados.cc:6494-6509](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/driver/rados/rgw_rados.cc#L6494-L6509),
     VD-2) and go into `setOLH` as its condition, so V5c's rules, the post-link check included,
     make a conditional marker atomic; then `setOLH` as a marker with `UnmodifiedSince`
     ([rgw_rados.cc:5899-5901](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/driver/rados/rgw_rados.cc#L5899-L5901)). A marker on a marker is allowed.
  4. With a `versionId`: the version's entry through `getInstanceEntry`
     ([rgw_rados.cc:5908](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/driver/rados/rgw_rados.cc#L5908),
     [rgw_rados.cc:10192](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/driver/rados/rgw_rados.cc#L10192)): one `bi_get` for
     a named instance, and for `null` V5a's three reads in `read_key_entry`'s order, so a
     converted key yields its null version, data or marker, never the plain version-marker entry
     (review F4). ENOENT is NoSuchKey. The conditions are checked against that entry's meta
     ([rgw_rados.cc:5913-5942](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/driver/rados/rgw_rados.cc#L5913-L5942),
     [rgw_rados.cc:6520-6554](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/driver/rados/rgw_rados.cc#L6520-L6554)). The result is the version id, `null`
     for the null version, with `DeleteMarker` the entry's. Then `unlinkObjInstance`
     ([rgw_rados.cc:5945-5952](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/driver/rados/rgw_rados.cc#L5945-L5952)), whose replay removes a data head.
     radosgw reads `null` through one `bi_get` of the plain key, so on a converted key it compares
     the conditions with the version marker's empty meta and reports `DeleteMarker` false for a
     null delete marker (defect 16).
  5. `SkipOLHUpdate` passes `SkipUpdate` (VD-8).
- **Specs** (on the emulator):
  - a marker on an enabled and on a suspended bucket (random and `null` ids); a marker on a
    marker; deleting a noncurrent version, the current one (the next promoted), the last one (the
    OLH removed), a marker's instance (the marker gone, `DeleteMarker` true in the result), the
    null version; a missing instance; the conditions on both paths under both releases'
    semantics; `SkipOLHUpdate` leaving the pending attrs;
  - **"`versionId=null` never writes a marker"**: on an enabled and on a suspended bucket, with a
    null version and without one (NoSuchKey);
  - **"`versionId=null` on a converted key"**: If-Match with the pre-versioning object's ETag
    succeeds and a wrong one answers 412; If-Match, size and last-modified of a listed null version
    all pass, the case C10b's noncurrent expiration needs; a null delete marker's removal reports
    `DeleteMarker` true;
  - a conditional marker with a radosgw-shaped writer linking between its init and its link
    (V5c): 412 and no marker.
- **Exclusions and registry:** D8's amendment of both `bi_*` sentences in `docs/differences.md`
  (N11 of the notes), with D8's widened wording; the rgw-rs session is told, as
  `docs/differences.md` requires. A registry entry for defect 16 (S3-correctness, both floors,
  unreproduced) and an exclusion, "A versioned delete of versionId=null checks the null version
  itself".
- **PR split:** one. **Brief:** about 220 lines.

### Task V8c: driver, `DeleteParams.Expect`

- **Layer:** driver. **Files:** modify `internal/driver/delete_versioned.go` and specs; edit
  `docs/differences.md`. **Cluster:** no.
- **Consumes:** V8a, V5b's `errRemovalRefused` and its old-epoch link, V5c's `ExpectTag`.
  **Produces:** `Expect`'s behaviour as the Seams table gives it, consumed by L4 and C10b.
- **Behaviour:**
  1. `Expect` is one check, the head's write tag: `user.rgw.idtag` must still hold the bytes
     `Expect` read, an absent xattr reading as empty (string-mode `cmpxattr` EQ matches an absent
     xattr to ""). A mismatch is `op.ErrConcurrentModification`.
  2. With a `versionId`: the version's head is checked before the unlink, and a mismatch writes
     nothing. The unlink then passes `Expect`'s bytes as `olhUnlink.ExpectTag`, so the own
     replay removes the head only under them.
  3. Without a `versionId` on a suspended bucket, `Expect` names the null version the null marker
     replaces. Its data is colocated with the OLH head (§2.1), and the class unlinks its list entry
     and logs its removal when the null marker links ([cls_rgw.cc:1705-1734](https://github.com/ceph/ceph/blob/v19.2.7/src/cls/rgw/cls_rgw.cc#L1705-L1734),
     [cls_rgw.cc:1808-1810](https://github.com/ceph/ceph/blob/v19.2.7/src/cls/rgw/cls_rgw.cc#L1808-L1810); [cls_rgw.cc:1846-1875](https://github.com/ceph/ceph/blob/v20.2.4/src/cls/rgw/cls_rgw.cc#L1846-L1875),
     [cls_rgw.cc:1949-1951](https://github.com/ceph/ceph/blob/v20.2.4/src/cls/rgw/cls_rgw.cc#L1949-L1951)). `Expect`'s bytes go in as `setOLH`'s `ExpectTag`
     (V5c): each attempt checks the head it read, and the attempt's init op, the head op of the
     marker's write that carries its pending attr, compares them too. A null write that landed first
     is refused, not retried over.
  4. A refused removal (review F3). The own replay's guarded removal finds the head rewritten (a
     retention, an ACL, a new null write) after the unlink or the marker's link. The class has
     then removed the version's list entry, while its instance entry and head stay
     ([cls_rgw.cc:1867-2018](https://github.com/ceph/ceph/blob/v19.2.7/src/cls/rgw/cls_rgw.cc#L1867-L2018), [cls_rgw.cc:2002-2159](https://github.com/ceph/ceph/blob/v20.2.4/src/cls/rgw/cls_rgw.cc#L2002-L2159);
     V5b's `errRemovalRefused`). Left so, the version is readable and deletable by its id but
     absent from ListObjectVersions and from lifecycle's listings. V8c acts only on a final
     refusal, `errRemovalRefused` returned without an error (V5b B5). A refusal returned with an
     error leaves the removal in the log, where a later replay can still remove the version, so
     V8c re-links nothing and returns that error: a re-link then would list a version whose head
     that replay removes. V4's not-final, not-retryable outcome, the writer's entries kept in the
     log of an OLH entry another writer's link re-tagged, is the same: V8c re-links nothing, and
     that writer's replay removes the version consistently, which is behaviour 5's second window.

     A final refusal does not prove the version survived either (re-review 2, Important 2).
     Another reader's replay, or a radosgw gateway's, that read the log after the unlink removes
     the version guarded only on the write tag it reads itself, and that removal can land between
     the own refusal and the own head op. So before any re-link, on either path, V8c confirms
     through `getInstanceEntry` that the version's instance entry is still there; when it is
     gone, V8c re-links nothing. Otherwise it re-links the version with `setOLH`, not a marker:
     - when it was noncurrent, at its own `versioned_epoch`: the class writes it back non-current
       with its list entry (V5b B2);
     - when it was current, at epoch 0, so it is current again at a fresh epoch, and the version
       the unlink promoted is demoted. V4's init guard holds the `olh.info` bytes the unlink's
       replay left and no pending attrs. If another writer has moved the head since, the re-link
       falls back to the version's own epoch, non-current, behind that writer's version, after
       first resetting the version's instance record (review N1). The unlink left that record
       flagged CURRENT, and the old-epoch link's `write(epoch, false)` adds `FLAG_VER` without
       clearing anything ([cls_rgw.cc:1410-1427](https://github.com/ceph/ceph/blob/v19.2.7/src/cls/rgw/cls_rgw.cc#L1410-L1427),
       [cls_rgw.cc:1537-1554](https://github.com/ceph/ceph/blob/v20.2.4/src/cls/rgw/cls_rgw.cc#L1537-L1554)), so it would write a second list entry of the
       name flagged current. The reset is the index ADD V6's `SetObjectAttrs` performs on an
       instance key, prepare then complete with the entry's own meta as `getInstanceEntry`
       re-reads it: the class's complete keeps only `FLAG_VER` and writes the instance key alone
       ([cls_rgw.cc:1062-1064](https://github.com/ceph/ceph/blob/v19.2.7/src/cls/rgw/cls_rgw.cc#L1062-L1064), [cls_rgw.cc:1197-1199](https://github.com/ceph/ceph/blob/v20.2.4/src/cls/rgw/cls_rgw.cc#L1197-L1199)).
       The invariant either way: exactly one entry of the name is flagged current.
     - on the null-marker path, the null data entry re-links the same way, the reset included,
       since the marker's link left the null data record flagged current too, and the class's
       null pair then removes the marker's list and instance entries. One record, `(name, "")`,
       serves every null write, so this path has a guard step the named path does not (review
       N4): before the reset and the fallback, V8c re-reads the null data record through
       `getInstanceEntry`. When its `versioned_epoch` is no longer the one V8c read when the
       removal was refused, a newer null write owns the key and is already listed and current;
       V8c resets and re-links nothing. A versioned write of a new instance leaves that epoch
       unchanged, so it still takes the reset and the fallback. A refused named version is
       re-listed only by V8c, so the named path needs no epoch check; the existence check above
       covers both paths.
     The delete then answers `op.ErrConcurrentModification`.
  5. Two windows stay, both radosgw's own: a writer that inits after the epoch-0 re-link's init
     and links before it ends below the restored version; and a replay by another reader, which
     does not know `Expect`, removes what it reads, as radosgw's does. The second lasts until the
     writer's own replay has landed with its trim or clear (V4's `olhIndex` seam): it covers a
     replay by another reader running alongside the own one, and one after the own head op failed
     and its retry never landed. The own replay runs straight after its link. A race stays too,
     rgw-go's own since radosgw never re-links. A replay running alongside the own one, which read
     the own entries before the own tail dropped them, can land its removal at any time after the
     existence check, before the re-link's link or after it, and leave a list entry for a version
     with no head. The race lasts until that replay's removal lands, which V8c cannot bound.

     A replay of a re-tagged OLH entry's kept pending log (V4's `olhIndex` seam) adds no case. A
     re-tag needs `pending_removal`, which only the unlink of the last version sets
     ([cls_rgw.cc:1966](https://github.com/ceph/ceph/blob/v19.2.7/src/cls/rgw/cls_rgw.cc#L1966),
     [cls_rgw.cc:2113](https://github.com/ceph/ceph/blob/v20.2.4/src/cls/rgw/cls_rgw.cc#L2113)),
     and an init with fresh tags, which needs the head gone. The first replay to land on that
     fresh head reads from marker 0, rgw-go's for want of an `olh.ver` (VD-13) and radosgw's always,
     and runs its removals before its head op and its trim. So a replay that later reads from
     above the own entries, or trims them, comes after one that removed the version, and the
     existence check finds it gone.

     L4 and C10b judge these against their threat models.
- **Specs** (on the emulator):
  - a mismatch before the unlink: nothing written;
  - **"a refused removal leaves the version listed"**: an attr write lands between the unlink
    and the removal. The delete answers `op.ErrConcurrentModification`; the head (with its new
    write tag), the instance entry and the list entry all exist; no pending attr; the log
    trimmed; ListObjectVersions lists it. A noncurrent version is back at its original epoch with
    `olh.info` unchanged. A current one is current again at a fresh epoch, with the version the
    unlink promoted demoted and `olh.info` on the restored one;
  - a refusal returned with an error (the same, with a trim that keeps failing): no re-link, the
    delete returns the error, and the removal stays in the log;
  - **"another replay removes the refused version before the re-link"** (re-review 2, Important
    2): a replay alongside, by a reader that read the log after the unlink, removes the version
    between the own refusal and the own head op. The own replay returns a final refusal;
    `getInstanceEntry` finds no instance entry, so V8c re-links nothing, no list entry is
    written for a version with no head, and the delete answers `op.ErrConcurrentModification`;
  - **"exactly one current entry after a fallback re-link"** (review N1): the same with a version
    another writer links and applies between the unlink and the re-link. That version stays
    current; the refused one is listed non-current at its own epoch; exactly one entry of the name
    carries `FLAG_CURRENT`; the refused version's instance record carries `FLAG_VER` only; a
    listing without versions shows the key once, as the other writer's version. The same on the
    null-marker path;
  - **"a second null write during the null-marker fallback keeps the key current"** (review N4):
    on the null-marker path, null PutObject P1 lands between the marker's init and its link, the
    removal is refused, and null PutObject P2 links and applies before the epoch-0 re-link. The
    delete answers `op.ErrConcurrentModification` without resetting or re-linking; P2's list
    entry stays at its epoch, flagged current; exactly one entry of the name carries
    `FLAG_CURRENT`; `olh.info` names P2; a listing without versions shows the key once, as P2;
  - **"a null write between the expectation and the null marker"**: on a suspended bucket whose
    current version is the null version, the caller reads it as `Expect`; a suspended PutObject
    of the same key lands (its head written, completed and linked) before the delete's init; the
    delete answers `op.ErrConcurrentModification`, no marker is linked, and the new null version
    survives with its head, instance and list entries. The same with an attr-only write
    (PutObjectAcl on the null version, which draws a fresh write tag);
  - the null write landing after the marker's init and before its link, under both link orders:
    the delete answers `op.ErrConcurrentModification`, and the new null version ends current with
    its head, instance and list entries, and no marker.
- **Exclusions:** "A null delete marker can be conditional on the null version it replaces" and
  "A refused versioned removal re-links the version, unless a newer null write owns the null
  key": radosgw has no such check; the exclusion
  names the two windows of behaviour 5.
- **PR split:** one. **Brief:** about 225 lines.

### Task V8b: driver, the admin removals on versioned buckets

- **Layer:** driver. **Files:** modify `internal/driver/purge.go`, `bucketadmin.go` and specs.
  **Cluster:** no.
- **Consumes:** V8a's `DeleteObject`, V9's marker instance.
- **Behaviour:**
  1. The object removal deletes the plain key with the bucket's versioning status, so a versioned
     bucket gets a delete marker, with an empty owner: `RadosObject::delete_object` sets none
     ([rgw_bucket.cc:148-161](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/driver/rados/rgw_bucket.cc#L148-L161),
     [rgw_bucket.cc:149-162](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/driver/rados/rgw_bucket.cc#L149-L162);
     [rgw_sal_rados.cc:2928-2949](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/driver/rados/rgw_sal_rados.cc#L2928-L2949),
     [rgw_sal_rados.cc:3766-3787](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/driver/rados/rgw_sal_rados.cc#L3766-L3787)).
  2. The purges list with versions, unordered, and remove each entry by its exact version
     ([rgw_sal_rados.cc:362-364](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/driver/rados/rgw_sal_rados.cc#L362-L364),
     [rgw_sal_rados.cc:379-381](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/driver/rados/rgw_sal_rados.cc#L379-L381)): a version or a marker by its
     instance, and the empty instance of a versioned entry as `null`, so a purge never writes a
     marker and ends with an empty index. The task reads how radosgw's listing reports a null
     version's instance and records any difference as an exclusion.
  3. Object lock is not checked on either path (P2, the owner, 2026-10-13).
- **Specs** (on the emulator): the object removal on an enabled, a suspended and a lock bucket; a
  purge of a bucket holding versions, markers, a null version and a pre-versioning object leaves no
  index entry and no head, paging a key whose versions span pages.
- **Exclusions:** none here; V12b, which serves the routes, writes them.
- **PR split:** one. **Brief:** about 120 lines.

### Task V9: driver, listings with versions

- **Layer:** driver. **Files:** modify `internal/driver/list.go`, `internal/op/bucket.go` and
  specs; edit `docs/differences.md`. **Cluster:** no.
- **Consumes:** V0's `Reply`, V3a's emulated list, V5a's `getInstanceEntry`. **Produces:**
  `ListObjectsParams.MarkerInstance`, `ListObjectsResult.NextMarkerInstance`,
  `ObjectEntry.VersionedEpoch`, `ObjectEntry.Category`.
- **Behaviour:**
  1. The marker's name and instance reach the class's start key on the ordered and the
     unordered listing; `null` is the empty instance. The class resolves it
     ([cls_rgw.cc:358-390](https://github.com/ceph/ceph/blob/v19.2.7/src/cls/rgw/cls_rgw.cc#L358-L390), [cls_rgw.cc:408](https://github.com/ceph/ceph/blob/v20.2.4/src/cls/rgw/cls_rgw.cc#L408)): a key
     marker without a version lists that key's versions again, as S3 does; a stale version id
     skips the rest of its key.
  2. The next marker is the last entry visited, name and instance
     ([rgw_rados.cc:2011-2014](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/driver/rados/rgw_rados.cc#L2011-L2014)); the unordered listing's likewise
     ([rgw_rados.cc:2194](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/driver/rados/rgw_rados.cc#L2194),
     [rgw_rados.cc:2284](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/driver/rados/rgw_rados.cc#L2284)).
  3. Advance-and-retry: on -EFBIG the shard is listed again from the marker in V0's reply
     ([cls_rgw_client.cc:99-110](https://github.com/ceph/ceph/blob/v19.2.7/src/cls/rgw/cls_rgw_client.cc#L99-L110),
     [cls_rgw_client.cc:161-166](https://github.com/ceph/ceph/blob/v19.2.7/src/cls/rgw/cls_rgw_client.cc#L161-L166);
     [svc_bi_rados.cc:948-965](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/services/svc_bi_rados.cc#L948-L965)).
  4. `IsLatest`, `DeleteMarker` and `Key.Instance` are filled already
     (`internal/driver/list.go:241-262`); `VersionedEpoch` and `Category` are copied from the
     entry for lifecycle.
  5. A marker instance of `null` whose null version is a delete marker: the class resolves
     `null` to the null data key only and, finding none, starts past every version of the key
     ([cls_rgw.cc:358-390](https://github.com/ceph/ceph/blob/v19.2.7/src/cls/rgw/cls_rgw.cc#L358-L390), [cls_rgw.cc:408](https://github.com/ceph/ceph/blob/v20.2.4/src/cls/rgw/cls_rgw.cc#L408)), so radosgw
     resumes a page that ended on a null marker after the key (defect 17). rgw-go asks
     `getInstanceEntry` whether `null` is a marker; if it is, it lists from the key without an
     instance and skips the entries up to and including that marker.
- **Specs** (on the emulator, V3a's list): markers without an instance, with `null`, with an
  existing and with a stale instance; an unordered listing with versions paging inside one key; a
  non-versions listing over more than eight reads of markers and noncurrent versions completes;
  `NextMarkerInstance` on a marker entry; a page ending on a null delete marker resumes at that
  key's next version.
- **Exclusions and registry:** retires "A shard that answers advance-and-retry fails an ordered
  listing" (with V0); a new exclusion and a registry entry for defect 17 (S3-correctness, both
  floors, unreproduced).
- **Leads V9 settles** (V3a's review, not yet traced past the class): V9's brief traces both at
  v19.2.7 and v20.2.4, registers what is a defect, and decides what rgw-go's `checkDiskState`
  suggests for a version's list entry. V5a's D5, a versioned write awaiting its completion
  before its link, is why rgw-go's own writes leave neither.
  1. A listing calls `check_disk_state` for any entry it lists with a pending map
     ([rgw_rados.cc:10019-10031](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/driver/rados/rgw_rados.cc#L10019-L10031),
     [rgw_rados.cc:10279-10287](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/driver/rados/rgw_rados.cc#L10279-L10287);
     [rgw_rados.cc:10743-10755](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/driver/rados/rgw_rados.cc#L10743-L10755),
     [rgw_rados.cc:11005-11013](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/driver/rados/rgw_rados.cc#L11005-L11013)),
     and `check_disk_state` suggests it under the listed entry's own key, with no case for a
     version
     ([rgw_rados.cc:10519-10671](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/driver/rados/rgw_rados.cc#L10519-L10671),
     [rgw_rados.cc:11247-11399](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/driver/rados/rgw_rados.cc#L11247-L11399)).
     `rgw_dir_suggest_changes` applies the change under `encode_obj_index_key`
     ([cls_rgw.cc:2249-2250](https://github.com/ceph/ceph/blob/v19.2.7/src/cls/rgw/cls_rgw.cc#L2249-L2250),
     [cls_rgw.cc:2419-2420](https://github.com/ceph/ceph/blob/v20.2.4/src/cls/rgw/cls_rgw.cc#L2419-L2420)),
     which for a version is its instance key
     ([cls_rgw.cc:339-346](https://github.com/ceph/ceph/blob/v19.2.7/src/cls/rgw/cls_rgw.cc#L339-L346),
     [cls_rgw.cc:389-396](https://github.com/ceph/ceph/blob/v20.2.4/src/cls/rgw/cls_rgw.cc#L389-L396)).
     So a suggestion for a version reaches only its instance entry, never the list entry radosgw
     listed, and a list entry carrying a pending map may never be repaired.
  2. A null version's list entry has an empty instance, so the same `encode_obj_index_key`
     keys its suggestion to the plain key, which on a converted name is the version marker.
     Whether the class then updates or removes the marker, given its index version check and
     the marker's state
     ([cls_rgw.cc:2309-2316](https://github.com/ceph/ceph/blob/v19.2.7/src/cls/rgw/cls_rgw.cc#L2309-L2316),
     [cls_rgw.cc:2479-2486](https://github.com/ceph/ceph/blob/v20.2.4/src/cls/rgw/cls_rgw.cc#L2479-L2486)),
     is untraced.
- **PR split:** one. **Brief:** about 175 lines.

### Task V10: op and s3, PutBucketVersioning and GetBucketVersioning

- **Layer:** op and handler. **Files:** create `internal/op/bucketversioning.go`,
  `internal/s3/bucketversioning.go` and specs; bind the two routes in S2's versioning route-set
  file; add `Request.MFAVerified bool` to `internal/op/request.go` (false until V13d sets it);
  edit `docs/differences.md`; then `hack/admin/deselect-phase2.txt` and the admin ledgers.
  **Cluster:** yes, for the recording PR only.
- **Security boundary:** the document parser and the MFA rules face clients; adversarial review
  applies to them (PP-14).
- **Consumes:** S2, V2's helpers, phase 1's `RetryRacedBucketWrite`, `verifyBucketAction` and
  `PutBucketInfo`. **Produces:** the object-lock refusal L2 relies on.
- **Behaviour:**
  1. Permission: bucket tags into the environment when a policy asks, then
     `s3:PutBucketVersioning` ([rgw_op.cc:2759-2770](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_op.cc#L2759-L2770),
     [rgw_op.cc:2991](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_op.cc#L2991)).
  2. The document: the body up to `rgw_max_put_param_size`. An unparsable body, or one without
     `VersioningConfiguration`, is 400 MalformedXML, AWS's answer under D16 (global: where the
     status or error code a client sees differs, rgw-go follows AWS). radosgw answers -EINVAL,
     400 InvalidArgument, on both paths ([rgw_rest_s3.cc:2228-2239](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_rest_s3.cc#L2228-L2239),
     [rgw_rest_s3.cc:2324-2335](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_rest_s3.cc#L2324-L2335)). `Status` must be Enabled or Suspended and
     `MfaDelete` Enabled or Disabled; radosgw answers InvalidArgument for any other value
     ([rgw_rest_s3.cc:2179-2269](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_rest_s3.cc#L2179-L2269), [rgw_rest_s3.cc:2307](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_rest_s3.cc#L2307)). The
     implementer confirms AWS's code for an invalid value from AWS's PutBucketVersioning
     documentation and follows it under D16, quoting it in the task notes (PP-2).
  3. Execute ([rgw_op.cc:2777-2860](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_op.cc#L2777-L2860), [rgw_op.cc:3009](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_op.cc#L3009)):
     NoSuchBucket; on an object-lock bucket any status but Enabled is 409 InvalidBucketState,
     "bucket versioning cannot be disabled on buckets with object lock enabled"
     ([rgw_op.cc:2788-2793](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_op.cc#L2788-L2793), [rgw_op.cc:3020-3025](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_op.cc#L3020-L3025)). MFA
     ([rgw_op.cc:2795-2817](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_op.cc#L2795-L2817), [rgw_op.cc:3032-3046](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_op.cc#L3032-L3046)): an
     `MfaDelete` equal to the bucket's flag is dropped; changing it needs `MFAVerified`; with MFA
     on, flipping Enabled and Suspended needs it too; the refusal is 403 AccessDenied
     (`-ERR_MFA_REQUIRED`, [rgw_common.cc:96](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_common.cc#L96)).
  4. Under `RetryRacedBucketWrite`: the MFA flag set or cleared; Enabled sets `BUCKET_VERSIONED`
     and clears `BUCKET_VERSIONS_SUSPENDED`; Suspended sets both; `PutBucketInfo` writes the
     instance with its cache notify ([rgw_op.cc:2828-2849](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_op.cc#L2828-L2849)). No index entry
     changes.
  5. GetBucketVersioning ([rgw_op.cc:2729-2757](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_op.cc#L2729-L2757), [rgw_op.cc:2979](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_op.cc#L2979)):
     `s3:GetBucketVersioning`; NoSuchBucket; `Status` and `MfaDelete` only when the bucket was
     ever versioned, else an empty `VersioningConfiguration`
     ([rgw_rest_s3.cc:2160-2177](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_rest_s3.cc#L2160-L2177), [rgw_rest_s3.cc:2255](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_rest_s3.cc#L2255)).
  6. Routes: the existing `get_bucket_versioning` and `set_bucket_versioning` rows
     (`internal/s3/dispatch.go:131`, `internal/s3/dispatch.go:161`, the signed-payload form at
     `internal/s3/dispatch.go:319`).
- **Specs:** the parse table (MalformedXML for an unparsable body and for a missing
  `VersioningConfiguration`); the flag transitions from each state; the lock refusal; the MFA
  table (unchanged value dropped, change unverified refused, flip with MFA on unverified refused,
  verified accepted); the three GET documents; the cache notify sent; the actions through the
  policy evaluator.
- **Exclusions:** retires "PutBucketVersioning answers 501 until a later phase"; a new one,
  "PutBucketVersioning answers MalformedXML for a document that does not parse": radosgw answers 400
  InvalidArgument from `get_params`' -EINVAL ([rgw_rest_s3.cc:2228-2239](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_rest_s3.cc#L2228-L2239),
  [rgw_rest_s3.cc:2324-2335](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_rest_s3.cc#L2324-L2335)), and rgw-go answers AWS's 400 MalformedXML (D16). The
  same entry covers invalid `Status` and `MfaDelete` values if AWS's code for them differs.
- **PR split:** (1) op and s3; (2) the recording: the `enable_versioning` line out of
  `hack/admin/deselect-phase2.txt`, both admin ledgers re-recorded with `make admin-record`, landed
  through the controller. **Brief:** about 190 lines.

### Task V11: op and s3, versioned writes

- **Layer:** op and handler. **Files:** modify `internal/op/putobject.go`, `copyobject.go`,
  `completemultipart.go`, the append op; create `internal/op/version.go`; modify
  `internal/s3/putobject.go`, `copyobject.go`, `multipart.go` and specs; edit `docs/differences.md`
  and `docs/ceph-upstream-bugs.md`. **Cluster:** no.
- **Consumes:** V7a, V7b, V2. **Produces:** `func VersionForWrite(r *Request) string`.
- **Behaviour:**
  1. `VersionForWrite`: a new instance when the bucket's versioning is enabled, else empty; the
     request's `versionId` is ignored on PutObject, on CopyObject's destination and on
     CompleteMultipartUpload (D3)
     ([rgw_op.cc:4278-4285](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_op.cc#L4278-L4285), [rgw_op.cc:4495](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_op.cc#L4495); copy
     [rgw_op.cc:5576-5580](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_op.cc#L5576-L5580), [rgw_op.cc:6142](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_op.cc#L6142); completion
     [rgw_op.cc:6462-6469](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_op.cc#L6462-L6469), [rgw_op.cc:7288](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_op.cc#L7288)). POST object calls
     it (BC-32).
  2. An append to a bucket that was ever versioned is 409 InvalidBucketState
     ([rgw_op.cc:4268-4272](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_op.cc#L4268-L4272), [rgw_op.cc:4481-4485](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_op.cc#L4481-L4485)).
  3. Headers (D4): PutObject and CompleteMultipartUpload send `x-amz-version-id`, `null` when the
     bucket was ever versioned and the instance is empty, nothing on a never-versioned bucket;
     radosgw sends only a non-empty id ([rgw_rest_s3.cc:2756-2762](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_rest_s3.cc#L2756-L2762),
     [rgw_rest_s3.cc:4111](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_rest_s3.cc#L4111); [rgw_rest_s3.cc:2912-2920](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_rest_s3.cc#L2912-L2920),
     [rgw_rest_s3.cc:4609](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_rest_s3.cc#L4609)). CopyObject sends `x-amz-version-id` for the
     destination and `x-amz-copy-source-version-id` for the source read, by the same `null`
     rule; radosgw sends neither ([rgw_rest_s3.cc:3596-3633](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_rest_s3.cc#L3596-L3633),
     [rgw_rest_s3.cc:3873](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_rest_s3.cc#L3873)).
  4. The 501 gates (N21) narrow to object lock (VD-6) on these ops; this task adds the narrowed
     gate, and later op tasks switch their own call sites to it. Whichever of V11 and BC-32 lands
     second switches `internal/op/postobject.go` to it.
- **Specs:** `VersionForWrite` on never-versioned, enabled and suspended buckets, with and
  without a `versionId`; the append refusal; the header table for each op and state; a copy from
  a named source version; a lock bucket still 501.
- **s3-tests:** tests for D3 and D4 (the copy headers, `null` on a suspended PUT) go into
  jhoblitt/ceph's `rgw-go-s3tests` branch; the pin bump is its own change.
- **Exclusions and registry:** new exclusions for D3 and D4's write side; "Writes to a versioned
  or object-lock bucket answer 501" narrowed to object lock; "CompleteMultipartUpload sends no
  x-amz-version-id" retired; registry entries for defect 5 and defect 8's write side
  (S3-correctness, both, unreproduced) and defect 9's rgw-go line updated.
- **PR split:** (1) op and s3; (2) the s3-tests PR; (3) the pin bump. **Brief:** about 180 lines.

### Task V12a: op and s3, versioned DeleteObject and DeleteObjects

- **Layer:** op and handler. **Files:** modify `internal/op/deleteobject.go`, `deleteobjects.go`,
  `internal/s3/deleteobject.go`, `deleteobjects.go` and specs; edit `docs/differences.md`.
  **Cluster:** no.
- **Security boundary:** the MFA checks are authorization; adversarial review applies (PP-14).
- **Consumes:** V8a, V10's `Request.MFAVerified`, V13d (which sets it), V11's narrowed gate.
- **Behaviour:**
  1. DeleteObject's permission ([rgw_op.cc:5138-5166](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_op.cc#L5138-L5166),
     [rgw_op.cc:5528-5556](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_op.cc#L5528-L5556)): `s3:DeleteObjectVersion` when an instance is named
     ([rgw_op.cc:5144-5151](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_op.cc#L5144-L5151)); on an MFA bucket a named instance without
     `MFAVerified` is 403 AccessDenied ([rgw_op.cc:5158-5163](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_op.cc#L5158-L5163),
     [rgw_op.cc:5548-5553](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_op.cc#L5548-L5553)), replacing the unconditional refusal
     (`internal/op/deleteobject.go:106-116`).
  2. Execute ([rgw_op.cc:5173-5330](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_op.cc#L5173-L5330), [rgw_op.cc:5563](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_op.cc#L5563)): the state
     read follows the OLH; `MarkerOwner` is the requester; a lost race is 204
     ([rgw_op.cc:5305-5307](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_op.cc#L5305-L5307)). L4 later adds its lock check between the read and the
     delete; until then a lock bucket is 501 (VD-6).
  3. The response ([rgw_rest_s3.cc:3485-3500](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_rest_s3.cc#L3485-L3500),
     [rgw_rest_s3.cc:3745](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_rest_s3.cc#L3745)): NoSuchKey is 204; `x-amz-version-id` when the result
     has one; `x-amz-delete-marker: true` when it is a marker.
  4. DeleteObjects ([rgw_op.cc:7019-7119](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_op.cc#L7019-L7119), [rgw_op.cc:7921](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_op.cc#L7921)): on
     an MFA bucket, any key naming a version without `MFAVerified` refuses the whole request,
     main's test, which v19.2.6 had, on both releases; both floors invert it
     ([rgw_op.cc:7067-7081](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_op.cc#L7067-L7081), from ce98cebb815, and
     [rgw_op.cc:7969-7983](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_op.cc#L7969-L7983); defect 1); keys grouped by name, `SkipOLHUpdate` on
     all but the last of each (VD-8, [rgw_op.cc:6924-6977](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_op.cc#L6924-L6977), chosen by
     `bucket->versioned()` at [rgw_op.cc:7008-7017](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_op.cc#L7008-L7017)); each key as
     `handle_individual_object` ([rgw_op.cc:6824-6922](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_op.cc#L6824-L6922),
     [rgw_op.cc:7743](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_op.cc#L7743)); `Deleted` with `VersionId` when named and `DeleteMarker`
     with `DeleteMarkerVersionId` when one was made ([rgw_rest_s3.cc:4303-4331](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_rest_s3.cc#L4303-L4331),
     [rgw_rest_s3.cc:4821](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_rest_s3.cc#L4821)), which phase 1 renders already.
  5. `op.mfaEnabled` is deleted and its caller reads `rec.Info.MFAEnabled()`, V2's helper, which is the same expression (the review of V2, N4).
- **Specs:** the action per request; the MFA tables for both ops; the grouping's skip flags, and
  its final state equal to one update per key; headers for a marker (enabled and suspended), a
  version, a marker's instance, a null delete marker's removal (`x-amz-delete-marker: true`) and a
  missing version; the `Deleted` fields; a lock bucket 501.
- **Exclusions:** retires "Deletes that need MFA are refused"; the existing DeleteObjects MFA
  exclusion (defect 1) cites this task's rule.
- **PR split:** one. **Brief:** about 200 lines.

### Task V12b: admin, the object removal and the purges on versioned buckets

- **Layer:** admin. **Files:** modify `internal/op/adminbucket.go` (`RemoveObjectAdmin`),
  `adminpurge.go` (`refuseVersionedPurge`) and specs; edit `docs/differences.md`. **Cluster:** no.
- **Consumes:** V8b.
- **Behaviour:** `DELETE /admin/bucket?object`, `DELETE /admin/bucket` with `purge-objects` or
  `bypass-gc` and `DELETE /admin/user` with `purge-data` reach V8b's driver halves on every bucket;
  the versioned and object-lock refusals go; no lock is checked (P2, the owner, 2026-10-13;
  [rgw_bucket.cc:274-289](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/driver/rados/rgw_bucket.cc#L274-L289),
  [rgw_bucket.cc:275-290](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/driver/rados/rgw_bucket.cc#L275-L290)).
- **Specs:** each route on enabled, suspended and lock buckets through op fakes; the purge's error
  when a removal fails part way.
- **Exclusions:** retires "A purging bucket removal refuses a bucket whose versioning was ever
  enabled" and "The admin object removal refuses a bucket whose versioning was ever enabled";
  a new one, "Admin removals ignore object lock" (P2).
- **PR split:** one. **Brief:** about 100 lines.

### Task V13a: cls/otp, the check and result calls

- **Layer:** cls. **Files:** create `internal/cls/otp/ops_check.go` and specs in WP-16's package;
  update one entry's rgw-go line in `docs/ceph-upstream-bugs.md`. **Cluster:** no.
- **Security boundary:** MFA (PP-14).
- **Consumes:** WP-16's package, `OTPCheck` and the result constants. **Produces** these names,
  since WP-16 already holds `GetResult` (`GetAll`'s pending reply) and `CheckResult` (the result
  enum):

  ```go
  type CheckOp struct{ ID, Val, Token string }  // cls_otp_check_otp_op v1
  type GetResultReply struct{ Result OTPCheck } // cls_otp_get_result_reply v1
  const (
      MethodCheck     = "otp_check"      // RD|WR
      MethodGetResult = "otp_get_result" // RD
  )
  var ErrCheckRefused error // a check whose result is not OTP_CHECK_SUCCESS
  func Check(op radosclient.Execer, req CheckOp, r denc.Release)
  func LookupCheck(op *radosclient.ReadOp, req CheckOp, r denc.Release) *CheckLookup
  func (*CheckLookup) Record() (OTPCheck, error)
  ```

  Each wire type has `Encode` and a `Decode` function, as WP-16's do, for V13b. Both calls take
  the same `CheckOp`, so radosgw's quirk (behaviour 2) is built into the signatures. No
  `GetResultOp` is defined: radosgw never sends `cls_otp_get_result_op`.
- **Behaviour:**
  1. `OTP::check` sends `otp_check` (RD|WR) with the check op, whose token is 16 random
     characters of the 64-character table `A-Za-z0-9-_` (V13c's behaviour 2); the caller, V13c,
     draws it. Squid sends it through `IoCtx::exec` and Tentacle
     on a write op ([cls_otp_client.cc:60-74](https://github.com/ceph/ceph/blob/v19.2.7/src/cls/otp/cls_otp_client.cc#L60-L74), [cls_otp_client.cc:60-76](https://github.com/ceph/ceph/blob/v20.2.4/src/cls/otp/cls_otp_client.cc#L60-L76)). The call step's
     bytes are the same, and the OSD takes a call to an RD|WR method for a write either way
     (`may_write`, `set_class_write`, [osd_op_util.cc:23-25](https://github.com/ceph/ceph/blob/v19.2.7/src/osd/osd_op_util.cc#L23-L25), [osd_op_util.cc:23-25](https://github.com/ceph/ceph/blob/v20.2.4/src/osd/osd_op_util.cc#L23-L25); [osd_op_util.cc:197-204](https://github.com/ceph/ceph/blob/v19.2.7/src/osd/osd_op_util.cc#L197-L204), [osd_op_util.cc:197-204](https://github.com/ceph/ceph/blob/v20.2.4/src/osd/osd_op_util.cc#L197-L204)), so V13a sends
     it on a write op at both releases, in Tentacle's form.
  2. It then sends `otp_get_result` (RD) on a separate read op carrying the same encoded
     `CheckOp`. radosgw builds a `cls_otp_get_result_op` but passes `in`, the check op
     ([cls_otp_client.cc:76-84](https://github.com/ceph/ceph/blob/v19.2.7/src/cls/otp/cls_otp_client.cc#L76-L84), [cls_otp_client.cc:78-86](https://github.com/ceph/ceph/blob/v20.2.4/src/cls/otp/cls_otp_client.cc#L78-L86)), and the class's
     `otp_get_result` decodes a check op ([cls_otp.cc:483-511](https://github.com/ceph/ceph/blob/v19.2.7/src/cls/otp/cls_otp.cc#L483-L511), [cls_otp.cc:483-511](https://github.com/ceph/ceph/blob/v20.2.4/src/cls/otp/cls_otp.cc#L483-L511)). The reply is
     `cls_otp_get_result_reply{otp_check_t{token, timestamp, result}}`.
  3. The answers are `check_mfa`'s ([svc_cls.cc:46-63](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/services/svc_cls.cc#L46-L63), [svc_cls.cc:46-63](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/services/svc_cls.cc#L46-L63)). ENOENT from either call means no device
     has the id, as `get_otp_instance` finds no `otp/<id>` key ([cls_otp.cc:171-193](https://github.com/ceph/ceph/blob/v19.2.7/src/cls/otp/cls_otp.cc#L171-L193), [cls_otp.cc:171-193](https://github.com/ceph/ceph/blob/v20.2.4/src/cls/otp/cls_otp.cc#L171-L193)); it stays
     `radosclient.ErrNotFound`, which V13c reads as a missing device. A decoded result other than
     `OTP_CHECK_SUCCESS` is `check_mfa`'s EACCES: `Record` returns the check with
     `ErrCheckRefused`.
  4. WP's WD-16, the formatting rule, binds this task's code.
- **Specs:** hand-built goldens for `cls_otp_check_otp_op` and `cls_otp_get_result_reply`, as
  WP-16's are, because neither `ceph-object-corpus` nor `ceph-dencoder` has an otp type at either
  tag; `LookupCheck` sends exactly the bytes `Check` sends; each result value decodes; ENOENT and
  each result but SUCCESS answer as behaviour 3 says.
- **Registry:** none new. WP-16 recorded defect 12, "radosgw's otp check sends the otp_check
  request to otp_get_result". This task updates its rgw-go line to say rgw-go sends the check op
  to both methods, so no one "fixes" one side to send `cls_otp_get_result_op`, which the class
  answers EINVAL.
- **PR split:** one. **Brief:** about 90 lines.

### Task V13b: emulator, the otp check methods

- **Layer:** emulator. **Files:** fill `internal/testutil/fakerados/cls_otp_check.go`, the empty
  `otpCheckMethods(now func() time.Time) methodTable` WP-17 created, and specs. **Cluster:** no.
- **Security boundary:** MFA (PP-14); the emulator pins what the verifier trusts.
- **Consumes:** WP-17's device store with `last_checks` and `last_success`; V13a.
- **Behaviour:**
  1. `otp_check` RD|WR ([cls_otp.cc:447-481](https://github.com/ceph/ceph/blob/v19.2.7/src/cls/otp/cls_otp.cc#L447-L481),
     [cls_otp.cc:447](https://github.com/ceph/ceph/blob/v20.2.4/src/cls/otp/cls_otp.cc#L447)): load the device by id, record the attempt with the TOTP
     result and write the device back, unless five attempts already fell in the last `step_size`
     seconds. That window slides with the check's own time, as `trim_expired` drops the attempts
     older than `now - step_size`; it is not an aligned TOTP step, so an emulator keyed on
     `floor(now / step)` would admit a sixth attempt across a step boundary
     ([cls_otp.cc:98-106](https://github.com/ceph/ceph/blob/v19.2.7/src/cls/otp/cls_otp.cc#L98-L106), [cls_otp.cc:98-106](https://github.com/ceph/ceph/blob/v20.2.4/src/cls/otp/cls_otp.cc#L98-L106);
     `ATTEMPTS_PER_WINDOW`, [cls_otp.cc:43](https://github.com/ceph/ceph/blob/v19.2.7/src/cls/otp/cls_otp.cc#L43); `otp_instance::check`, [cls_otp.cc:108-127](https://github.com/ceph/ceph/blob/v19.2.7/src/cls/otp/cls_otp.cc#L108-L127),
     [cls_otp.cc:108-127](https://github.com/ceph/ceph/blob/v20.2.4/src/cls/otp/cls_otp.cc#L108-L127)). A declined check answers 0 and writes nothing: `check`
     returns with `*update = false`
     ([cls_otp.cc:113-117](https://github.com/ceph/ceph/blob/v19.2.7/src/cls/otp/cls_otp.cc#L113-L117), [cls_otp.cc:113-117](https://github.com/ceph/ceph/blob/v20.2.4/src/cls/otp/cls_otp.cc#L113-L117)), and the method calls `write_otp_instance`
     only on `update`
     ([cls_otp.cc:471-480](https://github.com/ceph/ceph/blob/v19.2.7/src/cls/otp/cls_otp.cc#L471-L480), [cls_otp.cc:471-480](https://github.com/ceph/ceph/blob/v20.2.4/src/cls/otp/cls_otp.cc#L471-L480)).
  2. The validation ([cls_otp.cc:129-153](https://github.com/ceph/ceph/blob/v19.2.7/src/cls/otp/cls_otp.cc#L129-L153),
     [cls_otp.cc:129](https://github.com/ceph/ceph/blob/v20.2.4/src/cls/otp/cls_otp.cc#L129)): RFC 6238 TOTP over the stored seed, step, time offset
     and window, at the class clock `now` that `OTPClassAt` passes to `otpCheckMethods`, which
     stands for the OSD's `real_clock::now()`; every time the check methods read is that clock,
     never `ClassCall.Now`. A success stores its window index as `last_success`, so the
     same code fails afterwards. The class validates through liboath; the implementer reads
     liboath's `oath_totp_validate2` for the digit count and the window walk and quotes it in the
     task notes (PP-2). The unsigned window distance of defect 11 is reproduced as the class
     computes it; a stored step of 0, which faults the OSD (defect 10), answers EIO here. The
     class hands liboath `val.c_str()`, so the emulator validates `Val` only up to its first NUL,
     and a good code followed by a NUL and junk verifies; counting digits with Go's `len` would
     fail it ([cls_otp.cc:133-136](https://github.com/ceph/ceph/blob/v19.2.7/src/cls/otp/cls_otp.cc#L133-L136), [cls_otp.cc:133-136](https://github.com/ceph/ceph/blob/v20.2.4/src/cls/otp/cls_otp.cc#L133-L136)). The id and the token stay
     whole strings.
  3. `otp_get_result` RD ([cls_otp.cc:483-511](https://github.com/ceph/ceph/blob/v19.2.7/src/cls/otp/cls_otp.cc#L483-L511), [cls_otp.cc:483-511](https://github.com/ceph/ceph/blob/v20.2.4/src/cls/otp/cls_otp.cc#L483-L511)) decodes a `CheckOp`, so a
     `cls_otp_get_result_op` frame, whose token reads as the id and whose code runs past the
     frame, fails with EINVAL. It finds the device by the id, answering ENOENT when there is none
     (`get_otp_instance`, [cls_otp.cc:171-193](https://github.com/ceph/ceph/blob/v19.2.7/src/cls/otp/cls_otp.cc#L171-L193), [cls_otp.cc:171-193](https://github.com/ceph/ceph/blob/v20.2.4/src/cls/otp/cls_otp.cc#L171-L193)). It answers the newest check carrying the
     token, after `trim_expired` drops the checks older than one step, or
     `{token, OTP_CHECK_UNKNOWN, now}` when none does (`otp_instance::find`,
     [cls_otp.cc:155-169](https://github.com/ceph/ceph/blob/v19.2.7/src/cls/otp/cls_otp.cc#L155-L169), [cls_otp.cc:155-169](https://github.com/ceph/ceph/blob/v20.2.4/src/cls/otp/cls_otp.cc#L155-L169); `trim_expired`, [cls_otp.cc:98-106](https://github.com/ceph/ceph/blob/v19.2.7/src/cls/otp/cls_otp.cc#L98-L106), [cls_otp.cc:98-106](https://github.com/ceph/ceph/blob/v20.2.4/src/cls/otp/cls_otp.cc#L98-L106)). The trim is not written back,
     because the method is RD. So the lookup after a declined check answers
     `OTP_CHECK_UNKNOWN` under a fresh token. Under a reused one it answers the newest earlier
     entry of `last_checks` carrying it, a success included
     ([cls_otp.cc:160-165](https://github.com/ceph/ceph/blob/v19.2.7/src/cls/otp/cls_otp.cc#L160-L165), [cls_otp.cc:160-165](https://github.com/ceph/ceph/blob/v20.2.4/src/cls/otp/cls_otp.cc#L160-L165)): the hazard V13c's fresh token defends
     against, which the emulator reproduces so that V13c's spec bites.
  4. WP's WD-16, the formatting rule, binds this task's code.
- **Specs:** RFC 6238 Appendix B's SHA-1 vectors at their times; a wrong code; a reused code; a
  good code followed by a NUL and junk, verified; the sixth attempt in one window, answered 0
  with nothing written; its lookup, `OTP_CHECK_UNKNOWN` under a fresh token and the fifth check's
  result under the fifth's token; an unknown token; a missing device; a `cls_otp_get_result_op`
  frame answered EINVAL; a lookup that trims an expired check and leaves it stored.
- **Registry:** none new; defects 10 and 11 are in the registry already.
- **PR split:** one. **Brief:** about 155 lines.

### Task V13c: driver, VerifyMFA

- **Layer:** driver. **Files:** create `internal/driver/mfa.go` and specs; register the otp class
  in the driver spec helpers. **Cluster:** no.
- **Security boundary:** MFA (PP-14).
- **Consumes:** V13a, V13b, WP-16's `OTPObject`, `meta.UserInfo.MFAIDs`, `ZoneParams.OTPPool`.
  **Produces:** `(*Store).VerifyMFA`, satisfying S2's `op.MFAVerifier`.
- **Behaviour:**
  1. `verify_mfa` ([rgw_sal_rados.cc:284-312](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/driver/rados/rgw_sal_rados.cc#L284-L312),
     [rgw_sal_rados.cc:301](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/driver/rados/rgw_sal_rados.cc#L301)): a serial not in the user's `mfa_ids`
     is not verified; then `check_mfa`.
  2. `check_mfa` ([svc_cls.cc:46-63](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/services/svc_cls.cc#L46-L63),
     [svc_cls.cc:46](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/services/svc_cls.cc#L46)): the object `user:<uid>` in the zone's `otp_pool`
     ([svc_cls.h:56-58](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/services/svc_cls.h#L56-L58)), V13a's two calls with one token, verified
     only on `OTP_CHECK_SUCCESS`. The token is 16 characters, as `OTP::check` draws it with
     `gen_rand_alphanumeric` and `TOKEN_LEN` ([cls_otp_client.cc:65-66](https://github.com/ceph/ceph/blob/v19.2.7/src/cls/otp/cls_otp_client.cc#L65-L66),
     [cls_otp_client.cc:65-66](https://github.com/ceph/ceph/blob/v20.2.4/src/cls/otp/cls_otp_client.cc#L65-L66)), drawn once per check and sent in both calls. It
     comes from crypto/rand, as radosgw's comes from `CryptoRandom` over letters, digits, `-` and
     `_` ([random_string.cc:33-51](https://github.com/ceph/ceph/blob/v19.2.7/src/common/random_string.cc#L33-L51), [random_string.cc:33-51](https://github.com/ceph/ceph/blob/v20.2.4/src/common/random_string.cc#L33-L51)). What it must be is unique among every
     gateway's checks on the device within a step, rgw-go's and radosgw's alike: under a shared
     token a declined check answers another check's result (V13b's behaviour 3). So no counter,
     no derivation from the request and no math/rand stream, any of which can repeat across
     processes.
  3. Any other result, which `Record` returns as V13a's `ErrCheckRefused`, or a missing device,
     `radosclient.ErrNotFound` from either call, is `(false, nil)`; V13c matches both with
     `errors.Is`. Any other RADOS failure is `(false, err)`. `Check` returns nothing, so its
     ENOENT arrives as `Pool.Write`'s error, and a failed `otp_check` ends the check before the
     lookup, as `OTP::check` returns
     ([cls_otp_client.cc:72-74](https://github.com/ceph/ceph/blob/v19.2.7/src/cls/otp/cls_otp_client.cc#L72-L74), [cls_otp_client.cc:74-76](https://github.com/ceph/ceph/blob/v20.2.4/src/cls/otp/cls_otp_client.cc#L74-L76)).
  4. Nothing is logged but the otp id and the result, as `check_mfa` logs them at level 20
     ([svc_cls.cc:60](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/services/svc_cls.cc#L60), [svc_cls.cc:60](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/services/svc_cls.cc#L60)): never the `CheckOp`, its `Val`, or the header, whose
     code still verifies until a check consumes it or its window passes.
  5. A pin holding a NUL is not verified, and the class is not called. The class hands liboath
     `val.c_str()`, so it would verify a good code followed by a NUL and junk
     ([cls_otp.cc:133-136](https://github.com/ceph/ceph/blob/v19.2.7/src/cls/otp/cls_otp.cc#L133-L136), [cls_otp.cc:133-136](https://github.com/ceph/ceph/blob/v20.2.4/src/cls/otp/cls_otp.cc#L133-L136)), and `VerifyMFA` serves every later op. No
     exclusion: the difference cannot be observed, because net/http answers 400 to a header
     holding a NUL (V13d's behaviour 4), and radosgw cuts the header at its first NUL itself,
     reading `HTTP_X_AMZ_MFA` as a C string
     ([rgw_rest_s3.cc:5026-5028](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_rest_s3.cc#L5026-L5028), [rgw_rest_s3.cc:5556-5558](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_rest_s3.cc#L5556-L5558)). The task report says so.
- **Specs** (on the emulator, V13b): an unknown serial; a serial in `mfa_ids` whose device is gone
  from the otp object, and a user with no otp object at all, each `(false, nil)`; a good code; a
  wrong one; a reused one; a rate-limited one, five checks in one step whose fifth is a good code,
  then a sixth with a wrong code, which is refused (with a fail as the fifth, a reused token
  reads FAIL too and the spec passes on the bug); two checks drawing different tokens; the token
  shared by the two calls; a failed `otp_check` with no lookup sent; a pin holding a NUL, refused
  with no call; nothing logged but the id and the result; a pool error.
- **Exclusions:** none.
- **PR split:** one. **Brief:** about 130 lines.

### Task V13d: op and s3, the `x-amz-mfa` header

- **Layer:** op and handler. **Files:** modify `internal/s3/request.go` (`PostAuthInit`) and
  specs; wire `Env.MFA` where the gateway builds its env. **Cluster:** no.
- **Security boundary:** a client-facing header that feeds authorization (PP-14).
- **Consumes:** S2's `Env.MFA`, V13c, V10's `Request.MFAVerified`.
- **Behaviour** (VD-7):
  1. `PostAuthInit` reads `x-amz-mfa` after the tenant, bucket and object-name checks
     ([rgw_rest_s3.cc:5026-5031](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_rest_s3.cc#L5026-L5031), [rgw_rest_s3.cc:5556](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_rest_s3.cc#L5556)), where
     phase 1 notes the gap (`internal/s3/request.go:163-179`).
  2. The value splits as `verify_mfa`'s `get_str_vec(mfa_str, " ", params)` does, and exactly
     two fields, serial and pin, are verified. Anything else is not, and never reaches the
     verifier, as `verify_mfa` answers EINVAL before `mfa_ids` and `check_mfa`: a split that
     handed a third field on as the pin would record a FAIL toward the five-attempt limit
     ([rgw_sal_rados.cc:287-293](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/driver/rados/rgw_sal_rados.cc#L287-L293), [rgw_sal_rados.cc:304-310](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/driver/rados/rgw_sal_rados.cc#L304-L310)). `get_str_vec` keeps what
     `for_each_substr` finds between spaces, and that skips leading spaces and runs of them, so no
     field is empty: `SERIAL  123456`, doubled, splits in two as `SERIAL 123456` does, while a
     tab is part of a field
     ([str_list.cc:43-49](https://github.com/ceph/ceph/blob/v19.2.7/src/common/str_list.cc#L43-L49), [str_list.cc:43-49](https://github.com/ceph/ceph/blob/v20.2.4/src/common/str_list.cc#L43-L49); [str_list.h:15-24](https://github.com/ceph/ceph/blob/v19.2.7/src/include/str_list.h#L15-L24), [str_list.h:14-23](https://github.com/ceph/ceph/blob/v20.2.4/src/include/str_list.h#L14-L23)). A
     verified pair sets `Request.MFAVerified`.
  3. Nothing about MFA fails the request here; an op that needs MFA refuses it with 403
     AccessDenied (`-ERR_MFA_REQUIRED` 2044, [rgw_common.cc:96](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_common.cc#L96)).
  4. A NUL never reaches `PostAuthInit`: net/http answers 400 "invalid header value" to a header
     value holding a control character other than a space or a tab, before any handler runs
     (`net/http/server.go:1082-1083` and `httpguts.ValidHeaderFieldValue` at go1.27.1; the
     frontend is net/http over HTTP/1, `internal/frontend/server.go:221-231`). V13d needs no NUL
     rule of its own; a spec pins the 400 at the handler, and a `PostAuthInit` called directly with
     one answers not verified, through V13c's behaviour 5.
  5. The header value is never logged, nor is anything holding it. radosgw's own level-5 log of a
     value that does not split carries its code (`docs/ceph-upstream-bugs.md`, "radosgw's
     verify_mfa logs an x-amz-mfa value that does not split in two, its code included").
- **Specs:** absent; malformed: one field, three, a tab between serial and pin, an empty value,
  each not verified with the fake verifier never called; doubled spaces between the fields,
  verified as radosgw verifies them; unknown serial; good and
  bad codes through a fake verifier; a verifier error logged and the request carried on
  unverified; a NUL in the header answered 400 before the handler, and a NUL passed to
  `PostAuthInit` directly not verified; no log line holding the header value, for a malformed one
  included.
- **Exclusions:** none: the split is radosgw's. V12a retires "Deletes that need MFA are refused".
- **PR split:** one. **Brief:** about 110 lines.

### Task V14a: op and s3, versioned reads

- **Layer:** op and handler. **Files:** modify `internal/op/getobject.go`, `objectread.go`,
  `objectattrs.go`, the object ACL and tagging ops, UploadPartCopy's source check,
  `internal/s3/getobject.go`, `getobjattrs.go`, `deletemarker.go` and specs; edit
  `docs/differences.md` and `docs/ceph-upstream-bugs.md`. **Cluster:** no.
- **Consumes:** V6, V11's narrowed gate.
- **Behaviour:**
  1. GET and HEAD send `x-amz-version-id` from the resolved key, `null` for an empty instance on
     a bucket that was ever versioned (D4); radosgw sends only a non-empty id
     ([rgw_rest_s3.cc:469](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_rest_s3.cc#L469), [rgw_rest_s3.cc:497](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_rest_s3.cc#L497)).
     GetObjectAttributes sends it on both releases, at Tentacle's feature level
     ([rgw_rest_s3.cc:4010](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_rest_s3.cc#L4010); Squid sends none).
  2. The permission check comes first ([rgw_op.cc:423-447](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_op.cc#L423-L447),
     [rgw_op.cc:453-477](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_op.cc#L453-L477)): a missing object, which includes a current delete
     marker, is 404 to an admin or a requester allowed `s3:ListBucket`, else 403.
  3. D6: that 404, when the current version is a delete marker, carries
     `x-amz-delete-marker: true` on both releases ([rgw_rest.cc:1936-1944](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_rest.cc#L1936-L1944); none
     at [rgw_rest.cc:1898-1938](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_rest.cc#L1898-L1938)). `deletemarker.go` reads
     `ObjectState.DeleteMarker`; phase 1's Tentacle-only `false` stays for other misses.
  4. D2: a GET or HEAD naming a delete marker's own version answers 405 MethodNotAllowed with
     `x-amz-delete-marker: true`, where radosgw answers 404 NoSuchKey (defect 6).
  5. GetObjectAttributes, the object ACL and tagging reads and writes, and UploadPartCopy's and
     CopyObject's sources resolve a named or current version through V6; their versioning gates
     go. The `s3:*Version*` actions are already chosen when an instance is named.
- **Specs:** the header table (enabled current, a named version, a null current on a suspended
  bucket, a never-versioned bucket); a current marker's 404 with the header on both releases;
  the 403 without it; the 405, including a GET naming `versionId=null` whose null version is a
  delete marker; ACL and tagging on a noncurrent version leave the current alone;
  UploadPartCopy from a named version.
- **s3-tests:** tests for D2, D6 and the GET side of D4 go into jhoblitt/ceph's
  `rgw-go-s3tests` branch; the pin bump is its own change.
- **Exclusions and registry:** new exclusions for D2, D6 and D4's read side; the OLH clauses of
  "Tentacle's x-amz-delete-marker is false, or absent, on a missing …" amended; registry entries
  for defects 6, 7 and 8's read side (S3-correctness, unreproduced).
- **PR split:** (1) op and s3; (2) the s3-tests PR; (3) the pin bump. **Brief:** about 190 lines.

### Task V14b: op and s3, ListObjectVersions

- **Layer:** op and handler. **Files:** modify `internal/op/listobjects.go`,
  `internal/s3/listobjects.go` and specs; edit `docs/differences.md`. **Cluster:** no.
- **Consumes:** V9.
- **Behaviour:**
  1. The parameters ([rgw_rest_s3.cc:1718-1762](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_rest_s3.cc#L1718-L1762),
     [rgw_rest_s3.cc:1852](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_rest_s3.cc#L1852)): `versions` selects the listing; `key-marker` and
     `version-id-marker` become `Marker` and `MarkerInstance`, `null` the empty instance; the rest
     are the v1 listing's; `s3:ListBucketVersions`. The refusal at
     `internal/op/listobjects.go:121-123` goes.
  2. The document ([rgw_rest_s3.cc:1807-1877](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_rest_s3.cc#L1807-L1877),
     [rgw_rest_s3.cc:1910](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_rest_s3.cc#L1910)): `NextKeyMarker` and `NextVersionIdMarker` from V9's
     next marker, `null` for an empty instance ([rgw_rest_s3.cc:1817-1825](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_rest_s3.cc#L1817-L1825)); the
     fixed `null` at `internal/s3/listobjects.go:400` goes. Entries render as phase 1 renders them.
  3. The `list-type=2&versions` form is unchanged (D7).
- **Specs:** paging a key with three versions and a marker at `max-keys` 1 and 2; a null version's
  markers; a stale `version-id-marker`; a delimiter with versions; `encoding-type=url` on the
  markers; the v2 form unchanged.
- **Exclusions:** retires "The versions of a bucket whose versioning was ever enabled are not
  listed".
- **PR split:** one. **Brief:** about 120 lines.

### Task V16: concurrent DeleteObjects and writes of one key

- **Layer:** driver and op, wherever the cause lies. **Files:** the symptoms surface in
  `internal/op/deleteobjects.go` and `internal/driver/olh_head.go`; the fix and its specs go
  where the cause is. **Cluster:** yes, to reproduce.
- **Security boundary:** DeleteObjects and the versioned write are on the request path;
  adversarial review applies (PP-14).
- **Found by:** V15a's recording. Both releases' parity runs fail
  `test_versioning_concurrent_multi_object_delete`, which radosgw passes.
- **Behaviour:**
  1. Five concurrent DeleteObjects naming the same 15 versions, three of each of five keys, on
     an Enabled bucket: every key of every request answers `Deleted`, as on radosgw, where a
     delete that finds its object gone succeeds
     ([rgw_op.cc:6908-6910](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_op.cc#L6908-L6910),
     [rgw_op.cc:7836-7838](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_op.cc#L7836-L7838)).
     rgw-go answers a per-key InternalError in every round on both releases, while five
     concurrent DeleteObject calls of one version do not fail.
  2. A per-key error that DeleteObjects reports is logged with the key and its cause;
     `deleteOne` logs none (`internal/op/deleteobjects.go:320-348`).
  3. The concurrent versioned writes and removes of
     `test_versioned_concurrent_object_create_concurrent_remove` and `_and_remove` answer no
     500. Each release's parity run logged twelve "writing the olh head of <bucket>/myobj: ...
     no such file or directory" (`internal/driver/olh_head.go:687`), which botocore's retries
     hid. Defect 20's retry (VD-12) is meant to absorb a head that goes before its init; find
     why it did not. Fix it here if it shares item 1's cause, or number it as its own task.
- **Specs:** item 1's race against the emulator, failing before the fix; item 3's race likewise
  once its cause is known; the per-key log line.
- **s3-tests:** `test_versioning_concurrent_multi_object_delete` covers item 1. Item 3 takes an
  s3-test with retries off if its cause is separate and a test can reproduce it.
- **PR split:** one. **Brief:** about 50 lines.

### Task V15a: recording, the versioning s3-tests

- **Layer:** tests (recording). **Files:** the area's lines in the s3-tests selection (after T's
  port, WP-22), `hack/s3tests/deselect-phase2.txt`, `test/s3tests/baseline/*.json`,
  `known-differences-squid.txt`. **Cluster:** yes.
- **Consumes:** T's selection port and recording command; the served ops of V10 to V14b.
- **Behaviour:** the `versioning` and `delete_marker` markers leave the excluded set; the two
  deselected tests (`hack/s3tests/deselect-phase2.txt:11-12`) are deleted;
  `test_object_lock_put_obj_lock_enable_after_create` goes under the object-lock heading unless L
  has landed; both ledgers are re-recorded with `make s3tests-record-tests`, landed one at a time
  through the controller. At the harness pin that frees §5's 33 versioning, 3 delete-marker and
  20 conditional-write tests; the 13 lifecycle and cloud tests stay excluded by their markers.
  The s3-tests V11 and V14a added, which radosgw fails on both releases, go into
  `known-differences-squid.txt`; defect 3 needs no line at v19.2.7.
- **Specs:** the recording itself; rgw-go matches the ledgers except the listed differences.
- **Exclusions:** none new; each known difference cites the exclusion its task wrote.
- **PR split:** one. **Brief:** about 80 lines.

### Task V17: DeleteObjects runs a name's skipped OLH updates after its last delete fails

- **Layer:** op and driver. **Files:** `internal/op/deleteobjects.go`, the driver's OLH update
  seam, their specs; `docs/differences.md`, `docs/ceph-upstream-bugs.md`, both
  known-differences files. **Cluster:** yes, for the s3-tests.
- **Security boundary:** DeleteObjects is on the request path; adversarial review applies
  (PP-14).
- **Found by:** V15a's task review (I3).
- **Behaviour:**
  1. When DeleteObjects deletes several versions of one name, every delete but the name's last
     skips the OLH update (VD-8). When that last delete fails, or finds its version gone, the
     name's skipped updates still run, so no version the request reported deleted stays
     readable. Only names whose earlier deletes skipped the update are touched. This is Ceph
     main's fix, [7ce6a3740c2](https://github.com/ceph/ceph/commit/7ce6a3740c2) with
     [d1193f5341c](https://github.com/ceph/ceph/commit/d1193f5341c), merged as
     [ceph/ceph#72130](https://github.com/ceph/ceph/pull/72130), whose first tag is v22.0.0.
  2. Both floors leave those updates pending
     ([rgw_op.cc:6924-6979](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_op.cc#L6924-L6979),
     [rgw_op.cc:7857-7891](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_op.cc#L7857-L7891)),
     and rgw-go reproduces that today. The difference is recorded in `docs/differences.md`,
     replacing the entry's "as radosgw leaves them", and the registry entry V15a adds gets its
     rgw-go line.
- **Specs:** a name with three versions whose last delete names a missing version, and one whose
  last delete fails its precondition: after the request, the deleted versions are gone from a
  read by id and from the versions listing, and the OLH names the version that should be
  current. A name whose last delete succeeds makes the same calls as before. Concurrent
  DeleteObjects of every version of one name leave no OLH head behind, whether the head would
  have kept a pending attr or none: V16's review found heads of both kinds, the second where a
  refused clear left the log untrimmed, which the update re-applies from its first entry.
- **s3-tests:** `test_versioning_multi_object_delete_last_missing` and
  `_last_precondition_failed` cover it. They then pass on rgw-go and fail on radosgw at both
  floors, so each gets a line in both known-differences files.
- **PR split:** one. **Brief:** about 50 lines.

### Task V18: a versioned write whose version is deleted before it links succeeds

- **Layer:** driver. **Files:** the driver's versioned link (`setOLH` and its callers), their
  specs; `docs/differences.md`, `docs/ceph-upstream-bugs.md`. **Cluster:** no.
- **Security boundary:** the versioned write is on the request path; adversarial review applies
  (PP-14).
- **Found by:** V16's task review (I2), from V16's exploration.
- **Behaviour:**
  1. A versioned PutObject, CopyObject or CompleteMultipartUpload whose version a DeleteObject or
     DeleteObjects naming its id removes between the write's index completion and its OLH link
     answers success with its version id, and the OLH does not name the removed version. The
     write first and the delete second accounts for what is stored, so the write took effect and
     its 404 is wrong; this is V16's ruling for the same shape one step later. A delete reaches
     the window only by naming an id it knows before the link: V16 found a gateway-generated id
     is not listed until then, which leaves the null version on a Suspended bucket. V18 first
     reproduces the window through S3; if no S3 request reaches it, V18 says so in the registry
     entry and changes nothing else.
  2. radosgw answers 404 NoSuchKey: the class's link_olh refuses a link whose instance entry is
     gone
     ([cls_rgw.cc:1669-1688](https://github.com/ceph/ceph/blob/v19.2.7/src/cls/rgw/cls_rgw.cc#L1669-L1688),
     [cls_rgw.cc:1810-1829](https://github.com/ceph/ceph/blob/v20.2.4/src/cls/rgw/cls_rgw.cc#L1810-L1829)),
     and set_olh returns that ENOENT
     ([rgw_rados.cc:8715-8736](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/driver/rados/rgw_rados.cc#L8715-L8736),
     [rgw_rados.cc:9461-9482](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/driver/rados/rgw_rados.cc#L9461-L9482)).
     rgw-go answers the same today. The difference goes in `docs/differences.md`, and the
     registry entry V16 adds gets its rgw-go line.
  3. Only that refusal, with the instance's entry gone, becomes success; every other link failure
     keeps its answer. The write's tails belong to the delete that removed its version: none is
     left without a head that names it, and none is removed twice.
- **Specs:** the delete injected between index completion and link against the emulator, for
  PutObject and for one of CopyObject or CompleteMultipartUpload: the write answers its version
  id; the version is gone from a read by id and from the versions listing; the OLH names the
  version that should be current; no tail of the write is left. A link refused for any other
  reason answers as before.
- **s3-tests:** none. The window lies between two RADOS operations inside one request, which a
  client cannot hit reliably; the driver specs inject it.
- **PR split:** one. **Brief:** about 45 lines.

### Task V19: another request's replay keeps a versioned delete's object-lock guard

- **Layer:** driver. **Files:** the OLH replay's removal of an instance, the object-lock guard
  of a versioned delete, their specs; `docs/differences.md`, `docs/ceph-upstream-bugs.md`.
  **Cluster:** no.
- **Security boundary:** the versioned delete and object lock are on the request path;
  adversarial review applies (PP-14). Triaged not security-relevant (an integrity defect: the
  deleter was authorized when checked, and cannot time the hold).
- **Found by:** V16's adversarial review (P1). Derived from the code, unreproduced.
- **Behaviour:**
  1. A versioned DeleteObject under object lock holds its removal to the version it checked:
     its own replay refuses to remove a version whose write tag changed after the check, and the
     delete re-checks and answers AccessDenied. Retention and legal-hold changes write a fresh
     write tag, so this catches a hold set after the check. Another request's replay, such as a
     GET's, applies the same delete's log entry with no guard, and removes the version with the
     new hold in place; the delete answers 204 and the hold request has answered 200. After
     this task, no replay removes a version the delete's guard would refuse, and the delete
     answers as when its own replay refuses it.
  2. The OLH log keeps radosgw's format byte for byte, so the guard cannot ride in the log
     entry. If no byte-identical mechanism closes the window, the task narrows it as far as one
     does, records what remains in `docs/differences.md`, and says why.
  3. radosgw has no guard at either floor. The registry records that: extend "radosgw's
     DeleteObject removes the head without checking its write tag" if it is the same mechanism,
     or add an entry.
- **Specs:** a hold set between a versioned delete's lock check and its replay, with another
  request's replay applying the delete's entry first: the version and its hold remain, and the
  delete answers AccessDenied. The same delete with no hold set still removes the version
  whichever replay applies it.
- **s3-tests:** none. The window lies inside one request's replay; the driver specs inject it.
- **PR split:** one. **Brief:** about 45 lines.

### Task V20: a key left with an OLH entry pending removal stays listable

Found by V18's task review (Important 1), and numbered here before V18 merged (PP-12).

- **Layer:** driver. **Files:** the driver's unversioned and null-version write and its index
  completion, their specs; `docs/differences.md`; the registry entry V18 adds. **Cluster:** no.
- **Security boundary:** the versioned write is on the request path; adversarial review applies
  (PP-14).
- **Behaviour:**
  1. A write that creates a key's OLH head, whose version a delete removes before its link,
     leaves the key's OLH index entry marked for removal and a version marker; radosgw leaves the
     same state, which it reaches through S3 (`PUT k?versionId=X` racing `DELETE k?versionId=X`).
     A later unversioned PUT of the key on a Suspended bucket then completes its index entry
     behind the version marker, where no listing reads: the object reads back and is counted,
     and neither ListObjects nor ListObjectVersions shows it (V18's review: `read_key_entry`,
     `complete_op`'s ADD and `get_obj_vals` in cls_rgw.cc; verify each at both tags at
     implementation).
  2. rgw-go's write that meets that state, its own or radosgw's, leaves the key listable: it
     clears or replaces the leftover entry and marker through the class operations radosgw's own
     clear uses, so the bucket index stays byte-identical to a state radosgw writes. If no such
     sequence exists, the task records why in the registry entry and changes nothing.
- **Specs:** the leftover state built in the emulator, then an unversioned PUT on a Suspended
  bucket: the object is listed by ListObjects and ListObjectVersions and reads back; the same
  with the state radosgw leaves; a key without the leftover behaves as before.
- **Exclusions and registry:** a `docs/differences.md` entry where rgw-go lists what radosgw does
  not; the registry entry's rgw-go line.
- **PR split:** one. **Brief:** about 40 lines.

### Task V15b: the cross-gateway cases

- **Layer:** integration tests. **Files:** the shared-zone suite beside phase 1's cases.
  **Cluster:** yes, both releases, one at a time.
- **Consumes:** every served op of this unit; V5b's fault point; `rooket k` with
  `ROOKET_NAME=rgw-go-<release>` for `radosgw-admin` and `ceph config set`.
- **Behaviour:** §4's cases, radosgw the Rook store's gateway and rgw-go beside it on the zone:
  - A and B: each gateway writes versions, a marker, a suspended null version and deletes the
    null marker; the other reads every version, lists with and without markers, deletes a
    noncurrent version, sets an ACL on one; `radosgw-admin bucket check` is clean and `bi list`
    shows the expected flags and epochs.
  - **C, mixed writers** (Review Focus 1): N racing PUTs of one key split across both gateways,
    then racing PUT and DELETE, then two DELETEs of one instance. After quiescence no version is
    lost, both gateways list the same versions in the same order, the OLH targets the newest,
    every version reads back, `bucket check` is clean, and the two DELETEs answer 204 each.
  - D, interrupted writers. On radosgw, set with `ceph config set`: `rgw_debug_inject_set_olh_err`
    ([rgw.yaml.in:2754](https://github.com/ceph/ceph/blob/v19.2.7/src/common/options/rgw.yaml.in#L2754), [rgw.yaml.in:2886](https://github.com/ceph/ceph/blob/v20.2.4/src/common/options/rgw.yaml.in#L2886))
    fails its link after its init and completion
    ([rgw_rados.cc:8707-8714](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/driver/rados/rgw_rados.cc#L8707-L8714),
    [rgw_rados.cc:9453-9455](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/driver/rados/rgw_rados.cc#L9453-L9455)), leaving an unlinked instance; with
    `rgw_debug_inject_olh_cancel_modification_err` too, its pending attr stays
    ([rgw_rados.cc:7758-7761](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/driver/rados/rgw_rados.cc#L7758-L7761),
    [rgw_rados.cc:8421](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/driver/rados/rgw_rados.cc#L8421)). rgw-go's reads and listings still show the
    previous current version, its next unconditional write links normally, and `bucket check`
    reports the orphan as radosgw's own run does. The pending attr's expiry is the emulator's spec
    (V5b), not the cluster's. On rgw-go, the fault point stops a writer after its link; radosgw's
    next read finishes the replay.
  - E: a pre-versioning object from one gateway versioned by the other.
  - F: PutBucketVersioning on one gateway seen by the other's next PUT.
  - G: `radosgw-admin bucket reshard` while rgw-go writes and deletes versions.
  - H: `radosgw-admin mfa create` for a user; rgw-go verifies a code the spec computes from the
    seed and refuses a wrong and a reused one; `radosgw-admin mfa check` shows the attempts;
    `MfaDelete` set on rgw-go is seen by radosgw. The Tentacle run also reproduces defect 1 on
    radosgw.
  - I: rgw-go's admin object removal leaves a marker radosgw lists; rgw-go's purge of a bucket
    radosgw filled with versions leaves `bi list` empty and the pools clean after the GC.
  - V0 and V9 against a real shard: a non-versions listing of a key with more than eight
    reads' worth of markers and noncurrent versions completes.
  - Defect 13: case B's `radosgw-admin olh get` on Squid is read knowing it decodes `olh.ver`.
- **Exclusions:** none new; a case that finds a difference adds it with its task's owner.
- **PR split:** (1) cases A to G and the real-shard listing; (2) cases H and I. **Brief:** about 200
  lines.

### Task V15c: the registry after the gate

- **Layer:** docs. **Files:** `docs/ceph-upstream-bugs.md`. **Cluster:** no.
- **Consumes:** V15a's recordings and V15b's runs.
- **Behaviour:** each defect V15a's recordings or V15b's cases reproduced moves from unreproduced
  to reproduced, with the run named. Defect 1, a security defect, goes to the
  rgw-bug-reproduction session through the controller (PP-4). A serious defect reproduced here is
  reported upstream (spec §8).
- **PR split:** one. **Brief:** about 40 lines.

### Task V21: a replay keeps a version a later link of the same log names

Found by V20's implementer and confirmed by its task review, and numbered here before V20 merged
(PP-12).

- **Layer:** driver. **Files:** `applyOLHLog` in `internal/driver/olh_head.go` and its specs; the
  registry entry V20 adds; `docs/differences.md`. **Cluster:** no.
- **Security boundary:** the versioned write's replay; adversarial review applies (PP-14).
- **Behaviour:**
  1. A replay that meets a REMOVE_INSTANCE of a version and, later in the same log, a LINK_OLH of
     that version removes nothing for it, and links it. Today rgw-go's `applyOLHLog` drops such a
     removal only for the null version; a named version is removed though the log links it after.
     radosgw's `apply_olh_log` removes every logged removal before its head op at v19.2.7 and
     v20.2.4. Upstream main's 75c7b8ece79 (ceph/ceph#67661) cancels the removal when the same key
     is relinked after an UNLINK_OLH in the batch; verify how much of this it covers at
     implementation.
  2. The RADOS state the replay writes stays one radosgw writes for that log, except for the version
     it keeps; record the difference.
  3. Trace the lifecycle transition, the one in-process writer that names an existing version,
     against a concurrent delete. Say whether it reaches this shape.
- **Specs:** an emulator log of REMOVE_INSTANCE then LINK_OLH for one named version keeps that
  version listed and readable; the null-version case as today; a removal with no later link of its
  version removes it as today.
- **PR:** one. **Brief:** about 35 lines.

### Task V22: a replay's removal keeps a version a link lands on after the replay read the log

Found by V21's adversarial review and confirmed by its task re-review, and numbered here before
V21 merged (PP-12). Pre-existing on main: V21 keeps a version a later entry of the same log links,
but a link that lands after a replay has read the log, and before that replay removes the version,
still leaves the version's list entry naming a version whose head and instance entry are gone.
V21's adversarial re-run found four cases of it:

1. The CompleteMultipartUpload retry's link (`linkRecorded`) lands after a replay has read the
   removal: the OLH names a gone version and the key refuses every later write. Reproduced at
   V21's head and at main.
2. A refused removal's relist links the version after another request's replay has read that
   removal: a list entry naming nothing, 4 of 2000 runs at V21's head and 5 at main.
3. The lifecycle transition's link and `keepCurrent`'s land below the epoch a delete's unlink
   moved the OLH entry to, ahead of that delete's replay: a list entry naming nothing. By reading
   only.
4. radosgw is the linker or the replay on a mixed fleet; rgw-go cannot fix radosgw's side.

- **Layer:** driver. **Files:** the replay's removal of a version (`removeInstance` in
  `internal/driver/olh.go`, called from `applyOLHLog` in `internal/driver/olh_head.go`) and its
  specs; the lifecycle transition's link (`linkVersion` in `internal/driver/put_versioned.go`, for
  a transition's write) and `keepCurrent` in `internal/driver/lc_transition.go`, and their specs;
  specs only for the multipart completion's retry link (`linkRecorded` in
  `internal/driver/mp_complete.go`) and the relist (`relistVersion` and `relistBelow` in
  `internal/driver/delete_versioned.go`); the registry entry V20 adds and V21 extends;
  `docs/differences.md`. **Cluster:** no.
- **Security boundary:** the versioned write's replay; adversarial review applies (PP-14).
- **Behaviour:**
  1. The replay removes a version only while the version's list entry is still absent: the
     removal's first index op compares the list entry it read, so a link that has landed since the
     replay read the log refuses the removal, and the replay keeps the version as V21 keeps one a
     later entry of its log links. The delete whose removal it was answers as when V21's drop
     keeps its version. The list entry the compare holds must be the one as of the replay's read of
     the log page that holds the removal. Read before that, it may predate the unlink that logged
     the removal. Read after, it lets a link between the two reads pass.
  2. The compare closes cases 1 and 2, and does not close case 3:
     - Case 1: the retry's link writes the version's list entry, current, and logs its LINK_OLH
       after the replay's read, so the removal's compare is refused. The version stays and the next
       replay links it, the outcome the differences entry already records for a link that lands
       before the read.
     - Case 2: the relist's link writes the version's list entry, below a newer version at the
       entry's old epoch or current at a new one, before the other replay's removal, so the compare
       is refused. The version stays listed, which is right, since the delete answered
       ConcurrentModification and no delete was acknowledged.
     - Case 3: the transition's link takes the class's old-epoch path, which writes the list entry
       and logs nothing, so the delete's replay is refused as well. The compare alone keeps a
       version whose delete was acknowledged and that lifecycle, not a client write, relisted. That
       trades a list entry naming nothing for a lost delete.
  3. For case 3, the transition's link and `keepCurrent`'s relink get the guards V21 gives the
     relist. Each reads the OLH entry, gives way when the entry's pending log holds a removal of the
     version, and sends its link compared with the entry as read. An unlink that lands between the
     read and the link refuses the link, and the next round gives way. A transition that gives way
     answers as one whose link a delete refused: no `keepCurrent`, no notification. Its rewritten
     head and tails go to the delete's replay, so no tail is left without a head that names it and
     none is removed twice. These guards land with the compare in the same PR, never after it.
  4. The window between the removal's first index op and its index completion stays. A link that
     lands there finds the instance entry still present. Record that window, and the state it
     leaves, in `docs/differences.md` and the registry entry.
  5. Case 4 is recorded, not fixed. radosgw's replay removes a version whenever it has read the
     removal, whoever links after. radosgw's links carry neither the compare nor the guards: its
     PutObject naming a version id is case 1's link, which rgw-go's replay keeps, and its
     transition's old-epoch link after an unlink is case 3's, which rgw-go's replay then keeps
     though a delete was acknowledged. The states a mixed fleet reaches go in `docs/differences.md`
     and the registry entry V20 adds.
  6. The RADOS state the replay writes otherwise stays the one radosgw writes for that log.
  7. Trace, before implementing: a delete's removal that completes between a transition's head
     write and its index completion. Say whether that index completion re-creates an instance
     entry with no head; if it does, its fix belongs here, with a spec.
- **Specs:** on both releases, against the emulator:
  - an interleaving where a link of the version lands after the replay's read and before its
    removal keeps the version listed and readable;
  - case 1: a CompleteMultipartUpload records itself and writes version X; a delete of X unlinks
    it; a replay reads the log; the retry's link lands; then the replay removes. X stays stored,
    listed current and readable, the OLH names it once the next replay runs, and a later PutObject
    of the key links;
  - case 2: a guarded delete unlinks X after an attr write moved X's write tag; a PutObject's
    replay reads the log; the delete's own replay refuses its removal and trims it; its relist links
    X; then the PutObject's replay removes. X stays stored and listed and the delete answers
    ConcurrentModification. Run it once with a newer version listed, the relist's old-epoch link,
    and once without, its link at a new epoch;
  - case 3: the transition reads X; a delete unlinks X; the transition's link, and in a second run
    `keepCurrent`'s relink, gives way; then the delete's replay removes. X's head, instance entry and
    list entry are gone and no tail is left. The same with the unlink landing between the
    transition's read of the OLH entry and its link;
  - the interleavings V21's specs and its adversarial harness pin stay as they are.
- **PR:** one. **Brief:** about 70 lines.

### Task V23: two refused deletes keep the newest version current

Found by V21's adversarial review and numbered here before V21 merged (PP-12). Its re-run 2 reports
it as R2-P1, older than V21 and outside V22's text: 74 of 2000 random schedules with named versions
and 110 of 2000 with the null version at V21's head, 72 and 106 at main. Two guarded deletes of one
key run at once, each refused because an attr write moved its version's write tag after the unlink.
With v1, v2 and v3 written and v3 current, the delete of v3 unlinks it and the delete of v2 unlinks
v2; both own replays refuse their removals and trim; v2's relist finds nothing newer listed, since
v3 is still out of the listing, and links v2 at epoch 0, current at a fresh epoch; v3's relist then
finds v2 listed newer and links v3 below it at its own epoch. Both deletes answer
ConcurrentModification and remove nothing, yet a GET of the key reads v2 until the key's next write.
The null form is the same with null data older than v1 on a suspended bucket: the refused null
delete marker's relist links the null data current while v1's refused delete holds v1 out of the
listing, and v1 is relisted below it.

- **Layer:** driver. **Files:** the refused-removal path in `internal/driver/delete_versioned.go`
  (`refusedRemoval`; the relists V21 changes, `relistVersion` and `relistNull`; `relistBelow`,
  `newestListed` and `listsBefore`) and their specs; the entry "A refused versioned removal re-links
  the version, unless a newer null write owns the null key" in `docs/differences.md`, which states
  the rule (a version no listed version is newer than goes current) and not this consequence.
  **Cluster:** no.
- **Security boundary:** the versioned write's replay; adversarial review applies (PP-14).
- **Behaviour:**
  1. After two refused deletes, the current version is the newest one still listed, newest in the
     order the versions held before the deletes: v3 over v2, and v1 over the older null data. No
     relist links its version current over a newer version another refused delete holds out of the
     listing. radosgw never reaches this state: its replay removes every version its log names
     through `delete_obj`, with no write-tag guard
     ([rgw_rados.cc:8530-8541](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/driver/rados/rgw_rados.cc#L8530-L8541),
     [rgw_rados.cc:9276-9287](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/driver/rados/rgw_rados.cc#L9276-L9287);
     registry entry "radosgw's DeleteObject removes the head without checking its write tag"), so in
     the same interleaving both deletes answer 204 and both versions are removed, leaving v1 current
     in the named form and the null delete marker in the null form. The state to reach is the key's
     state before the two deletes, as V8c restores it after one refusal.
  2. The RADOS state otherwise stays radosgw's: every link goes through the class's epoch-0 or
     old-epoch path, and the index and OLH head bytes are ones radosgw writes. A version a writer
     links after the unlinks stays current over both, a version another replay removed is not
     listed, and no version V21 lists is left unlisted. When the other refused delete's relist never
     runs (its gateway stops, or its request ends), say what the first relist leaves. Record that
     state, and any other difference, in `docs/differences.md`.
- **Specs:** on both releases, against the emulator:
  - named versions: the interleaving above, with v2's relist linking before v3's reads the listing.
    Both deletes answer ConcurrentModification; v1, v2 and v3 are stored and listed, v3 current and
    read by a GET of the key, exactly one entry flagged current;
  - the null version: the null delete marker's link and v1's unlink land before either relist, and
    the null relist links first. Both answer ConcurrentModification; the null data and v1 are stored
    and listed, v1 current;
  - each again with the newer version's relist first, whose outcome stays as today;
  - V21's adversarial harness, its random families H10 (null) and H12 (named), 2000 schedules each:
    0 schedules leave the older version current, the other families' tallies as V21 leaves them.
- **PR:** one. **Brief:** about 30 lines.

### Task V24: a version left unlisted is still expired and blocks DeleteBucket

Found by V21's task re-review and numbered here before V21 merged (PP-12). Its re-review 3 reports
it as N7, pre-existing on main. A version whose head (the OLH head, for the null version's data)
and instance entry stay while its list entry is gone is in no listing, and each reader below finds
versions only through the listing:

- lifecycle's expiration walks `ListObjects` with `ListVersions` (`lcBucket.rule` and
  `lcBucket.walk`, `internal/driver/lc_bucket.go:280` and `internal/driver/lc_bucket.go:360`), so
  no rule expires it;
- DeleteBucket's emptiness check reads the same unordered listing, versions included
  (`checkBucketEmpty`, `internal/driver/bucketops.go:366-383`), so the bucket reads as empty.
  DeleteBucket then removes the index shards whole (`cleanIndex`,
  `internal/driver/bucketops.go:141-165`), the instance entry with them, and the version's head and
  tails stay in the data pool with nothing naming them. The purging removals end in the same check;
- the bucket index header keeps counting it, since no DEL completed for it, so `BucketStats`
  (`internal/driver/stats.go:408-417`) and the owner's stats synced from it count it until the
  bucket is deleted, and nothing counts its objects after.

V21's adversarial review adds one more path in its re-run 4, as R4-M3, older than V21 and the same
on main: a null version that was its key's only one, where a delete leaves the data's index record
behind with the data gone (Behaviour 1's last path, and Behaviour 7).

- **Layer:** driver. **Files:** the lifecycle walk (`lcBucket.rule`, `lcBucket.walk` and
  `lcVersionPager` in `internal/driver/lc_bucket.go`); DeleteBucket's emptiness check and removal
  (`checkBucketEmpty`, `DeleteBucket` and `cleanIndex` in `internal/driver/bucketops.go`, and
  `claimRemoval` in `internal/driver/bucketadmin.go`) and the admin bucket removal
  (`DeleteBucketWithChildren` in `internal/op/adminpurge.go`); the
  relist paths (`refusedRemoval`, `relistVersion`, `relistNull` and `relistBelow` in
  `internal/driver/delete_versioned.go`), and, where design (A) puts its marker, the replay's keep
  and the writer's check (`applyOLHLog` in `internal/driver/olh_head.go`, `removeInstance` and
  `checkRemoval` in `internal/driver/olh.go`); for Behaviour 7, the delete naming `null` in
  `internal/driver/delete_versioned.go` and the replay's clear of the OLH (`applyOLHLog`,
  `finishOLHLog` and `clearOLHHead` in `internal/driver/olh_head.go`); their
  specs; `docs/differences.md`; `docs/ceph-upstream-bugs.md`; `docs/rados-format-opportunities.md`
  under (A). **Cluster:** no for the emulator specs. A cluster spec is needed only if (B) is chosen:
  `bi_list` is a class call rgw-go has not made, and the emulator's must be pinned against the
  class on both releases.
- **Security boundary:** quota accounting, the bucket-deletion path and, for Behaviour 7, the
  versioned delete's replay; adversarial review applies (PP-14). Every text on the quota side,
  here, in `docs/differences.md` and in the registry, states the mechanism only.
- **Behaviour:**
  1. The paths that leave a version stored and unlisted, as `docs/differences.md` records them
     (verify each at implementation, and add any found since):
     - a refused versioned removal whose relist does not link the version ("A refused versioned
       removal re-links the version, unless a newer null write owns the null key"): on main, the
       null relist's five refused rounds; after V21, the four cases its entry lists: an unbroken
       stream of other writers' changes up to the relist's bound, a relist that gave way to a removal
       whose delete never replays and whose replay keeps the version for its lock, a gateway stop
       between the refused replay's trim and the relist's link, and a failed read or write of the
       relist;
     - a replay's keep of a locked version ("A replay keeps another writer's version whose object
       lock holds"): radosgw's removal of a locked version that an rgw-go replay applies first; a
       writer whose gateway stops between its unlink and its replay, or whose request ends while
       its unlink is in flight; a writer whose own replay runs out of passes with its entries still
       logged; a writer with no `Expect` whose version another replay kept and whose lock ended
       before its check;
     - a failed versioned write ("rgw-go removes the instance a failed versioned write made"): a
       link whose outcome is unknown, or a removal that fails, leaves the head and an instance
       entry never linked, as radosgw's `set_olh` does;
     - a CompleteMultipartUpload version whose link never landed ("AbortMultipartUpload leaves a
       completed upload's parts alone"), until an abort removes it; DeleteBucket aborts the
       bucket's uploads after its emptiness check, so confirm that the abort takes it;
     - a write that goes on behind a stranded version marker as radosgw's does ("An unversioned
       write of a key whose OLH a delete left pending removal clears it first, and is listed"): an
       index entry that does not decode, or a write that meets a reshard;
     - a delete naming `null` after a refused null delete whose relist ended without linking,
       when the null data was the key's only version (R4-M3; V21's adversarial harness, J5, the
       same at V21's head, at main and at the head of its re-run 3). The one path here that leaves
       nothing stored. The refused delete's null delete marker stays current after its 409: the
       key reads 404, ListObjectVersions shows that marker alone, latest, and a read naming `null`
       finds the data. One delete naming `null` takes the marker first, and the data with it: the
       key's head object, which holds the null data, is gone and ListObjectVersions is empty. The
       data's instance record stays in the index, `exists=true`, and the bucket index header still
       counts it, so `BucketStats` and the owner's stats do; no listing shows it and no request
       reaches it, a second delete naming `null` answering NoSuchKey. J5 observed that state and
       did not trace the delete. By reading, the step is the delete's replay, which finds no
       version left and clears the key's OLH: `clearOLHHead` (`internal/driver/olh_head.go:688-709`)
       removes the head with a plain remove and sends no index op for the record. So, by reading
       and not run, any tails of the data stay in the data pool with nothing naming them.
       DeleteBucket, finding the listing empty, removes the record with the index shards.
  2. A version in that state is either listed again, or found and handled by lifecycle and by
     DeleteBucket: lifecycle's rules act on it as on a listed version, and DeleteBucket answers 409
     BucketNotEmpty while it exists, or removes its head, tails and index entries with the bucket.
     DeleteBucket never orphans its objects, and the bucket's stats count exactly the versions
     stored.
  3. The two candidate designs; the implementer costs both before choosing:
     - (A) Each path that leaves the state also leaves a durable marker naming the version, which
       a later operation consumes: lifecycle's pass and DeleteBucket's check read the markers and
       list each version again, or expire or remove it. No record in radosgw's formats serves.
       The OLH log carries only the class's link, unlink and instance-removal ops
       ([cls_rgw_types.h:514-517](https://github.com/ceph/ceph/blob/v19.2.7/src/cls/rgw/cls_rgw_types.h#L514-L517),
       [cls_rgw_types.h:513-516](https://github.com/ceph/ceph/blob/v20.2.4/src/cls/rgw/cls_rgw_types.h#L513-L516)).
       A pending attr sits on the OLH head, which no listing reaches, and expires after
       `rgw_olh_pending_timeout_sec`
       ([rgw_rados.cc:8904-8934](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/driver/rados/rgw_rados.cc#L8904-L8934),
       [rgw_rados.cc:9650-9680](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/driver/rados/rgw_rados.cc#L9650-L9680)).
       So the marker is expected to be a new rgw-go object, such as an omap object per bucket that
       names the versions, which radosgw neither reads nor removes. That is a format addition:
       record it in `docs/rados-format-opportunities.md`, with what a mixed fleet's radosgw
       DeleteBucket then leaves. Cost: a write on each path rgw-go observes, which are rare. A
       gateway stop or an unknown outcome needs the marker written before the step that can leave
       the state, a write on every versioned write or delete; otherwise those cases stay uncovered,
       and the task says which.
     - (B) Lifecycle and DeleteBucket's emptiness check read the instance-entry namespace through
       `bi_list` and take an instance entry with no list entry for a version in this state. That
       conflicts with D8, which keeps `bi_list` out of scope, and needs the owner's ruling before it
       is chosen. Cost: for DeleteBucket, a bucket whose listing reads empty holds only such
       entries, so one `bi_list` read per shard; for lifecycle, a scan of every instance entry on
       each pass, joined against the listing, at least doubling the pass's index reads.
     - DeleteBucket's detector needs neither design: it is each shard's recount, which still
       counts such a version, and not the stored header, which drifts (Behaviour 6). A count that
       drifts from the index for other reasons must not make a bucket undeletable. (A) or (B)
       stays the choice for lifecycle and the listing.
  4. radosgw reaches the state too, through its failed links and its own stranded writes, and
     handles it as rgw-go does today. Its DeleteBucket checks through the listing, never `bi_list`:
     `RadosBucket::remove` lists the bucket's versions unordered and refuses on any entry
     ([rgw_sal_rados.cc:362-383](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/driver/rados/rgw_sal_rados.cc#L362-L383),
     [rgw_sal_rados.cc:379-400](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/driver/rados/rgw_sal_rados.cc#L379-L400)),
     then `delete_bucket`'s `check_bucket_empty` reads `cls_bucket_list_unordered` again
     ([rgw_rados.cc:5259-5304](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/driver/rados/rgw_rados.cc#L5259-L5304)
     and [rgw_rados.cc:5320-5325](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/driver/rados/rgw_rados.cc#L5320-L5325),
     [rgw_rados.cc:5723-5768](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/driver/rados/rgw_rados.cc#L5723-L5768)
     and [rgw_rados.cc:5945-5950](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/driver/rados/rgw_rados.cc#L5945-L5950)),
     whose class method drops every key in the 0x80 namespace
     ([cls_rgw.cc:194-244](https://github.com/ceph/ceph/blob/v19.2.7/src/cls/rgw/cls_rgw.cc#L194-L244),
     [cls_rgw.cc:244-294](https://github.com/ceph/ceph/blob/v20.2.4/src/cls/rgw/cls_rgw.cc#L244-L294)).
     Its lifecycle lists through `bucket->list` with `list_versions`
     ([rgw_lc.cc:365-380](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_lc.cc#L365-L380),
     [rgw_lc.cc:365-380](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_lc.cc#L365-L380)).
     The class accounts a version on its instance entry's ADD
     ([cls_rgw.cc:1168-1185](https://github.com/ceph/ceph/blob/v19.2.7/src/cls/rgw/cls_rgw.cc#L1168-L1185),
     [cls_rgw.cc:1301-1318](https://github.com/ceph/ceph/blob/v20.2.4/src/cls/rgw/cls_rgw.cc#L1301-L1318)).
     Its only reader of instance entries, `radosgw-admin bucket check unlinked`, reads `bi_list`
     and takes only never-linked entries, at `versioned_epoch` 0
     ([rgw_bucket.cc:690-762](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/driver/rados/rgw_bucket.cc#L690-L762),
     [rgw_bucket.cc:841-913](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/driver/rados/rgw_bucket.cc#L841-L913)),
     so it reaches the failed-write case alone.
  5. Record the differences in `docs/differences.md`: DeleteBucket's refusal or removal where
     radosgw deletes the bucket and leaves the objects; lifecycle acting on, or the listing
     showing, a version radosgw leaves unlisted; what a mixed fleet's radosgw still leaves; and
     the marker under (A) or the `bi_list` reads under (B). Add or update the registry entry for
     radosgw's DeleteBucket leaving such a version's objects, mechanism only, and update the
     differences entries in Behaviour 1 that say nothing finds the version.
  6. Three PRs, in this order:
     - Behaviour 7's PR first. It changes the delete path and needs neither design. It lands
       before the DeleteBucket PR because the DeleteBucket check refuses a bucket that a counted
       record with no data occupies, and an S3 user reaches that record through Behaviour 7's
       path, a null delete under contention on a suspended bucket (Behaviour 1's last path). With
       the check in place and Behaviour 7 not, that bucket refuses DeleteBucket for good, through
       S3 and through the admin index fix, whose recount keeps the record (V24's adversarial
       review, V24-2, its probe P4 on both releases).
     - The DeleteBucket PR: DeleteBucket never deletes a bucket while such a version exists. A
       deleted bucket turns a repairable state into a permanent one, so this goes before lifecycle
       and the listing. Its design, chosen in its review:
       - DeleteBucket decides on each shard's recount, the calculated header the class's
         read-only check-index op returns, summed over every category, never on the stored
         header
         ([cls_rgw.cc:3035-3114](https://github.com/ceph/ceph/blob/v19.2.7/src/cls/rgw/cls_rgw.cc#L3035-L3114)
         and [cls_rgw.cc:3128-3140](https://github.com/ceph/ceph/blob/v19.2.7/src/cls/rgw/cls_rgw.cc#L3128-L3140),
         [cls_rgw.cc:3361-3434](https://github.com/ceph/ceph/blob/v20.2.4/src/cls/rgw/cls_rgw.cc#L3361-L3434)
         and [cls_rgw.cc:3461-3478](https://github.com/ceph/ceph/blob/v20.2.4/src/cls/rgw/cls_rgw.cc#L3461-L3478)).
         The stored header drifts above the index through ordinary traffic. The class's link of
         a null delete marker over null data writes the marker's instance entry with `exists`
         kept from the data it read, since `init_as_delete_marker` resets the key, flags, meta
         and tag and leaves `exists`
         ([cls_rgw.cc:1350-1358](https://github.com/ceph/ceph/blob/v19.2.7/src/cls/rgw/cls_rgw.cc#L1350-L1358),
         [cls_rgw.cc:1476-1484](https://github.com/ceph/ceph/blob/v20.2.4/src/cls/rgw/cls_rgw.cc#L1476-L1484)).
         The header never counted that entry, but the recount and a reshard do, and the
         marker's later removal takes the entry without uncounting it
         ([cls_rgw.cc:1970-1978](https://github.com/ceph/ceph/blob/v19.2.7/src/cls/rgw/cls_rgw.cc#L1970-L1978),
         [cls_rgw.cc:2117-2126](https://github.com/ceph/ceph/blob/v20.2.4/src/cls/rgw/cls_rgw.cc#L2117-L2126)).
         So a suspended bucket's DELETE, then a reshard or the admin index fix, then the
         marker's removal, leave the header one above an empty index, and a check on the stored
         header would refuse that empty bucket until another admin fix (V24's task review, F1,
         reproduced in the emulator on both releases). The recount counts only entries that
         exist.
       - The check-index op is the one rgw-go's admin index check already sends (`CheckIndex`,
         `internal/driver/bucketadmin.go:139`). It writes nothing and returns counts, not entries,
         so D8's exclusion of `bi_list`, `bi_put` and the repair paths does not reach it. The
         rebuild op is never sent. A bucket whose listing reads empty holds only unlisted
         entries, so the recount's scan is small.
       - It counts the generation the removal removes, read after the removal's claim has read
         the bucket instance again (`claimRemoval`, `internal/driver/bucketadmin.go:903`). A
         reshard that commits between DeleteBucket's first read and its claim moves the index to
         a new generation. A count of the old one reads its removed shards, and the removal then
         takes the new one with the version's entry and leaves its head (V24's adversarial
         review, V24-1, its probe P1 on both releases). When the generation differs from the one
         the listing read, DeleteBucket lists and counts again on the new one, or refuses; the PR
         records which. A shard that cannot be read refuses, and never counts as 0.
       - An admin bucket removal with `purge-objects` (`DeleteBucketWithChildren`,
         `internal/op/adminpurge.go:119`) skips the check and keeps today's behaviour. That is the
         operator's way out. A counted record with no data that no S3 request reaches stays
         possible after Behaviour 7: a gateway stop between a version's head removal and its
         awaited completion, a failed awaited completion, or a radosgw that drops a failed
         completion. The admin index fix's recount keeps such a record, and without the way out
         rgw-go would offer none, since its admin removal goes through the same DeleteBucket
         (`internal/op/adminpurge.go:31`, `internal/op/adminpurge.go:126`). What the purge leaves
         is radosgw's behaviour, already in the registry. S3 DeleteBucket and an admin removal
         without `purge-objects` refuse. `docs/differences.md` says so.
     - The lifecycle-and-listing PR last, with its design, (A) or (B). Once the DeleteBucket check
       has landed, a bucket holding an unlisted version refuses DeleteBucket, and its owner cannot
       always name that version through S3: no one holds the id of a version whose lifecycle
       expiration was refused and whose relist ended (V24's adversarial review, V24-3). So this
       PR must make every unlisted version reachable through S3, by the listing or by lifecycle,
       or the bucket stays undeletable through S3 for its owner. Until it lands, the admin
       removal with `purge-objects` is the only way out, and `docs/differences.md` says so.
  7. A delete naming `null` leaves no counted, unreachable index record. Behaviour 1's last path
     leaves no version stored, so Behaviour 2 does not reach it; this does. When the delete takes
     a null delete marker over null data an earlier refusal kept, it does one of two things,
     chosen by the implementer:
     - leaves the data whole: head, tails and instance record kept and counted, the data
       readable and deletable by `null`, the next delete naming `null` taking it, as the same
       state with an older version below already behaves. The key's replay keeps the head where
       the delete's own refusal or lock kept the null data (`keepHead`,
       `internal/driver/olh_head.go:609-617`); here the refusal was an earlier delete's and is no
       longer in the log, so a replay about to clear the OLH cannot tell from its log alone that
       the data is there. What the key reads after the marker goes, the data neither listed nor
       current, is Behaviour 2's state and is handled there;
     - or takes the data in that same delete: its head, its tails, and its instance record with
       the header's count, so that nothing of the key stays.

     Either way no step leaves the record counted with its head gone, and no tail without a
     record naming it. radosgw never reaches the state. The class's link of a null delete marker
     over null data logs the data's removal in the same call
     ([cls_rgw.cc:1705-1734](https://github.com/ceph/ceph/blob/v19.2.7/src/cls/rgw/cls_rgw.cc#L1705-L1734)
     and [cls_rgw.cc:1806-1810](https://github.com/ceph/ceph/blob/v19.2.7/src/cls/rgw/cls_rgw.cc#L1806-L1810),
     [cls_rgw.cc:1846-1875](https://github.com/ceph/ceph/blob/v20.2.4/src/cls/rgw/cls_rgw.cc#L1846-L1875)
     and [cls_rgw.cc:1947-1951](https://github.com/ceph/ceph/blob/v20.2.4/src/cls/rgw/cls_rgw.cc#L1947-L1951)),
     and the replay removes it through `delete_obj` with no write-tag guard
     ([rgw_rados.cc:8530-8541](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/driver/rados/rgw_rados.cc#L8530-L8541),
     [rgw_rados.cc:9276-9287](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/driver/rados/rgw_rados.cc#L9276-L9287)),
     so the data, its record and its count are gone once the marker is written, and a delete
     naming `null` takes the marker alone and leaves nothing of the key. The first choice
     differs from radosgw in keeping data radosgw removed, as the refusal already does; the
     second ends where radosgw does, one delete later. Record the choice, what the key reads in
     between, and the state Behaviour 1 records today in `docs/differences.md`, in the entry "A
     refused versioned removal re-links the version, unless a newer null write owns the null
     key".
- **Specs:** against the emulator, on both releases, a version left unlisted by each path in
  Behaviour 1 that the emulator can reach:
  - lifecycle expires it under a rule that matches it, or it is listed again;
  - DeleteBucket answers 409 BucketNotEmpty, or deletes the bucket with no head, tail or index
    object of the version left;
  - the bucket's stats match the versions stored, before and after;
  - a bucket with no such version deletes, and a pass expires, as today;
  - the DeleteBucket PR's design (Behaviour 6): a null delete marker over null data, counted by
    a reshard or by the admin index fix and then removed, leaves a bucket that deletes; a reshard
    that commits between DeleteBucket's first read and its count leaves no head behind; an admin
    removal with `purge-objects` deletes a bucket a counted record with no data occupies, and S3
    DeleteBucket and an admin removal without it refuse that bucket;
  - Behaviour 7, on both releases against the emulator: on a suspended bucket, null data as the
    key's only version; a null delete refused (an attr write moves the head's write tag after
    the marker's link) and its relist ended before it links (stopped after the refused replay's
    trim, as J5 stops it); then deletes naming `null` until nothing of the key is left. After
    each delete the header's count and `BucketStats` equal the versions stored, every instance
    record of the key belongs to a version a read or a delete naming it reaches, and no tail is
    left that no record names; at the end no head, tail or index record of the key remains.
    Under the first choice a read naming `null` returns the data until the delete that takes
    it. The same with an older version below the null data, whose outcome stays as today; and
    V21's adversarial harness's J5 leaves no record on its null-only row.
- **PR split:** three (Behaviour 6 and 7). **Brief:** about 50 lines.

### Task V25: a link refuses to land on a version a replay's removal has prepared

Found by V22's task review (its central question 3) and its adversarial review (M3), and numbered
here before V22 merged (PP-12). V22's compare refuses a replay's removal of a version a link has
listed since the replay read the log, up to the removal's first index op, its prepare. V22's
Behaviour 4 leaves the window after it open: between the removal's prepare and its index
completion, a link of the version finds the instance entry still present, and the completion then
removes that entry from under the list entry the link wrote. The class's link refuses only a
missing instance entry and never reads its `exists`
([cls_rgw.cc:1668-1688](https://github.com/ceph/ceph/blob/v19.2.7/src/cls/rgw/cls_rgw.cc#L1668-L1688),
[cls_rgw.cc:1809-1829](https://github.com/ceph/ceph/blob/v20.2.4/src/cls/rgw/cls_rgw.cc#L1809-L1829)),
so it also lands on the placeholder a removal's prepare writes, `exists=false`, once another removal
has taken the version
([cls_rgw.cc:851-867](https://github.com/ceph/ceph/blob/v19.2.7/src/cls/rgw/cls_rgw.cc#L851-L867),
[cls_rgw.cc:983-999](https://github.com/ceph/ceph/blob/v20.2.4/src/cls/rgw/cls_rgw.cc#L983-L999)).
rgw-go's own linkers give way only to a removal still in the OLH log, and any replay that read the
removal trims it on its own schedule: the refused delete's own replay before its relist, or a third
request's. The linkers that land there:

- the relist (`relistVersion`, `relistBelow` and `relistNull`,
  `internal/driver/delete_versioned.go:698`, `internal/driver/delete_versioned.go:1001` and
  `internal/driver/delete_versioned.go:818`): its epoch-0 link at a new epoch, and its link at the
  version's own epoch, below a newer one;
- the CompleteMultipartUpload retry (`linkRecorded`, `internal/driver/mp_complete.go:628`), which
  gives way to nothing: a link at a new epoch, and once the OLH names the gone version the key
  refuses every later write (V22's case 1);
- the lifecycle transition (`linkVersion`, `internal/driver/put_versioned.go:337`, which V22 routes
  through its `linkTransition`): at the OLH entry's epoch when the entry names the version, and at
  the version's own epoch, below the entry's, otherwise;
- `keepCurrent` (`internal/driver/lc_transition.go:230`): at the OLH entry's epoch as read;
- radosgw, on a mixed fleet: its PutObject naming a version's id, and its transition.

Each leaves a list entry naming a version whose head and instance entry are gone. A link at a new
epoch or at the entry's own logs a LINK_OLH, and only one below the entry's takes the class's
old-epoch path
([cls_rgw.cc:1503-1517](https://github.com/ceph/ceph/blob/v19.2.7/src/cls/rgw/cls_rgw.cc#L1503-L1517),
[cls_rgw.cc:1630-1644](https://github.com/ceph/ceph/blob/v20.2.4/src/cls/rgw/cls_rgw.cc#L1630-L1644)),
so after a logged link the next replay also leaves the OLH naming the gone version. The figures,
from V21's adversarial harness, 2000 schedules a random family:
- V22's gate, main to V22's head: the retry's link landing after a removal's prepare (B6,
  scripted) 2 and 2; the swept write after a disconnect (I7) 24 and 8; the random families H1 2
  and 4, H3 2 and 1, H4 6 and 18, G8 5 and 6, H5 0 and 1, H10 0 and 3. Every dangling schedule
  V22's review and implementer traced lies in this window.
- V22's adversarial review: a link of the version at each op of a replay's removal (P1) is kept up
  to the prepare and dangles after it, on both releases, with the OLH naming the version for a link
  at a new epoch. A transition racing a plain delete and two readers (T1) dangles in 12 runs at
  V22's head, 776 at main, with the transition and the delete both answered success. H5's seed
  1877 is the placeholder case: the relist linked a version whose head had been gone for 31 steps.
- Part of H4's and H10's rise is V22's own retry (its adversarial I2), which V22's fix round removes.

- **Layer:** driver. **Files:** the relists (`refusedRemoval`, `relistVersion`, `relinkOLHEntry`,
  `relistNull`, `relinkOrMove` and `relistBelow` in `internal/driver/delete_versioned.go`); the
  CompleteMultipartUpload retry (`linkRecorded` and `recordedLinkState` in
  `internal/driver/mp_complete.go`); the link's compare (`olhLinkFields` and `linkOLH` in
  `internal/driver/olh_index.go`, and `setOLH` in `internal/driver/olh.go`, which fills it); the
  transition's link (`linkVersion` and V22's `linkTransition` in `internal/driver/put_versioned.go`)
  and `keepCurrent` in `internal/driver/lc_transition.go`; for Behaviour 8, the record and its
  consumer V24's lifecycle-and-listing PR adds (`recordUnlisted` and `settleUnlisted`) and the
  stale-op rule the consumer shares with the abort (`expireStaleOps` in
  `internal/driver/mp_abort.go`); their specs, the consumer's in
  `internal/driver/delete_expect_test.go` and `internal/driver/lc_bucket_test.go`;
  `docs/differences.md`, the window's paragraph in the entry V22 adds ("A replay keeps a version a
  link lists again after it read the log") and the entry V24's lifecycle-and-listing PR adds
  ("Lifecycle and a bucket delete list again a version a replay left unlisted"); the registry entry
  V20 adds. **Cluster:** no.
- **Security boundary:** the versioned write's replay; adversarial review applies (PP-14).
- **Behaviour:**
  1. Each rgw-go linker reads the version's instance entry before its link, after its own last
     write to that entry: the relist's reset (`resetCurrent`), the retry's completion
     (`completeRecordedEntry`), the transition's index completion. For the null version that is
     the null data's entry (`nullDataEntry`). An entry with `exists=false` names no data, a
     removal's placeholder or a completed DEL with another op still pending, and the linker gives
     way to it at once. A pending DEL in the entry is a removal between its prepare and its
     completion, and the linker waits it out. A pending op of any other kind is no reason to wait.
  2. The wait's bound is the one a conditional link spends on another writer's pending
     modification: `olhCondBackoffs` backoffs, 318-635 ms in all
     (`internal/driver/olh_cond.go:34-47`), the entry read again after each. A DEL still pending
     after them is given way to, whatever its age. No linker cancels it or links over it. The
     reasons:
     - A live removal sends its head removal and its awaited completion straight after its
       prepare (`removeInstance`, `internal/driver/olh.go:1012`), so a DEL that outlives the wait
       is a removal stalled in RADOS or one whose gateway stopped.
     - The two cannot be told apart before the shard's tag timeout, 120 s by default. That is the
       age at which the class drops a pending op
       ([cls_rgw.cc:2215-2226](https://github.com/ceph/ceph/blob/v19.2.7/src/cls/rgw/cls_rgw.cc#L2215-L2226)
       and [cls_rgw.cc:2283-2299](https://github.com/ceph/ceph/blob/v19.2.7/src/cls/rgw/cls_rgw.cc#L2283-L2299),
       [cls_rgw.cc:2385-2396](https://github.com/ceph/ceph/blob/v20.2.4/src/cls/rgw/cls_rgw.cc#L2385-L2396)
       and [cls_rgw.cc:2453-2469](https://github.com/ceph/ceph/blob/v20.2.4/src/cls/rgw/cls_rgw.cc#L2453-L2469)),
       and at which rgw-go's abort cancels one (`expireStaleOps`,
       `internal/driver/mp_abort.go:387-435`). Waiting that long would hold a client's
       CompleteMultipartUpload, and a lifecycle pass, for two minutes a version.
     - A link over a removal that then completes leaves the state this task closes. Giving way
       leaves the version as its removal leaves it: removed, or, where the remover stopped, stored
       and unlisted. V24's lifecycle-and-listing PR finds that state only through its record, its
       design (A), so the give-way records the version, and the record's consumer clears the stale
       DEL before it lists the version again (Behaviour 8). The cost is then a version unlisted
       until lifecycle's next pass or a bucket delete lists it again, as a relist that ends before
       its link leaves one. Add the path to V24's Behaviour 1 and to the differences entry it
       updates.
  3. A link that gives way answers:
     - the relist: as its give-way to a logged removal does today, nothing linked, and the delete
       whose refusal it serves answers ConcurrentModification
       (`internal/driver/delete_versioned.go:241`);
     - the CompleteMultipartUpload retry: InternalError with the upload's meta object kept, as
       `linkRecorded` answers today for a version it cannot link safely, its instance entry gone or
       another write's (`internal/driver/mp_complete.go:622-627`). Success would answer for a
       version a delete is removing, and would retire the meta object, the record of the upload's
       parts, while a stopped remover may have left those parts stored. Such a version is then on
       V24's path of a CompleteMultipartUpload version whose link never landed;
     - the transition and `keepCurrent`: as V22's give-way, NoSuchKey, with no `keepCurrent` and no
       notification, the rewritten head and its tails going to the removal.
  4. Each link compares the instance entry as read in Behaviour 1, beside the OLH entry the relist's,
     the transition's and `keepCurrent`'s links already compare (`olhRelink.olh`). A removal's
     prepare that lands after the read adds its DEL to the entry, so the link's op is refused with
     nothing linked, and the next round reads the DEL. `olhLinkFields.cmp` holds one entry today
     (`internal/driver/olh_index.go:63-70`), which `linkOLH` sends as one OMAP_CMP
     (`internal/driver/olh_index.go:120-125`) and `setOLH` fills from `olhRelink.olh` alone
     (`internal/driver/olh.go:280-283`). It becomes a list, each entry an OMAP_CMP in the link's op
     before the class's call. The CompleteMultipartUpload retry, which compares nothing today
     (`internal/driver/mp_complete.go:654-655`), sends the instance entry alone. A refused compare is
     the linker's lost round, under its existing bound; the retry reads again within Behaviour 2's
     wait and answers as a give-way once it is spent.
  5. The relist refuses a version whose head is gone. `relistVersion` reads the head at a round's
     start only (`internal/driver/delete_versioned.go:710-713`), and `relistBelow` not at all
     (`internal/driver/delete_versioned.go:1001-1057`). Each relist reads the head after its
     instance-entry read and before its link, the OLH head's data for the null version as
     `relistNull` reads it (`internal/driver/delete_versioned.go:839-841`), and links nothing when
     it is gone.
  6. radosgw's links are recorded, not fixed. They carry neither the wait nor the compare, and
     radosgw's replay compares nothing, so a mixed fleet keeps the window. The differences entry's
     window paragraph and the registry entry V20 adds then name radosgw's links and replay alone as
     reaching it, and the registry entry's rgw-go line says what rgw-go's linkers do.
  7. The RADOS state stays radosgw's. The compares are OMAP_CMP steps in the link's own op, as V21's
     and V22's are, and the waits only read. Nothing is written that radosgw does not write. The
     records Behaviour 8 adds go to V24's rgw-go object, which radosgw neither reads nor removes.
  8. A give-way to a DEL still pending after the wait records the version, and the record's
     consumer clears that DEL first. Under V24's design (A) lifecycle and DeleteBucket find only a
     recorded version, and they list it again through the same relist, which would give way to the
     same DEL:
     - The relist, the transition and `keepCurrent`, each when it gives way to such a DEL, record
       the version in V24's unlisted-version object, `rgw-go.unlisted.<bucket id>` (`recordUnlisted`
       at that PR's head), under the OLH tag the linker read, before it answers. A version already
       recorded, as a refused removal's is by its replay, takes the newer record. A record that
       fails is logged, the linker answers as Behaviour 3 says, and the version is left as the
       removal left it. The CompleteMultipartUpload retry records nothing: the upload's meta object
       names its version, and the abort removes that version once it has canceled the ops pending
       past the tag timeout (`expireStaleOps`), V24's Behaviour 1 path 4.
     - The consumer (`settleUnlisted` at that PR's head), before it lists a recorded version again,
       reads the version's instance entry and cancels each DEL pending there past the shard's tag
       timeout, as `expireStaleOps` does for the abort (`internal/driver/mp_abort.go:387-435`), the
       rule the class's `dir_suggest_changes` applies
       ([cls_rgw.cc:2283-2299](https://github.com/ceph/ceph/blob/v19.2.7/src/cls/rgw/cls_rgw.cc#L2283-L2299),
       [cls_rgw.cc:2453-2469](https://github.com/ceph/ceph/blob/v20.2.4/src/cls/rgw/cls_rgw.cc#L2453-L2469)).
       A DEL younger than that keeps the record for the next pass, and no relist runs. V24's settle
       age, 512 s, is past the default tag timeout, 120 s, so the DEL a give-way met is stale once
       its record settles, unless a later removal sent another. V26 then holds this cancel to the
       entry's own version, as it holds the abort's.
     - Trace, before implementing: a version still stored under a stale DEL is one no delete was
       answered success for, since a delete answers once its own replay has carried out its
       removal. A path on which a delete was answered and its version stays has the consumer finish
       that removal instead of listing the version again, and the specs pin it.
- **Specs:** on both releases, against the emulator:
  - each linker landing in the window: a replay's removal of X parked after its prepare, once
    before its head removal and once before its index completion; then the relist, its epoch-0
    link and its link below a newer version, the CompleteMultipartUpload retry, the transition and
    `keepCurrent`; then the removal completes. Each waits, then gives way and answers as Behaviour 3
    says. X's head, instance entry and list entry are gone, the OLH does not name X, and a later
    PutObject of the key links;
  - the same with the removal held past the wait: each gives way, linking nothing, and X stays as
    the removal left it, recorded but for the CompleteMultipartUpload retry;
  - Behaviour 8, with the remover stopped after its prepare, for the relist, the transition and
    `keepCurrent`, and for the null version through the relist and the transition: once the record
    has settled, lifecycle's pass, and DeleteBucket on a bucket without lifecycle, cancel the stale
    DEL and list X again, DeleteBucket answering 409 as V24's consumer does. X is then removed by
    its id and the bucket deletes, with no head, tail, index entry or record of X left;
  - a DEL younger than the tag timeout when the consumer runs: the record is kept and nothing is
    listed, and the next pass, once the DEL is stale, lists X;
  - the remover's DEL completing after the give-way: the consumer finds X gone and drops the
    record; a record that fails: the linker answers as Behaviour 3 says, logged;
  - the CompleteMultipartUpload retry's give-way records nothing, and the abort, past the tag
    timeout, removes X;
  - H5's shape: another removal takes X, a third request's replay trims, a later removal's prepare
    writes the placeholder, and the relist gives way;
  - a prepare landing between a linker's instance-entry read and its link refuses that link, for
    each linker; an attr write's pending op on the entry does not make it wait;
  - the relist of a version whose head is gone while its instance entry stays links nothing;
  - the null version, through the relist and the transition;
  - V21's adversarial harness with V22's adversarial additions, 2000 schedules a family: the
    dangling outcomes from Behaviour 4's window go to zero in every family rgw-go runs alone (B6,
    G8, H1, H3, H4, H5, H10, I7, T1, T4, T5, and P1's positions after the prepare), and any left is
    traced and shown to lie outside the window. The radosgw families (D1 to D3) stay as V22 leaves
    them. No new acknowledged-and-kept outcome and no new lost delete;
  - V22's specs, and the interleavings V21's specs pin, stay as they are.
- V23 also reworks the relists in `internal/driver/delete_versioned.go`. Behaviour 8 extends the
  record and consumer of V24's lifecycle-and-listing PR. **PR:** one. **Brief:** about 70 lines.

### Task V26: a cancel never lowers an index entry below a landed write

**With V60** (the owner, 2026-12-25). Commits: the cancels, the completions in place, then V60's schedule as specs,
with what V26 leaves of its behaviour. Each keeps its own specs and deliberate breaks. One that review stops leaves
the branch and becomes a task of its own before the merge. Joined, beyond the specs of each: V60's order through
one gateway and through two, and the rate of the 50 writers' spec on a suspended bucket.

Found by V22's adversarial review in its re-run 2 (R2-M1), pre-existing on main, and numbered here
before V22 merged (PP-12). An attribute write whose head write finds the version's head gone cancels
its index op (`internal/driver/attrs.go:92-98`), and `indexOp.cancel` sends pool -1 and epoch 0
whatever the entry holds (`internal/driver/indexop.go:383-388`). The class copies the op's version
onto the entry on every completion and cancel
([cls_rgw.cc:1080-1094](https://github.com/ceph/ceph/blob/v19.2.7/src/cls/rgw/cls_rgw.cc#L1080-L1094),
[cls_rgw.cc:1215-1229](https://github.com/ceph/ceph/blob/v20.2.4/src/cls/rgw/cls_rgw.cc#L1215-L1229)).
A removal that completed first left the entry not existing, at the removal's version, because
another write's op was still pending on it
([cls_rgw.cc:1141-1166](https://github.com/ceph/ceph/blob/v19.2.7/src/cls/rgw/cls_rgw.cc#L1141-L1166),
[cls_rgw.cc:1275-1299](https://github.com/ceph/ceph/blob/v20.2.4/src/cls/rgw/cls_rgw.cc#L1275-L1299)).
The cancel lowers that version, so the other write's late ADD completion is no longer stale and runs
as a fresh ADD
([cls_rgw.cc:1168-1198](https://github.com/ceph/ceph/blob/v19.2.7/src/cls/rgw/cls_rgw.cc#L1168-L1198),
[cls_rgw.cc:1301-1329](https://github.com/ceph/ceph/blob/v20.2.4/src/cls/rgw/cls_rgw.cc#L1301-L1329)):
the instance entry is made again with no head, unlisted and counted in the bucket's stats. V22's
adversarial schedule Q3 (writer AW) leaves it at main and at each V22 head the review ran. radosgw's
`set_attrs` cancels at the same version
([rgw_rados.cc:6912-6917](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/driver/rados/rgw_rados.cc#L6912-L6917)
and [rgw_rados.cc:9749-9759](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/driver/rados/rgw_rados.cc#L9749-L9759),
[rgw_rados.cc:7562-7567](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/driver/rados/rgw_rados.cc#L7562-L7567)
and [rgw_rados.cc:10485-10495](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/driver/rados/rgw_rados.cc#L10485-L10495)).
The copy is the registry's "cls_rgw complete_op writes a stale epoch back when it cancels", whose
rgw-go line says no client can work around it. By reading, two more forms reach the same state:

- a completion the class skips as stale copies its own, older version the same way, so two late
  completions of in-place rewrites after a removal, the older landing first, make the entry again
  with no cancel at all (that registry entry's completions at 10, 5 and 7);
- a cancel at a version read before a later write landed: `resetCurrent` cancels at the version its
  caller read before its prepare (`internal/driver/delete_versioned.go:1086-1103`, read at
  `internal/driver/delete_versioned.go:1007`) and compares nothing.

V22 restores the transition's head check, which covers the transition's own completion (its R2-I1).
**Since this was numbered** V54 gave the cancels that the completion manager sends a version one epoch below
the newest completion it remembers of the entry (`entryOrder`, `internal/driver/completion.go`), and V43 and
V45 end the null version's DEL on the entry as read, its cancel at the entry's own version
(`completeNullDel`, `internal/driver/null_completion.go`). What still lowers an entry:

- a cancel of an entry whose newest the manager does not know, which goes at -1:0 (`indexOp.cancel`,
  `internal/driver/indexop.go`). It knows of none that another gateway sent, none over a second old, and
  none that rgw-go awaited: those of a version, and of a plain or null entry on a bucket ever versioned;
- a cancel one epoch below this gateway's newest, where another gateway's is newer still;
- the cancels sent beside the manager at pool -1: `cancelPendingOp` (`internal/driver/mp_abort.go`) and
  `endDeadWrite` (`internal/driver/mp_cleanup.go`), the second under a compare;
- `resetCurrent`'s (`internal/driver/delete_versioned.go`), at the version its caller read, not compared;
- a completion the class skips as stale. Those that rewrite an entry in place can land after a removal:
  `SetObjectAttrs`'s (`internal/driver/attrs.go`), a write's with `headWrite.expect` (`linkVersion`,
  `internal/driver/put_versioned.go`, and `completePlain`, `internal/driver/headwrite.go`), and
  `completeRecordedEntry`'s (`internal/driver/mp_complete.go`).

Ceph has mended the class: a cancel, and a completion it skips, leave the entry's version
([ceph/ceph#72097](https://github.com/ceph/ceph/pull/72097), merged on 2026-10-16). That code runs in the OSD,
and neither release's has it, so a gateway can only send what a class without it leaves right.

- **Layer:** driver. **Cluster:** yes, both releases.
- **Files:** `internal/driver/indexop.go` and `internal/driver/completion.go` (the cancel);
  `internal/driver/mp_abort.go`, `internal/driver/mp_cleanup.go` and `internal/driver/delete_versioned.go`
  (the cancels sent beside the manager); `internal/driver/attrs.go`, `internal/driver/headwrite.go`,
  `internal/driver/put_versioned.go` and `internal/driver/mp_complete.go` (the completions in place); specs;
  `docs/differences.md`, `docs/ceph-upstream-bugs.md`.
- **Security boundary:** yes: the request path and quota accounting. Adversarial review applies (PP-14).
  Every text on the quota side states the mechanism only.
- **Decision:** the op that changes the entry compares it as read, and a cancel carries the entry's own
  version. `completeNullDel` works so today. Rejected:
  - a version read and not compared: a removal that completes in between is lowered just the same;
  - a check of the head before the completion: the head is in another pool, so no op covers both;
  - V54's version alone: this gateway does not know what another one wrote.
- **Behaviour:**
  1. No cancel of rgw-go's changes an index entry's version. Each reads the entry and sends its cancel at the
     entry's version, comparing the bytes read in the same op. A write that lands in between refuses the op,
     and the next round reads again.
  2. No completion in place, the last group above, makes again an entry that a removal has completed on, or
     applies below the entry's version. After its head write the writer reads the entry and sends nothing when
     its tag is no longer pending, Behaviour 1's cancel when the entry holds a version at or above its own, and
     otherwise its ADD, under the same compare. An entry that does not exist at a lower version or none, or that
     exists at another pool's, does not tell: the first is also what the write's own prepare makes where there was
     none, as for every `completeRecordedEntry`, and what a PUT whose completion is late leaves, and the second is
     what a radosgw's cancel leaves of any entry. The head, read after the entry, decides these: a removal prepares
     on the entry before it takes the head, so one that the read misses changes the entry or is pending on it.
  3. Each writer answers as today, with two exceptions. A write with `headWrite.expect` whose version a removal
     took links nothing and answers as over a removed head, NoSuchKey. `completeRecordedEntry`'s callers
     answer as for a completion that fails.
  4. The completions of other writes of a plain or null key keep their form, so an ordinary write costs no op
     more. What V54 leaves open between two gateways stays recorded.
  5. The rounds are bounded by `olhAttempts`. Past them the op stays pending and is logged, as after a head
     write that times out. The read and the op outlive the request, as the cancel does today. A cancel after a
     prepare whose outcome is unknown still reaches the shard after that prepare. No request waits for a
     cancel that it does not wait for today.
  6. A radosgw's cancels and stale completions still lower an entry, which is recorded.
- **Settled first:**
  1. The read costs little and the refusals much: in the 50 writers' spec every cancel that landed refused the
     others, over ten ops for each loser. So one op at a time goes out on an entry, and it ends all that wait there
     (`entryTurn`): 200 clients with 4 PUTs each of one key cost about half the index writes that they cost before.
     Turns alone would do for few writers only: a queue of 200 holds every link of a suspended bucket for seconds,
     and turns that lapse refuse each other. An awaited completion no longer waits
     for the cancels before it: behind their turns it came late, and lowered the entry of another gateway's.
  2. A late completion can meet the null version's entry after a removal. The OLH head stays there without
     data, which the read of the head tells.
- **What waits on V64:** V60's Behaviours 1 and 2 are not built here. Three completions of a key that land newest,
  oldest, middle still list the wrong object, as on main, with awaited completions and through one gateway too: the
  class skips the oldest and leaves its version on the entry, over which the middle one applies (tracker #80894). The
  order of an entry's completions is V64's, and V60's two behaviours with it.
- **Specs,** on a cluster of each release, the steps held with T-12's wrapper:
  - Q3: an attribute write's completion held after its head write; a second one prepares; a delete removes the
    version; the second one's head write is refused and cancels; the first one's completion lands. No entry of
    the version is left, and the stats count the versions stored. The same with a lifecycle transition as the
    late writer, and with two late completions, the older first.
  - V60's order, a loser's cancel between the two completions, through one gateway and through two: the newer write
    listed.
  - Each cancel above on an entry with another op pending: the entry's version as it was. The cancel of a failed
    write's new entry still removes it.
  - A prepare, a completion and a removal between the read and the op: refused, then judged anew.
  - CompleteMultipartUpload's retry and the abort after a removal of the recorded version: no entry made again.
  - Q3 with the second cancel a radosgw's: gone where the late completion is rgw-go's. With both a radosgw's the
    state stays, as recorded.
  - The ops of an attribute write that nothing races: one index read more, and its completion awaited.
  - `make check-schedules` at its default, green.
  - **Breaks:** no compare; the version read and not compared; -1:0; an ADD sent over an entry that does not exist.
- **s3-tests (PP-19):** none: the race needs steps held apart.
- **Exclusions and registry:** `docs/differences.md`, "An index completion older than its entry's newest goes as a
  cancel" and the text marked "tracked by V26"; the rgw-go lines of "cls_rgw complete_op writes a stale epoch back
  when it cancels".
- **PR:** one, or one for the cancels and one for the completions in place, with V60 in the second. **Brief:** about 35
  lines.

### Task V27: a delete naming `null` takes the null marker over kept data on an object-lock bucket

Found by V24 Behaviour 7's adversarial review (B7A-5), pre-existing on main, and numbered here
before that PR merged (PP-12). That PR's fix round closed B7A-1 and B7A-4 in the delete naming
`null` and left this one, whose fix lies in the op layer's read and in lifecycle's, outside that
PR's change. On an object-lock bucket no delete naming `null` can take a null delete marker that
sits above null data an earlier refusal kept (V24's Behaviour 1, the refused null delete whose
relist ended). The state arises on a suspended bucket whose versioning, and then object lock, are
enabled later: PutObjectLockConfiguration gives a versioning-enabled bucket the flag
(`internal/op/bucketobjectlock.go:155-159`).

The op layer's lock check reads the version through `StatObject` (`deleteUnderLock`,
`internal/op/objectlock.go:61`). `null` names the key's OLH head, and `headState` answers a head
with OLH attrs and a manifest as the null data (`internal/driver/stat.go:61-71`); the index lookup
that finds a marker runs only for a state that does not exist (`namedVersion`, reached at
`internal/driver/stat.go:50-52`). The store's delete resolves `null` in the class's
`read_key_entry` order, the marker first (`getInstanceEntryBI`,
`internal/driver/delete_versioned.go:334`). So the check reads the data and the delete meets the
marker:

- With a legal hold or a COMPLIANCE retention on the data, `verifyDeleteLock` answers 403
  AccessDenied before any unlink (`internal/op/objectlock.go:65`), though the marker holds no lock.
- Without one, the data's state becomes the removal's `Expect` (`guardRemoval`,
  `internal/op/objectlock.go:156-158`), which `expectRemoval` refuses against the marker's entry,
  "one a delete marker and the other not" (`internal/driver/delete_versioned.go:413-414`). Each of
  `deleteUnderLock`'s retries reads the data again (`internal/op/objectlock.go:60-77`), and the
  lost race is the answer: 204 with nothing removed for DeleteObject
  (`internal/op/deleteobject.go:172-173`), the key's ConcurrentModification for DeleteObjects
  (`internal/op/deleteobjects.go:435-437`).
- Lifecycle's removal of the marker reads it again through `StatObject` and skips it unless that
  state is a marker (`lcBucket.removeVersion`, `internal/driver/lc_actions.go:393-408`). The skip
  comes before the bucket's object-lock check (`internal/driver/lc_actions.go:418`), so lifecycle
  skips the marker on any versioned bucket, with object lock or without. By reading, not run.

The marker, and the key's 404 above the data, stay through S3 and lifecycle. V24 Behaviour 7's
adversarial spec OL, which emulates the op layer, reproduces the case without a lock on both
releases, at main and at that PR's head; the hold's 403 is by reading.

- **Layer:** op and driver. **Files:** the op layer's object-lock check (`deleteUnderLock`,
  `verifyDeleteLock` and `guardRemoval` in `internal/op/objectlock.go`) and the store read it makes
  (`op.ObjectStore` in `internal/op/object.go`, with memstore and the generated fakes, which change with the interface;
  `objectState`, `headState` and `namedVersion` in `internal/driver/stat.go`); lifecycle's removal
  (`lcBucket.removeVersion` in `internal/driver/lc_actions.go`); their specs, the op layer's over
  the RADOS store in `internal/driver/delete_lock_op_test.go`; `docs/differences.md`, the entry "A
  refused versioned removal re-links the version, unless a newer null write owns the null key",
  where V24 Behaviour 7 records the kept state, and "Lifecycle removes an object only as it was
  listed". **Cluster:** no.
- **Security boundary:** object lock and the versioned delete path; adversarial review applies
  (PP-14). No change may let a delete remove data its lock holds.
- **Behaviour:**
  1. The read that decides a removal naming `null` resolves the null version in the index's order:
     the null delete marker first, then the null data. `deleteUnderLock` makes it for the lock
     check of a delete whose request names `null`, and lifecycle's removal for its re-read of a
     version it lists as `null`. A marker there is answered as `namedVersion`
     answers one: a state that does not exist, `DeleteMarker` set when it is listed, with its
     entry's mtime and versioned_epoch. Otherwise the answer is the head's, the null data with its
     attrs, as today. The marker holds no lock, so the check passes it
     (`internal/op/objectlock.go:107-109`), and its state becomes the removal's `Expect`, which
     `expectRemoval` takes as a marker (`internal/driver/delete_versioned.go:411-418`), the unlink
     comparing the marker's entry as read (`olhMarkerCmp`). V24 Behaviour 7's keep then leaves the
     data whole for the next delete naming `null`, as on a bucket without object lock.
  2. The data's lock still holds when a delete reaches it. With the marker gone the read finds the
     data, the check reads its lock, and a hold or a COMPLIANCE retention answers 403 AccessDenied
     with nothing removed. A removal stays held to what its check read:
     - a delete whose check read the marker, and whose removal finds the data because another
       delete took the marker in between, is refused by `expectRemoval` and checks again on the
       data, within `lockedDeleteRetries`;
     - a delete whose check read the data, and whose removal finds a marker linked since, is
       refused and takes the marker in a later round, as today.

     No order of reads and writes lets an unlink of the data follow a check that read the marker.
     That includes a head with no write tag: a marker read as no version, an unlisted one, carries
     no tag, `expectTag` reads an absent tag as empty
     (`internal/driver/delete_versioned.go:173-175`), and a head without one would pass the
     compare at `internal/driver/delete_versioned.go:420-427`. The implementer shows that path
     refused, or refuses it.
  3. The read adds up to three index reads, D8's `read_key_entry` reads, made only where they can
     change the answer: `null` named on a key whose head carries OLH attrs and holds null data. A
     head without OLH attrs has no version marker, so no null delete marker, and a head with OLH
     attrs and no manifest already goes to `namedVersion`. Every other delete reads as today.
  4. Only the reads that decide a removal of a version named `null` change. A delete naming no
     version on a suspended object-lock bucket, which `lockTarget` also checks as `null`
     (`internal/op/objectlock.go:97-99`), keeps today's read: its null delete marker replaces the
     marker's entry and logs the null data's removal
     ([cls_rgw.cc:1712-1731](https://github.com/ceph/ceph/blob/v19.2.7/src/cls/rgw/cls_rgw.cc#L1712-L1731),
     [cls_rgw.cc:1853-1872](https://github.com/ceph/ceph/blob/v20.2.4/src/cls/rgw/cls_rgw.cc#L1853-L1872)),
     so the version it removes for good is the data, whose lock it must check, and the index's
     order would hand it the marker's state, which `nullMarkerExpect` then refuses on a head
     holding data (`internal/driver/delete_versioned.go:147-159`).

     `StatObject` stays as it is, so GET and HEAD naming `null`, the attr and lock writes and
     lifecycle's other reads keep reading the head first, as radosgw's `get_obj_state` reads
     `null`: it follows the OLH only for an empty instance and answers -ENOENT only for a head
     without a manifest
     ([rgw_rados.cc:6269](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/driver/rados/rgw_rados.cc#L6269)
     and [rgw_rados.cc:6427-6433](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/driver/rados/rgw_rados.cc#L6427-L6433),
     [rgw_rados.cc:6883](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/driver/rados/rgw_rados.cc#L6883)
     and [rgw_rados.cc:7041-7047](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/driver/rados/rgw_rados.cc#L7041-L7047)).
     The reasons:
     - Behaviour 3's index reads would fall on every GET naming `null` of such a key, a read path,
       where only a removal needs them.
     - `StatObject` is the seam V6 produces for L3, WP and C (Seams).
     - What a read naming `null` answers in the kept state, the data, stays as V24 Behaviour 7
       records it.

     So `op.ObjectStore` gains the read beside `StatObject`, and `deleteUnderLock` makes it in
     `StatObject`'s place when the request names a version. For every key but `null` on such a
     head it answers what `StatObject` answers.
  5. Lifecycle's removal makes the same read (`internal/driver/lc_actions.go:393`). A null marker
     above kept data then passes the marker check at `internal/driver/lc_actions.go:398` and is
     removed with that marker as `Expect`, on every versioned bucket, and the data stays whole.
     Lifecycle reaches the data, unlisted once the marker goes, only as V24's lifecycle-and-listing
     PR makes such a version reachable. A listed null data version whose index entry has become a
     marker since the listing reads as no data, and `listedAs` skips it
     (`internal/driver/lc_actions.go:331-332`), where today the delete's `Expect` refuses it later.
     The outcome, a skip, is the same.
  6. radosgw never reaches the state. The class's link of a null delete marker over null data logs
     the data's removal in the same call
     ([cls_rgw.cc:1705-1734](https://github.com/ceph/ceph/blob/v19.2.7/src/cls/rgw/cls_rgw.cc#L1705-L1734)
     and [cls_rgw.cc:1806-1810](https://github.com/ceph/ceph/blob/v19.2.7/src/cls/rgw/cls_rgw.cc#L1806-L1810),
     [cls_rgw.cc:1846-1875](https://github.com/ceph/ceph/blob/v20.2.4/src/cls/rgw/cls_rgw.cc#L1846-L1875)
     and [cls_rgw.cc:1947-1951](https://github.com/ceph/ceph/blob/v20.2.4/src/cls/rgw/cls_rgw.cc#L1947-L1951)),
     and the replay removes it, so the head keeps only OLH attrs, `get_obj_state` of `null` answers
     -ENOENT, and RGWDeleteObj takes that as a delete marker and skips the check
     ([rgw_op.cc:5186-5221](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_op.cc#L5186-L5221),
     [rgw_op.cc:5576-5611](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_op.cc#L5576-L5611)).
     The read answers as radosgw's check does in every state radosgw reaches, and differs only where
     the head holds data an rgw-go refusal kept. Record in the entry V24 Behaviour 7 updates that a
     delete naming `null` on an object-lock bucket takes the marker and leaves the data, whose lock
     then holds, and in "Lifecycle removes an object only as it was listed" that a null marker is
     read in the index's order.
  7. Trace, before implementing: radosgw's lifecycle removal of a null delete marker at v19.2.7.
     `remove_expired_obj` names the empty instance `null`, reads its state with `get_obj_state` and
     returns any failure
     ([rgw_lc.cc:617-628](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_lc.cc#L617-L628)),
     and a null marker's state is Behaviour 4's -ENOENT. v20.2.4 accepts -ENOENT for a marker
     ([rgw_lc.cc:624-643](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_lc.cc#L624-L643)).
     Say whether v19.2.7's lifecycle removes a null delete marker at all. If it does not, add the
     registry entry (PP-4) and record rgw-go's removal of it in the lifecycle entry.
- **Specs:** on both releases, against the emulator:
  - V24 Behaviour 7's precondition, with the null data the key's only version and over an older
    version: on a suspended bucket, null data with tails, a null delete refused by an attr write
    after the marker's link, and its relist ended; then versioning enabled and object lock
    configured. Then DeleteObject and DeleteObjects naming `null`, through the op layer over the
    RADOS store:
    - a legal hold on the data, written by a write naming `null` while the marker is current: the
      first delete answers 204 with `x-amz-delete-marker: true`, a delete marker for DeleteObjects,
      and takes the marker alone. The data stays whole, its head, tails and counted record kept and
      its hold on. The next delete answers 403 AccessDenied, "forbidden by object lock", with
      nothing removed, and once the hold is off the next takes the data;
    - a COMPLIANCE retention: the same, the data taken once the clock passes its retain-until date;
    - no lock: the first delete takes the marker, the second the data;
    - after each delete the header's count and `BucketStats` equal the versions stored, and no tail
      is left that no record names;
  - Behaviour 2's races, through `statHook` (`internal/driver/delete_lock_op_test.go`): another
    delete takes the marker between the check and the removal, with a hold on the data, and the
    delete answers 403 with the data kept; a marker linked over the data between the check and the
    removal, and the delete takes the marker;
  - lifecycle, with object lock and without, with a hold on the data and without: in the null-only
    shape the marker expires by an expired-delete-marker rule, and over an older version, once a
    newer version is written, by the noncurrent expiration. Each removes the marker and leaves the
    data whole, the counts and stats as stored;
  - a bucket without object lock, a key whose head holds no null data, and a plain key: as today;
  - a delete naming no version on an object-lock bucket stored as suspended, over the marker and
    the kept data with a hold: 403 AccessDenied as today, the data's lock checked;
  - V24 Behaviour 7's specs, and its adversarial spec OL, which fails with the marker over the data
    at that PR's head, pass.

  No s3-tests test: no S3 client can make the precondition, as for V24 Behaviour 7.
- V24's Behaviour 7 PR keeps the OLH head this task needs. Without that keep, a delete that takes
  the marker of a null-only key ends in the replay's clear, which removes the OLH head, and the null
  data in it, with a plain remove (`clearOLHHead`, `internal/driver/olh_head.go:732-753`; V24's
  Behaviour 1, last path). This task alone would then let a delete naming `null` destroy data a hold
  or a retention locks, which today's misread check refuses. **PR:** one. **Brief:** about 50 lines.

### Task V28: a delete decides object lock on current bucket state

Found by V24 Behaviour 7's adversarial review in its re-run 1 (R1-3), pre-existing on main, and
numbered here before that PR merged (PP-12). A delete decides whether to check object lock on the
request's bucket record, loaded once (`loadBucket`, `internal/op/bucketops.go:32-39`) through the
metadata cache (`GetBucket` and `readInstance`, `internal/driver/bucket.go:106-121` and
`internal/driver/bucket.go:164-175`; `sysobjs.read`, `internal/driver/sysobj.go:106-150`).
`lockTarget` checks nothing on a record without object lock (`internal/op/objectlock.go:93-94`), and
`deleteUnderLock` then sends the delete with no `Expect` (`internal/op/objectlock.go:55-58`). Two
records predate a lock written since:

- a request in flight across PutObjectLockConfiguration, which sets the flag on a
  versioning-enabled bucket (`internal/op/bucketobjectlock.go:155-159`), on any gateway and with no
  failure;
- another gateway's cached record when the enable's notify is lost, which the writer only logs
  (`sysobjs.distribute`, `internal/driver/sysobj.go:419-424`), until `rgw_cache_expiry_interval`,
  900 s by default (`internal/driver/options.go:28`), passes.

A legal hold or a retention written meanwhile through a fresh record is then removed. The store's
delete without `Expect` is an unguarded writer, which removes the version whatever it carries
(`olhRemoval`, `internal/driver/olh.go:1339-1345`): its own replay removes it, and when another
replay applies its unlink first and keeps the version for its lock, `checkRemoval` removes it after
(`internal/driver/olh.go:1432-1435`). The adversarial row R1L removes a version under a legal hold
both ways, at main and at V24 Behaviour 7's head. Lifecycle's actions decided the lock on a record
read again before each action, but through the same cache (`lcBucket.current`,
`internal/driver/lc_bucket.go:232-247`; `cur.Info.ObjLockEnabled()` at
`internal/driver/lc_actions.go:132`, `internal/driver/lc_actions.go:288` and
`internal/driver/lc_actions.go:418`), so a gateway that missed the notify expires a locked version
until its cache entry expires. **That lifecycle half is closed** by C13's "decide lifecycle's
actions on the bucket record RADOS holds": `recheck` reads the entry point and the instance past the
cache, after the action's read of the target, and `internal/driver/lc_policy_test.go` runs the lost
notify on a current object and a noncurrent version. What is left of lifecycle here is Behaviour 4.

radosgw has the same gap (`docs/ceph-upstream-bugs.md`, "radosgw decides a delete's object-lock
check on bucket info loaded before object lock was enabled", which V24 Behaviour 7's PR adds). Its
request loads `s->bucket` once
([rgw_op.cc:525-530](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_op.cc#L525-L530),
[rgw_op.cc:555-560](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_op.cc#L555-L560)),
through the instance cache
([svc_bucket_sobj.cc:284-298](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/services/svc_bucket_sobj.cc#L284-L298),
[svc_bucket_sobj.cc:235-249](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/services/svc_bucket_sobj.cc#L235-L249)),
whose entries a lost notify leaves for `rgw_cache_expiry_interval`
([svc_sys_obj_cache.cc:345-348](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/services/svc_sys_obj_cache.cc#L345-L348),
[svc_sys_obj_cache.cc:345-348](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/services/svc_sys_obj_cache.cc#L345-L348);
[rgw.yaml.in:3342](https://github.com/ceph/ceph/blob/v19.2.7/src/common/options/rgw.yaml.in#L3342),
[rgw.yaml.in:3521](https://github.com/ceph/ceph/blob/v20.2.4/src/common/options/rgw.yaml.in#L3521)).
DeleteObject and DeleteObjects take `check_obj_lock` from that info
([rgw_op.cc:5186-5221](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_op.cc#L5186-L5221) and
[rgw_op.cc:6854-6879](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_op.cc#L6854-L6879),
[rgw_op.cc:5576-5611](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_op.cc#L5576-L5611) and
[rgw_op.cc:7782-7807](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_op.cc#L7782-L7807)),
while PutObjectLegalHold checks the flag on its own request's info
([rgw_op.cc:8503-8509](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_op.cc#L8503-L8509),
[rgw_op.cc:9451-9457](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_op.cc#L9451-L9457)).
Lifecycle's `pass_object_lock_check` passes whatever its bucket's info lacks object lock
([rgw_lc.cc:304-307](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_lc.cc#L304-L307),
[rgw_lc.cc:304-307](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_lc.cc#L304-L307)), on
info loaded once per pass
([rgw_lc.cc:1697-1703](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_lc.cc#L1697-L1703),
[rgw_lc.cc:1753-1759](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_lc.cc#L1753-L1759)).
By reading, not reproduced on radosgw.

**The write side,** added on 2026-11-28 from the versioning and lifecycle sweep of 2026-11-21
(F1), which reproduced it on the emulator at both releases. A write that replaces the null version
in place checks no object lock, and it is this task's too: the rgw-bug-reproduction session calls
it the write-side twin of the stale-record delete, and on radosgw one fix likely serves both.
Mechanism only:

- PutObject, CopyObject and CompleteMultipartUpload choose between a new version and the null
  version on the request's bucket record. `op.VersionForWrite` gives the write no instance unless
  that record's versioning is enabled (`internal/op/version.go:22-27`), on the record loaded once
  in Init (`internal/op/putobject.go:126`, `internal/op/copyobject.go:100`,
  `internal/op/completemultipart.go:125`), and the store's write is given the same record
  (`internal/op/putobject.go:225-226`, `internal/op/copyobject.go:271-272`,
  `internal/op/completemultipart.go:198-199`).
- A write with no instance resets the head it lands on, the plain object's or the null data on
  the key's OLH head, and the reset keeps the OLH attrs alone (`doWriteMeta`,
  `internal/driver/headwrite.go:309-316`; `headKeptAttrs`, `internal/driver/delete.go:125-130`).
  A retention or legal-hold attr on that version goes with its data, and nothing on the write
  path reads either attr.
- Two kinds of record send a write there while the version it replaces holds a lock. One is a
  current record of an object-lock bucket whose versioning is not enabled, suspended or never
  set, which a bucket instance metadata put can store (`keepInstance` refuses only turning object
  lock off, `internal/driver/metadata_instance.go:345-370`); these are the states `lockTarget`
  names for the deletes (`internal/op/objectlock.go:91-102`). The other is a record read before
  versioning and object lock were enabled: a write in flight across PutBucketVersioning,
  PutObjectLockConfiguration and PutObjectLegalHold, whose head write lands when its body ends,
  and another gateway's cached record when the notify is lost, as for the deletes above.
- radosgw is the same by reading: `RGWPutObj::execute` draws a new instance only when the
  request's bucket has versioning enabled
  ([rgw_op.cc:4278-4285](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_op.cc#L4278-L4285),
  [rgw_op.cc:4491-4498](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_op.cc#L4491-L4498)),
  on the bucket info loaded once, cited above, and its head write reads the bucket's object lock
  only to add a default retention
  ([rgw_rados.cc:3211-3221](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/driver/rados/rgw_rados.cc#L3211-L3221),
  [rgw_rados.cc:3308-3318](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/driver/rados/rgw_rados.cc#L3308-L3318)).

- **Layer:** op and driver. **Files:** a `DeleteParams` field in `internal/op/object.go`, and an
  error the refusal wraps, with opfakes and driverfakes, which are generated again when the
  interface changes; the three store paths that refuse (Behaviour 2), in `internal/driver/delete.go`,
  `internal/driver/delete_versioned.go` and `internal/driver/olh.go`; the op layer's lock check
  (`deleteUnderLock` in `internal/op/objectlock.go`); the admin removals that set the field (the
  object removal in `internal/op/adminbucket.go` and `PurgeObjects` in `internal/op/adminpurge.go`);
  the read of a bucket instance past the metadata cache that `op.BucketStore` has since V42
  (`GetBucketInstanceUncached`); lifecycle's removals
  (`expireCurrent`, `markCurrent` and `removeVersion` in `internal/driver/lc_actions.go`, and
  `lcBucket.current` in `internal/driver/lc_bucket.go`); their specs, the op layer's over the RADOS
  store in `internal/driver/delete_lock_op_test.go` and lifecycle's in
  `internal/driver/lc_bucket_test.go` and `internal/driver/lc_policy_test.go`; `docs/differences.md`, the entries "A delete that removes a
  version for good on an object-lock bucket checks its lock", "Every permanent removal by lifecycle
  runs the object-lock check" and "Admin removals ignore object lock"; the rgw-go line of the
  registry entry above. For the write side (Behaviour 7): the head write (`writeMeta` and
  `doWriteMeta` in `internal/driver/headwrite.go`) and its three callers
  (`internal/driver/put.go`, `internal/driver/copy.go`, `internal/driver/mp_complete.go`); the
  writes' params in `internal/op/object.go` and `internal/op/multipart.go`, with opfakes
  and driverfakes; the three ops (`internal/op/putobject.go`,
  `internal/op/copyobject.go`, `internal/op/completemultipart.go`); their specs over the RADOS
  store; a `docs/differences.md` entry for the write; the rgw-go lines of the two registry
  entries the registry sweep writes for the writes' side. **Cluster:** yes, both releases.
- **MFA delete**, added on 2026-12-22 from V42's adversarial review (F6): the stale record hides MFA
  delete as it hides object lock. The ops ask for the MFA code on the request's record
  (`MFAEnabled`, `internal/op/deleteobject.go` and `internal/op/deleteobjects.go`), so a delete of
  a version under a record read before PutBucketVersioning set `MfaDelete: Enabled` removes it with
  no code. V42 closed this for a key with an OLH head on a record never versioned, where
  `deleteUnderLock` runs the check again on the record read past the cache. The rest is this
  task's: a delete naming a version of a record without MFA delete, and an unversioned delete of a
  plain object that is now the null version of a bucket with MFA delete. The target carries no sign
  of it, so the store cannot refuse as it does for a lock attr. The implementer decides how such a
  delete learns of the flag, what that costs a delete on a bucket without MFA delete, and, if the
  cost is not worth it, records the gap in `docs/differences.md` instead. A spec for each half
  runs the delete on a record read before the flag was set.
- **Security boundary:** object lock and MFA delete; adversarial review applies (PP-14). No change may
  let a delete remove, or a write replace, a version whose lock a check on current bucket state would keep.
- **Behaviour:**
  1. A delete and a lifecycle action decide the lock check on bucket state at least as new as the
     target's lock attrs as the store read them. Every lock attr rgw-go writes is written through a
     record with object lock: PutObjectRetention and PutObjectLegalHold refuse a bucket without it
     (`internal/op/objectretention.go:196-198`, `internal/op/objectretention.go:351-353`), a
     write's object-lock headers are refused there (`objectLock`,
     `internal/s3/putobject.go:495-500`), and a default retention needs it
     (`internal/objectlock/default.go:24-26`). No S3 request clears the flag:
     PutObjectLockConfiguration only sets it (`internal/op/bucketobjectlock.go:155-159`), and
     PutBucketVersioning keeps it (`internal/op/bucketversioning.go:171-183`). So a read of the
     bucket instance past the metadata cache, made after the store's read of the target found a
     lock attr, finds object lock. Only an admin metadata put that cleared the flag, or a lock
     radosgw's CopyObject stored on a bucket without it (`docs/ceph-upstream-bugs.md`, "radosgw's
     CopyObject stores an object lock on a bucket without object lock"), leaves it off, and then no
     check runs, as radosgw's would run none.
  2. The store refuses. When the record a delete is given has no object lock, the store's delete
     refuses a removal for good whose target, as the store reads it, carries a retention or
     legal-hold attr: it writes nothing and answers an error wrapping a new op error, which says
     the record predates the target's lock. The field is zero by default, so a caller that sets
     nothing is refused: the refusal fails closed. A caller sets it when it has decided the lock
     itself: the admin object removal and `PurgeObjects`, which ignore object lock
     (`internal/op/adminbucket.go:926`, `internal/op/adminpurge.go:87`; P2), and a second round on
     a record read past the cache that still has no object lock (Behaviours 3 and 4). A record with
     object lock is never refused: its caller has checked the lock. The three paths, each on a head
     it reads and with the removal held to that read, so that a lock written after the read refuses
     the removal:
     - the unversioned path: `DeleteObject`'s own head read (`readHead`,
       `internal/driver/delete.go:62`), whose write tag already guards the removal
       (`internal/driver/delete.go:79-81`). A head the guard does not cover, one without a write
       tag, must not let a lock written after the read through; the implementer shows it held, or
       holds it. No read is added. A key whose head is an OLH leaves this path for `deleteUnderOLH`
       (`internal/driver/delete.go`, V42), which must refuse too: it reads the bucket's record past
       the cache and answers `ErrVersioningSet` when versioning was set since, and otherwise
       removes the null version's data through `removeNull` (`internal/driver/delete_null.go`)
       under the write tag of the same head read;
     - a suspended bucket's null delete marker, which removes the null data: `writeDeleteMarker`
       (`internal/driver/delete_versioned.go:92`) through `setOLH`, whose every attempt reads the
       key's OLH head (`internal/driver/olh.go:322`), the head that holds the null data. The
       attempt refuses before its init, and otherwise sends the head's write tag to its init and
       replay, as `ExpectHead` does for a conditional marker (`internal/driver/olh.go:337-339`). No
       read is added;
     - a versioned delete naming a version (`removeVersion`,
       `internal/driver/delete_versioned.go:328`, through `unlinkVersion`,
       `internal/driver/olh.go:492`). For `null`, the attempt's read of the key's OLH head
       (`internal/driver/olh.go:502`) is the null data's head, held as the `Expect` path holds it
       (`internal/driver/olh.go:507-512`), and no read is added. For any other version no head of
       the version is read before its unlink, so this path reads it once, on a record without
       object lock, and its write tag guards the removal as `expectRemoval`'s does
       (`internal/driver/delete_versioned.go:420-427`). The refusal cannot wait for the replay,
       which reads that head anyway: another request's replay that applies the unlink first keeps
       only a lock no delete passes (`lockHolds`, `internal/driver/olh.go:1323-1337`), since the OLH
       log carries nothing of the writer's, so a GOVERNANCE retention would go, and the version
       would be out of the listing before any refusal.

     A delete given `Expect` on a record without object lock, as lifecycle's are, refuses the same
     way. A delete marker on an enabled bucket removes nothing and is never refused.
  3. The op layer. `deleteUnderLock` sends a delete on a record without object lock as today, the
     field unset (`internal/op/objectlock.go:55-58`). On the refusal it reads the bucket instance
     past the metadata cache, which caches what it read, as `readFresh` reads an account
     (`internal/driver/account.go:424-433`), and decides again on that record: `lockTarget`, the
     check and the store's delete all take it, so a target the stale record names and the current
     one does not, such as a suspended record's null version once the bucket is enabled, is never
     removed unchecked. With object lock it runs the check and the guarded removal; without, it
     sends the delete again with the field set. The permission checks, the governance bypass's
     among them, stay on the request's record in the first round. A refusal begins a later round,
     which V71 has judged whole on the version and then the bucket's record, both read again
     (`judgeAgain`, `internal/op/objectlock.go`; `docs/differences.md`, "A delete that begins again
     is judged again"), so the first round's window alone is this task's.
  4. Lifecycle. Its removals already meet Behaviour 1: `recheck` reads the bucket past the cache
     after the action read the target, and each removal is held to that read, so a lock written
     later refuses it. Each removal therefore sets the field, having decided the lock itself.
     Without it the store would refuse a target whose lock attr sits on a bucket that has no object
     lock (Behaviour 1's two exceptions), which no check protects. No second round is needed.
     Decide's gate (`removable`, `internal/lifecycle/decide.go:478-484`) reads the page's record and
     only chooses the effect; a removal the action then keeps is decided again at the next pass.
  5. The mechanism, and why:
     - No read is added to the common path. An unversioned bucket's DeleteObject, a suspended
       bucket's null delete marker and a delete naming `null` refuse on a head the store already
       reads, and a delete marker on an enabled bucket removes nothing. The read past the cache
       runs only on a refusal.
     - It fails closed at the store, so every caller is covered, lifecycle included, and a caller
       added later is refused until it decides the lock.
     - The cost: the `DeleteParams` field, set by the admin removals and by each second round, and
       the refusal on the three store paths above. A delete naming a version other than `null`, on
       a bucket without object lock, reads that version's head once before its unlink, and its
       removal and the null marker's are then guarded on the head as read. A write to the target
       between that read and the removal is the lost race, where today the delete removes what it
       finds.
     - Rejected: the op layer reading every target on a record without object lock, which adds a
       head read to every delete that removes a version for good there, every unversioned
       DeleteObject included, and covers only the callers that pass through `deleteUnderLock`.
     - Rejected: reading the instance past the cache on every delete. It costs a read per delete
       and holds the removal to nothing, so a lock landing after it is still removed.
  6. The RADOS state stays radosgw's: the reads write nothing, a refusal writes nothing, and a
     delete the check passes removes what radosgw's removes. Record in `docs/differences.md` that
     rgw-go decides on current bucket state where radosgw decides on the request's or the pass's,
     the guard on a bucket without object lock, and, in "Admin removals ignore object lock", that
     the admin removals still do. The registry entry's rgw-go line says what rgw-go does.
  7. The write side. A write that would replace a version in place meets the deletes' rule, at
     the head write, which is where the replaced head is read and the only step that destroys
     it.
     - The store asks. `writeMeta` replaces a head that exists only on a pass that read it
       (`internal/driver/headwrite.go:205-264`, `:294-316`; its first pass creates exclusively
       and replaces nothing). When a write with no instance would reset a head that, as that
       pass read it, carries a retention or legal-hold attr, the store does not write it unless
       its caller's decision lets it. The decision is a seam the op hands the store with the
       write's params. Without one the store refuses, so the refusal fails closed and a caller
       added later is refused until it decides. The write is held to the head as read by the
       head write's guard, so a lock attr written after the read refuses it; a head the guard
       does not cover is the implementer's to show held, or to hold, as in Behaviour 2.
       V44 refuses a lock written after a write's first head read when it sends the head write
       again. It leaves two cases to this side: a lock already on the head at that first read,
       and one written after it on a head without `user.rgw.idtag`, whose head write compares
       nothing (`tagGuarded`, `internal/driver/headwrite.go`); both are written over with 200.
     - The op decides, on bucket state at least as new as the attr, as Behaviour 1 has it:
       - on a record with object lock whose versioning is not enabled, the lock is judged on
         the head as read, as a delete naming no version judges it, and a write takes no
         governance bypass. A legal hold, or a retention not yet expired, refuses the write
         with 403 AccessDenied, "forbidden by object lock". An expired retention does not
         (D13);
       - on a record without object lock, the op reads the bucket instance past the metadata
         cache, with Behaviour 3's read. If versioning is now enabled, the write must not land
         in place: it answers 503 SlowDown with nothing replaced, and the client's retry, on the
         current record, writes a new version. If the bucket now has object lock and versioning
         is not enabled, the first case decides. If it still has no object lock, the attr is one
         no check enforces (Behaviour 1's two sources), and the write is made, as radosgw makes
         it.
     - A refused write replaces nothing. Its tails go to the garbage collector as a failed
       write's do, and a refused CompleteMultipartUpload leaves its upload in place, so the
       retry can complete it.
     - No read is added to the common path: the head write already reads the head it resets,
       and the read past the cache runs only when that head carries a lock attr under a record
       without object lock. A versioning-enabled record's write names a new instance and resets
       nothing.
     - Rejected: a check in the op before the body is read, which a lock written while the body
       arrives passes; and deciding the instance again in the store, which would rename the
       tails a streamed write has already stored under its first key.
     - Record the write in `docs/differences.md` beside the two delete entries, and what rgw-go
       does in the rgw-go lines of the registry's entries for the writes' side.
- **Specs:** on a cluster of each release, a step held with T-12's wrapper where one is named between two others:
  - R1L's shape: a versioning-enabled bucket with v1; a request's record read before
    PutObjectLockConfiguration; object lock enabled and a legal hold written on v1 through a fresh
    record; then DeleteObject and DeleteObjects naming v1 with the old record. Each answers 403
    AccessDenied, "forbidden by object lock", and v1 stays, with the delete's own replay and with
    another request's replay first. The same with a COMPLIANCE retention, and with a GOVERNANCE one,
    which refuses without the bypass header and passes with it for a requester allowed the bypass;
  - the lost notify: two stores on one cluster, the enable's notify failed by the wrapper, the second store's DeleteObject refused as above,
    and its next request reading the current record from the cache;
  - a lock written between the store's read and its removal, on each of the three paths (a write
    hook): the removal refused, then 403 on the next round;
  - an old suspended record over a bucket since enabled and locked, a hold on the null version: a
    delete naming no version writes a delete marker and the null version stays;
  - the null version named with a condition, found by V71's review, run on Squid: a
    versioning-enabled bucket without object lock whose key has a null version;
    `DELETE k?versionId=null` with `If-Match: <its ETag>`, held before its first read of the key's
    head, its bucket's record loaded; object lock enabled through a fresh record and a legal hold
    written on the null version; the DELETE let go. It answers 403 and the version stays. Before
    this task it is removed, 204. The same through DeleteObjects, and with no condition;
  - a bucket that never had object lock: a delete naming a version and an unversioned DeleteObject
    answer as today, with no read past the cache, and the unversioned DeleteObject with no read
    added; an attr write between the store's read and the removal of a named version answers the
    lost race, the version kept and listed;
  - the store's delete given a record without object lock and a locked target, the field unset:
    refused with nothing written; the admin object removal and `PurgeObjects` remove it as today;
  - lifecycle, a pass on a gateway that missed the notify: a noncurrent version under a hold, and
    under COMPLIANCE, is kept; an expiration of a current object on a record still unversioned in
    the cache, over a bucket since enabled and locked, skips and ends the pass; a version with no
    lock attr expires as today;
  - the write side, every step an `op.Run` of the S3 op over the RADOS store, for PutObject,
    CopyObject and CompleteMultipartUpload:
    - a current record with object lock and versioning suspended, and one with object lock and
      versioning never set, each stored through the metadata put: a write over a key whose null
      version holds a legal hold, a COMPLIANCE retention or an unexpired GOVERNANCE retention
      answers 403 AccessDenied, "forbidden by object lock"; the version keeps its data, its ETag
      and its lock attrs, the failed write's tails are queued for the garbage collector, and the
      completion's upload is still listed. Over an expired retention, and over a version with no
      lock attr, the write lands as today;
    - in flight: a PutObject whose bucket was loaded, and whose body is held back, across
      PutBucketVersioning Enabled, PutObjectLockConfiguration and PutObjectLegalHold ON on the
      null version, from a never-versioned start and from a suspended one: its head write answers
      503 SlowDown, the null version keeps its data and its hold, and the same request sent again
      writes a new version. The same for CopyObject and CompleteMultipartUpload on the record
      read before;
    - the lost notify: the second store's write on its cached record answers the same;
    - a lock attr written between the head write's read and its write (a write hook): the write
      is refused and nothing is replaced;
    - a record without object lock whose instance, read past the cache, has none either, over a
      head seeded with a lock attr: written, as radosgw writes it;
    - a bucket that never had object lock, and a versioning-enabled one: no read past the cache
      and no read added, counted on the store;
    - the store's write given no decision over a head with a lock attr: refused, with nothing
      written.

  No s3-tests test: a request in flight across PutObjectLockConfiguration, a lost notify, or an
  object-lock bucket whose versioning is not enabled, which only a metadata put stores, is not
  something an S3 client can arrange.
- The paths and lines above are of 2026-11-28: find each function by its name. **PR split:** the delete side
  (Behaviours 1 to 6), then the write side (Behaviour 7), which uses the first's read past the cache and its op
  error. **Brief:** about 50 lines for the delete side and about 35 for the write side.

### Task V30: a failed versioned write whose removal fails leaves its version reachable

**Checked on 2026-12-25: the fault stands.** `removeUnlinkedVersion` (`internal/driver/olh.go`) logs a removal
that fails and records nothing. An admin purge now frees such a version, by its instance entry (6183983141e).
Lifecycle does not, and the S3 bucket delete answers BucketNotEmpty until such a purge. No data is lost. A
multipart completion's refused version has a removal of its own since (`removeRefused`,
`internal/driver/put_versioned.go`), which this task leaves alone. Line numbers below are those of the day the
section was written; go by the function's name.

The link is refused, and the removal failed at each of its ops, through `cephtap`, which returns an error Ceph
gives. No spec leans on an in-memory stand-in.

Found by the task review of V24's lifecycle-and-listing PR (its Important-2), and numbered here
before that PR merged (PP-12). A versioned write that gives up on an answer proving no link of its
version landed removes that version (`removeFailedVersion` and `removeUnlinkedVersion`,
`internal/driver/olh.go:1337-1366`): after its awaited index completion fails
(`internal/driver/put_versioned.go:341-352`), and after its link fails, through `setOLH`
(`internal/driver/olh.go:316-322` and `internal/driver/olh.go:329-338`). A removal that fails in
turn is logged, and leaves the head and an instance entry that no link listed
(`internal/driver/olh.go:1360-1365`; `docs/differences.md`, "rgw-go removes the instance a failed
versioned write made"). That is V24's Behaviour 1 path 3. The version is in no listing, the index
counts it, and #675's recount refuses the bucket's delete while it stays. Its owner was answered
the write's failure and holds no version id to delete it by, so only the admin removal with
`purge-objects` removes the bucket.

V24's lifecycle-and-listing PR records the versions a replay leaves unlisted and lists them again,
and leaves this path unrecorded. Its ruling (that PR's report, "Behaviour 1 paths covered"):
`removeFailedVersion` also serves CompleteMultipartUpload's first completion, whose head write goes
through the same `linkVersion` and whose head names the upload's parts. A retried completion may
still link that version (`linkRecorded`, `internal/driver/mp_complete.go:628-663`), so a consumer
that removed it would queue the parts for the GC under that retry. A consumer that relisted any
failed write's version would list a write answered as failed. Telling the two callers apart needs a
seam in the write path, which this task adds.

- **Layer:** driver. **Files:** `linkVersion` in `internal/driver/put_versioned.go`; `olhLink`,
  `setOLH`, `removeFailedVersion` and `removeUnlinkedVersion` in `internal/driver/olh.go`; the record
  and its consumer V24's lifecycle-and-listing PR adds (its unlisted-version object,
  `recordUnlisted` and `settleUnlisted`); their specs (`internal/driver/put_versioned_test.go`,
  `internal/driver/copy_versioned_test.go`, `internal/driver/mp_complete_versioned_test.go`,
  `internal/driver/delete_expect_test.go` for DeleteBucket and `internal/driver/lc_bucket_test.go`
  for lifecycle); `docs/differences.md`, the entry above and the entry V24's lifecycle-and-listing
  PR adds, "Lifecycle and a bucket delete list again a version a replay left unlisted", whose
  uncovered paths name this one; `docs/rados-format-opportunities.md`, the entry that PR adds for its
  object. **Cluster:** yes, both releases.
- **Security boundary:** quota accounting; adversarial review applies (PP-14). A version left so is
  counted in the index's stats and in what the write added to the quota cache
  (`internal/driver/headwrite.go:435-441`), and the removal that takes it takes both back. Every text
  on the quota side, here, in `docs/differences.md` and in the registry, states the mechanism only.
- **Behaviour:**
  1. `linkVersion` tells the callers apart by the head write it ends. `headWrite.completeMultipart`
     marks CompleteMultipartUpload's head write and no other
     (`internal/driver/headwrite.go:66-71`, set at `internal/driver/mp_complete.go:441-445`), and a
     write with `headWrite.expect` already removes nothing (`internal/driver/put_versioned.go:340`
     and `internal/driver/put_versioned.go:353`). A plain write is one with neither: PutObject's,
     and CopyObject's onto another key. `linkVersion` passes that to both of its removals: its own
     after a failed completion, and `setOLH`'s, through a field of `olhLink`, since `setOLH` decides
     its removal where the link fails. The CompleteMultipartUpload retry already keeps its version on
     every path (`KeepVersion`, `internal/driver/mp_complete.go:655`).
  2. A plain write's removal runs past the end of the request's context, as `setOLH`'s removal
     before an init already does (`internal/driver/olh.go:335`), so a client that leaves does not
     fail it. A removal that still fails records the version in V24's unlisted-version object, as a
     version to remove, never to list: the record carries that kind and the write tag the write's
     head carries. It is written past the end of the request's context too; a record that fails is
     logged, and the version stays as it does today.
  3. The consumers, lifecycle's pass and DeleteBucket, remove such a version, and act on its record
     at once, with no settle age. The write recorded it only after giving up on an answer that
     proves no link of it landed, and `setOLH` makes no attempt after a link whose outcome is unknown
     (`internal/driver/olh.go:396-417`), so no link of it is outstanding. The removal is
     `removeUnlinkedVersion`'s, guarded on the recorded write tag. A version gone, listed, or whose
     head carries another tag is left, and its record removed; a removal that fails keeps the record
     for the next pass. DeleteBucket removes it before its recount and refuses nothing for it, so a
     bucket whose only other entry was such a version deletes; lifecycle removes it before its rules.
  4. A gateway that runs V24 without V30, as on a rolling upgrade, must never list such a record's
     version: V24's consumer reads the record's value into its note and relists any version that
     parses (`settleUnlisted` at that PR's head). The record goes where that consumer drops it or
     does not read it, and the PR says which.
  5. CompleteMultipartUpload's first completion records nothing and keeps today's removal. A
     version its failed removal leaves is named by the upload's meta object, whose record the
     completion wrote before its head write (`internal/driver/mp_complete.go:419-421`). The upload
     stays listed, a retry links the version (`linkRecorded`), and an abort removes it once no link
     can land (`removeUnlinkedRecorded` and `linkSettled`, `internal/driver/mp_abort.go:325` and
     `internal/driver/mp_abort.go:603`). DeleteBucket aborts the bucket's uploads after its listing
     check, V24's Behaviour 1 path 4.
  6. Not covered, as V24 leaves them: a write whose link's outcome is unknown, which removes nothing
     and records nothing; a gateway stop between the failed removal and its record; the null version,
     whose head is the key's OLH head and which a delete naming `null` reaches; radosgw's failed
     writes on a mixed fleet, which record nothing. `docs/differences.md` says so, in the entry above
     and in V24's.
  7. The RADOS format stays byte-identical: the removal is the one the write itself makes, and the
     record is an rgw-go object radosgw neither reads nor removes. Record the record's new kind in the
     entry V24's lifecycle-and-listing PR adds to `docs/rados-format-opportunities.md`.
- **Specs:** on both releases, on a cluster of each release, through `internal/testutil/cephsite` and `cephtap`:
  - a versioned PutObject whose link the class refuses, its removal then failing, once at each of
    the removal's ops: the version is recorded as one to remove. Lifecycle's next pass removes it,
    and nothing else changes; DeleteBucket, on a bucket with nothing else, removes it and deletes the
    bucket. No head, tail, instance entry or record of it is left, and the index's stats and the
    quota cache count the versions stored before and after;
  - the same after a failed awaited completion, and for CopyObject onto another key;
  - a removal whose request's context ends during it completes;
  - a record that fails: the write answers as today, logged, and the version stays;
  - a recorded version deleted by its id, or whose head another write replaced, before the
    consumer runs: the consumer removes nothing and drops the record;
  - CompleteMultipartUpload's first completion with the same failures: nothing recorded, the upload
    listed; a retry links the version and an abort removes it, as today, and #675's spec of a bucket
    holding a completion whose link never landed passes;
  - a copy onto itself and a lifecycle transition remove nothing and record nothing, as today; a
    link whose outcome is unknown records nothing;
  - V24's specs pass.

  No s3-tests test: a link the class refuses followed by a removal that fails is not something an
  S3 client can arrange.
- It extends the record object and consumers of V24's lifecycle-and-listing PR. **PR:** one.
  **Brief:** about 40 lines.

### Task V31: a delete answers no success for a removal still open

**Checked on 2026-12-25: all three faults stand.** `replayAndCheck` returns success while `ownEntriesLogged`
holds; a check that finds its record pruned and its version listed answers success; and a record has one
`Time` (`unlistedNote`, `internal/driver/unlisted.go`), which every merge moves. A client can meet the first
with overlapping requests, and the others only behind a call that stalls for minutes. A removal's state may
now also be `stalled`, which ages by its own time as a pending one does. Line numbers below are those of the
day the section was written; go by the function's name.

**Two PRs.** The first is Behaviours 2 and 3 and the "own entries still logged" part of 1. The second is the
`skip` part, which V28's delete side closes.

Found by V23's task re-review 3 (its m2, and its note on #679's consumer) and its adversarial
re-run 3, which name the case "concern 6", pre-existing at main, and numbered here before V23 merged
(PP-12). A versioned delete whose replay leaves its removal to another replay answers before the
removal's fate is known, and that replay keeps a version under a lock no delete passes
(`applyOLHLog`, `internal/driver/olh_head.go:581-617`), so the delete can answer 204 for a version
that is kept. The rgw-bug-reproduction session classed it correctness, low, not security.
`finishOLHModification` (`internal/driver/olh.go:652-675`) answers before that fate is known on
these paths, the third V23's:

- `skip` and `stopsAfterLink` return before any replay (`internal/driver/olh.go:653-655`). `skip`
  comes from `DeleteParams.SkipOLHUpdate`, which only DeleteObjects sets, on every delete of a name
  but its last (`internal/op/deleteobjects.go:204-235` and `internal/op/deleteobjects.go:428`). A
  delete that guards its removal runs its replay whatever it says
  (`internal/driver/delete_versioned.go:119-121` and `internal/driver/delete_versioned.go:397-403`),
  so the removals skipped are unguarded ones, which DeleteObjects sends on a bucket record without
  object lock (`deleteUnderLock` and `guardRemoval`, `internal/op/objectlock.go:53-78` and
  `internal/op/objectlock.go:154-164`). The name's last delete replays them as another writer's,
  keeping a locked version, and nothing checks after it (`docs/differences.md`, "DeleteObjects
  leaves a key's skipped updates to its last delete"). `stopsAfterLink` is the integration build's
  fault point, which stands for a gateway stopped there
  (`internal/driver/export_integration.go:28-33`).
- A replay whose last pass did not read the whole log returns with no check while the key's OLH
  entry still holds the writer's entries (`ownEntriesLogged`, `internal/driver/olh.go:668-673`): its
  passes ran out, each refused by another writer's guard or overtaken by another replay's trim
  (`errReplayOvertaken`, `internal/driver/olh.go:782-783`), or a removal's prepares were refused
  until their bound and it was deferred (`errRemovalDeferred`, `internal/driver/olh.go:768-772` and
  `internal/driver/olh.go:1194-1199`). A pass carries out the writer's own removal before its head
  op unless its guard refuses it, but a deferral, or a pass ended on another removal's trim before
  it, leaves it undone. The delete answers success, a guarded one unless its version's lock holds
  when it reads the head after (`keptUnderLock`, `internal/driver/delete_versioned.go:490-503`;
  `docs/differences.md`, "A replay keeps a version a link lists again after it read the log"), and
  the next replay keeps the version or removes it.
- V23's R1 (`ownRefusal` at V23's head), a writer that saw a pass refuse its own removal answering
  that refusal while the version is stored, answers 409 on the path above too, and a later replay
  where no lock holds then removes the version anyway (task re-review 3, m2).

V23's record of each removal a replay left undone, in `rgw-go.unlisted.<bucket id>`, adds two more:

- **A slow check finds its record pruned.** The writer's check reads the record to learn whether a
  replay kept its removal (`checkRemoval` and `settleRemoval` at V23's head). A prune keeps a record
  naming a pending removal until the record is `unlistedSettle`, 512 s, old (`pruneUnlisted`), and
  lifecycle's and DeleteBucket's consumer, acting on records that old, lists such a version again and
  removes the record once it finds the version listed (`settleUnlisted`). A check more than 512 s
  after the keep, which a call that stalls reaches, librados setting no timeout by default
  (`internal/driver/delete_versioned.go:628-639`), can find its entry gone and its version listed
  again. `removeKept` takes a listed version for one a later link listed, and with nothing named the
  check answers success: 204 with the version stored and listed again, a lost acknowledged delete.
- **A pending entry ages with its record.** A merge into a record sets the record's one `time`
  (`recordUnlisted` at V23's head), so a refusal merged into a record that holds another writer's
  stale pending entry restarts the 512 s before the prune takes it, and repeated refusals keep it.
  While it stays the record is not listable first (`listableFirst`), so a concurrent refused delete
  of an older version leaves the older version current, L3's shape (task re-review 3, section 5).

- **Layer:** driver. **Files:** `finishOLHModification`, `replayAndCheck`, `ownRefusal`,
  `versionStored`, `checkRemoval`, `olhRemoval` and `loggedRemoval`, with the attempts that build it
  in `setOLH` and `unlinkVersion`, in `internal/driver/olh.go`; the record and its readers in
  `internal/driver/unlisted.go` (`unlistedNote`, `parseUnlistedNote`, `unlistedNote.merge`,
  `listableFirst`, `recordUnlisted`, `settleRemoval`, `pruneUnlisted`, `takeListed`); their specs
  (`internal/driver/delete_expect_test.go`, `internal/driver/delete_lock_op_test.go`,
  `internal/driver/lc_bucket_test.go`); the doc of `StopAfterOLHLinkForTest` in
  `internal/driver/export_integration.go`; in `docs/differences.md`, "A replay keeps another writer's
  version whose object lock holds", "A replay keeps a version a link lists again after it read the
  log", "Lifecycle and a bucket delete list again a version a replay left unlisted" and
  "DeleteObjects leaves a key's skipped updates to its last delete";
  `docs/rados-format-opportunities.md`, "An rgw-go object naming the versions a replay left
  unlisted". **Cluster:** yes, both releases.
- **Security boundary:** the versioned delete's replay and object lock; adversarial review applies
  (PP-14). No change may let a delete answer success for a version a replay kept, or remove a version
  under a lock no delete passes.
- **Behaviour:**
  1. Each path's answer, radosgw's first:
     - `skip`. radosgw's DeleteObjects skips the update of every delete of a key but its last
       ([rgw_op.cc:6940-6955](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_op.cc#L6940-L6955),
       [rgw_op.cc:7870-7880](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_op.cc#L7870-L7880)),
       whose `unlink_obj_instance` and `set_olh` answer 0 before any update
       ([rgw_rados.cc:8850-8853](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/driver/rados/rgw_rados.cc#L8850-L8853) and
       [rgw_rados.cc:8746-8750](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/driver/rados/rgw_rados.cc#L8746-L8750),
       [rgw_rados.cc:9596-9599](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/driver/rados/rgw_rados.cc#L9596-L9599) and
       [rgw_rados.cc:9492-9496](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/driver/rados/rgw_rados.cc#L9492-L9496)),
       and the last delete's update removes each version through `delete_obj`, which checks no lock
       ([rgw_rados.cc:8529-8541](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/driver/rados/rgw_rados.cc#L8529-L8541),
       [rgw_rados.cc:9275-9287](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/driver/rados/rgw_rados.cc#L9275-L9287)).
       So radosgw answers the same 204, its removal made later whatever lock was written since:
       parity in the answer, which rgw-go keeps. The kept case closes by an invariant: no request
       answers on this path for a link or unlink that logged a removal, as a guarded delete already
       does not. V28 holds every removal a delete makes on a record without object lock to the head
       as read (its Behaviour 2), and a removal so held runs the delete's own replay, as `ExpectTag`
       and `ExpectHead` do today, since another replay does not know the guard. So after V28 the 204
       this path answers is a delete marker's link or unlink, which removes nothing, and no skipped
       delete leaves a removal to the name's last delete. Trace, at V28's merge, every
       request path that sets `SkipOLHUpdate`, or a link's or unlink's `SkipUpdate`, with a removal
       logged, and record the result; any left is held to its head as V28 holds one.
       `finishOLHModification` keeps honouring `skip`, which the driver's specs use to stage a
       logged removal. The cost is V28's: DeleteObjects batches the replays of a name's delete
       markers alone, as it does on a bucket with object lock today.
     - `stopsAfterLink`. A gateway stopped after its link or unlink answers nothing, radosgw's too,
       whose entries wait for the next update. The fault point's success is its harness's, not an
       answer, and stays; its doc says so. What a stop leaves is Behaviours 2 and 3's: the next
       replay keeps a locked version and records its removal pending under an op tag whose check
       never runs.
     - Own entries still logged. radosgw's `update_olh` applies the log once, with no retry, and its
       `apply_olh_log` removes each version the log names before its head op, stopping on a removal
       that fails
       ([rgw_rados.cc:8529-8548](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/driver/rados/rgw_rados.cc#L8529-L8548),
       [rgw_rados.cc:9275-9294](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/driver/rados/rgw_rados.cc#L9275-L9294)),
       and `unlink_obj_instance` takes that head op's ECANCELED for success
       ([rgw_rados.cc:8855-8859](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/driver/rados/rgw_rados.cc#L8855-L8859),
       [rgw_rados.cc:9601-9605](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/driver/rados/rgw_rados.cc#L9601-L9605)).
       Its removal compares nothing and is never deferred, so where another writer overtakes it
       radosgw answers 204 with its version already removed. rgw-go answers the same where a pass of
       its own carried out the removal, and only there. Once the replay returns with the key's OLH
       entry still holding the writer's entries, a writer that logged a removal reads its version
       (`versionStored` at V23's head): gone, it answers success, radosgw's answer; still stored, it
       answers SlowDown, 503, with nothing more written. Neither 204 nor 409 is known true then,
       since the next replay keeps the version under a lock or removes it, guarded only on the write
       tag it reads. SlowDown is what rgw-go answers where a removal's fate is left to others
       (`checkRemoval`'s deferral, `internal/driver/olh.go:1497-1498`; a read whose replay ran out of
       passes, `followOLH`, `internal/driver/olh_head.go:386-389`), and the path is reached only
       under the contention it names. The client's retry decides: a version removed since answers
       204, one kept for its lock is refused by the op layer's lock check, and any other is removed
       then. This replaces main's success and R1's 409 on this path; R1 still answers 409 once the
       writer's entries have left the log, where its refusal is settled. The op layer retries a
       guarded delete's ConcurrentModification and nothing else (`internal/op/objectlock.go:69-72`),
       so a SlowDown reaches the client.
  2. A slow check. At V23's head a check that finds its entry gone and its version listed answers
     success (above). It must answer as a check whose record names its removal does: errKeptStored,
     ConcurrentModification 409, while the version is stored, and success once it is gone. The
     writer reads its clock before the index call that logs the removal, and `olhRemoval` carries
     that reading; a check whose read of the record starts `unlistedSettle`/2, 256 s, or more after
     it takes a record that no longer names its removal as naming it. No replay keeps a removal
     before the call that logs it lands, and no reader takes a pending entry until it is
     `unlistedSettle` old by its own time (Behaviour 3), a purge aside, which then removes the
     version, so before the 256 s the record's silence proves no keep, with 256 s to spare for
     gateways' clocks that disagree, where the record's age assumes a few seconds (`unlistedSettle`'s
     doc, `internal/driver/unlisted.go:45-56`). A check that late has had its calls stall. The cost,
     for late checks alone, is a 409 where a later link in the same log dropped a removal no replay
     kept, which V23 answers 204; V23 already answers 409 where the record names the removal (its
     stop case 2).
  3. Each pending entry ages by its own keep. Each removal in a record carries the time its state
     was recorded: a pending one's, the keep that added it; a refused one's, the refusal. A merge
     sets the time of each entry it adds or changes and leaves the others' (`unlistedNote.merge`,
     `recordUnlisted`), and so does `settleRemoval`'s refusal; `takeListed` and a claim keep them.
     The record's `time` stays the time of its last change, the consumer's settle age as today. A
     pending entry `unlistedSettle` old by its own time counts as settled everywhere but its
     writer's check: the prune takes a record whose version is listed or gone once no pending entry
     in it is younger, whatever later merges did to its `time`, and `listableFirst` does not count
     it, so a refused delete's record holding only such entries beside its refusal is listed first.
     That is safe: a check never removes a version it finds listed (`removeKept`), one whose record
     still names its removal answers errKeptStored while the version is stored, and one whose entry
     is gone is late, and answers as Behaviour 2 says.
     - The times go in a field of their own beside `removals`, which keeps V23's shape, a map of op
       tag to state, and every field V30 adds. A gateway running V23 reads a V31 record as its own
       and drops the field when it rewrites the record. An entry with no time of its own, in a record
       V23 wrote or rewrote, ages from the record's `time`, as V23 ages it, and a record written
       before records named their removals still reads as one pending removal under the unknown tag
       (`parseUnlistedNote`), aged the same way. The record is rgw-go's own object, so no radosgw
       format changes.
  4. Record the answers, radosgw's beside them, in `docs/differences.md`: the SlowDown in "A replay
     keeps a version a link lists again after it read the log", which says the deferral answers
     204, and in "A replay keeps another writer's version whose object lock holds", where V23
     describes R1; the late check there too; the per-entry ages and what counts as settled in
     "Lifecycle and a bucket delete list again a version a replay left unlisted"; and, in
     "DeleteObjects leaves a key's skipped updates to its last delete", that a skipped delete logs no
     removal. Record the field in `docs/rados-format-opportunities.md`'s entry for the object. No
     registry entry: radosgw's replay removing a version locked since is one already
     (`docs/ceph-upstream-bugs.md`, "radosgw's replay of another request's versioned delete removes
     a version locked after that delete's check").
- **Specs:** on both releases, on a cluster of each release, through `internal/testutil/cephsite` and `cephtap`:
  - `skip`: DeleteObjects over the RADOS store naming v1 and v2 of one key, on a request's bucket
    record read before PutObjectLockConfiguration, a legal hold written on v1 through a fresh record
    once v1's unlink lands: v1's delete has run its own replay before v2's starts, and v1's key
    answers no success while v1 is stored. A skipped delete marker leaves its replay to the name's
    last delete, as today;
  - the stop: a writer stopped after its unlink, staged through the seam that leaves an unlink's
    replay and check (`UnlinkObjInstanceForTest` with `SkipUpdate`), a legal hold on its version,
    and a GET's replay that keeps the version and records its removal pending under that writer's
    op tag; the per-entry specs below start from that record;
  - own entries still logged: the deferral of `internal/driver/delete_expect_test.go:2417` and the
    shared deadline of `internal/driver/delete_expect_test.go:2463` answer SlowDown, 503, where they
    answer success today, the version stored and its removal logged; the next replay then removes
    it, and with a legal hold written first keeps it and records it pending. The overtaken replay of
    `internal/driver/delete_lock_op_test.go:638`, its version's write tag moved by an attr write
    after the unlink, answers SlowDown, where main answers success and V23's store R1's 409, which
    the op layer's retry turns into success; the GET's replay then removes the version. A replay
    overtaken on every pass after its own pass removed the version answers success, the version
    gone, and a link that logs no removal on the same path answers success, as today;
  - the slow check: a GET's replay keeps a version for its legal hold, the writer's check held (a
    hook) while the clock passes 512 s, and a lifecycle pass lists the version again and the record
    goes: the check answers ConcurrentModification wrapping errKeptStored, the version stored and
    listed. The same with the version removed meanwhile answers success, and a check inside 256 s
    whose record never named its removal, a later link in the same log having dropped it, answers as
    V23 does;
  - per-entry ages: a record holding another writer's pending entry kept at T, its version listed
    again past T+512 s, and a guarded delete of that version refused at T+600 s: the pending entry
    keeps T, a refused delete of an older version then lists the newer version first, which stays
    current, and the next prune that examines the record while the version is listed takes it. The
    same with a refusal every 300 s from T+600 s, where V23 keeps the record while the refusals
    come. A record with no times, and one written before records named their removals, decode and
    age from their `time`;
  - V21's adversarial harness with V23's families, 2000 schedules each: no schedule answers success
    for a version kept, and L3 stays at or below V23's 3;
  - V23's specs pass, but those Behaviour 1 changes.

  No s3-tests test: a replay overtaken on every pass, a removal deferred to its bound, a check
  stalled past 256 s and a pending entry a stopped gateway leaves are not things an S3 client can
  arrange.
- V23's R1, record and check are what this task changes; V28's guard closes the `skip` path; and the record is V30's
  kind, which it keeps. **PR:** two, as above. **Brief:** about 45 lines.

### Task V32: a version id holding `_` names no version

Found by the cls and formats sweep of 2026-11-21 (F1), on main, and numbered here (PP-12).
Mechanism only. A version's head is named from its instance and its key's name, joined by `_`
with nothing escaped (`meta.ObjKey.OID`, `internal/meta/objkey.go:73-82`), and a request's
`versionId` becomes the key's instance as sent: the request's own (`internal/s3/request.go:125`),
a copy source's (`internal/s3/copyobject.go:205`) and a DeleteObjects entry's
(`internal/s3/deleteobjects.go:211-214`), each checked for a NUL alone (`refuseNUL`,
`internal/s3/request.go:370-392`). Once an instance may hold `_`, a head's name no longer says
which key and instance it belongs to: one RADOS name answers for two pairs. A read of a named
version goes to that head without the index (`objectState`, `internal/driver/stat.go:42-54`),
and an attr write writes it and completes an index entry for the request's key and instance
(`SetObjectAttrs`, `internal/driver/attrs.go:35-101`), while the request is authorized on the
key it names.

No version id either gateway generates holds `_`. rgw-go's alphabet (`noUnderscoreAlnum`,
`internal/meta/olh.go:70-73`) is radosgw's, whose generator says why: "no underscore for
instance name due to the way we encode the raw keys"
([rgw_rados.cc:8868-8877](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/driver/rados/rgw_rados.cc#L8868-L8877),
[rgw_rados.cc:9614-9623](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/driver/rados/rgw_rados.cc#L9614-L9623)). Neither gateway holds a request's
`versionId` to that rule. radosgw takes it as sent
([rgw_rest_s3.cc:4976-4985](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_rest_s3.cc#L4976-L4985), [rgw_rest_s3.cc:5506-5515](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_rest_s3.cc#L5506-L5515))
and `rgw_obj_key::get_oid` joins the name the same way
([rgw_obj_types.h:238-254](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_obj_types.h#L238-L254), [rgw_obj_types.h:238-254](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_obj_types.h#L238-L254)).
rgw-go closed the same class for upload ids (`aliasedUpload`,
`internal/op/uploadpart.go:541-560`; the registry's "radosgw lets an upload id address another
key's multipart upload") and not for version ids.

- **Layer:** s3 and driver. **Files:** the three places a version id enters
  (`internal/s3/request.go`, `internal/s3/copyobject.go`, `internal/s3/deleteobjects.go`); the
  driver's head reference for a named version (`internal/driver`); their specs;
  `docs/differences.md`; the rgw-go line of the registry entry the registry sweep adds.
  **Cluster:** no.
- **Security boundary:** the key a request is authorized on and the RADOS object it reaches;
  adversarial review applies (PP-14). No change may let a request read or write a head that its
  key and instance do not own.
- **Decision:** a version id other than `null` that holds `_` names no version, at both layers.
  The S3 layer answers it as a version that does not exist, before any head is read, and the
  driver refuses to build a head reference for such an instance, so a caller added later is
  covered, as the upload id is checked in the op and again in the driver (`metaRef`,
  `internal/driver/mp_layout.go:77-81`). Reason: no generated
  id holds one, so nothing either gateway made by itself is lost, and the refusal needs no
  change to any RADOS name.
- **Behaviour:**
  1. A request's `versionId`, a copy source's and a DeleteObjects entry's, when it holds `_` and
     is not `null`, gets the answer that op gives today to a version id naming no version of the
     key: for the reads, the attr reads and writes, the copy's source, a versioned DeleteObject
     and a DeleteObjects entry alike. Nothing is read from or written to the data pool or the
     index for it.
  2. `null`, an empty id, and every id either gateway generates are unchanged.
  3. The driver's head reference refuses a non-null instance holding `_`, whoever asks.
  4. A write's `versionId` is already ignored (D3; `docs/differences.md`, "A write's versionId is
     ignored").
  5. An instance another gateway stored. radosgw keeps a write's `versionId` as the instance on a
     bucket whose versioning is not enabled
     ([rgw_op.cc:4278-4285](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_op.cc#L4278-L4285), [rgw_op.cc:4491-4498](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_op.cc#L4491-L4498); the
     registry's "radosgw indexes a PutObject naming versionId=null on an unversioned bucket
     under the null instance"), so a shared zone may hold an index entry whose instance has a
     `_`. rgw-go lists it and serves no request that names it. Lifecycle and the bucket delete
     meet it through the driver's refusal: they skip it and say so in the log, and never reach
     the head its name spells. The differences entry says so, and that the admin purge is what
     removes such a bucket.
  6. The assumption, which the task checks before it relies on it: no release's generator made
     an instance holding `_`. It holds at both floors; the task reads the generator's history
     in the clone.
- **Specs:** on both releases, through the handler over the RADOS store on the emulator:
  - GetObject, HeadObject, GetObjectAttributes, Get and PutObjectAcl, Get, Put and
    DeleteObjectTagging, Get and PutObjectRetention, Get and PutObjectLegalHold, DeleteObject, a
    DeleteObjects entry, and the source of CopyObject and of UploadPartCopy, each naming a
    version id that holds `_`: the op's answer for a version that does not exist, with no head
    read or written and no index entry made, counted on the store;
  - the same ids with `null`, and a generated id: unchanged;
  - the driver's head reference, asked directly: refused;
  - an index entry seeded with such an instance, as a radosgw could have left one: listed by
    ListObjectVersions, not served, skipped by a lifecycle pass and by DeleteBucket's walk with
    a log line, and removed by the admin purge.
- **s3-tests (PP-19):** a version id that holds `_`, on a key with no such version, answers as a
  missing version on GetObject, PutObjectAcl and DeleteObject. Both gateways pass it, so it pins
  the answer and carries no marker. A test that tells the gateways apart would be the worked
  example, so it waits until the rgw-bug-reproduction session says the radosgw side is public.
- **Exclusions and registry:** a `docs/differences.md` entry, mechanism only; the rgw-go line of
  the registry entry.
- It changes no OLH code. **PR:** one. **Brief:** about 35 lines.

### Task V33: a null write's first link waits for a removal of the null data, and gives way to it

Found by V25's task review (I2), reproduced on both releases at V25's head and on main with the
same lines, and numbered here before V25 merged (PP-12). V25 closes the window between a
removal's prepare and its index completion for the linkers its task lists. One linker is left:
the first link of a write of the null version, whose data a delete can name before that link.

- A key with an OLH, in a bucket whose versioning is suspended, holds null data. A null
  PutObject lands its head write, over the OLH head, and its index completion.
- A delete naming `null` reads that head, unlinks, and its replay sends its removal's prepare.
- The write's link then lands on the entry under the DEL. It is `setOLH` with a write tag and
  no entry to compare (`linkVersion`, `internal/driver/put_versioned.go:339-364`, the link at
  `:362-363`; `setOLH` takes a compare from a relink alone, `internal/driver/olh.go:312-315`),
  and the class's link refuses only a missing instance entry
  ([cls_rgw.cc:1668-1688](https://github.com/ceph/ceph/blob/v19.2.7/src/cls/rgw/cls_rgw.cc#L1668-L1688), [cls_rgw.cc:1809-1829](https://github.com/ceph/ceph/blob/v20.2.4/src/cls/rgw/cls_rgw.cc#L1809-L1829)).
- The write answers success. The removal, already past its compare, takes the head's data and
  the entry, and the delete answers success.

What is left, as the review's probe printed it: the null version is listed and current, the OLH
names it, and the OLH head holds no data. A stat of the key answers that it exists, with size 0
and no ETag. A later PutObject with versioning enabled again fails NoSuchKey and leaves the key
as it was. A later null PutObject succeeds and leaves two list entries for the null version,
both current.

The linkers it serves are the writes that end in `linkVersion` on a null version
(`internal/driver/headwrite.go:441`): PutObject (`internal/driver/put.go:226`), CopyObject, its
copy of the null version onto itself among them (`internal/driver/copy.go:311`), and
CompleteMultipartUpload's first link (`internal/driver/mp_complete.go:446`). The review ran the
delete naming `null`. By reading and not run, a suspended bucket's null delete marker and
lifecycle's expiration of the current version remove the null data through the same removal. A
named version's first link is safe, since no client knows its id before the link.

- **Layer:** driver. **Files:** the write's link (`linkVersion` in
  `internal/driver/put_versioned.go`; `setOLH` and `versionTaken` in `internal/driver/olh.go`);
  V25's instance-entry read, wait and compare list at V25's head (`olhLinkFields` and `linkOLH`
  in `internal/driver/olh_index.go`) and its record (`recordUnlisted`); their specs;
  `docs/differences.md`, "A versioned write whose version a delete removes before its link
  succeeds" and the window's paragraph of "A replay keeps a version a link lists again after it
  read the log"; the rgw-go line of the registry entry V20 adds. **Cluster:** no.
- **Security boundary:** the versioned write's and delete's path; adversarial review applies
  (PP-14).
- **Decision:** V25's pattern, applied to the write, with the write's own answers. The link
  waits for a removal of the null data, links if the removal was canceled, answers success
  without a link once the version is gone, and gives way with a record if the wait ends.
  - It is not the relist's answer. A relist that gives way links nothing, and its delete
    answers ConcurrentModification: the removal is taking a version the relist's request did
    not write. Here the delete read the write's own head and is taking the write's own data.
    Both requests then did what they asked, the write first, which a write already answers as
    success once the version is gone (`versionTaken`, `internal/driver/olh.go:411-416` and
    `:436-446`; `docs/differences.md`, "A versioned write whose version a delete removes before
    its link succeeds").
  - A wait that ends is not answered success. The version is not gone yet, and a remover that
    stopped would leave an acknowledged write stored and unlisted. It answers 503 SlowDown, as
    a delete whose removal was deferred past its bound is answered (`removeKept`,
    `internal/driver/olh.go:1601-1602`), and the client may send the write again.
- **Behaviour:**
  1. After its index completion and before its link, a write of the null version reads the null
     data's entry (`nullDataEntry`), as V25's linkers read a version's instance entry. An entry
     with no DEL pending is linked, and the link compares the entry as read, by V25's compare
     list, so a prepare that lands after the read refuses the link and the next round reads the
     DEL.
  2. A DEL pending on the entry is waited out, within V25's bound, the entry read again after
     each backoff. A pending op of any other kind is no reason to wait.
  3. The wait ends in one of three ways:
     - the DEL is gone, and the entry and the head still hold the write: the removal was
       canceled, and the write links as in 1;
     - the entry is gone and the head no longer holds the write, `versionTaken`'s test: the
       write answers success with nothing linked and nothing removed. The OLH names what the
       delete made current, and the write's tails are the delete's;
     - the DEL is still pending: the write links nothing, records the version as V25's
       give-way does, and answers 503 SlowDown. Its data stays as the removal leaves it.

     Any other state the read finds, an entry gone while the head still holds the write among
     them, keeps the answer it has today.
  4. A remover that stopped must not hold the key's null writes for longer than the shard's tag
     timeout. A write whose link finds a DEL pending past that age cancels it, by the rule the
     abort applies and V25's consumer shares (`expireStaleOps`,
     `internal/driver/mp_abort.go:387-435`), and then links. V26 holds that cancel to the
     entry's own version.
  5. A conditional write of the null version follows the same rule: its condition is checked at
     its head write, and its link carries none (`linkCond`,
     `internal/driver/put_versioned.go:304-309`).
  6. A named version's first link, a lifecycle transition's link and the CompleteMultipartUpload
     retry are unchanged: V25 has the last two.
  7. The RADOS state stays radosgw's, as in V25: the compare is an OMAP_CMP step in the link's
     own op, and the wait only reads.
  8. Trace, before implementing: a write sent again after a 503, while the first write's DEL is
     still pending. Its head write replaces the data the removal read, so the task shows what
     the removal then does, and pins it: the outcome must be the retry's data listed, or the
     key as the delete leaves it, and never an entry with no data.
- **Seams:** none new. The task uses V25's entry read, wait and compare list, and V24's record.
- **Specs:** on both releases, against the emulator:
  - the review's schedule: a null write parked before its link, a delete naming `null` parked
    after its removal's prepare, then the link, then the removal. The write waits, finds the
    version gone and answers success. No list entry names the null version, the OLH names the
    version the delete made current, and the head holds no data. A later PutObject with
    versioning enabled links, and a later null PutObject leaves one list entry for null;
  - the same with the removal parked before its head removal, and before its index completion;
  - for each linker: PutObject, CopyObject of the null version onto itself, and
    CompleteMultipartUpload's first link; and a conditional PutObject;
  - for each deleter: the delete naming `null`, a null delete marker, and lifecycle's
    expiration of the current version, which runs what was only read;
  - the removal canceled while the write waits: the write links, and the null version is
    listed, current and readable;
  - the removal held past the wait: 503 SlowDown, nothing linked, the version recorded. Once
    the removal completes, the key is as the delete leaves it, and the write sent again
    succeeds;
  - the remover stopped: a write sent again before the tag timeout answers 503, and one after
    it cancels the DEL and links. The record's consumer then finds the version listed and drops
    the record;
  - a prepare landing between the write's read of the entry and its link refuses that link;
  - Behaviour 8's trace, as the task settles it;
  - a named version's first link, unchanged;
  - V21's adversarial harness with V22's and V25's additions, and a family for this schedule,
    2000 schedules a family: no listed version without data, no new acknowledged-and-kept
    outcome and no new lost delete.
- **s3-tests (PP-19):** none: the window lies between two RADOS ops of one request, and no S3
  client can hold it open.
- **Exclusions and registry:** `docs/differences.md`: "A versioned write whose version a delete
  removes before its link succeeds" says what a null write's link does in the window, in place
  of the sentence V25's PR leaves there, that a numbered plan task will change it, and that a
  write answered 503 there may be listed later, once the record's consumer lists its version
  again; the window's paragraph of "A replay keeps a version a link lists again after it read
  the log" lists the write among rgw-go's linkers. The rgw-go line of the registry entry V20
  adds.
- It uses V25's read, wait, compare list and record. **PR:** one. **Brief:** about 45 lines.

### Task V35: a relist places a version by the OLH generation it was unlinked from

**Checked on 2026-12-25: the fault stands.** `removeVersionOnce` still hands `relistVersion` the OLH tag its
own unlink read (`internal/driver/delete_versioned.go`), so `remade` compares the new OLH's tag with itself,
and an older version can become current over a newer, acknowledged write. That write stays stored and listed.
Line numbers below are those of the day the section was written; go by the function's name.

Found by V25's adversarial re-review, in R1's Scope, while it proved R1; ruled outside V25, since
the end state is reachable with none of V25's code, and numbered here before V25 merged (PP-12).
The review's probe RRT2 (`.superpowers/sdd/reviews/V25-adv-rereview-probes/probes.go.txt`) ran at
V25's head on both releases; it was not run on main, whose relist meets it the same way by the
reading each step below cites. Mechanism only:

- A delete that guards its removal on the version's write tag (`DeleteParams.Expect`: lifecycle's
  expirations, `internal/driver/lc_actions.go:294` and `:424`, and a client's
  delete of a version on an object-lock bucket, `internal/op/objectlock.go:68-78`,
  `:154-165`), whose own replay that tag refuses,
  leaves the version stored with no list entry, records it `refused` under the OLH tag that replay
  read the log under, before its head op and its trim (`internal/driver/olh_head.go:591-634`,
  `internal/driver/olh.go:1153-1154`), and lists it again (`refusedRemoval`,
  `internal/driver/delete_versioned.go:190-209`).
- That relist leaves the version unlisted wherever it ends at a bound rather than at a link: 100
  tries lost to other writers, `relistCap` 32 s from the first lost try, or the `relistBackstop`
  512 s on the relist up to its link (`relistBackoff`,
  `internal/driver/delete_versioned.go:705-718`; `runRelist`, `:235-256`; the constants at
  `:616-646`). The record then stands alone, with no
  give-way and no removal pending anywhere. With the version its key's last listed one, that
  replay has also cleared the key's OLH, its head and its index entry (`clearOLHHead`,
  `internal/driver/olh_head.go:815`), a clear it skips only for null data it keeps (`:733-744`).
- A write of the key makes the OLH again under a fresh tag, its epochs starting again at 2
  ([cls_rgw.cc:1503-1517](https://github.com/ceph/ceph/blob/v19.2.7/src/cls/rgw/cls_rgw.cc#L1503-L1517),
  [cls_rgw.cc:1630-1644](https://github.com/ceph/ceph/blob/v20.2.4/src/cls/rgw/cls_rgw.cc#L1630-L1644)),
  and is acknowledged.
- A second delete of the same version, any that reaches the path above, unlinks it again and its
  replay refuses it again. Its relist is given the OLH tag that unlink read, which is the new
  OLH's (`unlinkVersion`, `internal/driver/olh.go:568`; the relist's call,
  `internal/driver/delete_versioned.go:408-424`), so `remade` answers false (`:787`, `:1283-1295`),
  and `newestListed` with `listsBefore` compare the version's epoch, the cleared generation's, with
  the new OLH's as if the two were one sequence (`:791-799`, `:1339-1341`;
  `internal/cls/rgw/indexkey.go:51-53`, where the list key holds the epoch decreasing), so an epoch
  above the new OLH's lists first. `below` is then false, and the round links the version current at
  a fresh epoch (`relinkOrMove`, `:837`) over the acknowledged write.

What is left, as RRT2 printed it on both releases: with v1 and v2 written, v1 deleted, a guarded
delete of v2 refused and its relist ended at a 1 ns backstop, v2 unlisted at epoch 3 and the OLH
cleared with the record `{refused}` under the unlink's tag, and a PutObject of v9 acknowledged at
epoch 2, the second guarded delete's own relist lists v2 **current at epoch 4** over v9 — `listed
[v2 v9]`, `currents [v2]`, the OLH entry naming v2, GET serving v2 — with v9 stored and no longer
current, before any reader runs. Its control, without the second delete, ends with v9 current: the
reader takes the tag the record carries, the cleared OLH's (`settleUnlisted`,
`internal/driver/unlisted.go:524-529`), and `remade` then answers true.

The root is that nothing on a version records the OLH generation it was linked in — not its
instance entry, not its epoch, and not its head, since only an OLH head's own write re-sets
`olh.idtag` (`isOLHHead`, `internal/driver/headwrite.go:323-328`), as radosgw's `_do_write_meta`
does under `state->is_olh`
([rgw_rados.cc:3223-3225](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/driver/rados/rgw_rados.cc#L3223-L3225),
[rgw_rados.cc:3320-3322](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/driver/rados/rgw_rados.cc#L3320-L3322)).
So `remade` can compare only a tag some other read handed it, and the epoch comparison it falls
back on means nothing across a clear. `remade` and the unlink's tag came with V8c, the record's
`olh_tag` that the reader compares with V23, whose placement rule this is; the record's tag being
replaced by a later replay is R1, V25's by its ruling 2, and this task is the blind spot under it.

radosgw has no such blind spot, because it lists no unlisted version again: nothing but a writer
calls `set_olh`, and its listing repair never writes a version's list entry
(`docs/ceph-upstream-bugs.md`, "radosgw's listing never repairs a version's list entry"). What it
does instead is retry the
logged removal at every replay: `apply_olh_log` removes every instance its log names before its
head op and its clear or trim, and a removal that fails with anything but ENOENT returns before
them, leaving the entry in the log for the next replay
([rgw_rados.cc:8529-8563](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/driver/rados/rgw_rados.cc#L8529-L8563),
[rgw_rados.cc:9275-9309](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/driver/rados/rgw_rados.cc#L9275-L9309)),
so no version of radosgw's waits on a relist. The class's own cross-generation epoch test is the
same one — a link below the entry's epoch writes the version's entry non-current and touches no
OLH entry, with no tag compare
([cls_rgw.cc:1749-1760](https://github.com/ceph/ceph/blob/v19.2.7/src/cls/rgw/cls_rgw.cc#L1749-L1760),
[cls_rgw.cc:1890-1901](https://github.com/ceph/ceph/blob/v20.2.4/src/cls/rgw/cls_rgw.cc#L1890-L1901))
— and radosgw reaches it only by linking at an epoch read earlier, which is its lifecycle
transition's link and multisite sync's, a zone rgw-go does not serve. So no registry entry
of radosgw's is warranted here, and the defect being rgw-go's own rather than Ceph's, nothing goes
to the rgw-bug-reproduction session (PP-4).

- **Layer:** driver. **Files:** the relist's placement in
  `internal/driver/delete_versioned.go` (`relistVersion`, `relistBelow`, `relinkBelow`, `remade`,
  `newestListed`, `listsBefore`, `heldNewer` and `unlistedNewer`, and `relistNull`'s nil tag); its
  callers, the refused delete (`removeVersionOnce`, `refusedRemoval`) and the reader
  (`settleUnlisted` and the record in `internal/driver/unlisted.go`); their specs;
  `docs/differences.md`, "A refused versioned removal re-links the version, unless a newer null
  write owns the null key" and "Lifecycle and a bucket delete list again a version a replay left
  unlisted"; the `docs/rados-format-opportunities.md` entry below. **Cluster:** yes, both releases.
- **Security boundary:** the versioned delete's and lifecycle's path; adversarial review applies
  (PP-14). The outcome is an acknowledged write no longer served, and a version a delete answered
  for served in its place.
- **Decision:** a relist places a version it finds not listed by the OLH generation that version
  was last linked in, and it accepts as that generation only a tag written while the version was
  still linked in it: the version's record, whose OLH tag the unlink that unlisted it wrote (V23)
  and which no later writer replaces (V25's ruling 2). The tag a relist's caller read at its own
  unlink counts only where that unlink took the version's list entry; for a version already
  unlisted it does not. A relist with no such tag links the version below every version the key's
  OLH entry holds, the placement `remade` already chooses, and never current at a fresh epoch.

  Reason: a cleared OLH entry is made again under a fresh tag with its epochs starting at 2, so
  epochs cannot be compared across generations, and only the tag of the OLH a version belongs to
  says it is older than all of the new one's. Nothing on the version carries that tag, so it has
  to come from a writer that saw the version linked, and a tag read after the version was unlisted
  is not it: the clear and a later write can both land before that read. The outcome to forbid is
  an older version linked current at a fresh epoch over a newer acknowledged write; the cost
  accepted is that a version whose generation nothing witnesses is listed non-current instead of
  current again, which is what the relist's own bounds already leave ("A refused versioned removal
  re-links the version…").
  Rejected:
  - carrying the OLH generation in the record as a field of its own. The record's OLH tag already
    is that generation once V25's rule keeps it, and a second field would be written by the same
    writers at the same moment, so it adds a format to keep consistent and says nothing more;
  - comparing the OLH entry's own tag at the link, the tag the round reads itself. That is the tag
    the blind spot already trusts — the second unlink read exactly it — so the comparison would
    answer "not made again" for every version of a cleared generation;
  - ending the relist where it cannot tell, leaving the version unlisted with its record for the
    next reader. The next reader reads the same record and can tell no more, so the version would
    stay unlisted until a write of the key, and a version stored and unlisted is one no listing
    shows, lifecycle does not expire and a bucket delete refuses (V24). Below every version the
    OLH holds keeps it readable and listed and is reachable in one link.
- **Behaviour:**
  1. A round of `relistVersion` that finds the version not listed places it by the generation the
     version was unlinked in: below every version the key's OLH entry holds, at epoch 1
     (`relinkBelow`), when that entry carries another tag; below the newest listed version when
     that one is newer; current at a fresh epoch only when neither holds. No round links a version
     current at a fresh epoch while the OLH entry it reads is one the version was not linked
     under.
  2. The generation comes from the version's record, which the round reads anyway for a newer held
     version (`recordedInstances`, `internal/driver/delete_versioned.go:1464-1491`), and from the
     caller's unlink tag only where that unlink took the version's list entry, which the delete can
     read from the instance entry it already has before its unlink (`listed`,
     `internal/driver/stat.go:170-178`; `removeVersionOnce`, `:374-424`). The reader's relist
     passes the record's tag as it does today.
  3. With no OLH entry at all the round links the version as today, current, and makes the key's
     OLH again; a later write then goes current above it.
  4. A round with no generation at all — no record naming one and no unlink of its own that
     unlisted the version — links below every version the OLH entry holds, after the reset
     (`resetCurrent`), under the same compare of that entry (`relinkOLHEntry`), so a writer landing
     since refuses the round and the next reads again.
  5. Trace, before implementing: whether a version stored and unlisted can be left with no record
     at all, given that the replay's record precedes its head op and its trim and a failed record
     ends the pass (`internal/driver/olh_head.go:630-634`), that the prune keeps a record while its
     version is stored and unlisted (`internal/driver/unlisted.go:404-410`), and that a record that
     does not parse is removed (`:501-505`). The task pins the answer and what a later refusal's
     fresh record then names.
  6. Trace: `heldNewer` and `unlistedNewer` order a held version by `listsBefore` alone
     (`internal/driver/delete_versioned.go:1412-1426`, `:1445`), epochs across generations
     included. The task shows what a round does with a held version of a cleared generation and
     pins that none is listed ahead of a newer acknowledged write.
  7. Trace: the null version, whose relist passes no tag at all (`relistNull`). The clear is
     skipped while the head holds null data a refusal or a lock kept (`finishOLHLog`,
     `internal/driver/olh_head.go:733-744`), and the clear removes the head the null data lives in
     (`clearOLHHead`, `:815-836`), so the task pins whether a null version can meet an OLH made
     again at all, and keeps or changes the nil accordingly.
  8. The RADOS state stays radosgw's: each link is the class's `link_olh` at an epoch the relist
     already sends, the link below writes the version's entry non-current and no OLH entry
     ([cls_rgw.cc:1749-1760](https://github.com/ceph/ceph/blob/v19.2.7/src/cls/rgw/cls_rgw.cc#L1749-L1760),
     [cls_rgw.cc:1890-1901](https://github.com/ceph/ceph/blob/v20.2.4/src/cls/rgw/cls_rgw.cc#L1890-L1901)),
     and the reads the rounds add write nothing. Exactly one entry of the name stays flagged
     current, as `relistBelow`'s reset already holds (`:1185`).
- **Seams:** the relist's placement, called with the generation tag rather than the caller's unlink
  tag: the version, its record's OLH tag where one names it, and the OLH entry as the round read
  it. A transition's link has its own rule (ee3b3883dc8) and does not use
  this placement.
- **Specs:** on both releases, on a cluster of each release, through `internal/testutil/cephsite` and `cephtap`:
  - RRT2's schedule: v1 and v2 put; v1 deleted; a guarded delete of v2 refused, its relist ending
    at a 1 ns backstop, so v2 is unlisted at epoch 3, recorded `refused` under the unlink's tag and
    the OLH cleared; a PutObject of v9, acknowledged, which makes the OLH again at epoch 2; then a
    second guarded delete of v2, refused by its own replay. It answers 409; v9 stays current and
    named by the OLH; GET serves v9; v2 is listed below v9 at epoch 1, non-current and readable by
    its id; exactly one entry of the name is flagged current. The reader at the settle age then
    finds v2 listed, links nothing and removes its record (`storedUnlisted`,
    `internal/driver/unlisted.go:647-653`);
  - RRT2's control, without the second delete: the reader at the settle age lists v2 below v9 with
    v9 current, as today;
  - the same with a later replay having rewritten the record's tag and the reader reaching it
    (R1's route): the record keeps the unlink's tag, so the reader lists v2 below v9;
  - Behaviour 4's state, as Behaviour 5's trace settles it: a relist with no generation lists the
    version below every version the OLH holds and never current over the newer write;
  - the OLH not cleared, another version of the key still listed: the second refused delete's
    relist links as today, current at a fresh epoch where no listed version is newer;
  - the first refused delete alone, the OLH cleared and no write since: its relist links the
    version current and makes the OLH again, as today, and a later write goes current above it;
  - the same schedule with the unlisted version's epoch at or below the new OLH's, where today's
    epoch comparison happens to place it right: the rule ends it the same way, the newer write
    current and the version below it;
  - lifecycle's expiration as the second delete, through a pass, ending as the schedule does;
  - Behaviour 6's and 7's traces, as the task settles them;
  - `internal/testutil/cephsched` over this schedule's requests, 2000 seeds a release: no older version current over a newer acknowledged write, no listed version
    without data and no new lost delete.
- **s3-tests (PP-19):** none. An S3 client can reach every piece — a guarded delete is a delete of
  a version on an object-lock bucket or lifecycle's own expiration, and an attr write of that
  version moves the write tag its replay holds the removal to — but not the timing between them:
  the window needs that delete's relist to end at a bound rather than at a link, which takes 32 s
  to 512 s of other writers refusing its link or a RADOS failure, and then a write of the key and a
  second such delete before any reader settles the record. The specs reach it by setting the
  backstop to 1 ns, which no client can do. The pin and its deselect lines need no change.
- **Exclusions and registry:** `docs/differences.md`, in "A refused versioned removal re-links the
  version, unless a newer null write owns the null key" and "Lifecycle and a bucket delete list
  again a version a replay left unlisted", says which tag decides an OLH made again and what a
  relist does with a version whose generation nothing witnesses, and that no relist lists a version
  current over a newer acknowledged write; the first entry's "made again" sentence, which today
  reads as the tag the unlink sent, is corrected there. A
  `docs/rados-format-opportunities.md` entry: a version's instance entry and head carry no record
  of the OLH generation it was linked in, so epochs cannot be compared across a clear and a relist
  must take the generation from a record of its own or place the version conservatively; radosgw
  writes no such field, so a version it wrote would carry none. No `docs/ceph-upstream-bugs.md`
  entry: radosgw lists no unlisted version again, as above.
- V25's ruling 2 keeps a record's OLH tag once written, which is what makes that tag the generation
  the version was unlinked in, and the decision rests on it. V8c, V23 and V24 supply what the task
  builds on: V8c `remade` and the unlink's tag, V23 the record's `olh_tag` and the rule that no
  relist lists its version current over a newer version another refusal holds out of the listing,
  V24 the reader that relists a settled record. **PR:** one. **Brief:** about 45 lines.

### Task V36: driver, an abort that meets a pending modification answers 503

**Part of WP-47** (the owner, 2026-12-25), whose section binds the group.

What is left is one status. An AbortMultipartUpload that finds another op pending on the index entry of the
upload's completed version removes nothing and answers 500, though the same abort succeeds once that op has
landed or expired. 503 says so. It is worth doing for whoever reads the logs, where a 500 reads as a fault of
the gateway, and for a client that retries a 503 alone. The AWS SDKs retry both, so nothing changes for them.

V25's round-4 re-review found it, and it was numbered here because PP-12 forbids a ledger line being a
finding's only record.

- **Layer:** driver. **Cluster:** yes, both releases.
- **Files:** `removableEntry`, `removableEntryRead` and `recordedCompleted`
  (`internal/driver/mp_abort.go`), their specs; `docs/differences.md`.
- **Security boundary:** yes: an untrusted request reaches the abort, and the path guards acknowledged data.
  Adversarial review applies.
- **Why:**
  - `removableEntry` refuses in three arms: a link of the version landed; another op is pending on its index
    entry; the entry is another write's. Each wraps `errNotRemovable`, and `recordedCompleted` answers every
    one of them with `op.ErrInternalError`.
  - The second arm alone ends by itself. `removableEntryRead` cancels an op older than the index's tag timeout,
    120 seconds by default, and reads again, so an op it still finds is a young one. It lands, or a later
    abort cancels it.
  - The file answers 503 already where an abort's own lock ran short (`lockTermLeft`).
- **Decision:** the pending arm answers `op.ErrServiceUnavailable`; every other refusal keeps its 500. The arm
  carries a second marker beside `errNotRemovable`, which stays, since other callers look for that one
  (`internal/driver/mp_cleanup.go`, `internal/driver/put_versioned.go`). Rejected: 503 for them all, which
  would call a state that no retry changes a passing one. No refusal of this path is a 409.
- **Behaviour:**
  1. An abort that finds an op younger than the tag timeout pending on the version's entry answers 503
     ServiceUnavailable. It removes nothing and cancels its own prepare.
  2. The same abort succeeds, or answers what the version's new state calls for, once that op has landed or
     is older than the timeout.
  3. Every other refusal answers what it answers today.
  4. No answer leaves the head in place with its parts retired (V25's invariant).
  5. A write in the abort's window still turns a 204 into a refusal, never a refusal into a 204 and never into
     a removal.
- **Seams:** the second marker.
- **Specs,** on a cluster of each release, through `internal/testutil/cephsite` and `cephtap`:
  - a young prepare of another writer on the version's entry: 503, with the head, the parts, the upload and
    the entry as they were but for nothing of the abort's own; then the prepare completed, and in a second
    case past the timeout, and the abort sent again;
  - a link that landed, and an entry of another write: 500, nothing removed;
  - V25's probe specs, unchanged.

  Deliberate breaks: 503 for one of the other arms; the pending arm no longer an `errNotRemovable`; the
  abort's own prepare left behind.
- **s3-tests (PP-19):** none: an S3 client cannot leave an op pending on an index entry.
- **Exclusions and registry:** `docs/differences.md`: the text on an abort "refused by another op pending on the
  version" says 503, and the rest of that passage keeps its 500.
- **PR:** one. **Brief:** about 20 lines.

### Task V37: a listed version at an id with an underscore keeps the bucket from every removal

V32's task review found it, for any version a bucket that was never versioned holds. V62 lets a DELETE by id
clear such a version's entry, at every id a request can name. What is then left is an id that holds an
underscore, which no request to rgw-go names (V32). This task closes that, and with it two findings of V32's
later reviews that end in the same place: a head without a manifest at such an id, and an entry at such an id
that is still pending and has its head. Radosgw removes such a bucket, so it is rgw-go's own defect.

- **Layer:** driver. **Cluster:** yes, both releases.
- **Files:** `finishRemovals`, `removeLeft` and what they call (`internal/driver/purge_finish.go`);
  the comment of `unfollowedHead` (`internal/driver/stat.go`);
  `internal/driver/aliased_instance_test.go` and the specs of the purge; `docs/differences.md`.
- **Security boundary:** yes: it removes objects, and the ids are ones whose head's name can be another key's.
  Adversarial review applies (PP-14).
- **Why:**
  - **The state.** An entry in the listing's range with an instance that holds an underscore, on a bucket whose
    versioning is not enabled. radosgw writes it: `RGWPutObj` replaces the instance only inside
    `if (s->bucket->versioning_enabled())`, so elsewhere the request's `versionId` stays
    ([rgw_op.cc:4278-4285](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_op.cc#L4278-L4285),
    [rgw_op.cc:4491-4498](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_op.cc#L4491-L4498)),
    and `versioned_target` is true for any instance, so `set_olh` makes that version the key's current one
    ([rgw_rados.cc:3312-3315](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/driver/rados/rgw_rados.cc#L3312-L3315),
    [rgw_rados.cc:3369-3371](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/driver/rados/rgw_rados.cc#L3369-L3371);
    [rgw_rados.cc:3433-3436](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/driver/rados/rgw_rados.cc#L3433-L3436),
    [rgw_rados.cc:3490-3492](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/driver/rados/rgw_rados.cc#L3490-L3492)).
  - **Why no purge removes the bucket.** `DeleteObject` refuses the id (`internal/driver/delete.go`), so the
    ordinary purge leaves the entry. The bypass-gc purge frees the head and its tails, but its index completion
    acts on the instance entry, not on the listed one. `checkBucketEmpty` then answers BucketNotEmpty, and so
    does `removeLeft`, which takes a listed name for one a client wrote.
  - **radosgw** lists, removes what is listed, takes -ENOENT from a removal, and removes the bucket without a
    second look
    ([rgw_sal_rados.cc:350-391](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/driver/rados/rgw_sal_rados.cc#L350-L391),
    [rgw_sal_rados.cc:367-410](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/driver/rados/rgw_sal_rados.cc#L367-L410)).
  - **A head without a manifest** at such an id: the bypass-gc purge passes over it (`bypassPurge.object`) for
    the ordinary purge to delete, which refuses the id. At any other id the ordinary purge deletes it. Whether
    either gateway can write such a head is not shown.
  - **A pending entry** at such an id: the listing's check is told that there is no head and suggests the entry
    away, so neither purge sees it listed. It can arise, by reading and not run: `link_olh` copies the
    version's instance entry into its list entry with every op pending on it
    ([cls_rgw.cc:1410-1427](https://github.com/ceph/ceph/blob/v19.2.7/src/cls/rgw/cls_rgw.cc#L1410-L1427),
    [cls_rgw.cc:1537-1554](https://github.com/ceph/ceph/blob/v20.2.4/src/cls/rgw/cls_rgw.cc#L1537-L1554)).
- **Decision:** a purge takes a version at such an id as left over, though it is listed, since no request to
  rgw-go can name or remove it. The finish removes its head through `purgeRef`, then its instance entry and its
  list entry, and the key's OLH as for any last version. That must come before the check that finds the bucket
  empty, since the check refuses a listed entry. Rejected: a purged bucket's removal that skips
  `checkBucketEmpty`, which would let real data go; a listing that reads such heads through the purge's
  reference, which the request path shares; the request path's `DeleteObject` taking the id.
- **Behaviour:**
  1. `radosgw-admin bucket rm --purge-objects`, with and without `--bypass-gc`, removes a bucket whose entries
     sit at such ids. No index entry, head, tail or OLH head of those keys is left.
  2. The same holds for such a version whose head has no manifest, and for one whose listed entry is pending,
     with its head or without it. No listing, purge or removal answers an error for any of them.
  3. A head with a manifest releases its tails as today: under the refcount tag with `--bypass-gc`, through the
     garbage collector otherwise. The bypass-gc purge still skips a key's OLH head.
  4. An entry whose write began within the index's tag timeout keeps the bucket, since a radosgw may be
     writing it.
  5. A bucket that holds a client's data at any other id, or at none, is still refused by the finish when that
     data is listed after the purge.
  6. A plain DeleteBucket on such a bucket answers 409 BucketNotEmpty while the entry is listed, as today.
  7. No request path gains the purge's reference: a GET, HEAD, attr write or delete that names such an id
     answers as today, before it reads or writes anything. The callers of `purgeRef` stay the ones it has.
  8. A second run of either command answers NoSuchBucket.
- **Seams:** the predicate that tells such an id from one a request can name, V32's own.
- **Specs,** on a cluster of each release, through `internal/testutil/cephsite` and `cephtap`, each for both
  purges:
  - a radosgw's PutObject with `versionId=x_y` on a bucket never versioned, and the same with one at `zzz`
    beside it: the bucket goes, and each of the version marker, the list entry, the instance entry, the head, a
    tail and the OLH head is gone;
  - such a version whose head has no manifest; one whose listed entry is pending, with its head, and with none;
  - a head without a manifest at an ordinary id: freed by the ordinary purge, as today;
  - a write at such an id begun just now: the bucket is kept, and goes once the timeout has passed;
  - an ordinary object written between the purge and its finish: the bucket and the object are kept;
  - a plain DeleteBucket: 409; a request's DELETE, GET and HEAD of the id: the answers of today, with no
    index write;
  - each removal run twice.

  `internal/driver/aliased_instance_test.go` pins the pending entry's head as left behind; that spec now
  asserts that it is freed. Deliberate breaks: the listed-name rule kept for such an id; a write begun just now
  not waited for; the rule given to an id without an underscore; `DeleteObject`'s refusal taken out.
- **s3-tests (PP-19):** none: rgw-go ignores a write's `versionId` by design, and both removals are
  `radosgw-admin`. The admin parity ledger carries the cases.
- **Exclusions and registry:** `docs/differences.md`, "A version id holding an underscore names no version": the
  passages "That skip has a cost" and "No path removes a bucket whose entry stays listed" go, and so does the
  hazard in the comment of `unfollowedHead`. "The admin bucket removal with bypass-gc leaves a
  versioned key's OLH head to the ordinary purge" is read again against the result.
  `docs/ceph-upstream-bugs.md`: nothing.
- **PR:** one. **Brief:** about 30 lines.

### Task V39: a key whose current version sits at an aliased instance answers 404 for a request naming no version

**Checked on 2026-12-25: the fault stands.** `followHead` (`internal/driver/stat.go`) still answers
`headRef`'s refusal as an error, and a replay still trims the logged removal of such a version and leaves its
head, tails and instance entry stored. The client sees the right 404 either way. What it costs is the storage
of a version that was deleted, until the bucket is purged. So Behaviour 6 is the part worth having. Line
numbers below are those of the day the section was written; go by the function's name.

V32 found it (its report, §8.4), its adversarial review confirmed it on a state captured from
rgw-go's own writer (its probes P7 and P8), and V32's fix round recorded it in
`docs/differences.md` rather than changing it, by the coordinator's ruling; numbered here before
V32 merged (PP-12).

- **Layer:** driver. **Cluster:** yes, both releases.
- **Files:** `internal/driver/stat.go` (the refusal and where it is answered),
  `internal/driver/readpool.go` (the head reference's refusal), the OLH replay's head reads in
  `internal/driver/link_removal.go` and `internal/driver/olh_head.go`, their specs;
  `docs/differences.md`, `docs/ceph-upstream-bugs.md`.
- **Security boundary:** yes — this is the read path of a request that names no version, reached by
  an untrusted request, and the state it reads was created by another request's `versionId`.
  Adversarial review applies (PP-14).
- **Why:**
  - **The state is the realistic one, not a fixture.** A request's `versionId` on a bucket that is
    not versioning-enabled becomes the key's current version: the instance is overwritten only
    inside `if (s->bucket->versioning_enabled())`
    ([rgw_op.cc:4278-4285](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_op.cc#L4278-L4285),
    [rgw_op.cc:4491-4498](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_op.cc#L4491-L4498)),
    and `versioned_target` is true for any non-empty instance, so `set_olh` links it
    ([rgw_rados.cc:3312-3315](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/driver/rados/rgw_rados.cc#L3312-L3315),
    [rgw_rados.cc:3369-3371](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/driver/rados/rgw_rados.cc#L3369-L3371);
    [rgw_rados.cc:3433-3436](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/driver/rados/rgw_rados.cc#L3433-L3436),
    [rgw_rados.cc:3490-3492](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/driver/rados/rgw_rados.cc#L3490-L3492)).
    V32's probe P7 captured exactly that at base: the version marker, the list entry in the plain
    range, the instance entry, the version head with a tail stripe, and the key's OLH head.
  - **What the state answers.** V32's probe P8 replayed it at both revisions. A stat of the key at
    its own instance answers that the version does not exist, with no error, which is the
    behaviour V32 wants. A stat of the key **naming no version at all** answers an error,
    `NoSuchKey`, built from an instance the request never sent. The status a client sees is the
    same 404 NoSuchKey, so no client sees a wrong code; radosgw serves the version.
  - **Why the error path matters beyond the status.** The OLH log replay reaches the same refusal
    through the head reference, and a replay that fails rather than finishes leaves its log entry
    pending. Whether a pending OLH log naming such a target really stalls is **unreproduced** —
    neither reviewer built the fixture — and it stays unreproduced until a running release shows it
    (PP-11). Building that fixture is the task's first step, and what it finds decides how much of
    Behaviour 6 there is to fix.
  - **The improvement V32 bought must not be given back.** At base a stat of the key resolved
    through the OLH to the aliased version and served its data, which is the owner pair's data
    under another key's name and the thing V32 exists to refuse. No answer this task chooses may
    serve a byte from a head whose name an instance spelled.
- **Decision:** a request naming no version meets a non-existent state rather than an error, and
  where that is decided is the task's to choose from the code, under one constraint: it must be
  decided where the resolved target's instance is known, because the request carries none and the
  aliased instance is learned only from the OLH. Reason: the error path is what can stall a
  replay, and the same 404 reached as a state cannot. Serving the version is not available: that
  is the behaviour V32 exists to refuse. Rejected: answering 5xx so the difference is visible — it
  turns a key radosgw serves into an error an S3 client retries without end.
- **Behaviour:**
  1. A GET, HEAD or GetObjectAttributes of such a key, naming no version, answers the op's own
     missing-version answer, as a key whose head is gone does, and reaches it as a state rather
     than through an error.
  2. A request naming that version explicitly answers as it does after V32: a version that does
     not exist, with no RADOS op for the key.
  3. A DeleteObject naming no version, on a bucket ever versioned, writes the delete marker it
     writes over any current version, as radosgw does, and its conditions are checked on the
     version's index entry; V32 settled both, and this task changes neither. An earlier text of
     this item had it write nothing to the index, which the code never did.
  4. No op serves a byte of the aliased version's head, on any path. A mutation that lets one
     through must fail a spec.
  5. `ListObjectVersions` still lists the version, as it does after V32 and as it does at base.
     The listing is not what this task changes.
  6. An OLH log replay whose target is such a version finishes rather than leaving its entry
     pending, and the task's fixture is what shows which of those it did before. A replay of a
     logged removal of such a version already finishes, but `applyOLHLog` takes the refusal for a
     version already gone and trims the entry, which leaves the version's head, tails and instance
     entry stored, unlisted, and freed only by a second radosgw delete of the version. The replay
     removes the version when the head is the key's own: when the head's write tag is the one the
     key's own instance entry of that version carries, compared again in the removal's op. A head
     under any other tag, or a version with no instance entry, may be another key's and is kept,
     with its instance entry, and logged. A spec covers each, and one where the pair the head's
     name also spells owns the head.
  7. CompleteMultipartUpload, AbortMultipartUpload and the conditions of a write or a delete go on
     reading such a current version (`uploadHead` and `aliasedEntry`, `internal/driver/aliased.go`):
     a state that does not exist, answered to them too, would let an abort queue a stored version's
     parts for the garbage collector and an `If-None-Match: *` write over it.
- **Seams:** the refusal V32 already is, answered where the target is resolved. No new seam if the
  resolution site can answer a state; a named one, with its signature in the task's report, if it
  cannot.
- **Specs:** on both releases, on a cluster of each release, through `internal/testutil/cephsite` and `cephtap`, over V32's P7 shape rather than a hand-seeded
  plain omap key whose decoded key carries the instance — the fixture note V32's reviewer left:
  - a stat of the key with no instance: a non-existent state, no error;
  - GET, HEAD, GetObjectAttributes, and the ACL, tagging, retention and legal-hold reads of the
    key with no instance: each op's own missing-version answer;
  - DeleteObject with no instance: a delete marker, the version's own entries and head unchanged;
  - the same key named at its own instance: V32's answer, unchanged;
  - a key whose current version is at an ordinary instance: served, unchanged;
  - a pending OLH log naming such a version, replayed: the log entry is not left pending, with the
    before and after measured on the same fixture;
  - no path serves the version's bytes: a mutation that drops the refusal fails.
- **s3-tests (PP-19):** none through rgw-go alone — the state needs a write that keeps a
  `versionId` on a bucket that is not versioning-enabled, which rgw-go's S3 layer ignores by
  design (defect 9, D3). The cross-gateway gate is where the case belongs, beside V15b's, and the
  task says so rather than deferring a test it cannot write.
- **Exclusions and registry:** `docs/differences.md`: V32's sentence that such a key answers 404 for
  a request naming no version, where radosgw serves that version, is replaced by what this task
  settles. The registry entry "radosgw holds a request's versionId to no rule, though its head
  names rely on version ids without an underscore" has its rgw-go line updated in the same change.
- **PR:** one. **Brief:** about 25 lines.

### Task V40: whether any cancel of rgw-go's can reach a listed, current index entry

**Dropped by the owner on 2026-12-25: reading the code answered it.** The question came from V33's review (F5): the
class clears FLAG_CURRENT from the entry a cancel completes, and that entry may be a listed, current version's.

- **A cancel can reach such an entry,** and so does every completion, a PutObjectTagging's through either gateway too:
  the class clears the flag before it looks at the op
  ([cls_rgw.cc:1064](https://github.com/ceph/ceph/blob/v19.2.7/src/cls/rgw/cls_rgw.cc#L1064),
  [cls_rgw.cc:1199](https://github.com/ceph/ceph/blob/v20.2.4/src/cls/rgw/cls_rgw.cc#L1199)).
- **Only the instance entry loses it.** The class and radosgw test the flag on the entries of a listing alone, which are
  the version's list entry
  ([cls_rgw.cc:612](https://github.com/ceph/ceph/blob/v19.2.7/src/cls/rgw/cls_rgw.cc#L612),
  [cls_rgw.cc:662](https://github.com/ceph/ceph/blob/v20.2.4/src/cls/rgw/cls_rgw.cc#L662);
  [rgw_rados.cc:1933](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/driver/rados/rgw_rados.cc#L1933),
  [rgw_rados.cc:2023](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/driver/rados/rgw_rados.cc#L2023)). So a
  listing and a stat still agree.
- **rgw-go tests it on an instance entry twice,** and a cleared flag does no harm in either:
  - `keepCurrent` (`internal/driver/lc_transition.go:338`) links the version that the OLH entry names again, at that
    entry's epoch;
  - `writesBegun` (`internal/driver/purge_finish.go:468`) counts a null version's write as perhaps not linked, so a purge
    keeps the bucket until the index's tag timeout has passed since that write.

A later caller that reads the flag from an instance entry has to allow for a cleared one.

### Task V42: a DELETE naming no version of a key with an OLH head, on a bucket never versioned, answers NotImplemented

The review of V32's acceptance fix found it (F3, its probe P6), on main and on that branch alike, and
it is numbered here before that fix merged (PP-12). It is rgw-go's own gap: radosgw serves the
request.

- **Layer:** driver. **Cluster:** no.
- **Files:** `internal/driver/delete.go` (the unversioned path), `internal/driver/stat.go`
  (`readHead`, whose refusal is the answer), their specs; `docs/differences.md`.
- **Security boundary:** yes: DeleteObject and DeleteObjects are on the request path, and the head the
  request would write holds the key's OLH. Adversarial review applies (PP-14).
- **Why:**
  - **The state.** One PutObject or CompleteMultipartUpload naming a `versionId`, sent to a radosgw on
    a bucket whose versioning was never enabled, links the version and gives the key an OLH head
    ([rgw_op.cc:4278-4285](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_op.cc#L4278-L4285),
    [rgw_op.cc:4491-4498](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_op.cc#L4491-L4498)).
    The version's id need not hold an underscore.
  - **What the state answers.** `DeleteObject` takes its unversioned path, whose head read refuses
    any OLH head, so the client gets 501 and the key can be deleted only by naming its versions.
    radosgw takes the unversioned path too, reads the head without following the OLH, removes its
    data keeping its `user.rgw.olh.` attrs, and answers 204
    ([rgw_rados.cc:5798-5803](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/driver/rados/rgw_rados.cc#L5798-L5803),
    [rgw_rados.cc:6410-6415](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/driver/rados/rgw_rados.cc#L6410-L6415)).
  - **What radosgw leaves is not established.** Its index completion names the plain key, which on
    such a key is the version marker, and its delete does not change the OLH, so the version may stay
    current and a GET after the 204 may still serve it. Reading that at both tags, and writing down
    the state the emulator reaches from the same ops, is the task's first step.
- **Decision:** the request succeeds, and no stored version is lost by it. Where radosgw's result
  leaves the key as S3 would show a deleted one, rgw-go does the same; where it does not, the task
  decides between radosgw's result and a removal of the null version alone, and records the difference.
  Reason: a client cannot tell this bucket from any other unversioned one, and 501 is final to it.
  Rejected: writing a delete marker, which gives a bucket never versioned a listing its clients do not
  expect.
- **Behaviour:**
  1. DeleteObject and a DeleteObjects entry naming no version of such a key answer 204, and
     DeleteObject reports neither a version id nor a delete marker.
  2. The null version's data, when the OLH head holds it, is removed and its tails go to the GC; the
     head keeps its OLH attrs, and every named version keeps its head, tails and entries.
  3. A request's conditions are checked on the state the removal acts on, and one that fails removes
     nothing.
  4. A version whose id holds an underscore changes none of this, and its head is not read.
  5. The admin object removal and a lifecycle expiration of the current object, which reach the same
     path, do the same.
  6. A key without an OLH head, and any bucket ever versioned, are unchanged.
- **Seams:** none new.
- **Specs:** on both releases, against the emulator, over the state a write at an instance leaves on a
  bucket never versioned: the named version current and no null version; a null version over it; the
  same two with an aliased id; each with and without conditions; the lifecycle expiration; a GET, a
  listing and an abort of an upload of the key after each.
- **s3-tests (PP-19):** none through rgw-go alone, which ignores a write's `versionId`; the
  cross-gateway gate is where the case belongs, beside V39's.
- **Exclusions and registry:** `docs/differences.md`: the entry "A DELETE of a key with versions on a
  bucket never versioned is not implemented" is replaced by what this task settles.
  `docs/ceph-upstream-bugs.md` gains an entry if the first step finds radosgw's 204 leaves the key
  served.
- **PR:** one. **Brief:** about 25 lines.

### Task V43: a null write that gave way to a logged removal is never listed again

V32's acceptance fix found it, when a change to CompleteMultipartUpload failed eight of V33's specs,
and it is numbered here before that fix merged (PP-12). It is on main since V33, and it is rgw-go's
own: the record, the pass that reads it and the answer it follows are all rgw-go's.

- **Layer:** driver. **Cluster:** no.
- **Files:** `internal/driver/delete_versioned.go` (`relistNull`, `relistBelow`, `relinkOLHEntry`),
  `internal/driver/unlisted.go` (`settleUnlisted`), `internal/driver/put_null_link_test.go`;
  `docs/differences.md`.
- **Security boundary:** yes: a client's delete and write reach the state, and the change decides
  whether stored data is listed or removed. Adversarial review applies (PP-14).
- **Why:**
  - **The schedule.** The bucket is suspended and the key has a named version, `v1`. A null PutObject
    lands its head write and its index completion. Before its link, a delete naming `null` unlinks the
    null version, which logs the removal in the key's OLH log, and its replay prepares the removal and
    stops there, its gateway gone. The write's link gives way to that pending DEL, records the version
    and answers 503 (V33).
  - **What the passes do.** Once the record has settled, a pass fences the head, cancels the DEL and
    relists. `relistBelow` reads the OLH entry, finds the removal still in its log and gives way to it
    without an error (`relinkOLHEntry`), so the version is not listed, and the record goes back for the
    next pass, which does the same. Nothing in the pass replays the log.
  - **The end state**, on main and on both releases, after four passes each past the settle age:
    `v1` alone is listed and the OLH names it; the null write's data is stored on the OLH head, in no
    listing; no DEL is pending; the record remains, and the OLH's pending attr until it expires. A
    second null write that moves the head before the pass's fence, and answers 503 as well, ends the
    same way.
  - **What ends it**, as V32's review measured on main, on both releases:
    - until the pending attr expires, a GET of the key replays the logged removal and takes the data; a
      listing does not, nor does a GET naming `versionId=null`, which answers 404;
    - once it has expired, a GET of the key serves `v1` and changes nothing, and a GET naming
      `versionId=null` serves the data, 200, though no listing shows it;
    - at any time, a new null PutObject succeeds, is listed and keeps its own data. A PutObject of a new
      version, a DELETE of the key, of `null` or of `v1`, and the remover resuming, each replay the
      removal and take the data.
  - **What it costs.** No acknowledged write is lost: the write answered 503 and the delete never
    answered. A client can read by id a version no listing has, which an unrelated write then takes away;
    the bucket is charged for it, and each pass logs a warning. Ordinary priority.
  - **To be confirmed:** whether a named version's relist (`relistVersion`), which reads the same log,
    can be held the same way. Confirmed by a spec: it can, and one pass now settles it too.
- **Decision:** a pass that has canceled the DEL also settles the removal logged for it, so that the
  version ends listed or gone. Which of the two is the task's to decide, from the measurements above:
  the write answered 503 and the delete never answered, so either order is a correct one. Reason: data
  stored in no listing is charged to the bucket, and served by id until an unrelated write takes it. Rejected: linking over the
  logged removal, since every replay would then drop it, undoing a delete that may have answered,
  which is why `relinkOLHEntry` gives way.
- **Behaviour:**
  1. After one pass past the settle age, the null version is either listed, with its data, or gone,
     with its tails queued for the GC. No DEL, logged removal or record of it is left.
  2. A later write of the null version, which the logged removal does not name, is never removed by the
     pass.
  3. A head a recorded multipart completion wrote keeps V33's rule: it is left alone while the upload's
     record names it, and the upload keeps its retry or its abort.
  4. A removal younger than the shard's tag timeout, whose remover may be live, is still given way to.
  5. A remover that resumes after the pass removes nothing the pass listed.
  6. A pass that cannot list the version says why in its log line, which today carries no error.
- **Seams:** none new. CompleteMultipartUpload reads the key's current version, for its replay of the
  log alone, when no completion ever locked its upload (`completeLocked`,
  `internal/driver/mp_complete.go`); V33's eight specs "leaves the upload of a completion that moved
  the head an exit" fail without that read. The task may drop it once they pass without it. It did not:
  they pass, but a pass that fences or empties the head between the completion's read of it and its head write then
  has the completion answer 200 with its data and its upload gone. The read stays, and a spec holds it.
- **Specs:** on both releases, against the emulator, in `put_null_link_test.go` beside those eight:
  - the schedule with one write, and with a second write landing before the pass's fence, asserting
    Behaviour 1 after one pass. Both fail on main, where four passes list nothing;
  - the remover resumed before the pass's cancel and after the pass;
  - a null write between the pass's fence and its relist (Behaviour 2);
  - a pass just before a first completion's head write, which answers 503 and keeps its upload;
  - a purge of the bucket in the state, which leaves nothing stored.
- **s3-tests (PP-19):** none: the state needs a gateway that stops inside a delete.
- **Exclusions and registry:** `docs/differences.md`: the known gap in "Lifecycle and a bucket delete
  list again a version a replay left unlisted", and the two entries that point to it, are replaced by
  what this task settles.
- It completes V33's record and pass, and the read under **Seams** is V32's. **PR:** one. **Brief:**
  about 25 lines.

### Task V44: a write that loses only the write tag answers success and is lost

V43's review ran the fence's form on main (411e4910a9d) on both releases; the ordinary form is older than
the fence and is by reading.

- **Layer:** driver. **Cluster:** no.
- **Files:** `internal/driver/headwrite.go` (`writeMeta`, `cancelWrite`), `internal/driver/mp_complete.go`,
  `internal/driver/put_null_link_test.go`; `docs/differences.md`.
- **Security boundary:** yes, the request path. Adversarial review applies (PP-14).
- **Why:**
  - **The ordinary form,** by reading, on any bucket. A PutObject over a stored object reads its head
    and sends its head write comparing the write tag. A PutObjectTagging, PutObjectAcl or other
    attribute write of the old object lands in between and changes that tag (`SetObjectAttrs`,
    `internal/driver/attrs.go`). The compare is refused, `cancelWrite` takes the race for lost to
    another write, and the PutObject answers 200 with its data dropped and the old object in place.
    radosgw does the same with no rgw-go near: its `set_attrs` writes a fresh `user.rgw.idtag` too
    ([v19.2.7](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/driver/rados/rgw_rados.cc#L6850-L6862),
    [v20.2.4](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/driver/rados/rgw_rados.cc#L7464-L7476)).
  - **The fence's form,** which the review ran. The bucket is suspended, and a null write gave way to a stopped removal and was recorded.
    A second null write W finds the head there, reads its write tag and sends its head write comparing it. In
    between, a pass gives the head a fresh tag (`fenceHead`). W's compare is refused, `cancelWrite` judges it
    a race lost to another write, and W answers 200. Its data is nowhere. The head still holds the earlier
    write, which answered 503, and the pass then lists or removes that one.
  - **Who fences:** `clearStaleRemovals` alone, once a recorded version has a DEL past the tag timeout: a
    lifecycle pass, a bucket delete once its listing reads empty, a purge (whatever the DEL's age), and a relist
    that lists a held version first (`listHeld`).
  - **Who loses:** an unconditional PutObject or CopyObject of the null version, so on a suspended bucket.
    A CompleteMultipartUpload shares the path and then retires its upload, so the client cannot send it again.
    `If-Match: *` takes ECANCELED for success as well. A named version's rewrites carry `expect` and fail.
  - **The window** is one head read to the head write after it, about one round trip. It is met at most once per
    fence, but every null write of the key answers 503 until that fence, so clients are retrying then.
  - **radosgw as the writer** loses its write the same way: its guard compares the same attr and its
    `done_cancel` answers 0, at both tags.
- **Decision:** the writer tries again. A refused compare is judged by a fresh read of the head: while it holds
  the data the write read, by `user.rgw.tail_tag`, or the manifest and ETag where it has none, only its write tag
  moved, no write won, and the guarded pass runs again on the fresh state, up to `olhAttempts`. Reason: the fence
  leaves the tail tag, so no mark and no format change is needed, and an attribute write's race is mended too.
  Rejected: a mark in the fence's tag, which says no more than the tail tag does. Not mended: radosgw's own
  write, which only a fence that leaves `user.rgw.idtag` alone could spare; recorded, not done here.
- **Behaviour:**
  1. An unconditional PutObject, CopyObject or CompleteMultipartUpload answered 200 has its data on the head
     unless a later write or delete took it, whichever fence or attribute write ran
     at any step, on a bucket of any versioning state.
  2. A head another write replaced keeps radosgw's answer, 200 with the write's data dropped.
  3. The retry keeps the prepared index op; no attempt leaves an ADD pending or a second entry.
  4. Writes that run out of attempts answer SlowDown, never 200, and a completion then keeps its upload.
  5. Conditions are checked again on the fresh state; `If-Match: *` follows Behaviour 1.
- **Seams:** none new.
- **Specs:** on both releases, a fence just before the guarded head write, for each of the three writes and
  `If-Match: *`, by a pass and by a purge; an attribute write there; another write there; a fence before every
  attempt. All but the "another write" spec fail on main.
- **s3-tests (PP-19):** none: the window is one round trip, so a test would pass by luck.
- **Exclusions and registry:** `docs/differences.md`: the fence bullet's 200 with data dropped goes, and radosgw's
  own writer losing to the fence stays, stated; the attribute-write race becomes a difference, and radosgw's form of it a
  registry entry, unreproduced until it is run.
- **PR:** one. **Brief:** about 25 lines.

### Task V45: two replays of one logged removal can leave a null write in no listing

V43's review confirmed it on main (411e4910a9d) on both releases, against the class as modelled.

- **Layer:** driver. **Cluster:** no; a confirmation on a disposable cluster is worth one run.
- **Files:** `internal/driver/delete.go` (`removeHeadFlagged`), `internal/driver/olh.go` (`removeVersion`),
  `internal/driver/logged_removal.go` (`completeStopped`), specs; `docs/differences.md`,
  `docs/ceph-upstream-bugs.md`.
- **Security boundary:** yes, the request path. Adversarial review applies (PP-14).
- **Why:**
  - **The schedule.** A null version's removal is logged and two requests replay it, a delete and a GET, say.
    B removes the head, then A removes it again, nothing there, at a higher head version; neither has completed
    its DEL. A null write W prepares, writes and completes its ADD. B's completion is behind W's, so the class
    makes it a cancel, but writes B's older epoch to the entry (#80894). A's completion is now ahead of the
    entry, applies, and deletes the entry W made.
  - **The end state:** W answers NoSuchKey, or 503. Its data is on the OLH head with no index entry and no
    record, so no listing and no pass finds it, and a bucket delete leaves it behind.
  - A completion compares nothing, so one of a removal that ended before W can take W's entry. V43 stopped the
    pass from sending a removal of null data that its read of the head found gone, whichever version's record it
    acts on; a request's own replay still sends one, as radosgw's does.
  - No acknowledged write is lost: W answered an error.
- **Decision:** the index completion of a removal of the null version's data compares the entry, as V43's
  `completeStopped` does. A refused compare reads the entry and then the head: null data there is a later
  write's, whose entry the completion must not take, so the DEL is canceled; none there, the completion goes
  again on the entry as read. Reason: it closes the race whichever way the epoch went back. Rejected: only
  refusing to send a removal of data that is gone: by the class's code a refused replay's cancel, at -1 and 0,
  also resets the entry's version under another's late DEL. That second way is read, not reproduced: the task
  confirms it first, and takes the simpler fix if it cannot happen.
- **Behaviour:**
  1. After any schedule of rgw-go replays, null writes and deletes of one key, stored null data has its entry, and
     is listed or recorded.
  2. A replay that finds the null data gone and another's DEL pending sends no removal of its own.
  3. A null write in the schedule links, or answers 503 and is recorded; it never answers NoSuchKey.
  4. The write counts of a DELETE of `null` and of a key are unchanged when nothing races.
- **Seams:** none new. The key's shard may be resharded between the read and the completion: the guarded write
  reads the entry again there.
- **Specs:** on both releases: the schedule above; the one where both replays read the data first and the second
  is refused and cancels, if it is confirmed. V43's schedule
  family, W+D+Q+G, 6000 seeds, with no STORED-NOT-LISTED.
- **Settled in the build** (docs/differences.md, "A replay's removal of the null version ends on the
  index entry it read"):
  1. The second way happens: with the second replay refused and canceling, the first one's late DEL takes the
     write's entry, on both releases on the emulator and on a v20.2.4 cluster. So the compare stands, and the
     simpler fix does not.
  2. The compare costs one index read, sent beside the removal's head op, once its prepare has landed; the
     completion waits for both. Every step added between the prepare and the log's trim lets another replay
     carry the same removal out on a null write that landed since. Read after the head op, the entry cost such
     writes three times as often as main; read before it, a radosgw replay beside a delete still took 668 of
     4,000 against main's 557.
  3. That second taking is on main too, from a replay that read the log before the first one trimmed it. A replay
     that sees the signs of it now waits up to three backoffs for the removal to leave the log.
  4. Behaviour 2 holds as well where no DEL is pending and the entry is gone or does not exist: a prepare
     there is the placeholder that made the write answer NoSuchKey (Behaviour 3). What is left of that is V46's:
     a radosgw replay sends one at once, and one of rgw-go's once its backoffs have run out over data whose entry
     is gone.
  5. A replay keeps null data that replaced data it saw after it had read the removal in the log, in whichever
     round or pass it meets it: the removal was logged before that data was written.
  6. Behaviours 1 and 3 hold for a key that has a named version. For one whose only version is the null one the
     replays go on to clear the key's OLH, and a write can end unlisted, or answer NoSuchKey, by that clear: V49's.
- **s3-tests (PP-19):** none: the race needs steps held apart.
- **Exclusions and registry:** the #80894 entry's rgw-go line; a radosgw replay's completion compares nothing and
  can still take the entry, stated in `docs/differences.md`.
- **PR:** one. **Brief:** about 25 lines.

### Task V46: a null write whose version a delete took can be listed, current, over no data

V43's schedules found it and V43's review confirmed it, on main (35cd8193531) and on V43 alike, on both
releases, against the emulator. Schedules run on a real Squid cluster on 2026-12-23 reached the same end state on main
(8ec65314af8) by another order, below.

- **Layer:** driver. **Cluster:** both releases.
- **Files:** `internal/driver/put_versioned.go` (`linkNull`), `internal/driver/olh.go` (`setOLH`'s compares,
  `versionTaken`), `internal/driver/put_null_link_test.go`; `docs/differences.md`.
- **Security boundary:** yes, the request path. Adversarial review applies (PP-14).
- **Why:**
  - **The schedule.** A null write W has its data on the head and its index entry completed. A replay takes
    that data and the entry. W reads the entry, finds none, and links with no compare, expecting the class's
    ENOENT, which `versionTaken` turns into success. Before that link lands, a replay that still holds the
    removal in the log it read prepares a DEL over the head without data, and the class writes a placeholder
    entry for it. W's link lands on the placeholder, and the DEL's completion removes it.
  - **Who sends the late DEL:** before V45, a second reader's replay of the same removal, a lifecycle pass's
    among them when its read of the head found the data (arm W+D+Q+G, seed 960), or one DELETE of `null` whose
    log holds two null removals, an earlier stopped delete's and its own (arm W+N, about 2 schedules in 100).
    Since V45 a replay of rgw-go's sends no prepare over data it finds gone, and over an entry that is gone only
    once its backoffs have run out. What still reaches the state is a radosgw replay (arms GRW and GGRW of
    `v45adv_a_test.go`), and in one schedule of 5,000 a DELETE of `null` that read the head before a GET's
    replay took the data and the entry (arm oGNW, seed 91003962). V49's review met it again with a judge of its own:
    4 of 8,000 schedules of null PUTs beside GETs and a radosgw's replay, and 2 of 8,000 beside DELETEs of `null` and
    that replay (seeds 1001502 and 1001764). Seed 1001764 lists nothing on main; 1001502 ends listed over no data on
    main and on V49.
  - **A second order, with no radosgw.** W lands its head. One replay of the logged removal takes that data and
    completes. A second replay's completion of the same removal lands too, for data already gone. W's own ADD
    completion lands last and makes the entry again. `linkNull` then finds an entry that exists and is W's, and
    links it. Nine of 12,000 schedules on real Ceph ended so. Two of them held only three GETs and a PutObject,
    and the other seven a DELETE of `null` as well. `linkTransition`'s comment names the same order for a
    transition (`internal/driver/put_versioned.go:588-602`), which reads the head again before it links.
  - **A third order, on the emulator, once V49 is in.** One replay of the logged removal takes the old data and its
    completion ends the removal. W, prepared before that, has its head down, and its own ADD completion lands last and
    makes the entry again. The same replay's clear then removes the OLH head, which holds W's data by now. Its index
    clear is refused, because W's entry is behind the version marker (V49). W reads its entry, which exists and is its
    own, finds no head, makes an empty one with its init, and links. Arm oGGGW of V45's family, three GETs and a
    PutObject over a null version alone, seed 5089: 133 of 1,000 runs on V49's branch, on both releases alike, and none
    of 40 on main. On main the clear takes the OLH entry and the marker, so
    W's link finds nothing: W's data went with the head there too, in 3 runs of the 40, and its entry stayed unlisted.
  - **A fourth order, by a spec alone, once V49 is in.** V49's clear moves W's entry from behind the version marker to
    the plain key after `dataEntry` has read that key and before it reads the null data key. Another writer's link, of
    a named version or of a plain DELETE's marker, puts the entry back behind a marker before the plain key is read
    again. W reads a marker twice and no entry, and links as in the first order. None of the 64,000 schedules of
    V49's review is known to reach it.
  - **The end state:** W answers 200. The null version is listed, current, and a GET of the key answers 200
    with size 0. Later passes leave it: it is listed, so nothing records it. The next null write or delete of
    the key replaces it.
  - No acknowledged write is lost to anything but a delete. What is wrong is the listing and the GET.
- **Decision:** three changes, none enough alone.
  - The link of a write that read its entry as gone compares that entry as absent, in the link's own op: an
    empty value, which the OSD gives a missing key (`writeDamaged` compares one so). The key compared is the
    one the read ended at: the plain key, or, where that holds the version marker, the null data key behind
    it. A plain key compared as absent also refuses a marker written since. Behind a marker the link compares the
    marker as read too: V49's clear moves an entry prepared there since to the plain key, where the class would find
    it and a compare of the null data key alone would pass. It costs no read and no write.
  - The refused round reads the placeholder and gives way to it at once, with no wait, and `versionTaken`
    answers false today because an entry is there: W would answer 503 for a version a delete took. W keeps
    its 200, since both were acknowledged and the delete came after. So `versionTaken` accepts the placeholder
    as it accepts no entry.
  - A write whose entry exists and is its own links it only over a head that still holds null data, as a transition
    does. Where the head holds none, it links nothing, removes the entry its completion made if it is still that one
    (`dropHeadless`), and keeps its 200, the delete having come after it. The head has to be read after W's
    completion has landed: a removal that takes the data later changes the entry too, and the link's compare
    refuses that. A clear that removes the whole head is the exception, since it changes no entry. So the head is
    judged in every attempt of `setOLH`, the link is held to the head judged, and an init that finds no head makes
    none for such a write. Once W's pending attr is on the head beside its data, the clear's removal is refused.
    Neither change above covers these two orders, since the entry is neither gone nor a placeholder.
  - **What that needs to be safe.** A placeholder says less than no entry does: a prepare writes one for any
    op, over data as well as over none. So behind a placeholder the head decides, read after the entry, and
    only a head that holds no null data counts as taken. A write tag that is not W's is not enough there: a
    fence and an attribute write both move the tag over W's own data, and a later null write whose ADD is
    pending leaves a placeholder over its own; those keep the 503. A null delete marker's entry, which the
    class writes as not existing too, is told apart by its flag, as `linkEntry` does. A head that cannot be
    read proves nothing.
  - Rejected: relying on V45, whose replays send no removal once they find the data gone, whether or not a DEL is
    pending: radosgw's replay beside them still sends it, and so does one of rgw-go's that read the head before
    the data went. Rejected: 503 for W, which has the client send again a write that a later delete had removed.
- **Behaviour:**
  1. No schedule of rgw-go's null writes, deletes and replays, a radosgw's replay among them, leaves the null
     version listed over a head without null data.
  2. W, its version taken, answers 200 with nothing linked and nothing recorded, whether its entry is gone, a
     placeholder, or its own over a head without null data, and its pending attr is canceled.
  3. An entry gone while the head still holds the write keeps its answer, 404 NoSuchKey. A placeholder over a
     head with null data keeps its 503.
  4. A null write that nothing races sends the same writes as before, and at most one more read, of its head. Where
     the entry as read can already tell that nothing took the data, that read is not sent; the implementer says
     which it is, with the op counts.
- **Seams:** the olhLink given to `setOLH` can name an entry compared as absent, by its key.
- **Specs:** on both releases: a radosgw replay's prepare over the dataless head just before W's link, its ops
  sent by hand, on a plain key and on one with a version marker, and the same from a DELETE of `null` whose
  backoffs have run out; the second order, two replays completing the removal before W's own completion lands, its
  steps held on a real cluster; all fail on main. A placeholder over a head whose tag a fence moved, and over a
  later null write's data: 503. A prepare behind the marker and then a clear that moves it, both between W's last read
  and its link; V49's specs of a clear that moves the entry under W's reads, whose 503 becomes the 200 of behaviour 2.
  The fourth order, with the other writer's link a named version's and a plain DELETE's: the null version is not listed
  over no data, and the marker stands.
  `make check-schedules` with no known-defect line for V46, 12,000 schedules a family that holds null PUTs, GETs and
  DELETEs of `null`, a radosgw's replay among them;
  the third order with its steps held on a real cluster, the clear's head removal let go after W's completion and
  before W's init; three GETs beside a PutObject on a real cluster, 12,000 schedules, with none either.
- **s3-tests (PP-19):** none: the race needs steps held apart.
- **Exclusions and registry:** `docs/differences.md`: the paragraph "One schedule can still end
  listed over no data" goes. radosgw's own link and removal still reach the state, as that entry says.
- **PR:** one. **Brief:** about 30 lines.

### Task V47: a copy of a short object onto itself lands old bytes over a newer write

V44's author found it for a source in another storage class; its review found that every object without
a tail is copied so, and ran both on main (88a00c53a9d) on the emulator.

- **Layer:** driver. **Cluster:** no.
- **Files:** `internal/driver/copy.go` (`CopyObject`, `copyData`), `internal/driver/copy_test.go`,
  `internal/driver/schedule_families_integration_test.go`; `docs/differences.md`, `docs/ceph-upstream-bugs.md`.
- **Security boundary:** yes, the request path. Adversarial review applies (PP-14).
- **Why:**
  - A copy of a key onto itself with `x-amz-metadata-directive: REPLACE` is how a client changes an object's
    metadata. One that shares its tails writes its head only over the head it read (`shareTails`, `expect`).
    One that streams its data passes no `expect`: an object with no tail, so any object that fits its head,
    4 MiB by default, one whose tails lie under another storage class or pool, and one whose head is larger
    than a chunk.
  - A PutObject that begins and ends while such a copy runs answers 200, and the copy then writes the old
    bytes over it and answers 200. A DeleteObject there answers 204, and the copy brings the object back.
    With tails shared, the same two schedules answer 409 and 404 and keep the newer state.
  - No race of single ops is needed: the window is the whole copy, from its read of the source to its head write.
  - radosgw guards neither form on the head it read; for a copy that shares tails that is in the registry
    already, and for one that streams it is by reading.
- **Decision:** a copy onto itself that streams is held to the head it read, as one that shares its tails is.
  Reason: which of the two a copy takes follows from the object's size and class, which the client does not see.
  Rejected: trying again from a fresh read, since the request named the source as it read it, and its
  copy-source conditions were judged on that.
- **Behaviour:**
  1. A copy onto itself whose head was replaced since it was read answers 409 ConcurrentModification, one whose
     head is gone 404 NoSuchKey; neither writes a head, and the tails it stored are freed. One whose head write's
     outcome is unknown keeps them.
  2. One whose head only an attribute write or a fence changed answers as the form that shares tails does.
  3. It costs no more ops than now: `expect` spares the exclusive create and the second head read.
  4. It takes the request's own default retention, which a transition, the other user of `expect` with streamed
     data, does not (`keepLock`).
  5. "Onto itself" is judged as `shareTails` judges it, on the version the source's OLH was followed to. A copy
     of a named current version to the null version of its key is no such copy.
- **Seams:** none new; `streamWrite.expect` exists.
- **Specs:** on both releases and the three bucket kinds: a PUT and a DELETE during the copy, for a short object,
  one in another storage class, and one that shares tails; an attribute write there; the ops of an undisturbed
  copy. The schedule spec of V44 then judges a streamed copy onto itself as a rewrite, not as a write of data.
- **s3-tests (PP-19):** none: the race needs steps held apart.
- **Exclusions and registry:** `docs/differences.md`, "A copy onto itself is guarded on the head it read", says
  which copies stream; radosgw's form joins the registry entry on its copy onto itself.
- **PR:** one. **Brief:** about 20 lines.

### Task V48: a completion that loses to another write leaves its parts behind

Known since phase 1 (`docs/ceph-upstream-bugs.md`, "A CompleteMultipartUpload that loses its head write's race
leaks its parts"), on main, and left open by V44. No task carried it.

- **Layer:** driver. **Cluster:** yes, both releases.
- **Files:** `internal/driver/mp_complete.go` (`completeLocked`, `retireUpload`), `internal/driver/mp_complete_test.go`,
  `internal/driver/lost_overwrite_test.go`; `docs/ceph-upstream-bugs.md`, `docs/differences.md`.
- **Security boundary:** yes: it queues stored data for removal. Adversarial review applies (PP-14).
- **Why:** a completion whose head write another write's data refuses answers 200, and its upload is retired with
  the parts' index entries. No head, upload, index entry or GC entry then names the parts, so a client that races
  writes of a key against completions fills the pool with bytes no quota counts. The parts are kept on purpose:
  the write that won may be another completion of the same upload, whose head names them.
- **Decision:** the completion queues its parts for the GC when the head it lost to, as `writeMeta` read it after
  the refusal, does not name them, and keeps them when it does. Reason: V44 reads that head and already tells the
  two apart (`completedUpload`), so no op is added. A head that shares the parts by a copy holds references of its
  own, which the GC respects. Rejected: queuing them always, which destroys the other completion's object.
- **Behaviour:**
  1. After a completion that lost to other data, no data object is left that nothing names.
  2. One that lost to another completion of its upload queues nothing that completion's head names, and one that
     lost to a head it could not read or judge queues nothing. A completion whose head read fails after a refusal
     answers that its outcome is unknown (V44) and keeps its upload's record and parts, as after a timeout.
  3. A completion lost on `If-None-Match: *` or on a condition naming an ETag keeps its upload and its parts.
  4. The parts are queued only while the completion still holds the upload's lock.
- **Seams:** `headResult` says whether the head that won names the write's data.
- **Specs:** on a cluster of each release: a PUT, a copy and another upload's completion there; another completion of the same
  upload there; a copy of the winner's object. `make check-schedules` drops its
  known-defect line for V48 (`internal/driver/schedule_known_integration_test.go`).
- **s3-tests (PP-19):** none: the race needs steps held apart.
- **Exclusions and registry:** the registry entry's rgw-go line; a new difference.
- It changes the text V43 gave `completeLocked`. Without WP-57 `completedUpload` does not know a radosgw's head, and
  this task would free the parts of a live object. WP-59 lets a second completion of an upload link or remove what the
  first wrote, and so changes which parts a lost completion may free. **PR:** one. **Brief:** about 20 lines.

### Task V49: an acknowledged null write is in no listing when a delete of the null version clears the key's OLH

V44's author found it and V44's review reproduced it on main (88a00c53a9d), on V44 and on V44 merged with V43
(5602ded65d6), on both releases, on the emulator. It is not V45 (two replays of one removal), nor V46 (a version
listed over no data).

- **Layer:** driver. **Cluster:** no; one run on a disposable cluster would confirm the class's side.
- **Files:** `internal/driver/olh_head.go` (`clearOLHHead`), `internal/driver/olh_index.go` (its clear),
  `internal/driver/headwrite.go` (`completePlain`, `meetsStrandedOLH`), specs; `docs/differences.md`,
  `docs/ceph-upstream-bugs.md`.
- **Security boundary:** yes, the request path. Adversarial review applies (PP-14).
- **Why:**
  - **The schedule,** on a suspended bucket whose key is a plain object. A PutObject prepares its ADD on the plain
    entry. A DELETE of `versionId=null` unlinks: the class turns the plain entry, the ADD with it, into the null
    version's own behind a version marker. The delete removes the head. The PutObject's head write creates the head
    anew, a plain object without OLH attrs, so it links nothing; its completion lands on the entry behind the marker,
    and it answers 200. The delete then clears the key's OLH from the index, the marker with it
    (`bucket_clear_olh`), and nothing names the entry any more.
  - **The end state:** the PutObject answered 200 and a GET serves its data, but no listing shows the key, so
    lifecycle, a bucket delete's emptiness check and a client that lists all miss it.
  - **The same clear reaches a key whose only version is the null one,** with an OLH from the start. A stopped
    delete's logged removal is replayed by two GETs beside a PutObject: a replay finds the null data gone, unlinks
    the OLH and clears it (`bucket_clear_olh`) while the PutObject's ADD is pending. The write is acknowledged and
    its data stored, in no listing. V45's review found it on main and V45's schedules measure it (arms oGGW, oGGGW
    and oGNW of `v45adv_a_test.go`).
  - **Two more results of that clear,** both on main too. A PutObject whose prepared entry the clear took is
    refused by its own index completion, at times with its data stored and unlisted (arm oGNW, before WP-44: 22 of
    5,000 schedules on main, 12 on V45). It answered 400 InvalidArgument, and 503 SlowDown since WP-44.
    And a DELETE of `null` answers 204 and removes nothing: a GET's replay removes the OLH head, a PutObject
    completes as a plain write, the DELETE logs its unlink, and the replay's `bucket_clear_olh` then drops that
    log, so the DELETE finds nothing to replay (V45's review: 1 of 5,000 with one GET on V45, 1 of 5,000 with two
    on main).
  - **How often:** in random schedules of two to five requests, 21 of 4,000 on main and 8 of 4,000 on V44, all of
    this kind of key. V44 mends the form in which the write's own attempt is refused (`indexOp.renew`); here nothing
    is refused.
  - radosgw's delete sends the same ops in the same order; by reading, not reproduced.
- **Decision:** the clear carries the guard. Its op also compares that no null data entry is behind the marker, which
  costs no op, and when it is refused one op compares the plain, OLH and null data entries as read, clears the OLH and
  puts the null data entry back at the plain key. Reason: it costs the common write and delete nothing, and both
  releases' classes allow it. A refused clear leaves the OLH's log standing for a few ops more, in which another
  replay can read the removal just carried out and take the write's data for the removal's, so a replay now leaves
  null data on a head that no longer carries the OLH the log is of. Rejected: leaving the marker when the entry changed, as an entry behind a marker is in a
  namespace no listing reads whether the marker stands or not; a check on every write, not needed.
- **Behaviour:**
  1. No schedule of rgw-go's null writes, deletes of `null` and GETs leaves stored null data in no listing, whatever
     the key was before.
  2. A PutObject that lands during the delete is listed once both have answered, and the delete answers 204.
  3. An OLH entry a delete leaves standing is cleared by the key's next delete, and blocks no bucket delete.
  4. The op counts of a write and of a delete that nothing races are unchanged.
  5. A PutObject beside the clear that is refused leaves no data unlisted, and a DELETE of `null` begun after the
     PutObject answered leaves neither its data nor its listing.
- **Seams:** none new.
- **Specs:** on both releases: the schedule above for PutObject, CopyObject and CompleteMultipartUpload, the clear held
  back; the same with a GET doing the clear; the same on a key whose only version is the null one, with V45's arms
  oGGW, oGGGW and oGNW at 6000 seeds with nothing unlisted. V44's random schedule, whose oracle skips the index of a versioned key
  that was deleted (`cleared`), judges it from then on: 6000 seeds with nothing unlisted.
- **s3-tests (PP-19):** none: the race needs steps held apart.
- **Exclusions and registry:** a registry entry for radosgw's form; `docs/differences.md` says what rgw-go does.
- V45 changes the removal's completion just before this clear. **PR:** one. **Brief:** about 25 lines.

### Task V50: a head write the OSD runs twice frees or loses tails once the key has moved on

V47's review reproduced it on main (34370777bf1) and on V47, on both releases, on the emulator.
On a real Squid OSD (main at 8ec65314af8, 2026-12-23), with the head write sent twice beside a DeleteObject, 34 of
3,619 schedules left the head in place on tails queued for the GC, and in 21 of those both requests had answered
success. With the write sent once, none of 4,133 did.

- **Layer:** driver. **Cluster:** both releases.
- **Files:** `internal/driver/stripe.go` (`tailWriter.discard`), `internal/driver/headwrite.go` (`writeMeta`),
  specs; `docs/differences.md`, `docs/ceph-upstream-bugs.md`.
- **Security boundary:** yes, the request path. Adversarial review applies (PP-14).
- **Why:** an OSD that lost the reply of a head write it ran can run it again, and the head the first run wrote
  refuses the second. V44 and V47 read the head after a refusal and keep the tails when it is the write's own.
  When another request changed the key between the two runs, the head is no longer the write's own:
  - *Copied away, then overwritten:* another key shares the tails by reference. The write removes them outright
    (`tailWriter.discard`), and the other key's object is unreadable. PutObject, which answers 200, a copy that
    streams and a lifecycle transition.
  - *Deleted:* a PutObject, a CompleteMultipartUpload or a copy from another key, streamed or sharing its tails,
    reads that the key is gone, writes its head again and answers 200, on tails the delete has queued for the GC.
    The object breaks when the GC runs; for a copy that shares its tails, what the delete queued is the copy's
    reference. Both releases and all three bucket kinds. A copy onto itself and a transition are refused.
  - radosgw's `~RadosWriter` also removes tails outright, by reading.
- **How often:** the OSD must have forgotten the op's request id, so very rarely. The result is lost data.
- **Drawn on a cluster:** `sentTwice` in `internal/driver/schedule_twice_integration_test.go`, for each of the
  five writers. Its faults are excused by V50's line in `knownDefects`
  (`internal/driver/schedule_known_integration_test.go`), which this task takes out. It then has the self-test "finds a head
  in place whose tails a delete queued" find something else to show the check with.
- **Behaviour:**
  1. A write that frees its tails drops its own reference (`refcount.Put`, implicit, under its tail tag), as the GC
     does, so tails another key references stay.
  2. A write never lands a head on tails it may have landed before and lost. The first step chooses: take a
     reference under a new tail tag before the head is written again, or answer 408 when the key is gone and the
     write has tails.
  3. The op counts of a write that nothing refuses are unchanged.
- **Seams:** none new.
- **Specs:** the head write run twice with, between the runs, a copy to another key and an overwrite, and a delete;
  PutObject, CopyObject, CompleteMultipartUpload and a transition, on both releases, the GC run at the end.
- **s3-tests (PP-19):** none: it needs a lost reply.
- **Exclusions and registry:** a registry entry for radosgw's form.
- It extends V47's read of a refused head. **PR:** one. **Brief:** about 25 lines.

### Task V51: a copy whose source names `versionId=null` lands old bytes over a newer write

V47's review reproduced it on main (34370777bf1) and on V47, on both releases, on the emulator.

- **Layer:** driver, and op for the rounds. **Cluster:** yes, both releases.
- **Files:** `internal/driver/copy.go` (`ontoItself`), `internal/driver/self_copy_test.go`,
  `internal/driver/copy_test.go`; `internal/op/copyobject.go`, `internal/op/errors.go`,
  `internal/op/copyitself_integration_test.go`; `docs/differences.md`, `docs/ceph-upstream-bugs.md`.
- **Security boundary:** yes, the request path. Adversarial review applies (PP-14).
- **Why:** `ontoItself` compares the instances as text, so a source `null` and a destination without an instance
  differ, though both are the same head. The copy is written as any overwrite. A PUT answered 200 or a DELETE
  answered 204 while the copy ran is undone, in every form and every bucket kind but an enabled one, whose copy
  makes a version of its own.
- **Decision:** `ontoItself` takes the source instance `null` as none when the destination has none. The S3 handler's
  check on a copy onto itself without REPLACE stays as it is, since it reads the request's spelling, as radosgw does.
- **Tried:** the one-line change, on both releases: no loss in the three forms and three kinds, undisturbed copies work.
- **Behaviour:** the copy is guarded, shares its tails without references and answers exactly as one whose
  source has no `versionId`. A named version copied over the null version stays an overwrite.
- **Ceph's fix, whole:** Ceph has merged its guard for a copy onto itself
  ([ceph/ceph#72101](https://github.com/ceph/ceph/pull/72101), 2026-12-09). rgw-go had the guard and not what follows a
  refusal: there the copy starts again from the source as it is now, conditions included, twice at most, and then
  answers 500 InternalError. rgw-go answered 409 at the first refusal, an attribute write's included. This task copies
  again as Ceph does, for every copy onto itself: each round judges the request's copy-source conditions on the object
  it reads, a source that is gone answers 404, and the tails a streamed round wrote are freed before the next. It is a
  commit of its own, since it changes the answer of every such copy. Each round starts from the request's own attributes and takes
  the rest, the tags among them, from the head it read, so tags set meanwhile are kept when the request does not
  replace them. Ceph's rounds can put the first round's tags back, which
  [ceph/ceph#75156](https://github.com/ceph/ceph/pull/75156), open on 2026-12-25, mends. On a suspended bucket whose
  current version has an instance, `ontoItself` stays false, so such a copy is not guarded; Ceph's answers 500 there.
- **Judged again:** a later round may read another client's object, so it is made as a request sent then would be: the
  requester's permissions, the quota, the block of public ACLs and the encryption are judged on the source and on the
  bucket's stored record, read again after the head. 409 remains for a bucket whose versioning or object lock was set
  meanwhile, or that is another one under the name; a null version locked meanwhile answers 403.
- **Seams:** `op.ErrCopySourceChanged`, which the store marks its refusal with and the op begins again on.
- **Specs:** V47's, with the source named `null`; its spec "is none from a source that names the null version" and
  copy_test.go's "takes references for a source naming the null version" turn round. For the rounds: a tag write and
  a PUT before the first round, before two and before three; `x-amz-copy-source-if-match` whose ETag a PUT replaced: 412.
- **s3-tests (PP-19):** a copy onto itself with `?versionId=null` and REPLACE keeps data and sets metadata, on an
  unversioned and a suspended bucket.
- **Exclusions and registry:** the last bullet of "A copy onto itself is guarded on the head it read", and the one on the 409; the registry
  entry on radosgw's copy onto itself gains the form.
- **PR:** one, a commit for each part. **Brief:** about 15 lines.

### Task V52: a read that overlaps a delete finds an empty object where the null version was

**With C19** (the owner, 2026-12-25), in one pull request. Commits: V52's read, then C19's schedule as specs, with
a fix of its own if V52 does not end it. Each keeps its own specs and deliberate breaks. One that review stops
leaves the branch and becomes a task of its own before the merge. Joined, beyond the specs of each: C19's question
about a null PUT's own replay is answered.

V47's review found it with a random schedule on main (34370777bf1) and on V47, on the emulator.

- **Layer:** driver. **Cluster:** yes, both releases.
- **Files:** `internal/driver/stat.go` (`followHead`), specs; `docs/differences.md`, `docs/ceph-upstream-bugs.md`.
- **Security boundary:** yes, the request path. Adversarial review applies (PP-14).
- **Why:** on a suspended bucket, a read of a key whose current version is null can overlap a DELETE so that the head
  it returns holds only OLH attrs: `followHead` answers the head itself for a target that is the null version, whether
  it holds that version's data or not. So `Exists` is true, with no ETag, no ACL and size 0. A copy of the key onto
  itself then answers 200 and stores that, and the deleted key is current again as an empty object without an ETag.
  By reading, a GET in the same window answers 200 with no body.
- **Seen:** seed 3331 of the review's schedule, a DELETE of the key, on main and V47; seed 2472 on V47.
- **Seen on a cluster too,** of each release, in T-12's schedules and then step by step in the driver (2026-12-23): a
  DELETE of `null` took the data of a PUT whose link was still to come, and succeeded. The PUT's pending attr keeps the
  OLH head.
  - The read of a GET succeeds, with size 0 and no ETag.
  - A PutObjectTagging succeeds. Its index completion makes the entry exist again, so the PUT's link lands, and the key
    ends listed as current over no data.
  - After a PutObjectTagging like that, a lifecycle transition wrote an empty object on the head, in no listing, and
    answered that there is no such key (seed 1165 of the family with a transition and tags).
  - A PutObjectTagging that read the head between the removal and the clear of a DELETE, and writes after the clear, makes
    a new head of attributes alone: it compares a write tag only where its read found one (`SetObjectAttrs`,
    `internal/driver/attrs.go`). Both answer success, and the key stays listed over no data (seed 549 of the family of
    overwrites on a suspended bucket).
- **C19 is the same state, by reading:** a DELETE of `null` inside a transition's replay leaves the OLH head naming the
  null version, no data and no pending attr, and the log untrimmed. Nothing replays that log, as a read does so only for
  a pending attr. So the second follow below replays the log whether or not an attr is pending, which clears the key or
  names the version below. First step: run C19's schedule on a cluster with that follow.
- **Behaviour:** a followed OLH head whose target is the null version, and which holds none of its data, is not an
  object: the read follows the OLH again, within its bound, and answers what is current, or NoSuchKey. No read answers
  an object without an ETag because a delete was under way. The read that begins an attribute write or a transition is
  such a read: PutObjectTagging, PutObjectAcl and the object lock writes answer 404 there, and a transition writes
  nothing.
- **Care:** a very old object may lack an ETag, which is all `holdsNullData` tests. The test here is that an OLH head
  has neither an ETag nor a manifest, as the OLH's clear judges it (`internal/driver/olh.go`).
- **Tried** in a scratch tree, on clusters of both releases: `followHead` answering a missing object for such a head. The
  GET, the PutObjectTagging and the transition above then answer that there is no such key, and nothing is left.
- **Seams:** none new.
- **Specs:** on a cluster of each release with T-12's wrapper, the schedule of seed 3331, step by step, for GET, HEAD and
  CopyObject; the order above, for the same three, for each attribute write and for a transition, the PUT's link let go
  at the end: nothing listed, no data, no head. C19's schedule, the DELETE before and after each op of the replay: the
  key absent, or the version below current, and the log empty after one read. With a newer named version in the key: each acts on that one.
- **s3-tests (PP-19):** none: it needs steps held apart.
- **Exclusions and registry:** check radosgw's `get_obj_state` at both tags; an entry if it does the same.
- **PR:** one. **Brief:** about 20 lines.

### Task V53: a listing's late repair lists a key a delete has removed

F53's spec of a purge that meets a PUT found it, in 3 of 64 runs on the emulator. The defect is radosgw's too
(`docs/ceph-upstream-bugs.md`, "radosgw's listing repair of a key's plain entry lands after a delete and overwrites the
version marker").

- **Layer:** driver. **Cluster:** no.
- **Files:** `internal/driver/list.go` (`checkDiskState`, `suggest`), `internal/driver/list_versions_test.go`,
  `internal/driver/purge_finish_test.go`, `internal/driver/delete_versioned.go`, `internal/driver/delete_null.go`;
  `docs/differences.md`, `docs/ceph-upstream-bugs.md`.
- **Security boundary:** yes, the request path. Adversarial review applies (PP-14).
- **Why:** on a suspended bucket, a listing that meets a new key's PUT sends an update of the key's plain entry in the
  background, for up to 30 seconds. A delete of the null version puts the version marker in that entry's place, and the
  class writes the late update over it. The key is listed with no data, and the bucket does not count as empty. A purge
  does both itself: it deletes what it has just listed.
- **The class:** [ceph/ceph#72554](https://github.com/ceph/ceph/pull/72554), open on 2026-12-22, refuses a suggestion
  over a marker. It mends both sides on an OSD that has it. This task is for the OSDs that do not: both floors, and
  every release until the fix is in it.
- **Decision, the side that sends:** on a bucket whose flags carry `BUCKET_VERSIONED`, the write that carries a plain
  entry's suggestion also compares the entry's stored value (`WriteOp.OmapCmp`), so one that comes late is refused. The
  value is read before the head is, and must decode to the entry the listing got; otherwise nothing is sent. A compare
  that fails refuses the shard's whole write, so the values are read again and the write is sent once more without the
  entries that changed. Those are dropped, as a failed write is now, and the next listing makes its own. Rejected:
  - sending none for such an entry: a dead gateway's pending op would then stay, and each listing read the head again;
  - waiting for the suggestions before the listing answers, or before a purge deletes: the first makes every listing
    pay, and the second leaves a client's listing and delete as they are.
  On a bucket never versioned it compares that the key has no OLH entry instead. Only a radosgw write naming a
  `versionId` gives a key there a version marker, which the class writes and clears together with the OLH entry, so the
  compare needs no read.
- **Decision, the side that deletes:** no check after the delete. radosgw's gateways send the same update without a
  compare, it can land after any check, and the check costs each delete a read. Instead the entry goes when it is next
  met: a DELETE of the null version and a purge that find a plain entry which exists, has no pending op and has no head
  remove it and its count in the stats. On a bucket never versioned V42's removal of the null version does it, and puts
  the version marker back whenever it finds the key's OLH entry without one.
- **Known already:** F53's review put such an entry by hand over the marker that a DELETE without a version leaves on a
  suspended bucket. Every purge then answers ConcurrentModification and the bucket stays, three purges of three, on both
  releases, on main (e86b8d21eb0) and on F53 alike: the unlink of the null version is refused in each of its 100
  attempts. So the second decision needs code. The probe is
  `/home/jhoblitt/tmp-claude-personal/rgw-go-gate/f53-review/zz_m4_test.go.txt`.
- **Step 1, before any code:** the rest of it: what a GET, a PUT and a DELETE with and without a version make of the
  entry over that marker, and all four and a purge over the marker a DELETE of `null` leaves, held between its unlink and
  its clear of the key's OLH, and once the OLH is cleared.
- **Behaviour:**
  1. No suggestion of rgw-go's changes a plain entry that is not the one it was made from, on such a bucket. On one never
     versioned, none changes the entry of a key that has got versions since.
  2. An entry a dead gateway left pending is still repaired by a listing once the tag timeout is over.
  3. A key listed without data, whoever's suggestion listed it, is gone after one DELETE of its null version or one
     purge, and the bucket's stats are then what they were before the suggestion. A PUT under way is not taken for one,
     and one that read the key before the DELETE is listed once it answers. This holds while no PUT and no DELETE
     without a version has met the entry (V55), the key's head holds no newer null data (V56), and the update landed
     after the delete's own removal of the entry (V57). On v20 a shard whose reshard logs its writes answers SlowDown,
     with nothing changed.
  4. One entry that changed does not hold back the repair of the others on its shard.
  5. The op counts of a listing with nothing to repair, of every listing of a bucket never versioned, and of a delete
     whose head is there are unchanged.
- **What stays open, for `docs/differences.md`:** a suggestion of radosgw's still lists the key until behaviour 3 meets
  it.
- **Seams:** none new.
- **Specs:** on both releases:
  - a suggestion held until the null version's delete has answered, then let go: nothing is listed and the marker is
    whole. The same with a DELETE without a version, and with a removal suggested before the head was written;
  - the same with a plain `dir_suggest_changes` as radosgw sends it, then a DELETE, and then a purge. The purge over the
    marker of a DELETE without a version is the review's case, and removes the bucket;
  - on a bucket never versioned, both sides against V42's removal of the null version: a suggestion let go after a write
    naming a `versionId` and after a DELETE; radosgw's update over the marker, then a DELETE stopped at any of its
    writes, and one that a PUT meets at any of its own;
  - F53's case, which its PR took out: `"a new key on a suspended bucket": {suspended: true}` in the table of
    `purge_finish_test.go`, in place of the comment that says why it is not there. Its two specs count no refused purge
    for this case, since a purge deletes a key it lists. A loop of 100 runs of each passes.
  - **Breaks that must fail a spec:** no compare; the value read after the head; the refused shard not sent again without
    the changed entry; an entry with a pending op taken for one without data.
- **s3-tests (PP-19):** none: the race needs steps held apart.
- **Exclusions and registry:** a difference for the compare and one for the removal; the registry entry's rgw-go line.
- It changes F53's purge and its specs. **PR:** one. **Brief:** about 30 lines.

### Task V54: an acknowledged write is listed as the one before it when its key's completions change places

V44's spec of 50 writers of one key met it on main (e86b8d21eb0), in 3 to 5% of its runs, and it was then forced step
by step on both releases, on the emulator, and with real requests on a Squid and a Tentacle cluster.

- **Layer:** driver. **Cluster:** its integration spec.
- **Files:** `internal/driver/completion.go` (`submit`, the retry queue), `internal/driver/completion_test.go`,
  `internal/driver/completion_order_integration_test.go`, `internal/driver/lost_overwrite_test.go`;
  `docs/cgo-limitations.md`, `docs/ceph-upstream-bugs.md`, `docs/differences.md`.
- **Security boundary:** yes, the request path. Adversarial review applies (PP-14).
- **Why:**
  - **The schedule.** PUT A answers 200, its index completion still in flight. PUT C starts; PUT B runs whole, answers
    200 and completes. C is refused by B's head, answers 200 and cancels, and the class writes the cancel's version,
    -1:0, on the entry (tracker #80894). A's completion lands last and is applied over B's.
  - **The end state:** a listing shows A's ETag, size and mtime, and the bucket's stats count A's size, until the key's
    next change. Nothing is pending, so no listing repairs it. A read follows the head.
  - A radosgw cannot do this to writes one gateway answered in turn: librados applies one client's operations to an
    object in the order they were sent. rgw-go sends each completion from a goroutine of its own, in no order
    (`docs/cgo-limitations.md`, "Bucket index completions to one shard can land out of order").
- **Decision:** the completion manager remembers the newest completion of an index entry: the bucket, the name and the
  version instance. Not of the wait set `awaitSent` has (`waitKey`), as this text first had it: versions of an object,
  and an upload's parts, have nothing to do with one another there. Rejected: comparing the entry before each completion,
  which costs every write an index read; and leaving it to the class, whose fix (ceph/ceph#72097) is in neither release.
- **The rule.** Every completion, one the class skips included, leaves its own version on the entry. So one that is
  older than the entry's newest as it leaves, as the class compares pool and epoch, goes as a cancel, and a cancel goes
  one epoch below the newest, or at -1:0 when none is remembered. No write has a version between the two: before the
  newest, the cancel keeps it from nothing, and after it, nothing older applies. The newest is remembered for a second
  after the entry's last completion has answered, which outlasts the lag of a completion behind its head write. In that
  lag a multipart completion asks for its lock again (WP-45), before it queues a tail or completes its entry, so the
  rule judges it after that check.
- **No completion waits for another.** Every form in which one did had an end that main does not have. A DEL held back
  lands behind another gateway's newer write, and removes its entry if a cancel has lowered the entry's version: the
  object is stored, and neither listed nor counted. DELETEs that find a key gone make this common, as each completes at
  the placement group's latest version. Four DELETEs of a key through one gateway and a PUT through another, on
  disposable clusters without a hook (2026-12-23), left so many of the PUTs' objects unlisted. Tentacle's OSD had its
  disk in memory:

  | Rule | Squid | Tentacle |
  |---|---|---|
  | none (main) | 4 of 42400 | 189 of 39926 |
  | one completion as itself at a time, the others at once as cancels below it | 85 of 9398 | 125 of 4928 |
  | the same, a cancel behind it once it has answered, at its version | 58 of 6400 | not run |
  | newer ones at once, cancels once the newest has answered | 1 of 6000 | not run |
  | this one | 10 of 42000 | 190 of 39939 |

  With the PUT through the same gateway as the DELETEs, on Tentacle, main left 42 of 19990 unlisted and this rule none
  of 19993. Of 16 PUTs of a key through one gateway, main listed an older one for 1 of 10000 keys and this rule for none.

  The review ran the same five requests at the driver, without HTTP, where they overlap more closely. Through one
  gateway, on Tentacle, main left 40 of 9000 unlisted and this rule 13 of 96000, each of them by three completions that
  changed places before librados (V64). Through two, with each key by one rule or the other in one process, main's left
  564 of 95000 and this one 449, on both releases together.

  The in-memory cluster hid what a wait does: completions land there in any order, and random runs showed the first of
  the waiting rules better than main.
- **Against main, in a model** of every schedule of three and of four puts, deletes and cancels, through one to three
  gateways, a radosgw among them or not: this rule has no wrong end that main cannot reach with the same completions,
  and far fewer schedules lead to one. Of the schedules of two completions through each of two gateways, landing in the
  order they leave, 55296 end wrong with main's rule alone and 768 with this one alone. In one of the 768, one gateway
  has DELs at 6 and 8, another ADDs at 2 and 4, and they land as 8, 2, 4, 6. The ADD at 4 applies with either rule.
  Main's DEL at 6 then happens to remove it, and V54 has sent a cancel in that DEL's place.
- **Also tried:** each completion behind the one before it, which queues without a limit on a key that many write; and
  rounds, those submitted while any was unanswered sent together, which cost such a key a quarter to a third of its
  writes.
- **Behaviour:**
  1. Of two completions of one entry submitted through one gateway, the older goes as a cancel unless it left before
     the newer was submitted.
  2. No completion waits for another, and no lock is held across a send. What is kept for an entry goes a second after
     its last answer.
  3. *A refused completion.* A reshard refuses one, which goes to its bucket's retrier as now. The rule applies again
     when it is sent again. The queue still holds an identical refused request once.
  4. A write's answer waits for no completion it does not wait for now, and a stop for none it does not.
  5. A zone that logs its bucket index has each completion sent as it is, as now: the class logs no cancel, so one in
     place of a write would keep the write from another zone.
- **What stays possible.** Two ends are wrong: an older write listed in place of the newer one stored, and a stored
  object that an older DEL has taken out of the listing and the stats. Requests through different gateways can still
  leave either, as behind radosgw. Through one gateway they need three completions of an entry that change places
  between leaving and librados (V64), one that comes over a second after the entry's others have answered, or one of the
  awaited completions V54 leaves out (V60): those of a key's plain or null entry on a bucket ever versioned, and the
  undo of a multipart completion whose upload another request ended.
- **Seams:** none new.
- **Specs:** the schedule above through one gateway, A's completion held: B is listed; the same through two gateways
  keeps its present spec. An older put and delete, one of the newest's version, a cancel and a newer one, each sent at
  once behind one that has not answered; two keys; refused completions, the newest first; the memory and its end; a zone
  that logs. DELs of one version and of rising ones around another gateway's newer write. As integration specs with real
  requests: the schedule through one gateway, the same with a multipart completion for A that is still asking for its
  lock, and DELs of one version through two.
- **Measured, before and after:** the rate at which the entry keeps another tag than the head's, in the 50 writers'
  spec under `-race` on 4 CPUs; what a completion and a hot key cost; and the runs above.
- **s3-tests (PP-19):** none: the race needs steps held apart.
- **Exclusions and registry:** the #80894 entry's rgw-go line and the `docs/cgo-limitations.md` entry say what is left;
  `docs/differences.md` gains the rule.
- A change to V44's 50 writers' spec forces the schedule (branch `stale-entry-spec`). **PR:** one. **Brief:** about
  25 lines.

### Task V55: a PUT or a DELETE without a version keeps the key's version marker, and puts a lost one back

**With C22** (the owner, 2026-12-25), in one pull request. Commits: V55, then C22. Each keeps its own specs and
deliberate breaks. One that review stops leaves the branch and becomes a task of its own before the merge. Joined,
beyond the specs of each: C22's DELETE of `null` puts the marker back with V55's repair, and DeleteObjects reports
the error as the key's.

- **Layer:** driver. **Cluster:** yes, both releases.
- **Files:** `internal/driver/headwrite.go`, `internal/driver/put_versioned.go` (`linkNull`), the null delete marker's
  link, `internal/driver/delete_versioned.go` (`dropDataless`), lifecycle's Expiration of a current version, their specs;
  `docs/differences.md`, `docs/ceph-upstream-bugs.md`.
- **Security boundary:** yes, the request path. Adversarial review applies (PP-14).
- **Why:** V53 takes such an entry only on a DELETE of `null` and a purge. On a suspended bucket, a PUT or a DELETE
  without a version that meets it while the key has an OLH entry links over it: the class turns the plain entry into
  the null version's own and writes no marker. The older null delete marker stays listed, a second entry marked
  latest. A later DELETE of `null` answers NoSuchKey (204 to a client) with the PUT's data listed and served, and a
  purge answers BucketNotEmpty. C22 mends the DELETE that follows, not the lost marker or the older
  delete marker's entries. On a bucket never versioned, a PUT without a version over a key that a radosgw write naming a
  `versionId` gave versions does the same to an older null version. V53's DELETE takes both off the listing, and the
  older one's count stays in the bucket's stats.

  After a PUT of a version the late entry stands beside the null version's own, with the data in the head. A PUT
  without a version then answers 200 and leaves no marker, and a DELETE of `null` answers 204 with that PUT's data
  still listed and served. A null PUT under way answers 503 with its data stored. On an enabled bucket a DELETE without
  a version leaves the late entry listed as the latest.

  **The marker is gone.** A DELETE of `null` that took a late entry leaves the key with an OLH entry and no plain entry.
  A radosgw's DELETE does that too, so V56 does not end the state. T-12's work on V76 ran it on 2026-12-25, on v19.2.7
  and v20.2.4 alike, with one radosgw alone, on a key of a suspended bucket with a version v1 and a null version:
  1. A DELETE of `null` is held between its index prepare and its completion. A PUT without a version links over it, and
     the null version's list entry takes the DELETE's pending op.
  2. A listing writes that entry over the version marker. The null version is listed twice and counted once more.
  3. A DELETE of `null` answers 204 and removes both. No plain entry is left.
  4. A later PUT without a version, through either gateway, answers 200 and writes no marker.
  5. A DELETE of the key answers 204 and links a null delete marker. The PUT's data stays listed beside it and is served
     by its version id, and a DELETE of `null` answers 204 and removes neither. rgw-go's next DELETE of the key links a
     second null delete marker.

  rgw-go's lifecycle does no better: Expiration links the delete marker and leaves the data, and
  NoncurrentVersionExpiration removes v1 and never the null version. Once the bucket is enabled again, each PUT of the
  key answers 404 NoSuchKey through either gateway, since the link finds no null version to demote.

  As V56's, the fault takes a radosgw beside rgw-go, by its listing or by its DELETE.
- **To settle first:** where the entry is seen at no cost to an ordinary write. A compare in the link's own op, that
  the plain entry is the version marker, sees every state above and costs no read. A read of the plain entry only when
  the head is an OLH head without null data misses the state a PUT of a version leaves.
- **Behaviour:**
  1. A PUT and a DELETE without a version that find a settled plain entry, an OLH entry, and either no null data in the
     head or a null data entry at the 0x80 key, where V56's rule says which goes, take the entry with V53's removal
     before they link. The marker is then the class's, one null version or null
     delete marker is listed, and the stats are what they are without the late update.
  2. A write under way is never taken for one. A lost compare starts the write's index step again.
  3. A shard whose v20 reshard is in its log state is refused as V53 refuses it.
  4. A PUT and a DELETE without a version, lifecycle's Expiration, and a link that the class refuses as above, that find
     no plain entry where an OLH entry stands put the marker back before they link, only if there is still no plain
     entry. The null version that was behind it is then replaced or demoted as any other, with its data and its count,
     and a DELETE of `null` works again.
  5. The op counts of a PUT and a DELETE that meet neither state are unchanged, or the one read is recorded.
- **Specs:** on a cluster of each release, over the marker of a DELETE without a version, alone and with a version v1 under it:
  late update, then PUT; then DELETE; each followed by DELETE of `null` and by a purge, which removes the bucket. The
  entry changed between the read and the removal. The "held" case, a late update between a delete's unlink and its
  clear: PUT, then DELETE of `null`, which today answers success and leaves the PUT's version. The marker gone, by the
  five steps above with a radosgw's DELETE and with rgw-go's: then PUT, DELETE of the key, Expiration and a PUT once
  the bucket is enabled again, each followed by DELETE of `null` and by a purge; and a write under way that prepares the
  plain entry between the look and the marker. Breaks: no removal; no marker put back, in either state; no compare.
- **s3-tests (PP-19):** none: the race needs steps held apart.
- **Exclusions and registry:** `docs/differences.md`; the registry entry "radosgw's listing repair of a key's plain
  entry lands after a delete and overwrites the version marker", and "radosgw's listing repair of a null version's list
  entry overwrites or removes the key's version marker".
- **A bucket in the state already:** nothing mends it today, run on both releases. radosgw-admin's `bucket check --fix`,
  with and without `--check-objects`, `bucket check olh --fix` and `bucket check unlinked --fix` change nothing, and
  `object reindex`, run on v20.2.4 alone, lists the null version once more. radosgw's DeleteBucket answers
  BucketNotEmpty once every listed version was deleted with 204. `bucket rm --purge-objects` removes the bucket and
  leaves the null version's head in the data pool. Behaviour 4 mends a key at its next write, DELETE or Expiration
  through rgw-go, and C22 at its next DELETE of `null`, a purge's too. No task sweeps a bucket for such keys.
- It uses V56's rule. C22's removal takes C21's answer on Tentacle's reshard log. **PR:** one. **Brief:** about 35
  lines.

### Task V56: a DELETE of the null version removes the version behind a late listing repair

- **Layer:** driver. **Cluster:** yes, both releases.
- **Files:** `internal/driver/olh.go` (`unlinkVersion`), `internal/driver/delete_versioned.go`,
  `internal/driver/list_versions_test.go`; `docs/differences.md`, `docs/ceph-upstream-bugs.md`.
- **Security boundary:** yes: a delete that removes data. Adversarial review applies (PP-14).
- **Why:** a PUT, a DELETE without a version and a second PUT leave the second null version behind the version marker,
  its data in the head. An update a listing made from the first PUT lands over the marker. The head has data, so V53
  leaves the entry. A DELETE of `null` unlinks the late entry and removes the head: the second null version stays
  listed and counted with no data, the next DELETE of `null` answers NoSuchKey, and a purge answers BucketNotEmpty. An
  update made from the null version's list entry (flags 3) does the same, and leaves its data entry and one count
  listed nowhere. V53 takes neither: `settledPlain` leaves an entry flagged a version, as main does.

  A PUT of a version over a key that was a plain object leaves the same entry: the late entry and the null data entry
  are then of one write, whose data the head holds. A DELETE of `null` answers 204 and a GET 404, and the null version
  stays listed and counted; the next DELETE of `null` answers 204 and changes nothing.

  The fault takes a radosgw beside rgw-go, by its listing or by its DELETE.
- **Behaviour:**
  1. A DELETE of `null` that finds a settled plain entry, flagged a version or not, beside an OLH entry and a null
     data entry at the 0x80 key, drops the plain entry and its count, puts the marker back, starts again, and removes
     the null version the data entry names.
  2. It does so when the late entry carries the null data entry's write tag, whatever the head holds, or when the
     head's write is the data entry's and not the late entry's. Otherwise the delete fails with a retryable error and
     changes nothing.
  3. A purge removes the bucket. The stats are what they were before the update.
  4. A delete that meets no such state sends the ops it sent before, or the one read is recorded.
- **Specs:** on a cluster of each release: the schedule above with an update from the plain entry and one from the null version's
  list entry, then DELETE of `null`, DELETE of `null` with If-Match of each ETag, GET, and a purge; a PUT under way
  behind the marker; and a plain object's update landed after a PUT of a version, on a suspended and an enabled bucket,
  alone and with a null PUT under way that completes and one that cancels. Breaks: the write not compared; the plain
  entry taken when the head is its own; equal tags not taken.
- **s3-tests (PP-19):** none.
- **Exclusions and registry:** a difference; the two registry entries on radosgw's listing repair.
- V55 and V57 use its rule. **PR:** one. **Brief:** about 35 lines.

### Task V57: a late listing repair between a delete's unlink and its removal leaves no entry behind

- **Layer:** driver. **Cluster:** yes, both releases.
- **Files:** `internal/driver/olh.go`, `internal/driver/olh_index.go` (the replay's prepare, completion and clear),
  `internal/driver/purge.go`, specs; `docs/differences.md`, `docs/ceph-upstream-bugs.md`.
- **Security boundary:** yes, the request path. Adversarial review applies (PP-14).
- **Why:** a DELETE of `null` unlinks the version. An update of radosgw's lands over the marker before the replay's
  index prepare. The prepare and the completion then take the plain entry, the clear drops the OLH, and the null
  version's own data entry stays at the 0x80 key with one count. No listing shows it and DELETE of `null` answers
  NoSuchKey. A purge answers BucketNotEmpty until the entry is older than the tag timeout.

  A PUT that completed behind the marker before the update landed is listed twice, once with the older object's size. One
  DELETE of `null` takes that entry and the PUT's data, and leaves the PUT's own entry listed. V49's clear does not
  mend it, since it moves the null data entry only onto the marker.
- **Behaviour:**
  1. When the delete answers success, neither the null data entry nor its count is left, whenever the update landed
     after the unlink.
  2. The entry goes only when it is as the delete read it and the head has no null data. One with a pending op, or one
     a newer PUT wrote, stays.
  3. A purge over the entry an earlier delete left removes the bucket without waiting for the timeout only if no write
     can be behind it; otherwise it answers as today.
  4. A delete that meets no late update sends the ops it sent before.
- **Specs:** on a cluster of each release: the update let go after the unlink, after the prepare, after the head's removal and
  after the completion, each followed by a listing, the stats, a PUT and a purge; a PUT of the key at each of those
  points, listed and counted once. Breaks: no compare; an entry with a pending op taken.
- **s3-tests (PP-19):** none.
- **Exclusions and registry:** a difference; the registry entry.
- **First step:** run the first schedule on a cluster of each release. It is known by reading alone.
- V56's rule says which entry is whose. **PR:** one. **Brief:** about 30 lines.

### Task V58: a radosgw's refused write takes the entry of a null marker a failed delete left, and writes answer 404

**Part of C21** (the owner, 2026-12-25), whose section binds the group.

V42's adversarial review found it (round 5), and V42 reproduced it step by step on both releases, on the emulator.

- **Layer:** driver. **Cluster:** yes, both releases.
- **Files:** `internal/driver/olh.go` (the link of a write), `internal/driver/damaged_version.go`, specs;
  `docs/differences.md`, `docs/ceph-upstream-bugs.md`.
- **Security boundary:** yes, the request path. Adversarial review applies (PP-14).
- **Why:** on a bucket never versioned, V42's DELETE makes the entries of a null version filed at the instance `null` a
  delete marker's, then unlinks the marker. A DELETE that fails between the two answers 500 and leaves the marker
  current. A radosgw's PutObject naming `versionId=null` that read the head before that DELETE prepares on the marker's
  entry, has its head write refused and cancels, and the class drops an entry that does not exist and has nothing
  pending. The list entry stays and the key's OLH names a version without an entry, so the class refuses the link of
  every write naming no version or another one: 404 NoSuchKey. A write naming `versionId=null`, or a DELETE of the key,
  mends it. Neither the DELETE nor the refused write stored anything that is lost.
- **Behaviour:**
  1. A write whose link the class refuses because the key's current version has no instance entry, while the write's own
     entry stands, removes such versions as the DELETE does (`RemoveDamagedVersions`) and links once more, within its
     bound. It answers 404 only when its own version is gone.
  2. The removal compares what it read, so a version another writer linked meanwhile stays.
  3. A write that meets no such version sends no op more than now.
- **Rejected:** a DELETE that keeps the marker's entry from a radosgw's cancel: the class decides on the entry alone,
  and one that exists would be listed and counted as data.
- **Seams:** none new.
- **Specs:** on a cluster of each release, the schedule above, then a write naming no version, one naming another, and a DELETE; a rival link between
  the refused link and the removal; the op count of a write over a whole key.
- **s3-tests (PP-19):** none: it needs a radosgw's write and a failed delete held in step.
- **Exclusions and registry:** a difference, since a radosgw answers 404 there; the registry entry if a radosgw's own
  delete can leave the same.
- C21 takes the same dead entry off the list where an unlink meets it: one removal serves both. **PR:** one.
  **Brief:** about 20 lines.

### Task V59: a failed null write leaves no empty null version

**With V61** (the owner, 2026-12-25), in one pull request. Commits: V59, then V61's schedule as specs, with a fix
of its own if V59 does not mend it. Each keeps its own specs and deliberate breaks. One that review stops leaves
the branch and becomes a task of its own before the merge. Joined, beyond the specs of each: V61's first step is
run to its end, with a radosgw's first write and with rgw-go's.

WP-45's second review found it on 2026-12-23, on the emulator at both releases, on main too. No
completion takes part.

- **Layer:** driver. **Cluster:** yes, both releases.
- **Files:** the cancel of a refused write (`cancelWrite`, `internal/driver/headwrite.go`; `cancel`,
  `internal/driver/indexop.go`), the unlink of a version (`internal/driver/olh.go`); specs;
  `docs/differences.md`, `docs/ceph-upstream-bugs.md`.
- **Security boundary:** yes, the request path. Adversarial review applies (PP-14).
- **Why:** on a key without versions, a null PUT prepares its index op and its head write fails. Before its
  cancel, the key's first named version is written. The class turns the prepared entry, which names no data,
  into a null version when it links the named one, and the cancel then removes the instance entry alone. So the
  PUT of the named version is enough to list an empty null version that the bucket's stats do not count. A
  DELETE of the named version, before the cancel or at any time after it, makes that null version current, and
  `GET` of the key answers 200 with no bytes. Nothing stored is lost.
- **radosgw** does the same by its source: the registry's "radosgw lists an empty null version when a failed null
  write overlaps a key's first named version". So a radosgw beside rgw-go can still leave the state.
- **Behaviour:**
  1. Once such a write and the PUT of the named version have answered, no listing names a null version, whether the
     named version is kept or deleted. Once it is deleted, the key is absent: `GET` answers 404 and no listing names it.
  2. A null version that was written stays, whoever wrote it and whenever it landed.
  3. A write that is not refused sends no op more than now, nor does a refused one whose key never had a version.
- **V61 is the same entry:** the class copies the prepared entry to the null version's list entry, its op still pending.
  Here the write's cancel takes the instance entry and leaves the list entry; in V61 its completion settles the instance
  entry and leaves the list entry pending. What mends the list entry after the one should mend it after the other.
- **To settle:** whether the refused write mends the key after its cancel, or the unlink refuses to make a version
  current whose entry does not exist. The second also mends what a radosgw's refused write prepared, when the
  delete goes through rgw-go, but alone it leaves the null version listed beside a named version that is kept. The
  class decides on its own in the same op, so it takes a compare or a second step.
- **Specs:** the schedule above with the PUT and the DELETE before each op from the refused head write on; the same with
  the named version kept, whose DELETE comes after the cancel; a null PUT that lands between them; a multipart
  completion's undo beside them (WP-45, `docs/differences.md`). On a cluster of each release.
- **s3-tests (PP-19):** none: it needs a head write that fails and an index op held.
- **Exclusions and registry:** the registry entry's rgw-go line; a difference, since radosgw keeps the empty version;
  the line on it in "CompleteMultipartUpload checks its lock again once its head is written".
- C21's removal of a dead entry serves here once it judges a null version, and the task can do without it. **PR:** one.
  **Brief:** about 20 lines.

### Task V60: on a bucket ever versioned, an older write of a key stays listed after a newer one through one gateway

**Part of V26** (the owner, 2026-12-25), whose section binds the group. V26 mends the schedule below and builds neither
Behaviour 1 nor 2, which are V64's now.

V54's third review found it and forced it on both releases, on the emulator (2026-12-23). It is older than V54.

- **Layer:** driver. **Cluster:** yes, both releases.
- **Files:** `internal/driver/indexop.go` (`completeSync`, `completeDelSync`), `internal/driver/headwrite.go`
  (`completePlain`), `internal/driver/completion.go` (`entryOrder`), `internal/driver/null_completion.go`,
  `internal/driver/mp_hold.go` (`undoHead`), specs;
  `docs/differences.md`, `docs/cgo-limitations.md`, `docs/ceph-upstream-bugs.md`.
- **Security boundary:** yes, the request path. Adversarial review applies (PP-14).
- **Why:**
  - **The schedule.** The bucket was once versioned and is suspended. PUT A of a key writes its head and is slow to
    complete, as when its old tail's garbage collection waits. PUT B runs whole and completes. PUT C loses to B and
    cancels, which takes the entry's version back to -1:0 (tracker #80894). A's completion then lands over B's. The
    listing shows A's ETag, size and mtime until the key's next change, and nothing is pending to mend it.
  - V54 cures this on a bucket never versioned. There a completion goes through the completion manager, which knows
    the newest of an entry. On a bucket whose flags carry `BUCKET_VERSIONED` the write awaits its completion and sends it
    itself, so the manager knows of no newest, and C's cancel goes as it is.
  - **Measured** in the 50 writers' spec, one gateway: on a suspended bucket 10 of 5537 runs with V54 and 10 of 6085
    on main.
- **Behaviour:**
  1. An awaited completion of a key's plain or null entry counts for the entry's newest with the others, and goes by
     V54's rule: a loser's cancel goes one epoch below it, and one that is older as it leaves is not sent as an ADD or
     DEL. So does the DEL that undoes a multipart completion whose upload another request ended (WP-45), which is
     awaited on a bucket never versioned too.
  2. Whether the link or replay that awaited such an older one may go on is decided from the entry, as if the class had
     skipped the completion.
  3. `completeNullDel` keeps its compare: the manager knows of this gateway's completions alone.
  4. No completion waits for another, and a key that nobody else writes costs no op more than now.
- **Seams:** none new.
- **Specs:** the schedule above, with A's completion before and after C's cancel, on a suspended bucket and on an enabled
  one's null version; the same for a DELETE of the null version; the rate of the 50 writers' spec on a
  suspended bucket, against an unversioned one's. On both releases.
- **s3-tests (PP-19):** none: the race needs steps held apart.
- **Exclusions and registry:** the exception for these entries goes from `docs/differences.md`, "An index
  completion older than its entry's newest goes as a cancel", and from the #80894 entry.
- **First step, once V26 is in:** run the schedule. C's cancel then leaves B's version, so the class skips A's
  completion. If nothing is left but what a skipped completion lowers, the task ends with its specs.
  **Done:** the schedule leaves the newer write listed, through one gateway and through two. Three awaited
  completions that land newest, oldest, middle still leave the middle one listed (tracker #80894), as on main.
  Behaviours 1 and 2 were not built, and wait on V64.
- V26 mends the order above for two gateways as well. **PR:** one. **Brief:** about 25 lines.

### Task V61: a write begun before versioning leaves the null version's list entry pending

**Part of V59** (the owner, 2026-12-25), whose section binds the group.

C20's last check on a cluster met it, 2026-12-23, on Tentacle.

- **Layer:** driver. **Cluster:** yes, both releases.
- **Files:** to be settled by the first step; likely `internal/driver/olh.go` and the write that completes
  after versioning was switched on; specs; `docs/differences.md`, `docs/ceph-upstream-bugs.md`.
- **Security boundary:** yes, the request path. Adversarial review applies (PP-14).
- **Why:** a write prepares its index entry with a bucket record read before versioning was enabled. A PUT
  that makes a version of the same key then lands first, and the class turns the key's plain entry into the
  null version's instance and list entries, the pending op in both. That much was seen. From the source, the
  first write's completion or cancel then changes the instance entry alone, as in C20's case, so the list
  entry stays pending. A radosgw's listing repairs such an entry over the key's version marker and counts
  the null version twice (registry, "radosgw's listing repair of a null version's list entry overwrites or
  removes the key's version marker"). The registry and `docs/differences.md` say that rgw-go's own versioned
  writes leave no list entry pending, which this case makes untrue if it holds to the end.
- **First step:** run the schedule to its end on a cluster of each release: the first write rgw-go's and then
  a radosgw's, once completing and once cancelling, then a radosgw's listing. If no entry is left pending,
  the task ends with the specs and no change of code.
- **Behaviour:**
  1. After rgw-go's first write has completed or cancelled, no list entry of the key is pending, the version
     marker stands after a radosgw's listing, and the bucket's count is right.
  2. A first write that is a radosgw's is mended by rgw-go's later write or its listing where that costs no
     extra op on a whole key; otherwise it is recorded as a limit.
- **Specs:** the schedule on a cluster of each release, with nothing added to an in-memory stand-in (T-12);
  the op count of a write over a whole key, unchanged.
- **s3-tests (PP-19):** none: it needs a write held while versioning is switched on.
- **Exclusions and registry:** this trigger joins the registry entry above, with what a radosgw does; the two
  sentences that say no list entry is left pending are made true or corrected.
- **Same entry as V59,** whose write cancels where this one completes: one change should mend both.
- It extends C20's rule for the null version's list entry. V53 changes how rgw-go's listing repairs an
  entry. **PR:** one. **Brief:** about 25 lines.

### Task V62: a DELETE of a version on a bucket never versioned takes its list entry and its OLH too

V53's adversarial review found it on 2026-12-23, on the emulator, on both releases, on main and on V53's
branch alike, and it is numbered here (PP-12). V37 had named the state for the purges, not the DELETE that
makes it.

- **Layer:** driver. **Cluster:** yes, both releases.
- **Files:** `internal/driver/delete.go` (`deleteObject`), `internal/driver/delete_versioned.go`
  (`removeVersion`), `internal/driver/damaged_version.go`; `test/integration/unversioned_olh_test.go`; the
  two comments in `internal/driver/delete_null_test.go` that cite V37; `docs/differences.md`,
  `docs/ceph-upstream-bugs.md`.
- **Security boundary:** yes, the request path. Adversarial review applies (PP-14).
- **Why:** a radosgw's write naming `versionId=v3` gives a key a version and an OLH on a bucket whose
  versioning was never enabled. A DELETE naming `v3`, through either gateway, then takes the path of a plain
  object: `v3`'s head and instance entry go, and its list entry and the key's OLH stay and name it. Both
  gateways list `v3` for good, and every later DELETE of it answers 204 and changes nothing. If `v3` was
  current, the key reads 404 and a PUT of it is refused. DeleteBucket answers 409, and so does rgw-go's
  admin purge, which radosgw's does not. A requester who may only write in the bucket can make `v3`, and
  the owner's clean-up does the rest (registry, "radosgw's delete of a null version on a bucket never
  versioned leaves it listed and served empty", its part on a version named by its id).
- **Decision:** the DELETE removes `v3` as a DELETE on a suspended bucket does, where the same radosgw write
  makes the same entries: unlinked by the class, removed by the replay, and the OLH cleared with the last
  version. A DELETE by id also clears what an earlier one left, whichever gateway sent it. The review's
  prototype of both cleared every state below on the emulator, on both releases; none of it has run on a
  cluster.
- **Behaviour:**
  1. On a bucket never versioned, a DeleteObject or a DeleteObjects entry naming a version removes its head,
     its tails and its entries. The version below becomes current. With the last version, the key's OLH
     entry, version marker and OLH head go too. The answer stays 204 with no version headers.
  2. The bucket's record is read again past the cache first, as for a null version under an OLH
     (`deleteUnderOLH`). One with versioning set answers `ErrVersioningSet`, with nothing written.
  3. A condition, and the head version lifecycle asserts, are judged on the version's head as now, and the
     removal is held to the head judged: a version written again at that id meanwhile stays. A DELETE with
     neither may take it, as on a suspended bucket.
  4. **What was left behind.** A DELETE naming a version that is listed and has no instance entry and no head
     takes its list entry and moves the OLH to the version below, or clears it with the last. It does so
     whatever the bucket's versioning is by then, since the entry outlives a change of it. It answers 204.
  5. A whole version whose removal the class refuses because the next version has lost its instance entry is
     removed too, once that next one is cleared.
  6. A version listed twice, which a radosgw's write at the id of one left behind makes, loses one entry to
     each DELETE, the whole version first.
  7. The search for a version left behind runs only after a DELETE that found nothing or was refused as in 5.
     It pages the key's list entries and reads the instance entry and the head of that one version, where
     `RemoveDamagedVersions` reads both for every version of the key: the id is the requester's to choose.
  8. Both admin purges remove such a bucket, as each ends by deleting every listed version by its id.
     Lifecycle's expiration removes a whole version as in 1 and 3. It passes over one left behind, which has no head to
     judge.
  9. Unchanged: a DELETE naming no version or `null` takes the null version alone, and an aliased id names no
     version (V32, V37).
- **What stays open:** a radosgw beside rgw-go goes on leaving such entries, and a radosgw's write of `v3`
  racing its DELETE may still end so ([#85466](https://tracker.ceph.com/issues/85466)). The next DELETE of
  `v3` through rgw-go clears either.
- **Rejected:** radosgw's behaviour, as no S3 request undoes it; V42's removal without a log, which exists
  because the null version's head is the OLH head, while `v3`'s is an object of its own; a DeleteBucket that
  passes over such entries, as it would remove a bucket whose listing shows objects.
- **Seams:** none new. The clear is V49's and the removal V53's, as merged.
- **Specs:** integration specs against a radosgw, on both releases, beside those in
  `test/integration/unversioned_olh_test.go`. A step is held with T-12's wrapper.
  - `v3` alone, above and below another named version, above and below null data, and between two: after
    rgw-go's DELETE of `v3`, radosgw lists the others and serves the one below, and a PUT through radosgw
    naming no version reads back. With every version deleted by id, radosgw's DeleteBucket succeeds and the
    data pool holds nothing of the key.
  - The same states with radosgw's own DELETE of `v3` first, which reproduces the registry's part: `v3`
    listed, GET 404, PUT 404, DeleteBucket 409. Then rgw-go's DELETE of `v3`, with versioning left alone,
    enabled and suspended since; of a newer whole version; and of a `v3` that radosgw wrote again.
  - Each admin purge over a whole `v3` and over one left behind: the bucket goes.
  - A failed If-Match, and a version written again after the judgment: it stays. A record from before
    versioning was enabled: refused, nothing written.
  - The reads of a DELETE naming an unknown id do not grow with each version of the key, counted at the
    client of the real pool.
  - Breaks: the plain path kept for a named version; the record not read again; no search after a DELETE
    that found nothing; the search on a bucket never versioned alone; no second removal in 5; every version
    read in 7; the removal not held to the head judged.
- **s3-tests (PP-19):** none: rgw-go ignores a write's `versionId`, so no client makes such a version
  through it. The purges' cases go to the admin parity ledger.
- **Exclusions and registry:** a `docs/differences.md` entry, since radosgw keeps the version listed, told to
  rgw-rs. The registry part's "not run" gives way to what the specs saw, and its **rgw-go** line follows.
- A DELETE on such a bucket now reaches V49's guard on the OLH's clear, and V53 changed `removeVersion` and
  `RemoveDamagedVersions`. C25, C26 and C27 change a link and its replay (`olh.go`, `olh_heal.go`), and V62 changes
  neither file. C27's replay ends an unlink too, so whichever of the two merges second runs the other's specs. C21 takes
  a dead entry off the list where an unlink is refused for it, which is Behaviour 5 on a bucket ever versioned, and this
  task calls its removal. **PR:** one. **Brief:** about 50 lines.

### Task V63: a null write to a key whose OLH entry outlived its OLH head is in no listing

V49 found its first state on 2026-12-23, on the emulator, on both releases, and V49's review the second, on Squid's.
Main's gate is the same by its source, and nothing has run on a cluster.

- **Layer:** driver. **Cluster:** yes, both releases.
- **Files:** `internal/driver/headwrite.go` (`writeMeta`'s prepare), `internal/driver/olh_stranded.go`, specs;
  `docs/differences.md`.
- **Security boundary:** yes, the request path. Adversarial review applies (PP-14).
- **Why, a failed clear on a bucket never versioned:** a radosgw's write naming a `versionId` gives a key a version and
  an OLH on a bucket whose versioning was never set. The replay that removes the last version removes the OLH head, then
  clears the index in a second op. When that op fails, or the gateway ends before it, the version marker and an OLH
  entry that holds no version stay, without a head, and no replay finds the key again.
  - **Every later write is hidden.** A PutObject, CopyObject or CompleteMultipartUpload answers success and reads
    back, and its index entry is filed behind the marker, where no listing reads. A PUT over the hidden object is
    hidden too.
  - **A DELETE does not mend it.** It takes the object and its entry, and leaves the marker and the OLH entry for the
    next write. DeleteBucket over the hidden object answers 409 while the listings are empty.
  - **Only setting the bucket's versioning does.** On a suspended bucket the next write clears the entry first
    (`clearStrandedOLH`), but only there: its check costs a read, which a bucket never versioned does not pay.
  - **Who leaves the state.** Today `RemoveDamagedVersions`: the admin purge, and a DELETE of `null` that meets a
    damaged version. Once V62 is in, every DELETE by id of a key's last version ends in that clear.
  - **radosgw,** by reading only, leaves no such entry on such a bucket, since it logs a version's removal only where
    versioning was set
    ([rgw_rados.cc:5850](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/driver/rados/rgw_rados.cc#L5850),
    [rgw_rados.cc:6462](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/driver/rados/rgw_rados.cc#L6462)). A write of
    its own over the entry is filed behind the marker as rgw-go's is
    ([cls_rgw.cc:946-978](https://github.com/ceph/ceph/blob/v19.2.7/src/cls/rgw/cls_rgw.cc#L946-L978),
    [cls_rgw.cc:1076-1108](https://github.com/ceph/ceph/blob/v20.2.4/src/cls/rgw/cls_rgw.cc#L1076-L1108)).
- **Why, a link that comes an hour late:** on a bucket that is or was Enabled. The PUT of a version `v2` stops at its
  link for longer than `rgw_olh_pending_timeout_sec`, an hour by default. A DELETE of `v1`, the key's only listed
  version, takes the pending mark for dead and removes the OLH head. `v2`'s link then lands under the tag of the head
  that is gone, and V49's clear is refused, as the entry holds a version again.
  - **What is left:** `v2` listed, an OLH entry that names it, and no OLH head. A null PUT that landed its head since,
    the bucket suspended, answers 200 and is served to a GET of the key, and no listing names it. Every later null PUT
    ends so, until the key's versions are deleted.
  - Main clears the entry under `v2`. Its next null PUT is listed, but `v2` has lost its OLH, `v3` is listed behind it
    after its PUT, and the stats keep one entry too many once everything is deleted.
  - The next PUT of a named version finds the entry and links into it: `v3` is listed, current, ahead of `v2`. The null
    write stays hidden then too.
- **Decision:** the prepare of a client's plain write also compares that the key has no OLH entry, in the op it sends
  already, whatever the bucket's versioning. The OLH entry is the one to compare: a key whose head is plain or missing
  should never have one, while its plain entry may be there or not, and only a read tells an object's entry from a
  marker. On a suspended bucket the compare takes the place of the read that `clearStrandedOLH` makes before each write.
- **Behaviour:**
  1. The first pass of a write that is no versioned op, which takes the head for missing, carries the compare, and so
     does a pass that read no head or a plain one. A pass that read an OLH head does not.
  2. Refused, the write has changed nothing. It reads the head and the OLH entry. An entry marked for removal that
     holds no version, over no head or a plain one, is cleared with the compares V49's clear carries, and the null data
     entry behind the marker goes to the plain key in the same op. The write then prepares again, with the compare.
     The object is listed once, the stats count it once, and only the plain entry is left.
  3. So a PUT over an object already hidden, by rgw-go or by a radosgw, lists it again.
  4. **An OLH entry that holds a version, over no head or a plain one:** the write goes on as one of the null version
     and links into that entry, as a named version's PUT does there today. It answers 200 and is listed once, current,
     beside the versions, which stay. So a PUT over an object already hidden there lists it too.
  5. An OLH whose head stands is left alone: the write prepares without the compare and goes on as now. So does a write
     whose OLH entry does not decode, whose plain entry is no marker, or whose log names a version that still has an
     entry (`removalsLeft`).
  6. The attempts are bounded as `clearStrandedOLH`'s are. A write that loses them all, or whose read or clear fails,
     answers a retryable error with nothing stored.
  7. **A DELETE of a missing key** stays as it is: 204, one read of the head, nothing changed. The entry it passes over
     hides nothing by itself and does not stop a DeleteBucket, and the next write clears it. Clearing it there would
     cost every DELETE of a missing key an index read.
- **Cost limit:** no op more, and no read, for a new key, for an overwrite, and for a conditional write of either: one
  omap compare in the prepare. On a suspended bucket one index read less. Only a key with an OLH entry pays: over a
  live OLH one refused prepare and the reads that decide, over an entry left behind the clear as well. The op counts
  are in the PR.
- **What stays open:** a clear that fails after the write has prepared hides that write until the key's next one. A
  radosgw's write over such an entry stays hidden until rgw-go's next write of the key.
- **An entry whose data was lost before:** an entry behind the marker with no op pending and no data on the head names
  an object that is gone. The clear before a write moves it to the plain key, for the write to replace. When that
  write then fails at its head, the key is listed over no data until its next write or delete, where main keeps the
  entry hidden and counted (V49's review, on the emulator; `docs/differences.md`). The refused write takes such an
  entry out again, count and all, if that costs no op on another path. Otherwise the limit stays recorded.
- **Out of scope:** the heads of multipart uploads and parts, an indexless bucket, a versioned op.
- **Rejected:** the read a suspended bucket's write makes, on every write of a bucket never versioned; a compare that
  the plain key is absent, which refuses every overwrite; clearing an OLH entry that holds a version, as main does,
  which takes the version's OLH from it.
- **Seams:** none new.
- **Specs:** on a real cluster of each release, through T-12's wrapper and fixture. The state is made by a removal whose clear the wrapper refuses, and once more by its entries stored directly.
  - PutObject, CopyObject and CompleteMultipartUpload over it: listed once by both gateways, the stats right, the plain
    entry alone left.
  - A PUT, and one with If-Match, over an object hidden by rgw-go and over one hidden by a radosgw. A DELETE of a
    hidden object, then a PUT. A DELETE of the missing key: its ops as before, then a PUT, listed. DeleteBucket over
    the entry alone.
  - A key with a live `v3`: a PUT, both listed, `v3` served by its id.
  - The late link: `v2`'s PUT held at its link past the timeout, a DELETE of `v1` whose clear waits for that link, and a
    null PUT that lands its head before the clear. Then a second null PUT, one with If-Match, a PUT of `v3`, and a
    DELETE of each version: the null version listed after each PUT, the order of the listing the order of the writes,
    and nothing left or counted at the end. The timeout is set low for it.
  - A suspended bucket's cases of V18 and V49 (`internal/driver/olh_stranded_test.go`) as they are.
  - An entry whose data is gone, then a PUT that fails at its head, and one that does not.
  - Two writers that meet the entry at once; a writer held between its refused prepare and its clear while another
    writes; a clear that fails: an error, nothing stored, and the retry listed. A reshard under way.
  - The op counts of a new key, an overwrite and a conditional overwrite, equal to main's on a bucket never versioned.
  - Breaks: no compare; the plain key compared in place of the OLH entry; the second prepare sent without the clear;
    the second prepare without the compare; a live OLH taken for one left behind; the null data entry dropped by the
    clear; the clear without its compares; no compare over a plain head; no compare on a suspended bucket; an entry
    that holds a version cleared.
- **s3-tests (PP-19):** none: a gateway has to stop between two ops.
- **Exclusions and registry:** a `docs/differences.md` entry, told to rgw-rs, and the sentence in "A clear of a key's
  OLH keeps the entry of a null write that lands beside it" that says nothing clears the entry goes. The rgw-go line of
  the registry's "radosgw's clear_olh that fails after its head removal hides every later plain write of the key".
- It uses V49's clear, and V53's split of `clearStrandedOLH` into its check and its clear. V62 makes
  the state ordinary. V55 may use the compare.
- **PR:** one. **Brief:** about 35 lines.

### Task V64: one gateway's completions of an entry reach librados in the order they leave

V54's fourth review met what is left of it on a Tentacle cluster, 2026-12-23. It is older than V54.

- **Layer:** the RADOS client's seam and its goceph backend, and the driver's completion manager. **Cluster:** its
  integration specs and the runs below.
- **Files:** `internal/radosclient` (the seam), `internal/radosclient/goceph/pool.go`, `internal/driver/completion.go`
  (`submit`, `leave`, `retry`), specs; `docs/cgo-limitations.md`, `docs/differences.md`, `docs/ceph-upstream-bugs.md`.
- **Security boundary:** yes, the request path down to the cgo boundary. Adversarial review applies (PP-14).
- **Why:**
  - V54 judges a completion as it leaves, and each then goes to librados from a goroutine of its own. Two that left in
    one order can be submitted in the other. When three do, the entry ends wrong through one gateway.
  - **The schedule.** A DEL and then a loser's cancel of a key leave, and are held up before librados. A newer PUT's ADD
    leaves, and lands. The cancel lands next, one epoch below the DEL, which was the newest when it left, and takes the
    entry's version there. The DEL then applies, and removes the entry of the object that is stored: it is neither
    listed nor counted, and nothing is pending to mend it.
  - **The other way round,** seed 3331 of T-12's "writes unversioned", on a cluster of each release: a key without data
    stays listed. A PUT's ADD, a tag write's ADD and a DELETE's DEL leave in that order, each the newest as it leaves,
    and land with the DEL first. The other two are pending, so the DEL leaves the entry in place as one that does not
    exist. The PUT's ADD is older: the class skips it, and still sets the entry's version back to it. The tag write's ADD
    is newer than that, and applies: the key is listed and counted, nothing is stored, and nothing is pending to mend it.
  - One mend covers both, and a third end, where an older write's entry stays over a newer one's data: each needs
    completions that land in another order than the one they were judged in. V26 does not cover the second, which has no
    cancel in it.
  - librados and the OSD keep the order in which one client submits an object's ops, so only the way from the judging to
    librados lacks one.
  - **Measured** at the driver, four DELETEs of a key beside a PUT of it through one gateway on Tentacle: 13 of 96000
    runs. In all 13 the older two were handed to the client 0.02 to 1.9 ms before the ADD and answered after it.
- **Decision:** the client says when librados has an op, and the manager lets the next completion of the entry leave
  only then. With the completions in the order they leave, V54's rule ends right through one gateway on each of the 1928
  sequences of two, three and four, while the entry's newest is remembered (the review's model). Rejected: waiting for
  the one before to answer, which V54 tried and which has an end that main does not have.
- **Behaviour:**
  1. Completions of one entry through one gateway are submitted to librados in the order they were judged. The judging
     and the submission of one are not parted by another's.
  2. A completion waits for the submission of those before it, never for an answer. Completions of other entries, and
     the requests themselves, wait for nothing more than now.
  3. A submission can be held up: by the client's own limit on ops in flight, or by the objecter's throttle
     (`docs/cgo-limitations.md`, "The objecter throttle blocks the submitting thread"). It then holds up its own entry's
     completions alone, and no lock another entry needs. One that fails before librados has it lets the next one go.
  4. A completion that a reshard refused is judged anew as it is sent again, and takes its place in the order then.
  5. A stop ends every such wait.
  6. *To settle: sync mode.* There the call returns when the op has been answered, so it has no submission to report.
     The completions go as V54 sends them, and the docs say so, unless the brief finds a way.
- **Seams:** the client reports an op's submission. *To settle in the brief: its shape,* a method of `Pool` or a report through the
  write op.
- **Specs:** ops on one object, each submitted once the one before was, land in that order, in callback and in pipe
  mode; a failed submission reports too. The schedule above, with the DEL and the cancel held between the judging and
  the submission: the ADD stays behind them, and the object is listed. The order of seed 3331, with the two ADDs held there:
  the DEL stays behind them, and the key is neither listed nor counted. An entry held so holds no other. A stop with one
  waiting. On both releases.
- **Measured, before and after:** the run above, at least 96000 times, with none unlisted, and none listed without data; and what a completion and a
  key that many write cost.
- **s3-tests (PP-19):** none: the race needs steps held apart.
- **Exclusions and registry:** the exception for three completions that change places goes from `docs/differences.md`,
  "An index completion older than its entry's newest goes as a cancel", from "Bucket index completions to one shard can
  land out of order" and from the #80894 entry.
- **First step, once V26 is in:** measure again. In the schedule above the DEL applies because the cancel lowered the
  entry, and V26 ends that. What stays is three completions that change places, the oldest landing between the other
  two: the class skips it and leaves its version. Seed 3331 is one of those, so V26 alone does not make this task needless: run it first.
- **PR:** one. **Brief:** about 25 lines.

### Task V65: the late link of an overwritten null write undoes an acknowledged DELETE

V49's review found it on 2026-12-23 with a schedule judge of its own, on the emulator, on main and on V49 alike, on both
releases. V49's author traced five seeds, and all five are one mechanism.

- **Layer:** driver. **Cluster:** yes, both releases.
- **Files:** `internal/driver/put_versioned.go` (`linkNull`), `internal/driver/olh.go` (`setOLH`'s compares), specs;
  `docs/differences.md`.
- **Security boundary:** yes, the request path. Adversarial review applies (PP-14).
- **Why:**
  - **The schedule.** Two PUTs of the null version overlap. W1's data replaces W0's on the head, and the null data entry
    names W1's. W1 links, or W0's own link lists W1's data. The write whose data is stored answers 200. A DELETE of
    `null` begins after that, takes the version off the listing and logs its removal. Then W0, still running, links: a
    first link that comes late, or a new attempt after one the class refused. The null version is listed again.
  - **The end state:** the DELETE's replay finds a link after its removal in the log, keeps the version and answers 204
    (V21's rule). W1's data stays, listed and served, though its DELETE was acknowledged. W0 is over by then, and no
    later pass removes anything.
  - **Why nothing stops the link.** It compares the null data entry as read, and an unlink does not change that entry.
    A pending DEL would be waited for, but the DELETE has not sent its prepare yet.
  - A DELETE that names no version ends the same way on a suspended bucket: the null delete marker it wrote is replaced
    by the data it had removed.
  - **How often:** 2 of 4,000 schedules of null PUTs beside DELETEs of `null` and GETs, 2 of 4,000 with a radosgw's
    replay in place of the GETs, and 1 of 4,000 with plain DELETEs among them. No radosgw is needed, nor a gateway that
    stops.
  - **No other task has it.** V22 is about named versions, whose links are never late over another write's data. V25 and
    V33 look for a removal that is prepared, not for one that is only logged. ee3b3883dc8 gave a transition's link the guard
    that is missing here.
  - **radosgw's** link compares nothing either. Its replay removes the data whatever has linked it since and leaves the
    list entry ("[radosgw's replay of an OLH log removes a version that a later entry of the same log
    links](../../../ceph-upstream-bugs.md#radosgws-replay-of-an-olh-log-removes-a-version-that-a-later-entry-of-the-same-log-links)").
- **Decision:** a null write whose data another write has replaced links under the guard a transition's link has
  (`linkTransition`). It reads the key's OLH entry, gives way while that entry's log holds a removal of the null version
  that no later link drops and that is still owed, and otherwise compares the OLH entry as read. An unlink that lands
  after the read then refuses the link, in every attempt, and the next round decides again.
  - **A removal that was carried out already** stays in the log when its gateway stopped before the trim, or the trim
    failed. The data on the head is newer than it, so the write does not give way to it. The guard judges it as V68's
    replay does: it is over when its epoch is not above the head's `olh.ver` and its writer's pending attr is gone from
    there. The head is the one read after the log, just before the link, in each attempt; `setOLH` reads one there now.
    A head read before the log would show a removal as owed whose head op came between the two reads.
  - **A radosgw's removal** tells no data, and its DELETE may have stopped, for the next read of the key to carry out. A
    write that gave way to it and answered 200 could be lost. So the write answers 503 then, and the removal is owed only where the data on the head can have been
    answered for before that DELETE began: not where the DELETE's pending attr was on the head the write read, and not where
    the write that stored the data still has its own pending attr there.
  - Whether the data is the write's own is told by the tag on the null data entry it has just read, so a write that
    nothing overwrote pays nothing.
  - A write whose own data is stored keeps its link as it is. A DELETE that overlaps it may count as the earlier of the
    two, so its data may stay.
  - Rejected: an overwritten write that links nothing at all. The write that replaced it may stop before its own link,
    and then neither of the two would be listed, though the first was acknowledged.
  - Rejected: a replay that removes the version although a link follows in the log. The link may be that of a newer
    write, whose data it would take.
- **Behaviour:**
  1. A DELETE of `null`, or a plain DELETE on a suspended bucket, that begins once a null write has answered and ends
     with 204 leaves none of that write's data, and does not leave it listed, whatever older null writes are still
     running.
  2. The overwritten write that gives way links nothing, records nothing and cancels its pending attr. It answers 200 to an
     rgw-go DELETE's removal, which names the data it takes, and 503 to a radosgw's, which it carries out.
  3. With no such removal in the log, or none that is still owed, it links as now, and the null version is listed though
     the write that replaced its data stops before its link.
  4. A write that nothing overwrote sends the same ops as before. One that was overwritten sends one index read more a
     round.
  5. Rounds that keep losing end as `linkNull`'s do now.
- **What stays open:**
  - A removal still owed that was logged before the replacing write's data landed: the overwritten write gives way to it
    too. The replacing write lists its data itself. If it stops before that, its data stays unlisted until the key's
    next write or DELETE, as after any write that stops there.
  - **A radosgw's DELETE that begins between the replacing write's head and its answer,** or after that write has died, may
    be undone by the overwritten write's late link, as before this task. The other choice loses a write that was answered.
  - **Beside a radosgw the case remains, both ways.** A radosgw's link has no such guard, so its late link can undo an
    rgw-go DELETE: the data is listed again, and the DELETE's replay keeps it. And an rgw-go replay can undo a radosgw's
    DELETE: it finds the late link after that DELETE's removal in the log and keeps the version, where radosgw's own
    replay removes the data.
- **Out of scope:** a named version's link; a transition's; the link of a radosgw.
- **Seams:** the olhLink given to `setOLH` carries the OLH entry as read, as a transition's does.
- **Specs:** on a real cluster of each release, through T-12's wrapper and fixture.
  - W0's link held until a DELETE of `null` has sent its unlink, W1 answered before the DELETE began: 204, no data, no
    listing entry, the stats at zero. The same with W0's first link refused and its second held; with W0's link listing
    W1's data first; with a plain DELETE, whose marker stays current; over a key with a named version, which becomes
    current.
  - W1 stopped between its head write and its link, no DELETE: W0's link lists W1's data.
  - The DELETE's unlink between W0's read of the OLH entry and its link: refused, and W0 gives way.
  - A removal carried out and left in the log, its DELETE stopped at the trim, then W0 and W1 as above with W1 stopped
    before its link: W0's link lists W1's data. The same with the removal's head op written between the guard's read of
    the log and its read of the head.
  - W0's own data stored and a DELETE that overlaps it: as on main.
  - The op counts of a null PUT that nothing races, equal to main's.
  - `make check-schedules`, seed 2561 among them, which is this defect: 4,000 seeds a family that holds two null PUTs and
    a DELETE, with none kept. The known-defect line for V65 goes with this task.
  - Breaks: no read of the log; no compare of the OLH entry; the compare on the first attempt alone; the guard on a
    write's own data as well; an overwritten write that never links; way given to a removal that is over; the head read
    before the log; `olh.ver` alone.
- **s3-tests (PP-19):** none: the race needs steps held apart.
- **Exclusions and registry:** `docs/differences.md`, "A replay keeps a version a link lists again after it read the
  log": which links may do so, and the two cases beside a radosgw.
- V68 judges a removal in the same log alike, and this task uses its test.
- **PR:** one. **Brief:** about 30 lines.

### Task V68: a null write answered 200 loses its data to a removal that was carried out before it

Found on 2026-12-23 by T-12's schedules, on a cluster of each release. Their review showed that it takes no failure.

- **Layer:** driver. **Cluster:** yes, both releases.
- **Files:** `internal/driver/olh.go` (`bucketOLHIndex.removeVersion`), `internal/driver/null_completion.go`
  (`nullSeen`), `internal/driver/olh_head.go` (`applyOLHLog`, which hands on the entry's epoch), specs;
  `docs/differences.md`.
- **Security boundary:** yes, the request path. Adversarial review applies (PP-14).
- **Why.** On a suspended bucket a removal of the null version is in the key's OLH log. One replay carries it out,
  writes its head op and answers. A null write that begins after that lands its data on the head. Another replay still
  has the removal in hand, and carries it out on the new data. The write finds its entry gone, takes that for a later
  delete, and answers 200. Its data is with the GC, no DELETE was sent since it began, and nothing shows it. Two
  sequences lead there, and in a third the write lands just before the head op.
  - **A. The log is left behind.** A DELETE of `null` writes its head op. Then its gateway stops, or its trim of the
    log fails. The key reads as without that version and nothing is pending on its head, so no read replays the log.
    A PUT lands its data and a pending attr. A GET that comes before the PUT's link replays the log from its start,
    waits three backoffs for the removal to go (`perhapsTaken`), and removes the PUT's data.
  - **B. Every replay ends and the trim succeeds.** Seed 1783 of "several replays beside writes", with three GETs and
    a PUT:
    1. G0 prepares its removal of the entry, removes the data, and is slow to send its completion.
    2. G1 reads the head and the log, with the removal in it, and is slow.
    3. G2 finds the data gone, writes its head op, trims the log and answers. The removal is over.
    4. The PUT begins, lands its data on the head and completes its entry. G0's completion is refused and canceled.
    5. G1 comes to its removal and reads the head again, which holds the PUT's data. The entry gives it no doubt: G0's
       pending removal had kept it in place, so the PUT's completion made it exist again with the flags it had, and
       nothing is pending there any more. `nullSeen` knows of no earlier data, since G1 has met none. It removes the
       PUT's data.
    6. The PUT's link finds no entry, and the PUT answers 200.
  - **C. The head op lands after the PUT's data.** Seed 4247 of "replays that clear the key's OLH", on a cluster of each
    release. The null version is the key's only one, and a DELETE of it stopped once its removal was logged, its pending
    attr on the head:
    1. G1 reads the log, removes the data, completes the entry, and is slow to send its head op.
    2. The PUT lands its data on the head, with a pending attr of its own, and completes its entry.
    3. G1's head op lands: it compares the OLH's tag and `olh.ver`, and the PUT changed neither. `olh.ver` is now the
       removal's epoch and the DELETE's pending attr is gone. The PUT's pending attr refuses G1's clear, and no trim
       follows a clear refused so. The removal stays in the log.
    4. G0 reads that head, then the log with the removal in it. The entry that the PUT made was never linked, so G0
       waits three backoffs, and reads the head again after each.
    5. Each of those reads shows the removal carried out. G0 does not look, and removes the PUT's data.
    6. The PUT's link finds no entry, and the PUT answers 200. The key is 404.
  - radosgw has A and B, run on v20.2.6, and needs no reader: the PUT's own replay removes its data in A, and a late replay
    removes what the head holds in B, whether the PUT has linked or not (registry, "radosgw's null version removal takes
    the data of a null PutObject that links after it").
- **Decision:** a replay passes over a logged removal of the null version when the head that the removal itself has just
  read records it as carried out: its epoch is not above that head's `olh.ver`, and its writer's pending attr is gone
  from there. One head op writes both, after the removals. No op more: `removeVersion` reads that head as it is.
  - The head read just before the removal, and no earlier one. The one that the replay read before the log settles A
    and misses B, where the head op comes after it.
  - Judged again in every round of the removal, on the head which that round reads. A replay can meet the PUT's data
    before the record: in C, with G0's log read ahead of G1's head op, its first round finds none and a round after a
    backoff finds it.
  - It covers C as it stands: every read of G0's in steps 4 and 5 has the record. Whether the data landed before the
    head op or after it is not asked. The replay that wrote the record had taken the data the removal was for, or had
    left it on purpose, as refused, locked or a later write's, so what the head holds beside the record stays.
  - What comes between that read and the removal does no harm. The removal compares the write tag it read, so it takes
    the data that was there at the read or none. If the head op was not on the head yet, that data's write began before
    the removal was over, and may count as the earlier of the two.
  - Not `olh.ver` alone: the class logs a removal at an old epoch where its caller names one, and starts a cleared
    name's entry again at epoch 2, so a removal at or below `olh.ver` may still be owed. Its pending attr then stands.
  - The null version alone. A named version's data is one write's, so a removal of it has no later data to take, and its
    head has no `olh.ver`.
  - A head under another OLH than the log's is V49's part of `nullSeen`, which passes over the removal there.
- **Behaviour:**
  1. A null write that begins once a removal is over keeps its data and its listing, whichever request replays the log,
     how late it is, and whether the write has linked or not. A removal is over when a request that replayed it has
     answered, or when its head op is written. Null data that landed before that head op, and is on the head beside its
     record, is kept alike (C).
  2. The replay's own removal is judged alike: a DELETE whose removal another replay has carried out answers 204 and
     leaves what was written since. One with a condition is judged so before its condition is compared again, so it is
     not answered as refused.
  3. A replay that passes over a removal still trims the log. An unlink of the OLH in that log still clears the key, but
     never from under null data that the head holds.
  4. A removal that no head op records is carried out as now.
- **What stays open:**
  - A replay that stopped between a removal and its head op leaves no record, so `perhapsTaken` keeps its doubt there.
  - A removal at an old epoch whose pending attr has expired, after an hour, is passed over though it is still owed. The
    version then stays stored and unlisted, the safer side. The first step says whether rgw-go can reach that at all.
  - A write that stopped before its link keeps its data too, unlisted until the key's next write or DELETE. Today such a
    removal may take it.
  - A radosgw beside rgw-go still carries out what the log names.
  - A removal left in the log takes away, by chance, the empty object that a transition writes over a head without data
    (V52). With this rule that object stays until V52 merges.
- **Tried** in a scratch tree, on clusters of both releases, in seed 1783 and in orders set by hand:
  - without the rule the PUT's data is lost in A, where the DELETE had stopped at its trim or at its clear and where a
    GET's replay had stopped at its trim, and in B, whether the late replay is a GET's or a DELETE's own;
  - with the rule asked of the head read before the log it is kept in A and lost in B;
  - with the rule as decided it is kept, served and listed in all of them;
  - B needs an older version in the key. With the null version alone the removal ends in a clear, the PUT makes a new
    head, and its data is kept without the rule too;
  - of 3,000 random schedules of two or three GETs beside one or two PUTs on Squid, 2 lost a write answered 200 without
    the rule and none did with it, V52's, V69's and V70's rules in as well.
  - C was drawn later: the rule has not run in it, and its spec comes first.
- **Specs,** on a cluster of each release with T-12's wrapper, each with an older version in the key and with the null
  version alone:
  - A: the DELETE stopped at its trim, or at its clear where the null version was the only one; a trim that fails to the
    end of its retries; a GET's replay stopped there. Then a PutObject, a CopyObject and a CompleteMultipartUpload held
    at their link, a GET beside each: the data served and listed, the log empty.
  - B: the six steps above, with G1 a GET, a DELETE of `null` and the same with `If-Match`: the PUT's data served and
    listed, the DELETE's 204.
  - C, with the null version alone: the six steps above, and the same with G0's log read before G1's head op, which lands
    during G0's backoffs. The PUT's data served and listed, the log empty.
  - A DELETE stopped before its head op, and one at an old epoch: carried out by the next reader.
  - Seeds 1783 and 4247 and the families of replays of `make check-schedules`, whose known-defect line for V68 goes with this
    task: no acknowledged write lost.
  - **Breaks:** the rule on the head read before the log; `olh.ver` alone; the pending attr alone; the own removal
    carried out; no trim after one passed over; the rule asked in the removal's first round alone, which only C's second
    order catches: in the others the record is there at the first read.
- **s3-tests (PP-19):** none: a gateway has to stop between two ops, or three requests have to be held apart.
- **Exclusions and registry:** `docs/differences.md`, "A replay's removal of the null version ends on the index entry it
  read".
- V49 gives `nullSeen` the OLH that the log was read under. V65's guard reads the same log and has to judge such a
  removal alike. **PR:** one. **Brief:** about 25 lines.

### Task V69: two null writes over an OLH head without data leave the first one's tails

**With V70** (the owner, 2026-12-25), in one pull request. Commits: V69, then V70. Each keeps its own specs and
deliberate breaks. One that review stops leaves the branch and becomes a task of its own before the merge. Joined,
beyond the specs of each: `make check-schedules` is green without the known-defect lines of both and without the
judge's exception for two writes.

Found on 2026-12-23 by T-12's schedules, on a cluster of each release.

- **Layer:** driver. **Cluster:** yes, both releases.
- **Files:** `internal/driver/headwrite.go` (`guardHead`, `tagGuarded`), `internal/driver/put_versioned.go`
  (`olhGuardRefused`), specs; `docs/differences.md`.
- **Security boundary:** yes, the request path. Adversarial review applies (PP-14).
- **Why.** After a DELETE of `null` the key's OLH head stands without data and without a write tag. A null write
  compares the tag only where it read one. Two that read such a head at once land one on the other, and neither is
  refused. The second read no manifest, so it queues nothing, and the first one's tails stay in the data pool, named by
  nothing. Without a lock no data is lost: the second write is the key's. With one it is (V28's review, 2026-12-27, on
  both releases): when versioning and object lock are enabled after the first write and its version is locked, by a legal
  hold or a retention, the second write, begun before, replaces the locked version and answers 200. radosgw does the same
  (registry, "Two writes over an OLH head without data leave the first one's tails"). This leak and V70's together were met in 13 of 9,000 schedules on each
  release.
- **Decision:** a null write that read an OLH head without a write tag compares in its head op that there still is none.
  Refused, it is judged as over any head that changed since it was read.
- **Behaviour:**
  1. Of two null writes that both read such a head, the second to land is refused. It answers 200 as the older of the
     two and frees its own tails, or writes again over the head it finds and queues that one's, as on a head with data.
  2. A conditional write judges its condition again on the head it finds, `If-None-Match: *` too.
  3. Where the version it finds is locked, V28's check decides before it yields or writes again: 403, or 503 under a
     record that is out of date. A condition that fails, `If-None-Match: *` always, comes first, with 412.
  4. A write that nothing races sends the same ops, with one compare more in the head op.
- **Tried** in a scratch tree, on clusters of both releases: the compare ended the leak, step by step and in the seed
  that had met it. With the rules of V52, V68, V69 and V70 together, 36,000 schedules on Squid left no tails, without
  the judge's exception for two writes, and met no fault that main does not have.
- **Specs,** on a cluster of each release with T-12's wrapper: one write held between its read of such a head and its
  head op and the other run whole, for PutObject, CopyObject and CompleteMultipartUpload; the same with `If-None-Match:
  *`; an attribute write or a reader's fence between the two, after which the write lands. After each, every tail is
  named by a head or queued. The hand order and seeds 269 and 372 of `make check-schedules`, whose known-defect line for
  V69 goes with this task (`internal/driver/schedule_known_integration_test.go`). **Breaks:** no compare; a refusal
  taken for success over a head without data.
- **s3-tests (PP-19):** none: the race needs steps held apart.
- **Exclusions and registry:** an entry in `docs/differences.md`; the registry entry's **rgw-go** line.
  A locked version, by a hold and by a retention of each mode, that landed while a PutObject, one with `If-None-Match: *`,
  a CopyObject or a CompleteMultipartUpload stood before its head op stays with its lock.
- V46 changes who reaches the clear. **PR:** one. **Brief:** about 10 lines.

### Task V70: the clear of a key's OLH takes a null write's data and leaves its tails

**Part of V69** (the owner, 2026-12-25), whose section binds the group.

Found on 2026-12-23 by T-12's schedules, on a cluster of each release. V49 changes this clear's index op and leaves the
state as it is: the same seeds end alike on its branch.

- **Layer:** driver. **Cluster:** yes, both releases.
- **Files:** `internal/driver/olh_head.go` (`finishOLHLog`, `clearOLHHead`), `internal/driver/olh.go`
  (`clearVersionlessOLH`), specs; `docs/differences.md`.
- **Security boundary:** yes, the request path: it removes a head. Adversarial review applies (PP-14).
- **Why.** The key's only version is the null one, and a DELETE of it, or a GET's replay of one, has removed the data
  and not completed that yet. A PUT lands its data, waits in vain for the pending removal, takes its pending attr back
  and answers 503. The replay goes on and clears the key's OLH. The clear is guarded on the OLH and on no pending attr,
  and compares the write tag only where the replay had read null data. So it removes the head with the PUT's data, and
  the tails stay in the data pool, named by nothing. The PUT's index entry stays too, counted and listed nowhere.
  The next PUT of the key takes that entry's place, and the shard still counts the one before it.
  Nothing acknowledged is lost. A clear that takes null data knowingly, that of a write whose completion failed, leaves
  its tails as well. radosgw's clear compares no more (registry, "radosgw's clear_olh removes the data of a null
  PutObject that has not linked yet"). The leak is rgw-go's alone: radosgw's PUT fails there with 404 and removes its own
  tails, where rgw-go's 503 leaves the data stored for the client's next try. V69 says how often.
- **Decision:** the clear always compares the head's write tag: the one read, or none once the replay took the data.
- **Behaviour:**
  1. A clear never removes null data that landed since its replay read the head. It is refused as by a pending attr, and
     the head and the log stay for the next replay. That one takes the data as the removal it still reads, its tails
     queued. Once V68 has merged it passes over that removal, and a later pass lists the data from the PUT's record, as
     it does today on a key with another version.
  2. Null data that a clear does take has its tails queued under its tail tag.
  3. A clear that nothing races sends the same ops, with one compare more in the head's removal.
- **Tried** in a scratch tree, on clusters of both releases, without the second behaviour: the compare ended the leak,
  step by step and in both seeds that had met it.
- **Specs,** on a cluster of each release with T-12's wrapper: the DELETE held after its removal's head op, a PutObject,
  a CopyObject and a CompleteMultipartUpload run to their 503, the DELETE let go; the same with a GET's replay; with the
  write still waiting; with one that stopped before its link. After each, and after the passes over the bucket's
  records, every tail is named by a head or queued, and the stats are right. A write whose completion failed, then the
  clear: its tails are queued. **Breaks:** no compare without null data; the tag as read before the removal; the tails
  not queued.
- **s3-tests (PP-19):** none: the race needs steps held apart.
- **Exclusions and registry:** `docs/differences.md`: "The clear of a key's OLH leaves the tails of a null write answered
  503" goes, and "A refused versioned removal re-links the version, unless a newer null write owns the null key", what it
  says of the clear; the registry entry's **rgw-go** line.
- V49 changes the same clear, and V46 who reaches it. **PR:** one. **Brief:** about 15 lines.

### Task V71: a DELETE answered 204 leaves an object whose attributes another request wrote meanwhile

Found on 2026-12-23 by T-12's schedules, on a cluster of each release. It takes no failure, only two requests that
overlap, and nothing removes the object later.

- **Layer:** driver and op. **Cluster:** yes, both releases.
- **Files:** `internal/driver/delete.go` (`deleteObject`), `internal/driver/delete_null.go` (`removeNullOnce`),
  `internal/driver/delete_versioned.go` (`refusedRemoval`), `internal/driver/olh_cond.go` (`errNullWriteInFlight`),
  `internal/op/objectlock.go` (`deleteUnderLock`), specs; `docs/differences.md`.
- **Security boundary:** yes, the request path: it removes a head. Adversarial review applies (PP-14).
- **Why.** On a bucket never versioned:
  1. A DELETE reads the head and prepares its index entry.
  2. A PutObjectTagging runs whole and answers 200. It leaves the data and gives the head a new write tag.
  3. The DELETE's removal compares the write tag it read, is refused and cancels its index entry. The store answers
     ConcurrentModification, which DeleteObject renders as 204 (`internal/op/deleteobject.go:185`).
  - The object is still stored, listed and served, and nothing is pending that would remove it. DeleteObjects names the
    key among its errors, so there the client knows.
  - It is no rare race. Beside one client that wrote the key's tags in a loop, 55 to 81 of 100 DELETEs were answered 204
    and left the object, in six runs over both releases, with nothing held apart.
  - A copy of the object onto itself and a lifecycle transition do the same; both were run. PutObjectAcl and
    DeleteObjectTagging write the head by the same call as PutObjectTagging (`SetObjectAttrs`,
    `internal/driver/attrs.go:87`), so by reading they do too.
  - **On a suspended bucket** a DELETE of the null version does it where it has a condition: `DELETE k` with an
    `If-Match`, `*` too, and `DELETE k?versionId=null` with one that names the ETag. Its removal is then held to the
    head on which the condition was judged. A tag write that had read the head before makes the replay refuse it, the
    version is listed again, and the client is told 204 although the condition still holds. That was run by hand orders.
    Beside tag writes in a loop, `DELETE k` was refused as often, but the key ended under its null delete marker each
    time. In 3 of 260 such refusals on Squid the null version's data was still there beside the marker, read right after
    the answer; whether that lasts is not known. Without a condition the replay takes the head as it is, and a DELETE of a named version does too: both
    removed what they were to remove.
  - **A conditional DELETE after a null PUT that stopped,** on a suspended bucket, is told 204 and does nothing. The PUT
    has written its data and not linked it, and a named version is still current. `DELETE k` with that version's ETag
    waits for the PUT, gives up (`errNullWriteInFlight`) and is answered 204. The version is still current and served.
    Run by a hand order on both releases.
  - The compare is right, and v19.2.7 and v20.2.4 have none: they remove the object here, and a newer PUT's data
    too (`docs/differences.md`, "Delete conditions are Tentacle's, and a delete is guarded, on both releases"). What is
    wrong is to take every refusal for another write that won. V44 mended the same mistake for a PUT.
- **Decision:** a refused removal reads the head again. While the head holds the data that the DELETE judged, by V44's
  test (`replacedData`), no write won, and the DELETE begins again on the head as it is now. The loop is the store's,
  below `deleteUnderLock`, for a delete that its caller holds to no state (neither `AssertEpoch` nor `Expect`), on a bucket
  of any versioning state. One that is held keeps the loop it has: `deleteUnderLock`'s for a lock or a policy's tags, the
  next pass for lifecycle.
  - So each delete has one loop. The store never tries a held one again, and `deleteUnderLock` returns at once from one
    it does not hold.
  - Not `deleteUnderLock` widened to every DELETE: it would have to read the object first to hold the removal to it, one
    read more for each DELETE that nothing races. The store has read the head already, and its refusal hands the loop
    the head that the round judged.
  - V44's test takes a write of the same bytes for the same data where it is not told an ETag of the asker's own. That
    is right for a DELETE: the two overlap, so the DELETE may come second.
- **Behaviour:**
  1. A DELETE answered 204 leaves nothing of the object it read, unless another write replaced it while the DELETE
     ran. Then it answers 204 as today and the replacement stands.
  2. Each round judges everything again that the first one judged:
     - `If-Match`, the size and both times, on the head as that round read it: 412 where one no longer holds;
     - a policy's tags, a retention and a legal hold in `deleteUnderLock`, as today: one that lands during the DELETE
       refuses it;
     - the bucket's record, read past the cache before the store's second round, as `deleteUnderOLH` reads it. A bucket
       whose versioning has been set since answers `ErrVersioningSet`, on which `deleteUnderLock` begins again under
       the new record, with its MFA and lock checks. A lock that the DELETE's own record does not show can only have
       landed on such a bucket.
  3. The rounds are bounded, the store's by `olhAttempts` as V44's are, `deleteUnderLock`'s by `removalRetries`. Past
     them the answer is SlowDown and the object is whole, never 204. Today `deleteUnderLock` answers a delete held for a
     lock the refusal itself, which is 204 for DeleteObject.
  4. DeleteObjects takes the same path. The key's error goes with the race. It stays for a head that another write
     replaced, and is SlowDown past the rounds.
  5. On a suspended bucket the next round begins once `refusedRemoval` has listed the version again.
  6. On a bucket never versioned whose key has an OLH head, `removeNull`'s own loop asks V44's test too, where today it
     goes on only while the write tag stands. By reading.
  7. Lifecycle does not try again: a rule chose the object by its tags, size or age, and the next pass judges those
     anew. A pass reports such an object as it does today, with a debug line that it was written since its read, and
     sends no event.
  8. A DELETE that nothing races sends the operations it sends today.
- **Who meets a refused removal,** at 83904ff1eb8. This task's, where a client is told 204:
  - `internal/op/deleteobject.go:185` says it, for every refusal. `internal/op/objectlock.go:144` hands one up after its
    last round.
  - `internal/driver/delete.go:104`, the unversioned removal. `internal/driver/delete_null.go:187`, the same over an
    OLH head. `internal/driver/delete_versioned.go:209`, the null version's with a condition.
  - `internal/driver/olh_cond.go:279`, a null write in flight that the condition was not judged on: SlowDown at once.
    The DELETE has already waited out its backoffs for that write, so another round would only wait again.
  - `internal/driver/olh.go:1773`, a removal that another replay kept, with the version still stored: tried again.
    `internal/driver/olh.go:725`, an unlink that was refused 100 times, with nothing removed: SlowDown. Both by reading.

  These report it as an error, and only meet it less often:
  - `internal/op/deleteobjects.go:447`, the key's error.
  - `internal/op/adminbucket.go:997`, the admin API's object removal: 409.
  - `internal/op/adminpurge.go:203` and `:212`: the bucket removal with purge stops with 409, and goes on when it is
    sent again.

  These are right as they are:
  - `internal/driver/lc_actions.go:148`, `:338` and `:691`, lifecycle, Behaviour 7.
    `internal/driver/lc_transition.go:174` is a transition that skips, no removal.
  - `internal/driver/purge_finish.go:743`, what an earlier removal left: a loop of its own, then an error.
  - `internal/driver/mp_abort.go:866`, a completion's head that its abort removes: the abort answers an error.
    `internal/driver/mp_hold.go:192`, the same head removed by its completion, which answers an error either way.
  - `internal/driver/mp_cleanup.go:1062`, an upload's meta object, compared by its version: its callers try again.
  - `internal/driver/mp_part.go:311`, the head of a part that failed: compares nothing. A part that a later one
    replaced goes to the garbage collector by name, and a copy never removes its source.
- **Tried** in a scratch tree, on clusters of both releases, on a bucket never versioned: with the loop around the
  unversioned removal, without the record's read, the DELETE removed the object beside a tag write, a copy onto itself
  and a transition, in the orders set by hand that left it before. Beside one, four and eight clients that wrote its
  tags in a loop, 300 DELETEs on each release left none and answered none SlowDown. The suspended bucket's case was run
  without a mend only.
- **Specs,** on a cluster of each release with T-12's wrapper, the DELETE held before its head's removal:
  - PutObjectTagging, PutObjectAcl, a copy onto itself that keeps its tails and one of a short object, and a
    transition, each run whole beside a DeleteObject, a key of a DeleteObjects, the admin API's removal and a purge:
    the answer of a removal, nothing stored or listed, the stats right, the tails queued once.
  - The same on a key with an OLH head on a bucket never versioned.
  - On a suspended bucket, a tag write that read the null version before the DELETE, landing before its removal: both
    DELETEs, each without a condition, with `*` and with the ETag. The version is gone, the one below or the marker
    current, and the log empty. The null version's data does not stay beside the marker.
  - A null PUT stopped before its link, then `DELETE k` with the ETag of the named version current: SlowDown, and the
    version current. Once the PUT's pending attr has expired, the same DELETE goes through.
  - A PUT of other data: 204, the PUT's data served and listed, the key's error in DeleteObjects.
  - `If-Match` and the size beside a tag write: removed. The last-modified time beside a copy onto itself: 412, the
    object kept.
  - A tag that a policy's Deny names, and a legal hold on a version, landing in between: 403, the object kept. A bucket
    whose versioning, lock and hold are all set in between: nothing of the data removed.
  - A tag write before every round: SlowDown and the object whole, for a plain DELETE, for one with a condition and for
    one held to a lock.
  - Lifecycle's expiration by a tag, the tag taken away in between: the object stays, with no event.
  - The hand orders of `make check-schedules`, whose known-defect line for V71 goes with this task.
  - **Breaks:** no second round; every refusal tried again; the second round without the conditions, and without the
    record's read; the loop kept for a held delete, which the count of head operations shows; 204 past the rounds;
    lifecycle's removal tried again.
- **s3-tests (PP-19):** yes, on a bucket never versioned. One client writes an object's tags in a loop, another deletes
  it, 50 times over: a key whose DELETE was answered 204 is gone once the tag writes have ended. No step is timed. No
  order of the two leaves the object, so the test does not fail on a gateway that is right, and at the rates above one
  without the mend does not pass it. None for the suspended bucket, whose key ended as deleted in every free run.
- **Exclusions and registry:** `docs/differences.md`: in "Delete conditions are Tentacle's, and a delete is guarded, on
  both releases" the known gap goes and the bound's SlowDown comes; "DeleteObjects checks s3:BypassGovernanceRetention
  for each key, on the key's ARN" still gives 204 past the third round. The registry has v19.2.6's form under
  "radosgw's DeleteObject removes the head without checking its write tag".
- **Taken over from C22:** `errKeptStored`, in the list above, is tried again and past the rounds is SlowDown.
- It uses V44's test. **PR:** one. **Brief:** about 25 lines.

### Task V72: a DELETE of the null version of a key whose OLH head is lost removes it

Found on 2026-12-24 by T-12's group 8, on a cluster of each release, while it wrote a spec for V49's guard. V49 brought
it (0b31820a5d5).

- **Layer:** driver. **Cluster:** yes, both releases.
- **Files:** `internal/driver/olh.go` (`unlinkVersion`), `internal/driver/olh_stranded.go` (`clearLeftOLH`), specs;
  `docs/differences.md`.
- **Security boundary:** yes, the request path: it removes a version. Adversarial review applies (PP-14).
- **What happens.** A key lists the null version, with data, and a named version. Its OLH head is lost, and the null
  version's data with it, since the two are one object. The index still has the key's OLH entry, which holds a version.
  - `DELETE k?versionId=null` sends its unlink 100 times, each refused, and the store answers ConcurrentModification.
    DeleteObject renders that as 204 (`internal/op/deleteobject.go:185`), and the version stays listed. Every later
    DELETE does the same.
  - It is so whether the null version is the current one or lies below a named one, on a suspended bucket and on one
    whose versioning is enabled again, and with `If-Match: *`.
  - By reading, DeleteObjects names the key among its errors, a bucket removal with purge stops at the version, and the
    bucket cannot be emptied through S3.
- **When.** The specs removed the head by hand. No order of requests that leaves the state is known, and none was
  searched for, so what is known to bring it is the loss of the object. Nothing acknowledged is lost by the defect
  itself: the data was gone before.
- **Why,** at 2191f96080a:
  1. The unlink of null data over a head without an OLH tag compares that the key has no OLH entry
     (`internal/driver/olh.go:667-672`). V49 added that for an entry that a clear has yet to take, in which the class
     would log a removal that no replay can read.
  2. Here the entry holds a version, so the compare fails. `clearLeftOLH` finds that and answers that the entry is to
     stay (`internal/driver/olh_stranded.go:150`), so that the next attempt goes without the compare
     (`internal/driver/olh.go:720-723`).
  3. But the refused attempt has cancelled its modification first (`internal/driver/olh.go:714`). The cancel removes the
     head that the attempt's own init made, as it has no `olh.info` (`internal/driver/olh_head.go:239-245`). The next
     attempt finds no tag again and sets the compare again, and so on to the last.
  - Over a plain head that is still there the cancel leaves the head with its new tag, and the second attempt goes
    through. A null delete marker's unlink has no such compare; group 8's spec "removes the null delete marker of a key
    whose OLH head was lost and keeps its version" holds that.
- **radosgw** removes the version at both tags. Its unlink inits the head and sends the class's call with no compare of
  the OLH entry ([rgw_rados.cc:8797-8822](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/driver/rados/rgw_rados.cc#L8797-L8822) and
  [rgw_rados.cc:8210-8214](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/driver/rados/rgw_rados.cc#L8210-L8214);
  [rgw_rados.cc:9543-9568](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/driver/rados/rgw_rados.cc#L9543-L9568) and
  [rgw_rados.cc:8956-8960](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/driver/rados/rgw_rados.cc#L8956-L8960)).
  The class takes the version out of the list and, where it was the current one, makes the next one current, whatever
  tag the call carries
  ([cls_rgw.cc:1936-1984](https://github.com/ceph/ceph/blob/v19.2.7/src/cls/rgw/cls_rgw.cc#L1936-L1984),
  [cls_rgw.cc:2083-2131](https://github.com/ceph/ceph/blob/v20.2.4/src/cls/rgw/cls_rgw.cc#L2083-L2131)).
  Run with a real radosgw of each release, the null version current and not: the other versions stay listed and the
  OLH entry names the newest of them.
- **Decision:** what `clearLeftOLH` found holds for the attempts that follow, tied to the entry it was found on. An
  entry that it leaves is compared as it was read, in place of the compare that there is none. A refusal has the entry
  read and judged again.
  - Not a verdict that is only remembered. Another DELETE can take the entry's last version between two attempts, and an
    unlink that compares nothing would then log its removal in an entry that waits for its clear, which is what V49
    ended. By reading.
- **Behaviour:**
  1. A DELETE of a null version whose OLH head is lost takes it out of the listing. The key's other versions stay, and
     its OLH entry names the newest of them, as a radosgw's DELETE leaves it.
  2. Over an entry that waits for its clear, the DELETE clears it first, as today, on whichever attempt it meets it.
  3. A DELETE whose first unlink is not refused sends the operations it sends today.
- **Not in this task:** a GET of the key itself. It finds no object before the DELETE and after it, beside a radosgw too:
  the head that the DELETE's init makes carries a tag of its own, so no replay reads the entry's log. A DELETE with an
  `If-Match` that names an ETag has no head to be judged on. It is refused before its first unlink
  (`internal/driver/delete_versioned.go:685`) and stays so.
- **Tried** in a scratch tree of 2191f96080a, on clusters of both releases, with the verdict only remembered: the second
  unlink landed, and the listing and the OLH entry were a radosgw's.
- **Specs,** on a cluster of each release, beside group 8's in `internal/driver/olh_clear_test.go`:
  - The head removed under a null version that is current, and under one below a named version. A DELETE of it on a
    suspended bucket, on one enabled again and with `If-Match: *`: the version gone from the listing, the others
    listed, the entry at the newest, two unlinks sent. The same state after a real radosgw's DELETE.
  - The key's other version deleted between the first attempt and the second: the null version gone, and no entry left
    that waits for its clear with a removal logged in it.
  - The plain head that is still there, and the entry that waits for its clear: V49's specs, unchanged.
  - **Breaks:** the compare set anew at every attempt, which is today's code; no compare after the verdict; the verdict
    kept once its entry has changed.
- **s3-tests (PP-19):** none: no client can cause the state.
- **Exclusions and registry:** `docs/differences.md`: in "A clear of a key's OLH keeps the entry of a null write that
  lands beside it" the known gap goes.
- C25, by reading, does not mend this. V71 has an unlink refused 100 times answered SlowDown. **PR:** one. **Brief:**
  about 12 lines.

### Task V73: a conditional write to a key whose versions are listed above its OLH entry is checked on every write

Found on 2026-12-24 by C25 and its review, on a cluster of each release. Main has all three, the first at more
schedules.

- **Layer:** driver. **Cluster:** yes, both releases.
- **Files:** `internal/driver/olh_cond.go` (`checkOLHLink`, `linkVoid`), `internal/driver/olh_behind.go`, specs;
  `docs/differences.md`.
- **Security boundary:** yes, the request path: it decides a write's condition. Adversarial review applies (PP-14).
- **The state:** a radosgw's failed clear took the key's OLH entry and a radosgw wrote the key since (C25), so the
  class links at epochs below those of the versions the key already lists. Only a radosgw's failed clear brings it.
- **What a client loses:**
  1. An update. Two PUTs with the same `If-Match` overlap, both answer 200, and one replaces the other unseen. Two
     conditional deletes do the same. A whole key refuses one of them.
  2. The read of an acknowledged write. Once a replay has brought `olh.ver` down to the entry, PUT B answers 200, and
     a conditional PUT or DELETE A linked before B's check is refused 412. A's unlink has the class make the newest
     listed version current, an old one, so B is stored and listed and not read.
  3. Space. A conditional write that meets an unconditional one's second link answers 412 and leaves its own version
     listed, not current.
- **Why:** `linkVoid` reads the list from its top down to the version the condition matched and judges what stands
  above it. Here every new link stands below, the writer's own among them. So the check misses the other write, or
  misses its own version and does not take it back.
- **To settle first:** what the check compares in place of the list's order. The OLH entry's log holds both links in
  the order they landed until a replay trims it. A radosgw's write that no read shows must not void a condition (C20).
- **Behaviour:**
  1. Of two conditional writes whose conditions name one state, one succeeds at most.
  2. A refused write leaves no version, and the key reads as the write that was answered 200.
  3. A conditional write to a key whose entry is whole sends the ops it sends today.
- **Specs:** on both releases: pairs of conditional PUTs and deletes, and of a conditional and an unconditional write,
  the second run whole before each request of the first, on a key behind and on one whose `olh.ver` a replay has
  lowered; the ops of a whole key's.
- **s3-tests (PP-19):** none: no client can cause the state.
- **Exclusions and registry:** `docs/differences.md`, "A versioned write whose key's OLH entry is behind its OLH head
  reads as written": what stays open under a condition goes.
- **First step, once C26 is in:** run the three again. Where C26 has a link listed above every version the key lists, the
  check's walk from the top meets it, and what is left may be small.
- **PR:** one. **Brief:** about 25 lines.

### Task V74: a delete by version id leaves a key behind its OLH head reading as its newest write

Found on 2026-12-24 by C25 and its review, on a cluster of each release. Main has all four.

- **Layer:** driver. **Cluster:** yes, both releases.
- **Files:** `internal/driver/olh.go` (`unlinkVersion`, `finishOLHModification`), `internal/driver/olh_behind.go`, the
  store's DeleteObjects, specs; `docs/differences.md`, `docs/ceph-upstream-bugs.md`.
- **Security boundary:** yes, the request path. Adversarial review applies (PP-14).
- **The state:** V73's.
- **What a client loses:**
  1. The read of an acknowledged write. PUT A is linked; another client's PUT and its DELETE by id of that new version
     both complete; A answers 200 and the key reads as an older version. A stays listed.
  2. The read of what is stored. A DELETE by id of the version the key reads as, or of the radosgw's, answers 204 and
     the key reads 404 with versions stored.
  3. An acknowledged delete. A DeleteObjects names the key, then a version that is a noncurrent delete marker or is not
     there. The marker is answered as written, and the key keeps reading as before. On a whole key the next read is 404.
  4. The read of a completed upload. A CompleteMultipartUpload stops between its two links. Then either any request that
     replays the key takes its first link off the log, or the link stays there and a delete by id of a version linked
     since has the class name an older one. The retry answers 200 and the key reads as an older version.
- **Why:** the class promotes the version listed first, whatever was linked last, and logs that below `olh.ver`, where
  every replay passes over it. rgw-go lifts an unlink only for a delete marker that waits in the log. In 1 the promoted
  version is the one the head names already, so A's writer finds nothing to lift. In 3 the unlink logs nothing.
- **To settle first:**
  1. Whether every unlink that finds itself behind may lift. C25 tried it: 2 is mended, and 14 of `olh_heal_test.go`'s
     specs change their cost.
  2. How A's writer learns in 1 that its version was passed over by a promotion and not by a later write.
  3. What tells the retry in 4 that its version is the newest. The entry's name does not: a delete by id may have
     chosen the version from the list, below one the head names. C25 asks for both the name and the completion's link in
     the log (`showLinked`). A replay removes the link, and a delete by id renames the entry while the link stands.
- **Behaviour:** after a DELETE by id, or a DeleteObjects, that answered success, the key reads as the newest write that
  is still stored. A delete on a key whose entry is whole sends the ops it sends today.
- **Specs:** on both releases, the schedules above, 4 both ways, the DELETE run whole before each request of the PUT, and
  the ops of a whole key's delete.
- **s3-tests (PP-19):** none: no client can cause the state.
- **Exclusions and registry:** `docs/differences.md`, the same entry: its lines on deletes by version id and on
  DeleteObjects go.
- C26 settles the list's order that the class promotes by. **PR:** one. **Brief:** about 25 lines.

### Task V75: a key whose OLH head is gone while its OLH entry stands takes writes again

Found on 2026-12-25 by C25's third review, in seeds 20082 and 11057 of its sweep on Tentacle, and reduced by C25 on a
cluster of each release. Main has it, and so does radosgw.

- **Layer:** driver. **Cluster:** yes, both releases.
- **Files:** `internal/driver/olh.go` (`setOLH`, `unlinkVersion`), `internal/driver/olh_head.go`
  (`olhCancelModification`), specs; `docs/differences.md`, `docs/ceph-upstream-bugs.md`.
- **Security boundary:** yes, the request path. Adversarial review applies (PP-14).
- **The state:** the index's OLH entry stands, not marked for removal, and the key has no OLH head. Two ways lead to
  it, on both releases:
  1. With radosgws alone. The gateway of a key's first versioned PUT dies between its link and its replay. After
     `rgw_olh_pending_timeout_sec` (an hour) a GET takes the expired pending attr off the head. The link of any later
     PUT then fails, and its cancel removes the head.
  2. The review's. An rgw-go PUT stops before its replay, the OLH entry is lost, and a radosgw deletes that version by
     id. A second write stops before its replay, and its version is deleted by id once its pending attr has expired.
     The second write may be a PUT or a completion, and either gateway may do each step.
- **What a client loses:** every PUT of the key, of either gateway, is answered 404 NoSuchKey. A radosgw's plain
  DELETE is answered 204 and writes no marker. In way 1 a DELETE by id of the listed version frees the key. In way 2
  none does: each is answered 204 and changes nothing. A GET frees it in neither. Nor does radosgw-admin's `bucket
  check olh --fix`, which finds nothing wrong.
- **Why:** `olh_cancel_modification` removes a head that has no `olh.info` and no pending attr, and never asks whether
  the index's entry holds that head's tag. Each later link then makes a head with a new tag, which the class refuses
  with ECANCELED. `set_olh` cancels before it repairs, so the cancel removes the new head and `repair_olh` finds none.
  `setOLH` has the same order.
- **To settle first:**
  1. The order in `setOLH`. C25 tried the repair before the cancel, while the attempt's own head stands: an rgw-go PUT
     then frees the key in both ways, on both releases, and radosgw's PUTs succeed after it.
  2. The same order in `unlinkVersion`, and what a DELETE by id does in way 2, where the class answers ENOENT because
     the version it would promote is listed without an instance entry.
  3. How rgw-go's cancel learns that the entry still holds the head's tag, so that rgw-go never makes the state, and
     what that read costs a write that fails.
- **Behaviour:**
  1. A PUT, a completion or a plain DELETE of a key in the state succeeds, the key reads as it wrote, and a radosgw's
     next PUT succeeds.
  2. An rgw-go write whose link fails leaves the head while the index's entry holds its tag.
  3. A write whose link the class takes sends the ops it sends today.
- **Specs:** on both releases: both ways into the state, then each of the writes above by rgw-go and a PUT by a radosgw;
  a failed link in place of the last step of way 1, by rgw-go; the ops of a whole key's write.
- **s3-tests (PP-19):** none: no client is known to cause the state.
- **Exclusions and registry:** `docs/differences.md`, a new entry: radosgw refuses the write. The registry's "radosgw's
  cancelled link removes an OLH head the index still names, and every later PUT of the key is 404".
- **PR:** one. **Brief:** about 25 lines.

### Task V76: a null write that gives way while a pass settles the key's record is left in no listing for good

Found on 2026-12-25 by T-12's schedules: seed 4639 of the family "beside a write whose gateway's clock is behind", one in
6,000, on both releases. T-12 then held the steps in order on a cluster of each release, with one clock for every gateway:
the skew is not needed. Main has it.

- **Layer:** driver. **Cluster:** yes, both releases.
- **Files:** `internal/driver/logged_removal.go` (`finishNullRemoval`) or `internal/driver/unlisted.go`
  (`recordUnlisted`), by the decision below; `internal/driver/schedule_known_integration_test.go`, specs;
  `docs/differences.md`.
- **Security boundary:** yes, the request path. Adversarial review applies (PP-14).
- **The order,** on a suspended bucket, on a key with a named version v1, every step rgw-go's:
  1. A DELETE of the null version, D, prepares its DEL and stalls before it removes the head, until the record of step 2
     has settled (512 s, `unlistedSettle`). Since V28, D is a delete whose lock is decided (`DeleteParams.LockDecided`): an
     admin removal, or an S3 delete judged again. A first S3 delete under a record without object lock is held to the
     write tag that it read, so at step 5 it lists the null version again instead, and the order does not reach the fault.
  2. The null PUT that D was sent to remove waits for that DEL, gives way, answers 503 and records the null version with
     D's DEL. A GET's replay removes its data and trims the log.
  3. A lifecycle pass, or a bucket delete, reads the head without data and claims the record.
  4. A second null PUT, X, stores its data and completes its index entry, waits, gives way to the same DEL and answers
     503.
  5. D goes on. The write tag refuses its removal of X's data, it cancels its DEL and answers 204.
  6. The pass reads the entry, finds no DEL on it, and removes the record.
- **How rare:** besides D's stall, the pass must stand still between steps 3 and 6 for X's whole wait, 318 ms or more. No
  gateway need stop.
- **Why:** X's record would say what the record says already, and `recordUnlisted` writes nothing when a merge changes
  nothing. So the pass's claim stands, and nothing tells the pass of X. `finishNullRemoval` then takes an entry that exists
  with no DEL for one that is no stopped removal's and answers done, and `settleListed` removes the record.
- **What a client sees,** alike on both releases and through both gateways:
  - X was answered 503, and its data stays. A GET of the key answers v1. A GET of `versionId=null` answers 200 with X's
    data. Neither ListObjects nor ListObjectVersions shows the null version.
  - Later passes find no record and change nothing. By reading, no lifecycle rule can expire the version, since the rules
    act on what is listed. The bucket's stats count it.
  - A later null PUT replaces it and is listed. A DELETE of the key while the bucket is suspended, and a DELETE of
    `versionId=null`, remove it.
  - Once every listed version is deleted by id through rgw-go, the listings are empty and a GET of `versionId=null` still
    answers 200. rgw-go's DeleteBucket answers 409 BucketNotEmpty over an empty listing. radosgw's answers 204 and leaves
    the object in the data pool (the registry's "radosgw's bucket delete leaves the objects of a version no listing
    shows"). When it is radosgw that deletes the last listed version, the head goes too.
- **No acknowledged request is undone.** In no run did X's data come back as the key's current content after a later write
  or delete was acknowledged. The runs were a null PUT and a PUT with the bucket enabled again, a DELETE of the key with
  the bucket suspended and enabled, a DELETE of the null version and of v1, and two conditional DELETEs that were refused.
  A refused DELETE of the null version under a newer marker lists X's data again, noncurrent, below v1.
- **radosgw:** by reading, it has no such record, no pass over one and no give-way, so radosgws alone cannot bring the
  state in this way, and none can stand in the pass's place. A radosgw's PUT in X's place, run, links its version and
  answers 200. No registry entry.
- **To settle first:** which of the two mends it, or both.
  1. The pass. `finishNullRemoval`, at an entry that exists with no DEL, reads the head again and answers not done when it
     holds null data, so the claim is given back and the next pass lists the version. X completes its entry after its data
     lands, so a pass that sees the entry sees the data. T-12 tried this: seeds 3000 to 5999, 4639 among them, are green in
     each of the seven families of a stopped removal, and so are the specs of a null write's first link, on both releases.
     It costs one read, in this case only.
  2. The write. A give-way that finds the record claimed rewrites it without the claim, so that the pass's compare fails.
     It covers any reader that drops a claimed record, and costs a write only while a claim stands. Not tried.

  Before the first is taken alone, check the other ways `settleListed` removes a claimed record, with data stored when the
  pass first read the head, for an X that gives way meanwhile.
- **Behaviour:**
  1. After the order above, the next pass lists the null version, noncurrent, and removes the record.
  2. A pass never removes the record of a null version that is stored and in no listing.
  3. A give-way that changes nothing in a record no reader has claimed still writes nothing.
  4. A pass over a removal that did stop, and one over a version listed already, send the ops they send today.
- **Specs:** on both releases: the order above, held step by step, then the next pass, both gateways' listings, and a
  DeleteBucket once every version they show is deleted; X's give-way before the claim, and after the record is gone; the
  ops of Behaviours 3 and 4. The fix takes out T-12's excuse for V76 (`knownDefects`), and `make check-schedules` is green
  at its default without it.
- **s3-tests (PP-19):** none: the order needs steps held apart.
- **Exclusions and registry:** `docs/differences.md`, "Lifecycle and a bucket delete list again a version a replay left
  unlisted": what a pass does when a null write has given way under its claim.
- The schedules of T-12's step 2 find it, and this task takes out their excuse. V70 changes the clear that can take X's
  data. **PR:** one. **Brief:** about 20 lines.

### Task V77: a null completion that gave way to a delete is listed again without its client

**What is left since V79:** the order below with a radosgw's DELETE as D. The op tag of an rgw-go DELETE tells the data it
read, so the next pass sees that the completion's is later, trims the removal and lists the version, which is the first of
the two answers under "To settle first". The held order in `internal/driver/schedule_known_integration_test.go` ends without
a fault.

Found on 2026-12-25 by T-12's schedules: seed 6435 of the family of a head write carried out twice, on a suspended bucket.
The orders below were then held on a cluster of each release. Main has it.

- **Layer:** driver. **Cluster:** yes, both releases.
- **Files:** `internal/driver/logged_removal.go` (`replayJudged`), `internal/driver/link_removal.go`
  (`clearStaleRemovals`), `internal/driver/mp_abort.go` (`recordedCompletionHeld`);
  `internal/driver/schedule_known_integration_test.go`, specs; `docs/differences.md`.
- **Security boundary:** yes, the request path. Adversarial review applies (PP-14).
- **The order,** on a suspended bucket whose key has a null version:
  1. A CompleteMultipartUpload, W, has read the key and is about to write its head.
  2. A DELETE of the null version, D, by either gateway, logs its removal and prepares its DEL. It stalls before its index
     completion.
  3. W writes its head, completes its index entry, waits for D's DEL, gives way, records the null version and answers 503.
  4. D goes on after W's last read of the entry. The class refuses its completion, it cancels its DEL and answers 204.
- **It takes neither a write carried out twice nor a lost reply.** One landing of the head is enough. Seed 6435 has a second
  one, and its writer is a completion too. With the reply lost, W answered 408 and nothing of it stayed.
- **How rare:** D must stall for W's whole wait, 318 ms or more, and end within the few reads after it. When it ends sooner,
  W links and answers 200.
- **Why:** the record is not lost, and every pass reads it. D's removal is still in the key's OLH log, logged no earlier than
  W's data, so the pass takes the data for the removal's. For a PUT it carries the removal out. For a completion it stops
  (`recordedCompletionHeld`), since the upload's retry and abort need the head as it is, and leaves the record to the next
  pass, which does the same. Only W's client, or another write or delete of the key, ends that.
- **What a client sees,** alike on both releases. A D of either gateway leaves the same state; the later requests were run
  after rgw-go's:
  - A GET of the key and one of `versionId=null` answer 200 with W's whole data, through both gateways. No listing shows
    the version. The GC takes nothing.
  - W sent again answers 200 and the version is listed. W's abort answers 204, and the next pass removes the data.
  - A later null PUT, a DELETE of the key, a DELETE of `versionId=null` and a PUT with the bucket enabled again, by
    either gateway, each take W's data away. The next pass drops the record.
  - rgw-go's DeleteBucket answers 409 BucketNotEmpty over an empty listing, but aborts the upload, and a second one answers
    204. radosgw's answers 204 at once and leaves the head in the data pool (the registry's "radosgw's bucket delete leaves
    the objects of a version no listing shows").
- **No acknowledged data is lost,** and no acknowledged delete is undone: W and D overlap, so either may come last. One
  acknowledged request is undone. A PutObjectTagging of the unlisted version answers 200 and moves its write tag, the
  pass then no longer sees a completion's head, and it removes the version with its tags.
- **radosgw:** by reading, it has no such wait, record or pass: its write links whatever DEL is pending. No registry entry.
- **To settle first:** what the pass does with the data.
  1. List it, and trim D's removal without carrying it out, as the pass does for data newer than the removal. Recommended:
     W's client was told to send it again, and the retry stays right. Tried in a throwaway copy, with WP-60's trial, on both
     releases: the next pass lists the version and drops the record. The retry then answers 200, the abort 204 with the
     object kept, the tags stay, and both gateways' DeleteBucket answer 409 over a listing that shows why.
  2. Carry the removal out, as for a PUT: one rule for every null write, and the listing of the key's uploads goes. But it
     frees parts of an upload that still stands, and a radosgw's retry would answer 200 over them. Not tried.

  Before the first is taken, show that no delete answered 204 before W began is undone by it: T-12's families with a
  completion, 6,000 seeds each, on both releases.
- **Behaviour:**
  1. After the order above, the next pass lists the null version and removes the record, with no request from W's client.
  2. W sent again afterwards answers 200 and its abort 204, with the version listed and whole after the GC.
  3. An attribute write of the version before the pass changes neither.
  4. A pass that finds a DEL still pending past the tag timeout, on a head a completion wrote, fences the head and cancels
     the DEL as for a PUT's. WP-60 makes that safe, since the new tag no longer takes the upload's exits away.
  5. A PUT's data, and a purge, are treated as today.
- **Specs:** on both releases, for a D of each gateway, on a key whose head is plain and on one with an OLH: the order above,
  held step by step, then the pass, both gateways' listings, the retry, the abort and a DeleteBucket; a tag write before the
  pass; a D that stopped for good; a pass between W's head write and its give-way. Deliberate breaks: the deferral left in;
  the removal carried out; the DEL canceled with no fence. The fix takes out T-12's excuse for seed 6435 (`knownDefects`),
  if one is in by then.
- **s3-tests (PP-19):** none: the order needs steps held apart.
- **Exclusions and registry:** `docs/differences.md`, "Lifecycle and a bucket delete list again a version a replay left
  unlisted" and "A versioned write whose version a delete removes before its link succeeds", which both say that the pass
  waits for the upload's abort or another write.
- Behaviours 3 and 4 rest on WP-60. The schedules of T-12's step 2 find the fault. V52 deals with the empty object a
  double landing can leave there. **PR:** one. **Brief:** about 20 lines.

### Task V78: a transition beside a delete that is refused leaves an older version current

Found on 2026-12-25 by T-12's schedules: seed 78 of the family "a transition beside deletes", 39 in 3,000 on both releases.
T-12 then held the steps in order on a cluster of each release. Main has it.

- **Layer:** driver. **Cluster:** yes, both releases.
- **Files:** `internal/driver/delete_versioned.go` (`relistVersion`) and `internal/driver/unlisted.go`, or
  `internal/driver/put_versioned.go` (`linkTransition`), by the decision below;
  `internal/driver/schedule_known_integration_test.go`, specs; `docs/differences.md`.
- **Security boundary:** yes, the request path. Adversarial review applies (PP-14).
- **The order,** on a key with the versions v1 and v2, v2 current:
  1. A lifecycle transition of v2, T, has read v2 and the epoch to link it at, which is the OLH entry's.
  2. A delete of v2 that is held to the version it read, D, logs its unlink. The class takes v2 off the list and makes v1
     current at a new epoch.
  3. T writes v2's head, which gets a new write tag. The unlink's landing before or after that write changes nothing.
  4. D's replay finds the new tag, refuses the removal, records v2 as unlisted and trims the log.
  5. T reads the OLH entry. No removal of v2 is left in its log and it names v1, so T links v2 at its old epoch. That
     lists v2 and leaves v1 current.
  6. D's relist finds v2 listed and does nothing. `keepCurrent` does nothing either, since the entry names v1.
- **Why:** each of the two leaves v2's place to the other. The transition links at an old epoch so that it never puts a
  version over one written since, and cannot tell that v1 is current only through an unlink that was refused. The relist
  knows that, but takes a version that is listed for one listed where it belongs.
- **Which deletes:** those held to a state, which are a delete on a bucket with object lock, one whose policy names the
  object's tags, and lifecycle's own. A plain DELETE of a version takes the head as it is, and v2 goes.
- **What a client sees,** alike on both releases, until the key's next write or marker:
  - D is answered an error, or nobody waits for its answer. v2 is stored whole, and listed with IsLatest false above v1.
  - A GET of the key gives v1, though v2 was written after it and nothing removed it. A GET of v2 by its id gives v2.
  - By reading, `If-Match` on the key is judged on v1. No NoncurrentVersionExpiration removes v2 while the state lasts,
    since it keeps the first version that is listed.
- **V71 does not end it.** Its loop is for deletes that are held to no state, and none of those meets this order. A held
  one keeps `deleteUnderLock`'s loop, which already removes v2 on its next try. V71 only turns the answer past that loop's
  rounds into SlowDown. The state is left where no try follows: the client has given up, a retention, a legal hold or a tag
  that landed meanwhile refuses the next try, the rounds are used up, or the delete is lifecycle's, which has one try. Seed
  78 has a client that gave up, and the order held by hand a delete with one try; the others are by reading.
- **radosgw** does not do it, by reading both releases. Its replay removes the version and compares no write tag, so no delete
  is refused over a transition ([rgw_rados.cc:8529-8541](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/driver/rados/rgw_rados.cc#L8529-L8541),
  [rgw_rados.cc:9275-9287](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/driver/rados/rgw_rados.cc#L9275-L9287)).
  Its transition does link at the old epoch, unguarded, whatever a delete did meanwhile
  ([rgw_rados.cc:3369-3375](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/driver/rados/rgw_rados.cc#L3369-L3375),
  [rgw_rados.cc:3490-3496](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/driver/rados/rgw_rados.cc#L3490-L3496)).
  That gives other states, which the registry has: "radosgw's lifecycle transition of a version writes its head unguarded"
  and "radosgw's lifecycle transition hides the current version once another version of its key has been removed". No new
  entry.
- **To settle first:** which of the two puts v2 back.
  1. The relist. Recommended. A round that finds the version listed and not current goes on while it is the newest that
     is listed and the OLH is the one of the unlink, and links it at epoch 0 with the guards of any other relist.
     The reader of the bucket's record has to judge alike, since it drops the record of a version that it finds listed.
     Tried in `relistVersion` alone, on both releases: the order held by hand ends with v2 current, and the schedules
     that meet the state fall from 39 to 14 in 3,000. One of the 14, seed 99, was read: a GET's replay refused the
     removal and recorded v2, T listed it below v1, and D, refused by a legal hold, dropped the record because v2 was
     listed. The other 13 were not read.
  2. The transition, which would link at the entry's epoch when the version was current at its first read and the entry
     now names an older one. It has to know that no delete meant that, which only the bucket's record of unlisted versions
     says. Not tried.
- **Behaviour:**
  1. After the order above v2 is current again, with no further request.
  2. A version that a newer one is listed above, or whose OLH was made again since the unlink, stays where it is.
  3. A delete that lands after the refused one is not undone.
  4. A relist that finds its version current sends the ops it sends today, but for the list's read.
- **Specs:** on both releases: the order above, held step by step, for a delete with one try and for one whose client gives
  up; seed 99's, where a GET's replay records v2; a legal hold that lands before the next try; a write of v3 between steps 5
  and 6; a second delete of v2 there, which is answered 204; the null version in v2's place, on a suspended bucket, whose
  relist is another function (`relistNull`) and which no schedule has drawn. The fix takes out T-12's excuse for V78
  (`knownDefects`), and `make check-schedules` is green at its default without it.
- **s3-tests (PP-19):** none: the order needs steps held apart.
- **Exclusions and registry:** `docs/differences.md`, "A lifecycle transition beside a delete that is refused can leave an
  older version current", goes.
- The schedules of T-12's step 3 find it, and this task takes out their excuse. **PR:** one. **Brief:** about 20 lines.

### Task V79: a removal of the null version that is over takes null data written after it

**No gateway has to stop for it.** The second state below takes no failure. A head op some 30 ms late is enough, and a
null write that was answered 200 is gone for good.

Two states, found on 2026-12-25 by V68 and by the reviews of V68 and V75. Both ask whether a removal in the key's OLH log
is still owed. Main has both. A third, found on 2026-12-26 by V68's second review, follows them.

- **Layer:** driver. **Cluster:** yes, both releases.
- **Files:** `internal/driver/null_completion.go` (`nullSeen`), `internal/driver/olh.go`
  (`bucketOLHIndex.removeVersion`), specs; for the second state perhaps `olh_head.go` or `put_versioned.go` beside them;
  `docs/differences.md`, `docs/ceph-upstream-bugs.md`.
- **Security boundary:** yes, the request path. Adversarial review applies (PP-14).
- **What a client loses:** a null object that was answered 200. No DELETE was sent after it.

**The first state: the head is a new one.** Run by V75 with radosgws in every step, on a cluster of each release.

- **When it is lost:** at a later versioned write of the key, by either gateway, after the object has been read back.
- **The state,** by two faults that meet on one key:
  - A removal of the null version was carried out and is still in the key's OLH log. Its gateway stopped, or its trim
    failed.
  - The OLH head is lost while the index's OLH entry stands (V75's state).
  - Radosgws alone bring both: the gateways of a PUT, a null PUT and a DELETE of `versionId=null` die, the last one after
    it removed the data. An hour later a GET takes the expired pending attrs off the head, and a PUT whose link fails
    removes the head. A head lost by hand after a trim that failed gives the same.
- **Why:**
  1. A null PUT on a suspended bucket, over a missing head, is a plain object: 200, served and in no listing (V80).
  2. The next versioned write gives that object an OLH. The class refuses its link, and the repair gives the head the
     entry's tag. rgw-go's does so since V75 as before it, and radosgw's `repair_olh` does.
  3. The write's replay then reads the entry's whole log and carries out the old removal on the new data. `nullSeen`
     passes over a removal only while the head has another tag than the log's, and the repair has ended that.
  - V68 does not mend it. It takes a removal as over where the head's `olh.ver` is not below the removal's epoch. The lost
    head took its `olh.ver` along, and the new one has none. The review ran it with V68 and V71 merged: the data is lost.
- **Result of the runs,** alike on both releases: lost with radosgws in every step, and with rgw-go in the place of
  the null PUT, of the last write or of both. Lost too where the head was removed by hand. With the head still there,
  rgw-go loses nothing, and a radosgw's null PUT loses its data to its own replay, as the registry has it.
- **The state, by one fault:** V68's review ran this with rgw-go in every step, 12 of 12 orders on each release. Main has it
  by reading. The null version is the key's only one, and the bucket has just been suspended.
  1. A DELETE of `versionId=null` removes the data and then the head. Its clear of the index (`clearOLHHead`) fails, or its
     gateway stops first. The removal stays in the log, in an entry marked for removal.
  2. A versioned PUT that began before the suspension makes a new head. Its link takes the marked entry over, log and all
     ([cls_rgw.cc:1768-1791](https://github.com/ceph/ceph/blob/v19.2.7/src/cls/rgw/cls_rgw.cc#L1768-L1791),
     [cls_rgw.cc:1909-1932](https://github.com/ceph/ceph/blob/v20.2.4/src/cls/rgw/cls_rgw.cc#L1909-L1932)).
  3. A null PUT writes its data on that head, before the versioned PUT's replay or a GET's.
  4. That replay carries out the old removal on the new data. The null PUT is answered 200, and the key has the versioned
     PUT's version alone.
- **Candidate,** from the review, not tried: a removal of the null version is over, too, where the head that the removal
  has just read holds null data, has no `olh.ver`, and has no pending attr of the removal's writer. With V68's rule that
  reads: its writer's pending attr is gone, and `olh.ver` is absent or not below its epoch.
  - It rests on the head and the null data being one object. A head that was lost took the data that the removal was for,
    so what the head holds now is later.
  - By reading it covers the one-fault way too. In those runs the new head had no `olh.ver`, and its pending attrs were
    those of the two PUTs.
  - **What else looks like that:** a removal still owed, on a head that was never lost. The candidate would keep the
    data, in no listing. V68 leaves the same open for a removal at an old epoch. Two ways lead there:
    - The gateways of the key's PUTs and of the DELETE die, the DELETE's before it removed the data, no replay has written
      the head, and the pending attrs expire. Run with radosgws on both releases: the head then holds the null data with
      neither attr, as a later write leaves it, and a PUT of either gateway carries the removal out today. That DELETE was
      never answered.
    - A radosgw's DELETE whose unlink landed and was answered with an error takes its pending attr off itself
      ([rgw_rados.cc:8820-8839](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/driver/rados/rgw_rados.cc#L8820-L8839),
      [rgw_rados.cc:9566-9585](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/driver/rados/rgw_rados.cc#L9566-L9585)).
      Only its best-effort replay follows. Where that fails too, the state stands at once, with no expiry. Read, not run.
- **To settle first,** for this state: how a removal still owed is told from one that is over, or whether the candidate's
  leak is taken as it is, with a record for the next pass. The head cannot tell, nor can its mtime, which the expiry of
  the pending attrs moves past the removal.
  - A candidate, from the review, not tried: the index entry of the null version's data. The removal is over where that
    entry's mtime is after the time in the removal's op tag. The review read the entry on both releases, after a
    radosgw's null PUT and an rgw-go's:

    | State | `versioned_epoch` | The entry's mtime against the op tag's time |
    |---|---|---|
    | owed, before the expiry and after it | its link's | not after |
    | over, the head lost, then a null PUT | 0, a new entry | not before |
    | owed, the head lost, then a null PUT | the old link's | after |

  - Its limits: an op tag has whole seconds, so a removal and a write within one second tie; the clocks of two gateways
    differ; and a write can carry an mtime that its caller sets. On a tie the data has to stay.
  - `versioned_epoch` 0 is a second sign and not a rule: by reading, a DELETE of an unlinked null version (V80) that dies
    is still owed and has 0 too, so by that sign alone its data would leak.
  - `bi_get` answers the placeholder for this entry, not the entry. `rawEntries` (`internal/driver/damaged_version.go`)
    reads it.

**The second state: no head op has recorded the removal yet.** The head was never lost. V68's rule needs that record, and
V68 leaves the state open (`docs/differences.md`, "A replay's removal of the null version ends on the index entry it read",
at `perhapsTaken`).

- **The order of requests, with no failure.** V68's review ran it with rgw-go in every step, 4 of 4 orders on each release,
  with an older version below the null one and without. The bucket is suspended.
  1. A DELETE of `versionId=null` logs its removal. Its replay, or a GET's, removes the null data. The head op that is to
     record it comes late: the index completion and a GC enqueue lie between.
  2. A second DELETE of `versionId=null` finds no such version and is answered 204.
  3. A null PUT begins and writes its data on the head.
  4. A GET comes before that PUT's index completion, or before its link. It finds the removal in the log and no record of it
     on the head. It backs off three times, then removes the PUT's data. The whole GET took 29-30 ms in the runs.
  5. The PUT finds its version gone, takes that for a later delete's work (`versionTaken`) and answers 200. The first DELETE
     finishes and is answered as usual.
- **What a client loses:** the null object, at once and for good. The key then reads as the older version, or 404. The
  second DELETE was answered before the PUT began, so the client knew the removal to be over.
- **V68's schedules meet it** in the family "carries out one logged removal", by several replays that clear the key's OLH:
  at seed 700205 on Tentacle and 902209 on Squid, 3 and 1 of 2,500 seeds. Each of the two seeds loses the write with V68's
  rule and with the rule taken out, which is main.
- **A failure only keeps the window open.** V75 ran it with a DELETE whose gateway stopped before the head op, and with one
  whose head op was refused and which answered an error. The window then lasts until some replay finishes the removal. It
  needs no second DELETE.
- **What does not lose it:** with no read in that window the PUT keeps its data, as its link drops the logged removal.
- **The first state's candidate does not reach it:** the DELETE's pending attr is still on the head, as it is for a removal
  that is owed.
- **What might,** none of it tried:
  - A mark in the removal's own op. The null data and the OLH attrs are one object, so the op that takes the data could
    write what the head op writes: `olh.ver`, `olh.info` and the pending attrs. There would be no window between the two,
    and V68's rule would hold. The index completion and the GC enqueue would then follow the record, so a stop there must
    not leave them undone. It does nothing for a removal that a radosgw's replay carried out. A mark of a new name would
    change the format, which rgw-go does not do.
  - The entry of the null data. An owed removal's entry has its link's `versioned_epoch`, and an mtime before the DELETE.
    In the runs the entry did not exist before the PUT's completion. After it, the entry was a new one with
    `versioned_epoch` 0 and a later mtime. The op tag's whole second could not tell the two apart in the review's run. The
    DELETE's pending attr could: it has its time in nanoseconds, which fell between the two mtimes. The gateways' clocks and
    an mtime that a caller sets stay limits. By reading, a replay that stopped before its removal's index completion leaves
    the old entry beside the PUT's data. To read first: whether the entry's tag is the head's write tag on both releases,
    which would need no times.
  - The link's compare. The PUT is answered 200 because its link takes any removal for a later one. The DELETE's pending
    attr is on the head that the PUT writes, so the PUT could tell that a DELETE began before it, and answer 503 or store
    the data again. That ends the false 200 and not the removal, and a radosgw's PUT gains nothing.
- **A tie goes the other way here.** In the first state the data has to stay on a tie. Here the DELETE's attr is on the head,
  so its gateway may be alive. A replay that kept data still owed would record the removal, and V68 then answers that DELETE
  204 with its data stored. With the attr there, a tie is carried out.
- **To settle first,** for this state: which of these, and whether one rule can serve both states. The entry is the only
  sign here that both have.

**The third state: a DELETE stalls, and its removal is logged after the data was written.** Since V75 its gateway has to
stop as well. Where the null version is the key's only one, the stall has to outlast `rgw_olh_pending_timeout_sec`, an hour
by default: the clear of the key's OLH waits for the DELETE's pending attr to expire. Where an older version stays, any
stall that lets the second DELETE and the PUT pass is enough.

- **The order,** on a suspended bucket:
  1. A DELETE of `versionId=null` puts its pending attr on the head and stalls before its unlink.
  2. After a long stall, a GET takes the expired attr off the head. A second DELETE of `versionId=null` removes the data and
     is answered 204. Where the null version was the key's only one, the head and the index's OLH entry go too.
  3. A null PUT is answered 200, and listed.
  4. The first DELETE goes on and sends its unlink. The class compares no OLH tag there, so it logs the removal over the
     PUT's entry and takes that entry out of the listing
     ([cls_rgw.cc:1896-1986](https://github.com/ceph/ceph/blob/v19.2.7/src/cls/rgw/cls_rgw.cc#L1896-L1986),
     [cls_rgw.cc:2043-2133](https://github.com/ceph/ceph/blob/v20.2.4/src/cls/rgw/cls_rgw.cc#L2043-L2133)). Its gateway then
     stops.
  5. The PUT's data is still served. After a long stall the replay of the key's next versioned PUT carries the removal out
     on it. After a short one, the replay of the next GET does.
- **Result of the runs,** with rgw-go in every step, on a cluster of each release, on main at `f63e876ba5a` and with V68 on
  top of it: the null data is gone in every one.
  - A stall of two hours: a DELETE without a condition and one with `If-Match` on the older data's ETag, each with an older
    version below the null one and without.
  - No stall beyond the other requests: both DELETEs, with an older version.
- **To run it:** one schedule of V68's `lateRemoval`, with no seed to draw. Its clock makes the hours cost nothing. Without
  the sleep and the first GET it is the short stall:

  ```go
  e.until(d, "unlink", cephtap.Calls("bucket_unlink_instance"))
  time.Sleep(2 * time.Hour)
  e.whole(e.gets(0, "G0"))
  e.whole(e.deletes(0, "Y", meta.NullInstance))
  e.whole(e.writes(0, "W", op.PutParams{}))
  e.past(d, "unlink", cephtap.Calls("bucket_unlink_instance"))
  d.Dies = new(0)
  // A PUT of a new version, run whole, then takes W's data. After the short stall a GET does.
  ```

- **What V75 ended.** V68's review ran the order with no gateway stopping, on V68's base, which is before V75. Where the null
  version was the key's only one, the first DELETE answered 204 and left the PUT's data served and in no listing, and the
  next versioned PUT took it. On main that DELETE gives the PUT's head the entry's tag (`takeEntryTag`,
  `internal/driver/olh.go`) and finishes its own removal, run on both releases:
  - Without a condition it takes the PUT's data and answers 204. The two requests overlap, so the DELETE may come last.
  - With `If-Match` its removal is refused, and the PUT's data stays, served and listed. The store's answer is
    ConcurrentModification, which DeleteObject gives as 204, as for any race lost to a write.
- **What a client loses:** a null object that was answered 200, and after a long stall one that has been read back since. A
  DELETE without a condition that was never answered may count as coming after the PUT. One with `If-Match` may not: the
  PUT's data never matched it.
- **What might close it,** by reading, not tried: the entry of the null data, whose mtime is after the time in the removal's
  op tag. The head does not tell where an older version has kept it: its `olh.ver` is below the removal's epoch, as for a
  removal that is owed.
- **Passing over the removal is not enough.** The class took the PUT's entry out of the listing with it, so the data has to
  be listed again.
- **Specs,** on a cluster of each release, beside those below: the order above with `If-Match`, with an older version and
  without, then a versioned PUT, and the short stall, then a GET: the null data served by its id and listed. The same without
  a condition, as it is decided for that DELETE.

**For all three states:**

- **Behaviour:**
  1. Null data written after a removal was carried out stays, whatever became of the head in between, and whichever request
     replays the log.
  2. A removal that is still owed is carried out as now, with an `olh.ver` or without.
  3. A replay that passes over a removal still trims the log.
  4. No DELETE is answered 204 while the data that its removal is for is stored.
  5. A removal logged after null data was written does not take that data for a DELETE whose `If-Match` it never met. The
     data stays served and listed.
- **Specs,** on a cluster of each release:
  - The first state brought by radosgws alone, and by a trim that fails and a head removed by hand. Then a null PUT by
    either gateway, and after it each of a PUT, a null delete marker, a radosgw's PUT, and a DELETE by id of the listed
    version with a PUT after it: the null data served by its id.
  - The look-alike above: whatever is decided for it.
  - The first state by one fault: a clear of the index that fails and one that never comes, then the versioned PUT and the
    null PUT, with the versioned PUT's own replay and with a GET's: the null data served and listed.
  - The second state with no failure, in the order above, with an older version and without: a null PUT, a copy and a
    CompleteMultipartUpload, with the GET before the write's index completion and before its link. Answered 200, the data is
    served and listed. V68's `lateRemoval` schedules hold every step of it. Seeds 700205 and 902209 pass, and a line of
    `knownDefects` that excuses this loss by then goes.
  - The same with a DELETE whose gateway stops before the head op, and with one whose head op is refused. Without the write,
    the GET finishes the removal.
  - The same DELETE stopped before it removed the data: the data goes, as V68's specs have it.
  - A DELETE of the null version of a plain object, of a key's only version and beside others: removed, with the ops it
    sends today.
  - **Breaks:** `olh.ver` alone; the pending attr alone; the rule on the head read before the log; the second state's sign
    left out; a tie decided the other way in each state.
- **s3-tests (PP-19):** none: a gateway has to stop, an op to fail or a head op to be held back, which no client can do.
- **Exclusions and registry:** `docs/differences.md`, "A replay's removal of the null version ends on the index entry it
  read", with what its `perhapsTaken` item leaves open. The registry's "radosgw carries out an old removal of the null
  version on a null object written after the key's OLH head was lost": its **rgw-go** line.
- It extends V68's rule. **PR:** one, a commit for each state. **Brief:** about 40 lines.

### Task V80: a null write to a key whose OLH head is gone is linked, and a delete by id beside it finishes

Found on 2026-12-25 by V75's review, on a cluster of each release. Main has it, and V75 leaves it as it was.

- **Layer:** driver. **Cluster:** yes, both releases.
- **Files:** `internal/driver/put_versioned.go` (which null writes link), `internal/driver/olh.go` (`takeEntryTag`,
  `unwrittenOLH`), specs; `docs/differences.md`.
- **Security boundary:** yes, the request path. Adversarial review applies (PP-14).
- **The state:** V75's: the index's OLH entry stands and the key has no OLH head. Radosgws alone bring it.
- **What a client loses,** with no race, every request by rgw-go:
  1. On a suspended bucket a PUT of the key is answered 200. It reads as written, and no listing shows the null version.
  2. `DELETE k?versionId=m` of the version the entry names is answered 204. The key then reads 404, though no request
     deleted the null object.
  3. m's data stays. No listing shows it, the bucket's stats count it, and each further DELETE of it is 204 and changes
     nothing. DeleteBucket answers BucketNotEmpty over an empty listing.
  4. Only the key's next versioned write ends that.
- **Why:**
  - A null write links where its bucket has versioning enabled or its key has an OLH head (`isOLHHead`), as radosgw's
    does. Without the head it is written as an object without versions, and nothing reads the entry.
  - The DELETE's init gives that object an OLH with an `olh.info` that names itself. V75's `takeEntryTag` leaves a head
    with an `olh.info` as it is, since the entry's log can hold an old removal of the null version, which a replay would
    carry out on this data (V79). So the DELETE's removal waits in the log, and the key's reads follow an OLH whose tag
    is not the entry's.
- **Behaviour:**
  1. A null write to such a key is linked: it is listed as the current version, it reads as written on both gateways, and
     a later DELETE by id of another version leaves it so.
  2. A DELETE by id answered 204 has removed the version's data where null data written before this task, or by a
     radosgw, is on the head too, and that data stays readable.
  3. Once every listed version is deleted by id, the bucket can be deleted.
  4. A null write to a key without versions does not cost another round trip.
- **To settle first:** how a null write learns of the entry without a read of its own. A candidate is a compare, in its
  index prepare, that the name has no OLH entry, as an unlink over a plain head sends; a refusal takes the versioned path,
  whose link V75 repairs. A removal's prepare carries such compares today (`indexOp.prepareCmps`). Not tried.
- **Not in this task:** a radosgw's PUT held between its init and its link, while rgw-go takes the key over and deletes
  its last version, is answered 200 and listed, and reads 404 until rgw-go's next write of the key. Neither change above
  touches it: that write is a versioned one, and it links under a tag that the repair has taken off the head. To end it a
  repair would have to wait for each writer whose pending attr is on the head. One that died would then block the key's
  writes for an hour, which is worse. So it stays a stated limit in `docs/differences.md`.
- **Specs,** on a cluster of each release, both ways into the state: a null PUT, a CopyObject and a completion, then
  both gateways' reads and listings; each followed by the DELETE of m, by either gateway; a radosgw's null PUT in the
  first one's place; every version deleted, then the bucket; the ops of a null write to a new key.
  - **Breaks:** no compare in the prepare; the head with an `olh.info` left as it is.
- **s3-tests (PP-19):** none: no client can cause the state.
- **Exclusions and registry:** `docs/differences.md`, "A versioned write to a key whose OLH head is gone takes the key
  over": its first open state goes, and the null write's difference from radosgw comes.
- Without V79's rule Behaviour 2 can lose the null data. **PR:** one. **Brief:** about 20 lines.

### Task V81: a write beside several replays that clear a key's OLH is answered truly and can be read

Found on 2026-12-26 by V71's run of `make check-schedules`, in the family "several replays that clear the key's OLH", on a
cluster of each release. Main has it, without V71. V75's own specs pass (`internal/driver/olh_gone_integration_test.go`), so
they do not hold this.

- **Layer:** driver. **Cluster:** yes, both releases.
- **Files:** `internal/driver/olh.go` (`takeEntryTag`, `setOLH`, `repairRefused`), by the trace below;
  `internal/driver/schedule_known_integration_test.go`, specs; `docs/differences.md`.
- **Security boundary:** yes, the request path. Adversarial review applies (PP-14).
- **The requests,** all by rgw-go, on a suspended bucket and a key whose only version is the null one. A DELETE of `null`
  has logged its removal and died. Then three overlap: G0, a GET; N1, a DELETE of `null`; W2, a PUT of the key.
- **The two faults,** one schedule each in 5,000, alike on v19.2.7 and v20.2.4:

  | Seed | What it shows | Before V75 (f6897cfb337) |
  |---|---|---|
  | 4063 | `KEY-SERVES-ANOTHER-VERSION`: W2 is answered 200, stored whole and listed as current, and a read of the key finds nothing. A read of its version `null` finds the data | the same seed is green, and so is the family over 5,000 |
  | 3648 | `WRONG-ANSWER`: W2 is answered NoSuchKey, "repairing the olh of plain/k: reading its index entry". At the end nothing is stored or listed | the same answer at the same seed, which the schedules excused as V46's (`refusedForDelete`), as they did in four of the 5,000 |

  Both were run on main at 8828bb44334, over 5,000 seeds, and at cde91c6a2bc, each seed alone:

  ```sh
  make cluster-shared RELEASE=squid    # once in a checkout; the same with tentacle
  make check-schedules RELEASE=squid SCHEDULES=1 SEED=4063 FOCUS="several replays that clear the key's OLH"
  make check-schedules RELEASE=squid SCHEDULES=1 SEED=3648 FOCUS="several replays that clear the key's OLH"
  make check-schedules RELEASE=squid FOCUS="several replays that clear the key's OLH"
  ```

  The first two print the steps, which the numbers below are of. Until this task lands `make check-schedules` fails in this
  family on both releases.
- **What the trace of seed 4063 shows.** Nobody has proven the cause. The steps are as printed, the names of functions
  are by reading, and no head was dumped.
  1. G0 carries out the dead DELETE's removal: it takes the old data (43) and removes the key's OLH head (51).
  2. W2, which read the head before that, writes its data as a new head (52) and completes its entry (53).
  3. N1's own removal is refused by W2's write tag (54), and its read of the OLH log is refused too (57). To here the steps
     are those from before V75, where N1 then read the entry once more and ended.
  4. Now N1 reads the head and the OLH entry (58, 59) and writes the head (60). That is `takeEntryTag`, which gives the head
     the entry's OLH tag. By reading, a head that is a plain object passes both of its cases: it asks nothing of the head
     where the entry has the tag N1 linked under, and `unwrittenOLH` accepts one without any OLH attribute. N1 then
     replays the log on that head (61 to 64) and trims it (65).
  5. G0 removes the OLH entry (69). W2's head would then have an OLH's attributes and no OLH entry in the index, which
     fits a key that reads as nothing.
- **What the trace of seed 3648 shows,** read in the same way:
  1. W2's data is on the head (28) and its entry is completed (29) when G0 removes the key's OLH entry (38).
  2. W2's link is refused (43). `repairRefused` reads the OLH entry, finds none (45), and that is W2's answer.
  3. N1 takes W2's data only after that (62), and the V46 excuse asks for a removal before the answer. So it no longer
     matches.
  4. Before V75 the cancel came before the repair and took the head with W2's data on it (46 there), and the answer was the
     same. V75 changed the order of the steps here and not the answer.
- **Why:** until this lands a client meets one of two things.
  - A PUT that was answered 200 reads 404 by its key, though a listing shows it. How long that lasts, what the key's next
    write or DELETE does, and what a radosgw reads there were not looked at.
  - A PUT is answered 404 NoSuchKey, which says nothing about whether it was stored. The DELETE beside it has taken the
    object in the end, so no acknowledged write is lost by that.
- **Settled on 2026-12-27,** each order held step by step:
  1. The first cause is as the trace reads. W2 stored a plain object after G0 had removed the OLH head, and `takeEntryTag`
     gave that head the tag of an OLH entry that G0 then cleared. It now leaves a head without any OLH attribute alone.
  2. The second is W2's link, refused because the OLH entry that it read is gone. `setOLH` now begins the link again there,
     as it does where a condition's entry is gone. It is this task's and not V46's: the link compares nothing of V46's.
  3. Both need a replay stopped between the removal of the OLH head and the clear of the index, by whatever request, and no
     request that dies.
- **Behaviour:**
  1. A null write answered 200 reads as written, by its key and by its version, until another write or a DELETE that
     overlapped it or came later takes its place, whichever replays run beside it.
  2. No write is answered NoSuchKey because a replay cleared the key's OLH beside it. It is answered success where its data
     was stored, though a DELETE has taken it since, or SlowDown where it was not.
  3. What V75 mended stays so: a key whose OLH head is gone while its entry stands takes writes.
  4. A write or a DELETE that nothing races sends the ops it sends today.
- **Specs,** on a cluster of each release:
  - The family green at seeds 4063 and 3648, at the default 5,000, and over 20,000 seeds (`SCHEDULES=20000`): each fault
    came once in 5,000, so fewer say little. No line of `knownDefects` is widened for either.
  - Once the order is understood, a plain spec of each with its steps held, which reads the key and its version `null`
    through both gateways and lists the bucket.
  - V75's specs, unchanged.
  - **Breaks:** `takeEntryTag` giving the entry's tag to a head that another write made since; the NoSuchKey of
    `repairRefused` handed up as the write's answer.
- **s3-tests (PP-19):** none: the order needs a DELETE that died and steps held apart.
- **Exclusions and registry:** `docs/differences.md`, "A versioned write to a key whose OLH head is gone takes the key
  over", where the mend changes what it says of `takeEntryTag`.
- **PR:** one. **Brief:** about 25 lines.

### Task V82: a DELETE held by object lock gets as many rounds as any other before it answers SlowDown

Found on 2026-12-26 by V71's second review, on a cluster of each release. Main has the same bound, and answers worse past it.

- **Layer:** op. **Cluster:** yes, both releases.
- **Files:** `internal/op/objectlock.go` (`removalRetries`, `deleteUnderLock`), specs; `docs/differences.md`.
- **Security boundary:** yes, the request path: who can stop a DELETE, and under what it is judged. Adversarial review applies
  (PP-14).
- **The state.** A DELETE that object lock or a policy on the object's tags holds to the version it read is refused by any
  write of the version's attributes that lands before its removal. `deleteUnderLock` then reads the version, the bucket's
  record and the requester's again, judges on them, and sends the delete again, three times at most. A delete that nothing
  holds has its rounds in the store, 100 of them (`olhAttempts`).
- **Where the 4 comes from:** the first check of object lock on a DELETE (965413ae79e, 2026-11-05) allowed three checks more,
  and gave no reason for the number. The checks of tags (7574234efe9, 2026-12-23) and V71's later rounds took it over.
- **What a round costs,** counted on 2026-12-26 in process, in RADOS ops, alike on both releases:

  | DELETE | With no refusal | Each refused round adds |
  |---|---|---|
  | object lock, the null version by its id | 25 | 46 to 48 |
  | object lock, a named version | 18 | 44 to 45 |
  | no object lock, the null version by its id | 17 | 7 to 9 |
  | a plain object under a policy on tags | 6 | 8 |
  | a plain object | 5 | 6 |

  A held round took 10 to 25 ms there. It logs the version's removal, has it refused, records the version as unlisted and
  links it again before it begins anew. Its long way from the read to the removal is also why one loop hits it so often.
- **Why:** until this lands, whoever may write a version's tags, and may not delete it, can keep it from its owner's DELETE on
  a bucket with object lock.
  - Beside one loop of tag writes that pauses 3 ms, 40 of 60 DELETEs of the null version on v19.2.7, and 34 of 60 on v20.2.4,
    were answered 503 SlowDown, with the version kept. A second run had 46 and 29. Of a named version it was 37 and 20.
  - Beside the same loop every DELETE of a plain object removed it, and every one under a policy on tags. Beside 16 loops 40
    and 20 of 60 under such a policy were refused.
  - Main has the same four tries. Past them it answers DeleteObject 204 with the version still there, which V71 mends.
  - radosgw compares no write tag and removes the version at once (`docs/differences.md`, "On a bucket with object lock, one
    loop of tag writes can keep a version from a DELETE").
- **Decision, proposed:** as many rounds as the others get, by one bound for both loops. Each round is judged whole already
  (`judgeAgain`), so more of them let nothing past a lock or a policy.
  - What speaks against it is the cost. 100 rounds of a named version are some 4,500 ops and one to two seconds for one
    request, and DeleteObjects pays that for each key. The task gives that a limit, in time or for a request's keys
    together, or says why none is needed.
  - It ends one loop's hold and not that of several. By the runs above one round in 6 to 16 gets through beside one loop,
    so 100 rounds nearly always do. Beside four loops on v19.2.7 one DELETE of 60 got through in its four rounds, so many
    would still fail after 100. That is reckoned, not run.
- **To settle first:** whether a held round can cost less. The same null version costs 8 ops a round where nothing locks
  it. A shorter way from the read to the removal is hit less often, which helps against several loops too.
- **Behaviour:**
  1. A held DELETE beside one loop of attribute writes removes the version, or is refused by what the loop wrote.
  2. Each round is judged as V71 has it, on the version and then on the bucket's record, both read again.
  3. Past the last round the answer is 503 SlowDown and the version is whole, never 204.
  4. A DELETE that nothing races sends the ops it sends today.
- **Specs,** on a cluster of each release, for the null version and a named one, through DeleteObject and DeleteObjects:
  - ten attribute writes, one before each removal: the version goes, and the RADOS ops are counted;
  - a legal hold, a Deny of the delete, and a Deny of the governance bypass that land before the tenth: 403, kept;
  - a write before every removal: SlowDown after the last round, the version whole and listed once;
  - V71's specs of a later round, unchanged;
  - the governance bypass in the third and the fourth round, each on its own round's record: a tag change before the first
    removal, then a Deny of the bypass with a tag change before the second, 403 and kept. V71's review found that a bypass
    judged on the second round's record from there on passes every spec of today. The code is right.
  - **Breaks:** the bound back at 3; a round past the third sent without `judgeAgain`.
- **s3-tests (PP-19):** none that is sure: the refusals need writes at a pace that a client cannot promise.
- **Exclusions and registry:** `docs/differences.md`, the entry named above, which this task shortens to what is left.
- **PR:** one. **Brief:** about 20 lines.

### Task V83: an upload answered 200 on a suspended bucket is listed with its size

Found on 2026-12-26 by V71's second review, by a run of `make check-schedules` over 800 seeds a family from 100001, on
v19.2.7. The seed shows it on both releases. Main has it, without V71: no DELETE is refused in it.

- **Layer:** driver. **Cluster:** yes, both releases.
- **Files:** `internal/driver/attrs.go` (`SetObjectAttrs`), specs; `docs/differences.md`, `docs/ceph-upstream-bugs.md`.
- **Security boundary:** yes, the request path. Adversarial review applies (PP-14).
- **The requests,** all by rgw-go, by two gateways, on a suspended bucket and a key that is a plain object: a PUT, two writes
  of the key's tags, a DELETE of `null` and a CompleteMultipartUpload. All five are answered with success. None of them
  dies, and no op is refused by the harness.
- **How to see it,** run on main at 8f0d6da73bb and at cde91c6a2bc:

  ```sh
  make cluster-shared RELEASE=squid    # once in a checkout; the same with tentacle
  make check-schedules RELEASE=squid SCHEDULES=1 SEED=100471 FOCUS="keeps every write answered 200, or a later one: suspended plain"
  ```

  It prints the steps, which are the same on both releases, and the one fault `ENTRY-OF-ANOTHER`.
- **What is known:**
  1. The upload is the null version. Its head has its ETag and its 110 bytes.
  2. It reads back whole: a read of the key and one of its version `null`, both through rgw-go in process, give all of its
     data.
  3. The bucket lists it once, as current, with 0 bytes and an empty ETag. The entry's tag is
     `_g000000000000000000000000000003`; whose that is was not looked up.
  4. That stays through three passes over the bucket's record of unlisted versions, with more than two minutes of the
     gateways' clock before each, and a read of the key after them.
  5. The family's default 5,000 seeds meet the same fault 12 times, the first at 465, on both releases. The harness
     excuses those as [tracker #80894](https://tracker.ceph.com/issues/80894)'s, the class's cancel that writes an entry's
     old epoch back (`entryWentBackInTwo`). That excuse does not match this seed.
  6. The DELETE clears the key's OLH while the completion runs. It removes the key's head after the second tag write's last
     step and before the completion writes its own.
- **The cause,** found on 2026-12-27: V52's state, met by a write of the tags. The DELETE has taken the key's data and is
  still to clear its OLH. The PutObjectTagging reads the head, finds the OLH's attributes alone and is answered 200. Its
  index completion makes an entry for the null version's data behind the OLH entry. The clear drops the OLH entry and
  leaves that one, and the completion, or any write that follows, makes the key's plain entry beside it. It is not
  #80894. Seed 21369 of the family has the same cause.
- **Seed 80030** of the family ends in the same listing, 0 bytes and no ETag over 110 bytes of data, with every request
  answered 200, and has another cause: no write of attributes is in it. A PUT's link is refused, since a DELETE took its data
  and a replay cleared the key's OLH. The PUT finds no entry and links again. By then a CompleteMultipartUpload has stored
  its data and prepared its entry, and the link lists that entry before the upload's completion has filled it in. V46's
  compare of the entry the write found gone (`olhLink.Absent`) refuses that link. V83 brings the spec. In the seed's own
  order V79 comes first: the DELETE had read the data before the PUT's, so the replay leaves the PUT's data.
- **Why:** until this lands a client that was answered 200 finds its upload listed as empty and without an ETag. A client that
  compares listings, as a sync does, may take it for another object. The data is whole.
- **Decision:** `SetObjectAttrs` answers 404 for a head that is an OLH without data, and writes nothing, as V52 decides it
  for the read before it. The read stays V52's.
- **Behaviour:**
  1. A write answered 200 is listed with its own size, ETag and time, whichever tag writes and DELETEs overlap it.
  2. A write or a DELETE that nothing races sends the ops it sends today.
- **Specs,** on a cluster of each release:
  - The family green at seed 100471, at the default 5,000, and over 20,000 seeds from 100001 (`SEED=100001
    SCHEDULES=20000`). No line of `knownDefects` is widened for it, unless the cause is shown to be #80894's.
  - Once the cause is understood, a plain spec with its steps held, which lists the bucket through both gateways and reads the
    key.
  - The order of seed 80030, step by step, for each kind of write that comes after the DELETE.
  - **Breaks:** the mend taken out; the compare of an entry found gone taken out.
- **s3-tests (PP-19):** none: the order needs steps held apart.
- **Exclusions and registry:** `docs/differences.md`; `docs/ceph-upstream-bugs.md`, as radosgw's attr write does the same.
- **PR:** one. **Brief:** about 20 lines.

### Task V86: a copy of the null version onto itself undoes a DELETE that overlaps it

Found on 2026-12-27 by V51's review, on a cluster of each release.

- **Layer:** driver. **Cluster:** yes, both releases.
- **Files:** `internal/driver/put_versioned.go` (`linkNull`), `internal/driver/null_completion.go`, `internal/driver/olh.go`
  (`checkRemoval`), `internal/driver/headwrite.go` (`guardHead`), specs; `docs/differences.md`.
- **Security boundary:** yes, the request path. Adversarial review applies (PP-14).
- **Why.** On a bucket whose versioning is suspended, a DELETE of a key, plain or with `versionId=null`, that overlaps a copy
  of the object onto itself is answered 204 while the copy is answered 200 and the object stays. Or the copy is answered
  503 SlowDown with its head written, readable, and in no list of versions. 10 to 24 of 100 rounds on each release did so.
  A copy whose source names no version ends alike when its steps are held; in 600 timed rounds on Squid none did, where 190
  of 600 with `versionId=null` in the source did.
  - The DELETE takes the version off the list first and the data from the head after. The copy's compare is of the head, so
    it passes until that last step.
  - The DELETE's removal is then refused, since a copy draws a write tag. Its replay takes the copy for a later write's data
    and keeps it. A copy that shares the tails keeps the tail tag and is known by it; a short one and one that streams draw
    a new one.
  - Or the copy's link lands after the removal, in the log or before the replay's prepare, and the replay keeps what a later
    link lists. The DELETE counted that as done.
- **Decision:** the DELETE is the later of the two, because the copy read what the DELETE removes, and a request sent after
  the DELETE could not have.
  - The link of such a copy has V65's guard from its first round, for a radosgw's DELETE, which does not look at the head
    again after its replay.
    A copy that gives way answers 503, as its data goes.
  - The DELETE, while it runs, takes a copy along that names the data it removes. Its own replay removes it, and where
    another replay carried out or passed over its removal, it looks at the head and begins again.
  - The copy names that data in its tail tag, by the tail tag of the write that brought the data. It lands on the head it
    read alone, so the name proves that nothing came between. Equal content does not: an earlier form of this took null data
    of the same ETag for the copy, and removed a PUT of the same bytes that began after the DELETE had taken effect. A PUT is
    another write, whatever its bytes. Every round of the DELETE asks this, not the round after a kept removal alone: the
    first round may have taken the version off the list, and a later one be refused before it takes anything.
  - Once both have answered, the DELETE with 204, the key has no OLH head left. A round that a copy refused trims the log,
    and a replay that read the log before can take the data after that. So the last of them to come clears the OLH by its
    index entry, not by the log.
  - Rejected: a copy that looks at the list before its head write and removes its own data after (V51's unfinished mend).
    It costs five reads of the index and one of the head, and the DELETE has answered before the copy is gone.
  - Rejected: a link that judges the removal by the data the copy was made from too. No order tells it from the rest.
  - Rejected: short copies that keep the tail tag. It does not cover those that stream, whose tails need a tag of their own.
- **Behaviour:**
  1. When a DELETE of the null version answers 204, no copy onto itself that read the version before that answer is stored or
     listed once both have answered. The marker of a plain DELETE is current.
  2. The copy answers 200, or 404 when it has to begin again and finds nothing, or 503 when a DELETE has logged its removal
     before the copy's link.
  3. A PUT that a client sent after it found the object gone stays, whatever its bytes and whatever DELETE is still running.
  4. A null PUT and a DELETE send what they sent before. A DELETE reads the head once more when another replay applied its
     removal. A copy onto itself reads the index once more.
- **What stays open:** a radosgw on either side, a radosgw's copy among them, which draws a tag that names nothing; a DELETE
  that never answers.
- **Specs,** on both releases, with every step held: the copy's head between the DELETE's read of it and its removal; before the
  DELETE's unlink; under and before a GET that carries the removal out; the copy held at its link and at its head for the whole
  DELETE. Each for a copy that shares the tails, a short one and one into another class, a DELETE by id and a plain one, over a
  key with a version, one with none, and one without an OLH. A family of random schedules of the two besides. **Breaks:** the
  guard of the link; each of the DELETE's looks.
- **s3-tests (PP-19):** one of many rounds of a copy and a DELETE at once: once both have answered and the DELETE with 204, the
  key is gone. One of many rounds of a DELETE beside a PUT of the same bytes with `If-None-Match: *`: where the PUT is
  answered 200, what it stored stays.
- **Exclusions and registry:** `docs/differences.md`, "A copy onto itself is guarded on the head it read".
- **PR:** V79's.

## Defects

The report's §6 table, then from row 18 the defects V4 and its review found, with the task that
carries each choice. Status is unreproduced until a running release shows the defect (PP-11);
"registry" marks an entry already in `docs/ceph-upstream-bugs.md`. Rows 18 to 22 cite theirs by
title; those entries land with V4's PR.

| # | Defect | Releases | Class | Status | rgw-go's choice | Task |
|---|---|---|---|---|---|---|
| 1 | DeleteObjects asks for MFA for keys without a version and not for versions (registry, tracker #77869) | v19.2.7, v20.2.1 to v20.2.4 | security (MFA bypass) | unreproduced | main's test on both releases; the exclusion exists | V12a; V15b reproduces |
| 2 | `complete_op` writes a stale epoch back on cancel (registry, #80894); instance entries too | both | data corruption (index meta) | reproduced | radosgw's cancel version; class-side, no client workaround | V5a |
| 3 | v19.2.6 evaluates a versioned PUT's conditions against the new, nonexistent instance; fixed in v19.2.7 by ce98cebb815, which reads the current version first ([rgw_rados.cc:3185-3205](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/driver/rados/rgw_rados.cc#L3185-L3205)), as [rgw_rados.cc:7238-7258](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/driver/rados/rgw_rados.cc#L7238-L7258) does | v19.2.6 only, below the floor | S3-correctness | unreproduced; not met at either floor | both floors' evaluation (VD-2); no exclusion or known difference at v19.2.7 | V7a |
| 4 | Conditional writes on versioned buckets are check-then-act ([rgw_rados.cc:3282-3300](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/driver/rados/rgw_rados.cc#L3282-L3300)) | both | S3-correctness (race) | unreproduced | not reproduced: D1 | V5c, V7a |
| 5 | CopyObject sends neither version header ([rgw_rest_s3.cc:3596-3633](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_rest_s3.cc#L3596-L3633), [rgw_rest_s3.cc:3873](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_rest_s3.cc#L3873)) | both | S3-correctness | unreproduced | send both (D4); exclusion | V11 |
| 6 | GET or HEAD naming a delete marker's version answers 404 (Tentacle with `x-amz-delete-marker: false`); S3 answers 405 with `true` | both | S3-correctness | unreproduced | 405 and `true` (D2); exclusion | V6, V14a |
| 7 | The 404 of a current delete marker lacks `x-amz-delete-marker` ([rgw_rest.cc:1898-1938](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_rest.cc#L1898-L1938); Tentacle sends it, [rgw_rest.cc:1936-1944](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_rest.cc#L1936-L1944)) | v19.2.6 | S3-correctness | unreproduced | send it on both (D6); exclusion on Squid | V14a |
| 8 | `x-amz-version-id` omitted when the id is `null` ([rgw_rest_s3.cc:469](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_rest_s3.cc#L469), [rgw_rest_s3.cc:2756](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_rest_s3.cc#L2756), [rgw_rest_s3.cc:4111](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_rest_s3.cc#L4111)) | both | S3-correctness (minor) | unreproduced | send `null` on ever-versioned buckets (D4); exclusion | V11, V14a |
| 9 | `versionId` on PutObject, CopyObject's destination and CompleteMultipartUpload honoured as the instance on a bucket not versioning-enabled (registry) | both | S3-correctness | unreproduced | ignored (D3); exclusion; the registry's rgw-go line updated | V11 |
| 10 | `cls_otp` divides by a stored `step_size` of 0 (registry, #80948) | both | denial of service, privileged | liboath reproducer only | this unit writes no otp entry; WP's admin otp refuses 0; the emulator answers EIO | V13b |
| 11 | `cls_otp`'s replay index from the unsigned window distance (registry, #80949) | both | S3-correctness (TOTP replay window) | liboath reproducer | class-side; rgw-go calls the class as radosgw does, and the emulator reproduces it | V13b |
| 12 | `cls_otp_client` sends the check-op buffer to `otp_get_result`; `cls_otp_get_result_op` is dead ([cls_otp_client.cc:78-83](https://github.com/ceph/ceph/blob/v19.2.7/src/cls/otp/cls_otp_client.cc#L78-L83), [cls_otp.cc:487](https://github.com/ceph/ceph/blob/v19.2.7/src/cls/otp/cls_otp.cc#L487)) | both | cosmetic (consistent by accident) | n/a | send the check op to both methods, as radosgw does; WP-16 recorded it (registry, "radosgw's otp check sends the otp_check request to otp_get_result"), and V13a updates its rgw-go line | V13a, V13b |
| 13 | `RGWRados::get_olh` decodes `olh.ver` as `RGWOLHInfo` ([rgw_rados.cc:8896-8901](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/driver/rados/rgw_rados.cc#L8896-L8901); Tentacle reads `olh.info`, [rgw_rados.cc:9640](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/driver/rados/rgw_rados.cc#L9640)); only `radosgw-admin olh get` calls it | v19.2.6 | cosmetic (admin tool) | unreproduced | not met; read into the gate's `olh get` on Squid | V15b |
| 14 | Tentacle removes a head without checking its write tag (registry, #80898 and #80906), reached by `apply_olh_log`'s instance removal | v20.2.4 | data corruption (tail leak) | unreproduced | phase 1's guard kept; the exclusion exists | V5b |
| 15 | Squid before 19.2.3 refused a marker on a marker (registry) | below the floor | n/a | n/a | unaffected | none |
| 16 | The versioned delete of `versionId=null` reads the null version with one `bi_get` of the plain key, which on a converted key is the version marker: its conditions meet the marker's empty meta (a spurious 412 for any If-Match) and `x-amz-delete-marker` is false for a null delete marker ([rgw_rados.cc:5906-5944](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/driver/rados/rgw_rados.cc#L5906-L5944), [rgw_rados.cc:6518-6556](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/driver/rados/rgw_rados.cc#L6518-L6556); [cls_rgw.cc:2617-2664](https://github.com/ceph/ceph/blob/v19.2.7/src/cls/rgw/cls_rgw.cc#L2617-L2664); review F4) | both | S3-correctness | unreproduced | resolve `null` in `read_key_entry`'s order, up to three `bi_get` reads (D8); exclusion | V5a, V8a |
| 17 | A `version-id-marker` of `null` whose null version is a delete marker resumes past the key's remaining versions ([cls_rgw.cc:358-390](https://github.com/ceph/ceph/blob/v19.2.7/src/cls/rgw/cls_rgw.cc#L358-L390), [cls_rgw.cc:408](https://github.com/ceph/ceph/blob/v20.2.4/src/cls/rgw/cls_rgw.cc#L408)) | both | S3-correctness | unreproduced | resolved in the driver, skipping through the marker; exclusion | V9 |
| 18 | Two links at one epoch, replayed together onto a head behind it, leave `olh.info` on the one logged last while the index makes the smaller instance current (registry, "radosgw's apply_olh_log applies a same-epoch link the class did not make current") | both | S3-correctness (multisite only) | unreproduced | radosgw's replay on a first pass; a retry from a fresh `olh.ver` keeps the class's current version (VD-1); exclusion | V4 |
| 19 | A head removal that fails with anything but ECANCELED still clears the key's OLH index entry (registry, "radosgw's clear_olh clears the index's OLH entry after a failed head removal") | both | data corruption (honest failure) | unreproduced | radosgw's clear, a failure other than not found logged | V4 |
| 20 | A versioned write whose key's OLH head goes between `set_olh`'s read and its init fails with ENOENT after its version is written (registry, "radosgw's versioned write fails when the key's OLH head goes between its read and its init") | both | S3-correctness (race) | unreproduced | V4's init answers ENOENT as radosgw's does; `setOLH` retries it from a fresh read within its 100 attempts (VD-12); exclusion | V4, V5b |
| 21 | A read that replays a pending modification serves the version current before it, a 404 NoSuchKey while the previous version is current when the replay is the deletion of the current version (registry, "radosgw's follow_olh answers the version that was current before the replay it runs") | both | S3-correctness (race) | unreproduced | V4's `followOLH` answers as radosgw's does; V6 resolves again after the update (VD-11); exclusion | V4, V6 |
| 22 | A link at the OLH entry's own epoch, logged after a replay read the log, is trimmed by that replay unapplied, so when the class made it current `olh.info` keeps the earlier link while the index makes it current; the opposite of row 18 (registry, "cls_rgw's OLH log trim drops an unapplied link at the trimmed epoch") | both | S3-correctness (multisite only) | unreproduced | reproduced through the class: V4's replay trims to its last epoch as radosgw's does | V4 |

Not a radosgw defect, but made reachable by this unit: the seam dropped a failed class call's
output, which made `RGWBIAdvanceAndRetryError` fatal (phase 1's exclusion "A shard that answers
advance-and-retry fails an ordered listing"). V0 and V9 fix it rather than keep it.

A candidate found while drafting V8a, not in the report and not yet verified: a null delete
marker racing a suspended PutObject of the same key, whose head write lands between the marker's
init and its link, may have its head removed by the marker's replay on radosgw (notes, N26).
Class: data corruption if confirmed. Status: unreproduced. V8c reads it at both tags and
records it in the registry if it holds; rgw-go's own replay never removes that head, and V8c's
re-link restores the null version's listing, or leaves a newer null write current.
