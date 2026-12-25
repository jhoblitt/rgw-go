package driver_test

import (
	"github.com/jhoblitt/rgw-go/internal/meta"
)

// seedInstance stores info as a bucket instance object with attrs at
// version v.
func seedInstance(c cluster, info meta.BucketInfo, attrs map[string][]byte, v meta.ObjVersion) {
	seedVersioned(c, info.Bucket.InstanceOID(), encode(info), attrs, v)
}

// seedBucket stores a bucket in the zone seedRookZone seeds for the store
// "ceph-objectstore" as radosgw's create_bucket does: the entry point naming
// info's instance, at epV and without attrs (put_linked_bucket_info,
// https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/driver/rados/rgw_rados.cc#L9039-L9075 at v19.2.6),
// and the instance holding info and attrs at instV.
func seedBucket(c cluster, info meta.BucketInfo, attrs map[string][]byte, epV, instV meta.ObjVersion) {
	ep := meta.BucketEntryPoint{Bucket: info.Bucket, Owner: info.Owner, CreationTime: info.CreationTime, Linked: true}
	seedVersioned(c, info.Bucket.EntryPointOID(), encode(ep), nil, epV)
	seedInstance(c, info, attrs, instV)
}
