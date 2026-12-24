package checkcluster_test

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jhoblitt/rgw-go/hack/checkcluster/internal/checkcluster"
)

// cluster is a shared cluster as make cluster-shared meets it: fake
// hack/rooket scripts, which note their calls, and a health check that
// answers what the spec says.
type cluster struct {
	checkcluster.Health
	root, trace string
	locks       checkcluster.Locks
}

// newCluster is a sound one, to which attach.sh is the shell code attach.
func newCluster(attach string) *cluster {
	GinkgoHelper()
	run := GinkgoT().TempDir()
	GinkgoT().Setenv("XDG_RUNTIME_DIR", run)
	c := &cluster{root: GinkgoT().TempDir(), locks: checkcluster.NewLocks(run)}
	c.trace = filepath.Join(c.root, "trace")
	dir := filepath.Join(c.root, "hack", "rooket")
	Expect(os.MkdirAll(dir, 0o755)).To(Succeed())
	for name, body := range map[string]string{
		"pins.sh":   `echo '{"cluster":"c","out":"/nonexistent"}'`,
		"attach.sh": "echo attach >>trace\n" + attach,
		// Every slot has to be somebody's when the cluster goes.
		"down.sh": `for i in {0..15}; do
	flock -n "$XDG_RUNTIME_DIR/rgw-go-check.c.slot$i" true && echo "slot $i is free" >>trace
done
[ "$RGW_GO_SHARED_DOWN" = true ] || echo refused >>trace
echo down >>trace`,
		"up.sh": "echo up >>trace\ntouch started",
	} {
		c.script(name, body)
	}
	return c
}

// script gives the cluster another script of the name.
func (c *cluster) script(name, body string) {
	GinkgoHelper()
	p := filepath.Join(c.root, "hack", "rooket", name)
	Expect(os.WriteFile(p, []byte("#!/bin/bash\n"+body+"\n"), 0o700)).To(Succeed()) //nolint:gosec // a script the spec runs
}

// share runs make cluster-shared. The cluster it starts is sound.
func (c *cluster) share(ctx context.Context, replace bool, drain time.Duration) error {
	return checkcluster.Share(ctx, c.root, replace, drain, func() checkcluster.Health {
		if _, err := os.Stat(filepath.Join(c.root, "started")); err == nil {
			return checkcluster.Health{}
		}
		return c.Health
	})
}

// calls are the scripts run so far.
func (c *cluster) calls() []string {
	GinkgoHelper()
	b, err := os.ReadFile(c.trace)
	if !errors.Is(err, os.ErrNotExist) {
		Expect(err).NotTo(HaveOccurred())
	}
	return strings.Fields(string(b))
}

// run is a run that holds n slots until the spec calls what it returns.
func (c *cluster) run(ctx context.Context, n int) (end func()) {
	GinkgoHelper()
	end, err := c.locks.Slots(ctx, n, func([]string) {})
	Expect(err).NotTo(HaveOccurred())
	return end
}

var errBroken = errors.New("osd.0 is not up and in")

