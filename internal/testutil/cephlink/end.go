package cephlink

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	. "github.com/onsi/ginkgo/v2" //nolint:revive // Ginkgo's DSL is meant to be dot-imported
	. "github.com/onsi/gomega"    //nolint:revive // Gomega's DSL is meant to be dot-imported

	"github.com/jhoblitt/rgw-go/internal/testutil/cephtest"
)

// A process built with -race that exits with status 0 runs C's exit
// (racefini in runtime/race.go), which destroys librados's static objects. A
// client that is open then has threads that still use them, and one of those
// can end the process with a signal after its suite passed. So every client is
// shut down before a suite succeeds. A suite that fails exits with another
// status, by which nothing is destroyed, and so it is safe with a client that
// could not be shut down in time.

// endLimit bounds the shutdown of the process's clients, which wait for the
// operations they have sent.
const endLimit = time.Minute

// opened are the clients every spec of the process shares.
var opened struct {
	sync.Mutex
	shut []func() error
}

// atEnd has the suite's end shut a client down.
func atEnd(shut func() error) {
	opened.Lock()
	defer opened.Unlock()
	opened.shut = append(opened.shut, shut)
}

// seen has, for each client of the process by the thread it dispatches on, the
// first spec that was over while it was open.
var seen = map[string]string{}

// The first BeforeEach of a spec, so that what it defers is the last to run.
var _ = BeforeEach(func() {
	spec := CurrentSpecReport().FullText()
	DeferCleanup(func() {
		now, err := clients()
		Expect(err).NotTo(HaveOccurred())
		was := seen
		seen = map[string]string{}
		for _, c := range now {
			seen[c] = spec
			if first, ok := was[c]; ok {
				seen[c] = first
			}
		}
	})
})

// Ginkgo takes one AfterSuite a suite, so this one does what the suites with
// specs of the run's cluster have to do at their end.
var _ = AfterSuite(func() {
	cephtest.RemoveRGWGoBuilds()
	End()
})

// End shuts down the clients that the process shares, and fails when it leaves
// another open. A suite's end calls it. A process that uses the cluster and
// runs no suite, as a fuzz test's does, calls it last.
func End() {
	GinkgoHelper()
	opened.Lock()
	shut := opened.shut
	opened.Unlock()
	ended := make(chan error, 1)
	go func() {
		var errs []error
		for _, s := range shut {
			errs = append(errs, s())
		}
		ended <- errors.Join(errs...)
	}()
	Eventually(ended).WithTimeout(endLimit).Should(Receive(Succeed()), "shutting down the clients the specs share")
	left, err := clients()
	Expect(err).NotTo(HaveOccurred())
	specs := make([]string, len(left))
	for i, c := range left {
		specs[i] = seen[c]
	}
	Expect(specs).To(BeEmpty(), "a client of librados is open that no spec will close. Each is named by the first spec that was over while it was: "+
		"close it in that spec, or in its container's AfterAll")
}

// clients are the clients of librados that the process has open, each by the
// thread its messenger dispatches on.
func clients() ([]string, error) {
	names, err := filepath.Glob("/proc/self/task/*/comm")
	if err != nil {
		return nil, fmt.Errorf("listing the process's threads: %w", err)
	}
	var found []string
	for _, name := range names {
		comm, err := os.ReadFile(name) //nolint:gosec // of this process
		if err != nil {
			continue // the thread has ended
		}
		if strings.TrimSpace(string(comm)) == "ms_dispatch" {
			found = append(found, name)
		}
	}
	slices.Sort(found)
	return found, nil
}
