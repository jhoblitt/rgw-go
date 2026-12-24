package checkcluster

import (
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/ceph/go-ceph/rados"

	"github.com/jhoblitt/rgw-go/hack/internal/specrun"
	"github.com/jhoblitt/rgw-go/internal/testutil/checkrun"
)

// errLeft is a run whose specs left objects behind. The run's pools go with
// it, but until then what every spec leaves adds up on the cluster's disk, and
// Ceph takes half an hour to free the room of a pool that is gone.
var errLeft = errors.New("the specs left objects on the cluster")

// object is an object that a run stored. Locator places it, in its name's
// stead, unless it is empty: both gateways store the head of a key that begins
// with an underscore under one.
type object struct{ Pool, NS, OID, Locator string }

// dial connects to the cluster conf is for with librados itself, since
// radosclient lists one namespace and does not name others.
func dial(conf string) (*rados.Conn, error) {
	conn, err := rados.NewConn()
	if err != nil {
		return nil, fmt.Errorf("connecting with %s: %w", conf, err)
	}
	err = errors.Join(conn.ReadConfigFile(conf), conn.ParseCmdLineArgs(limits))
	if err == nil {
		err = conn.Connect()
	}
	if err != nil {
		return nil, fmt.Errorf("connecting with %s: %w", conf, err)
	}
	return conn, nil
}

// left lists what the run has stored, its own pools and the aligned ones, in
// every namespace. conf is the cluster's.
func left(conf, run string) ([]object, error) {
	conn, err := dial(conf)
	if err != nil {
		return nil, err
	}
	defer conn.Shutdown()
	objects, err := inAligned(conn, run)
	if err != nil {
		return nil, err
	}
	for _, pool := range checkrun.Pools(run) {
		in, err := list(conn, pool)
		if err != nil {
			return nil, fmt.Errorf("listing pool %s: %w", pool, err)
		}
		objects = append(objects, in...)
	}
	return objects, nil
}

// inAligned lists what the run has stored in the aligned pools the cluster
// has.
func inAligned(conn *rados.Conn, run string) (objects []object, err error) {
	for _, a := range checkrun.Alignments {
		in, err := list(conn, checkrun.AlignedPool(a))
		if err != nil && !errors.Is(err, rados.ErrNotFound) {
			return nil, fmt.Errorf("listing pool %s: %w", checkrun.AlignedPool(a), err)
		}
		for _, o := range in {
			if of, _, ok := checkrun.RunOf(o.NS); ok && of == run {
				objects = append(objects, o)
			}
		}
	}
	return objects, nil
}

func list(conn *rados.Conn, pool string) ([]object, error) {
	ioctx, err := conn.OpenIOContext(pool)
	if err != nil {
		return nil, err
	}
	defer ioctx.Destroy()
	ioctx.SetNamespace(rados.AllNamespaces)
	it, err := ioctx.Iter()
	if err != nil {
		return nil, err
	}
	defer it.Close()
	var in []object
	for it.Next() {
		in = append(in, object{Pool: pool, NS: it.Namespace(), OID: it.Value(), Locator: it.Locator()})
	}
	return in, it.Err()
}

// maxNamed is how many of the namespaces with objects left the error names.
const maxNamed = 20

// blame is errLeft naming the specs whose namespaces hold objects, or nil for
// none.
func blame(objects []object, suites []specrun.Suite) error {
	if len(objects) == 0 {
		return nil
	}
	count := map[string]int{}
	var first []object
	for _, o := range objects {
		site := siteOf(o)
		if count[site] == 0 {
			first = append(first, o)
		}
		count[site]++
	}
	var b strings.Builder
	for i, o := range first {
		if i == maxNamed {
			fmt.Fprintf(&b, "\n  and in %d namespaces more", len(first)-i)
			break
		}
		site := siteOf(o)
		fmt.Fprintf(&b, "\n  %d by %s, such as %q in namespace %q of %s", count[site], owner(site, suites), o.OID, o.NS, o.Pool)
	}
	return fmt.Errorf("%w, %d of them:%s", errLeft, len(objects), b.String())
}

// siteOf is the namespace that the spec that stored o wrote is its own.
func siteOf(o object) string {
	ns := o.NS
	if run, _, ok := checkrun.RunOf(ns); ok { // one in an aligned pool
		ns = strings.TrimPrefix(ns, checkrun.Namespace(run, ""))
	}
	site, _, _ := strings.Cut(ns, ".")
	return site
}

// owner names the spec that wrote that ns is its own.
func owner(ns string, suites []specrun.Suite) string {
	if ns == "" {
		return "a spec that used no namespace"
	}
	line := checkrun.NamespaceLine(ns)
	for i := range suites {
		results := suites[i].Results
		at := slices.IndexFunc(results, func(r specrun.Result) bool { return strings.Contains(r.Output, line) })
		if at >= 0 {
			return results[at].String()
		}
	}
	return "a spec the report does not name"
}
