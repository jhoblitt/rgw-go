# Phase 2 unit WP: write path

Threat model: two kinds of input. A client adversary meets the request parsers this unit adds
and one authorization check, and these get adversarial review (PP-14):
- the checksum headers, and the aws-chunked trailer section, which authentication reads for
  the signed-trailer payload (WP-3, WP-6, WP-36);
- `?layout`'s `admin=read` cap check (WP-21);
- a part's number, the parts an upload registers and the completion document's part checksums,
  numbered from the sweeps of 2026-11-21 (WP-33 to WP-35).

The otp section's input comes from an admin who holds `metadata=write`, phase 1's check. Its
validation still keeps a careless document from faulting the OSD (defect 11). Everything else
defends shared RADOS state against honest mistakes: a checksum record, a compressed block or
an otp object that the other gateway would misread. Nothing here defends against a malicious
RADOS writer. The record decoder refuses what it cannot read (defect 9), which keeps rgw-go
correct, not safe from one.

Source: `research/research-writepath.md` (the report), researched at v19.2.6 and v20.2.4. This
file's citations are retargeted to v19.2.7 (unit F). Section numbers (§2.1 and so on) are the report's. rgw-go
paths are at origin/main 0239625, the report's base. Where this file departs from the report,
the drafting notes says why.

## Scope

Spec §9, phase 2, in its words: "checksums at Tentacle level, compression and placement on the
write path, … the `?layout` extension. Admin adds the otp metadata section." Spec §8's release
rule applies to checksums: "a Tentacle gateway-side feature is available on a Squid cluster when
its persistent form is a separate attribute, as checksums are, and unavailable when it is a
field of a struct the cluster's radosgw would re-encode without it".

| Item | Surface | Tasks | Stored form |
|---|---|---|---|
| Checksums at Tentacle level | PutObject and UploadPart with `x-amz-checksum-algorithm`, `x-amz-sdk-checksum-algorithm`, `x-amz-checksum-<alg>` as a header or an aws-chunked trailer; UploadPartCopy, which answers its upload's checksum and takes no checksum request header; CreateMultipartUpload's algorithm and `x-amz-checksum-type`; CompleteMultipartUpload's combined checksum; GET and HEAD with `x-amz-checksum-mode`; GetObjectAttributes' `Checksum` and parts; ListParts; the seam POST object (B) writes through | WP-1 to WP-3, WP-5 to WP-9, WP-12 to WP-15 | head attr `user.rgw.cksum` (`rgw::cksum::Cksum` v2); Tentacle's `multipart_upload_info` v4 type and flags and `RGWUploadPartInfo` v6 `cksum` |
| Compression on the write path | the placement's per-class `compression_type` on PutObject, UploadPart, UploadPartCopy, POST object and a streamed CopyObject; the INCOMPRESSIBLE hint | WP-4, WP-10, WP-11, WP-15 | head attr `user.rgw.compression` (`RGWCompressionInfo` v2); the part record's `cs_info`; Ceph's per-codec block framing |
| Placement on the write path | phase 1 serves the rule, the class, the pools and the label. Phase 2 adds the class's compression type and the raw-copy seam lifecycle's transition consumes | WP-10, WP-11 | none new |
| `?layout` | `GET /{bucket}/{key}?layout`, RGWGetObjLayout (D25) | WP-20, WP-21, WP-24 | none: it reads what is stored |
| Admin otp | `GET /admin/metadata/otp` (list); `GET`, `PUT` and `DELETE /admin/metadata/otp?key=user:<uid>` | WP-16 to WP-19, WP-24 | `user:<uid>` in the zone's `otp_pool`, through cls_otp |

Not in this unit: the s3-tests selection port and include list (T: WP-22, WP-23); POST object's
form and policy (B), which writes through WP-5's and WP-6's seams; versioning's MFA check (V13a to V13d),
whose V13a and V13b consume WP-16 and WP-17; lifecycle's transition (C11), which consumes the placement
lookup and WP-11's raw copy; Tentacle's `BucketIndex` (D24).

Exclusions this unit retires or rewrites, at 0239625:
- "Client checksums are ignored until phase 2" (`docs/exclusions.md:2152`), retired by WP-6
  and WP-14;
- "Stored checksums are not shown" (`docs/exclusions.md:4013`), retired by WP-12;
- the checksum line of "Multipart uploads in flight are shared" (`docs/exclusions.md:686-687`),
  rewritten by WP-9;
- the checksum sub-bullet of "aws-chunked framing is read strictly" (`docs/exclusions.md:1798`),
  rewritten by WP-3;
- "A copy that streams its data copies the stored bytes" (`docs/exclusions.md:2207`), rewritten
  by WP-11 (D23);
- "The admin metadata API serves three sections" (`docs/exclusions.md:1646`), rewritten by
  WP-19;
- `?layout`'s 501 in "Tentacle's x-amz-delete-marker is false, or absent, on a missing object"
  (`docs/exclusions.md:4127-4132`), removed by WP-21.

"A requested bucket index answers 501 on Tentacle" (`docs/exclusions.md:2264`) stays (D24).

## Decisions

The index's rulings this unit carries are D21 to D25, each with the report's recommendation as
its ruling (its §8 open questions 1 to 5). The unit's own are WD-1 to WD-17. Every difference
from radosgw below is an exclusion, written by the task named in the last column.

