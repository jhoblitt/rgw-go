package driver

import (
	"bytes"
	"encoding/json"
	"io"
	"log"
	"log/slog"
	"maps"
	"runtime/debug"
	"strings"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jhoblitt/rgw-go/internal/cephconf"
)

// The suite logs to GinkgoWriter, which prints a spec's lines with its
// failure, or as they come under -ginkgo.v, and drops them when it passes. A
// spec that asserts on its logs captures them itself, and its restore hands
// them back here.
var _ = BeforeSuite(func() {
	DeferCleanup(captureLog(GinkgoWriter))
	debug.SetMemoryLimit(suiteMemoryLimit)
})

// suiteMemoryLimit keeps the suite's heap near what its specs hold live. The
// race detector multiplies the heap's memory by five or more, and make test
// runs the suite in four processes at once.
const suiteMemoryLimit = 512 << 20

// captureLog sends slog's default logger to w as JSON until restore runs,
// which puts back the logger in place when captureLog was called: the
// suite's, unless another capture is open.
// slog.SetDefault also points the log package's output at the new handler,
// and restoring slog's own default logger leaves it there, so restore puts
// log's writer and flags back too.
func captureLog(w io.Writer) (restore func()) {
	oldLogger, oldWriter, oldFlags := slog.Default(), log.Writer(), log.Flags()
	slog.SetDefault(slog.New(slog.NewJSONHandler(w, nil)))
	return func() {
		slog.SetDefault(oldLogger)
		log.SetOutput(oldWriter)
		log.SetFlags(oldFlags)
	}
}

// logRecords decodes the JSON lines captureLog wrote to buf.
func logRecords(buf *bytes.Buffer) []map[string]any {
	var recs []map[string]any
	for line := range strings.SplitSeq(strings.TrimSpace(buf.String()), "\n") {
		if line == "" {
			continue
		}
		var rec map[string]any
		Expect(json.Unmarshal([]byte(line), &rec)).To(Succeed(), line)
		recs = append(recs, rec)
	}
	return recs
}

// conf is Options over every option readOptions and loadReadConfig read, at
// radosgw's v19.2.6 defaults, with kv on top.
func conf(kv map[string]string) *cephconf.Options {
	m := cephconf.MapGetter{
		"rgw_max_chunk_size": "4194304", "rgw_get_obj_max_req_size": "4194304", "rgw_get_obj_window_size": "16777216",
		"rgw_cache_enabled": "true", "rgw_cache_lru_size": "25000", "rgw_cache_expiry_interval": "900",
		"rgw_num_control_oids": "8", "rgw_max_notify_retries": "10",
		"rgw_enable_usage_log": "false", "rgw_usage_log_flush_threshold": "1024", "rgw_usage_log_tick_interval": "30",
		"rgw_usage_max_shards": "32", "rgw_usage_max_user_shards": "1", "rgw_lc_max_objs": "32",
		"rgw_enable_lc_threads": "true", "rgw_lc_max_worker": "3", "rgw_lc_max_wp_worker": "3", "rgw_lc_lock_max_time": "90",
		"rgw_lc_thread_delay": "0", "rgw_lc_debug_interval": "-1", "rgw_lifecycle_work_time": "00:00-06:00",
		"rgwlc_auto_session_clear": "true", "rgwlc_skip_bucket_step": "false",
		"rgw_bucket_quota_ttl": "600", "rgw_bucket_quota_cache_size": "10000", "rgw_user_quota_bucket_sync_interval": "180",
		"rgw_user_quota_sync_interval": "86400", "rgw_user_quota_sync_wait_time": "86400",
		"rgw_user_quota_sync_idle_users": "false", "rgw_enable_quota_threads": "true", "rgw_list_buckets_max_chunk": "1000",
		"rgw_list_bucket_min_readahead": "1000", "rgw_override_bucket_index_max_shards": "0", "rgw_bucket_index_max_aio": "128",
		"rgw_dynamic_resharding": "true", "rgw_run_sync_thread": "true",
	}
	maps.Copy(m, kv)
	return cephconf.NewOptions(m)
}
