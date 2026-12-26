//go:build integration

package cli_test

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"net"
	"os"
	"slices"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/onsi/gomega/gbytes"

	"github.com/jhoblitt/rgw-go/internal/cephconf"
	"github.com/jhoblitt/rgw-go/internal/cli"
	"github.com/jhoblitt/rgw-go/internal/radosclient"
	"github.com/jhoblitt/rgw-go/internal/radosclient/goceph"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephbuild"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephtest"
)

// registration is a registration serve asked for, and Ceph's answer.
type registration struct {
	Service, Daemon string
	Metadata        map[string]string
	Err             error
}

// statusSend is a status serve sent, and Ceph's answer.
type statusSend struct {
	Status map[string]string
	Err    error
}

// recordingRegistrar makes every call on a connection to the cluster, and
// records it with the answer.
type recordingRegistrar struct {
	conn  radosclient.Cluster
	ceph  radosclient.ServiceRegistrar
	steps *steps
	// before, when set, runs before a registration is made.
	before func()
	sent   chan statusSend

	mu         sync.Mutex
	registered []registration
}

// connectRegistrar connects for one spec, since a connection registers once
// and stays in the service map until it closes.
func connectRegistrar(ctx context.Context, st *steps) *recordingRegistrar {
	GinkgoHelper()
	conn, err := goceph.Connect(ctx, goceph.Config{ConfigFile: cephtest.Conf()})
	Expect(err).NotTo(HaveOccurred())
	DeferCleanup(func() { Expect(conn.Close()).To(Succeed()) })
	cephbuild.MayRegister(ctx, conn)
	ceph, ok := conn.(radosclient.ServiceRegistrar)
	if !ok {
		Fail(fmt.Sprintf("%T does not register in the service map", conn))
	}
	return &recordingRegistrar{conn: conn, ceph: ceph, steps: st, sent: make(chan statusSend, 10)}
}

func (r *recordingRegistrar) ServiceRegister(service, daemon string, metadata map[string]string) error {
	r.steps.add("register")
	if r.before != nil {
		r.before()
	}
	err := r.ceph.ServiceRegister(service, daemon, metadata)
	r.mu.Lock()
	defer r.mu.Unlock()
	r.registered = append(r.registered, registration{Service: service, Daemon: daemon, Metadata: maps.Clone(metadata), Err: err})
	return err
}

func (r *recordingRegistrar) ServiceUpdateStatus(status map[string]string) error {
	err := r.ceph.ServiceUpdateStatus(status)
	r.sent <- statusSend{Status: maps.Clone(status), Err: err}
	return err
}

func (r *recordingRegistrar) registrations() []registration {
	r.mu.Lock()
	defer r.mu.Unlock()
	return slices.Clone(r.registered)
}

// serviceEntry is a daemon's entry in the manager's service map.
type serviceEntry struct {
	GID      uint64            `json:"gid"`
	Metadata map[string]string `json:"metadata"`
}

// entry is the service map's entry of daemon in the rgw service, as the
// cluster's status holds the map.
func (r *recordingRegistrar) entry(ctx context.Context, daemon string) (serviceEntry, error) {
	out, _, err := r.conn.MonCommand(ctx, []byte(`{"prefix": "status", "format": "json"}`))
	if err != nil {
		return serviceEntry{}, err
	}
	var status struct {
		ServiceMap struct {
			Services struct {
				RGW struct {
					// The service's summary, a string, sits beside its daemons.
					Daemons map[string]json.RawMessage `json:"daemons"`
				} `json:"rgw"`
			} `json:"services"`
		} `json:"servicemap"`
	}
	if err := json.Unmarshal(out, &status); err != nil {
		return serviceEntry{}, err
	}
	raw, ok := status.ServiceMap.Services.RGW.Daemons[daemon]
	if !ok {
		return serviceEntry{}, fmt.Errorf("no entry of %s in the service map", daemon)
	}
	var e serviceEntry
	return e, json.Unmarshal(raw, &e)
}

