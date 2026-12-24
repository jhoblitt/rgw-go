package rgwpause_test

import (
	"context"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/onsi/gomega/gbytes"
	"github.com/onsi/gomega/gexec"

	"github.com/jhoblitt/rgw-go/internal/meta"
	"github.com/jhoblitt/rgw-go/internal/testutil/rgwpause"
)

// needBuilder skips a spec that needs a release's radosgw, librados and gcc.
func needBuilder() {
	GinkgoHelper()
	if os.Getenv("RGW_GO_TEST_CEPH_VERSION") == "" {
		Skip("RGW_GO_TEST_CEPH_VERSION is unset, so the specs run outside hack/image/run.sh's builder")
	}
}

func build(ctx context.Context) string {
	GinkgoHelper()
	lib, err := rgwpause.Build(ctx, GinkgoT().TempDir())
	Expect(err).NotTo(HaveOccurred())
	return lib
}

// frame is a request as the library describes it.
func frame(form, pool, namespace, object string, steps ...string) string {
	var b strings.Builder
	for _, f := range []string{form, pool, namespace, object, strings.Join(append(steps, ""), "\x00")} {
		fmt.Fprintf(&b, "%d:%s,", len(f), f)
	}
	return b.String()
}

var _ = Describe("a Listener", func() {
	var l *rgwpause.Listener

	// listen starts it, and connects as a thread of a radosgw does.
	listen := func(ctx context.Context, limit time.Duration) net.Conn {
		GinkgoHelper()
		var err error
		l, err = rgwpause.Listen(ctx, GinkgoT().TempDir(), limit)
		Expect(err).NotTo(HaveOccurred())
		DeferCleanup(func() { _ = l.Close() }) //nolint:errcheck // the spec checks its own Close
		var path string
		for _, e := range l.Env("") {
			if p, ok := strings.CutPrefix(e, "RGW_PAUSE_SOCKET="); ok {
				path = p
			}
		}
		conn, err := new(net.Dialer).DialContext(ctx, "unix", path)
		Expect(err).NotTo(HaveOccurred())
		DeferCleanup(func() { _ = conn.Close() }) //nolint:errcheck // a spec may have closed it
		Expect(conn.SetDeadline(time.Now().Add(10 * time.Second))).To(Succeed())
		return conn
	}
	say := func(conn net.Conn, what string) {
		GinkgoHelper()
		_, err := conn.Write([]byte(what))
		Expect(err).NotTo(HaveOccurred())
	}
	answer := func(conn net.Conn) string {
		GinkgoHelper()
		b := make([]byte, 1)
		_, err := conn.Read(b)
		Expect(err).NotTo(HaveOccurred())
		return string(b)
	}

	It("refuses a Hold of a request it cannot tell from those a radosgw sends by itself", func(ctx SpecContext) {
		listen(ctx, time.Minute)
		Expect(l.Hold(rgwpause.At{})).Error().To(MatchError(rgwpause.ErrNamesNothing))
		Expect(l.Hold(rgwpause.At{Step: "exec rgw.bucket_link_olh", Nth: 1})).Error().To(MatchError(rgwpause.ErrNamesNothing))
	})

	It("holds the request that has all its Hold names, and no other", func(ctx SpecContext) {
		conn := listen(ctx, time.Minute)
		h, err := l.Hold(rgwpause.At{Pool: meta.Pool{Name: "p", NS: "index"}, Object: "o", Step: "exec rgw.b"})
		Expect(err).NotTo(HaveOccurred())
		for _, other := range []string{
			frame("operate write", "p", "log", "o", "exec rgw.b"),
			frame("operate write", "p", "", "o", "exec rgw.b"),
			frame("operate write", "q", "index", "o", "exec rgw.b"),
			frame("operate write", "p", "index", "o2", "exec rgw.b"),
			frame("operate write", "p", "index", "o", "create", "exec rgw.bc"),
			frame("operate write", "p", "index", "o"),
		} {
			say(conn, other)
			Expect(answer(conn)).To(Equal("g"), other)
		}
		say(conn, frame("operate write", "p", "index", "o", "create", "exec rgw.b"))
		call, err := h.Reached(ctx)
		Expect(err).NotTo(HaveOccurred())
		Expect(call).To(Equal(rgwpause.Call{
			Form: "operate write", Pool: meta.Pool{Name: "p", NS: "index"}, Object: "o", Steps: []string{"create", "exec rgw.b"},
		}))
		released := make(chan error, 1)
		go func() { released <- h.Release() }()
		Expect(answer(conn)).To(Equal("r"))
		Consistently(released).WithTimeout(100*time.Millisecond).WithPolling(10*time.Millisecond).ShouldNot(Receive(), "before the library said how it ended")
		say(conn, "k")
		Eventually(released).WithTimeout(10 * time.Second).WithPolling(time.Millisecond).Should(Receive(BeNil()))
		Expect(l.Close()).To(Succeed())
	})

	It("believes the library when the limit passed while the answer was on its way", func(ctx SpecContext) {
		conn := listen(ctx, time.Minute)
		h, err := l.Hold(rgwpause.At{Object: "o"})
		Expect(err).NotTo(HaveOccurred())
		say(conn, frame("operate write", "p", "", "o"))
		_, err = h.Reached(ctx)
		Expect(err).NotTo(HaveOccurred())
		released := make(chan error, 1)
		go func() { released <- h.Release() }()
		Expect(answer(conn)).To(Equal("r"))
		say(conn, "l")
		Expect(conn.Close()).To(Succeed())
		Eventually(released).WithTimeout(10 * time.Second).WithPolling(time.Millisecond).Should(Receive(MatchError(rgwpause.ErrLimit)))
		_, err = h.Reached(ctx)
		Expect(err).To(MatchError(rgwpause.ErrLimit))
		Expect(l.Close()).To(Succeed())
	})

	It("waits for a request no longer than its limit", func(ctx SpecContext) {
		listen(ctx, time.Second)
		h, err := l.Hold(rgwpause.At{Object: "o"})
		Expect(err).NotTo(HaveOccurred())
		reached := make(chan error, 1)
		go func() {
			_, err := h.Reached(ctx)
			reached <- err
		}()
		Eventually(reached).WithTimeout(10 * time.Second).WithPolling(10 * time.Millisecond).Should(Receive(MatchError(rgwpause.ErrUnmatched)))
	})

	It("reports a connection that carried no request, when it closes", func(ctx SpecContext) {
		conn := listen(ctx, time.Minute)
		say(conn, "13:operate write;")
		_, err := conn.Read(make([]byte, 1))
		Expect(err).To(MatchError(io.EOF), "hung up")
		Expect(l.Close()).To(MatchError(ContainSubstring("field 0")))
	})
})

