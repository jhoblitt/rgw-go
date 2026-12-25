package driver_test

import "github.com/jhoblitt/rgw-go/internal/radosclient"

// writesHead reports whether o is a head write (writesManifest).
func writesHead(o *radosclient.WriteOp) bool { return writesManifest(o) }
