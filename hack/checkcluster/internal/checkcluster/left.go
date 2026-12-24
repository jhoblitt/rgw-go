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
var errLeft = errors.New("the specs left objects in the run's pools")

// object is one of the run's pools' objects.
type object struct{ Pool, NS, OID string }

// left lists what is in pools, in every namespace, as the client conf is for.
func left(conf string, pools []string) (objects []object, err error) {
	conn, err := rados.NewConn()
	if err != nil {
		return nil, fmt.Errorf("listing the run's pools: %w", err)
	}
	if err = conn.ReadConfigFile(conf); err != nil {
		return nil, fmt.Errorf("listing the run's pools: reading %s: %w", conf, err)
	}
	for _, opt := range [][2]string{{"client_mount_timeout", connectTimeout}, {"rados_mon_op_timeout", callTimeout}, {"rados_osd_op_timeout", callTimeout}} {
		if err = conn.SetConfigOption(opt[0], opt[1]); err != nil {
			return nil, fmt.Errorf("listing the run's pools: setting %s: %w", opt[0], err)
		}
	}
	if err = conn.Connect(); err != nil {
		return nil, fmt.Errorf("listing the run's pools: connecting: %w", err)
	}
	defer conn.Shutdown()
	for _, pool := range pools {
		in, err := list(conn, pool)
		if err != nil {
			return nil, fmt.Errorf("listing pool %s: %w", pool, err)
		}
		objects = append(objects, in...)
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
		in = append(in, object{Pool: pool, NS: it.Namespace(), OID: it.Value()})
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
		site, _, _ := strings.Cut(o.NS, ".")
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
		site, _, _ := strings.Cut(o.NS, ".")
		fmt.Fprintf(&b, "\n  %d by %s, such as %q in namespace %q of %s", count[site], owner(site, suites), o.OID, o.NS, o.Pool)
	}
	return fmt.Errorf("%w, %d of them:%s", errLeft, len(objects), b.String())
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
