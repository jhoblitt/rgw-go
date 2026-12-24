// Package rgwpause holds a real radosgw between two of the requests it sends
// to RADOS, so that a spec can act there, or end the radosgw. It stands in for
// nothing: every request is one radosgw built, and reaches Ceph unchanged.
//
//	gw := rgwpause.Start(ctx, site) // a cephsite.Store
//	link := gw.Hold(rgwpause.At{Pool: index, Step: "exec rgw.bucket_link_olh"})
//	// ... a PUT to gw.URL, in a goroutine ...
//	_, err := link.Reached(ctx) // the PUT is about to link its version
//	// ... what the spec does meanwhile ...
//	err = link.Release()
//
// A library in radosgw's LD_PRELOAD describes each request to a Listener in
// the spec's process before it is sent, and waits for the answer.
//
// The radosgws of a process run in one container, the release's builder, which
// its first Start starts. The first of all after a bump of Ceph or Go has that
// container's image fetched and built too, which takes some minutes.
package rgwpause

import (
	"context"
	_ "embed"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
)

const (
	source  = "pause.c"
	library = "rgwpause.so"
)

//go:embed preload/pause.c
var code []byte

// compile builds library from source in the working directory.
var compile = []string{
	"gcc", "-shared", "-fPIC", "-O2", "-std=gnu11", "-Wall", "-Wextra", "-Werror", "-Wl,-z,defs", "-o", library, source,
}

func writeSource(dir string) error {
	if err := os.WriteFile(filepath.Join(dir, source), code, 0o600); err != nil {
		return fmt.Errorf("writing the pause library's source: %w", err)
	}
	return nil
}

// Build compiles the library into dir and returns its path. The compiler's
// glibc must be no newer than that of the image radosgw runs in, so it runs in
// a release's builder (hack/image).
func Build(ctx context.Context, dir string) (string, error) {
	if err := writeSource(dir); err != nil {
		return "", err
	}
	cmd := exec.CommandContext(ctx, compile[0], compile[1:]...) //nolint:gosec // the package's own command line
	cmd.Dir = dir
	if out, err := cmd.CombinedOutput(); err != nil {
		return "", fmt.Errorf("compiling the pause library: %w: %s", err, out)
	}
	return filepath.Join(dir, library), nil
}
