package checkrun

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"syscall"
)

// LockDir holds the locks by which runs share a cluster and specs the host's
// radosgw. It is the user's runtime directory, the one place every shell and
// checkout of the user's on the host has in common. Locks in any other would
// keep nobody off, so without it there are none.
func LockDir() (string, error) {
	return runtimeDir(os.Getenv("XDG_RUNTIME_DIR"), "/run/user", os.Getuid())
}

// runtimeDir is the directory named, or else uid's own in users, where a login
// makes it.
func runtimeDir(named, users string, uid int) (string, error) {
	if filepath.IsAbs(named) {
		return named, nil
	}
	if named != "" {
		return "", fmt.Errorf("set XDG_RUNTIME_DIR to an absolute path: %q is another directory from each one it is used in, "+
			"and so holds no lock that keeps another off", named)
	}
	dir := filepath.Join(users, strconv.Itoa(uid))
	info, err := os.Lstat(dir)
	if err == nil {
		if st, ok := info.Sys().(*syscall.Stat_t); info.IsDir() && ok && int(st.Uid) == uid {
			return dir, nil
		}
		err = errors.New("it is not a directory of this user's")
	}
	return "", fmt.Errorf("set XDG_RUNTIME_DIR to a directory of yours, the same one for everything that uses a cluster on this host: "+
		"it holds the locks that keep a cluster up under a run and count the host's radosgw, and %s cannot stand in for it: %w", dir, err)
}
