// Package checkcluster runs the specs that need a cluster on one, and keeps
// the clusters a host shares.
package checkcluster

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/spf13/cobra"
	"github.com/spf13/viper"

	"github.com/jhoblitt/rgw-go/internal/testutil/checkrun"
	"github.com/jhoblitt/rgw-go/internal/version"
)

const envPrefix = "CHECKCLUSTER"

// Run executes the checkcluster command against args.
func Run(ctx context.Context, args []string, stdin io.Reader, stdout, stderr io.Writer) error {
	// cobra reads os.Args[1:] in place of nil args.
	if args == nil {
		args = []string{}
	}
	cmd := newRootCmd(stdin, stdout, stderr)
	cmd.SetArgs(args)
	return cmd.ExecuteContext(ctx)
}

func newRootCmd(stdin io.Reader, stdout, stderr io.Writer) *cobra.Command {
	v := viper.New()
	cmd := &cobra.Command{
		Use:           "checkcluster",
		Short:         "Run the specs that need a Ceph cluster on one",
		Version:       version.String(),
		SilenceUsage:  true,
		SilenceErrors: true,
		Args:          cobra.NoArgs,
		PersistentPreRunE: func(cmd *cobra.Command, _ []string) error {
			return configure(cmd, v, stderr)
		},
	}
	cmd.SetIn(stdin)
	cmd.SetOut(stdout)
	cmd.SetErr(stderr)
	pf := cmd.PersistentFlags()
	pf.String("config", "", "config file to read after flags and environment")
	pf.String("log-level", "info", "log level: debug, info, warn, or error (CHECKCLUSTER_LOG_LEVEL)")
	pf.String("log-format", "text", "log format: json or text (CHECKCLUSTER_LOG_FORMAT)")
	pf.String("release", "", "the cluster's release: "+strings.Join(checkrun.Releases, " or "))
	cmd.AddCommand(newBuildCmd(v), newRunCmd(v), newSharedCmd(v))
	return cmd
}

func newBuildCmd(v *viper.Viper) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "build --tags TAGS",
		Short: "Compile what run --built needs, for either release",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			root, err := findRoot()
			if err != nil {
				return err
			}
			c := checkout{root: root, tags: v.GetString("tags"), stdout: cmd.OutOrStdout(), stderr: cmd.ErrOrStderr()}
			return c.build(cmd.Context(), strings.Fields(v.GetString("packages")))
		},
	}
	addPackageFlags(cmd)
	return cmd
}

func newRunCmd(v *viper.Viper) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "run --release RELEASE --tags TAGS",
		Short: "Run the packages' cluster specs, every package's by default",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			part, err := checkrun.ParsePart(v.GetString("part"))
			if err != nil {
				return fmt.Errorf("--part, or %s_PART: %w", envPrefix, err)
			}
			release, root, err := target(v)
			if err != nil {
				return err
			}
			ctx := cmd.Context()
			st, err := findSite(ctx, scripts{root: root, release: release, stdout: cmd.OutOrStdout(), stderr: cmd.ErrOrStderr()})
			if err != nil {
				return err
			}
			out := filepath.Join(root, "hack", "checkcluster", "out", release)
			done, err := claim(out)
			if err != nil {
				return err
			}
			defer done()
			r := &runner{
				release: release, prebuilt: v.GetBool("built"), focus: v.GetString("focus"), part: part, procs: v.GetInt("procs"),
				timeout: v.GetDuration("timeout"), patterns: strings.Fields(v.GetString("packages")),
				root: root, tags: v.GetString("tags"), stdout: cmd.OutOrStdout(), stderr: cmd.ErrOrStderr(),
				out: out, site: st, seconds: map[string]float64{},
			}
			return r.run(ctx)
		},
	}
	addPackageFlags(cmd)
	f := cmd.Flags()
	f.Bool("built", false, "compile nothing, and run what checkcluster build compiled from these sources")
	f.String("focus", "", "run only the specs whose text matches this regular expression")
	f.String("part", "", "run only this part of the specs, as 2/3 for the second of three, which the tool deals out evenly")
	f.Int("procs", 4, "the spec processes to run at once, each a slot of the cluster's "+strconv.Itoa(Slots))
	f.Duration("timeout", time.Hour, "how long the specs may take")
	return cmd
}

func addPackageFlags(cmd *cobra.Command) {
	cmd.Flags().String("tags", "", "the build tags of the specs")
	cmd.Flags().String("packages", "", "the packages, as go names them, with spaces between them (default every one with a cluster spec)")
}

func newSharedCmd(v *viper.Viper) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "shared --release RELEASE",
		Short: "Attach this checkout to the host's shared cluster, starting it when none is sound",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			release, root, err := target(v)
			if err != nil {
				return err
			}
			return sharer{
				root: root, release: release, suffix: sharedSuffix, stdout: cmd.OutOrStdout(), stderr: cmd.ErrOrStderr(),
				replace: v.GetBool("replace"),
				look:    look, pause: soundPause, drain: drainLimit, limit: removalLimit,
				start: strings.Fields(v.GetString("start-with")),
			}.share(cmd.Context())
		},
	}
	f := cmd.Flags()
	f.Bool("replace", false, "replace the shared cluster even if it is sound")
	f.String("start-with", "", "a command that runs the cluster's start in its own time, given the cluster's suffix, the release and the start's command line")
	return cmd
}