var _ = Describe("make cluster-shared", func() {
	const (
		short = 300 * time.Millisecond
		long  = time.Minute
	)

	It("uses a sound cluster, runs on it or not", func(ctx SpecContext) {
		c := newCluster("exit 1")
		defer c.run(ctx, 4)()
		Expect(c.share(ctx, false, short)).To(Succeed())
		Expect(c.calls()).To(BeEmpty())
	})

	It("starts one when there is none of the name", func(ctx SpecContext) {
		c := newCluster("exit 3")
		c.Broken = errors.New("no client config")
		Expect(c.share(ctx, false, short)).To(Succeed())
		Expect(c.calls()).To(Equal([]string{"attach", "attach", "down", "up"}))
	})

	It("tries again when attaching fails once", func(ctx SpecContext) {
		c := newCluster("[ -e failed ] || { touch failed; exit 1; }\ntouch started")
		c.Broken = errors.New("no client config")
		defer c.run(ctx, 4)()
		Expect(c.share(ctx, false, short)).To(Succeed())
		Expect(c.calls()).To(Equal([]string{"attach", "attach"}))
	})

	It("leaves a cluster alone that it cannot attach to, with no run on it either", func(ctx SpecContext) {
		c := newCluster("exit 1")
		c.Broken = errors.New("no client config")
		Expect(c.share(ctx, false, short)).To(MatchError(And(ContainSubstring("could not be read"), ContainSubstring("REPLACE=true"))))
		Expect(c.calls()).To(HaveEach("attach"))
	})

	It("leaves a sound cluster alone that is not the checkout's", func(ctx SpecContext) {
		c := newCluster("")
		c.Other = errors.New("its osd daemons run 19.2.6")
		Expect(c.share(ctx, false, short)).To(MatchError(And(ContainSubstring("19.2.6"), ContainSubstring("REPLACE=true"))))
		Expect(c.calls()).To(BeEmpty())
	})

	It("replaces a broken cluster no run is on", func(ctx SpecContext) {
		c := newCluster("")
		c.Broken = errBroken
		Expect(c.share(ctx, false, short)).To(Succeed())
		Expect(c.calls()).To(Equal([]string{"attach", "attach", "down", "up"}))
	})

	It("leaves a broken cluster to the runs that stay on it, and names them", func(ctx SpecContext) {
		c := newCluster("")
		c.Broken = errBroken
		defer c.run(ctx, 1)()
		wd, err := os.Getwd()
		Expect(err).NotTo(HaveOccurred())
		// The run is this process, which leaves itself out of who is busy.
		Expect(os.WriteFile(filepath.Join(os.Getenv("XDG_RUNTIME_DIR"), "rgw-go-check.c.slot0"), []byte("pid 1 in "+wd), 0o600)).To(Succeed())
		err = c.share(ctx, false, short)
		Expect(err).To(MatchError(And(ContainSubstring("was left alone"), ContainSubstring("pid 1 in "+wd))))
		Expect(err).To(MatchError(errBroken))
		Expect(c.calls()).To(Equal([]string{"attach"}))
	})

	It("keeps a cluster that is sound again once its runs have ended", func(ctx SpecContext) {
		c := newCluster("")
		c.Broken = errBroken
		end := c.run(ctx, 4)
		shared := make(chan error)
		go func() { shared <- c.share(ctx, false, long) }()
		Eventually(c.calls).Should(HaveLen(1))
		Consistently(shared).WithTimeout(short).ShouldNot(Receive())
		Expect(os.WriteFile(filepath.Join(c.root, "started"), nil, 0o600)).To(Succeed())
		end()
		Eventually(shared).WithTimeout(10 * time.Second).Should(Receive(BeNil()))
		Expect(c.calls()).To(Equal([]string{"attach"}))
	})

	It("replaces the cluster as asked when the last run ends, however long that takes", func(ctx SpecContext) {
		c := newCluster("exit 1")
		c.Broken = errBroken
		end := c.run(ctx, 1)
		shared := make(chan error)
		go func() { shared <- c.share(ctx, true, time.Nanosecond) }()
		Consistently(shared).WithTimeout(short).ShouldNot(Receive())
		Expect(c.calls()).To(HaveEach("attach"))
		end()
		Eventually(shared).WithTimeout(10 * time.Second).Should(Receive(BeNil()))
		Expect(c.calls()).To(ContainElements("down", "up"))
		Expect(c.calls()).To(HaveEach(BeElementOf("attach", "down", "up")))
	})

	It("replaces a cluster a day old only when no run is on it", func(ctx SpecContext) {
		c := newCluster("")
		c.Age = 25 * time.Hour
		end := c.run(ctx, 1)
		Expect(c.share(ctx, false, long)).To(Succeed())
		Expect(c.calls()).To(BeEmpty())
		end()
		Expect(c.share(ctx, false, long)).To(Succeed())
		Expect(c.calls()).To(Equal([]string{"down", "up"}))
	})

	It("fails when the cluster it started is not sound", func(ctx SpecContext) {
		c := newCluster("exit 3")
		c.Broken = errBroken
		c.script("up.sh", "echo up >>trace")
		Expect(c.share(ctx, false, short)).To(MatchError(ContainSubstring("started and is not sound")))
	})

	It("waits for another that is at it, however long that takes, and uses its cluster", func(ctx SpecContext) {
		c := newCluster("exit 3")
		c.Broken = errors.New("no client config")
		c.script("up.sh", "echo up >>trace\nsleep 1\ntouch started")
		both := make(chan error)
		go func() { both <- c.share(ctx, false, short) }()
		Eventually(c.calls).Should(ContainElement("up"))
		go func() { both <- c.share(ctx, false, short) }()
		for range 2 {
			Eventually(both).WithTimeout(10 * time.Second).Should(Receive(BeNil()))
		}
		Expect(c.calls()).To(Equal([]string{"attach", "attach", "down", "up"}))
	})

	It("ends only once the take-down has, when it is interrupted in the middle of one", func(ctx SpecContext) {
		c := newCluster("")
		c.Broken = errBroken
		c.script("down.sh", `(trap "" TERM; echo down >>trace; sleep 1; echo gone >>trace) >/dev/null 2>&1 & wait`)
		ended, end := context.WithCancel(ctx)
		shared := make(chan error)
		go func() { shared <- c.share(ended, false, short) }()
		Eventually(c.calls).Should(ContainElement("down"))
		end()
		Eventually(shared).WithTimeout(10 * time.Second).Should(Receive(MatchError(context.Canceled)))
		Expect(c.calls()).To(Equal([]string{"attach", "attach", "down", "gone"}))
		c.run(ctx, checkcluster.Slots)()
	})

	It("leaves the slots to a take-down that outlives it, and none to what the start leaves running", func(ctx SpecContext) {
		c := newCluster("")
		c.Broken = errBroken
		stays := func(name string) string {
			return "setsid sleep 60 >/dev/null 2>&1 &\necho $! >" + name + ".pid\n"
		}
		c.script("down.sh", stays("down"))
		c.script("up.sh", stays("up")+"touch started")
		kill := func(name string) {
			b, err := os.ReadFile(filepath.Join(c.root, name+".pid"))
			Expect(err).NotTo(HaveOccurred())
			pid, err := strconv.Atoi(strings.TrimSpace(string(b)))
			Expect(err).NotTo(HaveOccurred())
			Expect(syscall.Kill(pid, syscall.SIGKILL)).To(Succeed())
		}
		Expect(c.share(ctx, false, short)).To(Succeed())
		DeferCleanup(kill, "up")
		Expect(c.locks.Idle()).To(BeNil())
		kill("down")
		c.run(ctx, checkcluster.Slots)()
	})
})
