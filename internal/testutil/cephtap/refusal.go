package cephtap

import (
	"fmt"
	"syscall"

	"github.com/jhoblitt/rgw-go/internal/radosclient"
)

// Refusal is an error an operation is refused with, having been sent to
// nobody. The ones below are all there are, so that each says where Ceph or its
// client gives it. One more needs the same: its line in Ceph, in a comment,
// where make citecheck-go checks it.
//
// None is an error only an OSD's reply carries (radosclient.ReplyVersion:
// ENOENT, EEXIST, ECANCELED, ERANGE and EOVERFLOW). A write's caller uses the
// version that comes with those, and only Ceph knows it. A Before that changes
// the object makes Ceph give the error itself. Nor is there one for a client
// that is closed, since a spec can close it (the package's documentation).
type Refusal struct {
	name  string
	errno syscall.Errno
}

// The refusals.
var (
	// EIO is the client's own answer, with nothing sent, on a pool whose eio
	// flag is set
	// (https://github.com/ceph/ceph/blob/v19.2.7/src/osdc/Objecter.cc#L2416-L2420 at v19.2.7,
	// https://github.com/ceph/ceph/blob/v20.2.4/src/osdc/Objecter.cc#L2505-L2510 at v20.2.4).
	EIO = refusal("EIO", syscall.EIO)
	// ETIMEDOUT is the client's own answer when rados_osd_op_timeout passes
	// without a reply
	// (https://github.com/ceph/ceph/blob/v19.2.7/src/osdc/Objecter.cc#L2317-L2324 at v19.2.7,
	// https://github.com/ceph/ceph/blob/v20.2.4/src/osdc/Objecter.cc#L2385-L2392 at v20.2.4).
	// Refused with it, the operation never landed; LoseReply gives the same
	// answer to one that did.
	ETIMEDOUT = refusal("ETIMEDOUT", syscall.ETIMEDOUT)
	// EPERM is the OSD's answer to a client whose key does not allow the
	// operation
	// (https://github.com/ceph/ceph/blob/v19.2.7/src/osd/PrimaryLogPG.cc#L2036-L2039 at v19.2.7,
	// https://github.com/ceph/ceph/blob/v20.2.4/src/osd/PrimaryLogPG.cc#L2083-L2086 at v20.2.4).
	EPERM = refusal("EPERM", syscall.EPERM)
	// ENOSPC is the OSD's answer to a write that adds data to a full pool,
	// for a client that asks to be told, as rgw-go's does. A pick that
	// refuses anything else with it fails the spec
	// (https://github.com/ceph/ceph/blob/v19.2.7/src/osd/PrimaryLogPG.cc#L8907-L8919 at v19.2.7,
	// https://github.com/ceph/ceph/blob/v20.2.4/src/osd/PrimaryLogPG.cc#L9013-L9025 at v20.2.4).
	ENOSPC = refusal("ENOSPC", syscall.ENOSPC)
)

// maxErrno is librados's MAX_ERRNO.
const maxErrno = 4095

// String is the refusal's name.
func (w Refusal) String() string { return w.name }

// refusal is the refusal with errno, and panics for one that cannot be made.
func refusal(name string, errno syscall.Errno) Refusal {
	if errno == 0 || errno > maxErrno || radosclient.ReplyVersion(&radosclient.Error{Errno: int32(errno)}) { //nolint:gosec // at most maxErrno
		panic(fmt.Sprintf("cephtap: %s is not an error an operation can be refused with", name))
	}
	return Refusal{name, errno}
}

// fits reports whether Ceph could give w to op.
func (w Refusal) fits(op Op) bool { return w.errno != syscall.ENOSPC || op.adds() }

// fail is what the client leaves and returns for an operation that failed with
// why.
func (r *request) fail(why Refusal) error {
	err := &radosclient.Error{Errno: int32(why.errno), Op: r.op.name()} //nolint:gosec // refusal bounds it
	failResults(r.op.Steps(), err)
	return err
}
