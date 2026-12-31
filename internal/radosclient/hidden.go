package radosclient

// The kinds of object errors and logs name by their pool and kind, never by
// their id: an index object named by an access key, an email or a Swift
// key, whose id is a credential or an email, and rgw-go's bucket claims,
// named by a bucket id, and its notes of bucket list changes beside them.
const (
	KindUserKeyIndex       = "user key index"
	KindUserEmailIndex     = "user email index"
	KindUserSwiftIndex     = "user swift index"
	KindUserKeyHolderIndex = "user key holder index"
	KindBucketClaim        = "bucket claim"
	KindListChange         = "bucket list change"
)

// hiddenNamespaces are the namespaces radosgw gives those indexes in a
// zone's metadata pool by default
// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/rgw_zone.cc#L586-L588 at v19.2.6,
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_zone.cc#L594-L596 at v20.2.4),
// and the ones rgw-go's key holder index and bucket claims take by default
// beside the key index and the domain root
// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/rgw_zone.cc#L579;
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_zone.cc#L587).
var hiddenNamespaces = map[string]string{
	"users.keys":                     KindUserKeyIndex,
	"users.email":                    KindUserEmailIndex,
	"users.swift":                    KindUserSwiftIndex,
	"users.keys" + KeyHolderNSSuffix: KindUserKeyHolderIndex,
	"root" + BucketClaimNSSuffix:     KindBucketClaim,
	"root" + ListChangeNSSuffix:      KindListChange,
}

// KeyHolderNSSuffix is what rgw-go's key holder index appends to the
// namespace of the zone's key index: the index names an access key's
// holder by the key id, so it cannot share the key index's namespace,
// where an object named by one key id could be another key's entry.
const KeyHolderNSSuffix = ".rgw-go-key-holders"

// BucketClaimNSSuffix is what rgw-go's bucket claims append to the
// namespace of the zone's domain root, where an object named by a bucket id
// could be an entry point.
const BucketClaimNSSuffix = ".rgw-go-bucket-claims"

// ListChangeNSSuffix is what rgw-go's notes of changes to a bucket list append
// to the namespace of the zone's domain root, where their object could be an
// entry point.
const ListChangeNSSuffix = ".rgw-go-list-changes"

// HiddenIDKind returns the kind of the objects in namespace when their ids
// are credentials or emails, and "" otherwise. It knows radosgw's default
// namespaces only; a store that knows where its zone keeps the indexes hides
// them by that too.
func HiddenIDKind(namespace string) string { return hiddenNamespaces[namespace] }
