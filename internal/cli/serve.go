package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math"
	"math/rand/v2"
	"net"
	"net/http"
	"net/http/pprof" //nolint:gosec // its handlers are registered on the --metrics-addr listener's own mux; nothing serves http.DefaultServeMux
	"os"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/spf13/cobra"
	"github.com/spf13/viper"
	"golang.org/x/sync/errgroup"

	"github.com/jhoblitt/rgw-go/internal/admin"
	"github.com/jhoblitt/rgw-go/internal/auth"
	"github.com/jhoblitt/rgw-go/internal/authz"
	"github.com/jhoblitt/rgw-go/internal/cephconf"
	"github.com/jhoblitt/rgw-go/internal/driver"
	"github.com/jhoblitt/rgw-go/internal/frontend"
	"github.com/jhoblitt/rgw-go/internal/memlimit"
	"github.com/jhoblitt/rgw-go/internal/metrics"
	"github.com/jhoblitt/rgw-go/internal/op"
	"github.com/jhoblitt/rgw-go/internal/radosclient"
	"github.com/jhoblitt/rgw-go/internal/radosclient/goceph"
	"github.com/jhoblitt/rgw-go/internal/s3"
	"github.com/jhoblitt/rgw-go/internal/version"
	"github.com/jhoblitt/rgw-go/internal/vhost"
)

func newServeCmd(v *viper.Viper) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "serve [flags] -- [radosgw options...]",
		Short: "Run the gateway with radosgw's command line",
		Long: "serve runs the gateway. Everything after -- is radosgw's command line, which\n" +
			"rgw-go also takes whole when it is invoked as radosgw.",
		RunE: func(cmd *cobra.Command, args []string) error {
			return serve(cmd.Context(), v, cmd.OutOrStdout(), args)
		},
	}
	f := cmd.Flags()
	f.String("metrics-addr", "", "HOST:PORT serving /metrics and /debug/pprof/, empty for none (RGW_GO_METRICS_ADDR)")
	f.String("rados-completions", string(goceph.ModeCallback),
		"how a RADOS completion wakes its request: sync, callback, or pipe (RGW_GO_RADOS_COMPLETIONS)")
	f.Float64("memory-limit-ratio", memlimit.DefaultRatio,
		"share of the cgroup v2 memory limit to set the Go runtime's soft memory limit to, 0 for none; "+
			"a GOMEMLIMIT in the environment is used instead (RGW_GO_MEMORY_LIMIT_RATIO)")
	f.Float64("memory-budget-ratio", driver.DefaultMemoryBudgetRatio,
		"share of the Go memory limit, or of 80% of physical memory without one, that the buffers of object data "+
			"may hold before requests wait, above 0 and at most 1 (RGW_GO_MEMORY_BUDGET_RATIO)")
	f.Bool("service-map", true,
		"register in the manager's service map and report the gateway's status there, as radosgw does (RGW_GO_SERVICE_MAP)")
	return cmd
}

// serveSettings are rgw-go's own serve flags.
type serveSettings struct {
	metricsAddr string
	mode        goceph.Mode
	// memoryLimitArg is --memory-limit-ratio as viper's string, which
	// validate parses into memoryLimitRatio: viper's GetFloat64 reads a value
	// that is not a number as 0, which would turn the limit off unannounced.
	memoryLimitArg   string
	memoryLimitRatio float64
	// memoryBudgetArg is --memory-budget-ratio as viper's string, parsed into
	// memoryBudgetRatio for the same reason.
	memoryBudgetArg   string
	memoryBudgetRatio float64
	// serviceMapArg is --service-map as viper's string, parsed into
	// serviceMap for the same reason: GetBool reads a value that is not a
	// boolean as false.
	serviceMapArg string
	serviceMap    bool
}

// validate checks s and returns it with its memory limit and memory budget
// ratios and its service map setting parsed.
func (s serveSettings) validate() (serveSettings, error) {
	switch s.mode {
	case goceph.ModeSync, goceph.ModeCallback, goceph.ModePipe:
	default:
		return s, fmt.Errorf("--rados-completions %q is not sync, callback or pipe", s.mode)
	}
	r, err := memlimit.ParseRatio(s.memoryLimitArg)
	if err != nil {
		return s, fmt.Errorf("--memory-limit-ratio %w", err)
	}
	s.memoryLimitRatio = r
	b, err := memlimit.ParseRatio(s.memoryBudgetArg)
	switch {
	case err != nil:
		return s, fmt.Errorf("--memory-budget-ratio %w", err)
	case b == 0:
		return s, fmt.Errorf("--memory-budget-ratio %q would leave the buffers unbounded; it takes a number above 0 and at most 1", s.memoryBudgetArg)
	}
	s.memoryBudgetRatio = b
	if s.serviceMap, err = strconv.ParseBool(s.serviceMapArg); err != nil {
		return s, fmt.Errorf("--service-map %q is not true or false", s.serviceMapArg)
	}
	return s, nil
}

// processSizer sizes the running process's Go memory limit; specs replace it
// so that none sets the test binary's own.
var processSizer = memlimit.ForProcess

// errNoArguments is radosgw's refusal of an empty command line, on which it
// exits 1
// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/rgw_main.cc#L90-L93 at v19.2.6
// and v20.2.4).
var errNoArguments = errors.New("-h or --help for usage")

