// Package checkrun is what make check-cluster and the specs it runs agree on:
// which specs a release runs, how a run tells them its cluster, the names a run
// goes by on that cluster, and where the locks are that both take.
package checkrun

import (
	"crypto/rand"
	"fmt"
	"strconv"
	"strings"
	"time"
)

// Label marks a spec that make check-cluster runs. A spec that only one
// release can pass carries that release's name as a second label.
const Label = "check-cluster"

// Releases are the releases the specs run on.
var Releases = []string{"squid", "tentacle"}

// Filter is the Ginkgo label filter that picks release's specs.
func Filter(release string) string {
	var f strings.Builder
	f.WriteString(Label)
	for _, other := range Releases {
		if other != release {
			f.WriteString(" && !" + other)
		}
	}
	return f.String()
}

const (
	// ConfEnv names the ceph.conf of the cluster the specs run on.
	ConfEnv = "RGW_GO_TEST_CEPH_CONF"
	// RunEnv names the run, whose client and pools carry its name.
	RunEnv = "RGW_GO_TEST_RUN"
	// ClusterEnv has the cluster's rooket name, for a spec of a tool that
	// reaches it through rooket.
	ClusterEnv = "RGW_GO_TEST_CLUSTER"
)

const prefix = "rgw-go-check-"

// NewRun names a run that starts now. No two runs share a name.
func NewRun(now time.Time) string {
	return fmt.Sprintf("%s%d-%s", prefix, now.Unix(), strings.ToLower(rand.Text()[:6]))
}

// RunOf returns the run that a pool or a client name belongs to and when it
// started, and false for a name that is no run's.
func RunOf(name string) (run string, started time.Time, ok bool) {
	name = strings.TrimPrefix(name, "client.")
	rest, ok := strings.CutPrefix(name, prefix)
	if !ok {
		return "", time.Time{}, false
	}
	stamp, rest, ok := strings.Cut(rest, "-")
	if !ok {
		return "", time.Time{}, false
	}
	sec, err := strconv.ParseInt(stamp, 10, 64)
	if err != nil {
		return "", time.Time{}, false
	}
	id, _, _ := strings.Cut(rest, ".")
	return prefix + stamp + "-" + id, time.Unix(sec, 0), true
}

// Client is the run's Ceph client, which may write the run's pools alone.
func Client(run string) string { return "client." + run }

// MetaPool is the run's pool for everything but object data.
func MetaPool(run string) string { return run + ".meta" }

// DataPool is the run's pool for object data. It is a pool of its own because
// radosgw records the data pool's id in the bucket index, and one pool for
// both would hide a wrong one.
func DataPool(run string) string { return run + ".data" }

// Pools are the run's pools.
func Pools(run string) []string { return []string{MetaPool(run), DataPool(run)} }

// NamespaceLine is what a spec writes to its output for a namespace of its
// own, so that the run can say whose an object is that it finds left.
func NamespaceLine(ns string) string { return "the spec's namespace is " + ns }

// Alignments are what the pools of AlignedPool want the offset of a write to
// be a multiple of, in bytes: one for each that a spec names.
var Alignments = []uint64{3 << 20, 8 << 20, 32 << 20}

// AlignedPool is the pool with an alignment of Alignments, for object data. It
// is erasure-coded, so it takes appends and no other write to an object that
// is there, and has no omap. It is the cluster's and outlives the run, whose
// client may use the namespaces there that Namespace names and no others.
func AlignedPool(alignment uint64) string { return fmt.Sprintf("rgw-go-align-%d", alignment>>20) }

// Namespace is a namespace of the run's in a pool that outlives it.
func Namespace(run, name string) string { return run + "." + name }