var _ = Describe("a program that sends requests through librados", func() {
	const (
		long  = time.Minute
		short = 2 * time.Second
	)
	var (
		lib, caller string
		steps       []string // the caller's, of the first request of a thread
		again       []string // and of the second
	)

	BeforeEach(func(ctx SpecContext) {
		needBuilder()
		steps = []string{"create", "rmxattr user.rgw.olh.pending", "exec rgw.bucket_prepare_op"}
		again = []string{"create", "exec rgw.bucket_prepare_op"}
		lib = build(ctx)
		caller = filepath.Join(GinkgoT().TempDir(), "caller")
		out, err := exec.CommandContext(ctx, "gcc", "-Wall", "-Wextra", "-Werror", "-o", caller, "testdata/caller.c", "-lrados", "-lpthread").CombinedOutput() //nolint:gosec // the spec's own program
		Expect(err).NotTo(HaveOccurred(), "%s", out)
	})

	listen := func(ctx context.Context, limit time.Duration) *rgwpause.Listener {
		GinkgoHelper()
		l, err := rgwpause.Listen(ctx, GinkgoT().TempDir(), limit)
		Expect(err).NotTo(HaveOccurred())
		return l
	}
	hold := func(l *rgwpause.Listener, at rgwpause.At) *rgwpause.Hold {
		GinkgoHelper()
		h, err := l.Hold(at)
		Expect(err).NotTo(HaveOccurred())
		return h
	}
	// start runs the caller for names with env added to its environment alone.
	start := func(env []string, names ...string) *gexec.Session {
		GinkgoHelper()
		s, err := gexec.Start(exec.Command("env", slices.Concat(env, []string{caller}, names)...), GinkgoWriter, GinkgoWriter) //nolint:noctx,gosec // the cleanup ends it
		Expect(err).NotTo(HaveOccurred())
		DeferCleanup(func() { s.Kill().Wait(10 * time.Second) })
		return s
	}
	ends := func(s *gexec.Session, objects ...string) {
		GinkgoHelper()
		Eventually(s).WithTimeout(20 * time.Second).WithPolling(10 * time.Millisecond).Should(gexec.Exit(0))
		var lines []string
		for _, o := range objects {
			lines = append(lines, o+" -22")
		}
		Expect(strings.Fields(strings.ReplaceAll(string(s.Out.Contents()), " ", "="))).
			To(ConsistOf(strings.Fields(strings.ReplaceAll(strings.Join(lines, "\n"), " ", "="))), "each call with librados's own answer")
	}

	It("is heard, each request with its form, object and its own steps", func(ctx SpecContext) {
		l := listen(ctx, long)
		ends(start(l.Env(lib), "a"), "a/1", "a/2")
		ends(start(l.Env(lib), "read"), "read/1", "read/2")
		Expect(l.Calls()).To(Equal([]rgwpause.Call{
			{Form: "operate write", Object: "a/1", Steps: steps},
			{Form: "aio_operate write", Object: "a/2", Steps: again},
			{Form: "operate read", Object: "read/1", Steps: []string{"assert_exists", "exec rgw.bucket_list"}},
			{Form: "aio_operate read", Object: "read/2", Steps: []string{"assert_exists", "exec rgw.bi_get"}},
		}))
		Expect(l.Close()).To(Succeed())
	})

	It("is held at one request until it is let go, its other threads going on", func(ctx SpecContext) {
		l := listen(ctx, long)
		h := hold(l, rgwpause.At{Object: "a/1"})
		s := start(l.Env(lib), "a", "b", "c")
		call, err := h.Reached(ctx)
		Expect(err).NotTo(HaveOccurred())
		Expect(call).To(Equal(rgwpause.Call{Form: "operate write", Object: "a/1", Steps: steps}))
		for _, line := range []string{"b/1 -22", "b/2 -22", "c/1 -22", "c/2 -22"} {
			Eventually(s.Out.Contents).WithTimeout(10 * time.Second).WithPolling(10 * time.Millisecond).Should(ContainSubstring(line))
		}
		Consistently(s.Out.Contents).WithTimeout(300 * time.Millisecond).WithPolling(20 * time.Millisecond).ShouldNot(ContainSubstring("a/"))
		Expect(h.Release()).To(Succeed())
		Expect(h.Release()).To(Succeed(), "a second release")
		ends(s, "a/1", "a/2", "b/1", "b/2", "c/1", "c/2")
		Expect(l.Close()).To(Succeed())
	})

	It("is held at two requests at once, one of them the second to its object", func(ctx SpecContext) {
		l := listen(ctx, long)
		second := hold(l, rgwpause.At{Object: "a/1", Nth: 2})
		other := hold(l, rgwpause.At{Object: "b/1", Step: "create"})
		s := start(l.Env(lib), "a", "a", "b")
		for _, h := range []*rgwpause.Hold{second, other} {
			_, err := h.Reached(ctx)
			Expect(err).NotTo(HaveOccurred())
		}
		Eventually(s.Out).WithTimeout(10 * time.Second).WithPolling(10 * time.Millisecond).Should(gbytes.Say("a/1 -22\na/2 -22\n"))
		Consistently(s.Out.Contents).WithTimeout(300 * time.Millisecond).WithPolling(20 * time.Millisecond).Should(HaveLen(len("a/1 -22\na/2 -22\n")))
		Expect(second.Release()).To(Succeed())
		Eventually(s.Out).WithTimeout(10 * time.Second).WithPolling(10 * time.Millisecond).Should(gbytes.Say("a/1 -22\na/2 -22\n"))
		Expect(string(s.Out.Contents())).NotTo(ContainSubstring("b/"))
		Expect(other.Release()).To(Succeed())
		ends(s, "a/1", "a/2", "a/1", "a/2", "b/1", "b/2")
		Expect(l.Close()).To(Succeed())
	})

	It("is held by two Holds of the same name one request each", func(ctx SpecContext) {
		l := listen(ctx, long)
		holds := []*rgwpause.Hold{hold(l, rgwpause.At{Object: "a/1"}), hold(l, rgwpause.At{Object: "a/1"})}
		s := start(l.Env(lib), "a", "a")
		for _, h := range holds {
			_, err := h.Reached(ctx)
			Expect(err).NotTo(HaveOccurred())
		}
		Expect(s.Out.Contents()).To(BeEmpty())
		for _, h := range holds {
			Expect(h.Release()).To(Succeed())
		}
		ends(s, "a/1", "a/2", "a/1", "a/2")
		Expect(l.Close()).To(Succeed())
	})

	It("is ended at a held request, which is then never sent", func(ctx SpecContext) {
		l := listen(ctx, long)
		h := hold(l, rgwpause.At{Object: "a/2"})
		s := start(l.Env(lib), "a")
		_, err := h.Reached(ctx)
		Expect(err).NotTo(HaveOccurred())
		s.Kill().Wait(10 * time.Second)
		Expect(h.Release()).To(MatchError(rgwpause.ErrGone))
		Expect(string(s.Out.Contents())).To(Equal("a/1 -22\n"))
		Expect(l.Close()).To(Succeed())
	})

	It("goes on by itself at the limit, and is heard again after it", func(ctx SpecContext) {
		l := listen(ctx, short)
		h := hold(l, rgwpause.At{Object: "a/1"})
		began := time.Now()
		s := start(l.Env(lib), "a")
		_, err := h.Reached(ctx)
		Expect(err).NotTo(HaveOccurred())
		ends(s, "a/1", "a/2")
		Expect(time.Since(began)).To(And(BeNumerically(">=", short), BeNumerically("<", short+5*time.Second)))
		_, err = h.Reached(ctx)
		Expect(err).To(MatchError(rgwpause.ErrLimit), "held no more")
		Expect(h.Release()).To(MatchError(rgwpause.ErrLimit))
		Expect(s.Err).To(gbytes.Say("no answer within the limit"))
		Expect(l.Calls()).To(HaveLen(2), "the thread asks about its next request again")
		Expect(l.Close()).To(Succeed())
	})

	It("goes on at the limit when the listener's process answers nobody", func() {
		// A stopped spec process: the socket is there, and room for one
		// thread to connect, while the others wait to.
		path := filepath.Join(GinkgoT().TempDir(), "stopped.sock")
		fd, err := syscall.Socket(syscall.AF_UNIX, syscall.SOCK_STREAM|syscall.SOCK_CLOEXEC, 0)
		Expect(err).NotTo(HaveOccurred())
		DeferCleanup(syscall.Close, fd)
		Expect(syscall.Bind(fd, &syscall.SockaddrUnix{Name: path})).To(Succeed())
		Expect(syscall.Listen(fd, 0)).To(Succeed())
		began := time.Now()
		s := start([]string{"LD_PRELOAD=" + lib, "RGW_PAUSE_SOCKET=" + path, "RGW_PAUSE_LIMIT=1"}, "a", "b", "c")
		ends(s, "a/1", "a/2", "b/1", "b/2", "c/1", "c/2")
		Expect(time.Since(began)).To(And(BeNumerically(">=", 2*time.Second), BeNumerically("<", 7*time.Second)), "two requests a thread, a limit each")
	})

	It("goes on at once when the listener closes", func(ctx SpecContext) {
		l := listen(ctx, long)
		h := hold(l, rgwpause.At{Object: "a/1"})
		s := start(l.Env(lib), "a")
		_, err := h.Reached(ctx)
		Expect(err).NotTo(HaveOccurred())
		Expect(l.Close()).To(Succeed())
		ends(s, "a/1", "a/2")
		Expect(h.Release()).To(MatchError(net.ErrClosed))
	})

	It("goes on when nothing listens", func(ctx SpecContext) {
		l := listen(ctx, long)
		env := l.Env(lib)
		Expect(l.Close()).To(Succeed())
		s := start(env, "a")
		ends(s, "a/1", "a/2")
		Expect(s.Err).To(gbytes.Say("No such file or directory; the request goes on"))
	})

	It("asks nobody when it was started with the library and no socket", func() {
		s := start([]string{"LD_PRELOAD=" + lib}, "a")
		ends(s, "a/1", "a/2")
		Expect(s.Err.Contents()).To(BeEmpty())
	})

	It("does not start without a limit", func(ctx SpecContext) {
		l := listen(ctx, long)
		DeferCleanup(l.Close)
		env := slices.DeleteFunc(l.Env(lib), func(e string) bool { return strings.HasPrefix(e, "RGW_PAUSE_LIMIT=") })
		s := start(env, "a")
		Eventually(s).WithTimeout(10 * time.Second).WithPolling(10 * time.Millisecond).Should(gexec.Exit())
		Expect(s.ExitCode()).To(Equal(1))
		Expect(s.Err).To(gbytes.Say("RGW_PAUSE_LIMIT is not 1 to 3600 seconds: unset"))
		Expect(l.Calls()).To(BeEmpty())
	})

	It("passes none of it on to a process it starts", func(ctx SpecContext) {
		l := listen(ctx, long)
		DeferCleanup(l.Close)
		// The shell has the library and its variables; the caller it starts
		// inherits the library alone.
		s := start(append(l.Env(lib), "sh", "-c", `"$0" "$@"; exit $?`), "a")
		ends(s, "a/1", "a/2")
		Expect(s.Err.Contents()).To(BeEmpty())
		Expect(l.Calls()).To(BeEmpty())
	})

	It("names what it heard when no request matches", func(ctx SpecContext) {
		l := listen(ctx, long)
		h := hold(l, rgwpause.At{Object: "a/1", Step: "exec rgw.bucket_complete_op"})
		ends(start(l.Env(lib), "a"), "a/1", "a/2")
		short, cancel := context.WithTimeout(ctx, 50*time.Millisecond)
		defer cancel()
		_, err := h.Reached(short)
		Expect(err).To(MatchError(rgwpause.ErrUnmatched))
		Expect(err).To(MatchError(context.DeadlineExceeded))
		Expect(err).To(MatchError(ContainSubstring(`operate write /"a/1" [create; rmxattr user.rgw.olh.pending; exec rgw.bucket_prepare_op]`)))
		Expect(h.Release()).To(MatchError(rgwpause.ErrUnmatched))
		Expect(l.Close()).To(Succeed())
	})
})