// serve is radosgw's main: the command-line checks rgw_main.cc makes itself
// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/rgw_main.cc#L90-L97 at v19.2.6
// and v20.2.4), then global_pre_init's early arguments, CEPH_ARGS's included
// (https://github.com/ceph/ceph/blob/v19.2.6/src/global/global_init.cc#L110-L114),
// which may print the version and exit, then the gateway.
func serve(ctx context.Context, v *viper.Viper, stdout io.Writer, args []string) error {
	s := serveSettings{
		metricsAddr:     v.GetString("metrics-addr"),
		mode:            goceph.Mode(v.GetString("rados-completions")),
		memoryLimitArg:  v.GetString("memory-limit-ratio"),
		memoryBudgetArg: v.GetString("memory-budget-ratio"),
		serviceMapArg:   v.GetString("service-map"),
	}
	slog.DebugContext(ctx, "serve settings",
		slog.String("metrics_addr", s.metricsAddr), slog.String("rados_completions", string(s.mode)),
		slog.String("memory_limit_ratio", s.memoryLimitArg), slog.String("memory_budget_ratio", s.memoryBudgetArg),
		slog.String("service_map", s.serviceMapArg))
	if len(args) == 0 {
		return errNoArguments
	}
	if needUsage(args) {
		fmt.Fprint(stdout, usage)
		return nil
	}
	if env, ok := os.LookupEnv("CEPH_ARGS"); ok {
		args = envToVec(env, args)
	}
	early, err := cephconf.ParseEarly(args)
	if err != nil {
		return err
	}
	if early.Version {
		fmt.Fprintln(stdout, version.String())
		return nil
	}
	if s, err = s.validate(); err != nil {
		return err
	}
	return s.run(ctx, early)
}

// needUsage is ceph_argparse_need_usage, which radosgw asks of its command
// line alone, before CEPH_ARGS joins it: -h or --help anywhere, past a "--"
// too
// (https://github.com/ceph/ceph/blob/v19.2.6/src/common/ceph_argparse.cc#L575-L587 at v19.2.6,
// https://github.com/ceph/ceph/blob/v20.2.4/src/common/ceph_argparse.cc#L579-L591 at v20.2.4).
func needUsage(args []string) bool {
	return slices.ContainsFunc(args, func(a string) bool { return a == "-h" || a == "--help" })
}

// usage is radosgw's usage
// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/rgw_main.cc#L42-L56 at v19.2.6
// and v20.2.4, with generic_usage,
// https://github.com/ceph/ceph/blob/v19.2.6/src/common/ceph_argparse.cc#L550-L573 at v19.2.6,
// https://github.com/ceph/ceph/blob/v20.2.4/src/common/ceph_argparse.cc#L554-L577 at v20.2.4),
// then rgw-go's own settings.
var usage = `usage: radosgw [options...]
options:
  --rgw-region=<region>     region in which radosgw runs
  --rgw-zone=<zone>         zone in which radosgw runs
  --rgw-socket-path=<path>  specify a unix domain socket path
  -m monaddress[:port]      connect to specified monitor
  --keyring=<path>          path to radosgw keyring
  --logfile=<logfile>       file to log debug output
  --debug-rgw=<log-level>/<memory-level>  set radosgw debug level
  --conf/-c FILE    read configuration from the given configuration file
  --id/-i ID        set ID portion of my name
  --name/-n TYPE.ID set name
  --cluster NAME    set cluster name (default: ceph)
  --setuser USER    set uid to user or uid (and gid to user's gid)
  --setgroup GROUP  set gid to group or gid
  --version         show version and quit

  -d                run in foreground, log to stderr
  -f                run in foreground, log to usual location

  --debug_ms N      set message debug level (e.g. 1)

rgw-go logs to stderr and takes its own settings from the environment:
  RGW_GO_LOG_LEVEL           debug, info, warn or error (default info)
  RGW_GO_LOG_FORMAT          json or text (default json)
  RGW_GO_METRICS_ADDR        HOST:PORT serving /metrics and /debug/pprof/ (default none)
  RGW_GO_RADOS_COMPLETIONS   sync, callback or pipe (default callback)
  RGW_GO_MEMORY_LIMIT_RATIO  Go memory limit as a share of the cgroup's, 0 for none
                             (default ` + strconv.FormatFloat(memlimit.DefaultRatio, 'g', -1, 64) +
	`); a set GOMEMLIMIT is used instead
  RGW_GO_MEMORY_BUDGET_RATIO share of the Go memory limit that object data buffers
                             hold before requests wait, above 0 and at most 1
                             (default ` + strconv.FormatFloat(driver.DefaultMemoryBudgetRatio, 'g', -1, 64) + `)
  RGW_GO_SERVICE_MAP         true or false: register in the manager's service map
                             and report status there, as radosgw does (default true)
`

// envToVec is ceph's env_to_vec for a set CEPH_ARGS
// (https://github.com/ceph/ceph/blob/v19.2.6/src/common/ceph_argparse.cc#L91-L127 at v19.2.6,
// https://github.com/ceph/ceph/blob/v20.2.4/src/common/ceph_argparse.cc#L95-L131 at v20.2.4):
// env split on spaces, empty words dropped, then env's options, args's
// options, and, when either names any, a "--" followed by env's arguments
// and args's, each list split at its first "--".
func envToVec(env string, args []string) []string {
	var words []string
	for w := range strings.SplitSeq(env, " ") {
		if w != "" {
			words = append(words, w)
		}
	}
	envOpts, envArgs := splitDashDash(words)
	opts, rest := splitDashDash(args)
	out := slices.Concat(envOpts, opts)
	if len(envArgs) == 0 && len(rest) == 0 {
		return out
	}
	return slices.Concat(out, []string{"--"}, envArgs, rest)
}

// splitDashDash is ceph's split_dashdash: what precedes the first "--", and
// what follows it.
func splitDashDash(args []string) (opts, rest []string) {
	i := slices.Index(args, "--")
	if i < 0 {
		return args, nil
	}
	return args[:i], args[i+1:]
}

// radosgwDefaults are the defaults radosgw gives its own process before it
// reads any configuration
// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/rgw_main.cc#L79-L87 at v19.2.6
// and v20.2.4), as librados arguments that set the same default level
// (https://github.com/ceph/ceph/blob/v19.2.6/src/common/config.cc#L780-L791 at v19.2.6,
// https://github.com/ceph/ceph/blob/v20.2.4/src/common/config.cc#L781-L792 at v20.2.4),
// so the config file, the mon config store, CEPH_ARGS and the command line
// each still override them.
var radosgwDefaults = []string{
	"--default-debug_rgw=1/5",
	"--default-keyring=$rgw_data/keyring",
	"--default-objecter_inflight_ops=24576",
	"--default-ms_mon_client_mode=secure",
	"--default-auth_client_required=cephx",
}

