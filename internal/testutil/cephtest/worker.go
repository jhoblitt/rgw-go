package cephtest

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"os"
	"os/exec"
	"regexp"
	"slices"
	"strings"
	"syscall"
	"time"

	. "github.com/onsi/ginkgo/v2" //nolint:revive // Ginkgo's DSL is meant to be dot-imported
	. "github.com/onsi/gomega"    //nolint:revive // Gomega's DSL is meant to be dot-imported
	"github.com/onsi/gomega/gexec"
)

// keptScript runs its arguments after the first as a child, prints the
// child's pid and then its output, both streams on stdout, and exits as the
// child does. It kills the child with SIGKILL, which ends a stopped process
// too, once its own stdin closes: the spec process holds the other end, so
// the child dies with it however it ends, a panic at go test's timeout and a
// SIGKILL included, and kubectl exec -i carries the close into a pod. The
// guard reads a copy of stdin, since a shell gives a background command
// /dev/null.
//
// Its first argument is the Stops, a line each: the signal's name, the count
// and the pattern. They take effect in turn, each counting from the one
// before. The signal comes from beside the child, so what the child does
// before it lands is no matter of how long a kubectl exec takes. While it is
// on its way nothing reads the child's output.
const keptScript = `stops=$1
shift
exec 3<&0
{
	"$@" </dev/null 3<&- 2>&1 &
	pid=$!
	echo "kept pid $pid"
	{ cat <&3; kill -KILL "$pid"; } >/dev/null 2>&1 &
	guard=$!
	exec 3<&-
	wait "$pid"
	echo "kept exit $?"
	kill "$guard"
} 2>/dev/null | KEPT_STOPS=$stops KEPT_SIGNAL='` + signalScript + `' awk '
function arm(line) {
	line = stops[++armed]
	seen = want = 0
	if (line == "") return
	sig = line
	sub(/ .*/, "", sig)
	sub(/^[^ ]* /, "", line)
	want = line + 0
	sub(/^[^ ]* /, "", line)
	re = line
}
BEGIN { split(ENVIRON["KEPT_STOPS"], stops, "\n"); arm() }
{ print; fflush() }
/^kept pid [0-9]+$/ && pid == "" { pid = $3; next }
/^kept exit [0-9]+$/ { rc = $3; next }
want && $0 ~ re && ++seen == want {
	if (system("sh -c \"$KEPT_SIGNAL\" kept " sig " " pid) == 0) { print "kept " sig " " armed; fflush() }
	arm()
}
END { exit rc }'
`

// signalScript sends the signal its first argument names to the process its
// second does, and for STOP and CONT returns once /proc shows every thread
// of the process stopped, or none. It holds no single quote, since
// keptScript quotes it.
const signalScript = `kill -"$1" "$2" || exit 1
[ "$1" != KILL ] || exit 0
i=0
while [ "$i" -lt 1000 ]; do
	states=$(sed "s/.*) \(.\).*/\1/" /proc/"$2"/task/[0-9]*/stat 2>/dev/null | sort -u | tr -d "\n")
	case "$1:$states" in
	STOP:T) exit 0 ;;
	CONT: | CONT:*T* | STOP:*) ;;
	*) exit 0 ;;
	esac
	sleep 0.02
	i=$((i + 1))
done
echo "pid $2 is in the states \"$states\" 20 seconds after SIG$1" >&2
exit 1
`

var (
	keptPid = regexp.MustCompile(`(?m)^kept pid (\d+)$`)

	signalNames = map[syscall.Signal]string{syscall.SIGSTOP: "STOP", syscall.SIGCONT: "CONT", syscall.SIGKILL: "KILL"}
)

// Stop is a point at which a Kept process stops itself, as far as a spec can
// tell: Signal, SIGSTOP or SIGKILL, is sent from beside it once it has
// written Lines lines that match Pattern, an awk regular expression.
type Stop struct {
	Signal  syscall.Signal
	Lines   int
	Pattern string
}

// Kept is a process that dies with the spec process, or sooner: when the
// node that started it ends, or when Kill is called.
type Kept struct {
	// Session is the shell that keeps the process, its standard output the
	// process's two streams between the shell's own lines, which begin "kept".
	Session *gexec.Session
	// Pid is the process's pid where it runs.
	Pid string

	via   []string
	env   []string
	stdin io.Closer
	stops []Stop
}

