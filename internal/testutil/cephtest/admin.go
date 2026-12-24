package cephtest

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"syscall"
	"time"
)

// errNotHarness is a manifest that does not name a cluster hack/rooket
// brought up.
var errNotHarness = errors.New("not a hack/rooket cluster")

// ErrNoReturn is a harness command killed at its deadline.
var ErrNoReturn = errors.New("it did not return")

// ErrSignal is a harness command that a signal ended, on the host or in the
// toolbox.
var ErrSignal = errors.New("it died of a signal")

// toolboxStatus is kubectl exec's word on a command that failed in the
// toolbox, whose status is 128 and the signal when one ended it. The harness's
// scripts exit with rooket's own status, which is 1 for any failure.
var toolboxStatus = regexp.MustCompile(`(?m)command terminated with exit code (\d+)$`)

// harnessTimeout is the time one harness script has. It is well below go
// test's default of ten minutes, which ends the whole suite and names no
// command.
const harnessTimeout = 2 * time.Minute

// RadosgwAdmin runs radosgw-admin in the cluster's toolbox through
// hack/rooket/admin.sh and returns its stdout; the release comes from the
// manifest. It never touches any cluster but the rooket one named by the
// manifest.
func RadosgwAdmin(ctx context.Context, conf string, args ...string) ([]byte, error) {
	return runHarness(ctx, conf, "admin.sh", args...)
}

// Endpoint returns the URL the host reaches the cluster's radosgw at,
// through hack/rooket/endpoint.sh.
func Endpoint(ctx context.Context, conf string) (string, error) {
	out, err := runHarness(ctx, conf, "endpoint.sh")
	return strings.TrimSpace(string(out)), err
}

// runHarness runs script from hack/rooket for the release the manifest
// beside conf names, with args after the release, and returns its stdout.
func runHarness(ctx context.Context, conf, script string, args ...string) ([]byte, error) {
	release, err := harnessRelease(conf)
	if err != nil {
		return nil, err
	}
	root, err := moduleRoot()
	if err != nil {
		return nil, err
	}
	return runCommand(ctx, harnessTimeout, filepath.Join(root, "hack", "rooket", script), append([]string{release}, args...)...)
}

// runCommand runs name with args and returns its stdout. At timeout it kills
// the command's whole process group, as the kubectl a script leaves behind
// would hold the pipes it reads, and its error, an ErrNoReturn, has what the
// command had printed. The error of a command a signal ended is an ErrSignal.
func runCommand(ctx context.Context, timeout time.Duration, name string, args ...string) ([]byte, error) {
	ctx, cancel := context.WithTimeoutCause(ctx, timeout, fmt.Errorf("%w within %v", ErrNoReturn, timeout))
	defer cancel()
	cmd := exec.CommandContext(ctx, name, args...) //nolint:gosec // the harness's own script, run with the specs' arguments
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error {
		err := syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
		if errors.Is(err, syscall.ESRCH) {
			return os.ErrProcessDone
		}
		return err
	}
	cmd.WaitDelay = 10 * time.Second
	err := cmd.Run()
	if err == nil {
		return stdout.Bytes(), nil
	}
	line := strings.Join(append([]string{filepath.Base(name)}, args...), " ")
	if ctx.Err() != nil {
		return stdout.Bytes(), fmt.Errorf("%s: %w: stdout %q, stderr %q", line, context.Cause(ctx), stdout.String(), stderr.String())
	}
	if signaled(cmd.ProcessState, stderr.Bytes()) {
		err = fmt.Errorf("%w: %w", ErrSignal, err)
	}
	return stdout.Bytes(), fmt.Errorf("%s: %w: %s", line, err, strings.TrimSpace(stderr.String()))
}

// signaled tells whether a signal ended the process of state, which is nil
// when it never started, or the toolbox's command that stderr reports on.
func signaled(state *os.ProcessState, stderr []byte) bool {
	if state != nil {
		if ws, ok := state.Sys().(syscall.WaitStatus); ok && ws.Signaled() {
			return true
		}
	}
	m := toolboxStatus.FindSubmatch(stderr)
	if m == nil {
		return false
	}
	status, err := strconv.Atoi(string(m[1]))
	return err == nil && status > 128 && status <= 128+int(syscall.SIGSYS)
}

// ClusterName is the rooket name hack/rooket/lib.sh gives release's cluster:
// RGW_GO_CLUSTER, when set, ends it.
func ClusterName(release string) string {
	name := "rgw-go-" + release
	if suffix := os.Getenv("RGW_GO_CLUSTER"); suffix != "" {
		name += "-" + suffix
	}
	return name
}

// harnessRelease is the release of the manifest beside conf, which must
// name the rooket cluster hack/rooket/lib.sh names for it.
func harnessRelease(conf string) (string, error) {
	b, err := os.ReadFile(filepath.Join(filepath.Dir(conf), "manifest.json"))
	if err != nil {
		return "", fmt.Errorf("reading the manifest: %w", err)
	}
	var m struct {
		Release    string `json:"release"`
		RooketName string `json:"rooket_name"`
	}
	if err := json.Unmarshal(b, &m); err != nil {
		return "", fmt.Errorf("decoding the manifest: %w", err)
	}
	if (m.Release != "squid" && m.Release != "tentacle") || m.RooketName != ClusterName(m.Release) {
		return "", fmt.Errorf("manifest release %q, cluster %q: %w", m.Release, m.RooketName, errNotHarness)
	}
	return m.Release, nil
}

// moduleRoot is the nearest directory above the working directory holding
// go.mod.
func moduleRoot() (string, error) {
	dir, err := os.Getwd()
	if err != nil {
		return "", fmt.Errorf("finding the module root: %w", err)
	}
	for {
		if _, err := os.Stat(filepath.Join(dir, "go.mod")); err == nil {
			return dir, nil
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return "", fmt.Errorf("no go.mod above the working directory: %w", os.ErrNotExist)
		}
		dir = parent
	}
}