// privilegeOptions are what global_init resolves the ids it drops to from,
// before it fetches the mon config.
var privilegeOptions = []string{"setuser", "setgroup", "setuser_match_path"}

// run starts the gateway in radosgw's order: connect to RADOS as the
// launching user, open the store, then the steps startup takes: bind every
// listener, drop privileges, register in the manager's service map and
// serve until ctx ends. It sizes the Go runtime's memory limit first, so
// that the limit holds for everything the gateway allocates.
func (s serveSettings) run(ctx context.Context, early cephconf.EarlyArgs) (err error) {
	limit := processSizer().Size(ctx, s.memoryLimitRatio)
	cfg := radosConfig(early, s.mode)
	ids, err := goceph.ConfiguredOptions(ctx, cfg, privilegeOptions...)
	if err != nil {
		return fmt.Errorf("reading the ceph configuration: %w", err)
	}
	cluster, err := goceph.Connect(ctx, cfg)
	if err != nil {
		return fmt.Errorf("connecting to rados: %w", err)
	}
	defer func() { err = errors.Join(err, cluster.Close()) }()

	conf := cephconf.NewOptions(cluster)
	apis, err := cephconf.EnabledAPIs(conf)
	if err != nil {
		return fmt.Errorf("reading rgw_enable_apis: %w", err)
	}
	if len(apis.Ignored) > 0 {
		slog.InfoContext(ctx, "ignoring apis", slog.Any("apis", apis.Ignored))
	}
	unserved, adminPath, s3On, err := unservedAPIs(conf, apis)
	if err != nil {
		return err
	}
	if apis.S3 && !s3On {
		slog.WarnContext(ctx, "not serving s3, rgw_swift_url_prefix puts swift at the root")
	}
	frontends, err := conf.String("rgw_frontends")
	if err != nil {
		return fmt.Errorf("reading rgw_frontends: %w", err)
	}
	spec, others, err := frontend.ParseFrontends(frontends)
	if err != nil {
		return fmt.Errorf("parsing rgw_frontends: %w", err)
	}
	if len(others) > 0 {
		slog.WarnContext(ctx, "ignoring frontends", slog.Any("frontends", others))
	}

	dopts, err := DriverOptions(ctx, conf, limit, s.memoryBudgetRatio)
	if err != nil {
		return err
	}
	store, err := driver.Open(ctx, cluster, conf, dopts)
	if err != nil {
		return fmt.Errorf("opening the driver: %w", err)
	}
	defer func() { err = errors.Join(err, store.Close()) }()
	reg := metrics.New()
	if err = watchStore(reg, s.mode, cluster, store); err != nil {
		return fmt.Errorf("watching rados metrics: %w", err)
	}
	zone := store.Zone()
	gw, err := NewGateway(conf, store, cluster.InstanceID(), reg)
	if err != nil {
		return err
	}
	env, s3cfg := gw.env, gw.cfg
	var s3h http.Handler
	if s3On {
		s3h = gw.S3Handler()
	}
	var adminH http.Handler
	if adminPath != "" {
		if env.ClusterID, err = cluster.FSID(); err != nil {
			return fmt.Errorf("reading the cluster fsid: %w", err)
		}
		prefix := strings.TrimPrefix(adminPath, "/")
		adminH = gw.AdminHandler(prefix)
		slog.InfoContext(ctx, "admin api mounted", slog.String("prefix", prefix))
	}
	root := newRouter(s3h, adminH, adminPath, newUnservedHandler(env, s3cfg), s3cfg, unserved)

	// frontend.New puts the request timeout's deadlines around root itself.
	fe, err := frontend.New(spec, root)
	if err != nil {
		return fmt.Errorf("configuring the frontend: %w", err)
	}
	sm := serviceMap{
		daemon:   serviceDaemon(cluster),
		interval: func() (int64, error) { return conf.Int64("rgw_sync_trace_servicemap_update_interval") },
		after:    time.After,
	}
	if sm.registrar, sm.metadata, err = serviceRegistration(ctx, s.serviceMap, cluster, conf, store, early.Name, frontends); err != nil {
		return err
	}
	return startup{
		frontend:    fe,
		metricsAddr: s.metricsAddr,
		registry:    reg,
		dropPrivileges: func() error {
			return cephconf.DropPrivileges(cephconf.NewOptions(cephconf.MapGetter(ids)))
		},
		serviceMap: sm,
		run:        store.Run,
		endWaits:   store.EndWaits,
		logAttrs:   []slog.Attr{slog.String("zone", zone.Name), slog.String("release", store.Release().String())},
	}.start(ctx)
}

// radosConfig is the configuration serve connects to RADOS with: the early
// arguments' cluster, name and config file, and the rest of the command
// line after radosgw's own defaults.
func radosConfig(early cephconf.EarlyArgs, mode goceph.Mode) goceph.Config {
	return goceph.Config{
		Cluster:      early.Cluster,
		Name:         early.Name,
		ConfigFile:   early.ConfFile,
		NoConfigFile: early.NoConfigFile,
		Args:         slices.Concat(radosgwDefaults, early.Rest),
		Mode:         mode,
	}
}

// frontendServer is the frontend startup binds and serves.
type frontendServer interface {
	Listen() error
	Serve(ctx context.Context) error
	Addrs() []net.Addr
}

// startup is what run does once the store is open, in radosgw's order:
// the frontend's and the metrics listener's listen, the privileges'
// drop, the registration in the manager's service map once every frontend
// runs
// (https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_appmain.cc#L516-L521 at v19.2.7,
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_appmain.cc#L524-L529 at v20.2.4),
// then serving, with the status reports beside it after a registration.
type startup struct {
	frontend frontendServer
	// metricsAddr is --metrics-addr, "" for no metrics listener.
	metricsAddr    string
	registry       *metrics.Registry
	dropPrivileges func() error
	serviceMap     serviceMap
	// run is the store's background workers.
	run func(context.Context) error
	// endWaits is the store's, for the end of the drain (endingWaits).
	endWaits func()
	// logAttrs go on the serving line.
	logAttrs []slog.Attr
}

