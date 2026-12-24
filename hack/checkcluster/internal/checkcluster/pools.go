package checkcluster

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/jhoblitt/rgw-go/internal/testutil/checkrun"
)

// caps are the run's client's: it reads the cluster's maps, and reads, writes
// and calls object classes in the run's pools, and in its namespaces of the
// aligned ones, alone.
func caps(run string) []string {
	var osd []string
	for _, p := range checkrun.Pools(run) {
		osd = append(osd, "allow rwx pool="+p)
	}
	for _, a := range checkrun.Alignments {
		osd = append(osd, "allow rwx pool="+checkrun.AlignedPool(a)+" namespace="+checkrun.Namespace(run, "*"))
	}
	return []string{"mon", "allow r", "osd", strings.Join(osd, ", ")}
}

// open creates the run's pools and client and writes the client's ceph.conf
// and keyring to dir, whose name is the release's, as the specs infer the
// release from it. It returns the ceph.conf.
func (c *cluster) open(ctx context.Context, run, dir string) (conf string, err error) {
	for _, p := range checkrun.Pools(run) {
		err = c.mon(ctx, nil, "osd pool create", map[string]any{
			"pool": p, "pool_type": "replicated", "pg_num": poolPGs, "pgp_num": poolPGs, "autoscale_mode": "off",
		})
		if err != nil {
			return "", err
		}
		err = c.mon(ctx, nil, "osd pool application enable", map[string]any{"pool": p, "app": "rados"})
		if err != nil {
			return "", err
		}
	}
	var keys []struct {
		Key string `json:"key"`
	}
	client := checkrun.Client(run)
	err = c.mon(ctx, &keys, "auth get-or-create", map[string]any{"entity": client, "caps": caps(run)})
	if err != nil {
		return "", err
	}
	if len(keys) != 1 {
		return "", fmt.Errorf("auth get-or-create %s: %d keys", client, len(keys))
	}
	mons, err := c.ConfigGet("mon_host")
	if err != nil {
		return "", fmt.Errorf("reading mon_host: %w", err)
	}
	keyring := filepath.Join(dir, "ceph."+client+".keyring")
	conf = filepath.Join(dir, "ceph.conf")
	return conf, errors.Join(
		os.WriteFile(keyring, fmt.Appendf(nil, "[%s]\n\tkey = %s\n", client, keys[0].Key), 0o600),
		os.WriteFile(conf, fmt.Appendf(nil, "[global]\nmon_host = %s\n[%s]\nkeyring = %s\n", mons, client, keyring), 0o600),
	)
}

// pools lists the cluster's pools.
func (c *cluster) pools(ctx context.Context) ([]string, error) {
	var dump struct {
		Pools []struct {
			Name string `json:"pool_name"`
		} `json:"pools"`
	}
	if err := c.mon(ctx, &dump, "osd dump", nil); err != nil {
		return nil, err
	}
	var names []string
	for _, p := range dump.Pools {
		names = append(names, p.Name)
	}
	return names, nil
}

// clients lists the cluster's clients.
func (c *cluster) clients(ctx context.Context) ([]string, error) {
	var auth struct {
		Dump []struct {
			Entity string `json:"entity"`
		} `json:"auth_dump"`
	}
	if err := c.mon(ctx, &auth, "auth ls", nil); err != nil {
		return nil, err
	}
	var names []string
	for _, a := range auth.Dump {
		names = append(names, a.Entity)
	}
	return names, nil
}

// remove deletes what the run stored in the aligned pools, and then the pools
// and the clients named, which are how a sweep finds a run.
func (c *cluster) remove(ctx context.Context, run string, names []string) error {
	if err := c.empty(run); err != nil {
		return err
	}
	var errs []error
	for _, n := range names {
		if strings.HasPrefix(n, "client.") {
			errs = append(errs, c.mon(ctx, nil, "auth del", map[string]any{"entity": n}))
			continue
		}
		errs = append(errs, c.mon(ctx, nil, "osd pool delete", map[string]any{"pool": n, "pool2": n, "yes_i_really_really_mean_it": true}))
	}
	return errors.Join(errs...)
}

// dead returns those of names that belong to a run so old that it is dead
// unless its lease is held.
func dead(names []string, now time.Time) []string {
	return slices.DeleteFunc(slices.Clone(names), func(n string) bool {
		_, started, ok := checkrun.RunOf(n)
		return !ok || now.Sub(started) <= maxAge
	})
}

// sweep removes what dead runs left behind, and returns it: runs over maxAge
// old whose lease in l nobody holds.
func (c *cluster) sweep(ctx context.Context, l locks, now time.Time) (swept []string, err error) {
	pools, err := c.pools(ctx)
	if err != nil {
		return nil, err
	}
	clients, err := c.clients(ctx)
	if err != nil {
		return nil, err
	}
	byRun := map[string][]string{}
	for _, n := range dead(append(pools, clients...), now) {
		run, _, _ := checkrun.RunOf(n)
		byRun[run] = append(byRun[run], n)
	}
	for run, left := range byRun {
		lease, err := l.lease(run)
		if err != nil {
			return swept, err
		}
		if lease == nil {
			continue
		}
		removed := c.remove(ctx, run, left)
		err = os.Remove(lease.Name())
		if errors.Is(err, os.ErrNotExist) {
			err = nil // Another sweep, or the run's own end, was a moment ahead.
		}
		err = errors.Join(removed, err, lease.Close())
		if err != nil {
			return swept, fmt.Errorf("removing %s: %w", run, err)
		}
		swept = append(swept, left...)
	}
	return swept, nil
}

// writes counts the write operations the run's pools have taken, as the
// manager last heard of them from the OSDs.
func (c *cluster) writes(ctx context.Context, run string) (int64, error) {
	var df struct {
		Pools []struct {
			Name  string `json:"name"`
			Stats struct {
				Writes int64 `json:"wr"`
			} `json:"stats"`
		} `json:"pools"`
	}
	if err := c.mon(ctx, &df, "df", map[string]any{"detail": "detail"}); err != nil {
		return 0, err
	}
	var n int64
	for _, p := range df.Pools {
		if slices.Contains(checkrun.Pools(run), p.Name) {
			n += p.Stats.Writes
		}
	}
	return n, nil
}
