// Command corereport turns the cores that crashing Ceph clients leave in a
// rooket cluster's toolbox into backtraces CI can publish.
//
//	hack/rooket/core.sh squid|tentacle DIR
//	hack/rooket/core.sh --self-test squid|tentacle
//
// The first writes DIR/cores.txt: for each core, a backtrace of every thread,
// with Ceph's frames named, or the reason there is none, in the words of the
// tool that failed. Once it starts it exits 0 whatever it met, since a
// diagnostic that fails the job it explains is worse than none.
//
// The second crashes a process of its own in the toolbox, one that has
// librados loaded and no connection, and so no key. It fails unless the report
// of that core names a function only the library's debuginfo names, and unless a
// report made without a network says that gdb could not be installed. When gdb or
// the debuginfo cannot be fetched, as when a package mirror is down, it says that
// the first was not checked, and exits 0. It removes the core.
//
// A core never leaves the job. A Ceph client's holds the cluster's admin
// keyring, and the repository's artifacts are public. It is read on the runner,
// in a container of the image the toolbox runs, whose libraries are the ones
// that crashed. There, unlike in the toolbox, dnf runs as root, so it can
// install gdb and the debuginfo of the image's own builds without a change to
// the image the cluster runs. The container and the copy are gone when the
// command ends. The copy is made in a directory of its own under TMPDIR, which
// the caller has to set to one outside /tmp.
//
// Of gdb's output only the lines that name threads, frames and libraries are
// kept. The command line a core was made by is not one of them, since it can
// hold a secret key, nor is a frame that shows an argument. When gdb fails, the
// report says how and has the same lines of what it printed until then. The value
// of any command-line flag is cut from the whole report, and one that still holds
// a key, by its form or as one the cluster has, is withheld.
//
// RGW_GO_CLUSTER, ROOKET and RGW_GO_ENGINE name the cluster, rooket and the
// container engine, as they do for the other scripts of hack/rooket.
package main

import (
	"context"
	"fmt"
	"os"
	"os/signal"
	"syscall"

	"github.com/jhoblitt/rgw-go/hack/corereport/internal/corereport"
)

func main() {
	os.Exit(run())
}

func run() int {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := corereport.Run(ctx, os.Args[1:], os.Stdout); err != nil {
		fmt.Fprintln(os.Stderr, "corereport:", err)
		return 1
	}
	return 0
}