// start runs the steps and serves until ctx ends.
func (st startup) start(ctx context.Context) error {
	if err := st.frontend.Listen(); err != nil {
		return fmt.Errorf("starting the frontend: %w", err)
	}
	var metricsLn net.Listener
	if st.metricsAddr != "" {
		var err error
		if metricsLn, err = (&net.ListenConfig{}).Listen(ctx, "tcp", st.metricsAddr); err != nil {
			return fmt.Errorf("listening on --metrics-addr %s: %w", st.metricsAddr, err)
		}
	}
	if err := st.dropPrivileges(); err != nil {
		return fmt.Errorf("dropping privileges: %w", err)
	}
	registered := st.serviceMap.register(ctx)

	g, gctx := errgroup.WithContext(ctx)
	serveAndRun(gctx, g, endingWaits(st.frontend.Serve, frontend.DrainTimeout, st.endWaits), st.run)
	if metricsLn != nil {
		// The server it composes is a spec's to read, not serve's.
		serveMetrics(gctx, g, metricsLn, st.registry)
	}
	if registered {
		g.Go(func() error { return st.serviceMap.report(gctx) })
	}
	addrs := make([]string, 0, len(st.frontend.Addrs()))
	for _, a := range st.frontend.Addrs() {
		addrs = append(addrs, a.String())
	}
	var metricsAddr string
	if metricsLn != nil {
		metricsAddr = metricsLn.Addr().String()
	}
	slog.LogAttrs(ctx, slog.LevelInfo, "serving",
		append([]slog.Attr{slog.Any("addrs", addrs), slog.String("metrics_addr", metricsAddr)}, st.logAttrs...)...)
	return g.Wait()
}

// Gateway is what serve builds its handlers from over an open store: the
// store's environment with the authorizer, the metrics and the host id set,
// the authenticator, and the S3 handler's options. The S3 handler, the admin
// API and the router share the environment.
type Gateway struct {
	env      *op.Env
	verifier s3.Authenticator
	cfg      s3.Config
}

// DriverOptions are the options serve opens the store with: the cap on the
// requests the gateway admits, rgw_max_concurrent_requests, which NewGateway
// takes back from the store, so the two are one value; and the memory
// budget's sizing, from the Go memory limit memlimit left and the budget's
// ratio. A limit of 0 or less, which GOMEMLIMIT=0 or a cgroup limit that
// scales to nothing leaves, is logged and taken as no limit, so the budget
// is sized from physical memory: serve never opens the driver without one.
func DriverOptions(ctx context.Context, conf *cephconf.Options, limit memlimit.Result, budgetRatio float64) (driver.Options, error) {
	maxConcurrent, err := conf.Int64("rgw_max_concurrent_requests")
	if err != nil {
		return driver.Options{}, fmt.Errorf("reading rgw_max_concurrent_requests: %w", err)
	}
	memLimit := limit.Limit
	if memLimit <= 0 {
		slog.WarnContext(ctx, "the go memory limit is not positive; sizing the memory budget from physical memory",
			slog.Int64("memory_limit_bytes", memLimit))
		memLimit = math.MaxInt64
	}
	return driver.Options{MaxConcurrentRequests: maxConcurrent, MemoryLimit: memLimit, MemoryBudgetRatio: budgetRatio}, nil
}

// gatewayStore is what the S3 handler's options come from besides the
// configuration: the zone, and the request cap the store was opened with.
type gatewayStore interface {
	op.ZoneInfo
	MaxConcurrentRequests() int64
}

// NewGateway reads the authorizer's, the S3 handler's and the
// authenticator's options through conf and builds serve's gateway over
// store, observed by m, for the RADOS client instanceID names. Its request
// cap is the one store was opened with (DriverOptions).
func NewGateway(conf *cephconf.Options, store *driver.Store, instanceID uint64, m op.Metrics) (*Gateway, error) {
	env := store.Env()
	authzCfg, err := authz.ConfigFrom(conf, store.Release())
	if err != nil {
		return nil, err
	}
	env.Authz = authz.New(authzCfg)
	env.Metrics = m
	env.HostID = op.HostID(instanceID, store.Zone().Name, store.ZoneGroup().Name)
	cfg, authCfg, err := gatewayConfigs(conf, store, instanceID)
	if err != nil {
		return nil, err
	}
	return newGateway(env, auth.New(authCfg, store, store), cfg), nil
}

// gatewayConfigs reads the S3 handler's options and the authenticator's
// through conf. The authenticator reads a Host under the S3 handler's
// hostnames, so that SigV2 signs the bucket a request is served from.
func gatewayConfigs(conf *cephconf.Options, zi gatewayStore, instanceID uint64) (cfg s3.Config, authCfg auth.Config, err error) {
	if cfg, err = s3Config(conf, zi, instanceID); err != nil {
		return s3.Config{}, auth.Config{}, err
	}
	if authCfg, err = auth.ConfigFrom(conf, cfg.HostNames()); err != nil {
		return s3.Config{}, auth.Config{}, fmt.Errorf("reading auth options: %w", err)
	}
	return cfg, authCfg, nil
}

// newGateway is the gateway over env that authenticates through a and
// serves S3 with cfg. Its S3 and admin handlers count their requests in one
// count that cfg.MaxConcurrent caps, as radosgw's beast frontend throttles
// every request, S3 or admin, through its one scheduler once get_op has
// found the op
// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/rgw_asio_frontend.cc#L470 and
// https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/rgw_asio_frontend.cc#L508-L522 at v19.2.6,
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_asio_frontend.cc#L425 and
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_asio_frontend.cc#L460-L474 at v20.2.4;
// https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/rgw_process.cc#L330-L338 at v19.2.6,
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_process.cc#L332-L340 at v20.2.4).
func newGateway(env *op.Env, a s3.Authenticator, cfg s3.Config) *Gateway {
	cfg.InFlight = new(atomic.Int64)
	return &Gateway{env: env, verifier: a, cfg: cfg}
}

