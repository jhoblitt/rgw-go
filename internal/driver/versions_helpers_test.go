package driver_test

import (
	"strings"

	"github.com/jhoblitt/rgw-go/internal/meta"
)

// The helpers here are for the specs of versions on a real cluster and for
// files whose specs still run on the in-memory one, which a file behind the
// integration tag cannot serve. Each goes with its last user of the second
// kind.

// afterOLHInit runs fn once, after the first write to the OLH head oid that
// leaves it holding a pending attr: a writer's init. A write of the null
// version's data over the head carries its init in its head write, before its
// index completion; any other writer inits in the op before its link.
func afterOLHInit(c cluster, oid string, fn func()) {
	c.AfterWrite(testDataPool, "", oid, func() {
		o := storedOn(c, testDataPool, "", oid)
		if o == nil {
			return
		}
		for name := range o.Xattrs {
			if strings.HasPrefix(name, meta.AttrOLHPendingPrefix) {
				c.AfterWrite(testDataPool, "", oid, nil)
				fn()
				return
			}
		}
	})
}
