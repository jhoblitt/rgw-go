package driver_test

import (
	"fmt"
	"sync"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	rgwcls "github.com/jhoblitt/rgw-go/internal/cls/rgw"
	"github.com/jhoblitt/rgw-go/internal/radosclient"
)

// execStep is st as the exec step it must be.
func execStep(st radosclient.Step) *radosclient.ExecStep {
	GinkgoHelper()
	x, ok := st.(*radosclient.ExecStep)
	Expect(ok).To(BeTrue(), "%T is not an exec step", st)
	return x
}

// allGCEntries is every entry queued on the fixture's 32 gc shards.
func allGCEntries(c cluster) []rgwcls.GCObjInfo {
	var out []rgwcls.GCObjInfo
	for i := range 32 {
		out = append(out, c.GCEntries(gcPoolName, gcNS, fmt.Sprintf("gc.%d", i))...)
	}
	return out
}

// chainOIDs is the oids the entries' chains name.
func chainOIDs(entries []rgwcls.GCObjInfo) []string {
	var out []string
	for _, e := range entries {
		for _, o := range e.Chain {
			out = append(out, o.Key.Name)
		}
	}
	return out
}

// specClock is a cluster clock one spec owns and moves. The cluster reads it
// from the store's index completion goroutines too, so it is guarded.
type specClock struct {
	mu sync.Mutex
	t  time.Time
}

func (k *specClock) Now() time.Time {
	k.mu.Lock()
	defer k.mu.Unlock()
	return k.t
}

func (k *specClock) Advance(d time.Duration) {
	k.mu.Lock()
	defer k.mu.Unlock()
	k.t = k.t.Add(d)
}