// S3Handler is the S3 handler serve serves.
func (g *Gateway) S3Handler() *s3.Handler {
	return s3.NewHandler(g.env, g.verifier, g.cfg)
}

// AdminHandler is the admin API serve mounts at prefix, rgw_admin_entry
// without its leading slash, with the S3 handler's transaction ids, Server
// header, hostnames, request cap and count.
func (g *Gateway) AdminHandler(prefix string) *admin.Handler {
	return admin.NewHandler(g.env, g.verifier, admin.Config{
		Prefix:        prefix,
		TransIDSuffix: g.cfg.TransIDSuffix,
		ServerHeader:  g.cfg.ServerHeader,
		MaxConcurrent: g.cfg.MaxConcurrent,
		InFlight:      g.cfg.InFlight,
		HostNames:     g.cfg.HostNames(),
	})
}

// serveAndRun starts the frontend's serve and the store's run in g. run's
// context ends once serve has returned, not with gctx: radosgw stops its
// frontends before it finalizes the usage logger and closes the store
// (AppMain::shutdown,
// https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/rgw_appmain.cc#L589,
// https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/rgw_appmain.cc#L593
// and
// https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/rgw_appmain.cc#L604 at v19.2.6,
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_appmain.cc#L624,
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_appmain.cc#L628
// and
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_appmain.cc#L644 at v20.2.4),
// so the workers, the usage log's last flush among them, outlive the
// drain. A run that fails ends gctx, and with it serve.
func serveAndRun(gctx context.Context, g *errgroup.Group, serve, run func(context.Context) error) {
	runCtx, stopRun := context.WithCancel(context.WithoutCancel(gctx))
	g.Go(func() error {
		defer stopRun()
		return serve(gctx)
	})
	g.Go(func() error { return run(runCtx) })
}

// endingWaits is serve, with end called as soon as serve has had drain to stop
// in, or has returned. A drain that expires ends its requests' contexts, but
// serve waits for their handlers, and the store's workers for serve.
func endingWaits(serve func(context.Context) error, drain time.Duration, end func()) func(context.Context) error {
	return func(ctx context.Context) error {
		defer end()
		defer context.AfterFunc(ctx, func() { time.AfterFunc(drain, end) })()
		return serve(ctx)
	}
}

// errNoStats is a RADOS client without the stats the rgw_go_rados_* metrics
// report.
var errNoStats = errors.New("the rados client reports no stats")

// watchStore reports c's RADOS stats under mode and store's memory budget
// in reg.
func watchStore(reg *metrics.Registry, mode goceph.Mode, c radosclient.Cluster, store metrics.MemoryBudgetReporter) error {
	if err := watchRADOS(reg, mode, c); err != nil {
		return err
	}
	reg.WatchMemoryBudget(store)
	return nil
}

// watchRADOS reports c's RADOS stats in reg under mode.
func watchRADOS(reg *metrics.Registry, mode goceph.Mode, c radosclient.Cluster) error {
	sr, ok := c.(radosclient.StatsReporter)
	if !ok {
		return fmt.Errorf("%T: %w", c, errNoStats)
	}
	reg.WatchRADOS(string(mode), sr)
	return nil
}

// s3Config reads the options the S3 handler takes: rgw_dns_name joined with
// the zonegroup's hostnames as rgw_rest_init joins them
// (https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_rest.cc#L215-L223 at v19.2.7
// and v20.2.4); the website names, rgw_dns_s3website_name taken whole and
// joined with the zonegroup's hostnames_s3website, an unset option giving
// none, as rgw_rest_init erases an empty name
// (https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_rest.cc#L235-L238 at v19.2.7
// and v20.2.4); s3website's place in rgw_enable_apis (cephconf.APIs); the
// Server header end_header sends, rgw_service_provider_name when it is set
// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/rgw_rest.cc#L637-L642 at v19.2.6,
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_rest.cc#L642-L647 at v20.2.4);
// and the request cap zi was opened with.
func s3Config(conf *cephconf.Options, zi gatewayStore, instanceID uint64) (s3.Config, error) {
	dns, err := conf.ListOn("rgw_dns_name", cephconf.DNSNameDelims)
	if err != nil {
		return s3.Config{}, fmt.Errorf("reading rgw_dns_name: %w", err)
	}
	websiteName, err := conf.String("rgw_dns_s3website_name")
	if err != nil {
		return s3.Config{}, fmt.Errorf("reading rgw_dns_s3website_name: %w", err)
	}
	apis, err := cephconf.EnabledAPIs(conf)
	if err != nil {
		return s3.Config{}, fmt.Errorf("reading rgw_enable_apis: %w", err)
	}
	zg := zi.ZoneGroup()
	var websiteNames []string
	if websiteName != "" {
		websiteNames = append(websiteNames, websiteName)
	}
	websiteNames = append(websiteNames, zg.HostnamesS3Website...)
	maxConcurrent := zi.MaxConcurrentRequests()
	server, err := conf.String("rgw_service_provider_name")
	if err != nil {
		return s3.Config{}, fmt.Errorf("reading rgw_service_provider_name: %w", err)
	}
	if server == "" {
		server = "Ceph Object Gateway (" + zi.Release().String() + ")"
	}
	return s3.Config{
		DNSNames:      append(dns, zg.Hostnames...),
		WebsiteNames:  websiteNames,
		Website:       apis.Website,
		WebsiteFirst:  apis.WebsiteFirst,
		MaxConcurrent: int(maxConcurrent),
		TransIDSuffix: op.TransIDSuffix(instanceID, zi.Zone().Name),
		ServerHeader:  server,
	}, nil
}

