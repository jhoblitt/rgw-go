package driver_test

import "github.com/jhoblitt/rgw-go/internal/meta"

// The owners the bucket specs create for.
var (
	aliceOwner = meta.UserOwner(meta.UserID{ID: "alice"})
	bobOwner   = meta.UserOwner(meta.UserID{ID: "bob"})
)
