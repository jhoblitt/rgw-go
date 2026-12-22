package rgw_test

import (
	"errors"
	"reflect"
	"strings"
	"testing"

	"github.com/jhoblitt/rgw-go/internal/cls/rgw"
	"github.com/jhoblitt/rgw-go/internal/denc"
	"github.com/jhoblitt/rgw-go/internal/denc/fuzztest"
)

// decoders are the package's decoders, each under ceph-dencoder's name for
// its type where the type has goldens. FuzzDecoders' corpus names a decoder
// by its index here: append, never reorder.
var decoders = []fuzztest.Target{
	fuzztest.Of("rgw_cls_bi_entry", rgw.DecodeBIEntry),
	fuzztest.Of("rgw_cls_bi_get_op", rgw.DecodeBIGetOp),
	fuzztest.Of("rgw_cls_bi_get_ret", rgw.DecodeBIGetRet),
	fuzztest.Of("cls_rgw_guard_bucket_resharding_op", rgw.DecodeGuardOp),
	fuzztest.Of("cls_rgw_set_bucket_resharding_op", rgw.DecodeSetReshardingOp),
	fuzztest.Of("rgw_cls_tag_timeout_op", rgw.DecodeTagTimeoutOp),
	fuzztest.Of("rgw_cls_obj_prepare_op", rgw.DecodePrepareOp),
	fuzztest.Of("rgw_cls_obj_complete_op", rgw.DecodeCompleteOp),
	fuzztest.Of("rgw_cls_list_op", rgw.DecodeListOp),
	fuzztest.Of("rgw_cls_list_ret", rgw.DecodeListRet),
	fuzztest.Of("rgw_cls_check_index_ret", rgw.DecodeCheckIndexRet),
	fuzztest.Of("MPUploadPartInfoUpdateOp", rgw.DecodeMPUploadPartInfoUpdateOp),
	fuzztest.Of("rgw_cls_obj_remove_op", rgw.DecodeObjRemoveOp),
	fuzztest.Of("rgw_cls_obj_store_pg_ver_op", rgw.DecodeStorePGVerOp),
	fuzztest.Of("rgw_cls_obj_check_attrs_prefix", rgw.DecodeCheckAttrsPrefixOp),
	fuzztest.Of("CheckMtimeOp", rgw.DecodeCheckMtimeOp),
	fuzztest.Of("rgw_cls_link_olh_op", rgw.DecodeLinkOLHOp),
	fuzztest.Of("rgw_cls_unlink_instance_op", rgw.DecodeUnlinkInstanceOp),
	fuzztest.Of("rgw_cls_read_olh_log_op", rgw.DecodeReadOLHLogOp),
	fuzztest.Of("rgw_cls_read_olh_log_ret", rgw.DecodeReadOLHLogRet),
	fuzztest.Of("rgw_cls_trim_olh_log_op", rgw.DecodeTrimOLHLogOp),
	fuzztest.Of("rgw_cls_bucket_clear_olh_op", rgw.DecodeClearOLHOp),
	fuzztest.Of("rgw_cls_usage_log_add_op", rgw.DecodeUsageAddOp),
	fuzztest.Of("rgw_cls_usage_log_read_op", rgw.DecodeUsageReadOp),
	fuzztest.Of("rgw_cls_usage_log_read_ret", rgw.DecodeUsageReadRet),
	fuzztest.Of("rgw_cls_usage_log_trim_op", rgw.DecodeUsageTrimOp),
	fuzztest.Of("cls_rgw_obj", rgw.DecodeGCObj),
	fuzztest.OfFunc("cls_rgw_obj_chain", rgw.DecodeGCObjChain, rgw.EncodeGCObjChain),
	fuzztest.Of("cls_rgw_gc_obj_info", rgw.DecodeGCObjInfo),
	fuzztest.Of("cls_rgw_gc_set_entry_op", rgw.DecodeGCSetEntryOp),
	fuzztest.Of("cls_rgw_gc_list_op", rgw.DecodeGCListOp),
	fuzztest.Of("cls_rgw_gc_list_ret", rgw.DecodeGCListRet),
	fuzztest.Of("cls_rgw_gc_remove_op", rgw.DecodeGCRemoveOp),
	fuzztest.Of("cls_rgw_gc_defer_entry_op", rgw.DecodeGCDeferEntryOp),
	fuzztest.Of("rgw_bucket_dir_entry_meta", rgw.DecodeDirEntryMeta),
	fuzztest.Of("rgw_bucket_pending_info", rgw.DecodePendingInfo),
	fuzztest.Of("rgw_bucket_dir_entry", rgw.DecodeDirEntry),
	fuzztest.Of("rgw_bucket_category_stats", rgw.DecodeCategoryStats),
	fuzztest.Of("cls_rgw_bucket_instance_entry", rgw.DecodeInstanceEntry),
	fuzztest.Of("rgw_bucket_dir_header", rgw.DecodeDirHeader),
	fuzztest.Of("rgw_bucket_dir", rgw.DecodeDir),
	fuzztest.Of("cls_rgw_obj_key", rgw.DecodeObjKey),
	fuzztest.Of("rgw_bucket_entry_ver", rgw.DecodeEntryVer),
	fuzztest.Of("cls_rgw_lc_entry", rgw.DecodeLCEntry),
	fuzztest.Of("cls_rgw_lc_obj_head", rgw.DecodeLCHead),
	fuzztest.Of("LCGetEntryOp", rgw.DecodeLCGetEntryOp),
	fuzztest.Of("cls_rgw_lc_get_entry_ret", rgw.DecodeLCGetEntryRet),
	fuzztest.Of("cls_rgw_lc_set_entry_op", rgw.DecodeLCSetEntryOp),
	fuzztest.Of("LCRmEntryOp", rgw.DecodeLCRmEntryOp),
	fuzztest.Of("LCGetNextEntryOp", rgw.DecodeLCGetNextEntryOp),
	fuzztest.Of("LCGetNextEntryRet", rgw.DecodeLCGetNextEntryRet),
	fuzztest.Of("LCPutHeadOp", rgw.DecodeLCPutHeadOp),
	fuzztest.Of("LCGetHeadRet", rgw.DecodeLCGetHeadRet),
	fuzztest.Of("LCListEntriesOp", rgw.DecodeLCListEntriesOp),
	fuzztest.Of("LCListEntriesRet", rgw.DecodeLCListEntriesRet),
	fuzztest.Of("rgw_bucket_olh_log_entry", rgw.DecodeOLHLogEntry),
	fuzztest.Of("rgw_bucket_olh_entry", rgw.DecodeOLHEntry),
	fuzztest.Of("rgw_usage_data", rgw.DecodeUsageData),
	fuzztest.Of("rgw_s3select_usage_data", rgw.DecodeS3SelectUsage),
	fuzztest.Of("rgw_usage_log_entry", rgw.DecodeUsageLogEntry),
	fuzztest.Of("rgw_usage_log_info", rgw.DecodeUsageLogInfo),
	fuzztest.Of("rgw_user_bucket", rgw.DecodeUserBucket),
	fuzztest.Of("rgw_cls_bi_list_op", rgw.DecodeBIListOp),
	fuzztest.Of("rgw_cls_bi_list_ret", rgw.DecodeBIListRet),
}