// unservedAPIs lays out the REST managers radosgw registers for the enabled
// APIs other than S3
// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/rgw_appmain.cc#L307-L366 at v19.2.6,
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_appmain.cc#L316-L375 at v20.2.4):
// Swift at rgw_swift_url_prefix, Swift auth at rgw_swift_auth_entry, the
// admin API at rgw_admin_entry and the zero API, in that order. paths are
// where a manager rgw-go does not serve sits, each entry's own and the
// parents register_resource adds for a nested one; adminPath is where the
// admin API sits, "" when it is off or a later registration replaced it.
// s3On reports whether S3 is the default manager: radosgw leaves it out
// when rgw_swift_url_prefix is "/", which puts Swift at the root.
func unservedAPIs(conf *cephconf.Options, apis cephconf.APIs) (paths []string, adminPath string, s3On bool, err error) {
	var swift, swiftAuth, adminEntry string
	for _, o := range []struct {
		name string
		v    *string
	}{{"rgw_swift_url_prefix", &swift}, {"rgw_swift_auth_entry", &swiftAuth}, {"rgw_admin_entry", &adminEntry}} {
		if *o.v, err = conf.String(o.name); err != nil {
			return nil, "", false, fmt.Errorf("reading %s: %w", o.name, err)
		}
	}
	swiftAtRoot := swift == "/"
	var m managers
	if slices.Contains(apis.Ignored, "swift") && !swiftAtRoot {
		m.register(swift, false)
	}
	if slices.Contains(apis.Ignored, "swift_auth") {
		m.register(swiftAuth, false)
	}
	if apis.Admin {
		m.register(adminEntry, true)
	}
	if slices.Contains(apis.Ignored, "zero") {
		m.register("zero", false)
	}
	for _, p := range m.order {
		if m.isAdmin[p] {
			adminPath = p
		} else {
			paths = append(paths, p)
		}
	}
	return paths, adminPath, apis.S3 && !swiftAtRoot, nil
}

// managers is the top-level resource map RGWRESTMgr::register_resource
// builds: a path holds the manager registered there last, and a parent
// path it adds for a nested entry holds a manager with no handler unless
// one is there already
// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/rgw_rest.cc#L1935-L1966 at v19.2.6,
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_rest.cc#L1952-L1983 at v20.2.4).
type managers struct {
	order []string
	// isAdmin is true where the admin API sits, false where a manager
	// rgw-go does not serve does.
	isAdmin map[string]bool
}

func (m *managers) register(entry string, isAdmin bool) {
	if m.isAdmin == nil {
		m.isAdmin = map[string]bool{}
	}
	ps := resourcePaths(entry)
	for i, p := range ps {
		_, exists := m.isAdmin[p]
		if !exists {
			m.order = append(m.order, p)
		}
		if i == 0 {
			m.isAdmin[p] = isAdmin
		} else if !exists {
			m.isAdmin[p] = false
		}
	}
}

// resourcePaths are the paths RGWRESTMgr::register_resource puts a manager
// at for entry: r = "/"+entry, and r up to each "/" in it past the first and
// before the last byte, where it adds a manager with no handler
// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/rgw_rest.cc#L1935-L1966 at v19.2.6,
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_rest.cc#L1952-L1983 at v20.2.4).
func resourcePaths(entry string) []string {
	r := "/" + entry
	paths := []string{r}
	for i := 1; ; i++ {
		j := strings.IndexByte(r[i:], '/')
		if j < 0 || i+j == len(r)-1 {
			return paths
		}
		i += j
		paths = append(paths, r[:i])
	}
}

// router is RGWREST::get_handler's manager lookup
// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/rgw_rest.cc#L2276-L2304 at v19.2.6,
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_rest.cc#L2298-L2326 at v20.2.4).
// A request whose decoded URI, the path with a virtual-hosted bucket in
// front, is at or under the admin API's path or an unserved one goes to the
// manager at the longest of those paths, as RGWRESTMgr::get_resource_mgr
// matches them
// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/rgw_rest.cc#L1974-L1997 at v19.2.6,
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_rest.cc#L1991-L2014 at v20.2.4):
// the admin handler, or unserved. Any other request goes to S3, the default
// manager, or to unserved when S3 is off. A request whose decoded URI,
// Host-named bucket included, would come from a malformed percent-escape
// (s3.MalformedPath) is answered as net/http answers one in an origin-form
// path, before any handler, and so is one whose query a signature and the
// argument parsers can read differently (s3.AmbiguousQuery).
type router struct {
	s3, admin, unserved http.Handler
	cfg                 s3.Config
	adminPath           string
	paths               []string
}

// newRouter routes to s3h, nil when S3 is off, adminH at adminPath, nil when
// the admin API is off, and unserved at paths.
func newRouter(s3h, adminH http.Handler, adminPath string, unserved http.Handler, cfg s3.Config, paths []string) http.Handler {
	return router{s3: s3h, admin: adminH, unserved: unserved, cfg: cfg, adminPath: adminPath, paths: paths}
}

func (rt router) ServeHTTP(w http.ResponseWriter, req *http.Request) {
	_, query := vhost.RequestTarget(req)
	if s3.MalformedPath(req, rt.cfg.HostNames()) || s3.AmbiguousQuery(query) {
		badRequest(w)
		return
	}
	uri := s3.DecodedURI(req, rt.cfg.HostNames())
	matched, toAdmin := "", false
	if rt.admin != nil && under(uri, rt.adminPath) {
		matched, toAdmin = rt.adminPath, true
	}
	for _, p := range rt.paths {
		if len(p) > len(matched) && under(uri, p) {
			matched, toAdmin = p, false
		}
	}
	switch {
	case toAdmin:
		rt.admin.ServeHTTP(w, req)
	case matched != "" || rt.s3 == nil:
		rt.unserved.ServeHTTP(w, req)
	default:
		rt.s3.ServeHTTP(w, req)
	}
}

// badRequest writes the response net/http's server writes for a request it
// cannot parse, a request-target url.ParseRequestURI refuses among them
// (net/http/server.go:2063-2100 at Go 1.27.1).
func badRequest(w http.ResponseWriter) {
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.Header().Set("Connection", "close")
	w.WriteHeader(http.StatusBadRequest)
	// A failed write means the client is gone, with no one left to tell.
	_, _ = io.WriteString(w, "400 Bad Request") //nolint:errcheck // see above
}