// target returns the release asked for and the checkout the tool runs in.
func target(v *viper.Viper) (release, root string, err error) {
	release = v.GetString("release")
	if !slices.Contains(checkrun.Releases, release) {
		return "", "", fmt.Errorf("--release is %s, not %q", strings.Join(checkrun.Releases, " or "), release)
	}
	root, err = findRoot()
	return release, root, err
}

// findRoot is the checkout the command runs in.
func findRoot() (string, error) {
	root, err := os.Getwd()
	if err != nil {
		return "", fmt.Errorf("finding the checkout: %w", err)
	}
	if _, err := os.Stat(filepath.Join(root, "go.mod")); err != nil {
		return "", fmt.Errorf("run it from the repository's root: %w", err)
	}
	return root, nil
}

// findSite returns the cluster to run on: the one RGW_GO_CLUSTER names, or
// else the shared one if the checkout is attached to it, or else the
// checkout's own. It never looks for another.
func findSite(ctx context.Context, s scripts) (site, error) {
	suffixes := []string{sharedSuffix, ""}
	if named, ok := os.LookupEnv(clusterEnv); ok && named != "" {
		suffixes = []string{named}
	}
	var errs []error
	for _, suffix := range suffixes {
		s.suffix = suffix
		st, err := s.site(ctx)
		if err != nil {
			return site{}, err
		}
		if st, err = st.attached(); err == nil {
			return st, nil
		}
		errs = append(errs, err)
	}
	return site{}, fmt.Errorf("no cluster to run on, and no spec ran. make cluster-shared RELEASE=%s attaches this checkout to the host's shared "+
		"cluster, and make cluster-up RELEASE=%s starts one of its own; both need rooket (hack/rooket/README.md). CI runs these specs on every "+
		"pull request: %w", s.release, s.release, errors.Join(errs...))
}

// claim makes dir, empty, for one run's results, and holds it until done.
func claim(dir string) (done func(), err error) {
	err = os.MkdirAll(dir, 0o755) //nolint:gosec // results CI uploads
	if err != nil {
		return nil, fmt.Errorf("making the results' directory: %w", err)
	}
	held, err := tryLock(dir + ".lock")
	if err != nil {
		return nil, err
	}
	if held == nil {
		return nil, fmt.Errorf("another run in this checkout is writing to %s", dir)
	}
	done = func() { _ = held.Close() } //nolint:errcheck // a lock file nothing was written to
	entries, err := os.ReadDir(dir)
	for _, e := range entries {
		err = errors.Join(err, os.RemoveAll(filepath.Join(dir, e.Name())))
	}
	if err != nil {
		done()
		return nil, fmt.Errorf("emptying the results' directory: %w", err)
	}
	return done, nil
}

// configure binds the flags and the environment into v, reads the config
// file when one is named, installs the default logger, and drops the
// variables that would point librados at a cluster of the caller's.
func configure(cmd *cobra.Command, v *viper.Viper, stderr io.Writer) error {
	v.SetEnvPrefix(envPrefix)
	v.SetEnvKeyReplacer(strings.NewReplacer("-", "_", ".", "_"))
	v.AutomaticEnv()
	if err := v.BindPFlags(cmd.Flags()); err != nil {
		return fmt.Errorf("binding flags: %w", err)
	}
	if cfg := v.GetString("config"); cfg != "" {
		v.SetConfigFile(cfg)
		if err := v.ReadInConfig(); err != nil {
			return fmt.Errorf("reading config %s: %w", cfg, err)
		}
	}
	// A flag refuses a value that is not of its kind. The same from the
	// environment or the config file would read as 0 or false.
	for _, name := range []string{"built", "procs", "timeout", "replace"} {
		f := cmd.Flags().Lookup(name)
		if f == nil {
			continue
		}
		if err := f.Value.Set(v.GetString(name)); err != nil {
			return fmt.Errorf("--%s, or %s_%s: %w", name, envPrefix, strings.ToUpper(name), err)
		}
	}
	return errors.Join(setupLogging(v, stderr), os.Unsetenv("CEPH_ARGS"), os.Unsetenv("CEPH_CONF"))
}

func setupLogging(v *viper.Viper, w io.Writer) error {
	var level slog.Level
	if err := level.UnmarshalText([]byte(v.GetString("log-level"))); err != nil {
		return fmt.Errorf("parsing log level: %w", err)
	}
	opts := &slog.HandlerOptions{Level: level}
	var handler slog.Handler
	switch format := v.GetString("log-format"); format {
	case "json":
		handler = slog.NewJSONHandler(w, opts)
	case "text":
		handler = slog.NewTextHandler(w, opts)
	default:
		return fmt.Errorf("unknown log format %q", format)
	}
	slog.SetDefault(slog.New(handler))
	return nil
}