// packedTruncates reports a packed value encode_packed_val truncates to 0
// (docs/ceph-upstream-bugs.md, "cls_rgw encodes a packed value of exactly
// 65536 as 0"), whose encoding therefore decodes to another value.
func packedTruncates(v uint64) bool { return v == 0x10000 }

// rules are what the package's types lose between a decode and an encode, by
// design.
var rules = &fuzztest.Rules{
	Dropped: map[reflect.Type]func(any, denc.Release) []string{
		// Only main writes struct version 8; Squid and Tentacle write 7.
		reflect.TypeFor[rgw.DirEntryMeta](): fuzztest.Fields("RestoreStatus", "RestoreExpiryDate"),
		// The struct_v a request arrived at, which no encoding carries.
		reflect.TypeFor[rgw.LCListEntriesOp](): fuzztest.Fields("Version"),
		// reshardlog_entries is Tentacle's struct version 8.
		reflect.TypeFor[rgw.DirHeader](): fuzztest.SquidFields("ReshardLogEntries"),
	},
	Unstable: map[reflect.Type]func(any) bool{
		reflect.TypeFor[rgw.EntryVer](): func(v any) bool {
			e, ok := v.(rgw.EntryVer)
			return ok && (packedTruncates(uint64(e.Pool)) || packedTruncates(e.Epoch)) //nolint:gosec // the encoder's own cast
		},
		reflect.TypeFor[rgw.DirEntry](): func(v any) bool {
			e, ok := v.(rgw.DirEntry)
			return ok && packedTruncates(e.IndexVer)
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

// FuzzListIndexKey reads an arbitrary omap key as bucket_list reads a
// plain-namespace key, and writes and reads back a version's list key. A key
// that does not read fails with ErrMalformed, the class's EIO, and one that
// reads names the bytes before its first NUL. The list key of a version
// whose epoch fits 32 bits reads back as that version, and sorts before the
// list key of the same version at any older epoch, so that a name's newer
// versions list first; from 2^32 the class writes a key it cannot read
// (DecreasingStr), which is reproduced. go test runs the seeds; go test
// -fuzz=FuzzListIndexKey explores from them.
func FuzzListIndexKey(f *testing.F) {
	for _, key := range []string{
		"", "plain", "name\x00v913\x00iinst", "a\x00", "a\x00x", "\x00", "a\x00vabc\x00i1", "a\x00v 12\x00ii",
		"a\x00v-5\x00", "a\x00v99999999999999999999\x00i", "a\x00i1\x00i2",
	} {
		f.Add(key, "name", "instance", uint64(0), uint64(1))
	}
	for _, epoch := range []uint64{0, 0xf, 0x10, 0xff, 0x100, 0xfff, 0x1000, 0xffff, 0x10000, 0xffffffff, 1 << 32, 1 << 63, 1<<64 - 1} {
		f.Add("", "name", "", epoch, epoch+1)
	}
	f.Fuzz(func(t *testing.T, key, name, instance string, epoch, older uint64) {
		k, err := rgw.DecodeListIndexKey(key)
		switch first, _, _ := strings.Cut(key, "\x00"); {
		case err != nil && !errors.Is(err, denc.ErrMalformed):
			t.Fatalf("%q fails with %v, not ErrMalformed", key, err)
		case err != nil && k != (rgw.ObjKey{}):
			t.Fatalf("%q fails and still names %+v", key, k)
		case err == nil && k.Name != first:
			t.Fatalf("%q names %q, not the %q before its first NUL", key, k.Name, first)
		}
		if strings.Contains(name, "\x00") || strings.Contains(instance, "\x00") {
			return
		}
		want := rgw.ObjKey{Name: name, Instance: instance}
		listed := rgw.ListIndexKey(want, epoch)
		got, err := rgw.DecodeListIndexKey(listed)
		if epoch >= 1<<32 {
			if !errors.Is(err, denc.ErrMalformed) {
				t.Fatalf("the list key %q of epoch %d reads as %+v, %v", listed, epoch, got, err)
			}
			return
		}
		if err != nil || got != want {
			t.Fatalf("the list key %q of %+v at epoch %d reads as %+v, %v", listed, want, epoch, got, err)
		}
		if older < epoch && listed >= rgw.ListIndexKey(want, older) {
			t.Fatalf("the list key %q of epoch %d does not sort before %q, that of the older epoch %d",
				listed, epoch, rgw.ListIndexKey(want, older), older)
		}
		if !strings.HasPrefix(listed, name+"\x00") || listed >= rgw.AfterVersions(name) {
			t.Fatalf("the list key %q does not sort among the versions of %q, before %q", listed, name, rgw.AfterVersions(name))
		}
	})
}