// under reports whether path is the resource p or below it.
func under(path, p string) bool {
	rest, ok := strings.CutPrefix(path, p)
	return ok && (rest == "" || rest[0] == '/')
}

// unservedHandler answers a request no manager rgw-go serves takes as
// radosgw answers one it finds no handler for: 405 MethodNotAllowed, or 400
// InvalidRequest when the decoded URI the router matched holds a NUL, which
// preprocess refuses before the lookup
// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/rgw_rest.cc#L2182-L2186 at v19.2.6,
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_rest.cc#L2204-L2208 at v20.2.4;
// abort_early from process_request,
// https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/rgw_process.cc#L316-L318 at v19.2.6,
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_process.cc#L318-L320 at v20.2.4).
// process_request logs no usage for such a request, since it sets
// should_log only past that point
// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/rgw_process.cc#L322 at v19.2.6,
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_process.cc#L324 at v20.2.4),
// and draws each request's id at random (StoreDriver::get_new_req_id,
// https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/rgw_sal_store.h#L27-L29 at v19.2.6,
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_sal_store.h#L101-L103 at v20.2.4).
type unservedHandler struct {
	env     *op.Env
	metrics op.Metrics
	cfg     s3.Config
}

func newUnservedHandler(env *op.Env, cfg s3.Config) http.Handler {
	h := unservedHandler{env: env, metrics: env.Metrics, cfg: cfg}
	if h.metrics == nil {
		h.metrics = op.NopMetrics{}
	}
	return h
}

func (h unservedHandler) ServeHTTP(w http.ResponseWriter, req *http.Request) {
	start := time.Now()
	h.metrics.InFlight(1)
	defer h.metrics.InFlight(-1)
	now := h.env.Clock()
	r := &op.Request{ID: op.TransID(rand.Uint64(), now, h.cfg.TransIDSuffix), Env: h.env, Time: now, Method: req.Method} //nolint:gosec // a request id must be unique, not unpredictable
	if h.cfg.ServerHeader != "" {
		w.Header().Set("Server", h.cfg.ServerHeader)
	}
	refusal := op.ErrMethodNotAllowed
	if strings.IndexByte(s3.DecodedURI(req, h.cfg.HostNames()), 0) >= 0 {
		refusal = op.ErrInvalidRequest
	}
	cw := &countingWriter{ResponseWriter: w, head: req.Method == http.MethodHead}
	s3.WriteError(req.Context(), cw, r, refusal)
	h.metrics.Observe("unknown", refusal.Status, time.Since(start), 0, cw.n)
}

// countingWriter counts the body bytes written, none for a HEAD, whose body
// net/http discards.
type countingWriter struct {
	http.ResponseWriter
	head bool
	n    int64
}

func (w *countingWriter) Write(p []byte) (int, error) {
	n, err := w.ResponseWriter.Write(p)
	if !w.head {
		w.n += int64(n)
	}
	return n, err
}

// serverDeadlines are the deadlines an http.Server holds a connection to,
// net/http's four. For a listener whose handlers each finish a request
// within one deadline they are the whole bound it needs, which is the
// metrics listener's case: the only body one of them reads is pprof.Symbol's
// list of program counters, and the only ones that hold a connection for a
// while are pprof's, which push their own deadline out, as write below says.
// The frontend serves uploads and downloads that may take many deadlines in
// all, so there each read and write is timed on its own instead
// (withDeadlines).
type serverDeadlines struct {
	// header bounds the read of a request's header, armed before its first
	// byte (ReadHeaderTimeout, net/http/server.go:2058-2060 and :2197-2201
	// at go1.27.3).
	header time.Duration
	// read bounds every read net/http makes once a request's header is in:
	// a body a handler reads, and the drain of a declared body no handler
	// read, which net/http makes with no handler to run it, before it sends
	// the response where no handler enabled full duplex
	// (chunkWriter.writeHeader, net/http/server.go:1456-1476 at go1.27.3)
	// and after it where one did (finishRequest, :1737). One deadline for
	// all of them, armed when the header has been read (ReadTimeout,
	// net/http/server.go:1037-1040 and :1103), and cleared again for a
	// request with nothing left to read, whose background read takes the
	// connection instead (:2143-2147 and connReader.startBackgroundRead,
	// :731-743), so it cannot cut a response a handler is still producing.
	read time.Duration
	// write bounds the time a response takes to be produced and sent, armed
	// when the request's header has been read (WriteTimeout,
	// net/http/server.go:1042-1046 at go1.27.3). A pprof endpoint that
	// watches the process for a while first pushes the deadline out by that
	// time, so this bounds the sending and not the watching
	// (configureWriteDeadline, net/http/pprof/pprof.go:123-131 at go1.27.3,
	// called by Profile at :151, by Trace at :177 and for a delta profile
	// at :287). The push is the caller's to ask for, and it is as long as the
	// caller asks: profile?seconds= and trace?seconds= hold a connection, a
	// goroutine and the process's one profiler for whatever they name, which
	// no deadline here can bound.
	write time.Duration
	// idle bounds the wait for the next request on a kept-alive connection
	// (IdleTimeout, net/http/server.go:2183-2187 at go1.27.3). A zero idle
	// is the read deadline (:3768-3773), and a zero header is as well
	// (:3775-3780), so each is set rather than left to that.
	idle time.Duration
}

