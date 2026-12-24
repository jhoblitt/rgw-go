// Command specreport proves that the specs that need a cluster ran on one.
//
//	make integration-dry-run
//	go run ./hack/specreport judge --expected FILE DIR...
//
// specreport expect builds every suite that holds a spec behind the
// integration build tag, runs none of them, and writes to --expected the
// specs that make check-cluster must run on each release. It fails when a
// spec of such a file outside test/ is not run by exactly one of make
// integration and make check-cluster, and when such a file declares specs of
// which no suite has one.
//
// specreport remind says how many specs that is, for the end of make check,
// which runs none of them.
//
// specreport judge reads the results make check-cluster left in each DIR. It
// exits 1 and prints a line for each fault: an expected spec that did not
// pass on its release, or passed twice; one that was skipped or is pending;
// one that passed and is not expected, so that a list made from other sources
// fails too; a run that does not say which cluster and which Ceph it ran on;
// and a run whose pools Ceph counted no write to.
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
