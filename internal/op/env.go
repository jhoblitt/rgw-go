package op

import (
	"context"
	"time"

	"github.com/jhoblitt/rgw-go/internal/cephconf"
)

// Env is the process-wide environment a request runs in: the stores, the
// authorizer, configuration and clocks. It is radosgw's RGWProcessEnv.
type Env struct {
	Zone        ZoneInfo
	Users       UserStore
	Accounts    AccountStore
	UsageReader UsageReader
	BucketAdmin BucketAdminStore
	Realms      RealmStore
	Buckets     BucketStore
	Objects     ObjectStore
	Multipart   MultipartStore
	Stats       StatsStore
	Usage       UsageLogger
	Metadata    MetadataStore
	MFA         MFAVerifier
	Lifecycle   LifecycleStore
	Layout      LayoutStore
	Authz       Authorizer
	Conf        *cephconf.Options
	Metrics     Metrics
	// FormShare is the share of the memory budget that a POST object's form
	// takes, until ctx ends; nil bounds none.
	FormShare func(ctx context.Context) MemoryShare
	// Now is the clock; nil means time.Now.
	Now func() time.Time
	// HostID is radosgw's host_id, rendered in error documents.
	HostID string
	// ClusterID is the RADOS fsid, what /admin/info reports as the storage
	// backend's cluster_id; set at startup.
	ClusterID string
}

// Clock returns the current time from Now or time.Now.
func (e *Env) Clock() time.Time {
	if e != nil && e.Now != nil {
		return e.Now()
	}
	return time.Now()
}

// MemoryShare is what one request has of the gateway's memory budget.
type MemoryShare interface {
	// Hold makes the share n bytes. The first waits for room a while, as a
	// transfer's first buffer does; one that grows a share later does not wait.
	// Without room it is ErrSlowDown, and the share stays what it was.
	Hold(ctx context.Context, n int64) error
}

//counterfeiter:generate . Metrics

// Metrics is the op-level observation hook; the metrics package implements it.
type Metrics interface {
	// InFlight adds delta to the in-flight request gauge.
	InFlight(delta int)
	// Observe records one finished request.
	Observe(opName string, status int, elapsed time.Duration, bytesIn, bytesOut int64)
}

// NopMetrics discards every observation.
type NopMetrics struct{}

var _ Metrics = NopMetrics{}

// InFlight discards delta.
func (NopMetrics) InFlight(int) {}

// Observe discards the observation.
func (NopMetrics) Observe(string, int, time.Duration, int64, int64) {}