| Id | Decision | Reason | Tasks |
|---|---|---|---|
| D21 | Writes accept CRC32, CRC32C, CRC64NVME, SHA1, SHA256 and SHA512 under AWS's names. They refuse MD5, XXHASH64 and XXHASH128 (no Tentacle type id; main's 9 to 11), BLAKE3 and XXHASH3 with 400 InvalidArgument, before the body. XXHASH3 carries an exclusion: phase 2 takes no XXH3 dependency. Any stored type 0 to 8 is read and rendered, since rendering computes nothing. An UploadPart or a completion of an upload whose stored type rgw-go cannot compute answers 501. | The AWS set where the stored form stays one a v20.2.4 radosgw reads: it indexes its nine-entry table with the stored type ([rgw_cksum.h:88-99](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_cksum.h#L88-L99), [rgw_cksum.h:147-149](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_cksum.h#L147-L149)). Review Focus 4. | WP-1, WP-6, WP-8 |
| D22 | Squid serves single-object checksums (PutObject, POST object) and verifies and stores a part's own supplied value on its part head. CreateMultipartUpload's algorithm is ignored on Squid, as Squid's radosgw ignores it, so no upload type, part-record checksum or combined checksum is stored. | The upload's type and the part record's checksum are struct fields Squid's radosgw re-encodes without ([rgw_common.h:1508-1552](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_common.h#L1508-L1552)); `user.rgw.cksum` is a separate attr (spec §8). | WP-6, WP-8, WP-9, WP-12 |
| D23 | A streamed copy of an uncompressed source into a compressing placement is compressed, on both releases. A compressed source's copy stays raw (owner decision 4). | Tentacle's `RGWCopyObjDPF` compresses it ([rgw_op.cc:5825-5884](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_op.cc#L5825-L5884)); either gateway reads both forms. The exclusion text of the earlier copy decision is rewritten. | WP-11 |
| D24 | Tentacle's CreateBucketConfiguration `BucketIndex` stays 501, with its exclusion. | It sits in no phase (spec §9). | none |
| D25 | `?layout` is the object op RGWGetObjLayout, for a user with the `admin=read` cap. | It exists only as the object op at both tags (§2.4). | WP-20, WP-21 |
| WD-1 | Every combined CRC is stored `V2\|COMBINED\|FULL_OBJECT`. A CRC upload created COMPOSITE gets the composite: the CRC of the concatenated big-endian part CRCs, flags `V2\|COMBINED\|COMPOSITE`. | Defects 2 and 3: radosgw stores a single-part CRC as a composite and ignores a COMPOSITE request. Both records are ones a Tentacle radosgw decodes and renders consistently. | WP-2, WP-9 |
| WD-2 | A checksum value without an algorithm header names its algorithm: the lone `x-amz-checksum-<alg>` header, or the checksum `x-amz-trailer` names. It is verified. Two value headers, or a value or trailer naming another algorithm than the algorithm header, is 400 InvalidRequest. | Defect 6: radosgw stores such a value unverified; AWS verifies it. | WP-6 |
| WD-3 | An UploadPart naming another algorithm than its upload's is 400 InvalidRequest at the part. | radosgw fails it only at completion ([rgw_op.cc:7121-7131](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_op.cc#L7121-L7131)); failing early stores no part completion must refuse. | WP-6 |
| WD-4 | Completion combines exactly the parts the request names, in its order. Its supplied value is any `x-amz-checksum-<alg>` header, CRC64NVME included, and must equal the armored value, or a composite's value without `-N`; anything else is 400 BadDigest. | Defects 1, 4 and 7. The `-N` leniency is radosgw's documented minio case. | WP-6, WP-9 |
| WD-5 | A `partNumber` GET or HEAD with checksum mode renders the part's value bare, COMPOSITE only when its flags say so, as main does. | Defect 5; s3-tests' five `test_multipart_use_cksum_helper_*` expect it ([rgw_rest_s3.cc:569-608](https://github.com/ceph/ceph/blob/f6f2529dd9efccf7710c8a2b561e5a2ab9d48bd3/src/rgw/rgw_rest_s3.cc#L569-L608)). | WP-12 |
| WD-6 | A composite checksum on an object without parts is not shown. A streamed copy drops a composite checksum rather than carry it to a destination without parts. | Squid's radosgw COPY carries the attr to a streamed copy of a multipart source (§4); read back as FULL_OBJECT it would be wrong. | WP-11, WP-12 |
| WD-7 | ListParts reports `ChecksumAlgorithm` and `ChecksumType` from the upload's `multipart_upload_info`. | Defect 8: radosgw reads an attr nothing writes, so never reports them. | WP-12, WP-13 |
| WD-8 | rgw-go names a type as AWS and main do where AWS has it: SHA512 as `x-amz-checksum-sha512` and `ChecksumSHA512`, a stored type 3 as XXHASH3. BLAKE3 keeps Tentacle's `x-rgw-checksum-blake3`. | D21's "AWS's names"; main's table makes sha512 and xxhash3 AWS types ([rgw_cksum.h:93-107](https://github.com/ceph/ceph/blob/f6f2529dd9efccf7710c8a2b561e5a2ab9d48bd3/src/rgw/rgw_cksum.h#L93-L107)). A v20.2.4 radosgw renders `x-rgw-checksum-sha512`. | WP-1, WP-7, WP-13 |
| WD-9 | Compressed blocks are never longer than `rgw_max_chunk_size` of plaintext. zlib's `compressor_message` states the window rgw-go used: -15 for raw deflate, 15 for the zlib wrapper, 31 for gzip, never a narrower one. | A larger block exposes a coexisting radosgw to its ranged-GET loop ("A ranged GET of a compressed object does not spin"); Go's deflate always uses a 32 KiB window, which a narrower one cannot inflate (§4). | WP-4, WP-10 |
| WD-10 | `random` and a codec rgw-go cannot load store the object uncompressed and log once. | radosgw's missing plugin does the same ([rgw_op.cc:4563-4587](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_op.cc#L4563-L4587)); `random` is a teuthology setting. | WP-10 |
| WD-11 | Lifecycle's transition copies raw: `copyData` takes a raw flag that skips every compression and checksum filter and keeps the stored attrs. | `transition_obj` streams with no data-processor factory on both tags ([rgw_rados.cc:5417-5487](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/driver/rados/rgw_rados.cc#L5417-L5487)). | WP-11 |
| WD-12 | `?layout` answers `dump_obj_layout`'s error as an error, not a truncated 200. | Defect 10. | WP-21 |
| WD-13 | An otp put is refused with 400 InvalidArgument before any write for a `step_size` of 0, a type other than TOTP, a seed type other than hex or base32, or a NUL in the key. | Defect 11 takes the class's divide out of reach; the type and seed rules are `radosgw-admin mfa create`'s ([rgw_admin.cc:10810-10817](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_admin.cc#L10810-L10817)). | WP-19 |
| WD-14 | The otp section applies `update-type` as rgw-go's other sections do. Its put answers Squid's 204 with `RGWX_UPDATE_STATUS: applied` and Tentacle's 200 without it, and `RGWX_UPDATE_VERSION: ver:0,tag:` on both. | radosgw applies every otp put whatever `update-type` says ([rgw_otp.cc:120-140](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/driver/rados/rgw_otp.cc#L120-L140), [rgw_otp.cc:70-82](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/driver/rados/rgw_otp.cc#L70-L82)); the status and version headers are its bytes ([rgw_rest_metadata.cc:234-284](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_rest_metadata.cc#L234-L284)). | WP-18, WP-19 |
| WD-15 | An otp put is refused with 400 InvalidArgument, after every device is checked and before any write, when a device's `seed` is longer than 1024 bytes, counted as `len` of the decoded JSON string. A seed radosgw wrote longer still reads back: only writes are bounded. | Defect 13: the class declares a stack array as long as each seed, which nothing bounds below the OSD's 90 MiB write limit (registry, "cls_otp's otp_set puts an array as long as the seed on the OSD's stack"). The decoded string's bytes are what `std::string::length()` counts, so they size the array. 1024 bytes is 8 times the 128 hex characters of RFC 6238's longest key, SHA-512's 64 bytes, which base32 spells in 104. | WP-19 |
| WD-16 | No code of WP-17, WP-19, V13a or V13b formats a struct holding devices in an unexported field, or a device, or any value holding one, under `%p` or `%w`. | fmt prints those without calling `OTPInfo`'s `Format`, which keeps the seed and `seed_bin` out of every other path (WP-16's godoc). V13b writes the emulator's check methods over the device state WP-17 keeps. | WP-17, WP-19, V13a, V13b |
| WD-17 | rgw-go's otp put is one atomic op: radosgw's remove with FAILOK, `create(false)`, version, mtime and `otp_set`, then a raw omap write of `header` holding exactly the document's ids, `otp_header{set<id>}` v1, byte-identical to the class's. Replay state survives the put, as radosgw's does. | Every class call in one op reads the committed omap ([PrimaryLogPG.cc:7779-7800](https://github.com/ceph/ceph/blob/v19.2.7/src/osd/PrimaryLogPG.cc#L7779-L7800), [PrimaryLogPG.cc:7856-7877](https://github.com/ceph/ceph/blob/v20.2.4/src/osd/PrimaryLogPG.cc#L7856-L7877)), so `otp_set` lists the stored ids beside the document's. Class calls alone give exactly the document's ids only when it just drops devices: `otp_set`, then `otp_remove` of the dropped ids. When it adds one device and drops another they fail, as `otp_remove` too reads the committed header, which lacks the added id, and its header write comes last. The raw write covers every case. A put split after its remove would leave an empty object if the gateway died between the two ops. radosgw's put keeps a dropped device's id, after which every `get_all` fails (defect 14). | WP-19 |

## Seams

**Consumed from other units**

- **S2:** the `?layout` route-set file, `internal/s3/layout.go`, and the `op.Env.Layout` field,
  of the `LayoutStore` interface S2 declares in `internal/op/layout.go` with WP-20's signature. WP-21 binds its one
  route there.
- **V6:** `StatObject` follows the OLH when no instance is named, and after a follow
  `ObjectState.Key` is the resolved version's key (`Key.Instance` the version id). `?layout`
  reads that version's head (D25).
- **Phase 1, unchanged:**
  - `op.ZoneInfo.Placement(rule meta.PlacementRule) (Placement, error)` and
    `op.Placement.Compression` (`internal/op/zone.go:18-19`, `internal/op/zone.go:39`);
  - `meta.CompressionInfo` and its encoder (`internal/meta/compression.go:38`);
  - `meta.UploadPartInfo.Cksum` as raw bytes (`internal/meta/multipart.go:114-117`), and
    `meta.MultipartUploadInfo.CksumType` and `CksumFlags` at v4 on Tentacle
    (`internal/meta/multipart.go:201-260`);
  - `compression.NewDecoder` (`internal/compression/codec.go:51-80`);
  - `op.CheckCaps`;
  - `meta.ZoneParams.OTPPool` (`internal/meta/zone_params.go:32`).

**Produced for other units**

| Seam | Task | Consumer |
|---|---|---|
| `cksum.ParseName(name string) (cksum.Type, bool)`, case-insensitive over Tentacle's nine names and main's `xxhash3`; `cksum.ForeignName(name string) bool` for main's MD5, XXHASH64 and XXHASH128 | WP-1 | BC-30 (which form fields are checksum fields), WP-6 |
| `op.ChecksumRequest{Type cksum.Type; Flags uint16; Expected func() (string, bool)}`, `PutParams.Checksum *ChecksumRequest` | WP-5 | BC-32 (POST object's write) |
| the checksum request parser over a field lookup, so POST object passes its form fields where a request passes headers: `op.ChecksumInput{Field func(name string) (string, bool); Trailers Trailers; Body io.Reader}`. The put and part parsers return the body the op hands to the store, wrapped to record its io.EOF Read. BC-32 passes its form's file part as Body | WP-6 | BC-32 |
| `internal/cls/otp`: `OTPInfo` (`otp_info_t` v1) with its JSON, `OTPCheck` (`otp_check_t`), the check-result constants, `OTPObject(uid meta.UserID) string` (`"user:" + uid.String()`, in `ZoneParams.OTPPool`), and the admin calls `Set`, `GetAll`, `Remove`, `GetCurrentTime` | WP-16 | V13a, which adds `ops_check.go` (`Check`, `LookupCheck`) |
| fakerados `OTPClassAt(now func() time.Time) ClassFunc` and `OTPClass()`, assembled from `otpAdminMethods(now)` and `otpCheckMethods(now)`, an empty table in `cls_otp_check.go`, on the clock `now`, which stands for the OSD's; each device's `last_checks` and `last_success` kept in the instance type | WP-17 | V13b, which fills `cls_otp_check.go` |
| the placement lookup for a transition's target class: phase 1's `op.ZoneInfo.Placement(rule)`, which is `valid_placement` plus the pools and compression type. WP adds no new placement seam | existing | C11 |
| `copyData`'s raw flag: the stored bytes and attrs, no compression or checksum filter (WD-11) | WP-11 | C11 |
| `internal/op/multipart.go` and `internal/op/object.go`'s checksum fields, landed first | WP-5 | L5a and V's fields, line-local after it |

The parser seam sketch, for BC-32's use (names are the implementer's; the shape binds):

```go
type Trailers interface{ Trailer(name string) (string, bool) }
type ChecksumInput struct{ Field func(name string) (string, bool); Trailers Trailers; Body io.Reader }
type UploadChecksum struct{ Type cksum.Type; Flags uint16 }
func ChecksumForPut(in ChecksumInput, rel denc.Release) (*ChecksumRequest, io.Reader, error)
func ChecksumForPart(in ChecksumInput, up UploadChecksum, rel denc.Release) (*ChecksumRequest, io.Reader, error)
func ChecksumForCreate(in ChecksumInput, rel denc.Release) (UploadChecksum, error)
func SuppliedForComplete(in ChecksumInput) (*ChecksumRequest, error)
```

## Hot files

| File | Tasks here | Other units | Rule |
|---|---|---|---|
| `internal/op/{object,multipart,objectread}.go`, `internal/memstore/{object,multipart}.go`, the fakes | WP-5 | V6, V8a, L5a | WP-5 adds every field this unit needs, in one PR, early. Other units' fields are line-local. The task that changes an interface regenerates the fakes and updates memstore. |
| `internal/driver/put.go`, `stripe.go` (`putStream`, the tail writer) | WP-10 (a), WP-10 (b), WP-8 | V7a works in `headwrite.go` | WP-10 (a) splits the body into a plaintext stage and a stored stage; WP-10 (b) and WP-8 each add one stage |
| `internal/driver/headwrite.go` | WP-10 (a) (the head's hint) | V7a, L5a | one line-local hint argument |
| `internal/driver/mp_part.go`, `mp_upload.go`, `mp_complete.go` | WP-10 (b), WP-8, WP-9 | V7b (versioned completion), L5a (the upload's lock fields) | WP-10 (b), WP-8 and WP-9 share `mp_part.go`. `CreateUpload`'s info literal is line-local. The combination lives in a new `mp_cksum.go`, called once after completion's assembly loop has matched every named part, never inside it. |
| `internal/driver/copy.go` | WP-11 | V7b | each its own part |
| `internal/op/{putobject,uploadpart,initmultipart,completemultipart}.go` | WP-6 (one call each; the parsing in `internal/op/checksumreq.go`) | V11, BC-26 | WP-6, V11 and BC-26 share function bodies |
| `internal/op/getobject.go`, `objectread.go`, `listparts.go` | WP-12 | V6, V14a, BC-14 | line-local |
| `internal/s3/putobject.go`, `multipart.go`, `getobject.go`, `getobjattrs.go` | WP-7, WP-13 | V11, V14a, L5b, C8, BC-26 | Each task adds its headers in its own helper (WP's in `internal/s3/checksum.go`), one call line per site; whichever lands first, the later rebases (index, "Where relationships live"). |
| `internal/driver/metadata.go`, `internal/op/adminmetadata.go` | WP-18, WP-19 | phase 3's roles, user_policy, group and topic sections | WP-18 turns the switches into tables, one file per section; WP-19 and phase 3 each add a file and a row |
| `internal/cls/otp/` | WP-16, WP-19 | V13a | WP-16 owns the package and its types; WP-19 adds `otp_header`'s encoding to `types.go`; V13a adds `ops_check.go` |
| `internal/testutil/fakerados/cls_otp*.go` | WP-17 | V13b | WP-17 owns `cls_otp.go`; V13b writes only `cls_otp_check.go` |
| `internal/auth/chunked.go`, `payload.go`, `internal/op/identity.go` | WP-3 | BC-31 adds a new file and edits none of these | single owner |
| the T unit's s3-tests lists, the ledgers and known-differences files | WP-14 | every unit's recording | WP-14 edits only its own lines |
| `docs/differences.md`, `docs/ceph-upstream-bugs.md`, `docs/cgo-limitations.md` | most tasks | every unit | append-only per PP-5; each PR edits only its own entries |

## Tasks

Squid has no checksum code: v19.2.6 has no `rgw_cksum*` or `rgw_crc_digest.h` file and no
GetObjectAttributes, and its only checksum references are the aws-chunked trailer framing
(§2). Every checksum citation below is therefore v20.2.4's alone; the Squid behaviour is D22's.
The compression sources are the same at both tags but for the QAT and UADK offload paths
(`git diff v19.2.6 v20.2.4 --stat -- src/compressor src/rgw/rgw_compression.cc`), so a
v20.2.4-only citation there stands for both. cls_otp is identical at both tags but for the
client's `otp_check`.

### Task WP-1: checksum types and record

- **Layer:** pure library. **Files:** create `internal/cksum/{doc.go,type.go,record.go}` and
  their suite; a leaf package importing `denc` only. **Cluster:** no.
- **Consumes:** `denc`. **Produces:**
  - `type Type uint16` with Tentacle's nine ids, none 0 to crc64nvme 8;
  - `ParseName(name string) (Type, bool)` and `ForeignName(name string) bool` (Seams);
  - `(Type).Info() Info`, with `Info{Name, Header, Element string; DigestSize int; AWS, CRC bool}`;
  - `(Type).Writable() bool`, D21's six;
  - `type Cksum struct{ Type Type; Digest []byte; Flags uint16 }`, with
    `(Cksum).Encode(e *denc.Encoder, r denc.Release)`, `DecodeCksum(d *denc.Decoder) Cksum` and
    `(Cksum).Armor() string`;
  - `(Cksum).Composite() bool`, `(Cksum).ObjectType(multipart bool) string` and
    `(Cksum).PartType() string`, each answering `FULL_OBJECT` or `COMPOSITE`;
  - `FlagsOf(Type) uint16`, `Permitted(Type, flags uint16) bool`, and `FlagV2`,
    `FlagComposite`, `FlagFullObject`, `FlagCombined`.
- **Behaviour:**
  1. **Types.** none 0, crc32 1, crc32c 2, xxh3 3, sha1 4, sha256 5, sha512 6, blake3 7,
     crc64nvme 8, with digest sizes 4, 4, 8, 20, 32, 64, 32, 8 ([rgw_cksum.h:41-52](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_cksum.h#L41-L52),
     [rgw_cksum.h:88-99](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_cksum.h#L88-L99)). crc32, crc32c and crc64nvme are CRCs.
  2. **Names.** `ParseName` matches case-insensitively, as `parse_cksum_type` does
     ([rgw_cksum.h:293-300](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_cksum.h#L293-L300)), over Tentacle's names and main's `xxhash3` for
     type 3 ([rgw_cksum.h:41-56](https://github.com/ceph/ceph/blob/f6f2529dd9efccf7710c8a2b561e5a2ab9d48bd3/src/rgw/rgw_cksum.h#L41-L56)).
     `ForeignName` is true for main's `md5`, `xxhash64` and `xxhash128`, which have no Tentacle
     id.
  3. **Header and element names** follow WD-8:
     - an AWS type's header is `x-amz-checksum-<name>`, any other's `x-rgw-checksum-<name>`, and
       the element `Checksum<NAME>` ([rgw_cksum.h:177-192](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_cksum.h#L177-L192));
     - rgw-go's AWS set is v20.2.4's (crc32, crc32c, sha1, sha256, crc64nvme) plus main's sha512
       and xxhash3 ([rgw_cksum.h:93-107](https://github.com/ceph/ceph/blob/f6f2529dd9efccf7710c8a2b561e5a2ab9d48bd3/src/rgw/rgw_cksum.h#L93-L107));
     - blake3 stays `x-rgw-checksum-blake3`.
  4. **The armor** is the base64 of the raw digest ([rgw_cksum.h:199-207](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_cksum.h#L199-L207)). A CRC
     digest is big-endian ([rgw_crc_digest.h:41-121](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_crc_digest.h#L41-L121)).
  5. **The record** is `Cksum::encode`: ENCODE_START(2, 1), u16 type, u16 digest size, the
     digest, u16 flags. A v1 record decodes with flags 0
     ([rgw_cksum.h:258-281](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_cksum.h#L258-L281)).
  6. **Refusals (defect 9).** A decode fails for a type above 8 and for a digest size other than
     the type's, so a reader turns either into "no checksum". `Encode` is reached only with a
     `Cksum` that `Finish` (WP-2) or `DecodeCksum` built, neither of which yields one; a
     `Valid() error` method lets the driver (WP-8) check before it sets the attr.
  7. **Flags.** V2 0x1, COMPOSITE 0x2, FULL_OBJECT 0x4, COMBINED 0x8. `Composite` means both
     COMPOSITE and COMBINED ([rgw_cksum.h:104-113](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_cksum.h#L104-L113),
     [rgw_cksum.h:163-175](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_cksum.h#L163-L175)).
  8. **`ObjectType`** is `get_checksum_type`: FULL_OBJECT for a non-multipart object; for a
     multipart one FULL_OBJECT only when V2 is set and the record is not composite, else
     COMPOSITE ([rgw_cksum.h:382-399](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_cksum.h#L382-L399)). **`PartType`** is main's
     `get_part_checksum_type`: COMPOSITE only when the flags say so (WD-5).
  9. **`FlagsOf`** is `cksum_flags_of`: FULL_OBJECT for a CRC, 0 for none, COMPOSITE otherwise.
     **`Permitted`** is `permitted_cksum_algo_and_type`: none passes; COMPOSITE passes unless
     crc64nvme; FULL_OBJECT or 0 passes only for a CRC ([rgw_cksum.h:340-356](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_cksum.h#L340-L356)).
- **Specs:**
  - the type, name, size and flag tables as `DescribeTable` rows, `xxhash3` and `XXH3` both
    type 3, `MD5` foreign, `FOO` neither;
  - v1 and v2 records from hand-built encodings of `Cksum::encode`; WP-14 adds goldens captured
    from radosgw-written attrs to this suite (ceph-dencoder has no `rgw::cksum::Cksum`);
  - each refusal: type 9, type 65535, a digest size of 64 on a crc32, a truncated record;
  - `ObjectType` over every flag set radosgw writes: 0, an upload's flags without V2, and the
    two combined forms, multipart and not.
- **Exclusions and registry:** the registry entry for defect 9 (security, privileged: a RADOS
  writer of the attr or a newer radosgw; unreproduced), also sent to the rgw-bug-reproduction
  session. No exclusion: rgw-go writes nothing radosgw would not.
- **PR:** one. **Brief:** about 150 lines.

### Task WP-2: digests and combiners

- **Layer:** pure library. **Files:** create `internal/cksum/{digest.go,combine.go}` and specs.
  **Cluster:** no.
- **Consumes:** WP-1. **Produces:**
  - `NewHash(t Type) (hash.Hash, error)`, whose `Sum` is the stored digest, an error for a type
    that is not `Writable`;
  - `Finish(t Type, h hash.Hash, flags uint16) Cksum`;
  - `NewCombiner(t Type, flags uint16) Combiner`, with
    `Combiner interface{ Append(part Cksum, partSize uint64) error; Final() Cksum }`.
- **Behaviour:**
  1. **The CRCs.** CRC32 is IEEE and CRC32C is Castagnoli, from `hash/crc32`. CRC64NVME is
     `hash/crc64` with the reflected NVMe polynomial, init and xorout all ones as `hash/crc64`
     applies them. Go's `Sum` appends big-endian, which is the stored order.
  2. **The digests** are `crypto/sha1`, `crypto/sha256` and `crypto/sha512`.
  3. **The combiner** follows [rgw_cksum.cc:96-155](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_cksum.cc#L96-L155):
     - a CRC upload combines `crc(a||b)` from `crc(a)`, `crc(b)` and `len(b)`
       ([rgw_cksum.cc:31-89](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_cksum.cc#L31-L89)), and ORs
       FULL_OBJECT|COMBINED into the flags;
     - any other type digests the concatenated raw part digests and ORs COMPOSITE|COMBINED.
  4. **WD-1's two corrections.** A CRC upload whose flags say COMPOSITE gets the composite: the
     same CRC over the concatenated big-endian part CRCs, flags `V2|COMBINED|COMPOSITE`. Every
     combined CRC is stored `V2|COMBINED|FULL_OBJECT`, a single part included.
  5. **The CRC combination** is zlib's GF(2) operator method, generic over 32 and 64 bits: square
     the shift operator for each bit of `len(b)` and apply it to `crc(a)`, then XOR `crc(b)`. The
     brief states it in prose; no lookup table is copied.
  6. `Append` refuses a part of another type.
- **Specs:**
  - radosgw's vectors: CRC32 `mLLFvQ==`, CRC32C `ldwuSw==`
    ([test_rgw_cksum.cc:106-143](https://github.com/ceph/ceph/blob/v20.2.4/src/test/rgw/test_rgw_cksum.cc#L106-L143)), and the awscli CRC64NVME values
    `wiBA+PSv41M=` and `oa2U66pdPLk=` ([test_rgw_cksum.cc:440-467](https://github.com/ceph/ceph/blob/v20.2.4/src/test/rgw/test_rgw_cksum.cc#L440-L467));
  - the s3-tests values: 1024 × `A` gives SHA256 `arcu6553sHVAiX4MjW0j7I7vD4w6R+Gz9Ok0Q9lTa+0=` and
    CRC64NVME `Qeh8oXvGiSo=`; the 5 MiB A, B and C parts combine to CRC32 `WgDhBQ==`, CRC32C
    `xU+Krw==`, CRC64NVME `i+6LR0y3eFo=`, SHA1 `sizjvY4eud3MrcHdZM3cQ/ol39o=-3` and SHA256
    `uWBwpe1dxI4Vw8Gf0X9ynOdw/SS6VBzfWm9giiv1sf4=-3`;
  - the property crc(a‖b) = combine(crc(a), crc(b), len(b)) over random splits, with lengths 0,
    1 and 2^20+3, for each CRC;
  - a COMPOSITE CRC32 upload, and a single-part CRC32 upload stored FULL_OBJECT with V2.
- **Exclusions and registry:** WD-1's exclusion, naming defects 2 and 3; their registry
  entries (S3-correctness, unreproduced; WP-14 reproduces them).
- **PR:** one. **Brief:** about 180 lines.

### Task WP-3: trailer values

- **Layer:** authentication. **Files:** modify `internal/auth/chunked.go`, `payload.go`; add
  the `Trailers` field to `op.AuthResult` (`internal/op/identity.go:58-81`). **Cluster:** no.
- **Consumes:** phase 1's aws-chunked reader. **Produces:** `op.AuthResult.Trailers op.Trailers`
  (Seams): nil for a payload with no trailer, and answering only after `Body` has returned its
  EOF.
- **Behaviour:**
  1. radosgw puts each trailer `x-amz-trailer` names into the request's environment as it
     completes the body ([rgw_auth_s3.cc:1459-1488](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_auth_s3.cc#L1459-L1488)).
  2. rgw-go parses the trailer section as lines, under phase 1's bound and rules ("aws-chunked
     trailer sections are read line by line", `docs/exclusions.md:1861`), for the signed-trailer
     and the unsigned-trailer payloads alike. Today it parses only the signed one
     (`internal/auth/chunked.go:382-433`, the early return at `internal/auth/chunked.go:395-398`).
  3. A trailer's value is that of the first line bearing exactly a listed name, untrimmed, as
     phase 1 reads the signed section. Unlisted lines stay ignored.
  4. `Trailer` before EOF answers not found. The signed payload's signature check is unchanged,
     and still runs before the trailers are offered.
- **Specs:** both payloads with a CRC32 trailer; a listed name that never arrives; a value asked
  for before EOF; the existing 1 KiB section bound on the unsigned payload; the signature
  mismatch still SignatureDoesNotMatch with no trailer offered.
- **Exclusions and registry:** rewrites the checksum sub-bullet of "aws-chunked framing is read
  strictly" (`docs/exclusions.md:1798`): values are now kept.
- **Review:** adversarial (an authentication parser).
- **PR:** one. **Brief:** about 120 lines.

### Task WP-4: block encoders

- **Layer:** pure library. **Files:** create `internal/compression/encode.go` and specs.
  **Cluster:** no.
- **Consumes:** klauspost/compress (zstd, snappy) and pierrec/lz4/v4, already in go.mod, and
  `compress/flate`; no new dependency. **Produces:**
  - `type EncoderOptions struct{ ZlibLevel, ZlibWinsize, ZstdLevel int }`;
  - `NewEncoder(codec string, o EncoderOptions) (Encoder, error)`, `ErrUnknownCodec` otherwise;
  - `Encoder interface{ Encode(dst, src []byte) (block []byte, message *int32, err error) }`.
- **Behaviour:** each codec's Ceph framing, so either gateway decodes the block (§2.2):
  1. **zlib:** one byte 0, then a deflate stream at the level
     ([ZlibCompressor.cc:94-154](https://github.com/ceph/ceph/blob/v20.2.4/src/compressor/zlib/ZlibCompressor.cc#L94-L154); the
     options [global.yaml.in:768-781](https://github.com/ceph/ceph/blob/v20.2.4/src/common/options/global.yaml.in#L768-L781)). WD-9's message: -15 for a
     negative winsize (raw deflate), 15 for a winsize of 8 to 15 (the zlib wrapper), 31 above 15
     (gzip). Never a narrower window than the 32 KiB Go's deflate uses.
  2. **zstd:** a le32 decompressed length, then one frame at the level klauspost maps from
     `compressor_zstd_level` ([ZstdCompressor.h:29-60](https://github.com/ceph/ceph/blob/v20.2.4/src/compressor/zstd/ZstdCompressor.h#L29-L60)).
  3. **lz4:** a u32 count of 1, then one (u32 origin_len, u32 compressed_len) pair, then the
     block ([LZ4Compressor.cc:36-80](https://github.com/ceph/ceph/blob/v20.2.4/src/compressor/lz4/LZ4Compressor.cc#L36-L80)).
  4. **snappy:** a raw snappy block.
- **Specs:** each codec round-trips through phase 1's `NewDecoder`; the framing bytes (zlib's
  leading 0, zstd's length, lz4's count and pair); the message per winsize, including 8, which
  the registry's "compressor_zlib_winsize 8" entry names, written as 15; an empty input; an
  unknown codec.
- **Exclusions and registry:** none (the zlib message choice is WP-10's exclusion).
- **PR:** one. **Brief:** about 140 lines.

### Task WP-5: the checksum contract on the op and store seams

- **Layer:** op contract, with memstore and the fakes. **Files:** modify
  `internal/op/{object,multipart,objectread}.go`; create `internal/op/checksum.go`; modify
  `internal/memstore/{object,multipart}.go`, the regenerated `opfakes`, and
  `internal/op/conformance`. **Cluster:** no.
- **Consumes:** WP-1; WP-2 for memstore's computation. **Produces** (additive fields):
  - `ChecksumRequest` and `UploadChecksum` (Seams), in `checksum.go`; `Expected` is called once
    the body is read, so a trailer's value is there;
  - `PutParams.Checksum *ChecksumRequest` (PutObject and PutPart);
  - `PutResult.Checksum *cksum.Cksum`;
  - `UploadParams.Checksum UploadChecksum` and `Upload.Checksum UploadChecksum`;
  - `Upload.SuppliedChecksum *ChecksumRequest`, request-scoped like `Upload.WriteTag`, so
    `Complete`'s signature does not change;
  - `PartResult.Checksum` and `Part.Checksum`, `*cksum.Cksum`;
  - `ObjectState.Checksum *cksum.Cksum`, nil when absent or undecodable;
  - `ObjectPart.Checksum *cksum.Cksum`.
- **Behaviour:** memstore computes, verifies and stores as the driver will (WP-8, WP-9), so the
  op tasks' specs run against it. Its conformance cases sit in two entry points of their own,
  since the driver's integration suite calls `Run` before the driver computes a checksum:
  `conformance.RunObjectChecksums` (cases 1 and 2), which the driver joins in WP-8, and
  `conformance.RunMultipartChecksums` (cases 3 and 4), which it joins in WP-9:
  1. a verified checksum is stored and returned on stat;
  2. a mismatch is BadDigest, with nothing written;
  3. a part's type must match its upload's;
  4. completion combines exactly the listed parts (WD-4).
- **Specs:** the four conformance cases on memstore; the fakes regenerate cleanly; every phase 1
  suite passes unchanged.
- **Exclusions and registry:** none.
- **PR:** one. **Brief:** about 200 lines.

### Task WP-6: checksum requests

- **Layer:** op. **Files:** create `internal/op/checksumreq.go` and specs; one call each in
  `internal/op/{putobject,uploadpart,initmultipart,completemultipart}.go`. **Cluster:** no.
- **Consumes:** WP-1, WP-3's `Trailers`, WP-5. **Produces:** `ChecksumInput` and the four
  parser functions (Seams), which BC-32 calls with POST object's form fields and its file part
  as the body.
- **Behaviour:**
  1. **The algorithm** of a PutObject or UploadPart, first match wins:
     1. `x-amz-checksum-algorithm`, else `x-amz-sdk-checksum-algorithm`, radosgw's order
        ([rgw_cksum_pipe.h:65-82](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_cksum_pipe.h#L65-L82));
     2. else the one `x-amz-checksum-<alg>` header present (WD-2);
     3. else the checksum `x-amz-trailer` names (WD-2);
     4. else, for a part, its upload's type and flags ([rgw_op.cc:4471-4472](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_op.cc#L4471-L4472));
     5. else none: nothing is computed.

     UploadPartCopy takes none of these headers, and its copy part takes its upload's type and
     flags (WP-8 rule 5). AWS's API model defines no checksum request header for it: aws-sdk-go
     v1.55.8's `UploadPartCopyInput` has none, where `UploadPartInput` has
     `x-amz-sdk-checksum-algorithm` and `x-amz-checksum-*`. A v20.2.4 radosgw honours them: its
     Factory reads the copy request's own headers, and an algorithm header wins over the upload's
     type ([rgw_op.cc:4601-4611](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_op.cc#L4601-L4611), [rgw_cksum_pipe.cc:40-73](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_cksum_pipe.cc#L40-L73)). It verifies a
     value header ([rgw_op.cc:4759-4790](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_op.cc#L4759-L4790)), so it can answer BadDigest to a header the
     model does not define for the operation, and it lets a copy part store a type its completion
     then refuses with InvalidRequest ([rgw_op.cc:7121-7131](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_op.cc#L7121-L7131)). v19.2.7 computes nothing
     for a copy part. rgw-go follows AWS's model and ignores the headers; that is an exclusion.
  2. **Names** go through `cksum.ParseName`. Each refusal is 400 InvalidArgument, radosgw's
     EINVAL ([rgw_cksum_pipe.cc:40-73](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_cksum_pipe.cc#L40-L73),
     [rgw_op.cc:4601-4611](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_op.cc#L4601-L4611)):
     - an algorithm header with no value, or naming no algorithm;
     - a `ForeignName` (MD5, XXHASH64, XXHASH128): Review Focus 4;
     - a Tentacle type that is not `Writable` (XXHASH3 or XXH3, BLAKE3), D21.
  3. **Conflicts** are 400 InvalidRequest (WD-2): two value headers; a value header or a trailer
     naming another algorithm than the algorithm header.
  4. **The expected value** is the value header's, or the trailer's through `Trailers` once the
     body is read. With neither, the computed checksum is stored unverified, as radosgw and the
     AWS SDKs' flow expect.
     - `Trailer` answers not found both before Body has returned io.EOF and for a trailer never
       sent (WP-3's review), so WP-6 records the io.EOF itself. `ChecksumInput` carries the body.
       `ChecksumForPut` and `ChecksumForPart` return it wrapped so that the wrapper records the
       Read that returns io.EOF, and the op hands the store that wrapped body.
     - A trailer's `Expected` called before that Read answers `("", true)`, a value no armored
       checksum equals. WP-5's `bodyChecksum` turns it into 400 BadDigest with nothing written,
       so an early ask fails closed and cannot store a checksum unverified.
     - Both stores make that Read on every correct upload (`internal/memstore/object.go:278`,
       `internal/driver/stripe.go:357-370`), so a correct upload is unaffected.
  5. **A part.**
     - A part naming another algorithm than its upload's is 400 InvalidRequest (WD-3).
     - A part, or a completion, of an upload whose stored type rgw-go cannot compute is 501
       NotImplemented with nothing written (D21): xxh3, blake3, or a type above 8 that a newer
       radosgw stored.
  6. **CreateMultipartUpload** ([rgw_rest_s3.cc:4507-4521](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_rest_s3.cc#L4507-L4521)):
     - the same two algorithm headers. A name that is no algorithm is none, without an error,
       as radosgw takes it. An algorithm D21 refuses is 400 InvalidArgument, as on PutObject
       (the notes say why);
     - `x-amz-checksum-type`: `full_object` gives FULL_OBJECT and `composite` COMPOSITE,
       case-insensitively; any other value gives 0; absent, `FlagsOf`
       ([rgw_cksum_pipe.h:138-154](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_cksum_pipe.h#L138-L154));
     - a pair `Permitted` refuses is 400 InvalidRequest ([rgw_cksum.h:340-356](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_cksum.h#L340-L356)).
  7. **CompleteMultipartUpload.** The supplied value is the `x-amz-checksum-<alg>` header naming
     the upload's type, CRC64NVME included (WD-4; radosgw's scan stops before it,
     [rgw_cksum_pipe.h:120-136](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_cksum_pipe.h#L120-L136)). A value header naming another type is the
     comparison's 400 BadDigest. It travels in `Upload.SuppliedChecksum`.
  8. **Squid (D22).** CreateMultipartUpload's algorithm and type are ignored, with no error. A
     part takes no upload type. A part's own value follows rules 1 to 4. Completion's supplied
     value is ignored.
  9. **Where in the flow.** Every refusal comes where radosgw's Factory runs: after
     authorization, before the body is read ([rgw_op.cc:4563-4616](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_op.cc#L4563-L4616)).
- **Specs** (counterfeiter fakes and memstore):
  - a table from header sets to `ChecksumRequest` or error, per op and release, for each rule;
  - **Review Focus 4: an algorithm a v20.2.4 radosgw cannot read is refused at write.** Rows: MD5,
    XXHASH64 and XXHASH128, in any case, as `x-amz-checksum-algorithm`,
    `x-amz-sdk-checksum-algorithm`, a lone value header and an `x-amz-trailer`, on PutObject,
    UploadPart and CreateMultipartUpload. Each is 400 InvalidArgument and the store is never
    called, so nothing is stored. A part, and a completion, of an upload whose stored type is
    9, 10 or 11 answer 501 with `PutPart` and `Complete` never called;
  - the same shape for XXHASH3 and BLAKE3;
  - the refusals reach no body read: the fake's body reader is untouched;
  - an early ask: a trailer's `Expected` called before the wrapped body has returned io.EOF
    answers `("", true)`, so the store answers 400 BadDigest and writes nothing; called after,
    it answers the trailer's value. No early ask stores a checksum unverified;
  - CompleteMultipartUpload with a CRC64NVME value, and with a value of another type;
  - an UploadPartCopy with an algorithm header of another type than its upload's and a wrong
    value header succeeds, its part computed under its upload's type, and so does one whose
    algorithm header names an algorithm rule 2 refuses on UploadPart, MD5 or BLAKE3 (rule 1).
- **Exclusions and registry:**
  - retires "Client checksums are ignored until phase 2" (`docs/exclusions.md:2152`), with
    WP-14 confirming the recorded outcomes;
  - new: D21's refusals with XXHASH3's no-dependency reason; WD-2's inference and conflicts;
    WD-3; D22's Squid limits; CreateMultipartUpload's refused algorithm; UploadPartCopy's
    checksum request headers ignored (rule 1);
  - new: the plain `STREAMING-AWS4-HMAC-SHA256-PAYLOAD` sent with `x-amz-trailer` keeps no
    trailers (WP-3; `docs/differences.md`, "aws-chunked trailer sections are read line by line").
    A Tentacle radosgw verifies the checksum an algorithm header, or a part's upload type, names
    against such a trailer:
    - the filter `RGWPutObj_Cksum::Factory` builds
      ([rgw_op.cc:4601-4611](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_op.cc#L4601-L4611)),
      for a part with no algorithm header from the upload's `multipart_cksum_type`
      ([rgw_op.cc:4471-4472](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_op.cc#L4471-L4472)),
      reads its value through `RGWPutObj_Cksum::expected`
      ([rgw_cksum_pipe.h:193-200](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_cksum_pipe.h#L193-L200));
    - rgw-go stores that checksum unverified, the part's included (rule 1.4, behaviour 4);
  - the registry entries for defects 4 (the part half) and 6: S3-correctness, unreproduced;
    WP-14 reproduces them.
- **Review:** adversarial (a client-facing parser).
- **PR:** one. **Brief:** about 200 lines.

### Task WP-7: checksum headers on writes

- **Layer:** S3 handler. **Files:** create `internal/s3/checksum.go`; one call each in
  `internal/s3/putobject.go` and `multipart.go`. **Cluster:** no.
- **Consumes:** WP-6; WP-1's names. **Produces:** the write responses' checksum headers and
  elements.
- **Behaviour:**
  1. The handler hands WP-6 a `Field` lookup over the request's headers and the request's
     `AuthResult.Trailers`.
  2. PutObject, UploadPart and UploadPartCopy answer `x-amz-checksum-type: FULL_OBJECT` and the
     value header for an AWS type ([rgw_rest_s3.cc:2891-2925](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_rest_s3.cc#L2891-L2925)),
     with WD-8's names.
  3. CreateMultipartUpload answers `x-amz-checksum-algorithm` upper-cased and no
     `x-amz-checksum-type` ([rgw_rest_s3.cc:4540-4542](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_rest_s3.cc#L4540-L4542)); nothing on Squid.
  4. CompleteMultipartUpload answers `Checksum<ALG>`, with `-N` for a composite, and
     `ChecksumType` ([rgw_rest_s3.cc:4635-4640](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_rest_s3.cc#L4635-L4640)); nothing on Squid.
- **Specs:** each response per release, bodies byte-compared with xmltext; a request with no
  checksum sends neither header; SHA512's `x-amz-checksum-sha512`.
- **Exclusions and registry:** WD-8's naming, which differs from a v20.2.4 radosgw's
  `x-rgw-checksum-sha512`.
- **PR:** one. **Brief:** about 140 lines.

### Task WP-8: PUT and part checksums

- **Layer:** driver. **Files:** modify `internal/driver/put.go`, `mp_part.go`, `stat.go`, and
  `test/integration/metadata_test.go`. **Cluster:** no; its integration spec runs in the nightly
  workflow and in WP-15's cluster run.
- **Consumes:** WP-2, WP-5, WP-10 (b)'s stages. **Produces:** the stored `user.rgw.cksum` on
  heads and part heads, the part record's checksum, and `ObjectState.Checksum`.
- **Behaviour:**
  1. A plaintext sink, WP-10 (a)'s stage, hashes the body beside the MD5 with `cksum.NewHash`.
  2. After the body, radosgw's order ([rgw_op.cc:4757-4790](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_op.cc#L4757-L4790)): the length check,
     aws4 completion, the second quota check, Content-MD5 (400 BadDigest), the supplied ETag
     (422), then the checksum.
     - The checksum compares the expected value with the computed armor as strings
       ([rgw_cksum_pipe.h:193-211](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_cksum_pipe.h#L193-L211)).
     - A mismatch is 400 BadDigest before the head write, with the tails written so far
       discarded as phase 1 discards them on a Content-MD5 mismatch.
  3. `user.rgw.cksum` goes into the same guarded head write, with radosgw's flags: 0 on an
     object and the upload's flags on a part. `finalize()` leaves V2 clear on every stored
     checksum ([rgw_cksum_pipe.h:187-191](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_cksum_pipe.h#L187-L191)).
  4. A part head carries the part's `user.rgw.cksum` on both releases. The part record carries it
     as `RGWUploadPartInfo.cksum` at version 6 on Tentacle only
     ([rgw_putobj_processor.cc:525-584](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/driver/rados/rgw_putobj_processor.cc#L525-L584)).
  5. `CopyPart` hashes the decoded source with its upload's type and flags through the same
     stage, and takes no checksum request header, as AWS defines none for UploadPartCopy (WP-6
     rule 1).
  6. `StatObject` decodes the attr into `ObjectState.Checksum`; a record WP-1 refuses gives nil.
  7. **The store's own guard.** A `ChecksumRequest` whose type is not `Writable` is refused with
     InvalidArgument before any write, and `Cksum.Valid` is checked before the attr is set, so no
     caller can store a type above 8 (Review Focus 4).
- **Specs** (fakerados):
  - the attr's bytes for each writable type, an object's and a part's;
  - **Review Focus 4: the store never writes a type a v20.2.4 radosgw cannot read.**
    PutObject and PutPart given a request of type 9, 10, 11 or 65535, as a caller that skipped
    the op would pass it, write no tail, head or index entry. Every `user.rgw.cksum` the suite
    writes decodes under WP-1 with a type of at most 8;
  - a mismatch writes no head and leaves no tail; both Content-MD5 and the checksum wrong is
    the Content-MD5 BadDigest;
  - the part record on each release;
  - a stat of a v1 record, a type-9 record and a truncated one: nil, with no error;
  - the emulator needs nothing new: the attr rides the head write's existing xattr step;
  - the driver's integration suite in `test/integration/metadata_test.go` calls
    `conformance.RunObjectChecksums` (WP-5) beside `Run`, and its cases pass on both releases in
    the nightly integration workflow and in WP-15's cluster run.
- **Exclusions and registry:** no exclusion of its own (WP-6 writes the request rules). It
  updates the rgw-go line of the registry entry "radosgw aborts on a checksum-mode GET of an
  object whose checksum attr has bytes past its record", which says rgw-go reads no checksum
  attr, to say how `StatObject` reads a record with bytes past it (rule 6).
- **PR:** one. **Brief:** about 180 lines.

### Task WP-9: multipart checksums

- **Layer:** driver. **Files:** modify `internal/driver/mp_upload.go`, `mp_list.go`,
  `mp_complete.go`, and `test/integration/metadata_test.go`; create
  `internal/driver/mp_cksum.go`. **Cluster:** no; its integration spec runs in the nightly
  workflow and in WP-15's cluster run.
- **Consumes:** WP-2, WP-5, WP-8. **Produces:** the upload's stored type and flags, ListParts'
  part checksums, and the combined checksum.
- **Behaviour:**
  1. **CreateUpload** writes the type and flags into `multipart_upload_info` at v4 on Tentacle,
     and at v2 without them on Squid ([rgw_common.h:1552-1609](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_common.h#L1552-L1609),
     [rgw_common.h:1508-1552](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_common.h#L1508-L1552)), as radosgw's init does
     ([rgw_op.cc:7003-7010](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_op.cc#L7003-L7010), [rgw_sal_rados.cc:4150-4154](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/driver/rados/rgw_sal_rados.cc#L4150-L4154)).
  2. **GetUpload** decodes them into `Upload.Checksum`. **ListParts** returns each part's
     checksum from its record.
  3. **Complete**, on Tentacle, for an upload with a type ([rgw_op.cc:7211-7341](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_op.cc#L7211-L7341)):
     1. Under the completion lock, once every named part is matched to an uploaded one, it
        combines exactly the parts the request names, in its order, from the part records the
        assembly read, through WP-2's combiner (WD-4, defect 1). The combination is one function
        in `mp_cksum.go`, called once after the assembly loop, never per part inside it, as
        `MultipartStore.Complete` documents (WP-5): a completion with both a part fault and a
        checksum fault answers the part fault, InvalidPart or EntityTooSmall.
     2. A named part without a checksum, or of another type, is 400 InvalidRequest
        ([rgw_op.cc:7105-7131](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_op.cc#L7105-L7131)).
     3. The armored value carries `-<parts named>` when the result is composite.
     4. The supplied value (WD-4) is compared before the head write; a mismatch is 400
        BadDigest.
     5. The combined record goes into the head's attrs.
     6. A retried completion answers from the stored checksum ([rgw_op.cc:7474-7501](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_op.cc#L7474-L7501)).
  4. **Squid** writes v2 info and combines nothing (D22).
- **Specs** (fakerados):
  - two- and three-part uploads, composite and full-object, each CRC and digest type;
  - an upload holding a part the request omits: InvalidPart with nothing written, never
    InvalidRequest or BadDigest from the omitted part (defect 1's precedence form);
  - a part fault beside a checksum fault answers the part fault (rule 3.1);
  - the driver's integration suite in `test/integration/metadata_test.go` calls
    `conformance.RunMultipartChecksums` (WP-5) beside `Run`, and its cases pass on both
    releases in the nightly integration workflow and in WP-15's cluster run;
  - the supplied value exact, without `-N`, with a trailing byte (BadDigest, defect 7), and as
    CRC64NVME (defect 4);
  - a part record written as radosgw writes it, at the upload's flags without V2;
  - the release split of the info and the part record; a retried completion.
- **Exclusions and registry:**
  - rewrites the checksum line of "Multipart uploads in flight are shared"
    (`docs/exclusions.md:686-687`): either gateway may extend an upload the other began, and
    their types must agree, or completion refuses with 400 InvalidRequest, as radosgw does;
  - WD-4's exclusion, which also records the precedence that differs from radosgw: rgw-go
    answers a completion's part faults (InvalidPart, EntityTooSmall) before its checksum faults
    (InvalidRequest, BadDigest), where radosgw runs `try_sum_part_cksums` and the supplied-value
    check before `complete` matches the parts ([rgw_op.cc:7273-7336](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_op.cc#L7273-L7336),
    [rgw_op.cc:7366-7369](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_op.cc#L7366-L7369));
  - the registry entries for defects 1, 4 (the completion half) and 7: S3-correctness,
    unreproduced; WP-14 reproduces them. Defect 1's entry states its reachable form (Defects):
    error precedence on a completion naming fewer or other parts than were uploaded, and a
    wrong stored checksum only under a part upload racing the completion.
- **PR:** one. **Brief:** about 200 lines.

### Task WP-10: compression on PUT and parts

- **Layer:** driver. **Files:** modify `internal/driver/put.go`, `stripe.go`, `mp_part.go`,
  `headwrite.go` (the head's hint), `writer.go` (the codec options). **Cluster:** no.
- **Consumes:** WP-4 for PR (b); `op.Placement.Compression`. **Produces:**
  - PR (a): `putStream` split into a plaintext stage, with sinks (the MD5, WP-8's checksum),
    and a stored stage that feeds the tail writer; a hint flag carried to every tail write and
    to the head's `write_full`;
  - PR (b): the compressing stored stage, and `user.rgw.compression` on heads and in part
    records.
- **Behaviour:**
  1. **PR (a) changes no behaviour.** Tails keep `SetAllocHint(0, 0, 0)`
     (`internal/driver/stripe.go:308`, `internal/driver/stripe.go:540`); the head keeps no hint.
  2. **Choosing a compressor.** The destination placement's class `compression_type`, "none"
     when unset ([rgw_zone.cc:356-365](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/driver/rados/rgw_zone.cc#L356-L365),
     [rgw_zone.cc:356-365](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/driver/rados/rgw_zone.cc#L356-L365)),
     which phase 1 resolves into `op.Placement.Compression`. `random` and a codec rgw-go cannot
     load store the object uncompressed and log once (WD-10; radosgw's `random` is
     [rgw_op.cc:4088-4108](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_op.cc#L4088-L4108),
     [rgw_op.cc:4297-4317](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_op.cc#L4297-L4317)).
  3. **Encrypted writes.** radosgw skips the compressor for an encrypted write unless the
     zonegroup has `compress-encrypted` ([rgw_op.cc:4341-4371](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_op.cc#L4341-L4371),
     [rgw_op.cc:4563-4587](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_op.cc#L4563-L4587)). No phase 2 write is encrypted, so the rule has no
     case until phase 4; the stage takes the flag so phase 4 sets it.
  4. **Blocks.** The plaintext is cut into `rgw_max_chunk_size` blocks, the last shorter, each
     one encoder call (WD-9; [rgw_compression.cc:44-88](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_compression.cc#L44-L88),
     [rgw_rest.cc:1073-1106](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_rest.cc#L1073-L1106)):
     - each block records `{old_ofs = plaintext offset, new_ofs = end of the previous block, len}`;
     - a first block that fails stores the whole object raw; a later failure is 500, radosgw's
       EIO.
  5. **What the tail writer sees** is the compressed stream: the head chunk and the stripes are
     cut from it, and the manifest's size is the compressed size.
  6. **What stays on the plaintext:** the MD5, the declared length, `rgw_max_put_size`, both
     quota checks and WP-8's checksum.
  7. **The attr.** `user.rgw.compression` is `RGWCompressionInfo` v2 {type, orig_size = the
     plaintext size, compressor_message, blocks} ([rgw_op.cc:4454-4463](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_op.cc#L4454-L4463),
     [rgw_op.cc:4686-4695](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_op.cc#L4686-L4695), [rgw_compression_types.h:18-73](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_compression_types.h#L18-L73)).
     The index entry's accounted size is the plaintext size, which phase 1's `origSize` already
     takes from the attr (`internal/driver/put.go:152`).
  8. **Hints.** INCOMPRESSIBLE (512) on every tail write and on the head's `write_full` of a
     compressed object ([rgw_putobj_processor.cc:146-155](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/driver/rados/rgw_putobj_processor.cc#L146-L155),
     [rgw_rados.cc:3326-3335](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/driver/rados/rgw_rados.cc#L3326-L3335), [librados.h:157](https://github.com/ceph/ceph/blob/v20.2.4/src/include/rados/librados.h#L157)).
  9. **Parts.** Each part compresses on its own, and its record carries its `cs_info`
     ([rgw_putobj_processor.cc:586-591](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/driver/rados/rgw_putobj_processor.cc#L586-L591)), today type none
     (`internal/driver/mp_part.go:183`). UploadPartCopy gets the same through `PutPart`
     (`internal/driver/mp_part.go:291-296`).
  10. **Completion** keeps phase 1's merge, which refuses mixed parts and concatenates the block
      maps ([rgw_sal_rados.cc:4379-4414](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/driver/rados/rgw_sal_rados.cc#L4379-L4414);
      `internal/driver/mp_complete.go:39-60`). POST object compresses through `PutObject`, with
      nothing for BC-32 to add.
- **Specs** (fakerados):
  - PR (a): every phase 1 put suite passes unchanged; the plaintext sinks see the body's bytes;
    the hint steps are as today;
  - PR (b): a 10 MiB PUT into each codec's class, its head and tail layout cut from the
    compressed stream, the manifest's size compressed and the index entry's accounted size
    plaintext; the block map; the 512 hint on every tail write and on the head write; a ranged
    GET of the object through phase 1's reader; a part's record; a mixed upload refused at
    completion by phase 1's merge; the plaintext checks with a body cut short; a failing first
    block stored raw; `random` stored raw;
  - the emulator already records each write's alloc-hint step and carries data and xattrs, so
    the specs need no emulator work.
- **Exclusions and registry:** WD-9's zlib message, and the consequence that an upload with
  parts from both gateways cannot complete under a `compressor_zlib_winsize` narrower than 15
  (the default -15 is unaffected); WD-10's `random`. Phase 1's undocumented difference, a PUT
  into a compressing class stored raw, closes.
- **PR split:** (a) the stage split and the hint plumbing; (b) compression. **Brief:** about 230
  lines.

### Task WP-11: copies

- **Layer:** driver. **Files:** modify `internal/driver/copy.go`. **Cluster:** no.
- **Consumes:** WP-8, WP-10 (b). **Produces:** `copyData`'s raw flag for C11 (Seams).
- **Behaviour:**
  1. **A streamed copy of an uncompressed source** into a placement with a compression type
     compresses through WP-10's stage, on both releases (D23; Tentacle's `RGWCopyObjDPF`,
     [rgw_op.cc:5825-5884](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_op.cc#L5825-L5884)). Squid's radosgw stores it raw.
  2. **A compressed source** stays a raw copy with its codec and attr, whatever the
     destination names (owner decision 4). Tentacle's radosgw re-encodes it.
  3. **The raw flag.** `copyData` (`internal/driver/copy.go:431`) takes a raw flag. True skips
     every filter and keeps the stored compression and checksum attrs, `transition_obj`'s nil
     data-processor factory (WD-11). C11 passes true; a client's CopyObject passes false.
  4. **The checksum attr** follows `set_copy_attrs`: kept under COPY, dropped under REPLACE
     ([rgw_rados.cc:3858-3885](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/driver/rados/rgw_rados.cc#L3858-L3885)). A composite
     checksum is also dropped when the copy streams (WD-6). CopyObject computes and checks no
     checksum, as radosgw's does not (§2.1).
  5. A copy that shares tails (`internal/driver/copy.go:89-103` decides) is unchanged.
- **Specs** (fakerados): the four source and destination combinations, compressed or not into
  a compressing class or not; the raw flag keeping both attrs; the checksum attr kept, dropped
  under REPLACE, and dropped when composite and streamed; UploadPartCopy's decoded source
  recompressed by `PutPart`.
- **Exclusions and registry:** rewrites "A copy that streams its data copies the stored bytes"
  (`docs/exclusions.md:2207`) for D23 and decision 4's remaining half; WD-6's composite drop.
- **PR:** one. **Brief:** about 130 lines.

### Task WP-12: checksum rules on reads

- **Layer:** op. **Files:** modify `internal/op/getobject.go`, `objectread.go`, `listparts.go`.
  **Cluster:** no.
- **Consumes:** WP-5, WP-8, WP-9; `ObjectState.Checksum` and `ObjectPart.Checksum`.
  **Produces:** the checksum each read reports, for WP-13 to render.
- **Behaviour:**
  1. **Whether to show one.** GET and HEAD show it when `x-amz-checksum-mode` equals `enabled`
     case-insensitively and there is no Range ([rgw_rest_s3.cc:314-318](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_rest_s3.cc#L314-L318),
     [rgw_rest_s3.cc:548-586](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_rest_s3.cc#L548-L586)). A record that does not decode shows nothing.
  2. **The whole object** takes `ObjectType` with the parts count; a composite shows
     `<armor>-<parts>`, with `x-amz-checksum-type` beside it.
  3. **A `partNumber` read** takes the part head's record ([rgw_rados.cc:7727-7783](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/driver/rados/rgw_rados.cc#L7727-L7783))
     through `PartType`, bare (WD-5).
  4. **A composite on an object without parts** shows nothing (WD-6).
  5. **GetObjectAttributes**' `Checksum` follows rules 2 and 4. Each part's checksum comes from
     the part head it already stats, never from another part's
     ([rgw_rest_s3.cc:4029-4057](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_rest_s3.cc#L4029-L4057), [rgw_rest_s3.cc:4083-4096](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_rest_s3.cc#L4083-L4096),
     [rgw_sal_rados.cc:2908-2925](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/driver/rados/rgw_sal_rados.cc#L2908-L2925)). The registry's "radosgw's
     ObjectParts gives a part without a checksum the checksum of the part before it" is not
     reproduced.
  6. **ListParts** takes `ChecksumAlgorithm` and `ChecksumType` from the upload (WD-7;
     radosgw's [rgw_rest_s3.cc:4695-4698](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_rest_s3.cc#L4695-L4698)), and each part's checksum.
  7. **Squid** shows what it stores, as phase 1 serves GetObjectAttributes on Squid too.
- **Specs** (fakes): each rule; a Range suppressing the headers; an undecodable record; a CRC
  upload's part read bare with FULL_OBJECT; a composite on a copy without parts; a part without
  a checksum in GetObjectAttributes showing none; ListParts on each release.
- **Exclusions and registry:** retires "Stored checksums are not shown" (`docs/exclusions.md:4013`);
  WD-5, WD-6 and WD-7, and Squid's checksums; the registry entries for defects 5 and 8
  (S3-correctness, unreproduced; WP-14 reproduces them), and the rgw-go line of the
  ObjectParts entry.
- **PR:** one. **Brief:** about 150 lines.

### Task WP-13: checksum rendering on reads

- **Layer:** S3 handler. **Files:** modify `internal/s3/checksum.go`, `getobject.go`,
  `getobjattrs.go`, `multipart.go`. **Cluster:** no.
- **Consumes:** WP-12, WP-7's helper file. **Produces:** the read responses' checksum headers
  and elements.
- **Behaviour:**
  1. GET and HEAD send `x-amz-checksum-<alg>` or `x-rgw-checksum-<alg>` with WD-8's names, and
     `x-amz-checksum-type`.
  2. GetObjectAttributes' `<Checksum>` holds `Checksum<ALG>` and `ChecksumType`, and each part
     its element ([rgw_rest_s3.cc:4029-4057](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_rest_s3.cc#L4029-L4057), [rgw_rest_s3.cc:4083-4096](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_rest_s3.cc#L4083-L4096)).
     Phase 1's empty `<Checksum></Checksum>` (`internal/s3/getobjattrs.go:75-87`) becomes what
     radosgw renders for an absent or undecodable record.
  3. ListParts' elements ([rgw_rest_s3.cc:4695-4713](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_rest_s3.cc#L4695-L4713)), with WD-7's two.
- **Specs:** bodies byte-compared with xmltext; each header set, per release.
- **Exclusions and registry:** none beyond WP-12's.
- **PR:** one. **Brief:** about 120 lines.

### Task WP-14: checksum parity

- **Layer:** integration, recording. **Cluster:** yes.
- **Files:** the T unit's excluded-markers list (the `checksum` line); `hack/s3tests/deselect-phase2.txt`;
  both s3-tests ledgers; `test/s3tests/known-differences-{squid,tentacle}.txt`; WP-1's
  testdata; `docs/ceph-upstream-bugs.md`.
- **Behaviour:**
  1. Delete `deselect-phase2.txt:130-131` and the `checksum` marker, freeing the 16 tests of
     §5.1 and test_get_checksum_object_attributes. test_multipart_sse_c_checksum_complete stays
     out under `encryption` (phase 4).
  2. test_post_object_upload_checksum goes into the POST section of the deselect list until
     BC-34 lands, and BC-34 deletes it.
  3. Record both ledgers for the freed tests with `make s3tests-record-tests`, the gate set
     (T-1), before any comparison.
  4. Write the known differences §5.1 predicts, each under its exclusion, once the recording
     confirms them on both releases. With D21 they are:
     - Squid: the single-object tests rgw-go passes and Squid's radosgw fails
       (test_object_checksum_sha256, _crc64nvme, _sha512, test_get_checksum_object_attributes),
       under D22's exclusion;
     - Tentacle: test_object_checksum_sha512 (WD-8) and the five
       test_multipart_use_cksum_helper_* (WD-5).
     The md5, xxhash64, xxhash128 and xxhash3 tests fail on both and need no line.
  5. Say from the run's `.freeze` whether botocore sends a checksum on every PUT and asks for
     checksum mode on every GET. If it does, the checksum code runs across the whole set; the
     PR description and the T unit's harness notes say so.
  6. Capture `user.rgw.cksum` from radosgw-written Tentacle objects, xxh3 and blake3 records
     among them, and parts' and combined records, as WP-1's goldens.
  7. Reproduce defects 1 to 8 on Tentacle, record each result in the registry with its release,
     and run the prior-art search before any filing (Global Constraints). Defect 1 reproduces on
     demand only in its precedence form (Defects), on an upload with a checksum type and a
     completion naming fewer parts than were uploaded, under one of its two conditions:
     - a part of `try_sum_part_cksums`' last page has no checksum or another type, which answers
       InvalidRequest: three parts uploaded, the third under an algorithm header naming another
       type, which radosgw's Factory lets win over the upload's, and a completion naming the
       first two;
     - every part has the upload's type and the completion supplies a value that is not a prefix
       match of the last page's combination, which answers BadDigest: three parts of the upload's
       type, a completion naming the first two, and the first two's combined value supplied. The
       type is not CRC64NVME, whose supplied value radosgw never reads (defect 4).

     With every part checksummed and no supplied value the completion answers `complete`'s
     InvalidPart, which does not show the defect, so such a run records nothing about it. The
     stored-checksum form needs a part upload racing the completion, and stays unreproduced
     unless the race is staged.
- **Specs:** the ledger checks pass; `make s3tests-parity` on each release has no unexpected
  difference; WP-1's suite passes with the captured goldens.
- **BC-34:** it lands, or the POST line is deselected.
- **PR split:** (a) the lists, ledgers and known differences, landed by the controller with the
  other recordings; (b) the goldens into WP-1's suite; (c) the registry's reproductions. **Brief:**
  about 120 lines.

### Task WP-15: compression and checksum gate

- **Layer:** integration. **Files:** create `test/integration/phase2_writepath_test.go`,
  labelled `integration, rgw-go, phase2, writepath`. **Cluster:** yes.
- **Behaviour:** the report's §4 gate cases 1 to 5 on both releases, the Tentacle-only cases
  skipped on Squid. "A→B" means A writes and B reads; every row runs both ways unless marked.
  radosgw's view is read through `radosgw-admin object stat`, and `radosgw-admin bucket check`
  must come back clean after each case.
  1. **Compression.** Through each codec's class (`populate.sh` makes one per codec on STANDARD's
     pool), a 10 MiB PUT is read by the other gateway whole, by ranges inside and across blocks,
     and through `object stat`. The stored block map is radosgw's shape: one block per chunk,
     back to back. rgw-go→radosgw is new; radosgw→rgw-go is phase 1's read gate.
  2. **Compressed multipart.** One upload into a compressing class, with parts from both
     gateways, is completed by each and read by both.
  3. **Checksums, Tentacle.**
     - PutObject with each served algorithm, in header and trailer form, then HEAD with
       checksum mode and GetObjectAttributes through the other gateway.
     - A COMPOSITE SHA256 upload and a FULL_OBJECT CRC32 upload, each begun on one gateway with
       parts through both, completed on the other.
     - A retried completion answered by the gateway that did not complete it.
     - `object stat` shows the same `user.rgw.cksum` bytes for the same input either way.
       Defects 2 to 4's cases are left out of that comparison and pinned separately.
  4. **Checksums, Squid.** rgw-go's checksummed PUT is read whole by Squid's radosgw, and a
     Squid radosgw COPY keeps the attr.
  5. **Copy.** rgw-go streams a radosgw-compressed source, and Tentacle's radosgw copies an
     rgw-go-compressed object. Both read back byte-exact through both gateways.
  6. **Review Focus 4, one way.** A PUT to rgw-go naming MD5, XXHASH64 or XXHASH128 answers 400
     and stores nothing: radosgw's HEAD of the key is 404, and `bucket check` is clean.
  7. **Compression stats.** S3 shows no trace of compression: HEAD and GET give the plaintext's
     size, so the admin stats are the only client-visible witness. The same compressible body is
     written by each gateway through each codec's class, once by PutObject and once as a two-part
     upload, each object into a bucket of its own: one bucket per gateway, codec and mode, holding
     that one object. The codecs' encoders differ, so the stored bytes may too; the two gateways'
     objects compare as follows:
     - `radosgw-admin bucket stats`: `size`, the accounted size, the plaintext's, is equal, and so
       is `size_actual`, that size rounded up to 4 KiB per object by `cls_rgw_get_rounded_size`
       ([cls_rgw.cc:1183-1185](https://github.com/ceph/ceph/blob/v19.2.7/src/cls/rgw/cls_rgw.cc#L1183-L1185),
       [cls_rgw.cc:1316-1318](https://github.com/ceph/ceph/blob/v20.2.4/src/cls/rgw/cls_rgw.cc#L1316-L1318);
       [cls_rgw_types.h:125-128](https://github.com/ceph/ceph/blob/v19.2.7/src/cls/rgw/cls_rgw_types.h#L125-L128),
       [cls_rgw_types.h:128-131](https://github.com/ceph/ceph/blob/v20.2.4/src/cls/rgw/cls_rgw_types.h#L128-L131)).
       Each bucket's `size_utilized`, the stored size, is below its `size` and, as the bucket
       holds one object, equals the end of that object's block map, its last block's `new_ofs`
       plus `len`
       ([rgw_rados.cc:5540-5555](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/driver/rados/rgw_rados.cc#L5540-L5555),
       [rgw_rados.cc:6196-6211](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/driver/rados/rgw_rados.cc#L6196-L6211);
       [rgw_common.cc:3108-3121](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_common.cc#L3108-L3121),
       [rgw_common.cc:3164-3177](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_common.cc#L3164-L3177));
     - `object stat`'s `compression` section, the `user.rgw.compression` attr it decodes as an
       `RGWCompressionInfo`
       ([rgw_admin.cc:8611-8612](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_admin.cc#L8611-L8612),
       [radosgw-admin.cc:9045-9046](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/radosgw-admin/radosgw-admin.cc#L9045-L9046)):
       the same `compression_type`, `orig_size`, `compressor_message` and blocks' `old_ofs`,
       while each block's `new_ofs` and `len` are its writer's own.

     Optionally, one s3-tests selection run with STANDARD compressing, as radosgw's own
     rgw/verify QA runs s3-tests under a `compression type` that `configure_compression` sets on
     the default placement
     ([overrides.yaml:20](https://github.com/ceph/ceph/blob/v20.2.4/qa/suites/rgw/verify/overrides.yaml#L20),
     [rgw.py:374-384](https://github.com/ceph/ceph/blob/v20.2.4/qa/tasks/rgw.py#L374-L384)). That QA
     sets `random`, which rgw-go stores uncompressed (WD-10), so the run names a codec instead.
- **PR:** one. **Brief:** about 160 lines.

### Task WP-16: the otp class client

- **Layer:** class client. **Files:** create `internal/cls/otp/{doc.go,types.go,ops.go}` and its
  suite. **Cluster:** no.
- **Consumes:** `denc`, `radosclient`, `meta.UserID`. **Produces** (Seams), in the pattern of
  `internal/cls/version/ops.go:21,53`:
  - `OTPInfo` (`otp_info_t` v1) and its JSON; `OTPCheck` (`otp_check_t`); the check-result
    constants;
  - `OTPObject(uid meta.UserID) string`;
  - `Set(op radosclient.Execer, devs []OTPInfo, r denc.Release)`, an `otp_set` exec;
  - `GetAll(op *radosclient.ReadOp, r denc.Release) *GetResult`, `otp_get` with `get_all`, and
    `(*GetResult).Devices() ([]OTPInfo, error)`;
  - `Remove(op radosclient.Execer, ids []string, r denc.Release)`;
  - `GetCurrentTime(op *radosclient.ReadOp, r denc.Release) *TimeResult`.
- **Behaviour:**
  1. **The wire types,** all v1 ([cls_otp_types.h:31-77](https://github.com/ceph/ceph/blob/v19.2.7/src/cls/otp/cls_otp_types.h#L31-L77),
     [cls_otp_ops.h:11-167](https://github.com/ceph/ceph/blob/v19.2.7/src/cls/otp/cls_otp_ops.h#L11-L167)): `otp_info_t` is u8 type (TOTP 2), id, seed, u8
     seed type (hex 1, base32 2), bufferlist `seed_bin`, i32 `time_ofs`, u32 `step_size`
     (default 30), u32 `window` (default 2). The set, get, reply and remove ops sit beside it.
  2. **The calls** are [cls_otp_client.cc:33-188](https://github.com/ceph/ceph/blob/v19.2.7/src/cls/otp/cls_otp_client.cc#L33-L188), identical at v20.2.4 but for
     `otp_check`, which V13a owns. Method flags: `otp_set` RD|WR, `otp_get` RD, `otp_remove`
     RD|WR, `get_current_time` RD ([cls_otp.cc:558-575](https://github.com/ceph/ceph/blob/v19.2.7/src/cls/otp/cls_otp.cc#L558-L575)).
  3. **The JSON** is `dump` and `decode_json`: type as an int, id, seed, `seed_type` as `hex`,
     `base32` or `unknown`, `time_ofs`, `step_size`, `window`. `seed_bin` is never shown
     ([cls_otp_types.cc:30-71](https://github.com/ceph/ceph/blob/v19.2.7/src/cls/otp/cls_otp_types.cc#L30-L71)).
  4. **The object** is `"user:" + uid.String()` in the zone's `otp_pool`
     ([svc_cls.h:56-58](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/services/svc_cls.h#L56-L58), [svc_cls.h:56-58](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/services/svc_cls.h#L56-L58)).
- **Specs:** request bytes for each call, from corpus goldens where `ceph-object-corpus` has
  the type and hand-built from the encoders otherwise; reply decoding; the JSON round trip,
  `seed_bin` never shown; `OTPObject` for a plain and a tenant user.
- **Exclusions and registry:** none.
- **PR:** one. **Brief:** about 120 lines.

### Task WP-17: the otp class emulator

- **Layer:** emulator. **Files:** create `internal/testutil/fakerados/cls_otp.go` and its
  specs. **Cluster:** no.
- **Consumes:** WP-16's types. **Produces:** `OTPClassAt(now func() time.Time) ClassFunc`,
  `OTPClass()` as `OTPClassAt(time.Now)`, `OTPWriteMethods` derived from the table's write flags,
  and the empty `otpCheckMethods` table V13b fills in `cls_otp_check.go` (Seams).
- **Behaviour:**
  1. **Dispatch** is a method table, `name -> (handler, write flag)`, merged from
     `otpAdminMethods` and `otpCheckMethods`, as S1 does for the rgw class. A name in both
     panics at assembly; an unknown method is EOPNOTSUPP.
  2. **Storage** is the class's: omap `header` holds `otp_header{set<id>}` v1, and `otp/<id>`
     holds `otp_instance{otp_info_t, list<otp_check_t> last_checks, u64 last_success}` v1
     ([cls_otp.cc:45-90](https://github.com/ceph/ceph/blob/v19.2.7/src/cls/otp/cls_otp.cc#L45-L90)). The instance type keeps `last_checks` and
     `last_success` for V13b's methods.
  3. **`otp_set`** reads each id's existing instance, so its replay state survives, replaces
     its `otp_info_t`, parses the seed by its type, writes the instance and records the id in
     `header` ([cls_otp.cc:268-348](https://github.com/ceph/ceph/blob/v19.2.7/src/cls/otp/cls_otp.cc#L268-L348)).
  4. **`otp_get`** with `get_all` takes the ids from `header` and returns the entries found
     ([cls_otp.cc:396-445](https://github.com/ceph/ceph/blob/v19.2.7/src/cls/otp/cls_otp.cc#L396-L445)). **`otp_remove`** and **`get_current_time`**
     follow the same file.
  5. **Errors:** EINVAL for a request that does not decode and for a seed that does not parse;
     a missing object answers as the class does ([cls_otp.cc:268-445](https://github.com/ceph/ceph/blob/v19.2.7/src/cls/otp/cls_otp.cc#L268-L445)).
  6. **Formatting** follows WD-16.
- **Specs:** each method; a set that preserves a device's replay state; `get_all` against named
  ids; each EINVAL; the write list; a duplicate name panicking.
- **Exclusions and registry:** none.
- **PR:** one. **Brief:** about 140 lines.

### Task WP-18: metadata sections as tables

- **Layer:** driver (a), op (b). **Cluster:** no.
- **Files:** (a) `internal/driver/metadata.go`, and one file per existing section,
  `metadata_user.go`, `metadata_bucket.go`, `metadata_instance.go`; (b)
  `internal/op/adminmetadata.go`, `op.MetadataStore`, memstore and the fakes.
- **Consumes:** phase 1's sections. **Produces:**
  - (a) a driver section interface, the get, put, remove and listing (pool and key mapping)
    each section has, registered by name; today's three switches
    (`internal/driver/metadata.go:92-106`, `internal/driver/metadata.go:738-776`, and those of
    `Put` and `Remove`) become lookups;
  - (b) `MetadataStore.Sections() []string`, with `metadataSections`
    (`internal/op/adminmetadata.go:31`) derived from it in std::set order; and the put status
    `UpdateStatus` names per section (`internal/op/adminmetadata.go:209-224`) as a per-section
    rule, given whether the put applied and the release, plus whether `RGWX_UPDATE_VERSION`
    reports the version read.
- **Behaviour:** unchanged.
- **Specs:** every phase 1 metadata spec passes unchanged; an unknown section stays ErrNoSuchKey
  before the body is parsed; the derived list equals today's.
- **Exclusions and registry:** none.
- **PR split:** (a) the driver's table; (b) the op's. **Brief:** about 100 lines.

### Task WP-19: the otp metadata section

- **Layer:** driver, with one row in each of WP-18's tables. **Files:** create
  `internal/driver/metadata_otp.go`; add `otp_header` v1's encoding to `internal/cls/otp`
  (`types.go`), with a hand-built golden byte-identical to the class's, since fakerados's
  encoder is test-only; one row in the driver's section table and one in the op's status
  table. **Cluster:** no.
- **Consumes:** WP-16, WP-17 (specs), WP-18; `meta.ZoneParams.OTPPool`. **Produces:** the `otp`
  section.
- **Behaviour** (§2.5):
  1. **Keys.** The section's key is the object name `user:<uid>`, with no prefix
     ([svc_otp.cc:15-47](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/services/svc_otp.cc#L15-L47)); its metadata key is `otp:user:<uid>`
     ([svc_meta_be_otp.cc:20-23](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/services/svc_meta_be_otp.cc#L20-L23), [rgw_otp.cc:145-148](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/driver/rados/rgw_otp.cc#L145-L148)).
  2. **get** is one read op: stat for the mtime, a cls_version read, and `otp_get` with `get_all`
     ([svc_cls.cc:218-245](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/services/svc_cls.cc#L218-L245)). It answers `{"devices": [...]}`
     ([rgw_otp.cc:47-49](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/driver/rados/rgw_otp.cc#L47-L49), [rgw_otp.cc:24-26](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/driver/rados/rgw_otp.cc#L24-L26)).
     A missing object is ErrNoSuchKey.
  3. **put** is one write op ([svc_cls.cc:65-87](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/services/svc_cls.cc#L65-L87),
     [svc_cls.cc:188-216](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/services/svc_cls.cc#L188-L216)):
     - remove with FAILOK, then create(false);
     - the version set: the document's `ver` when its tag is non-empty, else a fresh random tag at
       version 1;
     - `mtime2`, the document's mtime;
     - `otp_set` with the device list;
     - then WD-17's raw write of `header`, holding exactly the document's ids.
     `otp_set` reads the stored records across the remove, so every device the document keeps
     keeps its replay state, as radosgw's put does (WP-17). The header write leaves no id of a
     dropped device, which radosgw's put keeps (defect 14).
  4. **Refusals** before any write, 400 InvalidArgument: WD-13's four, and WD-15's seed bound,
     every device checked first. A string member given null, an object or an array is refused
     too, as WP-16's `OTPInfo` decodes the device, in the idiom of the sections already served.
  5. **update-type and the status** follow WD-14; `RGWX_UPDATE_VERSION` reports `ver:0,tag:`
     through WP-18 (b)'s rule.
  6. **remove** reads, then removes under the version read ([rgw_metadata.cc:554-573](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_metadata.cc#L554-L573),
     [rgw_otp.cc:84-92](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/driver/rados/rgw_otp.cc#L84-L92)).
  7. **list** lists every object of `OTPPool`, each key its object name
     ([rgw_otp.cc:110-138](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/driver/rados/rgw_otp.cc#L110-L138)).
  8. **No cache notify**, as radosgw sends none for otp (§2.6). A put changes no user record: MFA
     through the metadata API also needs the user's `mfa_ids`, which the user section already
     carries ([rgw_admin.cc:10791-10856](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_admin.cc#L10791-L10856)).
  9. **Errors.** The put's body goes through `decodeMetadataPut`, which replaces a syntax error
     with its own: encoding/json's quotes the document, so it can quote a seed (WP-16's godoc).
     No otp decode error is logged in full.
  10. **Formatting** follows WD-16.
  11. **The memstore** serves no otp section, so WP-19 adds one beside its three. Otherwise,
      once the op's status table has an otp row, a memstore otp put passes the op's gate and
      answers 400 or 204 for a section the memstore does not list. WP-19 also updates the
      memstore's doc line that it serves "the RADOS driver's sections"
      (`internal/memstore/metadata.go:72-73`).
- **Specs** (fakerados with WP-17): each verb; each refusal, with nothing written; a seed of
  exactly 1024 bytes accepted, one of 1025 refused, and a second device over the bound writing
  nothing; a string member given null, an object or an array refused; the release split of the
  put status and headers; `update-type` honoured; a list across pages; a put keeping a
  remaining device's replay state; a put that drops a device leaving `header` exactly the
  document's ids, in the class's bytes, and `get_all` answering the remaining devices; the
  document round trip.
- **Exclusions and registry:**
  - rewrites "The admin metadata API serves three sections" (`docs/exclusions.md:1646`): four,
    and otp's `update-type` and refusals, WD-15's seed bound beside WD-13's, saying only writes
    are bounded, so a longer seed radosgw wrote still reads back;
  - names the otp section in "The metadata sections write only what keeps a user or bucket
    whole", among the documents whose string members refuse null, an object or an array;
  - updates the rgw-go line of the registry's "cls_otp's otp_set puts an array as long as the
    seed on the OSD's stack" to WD-15's bound;
  - updates the rgw-go lines of the registry's "cls_otp divides by a stored step_size that is
    never validated" (#80948) and "cls_otp computes the replay index from an unsigned window
    distance" (#80949) to say what the section now writes;
  - WD-17's exclusion: rgw-go's otp put leaves `header` listing exactly the document's devices,
    where radosgw's keeps a dropped device's id;
  - updates the rgw-go line of the registry's "radosgw's otp metadata put keeps a dropped
    device's id in the otp header" (defect 14) to WD-17's header write;
  - updates the rgw-go line of the registry's "radosgw's otp replay state stays in the zone
    that recorded it" (defect 12) to say the section's document carries only the devices, as
    radosgw's does.
- **PR:** one. **Brief:** about 190 lines.

### Task WP-20: object layout

- **Layer:** driver, with its op seam. **Files:** create `internal/driver/layout.go`; the
  `LayoutStore` interface in `internal/op/layout.go`, with memstore and the fakes.
  **Cluster:** no.
- **Consumes:** `meta.Manifest.Dump(f formatter.Formatter, rel denc.Release)`, which it adds and
  which `MarshalJSON` now calls at Tentacle, and the driver's head ref. **Produces:** the
  implementation of S2's `LayoutStore.ObjectLayout(ctx context.Context, st *ObjectState) (op.LayoutDocument, error)`,
  kept off `ObjectStore` so the hot interface is not touched.
- **Behaviour:** the `result` document of `RadosObject::dump_obj_layout`
  ([rgw_sal_rados.cc:2780-2826](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/driver/rados/rgw_sal_rados.cc#L2780-L2826),
  [rgw_sal_rados.cc:3615-3661](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/driver/rados/rgw_sal_rados.cc#L3615-L3661)):
  1. `head`, an `rgw_raw_obj` of `{pool, oid, loc}` from the head ref
     ([rgw_common.cc:3137-3142](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_common.cc#L3137-L3142), [rgw_common.cc:3193-3198](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_common.cc#L3193-L3198));
  2. `manifest`, `RGWObjManifest::dump`. **The tags differ:** `tier_config` prints for
     `cloud-s3` only at v19.2.7, and for every supported tier type at v20.2.4
     (`git diff v19.2.7 v20.2.4 -- src/rgw/driver/rados/rgw_obj_manifest.cc`). `Manifest.Dump`
     takes the release: `MarshalJSON` renders v20.2.4's, and Squid takes v19.2.7's rule;
  3. `data_location`, one `{ofs, loc, loc_ofs, loc_size}` per manifest stripe, `loc_size` the
     stripe size capped at what is left of the object.
  The bytes are ceph's JSONFormatter's: keys in this order, no spaces, and no HTML escaping.
- **Specs:** documents for the corpus' shapes, in-head, striped, multipart, compressed and an
  `_underscore` key, derived by hand from the rules above; WP-24 adds radosgw's captured bodies
  to this suite as goldens; Squid's and Tentacle's `tier_config` rule on a cloud-tier manifest.
- **Exclusions and registry:** the exclusions "`?layout` of an object without a manifest fails"
  and "`?layout` masks a cloud tier's S3 secret", and a sub-bullet for the layout walk under "A
  manifest walk that stops moving, or runs past its stripe bound, fails"; the registry entries
  "radosgw's ?layout dereferences a null manifest" and "radosgw's ?layout hands a cloud tier's S3
  secret to any holder of admin=read" (Defects row 15), the layout walk added to the
  manifest-stall entry, and the period entry "radosgw hands a cloud tier's secret key to any holder
  of zone=read", whose rgw-go line points to the new entry.
- **PR:** one. **Brief:** about 140 lines.

### Task WP-20b: mask the tier secret on the period path

- **Layer:** meta and admin handler. **Files:** `internal/meta/dump_period.go`,
  `internal/admin/realm.go`, and the period entry's rgw-go line in `docs/ceph-upstream-bugs.md`;
  nothing in `internal/driver`. **Cluster:** no.
- **Consumes:** WP-20's exported mask in `internal/meta/dump_manifest.go`: `meta.MaskTierSecret`,
  the tier-level mask that `meta.MaskTierSecrets` applies to a manifest, and `meta.MaskedTierSecret`;
  and the exclusion "`?layout` masks a cloud tier's S3 secret". Both packages import `meta`, so
  there is no import cycle. **Produces:** nothing other tasks consume.
- **Behaviour:** `GET /admin/realm/period` writes each cloud tier's S3 secret masked, as WP-20's
  `?layout` does, where radosgw writes it in the clear to a `zone=read` caller
  (`RGWZoneGroupPlacementTierS3::dump`,
  [rgw_zone.cc:966-979](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_zone.cc#L966-L979),
  [rgw_zone.cc:1006-1019](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_zone.cc#L1006-L1019)).
  Today `ZoneGroupPlacementTierS3.Dump` (`internal/meta/dump_period.go`) writes the secret, and
  the period getter (`internal/admin/realm.go`) renders it. The reason is spec §8, the same rule
  as WP-20's: compatibility does not mean reproducing radosgw's defects, and the stored period is
  unchanged. `ZoneGroupPlacementTierS3.Dump` stays faithful; the getter masks a copy.
- **A period served to another zone keeps the secret.** WP-20b masks the admin API's responses to
  a `zone=read` caller. A pulling zone decodes the same response and stores the period it reads,
  `RGWPeriodPuller` through `pull_period`
  ([rgw_period_puller.cc:27-63](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_period_puller.cc#L27-L63),
  [rgw_period_puller.cc:28-68](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_period_puller.cc#L28-L68)) and
  `radosgw-admin period pull` through `do_period_pull`
  ([rgw_admin.cc:2094-2137](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_admin.cc#L2094-L2137),
  [radosgw-admin.cc:2168-2211](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/radosgw-admin/radosgw-admin.cc#L2168-L2211)),
  so a masked period would leave it storing `******` as the tier's secret.
  [ceph/ceph#68690](https://github.com/ceph/ceph/pull/68690) kept the secret for both by having
  them send `mask_secrets=false`; at both tags neither sends any parameter that marks a pull.
  Multi-zone serving is out of scope (spec §1; exclusion "Multisite"), so rgw-go serves no pulling
  zone and the pull path is untouched today; the task that brings it in decides how a pull is told
  apart and keeps the secret for it.
- **Specs:** the period document of a zonegroup with a cloud tier carries `"secret":"******"`
  and keeps the access key; an empty secret stays empty.
- **Exclusions and registry:** extends the exclusion "`?layout` masks a cloud tier's S3 secret"
  to the period getter, or adds one beside it. The period entry "radosgw hands a cloud tier's
  secret key to any holder of zone=read" keeps its rgw-go line, "reproduces it, for fidelity",
  until WP-20b masks the period path; WP-20b replaces that line with one saying rgw-go masks the
  secret, with spec §8 as the reason.
- **Review:** an ordinary task review.
- **PR:** one. **Brief:** about 60 lines.

### Task WP-21: GET `?layout`

- **Layer:** op and S3 handler. **Files:** create the op in `internal/op/layout.go`; bind the
  route in S2's `internal/s3/layout.go`. **Cluster:** no.
- **Consumes:** WP-20, S2, V6. **Produces:** RGWGetObjLayout (D25).
- **Behaviour:**
  1. **Dispatch.** An object GET `?layout`, after `acl` and `uploadId` and before `tagging`
     ([rgw_rest_s3.cc:4835-4843](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_rest_s3.cc#L4835-L4843), [rgw_rest_s3.cc:5360-5367](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_rest_s3.cc#L5360-L5367)).
     Phase 1's dispatch row exists (`internal/s3/dispatch.go:207`). HEAD has no such branch, so
     HEAD `?layout` stays a HEAD object.
  2. **The object** is read first, as for every object op: a missing object follows the existing
     missing-object rule before the cap check. V6 resolves the current version, or the one
     `versionId` names.
  3. **Permission.** Name `get_obj_layout`, op mask READ. VerifyPermission is
     `CheckCaps(r, "admin", read)` alone, with no ACL or policy evaluated
     ([rgw_op.h:2537-2554](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_op.h#L2537-L2554), [rgw_op.cc:7904-7911](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_op.cc#L7904-L7911),
     [rgw_op.cc:8809-8816](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_op.cc#L8809-L8816)). The bucket owner without the cap is refused.
  4. **The response.** Call `ObjectLayout` before anything is written and answer its error as
     the error (WD-12). Otherwise send 200 `application/json` with Content-Length `doc.Len()` and
     no Accept-Ranges, then `doc.WriteTo` the response through a `bufio.Writer` that is flushed at
     the end (two small writes per stripe). The body is WP-20's document as it is: it opens the
     `result` section itself, whose name a JSONFormatter drops at the top level, so it is
     `{"head":…,"manifest":…,"data_location":[…]}`, not `{"result":…}`. A WriteTo error once the
     200 is out, a client's disconnect or the request context's end, which the frontend's drain
     also causes, is logged, not answered
     ([rgw_rest_s3.cc:4368-4385](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_rest_s3.cc#L4368-L4385),
     [rgw_rest_s3.cc:4879-4896](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_rest_s3.cc#L4879-L4896), [rgw_client_io_filters.h:208-236](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_client_io_filters.h#L208-L236)).
  5. **A layout error** is answered as an error (WD-12).
- **Specs:** the cap refusal, the bucket owner included; a missing object before the cap check;
  the body of each shape; a versioned key's current version and a `versionId`; HEAD `?layout`;
  a layout error.
- **Exclusions and registry:** removes `?layout`'s 501 from "Tentacle's x-amz-delete-marker is
  false, or absent, on a missing object" (`docs/exclusions.md:4127-4132`); WD-12's exclusion; the
  registry entry for defect 10 (cosmetic, unreproduced; WP-24 attempts it).
- **Review:** adversarial (an authorization check).
- **PR:** one. **Brief:** about 110 lines.

### Task WP-24: `?layout` and otp gate

- **Layer:** integration. **Files:** create `test/integration/phase2_layout_otp_test.go`,
  labelled `integration, rgw-go, phase2, layout, otp`. **Cluster:** yes.
- **Behaviour:** the report's §4 gate cases 6 and 7, on both releases.
  1. **`?layout`, one way.** For every populated object and for rgw-go-written in-head, striped,
     multipart and compressed ones, rgw-go's and radosgw's bodies are byte-identical. The
     captured bodies become WP-20's goldens. The carve-out is a cloud-transitioned object with a
     set tier secret: its golden carries rgw-go's masked bytes, `"secret":"******"`, where
     radosgw's body carries the secret (exclusion: "`?layout` masks a cloud tier's S3 secret").
  2. **otp.**
     - `radosgw-admin mfa create`, then rgw-go's `GET /admin/metadata/otp?key=user:<uid>` shows
       the device.
     - rgw-go's metadata put, with the user's `mfa_ids` through the user section, is then listed
       by `radosgw-admin mfa list` and accepted by `radosgw-admin mfa check` with a TOTP the spec
       computes from the seed (RFC 6238, the device's step and offset).
     - Metadata list and remove through each gateway.
  3. **Reproductions.**
     - Replay state across a put: a TOTP accepted, the device put again through either
       gateway's metadata API, and the same TOTP refused inside its window, since the put keeps
       the replay state (WP-17).
     - Defect 14: a put through radosgw's metadata API that drops a device, after which
       radosgw's metadata get answers 404 and `radosgw-admin mfa list` prints no devices; the
       same put through rgw-go leaves both listing the remaining devices.
       `radosgw-admin mfa remove` of the dropped id restores radosgw's object.
     - Defect 12 needs two zones, so its entry stays unreproduced, with that reason.
     - Defect 10: an input that drives `dump_obj_layout` into its error path on a running
       release, if one can be built without corrupting shared state; otherwise the entry stays
       unreproduced, with the reason.
     - Defect 15: a cloud tier with `retain_head_object` set, which defaults to false
       ([rgw_zone_types.h:548](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_zone_types.h#L548),
       [rgw_zone_types.h:596](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_zone_types.h#L596)),
       an object transitioned to it in an unversioned bucket, or a non-current version, since
       lifecycle deletes the head otherwise and always for a versioning-enabled bucket's current
       version ([rgw_lc.cc:1403-1404](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_lc.cc#L1403-L1404),
       [rgw_lc.cc:1423-1424](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_lc.cc#L1423-L1424)), then radosgw's
       `?layout` for it carries the tier's secret, and rgw-go's carries it masked.
     Each result goes into the registry with its release.
- **PR split:** (a) the gate cases and goldens; (b) the registry's reproductions. **Brief:** about
  120 lines.

### Task WP-25: GetObjectAttributes requires both of its permissions

Found by WP-13's adversarial review (L2), and numbered here before WP-13 merged (PP-12).

- **Layer:** op. **Files:** `internal/op/objectread.go` (GetObjectAttributes' permission check)
  and its specs; `docs/differences.md`; the registry entry WP-13's PR adds. **Cluster:** no.
- **Behaviour:**
  1. On Tentacle, GetObjectAttributes is allowed only when both `s3:GetObject` and
     `s3:GetObjectAttributes` are, or, for a named version, both `s3:GetObjectVersion` and
     `s3:GetObjectVersionAttributes`, each evaluated as the op's other object permissions are,
     so an explicit deny of either refuses the request 403 AccessDenied. An ACL READ grant
     satisfies both. radosgw joins the two checks with `||`, though its own comment says the
     conjunction should be `&&` and that the second should succeed for a requester with READ
     ([rgw_op.cc:6381-6385](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_op.cc#L6381-L6385)),
     so a principal denied `s3:GetObject` gets the object's ETag, size, parts and, since WP-13,
     its stored checksums. Upstream fixed it on main
     ([ceph/ceph#65441](https://github.com/ceph/ceph/pull/65441), tracker
     [#72915](https://tracker.ceph.com/issues/72915);
     [rgw_op.cc:6783](https://github.com/ceph/ceph/blob/v21.1.2/src/rgw/rgw_op.cc#L6783) at
     v21.1.2) without a Tentacle backport. rgw-go follows AWS, which documents that the
     operation needs both (cite the documentation at implementation), and upstream's fix.
  2. On Squid the check stays `s3:GetObject` alone: v19.2.7 has no GetObjectAttributes op, and
     its policy language has no `s3:GetObjectAttributes` action to grant.
- **Specs:** per release, a policy allowing only the read action, only the attributes action,
  both, and an explicit deny of each, for the current object and for a named version; an ACL
  READ grant with no policy.
- **Exclusions and registry:** a `docs/differences.md` entry, since rgw-go refuses where radosgw
  serves; the registry entry's rgw-go line says rgw-go requires both.
- **PR:** one. **Brief:** about 40 lines.

### Task WP-26: CompleteMultipartUpload treats an encrypted upload as radosgw does

Found by WP-13's scoped re-reviews (N7, then N10) and its second fix round, and numbered here
before WP-13 merged (PP-12).

- **Layer:** S3 handler and op. **Files:** `internal/s3/multipart.go` (CompleteMultipartUpload's
  request and response), the op's completion, the decision WP-13 gives ListParts
  (`internal/op/listparts.go`), their specs; `docs/differences.md`; the registry entry WP-13's
  PR adds. **Cluster:** no.
- **Behaviour:** rgw-go's completion reads neither the upload's crypt mode nor an SSE header
  today, so it completes uploads a radosgw refuses. It reads both, before it completes:
  1. An SSE-C upload is completed without its key only when it was created without a checksum
     and the request sends no SSE-C headers. Otherwise the request must carry SSE-C headers
     naming the upload's key, over a secure transport while `rgw_crypt_require_ssl` is set,
     or it is refused with radosgw's error. This is AWS's rule and v20.2.5's
     (`verify_encryption`, [rgw_rest_s3.cc:4622-4635](https://github.com/ceph/ceph/blob/v20.2.5/src/rgw/rgw_rest_s3.cc#L4622-L4635));
     v20.2.4 asks for the key on every SSE-C completion
     ([rgw_rest_s3.cc:4591-4598](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_rest_s3.cc#L4591-L4598)),
     and rgw-go follows AWS where the status differs (D16).
  2. An SSE-KMS, SSE-S3 or RGW-AUTO upload is completed where its completion needs no key, as
     Amazon S3 completes it, and refused where it needs one, as a radosgw without a key server
     refuses it (Key management, item 3, in `docs/exclusions.md`; D16). A completion reads no
     part data, so completing one serves no ciphertext and writes the attrs radosgw writes.
     - On Squid every such upload completes: v19.2.7's completion reads no crypt attr and fetches
       no key.
     - On Tentacle an SSE-S3 upload and an SSE-KMS upload without a checksum complete, and the
       response echoes `x-amz-server-side-encryption` and, for SSE-KMS,
       `x-amz-server-side-encryption-aws-kms-key-id` from the upload's stored attrs. v20.2.4
       without a key server refuses both; each difference goes in `docs/differences.md`.
     - An SSE-KMS upload with a checksum, which Amazon S3 completes only for a requester with
       `kms:Decrypt`, and an RGW-AUTO upload are refused with radosgw's answer, the SSE-KMS one
       first with radosgw's `rgw_crypt_require_ssl` refusal over an insecure transport
       ([rgw_crypt.cc:1424-1428](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_crypt.cc#L1424-L1428)).
     Verify each mode's answer at both tags at implementation. This item was amended by the
     task's review, which found the first text's Tentacle refusals against D16.
  3. A crypt mode rgw-go does not know, such as v20.2.5's GCM modes, is refused. This item
     lands early, in WP-27's PR: completing such an upload writes neither
     `user.rgw.crypt.original-size` nor `user.rgw.crypt.part-numbers`, so no gateway can
     read the object (WP-27's adversarial review).
  4. A completed SSE-C upload's response carries the encryption headers radosgw echoes
     ([rgw_rest_s3.cc:4610-4611](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_rest_s3.cc#L4610-L4611)),
     and its combined checksum as for any upload.
  Squid's v19.2.7 renders no checksum; verify its completion's checks at implementation.
- **Specs:** per release, an SSE-C upload with and without a checksum, completed with the
  matching key, a wrong key, no key, and over plain HTTP with `rgw_crypt_require_ssl` set; an
  SSE-KMS, an SSE-S3 and an RGW-AUTO upload; an unknown mode; an unencrypted upload, unchanged.
- **Exclusions and registry:** `docs/differences.md` entries where rgw-go's answer differs from
  v20.2.4's; WP-13's sentences about rgw-go's weaker completion retire; the registry entry's
  rgw-go line says what rgw-go does.
- **PR:** one. **Brief:** about 55 lines.

### Task WP-27: UploadPart and UploadPartCopy refuse a part of an encrypted upload

Found by WP-13's second scoped re-review (N8), and numbered here before WP-13 merged (PP-12). On a
zone radosgw shares it corrupts data today.

- **Layer:** op. **Files:** `internal/op/uploadpart.go` (the upload read and the part write),
  UploadPartCopy's op, their specs; `docs/differences.md`. **Cluster:** no.
- **Behaviour:**
  1. UploadPart and UploadPartCopy read the upload's crypt attributes along with its placement
     and checksum. For an upload with any crypt mode they refuse the part before a byte of it is
     stored: an SSE-C upload with the 501 rgw-go answers every SSE-C write, and an SSE-KMS,
     SSE-S3 or RGW-AUTO upload, or a mode rgw-go does not know, with the error a radosgw without
     a key server gives (Key management, items 1 and 3, in `docs/exclusions.md`).
  2. Today rgw-go reads only the upload's placement and checksum, so a part for an upload
     radosgw began encrypted is stored in the clear, while the completed object carries the
     upload's crypt attributes and radosgw reads that part back as garbage. radosgw encrypts
     every part with its upload's mode
     ([rgw_rest_s3.cc:2984-3002](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_rest_s3.cc#L2984-L3002)).
  3. An upload with no crypt mode is unchanged.
- **Specs:** per release, a fake upload per crypt mode as radosgw writes its attributes, where
  UploadPart and UploadPartCopy are refused and no part is written; an unknown mode; an
  unencrypted upload, unchanged.
- **Exclusions and registry:** a `docs/differences.md` entry for the SSE-C refusal, where a
  radosgw encrypts with the client's key; none for the key-server modes, which match a radosgw
  without a key server.
- **PR:** one. **Brief:** about 40 lines.

### Task WP-28: a stored metadata value never puts a NUL into a response header

Found while implementing L5b, and numbered here before L5b (a) merged (PP-12).

- **Layer:** S3 handler. **Files:** `internal/s3/getobject.go` (`sanitizedHdrval` and the
  user-metadata headers) and every other site that writes a stored attr to a response header;
  their specs; `docs/differences.md`. **Cluster:** no.
- **Behaviour:**
  1. A stored user-metadata value, written by radosgw or by anyone with RADOS access, reaches a
     response header without a NUL or another control byte that net/http does not rewrite.
     `sanitizedHdrval` trims only a trailing NUL (`internal/s3/getobject.go:492-494`) and
     net/http rewrites only CR and LF, so an interior NUL goes out on the wire, which RFC 9110
     forbids in a field value. Drop or replace such a byte, deciding at implementation after
     checking what radosgw sends at both tags.
  2. The same holds for every other stored attr rendered as a header: content-type,
     content-disposition, cache-control, content-encoding, expires and the website redirect.
- **Specs:** per release, a stored value with an interior NUL and one with other control bytes,
  each header site; a clean value, unchanged.
- **Exclusions and registry:** a `docs/differences.md` entry where rgw-go's bytes differ from
  radosgw's.
- **PR:** one. **Brief:** about 35 lines.

### Task WP-29: an empty SSE-C algorithm header answers as radosgw does on every SSE-C path

Found by WP-26's task review (I1), and numbered here before WP-26 merged (PP-12).

- **Layer:** S3 handler and op. **Files:** the SSE-C header reads in `internal/s3/getobject.go`,
  `internal/s3/getobjattrs.go` and `internal/s3/multipart.go` (UploadPart, UploadPartCopy's
  copy-source headers), `sseCKeyError` in `internal/op/crypt.go`, their specs;
  `docs/differences.md`. **Cluster:** no.
- **Behaviour:**
  1. A request whose `x-amz-server-side-encryption-customer-algorithm` header, or the copy-source
     form, is sent with an empty value answers what radosgw answers for that op at both tags.
     Today the handlers read the header with `header()`, which drops whether it was sent, so
     `sseCKeyError` takes the empty value for an absent header and answers 400 InvalidArgument
     at GetObject and HeadObject, GetObjectAttributes, UploadPart and UploadPartCopy. WP-26
     fixes the same read for CompleteMultipartUpload.
  2. radosgw's answer differs by path, to verify per op at implementation: beast files an empty
     header as present, so `rgw_s3_prepare_decrypt`'s `strcmp` answers
     InvalidEncryptionAlgorithmError on a read
     ([rgw_crypt.cc:1323-1336](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_crypt.cc#L1323-L1336),
     [rgw_crypt.cc:1340-1353](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_crypt.cc#L1340-L1353)),
     while `rgw_s3_prepare_encrypt` treats an empty value as absent
     ([rgw_crypt.cc:1041-1048](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_crypt.cc#L1041-L1048),
     [rgw_crypt.cc:1056-1063](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_crypt.cc#L1056-L1063)).
     An answer that differs from radosgw's goes in `docs/differences.md`.
- **Specs:** per release and per op, the algorithm header absent, empty, `AES256` and another
  value, with and without the key headers; the copy-source form for UploadPartCopy.
- **Exclusions and registry:** a `docs/differences.md` entry where rgw-go's answer differs; the
  op entries whose text describes the old answer are corrected.
- **PR:** one. **Brief:** about 40 lines.

### Task WP-30: a copy within one placement shares the source's tails, comparing the canonical class

Found by T-3 (its copy tests over T-2's classes), and numbered here before T-3 merged (PP-12).

- **Layer:** driver. **Files:** the copy's placement comparison in `internal/driver/copy.go` and
  its specs; `docs/differences.md` if any difference remains. **Cluster:** no.
- **Behaviour:** CopyObject decides whether the destination can share the source's tails by
  comparing the two placement rules as radosgw's `rgw_placement_rule::operator==` does: the
  rule's name and its canonical storage class, an empty class standing for STANDARD
  ([rgw_placement_types.h:71-78](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_placement_types.h#L71-L78),
  [rgw_placement_types.h:71-78](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_placement_types.h#L71-L78)). Today rgw-go compares the rules as Go
  structs, so a source stored under a rule whose class is empty and a destination naming
  STANDARD differ, and rgw-go copies the data where radosgw takes references on the source's
  tails. The objects read back the same either way; the stored state differs (copied tails
  against shared, refcounted ones).
- **Specs:** a copy between the empty class and STANDARD on one rule shares the tails (each tail
  holds a reference), in both directions; a copy to another class or rule still copies. T-3's
  report carries a reproduction spec to start from.
- **PR:** one. **Brief:** about 25 lines.

### Task WP-31: CopyObject honours x-amz-tagging-directive

Found by S12's task review (Important 4), and numbered here before S12 merged (PP-12). Item 6
and the mixed-directive specs were added by S13's task review (Important 3), before S13 merged.

- **Layer:** op. **Files:** CopyObject's tag handling and its authorization in `internal/op`,
  `internal/s3` and `internal/authz`, their specs; `docs/differences.md`; the registry entry S12
  adds. **Cluster:** no.
- **Behaviour:**
  1. CopyObject reads `x-amz-tagging-directive`. REPLACE stores the request's `x-amz-tagging` as
     the destination's tags, none when it is absent. COPY, the default, copies the source's tags.
     Any other value is refused with the error Amazon S3 documents; take it from the SDK's
     CopyObject reference at implementation.
  2. The tags are stored in the tag attr in the encoding radosgw writes, so radosgw reads a copy
     rgw-go made.
  3. REPLACE with tags is authorized as S12 authorizes `x-amz-tagging`: s3:PutObjectTagging on the
     destination.
  4. Whether COPY's carried tags need s3:PutObjectTagging is decided at implementation from
     Amazon's "Required permissions for Amazon S3 API operations" table, which needs it "to put
     the copied object with object tagging". If no Amazon text decides it, COPY needs none, and the
     differences entry says so.
  5. The in-memory store keeps the source's tags under COPY, as the RADOS driver and radosgw do.
     Today it applies a request's `x-amz-tagging` over them (found by S12's adversarial review).
  6. A copy's s3:PutObject check carries the request-tag condition keys, and its `x-amz-tagging`
     is validated, one that S13's `replaceTags` refuses (it does not parse, or it would be stored
     in an encoded form) refused 400 InvalidArgument before authorization,
     exactly when the copy stores the header's tags. Once this task serves the directive, that is
     under `x-amz-tagging-directive: REPLACE`, whatever `x-amz-metadata-directive` says.
     - S13 decides both by the metadata directive, the one under which a copy stores its header's
       tags until this task: `replacesMetadata` in `internal/authz/env.go` for the keys, and
       `replaceTags` in `internal/s3/copyobject.go` for the validation. Both follow the tagging
       directive once the copy does.
     - The constraint: the keys the check sees and the tags the copy stores must be one set. A
       copy under metadata REPLACE and tagging COPY must not add keys for tags it does not store,
       or an Allow conditioned on a tag grants a copy that keeps its source's tags. A copy under
       metadata COPY and tagging REPLACE must add them and validate the header, or it stores tags
       that neither the s3:PutObject check nor the parser saw.
     - The ACL and grant keys are unchanged: a copy takes its ACL from its headers under every
       directive.
- **Why:** radosgw reads no `x-amz-tagging-directive` at v19.2.7 or v20.2.4. Its CopyObject takes
  the request's `x-amz-tagging` through the request attrs whatever the directive says (S12's
  registry evidence). rgw-go has no reader of the header either. Both baselines record
  `test_object_copy_replacing_tagging`, `_replacing_tagging_with_none` and
  `_replacing_metadata_and_copying_tagging` as failed on radosgw.
- **Specs:**
  - REPLACE with tags, REPLACE without, COPY, and an invalid directive, each read back through
    GetObjectTagging.
  - The authorization of REPLACE under a Deny of s3:PutObjectTagging.
  - COPY's rule, as decided.
  - Mixed directives, per release: metadata COPY with tagging REPLACE, and metadata REPLACE with
    tagging COPY, each under a bucket policy conditioning s3:PutObject on a request tag (a Deny,
    and an Allow as the only grant) and with an `x-amz-tagging` that `replaceTags` refuses. The keys and
    the 400 follow the tagging directive alone, and GetObjectTagging reads back the tags the check
    judged.
  - The three s3-tests pass on rgw-go. Each gains a known-differences line in both files, in this
    task's PR (PP-19).
- **PR:** one. **Brief:** about 50 lines.

### Task WP-32: a CompleteMultipartUpload that asks for encryption answers as the writes do

Found by WP-29's scoped re-review (O1), and numbered here before WP-29 merged (PP-12).

- **Layer:** s3 and op. **Files:** CompleteMultipartUpload's request handling and its op, their
  specs; `docs/differences.md`, the entry "Writes that ask for encryption answer 501" and WP-29's.
  **Cluster:** no.
- **Behaviour:**
  1. A CompleteMultipartUpload carrying a valued encryption name that sets a policy condition key
     is refused 501, as the other writes refuse a request that asks for encryption, and before any
     part is assembled or anything is written. rgw-go serves no encryption, so such a completion
     can only finish an upload stored in the clear.
  2. The SSE-C names on a completion follow the same rule. Amazon S3 takes them on a completion
     of an SSE-C upload, but rgw-go makes no SSE-C upload, and refuses such an upload's parts
     already. If radosgw on the same zone made the upload, the completion is refused too.
  3. A completion carrying no encryption name is unchanged.
- **Why:** rgw-go's policy environment adds the encryption condition keys for a completion from
  its headers, as `RGWCompleteMultipart::verify_permission` does at v19.2.7, v20.2.4 and v20.2.5,
  but the completion checks none of them. So a valued `x-amz-server-side-encryption` on a
  completion satisfies a bucket policy `Null` condition written to require encryption, and
  completes an upload stored in the clear. Only an upload begun before the Deny, or by a principal
  it does not name, can be completed this way. WP-29 refuses the empty value on a completion; this
  task refuses the valued one. The constraint: the refusal must run where the completion's
  headers are known and before the parts are assembled, because a refusal after assembly leaves a
  written object.
- **Specs:**
  - Both releases: an upload with no crypt mode, completed under a `Null` Deny on each condition
    key the release sets, gives 403 with no header and 501 with a valued one. Use a header, and a
    query parameter on the routes that read query encryption.
  - A completion with no encryption name still succeeds.
  - An s3-test where reasonable (PP-19), with its pin move in this task's PR.
- **PR:** one. **Brief:** about 35 lines.

### Task WP-33: a part is numbered from 1, and every stored part is retired

Found by the multipart and admin sweep of 2026-11-21 (F1), on main, and numbered here (PP-12).

- **Layer:** s3 and driver. **Files:** the part's number where a part reads it
  (`uploadPartParams`, `internal/s3/multipart.go`; `partNumberArg`, `internal/s3/putobject.go`);
  the listing Complete and Abort retire by (`listAllParts`, `internal/driver/mp_cleanup.go`;
  `internal/driver/mp_list.go`); their specs; `docs/differences.md`; the rgw-go line of the
  registry entry the registry sweep adds. **Cluster:** no.
- **Security boundary:** the request path: a client's number reaches RADOS object names and can
  leave storage no request retires; adversarial review applies (PP-14).
- **Why,** mechanism only:
  - UploadPart takes any part number `strict_strtol` parses, zero and the negative ones
    included: `partNumberArg` bounds nothing (`internal/s3/putobject.go:154-167`), and the
    driver keeps the number's low 32 bits (`putPart`, `internal/driver/mp_part.go:366`).
  - A part numbered below 1 is registered in the upload's meta object like any other
    (`meta.MultipartPartKey`, `internal/meta/multipart.go:66-68`), with its head and stripes in
    the data pool and its head's entry in the bucket index.
  - Complete and Abort list the parts through `listAllParts`
    (`internal/driver/mp_cleanup.go:220-231`), which starts at marker 0: the sorted read begins
    after part 0's key (`sortedPartsPage`, `internal/driver/mp_list.go:135-154`) and the
    unsorted read keeps only the numbers above the marker (`:121`). Neither sees a part
    numbered below 1.
  - They retire only the parts they listed and then remove the meta object
    (`internal/driver/mp_abort.go:179-220`; `retireUpload`,
    `internal/driver/mp_complete.go:692`). The parts left out keep their objects in the data
    pool, queued for no garbage collection, and their index entries, counted in the bucket's
    stats. No S3 request names what is left.
  - rgw-go's bucket delete then refuses that bucket for good, since its index holds entries no
    listing shows (`checkIndexCount`, `internal/driver/bucketops.go:413-429`); only the admin
    purge removes it. radosgw's deletes the bucket and leaves the objects.
  - radosgw is the same up to the bucket delete at both tags: it reads the number with
    `strict_strtol` alone ([rgw_rest_s3.cc:2682-2694](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_rest_s3.cc#L2682-L2694),
    [rgw_rest_s3.cc:2835-2847](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_rest_s3.cc#L2835-L2847)) and registers it unchecked
    ([rgw_putobj_processor.cc:534-543](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/driver/rados/rgw_putobj_processor.cc#L534-L543),
    [rgw_putobj_processor.cc:571-582](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/driver/rados/rgw_putobj_processor.cc#L571-L582)); `list_parts` reads
    after the marker's key and keeps the numbers above it
    ([rgw_sal_rados.cc:3354-3404](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/driver/rados/rgw_sal_rados.cc#L3354-L3404),
    [rgw_sal_rados.cc:4196-4246](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/driver/rados/rgw_sal_rados.cc#L4196-L4246)); and abort and complete list
    from marker 0 ([rgw_sal_rados.cc:3180-3224](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/driver/rados/rgw_sal_rados.cc#L3180-L3224) and
    [rgw_sal_rados.cc:3467](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/driver/rados/rgw_sal_rados.cc#L3467),
    [rgw_sal_rados.cc:4020-4064](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/driver/rados/rgw_sal_rados.cc#L4020-L4064) and
    [rgw_sal_rados.cc:4311](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/driver/rados/rgw_sal_rados.cc#L4311)).
  - Amazon S3's part number is "a positive integer between 1 and 10,000"
    ([service-2.json:14306](https://github.com/boto/botocore/blob/4c688659d4a2ccc0edcdc3357107a534a52e478d/botocore/data/s3/2006-03-01/service-2.json#L14306),
    and [:14021](https://github.com/boto/botocore/blob/4c688659d4a2ccc0edcdc3357107a534a52e478d/botocore/data/s3/2006-03-01/service-2.json#L14021)
    for a copied part).
- **Decision:** both halves. rgw-go refuses the number at the door, as Amazon S3 does, so it
  stores no such part; and Complete and Abort retire every part an upload registers, whatever
  its number, so a part a radosgw on the zone stored is retired too. Reason: the first is S3's
  rule, and the second is the compatibility rule's "prevent corruption of shared data even
  where radosgw allows it".
- **Behaviour:**
  1. UploadPart and UploadPartCopy answer 400 InvalidArgument to a part number below 1, and to
     one above `rgw_multipart_part_upload_limit`, the option that already bounds the parts a
     completion names (`partUploadLimit`, `internal/op/completemultipart.go:369-376`) and whose
     default is Amazon's 10,000. The refusal is made where the number is parsed, with nothing
     stored. F20's parse of the number is unchanged.
  2. Complete, Abort, the bucket delete's aborts and the completion's cleanup of orphaned parts
     retire every part the meta object registers, the ones numbered below 1 among them: their
     objects go to the garbage collector and their index entries are removed.
  3. A completion is still assembled from the parts numbered from 1 alone. `assemble` requires
     a completion to name every part it is given (`internal/driver/mp_complete.go:107-117`), so
     the parts below 1 are kept out of what it is given and are retired with the upload, never
     assembled. A completion that names a part below 1 is InvalidPart, as today.
  4. ListParts is unchanged: a part below 1 that another gateway stored is not listed, as on
     radosgw.
- **Seams:** the listing has two readers: the assembly's, the parts numbered from 1 as
  `listAllParts` returns them today, and the retirement's, every registered part. WP-34 changes how
  the omap is read.
- **Specs:** per release, on the emulator:
  - UploadPart and UploadPartCopy with part numbers 0, -1, the limit, the limit plus one and a
    number past 32 bits: 400 for all but the limit, nothing registered and nothing stored;
  - an upload whose meta object is seeded with parts 0 and -1 beside part 1, as a radosgw could
    leave it: after Abort, and after Complete naming part 1, no object of the upload stays in
    the data pool outside a GC chain, no index entry of it stays, the bucket's stats return to
    what they were, and DeleteBucket succeeds once the bucket is empty;
  - on that upload, a completion naming part 1 alone completes, and one naming parts 0 and 1 is
    InvalidPart.
- **s3-tests (PP-19):** UploadPart with part number 0 and with 10,001 answers 400
  InvalidArgument. radosgw stores the part, so the test is `fails_on_rgw`. The task moves the
  pin with the known-differences lines.
- **Exclusions and registry:** a `docs/differences.md` entry for the refusal and for the
  retirement; the rgw-go line of the registry entry.
- **PR:** one. **Brief:** about 35 lines.

### Task WP-34: Complete and Abort read an upload's parts once

**Checked on 2026-12-25: the fault stands.** `listAllParts` (`internal/driver/mp_cleanup.go`) still asks
`listPartsPage` for 1000 parts at a time, and a page whose numbers have a gap still reads the whole omap.
WP-33 is merged, so an upload of rgw-go's holds at most 10,000 parts, and costs ten such reads. What is left
is an upload whose parts a radosgw took, under any 32-bit number: only a client of a radosgw on the zone
brings it. No data is lost; its bucket cannot be deleted through rgw-go. `listAllParts` also returns the parts
numbered below 1 (`rest`), which the one pass must keep. Line numbers below are those of the day the section
was written; go by the function's name.

Found by the multipart and admin sweep of 2026-11-21 (F3), on main, and numbered here (PP-12).

- **Layer:** driver. **Files:** `internal/driver/mp_list.go`, `internal/driver/mp_cleanup.go`
  (`listAllParts`), `internal/driver/mp_abort.go`, their specs; `docs/differences.md`;
  `docs/memory.md`; the rgw-go line of the registry entry the registry sweep adds. **Cluster:** yes,
  both releases.
- **Security boundary:** the request path, what an untrusted request can make the gateway read
  and hold; adversarial review applies (PP-14).
- **Why,** mechanism only:
  - Nothing bounds how many parts an upload holds that a radosgw took: a part may be empty, and its UploadPart
    takes any 32-bit number. rgw-go's takes numbers up to 10,000 (WP-33).
  - `listPartsPage` falls back, whenever the page after its marker is not numbered
    consecutively, to the whole omap, every value decoded and held, of which it returns one
    page (`internal/driver/mp_list.go:102-129`). That memory draws on no budget (`readMeta`'s
    note, `internal/driver/mp_layout.go:134-143`).
  - `listAllParts`, which Abort, Complete, the bucket delete's aborts and the completion's
    orphan cleanup call, asks for pages of 1000 (`internal/driver/mp_cleanup.go:215-231`). When
    the parts' numbers have gaps every page falls back, so N parts cost N/1000 whole reads: work
    that grows with the square of the parts.
  - Abort and Complete run on past the client's disconnect once they hold the upload's lock
    (`internal/driver/mp_abort.go:56`, `internal/driver/mp_complete.go:360`).
  - rgw-go only: an abort whose listing outlasts its lock's term, less a margin, answers 503
    (`lockTermLeft`, `internal/driver/mp_abort.go:101-110`, checked at `:211`), so such an upload
    can no longer be aborted, and DeleteBucket, which stops at an abort that fails, can no
    longer delete its bucket.
  - radosgw has the same loops at both tags: `list_parts` falls back to the whole omap on the
    first number out of sequence ([rgw_sal_rados.cc:3354-3404](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/driver/rados/rgw_sal_rados.cc#L3354-L3404),
    [rgw_sal_rados.cc:4196-4246](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/driver/rados/rgw_sal_rados.cc#L4196-L4246)), and abort and complete call
    it for each page ([rgw_sal_rados.cc:3180-3224](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/driver/rados/rgw_sal_rados.cc#L3180-L3224),
    [rgw_sal_rados.cc:4020-4064](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/driver/rados/rgw_sal_rados.cc#L4020-L4064)). Its abort takes no lock, so
    it has no counterpart of the 503.
- **Decision:** a listing of all an upload's parts is one pass over the omap, and what it holds
  is bounded. Reason: WP-33 bounds the parts rgw-go stores, but an upload a radosgw on the zone
  wrote is not bounded, and rgw-go must still be able to abort it and delete its bucket.
- **Behaviour:**
  1. `listAllParts` reads the meta object's omap once, in the omap's own pages, and orders the
     parts by number. Its reads grow linearly with the parts.
  2. ListParts, which a client pages, costs one read of the omap for a request, and holds one
     page of decoded parts, not every decoded value.
  3. What a listing holds draws on the memory budget, or is bounded by a stated number of parts
     for each request; the task chooses and records it in `docs/memory.md`.
  4. An abort whose listing still outlasts its lock's term answers 503 as today. With one pass
     that takes an upload far larger than the quadratic listing allowed; the differences entry
     gives the size at which the default `rgw_mp_lock_max_time` is reached, as measured, and
     that raising the option is what an operator does then.
  5. The parts returned, their order, and every answer of ListParts, Complete and Abort are
     unchanged.
- **Seams:** none new: `listAllParts` and `listPartsPage`.
- **Specs:** on a cluster of each release, the meta object's omap written through
  `internal/testutil/cephstate` and the reads counted through `cephtap`:
  - an upload whose meta object is seeded with N parts at even numbers, for N of 10,000 and
    40,000: Abort reads the omap in the reads of one pass, counted, where the sweep counted 111
    and 1641, and Complete the same; ListParts with max-parts 1 makes one pass, as today;
  - the live memory of one listing of 100,000 parts stays under the bound Behaviour 3 states;
  - the sweep's case of an abort that outlasted its lock, 40,000 gapped parts with the
    store's clock advanced at each read: the abort now ends inside its term, and DeleteBucket succeeds;
  - the existing specs of ListParts, Complete and Abort, the unsorted upload ids among them,
    unchanged.
- **s3-tests (PP-19):** none: a cost, on an upload of a size the suite does not make.
- **Exclusions and registry:** a `docs/differences.md` entry for the one pass and the bound;
  `docs/memory.md`; the rgw-go line of the registry entry.
- **PR:** one. **Brief:** about 30 lines.

### Task WP-35: a completion's part checksums are compared with the parts stored

**Checked on 2026-12-25: the fault stands.** `ParseCompleteMultipart` reads `PartNumber` and `ETag` alone, and
`op.CompletePart` holds no checksum. Any client that sends the element meets it: a wrong value is answered
200. The part's ETag is still compared, so no wrong part is stored by it, only a check the client asked for is
not made. `SortCompleteParts` keeps the last ETag of a repeated number, and must keep the same `Part`'s
element. WP-52 changed what the completion's own checksum header is compared with; this task leaves that
alone. Line numbers below are those of the day the section was written; go by the function's name.

Found by the encryption and integrity sweep of 2026-11-21 (F1), on main, and numbered here
(PP-12).

- **Layer:** op and driver. **Files:** the completion document's parse
  (`ParseCompleteMultipart`, `internal/op/multipartxml.go`), the part a completion names
  (`op.CompletePart`, `internal/op/multipart.go`), the assembly (`assemblePart`,
  `internal/driver/mp_complete.go`), their specs; `docs/differences.md`; the rgw-go
  line of the registry entry the registry sweep adds. **Cluster:** yes, both releases.
- **Security boundary:** a parser of a client's document on the request path; adversarial
  review applies (PP-14). The sweep rates the defect itself as integrity, not security.
- **Why:**
  - A completion's `Part` may carry a `Checksum<ALG>` element, the part's checksum as the
    client holds it
    ([service-2.json:2759](https://github.com/boto/botocore/blob/4c688659d4a2ccc0edcdc3357107a534a52e478d/botocore/data/s3/2006-03-01/service-2.json#L2759)).
    Amazon's own example sends it for each part
    ([checking-object-integrity.md:138](https://github.com/awsdocs/amazon-s3-userguide/blob/1b918e0a0da664a139aad2ceb5d2ef10187c272f/doc_source/checking-object-integrity.md?plain=1#L138)).
  - `ParseCompleteMultipart` reads only `PartNumber` and `ETag` of each `Part`
    (`internal/op/multipartxml.go:33-56`), so the assembly compares the ETag alone
    (`internal/driver/mp_complete.go:139-148`). The upload's combined checksum is then computed
    from the stored parts' records and answered as the object's, whatever the document named.
    A client that sends a checksum the server holds no part for is told the upload completed.
  - radosgw is the same at both tags, whose parser reads `PartNumber` and `ETag` alone
    ([rgw_multi.cc:24-71](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_multi.cc#L24-L71), [rgw_multi.cc:24-71](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_multi.cc#L24-L71)).
  - No pinned Amazon text read says what Amazon S3 answers to a wrong part checksum, or whether
    it requires the element.
- **Decision:** on an upload with a checksum type, a `Part`'s checksum element is read and held
  to the stored part's value. An absent element is not required. Reason: a check the client
  asked for must be made or the request refused, and requiring the element would refuse the
  completions every client of radosgw sends today.
- **Behaviour:**
  1. **Establish Amazon's answers first,** from pinned sources: the code for a part whose
     checksum element differs from the part stored, for an element of another algorithm than
     the upload's, and whether an element is required of a COMPOSITE upload. The task records
     each source. Where a text decides a code, that code is used.
  2. Where none decides: a `Part` whose element is not the stored part's value answers 400
     InvalidPart, as a `Part` whose ETag is not the stored part's does, and an element of
     another algorithm than the upload's answers 400 InvalidRequest, as WD-3 answers a part
     uploaded so. Nothing is assembled or written, and the upload stays.
  3. An element on an upload with no checksum type, which is every Squid upload (D22), is not
     compared: no part has a value to hold it to. `docs/differences.md` says so.
  4. A `Part` with no element is assembled as today, unless step 1 finds Amazon's requirement,
     which the task then records and the owner rules on.
  5. The comparison is of the armored value, whole, as WD-4 compares the completion's own
     supplied value.
- **Seams:** `op.CompletePart` carries the element's algorithm and value, and the stores'
  assembly compares them with the part record's checksum (`meta.UploadPartInfo.Cksum`).
- **Specs:** on a cluster of each release, but the parser's, which needs no store:
  - Tentacle, a COMPOSITE SHA256 upload and a FULL_OBJECT CRC32 one: every part's element
    right, completed; one element wrong, refused with the upload still listed and no object
    written; an element of another algorithm; no elements, completed as today; an element whose
    value does not decode;
  - Squid: elements of any value, completed as today;
  - the completion's own supplied checksum header (WD-4), unchanged;
  - the parser against a document with several checksum elements in one `Part`, and S11's
    bounds;
  - deliberate breaks: the element parsed and not compared; compared on an upload with no checksum
    type; a repeated part number's element taken from another `Part` than its ETag is.
- **s3-tests (PP-19):** a completion whose `Part` carries a wrong `ChecksumSHA256` is refused.
  radosgw completes it, so the test is `fails_on_rgw`, and step 1 decides `fails_on_aws`. The
  task moves the pin with the known-differences lines.
- **Exclusions and registry:** a `docs/differences.md` entry; the rgw-go line of the registry
  entry.
- **PR:** one. **Brief:** about 35 lines.

### Task WP-36: every checksum trailer x-amz-trailer lists is compared

Found by the encryption and integrity sweep of 2026-11-21 (F2), on main, and numbered here
(PP-12).

- **Layer:** auth and op. **Files:** the list's split in the authenticator
  (`internal/auth/payload.go`, `internal/auth/chunked.go`) and in the checksum request
  (`trailerValues`, `internal/op/checksumreq.go`), their specs; `docs/differences.md`; the
  rgw-go line of the registry entry the registry sweep adds. **Cluster:** no.
- **Security boundary:** the aws-chunked trailer section, which authentication reads (this
  unit's threat model, WP-3); adversarial review applies (PP-14).
- **Why:**
  - `x-amz-trailer` is split on "," alone and each name is used as it stands. The authenticator
    keeps a trailer line only when its name equals a listed name byte for byte
    (`internal/auth/payload.go:170-173`; `internal/auth/chunked.go:469`), and the op takes a
    listed name for a checksum trailer only when it starts `x-amz-checksum-` and the rest is an
    algorithm's name (`trailerValues`, `internal/op/checksumreq.go:124-143`).
  - A list written with HTTP's optional white space after a comma gives a name that begins with
    a space, which neither matches. The request then has no checksum value: with an algorithm
    header the store computes the checksum, stores it unverified and answers it, and without one
    it computes none. The rule for a declared trailer that brings no value, 400 BadDigest
    (`docs/differences.md`, "A declared checksum trailer that brings no value is refused"), does
    not apply, because the trailer is not taken for declared.
  - Read from the code and not run: a checksum trailer listed in an earlier instance of a
    repeated `x-amz-trailer` header is dropped the same way, since both readers take a repeated
    header's last instance (`internal/auth/request.go:118-132`,
    `internal/op/request.go:190-196`).
  - radosgw at v20.2.4 splits the same way and searches the trailer section for the name with
    its space, so it does not find the value and stores its own checksum unverified
    ([rgw_auth_s3.cc:1459-1487](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_auth_s3.cc#L1459-L1487), [split.h:32-38](https://github.com/ceph/ceph/blob/v20.2.4/src/common/split.h#L32-L38),
    [rgw_op.cc:4757-4790](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_op.cc#L4757-L4790)). v19.2.7 has the same split
    ([rgw_auth_s3.cc:1504-1532](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_auth_s3.cc#L1504-L1532)) and no checksum to verify with.
- **Decision:** a request that lists a checksum trailer, in any form HTTP reads as naming it,
  has that trailer compared or is refused. The list is read as an HTTP list: optional white
  space around a name is not part of it. Reason: the client asked for the check, and a success
  that skipped it is worse than a refusal. One reader of the list serves both the authenticator
  and the op, so they cannot disagree on the names again.
- **Behaviour:**
  1. Each name of `x-amz-trailer` is taken without the spaces and tabs around it, in the
     authenticator and in `trailerValues` alike.
  2. A repeated `x-amz-trailer` header is decided by the same rule: the task either reads every
     instance as one list, as HTTP combines a list header, or refuses a request that repeats it,
     and records which. In neither case does a listed checksum trailer go uncompared.
  3. A payload whose trailers are signed is verified over the trailers kept, as today; with
     Behaviour 1 a list written with white space keeps its trailers, so such a payload now
     verifies where it failed its trailer signature.
  4. A name that is still no checksum's, and a list with an empty name, are as today.
- **Seams:** one function splits the list into names, called from `internal/auth/payload.go`
  and from `trailerValues`.
- **Specs:** per release, through the verifier, the handler and the op:
  - an unsigned aws-chunked PUT whose list names a second trailer after ", ", after a tab, and
    with a space before the comma, carrying a wrong checksum value: 400 BadDigest with nothing
    stored, with and without an algorithm header; the right value: stored and answered;
  - the same payload with signed trailers: verified;
  - a repeated header, as Behaviour 2 rules;
  - the lists the suite sends today, unchanged.
- **s3-tests (PP-19):** a PUT whose `x-amz-trailer` names its checksum trailer after a comma and
  a space, with a wrong value, is refused. radosgw stores the object, so the test is
  `fails_on_rgw`. The task moves the pin with the known-differences lines.
- **Exclusions and registry:** `docs/differences.md`: "aws-chunked trailer sections are read
  line by line" says how the list is read, and a new line for the repeated header; the rgw-go
  line of the registry entry.
- **PR:** one. **Brief:** about 30 lines.

### Task WP-37: ListParts over an ACL whose grants do not decode: the comment and a spec

Found by the registry sweep of 2026-11-28, which read the code against
`docs/differences.md`, and numbered here (PP-12).

- **Layer:** driver, and the op's specs. **Files:** `uploadFromMeta`'s comment
  (`internal/driver/mp_layout.go`); `internal/op/listparts_test.go`; a spec through the handler
  over the RADOS store (`internal/s3/multipart_test.go` or `internal/driver/mp_list_test.go`);
  `docs/differences.md`, only as Behaviour 3 says. **Cluster:** no.
- **Security boundary:** none: a comment and specs, so the standard review applies.
- **Why:**
  - `uploadFromMeta`'s comment says ListParts renders the owner the driver decodes alone, and
    cites `docs/differences.md`, "ListParts names the owner of an ACL whose grants do not
    decode" (`internal/driver/mp_layout.go:192-198`).
  - ListParts has no such difference. The op decodes the meta object's whole ACL, takes the
    result's owner from it, and answers 500 UnknownError, radosgw's -EIO, when it does not
    decode (`ListParts.Execute`, `internal/op/listparts.go:159-165`; `decodeACL`,
    `internal/op/objectread.go:239-246`), as radosgw does
    ([rgw_op.cc:6685-6695](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_op.cc#L6685-L6695), [rgw_op.cc:7603-7613](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_op.cc#L7603-L7613)).
  - At a2ef90e the entry the comment cites still says that rgw-go lists the parts under the
    owner (`docs/differences.md:11728-11735`). The registry sweep reports that its own change
    retitles the entry; that change is not on main at a2ef90e.
  - The specs pin an ACL of which nothing decodes (`internal/op/listparts_test.go:272-277`,
    `:361-368`). None pins the case the entry was about, an ACL whose owner decodes and whose
    grants do not. `internal/driver/attrs_test.go:176-186` builds such an ACL for the index
    entry's owner.
- **Decision:** the comment is corrected and the case is pinned. No behaviour changes. Reason:
  a comment that states a difference the code does not have sends the next reader to an entry
  that says the opposite of the code.
- **Behaviour:**
  1. The comment says what `uploadFromMeta` decodes and what reads it. It no longer says that
     ListParts renders that owner, and it cites the entry by the title it has on main when the
     task runs, or no entry when none applies.
  2. A spec pins the case: for an upload whose meta object's ACL has an owner that decodes and
     grants that do not, ListParts answers 500 UnknownError to the upload's owner and to
     another user, and lists nothing.
  3. If `docs/differences.md` still says, when the task runs, that ListParts lists such an
     upload's parts, the task corrects the entry.
- **Seams:** none.
- **Specs:** the case of Behaviour 2, in the op over a stub, and through the handler over the
  RADOS store on the emulator on both releases; the specs for an ACL of which nothing decodes,
  unchanged.
- **s3-tests (PP-19):** none: no S3 op writes such an ACL.
- **Exclusions and registry:** `docs/differences.md`, only as Behaviour 3 says.
- The registry sweep's change to the entry names the entry's title too. **PR:** one. **Brief:**
  about 15 lines.

### Task WP-38: a zlib block is inflated by one reader, reset at each stream

Found by the rados-formats fuzz run of 2026-11-21 to 2026-11-28 (its F3, found by reading while
its allocation bound was written), on main, and numbered here (PP-12).

- **Layer:** compression. **Files:** `zlibDecoder` and `openMember`
  (`internal/compression/zlib.go`) and their specs. **Cluster:** no.
- **Security boundary:** none: a stored block is RADOS state this unit defends against honest
  mistakes alone (the threat model above), so the standard review applies.
- **Why:**
  - `zlibDecoder.Decode` opens a new reader for each deflate stream a block holds
    (`internal/compression/zlib.go:72-82`; `openMember`, `:109-136`), each with its own window
    and tables. A block of many empty raw-deflate streams, `03 00` each after the prefix byte,
    decodes to nothing and allocates for every stream: the fuzz run's spec measured
    591,440,728 bytes allocated across the decode of one 32,769-byte block of 16,384 streams,
    about 36 kB a stream. The allocations are garbage one after another, not held at once, and
    the block's limit bounds the decoded bytes alone.
  - radosgw's `ZlibCompressor::decompress` initialises one stream for the block, resets it
    where a stream ends before the input does, and takes one page for each `inflate` call
    ([ZlibCompressor.cc:240](https://github.com/ceph/ceph/blob/v19.2.7/src/compressor/zlib/ZlibCompressor.cc#L240),
    [ZlibCompressor.cc:258](https://github.com/ceph/ceph/blob/v19.2.7/src/compressor/zlib/ZlibCompressor.cc#L258) and
    [ZlibCompressor.cc:271](https://github.com/ceph/ceph/blob/v19.2.7/src/compressor/zlib/ZlibCompressor.cc#L271),
    [ZlibCompressor.cc:260](https://github.com/ceph/ceph/blob/v20.2.4/src/compressor/zlib/ZlibCompressor.cc#L260),
    [ZlibCompressor.cc:278](https://github.com/ceph/ceph/blob/v20.2.4/src/compressor/zlib/ZlibCompressor.cc#L278) and
    [ZlibCompressor.cc:291](https://github.com/ceph/ceph/blob/v20.2.4/src/compressor/zlib/ZlibCompressor.cc#L291)).
    So radosgw pays a page a stream where rgw-go pays a reader; read from the source, not
    measured.
  - A cost, not a wrong answer: every block decodes to the bytes it holds.
- **Decision:** one reader per block, reset at the head of each stream, as `inflateReset` resets
  radosgw's. Reason: the cost of a stream is then the bytes it holds, and the codec library's
  readers take a reset (`flate.Resetter`, `zlib.Resetter`, `gzip.Reader.Reset` in
  klauspost/compress v1.20.4). Rejected: a bound on the streams a block may hold, which would
  refuse a block radosgw decodes.
- **Behaviour:**
  1. A block is decoded by one reader of its wrapper, made at its first stream and reset at
     each later one; under an auto-detecting window, by one reader of each wrapper its streams'
     magic names.
  2. Each stream's checks are kept: the zlib header's window and preset-dictionary checks, and
     every answer `zlibFailure` gives today.
  3. What every block decodes to, and the limit's refusal, are unchanged.
- **Seams:** none.
- **Specs:** the fuzz run's block, 16,384 empty raw-deflate streams, decoded to nothing within
  the fuzz targets' allocation bound for its size; the same for zlib-wrapped and gzip streams,
  and for an auto-detecting window over a block whose streams alternate the two wrappers; the
  existing codec specs, unchanged; `FuzzDecode`'s exception for zlib's allocation removed once
  the fuzz targets are on main.
- **s3-tests (PP-19):** none: an S3 client writes an object's data, not the blocks a gateway
  stores for it.
- **Exclusions and registry:** none: radosgw's page a stream is the same cost in kind, not a
  defect.
- **PR:** one. **Brief:** about 20 lines.

### Task WP-39: compression, a later stream is held to the first stream's zlib window

WP-38's review raised it as its I3. Decided by the owner on 2026-12-23: match Ceph.

- **Layer:** compression. **Cluster:** no.
- **Files:** the zlib decode path of `internal/compression/` and its specs; `docs/differences.md`.
- **Security boundary:** yes: a stored block's bytes decide what the decompressor does, and one party
  can write an object another reads. Adversarial review applies (PP-14).
- **Why:** a zlib block holds one stream or several. Under a `compressor_message` of 0 radosgw's
  inflate takes the window from the first stream's header and holds every later stream of the block to
  it, and refuses one that declares a larger window. rgw-go checks a header against the message's window
  alone, so with a message of 0 it holds no stream to any. A block whose first stream declares an 8-bit
  window and whose second declares 32 KiB decodes in rgw-go and fails in radosgw, measured against
  radosgw on 2026-11-29 (`docs/differences.md`, the entry on what each inflater accepts). Neither
  gateway's compressor writes such a block, so only a damaged or hand-made object shows it.
- **Behaviour:**
  1. With a `compressor_message` of 0, a later stream of a block that declares a larger window than the
     block's first fails the read, as radosgw's does. One that declares the same or a smaller reads.
  2. The next block starts again with its own first header.
  3. With a message that names a window, the answers are today's.
- **Specs:** per release: blocks of two and three streams with an equal, a smaller and a larger window,
  with a message of 0 and of a window; a second block with a larger window than the first block's.
  Deliberate breaks: the window kept across blocks, and taken from the last stream instead of the first.
- **s3-tests (PP-19):** none: no S3 request writes such a block.
- **Exclusions and registry:** the sentence of `docs/differences.md` that says rgw-go holds no stream to
  a declared window goes.
- **PR:** one. **Brief:** about 15 lines.

### Task WP-40: s3 and authz, a part's repeated tag key is refused before the permission check

**Part of S19** (the owner, 2026-12-25), whose section binds the group.

WP-31's review found it. Cut to this one spec by the owner on 2026-12-23: the other paths that can name
a tag key twice have been pinned since, in `internal/authz/repeatedtagkey_test.go`.

- **Layer:** authz's specs. **Files:** `internal/authz/repeatedtagkey_test.go`. **Cluster:** yes: the file's specs run on
  one of each release.
- **Security boundary:** yes: which value a policy condition sees for a key the request names twice.
  Adversarial review applies (PP-14).
- **Why:** no check of a request may read one value of a key the request names twice, and since WP-31
  that rests on the request being refused before it is authorized. The spec of an UploadPart whose tag
  header names a key twice asserts the answer, not that it comes first, so a build that turned the order
  round would pass it.
- **Behaviour:** none changes, unless the spec shows that the order is wrong; then the order is fixed
  here.
- **Specs:** per release: an UploadPart whose tag header names a key twice, by a requester whom the
  policy refuses whichever value is read, answers the refusal of the header. A deliberate break that
  moves the check behind the permission check fails it.
- **s3-tests (PP-19):** none beside WP-31's.
- **Exclusions and registry:** none.
- **PR:** one. **Brief:** about 10 lines.

### Task WP-41: the repeated `x-amz-trailer` refusal on every route

**Checked on 2026-12-25: the fault stands.** `checksumField` (`internal/s3/checksum.go`) still reads the last
instance alone, and `docs/differences.md` still calls it "the one place the reading stays fail-open". Any
anonymous or SigV2 write can meet it: a checksum trailer that an earlier instance lists is not compared, and
the write succeeds. A POST object reads the name from its form (`trailerNames`,
`internal/op/checksumreq.go`), not from a header, and does not change.
Line numbers below are those of the day the section was written; go by the function's name.

WP-36's task review found it (its Important 2), after WP-36's own report mis-scoped the work;
numbered here because PP-12 forbids a ledger line being a finding's only record.

- **Layer:** s3 and op. **Cluster:** yes, both releases.
- **Files:** `internal/s3/checksum.go` (`checksumField`), `internal/op/checksumreq.go`
  (`TrailerNames`, `trailerValues`), the ops that build the checksum input
  (`internal/op/putobject.go`, `uploadpart.go`, `initmultipart.go`, `completemultipart.go`) only
  where the field lookup's signature reaches them, their specs; `docs/differences.md`.
- **Security boundary:** yes — the field is read from an untrusted request's headers, and what it
  reads decides whether a checksum is compared at all. Adversarial review applies (PP-14).
- **Why:**
  - **The gap.** WP-36 states the arity rule once, in `TrailerNames`
    (`internal/op/checksumreq.go:164-166`), and the only caller that passes it more than one value
    is the authenticator, which runs for SigV4 routes alone. Everywhere else the op reads the field
    through `op.HeaderValue`, which returns the **last** instance
    (`internal/op/request.go:190-196`), so on an anonymous or SigV2 route a checksum trailer that
    only an earlier instance lists is not read at all. `docs/differences.md:2157-2160` records that
    as "the one place the reading stays fail-open": such a write succeeds, storing the checksum an
    algorithm header names, computed and unverified, or storing none when it names none.
  - **The cost is not the five-file figure WP-36's report gave.** Its §9 scoped the fix as the
    checksum seam becoming multi-valued through five files. That is true of the *combining* option
    only. The refusing option needs no seam change: the whole `http.Header` is already in view
    where the lookup is built — `checksumField(r *op.Request)` closes over `r.Header`
    (`internal/s3/checksum.go:23-25`) — so one arity check there covers every route. The review
    asked for the task to be numbered on that basis, so the gap is not left open because the work
    looks dearer than it is.
  - **What the refusing option costs instead.** Refusing on every route refuses a request radosgw
    serves: beast sets one environment variable per header field in arrival order, so radosgw reads
    the last instance on every route
    ([rgw_asio_client.cc:36-66](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_asio_client.cc#L36-L66)
    at v19.2.7 and
    [rgw_asio_client.cc:36-66](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_asio_client.cc#L36-L66)
    at v20.2.4). That is the whole trade, and the route asymmetry goes with it.
- **Decision:** the arity rule applies on every route, refusing a request that carries more than one
  instance of the field. Reason: a rule that holds on one route and not another is the
  shape a reader gets wrong, and the parity cost is a request no legitimate client sends — an
  intermediary that legally splits `x-amz-trailer: a, b` into two field lines already fails a SigV4
  signature today, so the change only moves which error such traffic gets, and on an unsigned route
  a second instance is an on-path addition. Rejected: combining the instances into one list — it
  would take checksum names from an instance anyone on the path can add to a signed request without
  disturbing its signature, which is the reasoning WP-36 settled and this task does not reopen.
- **Behaviour:**
  1. A request carrying more than one instance of the field is refused with the status and code
     WP-36's SigV4 refusal answers, 400 InvalidArgument, on every route the field is read on:
     anonymous, SigV2, single-chunk SigV4, UNSIGNED-PAYLOAD and the presigned routes.
  2. Two instances differing only in the case of the header's name are one repetition, as they are
     after WP-36, since Go keys a header by its canonical spelling.
  3. A request carrying exactly one instance behaves exactly as it does today, trim included. The
     task changes no parse and no trim.
  4. The rule is stated in one place. A second copy of the arity test is a failure of this task,
     not an implementation detail: `TrailerNames` holds the rule, and whatever reads the field
     passes every instance to it rather than counting them itself.
  5. `trailerValues`' unreachable error path either goes or says in its comment why it is
     unreachable — WP-36's review Minor 5, folded in here because this task is what changes who can
     reach it.
  6. The refusal's wire answer is pinned end to end. WP-36's review Minor 7 records that nothing
     does: the 400 rests on `op.ErrInvalidArgument`'s mapping (`internal/op/errors.go`) plus the
     verifier's own spec, since `internal/s3`'s suite stubs the authenticator.
- **Seams:** the lookup `op.ChecksumInput.Field` is built from — `checksumField` in
  `internal/s3/checksum.go` — whose signature may have to carry every instance of a name rather
  than one. If it does, that new signature is this task's one seam and its report states it; the
  ops above are touched only to pass it through.
- **Specs:** the refusals through `s3.NewHandler` with no store; what is stored, and the single-instance
  requests, on a cluster of each release:
  - one per route in Behaviour 1, asserting 400 InvalidArgument and that nothing is stored;
  - the case-differing pair, asserting one repetition;
  - a single-instance request on each of those routes, unchanged, including the OWS spelling
    WP-36's trim brought under its BadDigest rule;
  - the spec that bites: a request whose earlier instance lists a checksum trailer and whose last
    does not. Today it succeeds with an unverified or absent checksum;
  - Behaviour 6's end-to-end spec, through `s3.NewHandler`;
  - a mutation that restores the last-instance read on any route must fail.
- **s3-tests (PP-19):** a test that a write repeating `x-amz-trailer` is refused, merged into
  `jhoblitt/ceph`'s `rgw-go-s3tests` on green fork CI as part of the task, with the pin and the
  known-differences and deselect lines the move needs in the same change. WP-36's own s3-tests
  obligation was left to the controller as a coordination item; this task does not inherit that
  deferral.
- **Exclusions and registry:** `docs/differences.md:2129-2160`: the repeated-header bullet loses its
  SigV4-only qualifier and its fail-open clause. `docs/ceph-upstream-bugs.md` gains nothing:
  radosgw's last-instance reading is its frontend's documented behaviour, not a defect.
- **PR:** one. **Brief:** about 25 lines.

### Task WP-42: a part sent again in fewer stripes leaves nothing of its earlier uploads

Found on 2026-12-22 while WP-33 was written, seen on the emulator on both releases, and
reproduced on a running radosgw v20.2.6 the same day.

- **Layer:** driver. **Cluster:** for the s3-tests run only.
- **Files:** `retirePart`, `stripesOf` and `retireCurrentPart` (`internal/driver/mp_cleanup.go`);
  their specs; `docs/differences.md`; the two registry entries WP-33 adds.
- **Security boundary:** yes: any user who may upload can store data that no quota counts and no
  request frees.
- **Why,** mechanism only:
  - A part sent again keeps its earlier uploads as prefixes alone. The cleanup lays the last
    upload's manifest over each
    ([rgw_sal_rados.cc:3107-3152](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/driver/rados/rgw_sal_rados.cc#L3107-L3152),
    [rgw_sal_rados.cc:3947-3992](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/driver/rados/rgw_sal_rados.cc#L3947-L3992)),
    so an earlier upload with more stripes keeps the rest of them after a complete, an abort and a
    bucket delete. They have no index entry. The count of stripes decides, ceil(stored size /
    `rgw_obj_stripe_size`), not the bytes: 20 MiB then 17 MiB leaves nothing at 4 MiB a stripe.
  - A completed object's manifest names no stripe of an empty part, so that part's head outlives
    the object.
- **Behaviour:**
  1. A complete, an abort and a bucket delete queue every stripe of every earlier upload of a part,
     whatever the size of the last. The stored formats stay as they are, so nothing records the
     earlier size, and an upload radosgw took part in is freed too.
     That includes an earlier upload under a prefix the completed object names for another part,
     which the retry or the abort of a completion that stopped between its head write and its GC
     chain keeps today: part 1's first upload, when part 1 was sent twice and part 2 once.
     `retainedCleanup` matches the prefix and not the part number. They have no index entry, so
     DeleteBucket answers 204 over them.
  2. A part that was sent once costs no further RADOS operation. One sent again costs a bounded
     number, which the task measures. **Sketch, not run:** an upload's stripes are numbered without
     a gap, so past the last manifest's end the cleanup looks for the next one until one is
     missing. The task proves that no order of an upload's writes and of the GC's removals leaves a
     gap the search stops at, or finds the stripes another way.
  3. No live data is queued: not a stripe of the completed object, nor of an upload of the same
     part still being written.
  4. A completion retires the head of an empty part it assembles, once no reader needs it. If a
     radosgw reading the object does need it, it stays and the registry says why.
- **Specs:** on both releases, against the emulator: more stripes then fewer, more then
  empty, three uploads of falling stripe count, and rising; fewer bytes in as many stripes, which
  leaves nothing today; then a complete, an abort and a bucket delete, each leaving
  no object in the data pool once the GC has run; the retry of each after a stop at every write; an
  UploadPart of the same number in flight; compressed and encrypted parts; the reads counted for an
  upload with no part sent again. Deliberate breaks: the search skipped, stopped one early, and run
  over the current upload.
- **s3-tests (PP-19):** none: no S3 request shows what is left.
- **Exclusions and registry:** a `docs/differences.md` line; the registry entries on a part's
  earlier uploads and on an empty part's head get rgw-go's new behaviour.
- **PR:** one. **Brief:** about 30 lines.

### Task WP-43: a bucket delete clears the entries of uploads that ended

Found on 2026-12-22 by WP-33's review, on the emulator at both releases, on main and on WP-33's
branch.

- **Layer:** driver. **Cluster:** yes, both releases.
- **Files:** `abortMultiparts` (`internal/driver/mp_abort.go`), `checkIndexCount` and its caller
  (`internal/driver/bucketops.go`), `deleteMeta`, `retireAborted` and `retireStanding` only if
  behaviour 4 needs them; their specs; `docs/differences.md`; the two registry entries WP-33 adds.
- **Security boundary:** yes: what it removes is chosen by names an S3 key can shape, and a wrong
  choice drops the entry, or frees the data, of an object that stands.
- **Why,** mechanism only:
  - A completion and an abort remove the meta object and then send the index op that drops the
    parts' entries. A gateway that stops between the two, an index op that fails, or a removal that
    timed out and landed, leaves every part's entry, and the meta object's own, with no upload to
    abort. After an abort, or a retry of a completed upload, the objects it frees are not yet queued
    either.
  - The bucket's stats and quota go on counting those parts, and an S3 DeleteBucket answers 409
    BucketNotEmpty over a bucket whose every listing is empty, until an admin removal with
    `purge-objects`.
  - The entries a radosgw's abort leaves of an empty part, and of a part numbered below 1, stand in
    the same way.
- **Behaviour:**
  1. A bucket delete whose listing is empty and whose uploads have all been aborted removes each
     entry left in the `multipart` and `shadow` namespaces, then runs the index check, which now
     fails only for an entry of another kind. Reason: with no object and no upload left, no such
     entry can belong to anything that stands.
  2. It queues the objects those entries' heads name for the GC, or leaves them and says so. The
     task decides after proving what a second put does to a tail a copy in another bucket shares,
     whether the first put ran or not. Without that proof it removes the entries alone.
  3. An upload that stands, including one skipped as completed (`errUploadStands`) or held under its
     lock (503), stops the sweep: nothing is removed. So does an UploadPart whose index op is
     pending on such an entry.
  4. Outside a bucket delete, an abort of an upload whose meta object is gone answers NoSuchUpload
     as today. The task states what the stats then still count, and whether sending the index op
     first closes the window for a completion, whose replay repeats it, at what cost in operations.
- **Specs:** on a cluster of each release, through `internal/testutil/cephsite` and `internal/testutil/cephtap`: a complete and an abort stopped at each write
  from the removal on, the index op failed, and the removal timed out but landed; then DeleteBucket
  answers 204 and the index is empty. Entries as a radosgw's abort leaves them. An upload in
  progress, one held under its lock and a part being written each keep every entry. An object key
  named like a part's (`_multipart_...`) keeps its entry and refuses the delete. A copy in another
  bucket reads back whole after the GC has run. More entries than one page. Deliberate breaks: the
  sweep before the uploads' abort, without the empty listing, and over every namespace.
- **s3-tests (PP-19):** none: no S3 request stops a gateway between two writes.
- **Exclusions and registry:** the second of the "Four limits" under "Every part an upload registers
  is retired with it", and the first as far as it reaches; "A bucket delete refuses a bucket whose
  index counts an entry no listing shows"; rgw-go's behaviour in the two registry entries.
- **PR:** one. **Brief:** about 30 lines.

### Task WP-44: an abort keeps the parts another version shares with an unlinked one

- **Layer:** driver. **Cluster:** no.
- **Files:** `recordedCompleted`, `removeUnlinkedRecorded`, `removeUnindexedHead`
  (`internal/driver/mp_abort.go`), `addVersionPrefixes` (`internal/driver/mp_cleanup.go`) as far as
  it is reused; their specs; `docs/differences.md`.
- **Security boundary:** yes: an abort frees the data of an object that stands.
- **Why,** mechanism only:
  - In a versioned bucket rgw-go writes a version's head and stops before its link. The client's
    retry reaches a radosgw, which completes the same parts into a second version and answers 200,
    its meta object's removal failing. The client, or lifecycle, then aborts.
  - `recordedCompleted` finds the first version unlinked, and `removeUnindexedHead` queues every
    object its manifest names. Only then does `uploadVersion` find the second, and the abort answers
    NoSuchUpload over an object that has lost its data. No part has to be sent again. main did the
    same before WP-33.
  - `addVersionPrefixes` reads the versions from the bucket record the request began with, and
    `readShard` reads the bucket again only on ENOENT. A zone that logs data keeps a resharded
    bucket's old shards, so a stale record can miss a version written since. What prevents it today
    is radosgw leaving the old shards' reshard status set, on which the abort's own index prepare is
    refused.
  - Where `addVersionPrefixes` cannot tell, every part of a completed upload that was sent again
    keeps its objects, with no index entry, so that no quota, lifecycle, later abort or bucket
    delete reaches them. An op pending on a named version's instance entry is dropped by no listing,
    so one crashed PUT of the key is enough, for good.
- **Behaviour:**
  1. Removing the unlinked version queues only objects under a prefix no other stored version of the
     key names. Where that cannot be told (`addVersionPrefixes` reports false), it queues none. The
     version read is the other ones: the one being removed does not count.
  2. The unlinked version's entry and head go as today, so no listing or later link meets them.
  3. The abort's answer stays: NoSuchUpload while another version stands on the upload, success when
     none does.
  4. `addVersionPrefixes` reads the bucket instance once, uncached, under the upload's lock, before
     the index, and reads the versions from that record.
  5. A foreign op older than the shard's tag timeout, on an instance entry whose head does not
     exist, no longer keeps the parts for good, or the task says why it must. The rule it needs is
     the one `expireStaleOps` applies to a dead op. Reason to be careful: a completion stalled
     past its lock can still write that head.
  6. An upload whose only version is the unlinked one costs one read of the key's versions more, and
     is freed whole.
- **Specs:** both releases: the trigger; the same with one part sent again before v2; v2 noncurrent,
  null, and prepared but unwritten; no v2, everything freed; a reshard between the request's bucket
  read and the abort, the old shards kept with their status reset; a crashed PUT's op on a version
  without a head, younger and older than the tag timeout; the abort stopped at each write, then
  repeated. Deliberate breaks: the check after the removal, one that counts the removed version, and
  the cached bucket record.
- **s3-tests (PP-19):** none: no S3 request stops a gateway between a head and its link.
- **PR:** one. **Brief:** about 20 lines.

### Task WP-45: a completion that lost its lock does not answer 200

Found on 2026-12-22 by WP-44 and its review, on the emulator at both releases, on main too. It loses
acknowledged data.

- **Layer:** driver. **Cluster:** no.
- **Files:** `completeLocked` and `replayRecorded` (`internal/driver/mp_complete.go`), `doWriteMeta`
  (`internal/driver/headwrite.go`), `linkVersion` (`internal/driver/put_versioned.go`), `setOLH`'s
  use of `versionTaken` (`internal/driver/olh.go`); their specs; `docs/differences.md`;
  `docs/ceph-upstream-bugs.md`.
- **Security boundary:** yes: an acknowledged object without its data.
- **Why,** mechanism only:
  - A completion holds its lock for `rgw_mp_lock_max_time` from `renewAndRecord` and never looks
    again. One that stalls past it before its index prepare or its head write lands a head over
    parts an abort freed, and answers 200, in a versioned bucket or not. The abort reads the record
    and finds no head, and does not count the recorded completion's own pending op.
  - One that stalls between its index completion and its link has its version removed by the abort.
    Its link meets ENOENT, `versionTaken` takes the missing entry and head for a delete's work, and
    the completion answers 200 for a version that does not exist.
  - An outage is enough: the data pool's PG blocks past the lock's term, the client gives up and
    aborts, and the head write lands when the PG recovers. In an unversioned bucket that head
    replaces a good object.
- **Checked first (2026-12-23), and it does not hold:** a null write that pauses after its index
  prepare while its key loses its last other version. Its op does sit on an entry behind no version
  marker, but the abort's scan of the instance entries (`versionInstances`) returns that entry, and
  the parts are kept. It ran on the emulator at both releases, paused at each op. A spec pins it.
- **Behaviour:**
  1. After its head write lands, and before the replaced object's tails are queued or its index
     entry is completed, a completion asserts its own hold of the lock on the meta object. Reason
     for the order: an abort that takes the lock later finds the head. It keeps the parts of an
     unversioned or null one, and removes a version no link of which landed, whose link
     behaviour 4 then fails.
  2. The completion removes its own head, and cancels its prepare, only on proof that the upload was
     ended by another request: its meta object is gone and nobody has taken the head over. A
     completion that took the lapsed lock finds the head through the record, and answers 200 for it
     with the write tag unchanged, so the tag alone does not guard the undo. The undo also asserts the
     object version its head write returned, and a replay (`replayRecorded`) moves that version before
     it links or answers, in an op that compares the tag. An undo that is refused leaves the head, the
     entry and the parts. It queues no part in any case.
  3. A lock another request holds, and an assertion with an unknown outcome, are asked again a bounded
     number of times: a retry holds the lock for a moment and frees nothing. A lock given back over
     the completion's record is taken again. The first look that finds the lock held raises the meta
     object's version, so that an rgw-go's abort that read no head is refused its removal and looks
     again. What stays unsettled removes nothing and links nothing, and answers a retryable error. The
     record lets a retry finish.
  4. A completion's link refused with ENOENT is a failure, never `versionTaken`'s success, for a
     named version: no client knows its id yet, so no delete can have named it. One whose index
     completion or link is refused leaves a version whose head a replay took over meanwhile, as long as
     its index entry stands: without the entry no retry could finish it.
  5. In an unversioned bucket the replaced object is already gone once the head lands. The same
     assertion just before the head write narrows that; the task says what is left.
  6. An ordinary completion costs at most one RADOS operation more, and a replay one more, the op
     that moves the version. The task may skip it while little of the term has passed, if a clock
     that steps or a suspended host cannot fool it.
- **Specs:** both releases, versioned, null and unversioned: a completion paused before each of its
  writes, an abort whole in the pause, then a second completion in the pause; a completion paused
  before its assertion, a second one resumed against it at each op, with every 200 read back; a
  write of a null version paused while its key loses its last other version; the assertion failing
  each way; the operations counted. Deliberate breaks: the assertion dropped, placed before the head
  write only, the undo queueing the parts, the undo without its tag compare; the undo without its
  version compare; a replay that does not move the version.
- **s3-tests (PP-19):** none: no S3 request stalls a gateway.
- **Exclusions and registry:** in `docs/differences.md`, what "AbortMultipartUpload leaves a
  completed upload's parts alone" says holds until this task; in the registry, "radosgw's
  CompleteMultipartUpload does not keep its lock past rgw_mp_lock_max_time" gains the abort that
  takes the lapsed lock.
- **PR:** one. **Brief:** about 25 lines.

### Task WP-46: a completion whose link is refused keeps the parts of its upload

Found on 2026-12-22 by WP-44's review, on main too. It loses acknowledged data in a fleet that mixes
gateways.

- **Layer:** driver. **Cluster:** no.
- **Files:** `removeFailedVersion`, `removeUnlinkedVersion` (`internal/driver/olh.go`), `linkVersion`
  (`internal/driver/put_versioned.go`), `internal/driver/mp_complete.go`; their specs;
  `docs/differences.md`.
- **Security boundary:** yes: an acknowledged object without its data.
- **Why,** mechanism only:
  - A completion writes its version's head and its link is refused: by an If-None-Match or If-Match
    that another write voided (412), or because an abort of another upload ended its op (WP-44,
    503). rgw-go removes the version and queues its tails, which are the parts of an upload that
    still stands, and leaves the completion's record on it.
  - The client may complete that upload again, as S3 allows after a 412 and a 503 asks for. rgw-go
    then finds a record without a head and answers 500 until the upload is aborted.
  - A radosgw reads no record and checks no part's object. A retry of its shape answered 200 and
    listed the object, over a part the GC then removed, on the emulator at both releases, after the
    503 of an ended op.
- **Behaviour:**
  1. Removing a version whose own completion's link was refused queues none of its parts. They stay
     the upload's.
  2. Once the version's entry and head are gone and no link of it can land, the record goes too, so
     a retry on either gateway completes the upload. The record is removed only while it is the
     completion's own, in an op that compares its tag: the completion's lock may have lapsed, and
     the record may be a later completion's.
  3. A stop at any write leaves an upload that a retry or an abort ends, with nothing lost.
  4. An abort of that upload still frees every part.
  5. A plain PutObject or CopyObject still queues its own tails.
- **Specs:** both releases: the 412 race, then a retry with and without the condition; the same
  after an op ended by another upload's abort; a stop at each write; a radosgw-shaped retry; a later
  completion's record in place before the removal; an abort instead of a retry. Deliberate breaks:
  the tails queued; the record kept; the record removed before the head; the record removed without
  its compare.
- **s3-tests (PP-19):** none: the race needs a write between a head and its link.
- **Exclusions and registry:** `docs/differences.md`, "rgw-go removes the instance a failed versioned
  write made", and the abort entry's sentence on a completion whose op it ended.
- WP-45's undo follows the same rule. **PR:** one. **Brief:** about 25 lines.

### Task WP-47: an abort that cannot tell what a write names keeps the upload

**With V36** (the owner, 2026-12-25), in one pull request. Commits: V36, then WP-47. Each keeps its own specs and
deliberate breaks. One that review stops leaves the branch and becomes a task of its own before the merge. Joined,
beyond the specs of each: V36's pending arm answers 503, and every other refusal of `removableEntry` still 500.

Found on 2026-12-22 by WP-44's review.

- **Layer:** driver. **Cluster:** yes, both releases.
- **Files:** `otherVersions` (`internal/driver/mp_abort.go`), `standingCleanup`, `readKeyVersions`
  (`internal/driver/mp_cleanup.go`); their specs; `docs/differences.md`.
- **Security boundary:** yes: what an abort frees.
- **Why,** mechanism only:
  - An abort of an upload with a completion record keeps the parts while a write of the key is
    prepared: one ordinary PutObject in flight, or any op on the null version. It then removes the
    meta object and the parts' entries and answers 204, so the parts leak for good, with nothing
    left for lifecycle or a bucket delete to find. Keeping the data is right. Giving up the only
    record of it is not needed.
  - An op of a null write that stopped is dropped by a listing only while the key has no other
    version. Once it has one, the op is on an instance entry that no listing reads, and every such
    abort of the key leaks, whatever the op's age.
  - Three other dead ops keep the parts whatever their age: a write's and a removal's on a version
    that stands, as an attribute write that stopped leaves, and a write's beside a removal's on one
    entry. At 30 days old, with a listing between, the abort answered 204 and all the upload's
    objects stayed, on the emulator at both releases.
  - A client alone can bring this about, at will and without limit. WP-59's third review ran it on
    real gateways on 2026-12-26: a small last part is sent again in 64 loops while the completion
    runs. Each part sent changes the parts the completion read, so its removal of the upload is
    refused each time, 15 times, and it answers 200 and leaves the upload. An abort beside PUTs of
    the key then removes the upload, and the parts sent since stay, about 1,100 objects each time: 3
    of 6 on Tentacle and 1 of 6 on Squid. No quota counts them. Main does the same.
  - The same abort leaks beside ordinary PUTs of the key too, with no part sent again, on a versioned
    key. WP-59's fourth review met it on both releases on 2026-12-26: it answered 204 and left up to
    1,764 objects that nothing counts, for 4 of 12 uploads there and 6 of 12 on main. The cause is an
    order in `abortRound` (`internal/driver/mp_abort.go`). It works out what to free
    (`standingCleanup`, with `settled` false) before it looks for a write under way (`besideStored`). A
    PUT that is pending at the first look, and done by the second, makes the first spare every part and
    the second find nothing in the way. So the abort ends the upload with a cleanup that is out of
    date. For the same reason the 503 hardly ever comes.
  - A completion's retry that finishes a null version leaks the same way: it goes through the same
    `standingCleanup`, keeps what a pending op may name, and then removes the meta object. For a
    named version WP-59 closed it.
- **Behaviour:**
  1. Where a pending op is the only reason to keep the parts, the abort answers 503, and the meta
     object, the parts' entries and the record stay. The unlinked version may already be gone.
     The abort works out what to free after its last look for a write under way, not before. Tried by
     WP-59's review: `standingCleanup` run again after `besideStored`, with `settled` true, and its
     objects taken for the removal, left 0 objects in 3 runs of each form on each release.
  2. A later abort, a client's or lifecycle's, frees them once the op ended or is past the tag
     timeout, or, for the ops of behaviour 3, once what the task states there holds.
  3. Some dead ops no abort can end: any on the null version, whose head needs no link; one on a
     version that has a head or an entry that exists; and a write's beside a removal's on one entry.
     For each the task says what drops it, or why an op past the tag timeout there can name no part,
     or keeps today's leak past a stated age. The 503 is never for ever.
  4. An indexless bucket keeps today's behaviour. A completion's retry still answers its 200, but it
     leaves the upload too where a pending op is the only reason to keep a part. The same later
     completion or abort then ends it.
     WP-59 did part of this for a linked named version: while a write of a version that is yet to
     store its head is under way, its abort answers 503 and its retry 500, and the upload stands. No
     other op keeps a part from its retry. The abort's other ops, and the null version, are this
     task's.
  5. A bucket delete aborts the bucket's uploads (`abortMultiparts`) and fails with the first error
     but a missing or standing upload's. So it answers the abort's 503, the bucket stays, and the
     uploads listed after that one are not aborted. It succeeds once the abort does, so the same
     bound holds for it. The admin bucket removal with purge and lifecycle's abort meet the 503 too:
     the task says what each does.
- **Specs:** on a cluster of each release, a write held by `internal/testutil/cephtap` between its prepare and its head: a young op, then the abort repeated after it ended and after the
  timeout; a null op, live and dead, on a key with a version and without; each other op of behaviour
  3, live and dead; a PUT of the key held at the abort's first look and done before its second, on a versioned
  key, after which no part stays; parts sent again after the completion, then an abort and a retry beside a held PUT of
  the key, after which nothing stays stored once the PUT ended, the next abort ran and every version is deleted; the bucket deleted while the op is young, which answers 503, and afterwards.
  Deliberate breaks: the meta object removed; the 503 for a dead op; what to free worked out before the last look alone.
- **s3-tests (PP-19):** none: no S3 request holds a write between its prepare and its head.
- **Exclusions and registry:** `docs/differences.md`, "AbortMultipartUpload leaves a completed
  upload's parts alone".
- WP-59's first pull request splits `readKeyVersions`. **PR:** one. **Brief:** about 15 lines.

### Task WP-48: no version left unlinked holds the parts of an acknowledged one

Found on 2026-12-23 by WP-46's review, on the emulator at both releases, on main too.

- **Layer:** driver. **Cluster:** yes, both releases, with a radosgw and `radosgw-admin` beside rgw-go.
- **Files:** `linkVersion`, `removeRefused` (`internal/driver/put_versioned.go`),
  `internal/driver/mp_complete.go`, and rgw-go's own records of versions it left unlisted
  (`internal/driver/unlisted.go`) if the design uses them; their specs; `docs/differences.md`;
  `docs/ceph-upstream-bugs.md`.
- **Security boundary:** yes: an acknowledged object without its data.
- **Why,** mechanism only:
  - A completion that stops between its head write and its link, or before the removal of a refused
    version's entry, leaves a head and an instance entry at versioned epoch 0.
  - A radosgw's retry reads no record. It completes the upload into a second version over the same
    parts, answers 200 and removes the meta object, and the completion record with it.
  - `radosgw-admin bucket check unlinked --fix` then removes the first version with its tails, the
    second's data, however long ago the upload ended. The bucket's stats count the object twice until
    then.
  - The other order loses the same data. The tool, run while the upload still stands, queues its
    parts, and a radosgw's retry answers 200 over them.
  - WP-59 reproduced both orders on real gateways of both releases on 2026-12-25, with radosgw alone:
    killed before its `bucket_link_olh`, then a radosgw's retry. With the tool after the retry or
    before it, and with a GC pass before the retry too, the retry answered 200 and its version read
    404 after the GC. So a retry through a radosgw is not refused even once the parts are gone.
  - An upload that stands over an unlinked version also comes of WP-59's own order: a client
    reads the key after rgw-go removed its one version, and before a radosgw's head write. The radosgw then
    answers 404, and leaves its version unlinked. An
    rgw-go retry then finishes that version, and a radosgw's writes a second one.
  - An rgw-go retry links the first version, so it leaves no second one. After the tool it answers
    500, by the record. A radosgw's completion leaves no record: after the tool, an rgw-go retry then
    answers 200 over the queued parts too, until the GC has run.
- **What rgw-go can do when the retry was a radosgw's:** it cannot stop that retry, and afterwards
  nothing on the upload names the first version. So either rgw-go writes something that outlives the
  meta object before its head lands, or the first version is harmless from the moment it lands. The
  task chooses, and states the cost in operations. A design that only deals with what a retry leaves
  misses the order with the tool first. Two leads:
  - A record of rgw-go's own, resolved by lifecycle or a bucket delete. It must exist before the head
    write to cover a stopped gateway, which costs every completion an operation. The tool may still
    run before the record is resolved.
  - An order or a form of the entry that `check_index_unlinked` passes over until the version is
    linked, and that radosgw's listings, stats, reshard and link still read as they do today.
    A reference of the first version's own on its parts is not enough by itself: an ordinary
    removal of a version that is alone would then leak them.
- **Behaviour:**
  1. After a stop at any write of an rgw-go completion, the acknowledged version stays whole in
     both orders: a radosgw's retry and then the tool, and the tool and then a radosgw's or an rgw-go
     retry, before and after a run of the GC. A retry may be refused; it may not answer 200 over
     queued parts.
  2. The first version's removal, by whichever pass finds it, reads the key's other versions, as an
     abort does (`otherVersions`). It queues no object that one of them names, and frees the rest.
     Where the index cannot tell, it queues none.
  3. It removes nothing that a link can still land on: the compares and the ages of
     `removeUnlinkedRecorded` hold for it too.
  4. Once it is gone the bucket's stats and the quota cache count the object once.
  5. An rgw-go retry after the tool removed a version that a radosgw's completion left does not
     answer 200 over the queued parts, where rgw-go can tell. The upload shows only that a completion
     once locked it, as it also does after one that stopped before its head write, whose retry must
     still succeed. The task says what it can tell apart, and records the rest.
  6. If no design protects a stopped gateway's version at an acceptable cost, the task says which
     stops and which order stay open and keeps the warning in `docs/differences.md`.
- **Specs:** on a cluster of each release: a stop at each write, made by `internal/testutil/cephtap`, then a real
  radosgw's retry and the tool itself, in both orders, with every 200 read back after the GC; the tool
  first and then an rgw-go retry, the first completion an rgw-go's and a radosgw's, the GC run before
  the retry and after it; the first order again with a part sent
  again between the two completions; the pass racing the first completion's link; the stats; the
  operations of an ordinary completion counted. Deliberate breaks: the tails queued unread; the pass
  without the compare; the pass before a link can no longer land; the record or the form dropped; the
  cure applied only once a retry has completed.
- **Cluster check:** the tool itself against the state the task leaves, at both releases. Radosgw's own
  form is reproduced (above), and the registry entry says so.
- **s3-tests (PP-19):** none: no S3 request stops a gateway.
- **Exclusions and registry:** `docs/differences.md`, "rgw-go removes the instance a failed versioned
  write made"; the registry's "radosgw-admin bucket check unlinked --fix can remove a completed
  multipart object's data".
- **PR:** one. **Brief:** about 25 lines.

### Task WP-49: a PutObject's and a CopyObject's condition holds in its link

Proposed by WP-46, 2026-12-23.

- **Layer:** driver. **Cluster:** yes, both releases.
- **Files:** `linkVersion` (`internal/driver/put_versioned.go`), `prepareOLHAttempt`, `condEntry`,
  `checkOLHLink` (`internal/driver/olh_cond.go`), `setOLH` (`internal/driver/olh.go`); their specs;
  `docs/differences.md`.
- **Security boundary:** yes: the request path's conditional writes.
- **Why:** a conditional PutObject or CopyObject of a named version links it, checks it, and unlinks
  it when another writer voided the condition. Until then the version is current: a reader gets it, a
  listing shows it, and a gateway that stops there leaves it committed. The check also answers 412
  for some conditions that held. WP-46 gave a completion's link the compare that avoids all three.
- **Behaviour:**
  1. A conditional link of a named version lands only on the state its condition passed on. No
     reader sees a version that is then answered 412, and a stop leaves none.
  2. A refused link checks the condition again, and may succeed, as a completion's does.
  3. A refused version is removed with its own tails, as today.
  4. The null version's writes, and delete markers, keep their own checks. The task removes
     `checkOLHLink` only if nothing else uses it.
  5. No conditional write costs more operations than today; an unconditional one sends the same.
- **Specs:** on a cluster of each release, both ops, each step held by `internal/testutil/cephtap`: another write, a delete marker, a delete of the matched version
  and an overwrite of a matched null version before each op, with a reader after each; a stop before
  and after the link; the epoch raised by the removal of a delete marker; the OLH entry missing,
  cleared, and on a shard a reshard removed; the tails freed; the operations counted. Deliberate
  breaks: the compare dropped; the head's `olh.ver` unguarded; the tails kept.
- **s3-tests (PP-19):** none beyond the conditional write tests that run today: the race needs a write
  between a check and a link.
- **Exclusions and registry:** `docs/differences.md`, "A conditional write to a versioned bucket
  commits only if its condition held when it linked".
- **PR:** one. **Brief:** about 15 lines.

### Task WP-50: a retry finishes a refused completion's stopped removal

Proposed by WP-46, 2026-12-23. It is apart from WP-48: this upload still stands and its record names
the version, where WP-48's is gone. If WP-48's design ends up marking the record, the two become one.

- **Layer:** driver. **Cluster:** yes, both releases.
- **Files:** `removeRefused` (`internal/driver/put_versioned.go`), `replayRecorded`
  (`internal/driver/mp_complete.go`), `internal/driver/mp_cleanup.go`; their specs;
  `docs/differences.md`.
- **Security boundary:** yes: what a completion writes over.
- **Why:** a completion that stops while it removes its refused version leaves a record whose
  version's entry, or entry and head, are gone. An rgw-go retry answers 500 until the client aborts
  and sends every part again, though the parts are whole. The retry cannot tell this from a removal
  that queued the parts, so it is right to refuse today.
- **Behaviour:**
  1. Before it removes anything, the refused completion marks its record, in an op that compares the
     tag: the version is being removed and its parts are kept.
  2. An rgw-go retry that finds the mark finishes that removal, compared as `removeUnlinkedRecorded`
     compares it, takes the record back and completes the upload. It links no marked version. One
     whose link landed meanwhile is finished as it is today.
  3. A record without the mark, or a version another request removed, answers as today.
  4. A radosgw carrying ceph/ceph#72103 reads the marked record as it reads today's.
  5. An abort frees every part of a marked upload. A completion that is not refused sends no op more.
- **Specs:** on a cluster of each release: a stop at each write of the removal, made by
  `internal/testutil/cephtap`, then a retry with and without the condition, a real radosgw's retry, and an abort; two retries at once; a retry against the first
  completion still running; the version removed by its id before the mark. Deliberate breaks: the
  mark written after the entry's removal; the mark without its compare; the retry trusting a gone
  head without the mark; the retry queueing the tails.
- **s3-tests (PP-19):** none: no S3 request stops a gateway.
- **Exclusions and registry:** `docs/differences.md`, "rgw-go removes the instance a failed versioned
  write made".
- It follows WP-48's design. **PR:** one. **Brief:** about 15 lines.

### Task WP-52: a CRC32 or CRC32C upload's completion accepts the composite of its parts too

Proposed by WP-14, and added to phase 2 by the owner on 2026-12-23. WP-51 is numbered on another branch.

- **Layer:** driver; integration. **Cluster:** yes, the write-path gate.
- **Files:** `internal/driver/mp_cksum.go` (`combineChecksums`, `compareSupplied`) and its specs;
  `test/integration/phase2_writepath_test.go`; `docs/differences.md`; the registry entry's
  **rgw-go** line.
- **Security boundary:** yes: an untrusted value decides whether a completion passes.
- **Why:** Amazon S3 makes an upload created with CRC32 or CRC32C and no type COMPOSITE, and
  completes it with its composite. rgw-go, as a v20.2.4 radosgw, makes it FULL_OBJECT and answers
  the composite 400 BadDigest (registry, "radosgw refuses the composite of a CRC32 or CRC32C upload
  created without a checksum type", #79572, with Amazon's guide). WP-14 saw both gateways do so.
- **Decided:** the upload stays FULL_OBJECT, as today, and its completion takes either value. Both
  are computed from the same parts' CRCs, so either one checks them all. What is stored and served
  stays the full-object checksum, so nothing that works today changes. COMPOSITE by default, as on
  Amazon S3, was turned down for what it breaks:
  - A v20.2.4 radosgw's streamed CopyObject and its lifecycle transition keep the record on an
    object without parts, and that radosgw then serves the composite, bare, as FULL_OBJECT
    (registry, "radosgw carries a composite checksum to a copy without parts, which Tentacle
    reports as its FULL_OBJECT checksum"). botocore 1.45.7 asks for a GET's checksum by default and
    raises an error when the body does not match a value without a "-"
    ([httpchecksum.py:564-582](https://github.com/boto/botocore/blob/1.45.7/botocore/httpchecksum.py#L564-L582),
    [httpchecksum.py:311-319](https://github.com/boto/botocore/blob/1.45.7/botocore/httpchecksum.py#L311-L319)).
    So an AWS client's default upload through rgw-go, once a radosgw on the zone copied or
    transitioned it, would fail a whole GET though its data is intact. rgw-go's own copy and
    transition would drop the checksum, which today they keep.
  - The Go manager and lib-storage send a caller's value without a type. A caller that gives either
    a full-object CRC completes today, and would get 400.
  - botocore skips a value with a "-", so the check that its default makes of a whole GET today
    would be lost.
- **Who sends it,** read at these releases. "Bare" is the composite without its `-<parts>`:

  | Client | Creation, by default | Value on the completion, by default |
  |---|---|---|
  | AWS CLI 2.44.7; boto3's s3transfer 0.19.5 | CRC32, no type ([manager.py:519-524](https://github.com/aws/aws-cli/blob/2.44.7/awscli/s3transfer/manager.py#L519-L524), [manager.py:557-562](https://github.com/boto/s3transfer/blob/0.19.5/s3transfer/manager.py#L557-L562)) | none. A caller's value makes both requests FULL_OBJECT ([upload.py:674-682](https://github.com/aws/aws-cli/blob/2.44.7/awscli/s3transfer/upload.py#L674-L682), [upload.py:670-677](https://github.com/boto/s3transfer/blob/0.19.5/s3transfer/upload.py#L670-L677)) |
  | AWS SDK for Go v2, `manager` 1.23.42 and `transfermanager` 0.6.10 | CRC32, no type ([upload.go:834-855](https://github.com/aws/aws-sdk-go-v2/blob/release-2026-12-22/feature/s3/manager/upload.go#L834-L855), [options.go:108-120](https://github.com/aws/aws-sdk-go-v2/blob/release-2026-12-22/feature/s3/transfermanager/options.go#L108-L120)) | none. A caller's value is sent as it is, and `manager` documents it as the composite ([upload.go:195-200](https://github.com/aws/aws-sdk-go-v2/blob/release-2026-12-22/feature/s3/manager/upload.go#L195-L200), [upload.go:902-905](https://github.com/aws/aws-sdk-go-v2/blob/release-2026-12-22/feature/s3/manager/upload.go#L902-L905)) |
  | AWS SDK for JavaScript, lib-storage 3.1196.0 | CRC32, no type ([Upload.ts:261-269](https://github.com/aws/aws-sdk-js-v3/blob/v3.1196.0/lib/lib-storage/src/Upload.ts#L261-L269)) | none. A caller's value is sent as it is ([Upload.ts:442-449](https://github.com/aws/aws-sdk-js-v3/blob/v3.1196.0/lib/lib-storage/src/Upload.ts#L442-L449)) |
  | AWS SDK for Java 2.61.6, multipart client; aws-c-s3 v1.5.3 as that SDK and s3transfer set it up | CRC32, no type ([MultipartS3AsyncClient.java:80-86](https://github.com/aws/aws-sdk-java-v2/blob/2.61.6/services/s3/src/main/java/software/amazon/awssdk/services/s3/internal/multipart/MultipartS3AsyncClient.java#L80-L86), [s3_request_messages.c:347-366](https://github.com/awslabs/aws-c-s3/blob/v1.5.3/source/s3_request_messages.c#L347-L366)) | none. A caller's value makes both requests FULL_OBJECT ([SdkPojoConversionUtils.java:189-205](https://github.com/aws/aws-sdk-java-v2/blob/2.61.6/services/s3/src/main/java/software/amazon/awssdk/services/s3/internal/multipart/SdkPojoConversionUtils.java#L189-L205), [s3_request_messages.c:816-829](https://github.com/awslabs/aws-c-s3/blob/v1.5.3/source/s3_request_messages.c#L816-L829)) |
  | minio-go v7.4.1 | no algorithm. With `TrailingHeaders`, CRC32C and no type ([api-put-object.go:365-368](https://github.com/minio/minio-go/blob/v7.4.1/api-put-object.go#L365-L368), [checksum.go:625-643](https://github.com/minio/minio-go/blob/v7.4.1/checksum.go#L625-L643)) | with `TrailingHeaders`, always the composite, bare, typed COMPOSITE ([checksum.go:645-658](https://github.com/minio/minio-go/blob/v7.4.1/checksum.go#L645-L658)) |
  | mc RELEASE.2025-08-13T08-35-41Z, on minio-go v7.0.90 | no algorithm. With `--checksum CRC32` or `CRC32C`, that one and no type ([flags.go:135-160](https://github.com/minio/mc/blob/RELEASE.2025-08-13T08-35-41Z/cmd/flags.go#L135-L160)) | with the flag, always the composite, bare, untyped ([checksum.go:442-450](https://github.com/minio/minio-go/blob/v7.0.90/checksum.go#L442-L450)) |
  | rclone v1.76.1; restic v0.20.0, on minio-go v7.4.1 | no algorithm ([s3.go:1581-1584](https://github.com/rclone/rclone/blob/v1.76.1/backend/s3/s3.go#L1581-L1584), [s3.go:69-87](https://github.com/restic/restic/blob/v0.20.0/internal/backend/s3/s3.go#L69-L87)) | none |

  So minio-go with `TrailingHeaders`, `mc --checksum` and a caller that computes the composite fail
  today. No AWS client fails by its defaults, and this task changes nothing for one.
- **Behaviour:**
  1. On Tentacle, the completion of a CRC32 or CRC32C upload whose creation named no checksum type takes
     a value that is the full-object CRC, or the composite of its parts, with its `-<parts>` or bare. The composite is
     the CRC of the parts' stored CRCs, big-endian, concatenated in number order. Any other value,
     a composite with another count and the full-object CRC with a count included, is 400
     BadDigest, as is a value of another algorithm.
  2. Whichever value is sent, the object stores the full-object CRC under the flags it has today,
     and the completion's answer and every read show it as FULL_OBJECT.
  3. An upload whose creation named FULL_OBJECT takes the full-object CRC alone, as on Amazon S3. The
     stored flags are the same for both, but both gateways keep the creation's `x-amz-checksum-type`
     header as an attr of the upload (v20.2.4 blocklists it nowhere,
     [rgw_op.h:2344-2357](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_op.h#L2344-L2357)), so the
     composite is taken only where the upload has no such attr. An upload that a radosgw or an earlier
     rgw-go created is completed by the same rule, which the cluster check shows.
  4. A COMPOSITE upload takes only its composite, and a CRC64NVME one, which has no composite, only
     its full-object CRC. SHA1 and SHA256, which have no full-object form, stay as they are.
  5. A completion's `x-amz-checksum-type` stays unread, as on a radosgw. minio-go v7.4.1 types its
     composite COMPOSITE, and refusing that against a FULL_OBJECT upload would refuse the client
     this task is for.
  6. Squid is as it is: a creation's algorithm is ignored (D22), and a completion compares nothing.
- **What stays different:** a read, ListParts and the creation's answer say FULL_OBJECT where
  Amazon S3 says COMPOSITE, and a read shows the full-object CRC where Amazon S3 shows the
  composite. A v20.2.4 radosgw's reads do the same, and one that completes an upload rgw-go created
  still answers its composite 400 BadDigest.
- **Specs:** on a cluster (nothing is added to memstore, by the owner's rule), a table over CRC32 and CRC32C: the full-object CRC, the composite with
  its count, bare and absent, another count, the full-object CRC with a count, the other
  algorithm's composite and the empty value, over one part, over two and over parts numbered with a
  gap. Each accepted row checks that the stored record and the answer are the full-object CRC. A
  COMPOSITE upload refuses the full-object CRC, and a CRC64NVME upload a CRC of its parts' CRCs.
  An upload that named FULL_OBJECT refuses the composite, both forms.
  Expected composites are WP-14's, computed without rgw-go (`internal/cksum/golden_test.go`).
  Deliberate breaks: the composite stored; its count not compared; the composite taken over the
  parts' stored records rather than their CRCs; the full-object CRC taken for a COMPOSITE upload;
  the composite taken for CRC64NVME.
- **Cluster check:** the write-path gate gains an upload created without a type, for CRC32 and
  CRC32C, on each gateway. rgw-go completes it with the composite, both forms, and both gateways
  read it back FULL_OBJECT with the same CRC. radosgw's completion with the composite is held to
  its 400, so a radosgw that starts to take it fails the gate, which is the signal to look at the
  difference again. An upload a radosgw created with FULL_OBJECT named carries the attr.
- **s3-tests (PP-19):** a test, merged into `jhoblitt/ceph`'s `rgw-go-s3tests`, that creates with
  CRC32 and with CRC32C and no type, completes with the composite and reads the body back,
  asserting no checksum type, with the pin's move and a known-differences line on Tentacle, whose
  radosgw answers 400. On Squid neither gateway compares the value.
- **Exclusions and registry:** `docs/differences.md`: a new entry that says a completion takes
  either value where no type was named, and that a read's type and value still differ from Amazon
  S3's; and "CompleteMultipartUpload combines the parts it completes and compares the whole
  supplied checksum", which says what a value is compared with. The registry entry's **rgw-go**
  line becomes "differs". Announce the difference to the rgw-rs session.
- **PR:** one. **Brief:** about 30 lines.

### Task WP-53: a part refused under a prefix it had before can be sent again

Found on 2026-12-23 by WP-42, on the emulator and then on running radosgws v19.2.7 and v20.2.4, with both
gateways' UploadPart. Known upstream as [#80923](https://tracker.ceph.com/issues/80923), whose fix,
[ceph/ceph#72116](https://github.com/ceph/ceph/pull/72116), is open on 2026-12-25. If it has merged when this starts, the
whole of it is implemented on both releases.

- **Layer:** driver, and the op seam if the design needs it; integration. **Cluster:** yes.
- **Files:** `streamPart`, `putPart` (`internal/driver/mp_part.go`), `GetUpload`
  (`internal/driver/mp_upload.go`), `internal/op/multipart.go`;
  `test/integration/multipart_resent_test.go`; `docs/differences.md`; the registry entry's
  **rgw-go** line.
- **Security boundary:** yes: the write path of an untrusted request. No data is at risk.
- **Why,** mechanism only:
  - A part's first upload takes the upload's own prefix, and a later one a random prefix, which a
    gateway picks only when the head under the upload's own prefix exists.
  - A radosgw's completion that refuses a later part has queued the part's earlier uploads by then
    (registry, "radosgw's refused completion leaves a part that can never be sent again"). Once the
    GC has run, that head is gone. The next UploadPart of the number, through either gateway, takes
    the upload's own prefix again, writes the whole part, and is refused by the class at its
    registration: the prefix is in the part's history. The client gets 409 BucketAlreadyExists, and
    so does every retry, until it aborts the upload and sends every part again.
  - rgw-go's own completion queues nothing before its head write, so a zone without a radosgw does
    not get there.
- **Decided:** the prefix is chosen before the first byte is written, from the part's record. To
  choose another one when the class answers EEXIST is too late: that answer comes once the body has
  been read, and a request's body cannot be read twice.
- **Behaviour:**
  1. An UploadPart or an UploadPartCopy of a number the upload has a record of writes under a fresh
     random prefix from its first byte, whatever became of the part's earlier heads. It is
     registered and answers 200, after a radosgw's refused completion and a GC pass too.
  2. A number the upload has no record of takes the upload's own prefix, as today, and a random one
     when that head exists, as an UploadPart that stopped before its registration leaves it.
  3. No request costs a RADOS operation more. An UploadPart reads the meta object before the body, and
     the part's record comes with that read. A part sent again costs one fewer, the exclusive create
     that found the head, and sends its first chunk once.
  4. A part the class refuses all the same, its record having changed since that read, answers as
     today, and the next one succeeds.
  5. The stored formats stay as they are, and a radosgw lists, completes and aborts the upload.
- **Specs:** on a cluster, on both releases, with a real radosgw's refused completion and
  `radosgw-admin gc process --include-all`, as WP-42's specs reach that state: the part sent again
  by each request, with each gateway as the sender of the earlier uploads; the upload then
  completed, by each gateway, and aborted, with nothing left in the pool and the object read back
  whole; a part first sent, a part sent again without a GC pass, and a part whose first UploadPart
  stopped before it registered; a part whose current head is gone, as a radosgw's abort leaves it that
  queued the parts and stopped before it removed the upload, sent again after a GC pass; the
  operations of a part sent once and sent again counted. A radosgw's own UploadPart is held to its
  409, so a radosgw that carries #72116 fails the spec, which is the signal to update the registry.
  Deliberate breaks: the record not read; a past prefix alone looked for, and not the current one; the
  random prefix taken for every part.
- **s3-tests (PP-19):** none: the test must wait for a GC pass, which by default frees nothing for
  two hours. Upstream's, `test_multipart_upload_part_after_refused_complete` in
  [ceph/s3-tests#763](https://github.com/ceph/s3-tests/pull/763), needs a gateway with short GC timers.
- **Exclusions and registry:** `docs/differences.md`: a part sent again after such a completion is
  stored where radosgw answers 409. The registry entry's **rgw-go** line becomes "differs".
- WP-42's cleanup frees the prefixes this task no longer reuses, and this task extends its cluster specs. **PR:** one.
  **Brief:** about 15 lines.

### Task WP-54: a completed object names every part it was completed with

Numbered on 2026-12-23 from WP-42's review. WP-51 is numbered on another branch.

- **Layer:** meta, driver; integration. **Cluster:** yes, both releases.
- **Files:** `Manifest.Append` (`internal/meta/manifest_multipart.go`) and, beside it, the corrected
  view of a stored manifest; `decodeState` (`internal/driver/stat.go`); `sameCompletion`
  (`internal/driver/mp_complete.go`); `namesData` (`internal/driver/headwrite.go`);
  `internal/driver/mp_cleanup.go` as far as behaviour 5 needs; their specs; `test/integration/`; the
  s3-tests pin; `docs/differences.md`; `docs/ceph-upstream-bugs.md`.
- **Security boundary:** yes: what a completion acknowledges, and which objects a delete frees.
- **Why:** CompleteMultipartUpload answers 200 for an object that cannot be read. rgw-go mirrors
  radosgw here (registry, "radosgw's CompleteMultipartUpload loses a part after a gap in the part
  numbers when the first part was sent again").
  - **The names.** The first upload of any part is written under the upload's own prefix,
    `<key>.<upload id>`. A part whose first object is already there, as after a client's retry, is
    written under a random prefix of its own. The object's prefix is its lowest part's, and a part
    under another prefix needs that prefix as its rule's override.
  - **The fault.** A part that has the size, the stripe size and the prefix of the part before it,
    but not the next number, starts a rule without an override
    ([rgw_obj_manifest.cc:106-114](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/driver/rados/rgw_obj_manifest.cc#L106-L114),
    [rgw_obj_manifest.cc:106-114](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/driver/rados/rgw_obj_manifest.cc#L106-L114)).
    That is wrong when the prefix both share is itself an override.
  - **The trigger, run on the emulator at both releases:** parts of 5 MiB, part 1 sent twice, then
    parts 2 and 4 once. The object names part 4 under part 1's random prefix, where nothing is
    stored. The completion answers 200, and a GET breaks off at part 4.
- **Which uploads lose a part.** All of these must hold: the lowest part's current upload is not its
  first; two parts that follow each other in the list were each sent once; their numbers leave a
  gap; their stored sizes and their stripe sizes are equal; and the first of the two is itself named
  right. The second is then lost. R marks a part sent again; parts are of 5 MiB unless it says
  otherwise.

  | Parts | Lost |
  |---|---|
  | 1R, 2, 4 | 4 |
  | 1R, 2, 3, 5 | 5 |
  | 3R, 5, 9 | 9: the lowest part need not be 1 |
  | 1R, 2, 4, 5 | 4 alone |
  | 1R, 2, 4, 6, 8 | 4 and 8: of a run of gaps, every second part |
  | 1R, 2, 3: no gap | none |
  | 1R, 3 | none: the prefixes differ |
  | 1R, 2R, 4 and 1R, 2, 4R: a part beside the gap was sent again too | none |
  | 1, 2, 4 and 1, 2R, 4: the lowest part was sent once | none |
  | 1R, 2, 4 with part 4 of 6 MiB, of 3 MiB or empty | none: the sizes differ |
  | 1R empty, 2, 4: only with `rgw_multipart_min_part_size` 0 | 4 |
  | 1R, 2, 3 empty, 5: only with `rgw_multipart_min_part_size` 0 | none |

  An empty part has no byte to lose. The size is the stored one, so parts that compress to different
  sizes are safe, and parts of different sizes that compress to one are not. The rule was checked on
  `Append` itself over all 230,800 uploads of up to four parts, sent once or again, of 0, 5, 6 or
  8 MiB, numbered in steps of up to 3: 6,768 lose a part, each by this rule.
- **Decision, a new object.** The rule that starts after a gap gets the part's prefix as its
  override whenever that is not the object's prefix, as the rule after a change of size does already
  ([rgw_obj_manifest.cc:85-104](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/driver/rados/rgw_obj_manifest.cc#L85-L104),
  [rgw_obj_manifest.cc:85-104](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/driver/rados/rgw_obj_manifest.cc#L85-L104)).
  Every radosgw at v19.2.7 and v20.2.4 reads that form right:
  - Its iterator, which every reader of the data and the GC chain use, takes the override of the
    rule it stands on, whatever the rules beside it hold
    ([rgw_obj_manifest.cc:64-89](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_obj_manifest.cc#L64-L89),
    [rgw_obj_manifest.cc:64-89](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_obj_manifest.cc#L64-L89);
    [rgw_obj_manifest.cc:130-173](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_obj_manifest.cc#L130-L173),
    [rgw_obj_manifest.cc:130-173](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_obj_manifest.cc#L130-L173);
    [rgw_obj_manifest.cc:209-245](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_obj_manifest.cc#L209-L245),
    [rgw_obj_manifest.cc:209-245](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_obj_manifest.cc#L209-L245)).
  - It is a form radosgw writes itself: for 1R, 2, 4 with parts 2 and 4 of different sizes, its own
    `append` writes two rules in a row with the same override and a gap between them.
  - That is read from the source. The cluster specs below are what shows it.

  Turned down:
  - Refusing the completion: Amazon S3 allows gaps in an upload without checksums
    ([mpuoverview.html](https://docs.aws.amazon.com/AmazonS3/latest/userguide/mpuoverview.html), read on
    2026-12-23), and the parts are whole.
  - One rule across the gap: a rule counts its parts up by one, so it cannot skip a number.
  - The upload's own prefix as the object's, with the override on part 1: it changes the manifest of
    every upload whose first part was sent again, which radosgw writes right today.
  - An explicit manifest, radosgw's older form: it holds no part numbers, so `partNumber` reads and
    GetObjectAttributes lose the parts.
  - Writing the part again under the name the object gives: it doubles the I/O, for a name that is
    wrong.
- **Decision, an object already stored.** rgw-go reads it whole. The part's data is there, and the
  manifest alone says where, with no extra operation:
  - A random prefix belongs to one upload of one part, so when the object's prefix is random, only
    the lowest part can be under it. Any later rule without an override is misnamed.
  - The misnamed part shares the prefix of the rule before it, which is that rule's override. That
    is the only way `append` makes such a rule, in every release since v0.81, the first with
    overrides. Before v9.0.1 it did so without a gap too
    ([#11622](https://tracker.ceph.com/issues/11622)), and the same rule reads those objects.
  - The two kinds of prefix tell themselves apart. After its last dot, an upload id starts with
    `2~`, or `2/` in the oldest, and the random part holds neither character
    ([rgw_multi.h:15-16](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_multi.h#L15-L16),
    [rgw_multi.h:15-16](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_multi.h#L15-L16);
    [random_string.cc:45-51](https://github.com/ceph/ceph/blob/v19.2.7/src/common/random_string.cc#L45-L51),
    [random_string.cc:45-51](https://github.com/ceph/ceph/blob/v20.2.4/src/common/random_string.cc#L45-L51)).
  - The names matter: 1, 2R, 4 has the same rules and is right. A manifest that fits neither kind is
    left as it is stored.

  | On such an object | radosgw, by its source, and rgw-go today | rgw-go after this task |
  |---|---|---|
  | read | breaks off at the lost part | whole |
  | copy that shares the tails | fails: a reference on an object that does not exist | the copy names every part, for a radosgw too |
  | copy onto itself | succeeds and stores the wrong manifest again | stores the right one, which repairs the object for a radosgw |
  | copy that streams, lifecycle transition | fails at the lost part | whole, stored anew |
  | delete, overwrite, expiration | queues names that do not exist; the part's stripes stay, listed and counted nowhere | frees them |

  Turned down: leaving it unreadable, when the gateway can tell where the data is; asking RADOS
  which name exists, which costs every such read, copy and delete operations; storing the correction
  from a read, which must not write. A radosgw still cannot read the object until rgw-go copies it.
- **Behaviour:**
  1. After a 200, the object's manifest names each part's own objects, in order, whatever was sent
     again, skipped, empty or of another size.
  2. Where radosgw's `append` names every part right, the stored manifest stays byte for byte
     radosgw's. The one exception is an empty part after a gap, where the rule's override changes
     and no byte moves.
  3. An object stored with the wrong manifest, by a radosgw or an earlier rgw-go, is read whole, and
     the table's last column holds.
  4. Where the lost part's stripes are gone, as after an orphan clean-up, a read fails as today.
  5. A completion, a retry or an abort that meets such an object knows the misnamed part as one the
     object names, and keeps it. WP-42 matches the parts an object names by prefix and number, so it
     has to handle a misnamed part by itself; once the view is corrected that handling goes.
  6. No request costs an operation more.
- **Seams:**
  1. The correction is a pure function of a manifest, in `internal/meta`. The codec does not apply
     it: what decodes must encode back to the same bytes.
  2. It is applied where a head's attrs become its state, so every op sees one view. An op that
     corrected its own copy of the manifest could free what another op still reads.
  3. The stored attr stays as read, since a head write's compare is made against it. A head written
     from a state encodes the corrected manifest, never the raw attr.
  4. Whether two manifests are the same object is decided by the parts they name, not by their rules
     or their bytes. A radosgw's completion of 1R, 2, 4, 5 stores four rules where rgw-go's now
     stores three. With `sameCompletion` left as it is, rgw-go would refuse to finish that upload.
     With `namesData` left as it is, a completion that lost its race to that head would write over
     it and queue the parts its own head names.
- **Specs** in `internal/meta`, which need no store: the table above, by name; every upload of up to
  four parts, whose object must name the parts' own stripes in order; the manifest radosgw stores
  for each, corrected; and every right one, among them 1, 2R, 4, an appended object's, an explicit
  one and one that is not a multipart object's, returned unchanged.
- **Specs on a cluster,** both releases, in `test/integration/`. Nothing is added to the emulator,
  which T-12 removes:
  1. rgw-go completes 1R, 2, 4 and 1R, 2, 4, 5, 7. rgw-go and radosgw each read the object whole, by
     a range across each edge of each part, and by part number, and radosgw's `bucket radoslist`
     names every object stored for it.
  2. The parts of one upload are sent through both gateways in turn, each sending part 1 once.
  3. A radosgw completes the same uploads. Its own GET fails, which moves the registry entry from
     "by source" to reproduced; if it does not fail, the task stops and the entry is wrong. rgw-go
     reads the object whole.
  4. rgw-go copies the object of 3 to another key and onto itself, and a radosgw reads both.
  5. rgw-go deletes and overwrites the object of 3, and a radosgw the object of 1. After the GC,
     nothing of the upload is left in the pool.
  6. rgw-go's retry and abort of a completion of each gateway that stopped before the meta object
     went, then the GC and a read. T-12's plan says how a spec stops a gateway; only this one waits
     for it.
- **Deliberate breaks:** the override left out after a gap, and given to a part under the object's
  own prefix too; the correction made whatever the object's prefix, and left out of the delete; the
  two manifests compared by rules, and by bytes.
- **s3-tests (PP-19):** a test merged into `jhoblitt/ceph`'s `rgw-go-s3tests`: part 1 sent twice,
  parts 2, 4, 5 and 7 of the same size, a completion, and the body read back whole and by ranges;
  and the same upload with no part sent again. `test_multipart_upload_resend_part` sends the first
  part again without a gap, so it does not meet the fault. The client sends no checksum, since
  Amazon S3 takes a gap only for an upload without one (the page above). The task moves the pin,
  with a known-differences line on each release, whose radosgw should answer 200 and fail the read.
- **Exclusions and registry:** `docs/differences.md`, two entries: a completed object names a part
  after a gap under its own prefix; and an object whose manifest misnames a part is read, copied and
  deleted whole, `?layout` showing the corrected names. rgw-rs gets both. The registry entry's
  **rgw-go** line becomes "differs", and it gains what the cluster showed.
- **PR:** one. **Brief:** about 35 lines.

### Task WP-55: a checksum trailer whose line ends in LF CRLF, as minio-go sends it, is read

Numbered on 2026-12-23 from WP-52's run of minio-go.

- **Layer:** auth. **Cluster:** yes, both releases.
- **Files:** `chunkedReader.trailers` (`internal/auth/chunked.go`) and its specs
  (`internal/auth/trailer_test.go`); `test/integration/`; the s3-tests pin; `docs/differences.md`;
  `docs/ceph-upstream-bugs.md`.
- **Security boundary:** yes: the frontend's parser of the body. It decides which bytes a trailer
  signature covers and which value a checksum is compared with.
- **Why:** minio-go v7.4.1 ends a trailer's line in `\n\r\n`
  ([request-signature-streaming.go:260-281](https://github.com/minio/minio-go/blob/v7.4.1/pkg/signer/request-signature-streaming.go#L260-L281),
  [request-signature-streaming-unsigned-trailer.go:112-120](https://github.com/minio/minio-go/blob/v7.4.1/pkg/signer/request-signature-streaming-unsigned-trailer.go#L112-L120)).
  rgw-go and radosgw read a trailer's value up to the CRLF, so the value is the checksum and a line
  feed (registry, "radosgw reads the line feed minio-go writes before a trailer's CRLF as part of
  its value"), and rgw-go stores no such upload. minio-go sends a trailer when `TrailingHeaders` is
  set, for the parts of an upload it can read at any offset, as a file's
  ([api-put-object-streaming.go:49-51](https://github.com/minio/minio-go/blob/v7.4.1/api-put-object-streaming.go#L49-L51),
  [api-put-object-streaming.go:189-209](https://github.com/minio/minio-go/blob/v7.4.1/api-put-object-streaming.go#L189-L209)),
  and for a PutObject whose caller names a checksum
  ([api-put-object-streaming.go:756-757](https://github.com/minio/minio-go/blob/v7.4.1/api-put-object-streaming.go#L756-L757)).
  From any other reader it sends a part's checksum as a header
  ([api-put-object-streaming.go:368-378](https://github.com/minio/minio-go/blob/v7.4.1/api-put-object-streaming.go#L368-L378)).
- **What the client sees today,** for a PutObject and for each part, from rgw-go on both releases:
  400 BadDigest in the form minio-go uses over HTTPS, `STREAMING-UNSIGNED-PAYLOAD-TRAILER`, and 403
  SignatureDoesNotMatch in the one it uses over HTTP, `STREAMING-AWS4-HMAC-SHA256-PAYLOAD-TRAILER`.
  A v20.2.4 radosgw answers the same. A v19.2.7 one compares no trailing checksum and stores the
  first, so on Squid a client that works over HTTPS today fails when rgw-go takes over.
- **The right reading,** settled from the sources on 2026-12-23:
  - **The signature covers one LF, on either wire form.** The string to sign holds the hash of
    `name:value\n`. The signature of Amazon's worked example, as minio-go's test copies it from
    Amazon's page
    ([request-signature-streaming_test.go:94-107](https://github.com/minio/minio-go/blob/v7.4.1/pkg/signer/request-signature-streaming_test.go#L94-L107)),
    comes out of `x-amz-checksum-crc32c:wdBDMA==\n`, and not of that line with no LF, with CRLF or
    with two LFs. minio-go signs those bytes and then sends them. rgw-go adds an LF of its own to
    a value that already ends in one, so it signs two, and that is the 403.
  - **Amazon's own clients send no LF.** The same example is `x-amz-checksum-crc32c:wdBDMA==\r\n` on
    the wire in the tests of Amazon's Java SDK
    ([ChunkedEncodedInputStreamTest.java:271-274](https://github.com/aws/aws-sdk-java-v2/blob/2.41.0/core/http-auth-aws/src/test/java/software/amazon/awssdk/http/auth/aws/internal/signer/chunkedencoding/ChunkedEncodedInputStreamTest.java#L271-L274))
    and of its C signer
    ([test_chunked_signing.c:1120-1121](https://github.com/awslabs/aws-c-auth/blob/v0.9.1/tests/test_chunked_signing.c#L1120-L1121)).
    botocore
    ([httpchecksum.py:222-225](https://github.com/boto/botocore/blob/1.40.0/botocore/httpchecksum.py#L222-L225))
    and the Go SDK
    ([aws_chunked_encoding.go:70-78](https://github.com/aws/aws-sdk-go-v2/blob/release-2026-12-22/service/internal/checksum/aws_chunked_encoding.go#L70-L78))
    end the line the same way.
  - **Other servers take both.** MinIO's drops the LF, and for a signed trailer adds one before it
    hashes when the client sent none: "Not all clients send that"
    ([streaming-v4-unsigned.go:209-233](https://github.com/minio/minio/blob/RELEASE.2025-09-07T16-13-09Z/cmd/streaming-v4-unsigned.go#L209-L233),
    [streaming-signature-v4.go:517-525](https://github.com/minio/minio/blob/RELEASE.2025-09-07T16-13-09Z/cmd/streaming-signature-v4.go#L517-L525)).
    Garage reads an optional LF there, which "depends on clients"
    ([streaming.rs:282-286](https://github.com/deuxfleurs-org/garage/blob/v2.1.0/src/api/common/signature/streaming.rs#L282-L286)),
    and SeaweedFS trims it, for unsigned trailers alone
    ([chunked_reader_v4.go:512-534](https://github.com/seaweedfs/seaweedfs/blob/4.00/weed/s3api/chunked_reader_v4.go#L512-L534)).
    versitygw trims it from an unsigned trailer
    ([unsigned-chunk-reader.go:200-202](https://github.com/versity/versitygw/blob/v1.0.18/s3api/utils/unsigned-chunk-reader.go#L200-L202))
    and keeps it in a signed one's value
    ([signed-chunk-reader.go:416-417](https://github.com/versity/versitygw/blob/v1.0.18/s3api/utils/signed-chunk-reader.go#L416-L417)).
  - **Not settled:** what Amazon's page
    ([sigv4-streaming-trailers.html](https://docs.aws.amazon.com/AmazonS3/latest/API/sigv4-streaming-trailers.html))
    gives as the grammar of the line, which could not be opened from the session that wrote this
    task, and whether Amazon S3 takes minio-go's form. Read the page before the differences entry
    is written: if its grammar has the LF, the client is right and both gateways are wrong, and if
    not, rgw-go takes the form for the client's sake. The behaviour is the same either way.
- **Decision:** one LF right before a trailer line's CRLF ends the line with it and is no part of the
  value. The bytes signed are the same for both forms, so the change takes a second spelling of a
  line the client signed, and no value it did not sign.
- **Behaviour:**
  1. A listed trailer's line that ends in `\n\r\n` has the value it has when it ends in `\r\n`, for
     both payload forms. A right checksum is stored, a wrong one is 400 BadDigest.
  2. The trailer signature is computed over `name:value\n`, one LF, for both forms. A wrong
     signature is 403 on both.
  3. A line that ends in `\r\n` is read as today, bytes and answers.
- **What stays refused,** each with the answer it has today:
  - two LFs before the CRLF, or an LF then a blank;
  - an LF anywhere else in a value, which stays part of it. A forged line in a log is what a trailer
    with one can write on a radosgw (registry, "radosgw adds any header an aws-chunked trailer names
    to the request after its body"), and rgw-go must not begin to read one;
  - a line that ends in an LF with no CR. minio-go would write two trailers that way, but it sends
    only the one it computes
    ([api.go:728-738](https://github.com/minio/minio-go/blob/v7.4.1/api.go#L728-L738),
    [api-put-object-streaming.go:189-196](https://github.com/minio/minio-go/blob/v7.4.1/api-put-object-streaming.go#L189-L196));
  - an LF before the CRLF of the `x-amz-trailer-signature` line, of the final chunk's line and of a
    data chunk's: no client writes one.
- **What is refused otherwise than today:** a line with the LF whose signature covers it too,
  `name:value\n\n`. rgw-go verifies that signature today and then answers the value 400. It becomes
  403.
- **Specs,** in `internal/auth`, which need no store: a table over both payload forms of the line's
  ends above, each with the value kept and the verdict; Amazon's example with its published
  signature, sent both ways; the section bound with the LF counted; a repeated line, the first with
  the LF and the second without. The section's bytes are minio-go's own, captured by WP-52's run;
  the module is not added to `go.mod`.
- **Cluster check:** the write-path gate sends a PutObject and an UploadPart in both forms with the
  LF, right and wrong values. rgw-go stores the right ones, and a radosgw reads them back with
  their checksum on Tentacle. radosgw's own answers are held, so a radosgw that takes the LF fails
  the gate: 403 for the signed form on both releases, and for the unsigned one 400 on Tentacle and
  200 on Squid.
- **Deliberate breaks:** every trailing LF trimmed; all white space trimmed; the LF dropped from the
  value and still hashed; the LF dropped from the hash and kept in the value; the section split on
  LF; the signature line trimmed too.
- **s3-tests (PP-19):** two tests in `test_headers.py`, merged into `jhoblitt/ceph`'s
  `rgw-go-s3tests`, one for each payload form: a PutObject whose trailer line ends in `\n\r\n`, with
  the right checksum taken and a wrong one refused. The task moves the pin. Each needs a
  known-differences line on both releases: a Squid radosgw refuses the signed form and, comparing
  nothing, stores the unsigned one's wrong value.
- **Exclusions and registry:** `docs/differences.md`, "aws-chunked trailer sections are read line by
  line", gains the case; the registry entry's **rgw-go** line becomes "differs". Announce the
  difference to the rgw-rs session.
- minio-go's streamed uploads complete on Tentacle since WP-52; with this task those that send
  trailers do too. **PR:** one. **Brief:** about 25 lines.

### Task WP-57: a completion yields to a radosgw's completion of the same upload

Found by T-12's upload specs on real clusters on 2026-12-24, and numbered here (PP-12).

- **Layer:** driver, and meta for the manifest. **Cluster:** yes, both releases.
- **Files:** `internal/driver/headwrite.go` (`namesData`), `internal/meta/manifest_multipart.go`
  (`Append`), their specs; `docs/differences.md`.
- **Security boundary:** yes, the request path: it decides whether stored data is replaced and removed.
  Adversarial review applies (PP-14).
- **Why:** an acknowledged object is lost on a mixed fleet.
  - A completion on rgw-go stalls until its lock lapses, on a host whose clock stood still too, so the
    check before its head write finds nothing due. A radosgw completes the same upload meanwhile and
    answers 200.
  - rgw-go then reads that head. `completedUpload` is there to know it as the same upload's and to
    yield, and it compares the stored manifest with rgw-go's own byte for byte. A radosgw's differs in
    the head's placement rule: the first part's manifest is copied into the object's
    ([rgw_sal_rados.cc:3526](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/driver/rados/rgw_sal_rados.cc#L3526),
    [rgw_sal_rados.cc:4370](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/driver/rados/rgw_sal_rados.cc#L4370)), and the copy leaves
    the rule out
    ([rgw_obj_manifest.h:229-243](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/driver/rados/rgw_obj_manifest.h#L229-L243),
    [rgw_obj_manifest.h:229-243](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/driver/rados/rgw_obj_manifest.h#L229-L243)).
  - So rgw-go writes its head over the radosgw's, finds the upload gone, and removes the head.
- **Reproduced** on clusters of both releases: 11 of the 15 specs of "leaves what a radosgw completed the
  same parts into", every kind of write but a named version. With the rule left out of the compare, in a
  trial copy, all 15 pass on both. The in-memory stand-in hid it, since its radosgw was rgw-go.
- **Behaviour,** on both releases:
  1. A completion that finds a head another completion of its upload wrote, by a radosgw or an rgw-go,
     leaves it, as it does an rgw-go's today: the object stays whole, and nothing of it goes to the GC.
  2. What tells such a head is the data its manifest names. The head's placement rule names none of a
     multipart object's, and does not count. Every other field does.
  3. The manifest rgw-go stores for a completed upload has the bytes a radosgw of the release stores.
     Objects stored before keep theirs and are read as today, by both gateways.
- **Rejected:** the bytes alone (3 without 2). A head an earlier rgw-go stored would then be the one not
  known, while a fleet is upgraded.
- **To settle by the task:** whether the manifests of rgw-go's other writers, a PUT, a copy, a transition
  and a part, have radosgw's bytes, each compared with a real radosgw's. A difference that is a defect of
  its own is numbered.
- **Specs:** T-12's converted `mp_complete_stalled_test.go`, whose radosgw is real; heads as rgw-go stored
  them before; another upload's head, and one that differs in each other field, still told apart; the
  stored bytes against a radosgw's, for one part and several, with and without a storage class.
  Deliberate breaks: the rule compared again; the rule stored again; the prefix, the size or the rules
  left out of the compare.
- **s3-tests (PP-19):** none: the race needs a gateway stopped halfway.
- **Exclusions and registry:** `docs/differences.md` drops the gap it names under "CompleteMultipartUpload
  renews its lock before the head write".
- V48 frees a losing completion's parts unless this check knows the head. **PR:** one. **Brief:** about
  40 lines.

### Task WP-59: two completions of one upload leave no two versions over its parts

Found by WP-57's review on 2026-12-24, and numbered here before WP-57 merges (PP-12).

- **Layer:** driver. **Cluster:** yes, both releases.
- **Files:** `completeLocked`, `retireUpload` (`internal/driver/mp_complete.go`), `readKeyVersions`
  (`internal/driver/mp_cleanup.go`), and the removal of a completion's own version
  (`internal/driver/mp_hold.go`); specs beside WP-57's; `docs/differences.md`;
  `docs/ceph-upstream-bugs.md`.
- **Security boundary:** yes, the request path: it decides whether stored data is removed. Adversarial
  review applies (PP-14).
- **Trigger:** a bucket with versioning enabled, a radosgw and an rgw-go, and one upload completed
  twice because the first completion stalled past its lock's term. A client's retry after a timeout is
  enough.
  - Order A: the radosgw stalls before its head write, and rgw-go completes.
  - Order B: rgw-go stalls after its link, before it removes the meta object, and the radosgw completes.
- **What is lost,** run on both releases, in both orders. Both gateways answer 200, each with a version
  id of its own.
  - With a part sent again in between, the first version loses its data at the next GC, with nothing
    deleted.
  - With a part added, or the same parts, both read whole until one is deleted. The GC then takes the
    other's data.
- **Cause:**
  - Each completion writes a head under a new instance, so neither meets the other's, and WP-57's check
    at the head write has nothing to compare.
  - In order A `uploadVersion` reads the versions' heads before the radosgw's lands. It does not look at
    the write that the radosgw has prepared in the index.
  - In order B the removal of the meta object finds it gone, which `retireUpload` takes for the end of
    its own work.
- **radosgw's behaviour:** two radosgws lose the same, on both releases, with no rgw-go. It is Ceph's
  defect (registry, "radosgw completes one upload into two versions once the first completion's lock
  lapses", tracker #81092). rgw-go cannot stop a radosgw's second completion. It can keep its own from
  being the second, or from staying the first.
- **Decision:**
  1. A completion that is not the first to lock its upload, and finds no version of it, also reads what
     is being written to the key, as an abort does (`readKeyVersions`), before it writes anything.
     - A version's write whose op is younger than the shard's tag timeout may be the other completion:
       rgw-go answers 500 InternalError, "This multipart completion is already in progress", and leaves
       the upload whole.
     - It ends an older one, as an abort does (`endDeadWrites`). The radosgw's link then finds no entry,
       and it answers an error for a version nobody lists. The tag timeout, two minutes by default, is
       shorter than the lock's term, so after a real lapse this is the usual case.
     - A head that landed meanwhile is judged as `uploadVersion`'s is.
  2. A completion that finds its meta object gone when it comes to remove it reads the key's other
     versions. If one names an object of its upload, it removes its own version, frees no object with
     it, and answers the same 500. If none does, an rgw-go finished it or an abort kept it, and it
     answers 200 as today.
  3. A completion that is not the first frees a part's earlier upload only where no version names it and
     no write underway may. Where that cannot be told it leaks them, and logs it.
- **Tried:** the first half of 1 in a throwaway copy, against real radosgws of both releases, order A,
  with the three changes of the parts. With a young op the radosgw's version stays whole after the GC and
  rgw-go answers 500. With an old one the radosgw answers 404, rgw-go's version is the only one listed,
  and it stays whole. Half 2 is not tried.
- **Rejected:** a reference for each version on every part's objects. It costs an operation for each
  object, and rgw-go would need the tag of a head that has not landed.
- **As built,** after four reviews, with the behaviour in `docs/differences.md`:
  - Every completion takes those references after all, but a first one that removed the upload under a
    lock that never lapsed. Nothing else keeps a version whole whoever ends the upload.
  - Half 3 is dropped. A client could leave uploads of a part stored that way, at will, and no quota
    counts them. Where a write underway may name one, the completion is refused, as in 1.
  - A completion sent again takes the references once. They are the answer to a question that a client
    can ask as often as it likes, and for a large object they are millions of writes. So the first
    object's reference is taken last, and says that the others were. Where a part was gone it says
    that too, or the next completion would answer 200 for it. Those sent again meanwhile wait for
    the one that runs, which goes on when its client leaves.
  - The null version is left as main has it: WP-65.
- **Costs and limits,** for `docs/differences.md`:
  - A first completion sends nothing more. Another one reads the key's index entries and heads once
    more, or not at all if the two reads are made one.
  - Another client's write of the same key, underway at that moment, refuses a retry too: its entry does
    not say whose it is. The client retries.
  - An indexless bucket shows no writes. It is left as it is today, and not refused.
  - A radosgw that stalled before it prepared its index entry is not seen, and the loss stays. So it is
    where the radosgw completes again after rgw-go answered 200 with its meta object left behind.
- **To settle by the task:**
  - whether 2 may remove a version that a reader has listed, and that a client may already have deleted
    or tagged;
  - whether the head the ended radosgw leaves, which no entry names, can be reclaimed. Its manifest names
    the live version's parts, so `radosgw-admin bucket check unlinked --fix` must be shown to pass it by.
- **Specs,** on real gateways of both releases: orders A and B with each of the three changes of the
  parts, the radosgw's op young and old; then the GC, a read of each version through both gateways, and
  how many are listed. Two rgw-gos in both orders. A key with other versions and a null version. An
  unrelated write underway. A version of the upload that was deleted before the retry. A suspended bucket
  and an indexless one keep today's answers.
- **Deliberate breaks:** the read of what is underway left out; its answer ignored; an old op left
  pending; the read made for a first completion; the own version kept in order B; its objects freed with
  it; the own version removed with no other one naming the upload; a part's earlier upload freed without
  the read.
- **s3-tests (PP-19):** none: the race needs a gateway stopped halfway.
- **Exclusions and registry:** `docs/differences.md` drops the versioned case under
  "CompleteMultipartUpload renews its lock before the head write" for the limits above, and the registry
  entry's rgw-go line follows.
- It loses acknowledged data. WP-48 is near it: it deals with a version left unlinked and a radosgw's
  retry. **PR:** one.

### Task WP-56: ListMultipartUploads names who began an upload

Numbered on 2026-12-24 from the specs T-12 moved to a real cluster.

- **Layer:** driver, op; integration. **Cluster:** yes, both releases.
- **Files:** `CreateUpload` (`internal/driver/mp_upload.go`), `headWrite` and `entryOwner`
  (`internal/driver/headwrite.go`), `InitMultipart` (`internal/op/initmultipart.go`),
  `test/integration/multipart_test.go`.
- **Security boundary:** no. The entry's owner is printed and decides nothing.
- **Why:** ListMultipartUploads reads an upload's Initiator and Owner from the index entry of the
  upload's meta object, on both gateways and both releases
  ([rgw_sal_rados.cc:939-948](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/driver/rados/rgw_sal_rados.cc#L939-L948),
  [rgw_sal_rados.cc:959-968](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/driver/rados/rgw_sal_rados.cc#L959-L968)).
  radosgw's `init` writes the requester there
  ([rgw_sal_rados.cc:3305](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/driver/rados/rgw_sal_rados.cc#L3305),
  [rgw_sal_rados.cc:4145](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/driver/rados/rgw_sal_rados.cc#L4145)).
  rgw-go wrote the owner of the upload's ACL, as for an object. So where the bucket's owner owns what
  another writes, both gateways listed the bucket's owner as the initiator: under
  BucketOwnerEnforced, under BucketOwnerPreferred with `bucket-owner-full-control`, and for an
  anonymous user's upload on any bucket. The in-memory store kept the requester, so no spec saw it.
- **Behaviour:**
  1. The entry names the requester and its display name: the account and the account's name for an
     account's user, `anonymous` and no name for an unsigned request.
  2. The upload's ACL stays as it is, and so do the owner ListParts names and the owner of the
     completed object and of its entry, which is the ACL's.
  3. Every other head write takes its entry's owner from the ACL, as before.
- **What else reads the entry's owner,** by reading both releases: nothing. An abort, lifecycle's
  abort and a completion remove the entry by its name, and `radosgw-admin bucket list` prints it as
  it is stored.
- **Uploads begun before the fix** keep the wrong name until they are completed or aborted. There is
  no repair: the requester is stored nowhere else.
- **Specs on a cluster,** both releases: an upload begun through each gateway by another user under
  each of the two settings, by an account's user and by an anonymous one, listed through both
  gateways, byte for byte alike. Nothing is added to the in-memory store, which T-12 removes.
- **s3-tests (PP-19):** a test merged into `jhoblitt/ceph`'s `rgw-go-s3tests`: the alt user's upload
  under each of the two settings, listed by both users. It carries `object_ownership`, so it runs
  once BC-28f lifts that marker, and waits for its turn at the pin.
- **Exclusions and registry:** none. Both documents say already that rgw-go names the initiator.
- **PR:** one.

### Task WP-58: a system user's write is not held to a quota

**With F73** (the owner, 2026-12-25), in one pull request. Commits: the exemption for PutObject and UploadPart,
which is F73's whole change, then the POST object and UploadPartCopy. Each keeps its own specs and deliberate
breaks. One that review stops leaves the branch and becomes a task of its own before the merge.

Found by BC-32's review on 2026-12-24, on main, and numbered here (PP-12). Mechanism only.

- **Layer:** op and driver. **Files:** `internal/op/object.go` (`PutParams`), the ops that write a client's
  body, `internal/driver/put.go`, `internal/driver/mp_part.go`; their specs. **Cluster:** for the specs,
  both releases.
- **Security boundary:** the request path; adversarial review applies (PP-14). Only a request
  authenticated as a system user's may be exempt.
- **Why:** radosgw holds a system request to no quota. `RGWOp::init_quota` returns before it reads one
  ([rgw_op.cc:1411-1415](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_op.cc#L1411-L1415),
  [rgw_op.cc:1648-1652](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_op.cc#L1648-L1652)),
  and every `check_quota` of the op is given that empty quota: RGWPutObj's second, after the body
  ([rgw_op.cc:4444](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_op.cc#L4444),
  [rgw_op.cc:4676](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_op.cc#L4676)),
  as well as its first. rgw-go checks twice too. The op's check, before the body, has the exemption; the
  store's, after it, has none, since nothing tells the store who writes. So a system user's PutObject into
  a bucket whose quota is full is read whole and then refused with QuotaExceeded. Its POST object and its
  part into such a bucket are refused too.
- **The callers of `CheckQuota`,** read on 2026-12-24:
  - `putStream` (`internal/driver/put.go`), for a client's body: PutObject and the POST object. No
    exemption, so the one in `PostObject.Execute` has no effect on a full quota until this lands.
  - `putPart` (`internal/driver/mp_part.go`), for every part: UploadPart and UploadPartCopy. No exemption.
  - `PutObject`, `UploadPart`, `CopyObject` and `PostObject` in `internal/op`, before the write: exempt.
    CopyObject is checked there alone, so it is right today.
- **Behaviour,** on both releases:
  1. A system user's PutObject, POST object, UploadPart and UploadPartCopy succeed whatever the bucket's
     and its owner's quotas hold, as CopyObject does. No quota is read for them.
  2. What they write still counts: the stats the next check reads include it.
  3. Every other request, an admin's included, is held to both checks as today.
  4. The op tells the store that the write is exempt, as a value of the write and not by the identity. Every
     caller of `putStream` and `putPart` says which it is.
- **Specs** on a cluster of each release: each of the five writes by a system user, and by another user,
  into a bucket whose own quota is full, one whose owner's is, and one that the body alone overruns, with
  and without a known length; then
  another user's write refused after a system user's took the last of the room. Deliberate breaks: the
  exemption left out of each store check, given to every request, and given to an admin.
- **s3-tests (PP-19):** none, unless the harness's conf names a system user by then.
- **Exclusions and registry:** none; rgw-go then answers as radosgw does.
- **PR:** one. **Brief:** about 40 lines.

### Task WP-60: an upload whose completed null version got a new write tag can still be ended

Found on 2026-12-25 by the review of T-12's schedules: seeds 62, 292 and 297 on Squid, a lifecycle pass beside a
completion that stops. Held step by step on a cluster of each release, the pass is one trigger of several, and the others
need no race. Main has it.

- **Layer:** driver. **Cluster:** yes, both releases.
- **Files:** `internal/driver/mp_abort.go` (`Abort`'s round, `recordedCompleted`), `internal/driver/mp_complete.go`
  (`replayRecorded`, `recordedLinkState`); `internal/driver/schedule_known_integration_test.go`, specs;
  `docs/differences.md`; `docs/ceph-upstream-bugs.md`.
- **Security boundary:** yes, the request path: it decides what an abort frees. Adversarial review applies (PP-14).
- **The order,** on a bucket never versioned or suspended:
  1. A CompleteMultipartUpload writes the key's head and answers 200, and its meta object outlives it: the gateway stops
     before it removes the object, or the removal fails, which is only logged.
  2. The head gets a new write tag and keeps the upload's parts. Each of these does it, by either gateway unless said:
     - PutObjectTagging, as any attribute write;
     - a copy of the key onto itself (run through rgw-go);
     - the first versioned PUT of the key once versioning is enabled, which makes the plain head an OLH head
       ([rgw_rados.cc:7844-7850](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/driver/rados/rgw_rados.cc#L7844-L7850),
       [rgw_rados.cc:8507-8513](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/driver/rados/rgw_rados.cc#L8507-L8513));
     - rgw-go's pass, for the same reason (`internal/driver/olh_head.go:189`): it judged and fenced an earlier write's
       head, and the completion lands before the pass's link.
- **How rare:** step 1 takes a failure. Step 2 then needs one ordinary request at any later time.
- **Why:** for the null version the abort and the retry ask only whether the head still carries the tag that the
  completion recorded. When it does not, `replayRecorded` answers that the object was replaced. The abort goes on as for
  an upload without a completion, finds that the head names the parts (`uploadVersion`) and refuses. So the same head is
  "replaced" to the one and "standing" to the other.
- **What a client sees,** alike on both releases and for every trigger:
  - The object reads whole through both gateways, before and after the GC.
  - rgw-go answers the retry and the abort 404 NoSuchUpload, each time. ListMultipartUploads shows the upload, and the
    bucket's stats count its meta object, one entry of no size. By reading, lifecycle's
    AbortIncompleteMultipartUpload meets the same refusal in every pass.
  - It ends once the object is overwritten or deleted: the abort then answers 204.
  - It does not keep the bucket. Once every version is deleted, DeleteBucket answers 204 through both gateways, and
    through rgw-go no data object is left.
- **No acknowledged request is undone by rgw-go. A radosgw loses the object.** It reads no record, so its abort answers 204
  and queues the live object's parts. After the GC a GET answers 404 and the object is still listed. Its retry answers 200
  and does the same, but for a bucket with versioning enabled, where it writes a second version over the same parts, which
  WP-59 deals with. This is the registry's "A multipart completion whose meta object outlives its head write lets a retry
  or an abort delete the object's data" (#80896), and the object is lost with the tag unmoved too. What WP-60's defect adds
  is time: no request to rgw-go can take the meta object away while the object stands. By reading, a radosgw's lifecycle
  pass is enough to lose it
  ([rgw_lc.cc:924](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_lc.cc#L924),
  [rgw_lc.cc:944](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_lc.cc#L944)).
- **Behaviour:**
  1. For the null version, a head whose tag moved is still this completion's when its manifest names an object of the
     upload. The test goes by part prefixes, as `uploadVersion`'s does, since a part sent again has a prefix of its own.
  2. The abort then ends the upload as it does with the tag unmoved: it removes the meta object and the parts' entries,
     frees only what no version names, and answers 204.
  3. The retry whose parts make the head's ETag ends the upload and answers 200 with that head. With other parts it
     answers NoSuchUpload, as today.
  4. Both take the head over under the tag they read. A write that lands between is refused or refuses them, and nothing
     is freed.
  5. A head that names no object of the upload is judged as today: the retry answers NoSuchUpload and the abort 204.
- **Tried** in a throwaway copy, on both releases, for every trigger: the abort answers 204 and the retry 200, and the
  object reads whole after the GC, but for one case. After the pass's link or the versioned PUT the retry answers 500: the
  new tag was written to the head alone, so the index entry still carries the recorded one, and the link test takes it
  for another write's. After an attribute write the entry carries the new tag. The test must take either.
- **Rejected:** keeping the write tag when a plain head becomes an OLH head. It covers neither an attribute write, a copy
  nor a radosgw.
- **Specs:** on both releases: each trigger, by each gateway that can bring it, then the retry, the abort and the abort
  after a refused retry; each followed by the GC, a read through both gateways and a DeleteBucket; a part sent twice, and
  a one-part upload sent again; another write landing between the read of the head and the takeover; the object
  overwritten and deleted first. Deliberate breaks: the manifest not asked; the upload's own prefix alone compared; the
  takeover without its compare; the ETag not compared; the index entry held to one tag. The fix takes out T-12's excuse
  for it, if one is in by then.
- **s3-tests (PP-19):** none: no S3 request leaves the meta object behind.
- **Exclusions and registry:** `docs/differences.md`, "AbortMultipartUpload leaves a completed upload's parts alone", "A
  CompleteMultipartUpload records itself on the meta object before its head write", and the passages that say a new tag
  leaves an upload with neither a retry nor an abort. #80896's rgw-go line follows.
- WP-59 changes `replayRecorded` and who may withdraw a completion's data. It judges versions with an id, and leaves the
  null version's tag test as it is. WP-48 deals with a version left unlinked, which this one is not. **PR:** one.
  **Brief:** about 25 lines.

### Task WP-61: a copy of an object a radosgw appends to gets data of its own, and is a normal object

Found on 2026-12-25 by a comparison of rgw-go with the fixes Ceph has merged, and numbered here (PP-12). Two
pull requests: the appendable objects, whose data is at stake, then what else a copy must not take over.

- **Layer:** driver and cls. **Cluster:** yes, both releases.
- **Files:** `CopyObject`, `copyAttrs`, `copyData` and `refTails` (`internal/driver/copy.go`),
  `transitionAttrs` (`internal/driver/lc_transition.go`), `Get` and `GetOp` (`internal/cls/refcount`), their
  specs; `docs/differences.md`; `docs/ceph-upstream-bugs.md`.
- **Security boundary:** yes: the request path. Adversarial review applies (PP-14).
- **What the fixes do.** Neither floor has any of them.
  - A copy to another key of an object with the append attr, or without a tail tag, copies the data, since a
    copy that shares the tails would append under the source's prefix
    ([rgw_rados.cc:5426-5430](https://github.com/ceph/ceph/blob/02a60f496743753f6b863fbfe34682f80eec399c/src/rgw/driver/rados/rgw_rados.cc#L5426-L5430)).
    One that shares them names the source's tail tag to the refcount class
    ([rgw_rados.cc:5491-5496](https://github.com/ceph/ceph/blob/02a60f496743753f6b863fbfe34682f80eec399c/src/rgw/driver/rados/rgw_rados.cc#L5491-L5496)).
    [ceph/ceph#72314](https://github.com/ceph/ceph/pull/72314): in v21.2.1 and later, and merged to the
    squid branch on 2026-11-10 and to tentacle's on 2026-12-15, in no tag of either.
  - Every write of a whole object drops the append attr, so a copy, and an object moved to another storage
    class, is a normal one
    ([rgw_putobj_processor.cc:427-429](https://github.com/ceph/ceph/blob/1d01305de27352e8eaf1dcb8937041f016baaedf/src/rgw/driver/rados/rgw_putobj_processor.cc#L427-L429)).
    An append to a copy made before is refused
    ([rgw_putobj_processor.cc:708-715](https://github.com/ceph/ceph/blob/1d01305de27352e8eaf1dcb8937041f016baaedf/src/rgw/driver/rados/rgw_putobj_processor.cc#L708-L715)).
    [ceph/ceph#73881](https://github.com/ceph/ceph/pull/73881): on main since 2026-12-23, its backports
    open.
  - A copy of an object restored from a cloud for a time copies the data and carries none of the
    transition's and the restore's attrs
    ([rgw_rados.cc:5360-5367](https://github.com/ceph/ceph/blob/b5895e1efe61891197c423ef212f7ae2e0c9b79b/src/rgw/driver/rados/rgw_rados.cc#L5360-L5367),
    [rgw_rados.cc:5457-5461](https://github.com/ceph/ceph/blob/b5895e1efe61891197c423ef212f7ae2e0c9b79b/src/rgw/driver/rados/rgw_rados.cc#L5457-L5461)).
    [ceph/ceph#73913](https://github.com/ceph/ceph/pull/73913): on main since 2026-12-23, its backports
    open.
  - A copy and a transition drop the two attrs of radosgw's deduplication
    ([rgw_rados.cc:5305-5308](https://github.com/ceph/ceph/blob/15a0e8f172406eca23100b72f2fc6955c94cd14b/src/rgw/driver/rados/rgw_rados.cc#L5305-L5308),
    [rgw_rados.cc:5347-5350](https://github.com/ceph/ceph/blob/15a0e8f172406eca23100b72f2fc6955c94cd14b/src/rgw/driver/rados/rgw_rados.cc#L5347-L5350),
    [rgw_rados.cc:5704-5707](https://github.com/ceph/ceph/blob/15a0e8f172406eca23100b72f2fc6955c94cd14b/src/rgw/driver/rados/rgw_rados.cc#L5704-L5707)).
    In v21.1.2 and later.
- **Why:** rgw-go makes no such objects, but a radosgw on the same zone does.
  - An append puts its part under the manifest's prefix, with the next number. A copy that shares the tails
    has the same of both, so appends to the copy and to the source write under one name: one object's data
    ends in the other's, or the append fails, and a delete of one can take what the other names.
  - A copy that streams, and a lifecycle transition, write a manifest that no append can extend, and keep
    the attr. A radosgw's next append removes the head's data, and a GET is then 404 while the object is
    still listed.
  - A copy of a restored object passes for one in the cloud: its GET can be 404, and a restore of it can
    lose its data.
- **Decision:** all of it, on both releases. Reason: the owner's rule (design spec §8).
- **What a client meets.** A copy of an appendable object, and one that lifecycle moved, is a normal object:
  a HEAD says so, and an append to it by a radosgw is 409 ObjectNotAppendable. An append to the source is
  taken as before.
- **Behaviour:**
  1. A copy to another key streams the data when the source has the append attr, has no tail tag or is a
     restored object, whatever its size and class. The copy gets a prefix of its own.
  2. A copy that streams and a transition write no append attr. A copy onto itself that keeps its tails and
     its manifest keeps the attr, and stays appendable.
  3. No copy carries the transition's, the restore's or the deduplication's attrs, whichever form it takes.
  4. The reference on a shared tail is taken with the source's tail tag. The class of either floor skips the
     added field, so what is stored there does not change. A later class records it, as for its own radosgw.
  5. An object that rgw-go copied or moved before keeps what it has. An operator mends a copy by copying it
     again to another key; `docs/differences.md` says so.
- **Seams:** the refcount get takes the source's tag.
- **Specs,** on a cluster of each release, with a radosgw beside rgw-go: an object of two appends, copied by
  rgw-go to another key, to another bucket and to another storage class, copied onto itself with new
  metadata, and moved by lifecycle. Then the radosgw appends to each and to the source, taken or refused as
  above, and each is read back whole through both gateways. Then each is deleted, the others read again, and
  the pool looked at for what is left. Sources written without a tail tag, as restored and as deduplicated,
  copied and read. The encoding of the get, against Ceph's class.

  Deliberate breaks: the tails shared; the prefix taken from the source; the attr kept by the stream, and by
  the transition; the attr dropped by the copy that keeps its manifest; the source's tag left out.
- **s3-tests (PP-19):** none in the suite: rgw-go does not serve AppendObject (`docs/exclusions.md`), so no
  test can make the source through it. The specs with a radosgw stand in.
- **Exclusions and registry:** `docs/differences.md` gains an entry with what a client meets. The registry
  gains entries for the append under a shared prefix, with [#81312](https://tracker.ceph.com/issues/81312);
  the append onto a whole object's manifest, with [#83163](https://tracker.ceph.com/issues/83163); and the
  copy of a restored object, with [#83199](https://tracker.ceph.com/issues/83199).
- **PR:** two. **Brief:** about 30 lines.

### Task WP-62: a read by partNumber finds its part and says where it lies

Found on 2026-12-25 by a comparison of rgw-go with the fixes Ceph has merged, and numbered here (PP-12). Two
pull requests: the part reads, then the conditions.

- **Layer:** op, s3 and driver. **Cluster:** yes, both releases.
- **Files:** `resolveRange`, `redirectToPart` and `partBucket` (`internal/op/getobject.go`), the parts of
  GetObjectAttributes (`internal/op/objectread.go`), `readConds.check` (`internal/op/readconds.go`),
  `headers` (`internal/s3/getobject.go`), the head's read (`internal/driver/readpool.go`), their specs;
  `docs/differences.md`; `docs/ceph-upstream-bugs.md`.
- **Security boundary:** yes: the request path. Adversarial review applies (PP-14).
- **What the fixes do:**
  - A GET and HEAD with `partNumber` answers 206 with a `Content-Range`: the part's place in the whole
    object, both in the client's bytes, for plain and compressed objects
    ([rgw_rest_s3.cc:453-469](https://github.com/ceph/ceph/blob/099eec5651f73ab4d253cf52d4e60f3568e0ae14/src/rgw/rgw_rest_s3.cc#L453-L469),
    [rgw_rados.cc:8551-8588](https://github.com/ceph/ceph/blob/5c6d9c31f3e1b583caede0247b03b5d660c24309/src/rgw/driver/rados/rgw_rados.cc#L8551-L8588)).
    Part 1 of an object that was not uploaded in parts is the whole of it
    ([rgw_rados.cc:8541-8546](https://github.com/ceph/ceph/blob/005e73f08e9427e7ecc5e64a547a3cfa70402b7c/src/rgw/driver/rados/rgw_rados.cc#L8541-L8546)).
    On main alone.
  - The part's head is read in the pool of the upload's storage class, and in the bucket's own pool when it
    is not there or has no ETag, as parts written before v16.2.8 are
    ([rgw_rados.cc:8286-8306](https://github.com/ceph/ceph/blob/a1775f91a7f31f0459deb99f3241aa4cf5aefe69/src/rgw/driver/rados/rgw_rados.cc#L8286-L8306)).
    On main, and on the tentacle branch since 2026-11-25, in no tag.
  - The ETag is the object's, not the part's
    ([rgw_rados.cc:7690-7694](https://github.com/ceph/ceph/blob/9100fd50c8bcdcc52fb5de821cc15806740ef53c/src/rgw/driver/rados/rgw_rados.cc#L7690-L7694)).
    In v21.0.0 and later.
  - `If-Match: *` holds for an object that exists, and `If-None-Match: *` answers 304
    ([rgw_rados.cc:7746-7770](https://github.com/ceph/ceph/blob/beba28f2f4da12bd572325d80469709037009d98/src/rgw/driver/rados/rgw_rados.cc#L7746-L7770)).
    In v21.0.0 and later.
- **Why:** the AWS SDKs' downloads by part read the object's size from `Content-Range` and check each part's
  ETag against the first's. An object uploaded to another storage class answers 400 to every partNumber.
- **Decision:** all four, on both releases. Reason: the owner's rule (design spec §8).
- **What a client meets.** A read by part answers 206 in place of 200, and the object's ETag in place of the
  part's. A GET with `If-None-Match: *` is 304 without a body.
- **Behaviour:**
  1. GET and HEAD answer 206 and `Content-Range` with one part's bounds and the object's whole size. A
     `Range` header beside `partNumber` answers as today, with its own range. A part or object without
     bytes, and an object uploaded in parts that has no part 1, answer without the header and with 200.
  2. A compressed part's start is that of the block that begins at its stored offset. Where none does, there
     is no header, and 200.
  3. The part's head is looked for as above, for GET, HEAD and GetObjectAttributes, whose part checksums and
     sizes come from it. A failure to read is not taken for an absent head.
  4. Conditions are judged on the object's ETag, as today, and the answer names that ETag.
  5. `*` is read after its quotes are taken off, for GET, HEAD and the source conditions of CopyObject and
     UploadPartCopy, where a failed `*` is 412 (F100 has the other failed conditions of a copy). An object without an
     ETag attr exists all the same.
- **Seams:** the driver reads a part's head by a placement that its caller gives.
- **Specs,** on a cluster of each release: an object of three parts, of one part, of an unequal last part,
  and one not uploaded in parts; plain and compressed; in the default and in another storage class, written
  by rgw-go and by radosgw; a part's head only in the bucket's own pool; `Range` with `partNumber`; each
  condition with `*`, alone and both. An SDK download by parts of each.

  Deliberate breaks: a compressed part's stored offset sent; the total taken from the part; the second pool
  tried after any error; `*` compared with the ETag.
- **s3-tests (PP-19):** Ceph's own, unmodified: `test_multipart_get_part`,
  `test_multipart_get_part_storage_class` and `test_non_multipart_get_part` as main has them now. The SSE-C
  forms wait for encryption. Added: GET and HEAD with each condition as `*`. `fails_on_rgw` on the releases
  whose radosgw fails them. The pin moves in the same task.
- **Exclusions and registry:** `docs/differences.md` gains an entry for Squid and Tentacle with what a
  client meets. The registry's "radosgw's GET compares If-Match and If-None-Match as prefixes and takes `*`
  literally": its rgw-go line for the `*`; entries for the other three.
- **PR:** two. **Brief:** about 30 lines.

### Task WP-63: a part's upload takes no versionId for its key

Found on 2026-12-25 by the work on S39, and numbered here (PP-12). The rest of a fix Ceph has merged.

- **Layer:** op. **Cluster:** yes, both releases.
- **Files:** `execute` (`internal/op/uploadpart.go`), which makes the part's `Upload`, and its specs;
  `docs/differences.md`; `docs/ceph-upstream-bugs.md`.
- **Security boundary:** yes: the request path. Adversarial review applies (PP-14).
- **What the fix does,** by source: [ceph/ceph#73901](https://github.com/ceph/ceph/pull/73901), for
  [#83184](https://tracker.ceph.com/issues/83184), merged to main on 2026-12-24 and in no tag. The handler
  gives a request's object the query's `versionId` as its instance; the fix clears it, whatever the
  bucket's versioning:

  | radosgw's op | The fix | rgw-go today |
  |---|---|---|
  | `RGWPutObj`, before anything else ([rgw_op.cc:4530-4533](https://github.com/ceph/ceph/blob/c163de7e6c1487985f73c98ff0295c381b44670d/src/rgw/rgw_op.cc#L4530-L4533)): PutObject | cleared | mended by V11: `VersionForWrite` |
  | the same op: UploadPart and UploadPartCopy | cleared | **this task:** the versionId names the part's objects |
  | the same op: a PUT with `?append` | cleared | no append is served |
  | `RGWPutObj` and `RGWCompleteMultipart`, before the write on a bucket whose versioning is not enabled ([rgw_op.cc:5041-5047](https://github.com/ceph/ceph/blob/c163de7e6c1487985f73c98ff0295c381b44670d/src/rgw/rgw_op.cc#L5041-L5047), [rgw_op.cc:8044-8047](https://github.com/ceph/ceph/blob/c163de7e6c1487985f73c98ff0295c381b44670d/src/rgw/rgw_op.cc#L8044-L8047)): a tag read for a policy or a notification had set the instance to the current version | cleared again | nothing to mend: `VersionForWrite` gives the instance at the write, and a tag read changes no key |
  | `RGWCopyObj` ([rgw_op.cc:6544-6547](https://github.com/ceph/ceph/blob/c163de7e6c1487985f73c98ff0295c381b44670d/src/rgw/rgw_op.cc#L6544-L6547)): the destination | cleared | mended by V11 |
  | `RGWCompleteMultipart` ([rgw_op.cc:7750-7756](https://github.com/ceph/ceph/blob/c163de7e6c1487985f73c98ff0295c381b44670d/src/rgw/rgw_op.cc#L7750-L7756)), before its policy check too | cleared | mended by V11 for the write, by S39 for the check |

  It leaves CreateMultipartUpload, AbortMultipartUpload and ListParts alone. In both gateways the upload's
  record is named by the key's name and the upload id, so a `versionId` on those three reaches the same
  upload, and S39 took it out of their policy check.
- **Why.** Each answer is 200, and the data is lost or the bucket can no longer be deleted. Run on 2026-12-25
  on v19.2.7 and v20.2.4, on buckets with versioning enabled, suspended and never set, with an id of no
  version:
  - radosgw: UploadPart, UploadPartCopy and the completion answer 200, and the GET 404 NoSuchKey. So it is
    with two parts, whether one or both name an id and whether the ids are equal (tried with versioning
    enabled and never set). v20.2.6 does the same with a part of 1 MiB: HEAD and the listing show the object
    at its full length, and its data is never freed.
  - rgw-go: the object reads whole where every part names the same id. With different ids, or an id on one
    part of two, the completion answers 200 and the GET breaks off after the first part. A part sent again
    under another id answers 409 BucketAlreadyExists, where radosgw takes it.
  - rgw-go, after any part with an id, the upload completed or aborted: DeleteBucket answers 409
    BucketNotEmpty though every version is gone, and S3 has no request that removes what is left. Any
    requester who may put an object can do that to a bucket's owner.
- **How,** by source.
  - rgw-go's `execute` puts the request's key, instance included, on the part's upload
    (`internal/op/uploadpart.go:303`). The part's manifest and all its objects take that instance, and an
    object's manifest holds one, its first part's. The part's entry in the bucket index is filed under
    the instance too, and a completion and an abort remove the one without it. So it stays, counted in the
    bucket's stats, and DeleteBucket refuses a bucket whose index still counts an entry
    (`checkIndexCount`, `internal/driver/bucketops.go`).
  - radosgw names the part's first object before it gives the manifest the instance, so without it, and
    the manifest then names an object nobody wrote
    ([rgw_obj_manifest.cc:266-269](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/driver/rados/rgw_obj_manifest.cc#L266-L269), [rgw_obj_manifest.cc:266-269](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/driver/rados/rgw_obj_manifest.cc#L266-L269);
    [rgw_obj_manifest.cc:253-255](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_obj_manifest.cc#L253-L255), [rgw_obj_manifest.cc:253-255](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_obj_manifest.cc#L253-L255)).
    The id `null` is never part of an object's name, so it does no harm there.
- **Decision:** the `versionId` is ignored, as the fix does it. Reason: the owner's rule (design spec §8):
  where Ceph has merged a fix, rgw-go does all of it on both releases, and no more here. S3's API lists no
  `versionId` for these requests, and Amazon S3 is reported to refuse one with 400 InvalidArgument, measured
  by the authors of [s3proxy](https://github.com/gaul/s3proxy/commit/8fd02e26f3b2ca63d96dea33801798ce42244e1b)
  and not by us. To refuse it would depart from the fix, which is the owner's to decide.
- **The other writes,** run in the same way on rgw-go: PutObject, CopyObject and CompleteMultipartUpload
  write what they write without an id, and CreateMultipartUpload and AbortMultipartUpload reach the same
  upload. A form POST to a bucket's URL with a `versionId` answers 405 on both gateways; by source, a POST
  object's key comes from the form alone. RestoreObject is not served (`docs/exclusions.md`), and names a
  version by right.
- **What a client meets.** Parts that name any `versionId` make the object that parts without one make, and
  the part's answer is the same.
- **Behaviour:**
  1. UploadPart and UploadPartCopy write, record and answer a part as if the query held no `versionId`,
     whatever its value and the bucket's versioning. The `versionId` in an `x-amz-copy-source` still names
     the source's version.
  2. A part sent again with another `versionId`, or without, replaces the one before it.
  3. The op, not the driver, drops the id, as it does for the other writes.
  4. Parts and objects stored before this lands, by either gateway, stay as they are, unless the
     question to settle first, below, is settled otherwise.
- **Specs,** on a cluster of each release, on buckets with versioning enabled, suspended and never set. Each
  part by UploadPart and by UploadPartCopy; ids: an existing version's, one of no version, `null`; on the
  first part, the last, all of them, and different ones. The completed object reads whole through rgw-go and
  through a radosgw, its parts' RADOS objects carry the names that parts without an id get, and the version
  written is the one the bucket's versioning gives. A part sent again; an abort and a deleted object after
  which the bucket's index is empty, the bucket can be deleted and no RADOS object of the parts is left
  after GC. PutObject, CopyObject, CompleteMultipartUpload and POST object with an id, where a spec of V11
  does not hold one yet.

  S39's row stays: `UploadPart` in "judges a request by the current version's tags, whatever version it
  names" (`internal/authz/multiparttags_integration_test.go`) expects 200 with a `versionId` where the policy
  serves the write. It holds because the id is ignored, and would fail if the id were refused.

  Deliberate breaks: the id kept for UploadPart alone, for UploadPartCopy alone, and on the index entry
  alone; the copy source's id dropped with it.
- **s3-tests (PP-19):** Ceph's own of the fix, unmodified:
  `test_versioning_obj_suspended_write_ignores_version_id`,
  `test_versioning_obj_unversioned_write_ignores_version_id` and
  `test_versioning_obj_suspended_multipart_existing_tag_policy`. Added: a part and a copied part that name a
  `versionId`, completed and read whole, and the bucket deleted, marked `fails_on_rgw`. A known-differences
  line for each that the radosgw of a release fails. The pin moves in the same task.
- **Exclusions and registry:** `docs/differences.md`: "A write's versionId is ignored" gains the parts, and
  the paragraph that says a part keeps its `versionId` goes. The registry's "radosgw loses a multipart upload
  whose UploadPart names a versionId": its rgw-go line.
- **To settle first,** before this task is briefed: whether rgw-go reads or frees what a radosgw stored this
  way, and whether it clears the index entries it left itself. The design spec (§8) leans to reading: rgw-go
  "reads correctly whatever state the defect leaves behind, or states why it is unaffected". The first RADOS
  object of each part a radosgw took this way lies under a name that its manifest does not give, so neither
  gateway reads it or frees it, whichever of them completed or aborted the upload. The index entries rgw-go
  left keep a bucket until an admin's bucket removal with purge-objects. As written, this task changes
  neither.
- **PR:** one. **Brief:** about 25 lines.

### Task WP-64: a copy honours If-Match and If-None-Match on its destination

Added on 2026-12-26 by the owner, who chose AWS's semantics over Ceph's where the two differ.

- **Layer:** s3, op and driver. **Cluster:** yes, both releases.
- **Files:** `copyObject` (`internal/s3/copyobject.go`), `CopyObject` (`internal/op/copyobject.go`), `CopyParams`
  (`internal/op/object.go`), the driver's `CopyObject` with its two paths, `shareTails` and `copyData`
  (`internal/driver/copy.go`), `checkPreconditions` and `cancelWrite` (`internal/driver/headwrite.go`), a new error
  in `internal/op/errors.go`, their specs; `docs/differences.md`; `docs/ceph-upstream-bugs.md`.
- **Security boundary:** yes: the request path. Adversarial review applies (PP-14).
- **Why:** rgw-go reads the copy-source conditions alone (`internal/s3/copyobject.go:54-57`). A client that
  copies with `If-None-Match: *`, so as to replace nothing, gets 200 and has replaced the object. Both
  releases of radosgw do the same.
- **What AWS does** ([CopyObject](https://docs.aws.amazon.com/AmazonS3/latest/API/API_CopyObject.html),
  [conditional writes](https://docs.aws.amazon.com/AmazonS3/latest/userguide/conditional-writes.html)):
  - `If-Match` with an ETag that is not the destination's is 412 Precondition Failed. Where the destination
    has no current object, or a delete marker, it is 404.
  - `If-None-Match` takes `*` alone, and is 412 where the destination has a current object.
  - A conflicting request at the same moment is 409 ConditionalRequestConflict. Two writes with
    `If-None-Match: *` that race are the exception: the first to finish wins and the other is 412. A DELETE
    that comes in before a write with `If-Match` is done makes it 404.
  - `If-Match` asks for `s3:GetObject` on the destination beside `s3:PutObject`.
- **What Ceph does,** [ceph/ceph#71588](https://github.com/ceph/ceph/pull/71588), on main alone since
  2026-11-13 (88973ff2933), with a backport to umbrella open
  ([ceph/ceph#75868](https://github.com/ceph/ceph/pull/75868)). It reads the two headers
  ([rgw_rest_s3.cc:4107-4108](https://github.com/ceph/ceph/blob/e8604705a49fbd2e6559dfd9eef948e7eee22d1f/src/rgw/rgw_rest_s3.cc#L4107-L4108))
  and judges them where a PUT's are judged, on the current version
  ([rgw_rados.cc:3476-3493](https://github.com/ceph/ceph/blob/e8604705a49fbd2e6559dfd9eef948e7eee22d1f/src/rgw/driver/rados/rgw_rados.cc#L3476-L3493)).
  The 412 and the 404 are AWS's. It differs in four things:
  - It has no ConditionalRequestConflict. A write that lost a race under an ETag gives the store's own error,
    and one under `If-Match: *` that lost to another write is answered 200, its data dropped
    ([rgw_rados.cc:3779-3800](https://github.com/ceph/ceph/blob/e8604705a49fbd2e6559dfd9eef948e7eee22d1f/src/rgw/driver/rados/rgw_rados.cc#L3779-L3800)).
  - `If-None-Match` takes an ETag too
    ([rgw_rados.cc:8068-8085](https://github.com/ceph/ceph/blob/e8604705a49fbd2e6559dfd9eef948e7eee22d1f/src/rgw/driver/rados/rgw_rados.cc#L8068-L8085)).
  - A condition matches when it only begins with the stored ETag (same lines, and
    [rgw_rados.cc:8053-8060](https://github.com/ceph/ceph/blob/e8604705a49fbd2e6559dfd9eef948e7eee22d1f/src/rgw/driver/rados/rgw_rados.cc#L8053-L8060)).
  - It asks for no `s3:GetObject`.
- **Decision:** AWS's semantics, on both releases (the owner, 2026-12-26).
- **Behaviour:**
  1. Both headers are read beside the copy-source conditions, whose answers do not change. A source
     condition that fails is answered first.
  2. They are judged on the destination's current version, as AWS's answers above, before any data is copied
     and again by the head's write.
  3. A head that another request changed in between: 412 for `If-None-Match: *` once an object stands there,
     404 for `If-Match` once none does, and 409 ConditionalRequestConflict otherwise, `If-Match: *` among
     them. Nothing of the copy stays, and no reference to the source's tails.
  4. An ETag matches whole, with or without its quotes. An ETag in `If-None-Match`, which AWS's pages leave
     open, is judged as rgw-go's PutObject judges it.
  5. `If-Match` needs `s3:GetObject` on the destination too, refused with 403 before the condition is judged.
  6. A copy of an object onto itself keeps its own check that the head is the one it read, with the
     conditions beside it. A versioned destination gets its new version only when the condition holds.
  7. A copy without the two headers sends no op more than today.
- **Not in it:** PutObject and CompleteMultipartUpload keep their answers to a lost race, which are
  Ceph's.
- **Seams:** the fields of `op.CopyObject` and `op.CopyParams` named `IfMatch` and `IfNoneMatch` are the
  source's. The destination's are fields of their own, named so that the two cannot be taken for each other.
- **Specs,** on a cluster of each release, for a small object and one with a tail, on both paths, into a
  plain, a versioned and a suspended bucket: each header with a match, a mismatch, `*`, no object and a
  delete marker; an object put, replaced and deleted while the copy is held before its head's write; two
  copies with `If-None-Match: *` at once; a copy onto itself; a requester without `s3:GetObject`; the
  source's tails counted after each refusal.

  Deliberate breaks: the destination's header taken for the source's; the check made only before the copy;
  a lost race answered 200; a refused copy's references left.
- **s3-tests (PP-19):** Ceph's own, `test_copy_object_dest_if_match` and
  `test_copy_object_dest_if_none_match`, unmodified where AWS answers the same, and `fails_on_rgw` on the
  releases, whose radosgw reads neither header. The pin moves in the same task.
- **Exclusions and registry:** `docs/differences.md` gains an entry for both releases, with the four
  differences from main. The registry gains an entry for the headers that no release reads, with
  [#79570](https://tracker.ceph.com/issues/79570), and one for the 200 to a copy whose data was dropped.
- **PR:** one. **Brief:** about 30 lines.

### Task WP-66: an upload whose last part is empty completes in a compressed storage class and keeps its part count

Found on 2026-12-26 during WP-62, in rgw-go and in radosgw alike.

- **Layer:** meta, driver, op and s3. **Cluster:** yes, both releases.
- **Files:** `mergeCompression` (`internal/driver/mp_complete.go`), `PartsCount` and `PartBounds`
  (`internal/meta/manifest_read.go`), `redirectToPart` (`internal/op/getobject.go`), `listParts`
  (`internal/op/objectread.go`), their specs; `docs/differences.md`; `docs/ceph-upstream-bugs.md`.
- **Security boundary:** yes: the request path. Adversarial review applies (PP-14).
- **Why:** a client that streams data of unknown length may end its upload with a part of no bytes, and S3's
  documents set no minimum for the last part. In a compressed storage class the completion is refused, so the
  client loses the upload. In any other the object completes and forgets the part.
- **What was run** on 2026-12-26 on v19.2.7 and v20.2.4: parts of 6 MiB, the last one empty, uploaded through
  rgw-go and through radosgw, each object read through both. Both gateways gave the same answers whoever wrote
  the object, but for the 206 and `Content-Range` that WP-62 adds to rgw-go's reads of a part.

  | | one part and an empty one | two parts and an empty one | an empty part alone |
  |---|---|---|---|
  | ListParts before completion | parts 1 and 2, sizes 6291456 and 0 | parts 1 to 3, the last of size 0 | part 1, size 0 |
  | completion, not compressed | 200, ETag `...-2` | 200, ETag `...-3` | 200, ETag `...-1` |
  | the object's size | 6291456 | 12582912 | 0 |
  | `x-amz-mp-parts-count` | 1 | 2 | 1; none on v19.2.7 |
  | GET of the empty part's number | 400 InvalidPart | 400 InvalidPart | 200, no bytes |
  | ObjectParts (v20.2.4 alone has it) | total 1, part 1 | total 2, parts 1 and 2 | total 1, no part listed |
  | completion, zlib | 400 InvalidPart | 400 InvalidPart | 200, not compressed |

  v19.2.7 sends the count with `partNumber` alone. The stored manifest does keep the empty part, as a last rule
  with its number and a `part_size` of 0 that starts at the object's size. The refused upload completes neither
  through the other gateway nor when the completion leaves the empty part out, 400 InvalidPart each time. An
  abort succeeds. An empty part that is not the last is 400 EntityTooSmall, compressed or not, which is S3's
  answer to a small part and stays.
- **radosgw's source:**
  - The compressor sees no byte of an empty part, so it never marks it compressed
    ([rgw_compression.cc:49-85](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_compression.cc#L49-L85),
    [rgw_compression.cc:49-85](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_compression.cc#L49-L85)),
    and the part gets no compression attribute
    ([rgw_op.cc:4452-4466](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_op.cc#L4452-L4466),
    [rgw_op.cc:4684-4698](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_op.cc#L4684-L4698)).
    Its record then says `none`
    ([rgw_compression_types.h:48](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_compression_types.h#L48),
    [rgw_compression_types.h:48](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_compression_types.h#L48)).
    The completion refuses a part whose type is not that of the parts before it
    ([rgw_sal_rados.cc:3535-3547](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/driver/rados/rgw_sal_rados.cc#L3535-L3547),
    [rgw_sal_rados.cc:4379-4391](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/driver/rados/rgw_sal_rados.cc#L4379-L4391)),
    and one that names fewer parts than were uploaded
    ([rgw_sal_rados.cc:3474-3480](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/driver/rados/rgw_sal_rados.cc#L3474-L3480),
    [rgw_sal_rados.cc:4318-4324](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/driver/rados/rgw_sal_rados.cc#L4318-L4324)).
  - The count is the part id at the object's end, less one
    ([rgw_rados.cc:6961-6965](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/driver/rados/rgw_rados.cc#L6961-L6965),
    [rgw_rados.cc:7611-7615](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/driver/rados/rgw_rados.cc#L7611-L7615);
    for every read at v20.2.4,
    [rgw_rados.cc:7709-7716](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/driver/rados/rgw_rados.cc#L7709-L7716)).
    The end is one past the last part, but where the last rule is an empty part's it is that part itself
    ([rgw_obj_manifest.cc:130-147](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_obj_manifest.cc#L130-L147),
    [rgw_obj_manifest.cc:130-147](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_obj_manifest.cc#L130-L147)).
  - The search for a part stops at the object's end, before it comes to the empty part
    ([rgw_obj_manifest.cc:200-219](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/driver/rados/rgw_obj_manifest.cc#L200-L219),
    [rgw_obj_manifest.cc:200-219](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/driver/rados/rgw_obj_manifest.cc#L200-L219)).
    GetObjectAttributes lists the parts by the same walk
    ([rgw_sal_rados.cc:2853-2893](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/driver/rados/rgw_sal_rados.cc#L2853-L2893)).
  - v20.2.4 also puts the count behind a composite checksum
    ([rgw_rest_s3.cc:564-567](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_rest_s3.cc#L564-L567)).
- **What AWS documents:**
  - "Part size | 5 MiB to 5 GiB. There is no minimum size limit on the last part of your multipart upload."
    ([S3 User Guide, multipart upload limits](https://github.com/awsdocs/amazon-s3-userguide/blob/f71b60ebae39abc1e27e173e61499c1e4cdab0d4/doc_source/qfacts.md))
  - "Each part must be at least 5 MB in size, except the last part." (CompleteMultipartUpload,
    [botocore's S3 model](https://github.com/boto/botocore/blob/d849a58826e8ee57c4e688d55bce44e2099e7b4c/botocore/data/s3/2006-03-01/service-2.json))
  - `PartsCount` is "The count of parts this object has.", and `TotalPartsCount` "The total number of parts."
    (the same model)
  - Nothing read says that a last part may have no bytes at all, or what a read of one answers, and none of
    the exchanges recorded in
    [AWS's own evaluation suite](https://github.com/aws/aws-emulator-evaluation-suite/blob/f50b34c641b6bf6672ece25e44e6ac269475d276/README.md)
    has such a part. The nearest it records is a HEAD with `partNumber=1` of an empty object: 200 without
    `Content-Range`, and 416 for `partNumber=2`
    ([steps 24 and 25](https://github.com/aws/aws-emulator-evaluation-suite/blob/f50b34c641b6bf6672ece25e44e6ac269475d276/wire/s3/batch-keys-tagging-digests-and-part-reads.json)).
- **Decision:** the owner's, as no merged Ceph fix settles it. ceph/ceph#72508, open, fixes the compression
  type when an upload begins and leaves the completion's check as it is, so an empty part is still refused.
  Proposed: both halves, on both releases, since a client loses an upload that S3's documents allow, and since
  a count one below the ETag's own `-N` misleads a client that checks one against the other. The first half
  alone is the smaller choice.
- **Behaviour, as proposed:**
  1. A completion judges the compression of the parts that have bytes. An empty part neither sets it nor breaks
     it, and what is stored is what the same parts without it would give, but for the ETag and the last rule.
     Two parts with bytes whose compression differs are refused as today.
  2. Where the manifest's last rule is an empty part's after other parts, the count is that part's number, in
     `x-amz-mp-parts-count`, in ObjectParts and behind a composite checksum, whichever gateway wrote the
     object.
  3. GET and HEAD of that part's number answer 200, no bytes, no `Content-Range`, the object's ETag and the
     count. Its head is not looked for: a completion through rgw-go queues it for the garbage collector. A
     number past it is 400 InvalidPart, as today.
  4. GetObjectAttributes lists it last, with size 0 and no checksum, and pages to it.
  5. The object's bytes, ETag and stored form for an upload that completes today do not change, and no read
     costs a request more.
- **Not in it:** numbers with gaps, whose count stays radosgw's (#82424).
- **Specs,** on a cluster of each release, written and read through rgw-go and radosgw, plain and compressed,
  in the default class and another: the three shapes of the table; an empty last part made by UploadPartCopy;
  parts whose compression differs, with and without an empty last part; an object of the compressed shape read
  whole, by range, by part and copied, through radosgw too; a composite checksum; ObjectParts one part a page.

  Deliberate breaks: every part of type `none` let through; the empty part's type taken for the object's; the
  count raised for an upload of one part; the head of the empty part read.
- **s3-tests (PP-19):** an upload with an empty last part, plain and in a compressed class of the test cluster:
  the ETag's `-N`, the count, and a read of the last number, marked `fails_on_rgw`. The pin moves in the same
  task.
- **Exclusions and registry:** `docs/differences.md` gains one entry for both halves. The registry's entries
  "radosgw refuses to complete a compressed upload whose last part is empty" and "radosgw forgets an empty last
  part of a completed upload" take rgw-go's new answers.
- **PR:** one. **Brief:** about 25 lines.

### Task WP-65: a completion's 200 for an object without versions holds after the GC

Found on 2026-12-26 by WP-59, and shown by its fourth review to need no gateway that stopped.

- **Layer:** driver. **Cluster:** yes, both releases.
- **Files:** `completeLocked`, `Complete` (`internal/driver/mp_complete.go`), `lostUpload`, `vouch`, `ownParts`
  (`internal/driver/mp_twice.go`); their specs; `docs/differences.md`, "Beside a completion that stalled past its
  lock, CompleteMultipartUpload leaves one version of an upload"; `docs/ceph-upstream-bugs.md`, "A multipart
  completion whose meta object outlives its head write lets a retry or an abort delete the object's data".
- **Security boundary:** yes: the request path, and what keeps stored data. Adversarial review applies (PP-14).
- **What a client meets,** on a bucket never versioned or a suspended one: CompleteMultipartUpload answers 200, and
  the object reads 404 NoSuchKey once the GC has run, two hours later by default. Its head stands and is listed.
  Named versions do not lose data so since WP-59.
- **Cause:** the parts' objects have the one reference that the first removal takes, whoever's it is. A named
  version gets references of its own before its 200 (`ownParts`). The null version gets none, so a 200 for it rests
  on nobody having queued the parts, which rgw-go cannot see.
- **Four chains,** on both releases, on main before WP-59 as after it. A and B are the same with two radosgws
  alone:
  - **A. An upload that stands after its 200, with nothing stopped.** Parts sent again while a completion runs
    refuse its removal of the upload: 48 of 80 completions through a radosgw left the upload. The object is deleted,
    which queues the parts. The completion is sent again, through either gateway: 200, then 404, 48 of 48. Where
    rgw-go completed first, its record has rgw-go refuse the last step with 404 or 500 (0 of 40 lost); a radosgw
    reads no record, and answers 200.
  - **B. A gateway that stopped.** A radosgw stops after its head's write, or in its abort, before it removes the
    upload. After the first the object is deleted. A completion through either gateway: 200, then 404, 8 of 8 on
    each release.
  - **C. Two completions that cross, with nothing deleted.** One stalls after its head's write, or before it, until
    its lock lapsed. The other completes: its head replaces the first one's over the same parts, and queues them.
    Both answer 200, and the object reads 404.
  - **D. An abort that ran to its end, beside a completion.** An rgw-go stalls after its head's write until its lock
    lapsed. A radosgw aborts the upload, 204, which queues the parts and removes it. The rgw-go goes on, finds no
    upload, and answers 200, and the object reads 404.
- **To run chain A,** on a cluster of one's own, as the user that `make populate` made. Run so on 2026-12-26 on
  both releases, it gave 200, 200 and 404:

  ```sh
  make cluster-up RELEASE=squid && make populate RELEASE=squid && make rgw-go-up RELEASE=squid
  out=hack/rooket/out/squid; export ROOKET_NAME=rgw-go-squid AWS_DEFAULT_REGION=default
  export AWS_ACCESS_KEY_ID=$(jq -r '.users[0].access_key' $out/manifest.json)
  export AWS_SECRET_ACCESS_KEY=$(jq -r '.users[0].secret_key' $out/manifest.json)
  rgwgo=$(cat $out/rgw-go.endpoint)
  radosgw=http://$(rooket k -n rook-ceph get pods -l app=rook-ceph-rgw -o 'jsonpath={.items[0].status.podIP}')
  s3() { aws --endpoint-url "$1" --output text s3api "$2" --bucket wp65 "${@:3}"; }
  signed() { curl -s --aws-sigv4 aws:amz:default:s3 --user "$AWS_ACCESS_KEY_ID:$AWS_SECRET_ACCESS_KEY" "$@"; }
  head -c 5242880 /dev/zero >part1; echo x >part2; key=k$RANDOM
  s3 $rgwgo create-bucket
  id=$(s3 $rgwgo create-multipart-upload --key $key --query UploadId)
  one=$(s3 $rgwgo upload-part --key $key --upload-id $id --part-number 1 --body part1 --query ETag)
  two=$(s3 $rgwgo upload-part --key $key --upload-id $id --part-number 2 --body part2 --query ETag)
  parts="{\"Parts\":[{\"PartNumber\":1,\"ETag\":$one},{\"PartNumber\":2,\"ETag\":$two}]}"
  # Part 2 is sent again, the same bytes, 48 at a time, until the completion has answered.
  signed --parallel --parallel-max 48 -X PUT --data-binary @part2 -o /dev/null \
    "$rgwgo/wp65/$key?n=[1-1000000]&partNumber=2&uploadId=$id" &
  sleep 1
  s3 $radosgw complete-multipart-upload --key $key --upload-id $id --multipart-upload "$parts" --query ETag
  kill $!
  s3 $rgwgo list-parts --key $key --upload-id $id --query 'Parts[].Size' # the upload stands
  s3 $rgwgo delete-object --key $key
  s3 $rgwgo complete-multipart-upload --key $key --upload-id $id --multipart-upload "$parts" --query ETag # 200
  rooket k -n rook-ceph exec deploy/rook-ceph-tools -- radosgw-admin gc process --include-all \
    $(jq -r '"--rgw-realm=\(.realm) --rgw-zonegroup=\(.zonegroup) --rgw-zone=\(.zone)"' $out/manifest.json)
  signed -o /dev/null -w '%{http_code}\n' $rgwgo/wp65/$key # 404
  ```

  An upload that did not stand answers the second completion 500, and its `list-parts` 404: take the next key. Chain
  B is WP-59's specs "a completion that finds the null version of a radosgw that stopped before its removal of the
  upload", with the radosgw killed and the lapse left out. For chains C and D, `internal/testutil/cephtap` holds an
  rgw-go before the write of that number, and `internal/testutil/rgwpause` a radosgw:

  | Seed, part, history | Chain, on both releases |
  |---|---|
  | 206, 1, 14 | rgw-go holds before write 4; its lock lapses; a radosgw completes and is held before its head; its lock lapses; rgw-go goes on, 200; the radosgw goes on, 200 |
  | 202, 0, 13 | rgw-go holds before write 5; its lock lapses; a radosgw completes and is held before its removal of the upload; rgw-go goes on, 200; the radosgw goes on, 200 |
  | 206, 1, 29 | rgw-go holds before write 7; its lock lapses; a radosgw completes, 200; the GC runs; rgw-go goes on, 200; a retry, 200 |
  | 206, 0, 4 | rgw-go holds before write 2; its lock lapses; a radosgw is held before its head; rgw-go aborts the upload, 204; rgw-go goes on, 500; the radosgw goes on, 200; a retry through rgw-go, 200 |
  | 303, 1, 27 | rgw-go holds before write 6; its lock lapses; a radosgw aborts the upload, 204; rgw-go goes on, 200 |

  These are from the review's random histories: 1,260 on each release, seeds 201 to 209, parts 0 and 1, 35 of each
  on a bucket never versioned and a suspended one. 33 on each release lost an object that an rgw-go had answered 200
  for, and 8 more on Squid and 9 on Tentacle one that a radosgw alone had. At main of that day the same seeds lost
  32 and 34 that an rgw-go had answered for. Seed 303 is from a later run of 980 on each release. The
  repository has them in `internal/driver/null_histories_integration_test.go`. This runs a part of a seed, which fails
  with each loss and its chain where the driver is as it was before this task:

  ```sh
  make check-cluster RELEASE=squid PKGS=./internal/driver FOCUS='random histories .* versioning "", seed 206, part 1'
  ```
- **Behaviour:**
  1. An object that rgw-go answered a completion 200 for reads whole after the GC, whoever deleted, completed or
     aborted what before it, on every kind of bucket. Where rgw-go cannot see to that it answers an error, and the
     upload stands where it stood.
  2. Nothing of it stays stored once the object is deleted, or written over, and the GC has run.
  3. A radosgw may delete, replace or read the object at any time, and does so as it does today.
  4. The first completion of an upload whose lock stands sends no request more, as WP-59 left it. A completion sent
     again costs a request to each object of the parts once at most, not each time.
  5. The null version of a suspended bucket is one of several: what WP-59 keeps for the named versions beside it
     stays kept.
- **To settle by the task:**
  - Whether the null version can have references of its own as a named one has. Its head is replaced where a named
    version's never is, so two completions of one upload share the key's head, and each queues the other's parts
    under the other's tag. The one that a radosgw wrote has the tag of that radosgw's request.
  - What a radosgw's 200 is worth beside rgw-go. rgw-go cannot stop a radosgw from answering 200 for parts that are
    queued. The task says which of these it can prevent, and records the rest.
  - An indexless bucket, which shows no writes.
- **Seams:** none new.
- **Specs,** on real gateways of both releases, on a bucket never versioned and a suspended one: chain A with each
  gateway first and each second; chain B for the completion and the abort; the rows of chains C and D; each then
  with the GC, a read through both gateways, a delete and the GC again, after which nothing stays. A PUT and a copy
  over the object between the two completions. The number of writes of a completion sent again. The review's
  histories come into the repository with them, for `make check-cluster`, since its verdict rests on them (PP-70): no
  loss that rgw-go answered for in seeds 201 to 209 and 303.

  Deliberate breaks: the 200 for parts that are queued; references taken for the named versions alone; the reference
  the parts had before dropped, or kept, where the other completion still needs it, or none does; the references
  taken again for each completion that is sent.
- **s3-tests (PP-19):** chain A through one gateway, as far as a client can bring it about in a fixed time; if it
  cannot, none, and the task says so.
- **Exclusions and registry:** `docs/differences.md` drops the limit "The null version gets no references" for what
  is left of it; the registry entry's rgw-go line follows.
- **PR:** one. **Brief:** about 20 lines.

### Task WP-67: a write that a DELETE beats on a suspended bucket leaves no index entry pending

Found on 2026-12-28 by a schedule of two writers, and numbered here (PP-12).

- **Layer:** driver. **Cluster:** yes, both releases.
- **Files:** `ownEntry` (`internal/driver/entry_floor.go`), `settleRound` (`internal/driver/entry_turn.go`),
  `completePlain` (`internal/driver/headwrite.go`), `linkNull` (`internal/driver/put_versioned.go`), a spec in
  `internal/s3`; `docs/differences.md`; `docs/ceph-upstream-bugs.md`.
- **Security boundary:** yes: the request path. Adversarial review applies (PP-14).
- **Why:** on a bucket whose versioning is suspended, a DELETE that lands between the index prepare and the head
  write of a PutObject makes the write's condition false. The write answers 404 or 412, as it must, and cancels its
  op. A DELETE that lands after the head write of any write, and before its index completion, removes what was
  stored. Either way two index entries of the key keep the write's op for good. A radosgw's listing then repairs over the key's version
  marker, after which deletes of the null version answer 204 and remove nothing (the registry's "radosgw's listing
  repair of a null version's list entry overwrites or removes the key's version marker").
- **What was run** on 2026-12-29 on v19.2.7 and v20.2.4: `If-None-Match: *` over no object, and `If-Match` over an
  object older than the bucket's versioning, over a null version and over a named one. Each left both entries of the
  null delete marker pending. A write without conditions, a copy's included, that a DELETE precedes at its head
  write is stored after it, and its link replaces the marker: nothing stays pending. With the DELETE between the
  head write and the completion, a PutObject and a CopyObject leave both pending over no object, an object older
  than the versioning, a null version and a named one, and none over a delete marker.
- **What the review ran** on 2026-12-30, on both releases: a DELETE and then a PUT between the head write and the
  completion, or one PUT alone over a key whose current version is a null delete marker. The second PUT is what the
  key holds, as it must. The null version's list entry keeps the first write's op, and once a radosgw has listed the
  bucket, both gateways list the key twice.
- **Cause:** the class. `bucket_link_olh` makes the null delete marker of the null entry that it replaces, and
  `init_as_delete_marker` keeps that entry's pending ops
  ([cls_rgw.cc:1349-1357](https://github.com/ceph/ceph/blob/v19.2.7/src/cls/rgw/cls_rgw.cc#L1349-L1357),
  [cls_rgw.cc:1476-1484](https://github.com/ceph/ceph/blob/v20.2.4/src/cls/rgw/cls_rgw.cc#L1476-L1484)). A completion
  or a cancel then finds the null data's entry behind the version marker, never the delete marker's
  ([cls_rgw.cc:1047](https://github.com/ceph/ceph/blob/v19.2.7/src/cls/rgw/cls_rgw.cc#L1047),
  [cls_rgw.cc:1182](https://github.com/ceph/ceph/blob/v20.2.4/src/cls/rgw/cls_rgw.cc#L1182)). A link of the null
  version copies the pending ops of its instance entry to its list entry the same way
  ([cls_rgw.cc:1388-1427](https://github.com/ceph/ceph/blob/v19.2.7/src/cls/rgw/cls_rgw.cc#L1388-L1427),
  [cls_rgw.cc:1514-1554](https://github.com/ceph/ceph/blob/v20.2.4/src/cls/rgw/cls_rgw.cc#L1514-L1554)), and a
  completion never writes a list entry.
- **Decision:** the writer that ends an op ends it on the null delete marker, and on the null version's list entry, too. A delete that took the ops off as
  it links would leave those of a radosgw's delete.
- **Behaviour:**
  1. An op that is decided on the entry as read, which every cancel is, is taken from the null delete marker's entry
     and from its list entry as well, in one op that compares both. Whichever gateway sent the DELETE.
  2. A marker that changed meanwhile is read again. The ops of other writers stay on it.
  3. An entry that this release does not encode as it is stored is left. A shard whose reshard copies from a log is
     waited for.
  4. The completion of a write to a key without an OLH compares that there is still none, and no null delete marker,
     and a refused one is decided on the entries as read. A write to a key with one, whose data a DELETE took before
     its link, ends its op on the marker then.
  5. The same holds of the null version's own list entry, which another write's link wrote meanwhile.
  6. The answers do not change. A write that no DELETE beats sends no request more.
- **Seams:** none new.
- **Specs,** on a cluster of each release: each row of what was run, the DELETE sent by each gateway; two such writes
  that one DELETE beats; a second DELETE between the marker's read and the clearing op; a PutObject and a CopyObject
  over each of the five states with the DELETE before the completion; the same with a PUT, two PUTs, a DELETE and a
  PUT, a DELETE and two PUTs, and both twice; a DELETE whose removal is under way as the write would link. After
  each, no entry is pending, no listing names the key twice, a radosgw's listing changes nothing in the index, and the key can be written again. A radosgw's own
  write, which leaves both pending.

  Deliberate breaks: the marker not read; its list entry left; the op sent without its compare; every pending op of
  the marker taken; the completion sent without its compare; the op left where the write links nothing; the list
  entry written over where it differs, or not compared; an entry of a newer release written over; the shard written
  while a reshard copies it from its log.
- **s3-tests (PP-19):** none: a client cannot place the DELETE, and sees no difference in the answers.
- **Exclusions and registry:** `docs/differences.md`, "A versioned write awaits its index completion"; the registry
  entry's rgw-go line.
- **PR:** with WP-63. **Brief:** about 10 lines.

### Task WP-70: an aws-chunked upload that carries more data than its decoded length is refused

Numbered on 2026-12-30 by the review of WP-63's pull request (PP-12).

- **Layer:** auth. **Cluster:** yes, both releases.
- **Files:** `complete` (`internal/auth/chunked.go`), its unit specs, a spec in `internal/auth`;
  `docs/differences.md`; `docs/ceph-upstream-bugs.md`.
- **Security boundary:** yes: the frontend. Adversarial review applies (PP-14).
- **Why:** an upload whose chunks carry more than `x-amz-decoded-content-length` says was stored cut off at that
  length and answered 200, as radosgw stores it (registry, "radosgw does not check aws-chunked framing against
  x-amz-decoded-content-length"). With a length of 0 the object is empty. The client is told that its data is kept.
- **What was read of Amazon's:** the sources of the AWS SDK for Go v2 and botocore, and nothing else. Both send the
  length of the very data that they frame, so neither sends such an upload unless its file grows meanwhile, and neither
  names S3's answer to one. Amazon's documents of the streaming forms, its emulator suite and the source of its SDK for
  Java v2 were out of reach and were not read. So S3's answer is not established, for this or for a wrong signature on
  the final chunk. Whoever can read them checks both codes here against them.
- **Decision:** refuse it with 400 InvalidArgument, what rgw-go answers chunks that carry less than the length, and
  store nothing. The signature that a final chunk declares stays uncompared once the length is delivered, as it was:
  without Amazon's documents, a rule for it would be a guess. A payload that sends no length has it compared already.
- **Behaviour:**
  1. Chunks that go on past the length are refused in every form of payload, whether the chunk that reaches the
     length goes on or another follows it, a length of 0 included. The error comes in place of the body's end, so
     no op stores what it has read.
  2. Nothing past the length is delivered, and nothing past the next chunk's header is read.
  3. A body that ends right at the length without a final chunk is judged as before.
- **Specs,** on a cluster of each release: PutObject and UploadPart in the three forms, with lengths of 0, 1, 5 and
  10 of 11 bytes in chunks of 1, 5 and 11, by Content-Length and chunked; the same data with its own length. Unit
  specs of the reader's data, error and trailers. Deliberate breaks: the chunk that goes on let through; the chunk
  that follows let through.
- **s3-tests (PP-19):** a PutObject and an UploadPart whose chunks go on past the length are refused and store nothing.
- **Exclusions and registry:** `docs/differences.md`, "aws-chunked framing is read strictly"; the registry entry's
  rgw-go line.
- **PR:** with WP-63. **Brief:** about 10 lines.

## Defects

The report's §6 table, carried with class and status. Every entry is new and unreproduced,
derived from the source at v20.2.4 (Squid has no checksum code) unless the row says otherwise.
The task named last in a row budgets the cluster reproduction (PP-11) and runs the prior-art
search before any filing.

| # | Defect | Class | Status | rgw-go's choice | Tasks |
|---|---|---|---|---|---|
| 1 | CompleteMultipartUpload combines the wrong parts: `try_sum_part_cksums` pages `list_parts` by the request's part count and keeps only the last page ([rgw_op.cc:7068-7092](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_op.cc#L7068-L7092), [rgw_sal_rados.cc:4193](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/driver/rados/rgw_sal_rados.cc#L4193)), then combines every part of it. `complete` refuses any completion whose parts are not the uploaded ones ([rgw_sal_rados.cc:4319-4342](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/driver/rados/rgw_sal_rados.cc#L4319-L4342)), so a successful one names every part and the page holds them all. Without a race the effect is error precedence, on an upload with a checksum type and a completion naming fewer or other parts than were uploaded: InvalidRequest when a part of the last page has no checksum or another type ([rgw_op.cc:7108-7114](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_op.cc#L7108-L7114), [rgw_op.cc:7121-7131](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_op.cc#L7121-L7131)); else BadDigest when a supplied value is present and is not a prefix match of the last page's combination ([rgw_op.cc:7317-7336](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_op.cc#L7317-L7336)); otherwise `complete`'s InvalidPart, which is due in every case ([rgw_sal_rados.cc:4319-4324](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/driver/rados/rgw_sal_rados.cc#L4319-L4324)). A stored wrong FULL_OBJECT checksum, which an SDK validating on GET refuses, needs a part upload racing the completion between `try_sum_part_cksums` and `complete` ([rgw_op.cc:7273-7282](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_op.cc#L7273-L7282), [rgw_op.cc:7366-7369](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_op.cc#L7366-L7369)). Squid has no checksum code. | S3-correctness (error precedence; integrity metadata wrong only under a race; data intact) | unreproduced | WD-4: exactly the named parts, matched before they are combined | WP-9, WP-14 |
| 2 | `CombinerFactory` ignores the upload's flags ([rgw_cksum.cc:145-155](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_cksum.cc#L145-L155)), so a CRC upload created COMPOSITE gets a full-object CRC. Also on main at the pin ([rgw_cksum.cc:147-157](https://github.com/ceph/ceph/blob/f6f2529dd9efccf7710c8a2b561e5a2ab9d48bd3/src/rgw/rgw_cksum.cc#L147-L157)). | S3-correctness | unreproduced | WD-1: the composite | WP-2, WP-9, WP-14 |
| 3 | A single-part CRC upload is reported COMPOSITE: its combined record keeps the part's flags without V2 ([rgw_cksum_pipe.h:187-191](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_cksum_pipe.h#L187-L191), [rgw_cksum.cc:129-142](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_cksum.cc#L129-L142)). | S3-correctness | unreproduced | WD-1: `V2\|COMBINED\|FULL_OBJECT` | WP-2, WP-14 |
| 4 | Two CRC64NVME checks are skipped: completion's supplied value is never compared ([rgw_cksum_pipe.h:120-136](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_cksum_pipe.h#L120-L136)), nor a part's value sent without an algorithm header ([rgw_cksum_pipe.h:33-63](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_cksum_pipe.h#L33-L63)). main adds no case (to verify in WP-14). | S3-correctness (integrity check skipped) | unreproduced | compare for every type (WD-4, rule 7 of WP-6) | WP-6, WP-9, WP-14 |
| 5 | A `partNumber` GET with checksum mode renders the part's checksum as `<armor>-<parts>` with COMPOSITE ([rgw_rest_s3.cc:548-586](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_rest_s3.cc#L548-L586)). main renders it bare ([rgw_rest_s3.cc:569-608](https://github.com/ceph/ceph/blob/f6f2529dd9efccf7710c8a2b561e5a2ab9d48bd3/src/rgw/rgw_rest_s3.cc#L569-L608)), and s3-tests expect that. | S3-correctness | unreproduced | WD-5: main's rule; known differences | WP-12, WP-13, WP-14 |
| 6 | A checksum value without an algorithm header is stored without any checksum and never verified ([rgw_cksum_pipe.cc:46-72](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_cksum_pipe.cc#L46-L72)). | S3-correctness (integrity check skipped) | unreproduced | WD-2: infer and verify | WP-6, WP-14 |
| 7 | Completion accepts a supplied checksum that only starts with the computed one ([rgw_op.cc:7317-7334](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_op.cc#L7317-L7334)). | S3-correctness, minor | unreproduced | WD-4: exact, or a composite without `-N` | WP-9, WP-14 |
| 8 | ListParts never reports `ChecksumAlgorithm`: it reads the meta object's `user.rgw.cksum`, which nothing writes ([rgw_rest_s3.cc:4695-4698](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_rest_s3.cc#L4695-L4698), [rgw_op.cc:7617-7630](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_op.cc#L7617-L7630)). | S3-correctness, minor | unreproduced | WD-7: from `multipart_upload_info` | WP-12, WP-13, WP-14 |
| 9 | `Cksum::decode` copies a stored digest size of up to 65535 bytes into a 64-byte array ([rgw_cksum.h:268-281](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_cksum.h#L268-L281)), and a v20.2.4 gateway indexes its nine-entry table with any stored type ([rgw_cksum.h:147-149](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_cksum.h#L147-L149)), which main's types 9 to 11 overrun in a mixed v20 and v21 zone. | security (memory safety), privileged: a RADOS writer of the attr, or a newer radosgw | unreproduced | refuse both on read, never write either (D21, Review Focus 4); no exclusion; sent to the rgw-bug-reproduction session | WP-1, WP-6, WP-8 |
| 10 | `?layout` ignores `dump_obj_layout`'s error and answers 200 with a truncated `{"result":{...}}` ([rgw_rest_s3.cc:4879-4896](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_rest_s3.cc#L4879-L4896), [rgw_rest_s3.cc:4368-4385](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_rest_s3.cc#L4368-L4385)). Both tags. | cosmetic | unreproduced | WD-12: answer the error | WP-21, WP-24 |
| 11 | An otp put with `step_size` 0 makes every later check fault the OSD on a divide (registry, "cls_otp divides by a stored step_size that is never validated", #80948). Both tags. | security (DoS, admin-only) | reproduced in userspace only (registry) | WD-13: refuse it; update the registry's rgw-go line | WP-19 |
| 12 | A device's replay state, `last_checks` and `last_success`, lives in each zone's otp object and is never synced. The metadata document holds only `devices` ([rgw_otp.cc:47-49](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/driver/rados/rgw_otp.cc#L47-L49), [rgw_otp.cc:24-26](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/driver/rados/rgw_otp.cc#L24-L26)), each an `otp_info_t` ([cls_otp_types.cc:30-71](https://github.com/ceph/ceph/blob/v19.2.7/src/cls/otp/cls_otp_types.cc#L30-L71), [cls_otp_types.cc:30-71](https://github.com/ceph/ceph/blob/v20.2.4/src/cls/otp/cls_otp_types.cc#L30-L71)), `otp_get` answers only the device ([cls_otp.cc:439](https://github.com/ceph/ceph/blob/v19.2.7/src/cls/otp/cls_otp.cc#L439), [cls_otp.cc:439](https://github.com/ceph/ceph/blob/v20.2.4/src/cls/otp/cls_otp.cc#L439)), and a check, which reads the local zone's object, writes no metadata log entry ([svc_cls.cc:32-63](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/services/svc_cls.cc#L32-L63), [svc_cls.cc:32-63](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/services/svc_cls.cc#L32-L63)). So a TOTP accepted at one zone is accepted once more at each other zone inside its window, which RFC 6238 section 5.2 forbids (registry, "radosgw's otp replay state stays in the zone that recorded it"). Both tags. | security (possible), low: a replay needs the user's credentials and an observed code | unreproduced: it needs two zones | keep it: the stored form, the document and the sync are radosgw's; WP-19 updates the entry's rgw-go line | WP-19 |
| 13 | `otp_set`'s `parse_seed` declares a stack array as long as each seed, which nothing bounds below the OSD's 90 MiB write limit (registry, "cls_otp's otp_set puts an array as long as the seed on the OSD's stack"). Both tags; fixed on main, in v21.0.1 and later. | security (possible): DoS, admin-only | unreproduced | WD-15: refuse a seed longer than 1024 bytes; update the registry's rgw-go line | WP-19 |
| 14 | An otp put that drops a device keeps its id in `header`. The put removes and recreates the object and calls `otp_set` in one op, and `otp_set` reads the committed header ([svc_cls.cc:188-216](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/services/svc_cls.cc#L188-L216), [svc_cls.cc:188-216](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/services/svc_cls.cc#L188-L216); [cls_otp.cc:301-348](https://github.com/ceph/ceph/blob/v19.2.7/src/cls/otp/cls_otp.cc#L301-L348), [cls_otp.cc:301-348](https://github.com/ceph/ceph/blob/v20.2.4/src/cls/otp/cls_otp.cc#L301-L348); registry, "radosgw's otp metadata put keeps a dropped device's id in the otp header"). Every later `get_all` fails with ENOENT, and metadata sync then removes the user's otp object on the peer zones. Both tags. | data corruption | unreproduced | WD-17: the put's raw `header` write; exclusion | WP-17, WP-19, WP-24 |
| 15 | `?layout` writes a retained cloud-tier head's manifest, whose tier config holds the tier's S3 access key and secret, to any holder of `admin=read`: `RGWZoneGroupPlacementTierS3::dump` writes both unmasked ([rgw_zone.cc:966-979](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_zone.cc#L966-L979), [rgw_zone.cc:1006-1019](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_zone.cc#L1006-L1019)). The head survives the transition only on a tier with the non-default `retain_head_object`, and never for a versioning-enabled bucket's current version; registry, "radosgw's ?layout hands a cloud tier's S3 secret to any holder of admin=read". Both tags and main. | security (possible): credential disclosure to `admin=read`, conditional on `retain_head_object` | unreproduced | mask the secret (spec §8); exclusion "`?layout` masks a cloud tier's S3 secret"; WP-20b masks the period path; sent to the rgw-bug-reproduction session | WP-20, WP-21, WP-24 |

Not defects, recorded so no task re-derives them:
- `?layout` checks only the `admin` cap, by design.
- An otp put does not reset a device's replay state: `otp_set` reads the stored records across
  the op's remove ([PrimaryLogPG.cc:7779-7800](https://github.com/ceph/ceph/blob/v19.2.7/src/osd/PrimaryLogPG.cc#L7779-L7800), [PrimaryLogPG.cc:7856-7877](https://github.com/ceph/ceph/blob/v20.2.4/src/osd/PrimaryLogPG.cc#L7856-L7877)). The report's row 12 assumed it did.
- An otp put changes no user record; `radosgw-admin mfa create` writes both the device and the
  user's `mfa_ids` ([rgw_admin.cc:10791-10856](https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_admin.cc#L10791-L10856)).
- An algorithm header with no value header and no trailer stores the computed checksum
  unverified, as the AWS SDKs' flow expects.
- RGWEnv's map compares keys case-insensitively ([rgw_common.h:494](https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_common.h#L494)), so a
  lower-case algorithm value still finds its value header.

Existing registry entries this unit meets:
- "radosgw's ObjectParts gives a part without a checksum the checksum of the part before it":
  not reproduced (WP-12).
- "compressor_zlib_winsize 8 writes zlib blocks radosgw cannot read back": WP-4 writes such a
  winsize's blocks with message 15 (WD-9).