// The specs carry the label of the clusters a run has to itself. A registered
// connection puts the librados build it links in ceph versions, and where that
// is not the cluster's, the health check of make check-cluster takes the shared
// cluster for another than the pinned one, and refuses it to every run.
var _ = Describe("serve's startup once the store is open", Label("integration"), func() {
	var (
		st     *steps
		fe     recordingFrontend
		reg    *recordingRegistrar
		daemon string
		md     map[string]string
	)

	BeforeEach(func(ctx SpecContext) {
		st = &steps{}
		fe = newRecordingFrontend(st)
		reg = connectRegistrar(ctx, st)
		daemon = cli.ServiceDaemon(reg.conn)
		md = cli.ServiceMetadata(cli.ServiceIdentity{
			Name: "client.rgw.rgw-go", Zone: smZone, ZoneGroup: smZoneGroup, Realm: smRealm, PID: os.Getpid(),
		})
	})

	// every has serve register on reg and send its status each secs seconds.
	every := func(secs int64) cli.ServiceMap {
		return cli.ServiceMap{
			Registrar: reg, Daemon: daemon, Metadata: md,
			Interval: func() (int64, error) { return secs, nil }, After: time.After,
		}
	}

	It("listens, drops privileges, registers, then serves, the frontend accepting before the registration", func(ctx SpecContext) {
		var dialErr error
		var servedDuringRegister bool
		reg.before = func() {
			conn, err := (&net.Dialer{}).DialContext(ctx, "tcp", fe.Addrs()[0].String())
			if dialErr = err; err == nil {
				dialErr = conn.Close()
			}
			// A serve started before the registration enters within this
			// wait; one started after it cannot.
			select {
			case <-fe.serveEntered:
				servedDuringRegister = true
			case <-time.After(500 * time.Millisecond):
			}
		}
		startGateway(ctx, fe, every(0))()
		Expect(servedDuringRegister).To(BeFalse(), "the frontend served while the registration ran")
		Expect(st.get()).To(Equal([]string{"listen", "drop privileges", "register", "serve"}))
		Expect(dialErr).NotTo(HaveOccurred(), "a TCP dial to the frontend while the registration runs")
	})

	It("registers once, as its instance id of service rgw, with the metadata, and sends its status", func(ctx SpecContext) {
		startGateway(ctx, fe, every(0))
		Expect(reg.registrations()).To(Equal([]registration{{Service: "rgw", Daemon: daemon, Metadata: md}}))
		Eventually(reg.sent).WithTimeout(10 * time.Second).WithPolling(10 * time.Millisecond).Should(Receive(Equal(statusSend{Status: emptySync})))

		Eventually(func(g Gomega) {
			e, err := reg.entry(ctx, daemon)
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(strconv.FormatUint(e.GID, 10)).To(Equal(daemon), "the global id of the entry's session")
			for k, v := range md {
				g.Expect(e.Metadata).To(HaveKeyWithValue(k, v))
			}
		}).WithContext(ctx).WithTimeout(30 * time.Second).WithPolling(500 * time.Millisecond).Should(Succeed())
	})

	// librados refuses a second registration of one connection with EEXIST
	// (https://github.com/ceph/ceph/blob/v19.2.7/src/librados/RadosClient.cc#L1074-L1076 at v19.2.7,
	// https://github.com/ceph/ceph/blob/v20.2.4/src/librados/RadosClient.cc#L1076-L1078 at v20.2.4).
	It("logs a refused registration at error level with the daemon, serves on, and sends no status", func(ctx SpecContext) {
		Expect(reg.ceph.ServiceRegister("rgw", daemon, md)).To(Succeed(), "the registration that has serve's refused")
		logs := captureLogs()
		startGateway(ctx, fe, every(10))
		Expect(reg.registrations()).To(HaveExactElements(HaveField("Err", MatchError(radosclient.ErrExists))))
		Expect(logs).To(gbytes.Say(`"level":"ERROR","msg":"registering in the manager's service map; serving without it",` +
			`"service":"rgw","daemon":"` + daemon + `","error":"rados: service register: file exists"`))
		conn, err := (&net.Dialer{}).DialContext(ctx, "tcp", fe.Addrs()[0].String())
		Expect(err).NotTo(HaveOccurred(), "the frontend serves on")
		Expect(conn.Close()).To(Succeed())
		Consistently(reg.sent).WithTimeout(200 * time.Millisecond).WithPolling(10 * time.Millisecond).ShouldNot(Receive())
	})
})

