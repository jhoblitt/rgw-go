// Command checkcluster runs the specs that need a Ceph cluster on one that
// other runs may share, and keeps the clusters a host shares.
//
//	make check-cluster RELEASE=squid|tentacle [PKGS="./internal/s3 ./internal/cls/..."] [FOCUS=regexp] [PART=1/3] [PROCS=4]
//	make check-cluster-build [PKGS=...]
//	make check-cluster-run RELEASE=squid|tentacle [PKGS=...] [FOCUS=regexp] [PART=1/3] [PROCS=4]
//	make cluster-shared RELEASE=squid|tentacle [REPLACE=true]
//
// checkcluster run compiles the packages whose specs carry
// cephtest.CheckCluster, waits for as many of the cluster's process slots as
// it has processes, checks the cluster's health, and runs the release's specs
// in pools of the run's own, as a Ceph client that may write only those. Each
// spec keeps to namespaces of its own in them. The run removes its pools and
// its client when it ends, and when it starts those of runs that began over
// three hours ago and have no process left. A killed run's specs run on, and
// keep its slots and its pools until they end.
//
// With --part=1/3 a run has the first of three parts of the specs, which CI runs
// on a cluster each. A spec's own text says which part it is in
// (checkrun.Part), so no list has to be kept, and the parts have about as many
// specs each. An ordered container's specs stay together.
//
// checkcluster build compiles the packages, the runner and Ginkgo into
// hack/checkcluster/out/bin/, and run --built runs them in place of compiling.
// It refuses a build of other sources, or one without a package it is to run.
//
// A run fails without a cluster, and when a spec that is to run skips itself
// or a package has no suite. The cluster is the one RGW_GO_CLUSTER names, or
// else the shared one if the checkout is attached to it, or else the
// checkout's own, by its client config under hack/rooket/out/; it reads no
// other ceph.conf. A failure says whether the cluster broke, which the health
// check taken again tells, or the specs failed.
//
// The results are in hack/checkcluster/out/RELEASE/: Ginkgo's report,
// ginkgo.json, and run.json, which holds the cluster's id and version, the
// writes Ceph counted in the run's pools and the time each phase took.
// hack/specreport judges them.
//
// checkcluster shared attaches the checkout to rgw-go-RELEASE-shared, which it
// first starts when there is none, or when the one there is fails the health
// check or is a day old and idle. It holds every process slot when it takes a
// cluster down, so it takes none from under a run.
//
// A flag can also come from CHECKCLUSTER_ and its name in capitals, as the make
// targets give it, or from the config file --config names.
package main

import (
	"context"
	"fmt"
	"os"
	"os/signal"
	"syscall"

	"github.com/jhoblitt/rgw-go/hack/checkcluster/internal/checkcluster"
)

func main() {
	os.Exit(run())
}

func run() int {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := checkcluster.Run(ctx, os.Args[1:], os.Stdin, os.Stdout, os.Stderr); err != nil {
		fmt.Fprintln(os.Stderr, "checkcluster:", err)
		return 1
	}
	return 0
}
