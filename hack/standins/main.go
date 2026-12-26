// Command standins fails a tree that holds a deleted stand-in for Ceph, or a
// generated fake that is not listed.
//
//	go run ./hack/standins
//
// It reads the files of the git work tree it runs in, those not yet added
// included and those git ignores left out, and fails when
//
//   - internal/memstore or internal/testutil/fakerados exists again;
//   - a Go file imports either;
//   - a counterfeiter directive, or a fake counterfeiter generated, is not
//     listed in internal/standins/list.go;
//   - a fake listed there is no longer generated.
//
// It guards against an honest mistake. It does not find a stand-in written by
// hand, nor a deleted one brought back in a directory of another name. Go
// files under testdata are not read.
package main

import (
	"context"
	"fmt"
	"os"
	"os/signal"
	"syscall"

	"github.com/jhoblitt/rgw-go/hack/standins/internal/standins"
)

func main() {
	os.Exit(run())
}

func run() int {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := standins.Run(ctx, ".", os.Stdout); err != nil {
		fmt.Fprintln(os.Stderr, "standins:", err)
		return 1
	}
	return 0
}
