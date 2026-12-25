// Command specreport proves that the specs that need a cluster ran on one.
//
//	make integration-dry-run
//	go run ./hack/specreport judge --expected FILE DIR...
//
// specreport expect builds every suite that holds a spec behind the
// integration build tag, runs none of them, and writes to --expected the
// specs that make check-cluster must run on each release. It fails when a
// spec of such a file outside test/ is not run by exactly one of make
// integration and make check-cluster, unless it is a measurement run by hand,
// labeled measure in a file named *_measure_test.go, and when such a file
// declares specs of which no suite has one.
//
// specreport remind says how many specs that is, for the end of make check,
// which runs none of them.
//
// specreport judge reads the results make check-cluster left in each DIR. It
// exits 1 and prints a line for each fault: an expected spec that did not
// pass on its release, or passed twice; one that was skipped or is pending;
// one that passed and is not expected, so that a list made from other sources
// fails too; a suite that did not succeed; a run that does not name its
// cluster, names that of another release's run, or ran on another Ceph than
// hack/rooket pins for its release; a part of a
// release's specs that no run had; and a run whose pools Ceph counted no
// write to.
//
// A flag can also come from SPECREPORT_ and its name in capitals, or from the
// config file --config names.
package main

import (
	"context"
	"fmt"
	"os"
	"os/signal"
	"syscall"

	"github.com/jhoblitt/rgw-go/hack/specreport/internal/specreport"
)

func main() {
	os.Exit(run())
}

func run() int {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := specreport.Run(ctx, os.Args[1:], os.Stdin, os.Stdout, os.Stderr); err != nil {
		fmt.Fprintln(os.Stderr, "specreport:", err)
		return 1
	}
	return 0
}
