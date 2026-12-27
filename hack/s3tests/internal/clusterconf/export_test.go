package clusterconf

import (
	"context"
	"encoding/json"
	"time"

	"github.com/jhoblitt/rgw-go/hack/internal/harness"
)

var (
	Reads          = reads
	StampTime      = stampTime
	RgwConfigPatch = rgwConfigPatch
)

// ChangedSince is changedSince over ceph config log -f json's output.
func ChangedSince(log []byte, window int, option, entity string, start time.Time) (bool, error) {
	var sets []changeSet
	if err := json.Unmarshal(log, &sets); err != nil {
		return false, err
	}
	return changedSince(sets, window, option, entity, start)
}

// Reconciled is reconciled of the object store kubectl printed.
func Reconciled(store []byte, want string) (bool, error) {
	s, err := decodeStore(store)
	return s.reconciled(want), err
}

// CheckClasses is checkClasses of a site whose default placement keeps
// STANDARD on pool.
func (c *Configurer) CheckClasses(ctx context.Context, s Site, placement, pool string) error {
	return c.checkClasses(ctx, s.site(), classPlace{placement: placement, pool: pool})
}

// WaitReload is waitReload for a radosgw that was registered under gid when the
// period was committed. It returns the gid the radosgw has at the end.
func (c *Configurer) WaitReload(ctx context.Context, gid int64) (int64, error) {
	rgw := radosgw{GID: gid}
	err := c.waitReload(ctx, &rgw)
	return rgw.GID, err
}

// RgwGoPlan is a rgwGoPlan: the pid of the rgw-go that runs, and the make
// rgw-go-up it comes to, nil for none.
type RgwGoPlan struct {
	PID string
	Up  *harness.Cmd
}

// PlanRgwGo is planFrom.
func (c *Configurer) PlanRgwGo(on bool, lc string) (RgwGoPlan, error) {
	p, err := c.planFrom(on, lc)
	if err != nil || p.why == "" {
		return RgwGoPlan{PID: p.pid}, err
	}
	return RgwGoPlan{PID: p.pid, Up: new(c.rgwGoUp(p))}, nil
}

// MFADevice is a mfaDevice.
type MFADevice = mfaDevice

// CheckMFA is checkMFA of a user whose record lists ids, with devices.
func CheckMFA(uid string, ids []string, devices ...MFADevice) error {
	return checkMFA(uid, userMFA{MFAIDs: ids}, mfaList{Entries: devices})
}

// Site is an adminSite.
type Site struct {
	Args            []string
	ZoneGroup, Zone string
}

func (s Site) site() adminSite { return adminSite{args: s.Args, zonegroup: s.ZoneGroup, zone: s.Zone} }

// GiveMFA is giveMFA.
func (c *Configurer) GiveMFA(ctx context.Context, s Site, uid string) error {
	return c.giveMFA(ctx, s.site(), uid)
}

// OperatorAdmin is operatorAdmin, on the site.
func (c *Configurer) OperatorAdmin(ctx context.Context, site Site, args ...string) error {
	return c.operatorAdmin(ctx, site.site(), args...)
}

// AddClasses is addClasses, then checkClasses: ensureClasses for a site that
// no radosgw serves, whose reload nothing waits for.
func (c *Configurer) AddClasses(ctx context.Context, s Site) (ClassState, error) {
	at, added, err := c.addClasses(ctx, s.site())
	if err != nil {
		return ClassState{}, err
	}
	return ClassState{Placement: at.placement, DataPool: at.pool, Added: added}, c.checkClasses(ctx, s.site(), at)
}

// Radosgw is what the Configurer reads of the cluster's one radosgw and its
// object store: the entity, whether its option changed after start, "" for
// the radosgw's own start, and whether Rook has reconciled the store with
// the option it holds.
func (c *Configurer) Radosgw(ctx context.Context, start string) (entity, lc string, stale, reconciled bool, err error) {
	rgw, err := c.radosgw(ctx)
	if err != nil {
		return "", "", false, false, err
	}
	if start != "" {
		rgw.StartStamp = start
	}
	if stale, err = c.stale(ctx, rgw); err != nil {
		return "", "", false, false, err
	}
	s, err := c.store(ctx)
	lc = s.Spec.Gateway.RgwConfig[lcOption]
	return rgw.entity, lc, stale, s.reconciled(lc), err
}
