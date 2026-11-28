package meta_test

import (
	"encoding/binary"
	"reflect"
	"testing"

	"github.com/jhoblitt/rgw-go/internal/denc"
	"github.com/jhoblitt/rgw-go/internal/denc/fuzztest"
	"github.com/jhoblitt/rgw-go/internal/meta"
)

// decoders are the package's decoders, each under ceph-dencoder's name for
// its type where the type has goldens. FuzzDecoders' corpus names a decoder
// by its index here: append, never reorder.
var decoders = []fuzztest.Target{
	fuzztest.Of("RGWAccountInfo", meta.DecodeAccountInfo),
	fuzztest.Of("RGWBucketEnt", meta.DecodeBucketEnt),
	fuzztest.Of("RGWBucketEntryPoint", meta.DecodeBucketEntryPoint),
	fuzztest.Of("rgw_bucket", meta.DecodeBucketID),
	fuzztest.Of("RGWBucketInfo", meta.DecodeBucketInfo),
	fuzztest.Of("IndexNormalLayout", meta.DecodeIndexNormalLayout),
	fuzztest.Of("IndexLayout", meta.DecodeIndexLayout),
	fuzztest.Of("IndexLayoutGen", meta.DecodeIndexLayoutGen),
	fuzztest.Of("IndexLogLayout", meta.DecodeIndexLogLayout),
	fuzztest.Reads("FIFOLogLayout", meta.DecodeFIFOLogLayout),
	fuzztest.Of("LogLayout", meta.DecodeLogLayout),
	fuzztest.Of("LogLayoutGen", meta.DecodeLogLayoutGen),
	fuzztest.Of("BucketLayout", meta.DecodeBucketLayout),
	fuzztest.Of("RGWCacheNotifyInfo", meta.DecodeCacheNotifyInfo),
	fuzztest.Of("ObjectCacheInfo", meta.DecodeObjectCacheInfo),
	fuzztest.Of("ObjectMetaInfo", meta.DecodeObjectMetaInfo),
	fuzztest.Of("RGWCompressionInfo", meta.DecodeCompressionInfo),
	fuzztest.Of("CompressionBlock", meta.DecodeCompressionBlock),
	fuzztest.Of("JSONFormattable", meta.DecodeJSONFormattable),
	fuzztest.Of("RGWObjManifest", meta.DecodeManifest),
	fuzztest.Of("RGWObjManifestPart", meta.DecodeManifestPart),
	fuzztest.Of("RGWObjManifestRule", meta.DecodeManifestRule),
	fuzztest.Of("RGWObjTier", meta.DecodeObjTier),
	fuzztest.Of("RGWUploadPartInfo", meta.DecodeUploadPartInfo),
	fuzztest.Of("multipart_upload_info", meta.DecodeMultipartUploadInfo),
	fuzztest.Of("ObjectRetention", meta.DecodeObjectRetention),
	fuzztest.Of("ObjectLegalHold", meta.DecodeObjectLegalHold),
	fuzztest.Of("DefaultRetention", meta.DecodeDefaultRetention),
	fuzztest.Of("ObjectLockRule", meta.DecodeObjectLockRule),
	fuzztest.Of("RGWObjectLock", meta.DecodeObjectLock),
	fuzztest.Of("ObjKey", meta.DecodeObjKey),
	fuzztest.Of("rgw_obj", meta.DecodeObj),
	fuzztest.Of("obj_version", meta.DecodeObjVersion),
	fuzztest.Of("RGWOLHInfo", meta.DecodeOLHInfo),
	fuzztest.Of("RGWOLHPendingInfo", meta.DecodeOLHPendingInfo),
	fuzztest.OfFunc("OwnerConverted", meta.DecodeOwnerConverted, func(e *denc.Encoder, o meta.Owner, r denc.Release) { o.EncodeConverted(e, r) }),
	fuzztest.OfFunc("OwnerVersioned", meta.DecodeOwnerVersioned, func(e *denc.Encoder, o meta.Owner, r denc.Release) { o.EncodeVersioned(e, r) }),
	fuzztest.Of("RGWPeriod", meta.DecodePeriod),
	fuzztest.Of("PeriodMap", meta.DecodePeriodMap),
	fuzztest.Of("PeriodConfig", meta.DecodePeriodConfig),
	fuzztest.Of("RateLimitInfo", meta.DecodeRateLimitInfo),
	fuzztest.Of("RGWPeriodLatestEpochInfo", meta.DecodePeriodLatestEpochInfo),
	fuzztest.Of("rgw_placement_rule", meta.DecodePlacementRule),
	fuzztest.Of("rgw_pool", meta.DecodePool),
	fuzztest.Of("RGWQuotaInfo", meta.DecodeQuota),
	fuzztest.Of("rgw_raw_obj", meta.DecodeRawObj),
	fuzztest.Of("RGWRealm", meta.DecodeRealm),
	fuzztest.Of("RGWNameToId", meta.DecodeNameToID),
	fuzztest.Of("DefaultSystemMetaObjInfo", meta.DecodeDefaultSystemMetaObjInfo),
	fuzztest.OfFunc("Time", meta.DecodeTime, func(e *denc.Encoder, t meta.Time, _ denc.Release) { t.Encode(e) }),
	fuzztest.Of("RGWAccessKey", meta.DecodeAccessKey),
	fuzztest.Of("RGWSubUser", meta.DecodeSubUser),
	fuzztest.Of("RGWUserCaps", meta.DecodeCaps),
	fuzztest.Of("RGWUserInfo", meta.DecodeUserInfo),
	fuzztest.Of("RGWUID", meta.DecodeUID),
	fuzztest.Of("UserObject", meta.DecodeUserObject),
	fuzztest.Of("rgw_user", meta.DecodeUserID),
	fuzztest.Of("RedirectInfo", meta.DecodeRedirectInfo),
	fuzztest.Of("RoutingRedirect", meta.DecodeRoutingRedirect),
	fuzztest.Of("RoutingCondition", meta.DecodeRoutingCondition),
	fuzztest.Of("RoutingRule", meta.DecodeRoutingRule),
	fuzztest.Of("RoutingRules", meta.DecodeRoutingRules),
	fuzztest.Of("WebsiteConf", meta.DecodeWebsiteConf),
	fuzztest.Of("RGWZoneGroup", meta.DecodeZoneGroup),
	fuzztest.Of("RGWZone", meta.DecodeZone),
	fuzztest.Of("RGWZoneGroupPlacementTarget", meta.DecodeZoneGroupPlacementTarget),
	fuzztest.Of("ZoneGroupPlacementTier", meta.DecodeZoneGroupPlacementTier),
	fuzztest.Of("ZoneGroupPlacementTierS3", meta.DecodeZoneGroupPlacementTierS3),
	fuzztest.Of("TierACLMapping", meta.DecodeTierACLMapping),
	fuzztest.Of("ZoneGroupTierS3Glacier", meta.DecodeZoneGroupTierS3Glacier),
	fuzztest.Of("rgw_sync_policy_info", meta.DecodeSyncPolicy),
	fuzztest.Of("RGWZoneParams", meta.DecodeZoneParams),
	fuzztest.Of("RGWZonePlacementInfo", meta.DecodeZonePlacementInfo),
	fuzztest.Of("RGWZoneStorageClasses", meta.DecodeZoneStorageClasses),
	fuzztest.Of("RGWZoneStorageClass", meta.DecodeZoneStorageClass),
}