var _ = Describe("the status serve reports after registering", Label("integration"), func() {
	var (
		reg   *recordingRegistrar
		asked chan time.Duration
		fire  chan time.Time
	)

	BeforeEach(func(ctx SpecContext) {
		reg = connectRegistrar(ctx, &steps{})
		md := cli.ServiceMetadata(cli.ServiceIdentity{Name: "client.rgw.rgw-go", Zone: smZone, ZoneGroup: smZoneGroup, PID: os.Getpid()})
		Expect(reg.ServiceRegister("rgw", cli.ServiceDaemon(reg.conn), md)).To(Succeed())
		asked = make(chan time.Duration, 10)
		fire = make(chan time.Time)
	})

	// report runs the loop on a clock the spec moves: each wait it asks for
	// goes on asked, and passes when the spec sends on fire. The stop it
	// returns ends it and requires it to return nil.
	report := func(ctx context.Context, interval func() (int64, error)) (stop func()) {
		sctx, cancel := context.WithCancel(ctx)
		done := make(chan error, 1)
		go func() {
			done <- cli.ReportStatus(sctx, cli.ServiceMap{
				Registrar: reg, Daemon: cli.ServiceDaemon(reg.conn), Interval: interval,
				After: func(d time.Duration) <-chan time.Time {
					asked <- d
					return fire
				},
			})
		}()
		return func() {
			cancel()
			Eventually(done).WithTimeout(5 * time.Second).WithPolling(10 * time.Millisecond).Should(Receive(BeNil()))
		}
	}

	sends := func() {
		GinkgoHelper()
		Eventually(reg.sent).WithTimeout(5 * time.Second).WithPolling(10 * time.Millisecond).Should(Receive(Equal(statusSend{Status: emptySync})))
	}

	const short = 100 * time.Millisecond

	It("sends the empty sync list at once and after 10 s, after 5 s once the option reads 5, none after it reads 0, and returns nil on cancel",
		func(ctx SpecContext) {
			var interval atomic.Int64
			interval.Store(10)
			stop := report(ctx, func() (int64, error) { return interval.Load(), nil })
			sends()
			Eventually(asked).WithTimeout(5 * time.Second).WithPolling(10 * time.Millisecond).Should(Receive(Equal(10 * time.Second)))
			Consistently(reg.sent).WithTimeout(short).WithPolling(10 * time.Millisecond).ShouldNot(Receive())

			interval.Store(5)
			fire <- time.Time{}
			sends()
			Eventually(asked).WithTimeout(5 * time.Second).WithPolling(10 * time.Millisecond).Should(Receive(Equal(5 * time.Second)))

			interval.Store(0)
			fire <- time.Time{}
			sends()
			Consistently(asked).WithTimeout(short).WithPolling(10 * time.Millisecond).ShouldNot(Receive())
			Consistently(reg.sent).WithTimeout(short).WithPolling(10 * time.Millisecond).ShouldNot(Receive())
			stop()
		})

	// librados takes every status of a connected client, so the failure is the
	// connection's own, once closed.
	It("logs a failed send and makes the next one", func(ctx SpecContext) {
		logs := captureLogs()
		Expect(reg.conn.Close()).To(Succeed())
		stop := report(ctx, func() (int64, error) { return 10, nil })
		fails := func() {
			GinkgoHelper()
			Eventually(reg.sent).WithTimeout(5 * time.Second).WithPolling(10 * time.Millisecond).
				Should(Receive(And(HaveField("Status", emptySync), HaveField("Err", MatchError(radosclient.ErrClosed)))))
			Eventually(logs).WithTimeout(5 * time.Second).WithPolling(10 * time.Millisecond).Should(gbytes.Say(
				`"level":"ERROR","msg":"updating the gateway's status in the manager's service map","daemon":"` + cli.ServiceDaemon(reg.conn) + `"`))
			Eventually(asked).WithTimeout(5 * time.Second).WithPolling(10 * time.Millisecond).Should(Receive(Equal(10 * time.Second)))
		}
		fails()
		fire <- time.Time{}
		fails()
		stop()
	})

	It("logs an interval it cannot read, sends no more and returns nil on cancel", func(ctx SpecContext) {
		logs := captureLogs()
		without := cephconf.NewOptions(cephconf.MapGetter{})
		stop := report(ctx, func() (int64, error) { return without.Int64("rgw_sync_trace_servicemap_update_interval") })
		sends()
		Eventually(logs).WithTimeout(5 * time.Second).WithPolling(10 * time.Millisecond).Should(gbytes.Say(
			`"level":"ERROR","msg":"reading rgw_sync_trace_servicemap_update_interval; sending no more status"`))
		Consistently(asked).WithTimeout(short).WithPolling(10 * time.Millisecond).ShouldNot(Receive())
		stop()
	})
})
