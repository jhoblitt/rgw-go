package s3

import (
	"context"
	"net/http"

	"github.com/jhoblitt/rgw-go/internal/op"
)

// replicationRoutes is the bucket replication routes. put_bucket_replication
// and delete_bucket_replication stay unbound, so they answer 501
// NotImplemented (docs/exclusions.md, "Multisite").
func replicationRoutes(*op.Env) []routeSet {
	return []routeSet{{scope: op.ScopeBucket, handlers: map[string]HandlerFunc{
		"get_bucket_replication": getBucketReplication,
	}}}
}

// getBucketReplication is get_bucket_replication, which only ever answers an
// error: the op's refusal, or that the bucket has no replication.
func getBucketReplication(ctx context.Context, _ http.ResponseWriter, r *op.Request) error {
	return op.Run(ctx, &op.GetBucketReplication{}, r)
}
