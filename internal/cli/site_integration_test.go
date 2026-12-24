//go:build integration

package cli_test

import (
	"context"

	. "github.com/onsi/ginkgo/v2"

	"github.com/jhoblitt/rgw-go/internal/meta"
	"github.com/jhoblitt/rgw-go/internal/op"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephsite"
)

// addSite fills env's stores with a site of the spec's own, which holds users.
func addSite(ctx context.Context, env *op.Env, users ...meta.UserInfo) {
	GinkgoHelper()
	store := cephsite.New(ctx, cephsite.Config{})
	for _, info := range users {
		store.AddUser(info)
	}
	env.Zone, env.Users, env.Accounts, env.Buckets, env.Objects = store, store, store, store, store
	env.Multipart, env.Stats, env.Usage, env.Metadata = store, store, store, store
}