// metricsDeadlines bound every read and write the metrics listener makes.
// Nothing legitimate sends it a body but pprof.Symbol's list of program
// counters (net/http/pprof/pprof.go:200-201 and :209-237 at go1.27.3), so
// the 10 s the header read had is the whole read budget, and a kept-alive
// connection waits no longer than that between requests: a scraper
// reconnects, where a peer that opened a connection and went quiet is gone.
//
// The write budget is the one number no endpoint bounds for itself, and two
// responses contend for it. One is /debug/pprof/goroutine with debug=2,
// linear in goroutines: 5.8 MB for 1024 and 23 MB for 4096, produced in
// 66 ms and 355 ms (go1.27.3, 2026-11-30, 5,658 B a goroutine for stacks 40
// frames deep, of which the absolute source path printed on every frame line
// is a large part, so a -trimpath release writes less). 1024 is radosgw's
// default rgw_max_concurrent_requests
// (https://github.com/ceph/ceph/blob/v19.2.7/src/common/options/rgw.yaml.in#L3471-L3477 at v19.2.7,
// https://github.com/ceph/ceph/blob/v20.2.4/src/common/options/rgw.yaml.in#L3650-L3656 at v20.2.4),
// which caps requests in flight rather than goroutines — a connection holds
// one whether or not its request was admitted — but a connection waiting for
// a request stands a few frames deep where a handler stands tens. The dump is
// the larger of the two: the other is a symbol lookup filled with program
// counters, which maxMetricsBody bounds at 6.2 MB.
//
// Two minutes takes 23 MB at 193 KB/s, 6.2 MB at 52 KB/s and 5.8 MB at
// 48 KB/s, under any link an operator reads a gateway's stacks over, and
// still bounds a peer that asks for a response and never reads it, which
// would otherwise hold a connection and its goroutine for as long as it
// stayed silent.
var metricsDeadlines = serverDeadlines{
	header: 10 * time.Second,
	read:   10 * time.Second,
	write:  2 * time.Minute,
	idle:   10 * time.Second,
}

// maxMetricsBody bounds a symbol lookup, which the deadlines bound in time
// alone. Four of the handlers below read a request body: Profile, Trace,
// the one behind a profile's name and that one's delta form take their
// parameters through r.FormValue, which parses a urlencoded POST
// (net/http/pprof/pprof.go:146, :172, :257-265 and :289 at go1.27.3), and
// Index reaches the last two by delegating to them. pprof.Symbol is the one
// whose answer is a multiple of the body it reads, which is what this
// bounds: it buffers a line naming the symbol for every program counter it
// is given, so what it is given bounds what it answers. The multiplier is a
// symbol line over the counter that names it, and the caller picks the
// counter, so the ceiling is the longest name the binary holds: 23.56x
// here, a 202-byte promhttp response-writer wrapper, with 25 of the
// binary's 18,471 text symbols within a tenth of it and the median at 6.56x
// (measured against this binary at go1.27.3, 2026-11-30; the 970 generic
// instantiations do not reach it, since the runtime elides their type
// arguments). Uncapped, a counter repeated to fill 16 MiB came back as 142
// MB and took 645 MB of heap with it, from one request, and rgw-go sizes
// its heap from its cgroup limit.
//
// 256 KiB is the number because the lookup has two forms and this bounds
// both: the counters ride in the body of a POST, which this caps, or in the
// query of a GET, which net/http caps at MaxHeaderBytes, set to the same
// number below, plus the 4 KiB of bufio slop it reads past it
// (initialReadLimitSize, net/http/server.go:960-961 at go1.27.3, over
// DefaultMaxHeaderBytes, :939). The two are separate budgets rather than
// one, so a request can spend both, and one that does amplifies only the
// form Symbol reads. A client asking this server to symbolize anything is
// already unusual — a Go profile arrives with its locations named, so go
// tool pprof sends no list at all — and 256 KiB holds 29,127 counters as go
// tool pprof writes an address, 1.58 times the binary's 18,471 functions. A
// client asks about one counter for every location it cannot name, and a
// profile holds many inside one function, so the function count is not the
// bound; a list that long against a binary this size is well past naming
// every function once. An over-cap request is answered 200 with `reading
// request: http: request body too large` where the symbols would be, since
// Symbol writes its first line before it reads, so a client that does not
// read the body's last line takes a partial table for a whole one.
const maxMetricsBody = 256 << 10

// serveMetrics serves reg at /metrics and net/http/pprof at /debug/pprof/ on
// ln until ctx ends, then drains for up to the frontend's DrainTimeout, under
// the deadlines the metrics listener holds every connection to.
func serveMetrics(ctx context.Context, g *errgroup.Group, ln net.Listener, reg *metrics.Registry) *http.Server {
	return serveMetricsWithin(ctx, g, ln, reg, metricsDeadlines)
}

// serveMetricsWithin is serveMetrics under d, which a spec shortens so that
// it can outlast a deadline without waiting out a production one. It returns
// the server it serves with, which a spec reads the bounds off that serve
// itself composed; serve has no use for it.
func serveMetricsWithin(ctx context.Context, g *errgroup.Group, ln net.Listener, reg *metrics.Registry,
	d serverDeadlines,
) *http.Server {
	mux := http.NewServeMux()
	mux.Handle("/metrics", reg.Handler())
	mux.HandleFunc("/debug/pprof/", pprof.Index)
	mux.HandleFunc("/debug/pprof/cmdline", pprof.Cmdline)
	mux.HandleFunc("/debug/pprof/profile", pprof.Profile)
	mux.HandleFunc("/debug/pprof/symbol", pprof.Symbol)
	mux.HandleFunc("/debug/pprof/trace", pprof.Trace)
	srv := &http.Server{
		Handler:           http.MaxBytesHandler(mux, maxMetricsBody),
		ReadHeaderTimeout: d.header,
		ReadTimeout:       d.read,
		WriteTimeout:      d.write,
		IdleTimeout:       d.idle,
		// The other form of a symbol lookup, where the counters ride in
		// the query, is bounded by this rather than by the body cap.
		MaxHeaderBytes: maxMetricsBody,
	}
	g.Go(func() error {
		if err := srv.Serve(ln); !errors.Is(err, http.ErrServerClosed) {
			return fmt.Errorf("serving metrics on %s: %w", ln.Addr(), err)
		}
		return nil
	})
	g.Go(func() error {
		<-ctx.Done()
		drainCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), frontend.DrainTimeout)
		defer cancel()
		if err := srv.Shutdown(drainCtx); err != nil {
			slog.WarnContext(ctx, "metrics listener closed with requests running", slog.Any("error", err))
		}
		return srv.Close()
	})
	return srv
}
