package cli_test

import (
	"github.com/jhoblitt/rgw-go/internal/denc"
	"github.com/jhoblitt/rgw-go/internal/meta"
	"github.com/jhoblitt/rgw-go/internal/op"
)

// openedZone is what a gateway reads of its zone once, as it opens its store.
// A spec that asks it for anything else panics.
type openedZone struct {
	op.ZoneInfo
	zone      meta.Zone
	zoneGroup meta.ZoneGroup
	realm     meta.Realm
	release   denc.Release
}

func (z *openedZone) Zone() meta.Zone           { return z.zone }
func (z *openedZone) ZoneGroup() meta.ZoneGroup { return z.zoneGroup }
func (z *openedZone) Realm() meta.Realm         { return z.realm }
func (z *openedZone) Release() denc.Release     { return z.release }
