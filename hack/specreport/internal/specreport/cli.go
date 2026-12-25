// Package specreport lists the specs that need a cluster and judges the
// reports of the runs that ran them.
package specreport

import (
	"cmp"
	"context"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/spf13/cobra"
	"github.com/spf13/viper"

	"github.com/jhoblitt/rgw-go/hack/internal/specrun"
	"github.com/jhoblitt/rgw-go/internal/version"
)

// Run executes the specreport command against args.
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
		Use:           "specreport",
		Short:         "List the specs that need a cluster, and judge the reports of their runs",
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
	pf.String("log-level", "info", "log level: debug, info, warn, or error (SPECREPORT_LOG_LEVEL)")
	pf.String("log-format", "json", "log format: json or text (SPECREPORT_LOG_FORMAT)")
	pf.String("expected", "", "the list of the specs each release runs (SPECREPORT_EXPECTED)")

	expect := &cobra.Command{
		Use:   "expect --expected FILE --tags TAGS",
		Short: "Build every suite with a cluster spec, run none, and write what each release must run",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			return expect(cmd.Context(), v.GetString("expected"), v.GetString("tags"), cmd.OutOrStdout(), cmd.ErrOrStderr())
		},
	}
	expect.Flags().String("tags", "", "the build tags of the specs")
	cmd.AddCommand(expect,
		&cobra.Command{
			Use:   "remind --expected FILE",
			Short: "Say how many specs need a cluster and did not run",
			Args:  cobra.NoArgs,
			RunE: func(cmd *cobra.Command, _ []string) error {
				want, err := readExpected(v.GetString("expected"))
				if err != nil {
					return err
				}
				_, err = fmt.Fprintf(cmd.OutOrStdout(), "%d specs need a cluster and did not run: make check-cluster RELEASE=squid|tentacle\n", count(want))
				return err
			},
		},
		&cobra.Command{
			Use:   "judge --expected FILE DIR...",
			Short: "Fail unless the runs in the DIRs prove that every expected spec passed on a cluster",
			Args:  cobra.MinimumNArgs(1),
			RunE: func(cmd *cobra.Command, dirs []string) error {
				return judge(cmd.Context(), v.GetString("expected"), dirs, cmd.OutOrStdout())
			},
		})
	return cmd
}

func readExpected(path string) (specrun.Expected, error) {
	var want specrun.Expected
	if err := specrun.ReadJSON(path, &want); err != nil {
		return nil, err
	}
	for release, specs := range want {
		if len(specs) == 0 {
			return nil, fmt.Errorf("%s lists no spec for %s", path, release)
		}
	}
	if len(want) == 0 {
		return nil, fmt.Errorf("%s lists no spec", path)
	}
	return want, nil
}

// expect writes the list to path and fails on a spec that no target runs, or
// two do.
func expect(ctx context.Context, path, tags string, stdout, stderr io.Writer) error {
	root, err := os.Getwd()
	if err != nil {
		return fmt.Errorf("finding the checkout: %w", err)
	}
	files, err := taggedFiles(root)
	if err != nil {
		return err
	}
	suites, err := dryRun(ctx, root, tags, dirsOf(files), stderr)
	if err != nil {
		return err
	}
	want, faults, err := list(suites, files)
	if err != nil {
		return err
	}
	missing, err := unlisted(root, files, suites)
	if err != nil {
		return err
	}
	faults = append(faults, missing...)
	for _, f := range faults {
		fmt.Fprintln(stdout, f)
	}
	if len(faults) > 0 {
		return fmt.Errorf("%d specs or files of specs do not run in one place", len(faults))
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil { //nolint:gosec // a list CI uploads
		return fmt.Errorf("writing the list: %w", err)
	}
	return specrun.WriteJSON(path, want)
}

// judge prints a line for each file with a cluster spec, for the reader of a
// pull request, and one for each fault.
func judge(ctx context.Context, path string, dirs []string, w io.Writer) error {
	want, err := readExpected(path)
	if err != nil {
		return err
	}
	root, err := os.Getwd()
	if err != nil {
		return fmt.Errorf("finding the checkout: %w", err)
	}
	pins := map[string]string{}
	for release := range want {
		pins[release], err = pinned(ctx, root, release)
		if err != nil {
			return err
		}
	}
	var runs []Results
	for _, dir := range dirs {
		run, err := read(dir)
		if err != nil {
			return err
		}
		runs = append(runs, run)
	}
	faults := Judge(want, pins, runs)
	for _, l := range summary(runs) {
		fmt.Fprintln(w, l)
	}
	for _, f := range faults {
		fmt.Fprintln(w, f)
	}
	if len(faults) > 0 {
		return fmt.Errorf("the reports do not prove that every cluster spec ran: %d faults", len(faults))
	}
	return nil
}

// summary is a line for each run, and one for each file and release with the
// specs that passed and the time they took.
func summary(runs []Results) []string {
	type key struct{ file, release string }
	type sum struct {
		specs int
		time  time.Duration
	}
	var lines []string
	files := map[key]sum{}
	for i := range runs {
		run := &runs[i]
		rec := run.Record
		name := rec.Release
		if rec.Part != "" {
			name += " " + rec.Part
		}
		lines = append(lines, fmt.Sprintf("%s: cluster %s, %s, %d writes, first spec after %.0f s, the specs took %.0f s",
			name, rec.FSID, rec.CephVersion, rec.Writes, rec.Seconds["to_first_spec"], rec.Seconds["specs"]))
		for _, s := range run.Suites {
			for i := range s.Results {
				res := &s.Results[i]
				if res.State.String() != "passed" {
					continue
				}
				k := key{res.Files[len(res.Files)-1], rec.Release}
				t := files[k]
				files[k] = sum{t.specs + 1, t.time + res.Time}
			}
		}
	}
	keys := slices.SortedFunc(maps.Keys(files), func(a, b key) int {
		return cmp.Or(cmp.Compare(a.file, b.file), cmp.Compare(a.release, b.release))
	})
	for _, k := range keys {
		lines = append(lines, fmt.Sprintf("%s: %s: %d passed in %s", k.file, k.release, files[k].specs, files[k].time.Round(time.Millisecond)))
	}
	return lines
}

// configure binds the flags and the environment into v, reads the config
// file when one is named, and installs the default logger. The prefix is the
// tool's own, so that no RGW_GO_ setting meant for rgw-go applies to it.
func configure(cmd *cobra.Command, v *viper.Viper, stderr io.Writer) error {
	v.SetEnvPrefix("SPECREPORT")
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
	return setupLogging(v, stderr)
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