// rules are what the package's types lose between a decode and an encode, by
// design: each decoder reads main's struct version, and each encoder writes
// the one its release does.
var rules = &fuzztest.Rules{
	Dropped: map[reflect.Type]func(any, denc.Release) []string{
		// min_num_shards is Tentacle's struct version 2.
		reflect.TypeFor[meta.IndexNormalLayout](): fuzztest.SquidFields("MinNumShards"),
		// judge_reshard_lock_time is Tentacle's struct version 3.
		reflect.TypeFor[meta.BucketLayout](): fuzztest.SquidFields("JudgeReshardLockTime"),
		// Only a Normal index's layout is encoded, though RGWBucketInfo
		// before version 22 stored the shard count of any.
		reflect.TypeFor[meta.IndexLayout](): func(v any, _ denc.Release) []string {
			if l, ok := v.(meta.IndexLayout); ok && l.Type != meta.IndexNormal {
				return []string{"Normal"}
			}
			return nil
		},
		// The list and delete limits are main's struct version 2.
		reflect.TypeFor[meta.RateLimitInfo](): fuzztest.Fields("MaxListOps", "MaxDeleteOps"),
		// rgw_bucket::encode writes the explicit placement only when its
		// data pool is set, though a version below 10 stored each pool alone.
		reflect.TypeFor[meta.BucketID](): func(v any, _ denc.Release) []string {
			if b, ok := v.(meta.BucketID); ok && b.ExplicitPlacement.DataPool.Name == "" {
				return []string{"ExplicitPlacement"}
			}
			return nil
		},
		// A part's checksum is Tentacle's struct version 6, and an upload's
		// checksum type and flags its versions 3 and 4.
		reflect.TypeFor[meta.UploadPartInfo]():      fuzztest.SquidFields("Cksum"),
		reflect.TypeFor[meta.MultipartUploadInfo](): fuzztest.SquidFields("CksumType", "CksumFlags"),
		// An entry point from before version 8 is a bucket info, which no
		// release writes back.
		reflect.TypeFor[meta.BucketEntryPoint](): fuzztest.Fields("HasBucketInfo", "OldBucketInfo"),
		// to_str leaves STANDARD out, so it decodes as no storage class.
		reflect.TypeFor[meta.PlacementRule](): func(v any, _ denc.Release) []string {
			if p, ok := v.(meta.PlacementRule); ok && p.StorageClass == meta.StorageClassStandard {
				return []string{"StorageClass"}
			}
			return nil
		},
		reflect.TypeFor[meta.BucketInfo](): func(v any, _ denc.Release) []string {
			b, ok := v.(meta.BucketInfo)
			if !ok {
				return nil
			}
			var out []string
			// A bucket with object lock on and no stored lock, as one from
			// before version 20 is, is written with RGWObjectLock's defaults.
			if b.ObjLock == nil && b.ObjLockEnabled() {
				out = append(out, "ObjLock")
			}
			// A sync policy without groups is written as none.
			if p := b.SyncPolicy; p != nil && (len(p) < 10 || binary.LittleEndian.Uint32(p[6:]) == 0) {
				out = append(out, "SyncPolicy")
			}
			return out
		},
		// The location constraint and the by-bucket targets are main's
		// struct version 3.
		reflect.TypeFor[meta.ZoneGroupPlacementTierS3](): fuzztest.Fields("LocationConstraint", "TargetByBucket", "TargetByBucketPrefix"),
		reflect.TypeFor[meta.ZoneParams](): func(_ any, r denc.Release) []string {
			// The vector pool is main's struct version 19.
			out := []string{"VectorPool"}
			if r == denc.Squid {
				// The restore, dedup and bucket logging pools are Tentacle's
				// struct versions 16 to 18; a decode without them names
				// each after the zone or its log pool.
				out = append(out, "RestorePool", "DedupPool", "BucketLoggingPool")
			}
			return out
		},
		reflect.TypeFor[meta.ZoneGroupPlacementTier](): func(v any, r denc.Release) []string {
			// retain_current_version is main's struct version 5.
			out := []string{"RetainCurrentVersion"}
			if t, ok := v.(meta.ZoneGroupPlacementTier); ok && r == denc.Squid {
				// Squid writes struct version 1: no read-through or glacier
				// fields, and the S3 config for cloud-s3 alone.
				out = append(out, "AllowReadThrough", "ReadThroughRestoreDays", "RestoreStorageClass", "S3Glacier")
				if t.TierType == meta.TierTypeCloudS3Glacier {
					out = append(out, "S3")
				}
			}
			return out
		},
	},
	Unstable: map[reflect.Type]func(any) bool{
		// An unfixed finding (fuzz_findings_test.go, "a log layout of main's
		// FIFO type without a payload"): a FIFO log encodes as its type
		// alone, which DecodeLogLayout does not read. Its fix removes this.
		reflect.TypeFor[meta.LogLayout](): func(v any) bool {
			l, ok := v.(meta.LogLayout)
			return ok && l.Type == meta.LogFIFO
		},
	},
}

// FuzzDecoders decodes arbitrary bytes with one of the package's decoders,
// under fuzztest.Codec.Check's properties: the decode reads no more than it
// was given, allocates in proportion to it, and fails only with denc's errors;
// a value it accepts encodes, on both releases, to bytes that decode whole,
// to that value, and encode to themselves. The goldens seed it. go test runs
// the seeds; go test -fuzz=FuzzDecoders explores from them.
func FuzzDecoders(f *testing.F) {
	fuzztest.Run(f, "testdata", decoders, rules)
}
