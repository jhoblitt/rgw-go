package rgwpause_test

import (
	"context"
	"errors"
	"math/rand/v2"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/onsi/gomega/gexec"

	"github.com/jhoblitt/rgw-go/internal/testutil/rgwpause"
)

// holderDir, when it is set, makes this binary the spec process that a spec of
// its own kills.
const holderDir = "RGWPAUSE_TEST_HOLDER"

const holderSpec = "has a slot for a process that outlives it"

// freePort is a port that no socket has, on any address of the host. One found
// free on a slot's address can be another process's on 127.0.0.1, and no server
// can then have it on every address.
func freePort(ctx context.Context) string {
	GinkgoHelper()
	l, err := new(net.ListenConfig).Listen(ctx, "tcp4", "0.0.0.0:0")
	Expect(err).NotTo(HaveOccurred())
	_, port, err := net.SplitHostPort(l.Addr().String())
	Expect(err).NotTo(HaveOccurred())
	Expect(l.Close()).To(Succeed())
	return port
}

var _ = Describe("the slots of a host's radosgw", func() {
	const (
		soon = 300 * time.Millisecond // some looks for a free lock
		long = 20 * time.Second
	)
	var dir, port string
	BeforeEach(func(ctx SpecContext) { dir, port = GinkgoT().TempDir(), freePort(ctx) })

	newHost := func(slots int) *rgwpause.Host { return rgwpause.NewHost(dir, slots, port) }
	quiet := func([]string) {}
	take := func(ctx context.Context, h *rgwpause.Host) *rgwpause.Slot {
		GinkgoHelper()
		ctx, cancel := context.WithTimeout(ctx, long)
		defer cancel()
		s, err := h.Take(ctx, quiet)
		Expect(err).NotTo(HaveOccurred())
		return s
	}
	// me is what this process writes into its locks.
	me := func() string {
		GinkgoHelper()
		wd, err := os.Getwd()
		Expect(err).NotTo(HaveOccurred())
		return "pid " + strconv.Itoa(os.Getpid()) + " in " + wd
	}
	// refused is a take that waits, is told once who has the locks, and ends
	// with its context.
	refused := func(ctx context.Context, h *rgwpause.Host, holders ...string) {
		GinkgoHelper()
		ctx, cancel := context.WithTimeout(ctx, soon)
		defer cancel()
		var said [][]string
		_, err := h.Take(ctx, func(holders []string) { said = append(said, holders) })
		Expect(err).To(And(MatchError(ContainSubstring("taking one of the host's")), MatchError(context.DeadlineExceeded)))
		Expect(said).To(HaveExactElements(ConsistOf(holders)))
	}
	// taking is a take in flight.
	taking := func(ctx context.Context, h *rgwpause.Host) <-chan *rgwpause.Slot {
		got := make(chan *rgwpause.Slot, 1)
		go func() {
			defer GinkgoRecover()
			got <- take(ctx, h)
		}()
		return got
	}
	waits := func(got <-chan *rgwpause.Slot) {
		GinkgoHelper()
		Consistently(got).WithTimeout(soon).WithPolling(10 * time.Millisecond).ShouldNot(Receive())
	}

	It("are 16, two of them a process's, on port 7489", func() {
		Expect([]any{rgwpause.HostSlots, rgwpause.ProcessSlots, rgwpause.SlotPort}).To(Equal([]any{16, 2, "7489"}))
	})

	It("are locks in the directory of the host's locks", func(ctx SpecContext) {
		rgwpause.TakeHostSlot(ctx, dir, nil, port)
		Expect(os.ReadFile(filepath.Join(dir, "rgw-go-radosgw", "slot1"))).To(BeEquivalentTo(me()))
	})

	It("are none on a host without such a directory, which fails the spec with what to set", func(ctx SpecContext) {
		none := errors.New("set XDG_RUNTIME_DIR")
		Expect(InterceptGomegaFailure(func() { rgwpause.TakeHostSlot(ctx, "", none, port) })).To(MatchError(ContainSubstring(none.Error())))
	})

	It("have an address each, and no more radosgw than there are", func(ctx SpecContext) {
		a, b, c := newHost(3), newHost(3), newHost(3)
		one, two, three := take(ctx, a), take(ctx, a), take(ctx, b)
		Expect([]string{one.Address(), two.Address(), three.Address()}).To(ConsistOf("127.0.1.1:"+port, "127.0.1.2:"+port, "127.0.1.3:"+port))
		refused(ctx, c, me())
		waiting := taking(ctx, b)
		waits(waiting)
		two.Drop()
		var next *rgwpause.Slot
		Eventually(waiting).WithTimeout(long).WithPolling(10 * time.Millisecond).Should(Receive(&next))
		Expect(next.Address()).To(Equal(two.Address()))
	})

	It("are none fewer while a server has the address of one, whose next radosgw has another", func(ctx SpecContext) {
		server, err := new(net.ListenConfig).Listen(ctx, "tcp", "127.0.1.1:"+port)
		Expect(err).NotTo(HaveOccurred())
		DeferCleanup(server.Close)
		a := newHost(2)
		one, two := take(ctx, a), take(ctx, a)
		Expect([]string{one.Address(), two.Address()}).To(Equal([]string{"127.0.2.1:" + port, "127.0.1.2:" + port}))
	})

	It("fail a Start at once while a server has every address, and are not kept by it", func(ctx SpecContext) {
		server, err := new(net.ListenConfig).Listen(ctx, "tcp4", "0.0.0.0:"+port)
		Expect(err).NotTo(HaveOccurred())
		a, b := newHost(2), newHost(2)
		_, err = a.Take(ctx, func([]string) { Fail("it waits") })
		Expect(err).To(And(MatchError(syscall.EADDRINUSE), MatchError(ContainSubstring("127.0.1.1:"+port))))
		Expect(server.Close()).To(Succeed())
		Expect(take(ctx, b).Address()).To(Equal("127.0.1.1:" + port))
	})

	It("go to the processes in the order they came", func(ctx SpecContext) {
		const processes = 5
		held, served := take(ctx, newHost(2)), make(chan int, processes)
		for i := range processes {
			// Nobody's looks for a free lock are in step with another's.
			time.Sleep(rand.N(100 * time.Millisecond)) //nolint:gosec // no secret
			got := taking(ctx, newHost(2))
			waits(got)
			go func() {
				s := <-got
				served <- i
				s.Drop()
			}()
		}
		held.Drop()
		var order [processes]int
		for i := range order {
			Eventually(served).WithTimeout(long).WithPolling(10 * time.Millisecond).Should(Receive(&order[i]))
		}
		Expect(order).To(Equal([processes]int{0, 1, 2, 3, 4}))
	})

	Describe("of a spec that is over", Ordered, func() {
		var a, b *rgwpause.Host
		BeforeAll(func() {
			both := GinkgoT().TempDir()
			a, b = rgwpause.NewHost(both, 2, port), rgwpause.NewHost(both, 2, port)
		})

		It("are its until then, one without a radosgw and one with", func(ctx SpecContext) {
			a.TakeSlot(ctx)
			a.TakeSlot(ctx).Start(ctx, nil, []string{"sleep", "600"})
		})

		It("are free, and its process's seat is too", func(ctx SpecContext) {
			take(ctx, b)
			take(ctx, b)
		})
	})

	It("say once who has them to a Start that waits, which ends with its context and leaves the line to the next", func(ctx SpecContext) {
		a, b, c := newHost(2), newHost(2), newHost(2)
		held := take(ctx, a)
		first := taking(ctx, b)
		waits(first)

		refused(ctx, c, me()) // behind first
		held.Drop()
		var s *rgwpause.Slot
		Eventually(first).WithTimeout(long).WithPolling(10 * time.Millisecond).Should(Receive(&s))
		s.Drop()
		take(ctx, c)
	})

	It("are waited for no longer than the spec's context allows, and the spec's report says who had them", func(ctx SpecContext) {
		a, b := newHost(2), newHost(2)
		take(ctx, a)
		short, cancel := context.WithTimeout(ctx, soon)
		defer cancel()
		Expect(InterceptGomegaFailure(func() { b.TakeSlot(short) })).To(MatchError(ContainSubstring(context.DeadlineExceeded.Error())))
		Expect(CurrentSpecReport().ReportEntries).To(HaveExactElements(And(
			HaveField("Name", ContainSubstring("waited for one of the host's slots")), HaveField("StringRepresentation()", ContainSubstring(me())),
		)))
	})

	It("fail a process's third Start at once, and not the one after an end", func(ctx SpecContext) {
		a, b := newHost(3), newHost(3)
		one := take(ctx, a)
		take(ctx, a)
		take(ctx, b) // so that a wait would not end
		_, err := a.Take(ctx, func([]string) { Fail("it waits") })
		Expect(err).To(MatchError(rgwpause.ErrTooMany))
		one.Drop()
		take(ctx, a)
	})

	It("leave none to a process without one while each other has one and may want its second", func(ctx SpecContext) {
		a, b := newHost(2), newHost(2)
		one := take(ctx, a)
		first := taking(ctx, b)
		waits(first)
		two := take(ctx, a)
		one.Drop()
		three := take(ctx, a) // the seat is the process's until its last radosgw is gone
		waits(first)
		two.Drop()
		three.Drop()
		Eventually(first).WithTimeout(long).WithPolling(10 * time.Millisecond).Should(Receive())
	})

	It("serve every process that takes a second while it has one", func(ctx SpecContext) {
		var wg sync.WaitGroup
		for range 8 {
			h := newHost(4)
			wg.Go(func() {
				defer GinkgoRecover()
				for range 5 {
					held := []*rgwpause.Slot{take(ctx, h)}
					time.Sleep(rand.N(5 * time.Millisecond)) //nolint:gosec // no secret
					held = append(held, take(ctx, h))
					for _, i := range rand.Perm(2) { //nolint:gosec // no secret
						held[i].Drop()
					}
				}
			})
		}
		wg.Wait()
	})

	It("keep their locks from what runs the radosgw, which may leave processes behind", func(ctx SpecContext) {
		a := newHost(2)
		k := take(ctx, a).Start(ctx, []string{"sh", "-c", `[ ! -e /proc/$$/fd/3 ] || echo "it has 3"; exec "$@"`, "via"}, []string{"sleep", "600"})
		Expect(string(k.Session.Out.Contents())).To(HavePrefix("kept pid "))
	})

	// The holder's process is ended by its stdin, as a radosgw is, but only once
	// the file "go" is there: a radosgw that takes long to end. Both end by
	// themselves when this process is killed first.
	It("are free once the radosgw of a killed spec process is gone, and not before", func(ctx SpecContext) {
		self, err := os.Executable()
		Expect(err).NotTo(HaveOccurred())
		cmd := exec.Command(self, "-test.run=^TestRGWPause$", "-ginkgo.focus="+holderSpec) //nolint:noctx,gosec // killed below, or by the cleanup
		cmd.Env = append(os.Environ(), holderDir+"="+dir)
		cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
		holder, err := gexec.Start(cmd, GinkgoWriter, GinkgoWriter)
		Expect(err).NotTo(HaveOccurred())
		end := func() { Expect(os.WriteFile(filepath.Join(dir, "go"), nil, 0o600)).To(Succeed()) }
		DeferCleanup(func() {
			holder.Kill().Wait(long)
			end()
		})
		var pid int
		Eventually(func() error {
			b, err := os.ReadFile(filepath.Join(dir, "pid"))
			if err == nil {
				pid, err = strconv.Atoi(strings.TrimSpace(string(b)))
			}
			return err
		}).WithTimeout(long).WithPolling(10 * time.Millisecond).Should(Succeed())
		a := newHost(2)
		theirs := strings.Replace(me(), strconv.Itoa(os.Getpid()), strconv.Itoa(holder.Command.Process.Pid), 1)
		refused(ctx, a, theirs)

		Expect(syscall.Kill(-holder.Command.Process.Pid, syscall.SIGKILL)).To(Succeed(), "the whole group, as timeout does")
		Eventually(holder).WithTimeout(long).WithPolling(10 * time.Millisecond).Should(gexec.Exit())
		take(ctx, a) // the killed process's seat
		refused(ctx, a, theirs, me())
		Expect(syscall.Kill(pid, 0)).To(Succeed())
		end()
		take(ctx, a)
		Expect(syscall.Kill(pid, 0)).To(MatchError(syscall.ESRCH))
	})

	if dir := os.Getenv(holderDir); dir != "" {
		It(holderSpec, NodeTimeout(2*time.Minute), func(ctx SpecContext) {
			h := rgwpause.NewHost(dir, 2, port)
			slow := []string{"sh", "-c", `dir=$1; shift; { cat; i=0; while [ ! -e "$dir/go" ] && [ $((i += 1)) -lt 3000 ]; do sleep 0.02; done; } | "$@"`, "slow", dir}
			k := take(ctx, h).Start(ctx, slow, []string{"sleep", "600"})
			runtime.GC() // which takes nothing from a process that lives
			tmp := filepath.Join(dir, "pid.tmp")
			Expect(os.WriteFile(tmp, []byte(k.Pid), 0o600)).To(Succeed())
			Expect(os.Rename(tmp, filepath.Join(dir, "pid"))).To(Succeed())
			<-ctx.Done()
		})
	}
})
