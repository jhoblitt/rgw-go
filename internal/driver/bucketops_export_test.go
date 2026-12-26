package driver

import "github.com/jhoblitt/rgw-go/internal/meta"

// DefaultLayoutForTest is the layout a new bucket gets where the zone's
// bucket_index_max_shards is zoneShards and
// rgw_override_bucket_index_max_shards is override.
func DefaultLayoutForTest(zoneShards, override uint32, indexType meta.IndexType) meta.BucketLayout {
	s := &Store{
		zone: &zoneConfig{Zone: meta.Zone{BucketIndexMaxShards: zoneShards}},
		opts: options{overrideIndexMaxShards: override},
	}
	return s.defaultLayout(indexType)
}