// StartKept runs argv under keptScript through via, a command that runs its
// arguments elsewhere with stdin attached, as kubectl exec -i does, or none
// for this host, with env as the whole environment of via, and stops it at
// each of stops in turn. The first process of via has files open, from
// descriptor 3 on. It kills the process when the node that started it ends.
func StartKept(ctx context.Context, via, env []string, stops []Stop, argv []string, files ...*os.File) *Kept {
	GinkgoHelper()
	lines := make([]string, len(stops))
	for i, s := range stops {
		Expect(signalNames).To(HaveKey(s.Signal))
		lines[i] = fmt.Sprintf("%s %d %s", signalNames[s.Signal], s.Lines, s.Pattern)
	}
	line := slices.Concat(via, []string{"sh", "-c", keptScript, "kept", strings.Join(lines, "\n")}, argv)
	// Not exec.CommandContext: it outlives the node's context, and its
	// cleanup ends it.
	cmd := exec.Command(line[0], line[1:]...) //nolint:noctx,gosec // see above
	cmd.Env, cmd.ExtraFiles = env, files
	stdin, err := cmd.StdinPipe()
	Expect(err).NotTo(HaveOccurred())
	s, err := gexec.Start(cmd, GinkgoWriter, GinkgoWriter)
	Expect(err).NotTo(HaveOccurred())
	k := &Kept{Session: s, via: via, env: env, stdin: stdin, stops: stops}
	DeferCleanup(k.Kill)
	Eventually(func() [][]byte {
		if code := s.ExitCode(); code != -1 {
			StopTrying(fmt.Sprintf("%s exited %d before it named its process", argv[0], code)).Now()
		}
		return keptPid.FindSubmatch(s.Out.Contents())
	}).WithContext(ctx).WithTimeout(time.Minute).WithPolling(20*time.Millisecond).ShouldNot(BeNil(), "the pid of %s", argv[0])
	k.Pid = string(keptPid.FindSubmatch(s.Out.Contents())[1])
	return k
}

// AwaitStop waits until the process is seen in the state its n'th Stop, from
// 1, puts it in: stopped, every thread of it, or gone. What the process wrote
// before may still be on its way here.
func (k *Kept) AwaitStop(ctx context.Context, n int, within time.Duration) {
	GinkgoHelper()
	stop := k.stops[n-1]
	if stop.Signal == syscall.SIGKILL {
		Eventually(k.Session).WithContext(ctx).WithTimeout(within).WithPolling(20*time.Millisecond).
			Should(gexec.Exit(), "waiting for pid %s to be killed at %d lines of %q", k.Pid, stop.Lines, stop.Pattern)
		// The keeper's word, since a via may exit with a status of its own.
		Expect(string(k.Session.Out.Contents())).To(HaveSuffix("\nkept exit %d\n", 128+int(syscall.SIGKILL)), "how pid %s ended", k.Pid)
		return
	}
	seen := fmt.Appendf(nil, "\nkept %s %d\n", signalNames[stop.Signal], n)
	Eventually(func() bool {
		// The exit first: what it wrote before it is then all there.
		code := k.Session.ExitCode()
		if bytes.Contains(k.Session.Out.Contents(), seen) {
			return true
		}
		if code != -1 {
			StopTrying(fmt.Sprintf("pid %s exited %d first", k.Pid, code)).Now()
		}
		return false
	}).WithContext(ctx).WithTimeout(within).WithPolling(20*time.Millisecond).
		Should(BeTrue(), "waiting for pid %s to stop at %d lines of %q", k.Pid, stop.Lines, stop.Pattern)
}

// Signal sends sig, SIGSTOP, SIGCONT or SIGKILL, to the process where it
// runs, and returns once it is seen stopped or running. Kill waits for the
// process's end.
func (k *Kept) Signal(ctx context.Context, sig syscall.Signal) {
	GinkgoHelper()
	line := slices.Concat(k.via, []string{"sh", "-c", signalScript, "kept", signalNames[sig], k.Pid})
	cmd := exec.CommandContext(ctx, line[0], line[1:]...) //nolint:gosec // the spec's own process
	cmd.Env = k.env
	out, err := cmd.CombinedOutput()
	Expect(err).NotTo(HaveOccurred(), "sending %s to pid %s: %s", sig, k.Pid, out)
}

// Kill kills the process with SIGKILL, stopped or not, and waits until the
// shell that waited for it has exited. A second call does nothing more.
func (k *Kept) Kill() {
	GinkgoHelper()
	_ = k.stdin.Close() //nolint:errcheck // closed already by an earlier Kill
	Eventually(k.Session).WithTimeout(30*time.Second).WithPolling(20*time.Millisecond).
		Should(gexec.Exit(), "the process with pid %s after its stdin closed", k.Pid)
}
