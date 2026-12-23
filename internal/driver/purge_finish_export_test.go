package driver

import "github.com/jhoblitt/rgw-go/internal/meta"

// SetPurgeFinishPageForTest sets the page of index entries a purge's finish
// reads, and returns the page it replaced. The specs that set it are serial, as
// every spec of the driver suite is.
func SetPurgeFinishPageForTest(n uint32) (restore uint32) {
	restore, purgeFinishPage = purgeFinishPage, n
	return restore
}

// ShardOIDsForTest is the index shards of info's current generation.
func ShardOIDsForTest(info *meta.BucketInfo) []string {
	return shardOIDs(info, info.Layout.Current)
}
